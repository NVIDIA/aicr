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
)

// fixture lays out a minimal input tree and returns its directory.
func fixture(t *testing.T, runsJSON, notesYAML string) string {
	t.Helper()
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	write("reservations.yaml", testRegistry)
	write("runs.json", runsJSON)
	write("lane-notes.yaml", notesYAML)
	return dir
}

func TestRunWritesEveryOutput(t *testing.T) {
	dir := fixture(t, `[
	  {"databaseId": 1, "displayTitle": "UAT aws-h100 training @ main #900-1-aws-h100-1", "headBranch": "main", "event": "workflow_dispatch",
	   "conclusion": "success", "status": "completed",
	   "createdAt": "2026-12-02T04:10:00Z", "url": "https://example.invalid/1"},
	  {"databaseId": 2, "displayTitle": "UAT gcp-h100 training @ main #900-1-gcp-h100-1", "headBranch": "main", "event": "workflow_dispatch",
	   "conclusion": "failure", "status": "completed",
	   "createdAt": "2026-12-02T04:20:00Z", "url": "https://example.invalid/2"}
	]`, "notes:\n  - lane: gcp-h100/training\n    note: \"tracked in #1234\"\n")

	md := filepath.Join(dir, "out", "uat-status.md")
	js := filepath.Join(dir, "out", "uat-status.json")
	slack := filepath.Join(dir, "out", "slack.json")
	state := filepath.Join(dir, "out", "uat-state.json")

	err := run(
		filepath.Join(dir, "reservations.yaml"),
		filepath.Join(dir, "lane-notes.yaml"),
		filepath.Join(dir, "runs.json"),
		outputPaths{markdown: md, json: js, state: state, slack: slack,
			pageURL: "https://example.invalid/page"},
		Options{Repo: "NVIDIA/aicr", WindowDays: 3, GeneratedAt: "2026-12-02T10:00:00Z"},
	)
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	// The out/ parent did not exist: run must create it rather than fail.
	page, err := os.ReadFile(md) //nolint:gosec // test-local path
	if err != nil {
		t.Fatalf("read page: %v", err)
	}
	// The note is quoted in the fixture on purpose: an unquoted "#1234" is a
	// YAML comment, and the issue reference would vanish silently.
	for _, want := range []string{"aws-h100/training", "gcp-h100/training", "tracked in #1234"} {
		if !strings.Contains(string(page), want) {
			t.Errorf("page is missing %q", want)
		}
	}

	raw, err := os.ReadFile(js) //nolint:gosec // test-local path
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	var rep Report
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatalf("report is not valid JSON: %v", err)
	}
	if rep.Summary.Pass != 1 || rep.Summary.Fail != 1 {
		t.Errorf("summary = %+v, want 1 pass and 1 fail", rep.Summary)
	}

	if _, err := os.Stat(slack); err != nil {
		t.Errorf("Slack payload was not written: %v", err)
	}
	if _, err := os.Stat(state); err != nil {
		t.Errorf("state projection was not written: %v", err)
	}
}

// Omitting --slack-out must write no payload, so a run can render the page
// without producing something that looks postable.
func TestRunSkipsSlackPayloadWhenUnset(t *testing.T) {
	dir := fixture(t, "[]", "notes: []\n")
	out := filepath.Join(dir, "out")
	if err := run(
		filepath.Join(dir, "reservations.yaml"),
		filepath.Join(dir, "lane-notes.yaml"),
		filepath.Join(dir, "runs.json"),
		outputPaths{markdown: filepath.Join(out, "uat-status.md"),
			json: filepath.Join(out, "uat-status.json")},
		Options{Repo: "NVIDIA/aicr", WindowDays: 3},
	); err != nil {
		t.Fatalf("run: %v", err)
	}
	entries, err := os.ReadDir(out)
	if err != nil {
		t.Fatalf("read out dir: %v", err)
	}
	if len(entries) != 2 {
		t.Errorf("wrote %d files, want only the page and the report", len(entries))
	}
}

