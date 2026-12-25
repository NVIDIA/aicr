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
	"slices"

	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/outcome"
)

// RunSettings are the validate settings of the run the evidence records. A nil
// setting, or an empty ChecklistVersion, is omitted from the predicate.
type RunSettings struct {
	FailFast, FailOnError, StrictResults *bool

	// ChecklistVersion is the CNCF AI Conformance checklist version the run
	// rendered a submission for.
	ChecklistVersion string
}

// PhaseResultSummary is one phase's part of an OutcomeSummary.
type PhaseResultSummary struct {
	State string

	// Expected names the phase's declared checks in recipe order; never nil.
	Expected []string

	// Results counts the phase's checks by result word, unexpected results
	// included, listing only words with a nonzero count; never nil.
	Results map[string]int
}

// OutcomeSummary is the projection of a classified outcome that predicate
// schema 1.2.0 records. The emitter and the verifier both derive it with
// SummarizeOutcome, so a recount compares like with like.
type OutcomeSummary struct {
	ResultVocabulary int

	// Phases are the requested phases, in the outcome's order.
	Phases []Phase

	Verdict string

	// Withheld names the checks classified withheld in any phase, sorted and
	// unique; nil when there are none.
	Withheld []string

	PhaseResults map[Phase]PhaseResultSummary
}

// StatusCounts counts report's tests by CTRF status: passed, failed and
// skipped by name, and every other status, unknown ones included, as other.
// The report's summary block is not read. Only the counts are set, and a nil
// report counts nothing.
func StatusCounts(report *ctrf.Report) PhaseSummary {
	var s PhaseSummary
	if report == nil {
		return s
	}
	for _, t := range report.Results.Tests {
		switch t.Status {
		case ctrf.StatusPassed:
			s.Passed++
		case ctrf.StatusFailed:
			s.Failed++
		case ctrf.StatusSkipped:
			s.Skipped++
		default:
			s.Other++
		}
	}
	return s
}

// SummarizeOutcome projects o onto the fields predicate schema 1.2.0 records.
// A nil o returns the zero OutcomeSummary.
func SummarizeOutcome(o *ctrf.Outcome) OutcomeSummary {
	if o == nil {
		return OutcomeSummary{}
	}
	s := OutcomeSummary{
		ResultVocabulary: o.ResultVocabulary,
		Phases:           make([]Phase, 0, len(o.Phases)),
		Verdict:          o.Verdict,
		PhaseResults:     make(map[Phase]PhaseResultSummary, len(o.Phases)),
	}
	withheld := map[string]struct{}{}
	for _, po := range o.Phases {
		pr := PhaseResultSummary{State: po.State, Expected: []string{}, Results: map[string]int{}}
		for _, c := range po.Checks {
			pr.Results[c.Result]++
			if c.Result != string(outcome.Unexpected) {
				pr.Expected = append(pr.Expected, c.Name)
			}
			if c.Result != string(outcome.Withheld) {
				continue
			}
			if _, seen := withheld[c.Name]; !seen {
				withheld[c.Name] = struct{}{}
				s.Withheld = append(s.Withheld, c.Name)
			}
		}
		s.Phases = append(s.Phases, Phase(po.Phase))
		s.PhaseResults[Phase(po.Phase)] = pr
	}
	slices.Sort(s.Withheld)
	return s
}
