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

package job

import (
	"encoding/json"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/k8s/pod"
	"aicr.run/pkg/validator/ctrf"
)

// parseScaleSentinel decodes one ctrf.ScaleLinePrefix payload into the
// ctrf.ScaleResult it claims and the nonce the line claims. The record is NOT
// sanitized here: sanitizing reports what it had to clamp, and doing that
// before the nonce is checked would let a pod print one uncredited line per
// warning it wants in the operator's log. The payload is
// the claimed nonce, then a space, then the JSON record, so a line relayed
// from a process the check started carries no usable nonce: only the
// validator container can read one from its environment. The caller credits
// the record only when the nonce is the Job's, which is why this returns it
// rather than judging it here.
//
// ok is false when the payload carries no nonce field, is over
// defaults.ScaleResultMaxBytes or does not decode, in which case the line is
// dropped: the exit code, not the record, is the verdict. verbose asks for the
// reason to be logged; the caller passes false once it has reported one, since
// the number of these lines is the pod's to choose.
func parseScaleSentinel(payload string, verbose bool) (*ctrf.ScaleResult, string, bool) {
	warn := func(msg string, args ...any) {
		if verbose {
			slog.Warn(msg, args...)
		}
	}
	if len(payload) > defaults.ScaleResultMaxBytes {
		warn("dropping oversized validator scale sentinel",
			"bytes", len(payload), "cap", defaults.ScaleResultMaxBytes)
		return nil, "", false
	}
	nonce, record, found := strings.Cut(payload, " ")
	if !found {
		warn("dropping validator scale sentinel without a nonce field")
		return nil, "", false
	}
	var parsed ctrf.ScaleResult
	if err := json.Unmarshal([]byte(record), &parsed); err != nil {
		warn("failed to parse validator scale sentinel; dropping", "error", err)
		return nil, "", false
	}
	return &parsed, nonce, true
}

// sanitizeScaleResult returns a copy of in holding only what a pod may claim.
//
// The orchestrator-owned fields — the definition digest, the runner identity,
// the interpretation version and the execution state — are cleared outright
// rather than validated. A pod that could set them could vouch for its own
// run: the digest would bind the result to a definition nobody checked it
// against, and the execution state is precisely the claim ClassifyExecution
// exists to establish from outside the pod. The orchestrator sets all four
// afterwards.
//
// Everything else is the pod's own observation, kept but bounded: each list
// is truncated to its cap and each string to
// defaults.ScaleMaxResultFieldBytes, because the record flows into ConfigMaps
// and rendered reports.
func sanitizeScaleResult(in *ctrf.ScaleResult) *ctrf.ScaleResult {
	warn := slog.Warn
	out := in.Clone()
	if out == nil {
		return nil
	}

	out.DefinitionDigest = ""
	out.Runner = ctrf.ScaleRunnerIdentity{}
	out.InterpretationVersion = 0
	out.Execution = ""

	if out.Window != nil {
		out.Window.Start = boundScaleField(out.Window.Start)
		out.Window.End = boundScaleField(out.Window.End)
	}

	out.ObservedLoad = capEntries(out.ObservedLoad, defaults.ScaleMaxResultEntries, "observedLoad", warn)
	for i := range out.ObservedLoad {
		q := &out.ObservedLoad[i]
		q.Name, q.Unit, q.ObservedAt = boundScaleField(q.Name), boundScaleField(q.Unit), boundScaleField(q.ObservedAt)
	}

	out.Conditions = capEntries(out.Conditions, defaults.ScaleMaxResultEntries, "conditions", warn)
	for i := range out.Conditions {
		c := &out.Conditions[i]
		c.Observation, c.Field = boundScaleField(c.Observation), boundScaleField(c.Field)
		c.Value, c.Detail = boundScaleField(c.Value), boundScaleField(c.Detail)
	}

	out.Actions = capEntries(out.Actions, defaults.ScaleMaxResultEntries, "actions", warn)
	var negativeCounts, droppedUIDs int
	for i := range out.Actions {
		a := &out.Actions[i]
		a.Operation, a.Target, a.IssuedAt = boundScaleField(a.Operation), boundScaleField(a.Target), boundScaleField(a.IssuedAt)
		clamped, dropped := sanitizeScaleReplacement(a.Replacement)
		negativeCounts += clamped
		droppedUIDs += dropped
	}
	// One line per record, not per action: a record carries up to
	// ScaleMaxResultEntries actions. The count is bounded because the caller
	// sanitizes only the one record the Job credits, so a pod cannot multiply
	// these lines by printing more sentinels. They are deliberately not gated
	// on whether earlier lines were dropped: that count is the pod's to
	// choose, and gating would let it suppress the clamping it caused.
	if negativeCounts > 0 {
		warn("validator scale record claimed a negative replacement count",
			"actions", negativeCounts)
	}
	if droppedUIDs > 0 {
		warn("dropped replacement pod UIDs over the cap",
			"dropped", droppedUIDs, "cap", defaults.ScaleMaxReplacementPodUIDs)
	}

	// A closed set, not a bounded string: Cleanup is read as a state, and a
	// value outside the set would be rendered and compared as one without
	// ever meaning anything. An unknown value reads as unreadable, which is
	// the honest reading of a pod that did not say.
	if !slices.Contains(scaleCleanupStates, out.Cleanup) {
		if out.Cleanup != "" {
			warn("validator scale record claimed an unknown cleanup state",
				"state", strconv.Quote(boundScaleField(out.Cleanup)))
		}
		out.Cleanup = ctrf.ScaleCleanupUnreadable
	}
	out.Residue = capEntries(out.Residue, defaults.ScaleMaxResidueEntries, "residue", warn)
	for i := range out.Residue {
		out.Residue[i] = boundScaleField(out.Residue[i])
	}

	return out
}

