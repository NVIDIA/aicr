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

package outcome

import (
	"slices"
	"testing"

	"aicr.run/pkg/validator/ctrf"
)

func phaseOutcome(phase string, state State, checks ...ctrf.CheckOutcome) ctrf.PhaseOutcome {
	return ctrf.PhaseOutcome{Phase: phase, State: string(state), Checks: checks}
}

func checkOutcome(name string, result Result) ctrf.CheckOutcome {
	return ctrf.CheckOutcome{Name: name, Result: string(result)}
}

func outcomeOf(phases ...ctrf.PhaseOutcome) *ctrf.Outcome {
	return &ctrf.Outcome{ResultVocabulary: ResultVocabulary, Phases: phases}
}

func TestStrictFindings(t *testing.T) {
	tests := []struct {
		name   string
		in     *ctrf.Outcome
		want   []string
		wantOK bool
	}{
		{"demonstrated", outcomeOf(
			phaseOutcome("deployment", StateDemonstrated, checkOutcome("a", Demonstrated))), nil, true},
		{"observed", outcomeOf(
			phaseOutcome("deployment", StateObserved, checkOutcome("a", Observed))), nil, true},
		{"failed", outcomeOf(
			phaseOutcome("deployment", StateFailed, checkOutcome("a", Failed))),
			[]string{"deployment: failed"}, true},
		{"indeterminate", outcomeOf(
			phaseOutcome("deployment", StateIndeterminate, checkOutcome("a", Missing))),
			[]string{"deployment: indeterminate"}, true},
		{"incomplete", outcomeOf(
			phaseOutcome("conformance", StateIncomplete, checkOutcome("a", Withheld))),
			[]string{"conformance: incomplete"}, true},
		{"skipped with an applicable check", outcomeOf(
			phaseOutcome("conformance", StateSkipped, checkOutcome("a", Skipped))),
			[]string{"conformance: skipped"}, true},
		{"skipped with one applicable check among not-applicable", outcomeOf(
			phaseOutcome("conformance", StateSkipped, checkOutcome("a", NotApplicable), checkOutcome("b", Skipped))),
			[]string{"conformance: skipped"}, true},
		{"skipped with no checks", outcomeOf(
			phaseOutcome("performance", StateSkipped)), nil, true},
		{"skipped, all not-applicable", outcomeOf(
			phaseOutcome("conformance", StateSkipped, checkOutcome("a", NotApplicable), checkOutcome("b", NotApplicable))),
			nil, true},
		{"unexpected only", outcomeOf(
			phaseOutcome("deployment", StateDemonstrated, checkOutcome("a", Demonstrated), checkOutcome("foo", Unexpected))),
			[]string{"deployment: demonstrated (unexpected: foo)"}, true},
		{"unexpected in a phase declaring no checks", outcomeOf(
			phaseOutcome("deployment", StateSkipped, checkOutcome("foo", Unexpected))),
			[]string{"deployment: skipped (unexpected: foo)"}, true},
		{"two phases failing, in phase order", outcomeOf(
			phaseOutcome("deployment", StateFailed, checkOutcome("a", Failed)),
			phaseOutcome("performance", StateDemonstrated, checkOutcome("b", Demonstrated)),
			phaseOutcome("conformance", StateIncomplete, checkOutcome("c", NotRun))),
			[]string{"deployment: failed", "conformance: incomplete"}, true},
		{"unknown state", outcomeOf(
			phaseOutcome("deployment", State("bogus"), checkOutcome("a", Demonstrated))),
			[]string{"deployment: bogus"}, true},
		{"empty state", outcomeOf(
			phaseOutcome("deployment", State(""))),
			[]string{"deployment: "}, true},
		{"two unexpected checks in one phase, in report order", outcomeOf(
			phaseOutcome("deployment", StateDemonstrated,
				checkOutcome("zeta", Unexpected), checkOutcome("a", Demonstrated), checkOutcome("alpha", Unexpected))),
			[]string{"deployment: demonstrated (unexpected: zeta, alpha)"}, true},
		{"nil outcome", nil, nil, false},
		{"empty phases", outcomeOf(), []string{"run: skipped (no phases requested)"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			findings, ok := StrictFindings(tt.in)
			if ok != tt.wantOK {
				t.Errorf("ok = %v, want %v", ok, tt.wantOK)
			}
			if tt.in == nil && findings != nil {
				t.Errorf("findings = %+v, want nil", findings)
			}
			var got []string
			for _, f := range findings {
				got = append(got, f.String())
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("findings = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestStrictFindingsNoPhases(t *testing.T) {
	tests := []struct {
		name string
		in   *ctrf.Outcome
	}{
		{"nil phases", &ctrf.Outcome{ResultVocabulary: ResultVocabulary, Phases: nil}},
		{"empty phases", &ctrf.Outcome{ResultVocabulary: ResultVocabulary, Phases: []ctrf.PhaseOutcome{}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			findings, ok := StrictFindings(tt.in)
			if !ok {
				t.Fatal("ok = false, want true")
			}
			if len(findings) != 1 {
				t.Fatalf("findings = %+v, want exactly one", findings)
			}
			if findings[0].Phase != RunFindingPhase || findings[0].State != StateSkipped || len(findings[0].Unexpected) != 0 {
				t.Errorf("findings[0] = %+v, want run/skipped with no unexpected", findings[0])
			}
			if got := findings[0].String(); got != "run: skipped (no phases requested)" {
				t.Errorf("String() = %q, want %q", got, "run: skipped (no phases requested)")
			}
		})
	}
}

func TestStrictFindingString(t *testing.T) {
	tests := []struct {
		name string
		in   StrictFinding
		want string
	}{
		{"state only", StrictFinding{Phase: "conformance", State: StateIncomplete}, "conformance: incomplete"},
		{"with unexpected", StrictFinding{Phase: "deployment", State: StateDemonstrated, Unexpected: []string{"a", "b"}},
			"deployment: demonstrated (unexpected: a, b)"},
		{"run phase not skipped", StrictFinding{Phase: RunFindingPhase, State: StateIncomplete}, "run: incomplete"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.in.String(); got != tt.want {
				t.Errorf("String() = %q, want %q", got, tt.want)
			}
		})
	}
}
