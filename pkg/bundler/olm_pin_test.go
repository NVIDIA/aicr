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
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"

	"aicr.run/pkg/manifest"
	"aicr.run/pkg/recipe"
)

// pinnedOLMComponents are the OLM components whose stock values pin a CSV
// (#3660).
var pinnedOLMComponents = []string{"gpu-operator-ocp-olm", "cert-manager-ocp-olm", "network-operator-ocp-olm"}

// TestOLMPinnedStockValues checks that each pinned component's stock pin is
// for its stock package, channel and catalog, and that the values leave
// installPlanApproval to the template, which makes it Manual for the pin.
func TestOLMPinnedStockValues(t *testing.T) {
	for _, component := range pinnedOLMComponents {
		t.Run(component, func(t *testing.T) {
			r := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{
				Name: component, ValuesFile: recipe.BaseValuesFile(component),
			}}}
			values, err := r.GetValuesForComponent(component)
			if err != nil {
				t.Fatalf("values: %v", err)
			}
			sub, _ := values["subscription"].(map[string]any)
			pin, _ := sub["pin"].(map[string]any)
			for pinKey, subKey := range map[string]string{
				"package": "name", "channel": "channel", "source": "source", "sourceNamespace": "sourceNamespace",
			} {
				if pin[pinKey] != sub[subKey] {
					t.Errorf("pin.%s = %v, want the stock %s %v", pinKey, pin[pinKey], subKey, sub[subKey])
				}
			}
			if csv, _ := pin["csv"].(string); !strings.Contains(csv, ".v") {
				t.Errorf("pin.csv = %q, want a CSV name such as operator.v1.2.3", csv)
			}
			if approval, set := sub["installPlanApproval"]; set {
				t.Errorf("installPlanApproval = %v, want it unset so the pin makes it Manual", approval)
			}
		})
	}
}

// TestOLMPinnedManifests renders the pinned components' Subscription and
// OperatorGroup. Neither may be a Helm hook: Flux deletes and re-creates
// hooks on every upgrade, and OLM fails to resolve a re-created Subscription
// for a CSV held behind its channel head. The Subscription requests an
// explicit startingCSV, otherwise the stock pin while its package, channel
// and catalog are the pin's, as a string. Approval is the explicit value,
// otherwise Manual with a pin and Automatic without, so overriding the
// package, channel or catalog alone behaves as before pinning. Under Manual approval
// it asks Argo CD to skip its health, which a held upgrade keeps Progressing.
func TestOLMPinnedManifests(t *testing.T) {
	const pin = "operator.v1.2.3"
	const stockNamespace = "openshift-marketplace"
	tests := []struct {
		name            string
		pkg             string
		channel         string
		source          string
		sourceNamespace string
		startingCSV     string
		approval        string
		wantCSV         string
		wantApproval    string
	}{
		{"stock pin", "operator", "stable", "catalog", stockNamespace, "", "", pin, "Manual"},
		{"channel override", "operator", "v25.10", "catalog", stockNamespace, "", "", "", "Automatic"},
		{"package override", "custom-operator", "stable", "catalog", stockNamespace, "", "", "", "Automatic"},
		{"catalog override", "operator", "stable", "my-mirror", stockNamespace, "", "", "", "Automatic"},
		{"catalog namespace override", "operator", "stable", "catalog", "my-catalogs", "", "", "", "Automatic"},
		{"explicit pin", "operator", "v25.10", "catalog", stockNamespace, "operator.v25.10.1", "", "operator.v25.10.1", "Manual"},
		{"explicit pin on the stock channel", "operator", "stable", "catalog", stockNamespace, "operator.v1.2.4", "", "operator.v1.2.4", "Manual"},
		{"numeric-looking pin", "operator", "v25.10", "catalog", stockNamespace, "123", "", "123", "Manual"},
		{"explicit Manual without a pin", "operator", "v25.10", "catalog", stockNamespace, "", "Manual", "", "Manual"},
		{"explicit Automatic with the pin", "operator", "stable", "catalog", stockNamespace, "", "Automatic", pin, "Automatic"},
	}
	for _, component := range pinnedOLMComponents {
		for _, file := range []string{"subscription.yaml", "operatorgroup.yaml"} {
			path := "components/" + component + "/manifests/" + file
			tmpl, err := recipe.GetEmbeddedFS().ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			for _, tt := range tests {
				t.Run(component+"/"+file+"/"+tt.name, func(t *testing.T) {
					sub := map[string]any{
						"name": tt.pkg, "channel": tt.channel, "source": tt.source,
						"sourceNamespace": tt.sourceNamespace,
						"pin": map[string]any{
							"package": "operator", "channel": "stable", "source": "catalog",
							"sourceNamespace": stockNamespace, "csv": pin,
						},
					}
					if tt.startingCSV != "" {
						sub["startingCSV"] = tt.startingCSV
					}
					if tt.approval != "" {
						sub["installPlanApproval"] = tt.approval
					}
					out, err := manifest.Render(tmpl, manifest.RenderInput{
						ComponentName: component,
						Namespace:     "operators",
						Values: map[string]any{
							"namespace":     "operators",
							"subscription":  sub,
							"operatorGroup": map[string]any{"name": "operators", "targetNamespaces": []any{"operators"}},
						},
					})
					if err != nil {
						t.Fatalf("render %s: %v", path, err)
					}
					var doc map[string]any
					if err := sigsyaml.Unmarshal(out, &doc); err != nil {
						t.Fatalf("rendered %s is not YAML: %v\n%s", path, err, out)
					}
					metadata, _ := doc["metadata"].(map[string]any)
					annotations, _ := metadata["annotations"].(map[string]any)
					if _, hook := annotations["helm.sh/hook"]; hook {
						t.Errorf("%s is a Helm hook:\n%s", path, out)
					}
					if file != "subscription.yaml" {
						return
					}
					spec, _ := doc["spec"].(map[string]any)
					got, present := spec["startingCSV"]
					switch {
					case tt.wantCSV == "" && present:
						t.Errorf("startingCSV = %#v, want none:\n%s", got, out)
					case tt.wantCSV != "" && got != tt.wantCSV:
						t.Errorf("startingCSV = %#v (present %v), want the string %q:\n%s", got, present, tt.wantCSV, out)
					}
					if spec["installPlanApproval"] != tt.wantApproval {
						t.Errorf("installPlanApproval = %v, want %s:\n%s", spec["installPlanApproval"], tt.wantApproval, out)
					}
					_, ignore := annotations["argocd.argoproj.io/ignore-healthcheck"]
					if want := tt.wantApproval == "Manual"; ignore != want {
						t.Errorf("ignore-healthcheck present = %v, want %v:\n%s", ignore, want, out)
					}
				})
			}
		}
	}
}
