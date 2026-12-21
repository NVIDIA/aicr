// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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

package main

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"aicr.run/pkg/uatbroker"
)

// Run conclusions that count as a result on their own.
//
// ConclusionCancelled is absent because it is the one conclusion that cannot
// be read from the run list alone — runIsResult decides it from the run's jobs.
// Skipped and neutral are silent: neither says anything about lane health.
var conclusionIsResult = map[string]bool{
	ConclusionSuccess:        true,
	ConclusionFailure:        true,
	ConclusionTimedOut:       true,
	ConclusionStartupFailure: true,
}

// resultKind is what one observation says about a lane.
type resultKind int

const (
	// resultSilent says nothing: a supersede, a skip, a neutral run.
	resultSilent resultKind = iota
	// resultValue established an outcome, success or otherwise.
	resultValue
	// resultUnknown is a canceled run whose jobs were never collected, so
	// a supersede cannot be told from a timeout. It is not silence, and
	// treating it as such is what let an older success stand.
	resultUnknown
)

// runResult classifies one completed run.
//
// The whole subtlety is ConclusionCancelled. Treating every cancel as benign
// is wrong: a job that exceeds its `timeout-minutes` reaches that conclusion,
// and uat-nightly-batch.yaml scores exactly that cell as failed. Treating
// every cancel as a failure is also wrong: the single-slot reservation lease
// drops pending contenders routinely, which would invent red lanes out of
// normal scheduling. The line both of those workflows draw is whether any job
// started — uat-superseded-notice.yaml calls a run superseded only when no job
// has a startedAt — so this draws it in the same place.
//
// That line can only be drawn when the jobs were actually collected. The
// collection step is best-effort and warns rather than failing when the API
// refuses a run, so an absent detail file is not evidence that no job
// started. It reports resultUnknown, and fillStatus refuses to certify a lane
// green behind one.
func runResult(r *Run, opts Options) (resultKind, error) {
	if conclusionIsResult[r.Conclusion] {
		return resultValue, nil
	}
	if r.Conclusion != ConclusionCancelled {
		return resultSilent, nil
	}
	d, err := LoadDetail(opts.DetailDir, r.DatabaseID)
	if err != nil {
		return resultSilent, err
	}
	if !d.Collected() {
		return resultUnknown, nil
	}
	if d.AnyJobStarted() {
		return resultValue, nil
	}
	return resultSilent, nil
}

// mainVersion is the run-name token for a tip-of-main cell. Release cells
// carry their tag instead and are excluded: the dashboard answers "is main
// healthy", which is what the release process acts on. The nightly batch's
// release cells are reported by the aicr-uat-report skill on demand.
const mainVersion = "main"

// mainBranch is the ref a qualifying run must have been dispatched against.
const mainBranch = "main"

// requiredEvent is the trigger a qualifying run must have come from. Every
// nightly cell is a workflow_dispatch from uat-nightly-batch.yaml.
//
// The branch check does not subsume this. A `pull_request` run from a fork
// whose default branch is named main reports headBranch "main", so an
// approved fork PR that gives uat-run.yaml a nightly-shaped run-name could
// otherwise set a lane's status and put its own step names onto the page and
// the pinned issue. main-red-notify.yaml checks the event for this reason.
const requiredEvent = "workflow_dispatch"

// nightlyBatchHourUTC is uat-nightly-batch.yaml's cron hour. It anchors the
// staleness rule: see lastExpectedBatch.
const nightlyBatchHourUTC = 4

// statusOrder groups the table by status, healthy first, with lanes sorted by
// ID inside each group. Grouping beats a flat alphabetical list because the
// question a reader arrives with is "what is broken", not "where is lane X" —
// and a lane whose status changed moves, which is itself a signal.
//
// `no-run` sits with the failures rather than with the skipped lanes: an
// enrolled lane that stopped reporting is the condition this dashboard exists
// to surface, and burying it under the opt-outs would undo that.
var statusOrder = map[string]int{
	StatusPass:       0,
	StatusFail:       1,
	StatusNoRun:      2,
	StatusInProgress: 3,
	StatusOptedOut:   4,
}

