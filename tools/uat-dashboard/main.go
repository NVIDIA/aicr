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
	if *windowDays < 1 {
		slog.Error("--days must be at least 1", "days", *windowDays)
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
	if err := run(*registry, *notesPath, *runsPath, *outMarkdown, *outJSON, *slackOut, *pageURL, opts); err != nil {
		slog.Error("uat-dashboard failed", "error", err)
		os.Exit(1)
	}
}

func run(registry, notesPath, runsPath, outMarkdown, outJSON, slackOut, pageURL string, opts Options) error {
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

	if werr := writeFile(outMarkdown, []byte(RenderMarkdown(report, unparsed))); werr != nil {
		return werr
	}
	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "encode UAT status report", err)
	}
	if err := writeFile(outJSON, append(data, '\n')); err != nil {
		return err
	}
	if slackOut != "" {
		payload, err := SlackPayload(report, pageURL)
		if err != nil {
			return err
		}
		if err := writeFile(slackOut, append(payload, '\n')); err != nil {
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
