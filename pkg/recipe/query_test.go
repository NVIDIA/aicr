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
	"reflect"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/serializer"
)

const testQueryService = "eks"

func TestQueryRequestBodyFormat(t *testing.T) {
	tests := []struct {
		name        string
		contentType string
		want        serializer.Format
	}{
		{
			name:        "JSON",
			contentType: "application/json",
			want:        serializer.FormatJSON,
		},
		{
			name:        "vendor JSON",
			contentType: "application/vnd.aicr+json",
			want:        serializer.FormatJSON,
		},
		{
			name:        "empty defaults to YAML",
			contentType: "",
			want:        serializer.FormatYAML,
		},
		{
			name:        "YAML",
			contentType: "application/yaml",
			want:        serializer.FormatYAML,
		},
		{
			name:        "legacy matching is case sensitive",
			contentType: "APPLICATION/JSON",
			want:        serializer.FormatYAML,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := QueryRequestBodyFormat(tt.contentType); got != tt.want {
				t.Fatalf("QueryRequestBodyFormat(%q) = %q, want %q", tt.contentType, got, tt.want)
			}
		})
	}
}

func TestSelect(t *testing.T) {
	hydrated := map[string]any{
		"criteria": map[string]any{
			"service":     testQueryService,
			"accelerator": "h100",
		},
		"deploymentOrder": []string{"gpu-operator", "network-operator"},
		"components": map[string]any{
			"gpu-operator": map[string]any{
				"name":    "gpu-operator",
				"chart":   "gpu-operator",
				"version": "v24.9.0",
				"values": map[string]any{
					"driver": map[string]any{
						"version":    "570.86.16",
						"repository": "nvcr.io/nvidia",
					},
					"enabled": true,
				},
			},
		},
	}

	tests := []struct {
		name     string
		selector string
		wantErr  bool
		check    func(t *testing.T, val any)
	}{
		{
			name:     "empty selector returns entire map",
			selector: "",
			check: func(t *testing.T, val any) {
				m, ok := val.(map[string]any)
				if !ok {
					t.Fatal("expected map")
				}
				if _, exists := m["criteria"]; !exists {
					t.Error("expected criteria key")
				}
			},
		},
		{
			name:     "dot selector returns entire map",
			selector: ".",
			check: func(t *testing.T, val any) {
				m, ok := val.(map[string]any)
				if !ok {
					t.Fatal("expected map")
				}
				if _, exists := m["criteria"]; !exists {
					t.Error("expected criteria key")
				}
			},
		},
		{
			name:     "leading dot is stripped",
			selector: ".components.gpu-operator.chart",
			check: func(t *testing.T, val any) {
				if val != "gpu-operator" {
					t.Errorf("got %v, want gpu-operator", val)
				}
			},
		},
		{
			name:     "scalar value",
			selector: "components.gpu-operator.values.driver.version",
			check: func(t *testing.T, val any) {
				if val != "570.86.16" {
					t.Errorf("got %v, want 570.86.16", val)
				}
			},
		},
		{
			name:     "nested map",
			selector: "components.gpu-operator.values.driver",
			check: func(t *testing.T, val any) {
				m, ok := val.(map[string]any)
				if !ok {
					t.Fatal("expected map")
				}
				if m["version"] != "570.86.16" {
					t.Errorf("got %v, want 570.86.16", m["version"])
				}
			},
		},
		{
			name:     "top-level list",
			selector: "deploymentOrder",
			check: func(t *testing.T, val any) {
				list, ok := val.([]string)
				if !ok {
					t.Fatal("expected string slice")
				}
				if len(list) != 2 {
					t.Errorf("got %d items, want 2", len(list))
				}
			},
		},
		{
			name:     "criteria field",
			selector: "criteria.service",
			check: func(t *testing.T, val any) {
				if val != testQueryService {
					t.Errorf("got %v, want %s", val, testQueryService)
				}
			},
		},
		{
			name:     "boolean value",
			selector: "components.gpu-operator.values.enabled",
			check: func(t *testing.T, val any) {
				b, ok := val.(bool)
				if !ok {
					t.Fatal("expected bool")
				}
				if !b {
					t.Error("expected true")
				}
			},
		},
		{
			name:     "component-level map",
			selector: "components.gpu-operator",
			check: func(t *testing.T, val any) {
				m, ok := val.(map[string]any)
				if !ok {
					t.Fatal("expected map")
				}
				if m["chart"] != "gpu-operator" {
					t.Errorf("got %v, want gpu-operator", m["chart"])
				}
			},
		},
		{
			name:     "nonexistent key",
			selector: "components.gpu-operator.values.nonexistent",
			wantErr:  true,
		},
		{
			name:     "nonexistent component",
			selector: "components.missing-component",
			wantErr:  true,
		},
		{
			name:     "descend into scalar",
			selector: "components.gpu-operator.version.sub",
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			val, err := Select(hydrated, tt.selector)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && tt.check != nil {
				tt.check(t, val)
			}
		})
	}
}

