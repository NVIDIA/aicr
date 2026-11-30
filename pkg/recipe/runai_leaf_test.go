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
	"context"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

const runaiClusterComponent = "runai-cluster"

// TestRunaiLeavesDisableAICRKaiScheduler pins the one invariant that makes a
// Run:ai leaf installable: the runai-cluster chart bundles its own KAI
// Scheduler, which ships the same CRDs and PriorityClasses as AICR's
// kai-scheduler, so the leaf must carry kai-scheduler disabled rather than
// absent (absent would break every dependencyRef on it) and must carry
// runai-cluster from the registry's NGC coordinates. A base-chain change that
// re-enables kai-scheduler, or a mixin refactor that drops the override, fails
// here instead of at helm install time with a CRD ownership conflict.
func TestRunaiLeavesDisableAICRKaiScheduler(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		leaf     string
		criteria func() *Criteria
	}{
		{
			name: "eks ubuntu",
			leaf: "h100-eks-ubuntu-training-runai",
			criteria: func() *Criteria {
				c := NewCriteria()
				c.Service = CriteriaServiceEKS
				c.Accelerator = CriteriaAcceleratorH100
				c.OS = CriteriaOSUbuntu
				c.Intent = CriteriaIntentTraining
				c.Platform = CriteriaPlatformRunai
				return c
			},
		},
		{
			name: "gke cos",
			leaf: "h100-gke-cos-training-runai",
			criteria: func() *Criteria {
				c := NewCriteria()
				c.Service = CriteriaServiceGKE
				c.Accelerator = CriteriaAcceleratorH100
				c.OS = CriteriaOSCOS
				c.Intent = CriteriaIntentTraining
				c.Platform = CriteriaPlatformRunai
				return c
			},
		},
		{
			name:     "eks ubuntu inference",
			leaf:     "h100-eks-ubuntu-inference-runai",
			criteria: runaiInferenceLeafCriteria()["h100-eks-ubuntu-inference-runai"],
		},
		{
			name:     "gke cos inference",
			leaf:     "h100-gke-cos-inference-runai",
			criteria: runaiInferenceLeafCriteria()["h100-gke-cos-inference-runai"],
		},
	}

	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry: %v", err)
	}
	runaiCfg := registry.Get(runaiClusterComponent)
	if runaiCfg == nil {
		t.Fatalf("registry has no %q component", runaiClusterComponent)
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result, err := NewBuilder().BuildFromCriteria(context.Background(), tt.criteria())
			if err != nil {
				t.Fatalf("BuildFromCriteria: %v", err)
			}
			if !slices.Contains(result.Metadata.AppliedOverlays, tt.leaf) {
				t.Fatalf("criteria resolved to %v, which does not include %s", result.Metadata.AppliedOverlays, tt.leaf)
			}

			kai := result.GetComponentRef("kai-scheduler")
			if kai == nil {
				t.Fatal("kai-scheduler is absent; it must be present and disabled so dependencyRefs on it still resolve")
			}
			if kai.IsEnabled() {
				t.Error("kai-scheduler is enabled; runai-cluster bundles its own KAI Scheduler and the two cannot coexist")
			}
			if slices.Contains(result.DeploymentOrder, "kai-scheduler") {
				t.Errorf("kai-scheduler is in deploymentOrder %v although disabled", result.DeploymentOrder)
			}

			runai := result.GetComponentRef(runaiClusterComponent)
			if runai == nil {
				t.Fatalf("%s is absent from the resolved recipe", runaiClusterComponent)
			}
			if !runai.IsEnabled() {
				t.Errorf("%s is disabled", runaiClusterComponent)
			}
			if runai.Source != runaiCfg.Helm.DefaultRepository {
				t.Errorf("%s source = %q, want the registry's %q", runaiClusterComponent, runai.Source, runaiCfg.Helm.DefaultRepository)
			}
			if runai.Version != runaiCfg.Helm.DefaultVersion {
				t.Errorf("%s version = %q, want the registry's %q", runaiClusterComponent, runai.Version, runaiCfg.Helm.DefaultVersion)
			}
			if runai.Namespace != "runai" {
				t.Errorf("%s namespace = %q, want %q (the chart hardcodes it)", runaiClusterComponent, runai.Namespace, "runai")
			}
			if runai.HealthCheckAsserts == "" {
				t.Errorf("%s resolved without its health check inlined", runaiClusterComponent)
			}
		})
	}
}

