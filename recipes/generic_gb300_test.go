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

// External test package: pkg/recipe imports this package for the embedded
// catalog FS.
package recipes_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/component"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/helm/helmtest"
	"aicr.run/pkg/manifest"
	"aicr.run/pkg/recipe"
)

// TestGenericGB300DevicePluginMOFEDStaysOff pins MOFED_ENABLED to an
// explicit "false" in the generic GB300 recipe's effective device-plugin
// env. The network-operator's device plugin owns RDMA injection on this
// bare-metal shape; MOFED_ENABLED on the GPU Operator's plugin would inject
// every host ibverbs device into GPU pods alongside it. An ABSENT key also
// fails: the GPU Operator infers an omitted MOFED_ENABLED to true when GDS
// enablement loads nvidia_fs, so only the explicit pin is fail-closed.
func TestGenericGB300DevicePluginMOFEDStaysOff(t *testing.T) {
	t.Parallel()

	criteria := &recipe.Criteria{
		Service:     recipe.CriteriaServiceGeneric,
		Accelerator: recipe.CriteriaAcceleratorGB300,
		OS:          recipe.CriteriaOSUbuntu,
		Intent:      recipe.CriteriaIntentTraining,
	}
	result, err := recipe.NewBuilder().BuildFromCriteriaWithProfile(t.Context(), criteria, "")
	if err != nil {
		t.Fatalf("BuildFromCriteriaWithProfile: %v", err)
	}

	for i := range result.ComponentRefs {
		ref := &result.ComponentRefs[i]
		if ref.Name != "gpu-operator" {
			continue
		}
		values, err := recipe.GetComponentValuesWithContext(t.Context(), nil, ref)
		if err != nil {
			t.Fatalf("resolve effective gpu-operator values: %v", err)
		}
		dp, _ := values["devicePlugin"].(map[string]any)
		env, _ := dp["env"].([]any)
		pinnedOff := false
		for _, e := range env {
			entry, _ := e.(map[string]any)
			if entry["name"] != "MOFED_ENABLED" {
				continue
			}
			if entry["value"] != "false" {
				t.Fatalf("gpu-operator devicePlugin.env sets MOFED_ENABLED=%v: the "+
					"network-operator's device plugin owns RDMA injection on generic "+
					"bare metal — keep it off", entry["value"])
			}
			pinnedOff = true
		}
		if !pinnedOff {
			t.Fatal("gpu-operator devicePlugin.env does not pin MOFED_ENABLED=\"false\": " +
				"an omitted key is inferred true when GDS enablement loads nvidia_fs — " +
				"the explicit pin is required")
		}
		return
	}
	t.Fatal("gpu-operator component not found in the resolved generic GB300 recipe")
}

// TestGenericGB300MaintenanceOperatorSizing pins the network-operator values
// that the generic GB300 recipe owns for the maintenance operator: the
// subchart deployment is sized above its 128Mi default, and the network
// operator keeps its own node-drain path (operator.maintenanceOperator stays
// at chart defaults). The operator is enabled for nicConfigurationOperator,
// not to take over OFED upgrades from ofedDriver.upgradePolicy.
func TestGenericGB300MaintenanceOperatorSizing(t *testing.T) {
	t.Parallel()

	criteria := &recipe.Criteria{
		Service:     recipe.CriteriaServiceGeneric,
		Accelerator: recipe.CriteriaAcceleratorGB300,
		OS:          recipe.CriteriaOSUbuntu,
		Intent:      recipe.CriteriaIntentTraining,
	}
	result, err := recipe.NewBuilder().BuildFromCriteriaWithProfile(t.Context(), criteria, "")
	if err != nil {
		t.Fatalf("BuildFromCriteriaWithProfile: %v", err)
	}

	for i := range result.ComponentRefs {
		ref := &result.ComponentRefs[i]
		if ref.Name != "network-operator" {
			continue
		}
		values, err := recipe.GetComponentValuesWithContext(t.Context(), nil, ref)
		if err != nil {
			t.Fatalf("resolve effective network-operator values: %v", err)
		}

		mo, _ := values["maintenanceOperator"].(map[string]any)
		if mo["enabled"] != true {
			t.Fatalf("maintenanceOperator.enabled = %v, want true (nicConfigurationOperator requires it)", mo["enabled"])
		}

		sub, _ := values["maintenance-operator-chart"].(map[string]any)
		subOp, _ := sub["operator"].(map[string]any)
		res, _ := subOp["resources"].(map[string]any)
		limits, _ := res["limits"].(map[string]any)
		if limits["memory"] != "12Gi" {
			t.Fatalf("maintenance-operator-chart.operator.resources.limits.memory = %v, want 12Gi "+
				"(the subchart default 128Mi is below the operator's working set, about 5.1Gi at 2500 nodes)", limits["memory"])
		}

		op, _ := values["operator"].(map[string]any)
		if opMO, ok := op["maintenanceOperator"].(map[string]any); ok {
			if _, set := opMO["useRequestor"]; set {
				t.Fatalf("operator.maintenanceOperator.useRequestor = %v: the recipe must leave "+
					"node-drain ownership at the chart default; OFED upgrades use ofedDriver.upgradePolicy",
					opMO["useRequestor"])
			}
		}
		return
	}
	t.Fatal("network-operator component not found in the resolved generic GB300 recipe")
}

