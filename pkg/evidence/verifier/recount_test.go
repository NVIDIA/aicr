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

package verifier

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/validator"
	"aicr.run/pkg/validator/baselinetest"
	"aicr.run/pkg/validator/ctrf"
)

// baselineExits are the verdicts the evidence recount plan pins for every
// baseline scenario's default bundle.
var baselineExits = map[string]int{
	"all-pass":                0,
	"all-skipped-live-phase":  0,
	"exit-2-unstamped":        0,
	"goroutine-panic-stamped": 0,
	"no-cluster":              0,
	"observation-only":        0,
	"self-skip-reason":        0,
	"skip-check":              0,
	"check-fails":             1,
	"fail-fast":               1,
	"interrupted":             1,
	"recovered-panic":         1,
	"timeout":                 1,
}

// legacyExits are the verdicts of the frozen schema 1.1.0 bundles.
var legacyExits = map[string]int{
	"all-pass":               0,
	"all-skipped-live-phase": 0,
	"check-fails":            1,
	"fail-fast":              1,
}

func verifyBundle(t *testing.T, dir string) *VerifyResult {
	t.Helper()
	result, err := Verify(t.Context(), VerifyOptions{Input: dir})
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	return result
}

func wantRecountStep(t *testing.T, r *VerifyResult, want StepStatus) *StepResult {
	t.Helper()
	s := stepByNumber(t, r, stepRecount)
	if s.Name != "results-recount" {
		t.Errorf("step %d name = %q, want results-recount", stepRecount, s.Name)
	}
	if s.Status != want {
		t.Errorf("step %d = %s (%s, rows %+v), want %s", stepRecount, s.Status, s.Detail, s.SubRows, want)
	}
	return s
}

// emitPhases emits scenario's bundle requesting phases, in that order, with
// only those phases' results.
func emitPhases(t *testing.T, scenario string, phases ...validator.Phase) string {
	t.Helper()
	return emitBaselineBundleWith(t, scenario, func(o *attestation.EmitOptions) {
		o.Phases = phases
		o.PhaseResults = slices.DeleteFunc(o.PhaseResults, func(pr *validator.PhaseResult) bool {
			return !slices.Contains(phases, pr.Phase)
		})
	})
}

// editPredicate rewrites the predicate in dir's unsigned statement. The
// statement is outside the manifest, so nothing needs re-digesting.
func editPredicate(t *testing.T, dir string, edit func(*attestation.Predicate)) {
	t.Helper()
	path := filepath.Join(dir, attestation.StatementFilename)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var stmt map[string]json.RawMessage
	if err = json.Unmarshal(body, &stmt); err != nil {
		t.Fatal(err)
	}
	var pred attestation.Predicate
	if err = json.Unmarshal(stmt["predicate"], &pred); err != nil {
		t.Fatal(err)
	}
	edit(&pred)
	if stmt["predicate"], err = json.Marshal(&pred); err != nil {
		t.Fatal(err)
	}
	if body, err = json.MarshalIndent(stmt, "", "  "); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

// rewriteBundleFile replaces the bundle file rel with body and re-digests it:
// its manifest.json entry, predicate.manifest.digest and, for a phase report,
// the phase's ctrfDigest. The edit therefore passes step 4 and reaches the
// recount.
func rewriteBundleFile(t *testing.T, dir, rel string, body []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), body, 0o600); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, attestation.ManifestFilename))
	if err != nil {
		t.Fatal(err)
	}
	var manifest attestation.Manifest
	if err = json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(manifest.Files, func(f attestation.ManifestFile) bool { return f.Path == rel })
	if i < 0 {
		t.Fatalf("manifest.json has no entry for %s", rel)
	}
	digest := attestation.HashBytesSHA256(body)
	manifest.Files[i].SHA256, manifest.Files[i].Size = digest, int64(len(body))
	manifestDigest, err := attestation.WriteManifest(dir, &manifest)
	if err != nil {
		t.Fatal(err)
	}
	editPredicate(t, dir, func(p *attestation.Predicate) {
		p.Manifest.Digest = manifestDigest
		for phase, s := range p.Phases {
			if attestation.CTRFRelPath(phase) == rel {
				s.CTRFDigest = digest
				p.Phases[phase] = s
			}
		}
	})
}

