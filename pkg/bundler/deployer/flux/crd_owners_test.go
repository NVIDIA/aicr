// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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

package flux

import (
	"context"
	"testing"

	"aicr.run/pkg/inventory"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
)

// TestCRDOwnersNameTheReleaseFluxEmits holds the release upgrade-check expects
// a component's manifestFiles CRDs in to the HelmRelease this deployer puts
// them in. The two are worked out apart from the same component ref.
func TestCRDOwnersNameTheReleaseFluxEmits(t *testing.T) {
	files := map[string][]byte{"post.yaml": []byte(
		"apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: late.example.io\n")}

	tests := []struct {
		name string
		ref  recipe.ComponentRef
	}{
		{"manifests beside a chart from a repository", recipe.ComponentRef{Name: "mixed",
			Source: "https://example.invalid/charts", Chart: "example/mixed"}},
		{"manifests beside a chart named without a repository", recipe.ComponentRef{Name: "chartonly",
			Chart: "example"}},
		{"manifests alone", recipe.ComponentRef{Name: "only"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ref := tt.ref
			ref.Type, ref.Namespace, ref.ManifestFiles = recipe.ComponentTypeHelm, "target", []string{"post.yaml"}
			result := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{ref}}
			result.BindDataProvider(providertest.NewMap(files))
			comps, err := result.ManifestCRDs(context.Background(), nil)
			if err != nil {
				t.Fatalf("ManifestCRDs() error = %v", err)
			}
			owners, unknown, ok := inventory.CRDOwners(inventory.DeployerFlux, comps)
			if !ok || len(owners) != 1 || unknown != nil {
				t.Fatalf("CRDOwners() = %+v, %+v, %v, want one owner", owners, unknown, ok)
			}

			emitted := terminalReleaseNameFor(ref, map[string]map[string][]byte{ref.Name: files})
			want, _ := inventory.HelmReleaseName(inventory.DeployerFlux, emitted, ref.Namespace)
			if owners[0].Release != want {
				t.Errorf("CRDOwners() names release %q, but the deployer emits HelmRelease %q, installed as %q",
					owners[0].Release, emitted, want)
			}
		})
	}
}
