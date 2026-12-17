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

package corroborate

import (
	"aicr.run/pkg/validator/ctrf"
	v1 "aicr.run/pkg/validator/v1"
)

// State is a corroboration cell state. Its ordering under PhaseRollup is given
// by phasePriority (worst-first), not the declaration order here.
type State string

const (
	// StateConfirmed means >= 2 distinct allowlisted signers passed the row
	// and none failed it — the strongest positive signal.
	StateConfirmed State = "CONFIRMED"

	// StateSingle means one allowlisted signer demonstrated a pass and none failed.
	StateSingle State = "SINGLE"

	// StateContested means allowlisted signers disagree (>= 1 pass and
	// >= 1 fail). First-class and surfaced, never averaged away.
	StateContested State = "CONTESTED"

	// StateFailing means at least one allowlisted signer failed and none passed.
	StateFailing State = "FAILING"

	// StateUntested means no allowlisted signer demonstrated a pass or failed.
	StateUntested State = "UNTESTED"

	// StatePartial is a phase- and recipe-level rollup only, never a per-row
	// state: some rows are corroborated as passing but others are UNTESTED,
	// so the category has real coverage that a plain UNTESTED rollup would hide.
	// See RollupPhase.
	StatePartial State = "PARTIAL"
)

// Result is a single signer's outcome for one row.
type Result string

const (
	// ResultPass is a demonstrated pass.
	ResultPass Result = "pass"

	// ResultObserved records a passing observation without a demonstration.
	ResultObserved Result = "observed"

	// ResultFail is a failing run (CTRF "failed" or "other").
	ResultFail Result = "fail"

	// ResultNotRun is a coverage gap for this signer+row (CTRF "skipped"/
	// "pending", or the CTRF Name absent from the signer's report). It is
	// never counted as a pass or a fail, so it can neither promote a row to
	// CONFIRMED nor suppress a CONTESTED. Its wire value ("not-run") is the one
	// the renderer's series cells use; the index.json grid omits not-run signers
	// entirely, so it only appears in series/<recipe>.json.
	ResultNotRun Result = "not-run"
)

// bucketTest distinguishes observations only for successful checks. Older
// reports can lack the marker even for checks that never demonstrate a pass.
func bucketTest(t ctrf.TestResult) Result {
	result := BucketStatus(t.Status)
	if result == ResultPass && (t.Extra[ctrf.ExtraKeyObservationOnly] == ctrf.ExtraValueTrue || v1.IsObservationOnlyCheck(t.Name)) {
		return ResultObserved
	}
	return result
}

// BucketStatus maps a raw CTRF status without considering observation metadata.
// The mapping is total: the five CTRF statuses are covered explicitly, and any
// unrecognized (malformed) status fails closed to ResultFail so a garbled
// report can never masquerade as a passing corroboration.
func BucketStatus(status string) Result {
	switch status {
	case ctrf.StatusPassed:
		return ResultPass
	case ctrf.StatusFailed, ctrf.StatusOther:
		return ResultFail
	case ctrf.StatusSkipped, ctrf.StatusPending:
		return ResultNotRun
	default:
		return ResultFail
	}
}

// SignerResult is one distinct signer's latest in-scope result for a single
// row. Callers must pre-reduce to latest-per-signer (one entry per distinct
// SignerID) before calling ComputeConsensus; the consensus is computed over the
// set's cardinality, never the raw run count.
type SignerResult struct {
	// SignerID is the distinct-signer counting key: the verified (issuer,
	// identity) pair (see signerIdentityKey), never a contributor-controlled
	// IDHash. Duplicate SignerIDs are collapsed by the defensive de-dup below
	// (the anti-sybil guarantee that one identity is one signer); callers should
	// still pre-reduce to latest-per-signer.
	SignerID string

	// Allowlisted reports whether this signer's verified identity is on the
	// in-tree allowlist. Only allowlisted signers carry corroboration weight;
	// an unallowlisted signer is a zero-weight "reported" dot.
	Allowlisted bool

	// Result is the bucketed outcome, including observations.
	Result Result
}

