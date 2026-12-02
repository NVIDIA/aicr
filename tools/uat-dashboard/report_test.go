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
	"strings"
	"testing"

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
		{"main training", "UAT aws-h100 training @ main", ParsedTitle{"aws-h100", "training", "main"}, true},
		{"with dispatch key", "UAT gcp-h100 inference @ main #abc-3", ParsedTitle{"gcp-h100", "inference", "main"}, true},
		{"release cell", "UAT aws-h100 training @ v1.3.0", ParsedTitle{"aws-h100", "training", "v1.3.0"}, true},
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
		{DatabaseID: 1, DisplayTitle: "UAT aws-h100 training @ main", Conclusion: "failure",
			CreatedAt: "2026-12-01T04:10:00Z", URL: "https://example.invalid/1"},
		// Newer, and green: a lane fixed last night must read green now.
		{DatabaseID: 2, DisplayTitle: "UAT aws-h100 training @ main", Conclusion: "success",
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

// An in-progress run must not be read as a result in either direction.
func TestBuildReportInProgressRunIsNotAResult(t *testing.T) {
	runs := []Run{{
		DatabaseID: 7, DisplayTitle: "UAT gcp-h100 training @ main",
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
		DatabaseID: 9, DisplayTitle: "UAT aws-h100 training @ v1.3.0", Conclusion: "failure",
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
		DatabaseID: 11, DisplayTitle: "UAT aws-h100 @ main", Conclusion: "success",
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
		DatabaseID: 42, DisplayTitle: "UAT aws-h100 training @ main", Conclusion: "failure",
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
		DatabaseID: 99, DisplayTitle: "UAT aws-h100 training @ main", Conclusion: "failure",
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

// A canceled run says nothing about lane health: the nightly batch and the
// uat-run lease both cancel superseded runs as a matter of course. Scoring
// one as a failure would invent red lanes out of normal scheduling.
func TestBuildReportIgnoresCanceledRuns(t *testing.T) {
	runs := []Run{
		{DatabaseID: 1, DisplayTitle: "UAT aws-h100 training @ main", Conclusion: "success",
			CreatedAt: "2026-12-01T04:10:00Z", URL: "https://example.invalid/1"},
		{DatabaseID: 2, DisplayTitle: "UAT aws-h100 training @ main", Conclusion: "cancelled",
			CreatedAt: "2026-12-02T04:10:00Z", URL: "https://example.invalid/2"},
	}
	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, Options{WindowDays: 3})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	lane := laneByID(t, rep, "aws-h100/training")
	if lane.Status != StatusPass {
		t.Errorf("status = %q, want %q (the canceled run must not set it)", lane.Status, StatusPass)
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
		DatabaseID: 3, DisplayTitle: "UAT aws-h100 training @ main", Conclusion: "timed_out",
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

// A reservation in bring-up is still dispatched by hand, and that is exactly
// when someone wants to know how it last went — without the run setting a
// nightly status the lane is not enrolled for.
func TestBuildReportShowsManualRunsOnOptedOutLane(t *testing.T) {
	runs := []Run{{
		DatabaseID: 5, DisplayTitle: "UAT aws-gb300-1 training @ main", Conclusion: "failure",
		CreatedAt: "2026-12-02T04:10:00Z", URL: "https://example.invalid/5",
	}}
	rep, _, err := BuildReport(mustRegistry(t), runs, &Notes{}, Options{WindowDays: 3})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	lane := laneByID(t, rep, "aws-gb300-1")
	if lane.Status != StatusOptedOut {
		t.Errorf("status = %q, want %q (a manual run must not change it)", lane.Status, StatusOptedOut)
	}
	if lane.LastRun == nil || lane.LastRun.ID != "5" {
		t.Errorf("lastRun = %+v, want the manual run surfaced", lane.LastRun)
	}
	if !strings.Contains(lane.Detail, "last manual run failure") {
		t.Errorf("detail = %q, want it to mention the manual run", lane.Detail)
	}
}
