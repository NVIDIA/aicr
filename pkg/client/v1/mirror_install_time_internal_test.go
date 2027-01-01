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
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
)

// TestMirrorInventoryInstallTimeGate runs without helm, so the inventory holds
// only the image that images.yaml declares.
func TestMirrorInventoryInstallTimeGate(t *testing.T) {
	const agent = "example.com/op/agent:1.0.0"
	tests := []struct {
		name      string
		registry  string
		component string
		value     *string
		want      []string
		wantMsg   string
	}{
		{name: "named by its registry alias", component: "operator", want: []string{agent},
			registry: "apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents:\n" +
				"  - {name: op, valueOverrideKeys: [operator]}\n"},
		{name: "named as the recipe names it, with no registry entry", component: "op",
			registry: providertest.EmptyRegistryYAML, want: []string{agent}},
		{name: "set to false", component: "op", registry: providertest.EmptyRegistryYAML, value: new("false")},
		{name: "a registry that does not load", component: "op", registry: "components: [",
			wantMsg: "failed to parse registry.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("PATH", t.TempDir())
			rec := newRecipeResultForBundleTest(nil, []recipe.ComponentRef{{
				Name: "op", Type: recipe.ComponentTypeHelm, Source: "oci://example.com/charts", Chart: "op", Version: "1.0.0",
				Overrides: map[string]any{"agent": map[string]any{"enabled": false}},
			}}, nil)
			rec.internal.BindDataProvider(providertest.NewMap(map[string][]byte{
				"registry.yaml": []byte(tt.registry),
				"components/op/images.yaml": []byte("component: op\ncharts:\n" +
					"  - {repository: oci://example.com/charts, chart: op, sourceVersion: 1.0.0,\n" +
					"     launched: [{image: " + agent + ", enabledBy: agent.enabled, source: AGENT_IMAGE env}]}\n"),
			}))

			got, err := newClientForBundleTest(t).MirrorInventory(t.Context(), rec, WithMirrorValueOverrides(
				[]MirrorValueOverride{{Component: tt.component, Path: "agent.enabled", Value: tt.value}}))
			if tt.wantMsg != "" {
				errorstest.WantError(t, err, errors.ErrCodeInternal, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("MirrorInventory() error = %v", err)
			}
			if !slices.Equal(got.Images, tt.want) {
				t.Errorf("images = %v, want %v", got.Images, tt.want)
			}
		})
	}
}
