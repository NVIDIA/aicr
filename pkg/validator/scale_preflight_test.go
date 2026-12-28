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

package validator

import (
	"bytes"
	"context"
	stderrors "errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
	"aicr.run/pkg/validator/ctrf"
	v1 "aicr.run/pkg/validator/v1"
)

// scaleCatalogYAML declares one valid scenario plus entries that each break
// one contract rule, so a preflight test selects the defect by check name.
const scaleCatalogYAML = `validators:
  - name: dep-check
    phase: deployment
    description: d
    image: example.com/v:latest
    timeout: 1m
scale:
  - name: ok
    timeout: 30m
    runner: {type: kube-burner}
    workload:
      components: [alpha]
    disruptiveActions: []
  - name: observes-ghost
    timeout: 30m
    runner: {type: kube-burner}
    workload:
      components: [alpha]
    disruptiveActions: []
    observations:
      - name: ghost-pods
        kind: podLifecycle
        componentRef: ghost
  - name: observes-nons
    timeout: 30m
    runner: {type: kube-burner}
    workload:
      components: [alpha]
    disruptiveActions: []
    observations:
      - name: nons-pods
        kind: podLifecycle
        componentRef: nons
  - name: observes-alpha
    timeout: 30m
    runner: {type: kube-burner}
    workload:
      components: [alpha]
    disruptiveActions: []
    observations:
      - name: alpha-pods
        kind: podLifecycle
        componentRef: alpha
  - name: c-174
    timeout: 30m
    runner: {type: kube-burner}
    workload:
      components: [alpha]
    disruptiveActions: []
  - name: c-326
    timeout: 30m
    runner: {type: kube-burner}
    workload:
      components: [alpha]
    disruptiveActions: []
  - name: needs-missing
    timeout: 30m
    runner: {type: kube-burner}
    workload:
      components: [absent]
    disruptiveActions: []
  - name: needs-disabled
    timeout: 30m
    runner: {type: kube-burner}
    workload:
      components: [off]
    disruptiveActions: []
  - name: fits-65m54s
    timeout: 65m54s
    runner: {type: kube-burner}
    disruptiveActions: []
  - name: over-65m55s
    timeout: 65m55s
    runner: {type: kube-burner}
    disruptiveActions: []
  - name: overflow-2562047h40m
    timeout: 2562047h40m
    runner: {type: kube-burner}
    disruptiveActions: []
  - name: no-components
    timeout: 5m
    runner: {type: kube-burner}
    disruptiveActions: []
  - name: unknown-runner
    timeout: 30m
    runner: {type: locust}
    disruptiveActions: []
  - name: needs-snapshot
    timeout: 30m
    runner: {type: kube-burner}
    disruptiveActions: []
    prerequisites:
      - kind: snapshot
  - name: needs-alpha-ready
    timeout: 30m
    runner: {type: kube-burner}
    disruptiveActions: []
    prerequisites:
      - kind: componentReady
        componentRef: alpha
  - name: needs-absent-ready
    timeout: 30m
    runner: {type: kube-burner}
    disruptiveActions: []
    prerequisites:
      - kind: componentReady
        componentRef: absent
  - name: needs-nons-ready
    timeout: 30m
    runner: {type: kube-burner}
    disruptiveActions: []
    prerequisites:
      - kind: componentReady
        componentRef: nons
  - name: restarts-alpha
    timeout: 30m
    runner: {type: kube-burner}
    observationWindow: 2m
    disruptiveActions:
      - operation: restart
        target: component:alpha/Deployment/alpha-controller
  - name: restarts-absent
    timeout: 30m
    runner: {type: kube-burner}
    observationWindow: 2m
    disruptiveActions:
      - operation: restart
        target: component:absent/Deployment/x
  - name: restarts-disabled
    timeout: 30m
    runner: {type: kube-burner}
    observationWindow: 2m
    disruptiveActions:
      - operation: restart
        target: component:off/Deployment/x
  - name: restarts-unresolved-namespace
    timeout: 30m
    runner: {type: kube-burner}
    observationWindow: 2m
    disruptiveActions:
      - operation: restart
        target: component:nons/Deployment/x
  - name: config-ref
    timeout: 30m
    runner: {type: kube-burner, configRef: scale/runner.yaml}
    disruptiveActions: []
  - name: config-ref-absent
    timeout: 30m
    runner: {type: kube-burner, configRef: scale/missing.yaml}
    disruptiveActions: []
  - name: config-ref-oversized
    timeout: 30m
    runner: {type: kube-burner, configRef: scale/huge.yaml}
    disruptiveActions: []
`

// scaleRunnerConfig is the content scale/runner.yaml serves; the digest binds
// it, not the path.
const scaleRunnerConfig = "qps: 20\nburst: 20\n"

// scaleOversizedLoadEntryYAML is a scale entry made oversized by its own
// inline load rather than by a referenced file. It is the only way into the
// per-scenario definition-size bound in resolveScaleScenario: a configRef
// large enough trips readRunnerConfig's own bound first, and several
// individually-fitting scenarios trip the aggregate bound instead. The blob is
// generated here because a megabyte of literal YAML does not belong in the
// fixture above.
func scaleOversizedLoadEntryYAML() string {
	return "  - name: load-oversized\n" +
		"    timeout: 30m\n" +
		"    runner: {type: kube-burner}\n" +
		"    disruptiveActions: []\n" +
		"    load:\n" +
		"      blob: " + strings.Repeat("x", defaults.ConfigMapMaxBytes+1) + "\n"
}