// editReport rewrites phase's bundled report with edit and re-digests it.
func editReport(t *testing.T, dir string, phase attestation.Phase, edit func(*ctrf.Report)) {
	t.Helper()
	rel := attestation.CTRFRelPath(phase)
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	var report ctrf.Report
	if err = json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	edit(&report)
	if data, err = json.MarshalIndent(&report, "", "  "); err != nil {
		t.Fatal(err)
	}
	rewriteBundleFile(t, dir, rel, append(data, '\n'))
}

// stampedOutcomes returns the outcome each of pred's bundled reports carries.
func stampedOutcomes(t *testing.T, dir string, pred *attestation.Predicate) map[attestation.Phase]*ctrf.Outcome {
	t.Helper()
	out := map[attestation.Phase]*ctrf.Outcome{}
	for phase := range pred.Phases {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(attestation.CTRFRelPath(phase))))
		if err != nil {
			t.Fatal(err)
		}
		var report ctrf.Report
		if err = json.Unmarshal(data, &report); err != nil {
			t.Fatal(err)
		}
		if env := report.Results.Environment; env == nil || env.Extra == nil || env.Extra.Outcome == nil {
			t.Fatalf("%s carries no stamped outcome", phase)
		}
		out[phase] = report.Results.Environment.Extra.Outcome
	}
	return out
}

func TestPhaseDigestsCaptureReturnsHashedBytes(t *testing.T) {
	tests := []struct {
		name    string
		tamper  bool
		wantErr bool
	}{
		{name: "intact"},
		{name: "tampered report", tamper: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := emitBaselineBundle(t, "all-pass")
			mat := &MaterializedBundle{BundleDir: dir}
			pred, _, err := loadUnsignedPredicate(t.Context(), mat)
			if err != nil {
				t.Fatal(err)
			}
			if tt.tamper {
				path := filepath.Join(dir, filepath.FromSlash(attestation.CTRFRelPath(attestation.PhaseDeployment)))
				if err = os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			reports, rows, err := checkPhaseDigestsCapture(t.Context(), mat, pred)
			if tt.wantErr {
				if err == nil || len(rows) == 0 || reports != nil {
					t.Fatalf("err = %v, rows = %+v, reports = %d, want an error, rows and no reports", err, rows, len(reports))
				}
				return
			}
			if err != nil {
				t.Fatalf("checkPhaseDigestsCapture: %v (rows %+v)", err, rows)
			}
			if len(reports) != len(pred.Phases) {
				t.Errorf("captured %d reports, want %d", len(reports), len(pred.Phases))
			}
			for phase, s := range pred.Phases {
				if got := attestation.HashBytesSHA256(reports[phase]); got != s.CTRFDigest {
					t.Errorf("%s: sha256 of captured bytes = %s, want ctrfDigest %s", phase, got, s.CTRFDigest)
				}
			}
		})
	}
}

func TestRecountRoundTrip(t *testing.T) {
	for _, scenario := range baselinetest.Scenarios(t) {
		t.Run(scenario, func(t *testing.T) {
			wantExit, ok := baselineExits[scenario]
			if !ok {
				t.Fatalf("no pinned exit for scenario %q", scenario)
			}
			dir := emitBaselineBundle(t, scenario)
			result := verifyBundle(t, dir)
			wantRecountStep(t, result, StepPassed)
			if result.Exit != wantExit {
				t.Errorf("Exit = %d, want %d", result.Exit, wantExit)
			}
			if result.Outcome == nil {
				t.Fatal("Outcome is nil")
			}
			for phase, stamped := range stampedOutcomes(t, dir, result.Predicate) {
				if !reflect.DeepEqual(result.Outcome, stamped) {
					t.Errorf("Outcome = %+v, want the outcome stamped in %s: %+v", result.Outcome, phase, stamped)
				}
			}
		})
	}
}

