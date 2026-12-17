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

package chainsaw

import (
	"testing"
	"time"

	"aicr.run/pkg/recipe"
)

// TestOLMReadinessRequiresItsOwnCSV runs the committed network-operator-ocp-olm
// and nfd-ocp-olm fallback gates through the in-process evaluator. The bundler
// supplies an exact-CSV check for Manual pins. For these fallbacks, only the CSV OLM
// installed for the component's own package may satisfy a gate: a copied CSV,
// such as cert-manager's all-namespaces one, or another operator's CSV must
// not, while a pinned InstallPlan awaits approval (#3660).
func TestOLMReadinessRequiresItsOwnCSV(t *testing.T) {
	gates := []struct {
		component string
		namespace string
		pkg       string
		ownCSV    string
	}{
		{"network-operator-ocp-olm", "nvidia-network-operator", "nvidia-network-operator", "nvidia-network-operator.v26.7.1"},
		{"nfd-ocp-olm", "openshift-nfd", "nfd", "nfd.4.22.0-202611210521"},
	}
	for _, gate := range gates {
		provider := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
		data, err := provider.ReadFile(t.Context(), "components/"+gate.component+"/readiness.yaml")
		if err != nil {
			t.Fatalf("read %s readiness gate: %v", gate.component, err)
		}
		csv := func(name, phase string, labels map[string]any) map[string]any {
			metadata := map[string]any{"name": name, "namespace": gate.namespace}
			if labels != nil {
				metadata["labels"] = labels
			}
			return map[string]any{
				"apiVersion": "operators.coreos.com/v1alpha1",
				"kind":       "ClusterServiceVersion",
				"metadata":   metadata,
				"status":     map[string]any{"phase": phase},
			}
		}
		own := func(phase string) map[string]any {
			return csv(gate.ownCSV, phase, map[string]any{
				"olm.managed": "true",
				"operators.coreos.com/" + gate.pkg + "." + gate.namespace: "",
			})
		}
		copied := csv("cert-manager-operator.v1.20.1", "Succeeded",
			map[string]any{"olm.copiedFrom": "cert-manager-operator", "olm.managed": "true"})
		unrelated := csv("unrelated-operator.v1.0.0", "Succeeded",
			map[string]any{"operators.coreos.com/unrelated-operator." + gate.namespace: ""})
		ownNameOnly := csv(gate.ownCSV, "Succeeded", map[string]any{"olm.managed": "true"})
		ownLabelOnly := csv("renamed-build.v9.9.9", "Succeeded",
			map[string]any{"operators.coreos.com/" + gate.pkg + "." + gate.namespace: ""})
		tests := []struct {
			name       string
			csvs       []map[string]any
			wantPassed bool
		}{
			{"no CSV", nil, false},
			{"only a copied Succeeded CSV", []map[string]any{copied}, false},
			{"only another operator's Succeeded CSV", []map[string]any{unrelated}, false},
			{"own CSV installing beside Succeeded others", []map[string]any{copied, unrelated, own("Installing")}, false},
			{"own CSV Succeeded", []map[string]any{own("Succeeded")}, true},
			{"own CSV Succeeded beside others", []map[string]any{copied, unrelated, own("Succeeded")}, true},
			{"own CSV name without the package label", []map[string]any{ownNameOnly}, false},
			{"package label on a CSV of another name", []map[string]any{ownLabelOnly}, true},
		}
		for _, tt := range tests {
			t.Run(gate.component+"/"+tt.name, func(t *testing.T) {
				fetcher := newFakeFetcher()
				fetcher.addList("operators.coreos.com/v1alpha1", "ClusterServiceVersion", gate.namespace, tt.csvs)
				result := runChainsawTestInProcess(
					t.Context(), gate.component, string(data), 100*time.Millisecond, fetcher)
				if result.Passed != tt.wantPassed {
					t.Errorf("Passed = %v, want %v (Error=%v Output=%s)",
						result.Passed, tt.wantPassed, result.Error, result.Output)
				}
			})
		}
	}
}