// Options carries the report metadata the workflow supplies.
type Options struct {
	Repo        string
	WindowDays  int
	GeneratedAt string
	Commit      string
	RunURL      string
	DetailDir   string
}

// observation is one completed-or-running run attributed to a lane.
type observation struct {
	run Run
}

// BuildReport crosses the reservation registry with the runs observed in the
// window and produces one row per enrolled lane.
//
// The registry is the spine, not the run list. Deriving rows from runs alone
// would make a lane that dispatched nothing simply vanish from the table,
// which is the exact failure the dashboard is meant to surface.
func BuildReport(reg *uatbroker.Registry, runs []Run, notes *Notes, opts Options) (Report, []string, error) {
	byLane := map[string][]observation{}
	var unparsed []string
	var excludedBranch, excludedEvent, excludedNonNightly, excludedStale int

	// Enforce the window here rather than trusting the caller to have passed
	// a correctly-filtered run list. --days named the window but filtered
	// nothing, so a wider input silently widened the report: a success from
	// outside the window could keep a lane green after it went silent, which
	// is the same false-all-clear this tool exists to prevent. The workflow
	// does pass --created, but a hand-run invocation is exactly where the
	// mistake happens.
	//
	// The cutoff is derived from GeneratedAt. With no timestamp (the
	// reproducible mode the tests use) there is no "now" to measure from, so
	// no run is dropped and the caller's filtering stands.
	var cutoff time.Time
	if opts.GeneratedAt != "" {
		if t, err := time.Parse(time.RFC3339, opts.GeneratedAt); err == nil {
			cutoff = t.AddDate(0, 0, -opts.WindowDays)
		}
	}
	// The staleness anchor: a lane's newest result must come from the most
	// recent batch that was due, not merely from somewhere in the window.
	batchCutoff := lastExpectedBatch(opts.GeneratedAt)
	for _, r := range runs {
		t, ok := ParseTitle(r.DisplayTitle)
		if !ok {
			unparsed = append(unparsed, r.DisplayTitle)
			continue
		}
		if t.Version != mainVersion {
			continue
		}
		// The "@ main" token is the aicr_version INPUT, not the ref the run
		// came from: a dispatch off test/uat or pull-request/NNNN is titled
		// "@ main" too. Without this, a branch experiment overwrites an
		// enrolled lane's real main status.
		if r.HeadBranch != mainBranch {
			excludedBranch++
			continue
		}
		// headBranch alone is not provenance: a fork's own `main` reports
		// headBranch "main" on a pull_request run. Only the nightly batch's
		// workflow_dispatch establishes a lane.
		if r.Event != requiredEvent {
			excludedEvent++
			continue
		}
		// Only the nightly batch's cells are CUJ runs. The run-name carries
		// no lifecycle, so the daytime scheduler's provision-and-hold and
		// teardown runs are titled identically — and a teardown succeeds
		// every working day without running prep or validate. Letting one
		// count would paint a dead lane green indefinitely.
		if !t.NightlyCell {
			excludedNonNightly++
			continue
		}
		if !cutoff.IsZero() {
			created, err := time.Parse(time.RFC3339, r.CreatedAt)
			if err != nil || created.Before(cutoff) {
				excludedStale++
				continue
			}
		}
		id := laneID(t.Reservation, t.Intent)
		byLane[id] = append(byLane[id], observation{run: r})
	}

	lanes := make([]Lane, 0, len(reg.Reservations))
	known := make(map[string]bool, len(reg.Reservations))
	for i := range reg.Reservations {
		res := &reg.Reservations[i]
		intents := res.NightlyIntentsOrDefault()
		if len(intents) == 0 {
			lane := newLane(res, "")
			lane.Status = StatusOptedOut
			// Deliberately neutral. The registry records THAT a reservation
			// is out of the batch, never why, and the reasons genuinely
			// differ — aws-gb300-1/2 are in bring-up, aws-h100-dev-1 holds the
			// daytime slot. Asserting "bring-up mode" for all of them stated
			// a falsehood on some rows every day. A real reason belongs in lane-notes.yaml, where it
			// can be correct per lane.
			lane.Detail = "not in the nightly batch (nightly-intents: [])"
			known[lane.ID] = true
			lanes = append(lanes, lane)
			continue
		}
		for _, intent := range intents {
			lane := newLane(res, intent)
			known[lane.ID] = true
			if err := fillStatus(&lane, byLane[lane.ID], opts, batchCutoff); err != nil {
				return Report{}, nil, err
			}
			lanes = append(lanes, lane)
		}
	}

	if err := notes.Validate(known); err != nil {
		return Report{}, nil, err
	}
	for i := range lanes {
		lanes[i].Note = notes.For(lanes[i].ID)
	}

	sort.Slice(lanes, func(i, j int) bool {
		if statusOrder[lanes[i].Status] != statusOrder[lanes[j].Status] {
			return statusOrder[lanes[i].Status] < statusOrder[lanes[j].Status]
		}
		return lanes[i].ID < lanes[j].ID
	})

	rep := Report{
		GeneratedAt: opts.GeneratedAt,
		Repo:        opts.Repo,
		WindowDays:  opts.WindowDays,
		Commit:      opts.Commit,
		RunURL:      opts.RunURL,
		Lanes:       lanes,
		Excluded: Excluded{
			OffBranch:  excludedBranch,
			OffEvent:   excludedEvent,
			NonNightly: excludedNonNightly,
			Stale:      excludedStale,
		},
	}
	for _, l := range lanes {
		rep.Summary.Total++
		switch l.Status {
		case StatusPass:
			rep.Summary.Pass++
		case StatusFail:
			rep.Summary.Fail++
		case StatusNoRun:
			rep.Summary.NoRun++
		case StatusInProgress:
			rep.Summary.InProgress++
		case StatusOptedOut:
			rep.Summary.OptedOut++
		}
	}
	return rep, unparsed, nil
}