// TestRecountLastReportWins pins that the emitter and the recount agree on
// which report counts when a phase has more than one result: the later one,
// which is also the one the bundle carries.
func TestRecountLastReportWins(t *testing.T) {
	dir := emitBaselineBundleWith(t, "all-pass", func(o *attestation.EmitOptions) {
		for _, p := range baselinetest.Load(t, "check-fails").Phases {
			if p.Phase == string(validator.PhaseDeployment) {
				o.PhaseResults = append(o.PhaseResults,
					&validator.PhaseResult{Phase: validator.PhaseDeployment, Status: p.Status, Report: p.Report})
			}
		}
	})
	result := verifyBundle(t, dir)
	wantRecountStep(t, result, StepPassed)
	if result.Exit != ExitValidPhaseFailures {
		t.Errorf("Exit = %d, want %d", result.Exit, ExitValidPhaseFailures)
	}
	if got := result.Predicate.Phases[attestation.PhaseDeployment]; got.Failed != 1 || got.State != "failed" {
		t.Errorf("deployment = %+v, want the later, failing report's counts and state", got)
	}
}

func TestRecountRequestedPhaseOrder(t *testing.T) {
	order := []validator.Phase{validator.PhaseConformance, validator.PhaseDeployment}
	result := verifyBundle(t, emitPhases(t, "all-pass", order...))
	wantRecountStep(t, result, StepPassed)
	want := []attestation.Phase{attestation.PhaseConformance, attestation.PhaseDeployment}
	if got := result.Predicate.Run.Phases; !slices.Equal(got, want) {
		t.Errorf("run.phases = %v, want %v", got, want)
	}
	if result.Exit != ExitValidPassed {
		t.Errorf("Exit = %d, want %d", result.Exit, ExitValidPassed)
	}
}

func TestRecountEmptyPhase(t *testing.T) {
	dir := emitBaselineBundleWith(t, "all-pass", func(o *attestation.EmitOptions) {
		o.Recipe.Validation.Performance = nil
		o.Phases = []validator.Phase{validator.PhasePerformance}
		o.PhaseResults = []*validator.PhaseResult{
			{Phase: validator.PhasePerformance, Status: ctrf.StatusSkipped, Report: &ctrf.Report{}},
		}
	})
	result := verifyBundle(t, dir)
	wantRecountStep(t, result, StepPassed)
	if result.Exit != ExitValidPassed {
		t.Errorf("Exit = %d, want %d", result.Exit, ExitValidPassed)
	}
	s := result.Predicate.Phases[attestation.PhasePerformance]
	if s.Expected == nil || len(*s.Expected) != 0 || s.Results == nil || len(*s.Results) != 0 {
		t.Errorf("performance = %+v, want an empty expected and results", s)
	}
}