// TestNicConfigurationDaemonResources renders each NicClusterPolicy that
// deploys the nic-configuration-daemon with its leaf's effective values. With
// no override the policy sets no daemon resources, so the Network Operator's
// default applies (#3698); a networkoperator override reaches the policy.
func TestNicConfigurationDaemonResources(t *testing.T) {
	t.Parallel()

	leaves := []struct {
		name     string
		criteria *recipe.Criteria
		manifest string
	}{
		{
			name: "generic gb300",
			criteria: &recipe.Criteria{
				Service:     recipe.CriteriaServiceGeneric,
				Accelerator: recipe.CriteriaAcceleratorGB300,
				OS:          recipe.CriteriaOSUbuntu,
				Intent:      recipe.CriteriaIntentTraining,
			},
			manifest: "nic-cluster-policy-generic-gb300.yaml",
		},
		{
			name: "nvke vera-rubin-nvl72",
			criteria: &recipe.Criteria{
				Service:     recipe.CriteriaServiceNVKE,
				Accelerator: recipe.CriteriaAcceleratorVeraRubinNVL72,
				OS:          recipe.CriteriaOSUbuntu,
				Intent:      recipe.CriteriaIntentTraining,
			},
			manifest: "nic-cluster-policy-nvke-vera-rubin-nvl72.yaml",
		},
	}
	cases := []struct {
		name           string
		overrides      map[string]string
		wantLimitMem   string
		wantRequestMem string
		wantRequestCPU string
		wantErr        bool
	}{
		{name: "operator default"},
		{
			name: "override reaches the policy",
			overrides: map[string]string{
				"nicConfigurationOperator.configurationDaemon.resources.limits.memory":   "8Gi",
				"nicConfigurationOperator.configurationDaemon.resources.requests.memory": "1Gi",
			},
			wantLimitMem:   "8Gi",
			wantRequestMem: "1Gi",
		},
		{
			name: "override with a CPU request",
			overrides: map[string]string{
				"nicConfigurationOperator.configurationDaemon.resources.limits.memory":   "8Gi",
				"nicConfigurationOperator.configurationDaemon.resources.requests.memory": "1Gi",
				"nicConfigurationOperator.configurationDaemon.resources.requests.cpu":    "100m",
			},
			wantLimitMem:   "8Gi",
			wantRequestMem: "1Gi",
			wantRequestCPU: "100m",
		},
		{
			name: "limit without a request fails",
			overrides: map[string]string{
				"nicConfigurationOperator.configurationDaemon.resources.limits.memory": "4Gi",
			},
			wantErr: true,
		},
		{
			name: "request without a limit fails",
			overrides: map[string]string{
				"nicConfigurationOperator.configurationDaemon.resources.requests.memory": "1Gi",
			},
			wantErr: true,
		},
		{
			name: "CPU request alone fails",
			overrides: map[string]string{
				"nicConfigurationOperator.configurationDaemon.resources.requests.cpu": "200m",
			},
			wantErr: true,
		},
	}

	for _, leaf := range leaves {
		t.Run(leaf.name, func(t *testing.T) {
			t.Parallel()

			result, err := recipe.NewBuilder().BuildFromCriteriaWithProfile(t.Context(), leaf.criteria, "")
			if err != nil {
				t.Fatalf("BuildFromCriteriaWithProfile: %v", err)
			}
			var ref *recipe.ComponentRef
			for i := range result.ComponentRefs {
				if result.ComponentRefs[i].Name == "network-operator" {
					ref = &result.ComponentRefs[i]
					break
				}
			}
			if ref == nil {
				t.Fatal("network-operator component not found in the resolved recipe")
			}
			var manifestPath string
			for _, p := range ref.ManifestFiles {
				if strings.HasSuffix(p, leaf.manifest) {
					manifestPath = p
				}
			}
			if manifestPath == "" {
				t.Fatalf("network-operator manifestFiles %v do not include %s", ref.ManifestFiles, leaf.manifest)
			}
			content, err := recipe.GetManifestContentWithContext(t.Context(), nil, manifestPath)
			if err != nil {
				t.Fatalf("load %s: %v", manifestPath, err)
			}

			for _, tt := range cases {
				t.Run(tt.name, func(t *testing.T) {
					values, err := recipe.GetComponentValuesWithContext(t.Context(), nil, ref)
					if err != nil {
						t.Fatalf("resolve effective network-operator values: %v", err)
					}
					if err = component.ApplyMapOverrides(values, tt.overrides); err != nil {
						t.Fatalf("apply overrides: %v", err)
					}
					rendered, err := manifest.Render(content, manifest.RenderInput{
						ComponentName: ref.Name,
						Values:        values,
					})
					if tt.wantErr {
						errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
					} else {
						if err != nil {
							t.Fatalf("render %s: %v", manifestPath, err)
						}
						assertDaemonResources(t, rendered, tt.wantLimitMem, tt.wantRequestMem, tt.wantRequestCPU)
					}

					// A flux bundle ships the manifest as a chart template, so Helm renders it.
					t.Run("helm", func(t *testing.T) {
						helmtest.RequireBinary(t)
						out, helmErr := helmTemplateManifest(t, leaf.manifest, content, ref.Name, values)
						if tt.wantErr {
							if helmErr == nil || !strings.Contains(string(out), "must set both requests.memory and limits.memory") {
								t.Fatalf("helm template error = %v, want the incomplete-override failure:\n%s", helmErr, out)
							}
							return
						}
						if helmErr != nil {
							t.Fatalf("helm template: %v\n%s", helmErr, out)
						}
						assertDaemonResources(t, out, tt.wantLimitMem, tt.wantRequestMem, tt.wantRequestCPU)
					})
				})
			}
		})
	}
}

