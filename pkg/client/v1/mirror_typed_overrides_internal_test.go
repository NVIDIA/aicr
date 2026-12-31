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

package aicr

import (
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
)

const typedOverrideManifest = "components/op/manifests/operator.yaml"

// typedOverrideRecipe returns a recipe whose component op, with no chart, runs
// the containers its values list, over a catalog of the given registry.yaml.
func typedOverrideRecipe(registry string) *RecipeResult {
	rec := newRecipeResultForBundleTest(nil, []recipe.ComponentRef{{
		Name:          "op",
		Type:          recipe.ComponentTypeHelm,
		Namespace:     "op-system",
		ManifestFiles: []string{typedOverrideManifest},
		Overrides:     map[string]any{"containers": []any{map[string]any{"name": "op", "image": "example.com/op/operator:1.0.0"}}},
	}}, nil)
	rec.internal.BindDataProvider(providertest.NewMap(map[string][]byte{
		"registry.yaml": []byte(registry),
		"components/op/images.yaml": []byte("component: op\nmanifests:\n  - operatorImage: example.com/op/operator:1.0.0\n" +
			"    launched: [{image: example.com/op/initc:1.0.0, source: INIT_IMAGE env}]\n"),
		typedOverrideManifest: []byte("apiVersion: v1\nkind: Pod\nmetadata:\n  name: op\nspec:\n" +
			"  containers: {{ .Values.op.containers | toYaml | nindent 4 }}\n"),
	}))
	return rec
}

// configMapRecipe returns a recipe that deploys a ConfigMap as component name
// and disables a component called off.
func configMapRecipe(name string) *RecipeResult {
	const manifest = "components/config/manifests/config.yaml"
	rec := newRecipeResultForBundleTest(nil, []recipe.ComponentRef{
		{Name: name, Type: recipe.ComponentTypeHelm, ManifestFiles: []string{manifest}},
		{Name: "off", Type: recipe.ComponentTypeHelm, Overrides: map[string]any{"enabled": false}},
	}, nil)
	rec.internal.BindDataProvider(providertest.NewMap(map[string][]byte{
		"registry.yaml": []byte(providertest.EmptyRegistryYAML),
		manifest:        []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: config\n"),
	}))
	return rec
}

func TestMirrorInventoryTypedOverrides(t *testing.T) {
	tests := []struct {
		name     string
		registry string
		profile  *recipe.SelectedProfile
		wantCode errors.ErrorCode
		wantMsg  string
	}{
		{name: "a list replaces the images it named", registry: providertest.EmptyRegistryYAML},
		{name: "a registry that does not load", registry: "components: [",
			wantCode: errors.ErrCodeInternal, wantMsg: "failed to parse registry.yaml"},
		{name: "a path the selected profile owns", registry: providertest.EmptyRegistryYAML,
			profile: &recipe.SelectedProfile{Name: "stack", Value: "default",
				OwnedPaths: map[string][]string{"op": {"containers"}}},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "profile-owned path op.containers diverged"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := typedOverrideRecipe(tt.registry)
			if tt.profile != nil {
				rec.internal.APIVersion = recipe.RecipeProfileAPIVersion
				rec.internal.Metadata.SelectedProfile = tt.profile
			}
			got, err := newClientForBundleTest(t).MirrorInventory(t.Context(), rec, WithMirrorTypedValueOverrides(
				[]MirrorTypedValueOverride{{Component: "op", Path: "containers",
					Value: []any{map[string]any{"name": "op", "image": "example.com/mine/operator:2.0.0"}}}}))
			if tt.wantMsg != "" {
				errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("MirrorInventory() error = %v", err)
			}
			if want := []string{"example.com/mine/operator:2.0.0"}; !slices.Equal(got.Images, want) {
				t.Errorf("images = %v, want %v", got.Images, want)
			}
			if w := got.Components[0].Warnings; len(w) != 1 || !strings.Contains(w[0], "no entry for an operator image") {
				t.Errorf("warnings = %q, want one that the images the operator launches are unknown", w)
			}
		})
	}
}

