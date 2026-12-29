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
	"os"
	"path/filepath"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/recipe"
)

// TestGenericGB300NicClusterPolicyTakesAcceleratedTolerations bundles the
// generic GB300 leaf and reads the rendered NicClusterPolicy. A keyed
// accelerated toleration is added to the fabric DaemonSets' tolerations. The
// flag's tolerate-all default, an explicit wildcard and the system toleration
// flag leave the policy's lists alone, and a --set-json on the list is final.
// The cases with no accelerated tolerations, and the one equal to a recipe
// entry, are SDK shapes: the CLI always supplies the flag's default and
// requires an effect on a keyed toleration.
func TestGenericGB300NicClusterPolicyTakesAcceleratedTolerations(t *testing.T) {
	ctx := t.Context()
	leaves, err := recipe.ResolveLeaves(ctx, recipe.ResolveLeavesOptions{
		Version: "nic-cluster-policy-scheduling-test",
		Filter: &recipe.Criteria{
			Service:     recipe.CriteriaServiceGeneric,
			Accelerator: recipe.CriteriaAcceleratorGB300,
			OS:          recipe.CriteriaOSUbuntu,
			Intent:      recipe.CriteriaIntentTraining,
		},
	})
	if err != nil {
		t.Fatalf("ResolveLeaves: %v", err)
	}
	var resolved []*recipe.RecipeResult
	for _, leaf := range leaves {
		if leaf.Err == nil && leaf.Result != nil {
			resolved = append(resolved, leaf.Result)
		}
	}
	if len(resolved) != 1 {
		t.Fatalf("resolved %d generic GB300 ubuntu training leaves among %d, want exactly 1", len(resolved), len(leaves))
	}
	stock := resolved[0]
	gpu := corev1.Toleration{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists}
	critical := corev1.Toleration{Key: "CriticalAddonsOnly", Operator: corev1.TolerationOpExists}
	all := corev1.Toleration{Operator: corev1.TolerationOpExists}
	fleet := corev1.Toleration{Key: "fleet/group", Operator: corev1.TolerationOpEqual, Value: "x", Effect: corev1.TaintEffectNoExecute}
	gpuNoSchedule := corev1.Toleration{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpEqual, Value: "present", Effect: corev1.TaintEffectNoSchedule}
	dedicated := corev1.Toleration{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "system", Effect: corev1.TaintEffectNoSchedule}

	tests := []struct {
		name            string
		options         []config.Option
		wantTolerations []corev1.Toleration
	}{
		{
			name:            "the flag's default leaves the list alone",
			options:         []config.Option{config.WithAcceleratedNodeTolerations([]corev1.Toleration{all})},
			wantTolerations: []corev1.Toleration{gpu, critical},
		},
		{
			name:            "a wildcard beside a keyed toleration is not added",
			options:         []config.Option{config.WithAcceleratedNodeTolerations([]corev1.Toleration{all, fleet})},
			wantTolerations: []corev1.Toleration{gpu, critical, fleet},
		},
		{
			name:            "explicit flag",
			options:         []config.Option{config.WithAcceleratedNodeTolerations([]corev1.Toleration{fleet})},
			wantTolerations: []corev1.Toleration{gpu, critical, fleet},
		},
		{
			name:            "toleration equal to a recipe entry is not repeated",
			options:         []config.Option{config.WithAcceleratedNodeTolerations([]corev1.Toleration{gpu, fleet})},
			wantTolerations: []corev1.Toleration{gpu, critical, fleet},
		},
		{
			name:            "flag naming a taint the recipe already tolerates",
			options:         []config.Option{config.WithAcceleratedNodeTolerations([]corev1.Toleration{gpuNoSchedule, fleet})},
			wantTolerations: []corev1.Toleration{gpu, critical, fleet},
		},
		{
			name: "an empty --set-json list leaves the list out",
			options: []config.Option{
				config.WithAcceleratedNodeTolerations([]corev1.Toleration{fleet}),
				config.WithValueOverridesTypedPaths([]config.TypedComponentPath{{
					Component: "networkoperator",
					Path:      "nicClusterPolicy.tolerations",
					Value:     []any{},
				}}),
			},
		},
		{
			name:            "system flag only",
			options:         []config.Option{config.WithSystemNodeTolerations([]corev1.Toleration{dedicated})},
			wantTolerations: []corev1.Toleration{gpu, critical},
		},
		{
			name:            "no tolerations supplied",
			wantTolerations: []corev1.Toleration{gpu, critical},
		},
		{
			name: "a --dynamic list is left for install time",
			options: []config.Option{
				config.WithAcceleratedNodeTolerations([]corev1.Toleration{fleet}),
				config.WithDynamicValues(map[string][]string{"networkoperator": {"nicClusterPolicy.tolerations"}}),
			},
			wantTolerations: []corev1.Toleration{gpu, critical},
		},
		{
			name: "a --set-json list is final",
			options: []config.Option{
				config.WithAcceleratedNodeTolerations([]corev1.Toleration{fleet}),
				config.WithValueOverridesTypedPaths([]config.TypedComponentPath{{
					Component: "networkoperator",
					Path:      "nicClusterPolicy.tolerations",
					Value:     []any{map[string]any{"key": "nvidia.com/gpu", "operator": "Exists"}},
				}}),
			},
			wantTolerations: []corev1.Toleration{gpu},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			options := append([]config.Option{
				config.WithDeployer(config.DeployerHelm),
				config.WithDeterministic(true),
				config.WithEstimatedNodeCount(3),
			}, tt.options...)
			b, err := New(WithConfig(config.NewConfig(options...)))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			outputDir := t.TempDir()
			if _, err = b.Make(ctx, stock, outputDir); err != nil {
				t.Fatalf("Make: %v", err)
			}
			matches, err := filepath.Glob(filepath.Join(outputDir, "*-network-operator-post", "templates", "nic-cluster-policy-generic-gb300.yaml"))
			if err != nil || len(matches) != 1 {
				t.Fatalf("rendered NicClusterPolicy: matches=%v err=%v", matches, err)
			}
			raw, err := os.ReadFile(matches[0])
			if err != nil {
				t.Fatalf("read policy: %v", err)
			}
			var policy struct {
				Spec struct {
					Tolerations           []corev1.Toleration `json:"tolerations"`
					DeploymentTolerations []corev1.Toleration `json:"deploymentTolerations"`
				} `json:"spec"`
			}
			if err := yaml.Unmarshal(raw, &policy); err != nil {
				t.Fatalf("unmarshal policy: %v\n%s", err, raw)
			}
			if !reflect.DeepEqual(policy.Spec.Tolerations, tt.wantTolerations) {
				t.Errorf("spec.tolerations = %+v, want %+v", policy.Spec.Tolerations, tt.wantTolerations)
			}
			if want := []corev1.Toleration{critical}; !reflect.DeepEqual(policy.Spec.DeploymentTolerations, want) {
				t.Errorf("spec.deploymentTolerations = %+v, want %+v", policy.Spec.DeploymentTolerations, want)
			}
		})
	}
}
