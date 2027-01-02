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

package mirror

import (
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/recipe"
)

func TestDiscover_InstallTimePaths(t *testing.T) {
	const (
		agent    = "example.com/op/agent:1.0.0"
		initc    = "registry.internal/op/initc:1.0.0"
		rendered = "example.com/op/rendered:1.0.0"
		manifest = "registry.internal/op/manifest:1.0.0"
		path     = "components/op/manifests/pod.yaml"
	)
	tests := []struct {
		name  string
		paths map[string][]string
		want  []string
	}{
		{"a gate lists its image", map[string][]string{"op": {"agent.enabled"}}, []string{agent, rendered, initc, manifest}},
		{"a path above a gate lists its image", map[string][]string{"op": {"agent"}}, []string{agent, rendered, initc, manifest}},
		{"a gate of another component", map[string][]string{"other": {"agent.enabled"}}, []string{rendered, initc, manifest}},
		{"a path that is no gate still renders with its value", map[string][]string{"op": {"initRegistry"}},
			[]string{rendered, initc, manifest}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ref := declaredHelmRef("oci://example.com/charts", "1.0.0")
			ref.Overrides = map[string]any{"initRegistry": "registry.internal", "agent": map[string]any{"enabled": false}}
			ref.ManifestFiles = []string{path}
			rec := &recipe.RecipeResult{APIVersion: recipe.RecipeResultAPIVersion, ComponentRefs: []recipe.ComponentRef{ref}}
			rec.BindDataProvider(&inMemoryDataProvider{files: map[string][]byte{
				declaredPath: []byte(strings.Replace(gatedFixture, "image: example.com/op/initc:1.0.0\n",
					"image: example.com/op/initc:1.0.0\n        template: '"+initcTemplate+"'\n", 1)),
				path: []byte("apiVersion: v1\nkind: Pod\nmetadata: {name: op}\nspec:\n  containers:\n" +
					"    - {name: op, image: '{{ .Values.op.initRegistry }}/op/manifest:1.0.0'}\n"),
			}})

			got, err := NewLister(WithHelmRenderer(valuesRenderer{}), WithInstallTimePaths(tt.paths)).Discover(t.Context(), rec)
			if err != nil {
				t.Fatalf("Discover() error = %v", err)
			}
			if !slices.Equal(got.Images, tt.want) {
				t.Errorf("images = %v, want %v", got.Images, tt.want)
			}
			if w := got.Components[0].Warnings; len(w) != 0 {
				t.Errorf("warnings = %q, want none", w)
			}
		})
	}
}
