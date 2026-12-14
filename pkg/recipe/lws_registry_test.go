// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package recipe

import (
	"slices"
	"strings"
	"testing"

	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/recipes"
	"gopkg.in/yaml.v3"
)

const (
	lwsValuesFile = "components/lws/values.yaml"

	// lwsNamespace is fixed by the chart, not chosen by AICR: its
	// LeaderWorkerSet CRD names this namespace for the conversion webhook
	// Service whatever the release namespace is.
	lwsNamespace = "lws-system"

	// lwsControllerDeployment is the name Run:ai's LWS detection looks for.
	lwsControllerDeployment = "lws-controller-manager"
)

// runaiInferenceOverlays are the shipped overlays that install what Run:ai's
// inference workload types run on, and so the only ones that declare the lws,
// knative-operator and knative-serving componentRefs.
var runaiInferenceOverlays = []string{
	"overlays/h100-eks-ubuntu-inference-runai.yaml",
	"overlays/h100-gke-cos-inference-runai.yaml",
}

// TestLWSRegisteredAdoptedOnlyByRunaiInferenceOverlays keeps lws installable
// from the registry and confines its componentRef to the overlays the ADR-024
// adoption amendment names, with no mixin carrying it. Adding an overlay is
// that amendment's decision (Gates 6 to 8), not a test edit.
func TestLWSRegisteredAdoptedOnlyByRunaiInferenceOverlays(t *testing.T) {
	t.Parallel()

	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry: %v", err)
	}
	comp := registry.Get("lws")
	if comp == nil {
		t.Fatal("lws is missing from recipes/registry.yaml")
	}
	if comp.Helm.DefaultNamespace != lwsNamespace {
		t.Errorf("lws defaultNamespace = %q, want %q (the chart's CRD hard-codes it)",
			comp.Helm.DefaultNamespace, lwsNamespace)
	}
	if !comp.Helm.NamespaceFixed {
		t.Error("lws must set helm.namespaceFixed: the chart's CRD hard-codes lws-system")
	}
	if comp.OwnsCRDs {
		t.Error("ownsCRDs must stay false: the LeaderWorkerSet CRD uses webhook conversion, which the ownsCRDs audit excludes")
	}
	if comp.HealthCheck.AssertFile != "checks/lws/health-check.yaml" {
		t.Errorf("lws assertFile = %q, want checks/lws/health-check.yaml", comp.HealthCheck.AssertFile)
	}

	adopting := stockFilesReferencing(t, "lws")
	for _, path := range adopting {
		if strings.HasPrefix(path, "overlays/") && slices.Contains(runaiInferenceOverlays, path) {
			continue
		}
		t.Errorf("%s declares componentRef lws; only %v may (ADR-024 adoption amendment)",
			path, runaiInferenceOverlays)
	}
	for _, path := range runaiInferenceOverlays {
		if !slices.Contains(adopting, path) {
			t.Errorf("%s no longer declares componentRef lws; remove it from runaiInferenceOverlays and amend ADR-024", path)
		}
	}
}

// TestLWSHealthCheckMatchesValues guards the cross-file coupling between the
// values file and the health check: fullnameOverride decides the controller
// Deployment's name, and the check asserts that name as a literal. Without the
// override the chart names the Deployment after the Helm release, which is not
// lws on every deployer, and the check would report a healthy install as
// unhealthy.
func TestLWSHealthCheckMatchesValues(t *testing.T) {
	t.Parallel()

	raw, err := recipes.FS.ReadFile(lwsValuesFile)
	if err != nil {
		t.Fatalf("read %s: %v", lwsValuesFile, err)
	}
	var values map[string]any
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatalf("parse %s: %v", lwsValuesFile, err)
	}
	fullnameOverride, ok := values["fullnameOverride"].(string)
	if !ok || fullnameOverride == "" {
		t.Fatalf("%s must set fullnameOverride; without it the Deployment carries the release name", lwsValuesFile)
	}

	// The chart renders the Deployment as <fullname>-controller-manager.
	wantName := fullnameOverride + "-controller-manager"
	if wantName != lwsControllerDeployment {
		t.Errorf("%s renders Deployment %q (fullnameOverride %q), want %q",
			lwsValuesFile, wantName, fullnameOverride, lwsControllerDeployment)
	}

	gotName, gotNamespace := healthCheckDeployment(t, "checks/lws/health-check.yaml")
	if gotName != wantName {
		t.Errorf("health check asserts Deployment %q, but %s renders %q", gotName, lwsValuesFile, wantName)
	}
	if gotNamespace != lwsNamespace {
		t.Errorf("health check asserts namespace %q, want %q", gotNamespace, lwsNamespace)
	}
}