// A note naming a lane the registry does not have must fail the whole run,
// not just that row — it is the signal that the registry moved and the notes
// did not.
func TestRunFailsOnAStaleLaneNote(t *testing.T) {
	dir := fixture(t, "[]", "notes:\n  - lane: retired-lane/training\n    note: stale\n")
	err := run(
		filepath.Join(dir, "reservations.yaml"),
		filepath.Join(dir, "lane-notes.yaml"),
		filepath.Join(dir, "runs.json"),
		outputPaths{markdown: filepath.Join(dir, "out", "uat-status.md"),
			json: filepath.Join(dir, "out", "uat-status.json")},
		Options{Repo: "NVIDIA/aicr", WindowDays: 3},
	)
	if err == nil {
		t.Fatal("expected an error for the stale note, got none")
	}
	if !strings.Contains(err.Error(), "retired-lane/training") {
		t.Errorf("error = %v, want it to name the stale lane", err)
	}
}

// Rendering twice from the same inputs must produce identical bytes, which is
// what lets the publish step skip an unchanged day instead of committing noise.
func TestRunIsDeterministic(t *testing.T) {
	dir := fixture(t, `[
	  {"databaseId": 1, "displayTitle": "UAT aws-h100 training @ main #900-1-aws-h100-1", "headBranch": "main", "event": "workflow_dispatch",
	   "conclusion": "success", "status": "completed",
	   "createdAt": "2026-12-02T04:10:00Z", "url": "https://example.invalid/1"}
	]`, "notes: []\n")

	render := func(n string) string {
		md := filepath.Join(dir, n, "uat-status.md")
		if err := run(
			filepath.Join(dir, "reservations.yaml"),
			filepath.Join(dir, "lane-notes.yaml"),
			filepath.Join(dir, "runs.json"),
			outputPaths{markdown: md, json: filepath.Join(dir, n, "uat-status.json")},
			Options{Repo: "NVIDIA/aicr", WindowDays: 3},
		); err != nil {
			t.Fatalf("run: %v", err)
		}
		body, err := os.ReadFile(md) //nolint:gosec // test-local path
		if err != nil {
			t.Fatalf("read page: %v", err)
		}
		return string(body)
	}
	if a, b := render("a"), render("b"); a != b {
		t.Error("two renders of the same inputs differ; the page is not reproducible")
	}
}

func TestRunRejectsAMissingRegistry(t *testing.T) {
	dir := fixture(t, "[]", "notes: []\n")
	if err := run(
		filepath.Join(dir, "absent.yaml"),
		filepath.Join(dir, "lane-notes.yaml"),
		filepath.Join(dir, "runs.json"),
		outputPaths{markdown: filepath.Join(dir, "out", "uat-status.md"),
			json: filepath.Join(dir, "out", "uat-status.json")},
		Options{Repo: "NVIDIA/aicr", WindowDays: 3},
	); err == nil {
		t.Error("expected an error for a missing registry, got none")
	}
}

// --days under 1 names a window that cannot describe anything. The guard used
// to live in main() where no test could reach it, so deleting it failed
// nothing; run() enforces it now.
func TestRunRejectsAnEmptyWindow(t *testing.T) {
	for _, days := range []int{0, -1} {
		dir := fixture(t, "[]", "notes: []\n")
		err := run(
			filepath.Join(dir, "reservations.yaml"),
			filepath.Join(dir, "lane-notes.yaml"),
			filepath.Join(dir, "runs.json"),
			outputPaths{markdown: filepath.Join(dir, "out", "uat-status.md")},
			Options{Repo: "NVIDIA/aicr", WindowDays: days},
		)
		if err == nil {
			t.Errorf("--days %d was accepted; expected an error", days)
			continue
		}
		if !strings.Contains(err.Error(), "--days") {
			t.Errorf("error = %v, want it to name the flag", err)
		}
		// Nothing may be written: a rejected invocation that still produced a
		// page would publish a report built on a nonsense window.
		if _, statErr := os.Stat(filepath.Join(dir, "out")); statErr == nil {
			t.Errorf("--days %d wrote output despite being rejected", days)
		}
	}
}
