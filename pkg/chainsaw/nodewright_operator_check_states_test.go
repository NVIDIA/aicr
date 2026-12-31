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
	"context"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/recipe"
)

// TestNodewrightOperatorHealthCheckClusterStates runs the shipped health check
// against synthetic Deployment states.
func TestNodewrightOperatorHealthCheckClusterStates(t *testing.T) {
	t.Parallel()

	provider := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	data, err := provider.ReadFile(context.Background(), "checks/nodewright-operator/health-check.yaml")
	if err != nil {
		t.Fatalf("read health check: %v", err)
	}

	managerLabels := func() map[string]any {
		return map[string]any{"app.kubernetes.io/component": "manager", "control-plane": "controller-manager"}
	}
	deployment := func(name string, labels map[string]any, status map[string]any) map[string]any {
		return map[string]any{
			"apiVersion": "apps/v1",
			"kind":       "Deployment",
			"metadata":   map[string]any{"name": name, "namespace": "nodewright", "labels": labels},
			"status":     status,
		}
	}
	available := map[string]any{"availableReplicas": 2}

	tests := []struct {
		name        string
		deployments []map[string]any
		wantPass    bool
		wantOutput  string
	}{
		{
			name:        "one available Deployment passes under any name",
			deployments: []map[string]any{deployment("skyhook-operator-controller-manager", managerLabels(), available)},
			wantPass:    true,
		},
		{
			name: "an unlabeled Deployment that is not available is ignored",
			deployments: []map[string]any{
				deployment("nodewright-controller-manager", managerLabels(), available),
				deployment("other", map[string]any{"app": "other"}, map[string]any{}),
			},
			wantPass: true,
		},
		{
			name:        "no matching Deployment fails",
			deployments: []map[string]any{deployment("other", map[string]any{"app": "other"}, available)},
			wantOutput:  "no resources found",
		},
		{
			name: "an available Deployment does not hide a matching one with zero replicas",
			deployments: []map[string]any{
				deployment("nodewright-controller-manager", managerLabels(), available),
				deployment("skyhook-operator-controller-manager", managerLabels(), map[string]any{}),
			},
			wantOutput: "forbidden shape",
		},
		{
			name: "an available Deployment does not hide a matching one reporting zero available",
			deployments: []map[string]any{
				deployment("nodewright-controller-manager", managerLabels(), available),
				deployment("skyhook-operator-controller-manager", managerLabels(), map[string]any{"availableReplicas": 0}),
			},
			wantOutput: "forbidden shape",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fetcher := newNodewrightCRDFetcher()
			fetcher.addList("apps/v1", "Deployment", "nodewright", tt.deployments)
			fetcher.addList("v1", "Pod", "nodewright", nil)

			result := runChainsawTestInProcess(
				context.Background(), "nodewright-operator", string(data), 2*time.Second, fetcher,
			)
			if result.Passed != tt.wantPass {
				t.Fatalf("passed = %v, want %v (output: %s)", result.Passed, tt.wantPass, result.Output)
			}
			if !strings.Contains(result.Output, tt.wantOutput) {
				t.Fatalf("output = %q, want it to contain %q", result.Output, tt.wantOutput)
			}
		})
	}
}

// newNodewrightCRDFetcher returns a fetcher that serves the Established CRD the
// health check asserts first.
func newNodewrightCRDFetcher() *fakeFetcher {
	fetcher := newFakeFetcher()
	fetcher.addGet("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", "skyhooks.skyhook.nvidia.com", map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]any{"name": "skyhooks.skyhook.nvidia.com"},
		"status": map[string]any{
			"conditions": []map[string]any{{"type": "Established", "status": "True"}},
		},
	})
	return fetcher
}

// nodewrightOperatorChecks returns every shipped copy of the health check,
// keyed by the file it comes from: the registry check and each overlay or mixin
// that inlines its own.
func nodewrightOperatorChecks(t *testing.T) map[string]string {
	t.Helper()

	const checkFile = "checks/nodewright-operator/health-check.yaml"
	provider := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	data, err := provider.ReadFile(context.Background(), checkFile)
	if err != nil {
		t.Fatalf("read %s: %v", checkFile, err)
	}
	checks := map[string]string{checkFile: string(data)}

	inlined := 0
	collect := func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || filepath.Ext(path) != ".yaml" {
			return nil
		}
		data, readErr := provider.ReadFile(context.Background(), path)
		if readErr != nil {
			return readErr
		}
		var doc struct {
			Spec struct {
				ComponentRefs []struct {
					Name               string `yaml:"name"`
					HealthCheckAsserts string `yaml:"healthCheckAsserts"`
				} `yaml:"componentRefs"`
			} `yaml:"spec"`
		}
		if parseErr := yaml.Unmarshal(data, &doc); parseErr != nil {
			return parseErr
		}
		for _, ref := range doc.Spec.ComponentRefs {
			if ref.Name == "nodewright-operator" && ref.HealthCheckAsserts != "" {
				checks[path] = ref.HealthCheckAsserts
				inlined++
			}
		}
		return nil
	}
	for _, dir := range []string{"overlays", "mixins"} {
		if walkErr := provider.WalkDir(context.Background(), dir, collect); walkErr != nil {
			t.Fatalf("walk %s: %v", dir, walkErr)
		}
	}
	if inlined == 0 {
		t.Fatal("no overlay or mixin inlines the nodewright-operator health check; the walk is broken or can be removed")
	}
	return checks
}