// sanitizeScaleReplacement bounds one action's observed-replacement record
// in place, and reports what it had to correct so the caller can log once for
// the whole record rather than once per action.
//
// A nil record stays nil: it is how the pod says nothing watched, which no
// amount of bounding should turn into an observation.
//
// A negative count is clamped to zero rather than kept. Count is read as a
// quantity of pods, and a negative one means nothing a reader could act on;
// zero is the honest floor, and Complete still says whether it is a
// measurement or a lower bound.
func sanitizeScaleReplacement(r *ctrf.ScaleReplacement) (clamped, droppedUIDs int) {
	if r == nil {
		return 0, 0
	}
	// Bounded, then deduplicated, then capped, in that order. A UID names
	// one pod, so a repeat is not a second replacement; and bounding first
	// catches two long strings that differ only past the field cap, which
	// would otherwise survive as distinct. Deduplicating before the cap
	// keeps the sample as wide as it can be, and before the count below it
	// stops a pod from inflating Count by repeating itself.
	uids := make([]string, 0, len(r.PodUIDs))
	seen := make(map[string]bool, len(r.PodUIDs))
	for _, uid := range r.PodUIDs {
		uid = boundScaleField(uid)
		if seen[uid] {
			droppedUIDs++
			continue
		}
		seen[uid] = true
		uids = append(uids, uid)
	}
	if over := len(uids) - defaults.ScaleMaxReplacementPodUIDs; over > 0 {
		uids, droppedUIDs = uids[:defaults.ScaleMaxReplacementPodUIDs], droppedUIDs+over
	}
	count := r.Count
	switch {
	case count < 0:
		// Garbage, so the sample beside it is not evidence of anything
		// either: zero is the honest floor, and Complete still says whether
		// what is left is a measurement or a lower bound.
		count = 0
		clamped = 1
	case count < len(uids):
		// A count the pod's own sample contradicts. Raising it rather than
		// cutting the sample keeps the record self-consistent and keeps the
		// half an operator can check against the cluster: a record claiming
		// nothing rolled while naming the pods that did is the one shape a
		// reader cannot resolve for themselves.
		//
		// Safe only because uids holds distinct pods by here. Raising the
		// count to the length of a list a pod could pad with repeats would
		// have the orchestrator assert a replacement nobody observed.
		count = len(uids)
	}
	// Rebuilt from the permitted fields rather than bounded where it lies,
	// so a field added to ScaleReplacement later reaches signed evidence
	// only once someone has listed it here.
	*r = ctrf.ScaleReplacement{
		Count:      count,
		PodUIDs:    uids,
		ObservedAt: boundScaleField(r.ObservedAt),
		Complete:   r.Complete,
		Detail:     boundScaleField(r.Detail),
	}
	return clamped, droppedUIDs
}

// capEntries truncates list to limit, reporting what it dropped through warn.
func capEntries[T any](list []T, limit int, what string, warn func(string, ...any)) []T {
	if len(list) <= limit {
		return list
	}
	warn("dropping validator scale entries over the cap",
		"field", what, "dropped", len(list)-limit, "cap", limit)
	return list[:limit]
}

// boundScaleField truncates one pod-supplied string field.
func boundScaleField(s string) string {
	return boundTerminationMsg(stripNonGraphic(s), defaults.ScaleMaxResultFieldBytes)
}