func TestRecountSkippedAfterInventoryFailure(t *testing.T) {
	dir := emitBaselineBundle(t, "all-pass")
	if err := os.WriteFile(filepath.Join(dir, attestation.RecipeFilename), []byte("kind: RecipeResult\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	result := verifyBundle(t, dir)
	wantRecountStep(t, result, StepSkipped)
	if result.Outcome != nil {
		t.Errorf("Outcome = %+v, want nil", result.Outcome)
	}
	if result.FailureCause == nil || result.FailureCause.Class != CauseIntegrity {
		t.Errorf("FailureCause = %+v, want class %s", result.FailureCause, CauseIntegrity)
	}
}

func TestRecountTamper(t *testing.T) {
	deployment := func(edit func(*attestation.PhaseSummary)) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			editPredicate(t, dir, func(p *attestation.Predicate) {
				s := p.Phases[attestation.PhaseDeployment]
				edit(&s)
				p.Phases[attestation.PhaseDeployment] = s
			})
		}
	}
	run := func(edit func(*attestation.PredicateRun)) func(*testing.T, string) {
		return func(t *testing.T, dir string) {
			editPredicate(t, dir, func(p *attestation.Predicate) { edit(p.Run) })
		}
	}
	tests := []struct {
		name     string
		scenario string
		phases   []validator.Phase // requested at emit; nil requests the default
		tamper   func(*testing.T, string)
		wantKey  string
		wantText string // in the row's key or value
	}{
		{
			name: "counts", scenario: "all-pass",
			tamper:  deployment(func(s *attestation.PhaseSummary) { s.Passed++ }),
			wantKey: "phases.deployment.passed",
		},
		{
			name: "state", scenario: "all-pass",
			tamper:  deployment(func(s *attestation.PhaseSummary) { s.State = "failed" }),
			wantKey: "phases.deployment.state", wantText: "failed",
		},
		{
			name: "expected", scenario: "all-pass",
			tamper: deployment(func(s *attestation.PhaseSummary) {
				dropped := (*s.Expected)[1:]
				s.Expected = &dropped
			}),
			wantKey: "phases.deployment.expected",
		},
		{
			name: "results", scenario: "all-pass",
			tamper: deployment(func(s *attestation.PhaseSummary) {
				results := map[string]int{"demonstrated": (*s.Results)["demonstrated"] - 1}
				s.Results = &results
			}),
			wantKey: "phases.deployment.results",
		},
		{
			name: "verdict", scenario: "all-pass",
			tamper:  run(func(r *attestation.PredicateRun) { r.Verdict = "failed" }),
			wantKey: "run.verdict", wantText: "failed",
		},
		{
			name: "phase set", scenario: "all-pass", phases: []validator.Phase{validator.PhaseDeployment},
			tamper: run(func(r *attestation.PredicateRun) {
				r.Phases = append(r.Phases, attestation.PhaseConformance)
			}),
			wantKey: "run.phases", wantText: "conformance",
		},
		{
			name: "phase set unrequested entry", scenario: "all-pass",
			tamper: run(func(r *attestation.PredicateRun) {
				r.Phases = []attestation.Phase{attestation.PhaseDeployment, attestation.PhaseConformance}
			}),
			wantKey: "run.phases", wantText: "performance",
		},
		{
			name: "phase set none requested", scenario: "all-pass",
			tamper:  run(func(r *attestation.PredicateRun) { r.Phases = []attestation.Phase{} }),
			wantKey: "run.phases", wantText: "deployment",
		},
		{
			name: "withheld", scenario: "skip-check",
			tamper:  run(func(r *attestation.PredicateRun) { r.Withheld = []string{"nope"} }),
			wantKey: "run.withheld", wantText: "nope",
		},
		{
			name: "failFast", scenario: "fail-fast",
			tamper:  run(func(r *attestation.PredicateRun) { r.FailFast = new(false) }),
			wantKey: "run.failFast", wantText: "fail-fast",
		},
		{
			name: "stamped outcome", scenario: "all-pass",
			tamper: func(t *testing.T, dir string) {
				editReport(t, dir, attestation.PhaseDeployment, func(r *ctrf.Report) {
					r.Results.Environment.Extra.Outcome.Verdict = "failed"
				})
			},
			wantKey: "ctrf/deployment.json", wantText: "outcome",
		},
		{
			name: "report", scenario: "all-pass",
			tamper: func(t *testing.T, dir string) {
				rewriteBundleFile(t, dir, attestation.CTRFRelPath(attestation.PhaseDeployment), []byte("not json"))
			},
			wantKey: "ctrf/deployment.json", wantText: "report",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var dir string
			if tt.phases != nil {
				dir = emitPhases(t, tt.scenario, tt.phases...)
			} else {
				dir = emitBaselineBundle(t, tt.scenario)
			}
			tt.tamper(t, dir)
			result := verifyBundle(t, dir)
			step := wantRecountStep(t, result, StepFailed)
			if result.Exit != ExitInvalid {
				t.Errorf("Exit = %d, want %d", result.Exit, ExitInvalid)
			}
			if result.FailureCause == nil || result.FailureCause.Class != CauseIntegrity {
				t.Errorf("FailureCause = %+v, want class %s", result.FailureCause, CauseIntegrity)
			}
			found := slices.ContainsFunc(step.SubRows, func(row KV) bool {
				return row.Key == tt.wantKey && strings.Contains(row.Key+" "+row.Value, tt.wantText)
			})
			if !found {
				t.Errorf("rows = %+v, want one keyed %q naming %q", step.SubRows, tt.wantKey, tt.wantText)
			}
		})
	}
}