// TestMirrorInventoryAnnouncesTypedEarlierTunedAccelerator checks the notice for
// a typed override, under a component no scalar override names and over a scalar
// one on the same path.
func TestMirrorInventoryAnnouncesTypedEarlierTunedAccelerator(t *testing.T) {
	const component, path = "nodewright-customizations", "accelerator"
	earlier, current := "vr200", "vera-rubin-nvl72"
	rec := configMapRecipe(component)
	tests := []struct {
		name   string
		scalar string
		typed  []any
		want   int
	}{
		{"alone", "", []any{earlier}, 1},
		{"over a scalar override", current, []any{earlier}, 1},
		{"replaced by a later null", "", []any{earlier, nil}, 0},
		{"null over a scalar override", earlier, []any{nil}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var scalar []MirrorValueOverride
			if tt.scalar != "" {
				scalar = []MirrorValueOverride{{Component: component, Path: path, Value: &tt.scalar}}
			}
			var typed []MirrorTypedValueOverride
			for _, value := range tt.typed {
				typed = append(typed, MirrorTypedValueOverride{Component: component, Path: path, Value: value})
			}
			notices, _ := captureOutputNotices(t)
			_, err := newClientForBundleTest(t).MirrorInventory(t.Context(), rec,
				WithMirrorValueOverrides(scalar), WithMirrorTypedValueOverrides(typed))
			if err != nil {
				t.Fatalf("MirrorInventory() error = %v", err)
			}
			if len(*notices) != tt.want {
				t.Fatalf("notices = %+v, want %d", *notices, tt.want)
			}
			if tt.want > 0 && !strings.Contains((*notices)[0].Message(), current) {
				t.Errorf("notice = %q, want one that names the replacement", (*notices)[0].Message())
			}
		})
	}
}

func TestMirrorInventoryRejectsOverride(t *testing.T) {
	rec := configMapRecipe("op")
	value, disabled := "b", "false"
	scalar := func(component string) []MirrorValueOverride {
		return []MirrorValueOverride{{Component: component, Path: "a", Value: &value}}
	}
	typed := func(component, path string) []MirrorTypedValueOverride {
		return []MirrorTypedValueOverride{{Component: component, Path: path, Value: value}}
	}
	remove := MirrorValueOverride{Component: "op", Path: "enabled", Value: &disabled}
	const (
		remedy     = "Drop the override, or keep the component in the image list"
		undeclared = `unknown component "typo"; recipe declares: op, off`
		byRecipe   = `component "off" is not in the generated image list because the recipe disables it. ` + remedy
		byOverride = `component "op" is not in the generated image list because an enabled=false value override removed it. ` + remedy
	)
	for name, tt := range map[string]struct {
		scalar  []MirrorValueOverride
		typed   []MirrorTypedValueOverride
		wantMsg string
	}{
		"typed enabled":                        {typed: typed("op", "enabled"), wantMsg: "must be set with WithMirrorValueOverrides"},
		"undeclared component":                 {scalar: scalar("typo"), wantMsg: undeclared},
		"undeclared component, typed":          {typed: typed("typo", "a"), wantMsg: undeclared},
		"component the recipe disables":        {scalar: scalar("off"), wantMsg: byRecipe},
		"component the recipe disables, typed": {typed: typed("off", "a"), wantMsg: byRecipe},
		"component an override removes":        {scalar: append(scalar("op"), remove), wantMsg: byOverride},
		"component an override removes, typed": {scalar: []MirrorValueOverride{remove}, typed: typed("op", "a"), wantMsg: byOverride},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := newClientForBundleTest(t).MirrorInventory(t.Context(), rec,
				WithMirrorValueOverrides(tt.scalar), WithMirrorTypedValueOverrides(tt.typed))
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
		})
	}
}
