// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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

package aicr_test

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	aicr "aicr.run/pkg/client/v1"
	k8scollector "aicr.run/pkg/collector/k8s"
	"aicr.run/pkg/measurement"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/snapshotter"
)

// mistralSnapshot builds a Mistral GB300 Ubuntu snapshot whose GPU stack
// readings are the given ones.
func mistralSnapshot(installedBy string, gpuStackUp bool) *aicr.Snapshot {
	policy := measurement.NewSubtypeBuilder("policy").
		SetString(k8scollector.PolicyKeyInstalledBy, installedBy)
	if gpuStackUp {
		policy = policy.SetString("devicePlugin.enabled", "true")
	}
	return aicr.WrapSnapshot(&snapshotter.Snapshot{
		Measurements: []*measurement.Measurement{
			measurement.NewMeasurement(measurement.TypeK8s).
				WithSubtypeBuilder(measurement.NewSubtypeBuilder("server").SetString("version", "v1.35.3")).
				WithSubtypeBuilder(policy).
				Build(),
			measurement.NewMeasurement(measurement.TypeGPU).
				WithSubtypeBuilder(
					measurement.NewSubtypeBuilder("hardware").
						SetBool("gpu-present", true).
						SetInt("gpu-count", 4).
						SetBool("driver-loaded", gpuStackUp),
				).
				Build(),
			measurement.NewMeasurement(measurement.TypeOS).
				WithSubtypeBuilder(
					measurement.NewSubtypeBuilder("release").
						SetString("ID", "ubuntu").
						SetString("VERSION_ID", "24.04"),
				).
				WithSubtypeBuilder(
					measurement.NewSubtypeBuilder("sysctl").
						SetString("/proc/sys/kernel/osrelease", "6.8.0-1040-nvidia-64k"),
				).
				Build(),
		},
	})
}

// TestResolveRecipeFromSnapshot_MistralGPUStack fails when a gpuStack value
// qualifies against the wrong installer, when operator-managed resolves
// without the label that makes its own ClusterPolicy read as AICR's, or when
// a mistral-managed resolve draws a GPU Operator driver warning.
func TestResolveRecipeFromSnapshot_MistralGPUStack(t *testing.T) {
	tests := []struct {
		name        string
		profile     string
		installedBy string
		gpuStackUp  bool
		wantErr     string
	}{
		{name: "mistral-managed over Mistral's GPU Operator",
			installedBy: k8scollector.InstalledByForeign, gpuStackUp: true},
		{name: "mistral-managed over AICR's GPU Operator",
			installedBy: k8scollector.InstalledByAICR, gpuStackUp: true, wantErr: "K8s.policy.installedBy"},
		{name: "operator-managed on a fresh cluster",
			profile: "gpuStack=operator-managed", installedBy: k8scollector.InstalledByNone},
		{name: "operator-managed after AICR installs",
			profile: "gpuStack=operator-managed", installedBy: k8scollector.InstalledByAICR, gpuStackUp: true},
		{name: "operator-managed over Mistral's GPU Operator",
			profile: "gpuStack=operator-managed", installedBy: k8scollector.InstalledByForeign, gpuStackUp: true,
			wantErr: "K8s.policy.installedBy"},
		{name: "operator-managed without a ClusterPolicy listing",
			profile: "gpuStack=operator-managed", installedBy: k8scollector.InstalledByUnknown,
			wantErr: "K8s.policy.installedBy"},
	}

	previousLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))

			c, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			t.Cleanup(func() { _ = c.Close() })
			crit, err := recipe.BuildCriteriaWithRegistry(nil,
				recipe.WithServiceRegistry("mistral"),
				recipe.WithAcceleratorRegistry("gb300"),
				recipe.WithOSRegistry("ubuntu"),
				recipe.WithIntentRegistry("training"),
			)
			if err != nil {
				t.Fatalf("BuildCriteria: %v", err)
			}

			rec, err := c.ResolveRecipeFromSnapshotWithProfile(t.Context(), aicr.WrapCriteria(crit),
				mistralSnapshot(tt.installedBy, tt.gpuStackUp), tt.profile)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("resolve error = %v, want rejection naming %s", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolve rejected: %v", err)
			}

			ref := rec.Resolved().GetComponentRef("gpu-operator")
			if ref == nil {
				t.Fatal("gpu-operator missing from the resolved recipe")
			}
			if tt.profile == "" {
				if ref.IsEnabled() {
					t.Error("mistral-managed deploys gpu-operator")
				}
				if strings.Contains(logs.String(), "gpu-operator driver") {
					t.Errorf("unexpected GPU Operator driver warning: %s", logs.String())
				}
				return
			}
			operator, _ := ref.Overrides["operator"].(map[string]any)
			labels, _ := operator["labels"].(map[string]any)
			if got := labels[k8scollector.InstalledByLabel]; got != k8scollector.InstalledByAICR {
				t.Errorf("operator.labels[%s] = %v, want %s", k8scollector.InstalledByLabel, got, k8scollector.InstalledByAICR)
			}
		})
	}
}
