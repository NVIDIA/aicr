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
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/uatbroker"
)

const testRegistry = `
reservations:
  - name: aws-h100
    slug: ah1
    cloud: aws
    accelerator: h100
    gpu-count: 8
    cluster-config-path: tests/uat/aws/cluster-config.yaml
    test-config-dir: tests/uat/aws/tests
    nightly-intents: [training, inference]
  - name: gcp-h100
    slug: gh1
    cloud: gcp
    accelerator: h100
    gpu-count: 8
    cluster-config-path: tests/uat/gcp/cluster-config.yaml
    test-config-dir: tests/uat/gcp/tests
    nightly-intents: [training]
  - name: aws-gb300-1
    slug: ag1
    cloud: aws
    accelerator: gb300
    gpu-count: 4
    cluster-config-path: tests/uat/aws/cluster-config-gb300.yaml
    test-config-dir: tests/uat/aws/tests
    nightly-intents: []
`

func mustRegistry(t *testing.T) *uatbroker.Registry {
	t.Helper()
	reg, err := uatbroker.ParseRegistry([]byte(testRegistry))
	if err != nil {
		t.Fatalf("parse test registry: %v", err)
	}
	return reg
}

func laneByID(t *testing.T, r Report, id string) Lane {
	t.Helper()
	for _, l := range r.Lanes {
		if l.ID == id {
			return l
		}
	}
	t.Fatalf("lane %q not in report (have %d lanes)", id, len(r.Lanes))
	return Lane{}
}

