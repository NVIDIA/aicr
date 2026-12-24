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
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/defaults"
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

// unreachableKubeconfig writes a kubeconfig pointing at a refused endpoint and
// returns its path, so a run that reaches the cluster fails immediately and
// visibly rather than being indistinguishable from one that never tried.
func unreachableKubeconfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "kubeconfig")
	const doc = `apiVersion: v1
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
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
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
	// preflight would try to reach the cluster. Without --environment there is
	// nothing to record the measured cluster as, so the gate that stops it is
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
	kubeconfig := unreachableKubeconfig(t)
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
	in := scaleFlagInputs{
		explicitAttest: true,
		evidence:       &recipeEvidenceConfig{},
		skipChecks:     []string{"x"},
		nodeSelector:   map[string]string{"a": "b"},
		bundleDir:      "bundle",
	}
	for _, phases := range [][]validator.Phase{nil, {validator.PhaseDeployment}} {
		if err := validateScaleFlags(phases, in); err != nil {
			t.Errorf("validateScaleFlags(%v) = %v, want nil", phases, err)
		}
	}
}

// TestValidateScaleOnlyFlagsRejectedElsewhere is the other direction of the
// matrix: the scale phase's own inputs are refused for a selection that does
// not run the phase, rather than accepted and ignored. Silently ignoring
// --environment would let an operator believe a deployment run recorded the
// cluster it ran against.
func TestValidateScaleOnlyFlagsRejectedElsewhere(t *testing.T) {
	tests := []struct {
		name string
		in   scaleFlagInputs
		want string
	}{
		{"environment", scaleFlagInputs{environment: "lab"}, "--environment (and spec.validate.scale.environment) applies only to --phase scale"},
		{"runner node selector", scaleFlagInputs{runnerNodeSelector: map[string]string{"a": "b"}},
			"--scale-runner-node-selector (and spec.validate.scale.runnerNodeSelector) applies only to --phase scale"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, phases := range [][]validator.Phase{nil, {validator.PhaseDeployment}, {validator.PhaseScale, validator.PhaseDeployment}} {
				t.Run(fmt.Sprint(phases), func(t *testing.T) {
					errorstest.WantError(t, validateScaleFlags(phases, tt.in), errors.ErrCodeInvalidRequest, tt.want)
				})
			}
			if err := validateScaleFlags([]validator.Phase{validator.PhaseScale}, tt.in); err != nil {
				t.Errorf("validateScaleFlags(scale) = %v, want nil", err)
			}
		})
	}
}

// TestValidateScaleIgnoresASnapshotItCannotRead pins where the scale branch
// sits: ahead of the load, not after it. A snapshot is warned about and
// ignored on a scale run, so an unreadable path must not fail the run —
// moving the branch below the load would make it fail, and no other test
// supplies a path that cannot be read.
func TestValidateScaleIgnoresASnapshotItCannotRead(t *testing.T) {
	out, err := runScaleValidateWithSnapshot(t, scaleOptIn, false,
		"--phase", "scale", "--no-cluster", "--snapshot", filepath.Join(t.TempDir(), "absent.yaml"))
	if err != nil {
		t.Fatalf("validate = %v, want nil: a scale run reads no snapshot\n%s", err, out)
	}
}

// TestValidateScaleBlankEnvironmentIsNotAnAbsentOne pins both halves of the
// rule: on a scale run a value the shell expanded to spaces is rejected
// rather than recorded, and on any other phase the operator is told the flag
// belongs to scale instead of being told their environment is blank.
func TestValidateScaleBlankEnvironmentIsNotAnAbsentOne(t *testing.T) {
	in := scaleFlagInputs{environment: "   "}
	errorstest.WantError(t, validateScaleFlags([]validator.Phase{validator.PhaseScale}, in),
		errors.ErrCodeInvalidRequest, "is blank: it names the cluster the scale run is measured on")
	errorstest.WantError(t, validateScaleFlags([]validator.Phase{validator.PhaseDeployment}, in),
		errors.ErrCodeInvalidRequest, "applies only to --phase scale")
}

// TestScaleRunOptionsRenderEveryFlagItHolds pins the facade hop. Nothing
// downstream of the CLI catches a dropped runner selector: the run would
// place its disruptive runner wherever the scheduler likes while the operator
// believes it confined it.
func TestScaleRunOptionsRenderEveryFlagItHolds(t *testing.T) {
	tests := []struct {
		name string
		opts scaleRunOptions
		want int
	}{
		{"neither", scaleRunOptions{}, 0},
		{"environment alone", scaleRunOptions{environment: "lab"}, 1},
		{"selector alone", scaleRunOptions{runnerNodeSelector: map[string]string{"a": "b"}}, 1},
		{"both", scaleRunOptions{environment: "lab", runnerNodeSelector: map[string]string{"a": "b"}}, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := len(tt.opts.options()); got != tt.want {
				t.Errorf("options() rendered %d option(s), want %d", got, tt.want)
			}
		})
	}
}

// TestValidateScaleRunnerNodeSelectorRejectsMalformedEntry pins that a
// key=value typo fails the run rather than being warned about and dropped: a
// dropped selector places the disruptive runner on whatever node the scheduler
// picks, which is the one outcome the flag exists to prevent.
func TestValidateScaleRunnerNodeSelectorRejectsMalformedEntry(t *testing.T) {
	_, err := runScaleValidate(t, scaleOptIn, "--phase", "scale", "--no-cluster",
		"--scale-runner-node-selector", "not-a-pair")
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "invalid --scale-runner-node-selector")
}

// TestValidateScaleNoClusterNeedsNoSnapshot pins ADR-033's snapshot-free
// execution at the CLI boundary: scale scenarios read no snapshot, so the run
// neither requires --snapshot nor falls through to the agent that would
// otherwise stand in for it.
func TestValidateScaleNoClusterNeedsNoSnapshot(t *testing.T) {
	report, err := runScaleValidateWithSnapshot(t, scaleOptIn, false, "--phase", "scale", "--no-cluster")
	if err != nil {
		t.Fatalf("validate --phase scale --no-cluster without --snapshot: %v", err)
	}
	if !strings.Contains(report, "cli-scenario") || !strings.Contains(report, "skipped") {
		t.Errorf("report does not list the scenario as skipped:\n%s", report)
	}
}

// TestValidateScaleEnvironmentRejections pins that a value the run cannot
// record is rejected before any cluster contact, with --no-cluster so the
// verdict is the environment's own and not the cluster's. An omitted
// environment is accepted here precisely because --no-cluster measures
// nothing.
func TestValidateScaleEnvironmentRejections(t *testing.T) {
	tests := []struct {
		name        string
		environment string
		want        string
	}{
		{"blank", "   ", "is blank"},
		{"multi-line", "eks us-east-1\nsecond line", "must be a single line"},
		{"too long", strings.Repeat("a", defaults.ScaleEnvironmentMaxBytes+1), "above the"},
		{"control characters", "eks\tus-east-1", "no control characters"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := runScaleValidate(t, scaleOptIn, "--phase", "scale", "--no-cluster",
				"--environment", tt.environment)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
		})
	}
}

// TestValidateScaleNoClusterRecordsTheEnvironment pins that a --no-cluster run
// still records an environment it was given, so a rehearsal and the live run
// that follows carry the same string.
func TestValidateScaleNoClusterRecordsTheEnvironment(t *testing.T) {
	report, err := runScaleValidate(t, scaleOptIn, "--phase", "scale", "--no-cluster",
		"--environment", "  kind aicr-scale-lab  ")
	if err != nil {
		t.Fatalf("validate --phase scale --no-cluster --environment: %v", err)
	}
	if !strings.Contains(report, "kind aicr-scale-lab") {
		t.Errorf("report does not carry the recorded environment:\n%s", report)
	}
	// The padded input contains the trimmed string, so the check above passes
	// whether or not the value was trimmed. This is what pins the trim.
	if strings.Contains(report, "  kind aicr-scale-lab") {
		t.Errorf("the recorded environment kept its padding:\n%s", report)
	}
}

// TestValidateScaleLiveWithEnvironmentReachesTheCluster is the point of this
// change: with the environment recorded, a live scale run is no longer
// rejected up front. The kubeconfig points at a refused endpoint, so what it
// fails on now is the cluster, not the contract -- which an INVALID_REQUEST
// would still mean.
func TestValidateScaleLiveWithEnvironmentReachesTheCluster(t *testing.T) {
	// Passed as a flag, not only as KUBECONFIG: an empty --kubeconfig takes
	// the process-wide client, whose sync.Once is bound by whichever test in
	// this binary reached it first. On a machine with a real ~/.kube/config
	// that could be a live cluster, and this is the one test here that means
	// to run past the preflight into namespace, RBAC and Job creation.
	kubeconfig := unreachableKubeconfig(t)
	t.Setenv("KUBECONFIG", kubeconfig)
	_, err := runScaleValidateWithSnapshot(t, scaleOptIn, false, "--phase", "scale",
		"--kubeconfig", kubeconfig, "--environment", "kind aicr-scale-lab")
	if err == nil {
		t.Fatal("a live scale run against an unreachable cluster returned nil")
	}
	if got := errorstest.ReportedCode(err); got == errors.ErrCodeInvalidRequest {
		t.Fatalf("live scale run still rejected as invalid input: %v", err)
	}
	if strings.Contains(err.Error(), "must record the environment") {
		t.Fatalf("the recorded environment was not seen by the preflight: %v", err)
	}
	// Without this the test passes for a run that never dialed at all, which
	// is the regression it exists to catch.
	if !strings.Contains(err.Error(), "127.0.0.1:1") && !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("the run failed before it reached the API server: %v", err)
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

// scaleConfig writes an AICRConfig carrying a spec.validate.scale section and
// returns its path.
func scaleConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	doc := "apiVersion: aicr.run/v1beta1\nkind: AICRConfig\nmetadata:\n  name: test\nspec:\n  validate:\n    scale:\n" + body
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestValidateScaleConfigEnvironmentReachesTheRun pins that
// spec.validate.scale is decoded (ADR-022 strict decoding accepts it) and
// reaches the run, so a lane can record its environment in version control
// rather than retyping it on every invocation. The selector travels the same
// way but is unobservable in a --no-cluster report; TestResolveScaleRunOptions
// carries it.
func TestValidateScaleConfigEnvironmentReachesTheRun(t *testing.T) {
	path := scaleConfig(t, "      environment: kind aicr-scale-lab\n      runnerNodeSelector:\n        my-org/scale-runner: \"true\"\n")
	report, err := runScaleValidate(t, scaleOptIn, "--config", path, "--phase", "scale", "--no-cluster")
	if err != nil {
		t.Fatalf("validate --config --phase scale --no-cluster: %v", err)
	}
	if !strings.Contains(report, "kind aicr-scale-lab") {
		t.Errorf("report does not carry the config-supplied environment:\n%s", report)
	}
}

// TestValidateScaleConfigKeysRejectedForOtherPhases pins that the rejection
// names the config key, so an operator who set it in a file is not told to drop
// a flag they never passed.
func TestValidateScaleConfigKeysRejectedForOtherPhases(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{"environment", "      environment: kind aicr-scale-lab\n", "spec.validate.scale.environment"},
		{"runner node selector", "      runnerNodeSelector:\n        my-org/scale-runner: \"true\"\n",
			"spec.validate.scale.runnerNodeSelector"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := runScaleValidate(t, scaleOptIn, "--config", scaleConfig(t, tt.body),
				"--phase", "deployment", "--no-cluster")
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
		})
	}
}

// TestValidateScaleConfigRejectsUnknownKey pins ADR-022 strict decoding over
// the new section: a misspelled key fails the run rather than being silently
// dropped, which would leave a live run without the environment it believes it
// recorded.
func TestValidateScaleConfigRejectsUnknownKey(t *testing.T) {
	_, err := runScaleValidate(t, scaleOptIn, "--config", scaleConfig(t, "      environmant: kind\n"),
		"--phase", "scale", "--no-cluster")
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "environmant")
}

// The runner node selector's VALUE has exactly one hop in this package:
// resolveScaleRunOptions to WithValidationScaleRunnerNodeSelector. Nothing
// downstream of the CLI can catch a swap for the agent's node selector or a
// dropped field, and the consequence is the one outcome the flag exists to
// prevent -- a disruptive runner placed wherever the scheduler likes. The
// precedence between the flag and the config key has the same single hop.
func TestResolveScaleRunOptions(t *testing.T) {
	flags := []cli.Flag{
		&cli.StringFlag{Name: flagEnvironment},
		&cli.StringSliceFlag{Name: flagScaleRunnerNodeSelector},
	}
	tests := []struct {
		name         string
		args         []string
		settings     aicr.ValidateSettings
		wantEnv      string
		wantSelector map[string]string
		wantErr      bool
	}{
		{
			name:         "flag only",
			args:         []string{"--environment", "eks lab", "--scale-runner-node-selector", "pool=cpu"},
			wantEnv:      "eks lab",
			wantSelector: map[string]string{"pool": "cpu"},
		},
		{
			name:         "config only",
			settings:     aicr.ValidateSettings{ScaleEnvironment: "aks lab", ScaleRunnerNodeSelector: map[string]string{"pool": "ops"}},
			wantEnv:      "aks lab",
			wantSelector: map[string]string{"pool": "ops"},
		},
		{
			name:         "flag over config",
			args:         []string{"--environment", "eks lab", "--scale-runner-node-selector", "pool=cpu"},
			settings:     aicr.ValidateSettings{ScaleEnvironment: "aks lab", ScaleRunnerNodeSelector: map[string]string{"pool": "ops"}},
			wantEnv:      "eks lab",
			wantSelector: map[string]string{"pool": "cpu"},
		},
		{
			name: "neither",
		},
		{
			name:    "a malformed selector entry",
			args:    []string{"--scale-runner-node-selector", "not-a-pair"},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runWith(t, flags, tt.args, func(c *cli.Command) {
				got, err := resolveScaleRunOptions(c, tt.settings)
				if (err != nil) != tt.wantErr {
					t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
				}
				if tt.wantErr {
					errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
					return
				}
				if got.environment != tt.wantEnv {
					t.Errorf("environment = %q, want %q", got.environment, tt.wantEnv)
				}
				if !maps.Equal(got.runnerNodeSelector, tt.wantSelector) {
					t.Errorf("runnerNodeSelector = %v, want %v", got.runnerNodeSelector, tt.wantSelector)
				}
			})
		})
	}
}

// TestConfirmDisruptiveScaleRun pins the gate in front of the one validate
// invocation that restarts workloads it did not create. The CI rows matter
// as much as the prompt: a confirmation that blocks an unattended lane would
// be removed again, and removing it later is breaking.
func TestConfirmDisruptiveScaleRun(t *testing.T) {
	// A non-terminal *os.File is the non-interactive case; a strings.Reader
	// is treated as a terminal, which is how the prompt is reachable here.
	piped, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = piped.Close() })

	tests := []struct {
		name      string
		assumeYes bool
		in        io.Reader
		wantErr   bool
		wantOut   string
	}{
		{"--yes proceeds", true, strings.NewReader(""), false, "Proceeding without confirmation"},
		{"a pipe proceeds", false, piped, false, "Non-interactive stdin detected"},
		{"y proceeds", false, strings.NewReader("y\n"), false, "Proceed with the disruptive scale run?"},
		{"yes proceeds", false, strings.NewReader("YES\n"), false, ""},
		{"n declines", false, strings.NewReader("n\n"), true, ""},
		{"empty declines", false, strings.NewReader("\n"), true, ""},
		{"anything else declines", false, strings.NewReader("maybe\n"), true, ""},
		{"closed stdin declines", false, strings.NewReader(""), true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out strings.Builder
			err := confirmDisruptiveScaleRun(tt.assumeYes, tt.in, &out)
			if tt.wantErr {
				errorstest.WantError(t, err, errors.ErrCodeCanceled, "declined at the confirmation prompt")
			} else if err != nil {
				t.Fatalf("confirmDisruptiveScaleRun() = %v, want nil", err)
			}
			// Said on every path, declined included: it is the only place
			// the operator is told what a live run does to the cluster.
			if !strings.Contains(out.String(), "restarts the workloads its scenarios name") {
				t.Errorf("output = %q, want it to say the run restarts workloads", out.String())
			}
			if tt.wantOut != "" && !strings.Contains(out.String(), tt.wantOut) {
				t.Errorf("output = %q, want it to contain %q", out.String(), tt.wantOut)
			}
		})
	}
}