// TestLWSRejectsNamespaceOverride resolves lws refs through the same
// registry-defaults pass recipe resolution uses: an unset or lws-system
// namespace resolves to lws-system, and any other namespace is rejected.
func TestLWSRejectsNamespaceOverride(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		namespace string
		disabled  bool
		wantErr   bool
	}{
		{"unset takes the default", "", false, false},
		{"explicit lws-system", lwsNamespace, false, false},
		{"other namespace", "tenant-a", false, true},
		{"other namespace, disabled", "tenant-a", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			refs := []ComponentRef{{Name: "lws", Type: ComponentTypeHelm, Namespace: tt.namespace}}
			if tt.disabled {
				refs[0].Overrides = map[string]any{"enabled": false}
			}
			err := applyRegistryDefaults(nil, refs)
			if tt.wantErr {
				errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
				return
			}
			if err != nil {
				t.Fatalf("applyRegistryDefaults: %v", err)
			}
			if !tt.disabled && refs[0].Namespace != lwsNamespace {
				t.Errorf("namespace = %q, want %q", refs[0].Namespace, lwsNamespace)
			}
		})
	}
}

// TestCheckFixedNamespace covers the rule apart from any registry entry.
func TestCheckFixedNamespace(t *testing.T) {
	t.Parallel()

	fixed := &ComponentConfig{Helm: HelmConfig{DefaultNamespace: "fixed-ns", NamespaceFixed: true}}
	tests := []struct {
		name    string
		ref     ComponentRef
		config  *ComponentConfig
		wantErr bool
	}{
		{"fixed, matching", ComponentRef{Name: "c", Type: ComponentTypeHelm, Namespace: "fixed-ns"}, fixed, false},
		{"fixed, other", ComponentRef{Name: "c", Type: ComponentTypeHelm, Namespace: "other"}, fixed, true},
		{"not fixed, other", ComponentRef{Name: "c", Type: ComponentTypeHelm, Namespace: "other"},
			&ComponentConfig{Helm: HelmConfig{DefaultNamespace: "fixed-ns"}}, false},
		{"fixed without a default", ComponentRef{Name: "c", Type: ComponentTypeHelm, Namespace: "other"},
			&ComponentConfig{Helm: HelmConfig{NamespaceFixed: true}}, false},
		{"kustomize ref", ComponentRef{Name: "c", Type: ComponentTypeKustomize, Namespace: "other"}, fixed, false},
		{"disabled ref", ComponentRef{Name: "c", Type: ComponentTypeHelm, Namespace: "other",
			Overrides: map[string]any{"enabled": false}}, fixed, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := checkFixedNamespace(&tt.ref, tt.config)
			if tt.wantErr {
				errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
				return
			}
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

// TestCheckFixedNamespaces checks already-defaulted refs against the embedded
// registry, the way a caller that sets a namespace after defaulting uses it.
func TestCheckFixedNamespaces(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		refs    []ComponentRef
		wantErr bool
	}{
		{"lws in lws-system", []ComponentRef{{Name: "lws", Type: ComponentTypeHelm, Namespace: lwsNamespace}}, false},
		{"lws elsewhere", []ComponentRef{{Name: "lws", Type: ComponentTypeHelm, Namespace: "tenant-a"}}, true},
		{"unregistered component", []ComponentRef{{Name: "not-in-registry", Type: ComponentTypeHelm, Namespace: "x"}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := CheckFixedNamespaces(nil, tt.refs)
			if tt.wantErr {
				errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
				return
			}
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}