func TestParseTitle(t *testing.T) {
	tests := []struct {
		name  string
		title string
		want  ParsedTitle
		ok    bool
	}{
		{
			name:  "nightly cell",
			title: "UAT aws-h100 training @ main #46807124394-1-aws-h100-1",
			want: ParsedTitle{Reservation: "aws-h100", Intent: "training", Version: "main",
				DispatchKey: "46807124394-1-aws-h100-1", NightlyCell: true},
			ok: true,
		},
		{
			// The daytime scheduler uses the same key prefix but ends in
			// up/down. The run-name carries no lifecycle, so this suffix is
			// the only thing separating a teardown from a CUJ run.
			name:  "daytime teardown is not a nightly cell",
			title: "UAT azure-h100 training @ main #46794563922-1-azure-h100-down",
			want: ParsedTitle{Reservation: "azure-h100", Intent: "training", Version: "main",
				DispatchKey: "46794563922-1-azure-h100-down"},
			ok: true,
		},
		{
			name:  "daytime provision is not a nightly cell",
			title: "UAT aws-h100 training @ main #46794563922-1-aws-h100-up",
			want: ParsedTitle{Reservation: "aws-h100", Intent: "training", Version: "main",
				DispatchKey: "46794563922-1-aws-h100-up"},
			ok: true,
		},
		{
			name:  "manual dispatch carries no key",
			title: "UAT aws-h100-dev-1 training @ main",
			want:  ParsedTitle{Reservation: "aws-h100-dev-1", Intent: "training", Version: "main"},
			ok:    true,
		},
		{
			// A reservation whose own name ends in a digit must not be read
			// as a cell index.
			name:  "reservation ending in a digit, teardown",
			title: "UAT aws-gb300-1 training @ main #46794563922-1-aws-gb300-1-down",
			want: ParsedTitle{Reservation: "aws-gb300-1", Intent: "training", Version: "main",
				DispatchKey: "46794563922-1-aws-gb300-1-down"},
			ok: true,
		},
		{
			name:  "non-helmfile deployer",
			title: "UAT aws-h100 training [argocd] @ main #900-1-aws-h100-2",
			want: ParsedTitle{Reservation: "aws-h100", Intent: "training", Deployer: "argocd",
				Version: "main", DispatchKey: "900-1-aws-h100-2", NightlyCell: true},
			ok: true,
		},
		{
			name:  "release cell",
			title: "UAT aws-h100 training @ v1.3.0 #900-1-aws-h100-1",
			want: ParsedTitle{Reservation: "aws-h100", Intent: "training", Version: "v1.3.0",
				DispatchKey: "900-1-aws-h100-1", NightlyCell: true},
			ok: true,
		},
		{
			// The batch's one retry of a failed main cell (#4552) is still
			// that lane's nightly cell.
			name:  "retry of a main cell",
			title: "UAT aws-h100 training @ main #900-1-aws-h100-retry-1",
			want: ParsedTitle{Reservation: "aws-h100", Intent: "training", Version: "main",
				DispatchKey: "900-1-aws-h100-retry-1", NightlyCell: true, Retry: true},
			ok: true,
		},
		{
			// A reservation whose name ends in "-retry": its first-run key ends
			// in "-retry-<cell>" too, and must not read as a retry.
			name:  "reservation ending in -retry, first run",
			title: "UAT aws-retry training @ main #900-1-aws-retry-1",
			want: ParsedTitle{Reservation: "aws-retry", Intent: "training", Version: "main",
				DispatchKey: "900-1-aws-retry-1", NightlyCell: true},
			ok: true,
		},
		{
			name:  "reservation ending in -retry, its retry",
			title: "UAT aws-retry training @ main #900-1-aws-retry-retry-1",
			want: ParsedTitle{Reservation: "aws-retry", Intent: "training", Version: "main",
				DispatchKey: "900-1-aws-retry-retry-1", NightlyCell: true, Retry: true},
			ok: true,
		},
		{
			// A reservation whose name merely contains "retry" is not a retry.
			name:  "reservation named like a retry",
			title: "UAT aws-retry-1 training @ main #900-1-aws-retry-1-2",
			want: ParsedTitle{Reservation: "aws-retry-1", Intent: "training", Version: "main",
				DispatchKey: "900-1-aws-retry-1-2", NightlyCell: true},
			ok: true,
		},
		{"legacy title without intent", "UAT aws-h100 @ main", ParsedTitle{}, false},
		{"unrelated workflow", "Merge Gate", ParsedTitle{}, false},
		{"unknown intent", "UAT aws-h100 benchmarking @ main", ParsedTitle{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := ParseTitle(tt.title)
			if ok != tt.ok {
				t.Fatalf("ok = %v, want %v", ok, tt.ok)
			}
			if got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

// A lane enrolled in the nightly batch that produced no run must still appear,
// as no-run. This is the dashboard's reason to exist (#4137): a lane that
// stops dispatching is otherwise invisible, and deriving rows from the run
// list alone would drop it silently.
func TestBuildReportEnrolledLaneWithNoRunsIsReported(t *testing.T) {
	rep, _, err := BuildReport(mustRegistry(t), nil, &Notes{}, Options{WindowDays: 3})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	for _, id := range []string{"aws-h100/training", "aws-h100/inference", "gcp-h100/training"} {
		if got := laneByID(t, rep, id).Status; got != StatusNoRun {
			t.Errorf("lane %s status = %q, want %q", id, got, StatusNoRun)
		}
	}
	if rep.Summary.NoRun != 3 {
		t.Errorf("summary.noRun = %d, want 3", rep.Summary.NoRun)
	}
}

// An explicit empty nightly-intents is bring-up mode, not a failure, and must
// not be counted against the lane health totals.
func TestBuildReportOptOutIsItsOwnStatus(t *testing.T) {
	rep, _, err := BuildReport(mustRegistry(t), nil, &Notes{}, Options{WindowDays: 3})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	lane := laneByID(t, rep, "aws-gb300-1")
	if lane.Status != StatusOptedOut {
		t.Fatalf("status = %q, want %q", lane.Status, StatusOptedOut)
	}
	if lane.Intent != "" {
		t.Errorf("opted-out lane carries intent %q, want none", lane.Intent)
	}
	if rep.Summary.OptedOut != 1 || rep.Summary.NoRun != 3 {
		t.Errorf("summary = %+v, want optedOut 1 and noRun 3", rep.Summary)
	}
}

func TestBuildReportStatusFollowsLatestCompletedRun(t *testing.T) {
	runs := []Run{
		{DatabaseID: 1, DisplayTitle: "UAT aws-h100 training @ main #900-1-aws-h100-1", HeadBranch: "main", Event: "workflow_dispatch", Conclusion: "failure",
			CreatedAt: "2026-12-01T04:10:00Z", URL: "https://example.invalid/1"},
		// Newer, and green: a lane fixed last night must read green now.
		{DatabaseID: 2, DisplayTitle: "UAT aws-h100 training @ main #900-1-aws-h100-1", HeadBranch: "main", Event: "workflow_dispatch", Conclusion: "success",
			CreatedAt: "2026-12-02T04:10:00Z", URL: "https://example.invalid/2"},
	}
	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, Options{WindowDays: 3})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	lane := laneByID(t, rep, "aws-h100/training")
	if lane.Status != StatusPass {
		t.Errorf("status = %q, want %q", lane.Status, StatusPass)
	}
	if lane.LastRun == nil || lane.LastRun.ID != "2" {
		t.Errorf("lastRun = %+v, want run 2", lane.LastRun)
	}
	// The window counts keep the earlier failure visible, so a flapping lane
	// is distinguishable from a steadily green one.
	if lane.Passed != 1 || lane.Completed != 2 {
		t.Errorf("window = %d/%d, want 1/2", lane.Passed, lane.Completed)
	}
}

// A lane that passed only on the batch's retry is green, but must say that its
// first run failed rather than read as a clean pass (#4552).
func TestBuildReportPassOnRetryIsMarked(t *testing.T) {
	tests := []struct {
		name       string
		newest     string
		wantDetail string
	}{
		{"retry passed", "UAT aws-h100 training @ main #900-1-aws-h100-retry-1",
			"passed on retry; the first run failed"},
		{"guard: first-run pass is a clean pass", "UAT aws-h100 training @ main #901-1-aws-h100-1", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runs := []Run{
				{DatabaseID: 1, DisplayTitle: "UAT aws-h100 training @ main #900-1-aws-h100-1", HeadBranch: "main",
					Event: "workflow_dispatch", Conclusion: "failure", CreatedAt: "2026-12-02T04:10:00Z", URL: "https://example.invalid/1"},
				{DatabaseID: 2, DisplayTitle: tt.newest, HeadBranch: "main",
					Event: "workflow_dispatch", Conclusion: "success", CreatedAt: "2026-12-02T07:10:00Z", URL: "https://example.invalid/2"},
			}
			rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, Options{WindowDays: 3})
			if err != nil {
				t.Fatalf("BuildReport: %v", err)
			}
			lane := laneByID(t, rep, "aws-h100/training")
			if lane.Status != StatusPass {
				t.Errorf("status = %q, want %q", lane.Status, StatusPass)
			}
			if lane.LastRun == nil || lane.LastRun.ID != "2" {
				t.Errorf("lastRun = %+v, want run 2", lane.LastRun)
			}
			if lane.Detail != tt.wantDetail {
				t.Errorf("detail = %q, want %q", lane.Detail, tt.wantDetail)
			}
		})
	}
}

// An in-progress run must not be read as a result in either direction.
func TestBuildReportInProgressRunIsNotAResult(t *testing.T) {
	runs := []Run{{
		DatabaseID: 7, DisplayTitle: "UAT gcp-h100 training @ main #900-1-gcp-h100-1", HeadBranch: "main", Event: "workflow_dispatch",
		Status: "in_progress", Conclusion: "",
		CreatedAt: "2026-12-02T04:10:00Z", URL: "https://example.invalid/7",
	}}
	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, Options{WindowDays: 3})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	lane := laneByID(t, rep, "gcp-h100/training")
	if lane.Status != StatusInProgress {
		t.Errorf("status = %q, want %q", lane.Status, StatusInProgress)
	}
	if lane.Completed != 0 {
		t.Errorf("completed = %d, want 0", lane.Completed)
	}
}

