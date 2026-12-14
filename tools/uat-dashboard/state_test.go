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
	"testing"
)

func stateJSON(t *testing.T, r Report) string {
	t.Helper()
	data, err := json.Marshal(State(r))
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}
	return string(data)
}

// The publish guard's whole job. Comparing the JSON report with only
// generatedAt/runUrl/commit removed did NOT work: lastRun and the
// passed/completed tallies move every night a lane merely runs, so the guard
// fired on every normal night and the workflow committed and re-notified the
// pinned issue daily — the ping that teaches a channel to mute a dashboard.
func TestStateIgnoresRunChurn(t *testing.T) {
	yesterday := Report{Lanes: []Lane{{
		ID: "aws-h100/training", Status: StatusPass,
		LastRun:   &RunRef{ID: "1", URL: "https://example.invalid/1", CreatedAt: "2026-12-01T04:10:00Z"},
		Passed:    2,
		Completed: 2,
	}}}
	// Same verdict, one more green night: a new run, new tallies, nothing a
	// reader would call a change in lane health.
	tonight := Report{Lanes: []Lane{{
		ID: "aws-h100/training", Status: StatusPass,
		LastRun:   &RunRef{ID: "2", URL: "https://example.invalid/2", CreatedAt: "2026-12-02T04:10:00Z"},
		Passed:    3,
		Completed: 3,
	}}}

	if a, b := stateJSON(t, yesterday), stateJSON(t, tonight); a != b {
		t.Errorf("state changed on a night where nothing about lane health did:\n%s\n%s", a, b)
	}
}

// The mirror: the guard must not be satisfied by ignoring everything.
func TestStateTracksStatusBearingFields(t *testing.T) {
	base := Report{Lanes: []Lane{{ID: "aws-h100/training", Status: StatusPass}}}

	tests := []struct {
		name  string
		mutor func(*Lane)
	}{
		{"status", func(l *Lane) { l.Status = StatusFail }},
		{"detail", func(l *Lane) { l.Detail = "readiness gate did not converge" }},
		{"signal", func(l *Lane) { l.Signal = SignalProduct }},
		{"note", func(l *Lane) { l.Note = "tracked in #1234" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			changed := Report{Lanes: []Lane{base.Lanes[0]}}
			tt.mutor(&changed.Lanes[0])
			if stateJSON(t, base) == stateJSON(t, changed) {
				t.Errorf("a change to %s did not move the state; the guard would skip the publish", tt.name)
			}
		})
	}
}

// The state file is compared byte-for-byte against the published copy, so its
// ordering must not depend on the page's status grouping — otherwise one
// lane's status change reorders every row and the diff is unreadable.
func TestStateIsSortedByLaneID(t *testing.T) {
	r := Report{Lanes: []Lane{
		{ID: "gcp-h100/training", Status: StatusPass},
		{ID: "aws-h100/training", Status: StatusFail},
		{ID: "azure-h100/training", Status: StatusNoRun},
	}}
	got := State(r)
	want := []string{"aws-h100/training", "azure-h100/training", "gcp-h100/training"}
	for i, id := range want {
		if got[i].ID != id {
			t.Errorf("state[%d] = %q, want %q", i, got[i].ID, id)
		}
	}
}
