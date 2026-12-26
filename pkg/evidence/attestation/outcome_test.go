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

package attestation

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"aicr.run/pkg/recipe"
	"aicr.run/pkg/validator"
	"aicr.run/pkg/validator/ctrf"
	validatorv1 "aicr.run/pkg/validator/v1"
)

func outcomeRecipe() *recipe.RecipeResult {
	rec := emitRecipe()
	rec.Validation = &recipe.ValidationConfig{
		Deployment:  &recipe.ValidationPhase{Checks: []string{"dep-check"}},
		Conformance: &recipe.ValidationPhase{Checks: []string{"conf-check"}},
		Performance: &recipe.ValidationPhase{Checks: []string{"perf-check"}},
	}
	return rec
}

func outcomeResult(phase validator.Phase, check, status string) *validator.PhaseResult {
	report := &ctrf.Report{}
	report.Results.Environment = &ctrf.Environment{
		AppName: "kept",
		Extra:   &ctrf.EnvironmentExtra{},
	}
	report.Results.Tests = []ctrf.TestResult{{Name: check, Status: status}}
	return &validator.PhaseResult{Phase: phase, Status: status, Report: report}
}

func outcomePhaseNames(o *ctrf.Outcome) []string {
	names := make([]string, 0, len(o.Phases))
	for _, p := range o.Phases {
		names = append(names, p.Phase)
	}
	return names
}

// assertUnstamped fails when any caller-owned report carries an outcome.
func assertUnstamped(t *testing.T, results []*validator.PhaseResult) {
	t.Helper()
	for _, pr := range results {
		if pr == nil || pr.Report == nil || pr.Report.Results.Environment == nil {
			continue
		}
		if extra := pr.Report.Results.Environment.Extra; extra != nil && extra.Outcome != nil {
			t.Errorf("caller's %s report was mutated", pr.Phase)
		}
	}
}

func TestStampOutcome(t *testing.T) {
	bare := &validator.PhaseResult{Phase: validator.PhaseDeployment, Report: &ctrf.Report{}}
	reportless := &validator.PhaseResult{Phase: validator.PhasePerformance}

	tests := []struct {
		name        string
		phases      []validator.Phase
		results     []*validator.PhaseResult
		wantPhases  []string
		wantResults []string
	}{
		{
			name: "empty phases are those with reports in PhaseOrder",
			results: []*validator.PhaseResult{
				outcomeResult(validator.PhaseConformance, "conf-check", ctrf.StatusPassed),
				nil,
				reportless,
				outcomeResult(validator.PhaseDeployment, "dep-check", ctrf.StatusPassed),
			},
			wantPhases:  []string{"deployment", "conformance"},
			wantResults: []string{"demonstrated", "demonstrated"},
		},
		{
			name:        "requested phase without a report is not run",
			phases:      []validator.Phase{validator.PhaseDeployment, validator.PhasePerformance},
			results:     []*validator.PhaseResult{outcomeResult(validator.PhaseDeployment, "dep-check", ctrf.StatusPassed)},
			wantPhases:  []string{"deployment", "performance"},
			wantResults: []string{"demonstrated", "not-run"},
		},
		{
			name: "last result per phase wins",
			results: []*validator.PhaseResult{
				outcomeResult(validator.PhaseDeployment, "dep-check", ctrf.StatusPassed),
				outcomeResult(validator.PhaseDeployment, "dep-check", ctrf.StatusFailed),
			},
			wantPhases:  []string{"deployment"},
			wantResults: []string{"failed"},
		},
		{
			name:        "report without an environment",
			results:     []*validator.PhaseResult{bare},
			wantPhases:  []string{"deployment"},
			wantResults: []string{"missing"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, first := stampOutcome(outcomeRecipe(), tt.phases, tt.results)
			if len(got) != len(tt.results) {
				t.Fatalf("len = %d, want %d", len(got), len(tt.results))
			}
			for i, pr := range got {
				in := tt.results[i]
				if in == nil || in.Report == nil {
					if pr != in {
						t.Errorf("slot %d = %v, want it unchanged", i, pr)
					}
					continue
				}
				env := pr.Report.Results.Environment
				if env == nil || env.Extra == nil || env.Extra.Outcome == nil {
					t.Fatalf("slot %d environment = %+v, want an outcome", i, env)
				}
				if !reflect.DeepEqual(env.Extra.Outcome, first) {
					t.Errorf("slot %d carries an outcome other than the one returned", i)
				}
				if in.Report.Results.Environment != nil && env.AppName != "kept" {
					t.Errorf("slot %d appName = %q, want the environment kept", i, env.AppName)
				}
			}
			var results []string
			for _, p := range first.Phases {
				for _, c := range p.Checks {
					results = append(results, c.Result)
				}
			}
			if phases := outcomePhaseNames(first); !slices.Equal(phases, tt.wantPhases) || !slices.Equal(results, tt.wantResults) {
				t.Errorf("outcome = %v %v, want %v %v", phases, results, tt.wantPhases, tt.wantResults)
			}
			assertUnstamped(t, tt.results)
		})
	}
}

