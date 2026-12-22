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

package localformat_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/bundler/deployer/localformat"
	"aicr.run/pkg/bundler/gatemanifest"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/helm/helmtest"
)

const readinessHelmTimeout = 30 * time.Second

const gateTestYAML = `apiVersion: chainsaw.kyverno.io/v1alpha1
kind: Test
metadata:
  name: gpu-operator-readiness
`

// installValuesFileRE captures the second -f argument of a rendered install.sh.
var installValuesFileRE = regexp.MustCompile(`-f values\.yaml -f (\S+)`)

// TestReadinessGate_PlacementFromInstallTimeValues checks, with the helm binary
// and the values files install.sh passes, that the gate Job's placement follows
// values.yaml and the parent folder's cluster-values.yaml, minus keyless
// tolerations.
func TestReadinessGate_PlacementFromInstallTimeValues(t *testing.T) {
	helmtest.RequireBinary(t)

	keyed := corev1.Toleration{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "system", Effect: corev1.TaintEffectNoSchedule}
	const filledTolerations = `
    tolerations:
      - operator: Exists
      - key: dedicated
        operator: Equal
        value: system
        effect: NoSchedule
`
	nestedTolerations := "gpu-operator:\n  operator:" + strings.ReplaceAll(filledTolerations, "\n", "\n  ")
	const nestedRole = "gpu-operator:\n  operator:\n    nodeSelector:\n      role: system\n"
	selector := map[string]string{"role": "system"}
	dynamicTolerations := []string{"operator.tolerations"}
	dynamicRole := []string{"operator.nodeSelector.role"}

	tests := []struct {
		name            string
		vendor          bool
		values          map[string]any
		dynamicPaths    []string
		clusterValues   string
		wantSelector    map[string]string
		wantTolerations []corev1.Toleration
	}{
		{
			name:            "set selector and filled dynamic toleration",
			values:          map[string]any{"operator": map[string]any{"nodeSelector": map[string]any{"role": "system"}}},
			dynamicPaths:    dynamicTolerations,
			clusterValues:   "operator:" + filledTolerations,
			wantSelector:    selector,
			wantTolerations: []corev1.Toleration{keyed},
		},
		{
			name:            "vendored parent nests its cluster values under the chart name",
			vendor:          true,
			values:          map[string]any{"operator": map[string]any{"nodeSelector": map[string]any{"role": "system"}}},
			dynamicPaths:    dynamicTolerations,
			clusterValues:   nestedTolerations,
			wantSelector:    selector,
			wantTolerations: []corev1.Toleration{keyed},
		},
		{
			name:          "vendored sub-key dynamic selector leaves an empty top-level map",
			vendor:        true,
			values:        map[string]any{"operator": map[string]any{"nodeSelector": map[string]any{"role": "system"}}},
			dynamicPaths:  dynamicRole,
			clusterValues: nestedRole,
			wantSelector:  selector,
		},
		{
			name:          "vendored sub-key dynamic selector keeps static sibling keys",
			vendor:        true,
			values:        map[string]any{"operator": map[string]any{"nodeSelector": map[string]any{"role": "system", "tier": "infra"}}},
			dynamicPaths:  dynamicRole,
			clusterValues: nestedRole,
			wantSelector:  map[string]string{"role": "system", "tier": "infra"},
		},
		{
			name:   "vendored nested tolerations win over static tolerations",
			vendor: true,
			values: map[string]any{"operator": map[string]any{"tolerations": []any{
				map[string]any{"key": "other", "operator": "Exists", "effect": "NoSchedule"},
			}}},
			clusterValues:   nestedTolerations,
			wantTolerations: []corev1.Toleration{keyed},
		},
		{
			name:          "dynamic toleration left unfilled",
			values:        map[string]any{"operator": map[string]any{"nodeSelector": map[string]any{"role": "system"}}},
			dynamicPaths:  dynamicTolerations,
			clusterValues: "operator:\n  tolerations: \"\"\n",
			wantSelector:  selector,
		},
		{
			name:         "no placement values",
			dynamicPaths: dynamicTolerations,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			placement, err := gatemanifest.Placement{}.FromValues(gatemanifest.ValuesPaths{
				NodeSelector: "operator.nodeSelector",
				Tolerations:  "operator.tolerations",
			})
			if err != nil {
				t.Fatalf("FromValues: %v", err)
			}
			gate, err := gatemanifest.Render("gpu-operator", "ghcr.io/nvidia/aicr-gate:dev", []byte(gateTestYAML), config.DeployerHelm, placement, nil)
			if err != nil {
				t.Fatalf("Render: %v", err)
			}

			outDir := t.TempDir()
			res, err := localformat.Write(context.Background(), localformat.Options{
				OutputDir: outDir,
				Components: []localformat.Component{{
					Name:         "gpu-operator",
					Namespace:    "gpu-operator",
					Repository:   "https://helm.ngc.nvidia.com/nvidia",
					ChartName:    "gpu-operator",
					Version:      "v26.7.2",
					Values:       tt.values,
					DynamicPaths: tt.dynamicPaths,
				}},
				ComponentReadiness: map[string]map[string][]byte{"gpu-operator": {"readiness.yaml": gate}},
				VendorCharts:       tt.vendor,
				Puller:             &fakePuller{},
			})
			if err != nil {
				t.Fatalf("Write: %v", err)
			}
			if len(res.Folders) != 2 {
				t.Fatalf("want primary + readiness folders, got %d", len(res.Folders))
			}
			parentDir := filepath.Join(outDir, res.Folders[0].Dir)
			gateDir := filepath.Join(outDir, res.Folders[1].Dir)

			own, err := os.ReadFile(filepath.Join(gateDir, "cluster-values.yaml"))
			if err != nil {
				t.Fatalf("read gate cluster-values.yaml: %v", err)
			}
			if strings.Contains(string(own), "tolerations") {
				t.Errorf("gate folder's own cluster-values.yaml must be empty, got:\n%s", own)
			}
			if tt.clusterValues != "" {
				if err = os.WriteFile(filepath.Join(parentDir, "cluster-values.yaml"), []byte(tt.clusterValues), 0o600); err != nil {
					t.Fatalf("fill parent cluster-values.yaml: %v", err)
				}
			}

			install, err := os.ReadFile(filepath.Join(gateDir, "install.sh"))
			if err != nil {
				t.Fatalf("read install.sh: %v", err)
			}
			m := installValuesFileRE.FindStringSubmatch(string(install))
			if m == nil {
				t.Fatalf("install.sh layers no cluster values file:\n%s", install)
			}
			clusterValuesFile := strings.Trim(m[1], "'")
			if want := "../" + res.Folders[0].Dir + "/cluster-values.yaml"; clusterValuesFile != want {
				t.Fatalf("install.sh layers %q, want the parent's %q", clusterValuesFile, want)
			}

			ctx, cancel := context.WithTimeout(context.Background(), readinessHelmTimeout)
			defer cancel()
			cmd := exec.CommandContext(ctx, "helm", "template", "gpu-operator-readiness", ".",
				"--namespace", "gpu-operator", "-f", "values.yaml", "-f", clusterValuesFile)
			cmd.Dir = gateDir
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("helm template: %v\n%s", err, out)
			}

			job := renderedJob(t, out)
			podSpec := job.Spec.Template.Spec
			if !reflect.DeepEqual(podSpec.NodeSelector, tt.wantSelector) {
				t.Errorf("nodeSelector = %v, want %v", podSpec.NodeSelector, tt.wantSelector)
			}
			if !reflect.DeepEqual(podSpec.Tolerations, tt.wantTolerations) {
				t.Errorf("tolerations = %+v, want %+v", podSpec.Tolerations, tt.wantTolerations)
			}
		})
	}
}