// genericGB300NicClusterPolicy returns the network-operator component of the
// generic GB300 recipe with the name and content of its NicClusterPolicy
// manifest.
func genericGB300NicClusterPolicy(t *testing.T) (*recipe.ComponentRef, string, []byte) {
	t.Helper()

	criteria := &recipe.Criteria{
		Service:     recipe.CriteriaServiceGeneric,
		Accelerator: recipe.CriteriaAcceleratorGB300,
		OS:          recipe.CriteriaOSUbuntu,
		Intent:      recipe.CriteriaIntentTraining,
	}
	result, err := recipe.NewBuilder().BuildFromCriteriaWithProfile(t.Context(), criteria, "")
	if err != nil {
		t.Fatalf("BuildFromCriteriaWithProfile: %v", err)
	}
	ref := result.GetComponentRef("network-operator")
	if ref == nil {
		t.Fatal("network-operator component not found in the resolved recipe")
	}
	const manifestName = "nic-cluster-policy-generic-gb300.yaml"
	var manifestPath string
	for _, p := range ref.ManifestFiles {
		if strings.HasSuffix(p, manifestName) {
			manifestPath = p
		}
	}
	if manifestPath == "" {
		t.Fatalf("network-operator manifestFiles %v do not include %s", ref.ManifestFiles, manifestName)
	}
	content, err := recipe.GetManifestContentWithContext(t.Context(), nil, manifestPath)
	if err != nil {
		t.Fatalf("load %s: %v", manifestPath, err)
	}
	return ref, manifestName, content
}

