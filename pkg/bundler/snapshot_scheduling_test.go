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
	"maps"
	"slices"
	"testing"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/component"

	corev1 "k8s.io/api/core/v1"
)

// TestApplyNodeSchedulingOverrides_SnapshotAgentFollowsAcceleratedSelector
// pins where --accelerated-node-selector lands for snapshot: on the privileged
// agent DaemonSet, so it stays inside the chosen GPU pool, and not on the
// operator. Without the flag the chart default (nvidia.com/gpu.present) stays.
func TestApplyNodeSchedulingOverrides_SnapshotAgentFollowsAcceleratedSelector(t *testing.T) {
	const agentPath = "daemonset.nodeSelector"
	chartDefault := map[string]string{"nvidia.com/gpu.present": "true"}
	pool := map[string]string{"nodeGroup": "gpu"}

	tests := []struct {
		name    string
		cfgOpts []config.Option
		want    map[string]string
	}{
		{name: "flag set", cfgOpts: []config.Option{config.WithAcceleratedNodeSelector(pool)}, want: pool},
		{name: "flag not set", want: chartDefault},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, err := New(WithConfig(config.NewConfig(tt.cfgOpts...)))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			values := map[string]any{
				"daemonset": map[string]any{"nodeSelector": map[string]any{"nvidia.com/gpu.present": "true"}},
			}

			b.applyNodeSchedulingOverrides("snapshot", values, nil, schedulingPathPolicy{})

			raw, ok := component.GetValueByPath(values, agentPath)
			if !ok {
				t.Fatalf("%s missing after scheduling overrides", agentPath)
			}
			got := map[string]string{}
			if m, isMap := raw.(map[string]any); isMap {
				for k, v := range m {
					s, _ := v.(string)
					got[k] = s
				}
			}
			if !maps.Equal(got, tt.want) {
				t.Errorf("%s = %v, want %v", agentPath, raw, tt.want)
			}
			if op, set := component.GetValueByPath(values, "operator.nodeSelector"); set {
				t.Errorf("operator.nodeSelector = %v; the accelerated selector must not reach the operator", op)
			}
		})
	}
}

// TestApplyNodeSchedulingOverrides_SnapshotSystemAndAcceleratedPaths pins the
// registry's scheduling paths for snapshot: the system selector and
// tolerations land on the operator, and the accelerated tolerations on the
// agent DaemonSet, each on its own side only.
func TestApplyNodeSchedulingOverrides_SnapshotSystemAndAcceleratedPaths(t *testing.T) {
	system := map[string]string{"nodeGroup": "system"}
	b, err := New(WithConfig(config.NewConfig(
		config.WithSystemNodeSelector(system),
		config.WithSystemNodeTolerations([]corev1.Toleration{{Key: "system-only", Operator: corev1.TolerationOpExists}}),
		config.WithAcceleratedNodeTolerations([]corev1.Toleration{{Key: "gpu-only", Operator: corev1.TolerationOpExists}}),
	)))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	values := map[string]any{}

	b.applyNodeSchedulingOverrides("snapshot", values, nil, schedulingPathPolicy{})

	raw, _ := component.GetValueByPath(values, "operator.nodeSelector")
	got := map[string]string{}
	if m, isMap := raw.(map[string]any); isMap {
		for k, v := range m {
			s, _ := v.(string)
			got[k] = s
		}
	}
	if !maps.Equal(got, system) {
		t.Errorf("operator.nodeSelector = %v, want %v", raw, system)
	}
	for path, want := range map[string][]string{
		"operator.tolerations":  {"system-only"},
		"daemonset.tolerations": {"gpu-only"},
	} {
		if keys := tolerationKeysAt(values, path); !slices.Equal(keys, want) {
			t.Errorf("%s keys = %v, want %v", path, keys, want)
		}
	}
	if sel, set := component.GetValueByPath(values, "daemonset.nodeSelector"); set {
		t.Errorf("daemonset.nodeSelector = %v; the system selector must not reach the agent", sel)
	}
}

// tolerationKeysAt returns the key of each toleration at path.
func tolerationKeysAt(values map[string]any, path string) []string {
	raw, ok := component.GetValueByPath(values, path)
	if !ok {
		return nil
	}
	var entries []map[string]any
	switch list := raw.(type) {
	case []map[string]any:
		entries = list
	case []any:
		for _, e := range list {
			if m, isMap := e.(map[string]any); isMap {
				entries = append(entries, m)
			}
		}
	}
	keys := make([]string, 0, len(entries))
	for _, e := range entries {
		k, _ := e["key"].(string)
		keys = append(keys, k)
	}
	return keys
}