func TestRecountLegacy(t *testing.T) {
	for scenario, wantExit := range legacyExits {
		t.Run(scenario, func(t *testing.T) {
			result := verifyBundle(t, legacyBundle(t, scenario))
			wantRecountStep(t, result, StepPassed)
			if result.Outcome == nil {
				t.Error("Outcome is nil")
			}
			if result.Exit != wantExit {
				t.Errorf("Exit = %d, want %d", result.Exit, wantExit)
			}
		})
	}

	tests := []struct {
		name        string
		tamper      func(*testing.T, string)
		wantKey     string // of the single row
		wantOutcome bool
	}{
		{
			name: "count mismatch",
			tamper: func(t *testing.T, dir string) {
				editPredicate(t, dir, func(p *attestation.Predicate) {
					s := p.Phases[attestation.PhaseDeployment]
					s.Passed++
					p.Phases[attestation.PhaseDeployment] = s
				})
			},
			wantKey:     "phases.deployment.passed",
			wantOutcome: true,
		},
		{
			name: "unparseable report",
			tamper: func(t *testing.T, dir string) {
				rewriteBundleFile(t, dir, attestation.CTRFRelPath(attestation.PhaseDeployment), []byte("not json"))
			},
			wantKey: attestation.CTRFRelPath(attestation.PhaseDeployment),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := legacyBundle(t, "all-pass")
			tt.tamper(t, dir)
			result := verifyBundle(t, dir)
			step := wantRecountStep(t, result, StepInformational)
			if len(step.SubRows) != 1 || step.SubRows[0].Key != tt.wantKey {
				t.Errorf("rows = %+v, want one keyed %q", step.SubRows, tt.wantKey)
			}
			if (result.Outcome != nil) != tt.wantOutcome {
				t.Errorf("Outcome = %+v, want present %v", result.Outcome, tt.wantOutcome)
			}
			if result.Exit != legacyExits["all-pass"] || result.FailureCause != nil {
				t.Errorf("Exit = %d, FailureCause = %+v, want %d and nil", result.Exit, result.FailureCause, legacyExits["all-pass"])
			}
		})
	}
}

// TestRecountLegacyIgnoresStampedOutcome strips the outcome the frozen 1.1.0
// fixtures carry in their reports, which real evidence from before schema 1.2.0
// never had, and pins that the recount reaches the same result without it.
func TestRecountLegacyIgnoresStampedOutcome(t *testing.T) {
	for scenario, wantExit := range legacyExits {
		t.Run(scenario, func(t *testing.T) {
			stamped := verifyBundle(t, legacyBundle(t, scenario))
			dir := legacyBundle(t, scenario)
			for phase := range stampedOutcomes(t, dir, stamped.Predicate) {
				editReport(t, dir, phase, func(r *ctrf.Report) { r.Results.Environment.Extra.Outcome = nil })
			}

			result := verifyBundle(t, dir)
			wantRecountStep(t, result, StepPassed)
			if result.Exit != wantExit || result.FailureCause != nil {
				t.Errorf("Exit = %d, FailureCause = %+v, want %d and nil", result.Exit, result.FailureCause, wantExit)
			}
			if result.Outcome == nil {
				t.Fatal("Outcome is nil")
			}
			if !reflect.DeepEqual(result.Outcome, stamped.Outcome) {
				t.Errorf("Outcome = %+v, want %+v, the outcome recounted with the stamp", result.Outcome, stamped.Outcome)
			}
			for phase := range result.Predicate.Phases {
				data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(attestation.CTRFRelPath(phase))))
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(data), `"outcome"`) {
					t.Errorf("%s still carries a stamped outcome", phase)
				}
			}
		})
	}
}