// TestGenericGB300NicClusterPolicyRejectsInvalidUpgradeNumbers checks that
// the two upgrade-policy numbers, which the manifest writes unquoted, fail the
// render under both renderers unless they are whole numbers from 0 to 999999.
func TestGenericGB300NicClusterPolicyRejectsInvalidUpgradeNumbers(t *testing.T) {
	t.Parallel()

	ref, manifestName, content := genericGB300NicClusterPolicy(t)

	const (
		maxParallel  = "ofedDriver.upgradePolicy.maxParallelUpgrades"
		drainTimeout = "ofedDriver.upgradePolicy.drain.timeoutSeconds"
	)
	tests := []struct {
		name  string
		path  string
		value any
	}{
		{"text for the parallel limit", maxParallel, "abc"},
		{"negative parallel limit", maxParallel, -1},
		{"fractional parallel limit", maxParallel, 1.5},
		{"a second key after the parallel limit", maxParallel, "1\n      safeLoad: true"},
		{"parallel limit of seven digits", maxParallel, 1000000},
		{"parallel limit with a leading zero", maxParallel, "010"},
		{"parallel limit of seven digits as text", maxParallel, "1000000"},
		{"text for the drain timeout", drainTimeout, "abc"},
		{"negative drain timeout", drainTimeout, -1},
		{"fractional drain timeout", drainTimeout, 1.5},
		{"drain timeout of seven digits", drainTimeout, 1000000},
		{"drain timeout with a leading zero", drainTimeout, "010"},
		{"drain timeout of seven digits as text", drainTimeout, "1000000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			values, err := recipe.GetComponentValuesWithContext(t.Context(), nil, ref)
			if err != nil {
				t.Fatalf("resolve effective network-operator values: %v", err)
			}
			component.SetValueByPath(values, tt.path, tt.value)
			want := tt.path + " must be a whole number from 0 to 999999"

			rendered, err := manifest.Render(content, manifest.RenderInput{ComponentName: ref.Name, Values: values})
			switch {
			case err == nil:
				t.Fatalf("render accepted %s = %#v:\n%s", tt.path, tt.value, rendered)
			case !manifest.IsFail(err):
				t.Errorf("render error = %v, want the template's own fail", err)
			case !strings.Contains(err.Error(), want):
				t.Errorf("render error = %v, want it to contain %q", err, want)
			}

			t.Run("helm", func(t *testing.T) {
				helmtest.RequireBinary(t)
				out, helmErr := helmTemplateManifest(t, manifestName, content, ref.Name, values)
				if helmErr == nil {
					t.Fatalf("helm template accepted %s = %#v:\n%s", tt.path, tt.value, out)
				}
				if !strings.Contains(string(out), want) {
					t.Errorf("helm template output =\n%s\nwant it to contain %q", out, want)
				}
			})
		})
	}
}

