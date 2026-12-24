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

package aicr_test

import (
	stderrors "errors"
	"testing"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/outcome"
)

func strictReport(phases ...ctrf.PhaseOutcome) *ctrf.Report {
	r := &ctrf.Report{}
	r.Results.Environment = &ctrf.Environment{Extra: &ctrf.EnvironmentExtra{
		Outcome: &ctrf.Outcome{ResultVocabulary: outcome.ResultVocabulary, Phases: phases},
	}}
	return r
}

func strictPhase(phase string, state outcome.State, result outcome.Result) ctrf.PhaseOutcome {
	return ctrf.PhaseOutcome{Phase: phase, State: string(state),
		Checks: []ctrf.CheckOutcome{{Name: "check", Result: string(result)}}}
}

func TestStrictResultsError(t *testing.T) {
	t.Parallel()

	noExtra := &ctrf.Report{}
	noExtra.Results.Environment = &ctrf.Environment{}
	noOutcome := &ctrf.Report{}
	noOutcome.Results.Environment = &ctrf.Environment{Extra: &ctrf.EnvironmentExtra{}}

	tests := []struct {
		name     string
		report   *ctrf.Report
		wantCode errors.ErrorCode // empty means no error
		wantMsg  string
	}{
		{"nil report", nil, errors.ErrCodeInvalidRequest, ""},
		{"nil environment", &ctrf.Report{}, errors.ErrCodeInvalidRequest, ""},
		{"nil extra", noExtra, errors.ErrCodeInvalidRequest, ""},
		{"nil outcome", noOutcome, errors.ErrCodeInvalidRequest, ""},
		{"passing", strictReport(
			strictPhase("deployment", outcome.StateDemonstrated, outcome.Demonstrated)), "", ""},
		{"two phases failing", strictReport(
			strictPhase("deployment", outcome.StateSkipped, outcome.Skipped),
			strictPhase("performance", outcome.StateObserved, outcome.Observed),
			strictPhase("conformance", outcome.StateIncomplete, outcome.Withheld)),
			errors.ErrCodeInternal,
			"validation failed under strict results: deployment: skipped; conformance: incomplete"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := aicr.StrictResultsError(tt.report)
			switch {
			case tt.wantCode == "":
				if err != nil {
					t.Errorf("error = %v, want nil", err)
				}
			case tt.wantMsg == "":
				errorstest.WantReportedCode(t, err, tt.wantCode)
			default:
				errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
			}
		})
	}
}

func TestStrictResultsErrorContext(t *testing.T) {
	t.Parallel()
	err := aicr.StrictResultsError(strictReport(
		strictPhase("deployment", outcome.StateSkipped, outcome.Skipped),
		strictPhase("conformance", outcome.StateIncomplete, outcome.Withheld)))

	var se *errors.StructuredError
	if !stderrors.As(err, &se) {
		t.Fatalf("error = %v, want a *errors.StructuredError", err)
	}
	want := "deployment: skipped; conformance: incomplete"
	if got := se.Context["findings"]; got != want {
		t.Errorf("Context[findings] = %v, want %q", got, want)
	}
}

func TestStrictResultsErrorOnMergeReports(t *testing.T) {
	t.Parallel()
	merged := (&aicr.Client{}).MergeReports([]*aicr.PhaseResult{{Phase: "deployment", Report: &ctrf.Report{}}})
	errorstest.WantReportedCode(t, aicr.StrictResultsError(merged), errors.ErrCodeInvalidRequest)
}