// TestRecountContextEnded pins that a recount the context ends reaches no
// verdict: verdict 3, class canceled or transient, and no strict findings,
// for evidence the recount would otherwise pass.
func TestRecountContextEnded(t *testing.T) {
	canceled := func(t *testing.T) context.Context {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		return ctx
	}
	expired := func(t *testing.T) context.Context {
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		t.Cleanup(cancel)
		return ctx
	}
	tests := []struct {
		name      string
		bundle    func(*testing.T) string
		ctx       func(*testing.T) context.Context
		wantCode  errors.ErrorCode
		wantClass string
	}{
		{"1.2.0 canceled", emitted("all-pass"), canceled, errors.ErrCodeCanceled, CauseCanceled},
		{"1.2.0 deadline", emitted("all-pass"), expired, errors.ErrCodeTimeout, CauseTransient},
		{"1.1.0 canceled", func(t *testing.T) string { return legacyBundle(t, "all-pass") }, canceled,
			errors.ErrCodeCanceled, CauseCanceled},
		{"1.1.0 deadline", func(t *testing.T) string { return legacyBundle(t, "all-pass") }, expired,
			errors.ErrCodeTimeout, CauseTransient},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mat := &MaterializedBundle{BundleDir: tt.bundle(t)}
			pred, _, err := loadUnsignedPredicate(t.Context(), mat)
			if err != nil {
				t.Fatal(err)
			}
			full, err := checkPredicateSchema(pred)
			if err != nil {
				t.Fatal(err)
			}
			recipeYAML, _, _, err := checkInventoryCaptureRecipe(t.Context(), mat, pred.Manifest.Digest)
			if err != nil {
				t.Fatal(err)
			}
			reports, _, err := checkPhaseDigestsCapture(t.Context(), mat, pred)
			if err != nil {
				t.Fatal(err)
			}
			if o, rows, rerr := recount(t.Context(), pred, full, nil, recipeYAML, reports); rerr != nil || o == nil || len(rows) != 0 {
				t.Fatalf("live recount = (%+v, %+v, %v), want an outcome and no rows or error", o, rows, rerr)
			}

			ctx := tt.ctx(t)
			o, rows, err := recount(ctx, pred, full, nil, recipeYAML, reports)
			errorstest.WantReportedCode(t, err, tt.wantCode)
			if o != nil || rows != nil {
				t.Errorf("outcome = %+v, rows = %+v, want neither", o, rows)
			}

			r := &VerifyResult{StrictResults: true}
			if stepRecountCheck(ctx, r, pred, full, nil, recipeYAML, reports) {
				t.Error("stepRecountCheck reported a completed recount")
			}
			wantRecountStep(t, r, StepFailed)
			if r.Exit != ExitIncomplete {
				t.Errorf("Exit = %d, want %d", r.Exit, ExitIncomplete)
			}
			if r.FailureCause == nil || r.FailureCause.Class != tt.wantClass {
				t.Errorf("FailureCause = %+v, want class %s", r.FailureCause, tt.wantClass)
			}
			if r.Outcome != nil || r.StrictFindings != nil {
				t.Errorf("Outcome = %+v, StrictFindings = %q, want neither", r.Outcome, r.StrictFindings)
			}
			md := RenderMarkdown(r)
			for _, want := range []string{"Not evaluated: the results recount did not complete.", "(exit 3)"} {
				if !strings.Contains(md, want) {
					t.Errorf("missing %q in:\n%s", want, md)
				}
			}
		})
	}
}

func TestRenderPhaseStates(t *testing.T) {
	tests := []struct {
		name     string
		bundle   func(*testing.T) string
		wantNote bool
	}{
		{"1.2.0", func(t *testing.T) string { return emitBaselineBundle(t, "check-fails") }, false},
		{"1.1.0", func(t *testing.T) string { return legacyBundle(t, "check-fails") }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := verifyBundle(t, tt.bundle(t))
			if result.Outcome == nil {
				t.Fatal("Outcome is nil")
			}
			md := RenderMarkdown(result)
			lines := strings.Split(md, "\n")
			for _, po := range result.Outcome.Phases {
				i := slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, "**"+po.Phase+"** passed=") })
				if i < 0 {
					t.Fatalf("no phase line for %s in:\n%s", po.Phase, md)
				}
				if !strings.HasSuffix(lines[i], " state="+po.State) {
					t.Errorf("phase line %q, want it to end with state=%s", lines[i], po.State)
				}
			}
			if got := strings.Contains(md, "recomputed from evidence recorded before predicate schema 1.2.0"); got != tt.wantNote {
				t.Errorf("legacy note shown = %v, want %v in:\n%s", got, tt.wantNote, md)
			}
		})
	}
}