func TestStampOutcomeKeepsCallerPhases(t *testing.T) {
	backing := make([]validator.Phase, 0, len(validator.PhaseOrder))
	results := []*validator.PhaseResult{outcomeResult(validator.PhaseDeployment, "dep-check", ctrf.StatusPassed)}
	_, _ = stampOutcome(outcomeRecipe(), backing, results)
	if full := backing[:cap(backing)]; slices.ContainsFunc(full, func(p validator.Phase) bool { return p != "" }) {
		t.Errorf("caller's backing array = %v, want it untouched", full)
	}
}

func TestEmitStampsOutcomeBeforeDigest(t *testing.T) {
	tests := []struct {
		name       string
		full       bool
		phases     []validator.Phase
		wantPhases []string
	}{
		{name: "minimal, empty phases", wantPhases: []string{"deployment", "conformance"}},
		{name: "full, empty phases", full: true, wantPhases: []string{"deployment", "conformance"}},
		{
			name:       "requested phases",
			phases:     []validator.Phase{validator.PhaseDeployment, validator.PhaseConformance},
			wantPhases: []string{"deployment", "conformance"},
		},
		{
			name: "repeated phases are stamped once",
			phases: []validator.Phase{
				validator.PhaseConformance, validator.PhaseConformance,
				validator.PhaseDeployment, validator.PhaseConformance,
			},
			wantPhases: []string{"conformance", "deployment"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			results := []*validator.PhaseResult{
				outcomeResult(validator.PhaseDeployment, "dep-check", ctrf.StatusPassed),
				outcomeResult(validator.PhaseConformance, "conf-check", ctrf.StatusPassed),
			}
			res, err := Emit(context.Background(), EmitOptions{
				OutDir:       t.TempDir(),
				Full:         tt.full,
				Recipe:       outcomeRecipe(),
				Snapshot:     snapshotWithSensitiveData(),
				Phases:       tt.phases,
				PhaseResults: results,
				AICRVersion:  "v0.0.0-test",
			})
			if err != nil {
				t.Fatalf("Emit: %v", err)
			}
			entries, err := os.ReadDir(filepath.Join(res.Bundle.SummaryDir, "ctrf"))
			if err != nil {
				t.Fatalf("read ctrf dir: %v", err)
			}
			if len(entries) != len(results) {
				t.Fatalf("bundled %d reports, want %d", len(entries), len(results))
			}
			for _, e := range entries {
				body, err := os.ReadFile(filepath.Join(res.Bundle.SummaryDir, "ctrf", e.Name()))
				if err != nil {
					t.Fatal(err)
				}
				phase := Phase(e.Name()[:len(e.Name())-len(".json")])
				if got, want := res.Bundle.Predicate.Phases[phase].CTRFDigest, HashBytesSHA256(body); got != want {
					t.Errorf("%s ctrfDigest = %s, want %s", phase, got, want)
				}
				var report ctrf.Report
				if err := json.Unmarshal(body, &report); err != nil {
					t.Fatalf("parse %s: %v", e.Name(), err)
				}
				env := report.Results.Environment
				if env == nil || env.Extra == nil || env.Extra.Outcome == nil {
					t.Fatalf("%s environment = %+v, want an outcome", e.Name(), env)
				}
				if got := outcomePhaseNames(env.Extra.Outcome); !slices.Equal(got, tt.wantPhases) {
					t.Errorf("%s outcome phases = %v, want %v", e.Name(), got, tt.wantPhases)
				}
			}
			assertUnstamped(t, results)
		})
	}
}