// newerRun reports whether a is the later run, breaking a CreatedAt tie on
// the run ID so the choice does not depend on map iteration order.
func newerRun(a, b *Run) bool {
	if b == nil {
		return true
	}
	if a.CreatedAt != b.CreatedAt {
		return a.CreatedAt > b.CreatedAt
	}
	return a.DatabaseID > b.DatabaseID
}

// laneID is the stable key a lane is known by, in the registry and in
// lane-notes.yaml. An opted-out reservation has no intent, so it keys on the
// bare reservation name.
func laneID(reservation, intent string) string {
	if intent == "" {
		return reservation
	}
	return reservation + "/" + intent
}

func newLane(res *uatbroker.Reservation, intent string) Lane {
	svc, ok := Service[res.Cloud]
	if !ok {
		svc = strings.ToUpper(res.Cloud)
	}
	return Lane{
		ID:          laneID(res.Name, intent),
		Reservation: res.Name,
		Cloud:       res.Cloud,
		Service:     svc,
		Accelerator: res.Accelerator,
		Intent:      intent,
	}
}

// lastExpectedBatch returns the start of the most recent nightly batch that
// was due at generatedAt, or the zero time when there is no timestamp to
// measure from (the reproducible mode the tests use, where "now" is
// undefined and no lane can be judged stale).
//
// uat-nightly-batch.yaml runs at 04:00 UTC, so the most recent batch due at
// any instant is today's 04:00 if that has passed, else yesterday's.
func lastExpectedBatch(generatedAt string) time.Time {
	if generatedAt == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, generatedAt)
	if err != nil {
		return time.Time{}
	}
	t = t.UTC()
	b := time.Date(t.Year(), t.Month(), t.Day(), nightlyBatchHourUTC, 0, 0, 0, time.UTC)
	if b.After(t) {
		b = b.AddDate(0, 0, -1)
	}
	return b
}