// Release cells answer a different question and belong to the on-demand
// report, not the daily "is main healthy" page.
func TestBuildReportIgnoresReleaseCells(t *testing.T) {
	runs := []Run{{
		DatabaseID: 9, DisplayTitle: "UAT aws-h100 training @ v1.3.0 #900-1-aws-h100-1", HeadBranch: "main", Event: "workflow_dispatch", Conclusion: "failure",
		CreatedAt: "2026-12-02T04:10:00Z", URL: "https://example.invalid/9",
	}}
	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, Options{WindowDays: 3})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	if got := laneByID(t, rep, "aws-h100/training").Status; got != StatusNoRun {
		t.Errorf("status = %q, want %q (release cell must not set main's status)", got, StatusNoRun)
	}
}

func TestBuildReportReportsUnparsedTitles(t *testing.T) {
	runs := []Run{{
		DatabaseID: 11, DisplayTitle: "UAT aws-h100 @ main", HeadBranch: "main", Event: "workflow_dispatch", Conclusion: "success",
		CreatedAt: "2026-12-02T04:10:00Z", URL: "https://example.invalid/11",
	}}
	_, unparsed, err := BuildReport(mustRegistry(t), runs, &Notes{}, Options{WindowDays: 3})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	if len(unparsed) != 1 || unparsed[0] != "UAT aws-h100 @ main" {
		t.Errorf("unparsed = %v, want the one legacy title", unparsed)
	}
}

// The readiness gate's annotation is the most useful thing the table can
// carry, so a failing run must surface the validators by name.
func TestBuildReportSurfacesFailingValidators(t *testing.T) {
	dir := t.TempDir()
	detail := Detail{
		Jobs: []Job{{
			Name: "aws (training)", Conclusion: "failure", DatabaseID: 555,
			Steps: []Step{
				{Name: "UAT - install (helmfile apply)", Conclusion: "success"},
				{Name: "UAT - readiness gate", Conclusion: "failure"},
			},
		}},
		Annotations: map[string][]Annotation{
			"555": {{Title: "UAT readiness gate failed", Message: "dcgm-exporter, gpu-operator: not ready"}},
		},
	}
	data, err := json.Marshal(detail)
	if err != nil {
		t.Fatalf("marshal detail: %v", err)
	}
	if werr := os.WriteFile(filepath.Join(dir, "42.json"), data, 0o600); werr != nil {
		t.Fatalf("write detail: %v", werr)
	}

	runs := []Run{{
		DatabaseID: 42, DisplayTitle: "UAT aws-h100 training @ main #900-1-aws-h100-1", HeadBranch: "main", Event: "workflow_dispatch", Conclusion: "failure",
		CreatedAt: "2026-12-02T04:10:00Z", URL: "https://example.invalid/42",
	}}
	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, Options{WindowDays: 3, DetailDir: dir})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	lane := laneByID(t, rep, "aws-h100/training")
	if lane.Status != StatusFail {
		t.Fatalf("status = %q, want %q", lane.Status, StatusFail)
	}
	if !strings.Contains(lane.Detail, "dcgm-exporter, gpu-operator") {
		t.Errorf("detail = %q, want the annotated validators", lane.Detail)
	}
	if lane.Signal != SignalProduct {
		t.Errorf("signal = %q, want %q", lane.Signal, SignalProduct)
	}
}

// A failing run whose detail file never arrived is still a failing lane; the
// report must degrade rather than error.
func TestBuildReportFailureWithoutDetailStillFails(t *testing.T) {
	runs := []Run{{
		DatabaseID: 99, DisplayTitle: "UAT aws-h100 training @ main #900-1-aws-h100-1", HeadBranch: "main", Event: "workflow_dispatch", Conclusion: "failure",
		CreatedAt: "2026-12-02T04:10:00Z", URL: "https://example.invalid/99",
	}}
	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, Options{WindowDays: 3, DetailDir: t.TempDir()})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	lane := laneByID(t, rep, "aws-h100/training")
	if lane.Status != StatusFail {
		t.Errorf("status = %q, want %q", lane.Status, StatusFail)
	}
	if lane.Detail == "" {
		t.Error("detail is empty; want a fallback describing the failure")
	}
}

// A SUPERSEDED run says nothing about lane health: the nightly batch and the
// uat-run lease both drop pending contenders as a matter of course. Scoring
// one as a failure would invent red lanes out of normal scheduling.
//
// What makes it a supersede is the collected detail showing no job ever
// started. The fixture supplies that rather than leaving the detail absent —
// absence means "nobody looked", which is a different thing and must not
// certify a lane green.
func TestBuildReportIgnoresSupersededRuns(t *testing.T) {
	dir := t.TempDir()
	writeDetail(t, dir, 2, Detail{Jobs: []Job{{
		Name: "aws (training)", Conclusion: ConclusionCancelled, DatabaseID: 20, StartedAt: "",
	}}})
	runs := []Run{
		{DatabaseID: 1, DisplayTitle: "UAT aws-h100 training @ main #900-1-aws-h100-1", HeadBranch: "main", Event: "workflow_dispatch", Conclusion: "success",
			CreatedAt: "2026-12-01T04:10:00Z", URL: "https://example.invalid/1"},
		{DatabaseID: 2, DisplayTitle: "UAT aws-h100 training @ main #900-1-aws-h100-1", HeadBranch: "main", Event: "workflow_dispatch", Conclusion: "cancelled",
			CreatedAt: "2026-12-02T04:10:00Z", URL: "https://example.invalid/2"},
	}
	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, Options{WindowDays: 3, DetailDir: dir})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	lane := laneByID(t, rep, "aws-h100/training")
	if lane.Status != StatusPass {
		t.Errorf("status = %q, want %q (the superseded run must not set it)", lane.Status, StatusPass)
	}
	if lane.Completed != 1 {
		t.Errorf("completed = %d, want 1 (the canceled run must not be counted)", lane.Completed)
	}
	if lane.LastRun == nil || lane.LastRun.ID != "1" {
		t.Errorf("lastRun = %+v, want the successful run", lane.LastRun)
	}
}