func scaleDataFiles() map[string][]byte {
	return map[string][]byte{
		"validators/catalog.yaml": []byte(scaleCatalogYAML),
		"scale/runner.yaml":       []byte(scaleRunnerConfig),
		"scale/huge.yaml":         bytes.Repeat([]byte("y"), defaults.ConfigMapMaxBytes+1),
	}
}

// scaleTestEnvironment is what the tests record as the cluster under test. A
// live scale run is rejected without one, so every live-path fixture carries
// it and the cases that exercise the gate override it.
const scaleTestEnvironment = "kind-aicr-scale"

func scaleValidator(t *testing.T, opts ...Option) *Validator {
	t.Helper()
	dp := providertest.NewMap(scaleDataFiles())
	base := make([]Option, 0, 3+len(opts))
	base = append(base, WithDataProvider(dp), WithVersion("test"), WithScaleEnvironment(scaleTestEnvironment))
	return New(append(base, opts...)...)
}

func scaleRecipeInput(checks ...string) *v1.ValidationInput {
	in := v1.NewValidationInput()
	in.Config.Scale = &recipe.ScalePhase{Checks: checks}
	in.ComponentRefs = []recipe.ComponentRef{
		{Name: "alpha", Namespace: "alpha-ns"},
		{Name: "off", Namespace: "off-ns", Overrides: map[string]any{"enabled": false}},
		{Name: "nons"},
	}
	return in
}

func TestPreflightScale(t *testing.T) {
	tests := []struct {
		name    string
		input   *v1.ValidationInput
		opts    []Option
		wantErr string
	}{
		{"valid", scaleRecipeInput("ok"), nil, ""},
		{"largest envelope that fits", scaleRecipeInput("fits-65m54s"), nil, ""},
		{"entry without workload components or disruptive actions", scaleRecipeInput("no-components"), nil, ""},
		{"nil input", nil, nil, "declares no validation.scale.checks"},
		{"no opt-in", v1.NewValidationInput(), nil, "declares no validation.scale.checks"},
		{"empty opt-in", scaleRecipeInput(), nil, "declares no validation.scale.checks"},
		{"unknown check", scaleRecipeInput("typo"), nil, `"typo" matches no scale entry`},
		{"check of another phase", scaleRecipeInput("dep-check"), nil, "found under phase: deployment"},
		{"duplicate check", scaleRecipeInput("ok", "ok"), nil, "declared more than once"},
		{"observation on a component the recipe lacks", scaleRecipeInput("observes-ghost"), nil,
			`observations[0] observes component "ghost" which is not in the recipe's componentRefs`},
		{"observation on a component with no namespace", scaleRecipeInput("observes-nons"), nil,
			`observations[0] observes component "nons" which has no resolved namespace`},
		{"observation on a resolved component", scaleRecipeInput("observes-alpha"), nil, ""},
		// c-174 and c-326 are a real sha256 4-hex collision: selected
		// together they derive one load namespace, so one scenario's load
		// would be created into the other's and deleted under it mid-run.
		{"checks whose load namespaces collide", scaleRecipeInput("c-174", "c-326"), nil,
			"derive the same load namespace"},
		{"either colliding check alone", scaleRecipeInput("c-174"), nil, ""},
		{"component missing from the recipe", scaleRecipeInput("needs-missing"), nil, `component "absent" which is not in the recipe`},
		{"component disabled", scaleRecipeInput("needs-disabled"), nil, `component "off" which is disabled`},
		{"envelope reaches the operation budget", scaleRecipeInput("over-65m55s"), nil, "strictly below the operation budget"},
		{"timeout that overflows the envelope sum", scaleRecipeInput("overflow-2562047h40m"), nil, "strictly below the operation budget"},
		{"skip list", scaleRecipeInput("ok"), []Option{WithSkipChecks("ok")}, "skipChecks is not supported"},
		// Scenarios run one after another and each measures a cluster the
		// others are not acting on. Without cleanup between them, every
		// scenario after the first is measured through the load of those
		// before it and reports an ordinary verdict for it.
		{"two scenarios without cleanup", scaleRecipeInput("ok", "restarts-alpha"),
			[]Option{WithCleanup(false)}, "measured on a cluster still holding the load"},
		{"one scenario without cleanup", scaleRecipeInput("ok"), []Option{WithCleanup(false)}, ""},
		{"two scenarios with cleanup", scaleRecipeInput("ok", "restarts-alpha"), nil, ""},
		{"runner this build does not ship", scaleRecipeInput("unknown-runner"), nil,
			`no runner for type "locust" in this build`},
		{"snapshot prerequisite", scaleRecipeInput("needs-snapshot"), nil, "issues/3253"},
		{"satisfiable prerequisite", scaleRecipeInput("needs-alpha-ready"), nil, ""},
		{"prerequisite on a component the recipe lacks", scaleRecipeInput("needs-absent-ready"), nil,
			`componentReady prerequisite on component "absent" which is not in the recipe`},
		{"prerequisite on a component with no resolved namespace", scaleRecipeInput("needs-nons-ready"), nil,
			`componentReady prerequisite on component "nons" which has no resolved namespace`},
		{"resolvable disruptive target", scaleRecipeInput("restarts-alpha"), nil, ""},
		{"target component missing from the recipe", scaleRecipeInput("restarts-absent"), nil,
			`disruptiveActions[0] targets component "absent" which is not in the recipe`},
		{"target component disabled", scaleRecipeInput("restarts-disabled"), nil,
			`disruptiveActions[0] targets component "off" which is disabled`},
		{"target component without a namespace", scaleRecipeInput("restarts-unresolved-namespace"), nil,
			"has no resolved namespace"},
		{"runner config read from the data directory", scaleRecipeInput("config-ref"), nil, ""},
		{"runner config that is not in the data directory", scaleRecipeInput("config-ref-absent"), nil,
			`runner.configRef "scale/missing.yaml" could not be read`},
		{"oversized runner config", scaleRecipeInput("config-ref-oversized"), nil,
			"above the 1048576-byte ConfigMap limit"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := scaleValidator(t, tt.opts...).PreflightScale(t.Context(), tt.input)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("PreflightScale() = %v, want nil", err)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
		})
	}

	t.Run("defects are aggregated", func(t *testing.T) {
		err := scaleValidator(t).PreflightScale(t.Context(), scaleRecipeInput("typo", "needs-missing", "over-65m55s"))
		errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "typo")
		for _, want := range []string{"absent", "operation budget"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("aggregated error %q lacks %q", err, want)
			}
		}
	})

	t.Run("an oversized entry that is not selected is ignored", func(t *testing.T) {
		if err := scaleValidator(t).PreflightScale(t.Context(), scaleRecipeInput("ok")); err != nil {
			t.Fatalf("PreflightScale() = %v, want nil: over-65m55s is in the catalog but not selected", err)
		}
	})

	t.Run("a programmatic catalog is held to the entry rules", func(t *testing.T) {
		cat := &v1.ValidatorCatalog{Scale: []v1.ScaleEntry{{Name: "bad", Timeout: time.Minute, Runner: v1.ScaleRunner{Type: "x"}}}}
		_, err := scaleValidator(t).resolveScaleScenarios(t.Context(), cat, scaleRecipeInput("bad"))
		errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "disruptiveActions is required")
	})
}

