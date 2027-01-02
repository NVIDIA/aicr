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

package recipe

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/helm/helmtest"
	"aicr.run/pkg/manifest"
	"gopkg.in/yaml.v3"
)

const (
	nvidiaDriverCRMixin    = "gpu-operator-nvidia-driver-cr"
	nvidiaDriverCRManifest = "components/gpu-operator/manifests/nvidia-driver.yaml"
)

func TestNVIDIADriverCRMixinIsOptInManifestOnly(t *testing.T) {
	ctx, store := objectMonitorStore(t)
	mixin, ok := store.Mixins[nvidiaDriverCRMixin]
	if !ok {
		t.Fatalf("%s mixin not present", nvidiaDriverCRMixin)
	}
	ref, ok := findComponentRefByName(mixin.Spec.ComponentRefs, "gpu-operator")
	if !ok {
		t.Fatal("mixin has no gpu-operator componentRef")
	}
	if len(ref.ManifestFiles) != 1 || ref.ManifestFiles[0] != nvidiaDriverCRManifest {
		t.Fatalf("manifestFiles = %v, want [%s]", ref.ManifestFiles, nvidiaDriverCRManifest)
	}
	if len(ref.Overrides) != 0 {
		t.Fatalf("mixin sets fleet-specific overrides: %v", ref.Overrides)
	}
	registry, err := GetComponentRegistryFor(store.provider)
	if err != nil {
		t.Fatalf("load component registry: %v", err)
	}
	gpuOperator := registry.Get("gpu-operator")
	if gpuOperator == nil {
		t.Fatal("gpu-operator is missing from component registry")
	}
	if !gpuOperator.ManifestsUseChartCRDs {
		t.Error("gpu-operator manifestsUseChartCRDs must be enabled for fresh Helmfile installs")
	}
	baseValuesBody, err := store.provider.ReadFile(ctx, "components/gpu-operator/values.yaml")
	if err != nil {
		t.Fatalf("read gpu-operator base values: %v", err)
	}
	var baseValues map[string]any
	if unmarshalErr := yaml.Unmarshal(baseValuesBody, &baseValues); unmarshalErr != nil {
		t.Fatalf("parse gpu-operator base values: %v", unmarshalErr)
	}
	for _, tree := range []string{"gds", "gdrcopy"} {
		values, ok := baseValues[tree].(map[string]any)
		if !ok {
			continue
		}
		for _, key := range []string{"repository", "image", "version"} {
			if _, pinned := values[key]; pinned {
				t.Errorf("shared gpu-operator values pin %s.%s; the consuming overlay must own sidecar image identity", tree, key)
			}
		}
	}

	body, err := store.provider.ReadFile(ctx, nvidiaDriverCRManifest)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	for _, required := range []string{
		"kind: NVIDIADriver",
		"$driver.nvidiaDriverCRD.enabled",
		`eq (toString $driver.nvidiaDriverCRD.deployDefaultCR) "false"`,
		"$nvidiaDriver.version | quote",
		"$vals.gdrcopy",
		"$vals.gds",
	} {
		if !strings.Contains(string(body), required) {
			t.Errorf("manifest does not contain %q", required)
		}
	}

	values := nvidiaDriverCRValues()
	rendered, err := manifest.Render(body, manifest.RenderInput{
		ComponentName: "gpu-operator",
		Namespace:     "gpu-operator",
		ChartName:     "gpu-operator",
		ChartVersion:  "26.7.2",
		Values:        values,
	})
	if err != nil {
		t.Fatalf("render manifest: %v", err)
	}
	for _, want := range []string{
		"kind: NVIDIADriver",
		"repository: nvcr.io/nvidia",
		`version: "580.173.02"`,
		"imagePullPolicy: IfNotPresent",
		"- driver-registry",
		"certConfig:",
		"custom-driver-certs",
		"licensingConfig:",
		"secretName: vgpu-license",
		"nlsEnabled: false",
		"maxParallelUpgrades: 5",
		"gds:",
		"image: nvidia-fs",
		"gdrcopy:",
		"image: gdrdrv",
	} {
		if !strings.Contains(string(rendered), want) {
			t.Errorf("rendered manifest does not contain %q:\n%s", want, rendered)
		}
	}
	// Flux packages this template unchanged and helm-controller renders it once.
	// A surviving delimiter means the manifest still depends on a localformat-only
	// second render.
	if strings.Contains(string(rendered), "{{") {
		t.Errorf("single-pass render left nested Helm expressions:\n%s", rendered)
	}

	withoutOptionalConfigs := nvidiaDriverCRValues()
	delete(withoutOptionalConfigs["driver"].(map[string]any), "certConfig")
	delete(withoutOptionalConfigs["driver"].(map[string]any), "licensingConfig")
	withoutOptionalConfigsRendered, err := manifest.Render(body, manifest.RenderInput{
		ComponentName: "gpu-operator",
		Namespace:     "gpu-operator",
		ChartName:     "gpu-operator",
		ChartVersion:  "26.7.2",
		Values:        withoutOptionalConfigs,
	})
	if err != nil {
		t.Fatalf("render manifest without optional configurations: %v", err)
	}
	for _, absent := range []string{"certConfig:", "licensingConfig:"} {
		if strings.Contains(string(withoutOptionalConfigsRendered), absent) {
			t.Errorf("rendered unset configuration %q:\n%s", absent, withoutOptionalConfigsRendered)
		}
	}

	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
	}{
		{
			name: "driver disabled",
			mutate: func(values map[string]any) {
				values["driver"].(map[string]any)["enabled"] = false
			},
		},
		{
			name: "CRD disabled",
			mutate: func(values map[string]any) {
				values["driver"].(map[string]any)["nvidiaDriverCRD"].(map[string]any)["enabled"] = false
			},
		},
		{
			name: "default CR enabled",
			mutate: func(values map[string]any) {
				values["driver"].(map[string]any)["nvidiaDriverCRD"].(map[string]any)["deployDefaultCR"] = true
			},
		},
		{
			name: "deployDefaultCR omitted",
			mutate: func(values map[string]any) {
				delete(values["driver"].(map[string]any)["nvidiaDriverCRD"].(map[string]any), "deployDefaultCR")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := nvidiaDriverCRValues()
			tc.mutate(values)
			disabledRendered, renderErr := manifest.Render(body, manifest.RenderInput{
				ComponentName: "gpu-operator",
				Namespace:     "gpu-operator",
				ChartName:     "gpu-operator",
				ChartVersion:  "26.7.2",
				Values:        values,
			})
			if renderErr != nil {
				t.Fatalf("render manifest: %v", renderErr)
			}
			if strings.Contains(string(disabledRendered), "kind: NVIDIADriver") {
				t.Errorf("rendered disabled NVIDIADriver CR:\n%s", disabledRendered)
			}
		})
	}

	zeroValues := nvidiaDriverCRValues()
	zeroPolicy := zeroValues["nvidiaDriver"].(map[string]any)["upgradePolicy"].(map[string]any)
	zeroPolicy["maxParallelUpgrades"] = 0
	zeroPolicy["drain"].(map[string]any)["timeoutSeconds"] = 0
	zeroRendered, err := manifest.Render(body, manifest.RenderInput{
		ComponentName: "gpu-operator",
		Namespace:     "gpu-operator",
		ChartName:     "gpu-operator",
		ChartVersion:  "26.7.2",
		Values:        zeroValues,
	})
	if err != nil {
		t.Fatalf("render zero-valued policy: %v", err)
	}
	var zeroCR struct {
		Spec struct {
			UpgradePolicy struct {
				MaxParallelUpgrades *int `yaml:"maxParallelUpgrades"`
				Drain               struct {
					TimeoutSeconds *int `yaml:"timeoutSeconds"`
				} `yaml:"drain"`
			} `yaml:"upgradePolicy"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(zeroRendered, &zeroCR); err != nil {
		t.Fatalf("parse zero-valued policy: %v", err)
	}
	if got := zeroCR.Spec.UpgradePolicy.MaxParallelUpgrades; got == nil || *got != 0 {
		t.Errorf("spec.upgradePolicy.maxParallelUpgrades = %v, want 0", got)
	}
	if got := zeroCR.Spec.UpgradePolicy.Drain.TimeoutSeconds; got == nil || *got != 0 {
		t.Errorf("spec.upgradePolicy.drain.timeoutSeconds = %v, want 0", got)
	}

	for name, overlay := range store.Overlays {
		for _, adopted := range overlay.Spec.Mixins {
			if adopted == nvidiaDriverCRMixin {
				t.Errorf("overlay %q adopts opt-in mixin %q", name, nvidiaDriverCRMixin)
			}
		}
	}
}

func TestNVIDIADriverCRManifestCreateIsIndependentOfCRMode(t *testing.T) {
	ctx, store := objectMonitorStore(t)
	body, err := store.provider.ReadFile(ctx, nvidiaDriverCRManifest)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	render := func(t *testing.T, mutate func(driver, nvidiaDriver map[string]any)) string {
		t.Helper()
		values := nvidiaDriverCRValues()
		mutate(values["driver"].(map[string]any), values["nvidiaDriver"].(map[string]any))
		rendered, renderErr := manifest.Render(body, manifest.RenderInput{
			ComponentName: "gpu-operator",
			Namespace:     "gpu-operator",
			ChartName:     "gpu-operator",
			ChartVersion:  "26.7.2",
			Values:        values,
		})
		if renderErr != nil {
			t.Fatalf("render manifest: %v", renderErr)
		}
		return string(rendered)
	}
	crMode := func(driver map[string]any, enabled bool) {
		driver["nvidiaDriverCRD"].(map[string]any)["enabled"] = enabled
	}

	for _, tc := range []struct {
		name   string
		mutate func(driver, nvidiaDriver map[string]any)
		want   bool
	}{
		{
			name: "staging with CR mode off",
			mutate: func(driver, nvidiaDriver map[string]any) {
				crMode(driver, false)
				nvidiaDriver["create"] = true
			},
			want: true,
		},
		{
			name: "create given as a string",
			mutate: func(driver, nvidiaDriver map[string]any) {
				crMode(driver, false)
				nvidiaDriver["create"] = "true"
			},
			want: true,
		},
		{
			name: "creation disabled with CR mode on",
			mutate: func(_, nvidiaDriver map[string]any) {
				nvidiaDriver["create"] = false
			},
		},
		{
			name: "creation disabled as a string",
			mutate: func(_, nvidiaDriver map[string]any) {
				nvidiaDriver["create"] = "false"
			},
		},
		{
			name: "host-managed driver",
			mutate: func(driver, nvidiaDriver map[string]any) {
				driver["enabled"] = false
				crMode(driver, false)
				nvidiaDriver["create"] = true
			},
		},
		{
			name: "chart default CR enabled",
			mutate: func(driver, nvidiaDriver map[string]any) {
				driver["nvidiaDriverCRD"].(map[string]any)["deployDefaultCR"] = true
				crMode(driver, false)
				nvidiaDriver["create"] = true
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rendered := render(t, tc.mutate)
			if got := strings.Contains(rendered, "kind: NVIDIADriver"); got != tc.want {
				t.Errorf("rendered NVIDIADriver = %t, want %t:\n%s", got, tc.want, rendered)
			}
		})
	}

	// Activation must not change the resource that was staged.
	staged := render(t, func(driver, nvidiaDriver map[string]any) {
		crMode(driver, false)
		nvidiaDriver["create"] = true
	})
	activated := render(t, func(_, _ map[string]any) {})
	if staged != activated {
		t.Errorf("activation changed the staged resource:\nstaged:\n%s\nactivated:\n%s", staged, activated)
	}
}

func TestNVIDIADriverCRManifestHelmRenderWithoutDaemonsets(t *testing.T) {
	helmtest.RequireBinary(t)

	ctx, store := objectMonitorStore(t)
	body, err := store.provider.ReadFile(ctx, nvidiaDriverCRManifest)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	valuesBody, err := yaml.Marshal(map[string]any{
		"gpu-operator": nvidiaDriverCRValues(),
	})
	if err != nil {
		t.Fatalf("marshal values: %v", err)
	}

	chartDir := t.TempDir()
	files := map[string][]byte{
		"Chart.yaml":  []byte("apiVersion: v2\nname: nvidia-driver-test\nversion: 0.1.0\n"),
		"values.yaml": valuesBody,
		filepath.Join("templates", "nvidia-driver.yaml"): body,
	}
	for name, content := range files {
		path := filepath.Join(chartDir, name)
		if mkdirErr := os.MkdirAll(filepath.Dir(path), 0o755); mkdirErr != nil {
			t.Fatalf("create chart directory for %s: %v", name, mkdirErr)
		}
		if writeErr := os.WriteFile(path, content, 0o600); writeErr != nil {
			t.Fatalf("write chart file %s: %v", name, writeErr)
		}
	}

	cmdCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cmdCtx, "helm", "template", "test-release", chartDir, "--namespace", "gpu-operator") //nolint:gosec // controlled test arguments
	rendered, err := cmd.CombinedOutput()
	if cmdCtx.Err() != nil {
		t.Fatalf("helm template timed out: %v", cmdCtx.Err())
	}
	if err != nil {
		t.Fatalf("helm template with daemonsets omitted failed: %v\noutput:\n%s", err, rendered)
	}
	if !strings.Contains(string(rendered), "kind: NVIDIADriver") {
		t.Fatalf("helm template did not render NVIDIADriver:\n%s", rendered)
	}
}

func nvidiaDriverCRValues() map[string]any {
	return map[string]any{
		"driver": map[string]any{
			"enabled": true,
			"certConfig": map[string]any{
				"name": "custom-driver-certs",
			},
			"licensingConfig": map[string]any{
				"secretName": "vgpu-license",
				"nlsEnabled": false,
			},
			"nvidiaDriverCRD": map[string]any{
				"enabled":         true,
				"deployDefaultCR": false,
			},
		},
		"nvidiaDriver": map[string]any{
			"repository":       "nvcr.io/nvidia",
			"image":            "driver",
			"version":          "580.173.02",
			"imagePullPolicy":  "IfNotPresent",
			"imagePullSecrets": []string{"driver-registry"},
			"driverType":       "gpu",
			"kernelModuleType": "auto",
			"usePrecompiled":   false,
			"manager": map[string]any{
				"repository":      "nvcr.io/nvidia/cloud-native",
				"image":           "k8s-driver-manager",
				"version":         "v0.12.1",
				"imagePullPolicy": "IfNotPresent",
				"env":             []any{},
			},
			"upgradePolicy": map[string]any{
				"autoUpgrade":         true,
				"maxParallelUpgrades": 5,
				"maxUnavailable":      "25%",
				"waitForCompletion": map[string]any{
					"timeoutSeconds": 0,
					"podSelector":    "",
				},
				"gpuPodDeletion": map[string]any{
					"force":          false,
					"timeoutSeconds": 300,
					"deleteEmptyDir": false,
				},
				"drain": map[string]any{
					"enable":         true,
					"force":          true,
					"podSelector":    "",
					"timeoutSeconds": 600,
					"deleteEmptyDir": true,
				},
			},
		},
		"gds": map[string]any{
			"enabled":          false,
			"repository":       "nvcr.io/nvidia/cloud-native",
			"image":            "nvidia-fs",
			"version":          "2.29.4",
			"imagePullPolicy":  "IfNotPresent",
			"imagePullSecrets": []any{},
			"env":              []any{},
			"args":             []any{},
		},
		"gdrcopy": map[string]any{
			"enabled":          true,
			"repository":       "nvcr.io/nvidia/cloud-native",
			"image":            "gdrdrv",
			"version":          "v2.6",
			"imagePullPolicy":  "IfNotPresent",
			"imagePullSecrets": []any{},
			"env":              []any{},
			"args":             []any{},
		},
	}
}
