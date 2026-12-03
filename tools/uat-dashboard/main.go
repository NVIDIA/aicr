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

// Command uat-dashboard renders the committed nightly-UAT status page (#4159).
//
// It holds no credentials and performs no network or git I/O. The calling
// workflow runs `gh` and feeds it file paths — the same contract as
// uat-broker and drift-report — so the report is a pure function of its
// inputs and is unit-testable against fixtures.
//
// Inputs:
//
//	--registry     infra/uat/reservations.yaml (the authoritative lane set)
//	--notes        infra/uat/lane-notes.yaml (human annotations)
//	--runs         `gh run list --workflow uat-run.yaml --json ...` output
//	--details-dir  per-failing-run `<run-id>.json` job breakdowns
//
// Outputs: the Markdown page, the JSON report, and optionally a Slack
// webhook payload.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/uatbroker"
)

func main() {
	registry := flag.String("registry", "infra/uat/reservations.yaml", "reservation registry defining the lane set")
	notesPath := flag.String("notes", "infra/uat/lane-notes.yaml", "human lane annotations (optional; missing is fine)")
	runsPath := flag.String("runs", "uat-runs.json", "`gh run list --json` output for uat-run.yaml")
	detailsDir := flag.String("details-dir", "", "directory of per-run <run-id>.json job breakdowns (optional)")
	outMarkdown := flag.String("out-markdown", "uat-status.md", "Markdown dashboard to write")
	outJSON := flag.String("out-json", "uat-status.json", "machine-readable report to write")
	outState := flag.String("out-state", "", "status-bearing projection used as the publish change-detection guard (optional)")
	slackOut := flag.String("slack-out", "", "Slack webhook payload to write (optional)")
	pageURL := flag.String("page-url", "", "URL of the committed dashboard, linked from the Slack digest")
	repo := flag.String("repo", "NVIDIA/aicr", "repository the runs came from")
	windowDays := flag.Int("days", 3, "lookback window the runs file covers")
	generatedAt := flag.String("generated-at", "", "RFC3339 timestamp; omitted when empty for reproducible output")
	commit := flag.String("commit", "", "commit the report was generated from")
	runURL := flag.String("run-url", "", "workflow run URL to link from the page")
	flag.Parse()

	if flag.NArg() > 0 {
		slog.Error("uat-dashboard takes no positional arguments", "args", flag.Args())
		os.Exit(2)
	}
	opts := Options{
		Repo:        *repo,
		WindowDays:  *windowDays,
		GeneratedAt: *generatedAt,
		Commit:      *commit,
		RunURL:      *runURL,
		DetailDir:   *detailsDir,
	}
	paths := outputPaths{
		markdown: *outMarkdown,
		json:     *outJSON,
		state:    *outState,
		slack:    *slackOut,
		pageURL:  *pageURL,
	}
	if err := run(*registry, *notesPath, *runsPath, paths, opts); err != nil {
		slog.Error("uat-dashboard failed", "error", err)
		os.Exit(1)
	}
}

// outputPaths groups the artifacts a run may write. It is a struct rather
// than five more positional strings so a caller cannot transpose two of them.
type outputPaths struct {
	markdown string
	json     string
	state    string
	slack    string
	pageURL  string
}

// validateOptions rejects a window that cannot describe anything. It lives
// here rather than beside the flag parsing so a test can reach it: a guard
// only main() enforces is a guard no test can break.
func validateOptions(opts Options) error {
	if opts.WindowDays < 1 {
		return errors.New(errors.ErrCodeInvalidRequest,
			"--days must be at least 1, got "+strconv.Itoa(opts.WindowDays))
	}
	return nil
}

func run(registry, notesPath, runsPath string, out outputPaths, opts Options) error {
	if err := validateOptions(opts); err != nil {
		return err
	}
	reg, err := uatbroker.LoadRegistryFile(registry)
	if err != nil {
		return err
	}
	notes, err := LoadNotes(notesPath)
	if err != nil {
		return err
	}
	runs, err := LoadRuns(runsPath)
	if err != nil {
		return err
	}

	report, unparsed, err := BuildReport(reg, runs, notes, opts)
	if err != nil {
		return err
	}

	if out.markdown != "" {
		if werr := writeFile(out.markdown, []byte(RenderMarkdown(report, unparsed))); werr != nil {
			return werr
		}
	}
	if out.json != "" {
		data, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return errors.Wrap(errors.ErrCodeInternal, "encode UAT status report", err)
		}
		if err := writeFile(out.json, append(data, '\n')); err != nil {
			return err
		}
	}
	if out.state != "" {
		data, err := json.MarshalIndent(State(report), "", "  ")
		if err != nil {
			return errors.Wrap(errors.ErrCodeInternal, "encode UAT status state", err)
		}
		if err := writeFile(out.state, append(data, '\n')); err != nil {
			return err
		}
	}
	if out.slack != "" {
		payload, err := SlackPayload(report, out.pageURL)
		if err != nil {
			return err
		}
		if err := writeFile(out.slack, append(payload, '\n')); err != nil {
			return err
		}
	}

	// A one-line tally for the run log. Deliberately NOT parsed into workflow
	// outputs: every gate the workflow needs is already in the rendered
	// artifacts, and a shell-parsed summary line would couple the log format
	// to CI without any test holding the two together.
	fmt.Fprintf(os.Stdout, "lanes=%d pass=%d fail=%d no_run=%d in_progress=%d opted_out=%d unparsed=%d\n",
		report.Summary.Total, report.Summary.Pass, report.Summary.Fail,
		report.Summary.NoRun, report.Summary.InProgress, report.Summary.OptedOut,
		len(unparsed))
	return nil
}

func writeFile(path string, data []byte) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return errors.Wrap(errors.ErrCodeInternal, "mkdir parent of "+path, err)
		}
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "write "+path, err)
	}
	return nil
}