// stripNonGraphic replaces every rune a terminal would act on rather than
// show — control bytes, and the escape that begins an ANSI sequence — with
// U+FFFD. Scale fields are pod-supplied and are rendered into an operator's
// terminal and into Markdown reports, where a raw escape can rewrite lines
// around it. Tab, newline and carriage return go too: a scale field is a
// single value, never a block of text.
func stripNonGraphic(s string) string {
	if strings.IndexFunc(s, func(r rune) bool { return !unicode.IsGraphic(r) }) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if unicode.IsGraphic(r) {
			return r
		}
		return unicode.ReplacementChar
	}, s)
}

// scaleCleanupStates is the closed set of ctrf.ScaleCleanup* states a pod may
// claim.
var scaleCleanupStates = []string{
	ctrf.ScaleCleanupClean,
	ctrf.ScaleCleanupResidue,
	ctrf.ScaleCleanupPending,
	ctrf.ScaleCleanupUnreadable,
}

// ClassifyExecution reports whether the validator container of a Job ever
// began running, as one of the ctrf.ScaleExecution* states.
//
// The two positive claims rest on different evidence, and the asymmetry is
// deliberate.
//
//   - started comes from sawStamp: the container's output carried the Job's
//     result nonce, which reaches the container and nothing outside it. It
//     is not forgeable from relayed text alone.
//
//     The nonce is not a secret from the container's own children. It is
//     delivered in the environment and unset before the check runs, which
//     stops it being INHERITED, but a child in the same container can still
//     read it from /proc/<ppid>/environ. The claim is therefore about the
//     pod boundary, not about processes inside it: a load generator that
//     goes looking can stamp a line. Closing that needs the nonce delivered
//     by a path the parent can revoke — a file it reads and unlinks before
//     the check starts — which belongs with the PR that first launches such
//     a child.
//
//   - never-started is a strong claim — it says a thing did not happen — so
//     it may be made only from an observation that could not have missed it:
//     obs.Continuous must hold. A relist, a failed List or Watch, or a watch
//     error leaves a gap in which a pod could have run and gone.
//
// Everything else is unknown. In particular a continuous observation that DID
// see a pod running still yields unknown without the stamp, because a pod
// reaching Running says nothing about whether the check's own body ran.
func ClassifyExecution(sawStamp bool, obs pod.JobExecution) string {
	switch {
	case sawStamp:
		return ctrf.ScaleExecutionStarted
	case obs.Continuous && !obs.SawRunning:
		return ctrf.ScaleExecutionNeverStarted
	default:
		return ctrf.ScaleExecutionUnknown
	}
}

// ExecutionState reports, as one of the ctrf.ScaleExecution* states, what this
// Job's pods established about whether its validator container ever began
// running. waitCause is the error WaitForCompletion returned, nil when the Job
// finished on its own; it decides whether the observation's continuity still
// stands (see observationFor).
//
// It is meaningful only after WaitForCompletion has returned. Without
// Config.ObserveExecution there is no second observation, so a never-started
// verdict is unreachable and the state is ctrf.ScaleExecutionUnknown unless
// the container's own stamp was seen, which is the honest answer for a run
// that did not ask. HandleTimeout renders the same classification into its message;
// this is the value itself, for the scale record that carries it as a field.
func (d *Deployer) ExecutionState(waitCause error) string {
	return ClassifyExecution(d.sawResultStamp, d.observationFor(waitCause))
}

// executionSuffix renders the bounded " (execution ...)" tail appended to a
// termination message when Config.ObserveExecution is set. A never-started
// verdict carries the pending reason that explains it, when the observer saw
// one; the other two states carry no detail, since neither has one to give.
func executionSuffix(state string, obs pod.JobExecution) string {
	suffix := " (execution " + state
	if state == ctrf.ScaleExecutionNeverStarted && obs.PendingReason != "" {
		suffix += ": " + boundScaleField(obs.PendingReason)
		if obs.PendingMessage != "" {
			suffix += ": " + boundScaleField(obs.PendingMessage)
		}
	}
	return suffix + ")"
}

// truncationNoteReserve is room kept for boundTerminationMsg's own
// "... [truncated N bytes]" note, which it adds BEYOND the length it is given.
// Reserving it is what makes the composed message honor the cap rather than
// overshoot it by the note.
const truncationNoteReserve = 48

// appendExecution returns msg with the execution suffix appended, keeping the
// whole within defaults.ValidatorMaxTerminationMsgBytes. The base is trimmed
// to make room rather than the suffix, so the state the caller asked to
// record is never the part that is cut.
func appendExecution(msg, state string, obs pod.JobExecution) string {
	suffix := executionSuffix(state, obs)
	room := max(defaults.ValidatorMaxTerminationMsgBytes-len(suffix), 0)
	base := msg
	if len(base) > room {
		base = boundTerminationMsg(base, max(room-truncationNoteReserve, 0))
	}
	return base + suffix
}