func TestReadinessGate_ArgoCDJobRevisionFromValues(t *testing.T) {
	helmtest.RequireBinary(t)
	placement, err := (gatemanifest.Placement{}).FromValues(gatemanifest.ValuesPaths{
		NodeSelector: "operator.nodeSelector",
		Tolerations:  "operator.tolerations",
	})
	if err != nil {
		t.Fatal(err)
	}
	writeGate := func(t *testing.T, component, image, payload string) string {
		t.Helper()
		gate, err := gatemanifest.Render(component, image, []byte(payload), config.DeployerArgoCDHelm, placement, nil)
		if err != nil {
			t.Fatal(err)
		}
		outDir := t.TempDir()
		result, err := localformat.Write(t.Context(), localformat.Options{
			OutputDir: outDir,
			Components: []localformat.Component{{
				Name:       component,
				Namespace:  "gpu-operator",
				ChartName:  "gpu-operator",
				Version:    "v26.7.2",
				Repository: "https://helm.ngc.nvidia.com/nvidia",
			}},
			ComponentReadiness: map[string]map[string][]byte{component: {"readiness.yaml": gate}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(result.Folders) != 2 {
			t.Fatalf("Write: got %d folders, want 2", len(result.Folders))
		}
		return filepath.Join(outDir, result.Folders[1].Dir)
	}
	render := func(t *testing.T, gateDir string, args ...string) batchv1.Job {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), readinessHelmTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "helm", append([]string{"template", "gate", ".", "--namespace", "gpu-operator"}, args...)...)
		cmd.Dir = gateDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("helm template: %v\n%s", err, out)
		}
		return renderedJob(t, out)
	}
	const (
		component = "gpu-operator"
		image     = "ghcr.io/nvidia/aicr-gate:dev"
		baseline  = "operator.nodeSelector.pool=system"
	)
	gateDir := writeGate(t, component, image, gateTestYAML)
	base := render(t, gateDir, "--set", baseline)
	if base.Spec.Template.Spec.NodeSelector["pool"] != "system" || !strings.HasPrefix(base.Name, "gpu-operator-readiness-gate-") {
		t.Fatalf("baseline gate %q has node selector %v", base.Name, base.Spec.Template.Spec.NodeSelector)
	}
	for _, tt := range []struct {
		name string
		set  string
		same bool
	}{
		{name: "unchanged", set: baseline, same: true},
		{name: "unrelated input", set: baseline + ",driver.version=580", same: true},
		{name: "filtered keyless toleration", set: baseline + ",operator.tolerations[0].operator=Exists", same: true},
		{name: "selector", set: "operator.nodeSelector.pool=other"},
		{name: "nested selector", set: baseline + ",gpu-operator.operator.nodeSelector.pool=other"},
		{name: "keyed toleration", set: baseline + ",operator.tolerations[0].key=dedicated,operator.tolerations[0].operator=Exists"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := render(t, gateDir, "--set", tt.set)
			if (got.Name == base.Name) != tt.same {
				t.Errorf("Job %q vs %q, want same name = %v", got.Name, base.Name, tt.same)
			}
			if reflect.DeepEqual(got.Spec.Template, base.Spec.Template) != tt.same {
				t.Errorf("Job template equality does not match identity: same name = %v", got.Name == base.Name)
			}
		})
	}
	t.Run("empty selector matches absent", func(t *testing.T) {
		absent := render(t, gateDir)
		empty := render(t, gateDir, "--set-json", "operator.nodeSelector={}")
		if empty.Name != absent.Name || !reflect.DeepEqual(empty.Spec.Template, absent.Spec.Template) {
			t.Errorf("absent and empty selectors must render the same Job: %s vs %s", absent.Name, empty.Name)
		}
	})
	for _, tt := range []struct{ name, image, test string }{
		{name: "changed image", image: image + "-new", test: gateTestYAML},
		{name: "changed test", image: image, test: gateTestYAML + "# new revision\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := render(t, writeGate(t, component, tt.image, tt.test), "--set", baseline)
			if got.Name == base.Name {
				t.Errorf("changed inputs kept the Job name %q", got.Name)
			}
		})
	}
	t.Run("long name", func(t *testing.T) {
		got := render(t, writeGate(t, strings.Repeat("x", 60), image, gateTestYAML), "--set", baseline)
		if len(got.Name) != defaults.MaxK8sNameLength {
			t.Errorf("Job name %q has length %d, want %d", got.Name, len(got.Name), defaults.MaxK8sNameLength)
		}
	})
}

func renderedJob(t *testing.T, rendered []byte) batchv1.Job {
	t.Helper()
	for _, doc := range strings.Split(string(rendered), "\n---\n") {
		if !strings.Contains(doc, "\nkind: Job\n") {
			continue
		}
		var job batchv1.Job
		if err := yaml.UnmarshalStrict([]byte(doc), &job); err != nil {
			t.Fatalf("decode Job: %v\n%s", err, doc)
		}
		return job
	}
	t.Fatalf("no Job in helm output:\n%s", rendered)
	return batchv1.Job{}
}