// A timed-out run is genuinely an unsuccessful outcome and must count as one.
func TestBuildReportCountsTimedOutAsFailure(t *testing.T) {
	runs := []Run{{
		DatabaseID: 3, DisplayTitle: "UAT aws-h100 training @ main #900-1-aws-h100-1", HeadBranch: "main", Event: "workflow_dispatch", Conclusion: "timed_out",
		CreatedAt: "2026-12-02T04:10:00Z", URL: "https://example.invalid/3",
	}}
	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, Options{WindowDays: 3})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	if got := laneByID(t, rep, "aws-h100/training").Status; got != StatusFail {
		t.Errorf("status = %q, want %q", got, StatusFail)
	}
}

// An opted-out lane must not borrow another run's outcome, so that a lane in
// bring-up cannot advertise "last manual run success" on the strength of a
// run that was never its CUJ.
//
// The run below is a FULLY QUALIFYING nightly cell on purpose. An earlier
// version used a "-down" teardown title, which the nightly-cell filter drops
// before the opt-out branch is ever reached — so the test re-proved that
// filter and said nothing at all about the opt-out path. The only way to
// exercise that path is to hand it a run every filter admits.
func TestBuildReportOptedOutLaneClaimsNoResult(t *testing.T) {
	runs := []Run{{
		DatabaseID: 5, DisplayTitle: "UAT aws-gb300-1 training @ main #46794563922-1-aws-gb300-1-1",
		HeadBranch: "main", Event: "workflow_dispatch", Conclusion: "success", Status: "completed",
		CreatedAt: "2026-12-02T04:23:00Z", URL: "https://example.invalid/5",
	}}
	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, Options{WindowDays: 3})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	lane := laneByID(t, rep, "aws-gb300-1")
	if lane.Status != StatusOptedOut {
		t.Errorf("status = %q, want %q", lane.Status, StatusOptedOut)
	}
	if lane.LastRun != nil {
		t.Errorf("lastRun = %+v, want none: a teardown is not this lane's result", lane.LastRun)
	}
	if strings.Contains(lane.Detail, "success") {
		t.Errorf("detail = %q, must not claim a successful run", lane.Detail)
	}
}

// THE regression this dashboard exists to prevent. The evening teardown
// succeeds for every non-kind reservation every working day and is titled
// exactly like a nightly CUJ run, because the run-name carries no lifecycle.
// If it counted, a lane whose nightly dispatch had stopped would read green
// indefinitely — a false all-clear refreshed daily.
func TestBuildReportDaytimeTeardownCannotMakeALaneGreen(t *testing.T) {
	runs := []Run{{
		DatabaseID: 20, DisplayTitle: "UAT azure-h100 training @ main #46794563922-1-azure-h100-down",
		HeadBranch: "main", Event: "workflow_dispatch", Conclusion: "success", Status: "completed",
		CreatedAt: "2026-12-02T02:23:00Z", URL: "https://example.invalid/20",
	}}
	reg, err := uatbroker.ParseRegistry([]byte(testRegistry + `  - name: azure-h100
    slug: zh1
    cloud: azure
    accelerator: h100
    gpu-count: 8
    cluster-config-path: tests/uat/azure/cluster-config.yaml
    test-config-dir: tests/uat/azure/tests
    nightly-intents: [training]
`))
	if err != nil {
		t.Fatalf("parse registry: %v", err)
	}
	rep, _, err := BuildReport(reg, runs, &Notes{}, Options{WindowDays: 3})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	lane := laneByID(t, rep, "azure-h100/training")
	if lane.Status != StatusNoRun {
		t.Fatalf("status = %q, want %q — a teardown must never establish health", lane.Status, StatusNoRun)
	}
	if rep.Excluded.NonNightly != 1 {
		t.Errorf("excluded.nonNightly = %d, want 1", rep.Excluded.NonNightly)
	}
}

// The "@ main" token is the aicr_version input, not the source ref: runs
// dispatched from test/uat and pull-request/NNNN carry it too. One must not
// overwrite an enrolled lane's real main status.
func TestBuildReportIgnoresRunsFromOtherBranches(t *testing.T) {
	runs := []Run{{
		DatabaseID: 30, DisplayTitle: "UAT aws-h100 training @ main #900-1-aws-h100-1",
		HeadBranch: "test/uat", Event: "workflow_dispatch", Conclusion: "success", Status: "completed",
		CreatedAt: "2026-12-02T06:13:00Z", URL: "https://example.invalid/30",
	}}
	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, Options{WindowDays: 3})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	if got := laneByID(t, rep, "aws-h100/training").Status; got != StatusNoRun {
		t.Errorf("status = %q, want %q", got, StatusNoRun)
	}
	if rep.Excluded.OffBranch != 1 {
		t.Errorf("excluded.offBranch = %d, want 1", rep.Excluded.OffBranch)
	}
}

// A lane whose runs were ALL canceled has produced no result and nothing is
// running, so it is silent — not busy. Reporting it as in-progress would hide
// a non-reporting lane behind an active-looking status, which is the exact
// failure the dashboard exists to surface.
func TestBuildReportSupersededOnlyLaneIsNoRun(t *testing.T) {
	dir := t.TempDir()
	for _, id := range []int64{1, 2} {
		writeDetail(t, dir, id, Detail{Jobs: []Job{{
			Conclusion: ConclusionCancelled, DatabaseID: id * 10, StartedAt: "",
		}}})
	}
	runs := []Run{
		{DatabaseID: 1, DisplayTitle: "UAT aws-h100 training @ main #900-1-aws-h100-1", HeadBranch: "main", Event: "workflow_dispatch", Conclusion: "cancelled",
			Status: "completed", CreatedAt: "2026-12-01T04:10:00Z", URL: "https://example.invalid/1"},
		{DatabaseID: 2, DisplayTitle: "UAT aws-h100 training @ main #900-1-aws-h100-1", HeadBranch: "main", Event: "workflow_dispatch", Conclusion: "cancelled",
			Status: "completed", CreatedAt: "2026-12-02T04:10:00Z", URL: "https://example.invalid/2"},
	}
	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, Options{WindowDays: 3, DetailDir: dir})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	lane := laneByID(t, rep, "aws-h100/training")
	if lane.Status != StatusNoRun {
		t.Errorf("status = %q, want %q", lane.Status, StatusNoRun)
	}
	if lane.Completed != 0 {
		t.Errorf("completed = %d, want 0", lane.Completed)
	}
	if !strings.Contains(lane.Detail, "none produced a result") {
		t.Errorf("detail = %q, want it to explain why there is no result", lane.Detail)
	}
	if rep.Summary.InProgress != 0 {
		t.Errorf("summary.inProgress = %d, want 0", rep.Summary.InProgress)
	}
}