// runaiInferenceLeafCriteria are the two inference coordinates that resolve to
// a Run:ai leaf.
func runaiInferenceLeafCriteria() map[string]func() *Criteria {
	return map[string]func() *Criteria{
		"h100-eks-ubuntu-inference-runai": func() *Criteria {
			c := NewCriteria()
			c.Service = CriteriaServiceEKS
			c.Accelerator = CriteriaAcceleratorH100
			c.OS = CriteriaOSUbuntu
			c.Intent = CriteriaIntentInference
			c.Platform = CriteriaPlatformRunai
			return c
		},
		"h100-gke-cos-inference-runai": func() *Criteria {
			c := NewCriteria()
			c.Service = CriteriaServiceGKE
			c.Accelerator = CriteriaAcceleratorH100
			c.OS = CriteriaOSCOS
			c.Intent = CriteriaIntentInference
			c.Platform = CriteriaPlatformRunai
			return c
		},
	}
}

// TestRunaiInferenceLeavesCarryServingStack pins what makes a Run:ai leaf
// usable for inference: the three things its inference workload types run on
// are present and enabled with the shared values files, in the namespaces the
// Run:ai operator looks two of them up in. LeaderWorkerSet carries distributed
// inference, Knative Serving carries standard inference, and the NIM operator
// carries NIM services (#3918).
//
// The deployment order is part of it. The KnativeServing resource needs the
// operator's CRD. The NIM operator decides at start whether to watch
// LeaderWorkerSet objects, by whether the CRD exists then. runai-cluster comes
// after lws and knative-serving so its first reconcile reports both available.
func TestRunaiInferenceLeavesCarryServingStack(t *testing.T) {
	t.Parallel()

	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry: %v", err)
	}

	serving := []struct {
		component string
		namespace string
	}{
		{"lws", lwsNamespace},
		{knativeOperatorComponent, "knative-operator"},
		{knativeServingComponent, knativeServingNamespace},
		{"k8s-nim-operator", "nvidia-nim"},
	}
	wantDeps := map[string][]string{
		knativeServingComponent: {knativeOperatorComponent},
		"k8s-nim-operator":      {"lws"},
		runaiClusterComponent:   {"lws", knativeServingComponent},
	}
	wantOrder := [][2]string{
		{knativeOperatorComponent, knativeServingComponent},
		{"lws", "k8s-nim-operator"},
		{"lws", runaiClusterComponent},
		{knativeServingComponent, runaiClusterComponent},
	}

	for leaf, criteria := range runaiInferenceLeafCriteria() {
		t.Run(leaf, func(t *testing.T) {
			t.Parallel()

			result, err := NewBuilder().BuildFromCriteria(context.Background(), criteria())
			if err != nil {
				t.Fatalf("BuildFromCriteria: %v", err)
			}
			if !slices.Contains(result.Metadata.AppliedOverlays, leaf) {
				t.Fatalf("criteria resolved to %v, which does not include %s", result.Metadata.AppliedOverlays, leaf)
			}

			for _, want := range serving {
				cfg := registry.Get(want.component)
				if cfg == nil {
					t.Fatalf("registry has no %q component", want.component)
				}
				ref := result.GetComponentRef(want.component)
				if ref == nil {
					t.Errorf("%s is absent from the resolved recipe", want.component)
					continue
				}
				if !ref.IsEnabled() {
					t.Errorf("%s is disabled", want.component)
				}
				if ref.Namespace != want.namespace {
					t.Errorf("%s namespace = %q, want %q", want.component, ref.Namespace, want.namespace)
				}
				if wantValues := "components/" + want.component + "/values.yaml"; ref.ValuesFile != wantValues {
					t.Errorf("%s valuesFile = %q, want %q (values are never discovered by name)",
						want.component, ref.ValuesFile, wantValues)
				}
				if ref.Version != cfg.Helm.DefaultVersion {
					t.Errorf("%s version = %q, want the registry's %q", want.component, ref.Version, cfg.Helm.DefaultVersion)
				}
				if ref.HealthCheckAsserts == "" {
					t.Errorf("%s resolved without its health check inlined", want.component)
				}
			}

			for component, deps := range wantDeps {
				ref := result.GetComponentRef(component)
				if ref == nil {
					t.Errorf("%s is absent from the resolved recipe", component)
					continue
				}
				for _, dep := range deps {
					if !slices.Contains(ref.DependencyRefs, dep) {
						t.Errorf("%s dependencyRefs = %v, want it to include %s", component, ref.DependencyRefs, dep)
					}
				}
			}

			for _, pair := range wantOrder {
				before := slices.Index(result.DeploymentOrder, pair[0])
				after := slices.Index(result.DeploymentOrder, pair[1])
				if before < 0 || after < 0 || before >= after {
					t.Errorf("deploymentOrder %v does not place %s before %s", result.DeploymentOrder, pair[0], pair[1])
				}
			}
		})
	}
}