func TestPreflightScaleReportsCatalogLoadFailure(t *testing.T) {
	v := New(WithDataProvider(providertest.NewMap(nil)))
	err := v.PreflightScale(t.Context(), scaleRecipeInput("ok"))
	errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
}

// scaleNoClusterClient fails the test if the validator reaches the cluster.
func scaleNoClusterClient(t *testing.T) func(string) (kubernetes.Interface, error) {
	t.Helper()
	return func(string) (kubernetes.Interface, error) {
		t.Error("the scale phase reached cluster client construction")
		return nil, errors.New(errors.ErrCodeInternal, "unexpected cluster access")
	}
}

func TestValidatePhasesScaleNoClusterReportsSkipped(t *testing.T) {
	v := scaleValidator(t, WithNoCluster(true))
	v.kubeClientFactory = scaleNoClusterClient(t)

	results, err := v.ValidatePhases(t.Context(), []Phase{PhaseScale}, scaleRecipeInput("ok", "fits-65m54s"), nil)
	if err != nil {
		t.Fatalf("ValidatePhases() = %v", err)
	}
	if len(results) != 1 || results[0].Phase != PhaseScale || results[0].Status != ctrf.StatusSkipped {
		t.Fatalf("results = %+v, want one skipped scale result", results)
	}
	tests := results[0].Report.Results.Tests
	if len(tests) != 2 {
		t.Fatalf("report lists %d tests, want one per selected scenario", len(tests))
	}
	for _, tc := range tests {
		if tc.Status != ctrf.StatusSkipped {
			t.Errorf("%s status = %s, want skipped (never passed)", tc.Name, tc.Status)
		}
		if got := tc.Extra[ctrf.ExtraKeySkipReason]; got != ctrf.SkipReasonNoCluster {
			t.Errorf("%s skipReason = %q, want %q", tc.Name, got, ctrf.SkipReasonNoCluster)
		}
		// The scale phase names each skipped scenario's definition digest in
		// the message, so a rehearsal shows what a live run would sign.
		if !strings.HasPrefix(tc.Message, "skipped - no-cluster mode (definition digest sha256:") {
			t.Errorf("%s message = %q, want the no-cluster message with the definition digest", tc.Name, tc.Message)
		}
	}
}

func TestValidatePhaseScaleNoClusterReportsSkipped(t *testing.T) {
	v := scaleValidator(t, WithNoCluster(true))
	v.kubeClientFactory = scaleNoClusterClient(t)

	result, err := v.ValidatePhase(t.Context(), PhaseScale, scaleRecipeInput("ok"), nil)
	if err != nil {
		t.Fatalf("ValidatePhase() = %v", err)
	}
	if result.Phase != PhaseScale || result.Status != ctrf.StatusSkipped {
		t.Errorf("result = %+v, want a skipped scale result", result)
	}
}