// The counterpart: a genuinely active run still reports in-progress, so the
// fix above cannot be satisfied by dropping the status altogether.
func TestBuildReportActiveRunBesideSupersededOnesIsInProgress(t *testing.T) {
	dir := t.TempDir()
	writeDetail(t, dir, 1, Detail{Jobs: []Job{{
		Conclusion: ConclusionCancelled, DatabaseID: 10, StartedAt: "",
	}}})
	runs := []Run{
		{DatabaseID: 1, DisplayTitle: "UAT aws-h100 training @ main #900-1-aws-h100-1", HeadBranch: "main", Event: "workflow_dispatch", Conclusion: "cancelled",
			Status: "completed", CreatedAt: "2026-12-01T04:10:00Z", URL: "https://example.invalid/1"},
		{DatabaseID: 2, DisplayTitle: "UAT aws-h100 training @ main #900-1-aws-h100-1", HeadBranch: "main", Event: "workflow_dispatch", Conclusion: "",
			Status: "in_progress", CreatedAt: "2026-12-02T04:10:00Z", URL: "https://example.invalid/2"},
	}
	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, Options{WindowDays: 3, DetailDir: dir})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	lane := laneByID(t, rep, "aws-h100/training")
	if lane.Status != StatusInProgress {
		t.Errorf("status = %q, want %q", lane.Status, StatusInProgress)
	}
	if lane.LastRun == nil || lane.LastRun.ID != "2" {
		t.Errorf("lastRun = %+v, want the active run", lane.LastRun)
	}
}

// The table groups by status — passing, then failing, then silent, then
// running, then not enrolled — with lanes sorted by ID inside each group. A
// flat alphabetical list answered "where is lane X"; a reader arrives asking
// "what is broken".
func TestBuildReportGroupsLanesByStatus(t *testing.T) {
	runs := []Run{
		{DatabaseID: 1, DisplayTitle: "UAT aws-h100 training @ main #900-1-aws-h100-1",
			HeadBranch: "main", Event: "workflow_dispatch", Conclusion: "failure", Status: "completed",
			CreatedAt: "2026-12-02T04:00:00Z", URL: "https://example.invalid/1"},
		{DatabaseID: 2, DisplayTitle: "UAT gcp-h100 training @ main #900-1-gcp-h100-1",
			HeadBranch: "main", Event: "workflow_dispatch", Conclusion: "success", Status: "completed",
			CreatedAt: "2026-12-02T04:00:00Z", URL: "https://example.invalid/2"},
		// aws-h100/inference gets no run at all, so it lands in no-run.
	}
	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, Options{WindowDays: 3})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}

	got := make([]string, 0, len(rep.Lanes))
	for _, l := range rep.Lanes {
		got = append(got, l.Status+" "+l.ID)
	}
	want := []string{
		"pass gcp-h100/training",
		"fail aws-h100/training",
		"no-run aws-h100/inference",
		"opted-out aws-gb300-1",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d lanes %v, want %d", len(got), got, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("row %d = %q, want %q (full order: %v)", i, got[i], want[i], got)
		}
	}
}

// --days named the window but filtered nothing, so a wider run list silently
// widened the report: a success from outside the window could keep a lane
// green after it went silent. The tool trims rather than trusting the caller.
func TestBuildReportDropsRunsOutsideTheWindow(t *testing.T) {
	runs := []Run{
		// 10 days old, and green — would have masked the silence.
		{DatabaseID: 1, DisplayTitle: "UAT aws-h100 training @ main #900-1-aws-h100-1",
			HeadBranch: "main", Event: "workflow_dispatch", Conclusion: "success", Status: "completed",
			CreatedAt: "2026-11-22T04:00:00Z", URL: "https://example.invalid/1"},
	}
	opts := Options{WindowDays: 3, GeneratedAt: "2026-12-02T10:00:00Z"}
	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, opts)
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	lane := laneByID(t, rep, "aws-h100/training")
	if lane.Status != StatusNoRun {
		t.Errorf("status = %q, want %q — an out-of-window success must not count", lane.Status, StatusNoRun)
	}
	if rep.Excluded.Stale != 1 {
		t.Errorf("excluded.stale = %d, want 1", rep.Excluded.Stale)
	}
}

// A run inside the window is kept, so the filter cannot be satisfied by
// dropping everything.
func TestBuildReportKeepsRunsInsideTheWindow(t *testing.T) {
	runs := []Run{{
		DatabaseID: 2, DisplayTitle: "UAT aws-h100 training @ main #900-1-aws-h100-1",
		HeadBranch: "main", Event: "workflow_dispatch", Conclusion: "success", Status: "completed",
		// From the most recent batch, so this isolates the window filter
		// rather than also tripping the staleness rule.
		CreatedAt: "2026-12-02T04:05:00Z", URL: "https://example.invalid/2",
	}}
	opts := Options{WindowDays: 3, GeneratedAt: "2026-12-02T10:00:00Z"}
	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, opts)
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	if got := laneByID(t, rep, "aws-h100/training").Status; got != StatusPass {
		t.Errorf("status = %q, want %q", got, StatusPass)
	}
	if rep.Excluded.Stale != 0 {
		t.Errorf("excluded.stale = %d, want 0", rep.Excluded.Stale)
	}
}

// writeDetail writes a per-run detail fixture into dir, as the workflow's
// collection step does.
func writeDetail(t *testing.T, dir string, runID int64, d Detail) {
	t.Helper()
	data, err := json.Marshal(d)
	if err != nil {
		t.Fatalf("marshal detail for %d: %v", runID, err)
	}
	path := filepath.Join(dir, strconv.FormatInt(runID, 10)+".json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write detail for %d: %v", runID, err)
	}
}

