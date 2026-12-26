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
	"log/slog"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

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
`

func scaleValidator(t *testing.T, opts ...Option) *Validator {
	t.Helper()
	dp := providertest.NewMap(map[string][]byte{"validators/catalog.yaml": []byte(scaleCatalogYAML)})
	return New(append([]Option{WithDataProvider(dp), WithVersion("test")}, opts...)...)
}

func scaleRecipeInput(checks ...string) *v1.ValidationInput {
	in := v1.NewValidationInput()
	in.Config.Scale = &recipe.ScalePhase{Checks: checks}
	in.ComponentRefs = []recipe.ComponentRef{
		{Name: "alpha"},
		{Name: "off", Overrides: map[string]any{"enabled": false}},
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
		{"component missing from the recipe", scaleRecipeInput("needs-missing"), nil, `component "absent" which is not in the recipe`},
		{"component disabled", scaleRecipeInput("needs-disabled"), nil, `component "off" which is disabled`},
		{"envelope reaches the operation budget", scaleRecipeInput("over-65m55s"), nil, "strictly below the operation budget"},
		{"timeout that overflows the envelope sum", scaleRecipeInput("overflow-2562047h40m"), nil, "strictly below the operation budget"},
		{"skip list", scaleRecipeInput("ok"), []Option{WithSkipChecks("ok")}, "skipChecks is not supported"},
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
		err := scaleValidator(t).preflightScale(cat, scaleRecipeInput("bad"))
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
		if tc.Message != "skipped - no-cluster mode" {
			t.Errorf("%s message = %q, want the no-cluster message", tc.Name, tc.Message)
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
			v := scaleValidator(t)
			v.kubeClientFactory = func(string) (kubernetes.Interface, error) {
				t.Error("the live scale phase reached cluster client construction")
				return cs, nil
			}
			err := call(v)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "scale phase runner is not available")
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