// A live scale run with no recorded environment is rejected before any
// cluster call: a scale claim is about a particular cluster, and the run must
// not reach the point of creating load it could not attribute.
func TestValidateScaleLiveFailsClosedBeforeAnyClusterCall(t *testing.T) {
	run := map[string]func(*Validator) error{
		"ValidatePhases": func(v *Validator) error {
			_, err := v.ValidatePhases(t.Context(), []Phase{PhaseScale}, scaleRecipeInput("ok"), nil)
			return err
		},
		"ValidatePhase": func(v *Validator) error {
			_, err := v.ValidatePhase(t.Context(), PhaseScale, scaleRecipeInput("ok"), nil)
			return err
		},
	}
	for name, call := range run {
		t.Run(name, func(t *testing.T) {
			cs := fake.NewSimpleClientset()
			v := scaleValidator(t, WithScaleEnvironment(""))
			v.kubeClientFactory = func(string) (kubernetes.Interface, error) {
				t.Error("the live scale phase reached cluster client construction")
				return cs, nil
			}
			err := call(v)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest,
				"a live scale run must record the environment it ran against")
			if got := errors.ExitCodeFromError(err); got != errors.ExitInvalidInput {
				t.Errorf("exit code = %d, want %d", got, errors.ExitInvalidInput)
			}
			if actions := cs.Actions(); len(actions) != 0 {
				t.Errorf("cluster actions = %v, want none", actions)
			}
		})
	}
}

func TestValidateScalePreflightRunsBeforeAnyCreate(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("create", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		t.Error("a create reached the cluster")
		return false, nil, nil
	})
	v := scaleValidator(t)
	v.kubeClientFactory = func(string) (kubernetes.Interface, error) { return cs, nil }

	_, err := v.ValidatePhases(t.Context(), []Phase{PhaseScale}, scaleRecipeInput("needs-missing"), nil)
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	if len(cs.Actions()) != 0 {
		t.Errorf("cluster actions = %v, want none", cs.Actions())
	}
}

func TestValidatePhasesScaleSelection(t *testing.T) {
	tests := []struct {
		name    string
		phases  []Phase
		wantErr bool
	}{
		{"scale with another phase is rejected", []Phase{PhaseScale, PhaseDeployment}, true},
		{"another phase then scale is rejected", []Phase{PhaseDeployment, PhaseScale}, true},
		{"scale listed twice is still scale alone", []Phase{PhaseScale, PhaseScale}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			results, err := scaleValidator(t, WithNoCluster(true)).ValidatePhases(
				t.Context(), tt.phases, scaleRecipeInput("ok"), nil)
			if tt.wantErr {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "cannot be combined")
				return
			}
			if err != nil {
				t.Fatalf("ValidatePhases() = %v", err)
			}
			if len(results) != 1 || results[0].Phase != PhaseScale {
				t.Errorf("results = %+v, want one scale result", results)
			}
		})
	}
}

// The CLI calls PreflightScale and then ValidatePhases for a --no-cluster
// scale run; each selected scenario is announced once, by the run.
func TestScaleScenarioSelectedLoggedOnce(t *testing.T) {
	const selected = "scale scenario selected"
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	v := scaleValidator(t, WithNoCluster(true))
	in := scaleRecipeInput("ok")
	if err := v.PreflightScale(t.Context(), in); err != nil {
		t.Fatalf("PreflightScale() = %v", err)
	}
	if strings.Contains(buf.String(), selected) {
		t.Errorf("PreflightScale logged %q; only the run announces a scenario:\n%s", selected, buf.String())
	}
	if _, err := v.ValidatePhases(t.Context(), []Phase{PhaseScale}, in, nil); err != nil {
		t.Fatalf("ValidatePhases() = %v", err)
	}
	if got := strings.Count(buf.String(), selected); got != 1 {
		t.Errorf("%q logged %d times, want 1:\n%s", selected, got, buf.String())
	}
}

func TestScaleSkipsReadinessConstraints(t *testing.T) {
	in := scaleRecipeInput("ok")
	in.Constraints = []recipe.Constraint{{Name: "K8s.server.version", Value: ">= 99.0"}}
	v := scaleValidator(t, WithNoCluster(true))
	if _, err := v.ValidatePhases(t.Context(), []Phase{PhaseScale}, in, nil); err != nil {
		t.Fatalf("the scale phase must not evaluate readiness constraints: %v", err)
	}
}

func TestDefaultRunExcludesScale(t *testing.T) {
	v := scaleValidator(t, WithNoCluster(true))
	results, err := v.ValidatePhases(t.Context(), nil, scaleRecipeInput("ok"), nil)
	if err != nil {
		t.Fatalf("ValidatePhases() = %v", err)
	}
	for _, r := range results {
		if r.Phase == PhaseScale {
			t.Fatalf("the default run reported a scale result: %+v", r)
		}
	}
	if len(results) != len(PhaseOrder) {
		t.Errorf("default run produced %d results, want %d", len(results), len(PhaseOrder))
	}
}

func TestWarnPhasesAgainstRecipeCountsScale(t *testing.T) {
	const emptyPhaseWarning = "phase requested but no checks defined in recipe"
	tests := []struct {
		name     string
		scale    *recipe.ScalePhase
		wantWarn bool
	}{
		{"nil scale phase warns", nil, true},
		{"scale with checks is silent", &recipe.ScalePhase{Checks: []string{"ok"}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
			t.Cleanup(func() { slog.SetDefault(prev) })

			WarnPhasesAgainstRecipe([]Phase{PhaseScale}, &recipe.RecipeResult{Validation: &recipe.ValidationConfig{Scale: tt.scale}})

			if got := strings.Contains(buf.String(), emptyPhaseWarning); got != tt.wantWarn {
				t.Errorf("empty-phase warning logged = %v, want %v; log:\n%s", got, tt.wantWarn, buf.String())
			}
		})
	}
}

