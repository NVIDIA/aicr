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

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe/providertest"
	"aicr.run/pkg/validator"
)

const scaleCLICatalog = `scale:
  - name: cli-scenario
    timeout: 10m
    runner: {type: kube-burner}
    disruptiveActions: []
`

const scaleCLISnapshot = `kind: Snapshot
apiVersion: aicr.run/v1
metadata: {}
measurements:
  - type: K8s
    subtypes:
      - subtype: server
        data:
          version: v1.34.0
`

func scaleCLIRecipe(validation string) string {
	return "kind: RecipeResult\napiVersion: aicr.run/v1\nmetadata: {}\ncriteria:\n  service: eks\ncomponentRefs:\n  - name: gpu-operator\n    type: Helm\n    source: https://helm.ngc.nvidia.com/nvidia\n    chart: gpu-operator\n    version: v25.10.1\n    namespace: gpu-operator\ndeploymentOrder: [gpu-operator]\n" + validation
}

// runScaleValidate runs 'aicr validate' with a data tree carrying one scale
// scenario, a recipe with the given validation block, and extra arguments.
func runScaleValidate(t *testing.T, validation string, extra ...string) (string, error) {
	t.Helper()
	return runScaleValidateWithSnapshot(t, validation, true, extra...)
}

// runScaleValidateWithSnapshot is runScaleValidate with the --snapshot
// argument optional; without it a live run captures its own snapshot.
func runScaleValidateWithSnapshot(t *testing.T, validation string, withSnapshot bool, extra ...string) (string, error) {
	t.Helper()
	dir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml":           []byte(providertest.EmptyRegistryYAML),
		"validators/catalog.yaml": []byte(scaleCLICatalog),
	})
	files := t.TempDir()
	recipePath := filepath.Join(files, "recipe.yaml")
	snapshotPath := filepath.Join(files, "snapshot.yaml")
	output := filepath.Join(files, "out.json")
	if err := os.WriteFile(recipePath, []byte(scaleCLIRecipe(validation)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snapshotPath, []byte(scaleCLISnapshot), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"aicr", "validate", "--data", dir, "--recipe", recipePath, "--output", output}
	if withSnapshot {
		args = append(args, "--snapshot", snapshotPath)
	}
	args = append(args, extra...)
	cmd := &cli.Command{Name: "aicr", Commands: []*cli.Command{validateCmd()}}
	err := cmd.Run(t.Context(), args)
	report, _ := os.ReadFile(output)
	return string(report), err
}

const scaleOptIn = "validation:\n  scale:\n    checks: [cli-scenario]\n"

func TestValidateScaleNoClusterReportsSkipped(t *testing.T) {
	report, err := runScaleValidate(t, scaleOptIn, "--phase", "scale", "--no-cluster")
	if err != nil {
		t.Fatalf("validate --phase scale --no-cluster: %v", err)
	}
	if !strings.Contains(report, "cli-scenario") || !strings.Contains(report, "skipped") {
		t.Errorf("report does not list the scenario as skipped:\n%s", report)
	}
	if strings.Contains(report, "passed") && !strings.Contains(report, `"passed": 0`) {
		t.Errorf("a scale report must never count a passed test:\n%s", report)
	}
}

func TestValidateScaleLiveFailsClosedBeforeAnyCapture(t *testing.T) {
	// No --no-cluster and a snapshot supplied, so a run that got past the
	// preflight would try to reach the cluster. The CLI cannot yet record the
	// environment a live scale run must name, so the gate that stops it is
	// that requirement, reached before any capture and not a retryable
	// unavailable code.
	_, err := runScaleValidate(t, scaleOptIn, "--phase", "scale")
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest,
		"a live scale run must record the environment it ran against")
	if got := errors.ExitCodeFromError(err); got != errors.ExitInvalidInput {
		t.Errorf("exit code = %d, want %d", got, errors.ExitInvalidInput)
	}
}

// TestValidateScaleLiveWithoutSnapshotNeverContactsCluster pins the CLI-side
// preflight: without --snapshot, the only thing between a live scale run and
// the cluster (ServiceAccount, RBAC and snapshot Job creation) is
// scalePreflight. The kubeconfig points at a refused endpoint, so a run that
// got past the preflight would fail with an unreachable API server instead.
func TestValidateScaleLiveWithoutSnapshotNeverContactsCluster(t *testing.T) {
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	const unreachable = `apiVersion: v1
kind: Config
clusters:
  - name: unreachable
    cluster:
      server: https://127.0.0.1:1
contexts:
  - name: unreachable
    context:
      cluster: unreachable
      user: unreachable
current-context: unreachable
users:
  - name: unreachable
    user:
      token: fake-token
`
	if err := os.WriteFile(kubeconfig, []byte(unreachable), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", kubeconfig)

	tests := []struct {
		name       string
		validation string
		code       errors.ErrorCode
		want       string
	}{
		{"opt-in without a recorded environment", scaleOptIn, errors.ErrCodeInvalidRequest,
			"a live scale run must record the environment it ran against"},
		{"contract error is invalid request", "validation:\n  scale:\n    checks: [typo]\n", errors.ErrCodeInvalidRequest, "matches no scale entry"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := runScaleValidateWithSnapshot(t, tt.validation, false, "--phase", "scale")
			errorstest.WantError(t, err, tt.code, tt.want)
		})
	}
}