// nightlyRun builds a qualifying nightly cell for aws-h100/training.
func nightlyRun(id int64, conclusion, createdAt string) Run {
	return Run{
		DatabaseID:   id,
		DisplayTitle: "UAT aws-h100 training @ main #900-1-aws-h100-1",
		HeadBranch:   mainBranch,
		Event:        requiredEvent,
		Conclusion:   conclusion,
		Status:       "completed",
		CreatedAt:    createdAt,
		URL:          "https://example.invalid/" + strconv.FormatInt(id, 10),
	}
}

func TestLastExpectedBatch(t *testing.T) {
	tests := []struct {
		name        string
		generatedAt string
		want        string
	}{
		{
			// The workflow_run trigger fires as the batch finishes, hours
			// after 04:00; the batch it is reporting on is today's.
			name:        "after the batch hour, today's batch",
			generatedAt: "2026-12-02T10:00:00Z",
			want:        "2026-12-02T04:00:00Z",
		},
		{
			// Before 04:00 the night has not come round yet, so the most
			// recent batch due is yesterday's.
			name:        "before the batch hour, yesterday's batch",
			generatedAt: "2026-12-02T01:30:00Z",
			want:        "2026-12-01T04:00:00Z",
		},
		{
			name:        "exactly the batch hour counts as due",
			generatedAt: "2026-12-02T04:00:00Z",
			want:        "2026-12-02T04:00:00Z",
		},
		{
			// A non-UTC offset must be normalized, not read as wall clock:
			// 23:30-07:00 is already 06:30Z on the 3rd.
			name:        "offset timestamps are normalized to UTC",
			generatedAt: "2026-12-02T23:30:00-07:00",
			want:        "2026-12-03T04:00:00Z",
		},
		{
			// No timestamp means no "now", so nothing can be judged stale.
			name:        "no timestamp yields the zero time",
			generatedAt: "",
			want:        "",
		},
		{
			name:        "unparseable timestamp yields the zero time",
			generatedAt: "last tuesday",
			want:        "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := lastExpectedBatch(tt.generatedAt)
			if tt.want == "" {
				if !got.IsZero() {
					t.Errorf("lastExpectedBatch(%q) = %v, want the zero time", tt.generatedAt, got)
				}
				return
			}
			if got.Format(time.RFC3339) != tt.want {
				t.Errorf("lastExpectedBatch(%q) = %v, want %s", tt.generatedAt, got, tt.want)
			}
		})
	}
}

// THE false all-clear. A lane whose newest run is two days old held that
// success under today's date, so the page said `pass` and the digest said
// "all N lanes green" — on exactly the night the 11:00 backstop exists to
// report. Status must follow the most recent batch that was DUE, not merely
// the newest run inside the window.
func TestBuildReportStaleSuccessDoesNotKeepALaneGreen(t *testing.T) {
	runs := []Run{nightlyRun(1, ConclusionSuccess, "2026-11-30T04:10:00Z")}
	opts := Options{WindowDays: 3, GeneratedAt: "2026-12-02T10:00:00Z"}

	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, opts)
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	lane := laneByID(t, rep, "aws-h100/training")
	if lane.Status != StatusNoRun {
		t.Errorf("status = %q, want %q — a two-day-old success is not tonight's result",
			lane.Status, StatusNoRun)
	}
	if rep.Summary.Pass != 0 {
		t.Errorf("summary.pass = %d, want 0; the digest would read \"all lanes green\"", rep.Summary.Pass)
	}
	// The stale run is still linked: the reader needs to know what the lane
	// last did and when it stopped, which is the whole triage lead.
	if lane.LastRun == nil || lane.LastRun.ID != "1" {
		t.Errorf("lastRun = %+v, want the stale run still linked", lane.LastRun)
	}
	if !strings.Contains(lane.Detail, "no run since") {
		t.Errorf("detail = %q, want it to say the lane missed the batch", lane.Detail)
	}
	// The window tallies still describe the window, so "it passed twice in
	// three days, then went quiet" remains readable.
	if lane.Passed != 1 || lane.Completed != 1 {
		t.Errorf("window = %d/%d, want 1/1 — staleness changes the status, not the tallies",
			lane.Passed, lane.Completed)
	}
}

// The mirror of the above: a result from the most recent batch is current,
// so the staleness rule cannot be satisfied by calling everything stale.
func TestBuildReportResultFromTheLatestBatchIsCurrent(t *testing.T) {
	runs := []Run{nightlyRun(1, ConclusionSuccess, "2026-12-02T04:10:00Z")}
	opts := Options{WindowDays: 3, GeneratedAt: "2026-12-02T10:00:00Z"}

	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, opts)
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	if got := laneByID(t, rep, "aws-h100/training").Status; got != StatusPass {
		t.Errorf("status = %q, want %q", got, StatusPass)
	}
}

// A job that exceeds its timeout-minutes ends as ConclusionCancelled, and
// uat-nightly-batch.yaml scores that cell as failed. Dropping every cancel as
// a supersede let a lane whose cells time out every night hold an older
// success, then fall to no-run "canceled or superseded" — never to `fail`.
func TestBuildReportCancelledAfterAJobStartedIsAFailure(t *testing.T) {
	dir := t.TempDir()
	writeDetail(t, dir, 2, Detail{Jobs: []Job{{
		Name:       "aws (training)",
		Conclusion: ConclusionCancelled,
		DatabaseID: 777,
		StartedAt:  "2026-12-02T04:12:00Z",
		Steps:      []Step{{Name: "UAT - train", Conclusion: ConclusionCancelled}},
	}}})

	runs := []Run{
		nightlyRun(1, ConclusionSuccess, "2026-12-01T04:10:00Z"),
		nightlyRun(2, ConclusionCancelled, "2026-12-02T04:10:00Z"),
	}
	opts := Options{WindowDays: 3, GeneratedAt: "2026-12-02T10:00:00Z", DetailDir: dir}

	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, opts)
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	lane := laneByID(t, rep, "aws-h100/training")
	if lane.Status != StatusFail {
		t.Fatalf("status = %q, want %q — a cancel that killed a running job is a failure",
			lane.Status, StatusFail)
	}
	if lane.LastRun == nil || lane.LastRun.ID != "2" {
		t.Errorf("lastRun = %+v, want the cancelled run, not the older success", lane.LastRun)
	}
	if !strings.Contains(lane.Detail, "canceled after a job had started") {
		t.Errorf("detail = %q, want it to name the started-then-cancelled cause", lane.Detail)
	}
	if lane.Completed != 2 || lane.Passed != 1 {
		t.Errorf("window = %d/%d, want 1/2 — the cancel counts as a completed run",
			lane.Passed, lane.Completed)
	}
}

