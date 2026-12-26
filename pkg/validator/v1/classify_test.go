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

package v1

import (
	"reflect"
	"testing"

	"aicr.run/pkg/validator/ctrf"
)

func classifyInput() *ValidationInput {
	input := NewValidationInput()
	input.Config.Deployment = &ValidationPhase{Checks: []string{"b", "a", "not-in-any-catalog"}}
	input.Config.Performance = &ValidationPhase{Checks: []string{"p"}}
	return input
}

func TestDeclaredChecks(t *testing.T) {
	tests := []struct {
		name  string
		phase Phase
		input *ValidationInput
		want  []string
	}{
		{"declared names verbatim and in order", PhaseDeployment, classifyInput(), []string{"b", "a", "not-in-any-catalog"}},
		{"unconfigured phase", PhaseConformance, classifyInput(), nil},
		{"unknown phase", Phase("bogus"), classifyInput(), nil},
		{"nil input", PhaseDeployment, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DeclaredChecks(tt.phase, tt.input); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("DeclaredChecks() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestClassifyRun(t *testing.T) {
	passed := &ctrf.Report{}
	passed.Results.Tests = []ctrf.TestResult{{Name: "p", Status: ctrf.StatusPassed}}

	tests := []struct {
		name    string
		phases  []Phase
		reports map[Phase]*ctrf.Report
		want    *ctrf.Outcome
	}{
		{
			name: "no phases",
			want: &ctrf.Outcome{ResultVocabulary: 1, Verdict: "skipped", Phases: []ctrf.PhaseOutcome{}},
		},
		{
			name:    "requested order, a missing report is never started",
			phases:  []Phase{PhasePerformance, PhaseDeployment},
			reports: map[Phase]*ctrf.Report{PhasePerformance: passed},
			want: &ctrf.Outcome{ResultVocabulary: 1, Verdict: "incomplete", Phases: []ctrf.PhaseOutcome{
				{Phase: "performance", State: "demonstrated", Checks: []ctrf.CheckOutcome{{Name: "p", Result: "demonstrated"}}},
				{Phase: "deployment", State: "incomplete", Checks: []ctrf.CheckOutcome{
					{Name: "b", Result: "not-run"},
					{Name: "a", Result: "not-run"},
					{Name: "not-in-any-catalog", Result: "not-run"},
				}},
			}},
		},
		{
			name:    "a declared check the report lacks is missing",
			phases:  []Phase{PhaseDeployment},
			reports: map[Phase]*ctrf.Report{PhaseDeployment: {}},
			want: &ctrf.Outcome{ResultVocabulary: 1, Verdict: "indeterminate", Phases: []ctrf.PhaseOutcome{
				{Phase: "deployment", State: "indeterminate", Checks: []ctrf.CheckOutcome{
					{Name: "b", Result: "missing"},
					{Name: "a", Result: "missing"},
					{Name: "not-in-any-catalog", Result: "missing"},
				}},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ClassifyRun(classifyInput(), tt.phases, tt.reports)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ClassifyRun() = %+v, want %+v", got, tt.want)
			}
		})
	}
}
