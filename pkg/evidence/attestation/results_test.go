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
	"reflect"
	"strconv"
	"testing"

	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/outcome"
)

func TestStatusCounts(t *testing.T) {
	mixed := &ctrf.Report{}
	// The summary block disagrees with the tests on purpose: only the tests count.
	mixed.Results.Summary = ctrf.Summary{Tests: 9, Passed: 7, Failed: 0, Skipped: 2, Pending: 5}
	for _, status := range []string{
		ctrf.StatusPassed, ctrf.StatusFailed, ctrf.StatusSkipped,
		ctrf.StatusOther, ctrf.StatusPending, "bogus",
	} {
		mixed.Results.Tests = append(mixed.Results.Tests, ctrf.TestResult{Name: status, Status: status})
	}

	tests := []struct {
		name   string
		report *ctrf.Report
		want   PhaseSummary
	}{
		{"every status", mixed, PhaseSummary{Passed: 1, Failed: 1, Skipped: 1, Other: 3}},
		{"no tests", &ctrf.Report{}, PhaseSummary{}},
		{"nil report", nil, PhaseSummary{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := StatusCounts(tt.report); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("StatusCounts = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestSummarizeOutcome(t *testing.T) {
	deployment := &ctrf.Report{}
	deployment.Results.Tests = []ctrf.TestResult{
		{Name: "a", Status: ctrf.StatusPassed},
		{Name: "b", Status: ctrf.StatusSkipped, Extra: map[string]string{ctrf.ExtraKeySkipReason: ctrf.SkipReasonWithheld}},
		{Name: "x", Status: ctrf.StatusPassed},
	}
	o := outcome.Classify([]outcome.PhaseInput{
		{Phase: string(PhaseDeployment), Declared: []string{"a", "b"}, Report: deployment},
		{Phase: string(PhaseConformance), Report: &ctrf.Report{}},
	})

	got := SummarizeOutcome(o)

	if got.ResultVocabulary != outcome.ResultVocabulary {
		t.Errorf("ResultVocabulary = %d, want %d", got.ResultVocabulary, outcome.ResultVocabulary)
	}
	if want := []Phase{PhaseDeployment, PhaseConformance}; !reflect.DeepEqual(got.Phases, want) {
		t.Errorf("Phases = %v, want %v", got.Phases, want)
	}
	if want := []string{"b"}; !reflect.DeepEqual(got.Withheld, want) {
		t.Errorf("Withheld = %v, want %v", got.Withheld, want)
	}
	if got.Verdict != o.Verdict {
		t.Errorf("Verdict = %q, want %q", got.Verdict, o.Verdict)
	}

	want := map[Phase]PhaseResultSummary{
		PhaseDeployment: {
			State:    o.Phases[0].State,
			Expected: []string{"a", "b"},
			Results: map[string]int{
				string(outcome.Demonstrated): 1,
				string(outcome.Withheld):     1,
				string(outcome.Unexpected):   1,
			},
		},
		PhaseConformance: {
			State:    o.Phases[1].State,
			Expected: []string{},
			Results:  map[string]int{},
		},
	}
	if !reflect.DeepEqual(got.PhaseResults, want) {
		t.Errorf("PhaseResults = %+v, want %+v", got.PhaseResults, want)
	}
	empty := got.PhaseResults[PhaseConformance]
	if empty.Expected == nil || empty.Results == nil {
		t.Errorf("a phase with no checks = %+v, want a non-nil Expected and Results", empty)
	}
}

func TestSummarizeOutcomeWithheldSortedAndUnique(t *testing.T) {
	withheld := func(names ...string) *ctrf.Report {
		r := &ctrf.Report{}
		for _, n := range names {
			r.Results.Tests = append(r.Results.Tests, ctrf.TestResult{
				Name: n, Status: ctrf.StatusSkipped,
				Extra: map[string]string{ctrf.ExtraKeySkipReason: ctrf.SkipReasonWithheld},
			})
		}
		return r
	}
	o := outcome.Classify([]outcome.PhaseInput{
		{Phase: string(PhaseDeployment), Declared: []string{"zeta", "alpha"}, Report: withheld("zeta", "alpha")},
		{Phase: string(PhaseConformance), Declared: []string{"alpha", "mid"}, Report: withheld("alpha", "mid")},
	})
	if got, want := SummarizeOutcome(o).Withheld, []string{"alpha", "mid", "zeta"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Withheld = %v, want %v", got, want)
	}
	none := outcome.Classify([]outcome.PhaseInput{{Phase: string(PhaseDeployment), Report: &ctrf.Report{}}})
	if got := SummarizeOutcome(none).Withheld; got != nil {
		t.Errorf("Withheld = %v, want nil when no check is withheld", got)
	}
}

func BenchmarkSummarizeOutcomeWithheld(b *testing.B) {
	for _, n := range []int{20_000, 40_000, 80_000} {
		checks := make([]ctrf.CheckOutcome, n)
		for i := range checks {
			checks[i] = ctrf.CheckOutcome{Name: "check-" + strconv.Itoa(i), Result: string(outcome.Withheld)}
		}
		o := &ctrf.Outcome{Phases: []ctrf.PhaseOutcome{{Phase: string(PhaseDeployment), Checks: checks}}}
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			for b.Loop() {
				SummarizeOutcome(o)
			}
		})
	}
}
