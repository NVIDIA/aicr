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

package bundler

import (
	"slices"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"

	"aicr.run/pkg/manifest"
	"aicr.run/pkg/recipe"
)

// TestNetworkOperatorOCPOLM checks the Network Operator's OLM component
// (#4155): it subscribes to the package and channel the certified catalog
// offers, and its OperatorGroup always targets a namespace, by default the
// component's own, since the operator does not support AllNamespaces.
func TestNetworkOperatorOCPOLM(t *testing.T) {
	const component = "network-operator-ocp-olm"
	r := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{
		Name: component, ValuesFile: recipe.BaseValuesFile(component),
	}}}
	stock, err := r.GetValuesForComponent(component)
	if err != nil {
		t.Fatalf("values: %v", err)
	}
	sub, _ := stock["subscription"].(map[string]any)
	if sub["name"] != "nvidia-network-operator" || sub["channel"] != "v26.7" {
		t.Errorf("subscription package/channel = %v/%v, want nvidia-network-operator/v26.7", sub["name"], sub["channel"])
	}

	tmpl, err := recipe.GetEmbeddedFS().ReadFile("components/" + component + "/manifests/operatorgroup.yaml")
	if err != nil {
		t.Fatalf("read template: %v", err)
	}
	tests := []struct {
		name      string
		namespace string
		targets   []any
		want      []string
	}{
		{"stock", "nvidia-network-operator", []any{}, []string{"nvidia-network-operator"}},
		{"namespace override", "network-review", []any{}, []string{"network-review"}},
		{"explicit targets", "network-review", []any{"team-a"}, []string{"team-a"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := manifest.Render(tmpl, manifest.RenderInput{
				ComponentName: component,
				Namespace:     tt.namespace,
				Values: map[string]any{
					"namespace":     tt.namespace,
					"operatorGroup": map[string]any{"name": "network-operator-group", "targetNamespaces": tt.targets},
				},
			})
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			var doc struct {
				Spec struct {
					TargetNamespaces []string `json:"targetNamespaces"`
				} `json:"spec"`
			}
			if err := sigsyaml.Unmarshal(out, &doc); err != nil {
				t.Fatalf("rendered OperatorGroup is not YAML: %v\n%s", err, out)
			}
			if !slices.Equal(doc.Spec.TargetNamespaces, tt.want) {
				t.Errorf("targetNamespaces = %v, want %v:\n%s", doc.Spec.TargetNamespaces, tt.want, out)
			}
		})
	}
}
