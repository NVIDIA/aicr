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

package main

import (
	"cmp"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/util/sets"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/helm/helmtest"
	"aicr.run/pkg/mirror"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
)

// TestMirrorListAndBOMChooseTheSameEntries checks that aicr mirror list lists
// the container images of a deployment and the launched images of the
// manifests entries the BOM chooses for it, as the anchoring test chooses them
// for a leaf recipe and, for a deployment with the component's values.yaml, as
// the BOM survey does.
func TestMirrorListAndBOMChooseTheSameEntries(t *testing.T) {
	const (
		operator = "components/op/manifests/operator.yaml"
		config   = "components/op/manifests/config.yaml"
		values   = "components/op/values.yaml"
	)
	files := map[string]string{
		"components/op/images.yaml": "component: op\nmanifests:\n" +
			"  - operatorImage: example.com/op/operator:v1\n" +
			"    launched: [{image: example.com/op/initc:v1, source: INIT_IMAGE env}]\n" +
			"  - operatorImage: example.com/op/operator:v2\n" +
			"    launched: [{image: example.com/op/initc:v2, source: INIT_IMAGE env}]\n",
		operator: "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: op\nspec:\n  template:\n    spec:\n" +
			"      containers:\n      - name: c\n        image: '{{ .Values.op.image }}'\n",
		config: "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: op\n",
		values: "image: example.com/op/operator:v2\n",
	}
	contents := map[string][]byte{}
	for p, data := range files {
		contents[p] = []byte(data)
	}
	dp := providertest.NewMap(contents)
	root := writeRecipeTree(t, files)
	c := component{Name: "op", Helm: helmCfg{DefaultNamespace: "op-system"}}
	d, _, err := loadDeclaredImages(root, "op")
	if err != nil {
		t.Fatalf("loadDeclaredImages() error = %v", err)
	}

	tests := []struct {
		name       string
		valuesFile string
		overrides  map[string]any
		manifest   string // the ref's manifest file, operator when empty
		want       []string
	}{
		{name: "deployment with the component's values.yaml", valuesFile: values,
			want: []string{"example.com/op/initc:v2", "example.com/op/operator:v2"}},
		{name: "deployment whose overrides choose the other operator",
			overrides: map[string]any{"image": "example.com/op/operator:v1"},
			want:      []string{"example.com/op/initc:v1", "example.com/op/operator:v1"}},
		{name: "deployment that runs no container", manifest: config, want: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ref := recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm, Namespace: "op-system",
				ValuesFile: tt.valuesFile, Overrides: tt.overrides, ManifestFiles: []string{cmp.Or(tt.manifest, operator)}}

			leaf := recipe.ResolvedLeaf{Entry: recipe.CatalogEntry{Name: "l"},
				Result: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{ref}}}
			pins, err := manifestPins(t.Context(), dp, root, &c, nil, []recipe.ResolvedLeaf{leaf}, "op")
			if err != nil {
				t.Fatalf("manifestPins() error = %v", err)
			}
			bomImages := sets.New[string]()
			for _, p := range pins {
				launched, launchedErr := d.LaunchedFor(bom.DeployedComponent{Type: kindManifest, ManifestImages: p.images})
				if launchedErr != nil {
					t.Fatalf("LaunchedFor() error = %v", launchedErr)
				}
				bomImages.Insert(p.images...)
				for _, i := range launched {
					bomImages.Insert(i.Image)
				}
			}

			rec := &recipe.RecipeResult{APIVersion: recipe.RecipeResultAPIVersion, ComponentRefs: []recipe.ComponentRef{ref}}
			rec.BindDataProvider(dp)
			list, err := mirror.NewLister(mirror.WithHelmRenderer(&helmtest.MockRenderer{})).Discover(t.Context(), rec)
			if err != nil {
				t.Fatalf("Discover() error = %v", err)
			}
			if got := sets.List(bomImages); !slices.Equal(got, tt.want) || !slices.Equal(list.Images, tt.want) {
				t.Errorf("images: BOM deployment %v, mirror list %v, want %v", got, list.Images, tt.want)
			}
			if tt.valuesFile != values {
				return
			}
			res, err := surveyComponent(t.Context(), root, c, &helmtest.MockRenderer{}, false, catalogDriverTargets{})
			if err != nil {
				t.Fatalf("surveyComponent() error = %v", err)
			}
			if !slices.Equal(res.Images, tt.want) {
				t.Errorf("images of the BOM survey = %v, want %v", res.Images, tt.want)
			}
		})
	}
}