// captureInfoLogs runs fn with the default logger replaced by an Info-level
// text handler and returns everything it wrote.
func captureInfoLogs(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	fn()
	return buf.String()
}

// TestPreflightScalePrintsResolvedActionsAndDigest pins the ADR-033 rule that
// an operator sees what a scenario will write before any Job exists: the
// namespace, kind and name an action resolves to, not the raw target string.
func TestScaleRunPrintsResolvedActionsAndDigest(t *testing.T) {
	// The announce, not a whole run: a live ValidatePhases now deploys, and a
	// unit test may not reach a cluster. announceScenarios is the unit that
	// decides what a run prints, so asserting it here is not a weaker test.
	s := resolvedScaleScenario(t, "restarts-alpha")
	logs := captureInfoLogs(t, func() {
		scaleValidator(t).announceScenarios([]scaleScenario{s})
	})
	for _, want := range []string{
		"scale scenario selected",
		"check=restarts-alpha",
		"definitionDigest=sha256:",
		"runner=kube-burner",
		"interpretationVersion=1",
		"scale scenario disruptive action",
		"operation=restart",
		"namespace=alpha-ns",
		"kind=Deployment",
		"name=alpha-controller",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("run log lacks %q; log:\n%s", want, logs)
		}
	}
}

// TestScaleRunReportsTheAbsenceOfActions keeps "declares none" from being
// reported as silence, which is indistinguishable from a scenario whose
// actions were never printed.
func TestScaleRunReportsTheAbsenceOfActions(t *testing.T) {
	logs := captureInfoLogs(t, func() {
		v := scaleValidator(t, WithNoCluster(true))
		if _, err := v.ValidatePhases(t.Context(), []Phase{PhaseScale}, scaleRecipeInput("ok"), nil); err != nil {
			t.Fatalf("ValidatePhases() = %v", err)
		}
	})
	if !strings.Contains(logs, "scale scenario declares no disruptive actions") {
		t.Errorf("run log lacks the no-actions line; log:\n%s", logs)
	}
	if strings.Contains(logs, "scale scenario disruptive action") {
		t.Errorf("run logged an action for a scenario that declares none; log:\n%s", logs)
	}
}

// TestScaleRunPrintsNothingForARejectedScenario keeps a scenario that failed
// the contract from being announced as selected: a printed block is a
// statement that the run intends to perform those writes.
func TestScaleRunPrintsNothingForARejectedScenario(t *testing.T) {
	logs := captureInfoLogs(t, func() {
		_, err := scaleValidator(t).ValidatePhases(
			t.Context(), []Phase{PhaseScale}, scaleRecipeInput("restarts-alpha", "restarts-absent"), nil)
		errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "restarts-absent")
	})
	if strings.Contains(logs, "scale scenario selected") {
		t.Errorf("the run announced a scenario although it was rejected; log:\n%s", logs)
	}
}

// TestScaleDigestBindsTheReferencedRunnerConfigContent pins ADR-033's rule
// that provider-supplied content is bound by its bytes, not by its path: the
// same configRef over different content is a different definition.
func TestScaleDigestBindsTheReferencedRunnerConfigContent(t *testing.T) {
	digestFor := func(t *testing.T, config []byte) string {
		t.Helper()
		files := scaleDataFiles()
		files["scale/runner.yaml"] = config
		v := New(WithDataProvider(providertest.NewMap(files)), WithVersion("test"), WithNoCluster(true))
		results, err := v.ValidatePhase(t.Context(), PhaseScale, scaleRecipeInput("config-ref"), nil)
		if err != nil {
			t.Fatalf("ValidatePhase() = %v", err)
		}
		tests := results.Report.Results.Tests
		if len(tests) != 1 {
			t.Fatalf("report lists %d tests, want 1", len(tests))
		}
		_, digest, found := strings.Cut(tests[0].Message, "definition digest ")
		if !found {
			t.Fatalf("skip message %q carries no definition digest", tests[0].Message)
		}
		return strings.TrimSuffix(digest, ")")
	}
	first := digestFor(t, []byte(scaleRunnerConfig))
	if !strings.HasPrefix(first, "sha256:") {
		t.Fatalf("digest %q is not a sha256 digest", first)
	}
	if same := digestFor(t, []byte(scaleRunnerConfig)); same != first {
		t.Errorf("identical runner config gave %s then %s", first, same)
	}
	if changed := digestFor(t, []byte("qps: 21\n")); changed == first {
		t.Errorf("editing the referenced runner config left the digest at %s", first)
	}
}

// TestPreflightScaleRejectsOversizedScenariosBeforeAnyClusterCall is the
// step-2 ordering rule: an oversized --data entry is rejected before any Job
// exists, so no cluster call may have been made.
func TestPreflightScaleRejectsOversizedScenariosBeforeAnyClusterCall(t *testing.T) {
	cs := fake.NewSimpleClientset()
	v := scaleValidator(t)
	v.kubeClientFactory = func(string) (kubernetes.Interface, error) {
		t.Error("an oversized scale scenario reached cluster client construction")
		return cs, nil
	}
	_, err := v.ValidatePhases(t.Context(), []Phase{PhaseScale}, scaleRecipeInput("config-ref-oversized"), nil)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "ConfigMap limit")
	if actions := cs.Actions(); len(actions) != 0 {
		t.Errorf("cluster actions = %v, want none", actions)
	}
}