// The other half of the same rule: the reservation lease drops queued
// contenders routinely, and scoring those as failures would invent red lanes
// out of normal scheduling. No job started, so the run says nothing.
func TestBuildReportCancelledBeforeAnyJobStartedIsNotAResult(t *testing.T) {
	dir := t.TempDir()
	writeDetail(t, dir, 2, Detail{Jobs: []Job{{
		Name:       "aws (training)",
		Conclusion: ConclusionCancelled,
		DatabaseID: 778,
		StartedAt:  "", // never began
	}}})

	runs := []Run{
		nightlyRun(1, ConclusionSuccess, "2026-12-02T04:10:00Z"),
		nightlyRun(2, ConclusionCancelled, "2026-12-02T05:10:00Z"),
	}
	opts := Options{WindowDays: 3, GeneratedAt: "2026-12-02T10:00:00Z", DetailDir: dir}

	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, opts)
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	lane := laneByID(t, rep, "aws-h100/training")
	if lane.Status != StatusPass {
		t.Errorf("status = %q, want %q — a supersede must not mask the real result",
			lane.Status, StatusPass)
	}
	if lane.Completed != 1 {
		t.Errorf("completed = %d, want 1 — the supersede is not a completed run", lane.Completed)
	}
}

// headBranch is not provenance on its own: a fork whose default branch is
// called main reports headBranch "main" on a pull_request run, so without the
// event check an approved fork PR could set a lane's status and put its own
// step names onto the page and the pinned issue.
func TestBuildReportRejectsRunsFromOtherEvents(t *testing.T) {
	forkPR := nightlyRun(1, ConclusionSuccess, "2026-12-02T04:10:00Z")
	forkPR.Event = "pull_request"

	rep, _, err := BuildReport(mustRegistry(t), []Run{forkPR}, &Notes{},
		Options{WindowDays: 3, GeneratedAt: "2026-12-02T10:00:00Z"})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	if got := laneByID(t, rep, "aws-h100/training").Status; got != StatusNoRun {
		t.Errorf("status = %q, want %q — a pull_request run must not establish a lane", got, StatusNoRun)
	}
	if rep.Excluded.OffEvent != 1 {
		t.Errorf("excluded.offEvent = %d, want 1", rep.Excluded.OffEvent)
	}
}

// sort.Slice is not stable and two cells of one reservation can share a
// createdAt, so the tie-break must be deterministic — and must not depend on
// the order the run list happened to arrive in.
func TestBuildReportBreaksCreatedAtTiesOnRunID(t *testing.T) {
	const same = "2026-12-02T04:10:00Z"
	lower := nightlyRun(10, ConclusionFailure, same)
	higher := nightlyRun(11, ConclusionSuccess, same)

	for _, tt := range []struct {
		name string
		runs []Run
	}{
		{"lower ID first", []Run{lower, higher}},
		{"higher ID first", []Run{higher, lower}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rep, _, err := BuildReport(mustRegistry(t), tt.runs, &Notes{},
				Options{WindowDays: 3, GeneratedAt: "2026-12-02T10:00:00Z"})
			if err != nil {
				t.Fatalf("BuildReport: %v", err)
			}
			lane := laneByID(t, rep, "aws-h100/training")
			if lane.LastRun == nil || lane.LastRun.ID != "11" {
				t.Fatalf("lastRun = %+v, want run 11 (the higher ID) regardless of input order", lane.LastRun)
			}
			if lane.Status != StatusPass {
				t.Errorf("status = %q, want %q", lane.Status, StatusPass)
			}
		})
	}
}

// startup_failure is a result like any other unsuccessful conclusion: the run
// never produced evidence, but it certainly did not pass.
func TestBuildReportCountsStartupFailureAsFailure(t *testing.T) {
	runs := []Run{nightlyRun(1, ConclusionStartupFailure, "2026-12-02T04:10:00Z")}
	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{},
		Options{WindowDays: 3, GeneratedAt: "2026-12-02T10:00:00Z", DetailDir: t.TempDir()})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	lane := laneByID(t, rep, "aws-h100/training")
	if lane.Status != StatusFail {
		t.Errorf("status = %q, want %q", lane.Status, StatusFail)
	}
	if lane.Detail != ConclusionStartupFailure {
		t.Errorf("detail = %q, want the bare conclusion when no job detail exists", lane.Detail)
	}
}

// An in-progress lane must link the RUNNING run, not whichever run happened
// to sort first — the link is there so a reader can go watch it.
func TestBuildReportInProgressLinksTheActiveRun(t *testing.T) {
	superseded := nightlyRun(1, ConclusionCancelled, "2026-12-02T05:00:00Z")
	active := nightlyRun(2, "", "2026-12-02T04:10:00Z")
	active.Status = "in_progress"

	dir := t.TempDir()
	writeDetail(t, dir, 1, Detail{Jobs: []Job{{Conclusion: ConclusionCancelled, DatabaseID: 9}}})

	rep, _, err := BuildReport(mustRegistry(t), []Run{superseded, active}, &Notes{},
		Options{WindowDays: 3, GeneratedAt: "2026-12-02T10:00:00Z", DetailDir: dir})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	lane := laneByID(t, rep, "aws-h100/training")
	if lane.Status != StatusInProgress {
		t.Fatalf("status = %q, want %q", lane.Status, StatusInProgress)
	}
	// Run 1 is newer by createdAt; the active run is what must be linked.
	if lane.LastRun == nil || lane.LastRun.ID != "2" {
		t.Errorf("lastRun = %+v, want the active run 2, not the newer superseded run 1", lane.LastRun)
	}
}

