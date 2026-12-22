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

package helm

import (
	"bytes"
	"context"
	"flag"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/bundler/deployer"
	"aicr.run/pkg/bundler/deployer/deployertest"
	"aicr.run/pkg/bundler/deployer/localformat"
	"aicr.run/pkg/bundler/gatemanifest"
	"aicr.run/pkg/component"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
)

// update regenerates goldens under testdata/ when set via `go test -update`.
var update = flag.Bool("update", false, "update golden files")

// testDriverVersion is a test constant for driver version strings to satisfy goconst.
const testDriverVersion = "570.86.16"

// ---------------------------------------------------------------------------
// Smoke / basic Generate tests
// ---------------------------------------------------------------------------

func TestGenerate_NilRecipeResult(t *testing.T) {
	ctx := context.Background()

	g := &Generator{
		RecipeResult: nil,
	}

	_, err := g.Generate(ctx, t.TempDir())
	if err == nil {
		t.Error("expected error for nil recipe result")
	}
}

func TestGenerate_ContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before calling Generate

	g := &Generator{
		RecipeResult:    createTestRecipeResult(),
		ComponentValues: map[string]map[string]any{},
		Version:         "v1.0.0",
	}

	_, err := g.Generate(ctx, t.TempDir())
	if err == nil {
		t.Error("expected error for cancelled context")
	}
}

func TestGenerate_WithChecksums(t *testing.T) {
	ctx := context.Background()
	outputDir := t.TempDir()
	recipeFile := "recipe.yaml"
	if err := os.WriteFile(filepath.Join(outputDir, recipeFile), []byte("apiVersion: aicr.run/v1\nkind: Recipe\n"), 0600); err != nil {
		t.Fatalf("write %s: %v", recipeFile, err)
	}

	g := &Generator{
		RecipeResult: createTestRecipeResult(),
		ComponentValues: map[string]map[string]any{
			"cert-manager": {"crds": map[string]any{"enabled": true}},
			"gpu-operator": {"enabled": true},
		},
		Version:          "v1.0.0",
		IncludeChecksums: true,
		RecipeFile:       recipeFile,
	}

	output, err := g.Generate(ctx, outputDir)
	if err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	checksumPath := filepath.Join(outputDir, "checksums.txt")
	if _, statErr := os.Stat(checksumPath); os.IsNotExist(statErr) {
		t.Error("checksums.txt does not exist")
	}

	content, err := os.ReadFile(checksumPath)
	if err != nil {
		t.Fatalf("failed to read checksums.txt: %v", err)
	}
	str := string(content)

	for _, want := range []string{
		"README.md",
		"deploy.sh",
		recipeFile,
		filepath.Join("001-cert-manager", "values.yaml"),
	} {
		if !strings.Contains(str, want) {
			t.Errorf("checksums.txt missing %s", want)
		}
	}

	// Each line should carry a 64-char SHA256 hash.
	for line := range strings.SplitSeq(strings.TrimSpace(str), "\n") {
		parts := strings.Split(line, "  ")
		if len(parts) != 2 {
			t.Errorf("invalid checksum format: %s", line)
			continue
		}
		if len(parts[0]) != 64 {
			t.Errorf("expected 64 char hash, got %d: %s", len(parts[0]), parts[0])
		}
	}

	// checksums.txt is appended last.
	lastFile := output.Files[len(output.Files)-1]
	if !strings.HasSuffix(lastFile, "checksums.txt") {
		t.Errorf("expected last file to be checksums.txt, got %s", lastFile)
	}
}

func TestGenerateReportsLayout(t *testing.T) {
	// A standalone fixture rather than createTestRecipeResult() (shared by
	// most other tests in this file). ComponentRefs declaration order,
	// DeploymentOrder, and alphabetical component-name order are all
	// deliberately distinct here:
	//   - declaration: gpu-operator, cert-manager, nfd
	//   - DeploymentOrder: cert-manager, nfd, gpu-operator (the real
	//     dependency order — nfd labels nodes before gpu-operator consumes
	//     those labels)
	//   - alphabetical: cert-manager, gpu-operator, nfd
	// so the primaryOrder assertion below can only pass if Generate genuinely
	// honors DeploymentOrder rather than sorting by name or falling back to
	// declaration order (e.g. a dropped SortComponentRefsByDeploymentOrder
	// call).
	recipeResult := &recipe.RecipeResult{
		Kind:       "RecipeResult",
		APIVersion: "aicr.run/v1",
		Metadata:   recipe.RecipeResultMetadata{Version: "v0.1.0"},
		Criteria: &recipe.Criteria{
			Service:     "eks",
			Accelerator: "h100",
			Intent:      "training",
		},
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:      "gpu-operator",
				Namespace: "gpu-operator",
				Chart:     "gpu-operator",
				Version:   "v25.3.3",
				Source:    "https://helm.ngc.nvidia.com/nvidia",
			},
			{
				Name:      "cert-manager",
				Namespace: "cert-manager",
				Chart:     "cert-manager",
				Version:   "v1.17.2",
				Source:    "https://charts.jetstack.io",
			},
			{
				Name:      "nfd",
				Namespace: "node-feature-discovery",
				Chart:     "node-feature-discovery",
				Version:   "v0.16.4",
				Source:    "https://kubernetes-sigs.github.io/node-feature-discovery-charts",
			},
		},
		DeploymentOrder: []string{"cert-manager", "nfd", "gpu-operator"},
	}
	g := &Generator{
		RecipeResult: recipeResult,
		ComponentValues: map[string]map[string]any{
			"cert-manager": {"crds": map[string]any{"enabled": true}},
			"nfd":          {"enabled": true},
			"gpu-operator": {"enabled": true},
		},
		Version: "v1.0.0",
	}
	outputDir := t.TempDir()

	out, err := g.Generate(context.Background(), outputDir)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	if out.Entrypoint != "deploy.sh" {
		t.Errorf("Entrypoint = %q, want deploy.sh", out.Entrypoint)
	}
	if len(out.Releases) == 0 {
		t.Fatal("Generate reported no releases; the bundle index would be empty")
	}
	for _, r := range out.Releases {
		if r.Name == "" || r.Component == "" || r.Path == "" {
			t.Errorf("incomplete release entry: %+v", r)
		}
		if _, statErr := os.Stat(filepath.Join(outputDir, r.Path)); statErr != nil {
			t.Errorf("release %q claims path %q, which does not exist: %v", r.Name, r.Path, statErr)
		}
	}

	// Releases order is normative: consumers read deployment sequence from
	// list position, since the artifact carries no ordinal field. Extract
	// the primary releases (Name == Component; excludes injected -pre/-post/
	// -readiness entries) and confirm their relative order matches the
	// recipe's DeploymentOrder — a sort or reversal of out.Releases must
	// fail this check.
	var primaryOrder []string
	for _, r := range out.Releases {
		if r.Name == r.Component {
			primaryOrder = append(primaryOrder, r.Name)
		}
	}
	if !slices.Equal(primaryOrder, recipeResult.DeploymentOrder) {
		t.Errorf("primary release order = %v, want %v (recipe DeploymentOrder)",
			primaryOrder, recipeResult.DeploymentOrder)
	}
}

func TestGenerate_MissingRecipeFile(t *testing.T) {
	g := &Generator{
		RecipeResult: createTestRecipeResult(),
		ComponentValues: map[string]map[string]any{
			"cert-manager": {},
			"gpu-operator": {},
		},
		Version:    "v1.0.0",
		RecipeFile: "recipe.yaml",
	}

	_, err := g.Generate(context.Background(), t.TempDir())
	if err == nil {
		t.Fatal("Generate() with missing recipe file expected error, got nil")
	}
	if !strings.Contains(err.Error(), "failed to stat data file") {
		t.Errorf("Generate() error = %v, want missing file context", err)
	}
}

// TestGenerate_RemovesStaleUndeployScript verifies that regenerating a
// bundle over an output directory that already contains a top-level
// undeploy.sh from a pre-removal bundle deletes the stale file.
// localformat.Write only prunes NNN-* folders; without the explicit removal
// in Generate, an executable, unchecksummed undeploy.sh would survive
// regeneration and contradict the new README's uninstall guidance.
func TestGenerate_RemovesStaleUndeployScript(t *testing.T) {
	ctx := context.Background()
	outputDir := t.TempDir()

	stalePath := filepath.Join(outputDir, "undeploy.sh")
	if err := os.WriteFile(stalePath, []byte("#!/bin/bash\necho stale\n"), 0o755); err != nil {
		t.Fatalf("seed stale undeploy.sh: %v", err)
	}

	g := &Generator{
		RecipeResult:    createTestRecipeResult(),
		ComponentValues: map[string]map[string]any{"cert-manager": {}, "gpu-operator": {}},
		Version:         "v1.0.0",
	}
	if _, err := g.Generate(ctx, outputDir); err != nil {
		t.Fatalf("Generate: %v", err)
	}

	if _, err := os.Stat(stalePath); !os.IsNotExist(err) {
		t.Fatalf("expected stale undeploy.sh to be removed, stat err = %v", err)
	}
}

