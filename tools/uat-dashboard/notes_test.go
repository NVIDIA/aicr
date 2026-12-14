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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aicr.run/pkg/uatbroker"
)

func TestParseNotes(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr string
	}{
		{"valid", "notes:\n  - lane: aws-h100/training\n    note: known flake, #1234\n", ""},
		{"empty list", "notes: []\n", ""},
		{"empty document", "", ""},
		{"missing lane", "notes:\n  - note: orphan\n", "empty lane"},
		{"empty note", "notes:\n  - lane: aws-h100/training\n    note: \"  \"\n", "is empty"},
		{"duplicate lane", "notes:\n  - lane: a/training\n    note: one\n  - lane: a/training\n    note: two\n", "duplicate"},
		{"pipe would forge a column", "notes:\n  - lane: a/training\n    note: broken | see here\n", "single line"},
		{"unknown field", "notes:\n  - lane: a/training\n    note: x\n    owner: me\n", "parse lane notes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseNotes([]byte(tt.body))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected an error containing %q, got none", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %v, want it to mention %q", err, tt.wantErr)
			}
		})
	}
}

// A note for a lane that no longer exists must fail the build. A lenient
// match would leave the note annotating nothing, silently, which is exactly
// how this file would rot after a reservation is renamed or retired.
func TestNotesValidateRejectsUnknownLane(t *testing.T) {
	n := &Notes{Notes: []LaneNote{
		{Lane: "aws-h100/training", Note: "fine"},
		{Lane: "retired-lane/training", Note: "stale"},
	}}
	err := n.Validate(map[string]bool{"aws-h100/training": true})
	if err == nil {
		t.Fatal("expected an error for the retired lane, got none")
	}
	if !strings.Contains(err.Error(), "retired-lane/training") {
		t.Errorf("error = %v, want it to name the unknown lane", err)
	}
}

func TestNotesValidateAcceptsOptedOutReservationKey(t *testing.T) {
	// An opted-out lane keys on the bare reservation name (no intent).
	n := &Notes{Notes: []LaneNote{{Lane: "aws-gb300-1", Note: "bring-up"}}}
	if err := n.Validate(map[string]bool{"aws-gb300-1": true}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// The committed lane-notes.yaml must parse, or the dashboard build fails on
// every run until someone fixes it.
func TestCommittedLaneNotesParse(t *testing.T) {
	notes, err := LoadNotes("../../infra/uat/lane-notes.yaml")
	if err != nil {
		t.Fatalf("committed lane-notes.yaml does not parse: %v", err)
	}
	if notes == nil {
		t.Fatal("LoadNotes returned nil notes with no error")
	}
}

// A note file that is not there must not be a deployment prerequisite.
func TestLoadNotesMissingFileIsNotAnError(t *testing.T) {
	notes, err := LoadNotes(t.TempDir() + "/absent.yaml")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(notes.Notes) != 0 {
		t.Errorf("got %d notes from a missing file, want 0", len(notes.Notes))
	}
}

// The committed lane-notes.yaml must validate against the committed
// reservations.yaml — HERE, at merge time, not at 04:00 in the scheduled
// render.
//
// Validate() only runs inside BuildReport, so a note naming a lane the
// registry does not have used to merge green and then fail every subsequent
// run: branch, pinned issue and digest would all stop updating at once, with
// nothing pointing at the note that caused it. The trap is cheap to fall
// into — the file's own worked example uses a bare reservation name, which is
// a valid lane ID only while that reservation is opted out, so merely
// enrolling it in the nightly batch breaks the dashboard.
func TestCommittedLaneNotesValidateAgainstTheCommittedRegistry(t *testing.T) {
	notes, err := LoadNotes(filepath.Join("..", "..", "infra", "uat", "lane-notes.yaml"))
	if err != nil {
		t.Fatalf("load the committed lane notes: %v", err)
	}
	regBody, err := os.ReadFile(filepath.Join("..", "..", "infra", "uat", "reservations.yaml")) //nolint:gosec // repo-relative test fixture
	if err != nil {
		t.Fatalf("read the committed registry: %v", err)
	}
	reg, err := uatbroker.ParseRegistry(regBody)
	if err != nil {
		t.Fatalf("parse the committed registry: %v", err)
	}

	// The lane set exactly as BuildReport derives it, so this test cannot
	// pass against a lane vocabulary the report does not use.
	known := map[string]bool{}
	for i := range reg.Reservations {
		res := &reg.Reservations[i]
		intents := res.NightlyIntentsOrDefault()
		if len(intents) == 0 {
			known[res.Name] = true
			continue
		}
		for _, intent := range intents {
			known[laneID(res.Name, intent)] = true
		}
	}
	if len(known) == 0 {
		t.Fatal("the committed registry produced no lanes; this test would pass vacuously")
	}

	if err := notes.Validate(known); err != nil {
		t.Errorf("the committed lane-notes.yaml does not validate against the committed registry: %v\n"+
			"Merging this would break every scheduled dashboard render.", err)
	}
}