func TestHydrateResult(t *testing.T) {
	t.Run("nil result", func(t *testing.T) {
		_, err := HydrateResult(nil)
		if err == nil {
			t.Fatal("expected error for nil result")
		}
	})

	t.Run("basic result", func(t *testing.T) {
		result := &RecipeResult{
			Kind:       "RecipeResult",
			APIVersion: "aicr.run/v1",
			Criteria: &Criteria{
				Service:     "eks",
				Accelerator: "h100",
				Intent:      "training",
				OS:          "ubuntu",
				Platform:    "any",
			},
			ComponentRefs: []ComponentRef{
				{
					Name:    "test-component",
					Type:    ComponentTypeHelm,
					Source:  "https://example.com/charts",
					Chart:   "test-chart",
					Version: "v1.0.0",
				},
			},
			DeploymentOrder: []string{"test-component"},
		}

		hydrated, err := HydrateResult(result)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		// Verify top-level keys exist
		for _, key := range []string{"kind", "apiVersion", "metadata", "criteria", "deploymentOrder", "components"} {
			if _, exists := hydrated[key]; !exists {
				t.Errorf("missing key %q", key)
			}
		}

		// Verify criteria
		criteria, ok := hydrated["criteria"].(map[string]any)
		if !ok {
			t.Fatal("criteria is not a map")
		}
		if criteria["service"] != testQueryService {
			t.Errorf("got service %v, want %s", criteria["service"], testQueryService)
		}

		// Verify component
		components, ok := hydrated["components"].(map[string]any)
		if !ok {
			t.Fatal("components is not a map")
		}
		comp, ok := components["test-component"].(map[string]any)
		if !ok {
			t.Fatal("test-component is not a map")
		}
		if comp["chart"] != "test-chart" {
			t.Errorf("got chart %v, want test-chart", comp["chart"])
		}
	})

	t.Run("typed configuration", func(t *testing.T) {
		result := &RecipeResult{
			APIVersion: RecipeResultAPIVersion,
			Configuration: &RecipeConfiguration{
				Slurm: &SlurmConfiguration{
					Accounting: &SlurmAccountingConfiguration{
						Mode: AccountingModeAICRProvided,
					},
				},
			},
		}
		hydrated, err := HydrateResult(result)
		if err != nil {
			t.Fatalf("HydrateResult() error = %v", err)
		}
		got, err := Select(hydrated, "configuration.slurm.accounting.mode")
		if err != nil {
			t.Fatalf("Select() error = %v", err)
		}
		if got != string(AccountingModeAICRProvided) {
			t.Errorf("configuration.slurm.accounting.mode = %v, want %q",
				got, AccountingModeAICRProvided)
		}
	})

	t.Run("source-only helm ref exposes the effective chart", func(t *testing.T) {
		// A source-only ref deploys the component-name chart (the deployers'
		// EffectiveChart fallback); the hydrated projection must expose it so
		// a components.<name>.chart selector resolves instead of NOT_FOUND.
		// Manifest-only Helm refs have no chart and must stay chartless.
		result := &RecipeResult{
			Kind:       "RecipeResult",
			APIVersion: "aicr.run/v1",
			ComponentRefs: []ComponentRef{
				{
					Name:    "source-only",
					Type:    ComponentTypeHelm,
					Source:  "https://example.com/charts",
					Version: "v1.0.0",
				},
				{
					Name:          "manifest-only",
					Type:          ComponentTypeHelm,
					ManifestFiles: []string{"components/manifest-only/manifests/a.yaml"},
				},
			},
		}

		hydrated, err := HydrateResult(result)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		components, ok := hydrated["components"].(map[string]any)
		if !ok {
			t.Fatal("components is not a map")
		}
		srcOnly, ok := components["source-only"].(map[string]any)
		if !ok {
			t.Fatal("source-only is not a map")
		}
		if srcOnly["chart"] != "source-only" {
			t.Errorf("source-only chart = %v, want the component-name fallback", srcOnly["chart"])
		}
		manifestOnly, ok := components["manifest-only"].(map[string]any)
		if !ok {
			t.Fatal("manifest-only is not a map")
		}
		if _, exists := manifestOnly["chart"]; exists {
			t.Errorf("manifest-only chart = %v, want absent (no chart deploys)", manifestOnly["chart"])
		}
	})

	t.Run("observed metadata states projected when recorded, omitted when empty", func(t *testing.T) {
		// metadata.gpuDriverState is omitempty in the recipe schema; the
		// hand-built hydrated projection must match the recipe YAML and
		// the OpenAPI schema so `aicr query` can select it.
		result := &RecipeResult{
			Kind:            "RecipeResult",
			APIVersion:      "aicr.run/v1",
			DeploymentOrder: []string{},
		}
		result.Metadata.GPUDriverState = GPUDriverStateAbsent
		result.Metadata.MariaDBOperatorState = MariaDBOperatorStateAPIDetected
		result.Metadata.DefaultStorageClassState = DefaultStorageClassStateMultiple
		result.Metadata.PerconaOperatorState = PerconaOperatorStateAICROwned

		hydrated, err := HydrateResult(result)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		metadata, ok := hydrated["metadata"].(map[string]any)
		if !ok {
			t.Fatal("metadata is not a map")
		}
		if got := metadata["gpuDriverState"]; got != GPUDriverStateAbsent {
			t.Errorf("gpuDriverState = %v, want %q", got, GPUDriverStateAbsent)
		}
		if got := metadata["mariaDBOperatorState"]; got != MariaDBOperatorStateAPIDetected {
			t.Errorf("mariaDBOperatorState = %v, want %q", got, MariaDBOperatorStateAPIDetected)
		}
		if got := metadata["defaultStorageClassState"]; got != DefaultStorageClassStateMultiple {
			t.Errorf("defaultStorageClassState = %v, want %q", got, DefaultStorageClassStateMultiple)
		}
		if got := metadata["perconaOperatorState"]; got != PerconaOperatorStateAICROwned {
			t.Errorf("perconaOperatorState = %v, want %q", got, PerconaOperatorStateAICROwned)
		}

		result.Metadata.GPUDriverState = ""
		result.Metadata.MariaDBOperatorState = ""
		result.Metadata.DefaultStorageClassState = ""
		result.Metadata.PerconaOperatorState = ""
		hydrated, err = HydrateResult(result)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		metadata, ok = hydrated["metadata"].(map[string]any)
		if !ok {
			t.Fatal("metadata is not a map")
		}
		if _, exists := metadata["gpuDriverState"]; exists {
			t.Errorf("gpuDriverState = %v, want absent (omitempty contract)", metadata["gpuDriverState"])
		}
		for _, key := range []string{"mariaDBOperatorState", "defaultStorageClassState", "perconaOperatorState"} {
			if _, exists := metadata[key]; exists {
				t.Errorf("%s = %v, want absent (omitempty contract)", key, metadata[key])
			}
		}
	})

	t.Run("excluded overlays include reasons", func(t *testing.T) {
		result := &RecipeResult{
			Kind:            "RecipeResult",
			APIVersion:      "aicr.run/v1",
			DeploymentOrder: []string{},
		}
		result.Metadata.ExcludedOverlays = []ExcludedOverlay{
			{Name: "eks-training", Reason: ExcludedOverlayReasonConstraintFailed},
			{Name: "h100-eks-ubuntu-training", Reason: ExcludedOverlayReasonMixinConstraintFailed},
		}

		hydrated, err := HydrateResult(result)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		metadata, ok := hydrated["metadata"].(map[string]any)
		if !ok {
			t.Fatal("metadata is not a map")
		}
		excluded, ok := metadata["excludedOverlays"].([]ExcludedOverlay)
		if !ok {
			t.Fatalf("excludedOverlays has type %T, want []ExcludedOverlay", metadata["excludedOverlays"])
		}
		if len(excluded) != 2 {
			t.Fatalf("got %d excluded overlays, want 2", len(excluded))
		}
		if excluded[0].Reason != ExcludedOverlayReasonConstraintFailed {
			t.Fatalf("first reason = %q", excluded[0].Reason)
		}
		if excluded[1].Reason != ExcludedOverlayReasonMixinConstraintFailed {
			t.Fatalf("second reason = %q", excluded[1].Reason)
		}
	})

	t.Run("nil criteria", func(t *testing.T) {
		result := &RecipeResult{
			Kind:       "RecipeResult",
			APIVersion: "aicr.run/v1",
		}

		hydrated, err := HydrateResult(result)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, exists := hydrated["criteria"]; exists {
			t.Error("expected no criteria key for nil criteria")
		}
	})

	t.Run("constraints with optional fields", func(t *testing.T) {
		result := &RecipeResult{
			Kind:       "RecipeResult",
			APIVersion: "aicr.run/v1",
			Constraints: []Constraint{
				{Name: "k8s", Value: ">= 1.30"},
				{Name: "gpu-mem", Value: ">= 80", Severity: "error", Remediation: "upgrade GPU", Unit: "GB"},
			},
			DeploymentOrder: []string{},
		}

		hydrated, err := HydrateResult(result)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		constraintList, ok := hydrated["constraints"].([]map[string]any)
		if !ok {
			t.Fatal("constraints is not a slice of maps")
		}
		if len(constraintList) != 2 {
			t.Fatalf("got %d constraints, want 2", len(constraintList))
		}

		// First constraint: no optional fields
		if _, exists := constraintList[0]["severity"]; exists {
			t.Error("first constraint should not have severity")
		}

		// Second constraint: all optional fields
		if constraintList[1]["severity"] != "error" {
			t.Errorf("got severity %v, want error", constraintList[1]["severity"])
		}
		if constraintList[1]["unit"] != "GB" {
			t.Errorf("got unit %v, want GB", constraintList[1]["unit"])
		}
		if constraintList[1]["remediation"] != "upgrade GPU" {
			t.Errorf("got remediation %v, want 'upgrade GPU'", constraintList[1]["remediation"])
		}
	})

	t.Run("component optional fields", func(t *testing.T) {
		result := &RecipeResult{
			Kind:       "RecipeResult",
			APIVersion: "aicr.run/v1",
			ComponentRefs: []ComponentRef{
				{
					Name:           "kustomize-app",
					Type:           ComponentTypeKustomize,
					Source:         "https://github.com/example/app",
					Namespace:      "custom-ns",
					Tag:            "v2.0.0",
					Path:           "deploy/prod",
					DependencyRefs: []string{"cert-manager"},
				},
			},
			DeploymentOrder: []string{"kustomize-app"},
		}

		hydrated, err := HydrateResult(result)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		components, ok := hydrated["components"].(map[string]any)
		if !ok {
			t.Fatal("components is not a map")
		}
		comp, ok := components["kustomize-app"].(map[string]any)
		if !ok {
			t.Fatal("kustomize-app is not a map")
		}
		if comp["namespace"] != "custom-ns" {
			t.Errorf("got namespace %v, want custom-ns", comp["namespace"])
		}
		if comp["tag"] != "v2.0.0" {
			t.Errorf("got tag %v, want v2.0.0", comp["tag"])
		}
		if comp["path"] != "deploy/prod" {
			t.Errorf("got path %v, want deploy/prod", comp["path"])
		}
		deps, ok := comp["dependencyRefs"].([]string)
		if !ok {
			t.Fatal("dependencyRefs is not a string slice")
		}
		if len(deps) != 1 || deps[0] != "cert-manager" {
			t.Errorf("got dependencyRefs %v, want [cert-manager]", deps)
		}
		// chart should not be present (empty)
		if _, exists := comp["chart"]; exists {
			t.Error("chart should not be set for kustomize component")
		}
	})
}