// fillStatus sets a lane's status from its observations.
//
// The ordering below is the whole design, so it is written as one explicit
// sequence rather than spread through the walk:
//
//  1. An unreadable cancellation newer than any result blocks the lane. It
//     cannot be told from a supersede, and an unreadable cancel following a
//     SAME-NIGHT success is invisible to the freshness rule below — both runs
//     are tonight's, so nothing else would stop the success standing.
//  2. A result from the current night decides the lane.
//  3. Otherwise a run in flight for the current night is in-progress. This
//     outranks a stale result: a lane that is running right now must not be
//     reported as having stopped dispatching.
//  4. Otherwise a stale result reports no-run, with the result still linked.
//  5. Otherwise nothing established anything.
//
// Steps 2 and 3 are both anchored to the same cutoff on purpose. Applying the
// nightly rule to results but not to active runs produced the pair of
// contradictions this ordering removes: a lane running tonight reading
// "no run since the batch was due", and a run abandoned yesterday reading
// "in progress".
func fillStatus(lane *Lane, obs []observation, opts Options, batchCutoff time.Time) error {
	if len(obs) == 0 {
		lane.Status = StatusNoRun
		lane.Detail = fmt.Sprintf("no run in the last %s", days(opts.WindowDays))
		return nil
	}
	// Newest first. CreatedAt is RFC3339 from the GitHub API, so lexical
	// ordering is chronological; newerRun breaks a tie on the run ID, because
	// sort.Slice is not stable and two cells of one reservation can share a
	// timestamp.
	sort.Slice(obs, func(i, j int) bool {
		return newerRun(&obs[i].run, &obs[j].run)
	})

	var newestResult, newestActive, newestUnknown *Run
	for i := range obs {
		r := &obs[i].run
		if r.Conclusion == "" {
			if newestActive == nil {
				newestActive = r
			}
			continue
		}
		kind, err := runResult(r, opts)
		if err != nil {
			return err
		}
		switch kind {
		case resultUnknown:
			if newestUnknown == nil {
				newestUnknown = r
			}
		case resultValue:
			lane.Completed++
			if r.Conclusion == ConclusionSuccess {
				lane.Passed++
			}
			if newestResult == nil {
				newestResult = r
			}
		case resultSilent:
		}
	}

	// 1. Indeterminate cancellation ahead of any result.
	if current(newestUnknown, batchCutoff) &&
		(newestResult == nil || newerRun(newestUnknown, newestResult)) {

		lane.Status = StatusNoRun
		lane.LastRun = runRef(newestUnknown, newestUnknown.Conclusion)
		lane.Detail = "newest run was canceled and its jobs could not be read, " +
			"so a supersede cannot be told from a timeout"
		return nil
	}

	// 2. A result from the night this page describes.
	if current(newestResult, batchCutoff) {
		lane.LastRun = runRef(newestResult, newestResult.Conclusion)
		if newestResult.Conclusion == ConclusionSuccess {
			lane.Status = StatusPass
			// A pass on the batch's retry is green, but its first run failed;
			// saying so keeps a recurring flake visible.
			if t, ok := ParseTitle(newestResult.DisplayTitle); ok && t.Retry {
				lane.Detail = "passed on retry; the first run failed"
			}
			return nil
		}
		return fillFailure(lane, newestResult, opts)
	}

	// 3. Running now.
	if current(newestActive, batchCutoff) {
		lane.Status = StatusInProgress
		lane.Detail = "run in progress"
		lane.LastRun = runRef(newestActive, newestActive.Status)
		return nil
	}

	// 4. A result, but from a night this page is not describing.
	if newestResult != nil {
		_, when := isStale(newestResult, batchCutoff)
		lane.Status = StatusNoRun
		lane.LastRun = runRef(newestResult, newestResult.Conclusion)
		lane.Detail = fmt.Sprintf("no run since the %s batch was due; newest result is %s from %s",
			batchLabel(batchCutoff), newestResult.Conclusion, when)
		return nil
	}

	// 4b. An active run that is not tonight's has been in flight across a
	// batch boundary, which is a stuck run rather than a working lane.
	if newestActive != nil {
		_, when := isStale(newestActive, batchCutoff)
		lane.Status = StatusNoRun
		lane.LastRun = runRef(newestActive, newestActive.Status)
		lane.Detail = fmt.Sprintf("newest run started %s, before the %s batch was due, and has not finished",
			when, batchLabel(batchCutoff))
		return nil
	}

	// 5. Runs exist, none said anything.
	newest := obs[0].run
	lane.Status = StatusNoRun
	lane.Detail = fmt.Sprintf("%s in the last %s, none produced a result (canceled before any job started)",
		runCount(len(obs)), days(opts.WindowDays))
	lane.LastRun = runRef(&newest, newest.Conclusion)
	return nil
}

