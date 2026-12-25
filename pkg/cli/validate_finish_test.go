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
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/logging/loggingtest"
	"aicr.run/pkg/serializer"
	"aicr.run/pkg/validator"
	"aicr.run/pkg/validator/ctrf"
)

// passedPhaseResults returns one passing result for phase.
func passedPhaseResults(phase aicr.Phase) []*aicr.PhaseResult {
	builder := ctrf.NewBuilder("aicr", "test", string(phase))
	builder.AddResult(&ctrf.ValidatorResult{Name: "completed", Phase: string(phase), ExitCode: 0})
	return []*aicr.PhaseResult{{Phase: phase, Status: ctrf.StatusPassed, Report: builder.Build()}}
}

// CombinedReport rejects a phase that has a report and was not requested.
func TestFinishValidationCombinedReportError(t *testing.T) {
	const partialWarning = "failed to build partial CTRF report"
	for _, tt := range []struct {
		name        string
		interrupted bool
	}{
		{name: "interrupted run keeps its own error", interrupted: true},
		{name: "completed run fails"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, rec := phaseLogRecipe(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cancellation := observeValidationCancellation(ctx, time.Now)
			defer cancellation.release()
			var validationErr error
			if tt.interrupted {
				cancel()
				validationErr = errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "validation interrupted")
			}
			output := filepath.Join(t.TempDir(), "report.json")
			cfg := validationConfig{
				phases: []validator.Phase{validator.PhaseDeployment},
				output: output, outFormat: serializer.FormatJSON,
			}
			logs := loggingtest.CaptureJSON(t, slog.LevelWarn)

			err := finishValidation(ctx, cancellation, client, rec, nil, cfg,
				passedPhaseResults(aicr.PhaseConformance), validationErr)

			if tt.interrupted {
				if err != validationErr { //nolint:errorlint // identity: the interruption must not be replaced or wrapped
					t.Errorf("finishValidation() = %v, want %v itself", err, validationErr)
				}
				record := loggingtest.FindRecord(t, logs.Bytes(), partialWarning)
				if record["level"] != "WARN" {
					t.Errorf("level = %v, want WARN", record["level"])
				}
			} else {
				errorstest.WantError(t, err, errors.ErrCodeInternal, "failed to build combined CTRF report")
			}
			if _, statErr := os.Stat(output); !os.IsNotExist(statErr) {
				t.Errorf("output written despite the report error: %v", statErr)
			}
		})
	}
}

// The signed bundle's outcome must cover the --phase selection.
func TestFinishValidationPhaseReachesEvidence(t *testing.T) {
	for _, tt := range []struct {
		name    string
		phases  []validator.Phase
		results []*aicr.PhaseResult
		want    []string
	}{
		{
			name:    "selected phase only",
			phases:  []validator.Phase{validator.PhaseConformance},
			results: passedPhaseResults(aicr.PhaseConformance),
			want:    []string{"conformance"},
		},
		{
			// Only a dropped selection tells this from the phases with
			// results, which take PhaseOrder.
			name:   "selected phases out of run order",
			phases: []validator.Phase{validator.PhaseConformance, validator.PhaseDeployment},
			results: append(passedPhaseResults(aicr.PhaseConformance),
				passedPhaseResults(aicr.PhaseDeployment)...),
			want: []string{"conformance", "deployment"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, rec := phaseLogRecipe(t)
			dir := t.TempDir()
			evidenceDir := filepath.Join(dir, "evidence")
			cfg := validationConfig{
				phases: tt.phases,
				output: filepath.Join(dir, "report.json"), outFormat: serializer.FormatJSON,
				cleanup: true, failOnError: true,
				// The test client's catalog images carry no release tag.
				evidence: &recipeEvidenceConfig{OutDir: evidenceDir, AllowMutableValidatorTags: true},
			}

			err := finishValidation(t.Context(), nil, client, rec, phaseLogSnapshot(), cfg, tt.results, nil)
			if err != nil {
				t.Fatalf("finishValidation() error = %v", err)
			}

			data, err := os.ReadFile(filepath.Join(evidenceDir, attestation.SummaryBundleDirName, "ctrf", "conformance.json"))
			if err != nil {
				t.Fatalf("read the bundled report: %v", err)
			}
			var report ctrf.Report
			if err = json.Unmarshal(data, &report); err != nil {
				t.Fatalf("decode the bundled report: %v", err)
			}
			o := reportOutcome(&report)
			if o == nil {
				t.Fatal("bundled report carries no outcome")
			}
			got := make([]string, 0, len(o.Phases))
			for _, p := range o.Phases {
				got = append(got, p.Phase)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("outcome phases = %v, want %v", got, tt.want)
			}
		})
	}
}