// TestRunaiInferenceLeavesTurnOffNIMAdmissionWebhook pins the override that
// lets Run:ai create NIM services. Run:ai 3.0.26 composes every NIMService
// with metrics.enabled: true and an empty serviceMonitor, which the NIM
// operator's validating webhook rejects, so with the webhook on (the
// component's default in AICR) a NIM service submitted through Run:ai is
// never created. Dropping the override fails here instead of on a cluster.
// Remove the override and this test together once Run:ai fills serviceMonitor.
func TestRunaiInferenceLeavesTurnOffNIMAdmissionWebhook(t *testing.T) {
	t.Parallel()

	for leaf, criteria := range runaiInferenceLeafCriteria() {
		t.Run(leaf, func(t *testing.T) {
			t.Parallel()

			result, err := NewBuilder().BuildFromCriteria(context.Background(), criteria())
			if err != nil {
				t.Fatalf("BuildFromCriteria: %v", err)
			}
			if !slices.Contains(result.Metadata.AppliedOverlays, leaf) {
				t.Fatalf("criteria resolved to %v, which does not include %s", result.Metadata.AppliedOverlays, leaf)
			}

			ref := result.GetComponentRef("k8s-nim-operator")
			if ref == nil {
				t.Fatal("k8s-nim-operator is absent from the resolved recipe")
			}
			if !ref.IsEnabled() {
				t.Error("k8s-nim-operator is disabled; only its admission webhook should be off")
			}

			var current any = ref.Overrides
			for _, key := range []string{"operator", "admissionController", "enabled"} {
				m, ok := current.(map[string]any)
				if !ok {
					t.Fatalf("k8s-nim-operator overrides = %v, want operator.admissionController.enabled: false", ref.Overrides)
				}
				current = m[key]
			}
			if enabled, ok := current.(bool); !ok || enabled {
				t.Errorf("k8s-nim-operator override operator.admissionController.enabled = %v, want false: "+
					"the webhook rejects the NIMService Run:ai composes", current)
			}
		})
	}
}

// TestRunaiPlatformNeedsAMatchingLeaf guards the other side of the coverage
// contract in RELEASE.md: platform=runai is a recognized enum value, and a
// coordinate it has no leaf for must still fail resolution naming the gap
// rather than silently fall back to the platform-neutral training recipe.
func TestRunaiPlatformNeedsAMatchingLeaf(t *testing.T) {
	t.Parallel()

	c := NewCriteria()
	c.Service = CriteriaServiceAKS
	c.Accelerator = CriteriaAcceleratorH100
	c.OS = CriteriaOSUbuntu
	c.Intent = CriteriaIntentTraining
	c.Platform = CriteriaPlatformRunai

	result, err := NewBuilder().BuildFromCriteria(context.Background(), c)
	if err == nil {
		t.Fatalf("aks/h100/ubuntu/training/runai resolved to %v; no Run:ai leaf exists for AKS", result.Metadata.AppliedOverlays)
	}
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	if want := "no recipe provides platform 'runai'"; !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want it to contain %q", err.Error(), want)
	}
}
