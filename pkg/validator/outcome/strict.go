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
	"strings"

	"aicr.run/pkg/validator/ctrf"
)

// RunFindingPhase names the finding for a run that requested no phases.
const RunFindingPhase = "run"

// StrictFinding is one reason a run fails strict results (ADR-034): a requested
// phase, or, under RunFindingPhase, a run that requested none.
type StrictFinding struct {
	Phase      string
	State      State
	Unexpected []string // names of the phase's unexpected checks, report order
}

// String returns "<phase>: <state>", followed by the unexpected check names
// when there are any.
func (f StrictFinding) String() string {
	if f.Phase == RunFindingPhase && f.State == StateSkipped && len(f.Unexpected) == 0 {
		return RunFindingPhase + ": " + string(StateSkipped) + " (no phases requested)"
	}
	s := f.Phase + ": " + string(f.State)
	if len(f.Unexpected) > 0 {
		s += " (unexpected: " + strings.Join(f.Unexpected, ", ") + ")"
	}
	return s
}

// StrictFindings returns the requested phases of o that fail strict results,
// in o's phase order. ok is false when o is nil: there is nothing to judge.
//
// A phase passes when it is demonstrated, observed, or skipped with no
// declared check that applies. Any other state fails, including an empty or
// unknown one, and so does a phase with an unexpected check. A run with no
// phases fails with a single RunFindingPhase finding, since it demonstrated
// nothing.
func StrictFindings(o *ctrf.Outcome) (findings []StrictFinding, ok bool) {
	if o == nil {
		return nil, false
	}
	if len(o.Phases) == 0 {
		return []StrictFinding{{Phase: RunFindingPhase, State: StateSkipped}}, true
	}
	for _, p := range o.Phases {
		f := StrictFinding{Phase: p.Phase, State: State(p.State)}
		applicable := false
		for _, c := range p.Checks {
			switch r := Result(c.Result); {
			case r == Unexpected:
				f.Unexpected = append(f.Unexpected, c.Name)
			case r != NotApplicable:
				applicable = true
			}
		}
		passing := f.State == StateDemonstrated || f.State == StateObserved ||
			(f.State == StateSkipped && !applicable)
		if !passing || len(f.Unexpected) > 0 {
			findings = append(findings, f)
		}
	}
	return findings, true
}