// fillFailure sets the detail and signal for a lane whose newest result was
// unsuccessful.
func fillFailure(lane *Lane, latest *Run, opts Options) error {
	lane.Status = StatusFail
	d, err := LoadDetail(opts.DetailDir, latest.DatabaseID)
	if err != nil {
		return err
	}
	detail, signal := Classify(d)
	if detail == "" {
		detail = cancelFallbackDetail(latest, d)
	}
	lane.Detail, lane.Signal = detail, signal
	return nil
}

// current reports whether a run belongs to the night the report describes.
// A nil run is never current; a zero cutoff (the reproducible mode, where
// there is no "now") makes every run current.
func current(r *Run, batchCutoff time.Time) bool {
	if r == nil {
		return false
	}
	stale, _ := isStale(r, batchCutoff)
	return !stale
}

// batchLabel renders a batch deadline for prose. The "Z" is appended rather
// than placed in the layout, where Go would read it as a zone specifier.
func batchLabel(batchCutoff time.Time) string {
	return batchCutoff.Format("2006-01-02 15:04") + "Z"
}

// isStale reports whether a run predates the given batch deadline, and
// renders the run's own date for the message.
func isStale(r *Run, batchCutoff time.Time) (bool, string) {
	if batchCutoff.IsZero() {
		return false, ""
	}
	created, err := time.Parse(time.RFC3339, r.CreatedAt)
	if err != nil {
		// An unparseable timestamp must not silently certify a lane as
		// current; it also must not invent staleness out of a format change.
		// The window filter already dropped runs it could not date, so this
		// is unreachable in practice and fails toward the status quo.
		return false, ""
	}
	return created.Before(batchCutoff), created.UTC().Format("2006-01-02 15:04") + "Z"
}

// cancelFallbackDetail names the cause when Classify found no failing step.
//
// A canceled run has no `failure` job for Classify to read, so without this
// the Detail column would read the bare conclusion — which is exactly what
// the old blanket-drop behavior implied was benign. Saying that a job was
// already running is the whole point of counting it.
func cancelFallbackDetail(r *Run, d *Detail) string {
	if r.Conclusion == ConclusionCancelled && d.AnyJobStarted() {
		return "canceled after a job had started (job timeout, or a manual cancel)"
	}
	return r.Conclusion
}

func runRef(r *Run, conclusion string) *RunRef {
	return &RunRef{
		ID:         strconv.FormatInt(r.DatabaseID, 10),
		URL:        r.URL,
		CreatedAt:  r.CreatedAt,
		Conclusion: conclusion,
	}
}

// runCount renders a run tally for prose, so a lane with one run does not
// read "1 runs".
func runCount(n int) string {
	if n == 1 {
		return "1 run"
	}
	return strconv.Itoa(n) + " runs"
}

func days(n int) string {
	if n == 1 {
		return "day"
	}
	return strconv.Itoa(n) + " days"
}