// Consensus is the computed verdict for a single row.
type Consensus struct {
	// State is the cell state.
	State State

	// PassAllow is the count of allowlisted signers in S_pass.
	PassAllow int

	// FailAllow is the count of allowlisted signers in S_fail.
	FailAllow int

	// Reported is the count of non-allowlisted signers that actually ran the
	// row (passed, observed or failed). Shown on the board, never counted toward state.
	Reported int
}

// ComputeConsensus derives the cell state for one row from its distinct-signer
// results. The decision is driven entirely by the allowlisted (S_pass, S_fail)
// cardinalities; unallowlisted signers only increment Reported.
//
//	UNTESTED  no allowlisted signer demonstrated a pass or failed
//	CONTESTED allowlisted S_pass and S_fail both non-empty
//	FAILING   allowlisted S_fail non-empty, S_pass empty
//	CONFIRMED allowlisted S_pass >= 2, S_fail empty
//	SINGLE    allowlisted S_pass == 1, S_fail empty
//
// Observations and not-run results are excluded from both buckets.
func ComputeConsensus(signers []SignerResult) Consensus {
	var passAllow, failAllow, reported int
	seen := make(map[string]struct{}, len(signers))
	for _, s := range signers {
		// Defensive de-dup: a duplicated SignerID would double-count a single
		// source. Keep the first occurrence; callers should pre-reduce.
		if _, dup := seen[s.SignerID]; dup {
			continue
		}
		seen[s.SignerID] = struct{}{}

		if !s.Allowlisted {
			if s.Result == ResultPass || s.Result == ResultFail || s.Result == ResultObserved {
				reported++
			}
			continue
		}
		switch s.Result {
		case ResultPass:
			passAllow++
		case ResultFail:
			failAllow++
		case ResultObserved, ResultNotRun:
			// Neither contributes a vote.
		}
	}

	var state State
	switch {
	case passAllow == 0 && failAllow == 0:
		state = StateUntested
	case passAllow >= 1 && failAllow >= 1:
		state = StateContested
	case failAllow >= 1: // passAllow == 0
		state = StateFailing
	case passAllow >= 2: // failAllow == 0
		state = StateConfirmed
	default: // passAllow == 1, failAllow == 0
		state = StateSingle
	}
	return Consensus{State: state, PassAllow: passAllow, FailAllow: failAllow, Reported: reported}
}

// phasePriority is the worst-first rollup precedence:
// CONTESTED > FAILING > UNTESTED > SINGLE > CONFIRMED. A lower index is worse
// and wins the rollup, so a single CONTESTED row is never masked by an
// otherwise-green phase.
var phasePriority = []State{StateContested, StateFailing, StateUntested, StateSingle, StateConfirmed}

// priorityOf returns the rollup index of st, or len(phasePriority) for an
// unknown state (treated as least-significant so it cannot win a rollup).
func priorityOf(st State) int {
	for i, p := range phasePriority {
		if p == st {
			return i
		}
	}
	return len(phasePriority)
}

// RollupPhase folds a set of row states into a single phase state using the
// worst-first precedence. An empty set (no rows in the phase) rolls up to
// UNTESTED.
//
// A phase with a mix of passing and UNTESTED rows (not run or observation-only)
// would be dragged all the way to UNTESTED by the worst-first precedence,
// hiding the coverage it does have. That mixed state rolls up to PARTIAL instead. Real problems still win:
// CONTESTED and FAILING outrank UNTESTED, so the worst is only UNTESTED here
// when nothing failed — and PARTIAL is used only when some row is positive.
func RollupPhase(states []State) State {
	if len(states) == 0 {
		return StateUntested
	}
	worst := states[0]
	hasPositive := false
	for _, st := range states {
		if st == StateConfirmed || st == StateSingle {
			hasPositive = true
		}
	}
	for _, st := range states[1:] {
		if priorityOf(st) < priorityOf(worst) {
			worst = st
		}
	}
	if worst == StateUntested && hasPositive {
		return StatePartial
	}
	return worst
}