// The opt-out row states only what the registry knows. aws-h100-dev-1 holds the
// daytime slot, so asserting "bring-up mode" printed a falsehood on that row
// every day.
func TestBuildReportOptOutDetailClaimsNoReason(t *testing.T) {
	rep, _, err := BuildReport(mustRegistry(t), nil, &Notes{}, Options{WindowDays: 3})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	detail := laneByID(t, rep, "aws-gb300-1").Detail
	if strings.Contains(strings.ToLower(detail), "bring-up") {
		t.Errorf("detail = %q, must not assert a reason the registry does not record", detail)
	}
	if !strings.Contains(detail, "nightly-intents: []") {
		t.Errorf("detail = %q, want it to name the registry field it came from", detail)
	}
}

// An unreadable cancellation must not let an older success stand.
//
// The collection step is best-effort: it warns and moves on when the jobs API
// refuses a run, so an absent detail file is "nobody looked", not "no job
// started". Reading absence as a proven supersede let the lane keep the
// earlier success — and when both runs are from the SAME night, the freshness
// rule cannot catch it, because the success is current.
func TestBuildReportUnreadableCancelBlocksAnOlderSuccess(t *testing.T) {
	runs := []Run{
		nightlyRun(1, ConclusionSuccess, "2026-12-02T04:10:00Z"),
		// Newer, canceled, and NO detail file written for it.
		nightlyRun(2, ConclusionCancelled, "2026-12-02T05:10:00Z"),
	}
	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{},
		Options{WindowDays: 3, GeneratedAt: "2026-12-02T10:00:00Z", DetailDir: t.TempDir()})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	lane := laneByID(t, rep, "aws-h100/training")
	if lane.Status == StatusPass {
		t.Fatalf("status = %q: an unreadable cancellation was read as a proven supersede", lane.Status)
	}
	if lane.Status != StatusNoRun {
		t.Errorf("status = %q, want %q", lane.Status, StatusNoRun)
	}
	if !strings.Contains(lane.Detail, "could not be read") {
		t.Errorf("detail = %q, want it to say the jobs were unreadable", lane.Detail)
	}
	if lane.LastRun == nil || lane.LastRun.ID != "2" {
		t.Errorf("lastRun = %+v, want the cancelled run", lane.LastRun)
	}
	if rep.Summary.Pass != 0 {
		t.Errorf("summary.pass = %d, want 0", rep.Summary.Pass)
	}
}

// The mirror: once the detail IS collected and shows no job started, the
// cancel is a proven supersede and the older success stands. Without this the
// fix above could be satisfied by blocking on every cancel.
func TestBuildReportReadableSupersedeStillLetsSuccessStand(t *testing.T) {
	dir := t.TempDir()
	writeDetail(t, dir, 2, Detail{Jobs: []Job{{
		Conclusion: ConclusionCancelled, DatabaseID: 22, StartedAt: "",
	}}})
	runs := []Run{
		nightlyRun(1, ConclusionSuccess, "2026-12-02T04:10:00Z"),
		nightlyRun(2, ConclusionCancelled, "2026-12-02T05:10:00Z"),
	}
	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{},
		Options{WindowDays: 3, GeneratedAt: "2026-12-02T10:00:00Z", DetailDir: dir})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	if got := laneByID(t, rep, "aws-h100/training").Status; got != StatusPass {
		t.Errorf("status = %q, want %q", got, StatusPass)
	}
}

// Active runs obey the same nightly cutoff as results.
//
// Applying the rule to results only produced two contradictions: a lane
// running RIGHT NOW reported "no run since the batch was due", and a run
// abandoned mid-flight yesterday reported "in progress" indefinitely. A
// manual render during the batch reaches the first case every time.
func TestBuildReportAppliesTheNightlyCutoffToActiveRuns(t *testing.T) {
	active := func(id int64, createdAt string) Run {
		r := nightlyRun(id, "", createdAt)
		r.Status = "in_progress"
		return r
	}
	tests := []struct {
		name       string
		runs       []Run
		wantStatus string
		wantDetail string
	}{
		{
			// Tonight's run is in flight; yesterday's success is stale. The
			// lane is working, so it must not read as having stopped.
			name:       "tonight's active run outranks a stale result",
			runs:       []Run{nightlyRun(1, ConclusionSuccess, "2026-12-01T04:10:00Z"), active(2, "2026-12-02T04:10:00Z")},
			wantStatus: StatusInProgress,
			wantDetail: "run in progress",
		},
		{
			// Started before the last batch was due and still unfinished:
			// that is a stuck run, not a working lane.
			name:       "an active run from before the batch is not in progress",
			runs:       []Run{active(3, "2026-12-01T04:10:00Z")},
			wantStatus: StatusNoRun,
			wantDetail: "has not finished",
		},
		{
			// Tonight's result still beats tonight's later active run:
			// a result is a result.
			name:       "a current result outranks a current active run",
			runs:       []Run{nightlyRun(4, ConclusionSuccess, "2026-12-02T04:10:00Z"), active(5, "2026-12-02T06:00:00Z")},
			wantStatus: StatusPass,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rep, _, err := BuildReport(mustRegistry(t), tt.runs, &Notes{},
				Options{WindowDays: 3, GeneratedAt: "2026-12-02T10:00:00Z", DetailDir: t.TempDir()})
			if err != nil {
				t.Fatalf("BuildReport: %v", err)
			}
			lane := laneByID(t, rep, "aws-h100/training")
			if lane.Status != tt.wantStatus {
				t.Errorf("status = %q, want %q (detail %q)", lane.Status, tt.wantStatus, lane.Detail)
			}
			if tt.wantDetail != "" && !strings.Contains(lane.Detail, tt.wantDetail) {
				t.Errorf("detail = %q, want it to contain %q", lane.Detail, tt.wantDetail)
			}
		})
	}
}
