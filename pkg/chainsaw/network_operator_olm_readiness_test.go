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

// TestNetworkOperatorOLMReadinessRequiresItsOwnCSV runs the committed
// network-operator-ocp-olm gate through the in-process evaluator. Only the
// CSV OLM installed for the Network Operator's package may satisfy it: a
// copied CSV, such as cert-manager's all-namespaces one, or another
// operator's CSV must not, while the pinned InstallPlan awaits approval
// (#3660).
func TestNetworkOperatorOLMReadinessRequiresItsOwnCSV(t *testing.T) {
	const namespace = "nvidia-network-operator"
	provider := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	data, err := provider.ReadFile(t.Context(), "components/network-operator-ocp-olm/readiness.yaml")
	if err != nil {
		t.Fatalf("read readiness gate: %v", err)
	}
	csv := func(name, phase string, labels map[string]any) map[string]any {
		metadata := map[string]any{"name": name, "namespace": namespace}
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
		return csv("nvidia-network-operator.v26.7.1", phase, map[string]any{
			"olm.managed": "true",
			"operators.coreos.com/nvidia-network-operator.nvidia-network-operator": "",
		})
	}
	copied := csv("cert-manager-operator.v1.20.1", "Succeeded",
		map[string]any{"olm.copiedFrom": "cert-manager-operator", "olm.managed": "true"})
	unrelated := csv("unrelated-operator.v1.0.0", "Succeeded",
		map[string]any{"operators.coreos.com/unrelated-operator.nvidia-network-operator": ""})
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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fetcher := newFakeFetcher()
			fetcher.addList("operators.coreos.com/v1alpha1", "ClusterServiceVersion", namespace, tt.csvs)
			result := runChainsawTestInProcess(
				t.Context(), "network-operator-ocp-olm", string(data), 100*time.Millisecond, fetcher)
			if result.Passed != tt.wantPassed {
				t.Errorf("Passed = %v, want %v (Error=%v Output=%s)",
					result.Passed, tt.wantPassed, result.Error, result.Output)
			}
		})
	}
}