func TestRecountUndecodableInputs(t *testing.T) {
	recipeYAML := []byte("apiVersion: aicr.run/v1\nkind: RecipeResult\n")
	noRun := completePredicate()
	noRun.Run = nil
	tests := []struct {
		name       string
		pred       *attestation.Predicate
		full       bool
		recipeYAML []byte
		reports    map[attestation.Phase][]byte
		wantKey    string
		wantErr    bool
	}{
		{name: "full without run", pred: noRun, full: true, recipeYAML: recipeYAML,
			wantKey: "run", wantErr: true},
		{name: "full undecodable recipe", pred: completePredicate(), full: true, recipeYAML: []byte("{"),
			wantKey: attestation.RecipeFilename, wantErr: true},
		{name: "older undecodable recipe", pred: legacyPredicate("1.1.0"), recipeYAML: []byte("{"),
			wantKey: attestation.RecipeFilename},
		{name: "full report not captured", pred: completePredicate(), full: true, recipeYAML: recipeYAML,
			wantKey: attestation.CTRFRelPath(attestation.PhaseDeployment), wantErr: true},
		{name: "older report not captured", pred: legacyPredicate("1.1.0"), recipeYAML: recipeYAML,
			reports: map[attestation.Phase][]byte{}, wantKey: attestation.CTRFRelPath(attestation.PhaseDeployment)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o, rows, err := recount(t.Context(), tt.pred, tt.full, nil, tt.recipeYAML, tt.reports)
			if (err != nil) != tt.wantErr {
				t.Errorf("err = %v, want error %v", err, tt.wantErr)
			}
			if o != nil {
				t.Errorf("outcome = %+v, want nil", o)
			}
			if len(rows) != 1 || rows[0].Key != tt.wantKey {
				t.Errorf("rows = %+v, want one keyed %q", rows, tt.wantKey)
			}
		})
	}
}

func TestRecountOtherFromSchema110(t *testing.T) {
	report := []byte(`{"results":{"tests":[{"name":"a","status":"other"}]}}`)
	recipeYAML := []byte("apiVersion: aicr.run/v1\nkind: RecipeResult\n")
	tests := []struct {
		version  string
		wantRows int
	}{
		{"1.0.0", 0},
		{"1.1.0", 1},
	}
	for _, tt := range tests {
		t.Run(tt.version, func(t *testing.T) {
			pred := &attestation.Predicate{SchemaVersion: tt.version,
				Phases: map[attestation.Phase]attestation.PhaseSummary{attestation.PhaseDeployment: {}}}
			o, rows, err := recount(t.Context(), pred, false, nil, recipeYAML,
				map[attestation.Phase][]byte{attestation.PhaseDeployment: report})
			if err != nil || o == nil {
				t.Fatalf("outcome = %+v, err = %v, want an outcome and no error", o, err)
			}
			if len(rows) != tt.wantRows {
				t.Errorf("rows = %+v, want %d", rows, tt.wantRows)
			}
		})
	}
}

// endingContext reports no error for its first live calls to Err and end
// afterwards, so a test can end a context between two of the recount's checks.
type endingContext struct {
	context.Context
	live, calls int
	end         error
}

func (c *endingContext) Err() error {
	c.calls++
	if c.calls <= c.live {
		return nil
	}
	return c.end
}

