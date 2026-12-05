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
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/helm/helmtest"
	"aicr.run/pkg/manifest"
	"gopkg.in/yaml.v3"
	sigsyaml "sigs.k8s.io/yaml"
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

func TestNVIDIADriverCRManifestHelmRenderWithoutDaemonsets(t *testing.T) {
	helmtest.RequireBinary(t)

	ctx, store := objectMonitorStore(t)
	body, err := store.provider.ReadFile(ctx, nvidiaDriverCRManifest)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	for _, tc := range []struct {
		name   string
		scoped bool
	}{{"legacy", false}, {"pool-specific", true}} {
		t.Run(tc.name, func(t *testing.T) {
			values := nvidiaDriverCRValues()
			if tc.scoped {
				policy := values["nvidiaDriver"].(map[string]any)
				policy["name"] = "h100-a"
				policy["nodeSelector"] = map[string]any{"example.com/pool": "a"}
			}
			valuesBody, err := yaml.Marshal(map[string]any{"gpu-operator": values})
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
			if tc.scoped && (!strings.Contains(string(rendered), `name: "h100-a"`) || !strings.Contains(string(rendered), "default: false") || !strings.Contains(string(rendered), "example.com/pool: a")) {
				t.Fatalf("Helm lost pool selection: %s", rendered)
			}
		})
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

// A pool policy must never fall back to an unscoped cluster-wide default.
func TestNVIDIADriverCRPoolSelection(t *testing.T) {
	ctx, store := objectMonitorStore(t)
	body, err := store.provider.ReadFile(ctx, nvidiaDriverCRManifest)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		policyName any
		selector   any
		version    string
		wantError  bool
	}{
		{name: "legacy", version: "580.173.02"},
		{name: "numeric name", policyName: "123", selector: map[string]any{"example.com/pool": "a"}, version: "580.173.02"},
		{name: "boolean name", policyName: "true", selector: map[string]any{"example.com/pool": "a"}, version: "580.173.02"},
		{name: "YAML 1.1 boolean name", policyName: "on", selector: map[string]any{"example.com/pool": "a"}, version: "580.173.02"},
		{name: "null-like name", policyName: "null", selector: map[string]any{"example.com/pool": "a"}, version: "580.173.02"},
		{name: "pool a", policyName: "h100-a", selector: map[string]any{"example.com/pool": "a"}, version: "580.173.02"},
		{name: "pool b", policyName: "h100-b", selector: map[string]any{"example.com/pool": "b"}, version: "595.91.07"},
		{name: "selector without name", selector: map[string]any{"example.com/pool": "a"}, wantError: true},
		{name: "name without selector", policyName: "pool-a", wantError: true},
		{name: "empty selector", policyName: "pool-a", selector: map[string]any{}, wantError: true},
		{name: "string selector", policyName: "pool-a", selector: "example.com/pool=a", wantError: true},
		{name: "reserved name", policyName: "default", selector: map[string]any{"example.com/pool": "a"}, wantError: true},
		{name: "invalid name", policyName: "Pool A", selector: map[string]any{"example.com/pool": "a"}, wantError: true},
		{name: "long name", policyName: strings.Repeat("a", 64), selector: map[string]any{"example.com/pool": "a"}, wantError: true},
		{name: "non-string name", policyName: 42, selector: map[string]any{"example.com/pool": "a"}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := nvidiaDriverCRValues()
			driver := values["nvidiaDriver"].(map[string]any)
			if tc.policyName != nil {
				driver["name"] = tc.policyName
			}
			if tc.selector != nil {
				driver["nodeSelector"] = tc.selector
			}
			if tc.version != "" {
				driver["version"] = tc.version
			}
			rendered, renderErr := manifest.Render(body, manifest.RenderInput{ComponentName: "gpu-operator", Values: values})
			if tc.wantError {
				if renderErr == nil {
					t.Fatalf("unsafe pool policy rendered successfully: %s", rendered)
				}
				return
			}
			if renderErr != nil {
				t.Fatal(renderErr)
			}
			// A typed YAML string field can coerce scalars; check the wire type
			// after Kubernetes' YAML-to-JSON conversion instead.
			wireJSON, err := sigsyaml.YAMLToJSON(rendered)
			if err != nil {
				t.Fatal(err)
			}
			var wire struct {
				Metadata struct {
					Name any `json:"name"`
				} `json:"metadata"`
			}
			if err := json.Unmarshal(wireJSON, &wire); err != nil {
				t.Fatal(err)
			}
			if _, ok := wire.Metadata.Name.(string); !ok {
				t.Fatalf("metadata.name has wire type %T, want string", wire.Metadata.Name)
			}
			var resource struct {
				Metadata struct {
					Name string `yaml:"name"`
				} `yaml:"metadata"`
				Spec struct {
					Default       bool              `yaml:"default"`
					NodeSelector  map[string]string `yaml:"nodeSelector"`
					Version       string            `yaml:"version"`
					Manager       map[string]any    `yaml:"manager"`
					UpgradePolicy map[string]any    `yaml:"upgradePolicy"`
				} `yaml:"spec"`
			}
			if err := yaml.Unmarshal(rendered, &resource); err != nil {
				t.Fatal(err)
			}
			if resource.Spec.Version != tc.version {
				t.Fatalf("version = %q, want %q", resource.Spec.Version, tc.version)
			}
			if len(resource.Spec.Manager) == 0 || len(resource.Spec.UpgradePolicy) == 0 {
				t.Fatal("lost manager or upgrade policy")
			}
			if tc.policyName == nil {
				if resource.Metadata.Name != "default" || !resource.Spec.Default || len(resource.Spec.NodeSelector) != 0 {
					t.Fatalf("legacy default changed: %+v", resource)
				}
			} else {
				if resource.Metadata.Name != tc.policyName || resource.Spec.Default {
					t.Fatalf("pool identity/default changed: %+v", resource)
				}
				selector := tc.selector.(map[string]any)
				if len(resource.Spec.NodeSelector) != len(selector) {
					t.Fatalf("selector = %v, want %v", resource.Spec.NodeSelector, selector)
				}
				for key, value := range selector {
					if resource.Spec.NodeSelector[key] != value {
						t.Fatalf("selector = %v, want %v", resource.Spec.NodeSelector, selector)
					}
				}
			}
		})
	}
}
