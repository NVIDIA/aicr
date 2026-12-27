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
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"

	"aicr.run/pkg/manifest"
	"aicr.run/pkg/recipe"
)

// TestNodewrightServiceMonitor checks the ServiceMonitor NKTP ships for the
// nodewright manager (#3268): it renders by default in NKTP's namespace and
// selects only the namespaces AICR installs nodewright in, so a Service that
// copies its labels elsewhere cannot receive the scraper's token. It renders
// nothing when turned off, so a bundle still applies to a cluster without the
// ServiceMonitor CRD.
func TestNodewrightServiceMonitor(t *testing.T) {
	const component = "nktp"
	r := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{
		Name: component, ValuesFile: recipe.BaseValuesFile(component),
	}}}
	stock, err := r.GetValuesForComponent(component)
	if err != nil {
		t.Fatalf("values: %v", err)
	}
	tmpl, err := recipe.GetEmbeddedFS().ReadFile("components/" + component + "/manifests/nodewright-servicemonitor.yaml")
	if err != nil {
		t.Fatalf("read template: %v", err)
	}

	// The namespaces come from the registry and the os-talos mixin, so moving
	// nodewright without updating the monitor fails here.
	registry, err := recipe.GetComponentRegistry()
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	const nodewright = "nodewright-operator"
	config := registry.Get(nodewright)
	if config == nil {
		t.Fatalf("%s is not in the registry", nodewright)
	}
	wantNamespaces := []string{config.Helm.DefaultNamespace}
	mixinYAML, err := recipe.GetEmbeddedFS().ReadFile("mixins/os-talos.yaml")
	if err != nil {
		t.Fatalf("read os-talos mixin: %v", err)
	}
	var talos recipe.RecipeMixin
	if err := sigsyaml.Unmarshal(mixinYAML, &talos); err != nil {
		t.Fatalf("parse os-talos mixin: %v", err)
	}
	for _, ref := range talos.Spec.ComponentRefs {
		if ref.Name == nodewright {
			wantNamespaces = append(wantNamespaces, ref.Namespace)
		}
	}
	if len(wantNamespaces) != 2 {
		t.Fatalf("nodewright namespaces = %v, want the default and the os-talos one", wantNamespaces)
	}

	monitorValues := func(enabled bool) map[string]any {
		return map[string]any{"nodewrightServiceMonitor": map[string]any{"enabled": enabled}}
	}

	tests := []struct {
		name      string
		namespace string
		values    map[string]any
		want      bool
	}{
		{"stock values", "nktp", stock, true},
		{"talos namespace", "privileged-nktp", stock, true},
		{"disabled", "nktp", monitorValues(false), false},
		{"no values", "nktp", map[string]any{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := manifest.Render(tmpl, manifest.RenderInput{
				ComponentName: component,
				Namespace:     tt.namespace,
				ChartName:     "nktp",
				ChartVersion:  "0.5.0",
				Values:        tt.values,
			})
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			if got := strings.Contains(string(out), "kind: ServiceMonitor"); got != tt.want {
				t.Fatalf("ServiceMonitor rendered = %v, want %v:\n%s", got, tt.want, out)
			}
			if !tt.want {
				return
			}
			var doc struct {
				Metadata struct {
					Namespace string `json:"namespace"`
				} `json:"metadata"`
				Spec struct {
					NamespaceSelector struct {
						Any        bool     `json:"any"`
						MatchNames []string `json:"matchNames"`
					} `json:"namespaceSelector"`
					Endpoints []struct {
						Port   string `json:"port"`
						Scheme string `json:"scheme"`
					} `json:"endpoints"`
				} `json:"spec"`
			}
			if err := sigsyaml.Unmarshal(out, &doc); err != nil {
				t.Fatalf("rendered ServiceMonitor is not YAML: %v\n%s", err, out)
			}
			if doc.Metadata.Namespace != tt.namespace {
				t.Errorf("namespace = %q, want %q", doc.Metadata.Namespace, tt.namespace)
			}
			if doc.Spec.NamespaceSelector.Any {
				t.Error("namespaceSelector.any = true, want only nodewright's namespaces")
			}
			if got := doc.Spec.NamespaceSelector.MatchNames; !slices.Equal(got, wantNamespaces) {
				t.Errorf("namespaceSelector.matchNames = %v, want %v", got, wantNamespaces)
			}
			if len(doc.Spec.Endpoints) != 1 || doc.Spec.Endpoints[0].Port != "metrics" || doc.Spec.Endpoints[0].Scheme != "https" {
				t.Errorf("endpoints = %+v, want one https endpoint on port metrics", doc.Spec.Endpoints)
			}
		})
	}
}
