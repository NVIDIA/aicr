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

	"aicr.run/pkg/validator/ctrf"
)

// ResultVocabulary is the version of the classifier rules.
const ResultVocabulary = 1

// Result is the result word of one declared check.
type Result string

// The result words, as ADR-034's vocabulary defines them.
const (
	Demonstrated  Result = "demonstrated"
	Observed      Result = "observed"
	Failed        Result = "failed"
	Indeterminate Result = "indeterminate"
	Skipped       Result = "skipped"
	NotApplicable Result = "not-applicable"
	Unsupported   Result = "unsupported"
	Withheld      Result = "withheld"
	NotRun        Result = "not-run"
	Missing       Result = "missing"
	Unexpected    Result = "unexpected"
)

// State is the state of one requested phase, and the run's verdict.
type State string

// The phase states, in precedence order: a phase takes the first that applies,
// and the verdict is the first among the requested phases.
const (
	StateFailed        State = "failed"
	StateIndeterminate State = "indeterminate"
	StateIncomplete    State = "incomplete"
	StateDemonstrated  State = "demonstrated"
	StateObserved      State = "observed"
	StateSkipped       State = "skipped"
)

var statePrecedence = []State{StateFailed, StateIndeterminate, StateIncomplete, StateDemonstrated, StateObserved, StateSkipped}

// InterruptedTestName is the synthetic entry the orchestrator records in a
// phase the run was interrupted during. It marks the phase, and is never a
// check result.
const InterruptedTestName = "validation-interrupted"

// observationOnlyChecks are the checks whose every pass is an observation,
// never a demonstration, marker or not. The name matches
// v1.ClusterAutoscalingCheckName, which a test in pkg/validator/v1 asserts.
var observationOnlyChecks = []string{"cluster-autoscaling"}

// IsObservationOnly reports whether every pass of the named check is an
// observation.
func IsObservationOnly(name string) bool {
	return slices.Contains(observationOnlyChecks, name)
}

// ObservationOnlyChecks returns the observation-only check names.
func ObservationOnlyChecks() []string {
	return slices.Clone(observationOnlyChecks)
}

// notRunReasons are the orchestrator's codes for a check the run never started.
var notRunReasons = []string{
	ctrf.SkipReasonFailFast, ctrf.SkipReasonCanceled, ctrf.SkipReasonTimedOut, ctrf.SkipReasonNoCluster,
}

// ClassifyTest returns the result word of one CTRF test and the reason code
// that decided it, if any. An unknown status is indeterminate.
func ClassifyTest(t ctrf.TestResult) (Result, string) {
	switch t.Status {
	case ctrf.StatusPassed:
		if t.Extra[ctrf.ExtraKeyObservationOnly] == ctrf.ExtraValueTrue || IsObservationOnly(t.Name) {
			return Observed, ""
		}
		return Demonstrated, ""
	case ctrf.StatusFailed:
		if t.Extra[ctrf.ExtraKeyFailReason] == ctrf.FailReasonDeadlineExceeded {
			return Indeterminate, ctrf.FailReasonDeadlineExceeded
		}
		return Failed, ""
	case ctrf.StatusSkipped:
		return classifySkip(t.Extra[ctrf.ExtraKeySkipReason])
	default:
		return Indeterminate, ""
	}
}

func classifySkip(code string) (Result, string) {
	switch {
	case code == ctrf.SkipReasonCrashed:
		return Indeterminate, code
	case code == ctrf.SkipReasonWithheld:
		return Withheld, code
	case slices.Contains(notRunReasons, code):
		return NotRun, code
	case code == ctrf.SkipReasonNotApplicable:
		return NotApplicable, code
	case code == ctrf.SkipReasonUnsupported:
		return Unsupported, code
	default:
		return Skipped, code
	}
}

// rank orders result words from worst to best, so a check with more than one
// result keeps the worst. Observed ranks ahead of Demonstrated: one observation
// keeps a check from demonstrating.
func rank(r Result) int {
	switch r {
	case Failed:
		return 0
	case Indeterminate, Missing:
		return 1
	case Unsupported, Withheld, NotRun:
		return 2
	case Observed:
		return 3
	case Demonstrated:
		return 4
	case Skipped, NotApplicable, Unexpected:
		return 5
	default:
		return 5
	}
}

// PhaseInput is one requested phase: its declared checks and its CTRF report.
// A nil Report means the phase never started.
type PhaseInput struct {
	Phase    string
	Declared []string
	Report   *ctrf.Report
}

// Classify returns the outcome of a run whose requested phases are phases, in
// the order the run requested them.
func Classify(phases []PhaseInput) *ctrf.Outcome {
	out := &ctrf.Outcome{ResultVocabulary: ResultVocabulary, Verdict: string(StateSkipped), Phases: []ctrf.PhaseOutcome{}}
	verdict := len(statePrecedence) - 1
	for _, p := range phases {
		po := classifyPhase(p)
		out.Phases = append(out.Phases, po)
		if i := slices.Index(statePrecedence, State(po.State)); i < verdict {
			verdict = i
		}
	}
	out.Verdict = string(statePrecedence[verdict])
	return out
}

type classified struct {
	result Result
	reason string
}

// classifyPhase must stay linear in the declared checks and the report's tests:
// the evidence verifier classifies reports from bundles it does not trust.
func classifyPhase(p PhaseInput) ctrf.PhaseOutcome {
	po := ctrf.PhaseOutcome{Phase: p.Phase, Checks: []ctrf.CheckOutcome{}}
	declared := make(map[string]struct{}, len(p.Declared))
	for _, name := range p.Declared {
		declared[name] = struct{}{}
	}
	results := map[string]classified{}
	var unexpected []string
	seenUnexpected := map[string]struct{}{}
	if p.Report != nil {
		for _, t := range p.Report.Results.Tests {
			if t.Name == InterruptedTestName {
				po.Interrupted = true
				continue
			}
			r, reason := ClassifyTest(t)
			if _, ok := declared[t.Name]; !ok {
				if _, seen := seenUnexpected[t.Name]; !seen {
					seenUnexpected[t.Name] = struct{}{}
					unexpected = append(unexpected, t.Name)
				}
				continue
			}
			if prev, seen := results[t.Name]; !seen || rank(r) < rank(prev.result) {
				results[t.Name] = classified{r, reason}
			}
		}
	}
	for _, name := range p.Declared {
		c, ok := results[name]
		switch {
		case ok:
		case p.Report == nil:
			c = classified{result: NotRun}
		default:
			c = classified{result: Missing}
		}
		po.Checks = append(po.Checks, ctrf.CheckOutcome{Name: name, Result: string(c.result), Reason: c.reason})
	}
	for _, name := range unexpected {
		po.Checks = append(po.Checks, ctrf.CheckOutcome{Name: name, Result: string(Unexpected)})
	}
	po.State = string(stateOf(po))
	return po
}

func stateOf(po ctrf.PhaseOutcome) State {
	has := func(rs ...Result) bool {
		return slices.ContainsFunc(po.Checks, func(c ctrf.CheckOutcome) bool { return slices.Contains(rs, Result(c.Result)) })
	}
	switch {
	case has(Failed):
		return StateFailed
	case po.Interrupted || has(Indeterminate, Missing):
		return StateIndeterminate
	case has(Unsupported, Withheld, NotRun):
		return StateIncomplete
	case has(Demonstrated):
		return StateDemonstrated
	case has(Observed):
		return StateObserved
	default:
		return StateSkipped
	}
}