func TestHydrateResultProjectsCatalogIdentity(t *testing.T) {
	identity := &CatalogIdentity{Mode: CatalogModeLayered, Digest: "sha256:" + strings.Repeat("a", 64)}
	tests := []struct {
		name     string
		catalog  *CatalogIdentity
		selector string
		want     any
		wantErr  bool
	}{
		{name: "digest", catalog: identity, selector: "metadata.catalog.digest", want: identity.Digest},
		{name: "mode", catalog: identity, selector: "metadata.catalog.mode", want: CatalogModeLayered},
		{name: "absent without an identity", selector: "metadata.catalog", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := &RecipeResult{Kind: "RecipeResult", APIVersion: "aicr.run/v1"}
			result.Metadata.Catalog = tt.catalog
			hydrated, err := HydrateResult(result)
			if err != nil {
				t.Fatalf("HydrateResult() error = %v", err)
			}
			got, err := Select(hydrated, tt.selector)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Select(%q) = %v, want an error", tt.selector, got)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("Select(%q) = %v, %v; want %v", tt.selector, got, err, tt.want)
			}
		})
	}
}

func TestHydrateResultValidationProjection(t *testing.T) {
	result := &RecipeResult{
		Kind:       RecipeResultKind,
		APIVersion: RecipeResultAPIVersion,
		Validation: &ValidationConfig{
			Deployment: &ValidationPhase{Timeout: "5m", Checks: []string{"dep"}, NodeSelection: &NodeSelection{}},
			Performance: &ValidationPhase{NodeSelection: &NodeSelection{
				Selector: map[string]string{"pool": "gpu"},
			}},
			Conformance: &ValidationPhase{
				Timeout:     "7m",
				Constraints: []Constraint{{Name: "K8s.server.version", Value: ">= 1.32"}},
				NodeSelection: &NodeSelection{
					MaxNodes:     3,
					ExcludeNodes: []string{"n1"},
				},
				Infrastructure: "nccl-doctor",
			},
			Readiness: &ValidationPhase{Constraints: []Constraint{{Name: "K8s.server.version", Value: ">= 1.30"}}},
			Scale:     &ScalePhase{Checks: []string{"alpha", "beta"}},
		},
	}
	hydrated, err := HydrateResult(result)
	if err != nil {
		t.Fatalf("HydrateResult: %v", err)
	}

	got, err := Select(hydrated, "validation.scale")
	if err != nil {
		t.Fatalf("Select(validation.scale): %v", err)
	}
	if want := map[string]any{"checks": []any{"alpha", "beta"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("validation.scale = %#v, want %#v", got, want)
	}
	if got, err := Select(hydrated, "validation.deployment.checks"); err != nil || !reflect.DeepEqual(got, []any{"dep"}) {
		t.Errorf("validation.deployment.checks = %#v, %v", got, err)
	}
	if got, err := Select(hydrated, "validation.performance.nodeSelection.selector.pool"); err != nil || got != "gpu" {
		t.Errorf("validation.performance.nodeSelection.selector.pool = %#v, %v", got, err)
	}
	for selector, want := range map[string]any{
		"validation.deployment.timeout":                     "5m",
		"validation.conformance.timeout":                    "7m",
		"validation.conformance.nodeSelection.maxNodes":     3,
		"validation.conformance.nodeSelection.excludeNodes": []any{"n1"},
		"validation.conformance.infrastructure":             "nccl-doctor",
		"validation.conformance.constraints": []map[string]any{
			{"name": "K8s.server.version", "value": ">= 1.32"},
		},
		"validation.readiness.constraints": []map[string]any{
			{"name": "K8s.server.version", "value": ">= 1.30"},
		},
	} {
		if got, err := Select(hydrated, selector); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %#v, %v; want %#v", selector, got, err, want)
		}
	}
	if _, err := Select(hydrated, "validation.performance.nodeSelection.maxNodes"); err == nil {
		t.Error("an unset maxNodes must be omitted")
	}
	if _, err := Select(hydrated, "validation.deployment.nodeSelection"); err == nil {
		t.Error("an empty nodeSelection must be omitted")
	}
	empty, emptyErr := HydrateResult(&RecipeResult{Kind: RecipeResultKind, APIVersion: RecipeResultAPIVersion,
		Validation: &ValidationConfig{Readiness: &ValidationPhase{}, Deployment: &ValidationPhase{Checks: []string{"dep"}}}})
	if emptyErr != nil {
		t.Fatalf("HydrateResult: %v", emptyErr)
	}
	if _, err := Select(empty, "validation.readiness"); err == nil {
		t.Error("a phase with nothing to project must be omitted")
	}

	for name, v := range map[string]*ValidationConfig{
		"no validation": nil,
		"opted out":     {Scale: &ScalePhase{Checks: []string{}}},
		"other phases":  {Deployment: &ValidationPhase{Checks: []string{"dep"}}},
	} {
		t.Run(name, func(t *testing.T) {
			h, err := HydrateResult(&RecipeResult{Kind: RecipeResultKind, APIVersion: RecipeResultAPIVersion, Validation: v})
			if err != nil {
				t.Fatalf("HydrateResult: %v", err)
			}
			_, err = Select(h, "validation.scale")
			errorstest.WantReportedCode(t, err, errors.ErrCodeNotFound)
		})
	}
}