// TestRecountContextEndsMidway ends the context at each of the recount's checks
// in turn: entry, each phase report, before classification and after it.
func TestRecountContextEndsMidway(t *testing.T) {
	mat := &MaterializedBundle{BundleDir: emitBaselineBundle(t, "all-pass")}
	pred, _, err := loadUnsignedPredicate(t.Context(), mat)
	if err != nil {
		t.Fatal(err)
	}
	recipeYAML, _, _, err := checkInventoryCaptureRecipe(t.Context(), mat, pred.Manifest.Digest)
	if err != nil {
		t.Fatal(err)
	}
	reports, _, err := checkPhaseDigestsCapture(t.Context(), mat, pred)
	if err != nil {
		t.Fatal(err)
	}
	checks := len(pred.Run.Phases) + 3

	complete := &endingContext{Context: t.Context(), live: checks, end: context.Canceled}
	if o, _, rerr := recount(complete, pred, true, nil, recipeYAML, reports); rerr != nil || o == nil || complete.calls != checks {
		t.Fatalf("recount = (%+v, %v) after %d context checks, want an outcome after %d", o, rerr, complete.calls, checks)
	}

	tests := []struct {
		name      string
		end       error
		wantCode  errors.ErrorCode
		wantClass string
	}{
		{"canceled", context.Canceled, errors.ErrCodeCanceled, CauseCanceled},
		{"deadline", context.DeadlineExceeded, errors.ErrCodeTimeout, CauseTransient},
	}
	for _, tt := range tests {
		for live := range checks {
			t.Run(tt.name+" after "+strconv.Itoa(live)+" checks", func(t *testing.T) {
				o, rows, err := recount(&endingContext{Context: t.Context(), live: live, end: tt.end},
					pred, true, nil, recipeYAML, reports)
				errorstest.WantReportedCode(t, err, tt.wantCode)
				if o != nil || rows != nil {
					t.Errorf("outcome = %+v, rows = %+v, want neither", o, rows)
				}

				r := &VerifyResult{}
				if stepRecountCheck(&endingContext{Context: t.Context(), live: live, end: tt.end},
					r, pred, true, nil, recipeYAML, reports) {

					t.Error("stepRecountCheck reported a completed recount")
				}
				if r.Exit != ExitIncomplete || r.FailureCause == nil || r.FailureCause.Class != tt.wantClass {
					t.Errorf("Exit = %d, FailureCause = %+v, want %d and class %s",
						r.Exit, r.FailureCause, ExitIncomplete, tt.wantClass)
				}
			})
		}
		t.Run(tt.name+" with an undecodable recipe", func(t *testing.T) {
			_, rows, err := recount(&endingContext{Context: t.Context(), live: 1, end: tt.end},
				pred, true, nil, []byte("{"), reports)
			errorstest.WantReportedCode(t, err, tt.wantCode)
			if rows != nil {
				t.Errorf("rows = %+v, want none", rows)
			}
		})
	}
}

// addBundleFile adds rel to the bundle and binds it the way rewriteBundleFile
// does.
func addBundleFile(t *testing.T, dir, rel string, body []byte) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, attestation.ManifestFilename))
	if err != nil {
		t.Fatal(err)
	}
	var manifest attestation.Manifest
	if err = json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	manifest.Files = append(manifest.Files, attestation.ManifestFile{Path: rel})
	if _, err = attestation.WriteManifest(dir, &manifest); err != nil {
		t.Fatal(err)
	}
	rewriteBundleFile(t, dir, rel, body)
}

func TestRecountStrayReport(t *testing.T) {
	deploymentOnly := func(t *testing.T) string { return emitPhases(t, "all-pass", validator.PhaseDeployment) }
	legacy := func(t *testing.T) string { return legacyBundle(t, "all-pass") }
	tests := []struct {
		name     string
		bundle   func(*testing.T) string
		stray    string
		wantStep StepStatus
		wantExit int
	}{
		{"1.2.0 unrequested phase", deploymentOnly, attestation.CTRFRelPath(attestation.PhasePerformance),
			StepFailed, ExitInvalid},
		{"1.2.0 unknown name", deploymentOnly, "ctrf/extra.json", StepFailed, ExitInvalid},
		{"1.1.0 unknown name", legacy, "ctrf/extra.json", StepInformational, ExitValidPassed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := tt.bundle(t)
			addBundleFile(t, dir, tt.stray, []byte("{}\n"))
			result := verifyBundle(t, dir)
			step := wantRecountStep(t, result, tt.wantStep)
			if len(step.SubRows) != 1 || step.SubRows[0].Key != tt.stray {
				t.Errorf("rows = %+v, want one keyed %q", step.SubRows, tt.stray)
			}
			if result.Exit != tt.wantExit {
				t.Errorf("Exit = %d, want %d", result.Exit, tt.wantExit)
			}
			if failed := tt.wantStep == StepFailed; failed != (result.FailureCause != nil) {
				t.Errorf("FailureCause = %+v, want present %v", result.FailureCause, failed)
			} else if failed && result.FailureCause.Class != CauseIntegrity {
				t.Errorf("FailureCause.Class = %s, want %s", result.FailureCause.Class, CauseIntegrity)
			}
		})
	}
}