// TestNodewrightOperatorHealthCheckPodStates runs every shipped copy of the
// health check against synthetic Pod states.
func TestNodewrightOperatorHealthCheckPodStates(t *testing.T) {
	t.Parallel()

	packageLabels := map[string]any{
		"nodewright.nvidia.com/name":    "tuning",
		"nodewright.nvidia.com/package": "nvidia-setup-full-0.10.0",
		"nodewright.nvidia.com/stage":   "apply",
	}
	managerLabels := map[string]any{
		"app.kubernetes.io/component": "manager", "control-plane": "controller-manager",
	}
	pod := func(name string, labels map[string]any, phase, initWaiting, waiting string) map[string]any {
		metadata := map[string]any{"name": name, "namespace": "nodewright"}
		if labels != nil {
			metadata["labels"] = labels
		}
		status := map[string]any{"phase": phase}
		if initWaiting != "" {
			status["initContainerStatuses"] = []any{
				map[string]any{"state": map[string]any{"waiting": map[string]any{"reason": initWaiting}}},
			}
		}
		if waiting != "" {
			status["containerStatuses"] = []any{
				map[string]any{"state": map[string]any{"waiting": map[string]any{"reason": waiting}}},
			}
		}
		return map[string]any{"apiVersion": "v1", "kind": "Pod", "metadata": metadata, "status": status}
	}
	manager := pod("skyhook-operator-controller-manager-0", managerLabels, "Running", "", "")

	tests := []struct {
		name       string
		pods       []map[string]any
		wantPass   bool
		wantOutput string
	}{
		{
			name: "a failed package attempt beside its successful retry passes",
			pods: []map[string]any{
				manager,
				pod("tuning-apply-first", packageLabels, "Failed", "", "PodInitializing"),
				pod("tuning-apply-retry", packageLabels, "Succeeded", "", ""),
			},
			wantPass: true,
		},
		{
			name: "a failed package attempt that kept an image pull reason passes",
			pods: []map[string]any{
				manager, pod("tuning-apply-first", packageLabels, "Failed", "ImagePullBackOff", "ImagePullBackOff"),
			},
			wantPass: true,
		},
		{
			name:       "a failed operator pod fails",
			pods:       []map[string]any{manager, pod("operator-failed", managerLabels, "Failed", "", "")},
			wantOutput: "operator-failed matches forbidden shape",
		},
		{
			name:       "a failed pod without labels fails",
			pods:       []map[string]any{manager, pod("unlabeled-failed", nil, "Failed", "", "")},
			wantOutput: "unlabeled-failed matches forbidden shape",
		},
		{
			name: "a failed package attempt does not hide a failed operator pod",
			pods: []map[string]any{
				pod("tuning-apply-first", packageLabels, "Failed", "", ""),
				pod("operator-failed", managerLabels, "Failed", "", ""),
			},
			wantOutput: "operator-failed matches forbidden shape",
		},
		{
			name:       "a pending package pod fails",
			pods:       []map[string]any{manager, pod("tuning-pending", packageLabels, "Pending", "", "")},
			wantOutput: "tuning-pending matches forbidden shape",
		},
		{
			name:       "an unknown package pod fails",
			pods:       []map[string]any{manager, pod("tuning-unknown", packageLabels, "Unknown", "", "")},
			wantOutput: "tuning-unknown matches forbidden shape",
		},
		{
			name:       "a running pod with a crash-looping container fails",
			pods:       []map[string]any{pod("operator-crash", managerLabels, "Running", "", "CrashLoopBackOff")},
			wantOutput: "operator-crash matches forbidden shape",
		},
		{
			name:       "a running package pod with a crash-looping init container fails",
			pods:       []map[string]any{manager, pod("tuning-crash", packageLabels, "Running", "CrashLoopBackOff", "")},
			wantOutput: "tuning-crash matches forbidden shape",
		},
		{
			name:       "a running package pod with a crash-looping main container fails",
			pods:       []map[string]any{manager, pod("tuning-crash-main", packageLabels, "Running", "", "CrashLoopBackOff")},
			wantOutput: "tuning-crash-main matches forbidden shape",
		},
	}

	for file, check := range nodewrightOperatorChecks(t) {
		for _, tt := range tests {
			t.Run(file+"/"+tt.name, func(t *testing.T) {
				t.Parallel()

				fetcher := newNodewrightCRDFetcher()
				fetcher.addList("apps/v1", "Deployment", "nodewright", []map[string]any{{
					"apiVersion": "apps/v1",
					"kind":       "Deployment",
					"metadata": map[string]any{
						"name": "skyhook-operator-controller-manager", "namespace": "nodewright", "labels": managerLabels,
					},
					"status": map[string]any{"availableReplicas": 1},
				}})
				fetcher.addList("v1", "Pod", "nodewright", tt.pods)

				result := runChainsawTestInProcess(
					context.Background(), "nodewright-operator", check, 2*time.Second, fetcher,
				)
				if result.Passed != tt.wantPass {
					t.Fatalf("passed = %v, want %v (output: %s)", result.Passed, tt.wantPass, result.Output)
				}
				if !strings.Contains(result.Output, tt.wantOutput) {
					t.Fatalf("output = %q, want it to contain %q", result.Output, tt.wantOutput)
				}
			})
		}
	}
}
