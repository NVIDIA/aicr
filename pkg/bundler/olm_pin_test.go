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
	"fmt"
	"strings"
	"testing"

	sigsyaml "sigs.k8s.io/yaml"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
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

// TestNFDOCPOLMStockValues checks that nfd-ocp-olm stays unpinned unless
// openshiftVersion is set, that each pinned build belongs to the OpenShift
// release it is listed under, and that the values leave installPlanApproval
// to the template (#3660).
func TestNFDOCPOLMStockValues(t *testing.T) {
	const component = "nfd-ocp-olm"
	r := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{
		Name: component, ValuesFile: recipe.BaseValuesFile(component),
	}}}
	values, err := r.GetValuesForComponent(component)
	if err != nil {
		t.Fatalf("values: %v", err)
	}
	if release := values["openshiftVersion"]; release != "" {
		t.Errorf("openshiftVersion = %#v, want empty so a stock bundle follows the channel", release)
	}
	sub, _ := values["subscription"].(map[string]any)
	if sub["name"] != "nfd" || sub["channel"] != "stable" {
		t.Errorf("subscription = %v/%v, want the package and channel the pins are for, nfd/stable", sub["name"], sub["channel"])
	}
	if approval, set := sub["installPlanApproval"]; set {
		t.Errorf("installPlanApproval = %v, want it unset so a pin makes it Manual", approval)
	}
	pins, _ := sub["pins"].(map[string]any)
	if len(pins) == 0 {
		t.Fatal("subscription.pins is empty")
	}
	for release, csv := range pins {
		if !strings.HasPrefix(fmt.Sprint(csv), "nfd."+release+".") {
			t.Errorf("pins[%q] = %v, want an nfd.%s.* build", release, csv, release)
		}
	}
}

// TestNFDOCPOLMPinnedManifests renders the nfd-ocp-olm Subscription and
// OperatorGroup. Neither may be a Helm hook. openshiftVersion selects the
// pinned build for that release under Manual approval, whether given as a
// string or as the number --set makes of it; an explicit startingCSV wins.
// A release with no pinned build, a number that only rounds to one, a
// boolean, a pin table that is not a map, or a package or channel the pins
// are not for, fails the render
// instead of leaving NFD unpinned or pinning another release. Without either, the
// Subscription follows its channel under Automatic approval as before.
func TestNFDOCPOLMPinnedManifests(t *testing.T) {
	const component = "nfd-ocp-olm"
	pins := map[string]any{"4.19": "nfd.4.19.0-1", "4.20": "nfd.4.20.0-2", "4.21": "nfd.4.21.0-3"}
	tests := []struct {
		name         string
		release      any
		pins         any
		pkg          string
		channel      string
		source       string
		startingCSV  string
		approval     string
		wantCSV      string
		wantApproval string
		wantErr      string
	}{
		{name: "unpinned", wantApproval: "Automatic"},
		{name: "release as an empty string", release: "", wantApproval: "Automatic"},
		{name: "release as a string", release: "4.20", wantCSV: "nfd.4.20.0-2", wantApproval: "Manual"},
		{name: "release as --set parses 4.20", release: 4.2, wantCSV: "nfd.4.20.0-2", wantApproval: "Manual"},
		{name: "release as --set parses 4.19", release: 4.19, wantCSV: "nfd.4.19.0-1", wantApproval: "Manual"},
		{name: "mirrored catalog keeps the pin", release: "4.21", source: "my-mirror", wantCSV: "nfd.4.21.0-3", wantApproval: "Manual"},
		{name: "explicit startingCSV wins", release: "4.20", startingCSV: "nfd.4.20.0-9", wantCSV: "nfd.4.20.0-9", wantApproval: "Manual"},
		{name: "explicit startingCSV alone", startingCSV: "nfd.4.20.0-9", wantCSV: "nfd.4.20.0-9", wantApproval: "Manual"},
		{name: "explicit Automatic with a pin", release: "4.20", approval: "Automatic", wantCSV: "nfd.4.20.0-2", wantApproval: "Automatic"},
		{name: "package override unpinned", pkg: "custom-nfd", wantApproval: "Automatic"},
		{name: "release with no pinned build", release: "4.18", wantErr: `no NFD build is pinned for openshiftVersion "4.18"; pinned releases: 4.19 4.20 4.21`},
		{name: "release as an integer", release: 4, wantErr: `no NFD build is pinned for openshiftVersion "4"`},
		{name: "release that rounds to a pinned one", release: 4.219, wantErr: "openshiftVersion 4.219 is not an OpenShift minor release"},
		{name: "release as false", release: false, wantErr: `no NFD build is pinned for openshiftVersion "false"`},
		{name: "release as true", release: true, wantErr: `no NFD build is pinned for openshiftVersion "true"`},
		{name: "release with a package override", release: "4.20", pkg: "custom-nfd", wantErr: "not package custom-nfd on channel stable"},
		{name: "release with a channel override", release: "4.20", channel: "4.20", wantErr: "not package nfd on channel 4.20"},
		{name: "pins that are not a map", release: "4.20", pins: "bad", wantErr: "subscription.pins must map OpenShift releases to CSVs, not bad"},
		{name: "pins that are not a map, unpinned", pins: "bad", wantApproval: "Automatic"},
	}
	for _, file := range []string{"subscription.yaml", "operatorgroup.yaml"} {
		path := "components/" + component + "/manifests/" + file
		tmpl, err := recipe.GetEmbeddedFS().ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		for _, tt := range tests {
			t.Run(file+"/"+tt.name, func(t *testing.T) {
				sub := map[string]any{
					"name": "nfd", "channel": "stable", "source": "redhat-operators",
					"sourceNamespace": "openshift-marketplace", "pins": pins,
				}
				if tt.pins != nil {
					sub["pins"] = tt.pins
				}
				for key, value := range map[string]string{
					"name": tt.pkg, "channel": tt.channel, "source": tt.source,
					"startingCSV": tt.startingCSV, "installPlanApproval": tt.approval,
				} {
					if value != "" {
						sub[key] = value
					}
				}
				values := map[string]any{
					"namespace":     "openshift-nfd",
					"subscription":  sub,
					"operatorGroup": map[string]any{"name": "nfd", "targetNamespaces": []any{"openshift-nfd"}},
				}
				if tt.release != nil {
					values["openshiftVersion"] = tt.release
				}
				out, err := manifest.Render(tmpl, manifest.RenderInput{
					ComponentName: component, Namespace: "openshift-nfd", Values: values,
				})
				if tt.wantErr != "" && file == "subscription.yaml" {
					errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
					return
				}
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
					t.Errorf("startingCSV = %#v (present %v), want %q:\n%s", got, present, tt.wantCSV, out)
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