// TestGenericGB300NicClusterPolicyValues covers the NicClusterPolicy settings
// the generic GB300 recipe reads from network-operator values: each value
// reaches the policy, an upgrade-policy number or toleration list that is
// unset or holds the empty placeholder of a --dynamic path falls back to the
// manifest's, an empty toleration list is left out, and repoConfig is left
// out unless a name is set. Each case is rendered as the bundle-time
// deployers do and as Helm does for flux.
func TestGenericGB300NicClusterPolicyValues(t *testing.T) {
	t.Parallel()

	ref, manifestName, content := genericGB300NicClusterPolicy(t)

	type toleration = map[string]any
	gpu := toleration{"key": "nvidia.com/gpu", "operator": "Exists"}
	critical := toleration{"key": "CriticalAddonsOnly", "operator": "Exists"}
	fleet := toleration{"key": "fleet/group", "operator": "Equal", "value": "x", "effect": "NoExecute"}
	affinity := func(key, value string) map[string]any {
		return map[string]any{"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{
			"nodeSelectorTerms": []any{map[string]any{"matchExpressions": []any{
				map[string]any{"key": key, "operator": "In", "values": []any{value}},
			}}},
		}}
	}

	tests := []struct {
		name string
		// set replaces whole values at dot paths, after the recipe's own.
		set map[string]any
		// remove drops dot paths, as a values file without them.
		remove                    []string
		wantDeploymentAffinity    map[string]any
		wantDeploymentTolerations []any
		wantTolerations           []any
		wantMaxParallel           int
		wantDrainTimeout          int
		wantRepoConfig            string
	}{
		{
			name:                      "defaults",
			wantDeploymentTolerations: []any{critical},
			wantTolerations:           []any{gpu, critical},
			wantMaxParallel:           1,
			wantDrainTimeout:          300,
		},
		{
			name: "tolerations",
			set: map[string]any{
				"nicClusterPolicy.deploymentTolerations": []any{fleet},
				"nicClusterPolicy.tolerations":           []any{gpu, fleet},
			},
			wantDeploymentTolerations: []any{fleet},
			wantTolerations:           []any{gpu, fleet},
			wantMaxParallel:           1,
			wantDrainTimeout:          300,
		},
		{
			name: "no tolerations",
			set: map[string]any{
				"nicClusterPolicy.deploymentTolerations": []any{},
				"nicClusterPolicy.tolerations":           []any{},
			},
			wantMaxParallel:  1,
			wantDrainTimeout: 300,
		},
		{
			name:                      "node affinity",
			set:                       map[string]any{"nicClusterPolicy.deploymentNodeAffinity": affinity("pool", "infra")},
			wantDeploymentAffinity:    affinity("pool", "infra"),
			wantDeploymentTolerations: []any{critical},
			wantTolerations:           []any{gpu, critical},
			wantMaxParallel:           1,
			wantDrainTimeout:          300,
		},
		{
			name: "upgrade policy",
			set: map[string]any{
				"ofedDriver.upgradePolicy.maxParallelUpgrades":  123456,
				"ofedDriver.upgradePolicy.drain.timeoutSeconds": 7890,
			},
			wantDeploymentTolerations: []any{critical},
			wantTolerations:           []any{gpu, critical},
			wantMaxParallel:           123456,
			wantDrainTimeout:          7890,
		},
		{
			name: "upgrade policy numbers given as text",
			set: map[string]any{
				"ofedDriver.upgradePolicy.maxParallelUpgrades":  "18",
				"ofedDriver.upgradePolicy.drain.timeoutSeconds": "600",
			},
			wantDeploymentTolerations: []any{critical},
			wantTolerations:           []any{gpu, critical},
			wantMaxParallel:           18,
			wantDrainTimeout:          600,
		},
		{
			name: "upgrade policy at the upper limit",
			set: map[string]any{
				"ofedDriver.upgradePolicy.maxParallelUpgrades":  999999,
				"ofedDriver.upgradePolicy.drain.timeoutSeconds": 999999,
			},
			wantDeploymentTolerations: []any{critical},
			wantTolerations:           []any{gpu, critical},
			wantMaxParallel:           999999,
			wantDrainTimeout:          999999,
		},
		{
			name: "upgrade policy with the other digits",
			set: map[string]any{
				"ofedDriver.upgradePolicy.maxParallelUpgrades":  7890,
				"ofedDriver.upgradePolicy.drain.timeoutSeconds": 123456,
			},
			wantDeploymentTolerations: []any{critical},
			wantTolerations:           []any{gpu, critical},
			wantMaxParallel:           7890,
			wantDrainTimeout:          123456,
		},
		{
			name:                      "no limit on parallel upgrades",
			set:                       map[string]any{"ofedDriver.upgradePolicy.maxParallelUpgrades": 0},
			wantDeploymentTolerations: []any{critical},
			wantTolerations:           []any{gpu, critical},
			wantMaxParallel:           0,
			wantDrainTimeout:          300,
		},
		{
			name:                      "no limit on the drain wait",
			set:                       map[string]any{"ofedDriver.upgradePolicy.drain.timeoutSeconds": 0},
			wantDeploymentTolerations: []any{critical},
			wantTolerations:           []any{gpu, critical},
			wantMaxParallel:           1,
			wantDrainTimeout:          0,
		},
		{
			name:                      "upgrade policy without a drain or a repo config",
			set:                       map[string]any{"ofedDriver": map[string]any{"upgradePolicy": map[string]any{"maxParallelUpgrades": 2}}},
			wantDeploymentTolerations: []any{critical},
			wantTolerations:           []any{gpu, critical},
			wantMaxParallel:           2,
			wantDrainTimeout:          300,
		},
		{
			name:                      "upgrade policy without a parallel limit",
			set:                       map[string]any{"ofedDriver.upgradePolicy": map[string]any{"drain": map[string]any{"timeoutSeconds": 600}}},
			wantDeploymentTolerations: []any{critical},
			wantTolerations:           []any{gpu, critical},
			wantMaxParallel:           1,
			wantDrainTimeout:          600,
		},
		{
			name:                      "drain without a timeout",
			set:                       map[string]any{"ofedDriver.upgradePolicy.drain": map[string]any{"force": true}},
			wantDeploymentTolerations: []any{critical},
			wantTolerations:           []any{gpu, critical},
			wantMaxParallel:           1,
			wantDrainTimeout:          300,
		},
		{
			name:                      "repo config named with digits stays a string",
			set:                       map[string]any{"ofedDriver.repoConfig.name": 123},
			wantDeploymentTolerations: []any{critical},
			wantTolerations:           []any{gpu, critical},
			wantMaxParallel:           1,
			wantDrainTimeout:          300,
			wantRepoConfig:            "123",
		},
		{
			name:                      "repo config named false stays a name",
			set:                       map[string]any{"ofedDriver.repoConfig.name": false},
			wantDeploymentTolerations: []any{critical},
			wantTolerations:           []any{gpu, critical},
			wantMaxParallel:           1,
			wantDrainTimeout:          300,
			wantRepoConfig:            "false",
		},
		{
			name:                      "repo config named 0 stays a name",
			set:                       map[string]any{"ofedDriver.repoConfig.name": 0},
			wantDeploymentTolerations: []any{critical},
			wantTolerations:           []any{gpu, critical},
			wantMaxParallel:           1,
			wantDrainTimeout:          300,
			wantRepoConfig:            "0",
		},
		{
			name:                      "repo config without a name",
			set:                       map[string]any{"ofedDriver.repoConfig": map[string]any{"other": "x"}},
			wantDeploymentTolerations: []any{critical},
			wantTolerations:           []any{gpu, critical},
			wantMaxParallel:           1,
			wantDrainTimeout:          300,
		},
		{
			name:                      "repo config",
			set:                       map[string]any{"ofedDriver.repoConfig.name": "kernel-ppa"},
			wantDeploymentTolerations: []any{critical},
			wantTolerations:           []any{gpu, critical},
			wantMaxParallel:           1,
			wantDrainTimeout:          300,
			wantRepoConfig:            "kernel-ppa",
		},
		{
			name:                      "values without the policy keys",
			remove:                    []string{"nicClusterPolicy", "ofedDriver"},
			wantDeploymentTolerations: []any{critical},
			wantTolerations:           []any{gpu, critical},
			wantMaxParallel:           1,
			wantDrainTimeout:          300,
		},
		{
			name: "lists and numbers holding the placeholder of a dynamic path",
			set: map[string]any{
				"nicClusterPolicy.deploymentTolerations":        "",
				"nicClusterPolicy.tolerations":                  "",
				"ofedDriver.upgradePolicy.maxParallelUpgrades":  "",
				"ofedDriver.upgradePolicy.drain.timeoutSeconds": "",
			},
			wantDeploymentTolerations: []any{critical},
			wantTolerations:           []any{gpu, critical},
			wantMaxParallel:           1,
			wantDrainTimeout:          300,
		},
		{
			name:                      "policy values without the toleration lists",
			remove:                    []string{"nicClusterPolicy.deploymentTolerations", "nicClusterPolicy.tolerations"},
			wantDeploymentTolerations: []any{critical},
			wantTolerations:           []any{gpu, critical},
			wantMaxParallel:           1,
			wantDrainTimeout:          300,
		},
		{
			name:                      "values without the upgrade policy",
			remove:                    []string{"ofedDriver.upgradePolicy"},
			wantDeploymentTolerations: []any{critical},
			wantTolerations:           []any{gpu, critical},
			wantMaxParallel:           1,
			wantDrainTimeout:          300,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			values, err := recipe.GetComponentValuesWithContext(t.Context(), nil, ref)
			if err != nil {
				t.Fatalf("resolve effective network-operator values: %v", err)
			}
			for path, value := range tt.set {
				component.SetValueByPath(values, path, value)
			}
			for _, path := range tt.remove {
				component.RemoveValueByPath(values, path)
			}
			check := func(t *testing.T, rendered []byte) {
				t.Helper()
				var policy struct {
					Spec struct {
						DeploymentNodeAffinity yaml.Node `yaml:"deploymentNodeAffinity"`
						DeploymentTolerations  yaml.Node `yaml:"deploymentTolerations"`
						Tolerations            yaml.Node `yaml:"tolerations"`
						OFEDDriver             struct {
							RepoConfig    map[string]any `yaml:"repoConfig"`
							UpgradePolicy struct {
								MaxParallelUpgrades *int `yaml:"maxParallelUpgrades"`
								Drain               struct {
									TimeoutSeconds *int `yaml:"timeoutSeconds"`
								} `yaml:"drain"`
							} `yaml:"upgradePolicy"`
						} `yaml:"ofedDriver"`
					} `yaml:"spec"`
				}
				if parseErr := yaml.Unmarshal(rendered, &policy); parseErr != nil {
					t.Fatalf("rendered policy does not parse: %v\n%s", parseErr, rendered)
				}
				spec := policy.Spec
				for _, field := range []struct {
					name string
					node yaml.Node
					want any
					// An empty value, or an unset affinity, leaves its key out of the policy.
					wantKey bool
				}{
					{"deploymentNodeAffinity", spec.DeploymentNodeAffinity, tt.wantDeploymentAffinity, tt.wantDeploymentAffinity != nil},
					{"deploymentTolerations", spec.DeploymentTolerations, tt.wantDeploymentTolerations, tt.wantDeploymentTolerations != nil},
					{"tolerations", spec.Tolerations, tt.wantTolerations, tt.wantTolerations != nil},
				} {
					if hasKey := !field.node.IsZero(); hasKey != field.wantKey {
						t.Errorf("spec has %s = %v, want %v", field.name, hasKey, field.wantKey)
					}
					if !field.wantKey {
						continue
					}
					got, gotErr := yaml.Marshal(&field.node)
					want, wantErr := yaml.Marshal(field.want)
					if gotErr != nil || wantErr != nil {
						t.Fatalf("marshal spec.%s: got %v, want %v", field.name, gotErr, wantErr)
					}
					if string(got) != string(want) {
						t.Errorf("spec.%s =\n%swant\n%s", field.name, got, want)
					}
				}
				upgrade := spec.OFEDDriver.UpgradePolicy
				if got := upgrade.MaxParallelUpgrades; got == nil {
					t.Errorf("ofedDriver.upgradePolicy.maxParallelUpgrades is not set, want %d", tt.wantMaxParallel)
				} else if *got != tt.wantMaxParallel {
					t.Errorf("ofedDriver.upgradePolicy.maxParallelUpgrades = %d, want %d", *got, tt.wantMaxParallel)
				}
				if got := upgrade.Drain.TimeoutSeconds; got == nil {
					t.Errorf("ofedDriver.upgradePolicy.drain.timeoutSeconds is not set, want %d", tt.wantDrainTimeout)
				} else if *got != tt.wantDrainTimeout {
					t.Errorf("ofedDriver.upgradePolicy.drain.timeoutSeconds = %d, want %d", *got, tt.wantDrainTimeout)
				}
				if tt.wantRepoConfig == "" {
					if spec.OFEDDriver.RepoConfig != nil {
						t.Errorf("ofedDriver.repoConfig = %v, want it left out", spec.OFEDDriver.RepoConfig)
					}
				} else if got := spec.OFEDDriver.RepoConfig["name"]; got != tt.wantRepoConfig {
					t.Errorf("ofedDriver.repoConfig.name = %v, want %s", got, tt.wantRepoConfig)
				}
			}

			rendered, err := manifest.Render(content, manifest.RenderInput{ComponentName: ref.Name, Values: values})
			if err != nil {
				t.Fatalf("render %s: %v", manifestName, err)
			}
			check(t, rendered)

			t.Run("helm", func(t *testing.T) {
				helmtest.RequireBinary(t)
				out, helmErr := helmTemplateManifest(t, manifestName, content, ref.Name, values)
				if helmErr != nil {
					t.Fatalf("helm template: %v\n%s", helmErr, out)
				}
				check(t, out)
			})
		})
	}
}

