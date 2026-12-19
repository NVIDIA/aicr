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

package localformat_test

import (
	"context"
	"slices"
	"testing"

	"aicr.run/pkg/bundler/deployer/localformat"
	"aicr.run/pkg/inventory"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
)

// TestCRDOwnersNameReleasesWriteEmits holds the release upgrade-check expects
// a CRD in to the folder Write puts its manifest file in. The two are worked
// out apart, in pkg/recipe and pkg/inventory, from the same component ref.
func TestCRDOwnersNameReleasesWriteEmits(t *testing.T) {
	crd := func(name string) []byte {
		return []byte("apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n" +
			"metadata:\n  name: " + name + "\n")
	}
	files := map[string][]byte{"pre.yaml": crd("early.example.io"), "post.yaml": crd("late.example.io")}

	tests := []struct {
		name string
		ref  recipe.ComponentRef
		want []string
	}{
		{
			name: "manifests beside an upstream chart",
			ref: recipe.ComponentRef{Name: "mixed", Type: recipe.ComponentTypeHelm,
				Source: "https://example.invalid/charts", Chart: "example/mixed", Version: "v1.0.0",
				PreManifestFiles: []string{"pre.yaml"}, ManifestFiles: []string{"post.yaml"}},
			want: []string{"mixed-pre", "mixed-post"},
		},
		{
			name: "manifests alone",
			ref: recipe.ComponentRef{Name: "only", Type: recipe.ComponentTypeHelm,
				PreManifestFiles: []string{"pre.yaml"}, ManifestFiles: []string{"post.yaml"}},
			want: []string{"only-pre", "only"},
		},
		{
			name: "a chart named without a repository",
			ref: recipe.ComponentRef{Name: "chartonly", Type: recipe.ComponentTypeHelm, Chart: "example",
				ManifestFiles: []string{"post.yaml"}},
			want: []string{"chartonly"},
		},
		{
			name: "pre-manifests ahead of a Kustomize component",
			ref: recipe.ComponentRef{Name: "kustomized", Type: recipe.ComponentTypeKustomize,
				Source: "https://example.invalid/repo", Tag: "v1.0.0", Path: "deploy",
				PreManifestFiles: []string{"pre.yaml"}},
			want: []string{"kustomized-pre"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ref := tt.ref
			ref.Namespace = ref.Name
			result := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{ref}}
			result.BindDataProvider(providertest.NewMap(files))
			comps, err := result.ManifestCRDs(context.Background(), nil)
			if err != nil {
				t.Fatalf("ManifestCRDs() error = %v", err)
			}
			owners, unknown, ok := inventory.CRDOwners(inventory.DeployerHelm, comps)
			if !ok || unknown != nil {
				t.Fatalf("CRDOwners() = %v unknown, ok %v, want every release read under the helm deployer",
					unknown, ok)
			}
			got := make([]string, 0, len(owners))
			for _, owner := range owners {
				got = append(got, owner.Release)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("CRDOwners() releases = %v, want %v", got, tt.want)
			}

			manifests := func(names []string) map[string]map[string][]byte {
				if len(names) == 0 {
					return nil
				}
				out := map[string][]byte{}
				for _, name := range names {
					out[name] = files[name]
				}
				return map[string]map[string][]byte{ref.Name: out}
			}
			emitted, err := localformat.ReleaseNames(context.Background(), localformat.Options{
				// The fields every deployer copies from the ref.
				Components: []localformat.Component{{
					Name: ref.Name, Namespace: ref.Namespace, Repository: ref.Source,
					ChartName: ref.Chart, Version: ref.Version, Tag: ref.Tag, Path: ref.Path,
				}},
				ComponentPreManifests:  manifests(ref.PreManifestFiles),
				ComponentPostManifests: manifests(ref.ManifestFiles),
			})
			if err != nil {
				t.Fatalf("ReleaseNames() error = %v", err)
			}
			for _, release := range got {
				if !slices.Contains(emitted, release) {
					t.Errorf("CRDOwners() names release %q, but Write emits %v", release, emitted)
				}
			}
		})
	}
}