// TestGenerate_StaleUndeployRemovalErrorPropagates locks the stale-removal
// error path: if os.Remove fails with anything other than ENOENT (e.g.,
// the parent directory is not writable), Generate must surface the error
// rather than silently overwrite the rest of the bundle. Skips on
// platforms where revoking parent-dir write permission does not block
// unlink (notably when the test runs as root).
func TestGenerate_StaleUndeployRemovalErrorPropagates(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root; chmod 0o500 will not block unlink")
	}
	ctx := context.Background()
	outputDir := t.TempDir()

	stalePath := filepath.Join(outputDir, "undeploy.sh")
	if err := os.WriteFile(stalePath, []byte("#!/bin/bash\n"), 0o755); err != nil {
		t.Fatalf("seed stale undeploy.sh: %v", err)
	}
	// Drop write permission on the parent dir so os.Remove fails with
	// EACCES rather than the ENOENT case Generate intentionally swallows.
	if err := os.Chmod(outputDir, 0o500); err != nil {
		t.Fatalf("chmod outputDir read-only: %v", err)
	}
	t.Cleanup(func() {
		// Restore so t.TempDir's cleanup can recurse.
		_ = os.Chmod(outputDir, 0o755)
	})

	g := &Generator{
		RecipeResult:    createTestRecipeResult(),
		ComponentValues: map[string]map[string]any{"cert-manager": {}, "gpu-operator": {}},
		Version:         "v1.0.0",
	}
	_, err := g.Generate(ctx, outputDir)
	if err == nil {
		t.Fatal("expected Generate to fail when stale undeploy.sh cannot be removed")
	}
	if !strings.Contains(err.Error(), "failed to remove stale undeploy.sh") {
		t.Errorf("expected error to mention stale undeploy.sh removal, got: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Deploy-script behavior tests
// ---------------------------------------------------------------------------

func TestGenerate_DeployScriptExecutable(t *testing.T) {
	ctx := context.Background()
	outputDir := t.TempDir()

	g := &Generator{
		RecipeResult: createTestRecipeResult(),
		ComponentValues: map[string]map[string]any{
			"cert-manager": {},
			"gpu-operator": {},
		},
		Version: "v1.0.0",
	}

	_, err := g.Generate(ctx, outputDir)
	if err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	deployPath := filepath.Join(outputDir, "deploy.sh")
	info, statErr := os.Stat(deployPath)
	if os.IsNotExist(statErr) {
		t.Fatal("deploy.sh does not exist")
	}
	if info.Mode()&0111 == 0 {
		t.Errorf("deploy.sh is not executable, mode: %o", info.Mode())
	}

	content, err := os.ReadFile(deployPath)
	if err != nil {
		t.Fatalf("failed to read deploy.sh: %v", err)
	}
	script := string(content)
	if !strings.HasPrefix(script, "#!/usr/bin/env bash") {
		t.Error("deploy.sh missing shebang")
	}
	// Assertions on the orchestration script's structural markers. The inner
	// per-component `helm upgrade --install` now lives in each folder's
	// install.sh (rendered by localformat), so the structural markers here are
	// the generic install loop, retry helpers, and flag handling.
	for _, want := range []string{
		"set -euo pipefail",
		"MAX_RETRIES=5",
		"backoff_seconds()",
		"cleanup_helm_hooks()",
		"HELM_TIMEOUT=",
		"NO_WAIT=",
		"--retries",
		"ASYNC_COMPONENTS=", // async-skip policy lives here
		"bash install.sh",   // generic install loop invokes each folder's install.sh
	} {
		if !strings.Contains(script, want) {
			t.Errorf("deploy.sh missing %q", want)
		}
	}
}

// TestGenerate_DeployScript_DRARestartGatedOnDriverOwnership pins the
// fix for #2135's review follow-up: live cluster state alone (absent
// DaemonSet + no labeled node) cannot tell "driver is host-managed" apart
// from "driver is operator-managed but the migration gate hasn't converged
// yet" — the latter must block the DRA kubelet-plugin restart rather than
// running it unguarded, or it reproduces the invalid-CDI/ContainerCreating
// failure (#973). DriverOwnership is derived at bundle time from
// gpu-operator's/gpu-operator-ocp's effective driver.enabled and threaded
// into the rendered script, so this only needs to check the generated
// text — no live cluster required.
func TestGenerate_DeployScript_DRARestartGatedOnDriverOwnership(t *testing.T) {
	recipeResult := func() *recipe.RecipeResult {
		return &recipe.RecipeResult{
			Kind:       "RecipeResult",
			APIVersion: "aicr.run/v1alpha2",
			Metadata:   recipe.RecipeResultMetadata{Version: "v0.1.0"},
			Criteria: &recipe.Criteria{
				Service:     "eks",
				Accelerator: "h100",
				Intent:      "training",
			},
			ComponentRefs: []recipe.ComponentRef{
				{
					Name:      "gpu-operator",
					Namespace: "gpu-operator",
					Chart:     "gpu-operator",
					Version:   "v25.3.3",
					Source:    "https://helm.ngc.nvidia.com/nvidia",
				},
				{
					Name:      "nvidia-dra-driver-gpu",
					Namespace: "nvidia-dra-driver",
					Chart:     "nvidia-dra-driver-gpu",
					Version:   "0.4.1",
					Source:    "https://helm.ngc.nvidia.com/nvidia",
				},
			},
			DeploymentOrder: []string{"gpu-operator", "nvidia-dra-driver-gpu"},
		}
	}

	tests := []struct {
		name string
		// variant selects the recipe shape: "" canonical, "ocp" OCP
		// component names throughout, "dra-only" a bundle carrying no
		// gpu-operator component at all.
		variant         string
		componentValues map[string]map[string]any
		wantContains    []string
		wantNotContains []string
	}{
		{
			name: "operator-managed driver with neither signal observable skips wait like host-managed",
			componentValues: map[string]map[string]any{
				"gpu-operator": {
					"driver": map[string]any{"enabled": true},
				},
				"nvidia-dra-driver-gpu": {},
			},
			wantContains: []string{
				`SKIP_RESTART="false"`,
				`DRIVER_OWNERSHIP="operator"`,
				`driver DaemonSet not present and no nodes labeled nvidia.com/gpu.deploy.driver=true; skipping migration wait`,
				`SKIP_RESTART=true`,
				`if [[ -n "${DRA_DS}" && "${SKIP_RESTART}" != "true" ]]; then`,
				`no nodes labeled nvidia.com/gpu.deploy.driver=true yet; skipping migration wait and DRA restart`,
				`blocking the DRA plugin restart until the migration completes`,
			},
			wantNotContains: []string{
				`blocking the DRA plugin restart until the driver rollout is detectable`,
			},
		},
		{
			// A host-managed driver renders no probe at all. Both gates read
			// live state that cannot distinguish "no migration is possible"
			// from "a migration has not become observable yet": the operator
			// creates no DaemonSet, yet still labels the nodes it tracks, so
			// a rendered wait stalls for its full timeout and then fails
			// closed on a migration that can never run (#3115).
			name: "host-managed driver renders no migration probe and cannot stall",
			componentValues: map[string]map[string]any{
				"gpu-operator": {
					"driver": map[string]any{"enabled": false},
				},
				"nvidia-dra-driver-gpu": {},
			},
			wantContains: []string{
				`gpu-operator manages no driver (driver.enabled=false); skipping migration wait`,
				`SKIP_RESTART="false"`,
				`if [[ -n "${DRA_DS}" && "${SKIP_RESTART}" != "true" ]]; then`,
			},
			wantNotContains: []string{
				`blocking the DRA plugin restart until the driver rollout is detectable`,
				// No probe, no wait, and nothing that can set the retry
				// signal for this component. The label name still appears
				// in the gate preamble and the global retry hint, so match
				// the probe and the wait rather than the label alone.
				`DRIVER_OWNERSHIP=`,
				`get nodes -l nvidia.com/gpu.deploy.driver=true -o name`,
				`gpu-driver-upgrade-state`,
				`--timeout=15m`,
				`NEEDS_RETRY="${NEEDS_RETRY} nvidia-dra-driver-gpu"`,
			},
		},
		{
			// The chart defaults driver.enabled to true, so values that
			// never mention the driver still install one. Defaulting the
			// other way would skip the migration wait on a rollout that
			// is actually happening, which is the #973 failure the gate
			// exists to prevent — the opposite and worse direction than
			// the #3115 stall. No in-tree recipe omits the key; this
			// pins the derivation, not a shipped configuration.
			name: "driver section absent defaults to operator-managed and renders the probe",
			componentValues: map[string]map[string]any{
				"gpu-operator":          {},
				"nvidia-dra-driver-gpu": {},
			},
			wantContains: []string{
				`DRIVER_OWNERSHIP="operator"`,
				`get nodes -l nvidia.com/gpu.deploy.driver=true -o name`,
				`gpu-driver-upgrade-state`,
				`--timeout=15m`,
				`NEEDS_RETRY="${NEEDS_RETRY} nvidia-dra-driver-gpu"`,
			},
			wantNotContains: []string{
				`gpu-operator manages no driver (driver.enabled=false); skipping migration wait`,
			},
		},
		{
			name: "driver.enabled key absent defaults to operator-managed and renders the probe",
			componentValues: map[string]map[string]any{
				"gpu-operator": {
					"driver": map[string]any{},
				},
				"nvidia-dra-driver-gpu": {},
			},
			wantContains: []string{
				`DRIVER_OWNERSHIP="operator"`,
				`get nodes -l nvidia.com/gpu.deploy.driver=true -o name`,
				`gpu-driver-upgrade-state`,
				`--timeout=15m`,
				`NEEDS_RETRY="${NEEDS_RETRY} nvidia-dra-driver-gpu"`,
			},
			wantNotContains: []string{
				`gpu-operator manages no driver (driver.enabled=false); skipping migration wait`,
			},
		},
		{
			// A bundle with no gpu-operator component says nothing about
			// who installs the driver, so it must not be read as
			// host-managed: the driver may be externally managed and
			// mid-rollout, and skipping the wait there is the #973
			// failure. The node label is not usable evidence either,
			// because nothing in this bundle applies it — only an
			// observed DaemonSet is.
			name:    "DRA-only bundle falls back to live state instead of assuming host-managed",
			variant: "dra-only",
			componentValues: map[string]map[string]any{
				"nvidia-dra-driver-gpu": {},
			},
			wantContains: []string{
				`DRIVER_OWNERSHIP="unknown"`,
				`get nodes -l nvidia.com/gpu.deploy.driver=true -o name`,
				`driver ownership is external, skipping migration wait`,
				`gpu-driver-upgrade-state`,
			},
			wantNotContains: []string{
				// The host-managed message would claim an explicit
				// driver.enabled=false this bundle never expressed.
				`gpu-operator manages no driver (driver.enabled=false); skipping migration wait`,
			},
		},
		{
			name:    "OCP DRA component renders its own guard and skips the wait the same way when neither signal is observable",
			variant: "ocp",
			componentValues: map[string]map[string]any{
				"gpu-operator-ocp": {
					"driver": map[string]any{"enabled": true},
				},
				"nvidia-dra-driver-gpu-ocp": {},
			},
			wantContains: []string{
				`if [[ "${name}" == "nvidia-dra-driver-gpu-ocp" ]]; then`,
				`SKIP_RESTART="false"`,
				`driver DaemonSet not present and no nodes labeled nvidia.com/gpu.deploy.driver=true; skipping migration wait`,
				`SKIP_RESTART=true`,
				`blocking the DRA plugin restart until the migration completes`,
			},
			wantNotContains: []string{
				`if [[ "${name}" == "nvidia-dra-driver-gpu" ]]; then`,
				`blocking the DRA plugin restart until the driver rollout is detectable`,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			outputDir := t.TempDir()

			rr := recipeResult()
			switch tt.variant {
			case "dra-only":
				rr = &recipe.RecipeResult{
					Kind:       "RecipeResult",
					APIVersion: "aicr.run/v1alpha2",
					Metadata:   recipe.RecipeResultMetadata{Version: "v0.1.0"},
					Criteria: &recipe.Criteria{
						Service:     "eks",
						Accelerator: "h100",
						Intent:      "training",
					},
					ComponentRefs: []recipe.ComponentRef{
						{
							Name:      "nvidia-dra-driver-gpu",
							Namespace: "nvidia-dra-driver",
							Chart:     "nvidia-dra-driver-gpu",
							Version:   "0.4.1",
							Source:    "https://helm.ngc.nvidia.com/nvidia",
						},
					},
					DeploymentOrder: []string{"nvidia-dra-driver-gpu"},
				}
			case "ocp":
				rr = &recipe.RecipeResult{
					Kind:       "RecipeResult",
					APIVersion: "aicr.run/v1alpha2",
					Metadata:   recipe.RecipeResultMetadata{Version: "v0.1.0"},
					Criteria: &recipe.Criteria{
						Service:     "ocp",
						Accelerator: "h100",
						Intent:      "training",
					},
					ComponentRefs: []recipe.ComponentRef{
						{
							Name:      "gpu-operator-ocp",
							Namespace: "gpu-operator",
							Chart:     "gpu-operator",
							Version:   "",
							Source:    "",
						},
						{
							Name:      "nvidia-dra-driver-gpu-ocp",
							Namespace: "nvidia-dra-driver",
							Chart:     "nvidia-dra-driver-gpu",
							Version:   "0.4.1",
							Source:    "https://helm.ngc.nvidia.com/nvidia",
						},
					},
					DeploymentOrder: []string{"gpu-operator-ocp", "nvidia-dra-driver-gpu-ocp"},
				}
			}

			g := &Generator{
				RecipeResult:    rr,
				ComponentValues: tt.componentValues,
				Version:         "v1.0.0",
			}

			if _, err := g.Generate(ctx, outputDir); err != nil {
				t.Fatalf("Generate failed: %v", err)
			}

			content, err := os.ReadFile(filepath.Join(outputDir, "deploy.sh"))
			if err != nil {
				t.Fatalf("failed to read deploy.sh: %v", err)
			}
			script := string(content)

			for _, want := range tt.wantContains {
				if !strings.Contains(script, want) {
					t.Errorf("deploy.sh missing %q", want)
				}
			}
			for _, notWant := range tt.wantNotContains {
				if strings.Contains(script, notWant) {
					t.Errorf("deploy.sh unexpectedly contains %q", notWant)
				}
			}
		})
	}
}

// TestGenerate_DeployScriptRendersValidBash pins the regression from PR
// #2346's review: the per-component DRA guard's closing `fi` was dropped in
// a restructure, and because the goldens compare rendered bytes rather than
// parsing them, that broke every bundle containing a DRA component (OCP or
// canonical) without failing any existing test. This renders deploy.sh for
// both the canonical and OCP recipe shapes and asserts the result is valid
// bash via `bash -n`, so a reintroduced syntax error fails CI directly
// instead of only showing up at actual deploy time.
func TestGenerate_DeployScriptRendersValidBash(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available in PATH; skipping syntax check")
	}

	canonicalRecipeResult := &recipe.RecipeResult{
		Kind:       "RecipeResult",
		APIVersion: "aicr.run/v1alpha2",
		Metadata:   recipe.RecipeResultMetadata{Version: "v0.1.0"},
		Criteria: &recipe.Criteria{
			Service:     "eks",
			Accelerator: "h100",
			Intent:      "training",
		},
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:      "gpu-operator",
				Namespace: "gpu-operator",
				Chart:     "gpu-operator",
				Version:   "v25.3.3",
				Source:    "https://helm.ngc.nvidia.com/nvidia",
			},
			{
				Name:      "nvidia-dra-driver-gpu",
				Namespace: "nvidia-dra-driver",
				Chart:     "nvidia-dra-driver-gpu",
				Version:   "0.4.1",
				Source:    "https://helm.ngc.nvidia.com/nvidia",
			},
		},
		DeploymentOrder: []string{"gpu-operator", "nvidia-dra-driver-gpu"},
	}

	ocpRecipeResult := &recipe.RecipeResult{
		Kind:       "RecipeResult",
		APIVersion: "aicr.run/v1alpha2",
		Metadata:   recipe.RecipeResultMetadata{Version: "v0.1.0"},
		Criteria: &recipe.Criteria{
			Service:     "ocp",
			Accelerator: "h100",
			Intent:      "training",
		},
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:      "gpu-operator-ocp",
				Namespace: "gpu-operator",
				Chart:     "gpu-operator",
			},
			{
				Name:      "nvidia-dra-driver-gpu-ocp",
				Namespace: "nvidia-dra-driver",
				Chart:     "nvidia-dra-driver-gpu",
				Version:   "0.4.1",
				Source:    "https://helm.ngc.nvidia.com/nvidia",
			},
		},
		DeploymentOrder: []string{"gpu-operator-ocp", "nvidia-dra-driver-gpu-ocp"},
	}

	tests := []struct {
		name            string
		recipeResult    *recipe.RecipeResult
		componentValues map[string]map[string]any
	}{
		{
			name:         "canonical DRA component, operator-managed driver",
			recipeResult: canonicalRecipeResult,
			componentValues: map[string]map[string]any{
				"gpu-operator":          {"driver": map[string]any{"enabled": true}},
				"nvidia-dra-driver-gpu": {},
			},
		},
		{
			name:         "canonical DRA component, host-managed driver",
			recipeResult: canonicalRecipeResult,
			componentValues: map[string]map[string]any{
				"gpu-operator":          {"driver": map[string]any{"enabled": false}},
				"nvidia-dra-driver-gpu": {},
			},
		},
		{
			name:         "OCP DRA component, operator-managed driver",
			recipeResult: ocpRecipeResult,
			componentValues: map[string]map[string]any{
				"gpu-operator-ocp":          {"driver": map[string]any{"enabled": true}},
				"nvidia-dra-driver-gpu-ocp": {},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			outputDir := t.TempDir()

			g := &Generator{
				RecipeResult:    tt.recipeResult,
				ComponentValues: tt.componentValues,
				Version:         "v1.0.0",
			}

			if _, err := g.Generate(ctx, outputDir); err != nil {
				t.Fatalf("Generate failed: %v", err)
			}

			deployPath := filepath.Join(outputDir, "deploy.sh")
			cmd := exec.Command("bash", "-n", deployPath)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Errorf("rendered deploy.sh failed bash -n syntax check: %v\noutput:\n%s", err, out)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Property tests (helpers and data-shape preservation)
// ---------------------------------------------------------------------------

// TestReverseReleases verifies that reverseReleases projects every emitted
// localformat.Folder (including injected *-pre / *-post auxiliaries) into a
// (release, namespace) pair in reverse-install order. The bundle README
// uses this to enumerate every helm uninstall command — recipe-component
// order alone misses the auxiliary folders the deploy.sh loop installs.
func TestReverseReleases(t *testing.T) {
	tests := []struct {
		name string
		in   []localformat.Folder
		want []releaseRef
	}{
		{
			name: "empty",
			in:   nil,
			want: []releaseRef{},
		},
		{
			name: "single primary",
			in: []localformat.Folder{
				{Name: "cert-manager", Namespace: "cert-manager"},
			},
			want: []releaseRef{
				{Name: "cert-manager", Namespace: "cert-manager"},
			},
		},
		{
			name: "pre + primary + post",
			in: []localformat.Folder{
				{Name: "gpu-operator-pre", Namespace: "gpu-operator"},
				{Name: "gpu-operator", Namespace: "gpu-operator"},
				{Name: "gpu-operator-post", Namespace: "gpu-operator"},
			},
			want: []releaseRef{
				{Name: "gpu-operator-post", Namespace: "gpu-operator"},
				{Name: "gpu-operator", Namespace: "gpu-operator"},
				{Name: "gpu-operator-pre", Namespace: "gpu-operator"},
			},
		},
		{
			name: "multi-component reversal",
			in: []localformat.Folder{
				{Name: "cert-manager", Namespace: "cert-manager"},
				{Name: "gpu-operator", Namespace: "gpu-operator"},
				{Name: "nvsentinel", Namespace: "nvsentinel"},
			},
			want: []releaseRef{
				{Name: "nvsentinel", Namespace: "nvsentinel"},
				{Name: "gpu-operator", Namespace: "gpu-operator"},
				{Name: "cert-manager", Namespace: "cert-manager"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := reverseReleases(tt.in)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("reverseReleases() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBuildComponentDataListRejectsUnsafeNames(t *testing.T) {
	g := &Generator{
		RecipeResult: &recipe.RecipeResult{
			ComponentRefs: []recipe.ComponentRef{
				{Name: "../etc/passwd", Version: "v1.0.0", Source: "https://evil.com"},
			},
		},
	}

	_, err := g.buildComponentDataList()
	if err == nil {
		t.Error("expected error for unsafe component name, got nil")
	}
}

func TestBuildComponentDataList_NamespaceAndChart(t *testing.T) {
	const (
		gpuOp   = "gpu-operator"
		certMgr = "cert-manager"
		unknown = "unknown"
	)

	g := &Generator{
		RecipeResult: &recipe.RecipeResult{
			ComponentRefs: []recipe.ComponentRef{
				{Name: gpuOp, Namespace: gpuOp, Chart: gpuOp, Version: "v1.0.0", Source: "https://example.com"},
				{Name: certMgr, Namespace: certMgr, Chart: certMgr, Version: "v1.0.0", Source: "https://example.com"},
				{Name: unknown, Version: "v1.0.0", Source: "https://example.com"},
			},
		},
	}

	components, err := g.buildComponentDataList()
	if err != nil {
		t.Fatalf("buildComponentDataList failed: %v", err)
	}

	for _, comp := range components {
		switch comp.Name {
		case gpuOp:
			if comp.Namespace != gpuOp {
				t.Errorf("gpu-operator namespace = %q, want %q", comp.Namespace, gpuOp)
			}
			if comp.ChartName != gpuOp {
				t.Errorf("gpu-operator chart = %q, want %q", comp.ChartName, gpuOp)
			}
		case certMgr:
			if comp.Namespace != certMgr {
				t.Errorf("cert-manager namespace = %q, want %q", comp.Namespace, certMgr)
			}
		case unknown:
			if comp.Namespace != "" {
				t.Errorf("unknown namespace = %q, want empty", comp.Namespace)
			}
			if comp.ChartName != unknown {
				t.Errorf("unknown chart = %q, want %q (fallback to name)", comp.ChartName, unknown)
			}
		}
	}
}

// TestNormalizeVersionWithDefault / TestSortComponentNamesByDeploymentOrder /
// TestIsSafePathComponent / TestSafeJoin live in pkg/bundler/deployer; not
// duplicated here.

// ---------------------------------------------------------------------------
// Determinism and no-timestamp
// ---------------------------------------------------------------------------

// TestGenerate_Reproducible verifies bundle generation is deterministic.
func TestGenerate_Reproducible(t *testing.T) {
	ctx := context.Background()

	g := &Generator{
		RecipeResult: createTestRecipeResult(),
		ComponentValues: map[string]map[string]any{
			"cert-manager": {"crds": map[string]any{"enabled": true}},
			"gpu-operator": {
				"driver": map[string]any{"enabled": true},
			},
		},
		Version: "v1.0.0",
	}

	var fileContents [2]map[string]string

	for i := range 2 {
		outputDir := t.TempDir()
		if _, err := g.Generate(ctx, outputDir); err != nil {
			t.Fatalf("iteration %d: Generate() error = %v", i, err)
		}

		fileContents[i] = make(map[string]string)
		err := filepath.Walk(outputDir, func(path string, info os.FileInfo, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if info.IsDir() {
				return nil
			}
			content, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			relPath, _ := filepath.Rel(outputDir, path)
			fileContents[i][relPath] = string(content)
			return nil
		})
		if err != nil {
			t.Fatalf("iteration %d: failed to walk directory: %v", i, err)
		}
	}

	if len(fileContents[0]) != len(fileContents[1]) {
		t.Errorf("different number of files: iteration 1 has %d, iteration 2 has %d",
			len(fileContents[0]), len(fileContents[1]))
	}
	for filename, content1 := range fileContents[0] {
		content2, exists := fileContents[1][filename]
		if !exists {
			t.Errorf("file %s exists in iteration 1 but not iteration 2", filename)
			continue
		}
		if content1 != content2 {
			t.Errorf("file %s has different content between iterations:\n--- iteration 1 ---\n%s\n--- iteration 2 ---\n%s",
				filename, content1, content2)
		}
	}
}

// TestGenerate_NoTimestampInOutput verifies no timestamps are embedded.
func TestGenerate_NoTimestampInOutput(t *testing.T) {
	ctx := context.Background()
	outputDir := t.TempDir()

	g := &Generator{
		RecipeResult: createTestRecipeResult(),
		ComponentValues: map[string]map[string]any{
			"cert-manager": {},
			"gpu-operator": {},
		},
		Version: "v1.0.0",
	}

	if _, err := g.Generate(ctx, outputDir); err != nil {
		t.Fatalf("Generate() error = %v", err)
	}

	timestampPatterns := []string{
		"GeneratedAt:",
		"generated_at:",
		"timestamp:",
		"Timestamp:",
	}

	err := filepath.Walk(outputDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() {
			return nil
		}
		content, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		s := string(content)
		relPath, _ := filepath.Rel(outputDir, path)
		for _, pattern := range timestampPatterns {
			if strings.Contains(s, pattern) {
				t.Errorf("file %s contains timestamp pattern %q", relPath, pattern)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("failed to walk directory: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Internal generators (generateDeployScript)
// ---------------------------------------------------------------------------

// TestGenerateDeployScript_ContextCanceled exercises the early-return
// ctx.Err() check inside generateDeployScript. Generate() short-circuits at
// localformat.Write before reaching the helpers, so the helper's own ctx
// guard requires a direct call to cover.
func TestGenerateDeployScript_ContextCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	g := &Generator{Version: "v1.0.0"}
	if _, _, err := g.generateDeployScript(ctx, nil, t.TempDir()); err == nil {
		t.Fatal("expected error on canceled context")
	}
}

// TestGenerate_InvalidOutputDir verifies Generate fails cleanly when the
// supplied outputDir cannot be created (parent directory does not exist
// and isn't writable). Other Generate-level error paths (nil RecipeResult,
// canceled context) are covered by their own focused tests.
func TestGenerate_InvalidOutputDir(t *testing.T) {
	g := &Generator{
		RecipeResult: createTestRecipeResult(),
		ComponentValues: map[string]map[string]any{
			"cert-manager": {},
			"gpu-operator": {},
		},
		Version: "v1.0.0",
	}

	// /nonexistent/path/... requires creating /nonexistent/, which is not
	// writable by an unprivileged process.
	_, err := g.Generate(context.Background(), "/nonexistent/path/that/does/not/exist")
	if err == nil {
		t.Fatal("expected error on uncreatable output directory, got nil")
	}
}

// ---------------------------------------------------------------------------
// Dynamic values
// ---------------------------------------------------------------------------

func TestGenerate_DynamicValues(t *testing.T) {
	tests := []struct {
		name                string
		dynamicValues       map[string][]string
		componentValues     map[string]map[string]any
		wantClusterContains string // substring expected in gpu-operator/cluster-values.yaml
		wantValuesLacksPath string // substring that should NOT be in gpu-operator/values.yaml
	}{
		{
			name:          "no dynamic values — cluster-values.yaml still generated (empty)",
			dynamicValues: nil,
			componentValues: map[string]map[string]any{
				"cert-manager": {"crds": map[string]any{"enabled": true}},
				"gpu-operator": {"driver": map[string]any{"version": testDriverVersion, "enabled": true}},
			},
		},
		{
			name: "dynamic values present — extracted into cluster-values.yaml",
			dynamicValues: map[string][]string{
				"gpu-operator": {"driver.version"},
			},
			componentValues: map[string]map[string]any{
				"cert-manager": {"crds": map[string]any{"enabled": true}},
				"gpu-operator": {"driver": map[string]any{"version": testDriverVersion, "enabled": true}},
			},
			wantClusterContains: "version",
			wantValuesLacksPath: `version: "570.86.16"`,
		},
		{
			name: "dynamic path not in values",
			dynamicValues: map[string][]string{
				"gpu-operator": {"nonexistent.path"},
			},
			componentValues: map[string]map[string]any{
				"cert-manager": {"crds": map[string]any{"enabled": true}},
				"gpu-operator": {"driver": map[string]any{"enabled": true}},
			},
			wantClusterContains: "nonexistent",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			outputDir := t.TempDir()

			g := &Generator{
				RecipeResult:    createTestRecipeResult(),
				ComponentValues: tt.componentValues,
				Version:         "v1.0.0",
				DynamicValues:   tt.dynamicValues,
			}
			if _, err := g.Generate(ctx, outputDir); err != nil {
				t.Fatalf("Generate failed: %v", err)
			}

			gpuCluster := filepath.Join(outputDir, "002-gpu-operator", "cluster-values.yaml")
			if _, err := os.Stat(gpuCluster); os.IsNotExist(err) {
				t.Fatal("gpu-operator/cluster-values.yaml should always exist")
			}
			if tt.wantClusterContains != "" {
				content := readFile(t, gpuCluster)
				if !strings.Contains(content, tt.wantClusterContains) {
					t.Errorf("cluster-values.yaml missing %q, got:\n%s", tt.wantClusterContains, content)
				}
			}
			if tt.wantValuesLacksPath != "" {
				content := readFile(t, filepath.Join(outputDir, "002-gpu-operator", "values.yaml"))
				if strings.Contains(content, tt.wantValuesLacksPath) {
					t.Errorf("values.yaml should not contain %q after dynamic split, got:\n%s", tt.wantValuesLacksPath, content)
				}
			}

			// cert-manager also always has cluster-values.yaml (every component gets one).
			if _, err := os.Stat(filepath.Join(outputDir, "001-cert-manager", "cluster-values.yaml")); os.IsNotExist(err) {
				t.Error("cert-manager should have cluster-values.yaml")
			}
		})
	}
}

func TestGenerate_DynamicValuesContentVerification(t *testing.T) {
	ctx := context.Background()
	outputDir := t.TempDir()

	g := &Generator{
		RecipeResult: createTestRecipeResult(),
		ComponentValues: map[string]map[string]any{
			"cert-manager": {"crds": map[string]any{"enabled": true}},
			"gpu-operator": {
				"driver": map[string]any{
					"version": testDriverVersion,
					"enabled": true,
				},
				"toolkit": map[string]any{
					"version": "1.17.4",
				},
			},
		},
		Version: "v1.0.0",
		DynamicValues: map[string][]string{
			"gpu-operator": {"driver.version", "toolkit.version"},
		},
	}

	if _, err := g.Generate(ctx, outputDir); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	cluster := readFile(t, filepath.Join(outputDir, "002-gpu-operator", "cluster-values.yaml"))
	if !strings.Contains(cluster, testDriverVersion) {
		t.Errorf("cluster-values.yaml missing driver.version, got:\n%s", cluster)
	}
	if !strings.Contains(cluster, "1.17.4") {
		t.Errorf("cluster-values.yaml missing toolkit.version, got:\n%s", cluster)
	}

	values := readFile(t, filepath.Join(outputDir, "002-gpu-operator", "values.yaml"))
	if strings.Contains(values, testDriverVersion) {
		t.Errorf("values.yaml should not contain driver.version, got:\n%s", values)
	}
	if strings.Contains(values, "1.17.4") {
		t.Errorf("values.yaml should not contain toolkit.version, got:\n%s", values)
	}
	if !strings.Contains(values, "enabled") {
		t.Errorf("values.yaml should still contain driver.enabled, got:\n%s", values)
	}
}

func TestSetNestedValue(t *testing.T) {
	tests := []struct {
		name     string
		path     string
		value    any
		wantKeys []string
	}{
		{
			name:     "single level",
			path:     "version",
			value:    "1.0.0",
			wantKeys: []string{"version"},
		},
		{
			name:     "nested path",
			path:     "driver.version",
			value:    testDriverVersion,
			wantKeys: []string{"driver"},
		},
		{
			name:     "deeply nested",
			path:     "a.b.c",
			value:    "deep",
			wantKeys: []string{"a"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := make(map[string]any)
			component.SetValueByPath(m, tt.path, tt.value)
			for _, key := range tt.wantKeys {
				if _, ok := m[key]; !ok {
					t.Errorf("missing key %q in result map", key)
				}
			}
		})
	}

	t.Run("verify nested structure", func(t *testing.T) {
		m := make(map[string]any)
		component.SetValueByPath(m, "driver.version", testDriverVersion)
		driver, ok := m["driver"].(map[string]any)
		if !ok {
			t.Fatal("driver should be a map")
		}
		if driver["version"] != testDriverVersion {
			t.Errorf("driver.version = %v, want 570.86.16", driver["version"])
		}
	})

	t.Run("multiple paths same parent", func(t *testing.T) {
		m := make(map[string]any)
		component.SetValueByPath(m, "driver.version", testDriverVersion)
		component.SetValueByPath(m, "driver.enabled", true)
		driver, ok := m["driver"].(map[string]any)
		if !ok {
			t.Fatal("driver should be a map")
		}
		if driver["version"] != testDriverVersion {
			t.Errorf("driver.version = %v, want 570.86.16", driver["version"])
		}
		if driver["enabled"] != true {
			t.Errorf("driver.enabled = %v, want true", driver["enabled"])
		}
	})
}

func TestGenerate_DynamicValuesDeeplyNested(t *testing.T) {
	ctx := context.Background()
	outputDir := t.TempDir()

	g := &Generator{
		RecipeResult: createTestRecipeResult(),
		ComponentValues: map[string]map[string]any{
			"cert-manager": {"crds": map[string]any{"enabled": true}},
			"gpu-operator": {
				"a": map[string]any{
					"b": map[string]any{
						"c": map[string]any{
							"d": "deep-value",
						},
					},
				},
				"driver": map[string]any{"enabled": true},
			},
		},
		Version: "v1.0.0",
		DynamicValues: map[string][]string{
			"gpu-operator": {"a.b.c.d"},
		},
	}

	if _, err := g.Generate(ctx, outputDir); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	cluster := readFile(t, filepath.Join(outputDir, "002-gpu-operator", "cluster-values.yaml"))
	if !strings.Contains(cluster, "deep-value") {
		t.Errorf("cluster-values.yaml missing deeply nested value, got:\n%s", cluster)
	}

	var clusterMap map[string]any
	if err := yaml.Unmarshal([]byte(cluster), &clusterMap); err != nil {
		t.Fatalf("failed to parse cluster-values.yaml: %v", err)
	}

	a, ok := clusterMap["a"].(map[string]any)
	if !ok {
		t.Fatal("expected 'a' to be a map in cluster-values.yaml")
	}
	b, ok := a["b"].(map[string]any)
	if !ok {
		t.Fatal("expected 'a.b' to be a map in cluster-values.yaml")
	}
	c, ok := b["c"].(map[string]any)
	if !ok {
		t.Fatal("expected 'a.b.c' to be a map in cluster-values.yaml")
	}
	d, ok := c["d"]
	if !ok {
		t.Fatal("expected 'a.b.c.d' to exist in cluster-values.yaml")
	}
	if d != "deep-value" {
		t.Errorf("a.b.c.d = %v, want 'deep-value'", d)
	}

	values := readFile(t, filepath.Join(outputDir, "002-gpu-operator", "values.yaml"))
	if strings.Contains(values, "deep-value") {
		t.Errorf("values.yaml should not contain deep-value after split, got:\n%s", values)
	}
	if !strings.Contains(values, "enabled") {
		t.Errorf("values.yaml should still contain driver.enabled, got:\n%s", values)
	}
}

func TestGenerate_DynamicValuesWithSetOverride(t *testing.T) {
	ctx := context.Background()
	outputDir := t.TempDir()

	g := &Generator{
		RecipeResult: createTestRecipeResult(),
		ComponentValues: map[string]map[string]any{
			"cert-manager": {"crds": map[string]any{"enabled": true}},
			"gpu-operator": {
				"driver": map[string]any{
					"version": "999.99.99",
					"enabled": true,
				},
			},
		},
		Version: "v1.0.0",
		DynamicValues: map[string][]string{
			"gpu-operator": {"driver.version"},
		},
	}

	if _, err := g.Generate(ctx, outputDir); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	cluster := readFile(t, filepath.Join(outputDir, "002-gpu-operator", "cluster-values.yaml"))
	if !strings.Contains(cluster, "999.99.99") {
		t.Errorf("cluster-values.yaml should contain --set override 999.99.99, got:\n%s", cluster)
	}

	values := readFile(t, filepath.Join(outputDir, "002-gpu-operator", "values.yaml"))
	if strings.Contains(values, "999.99.99") {
		t.Errorf("values.yaml should not contain 999.99.99 after dynamic split, got:\n%s", values)
	}
	if !strings.Contains(values, "enabled") {
		t.Errorf("values.yaml should still contain driver.enabled, got:\n%s", values)
	}
}

func TestGenerate_DynamicValuesRoundTrip(t *testing.T) {
	ctx := context.Background()
	outputDir := t.TempDir()

	g := &Generator{
		RecipeResult: createTestRecipeResult(),
		ComponentValues: map[string]map[string]any{
			"cert-manager": {"crds": map[string]any{"enabled": true}},
			"gpu-operator": {
				"driver":  map[string]any{"version": testDriverVersion, "enabled": true},
				"toolkit": map[string]any{"version": "1.17.4", "enabled": true},
				"gds":     map[string]any{"enabled": false},
			},
		},
		Version: "v1.0.0",
		DynamicValues: map[string][]string{
			"gpu-operator": {"driver.version", "toolkit.version"},
		},
	}

	if _, err := g.Generate(ctx, outputDir); err != nil {
		t.Fatalf("Generate failed: %v", err)
	}

	var staticValues map[string]any
	if err := yaml.Unmarshal([]byte(readFile(t, filepath.Join(outputDir, "002-gpu-operator", "values.yaml"))), &staticValues); err != nil {
		t.Fatalf("failed to parse values.yaml: %v", err)
	}

	var dynamicValues map[string]any
	if err := yaml.Unmarshal([]byte(readFile(t, filepath.Join(outputDir, "002-gpu-operator", "cluster-values.yaml"))), &dynamicValues); err != nil {
		t.Fatalf("failed to parse cluster-values.yaml: %v", err)
	}

	// Merge simulates `helm install -f values.yaml -f cluster-values.yaml`.
	merged := deepMerge(staticValues, dynamicValues)

	driverMerged, ok := merged["driver"].(map[string]any)
	if !ok {
		t.Fatal("merged result missing 'driver' map")
	}
	if driverMerged["version"] != testDriverVersion {
		t.Errorf("merged driver.version = %v, want 570.86.16", driverMerged["version"])
	}
	if driverMerged["enabled"] != true {
		t.Errorf("merged driver.enabled = %v, want true", driverMerged["enabled"])
	}

	toolkitMerged, ok := merged["toolkit"].(map[string]any)
	if !ok {
		t.Fatal("merged result missing 'toolkit' map")
	}
	if toolkitMerged["version"] != "1.17.4" {
		t.Errorf("merged toolkit.version = %v, want 1.17.4", toolkitMerged["version"])
	}
	if toolkitMerged["enabled"] != true {
		t.Errorf("merged toolkit.enabled = %v, want true", toolkitMerged["enabled"])
	}

	gdsMerged, ok := merged["gds"].(map[string]any)
	if !ok {
		t.Fatal("merged result missing 'gds' map")
	}
	if gdsMerged["enabled"] != false {
		t.Errorf("merged gds.enabled = %v, want false", gdsMerged["enabled"])
	}
}

// deepMerge recursively merges src into dst. src values take precedence.
func deepMerge(dst, src map[string]any) map[string]any {
	result := make(map[string]any)
	maps.Copy(result, dst)
	for k, v := range src {
		if srcMap, ok := v.(map[string]any); ok {
			if dstMap, ok := result[k].(map[string]any); ok {
				result[k] = deepMerge(dstMap, srcMap)
				continue
			}
		}
		result[k] = v
	}
	return result
}

// TestGenerate_DoesNotMutateComponentValues verifies Generate does not
// mutate the caller's ComponentValues map.
func TestGenerate_DoesNotMutateComponentValues(t *testing.T) {
	ctx := context.Background()
	outputDir := t.TempDir()

	originalValues := map[string]map[string]any{
		"gpu-operator": {
			"driver": map[string]any{"version": testDriverVersion, "enabled": true},
		},
	}

	g := &Generator{
		RecipeResult:    createTestRecipeResult(),
		ComponentValues: originalValues,
		Version:         "test",
		DynamicValues: map[string][]string{
			"gpu-operator": {"driver.version"},
		},
	}

	if _, err := g.Generate(ctx, outputDir); err != nil {
		t.Fatalf("Generate() error = %v", err)
	}

	driver, ok := originalValues["gpu-operator"]["driver"].(map[string]any)
	if !ok {
		t.Fatal("original driver should still be a map")
	}
	if _, hasVersion := driver["version"]; !hasVersion {
		t.Error("original driver.version was mutated (removed) — deep copy is missing")
	}
}

// TestGenerate_DataFiles verifies external data files are included in
// checksums output and path traversal is rejected.
func TestGenerate_DataFiles(t *testing.T) {
	t.Run("valid data file included in output", func(t *testing.T) {
		ctx := context.Background()
		outputDir := t.TempDir()

		// Create a data file on disk so checksum generation can read it.
		dataDir := filepath.Join(outputDir, "data")
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dataDir, "overrides.yaml"), []byte("key: value"), 0o600); err != nil {
			t.Fatal(err)
		}

		g := &Generator{
			RecipeResult: createTestRecipeResult(),
			ComponentValues: map[string]map[string]any{
				"cert-manager": {},
				"gpu-operator": {},
			},
			Version:   "v1.0.0",
			DataFiles: []string{"data/overrides.yaml"},
		}

		output, err := g.Generate(ctx, outputDir)
		if err != nil {
			t.Fatalf("Generate() error = %v", err)
		}
		found := false
		for _, f := range output.Files {
			if strings.HasSuffix(f, "data/overrides.yaml") {
				found = true
				break
			}
		}
		if !found {
			t.Error("data file not included in output.Files")
		}
	})

	t.Run("path traversal rejected", func(t *testing.T) {
		ctx := context.Background()
		outputDir := t.TempDir()

		g := &Generator{
			RecipeResult: createTestRecipeResult(),
			ComponentValues: map[string]map[string]any{
				"cert-manager": {},
				"gpu-operator": {},
			},
			Version:   "v1.0.0",
			DataFiles: []string{"../../../etc/passwd"},
		}

		_, err := g.Generate(ctx, outputDir)
		if err == nil {
			t.Fatal("Generate() should reject path traversal in DataFiles")
		}
		if !strings.Contains(err.Error(), "escapes base directory") {
			t.Errorf("expected path-escape error from SafeJoin, got: %v", err)
		}
	})
}

// TestGenerate_UpgradeNotice checks where a non-empty notice lands, with and
// without a Constraints section. The README goldens pin only the empty-notice,
// constraint-free rendering.
func TestGenerate_UpgradeNotice(t *testing.T) {
	const notice = "## Before You Upgrade\n\nNOTICE-SENTINEL\n\n"
	tests := []struct {
		name        string
		constraints []recipe.Constraint
	}{
		{"without constraints", nil},
		{"with constraints", []recipe.Constraint{{Name: "K8s.server.version", Value: ">= 1.32"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rr := createTestRecipeResult()
			rr.Constraints = tt.constraints
			outputDir := t.TempDir()
			g := &Generator{
				RecipeResult: rr,
				ComponentValues: map[string]map[string]any{
					"cert-manager": {},
					"gpu-operator": {},
				},
				Version:       "v1.0.0",
				UpgradeNotice: notice,
			}
			if _, err := g.Generate(context.Background(), outputDir); err != nil {
				t.Fatalf("Generate() error = %v", err)
			}
			readme := readFile(t, filepath.Join(outputDir, "README.md"))
			idx := strings.Index(readme, notice)
			if idx < 0 {
				t.Fatalf("README missing upgrade notice:\n%s", readme)
			}
			if ci := strings.Index(readme, "## Components"); ci < 0 || ci > idx {
				t.Errorf("upgrade notice must follow the Components section:\n%s", readme)
			}
			if tt.constraints != nil {
				if ci := strings.Index(readme, "## Constraints"); ci < 0 || ci > idx {
					t.Errorf("upgrade notice must follow the Constraints section:\n%s", readme)
				}
			}
			if !strings.HasPrefix(readme[idx+len(notice):], "## Quick Start") {
				t.Errorf("upgrade notice must directly precede ## Quick Start:\n%s", readme)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Golden-file bundle tests
// ---------------------------------------------------------------------------
//
// These tests assert full-tree equivalence of the rendered bundle against
// committed goldens under testdata/<scenario>/. Regenerate with:
//
//   go test ./pkg/bundler/deployer/helm/... -run TestBundleGolden -update
//
// The goldens double as reference examples of what a rendered bundle looks
// like for each common shape: upstream-helm-only, manifest-only, mixed
// (upstream + raw manifests → primary + -post folder), kai-scheduler (async
// block), and nodewright-operator (pre-install taint cleanup block).

func TestBundleGolden_UpstreamHelmOnly(t *testing.T) {
	outDir := t.TempDir()
	g := &Generator{
		RecipeResult: singleComponentRecipe(
			"cert-manager", "cert-manager", "cert-manager", "v1.17.2",
			"https://charts.jetstack.io"),
		ComponentValues: map[string]map[string]any{
			"cert-manager": {"crds": map[string]any{"enabled": true}},
		},
		Version: "v1.0.0",
	}
	if _, err := g.Generate(context.Background(), outDir); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	assertBundleGolden(t, outDir, "testdata/upstream_helm_only")
}

func TestBundleGolden_ManifestOnly(t *testing.T) {
	outDir := t.TempDir()
	g := &Generator{
		RecipeResult: &recipe.RecipeResult{
			Kind:       "RecipeResult",
			APIVersion: "aicr.run/v1",
			Metadata:   recipe.RecipeResultMetadata{Version: "v0.1.0"},
			ComponentRefs: []recipe.ComponentRef{
				{Name: "skyhook-customizations", Namespace: "skyhook"},
			},
			DeploymentOrder: []string{"skyhook-customizations"},
		},
		ComponentValues: map[string]map[string]any{"skyhook-customizations": {}},
		ComponentPostManifests: map[string]map[string][]byte{
			"skyhook-customizations": {
				"components/skyhook-customizations/manifests/customization.yaml": []byte(`# Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.

apiVersion: v1
kind: ConfigMap
metadata:
  name: customization
`),
			},
		},
		Version: "v1.0.0",
	}
	if _, err := g.Generate(context.Background(), outDir); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	assertBundleGolden(t, outDir, "testdata/manifest_only")
}

// TestBundleGolden_MixedGPUOperator exercises the full three-phase
// emission: pre (Namespace manifest) + primary (upstream gpu-operator
// chart) + post (dcgm-exporter manifest). Locks in the lexicographic
// ordering 001-gpu-operator-pre/, 002-gpu-operator/, 003-gpu-operator-post/
// the deploy.sh glob iterates in install order.
func TestBundleGolden_MixedGPUOperator(t *testing.T) {
	outDir := t.TempDir()
	g := &Generator{
		RecipeResult: singleComponentRecipe(
			"gpu-operator", "privileged-gpu-operator", "gpu-operator", "v25.3.3",
			"https://helm.ngc.nvidia.com/nvidia"),
		ComponentValues: map[string]map[string]any{
			"gpu-operator": {"driver": map[string]any{"enabled": true}},
		},
		ComponentPreManifests: map[string]map[string][]byte{
			"gpu-operator": {
				"components/gpu-operator/manifests/talos-namespace.yaml": []byte(`# Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.

apiVersion: v1
kind: Namespace
metadata:
  name: privileged-gpu-operator
  labels:
    pod-security.kubernetes.io/enforce: privileged
`),
			},
		},
		ComponentPostManifests: map[string]map[string][]byte{
			"gpu-operator": {
				"components/gpu-operator/manifests/dcgm-exporter.yaml": []byte(`# Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.

apiVersion: v1
kind: Service
metadata:
  name: dcgm-exporter
`),
			},
		},
		Version: "v1.0.0",
	}
	if _, err := g.Generate(context.Background(), outDir); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	assertBundleGolden(t, outDir, "testdata/mixed_gpu_operator")
}

func TestBundleGolden_KaiSchedulerPresent(t *testing.T) {
	outDir := t.TempDir()
	g := &Generator{
		RecipeResult: &recipe.RecipeResult{
			Kind:       "RecipeResult",
			APIVersion: "aicr.run/v1",
			Metadata:   recipe.RecipeResultMetadata{Version: "v0.1.0"},
			ComponentRefs: []recipe.ComponentRef{
				{
					Name:      "kai-scheduler",
					Namespace: "kai-scheduler",
					Chart:     "kai-scheduler",
					Version:   "v0.14.1",
					Source:    "oci://ghcr.io/kai-scheduler/kai-scheduler",
				},
			},
			DeploymentOrder: []string{"kai-scheduler"},
		},
		ComponentValues: map[string]map[string]any{"kai-scheduler": {}},
		Version:         "v1.0.0",
	}
	if _, err := g.Generate(context.Background(), outDir); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	assertBundleGolden(t, outDir, "testdata/kai_scheduler_present")
}

func TestBundleGolden_NodewrightPresent(t *testing.T) {
	outDir := t.TempDir()
	// Mirror the production registry: component name "nodewright-operator"
	// but the upstream chart is still named "skyhook-operator". This shape
	// is what real recipes have post-rename — the registry component name
	// drives the name-matched taint cleanup blocks; the chart name drives
	// helm install.
	g := &Generator{
		RecipeResult: singleComponentRecipe(
			"nodewright-operator", "skyhook", "skyhook-operator", "v0.1.0",
			"https://example.invalid/charts"),
		ComponentValues: map[string]map[string]any{"nodewright-operator": {}},
		Version:         "v1.0.0",
	}
	if _, err := g.Generate(context.Background(), outDir); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	assertBundleGolden(t, outDir, "testdata/nodewright_present")
}

// TestBundleGolden_MixedWithPre exercises the pre-injection path:
// a component with ComponentPreManifests (no post manifests) and an
// upstream Helm chart emits exactly two folders in order:
//
//	001-foo-pre/   (local-helm wrapping the namespace manifest)
//	002-foo/       (upstream Helm primary)
//
// Install ordering: pre runs before primary, the opposite of post.
func TestBundleGolden_MixedWithPre(t *testing.T) {
	outDir := t.TempDir()
	g := &Generator{
		RecipeResult: singleComponentRecipe(
			"foo", "privileged-foo", "foo", "v1.0.0",
			"https://example.com/charts"),
		ComponentValues: map[string]map[string]any{"foo": {}},
		ComponentPreManifests: map[string]map[string][]byte{
			"foo": {
				"components/foo/manifests/talos-namespace.yaml": []byte(`# Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.

apiVersion: v1
kind: Namespace
metadata:
  name: privileged-foo
  labels:
    pod-security.kubernetes.io/enforce: privileged
`),
			},
		},
		Version: "v1.0.0",
	}
	if _, err := g.Generate(context.Background(), outDir); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	assertBundleGolden(t, outDir, "testdata/mixed_with_pre")
}

// TestBundleGolden_OwnsCRDs covers a component the registry marks ownsCRDs:
// the folder gains an apply-crds.sh and install.sh invokes it ahead of
// `helm upgrade`. Helm never updates a chart's crds/ directory on upgrade, so
// without the script a bumped chart runs its new controller against the
// day-one schema (#2525).
//
// The ref matches the registry pin exactly; UsesRegistryChart disqualifies
// anything else, which TestBundleGolden_OwnsCRDsChartOverride covers.
func TestBundleGolden_OwnsCRDs(t *testing.T) {
	outDir := t.TempDir()
	g := &Generator{
		RecipeResult: singleComponentRecipe(
			"k8s-aibom", "k8s-aibom-system", "k8s-aibom", "1.7.1",
			"oci://ghcr.io/googlecloudplatform/charts"),
		ComponentValues: map[string]map[string]any{
			"k8s-aibom": {"replicaCount": 1},
		},
		Version: "v1.0.0",
	}
	if _, err := g.Generate(context.Background(), outDir); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	assertBundleGolden(t, outDir, "testdata/owns_crds")
}

// TestBundleGolden_OwnsCRDsChartOverride is the guard's negative case: the
// same ownsCRDs component pointed at a different chart version. No
// apply-crds.sh, and install.sh is byte-identical to any other component's.
// The audit the flag records covers one specific chart, so carrying the flag
// to an unaudited one is the destructive case the opt-in design exists to
// avoid.
func TestBundleGolden_OwnsCRDsChartOverride(t *testing.T) {
	outDir := t.TempDir()
	g := &Generator{
		RecipeResult: singleComponentRecipe(
			"k8s-aibom", "k8s-aibom-system", "k8s-aibom", "1.2.0",
			"oci://ghcr.io/googlecloudplatform/charts"),
		ComponentValues: map[string]map[string]any{
			"k8s-aibom": {"replicaCount": 1},
		},
		Version: "v1.0.0",
	}
	if _, err := g.Generate(context.Background(), outDir); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	assertBundleGolden(t, outDir, "testdata/owns_crds_chart_override")
}

// TestBundleGolden_ReadinessGate pins the readiness folder a helm bundle
// ships, which until now had no golden at all.
//
// The absence was the bug's cover. gatemanifest.Render annotates the gate Job
// as a post-install,post-upgrade hook with
// hook-delete-policy: before-hook-creation, and both annotations are
// load-bearing under plain Helm:
//
//   - the hook is what makes deploy.sh block. It passes --wait without
//     --wait-for-jobs, which is correct only because --wait blocks on hook
//     completion. A bare Job under --wait alone returns as soon as the object
//     exists, so the "gate" would let dependents start against a cluster it
//     has not finished checking.
//
//   - before-hook-creation is what makes it re-run. A Job's spec.template is
//     immutable, so an identical manifest is a no-op patch; without the
//     delete-and-recreate the gate asserts once, at install, and every
//     subsequent upgrade ships unverified.
//
// A golden here fails loudly if either annotation is stripped again.
func TestBundleGolden_ReadinessGate(t *testing.T) {
	gate, err := gatemanifest.Render("foo", "nvcr.io/nvidia/aicr:v1.0.0",
		[]byte("apiVersion: chainsaw.kyverno.io/v1alpha1\nkind: Test\n"),
		config.DeployerHelm, gatemanifest.Placement{}, nil)
	if err != nil {
		t.Fatalf("render gate manifest: %v", err)
	}

	outDir := t.TempDir()
	g := &Generator{
		RecipeResult: singleComponentRecipe(
			"foo", "foo", "foo", "v1.0.0", "https://example.com/charts"),
		ComponentValues: map[string]map[string]any{"foo": {}},
		ComponentReadiness: map[string]map[string][]byte{
			"foo": {"readiness.yaml": gate},
		},
		Version: "v1.0.0",
	}
	if _, genErr := g.Generate(context.Background(), outDir); genErr != nil {
		t.Fatalf("Generate: %v", genErr)
	}
	assertBundleGolden(t, outDir, "testdata/readiness_gate")

	// Stated as an assertion as well as a golden: a golden diff shows that
	// bytes moved, not which promise broke.
	job, readErr := os.ReadFile(filepath.Join(outDir, "002-foo-readiness", "templates", "readiness.yaml"))
	if readErr != nil {
		t.Fatalf("read gate manifest from bundle: %v", readErr)
	}
	for _, want := range []string{
		"helm.sh/hook: post-install,post-upgrade",
		"helm.sh/hook-delete-policy: before-hook-creation",
	} {
		if !strings.Contains(string(job), want) {
			t.Errorf("the shipped gate lost %q:\n%s", want, job)
		}
	}
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// readFile reads a file or fails the test with a clear message.
func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// singleComponentRecipe builds a RecipeResult with exactly one Helm component.
func singleComponentRecipe(name, namespace, chart, version, source string) *recipe.RecipeResult {
	return &recipe.RecipeResult{
		Kind:       "RecipeResult",
		APIVersion: "aicr.run/v1",
		Metadata:   recipe.RecipeResultMetadata{Version: "v0.1.0"},
		ComponentRefs: []recipe.ComponentRef{
			{Name: name, Namespace: namespace, Chart: chart, Version: version, Source: source},
		},
		DeploymentOrder: []string{name},
	}
}

func createTestRecipeResult() *recipe.RecipeResult {
	return &recipe.RecipeResult{
		Kind:       "RecipeResult",
		APIVersion: "aicr.run/v1",
		Metadata:   recipe.RecipeResultMetadata{Version: "v0.1.0"},
		Criteria: &recipe.Criteria{
			Service:     "eks",
			Accelerator: "h100",
			Intent:      "training",
		},
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:      "cert-manager",
				Namespace: "cert-manager",
				Chart:     "cert-manager",
				Version:   "v1.17.2",
				Source:    "https://charts.jetstack.io",
			},
			{
				Name:      "gpu-operator",
				Namespace: "gpu-operator",
				Chart:     "gpu-operator",
				Version:   "v25.3.3",
				Source:    "https://helm.ngc.nvidia.com/nvidia",
			},
		},
		DeploymentOrder: []string{"cert-manager", "gpu-operator"},
	}
}

// assertBundleGolden verifies outDir matches the committed bundle at goldenDir.
// With -update, overwrites goldenDir with the tree in outDir. Verifies both
// directions: every golden file exists in outDir, and vice versa.
func assertBundleGolden(t *testing.T, outDir, goldenDir string) {
	t.Helper()
	actual := listBundleFiles(t, outDir)

	if *update {
		// Remove the prior golden tree so stale files don't linger. Keep the
		// directory so the writer logic below can mkdir subdirs below it.
		if err := os.RemoveAll(goldenDir); err != nil {
			t.Fatalf("remove golden dir: %v", err)
		}
		for _, rel := range actual {
			src := filepath.Join(outDir, rel)
			dst := filepath.Join(goldenDir, rel)
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", filepath.Dir(dst), err)
			}
			content, err := os.ReadFile(src)
			if err != nil {
				t.Fatalf("read actual %s: %v", src, err)
			}
			if err := os.WriteFile(dst, content, 0o644); err != nil {
				t.Fatalf("write golden %s: %v", dst, err)
			}
		}
		return
	}

	// Compare file lists.
	golden := listBundleFiles(t, goldenDir)
	if !reflect.DeepEqual(actual, golden) {
		t.Fatalf("bundle file tree differs from %s:\n  actual: %v\n  golden: %v\n(run with -update to regenerate)",
			goldenDir, actual, golden)
	}

	// Byte-compare each file.
	for _, rel := range actual {
		got, err := os.ReadFile(filepath.Join(outDir, rel))
		if err != nil {
			t.Fatalf("read actual %s: %v", rel, err)
		}
		want, err := os.ReadFile(filepath.Join(goldenDir, rel))
		if err != nil {
			t.Fatalf("read golden %s: %v", rel, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s differs from golden:\n--- got ---\n%s\n--- want ---\n%s", rel, got, want)
		}
	}
}

// listBundleFiles walks dir and returns sorted relative paths of regular files.
func listBundleFiles(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	err := filepath.Walk(dir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			// Return an empty list if the root does not exist yet — in -update
			// mode the golden dir may not be present on first run.
			if os.IsNotExist(walkErr) && path == dir {
				return filepath.SkipDir
			}
			return walkErr
		}
		if info.Mode().IsRegular() {
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
	sort.Strings(files)
	return files
}

// Ensure deployer package is referenced so unused-import rules are satisfied.
var _ = deployer.SortComponentRefsByDeploymentOrder

// TestDeployScript_RemediationHintCarriesConnection pins that the
// copy-pasteable remediation commands deploy.sh prints target the cluster the
// script just inspected, and survive shell-hostile values intact.
//
// Those commands finalize namespaces and delete webhooks, APIServices, and
// CRDs. An operator pastes them into a different shell, so a hint that names
// neither the kubeconfig nor the context resolves against whatever ambient
// cluster that shell happens to select: a destructive command aimed at the
// wrong cluster. A cluster chosen through KUBECONFIG alone has an empty
// KUBE_CONTEXT, which is exactly the case a context-only hint loses.
//
// Asserting on the rendered text would prove nothing about quoting, so the
// hint is evaluated by a real shell against a stub kubectl that records argv
// one element per line.
func TestDeployScript_RemediationHintCarriesConnection(t *testing.T) {
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	outputDir := t.TempDir()
	g := &Generator{
		RecipeResult:    createTestRecipeResult(),
		ComponentValues: map[string]map[string]any{"cert-manager": {}},
		Version:         "v1.0.0",
	}
	if _, genErr := g.Generate(context.Background(), outputDir); genErr != nil {
		t.Fatalf("Generate failed: %v", genErr)
	}
	script, err := os.ReadFile(filepath.Join(outputDir, "deploy.sh"))
	if err != nil {
		t.Fatalf("read deploy.sh: %v", err)
	}

	// Lift the hint construction out of deploy.sh rather than reimplementing
	// it, so this fails if the shipped block stops carrying either value.
	lines := strings.Split(string(script), "\n")
	start := slices.IndexFunc(lines, func(l string) bool { return l == `KUBECONFIG_PREFIX=""` })
	if start < 0 {
		t.Fatalf("deploy.sh no longer starts the hint with KUBECONFIG_PREFIX=\"\"")
	}
	end := start
	for end < len(lines) && !strings.HasPrefix(lines[end], "# ====") {
		end++
	}
	hintBlock := strings.Join(lines[start:end], "\n")
	if !strings.Contains(hintBlock, "KUBECONFIG") || !strings.Contains(hintBlock, "KUBE_CONTEXT") {
		t.Fatalf("hint block references only one half of the connection:\n%s", hintBlock)
	}

	dir := t.TempDir()
	argvFile := filepath.Join(dir, "argv")
	binDir := filepath.Join(dir, "bin")
	if mkErr := os.MkdirAll(binDir, 0o750); mkErr != nil {
		t.Fatalf("mkdir: %v", mkErr)
	}
	// One argv element per line, so a value split by the shell is visible as
	// extra lines rather than hidden inside a flattened "$*".
	kubeconfigFile := filepath.Join(dir, "kubeconfig-seen")
	stub := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argvFile +
		"\nprintf '%s' \"${KUBECONFIG:-}\" > " + kubeconfigFile + "\n"
	if wErr := os.WriteFile(filepath.Join(binDir, "kubectl"), []byte(stub), 0o700); wErr != nil {
		t.Fatalf("write stub: %v", wErr)
	}

	// Both values carry a space and shell syntax; unquoted interpolation
	// would split them and could execute the substitution.
	// The canary is a bare redirection rather than `touch`, because PATH holds
	// only the stub: an external binary would fail to resolve and the check
	// would pass whether or not the substitution ran.
	const (
		wantKubeconfig = "/tmp/my configs/$(>pwned).yaml"
		wantContext    = "kind aicr;echo pwned"
	)
	harness := filepath.Join(dir, "hint.sh")
	body := "#!/usr/bin/env bash\nset -euo pipefail\n" + hintBlock +
		"\neval \"${KUBECTL_HINT} delete ns doomed\"\n"
	if wErr := os.WriteFile(harness, []byte(body), 0o700); wErr != nil {
		t.Fatalf("write harness: %v", wErr)
	}

	cmd := exec.Command(bashPath, harness)
	// Without this the harness inherits the test process working directory,
	// so an executed substitution writes its canary into the package source
	// tree and the assertion below inspects an empty directory.
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"PATH="+binDir,
		"KUBECONFIG="+wantKubeconfig,
		"KUBE_CONTEXT="+wantContext,
	)
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("hint failed to evaluate: %v\n%s", runErr, out)
	}

	raw, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatalf("kubectl stub never ran (%v)", err)
	}
	got := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	// The kubeconfig rides as an assignment, not a flag: KUBECONFIG is a
	// :-separated merge list and --kubeconfig takes a single file.
	want := []string{
		"--context", wantContext,
		"delete", "ns", "doomed",
	}
	if !slices.Equal(got, want) {
		t.Errorf("remediation hint argv mismatch\ngot:  %q\nwant: %q", got, want)
	}
	seen, err := os.ReadFile(kubeconfigFile)
	if err != nil {
		t.Fatalf("stub recorded no KUBECONFIG: %v", err)
	}
	if string(seen) != wantKubeconfig {
		t.Errorf("kubectl resolved KUBECONFIG %q, want %q", seen, wantKubeconfig)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "pwned")); statErr == nil {
		t.Error("command substitution in a connection value executed")
	}
}

// KUBECONFIG is documented as a :-separated merge list, but --kubeconfig takes
// a single file: handed a list it resolves an empty config and still exits 0,
// so a remediation command carrying it as a flag would silently act on no
// cluster at all rather than the one deploy.sh just inspected.
func TestDeployScript_RemediationHintPreservesMergedKubeconfig(t *testing.T) {
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}

	outputDir := t.TempDir()
	g := &Generator{
		RecipeResult:    createTestRecipeResult(),
		ComponentValues: map[string]map[string]any{"cert-manager": {}},
		Version:         "v1.0.0",
	}
	if _, genErr := g.Generate(context.Background(), outputDir); genErr != nil {
		t.Fatalf("Generate failed: %v", genErr)
	}
	script, readErr := os.ReadFile(filepath.Join(outputDir, "deploy.sh"))
	if readErr != nil {
		t.Fatalf("read deploy.sh: %v", readErr)
	}
	lines := strings.Split(string(script), "\n")
	start := slices.IndexFunc(lines, func(l string) bool { return l == `KUBECONFIG_PREFIX=""` })
	if start < 0 {
		t.Fatalf("hint block not found")
	}
	end := start
	for end < len(lines) && !strings.HasPrefix(lines[end], "# ====") {
		end++
	}

	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if mkErr := os.MkdirAll(binDir, 0o750); mkErr != nil {
		t.Fatalf("mkdir: %v", mkErr)
	}
	// argv, not the inherited environment: the harness exports KUBECONFIG
	// either way, so only the absence of a --kubeconfig flag distinguishes
	// the assignment form from the flag form this replaced.
	seenFile := filepath.Join(dir, "seen")
	stub := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + seenFile +
		"\nprintf '%s' \"${KUBECONFIG:-}\" > " + seenFile + ".env\n"
	if wErr := os.WriteFile(filepath.Join(binDir, "kubectl"), []byte(stub), 0o700); wErr != nil {
		t.Fatalf("write stub: %v", wErr)
	}

	const merged = "/home/u/.kube/config:/home/u/.kube/extra.yaml"
	harness := filepath.Join(dir, "hint.sh")
	body := "#!/usr/bin/env bash\nset -euo pipefail\n" + strings.Join(lines[start:end], "\n") +
		"\neval \"${KUBECTL_HINT} get ns\"\n"
	if wErr := os.WriteFile(harness, []byte(body), 0o700); wErr != nil {
		t.Fatalf("write harness: %v", wErr)
	}
	cmd := exec.Command(bashPath, harness)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PATH="+binDir, "KUBECONFIG="+merged, "KUBE_CONTEXT=")
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("hint failed to evaluate: %v\n%s", runErr, out)
	}

	rawArgv, statErr := os.ReadFile(seenFile)
	if statErr != nil {
		t.Fatalf("kubectl stub never ran: %v", statErr)
	}
	argv := strings.Split(strings.TrimRight(string(rawArgv), "\n"), "\n")
	if slices.Contains(argv, "--kubeconfig") {
		t.Errorf("hint passed the merge list as --kubeconfig, which resolves an "+
			"empty config and exits 0; argv: %q", argv)
	}
	env, envErr := os.ReadFile(seenFile + ".env")
	if envErr != nil || string(env) != merged {
		t.Errorf("kubectl resolved KUBECONFIG %q (err %v), want %q", env, envErr, merged)
	}
}

// TestDeployScript_DriverDaemonSetLookupDrainsKubectl pins that the driver
// DaemonSet lookup reads kubectl's whole listing. Under pipefail, a reader that
// exits at its first match turns kubectl's SIGPIPE into exit 141 and aborts the
// deploy. The rendered line runs against a stub kubectl that keeps writing.
func TestDeployScript_DriverDaemonSetLookupDrainsKubectl(t *testing.T) {
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	rr := createTestRecipeResult()
	rr.ComponentRefs = append(rr.ComponentRefs, recipe.ComponentRef{
		Name:      "nvidia-dra-driver-gpu",
		Namespace: "nvidia-dra-driver",
		Chart:     "nvidia-dra-driver-gpu",
		Version:   "0.4.1",
		Source:    "https://helm.ngc.nvidia.com/nvidia",
	})
	rr.DeploymentOrder = append(rr.DeploymentOrder, "nvidia-dra-driver-gpu")
	outputDir := t.TempDir()
	g := &Generator{
		RecipeResult: rr,
		ComponentValues: map[string]map[string]any{
			"gpu-operator":          {"driver": map[string]any{"enabled": true}},
			"nvidia-dra-driver-gpu": {},
		},
		Version: "v1.0.0",
	}
	if _, genErr := g.Generate(context.Background(), outputDir); genErr != nil {
		t.Fatalf("Generate failed: %v", genErr)
	}
	script, err := os.ReadFile(filepath.Join(outputDir, "deploy.sh"))
	if err != nil {
		t.Fatalf("read deploy.sh: %v", err)
	}
	lines := strings.Split(string(script), "\n")
	i := slices.IndexFunc(lines, func(l string) bool {
		return strings.HasPrefix(strings.TrimSpace(l), "DRIVER_DS_NS=$(")
	})
	if i < 0 {
		t.Fatal("deploy.sh no longer renders the DRIVER_DS_NS lookup")
	}

	tests := []struct {
		name    string
		stub    string
		want    string
		wantErr bool
	}{
		{
			// Far more than a pipe buffer follows the match, so an early
			// exit always leaves the stub writing into a closed pipe.
			name: "listing continues past the match",
			stub: "#!/bin/sh\n" +
				"echo 'gpu-operator nvidia-driver-daemonset 1 1 1 1 1 <none> 5m'\n" +
				"i=0\n" +
				"while [ \"$i\" -lt 10000 ]; do echo \"zz-$i ds-$i 1 1 1 1 1 <none> 5m\"; i=$((i + 1)); done\n",
			want: "gpu-operator",
		},
		{
			// A failed listing must not read as "no driver DaemonSet".
			name:    "failing kubectl still fails the lookup",
			stub:    "#!/bin/sh\nexit 1\n",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			binDir := filepath.Join(dir, "bin")
			if mkErr := os.MkdirAll(binDir, 0o750); mkErr != nil {
				t.Fatalf("mkdir: %v", mkErr)
			}
			if wErr := os.WriteFile(filepath.Join(binDir, "kubectl"), []byte(tt.stub), 0o700); wErr != nil {
				t.Fatalf("write stub: %v", wErr)
			}
			harness := filepath.Join(dir, "lookup.sh")
			body := "#!/usr/bin/env bash\nset -euo pipefail\n" + lines[i] +
				"\nprintf '%s' \"${DRIVER_DS_NS}\"\n"
			if wErr := os.WriteFile(harness, []byte(body), 0o700); wErr != nil {
				t.Fatalf("write harness: %v", wErr)
			}
			cmd := exec.Command(bashPath, harness)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			out, runErr := cmd.Output()
			if tt.wantErr {
				if runErr == nil {
					t.Errorf("lookup succeeded with %q, want it to fail", out)
				}
				return
			}
			if runErr != nil {
				t.Fatalf("lookup aborted the script: %v", runErr)
			}
			if string(out) != tt.want {
				t.Errorf("DRIVER_DS_NS = %q, want %q", out, tt.want)
			}
		})
	}
}

// TestGenerate_ApplyCRDsExcludeSubcharts pins the registry's
// ownsCRDsExcludeSubcharts reaching the rendered apply-crds.sh: nvsentinel's
// script must skip its mongodb-store subchart (psmdb-operator owns those
// CRDs), while an owner without exclusions renders an empty array. Refs are
// resolved from the registry so they always match the audited pin.
func TestGenerate_ApplyCRDsExcludeSubcharts(t *testing.T) {
	registry, err := recipe.GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry: %v", err)
	}
	resolve := func(name string) recipe.ComponentRef {
		cfg := registry.Get(name)
		if cfg == nil || !cfg.OwnsCRDs {
			t.Fatalf("registry component %q missing or not ownsCRDs", name)
		}
		ref := recipe.ComponentRef{Name: name, Type: recipe.ComponentTypeHelm}
		ref.ApplyRegistryDefaults(cfg)
		if ref.Namespace == "" {
			ref.Namespace = name
		}
		return ref
	}

	tests := []struct {
		component string
		wantLine  string
	}{
		{component: "nvsentinel", wantLine: "EXCLUDE_SUBCHARTS=('mongodb-store' )"},
		{component: "k8s-aibom", wantLine: "EXCLUDE_SUBCHARTS=()"},
	}

	refs := make([]recipe.ComponentRef, 0, len(tests))
	order := make([]string, 0, len(tests))
	values := make(map[string]map[string]any, len(tests))
	for _, tt := range tests {
		refs = append(refs, resolve(tt.component))
		order = append(order, tt.component)
		values[tt.component] = map[string]any{}
	}

	outDir := t.TempDir()
	g := &Generator{
		RecipeResult: &recipe.RecipeResult{
			Kind:            "RecipeResult",
			APIVersion:      "aicr.run/v1",
			Metadata:        recipe.RecipeResultMetadata{Version: "v0.1.0"},
			ComponentRefs:   refs,
			DeploymentOrder: order,
		},
		ComponentValues: values,
		Version:         "v1.0.0",
	}
	if _, err := g.Generate(context.Background(), outDir); err != nil {
		t.Fatalf("Generate: %v", err)
	}

	for _, tt := range tests {
		t.Run(tt.component, func(t *testing.T) {
			matches, globErr := filepath.Glob(filepath.Join(outDir, "[0-9][0-9][0-9]-"+tt.component, "apply-crds.sh"))
			if globErr != nil || len(matches) != 1 {
				t.Fatalf("apply-crds.sh for %s: matches=%v err=%v", tt.component, matches, globErr)
			}
			script := readFile(t, matches[0])
			var got []string
			for _, line := range strings.Split(script, "\n") {
				if strings.HasPrefix(line, "EXCLUDE_SUBCHARTS=") {
					got = append(got, line)
				}
			}
			if len(got) != 1 || got[0] != tt.wantLine {
				t.Errorf("EXCLUDE_SUBCHARTS assignments = %q, want exactly [%q]", got, tt.wantLine)
			}
		})
	}
}

// orphanedCRDScanBundle renders a bundle of the named components with the
// given values and returns its deploy.sh.
func orphanedCRDScanBundle(t *testing.T, values map[string]map[string]any, names ...string) string {
	t.Helper()
	refs := make([]recipe.ComponentRef, 0, len(names))
	for _, name := range names {
		refs = append(refs, recipe.ComponentRef{Name: name, Namespace: name, Chart: name, Version: "v1.0.0", Source: "https://charts.example.com"})
	}
	if values == nil {
		values = map[string]map[string]any{}
	}
	outDir := t.TempDir()
	g := &Generator{
		RecipeResult: &recipe.RecipeResult{
			Kind:            "RecipeResult",
			APIVersion:      "aicr.run/v1",
			Metadata:        recipe.RecipeResultMetadata{Version: "v0.1.0"},
			ComponentRefs:   refs,
			DeploymentOrder: names,
		},
		ComponentValues: values,
		Version:         "test",
	}
	if _, err := g.Generate(t.Context(), outDir); err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	deploy, err := os.ReadFile(filepath.Join(outDir, "deploy.sh"))
	if err != nil {
		t.Fatalf("read deploy.sh: %v", err)
	}
	return string(deploy)
}

// TestGenerate_OrphanedCRDScanFollowsInstalledReleases fails when deploy.sh
// scans, and so lists the CRDs of, a CRD group that no release in the bundle
// installs.
func TestGenerate_OrphanedCRDScanFollowsInstalledReleases(t *testing.T) {
	t.Parallel()
	nfdOff := map[string]any{"nfd": map[string]any{"enabled": false}}
	nfdOn := map[string]any{"nfd": map[string]any{"enabled": true}}
	tests := []struct {
		name       string
		components []string
		values     map[string]map[string]any
		want       []string
	}{
		{name: "standalone NFD", components: []string{"nfd", "gpu-operator"},
			values: map[string]map[string]any{"gpu-operator": nfdOff},
			want:   []string{"nfd.k8s-sigs.io", "nvidia.com resource.nvidia.com"}},
		{name: "NFD from the Network Operator subchart", components: []string{"network-operator", "gpu-operator"},
			values: map[string]map[string]any{"network-operator": nfdOn, "gpu-operator": nfdOff},
			want:   []string{"nv-ipam.nvidia.com nfd.k8s-sigs.io", "nvidia.com resource.nvidia.com"}},
		{name: "Network Operator with the maintenance operator", components: []string{"network-operator"},
			values: map[string]map[string]any{"network-operator": {
				"nfd": map[string]any{"enabled": false}, "maintenanceOperator": map[string]any{"enabled": true}}},
			want: []string{"nv-ipam.nvidia.com maintenance.nvidia.com"}},
		{name: "kube-prometheus-stack without the CRD chart", components: []string{"kube-prometheus-stack"},
			want: []string{"monitoring.coreos.com"}},
		{name: "CRD chart without kube-prometheus-stack", components: []string{"prometheus-operator-crds"}},
		{name: "NFD from the GPU Operator subchart by chart default", components: []string{"gpu-operator"},
			want: []string{"nvidia.com resource.nvidia.com nfd.k8s-sigs.io"}},
		{name: "provider NFD and Network Operator", components: []string{"gpu-operator"},
			values: map[string]map[string]any{"gpu-operator": nfdOff},
			want:   []string{"nvidia.com resource.nvidia.com"}},
		{name: "ComputeDomain group shared with the DRA driver", components: []string{"gpu-operator", "nvidia-dra-driver-gpu", "nvcre"},
			values: map[string]map[string]any{"gpu-operator": nfdOff},
			want:   []string{"nvidia.com resource.nvidia.com", "nvcre.nvidia.com"}},
		{name: "provider GPU and Network Operator", components: []string{"cert-manager"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			deploy := orphanedCRDScanBundle(t, tt.values, tt.components...)
			var got []string
			for _, field := range strings.Split(deploy, `ORPHANED_CRD_GROUPS="${ORPHANED_CRD_GROUPS} `)[1:] {
				groups, _, _ := strings.Cut(field, `"`)
				got = append(got, groups)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("scanned groups = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestDeployScript_OrphanedCRDScanMatchesGroupExactly fails when the scan of
// a group reports a CRD of one of its subgroups, which another release or the
// provider owns, or of a group a dot in the pattern matches as any character.
// The scan is run by a real shell against a stub kubectl.
func TestDeployScript_OrphanedCRDScanMatchesGroupExactly(t *testing.T) {
	bashPath, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	deploy := orphanedCRDScanBundle(t, map[string]map[string]any{"gpu-operator": {"nfd": map[string]any{"enabled": false}}}, "gpu-operator")
	lines := strings.Split(deploy, "\n")
	start := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, `ORPHANED_CRD_GROUPS=""`) })
	if start < 0 {
		t.Fatal("deploy.sh no longer starts the scan with ORPHANED_CRD_GROUPS=\"\"")
	}
	end := start + slices.Index(lines[start:], "done")
	if end < start {
		t.Fatal("deploy.sh scan has no closing done")
	}

	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if mkErr := os.MkdirAll(binDir, 0o750); mkErr != nil {
		t.Fatalf("mkdir: %v", mkErr)
	}
	const prefix = "customresourcedefinition.apiextensions.k8s.io/"
	crds := []string{"clusterpolicies.nvidia.com", "ippools.nv-ipam.nvidia.com", "nodefeatures.nfd.k8s-sigs.io", "nimservices.apps.nvidia.com", "clusterpolicies.nvidiaxcom"}
	stub := "#!/bin/sh\n"
	for _, crd := range crds {
		stub += "echo " + prefix + crd + "\n"
	}
	if wErr := os.WriteFile(filepath.Join(binDir, "kubectl"), []byte(stub), 0o700); wErr != nil {
		t.Fatalf("write stub: %v", wErr)
	}
	grepPath, err := exec.LookPath("grep")
	if err != nil {
		t.Skip("grep not available")
	}
	if lnErr := os.Symlink(grepPath, filepath.Join(binDir, "grep")); lnErr != nil {
		t.Fatalf("link grep: %v", lnErr)
	}
	harness := filepath.Join(dir, "scan.sh")
	body := "#!/usr/bin/env bash\nset -euo pipefail\nKUBECTL_HINT=kubectl\n" + strings.Join(lines[start:end+1], "\n") + "\n"
	if wErr := os.WriteFile(harness, []byte(body), 0o700); wErr != nil {
		t.Fatalf("write harness: %v", wErr)
	}
	cmd := exec.Command(bashPath, harness)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + binDir}
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		t.Fatalf("scan failed: %v\n%s", runErr, out)
	}
	if !strings.Contains(string(out), prefix+"clusterpolicies.nvidia.com") {
		t.Errorf("scan missed the GPU Operator's own CRD:\n%s", out)
	}
	for _, foreign := range crds[1:] {
		if strings.Contains(string(out), foreign) {
			t.Errorf("scan of nvidia.com reports %s:\n%s", foreign, out)
		}
	}
}

// TestGenerate_SplitContextShapesClassDirectory pins what a class directory
// of a bundle set carries beyond an ordinary bundle: deploy.sh keys its
// orphaned-CRD scan on the component that ships the monitoring CRDs and
// states the class order, and README.md names what the class shares with
// an earlier class. A nil Split keeps the historical keying.
func TestGenerate_SplitContextShapesClassDirectory(t *testing.T) {
	t.Parallel()
	newRecipe := func() *recipe.RecipeResult {
		return &recipe.RecipeResult{
			Kind:       "RecipeResult",
			APIVersion: "aicr.run/v1",
			Metadata:   recipe.RecipeResultMetadata{Version: "v0.1.0"},
			ComponentRefs: []recipe.ComponentRef{
				{Name: "prometheus-operator-crds", Namespace: "monitoring", Chart: "prometheus-operator-crds", Version: "24.0.1", Source: "https://prometheus-community.github.io/helm-charts"},
				{Name: "kube-prometheus-stack", Namespace: "monitoring", Chart: "kube-prometheus-stack", Version: "81.1.1", Source: "https://prometheus-community.github.io/helm-charts"},
			},
			DeploymentOrder: []string{"prometheus-operator-crds", "kube-prometheus-stack"},
		}
	}
	const monitoringScan = `ORPHANED_CRD_GROUPS="${ORPHANED_CRD_GROUPS} monitoring.coreos.com"`

	t.Run("ordinary bundle keys the scan on kube-prometheus-stack", func(t *testing.T) {
		t.Parallel()
		outDir := t.TempDir()
		g := &Generator{RecipeResult: newRecipe(), ComponentValues: map[string]map[string]any{}, Version: "test"}
		if _, err := g.Generate(t.Context(), outDir); err != nil {
			t.Fatalf("Generate() error = %v", err)
		}
		deploy, _ := os.ReadFile(filepath.Join(outDir, "deploy.sh"))
		if !strings.Contains(string(deploy), monitoringScan) {
			t.Errorf("deploy.sh lacks the monitoring scan")
		}
		if strings.Contains(string(deploy), "AICR bundle set") {
			t.Errorf("ordinary deploy.sh carries the bundle set header")
		}
		readme, _ := os.ReadFile(filepath.Join(outDir, "README.md"))
		if strings.Contains(string(readme), "## Bundle Set") {
			t.Errorf("ordinary README carries the Bundle Set section")
		}
	})

	t.Run("ops class without the CRD shipper does not scan its group", func(t *testing.T) {
		t.Parallel()
		outDir := t.TempDir()
		rr := newRecipe()
		rr.ComponentRefs = rr.ComponentRefs[1:]
		rr.DeploymentOrder = rr.DeploymentOrder[1:]
		g := &Generator{RecipeResult: rr, ComponentValues: map[string]map[string]any{}, Version: "test",
			Split: &SplitContext{Class: "ops", ClassOrder: []string{"core", "ops"},
				SharedNamespaces: []string{"monitoring"}, SharedCRDGroups: []string{"monitoring.coreos.com"}}}
		if _, err := g.Generate(t.Context(), outDir); err != nil {
			t.Fatalf("Generate() error = %v", err)
		}
		deploy, _ := os.ReadFile(filepath.Join(outDir, "deploy.sh"))
		if strings.Contains(string(deploy), monitoringScan) {
			t.Errorf("ops deploy.sh scans monitoring.coreos.com although core ships it")
		}
		if !strings.Contains(string(deploy), "Class ops of an AICR bundle set") ||
			!strings.Contains(string(deploy), "order (core, then ops)") {

			t.Errorf("ops deploy.sh lacks the class header:\n%s", deploy)
		}
		readme, _ := os.ReadFile(filepath.Join(outDir, "README.md"))
		for _, want := range []string{"## Bundle Set", "`ops` class", "`core`, then `ops`", "- namespace `monitoring`", "- CRD group `monitoring.coreos.com`"} {
			if !strings.Contains(string(readme), want) {
				t.Errorf("ops README missing %q", want)
			}
		}
	})

	t.Run("core class with the CRD shipper scans its group", func(t *testing.T) {
		t.Parallel()
		outDir := t.TempDir()
		rr := newRecipe()
		rr.ComponentRefs = rr.ComponentRefs[:1]
		rr.DeploymentOrder = rr.DeploymentOrder[:1]
		g := &Generator{RecipeResult: rr, ComponentValues: map[string]map[string]any{}, Version: "test",
			Split: &SplitContext{Class: "core", ClassOrder: []string{"core", "ops"}}}
		if _, err := g.Generate(t.Context(), outDir); err != nil {
			t.Fatalf("Generate() error = %v", err)
		}
		deploy, _ := os.ReadFile(filepath.Join(outDir, "deploy.sh"))
		if !strings.Contains(string(deploy), monitoringScan) {
			t.Errorf("core deploy.sh does not scan monitoring.coreos.com, which prometheus-operator-crds ships")
		}
		readme, _ := os.ReadFile(filepath.Join(outDir, "README.md"))
		if strings.Contains(string(readme), "When uninstalling this class, keep") {
			t.Errorf("core README lists shared resources although nothing precedes it")
		}
	})
}

func TestCRDGroupsInstalledBy(t *testing.T) {
	t.Parallel()
	registry, err := recipe.GetComponentRegistry()
	if err != nil {
		t.Fatalf("load embedded registry: %v", err)
	}
	nfdOff := map[string]any{"nfd": map[string]any{"enabled": false}}
	tests := []struct {
		component string
		values    map[string]any
		want      []string
	}{
		{component: "prometheus-operator-crds", want: []string{"monitoring.coreos.com"}},
		{component: "kube-prometheus-stack"},
		{component: "nfd", want: []string{"nfd.k8s-sigs.io"}},
		{component: "gpu-operator", values: nfdOff, want: []string{"nvidia.com", "resource.nvidia.com"}},
		{component: "gpu-operator", want: []string{"nvidia.com", "resource.nvidia.com", "nfd.k8s-sigs.io"}},
		{component: "gpu-operator", values: map[string]any{"nfd": map[string]any{}},
			want: []string{"nvidia.com", "resource.nvidia.com", "nfd.k8s-sigs.io"}},
		{component: "gpu-operator", values: map[string]any{"nfd": map[string]any{"enabled": "false"}},
			want: []string{"nvidia.com", "resource.nvidia.com", "nfd.k8s-sigs.io"}},
		{component: "nvidia-dra-driver-gpu", want: []string{"resource.nvidia.com"}},
		{component: "network-operator", values: nfdOff, want: []string{"nv-ipam.nvidia.com"}},
		{component: "network-operator", values: map[string]any{"nfd": map[string]any{"enabled": true}},
			want: []string{"nv-ipam.nvidia.com", "nfd.k8s-sigs.io"}},
		{component: "network-operator", values: map[string]any{
			"nfd": map[string]any{"enabled": false}, "maintenanceOperator": map[string]any{"enabled": false}},
			want: []string{"nv-ipam.nvidia.com"}},
		{component: "network-operator", values: map[string]any{
			"nfd": map[string]any{"enabled": false}, "maintenanceOperator": map[string]any{"enabled": true}},
			want: []string{"nv-ipam.nvidia.com", "maintenance.nvidia.com"}},
	}
	for _, tt := range tests {
		if got := CRDGroupsInstalledBy(registry, tt.component, tt.values); !slices.Equal(got, tt.want) {
			t.Errorf("CRDGroupsInstalledBy(%s, %v) = %v, want %v", tt.component, tt.values, got, tt.want)
		}
	}
	got := CRDGroupsInstalledBy(registry, "gpu-operator", nfdOff)
	got[0] = "mutated"
	if again := CRDGroupsInstalledBy(registry, "gpu-operator", nfdOff); again[0] == "mutated" {
		t.Errorf("CRDGroupsInstalledBy returns the registry's slice")
	}
	if groups := CRDGroupsInstalledBy(nil, "kai-scheduler", nil); groups != nil {
		t.Errorf("CRDGroupsInstalledBy without a registry = %v, want none", groups)
	}
}

// TestGenerate_RejectsDynamicOnManifestOnly reproduces #3881 at the deployer
// level: --dynamic on a manifest-only component used to write a stub to
// cluster-values.yaml that no template consumed.
func TestGenerate_RejectsDynamicOnManifestOnly(t *testing.T) {
	g := &Generator{
		RecipeResult: &recipe.RecipeResult{
			Kind:       "RecipeResult",
			APIVersion: "aicr.run/v1",
			Metadata:   recipe.RecipeResultMetadata{Version: "v0.1.0"},
			ComponentRefs: []recipe.ComponentRef{
				{Name: "nodewright-customizations", Namespace: "nodewright"},
			},
			DeploymentOrder: []string{"nodewright-customizations"},
		},
		ComponentValues: map[string]map[string]any{"nodewright-customizations": {}},
		ComponentPostManifests: map[string]map[string][]byte{
			"nodewright-customizations": {
				"components/nodewright-customizations/manifests/customization.yaml": []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: customization\n"),
			},
		},
		DynamicValues: map[string][]string{"nodewright-customizations": {"acceleratedTolerations"}},
		Version:       "v1.0.0",
	}
	_, err := g.Generate(context.Background(), t.TempDir())
	if err == nil {
		t.Fatal("want error rejecting --dynamic on a manifest-only component, got nil")
	}
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	if !strings.Contains(err.Error(), `component "nodewright-customizations"`) || !strings.Contains(err.Error(), "acceleratedTolerations") {
		t.Errorf("error should name the component and path, got: %v", err)
	}
}

// TestGenerate_ExternalComponentDeclaresDeployBehavior pins #4605: a component
// an external catalog adds declares its install behavior and CRD groups in
// its registry entry, and deploy.sh applies them as it does kai-scheduler's.
func TestGenerate_ExternalComponentDeclaresDeployBehavior(t *testing.T) {
	outDir := t.TempDir()
	g := &Generator{
		RecipeResult:    deployertest.DeployBehaviorRecipe(t),
		ComponentValues: map[string]map[string]any{deployertest.DeployBehaviorComponent: {}},
		Version:         "v1.0.0",
	}
	if _, err := g.Generate(context.Background(), outDir); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	script, err := os.ReadFile(filepath.Join(outDir, "deploy.sh"))
	if err != nil {
		t.Fatalf("read deploy.sh: %v", err)
	}
	for _, want := range []string{
		`ASYNC_COMPONENTS="example-operator kai-scheduler"`,
		"    example-operator)\n      COMPONENT_HELM_TIMEOUT=\"90s\"\n      COMPONENT_MAX_RETRIES=\"2\"\n      ;;\n",
		`ORPHANED_CRD_GROUPS="${ORPHANED_CRD_GROUPS} operator.example.com"`,
	} {
		if !strings.Contains(string(script), want) {
			t.Errorf("deploy.sh lacks %q", want)
		}
	}
}