// TestPreflightScaleRejectsScenariosTooLargeInAggregate covers the bound that
// no single scenario trips: each fits the ConfigMap, together they do not.
func TestPreflightScaleRejectsScenariosTooLargeInAggregate(t *testing.T) {
	const half = defaults.ConfigMapMaxBytes/2 + 1
	files := scaleDataFiles()
	files["scale/runner.yaml"] = bytes.Repeat([]byte("y"), half)
	files["scale/runner-b.yaml"] = bytes.Repeat([]byte("z"), half)
	files["validators/catalog.yaml"] = []byte(scaleCatalogYAML + `  - name: config-ref-b
    timeout: 30m
    runner: {type: kube-burner, configRef: scale/runner-b.yaml}
    disruptiveActions: []
`)
	v := New(WithDataProvider(providertest.NewMap(files)), WithVersion("test"), WithNoCluster(true))

	if err := v.PreflightScale(t.Context(), scaleRecipeInput("config-ref")); err != nil {
		t.Fatalf("one half-sized scenario must be accepted: %v", err)
	}
	err := v.PreflightScale(t.Context(), scaleRecipeInput("config-ref", "config-ref-b"))
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "ConfigMap limit")
}

// scaleLiveBanner is the warning that must precede the plan block on a live
// run: without it the resolved namespaces and workloads read as a rehearsal,
// when they are writes about to happen.
const scaleLiveBanner = "a live scale run executes the scenarios below"

// TestScaleRunWarnsThatALiveRunExecutesTheScenarios pins the banner that
// precedes the plan on the live path. Only the run announces a scenario, so
// this is the one place the warning can appear.
func TestScaleRunWarnsThatALiveRunExecutesTheScenarios(t *testing.T) {
	s := resolvedScaleScenario(t, "restarts-alpha")
	logs := captureInfoLogs(t, func() {
		scaleValidator(t).announceScenarios([]scaleScenario{s})
	})
	if !strings.Contains(logs, scaleLiveBanner) {
		t.Errorf("live run lacks the disruption banner; log:\n%s", logs)
	}
	if banner, plan := strings.Index(logs, scaleLiveBanner),
		strings.Index(logs, "scale scenario selected"); banner > plan {
		t.Errorf("banner printed after the plan (banner at %d, plan at %d); log:\n%s", banner, plan, logs)
	}
}

// TestScaleRunNoClusterOmitsTheLiveBanner keeps the banner off the path it
// does not describe: --no-cluster creates nothing and disrupts nothing, so
// warning that it does would teach an operator to ignore the warning.
func TestScaleRunNoClusterOmitsTheLiveBanner(t *testing.T) {
	logs := captureInfoLogs(t, func() {
		v := scaleValidator(t, WithNoCluster(true))
		if _, err := v.ValidatePhases(t.Context(), []Phase{PhaseScale}, scaleRecipeInput("restarts-alpha"), nil); err != nil {
			t.Fatalf("ValidatePhases() = %v", err)
		}
	})
	if strings.Contains(logs, scaleLiveBanner) {
		t.Errorf("--no-cluster run printed the live-run banner; log:\n%s", logs)
	}
	if !strings.Contains(logs, "scale scenario selected") {
		t.Errorf("--no-cluster run did not print the plan; log:\n%s", logs)
	}
}

// scaleConfigRefEntry is a well-formed entry whose runner configuration comes
// from the data directory, for exercising readRunnerConfig on its own.
func scaleConfigRefEntry() v1.ScaleEntry {
	return v1.ScaleEntry{
		Name:              "config-ref",
		Timeout:           30 * time.Minute,
		Runner:            v1.ScaleRunner{Type: "kube-burner", ConfigRef: "scale/runner.yaml"},
		DisruptiveActions: []v1.DisruptiveAction{},
	}
}