// TestGenericGB300NicClusterPolicyTolerationsRestated checks that the generic
// GB300 overlay restates the NicClusterPolicy tolerations of its values file.
// The overlay's copy is what makes --accelerated-node-toleration add to the
// list. The values file's copy states the recipe's default beside the other
// policy values, where a reader and `aicr query` look for it; nothing renders
// from it once the overlay sets the path, so only this test keeps it true.
func TestGenericGB300NicClusterPolicyTolerationsRestated(t *testing.T) {
	t.Parallel()

	ref, _, _ := genericGB300NicClusterPolicy(t)
	withoutOverrides := *ref
	withoutOverrides.Overrides = nil
	fromFile, err := recipe.GetComponentValuesWithContext(t.Context(), nil, &withoutOverrides)
	if err != nil {
		t.Fatalf("resolve network-operator values without the overlay's overrides: %v", err)
	}
	const path = "nicClusterPolicy.tolerations"
	restated, ok := component.GetValueByPath(ref.Overrides, path)
	if !ok {
		t.Fatalf("the overlay's overrides do not restate %s, so the toleration flag would replace it", path)
	}
	inFile, ok := component.GetValueByPath(fromFile, path)
	if !ok {
		t.Fatalf("the values file does not set %s", path)
	}
	got, gotErr := yaml.Marshal(restated)
	want, wantErr := yaml.Marshal(inFile)
	if gotErr != nil || wantErr != nil {
		t.Fatalf("marshal %s: overlay %v, values file %v", path, gotErr, wantErr)
	}
	if string(got) != string(want) {
		t.Errorf("%s in the overlay =\n%swant the values file's\n%s", path, got, want)
	}
}

