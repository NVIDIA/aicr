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

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/serializer"
	"aicr.run/pkg/snapshotter"
	"aicr.run/pkg/validator/baselinetest"
	"aicr.run/pkg/validator/ctrf"
)

// baselineCLIVersion is the version the baseline's CLI runs as.
const baselineCLIVersion = "0.0.0-baseline"

// baselineExit is the exit golden of one baseline scenario.
type baselineExit struct {
	ExitCode  int    `json:"exitCode"`
	ErrorCode string `json:"errorCode"`
	Message   string `json:"message"`
}

// compareBaselineExit compares the exit err gives against the golden at path.
func compareBaselineExit(t *testing.T, path string, err error) {
	t.Helper()
	exit := baselineExit{ExitCode: errors.ExitCodeFromError(err)}
	if err != nil {
		exit.ErrorCode, exit.Message = string(errorstest.ReportedCode(err)), err.Error()
	}
	baselinetest.Compare(t, path, baselinetest.MarshalGolden(t, exit))
}

// baselinePhaseResults converts a scenario's recorded phases as the client
// facade converts validator results.
func baselinePhaseResults(t *testing.T, run baselinetest.Run) []*aicr.PhaseResult {
	t.Helper()
	out := make([]*aicr.PhaseResult, 0, len(run.Phases))
	for _, p := range run.Phases {
		s := p.Report.Results.Summary
		raw, err := json.Marshal(p.Report)
		if err != nil {
			t.Fatalf("marshal %s report: %v", p.Phase, err)
		}
		out = append(out, &aicr.PhaseResult{
			Phase:  aicr.Phase(p.Phase),
			Status: p.Status,
			Summary: aicr.ReportSummary{
				Tests: s.Tests, Passed: s.Passed, Failed: s.Failed,
				Skipped: s.Skipped, Pending: s.Pending, Other: s.Other,
			},
			RawReport: raw,
			Report:    p.Report,
		})
	}
	return out
}

// baselineRunError rebuilds the error a scenario's run returned, with its code,
// so isValidationInterruption reads it as ValidateState's error.
func baselineRunError(run baselinetest.Run) error {
	if run.Error == nil {
		return nil
	}
	code := errors.ErrorCode(run.Error.Code)
	return errors.New(code, strings.TrimPrefix(run.Error.Message, "["+run.Error.Code+"] "))
}

// TestBaselineValidateExit pins, for every baseline scenario, the exit code
// aicr validate reports, with and without strict results, and the combined
// report it writes to --output.
func TestBaselineValidateExit(t *testing.T) {
	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()), aicr.WithVersion(baselineCLIVersion))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	rec, err := client.LoadRecipe(t.Context(), baselinetest.RecipePath(), "")
	if err != nil {
		t.Fatalf("load the frozen recipe: %v", err)
	}
	snap, err := snapshotter.LoadFromFile(t.Context(), filepath.Join(baselinetest.Dir(), "snapshot.yaml"))
	if err != nil {
		t.Fatalf("load the baseline snapshot: %v", err)
	}

	for _, scenario := range baselinetest.Scenarios(t) {
		t.Run(scenario, func(t *testing.T) {
			run := baselinetest.Load(t, scenario)
			validationErr := baselineRunError(run)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if isValidationInterruption(validationErr) {
				cancel()
			}
			cancellation := observeValidationCancellation(ctx, time.Now)
			defer cancellation.release()

			dir := t.TempDir()
			output := filepath.Join(dir, "report.json")
			cfg := validationConfig{
				output: output, outFormat: serializer.FormatJSON,
				kubeconfig: filepath.Join(dir, "missing-kubeconfig"),
				cleanup:    true, failOnError: true,
			}
			err := finishValidation(ctx, cancellation, client, rec, aicr.WrapSnapshot(snap), cfg, baselinePhaseResults(t, run), validationErr)

			golden := filepath.Join("testdata", "baseline", scenario)
			compareBaselineExit(t, filepath.Join(golden, "exit.json"), err)

			data, readErr := os.ReadFile(filepath.Clean(output))
			if readErr != nil {
				t.Fatalf("read the combined report: %v", readErr)
			}
			var report ctrf.Report
			if jsonErr := json.Unmarshal(data, &report); jsonErr != nil {
				t.Fatalf("decode the combined report: %v", jsonErr)
			}
			if got := report.Results.Tool.Version; got != baselineCLIVersion {
				t.Errorf("combined report tool.version = %q, want %q, as a real CLI run records", got, baselineCLIVersion)
			}
			baselinetest.NormalizeReport(&report)
			baselinetest.Compare(t, filepath.Join(golden, "report.json"), baselinetest.MarshalGolden(t, &report))

			// The flag check rejects strict results with --no-cluster before any run.
			if scenario == "no-cluster" {
				return
			}
			cfg.strictResults, cfg.strictResultsExplicit = true, true
			cfg.output = filepath.Join(dir, "report-strict.json")
			err = finishValidation(ctx, cancellation, client, rec, aicr.WrapSnapshot(snap), cfg, baselinePhaseResults(t, run), validationErr)
			compareBaselineExit(t, filepath.Join(golden, "exit-strict.json"), err)
			// Strict results decide the exit only; no CTRF status changes.
			strictData, readErr := os.ReadFile(filepath.Clean(cfg.output))
			if readErr != nil {
				t.Fatalf("read the strict run's report: %v", readErr)
			}
			if !bytes.Equal(strictData, data) {
				t.Errorf("strict run's report differs:\n%s\nwant:\n%s", strictData, data)
			}
		})
	}
	baselinetest.CheckScenarioSet(t, filepath.Join("testdata", "baseline"))
}