// TestReadRunnerConfigSeparatesInfrastructureFromAuthoring pins what the two
// non-contract paths in readRunnerConfig decide: a dead context and an
// unreadable mount both produce an error rather than a problem string, so an
// aborted or broken read is never reported to the operator as a recipe defect
// to edit, and the codes differ so a caller that retries one does not retry
// the other. Ctrl-C and an expired deadline reach the same message by the same
// branch but part on code, because only one of them is worth retrying.
//
// The sibling ErrCodeTimeout path — readCtx reaching defaults.FileReadTimeout
// while the parent is still live — is not covered here: it needs the parent to
// outlive a 30-second inner deadline, which no test can reach without actually
// waiting it out.
func TestReadRunnerConfigSeparatesInfrastructureFromAuthoring(t *testing.T) {
	tests := []struct {
		name     string
		readErr  error
		deadCtx  func(context.Context) context.Context
		wantCode errors.ErrorCode
		wantSub  string
	}{
		{
			name:    "caller aborted the run",
			readErr: stderrors.New("read aborted"),
			deadCtx: func(ctx context.Context) context.Context {
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				return canceled
			},
			wantCode: errors.ErrCodeCanceled,
			wantSub:  `interrupted while reading runner config "scale/runner.yaml"`,
		},
		{
			name:    "the caller's own deadline had already passed",
			readErr: stderrors.New("read aborted"),
			deadCtx: func(ctx context.Context) context.Context {
				expired, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
				t.Cleanup(cancel)
				return expired
			},
			wantCode: errors.ErrCodeTimeout,
			wantSub:  `interrupted while reading runner config "scale/runner.yaml"`,
		},
		{
			name:     "the data directory is unreadable",
			readErr:  stderrors.New("input/output error"),
			wantCode: errors.ErrCodeInternal,
			wantSub:  `failed to read runner config "scale/runner.yaml"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := New(WithDataProvider(&fakeDataProvider{readErr: tt.readErr}), WithVersion("test"))
			ctx := t.Context()
			if tt.deadCtx != nil {
				ctx = tt.deadCtx(ctx)
			}
			content, problems, err := v.readRunnerConfig(ctx, scaleConfigRefEntry())
			errorstest.WantError(t, err, tt.wantCode, tt.wantSub)
			if content != "" {
				t.Errorf("content = %q, want none", content)
			}
			if len(problems) != 0 {
				t.Errorf("problems = %v, want none: this is not a contract defect", problems)
			}
		})
	}
}

// TestResolveScaleScenarioPropagatesADeadContext keeps the classification from
// being flattened by the caller: resolveScaleScenario aggregates contract
// defects, and an expired read must leave that aggregation entirely rather
// than join it as one more problem string the operator would try to edit away.
func TestResolveScaleScenarioPropagatesADeadContext(t *testing.T) {
	v := New(WithDataProvider(&fakeDataProvider{readErr: stderrors.New("read aborted")}), WithVersion("test"))
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()

	_, problems, err := v.resolveScaleScenario(ctx, scaleConfigRefEntry(), map[string]recipe.ComponentRef{})
	errorstest.WantReportedCode(t, err, errors.ErrCodeTimeout)
	if len(problems) != 0 {
		t.Errorf("problems = %v, want none alongside a propagated error", problems)
	}
}

// TestScaleRunOmitsTheBannerForARejectedScenario keeps the banner with the
// plan it introduces: a rejected contract prints neither.
func TestScaleRunOmitsTheBannerForARejectedScenario(t *testing.T) {
	logs := captureInfoLogs(t, func() {
		_, err := scaleValidator(t).ValidatePhases(
			t.Context(), []Phase{PhaseScale}, scaleRecipeInput("restarts-alpha", "restarts-absent"), nil)
		errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "restarts-absent")
	})
	if strings.Contains(logs, "no scale runner ships in this build") {
		t.Errorf("a rejected run announced a plan banner; log:\n%s", logs)
	}
}

// TestPreflightScaleRejectsAScenarioOversizedByItsInlineLoad reaches the
// per-scenario definition-size bound, which nothing else can: a configRef
// large enough trips readRunnerConfig's own bound first, and several
// individually-fitting scenarios trip the aggregate bound instead. It builds
// its own catalog so the other subtests do not re-parse a megabyte of YAML.
func TestPreflightScaleRejectsAScenarioOversizedByItsInlineLoad(t *testing.T) {
	files := scaleDataFiles()
	files["validators/catalog.yaml"] = []byte(scaleCatalogYAML + scaleOversizedLoadEntryYAML())
	v := New(WithDataProvider(providertest.NewMap(files)), WithVersion("test"))

	err := v.PreflightScale(t.Context(), scaleRecipeInput("load-oversized"))
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "effective definition is")
}

// TestPreflightScaleEnvironment pins the ADR-033 rule that a live scale run
// records the cluster it was measured on, and the shape that record takes. A
// --no-cluster run produces no result and so may omit it, but a value it does
// give is held to the same rules, so a rehearsal cannot accept a string the
// live run would reject.
//
// ASSUMED, NOT SETTLED (plan Q2): that --no-cluster may omit it.
func TestPreflightScaleEnvironment(t *testing.T) {
	tests := []struct {
		name        string
		environment string
		noCluster   bool
		want        string
	}{
		{"live run records one", "eks-h100-training", false, ""},
		{"live run without one", "", false, "must record the environment it ran against"},
		{"live run with only whitespace", "   ", false, "must record the environment it ran against"},
		{"no-cluster run may omit it", "", true, ""},
		{"no-cluster run records one", "eks-h100-training", true, ""},
		{"surrounding whitespace is trimmed, not rejected", "  eks-h100  ", false, ""},
		{"longest accepted", strings.Repeat("e", defaults.ScaleEnvironmentMaxBytes), false, ""},
		{"one byte over", strings.Repeat("e", defaults.ScaleEnvironmentMaxBytes+1), false, "above the"},
		{"over the limit on a no-cluster run too", strings.Repeat("e", defaults.ScaleEnvironmentMaxBytes+1), true, "above the"},
		{"two lines", "eks-h100\nand-another", false, "must be a single line"},
		{"carriage return", "eks-h100\rand-another", false, "must be a single line"},
		{"terminal escape", "eks-h100\x1b[2K", false, "no control characters"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := scaleValidator(t, WithScaleEnvironment(tt.environment), WithNoCluster(tt.noCluster))
			err := v.PreflightScale(t.Context(), scaleRecipeInput("ok"))
			if tt.want == "" {
				if err != nil {
					t.Fatalf("PreflightScale() = %v, want it accepted", err)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
		})
	}
}

// The recorded environment reaches the CTRF report that carries the result,
// trimmed. A report that does not name the cluster it describes is not
// evidence of anything, and the whole point of requiring the flag is that the
// value lands here.
func TestScaleReportRecordsTheEnvironment(t *testing.T) {
	v := scaleValidator(t, WithNoCluster(true), WithScaleEnvironment("  eks-h100-training  "))
	v.kubeClientFactory = scaleNoClusterClient(t)

	result, err := v.ValidatePhase(t.Context(), PhaseScale, scaleRecipeInput("ok"), nil)
	if err != nil {
		t.Fatalf("ValidatePhase() = %v", err)
	}
	env := result.Report.Results.Environment
	if env == nil {
		t.Fatal("the scale report carries no environment")
	}
	if env.TestEnvironment != "eks-h100-training" {
		t.Errorf("testEnvironment = %q, want the trimmed value", env.TestEnvironment)
	}
}

// A --no-cluster run that recorded no environment must carry no environment
// block at all, rather than one naming the empty string.
func TestScaleReportOmitsAnAbsentEnvironment(t *testing.T) {
	v := scaleValidator(t, WithNoCluster(true), WithScaleEnvironment(""))
	v.kubeClientFactory = scaleNoClusterClient(t)

	result, err := v.ValidatePhase(t.Context(), PhaseScale, scaleRecipeInput("ok"), nil)
	if err != nil {
		t.Fatalf("ValidatePhase() = %v", err)
	}
	if env := result.Report.Results.Environment; env != nil {
		t.Errorf("environment = %+v, want none", env)
	}
}

// A scale check whose name cannot name a Kubernetes Job is rejected offline.
// generateJobName panics on such a name, and a panic in the middle of the
// phase would take the scenarios that had already reported with it.
func TestPreflightScaleRejectsANameNoJobCanCarry(t *testing.T) {
	long := strings.Repeat("s", 50)
	files := scaleDataFiles()
	files["validators/catalog.yaml"] = []byte(scaleCatalogYAML + `  - name: ` + long + `
    timeout: 30m
    runner: {type: kube-burner}
    disruptiveActions: []
`)
	v := New(WithDataProvider(providertest.NewMap(files)), WithVersion("test"),
		WithScaleEnvironment(scaleTestEnvironment))

	err := v.PreflightScale(t.Context(), scaleRecipeInput(long))
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "must fit in 49")
}

// The definitions travel nested inside the validation input, each under a
// name and a digest, beside everything else the input carries. Summing the
// definitions alone admits a selection the ConfigMap then refuses — inside
// prepareCluster, after the namespace, the service account and the
// cluster-admin binding already exist, which is exactly what this preflight
// promises happens only after it passes.
func TestPreflightScaleMeasuresTheInputItWillWriteNotTheDefinitions(t *testing.T) {
	// Under the limit as a definition, over it once serialized into the
	// input: YAML indents and re-quotes every line it nests.
	const nearly = defaults.ConfigMapMaxBytes/2 - 20000
	files := scaleDataFiles()
	files["scale/runner.yaml"] = bytes.Repeat([]byte("y\n"), nearly/2)
	v := New(WithDataProvider(providertest.NewMap(files)), WithVersion("test"), WithNoCluster(true))

	err := v.PreflightScale(t.Context(), scaleRecipeInput("config-ref"))
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "ConfigMap limit")
	if !strings.Contains(err.Error(), "the validation input carrying the selected scale scenarios") {
		t.Errorf("error = %v, want it to name what was measured", err)
	}
}

// A scale run refuses the validator node selector rather than ignoring it.
// BuildScaleJobPlan carries none, so a caller that set one and was not told
// would believe it had confined a disruptive runner it had not. The CLI
// rejects the flag; this is the same rule for every other caller, and it is
// what makes a wrong option fail instead of reading as a right one.
//
// Tolerations are deliberately not checked: New defaults them to
// tolerate-all, so a non-empty value does not say a caller set one.
func TestScaleRejectsTheValidatorNodeSelector(t *testing.T) {
	v := scaleValidator(t, WithNoCluster(true), WithNodeSelector(map[string]string{"pool": "cpu"}))
	_, err := v.ValidatePhases(t.Context(), []Phase{PhaseScale}, scaleRecipeInput("ok"), nil)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "does not take the validator node selector")

	// The default tolerate-all must not be mistaken for a caller's choice.
	ok := scaleValidator(t, WithNoCluster(true))
	if _, err := ok.ValidatePhases(t.Context(), []Phase{PhaseScale}, scaleRecipeInput("ok"), nil); err != nil {
		t.Errorf("a plain scale run was rejected: %v", err)
	}
}

// The CLI rejects --bundle for a scale run. The validator rejects it too, so
// an SDK caller is told the same thing rather than having the option dropped:
// an option that fails loudly on one surface and silently on the other is
// what makes a wrong option read as a right one.
func TestScaleRejectsABundle(t *testing.T) {
	v := scaleValidator(t, WithNoCluster(true), WithBundle(t.TempDir()))
	_, err := v.ValidatePhases(t.Context(), []Phase{PhaseScale}, scaleRecipeInput("ok"), nil)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "does not take a bundle")

	ok := scaleValidator(t, WithNoCluster(true))
	if _, err := ok.ValidatePhases(t.Context(), []Phase{PhaseScale}, scaleRecipeInput("ok"), nil); err != nil {
		t.Errorf("a plain scale run was rejected: %v", err)
	}
}
