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

// Run conclusions that count as a result.
//
// A canceled run says nothing about lane health — the nightly batch cancels
// superseded runs as a matter of course, and the uat-run.yaml lease cancels
// contenders — so scoring one as a failure would invent red lanes out of
// normal scheduling. Skipped and neutral are silent for the same reason.
// Everything that is genuinely an unsuccessful outcome counts as one.
var conclusionIsResult = map[string]bool{
	ConclusionSuccess: true,
	ConclusionFailure: true,
	"timed_out":       true,
	"startup_failure": true,
}

// mainVersion is the run-name token for a tip-of-main cell. Release cells
// carry their tag instead and are excluded: the dashboard answers "is main
// healthy", which is what the release process acts on. The nightly batch's
// release cells are reported by the aicr-uat-report skill on demand.
const mainVersion = "main"

// mainBranch is the ref a qualifying run must have been dispatched against.
const mainBranch = "main"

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
	var excludedBranch, excludedNonNightly, excludedStale int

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
			lane.Detail = "nightly-intents: [] — bring-up mode, manual dispatch only"
			known[lane.ID] = true
			lanes = append(lanes, lane)
			continue
		}
		for _, intent := range intents {
			lane := newLane(res, intent)
			known[lane.ID] = true
			if err := fillStatus(&lane, byLane[lane.ID], opts); err != nil {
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

// fillStatus sets a lane's status from its observations.
//
// Status follows the LATEST completed run, not an aggregate: "did it work
// last night" is the question a reader has, and a lane that has just been
// fixed should read green immediately. The window's pass/total counts ride
// alongside so a flapping lane is still visible as one.
func fillStatus(lane *Lane, obs []observation, opts Options) error {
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

	var latest *Run
	for i := range obs {
		r := obs[i].run
		if !conclusionIsResult[r.Conclusion] {
			continue
		}
		lane.Completed++
		if r.Conclusion == ConclusionSuccess {
			lane.Passed++
		}
		if latest == nil {
			latest = &obs[i].run
		}
	}

	if latest == nil {
		// No result. Distinguish a lane that is still working from one whose
		// runs all ended without producing one (every run canceled as
		// superseded, say). Reporting the second as in-progress would hide a
		// silent lane behind an active-looking status, which is the exact
		// failure this dashboard exists to surface.
		newest := obs[0].run
		active := false
		for i := range obs {
			if obs[i].run.Conclusion == "" {
				active = true
				newest = obs[i].run
				break
			}
		}
		if active {
			lane.Status = StatusInProgress
			lane.Detail = "run in progress"
			lane.LastRun = &RunRef{
				ID: strconv.FormatInt(newest.DatabaseID, 10), URL: newest.URL,
				CreatedAt: newest.CreatedAt, Conclusion: newest.Status,
			}
			return nil
		}
		lane.Status = StatusNoRun
		lane.Detail = fmt.Sprintf("%s in the last %s, none produced a result (canceled or superseded)",
			runCount(len(obs)), days(opts.WindowDays))
		lane.LastRun = &RunRef{
			ID: strconv.FormatInt(newest.DatabaseID, 10), URL: newest.URL,
			CreatedAt: newest.CreatedAt, Conclusion: newest.Conclusion,
		}
		return nil
	}

	lane.LastRun = &RunRef{
		ID: strconv.FormatInt(latest.DatabaseID, 10), URL: latest.URL,
		CreatedAt: latest.CreatedAt, Conclusion: latest.Conclusion,
	}
	if latest.Conclusion == ConclusionSuccess {
		lane.Status = StatusPass
		return nil
	}
	lane.Status = StatusFail
	d, err := LoadDetail(opts.DetailDir, latest.DatabaseID)
	if err != nil {
		return err
	}
	detail, signal := Classify(d)
	if detail == "" {
		detail = latest.Conclusion
	}
	lane.Detail, lane.Signal = detail, signal
	return nil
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