// assertDaemonResources checks the nic-configuration-daemon resources of a
// rendered NicClusterPolicy. An empty wantLimitMem means the policy must set
// none.
func assertDaemonResources(t *testing.T, rendered []byte, wantLimitMem, wantRequestMem, wantRequestCPU string) {
	t.Helper()

	var policy struct {
		Spec struct {
			NicConfigurationOperator struct {
				ConfigurationDaemon struct {
					Image              string `yaml:"image"`
					ContainerResources []struct {
						Name     string            `yaml:"name"`
						Requests map[string]string `yaml:"requests"`
						Limits   map[string]string `yaml:"limits"`
					} `yaml:"containerResources"`
				} `yaml:"configurationDaemon"`
			} `yaml:"nicConfigurationOperator"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(rendered, &policy); err != nil {
		t.Fatalf("rendered policy does not parse: %v\n%s", err, rendered)
	}
	daemon := policy.Spec.NicConfigurationOperator.ConfigurationDaemon
	if daemon.Image == "" {
		t.Fatalf("rendered policy has no configurationDaemon:\n%s", rendered)
	}
	res := daemon.ContainerResources
	if wantLimitMem == "" {
		if len(res) != 0 {
			t.Fatalf("configurationDaemon.containerResources = %+v, want none so the operator's default applies", res)
		}
		return
	}
	if len(res) != 1 || res[0].Name != "nic-configuration-daemon" {
		t.Fatalf("configurationDaemon.containerResources = %+v, want one nic-configuration-daemon entry", res)
	}
	if got := res[0].Limits["memory"]; got != wantLimitMem {
		t.Errorf("limits.memory = %q, want %q", got, wantLimitMem)
	}
	if got := res[0].Requests["memory"]; got != wantRequestMem {
		t.Errorf("requests.memory = %q, want %q", got, wantRequestMem)
	}
	if got := res[0].Requests["cpu"]; got != wantRequestCPU {
		t.Errorf("requests.cpu = %q, want %q", got, wantRequestCPU)
	}
}

// helmTemplateManifest renders one manifest with `helm template`, as a chart
// template with the component's values nested under its name.
func helmTemplateManifest(t *testing.T, name string, content []byte, componentName string, values map[string]any) ([]byte, error) {
	t.Helper()

	valuesYAML, err := yaml.Marshal(map[string]any{componentName: values})
	if err != nil {
		t.Fatalf("marshal values: %v", err)
	}
	chartDir := t.TempDir()
	files := map[string][]byte{
		"Chart.yaml":                     []byte("apiVersion: v2\nname: nic-policy-test\nversion: 0.1.0\n"),
		"values.yaml":                    valuesYAML,
		filepath.Join("templates", name): content,
	}
	for rel, data := range files {
		path := filepath.Join(chartDir, rel)
		if err = os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("create %s: %v", filepath.Dir(path), err)
		}
		if err = os.WriteFile(path, data, 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "helm", "template", "test-release", chartDir) //nolint:gosec // controlled test arguments
	return cmd.CombinedOutput()
}