func TestBuildStampsAndRecordsOutcome(t *testing.T) {
	rec := outcomeRecipe()
	deployment := outcomeResult(validator.PhaseDeployment, "dep-check", ctrf.StatusSkipped)
	deployment.Report.Results.Tests[0].Extra = map[string]string{ctrf.ExtraKeySkipReason: ctrf.SkipReasonWithheld}
	deployment.Report.Results.Tests = append(deployment.Report.Results.Tests,
		ctrf.TestResult{Name: "undeclared", Status: ctrf.StatusPassed})
	// The summary blocks stay zero and the results are out of PhaseOrder: the
	// counts must come from the tests, and run.phases from PhaseOrder.
	results := []*validator.PhaseResult{
		outcomeResult(validator.PhasePerformance, "perf-check", ctrf.StatusFailed),
		outcomeResult(validator.PhaseConformance, "conf-check", ctrf.StatusPassed),
		deployment,
	}
	reports := map[validator.Phase]*ctrf.Report{}
	for _, pr := range results {
		reports[pr.Phase] = pr.Report
	}
	want := validatorv1.ClassifyRun(validatorv1.ToValidationInput(rec), validator.PhaseOrder, reports)
	wantOutcome, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}

	bundle, err := Build(context.Background(), BuildOptions{
		OutputDir:    t.TempDir(),
		Recipe:       rec,
		RecipeYAML:   buildTestRecipeYAML,
		SnapshotYAML: []byte("measurements: []\n"),
		BOM:          BOMInputs{Body: []byte("{}"), CycloneDXVersion: DefaultCycloneDXVersion},
		PhaseResults: results,
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	pred := bundle.Predicate
	if pred.Run == nil {
		t.Fatal("predicate carries no run")
	}
	if wantPhases := []Phase{PhaseDeployment, PhaseConformance, PhasePerformance}; !slices.Equal(pred.Run.Phases, wantPhases) {
		t.Errorf("run.phases = %v, want the reported phases in PhaseOrder %v", pred.Run.Phases, wantPhases)
	}
	summary := SummarizeOutcome(want)
	if pred.ResultVocabulary == nil || *pred.ResultVocabulary != summary.ResultVocabulary {
		t.Errorf("resultVocabulary = %v, want %d", pred.ResultVocabulary, summary.ResultVocabulary)
	}
	wantRun := &PredicateRun{Phases: summary.Phases, Withheld: summary.Withheld, Verdict: summary.Verdict}
	if !reflect.DeepEqual(pred.Run, wantRun) {
		t.Errorf("run = %+v, want %+v", pred.Run, wantRun)
	}
	for _, p := range summary.Phases {
		body, err := os.ReadFile(filepath.Join(bundle.SummaryDir, CTRFRelPath(p)))
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		var report ctrf.Report
		if err = json.Unmarshal(body, &report); err != nil {
			t.Fatalf("parse %s: %v", p, err)
		}
		if report.Results.Environment == nil || report.Results.Environment.Extra == nil {
			t.Fatalf("%s carries no outcome", p)
		}
		gotOutcome, err := json.Marshal(report.Results.Environment.Extra.Outcome)
		if err != nil {
			t.Fatal(err)
		}
		if string(gotOutcome) != string(wantOutcome) {
			t.Errorf("%s outcome = %s, want %s", p, gotOutcome, wantOutcome)
		}

		wantPhase := StatusCounts(&report)
		wantPhase.CTRFDigest = HashBytesSHA256(body)
		r := summary.PhaseResults[p]
		wantPhase.State, wantPhase.Expected, wantPhase.Results = r.State, &r.Expected, &r.Results
		if got := pred.Phases[p]; !reflect.DeepEqual(got, wantPhase) {
			t.Errorf("%s entry = %+v, want %+v", p, got, wantPhase)
		}
	}
	assertUnstamped(t, results)
}