func TestValidateScaleContractRejections(t *testing.T) {
	// No --no-cluster on this row: no-cluster mode drops config attestation
	// before the scale guard sees it.
	attestConfig := filepath.Join(t.TempDir(), "config.yaml")
	attestDoc := "apiVersion: aicr.run/v1beta1\nkind: AICRConfig\nmetadata:\n  name: test\nspec:\n  validate:\n    evidence:\n      attestation:\n        out: " + t.TempDir() + "\n"
	if err := os.WriteFile(attestConfig, []byte(attestDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name       string
		validation string
		args       []string
		want       string
	}{
		{"no opt-in", "", []string{"--phase", "scale", "--no-cluster"}, "declares no validation.scale.checks"},
		{"unknown scenario", "validation:\n  scale:\n    checks: [typo]\n", []string{"--phase", "scale", "--no-cluster"}, "matches no scale entry"},
		{"scale with deployment", scaleOptIn, []string{"--phase", "scale", "--phase", "deployment", "--no-cluster"}, "cannot be combined"},
		{"scale with all", scaleOptIn, []string{"--phase", "scale", "--phase", "all", "--no-cluster"}, "cannot be combined"},
		{"scale with attestation flags", scaleOptIn, []string{"--phase", "scale", "--emit-attestation", t.TempDir(), "--push", "ghcr.io/x/y"}, "not recipe evidence"},
		{"scale with config attestation", scaleOptIn, []string{"--config", attestConfig, "--phase", "scale"}, "spec.validate.evidence.attestation"},
		{"scale with node selector", scaleOptIn, []string{"--phase", "scale", "--no-cluster", "--node-selector", "a=b"}, "do not apply to --phase scale"},
		{"scale with toleration", scaleOptIn, []string{"--phase", "scale", "--no-cluster", "--toleration", "k=v:NoSchedule"}, "do not apply to --phase scale"},
		{"scale with bundle", scaleOptIn, []string{"--phase", "scale", "--no-cluster", "--bundle", t.TempDir()}, "--bundle does not apply to --phase scale"},
		{"scale with skip-check", scaleOptIn, []string{"--phase", "scale", "--no-cluster", "--skip-check", "x"}, "--skip-check cannot be combined"},
		{"scale with cncf submission", scaleOptIn, []string{"--phase", "scale", "--cncf-submission", "--evidence-dir", t.TempDir()}, "--cncf-submission cannot be combined with --phase scale"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := runScaleValidate(t, tt.validation, tt.args...)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
		})
	}
}

// TestValidateScaleRejectionNamesConfigSource pins that a scheduling input
// set only in --config is rejected with a message that names the config key,
// so the operator is not told to drop a flag they never passed.
func TestValidateScaleRejectionNamesConfigSource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	doc := "apiVersion: aicr.run/v1beta1\nkind: AICRConfig\nmetadata:\n  name: test\nspec:\n  validate:\n    agent:\n      nodeSelector:\n        a: b\n"
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := runScaleValidate(t, scaleOptIn, "--config", path, "--phase", "scale", "--no-cluster")
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "spec.validate.agent.nodeSelector")
}

func TestValidateDefaultRunNeverReportsScale(t *testing.T) {
	report, err := runScaleValidate(t, scaleOptIn, "--no-cluster")
	if err != nil {
		t.Fatalf("validate --no-cluster: %v", err)
	}
	if strings.Contains(report, "cli-scenario") {
		t.Errorf("the default run reported a scale scenario:\n%s", report)
	}
}

func TestValidatePhaseFlagUsageMentionsScale(t *testing.T) {
	for _, f := range validateCmdFlags() {
		if !hasFlag(f, "phase") {
			continue
		}
		usage := f.(*cli.StringSliceFlag).Usage
		for _, want := range []string{"scale", "all phases except scale", "only phase"} {
			if !strings.Contains(usage, want) {
				t.Errorf("--phase usage lacks %q:\n%s", want, usage)
			}
		}
		return
	}
	t.Fatal("--phase flag not found")
}

func TestValidateScaleFlagsIgnoresOtherSelections(t *testing.T) {
	// A selection that is not scale-only is judged by the existing guards.
	for _, phases := range [][]validator.Phase{nil, {validator.PhaseDeployment}} {
		if err := validateScaleFlags(phases, true, &recipeEvidenceConfig{}, []string{"x"}, map[string]string{"a": "b"}, nil, "bundle"); err != nil {
			t.Errorf("validateScaleFlags(%v) = %v, want nil", phases, err)
		}
	}
}

// TestValidateScaleRejectsImageRefsBeforeProbingTarget pins that a scale-only
// run rejects --image-refs before evidence preparation probes the target's
// directory with a write: with an unwritable directory, the probe would
// otherwise fail first and hide the scale verdict.
func TestValidateScaleRejectsImageRefsBeforeProbingTarget(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	refs := filepath.Join(dir, "refs.json")

	// The config case sets no attestation flag, so only --image-refs can trip
	// the early rejection.
	pushConfig := filepath.Join(t.TempDir(), "config.yaml")
	pushDoc := "apiVersion: aicr.run/v1beta1\nkind: AICRConfig\nmetadata:\n  name: test\nspec:\n  validate:\n    evidence:\n      attestation:\n        out: " +
		t.TempDir() + "\n        push: ghcr.io/x/y\n"
	if err := os.WriteFile(pushConfig, []byte(pushDoc), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name string
		args []string
	}{
		{"attestation flags", []string{"--phase", "scale", "--emit-attestation", t.TempDir(), "--push", "ghcr.io/x/y", "--image-refs", refs}},
		{"attestation from config", []string{"--config", pushConfig, "--phase", "scale", "--image-refs", refs}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := runScaleValidate(t, scaleOptIn, tt.args...)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "not recipe evidence")
		})
	}
}
