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
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/logging/loggingtest"
	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/outcome"
)

const strictFailureText = "validation failed under strict results"

// strictReport returns a combined report whose outcome is phases.
func strictReport(phases ...ctrf.PhaseOutcome) *ctrf.Report {
	return &ctrf.Report{Results: ctrf.Results{Environment: &ctrf.Environment{
		Extra: &ctrf.EnvironmentExtra{Outcome: &ctrf.Outcome{Verdict: "test-verdict", Phases: phases}},
	}}}
}

func failingStrictReport() *ctrf.Report {
	return strictReport(ctrf.PhaseOutcome{Phase: "deployment", State: string(outcome.StateIncomplete)})
}

const (
	noticeMessage = "this run would fail under --strict-results, which becomes the default in v2.0.0; " +
		"pass --strict-results=false to keep today's rule"
	strictAlsoFailedMessage = "strict results also failed; the run's own exit error stands"
)

func TestValidateStrictResults(t *testing.T) {
	tests := []struct {
		name        string
		strict      bool
		noCluster   bool
		failOnError bool
		wantMessage string
	}{
		{name: "strict with no-cluster", strict: true, noCluster: true, failOnError: true,
			wantMessage: "--no-cluster (spec.validate.execution.noCluster)"},
		{name: "strict with fail-on-error off", strict: true,
			wantMessage: "--fail-on-error=false (spec.validate.execution.failOnError: false)"},
		{name: "strict alone", strict: true, failOnError: true},
		{name: "no-cluster alone", noCluster: true, failOnError: true},
		{name: "neither", failOnError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateStrictResults(tt.strict, tt.noCluster, tt.failOnError)
			if tt.wantMessage == "" {
				if err != nil {
					t.Fatalf("validateStrictResults() error = %v, want nil", err)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMessage)
		})
	}
}

func TestStrictExit(t *testing.T) {
	runErr := errors.New(errors.ErrCodeTimeout, "run failed")
	unexpectedOnly := strictReport(ctrf.PhaseOutcome{
		Phase: "deployment", State: string(outcome.StateDemonstrated),
		Checks: []ctrf.CheckOutcome{{Name: "surprise", Result: string(outcome.Unexpected)}},
	})
	passing := strictReport(ctrf.PhaseOutcome{Phase: "deployment", State: string(outcome.StateDemonstrated)})

	tests := []struct {
		name        string
		cfg         validationConfig
		report      *ctrf.Report
		exitErr     error
		wantSame    bool // the exit is exitErr itself
		wantCode    errors.ErrorCode
		wantMessage string
		wantWarning string // message of the one WARN record; empty means none
		wantAttrs   map[string]string
	}{
		{
			name:     "strict fails a clean run",
			cfg:      validationConfig{strictResults: true, strictResultsExplicit: true, failOnError: true},
			report:   failingStrictReport(),
			wantCode: errors.ErrCodeInternal, wantMessage: strictFailureText,
		},
		{
			name:    "strict keeps the run's exit and logs the findings",
			cfg:     validationConfig{strictResults: true, strictResultsExplicit: true, failOnError: true},
			report:  failingStrictReport(),
			exitErr: runErr, wantSame: true,
			wantWarning: strictAlsoFailedMessage,
			wantAttrs:   map[string]string{"findings": "deployment: incomplete"},
		},
		{
			name:     "strict with no outcome fails closed",
			cfg:      validationConfig{strictResults: true, strictResultsExplicit: true, failOnError: true},
			report:   &ctrf.Report{},
			wantCode: errors.ErrCodeInvalidRequest, wantMessage: "no outcome",
		},
		{
			name:    "strict with no outcome keeps the run's exit and logs why",
			cfg:     validationConfig{strictResults: true, strictResultsExplicit: true, failOnError: true},
			report:  &ctrf.Report{},
			exitErr: runErr, wantSame: true,
			wantWarning: strictAlsoFailedMessage,
			wantAttrs:   map[string]string{"findings": "report carries no outcome at results.environment.extra.outcome"},
		},
		{
			name:     "strict passes",
			cfg:      validationConfig{strictResults: true, strictResultsExplicit: true, failOnError: true},
			report:   passing,
			wantSame: true,
		},
		{
			name:        "unset gives the notice",
			cfg:         validationConfig{failOnError: true},
			report:      failingStrictReport(),
			wantSame:    true,
			wantWarning: noticeMessage,
			wantAttrs:   map[string]string{"verdict": "test-verdict", "findings": "deployment: incomplete"},
		},
		{
			name:        "unexpected-only demonstrated phase gives the notice",
			cfg:         validationConfig{failOnError: true},
			report:      unexpectedOnly,
			wantSame:    true,
			wantWarning: noticeMessage,
			wantAttrs:   map[string]string{"findings": "deployment: demonstrated (unexpected: surprise)"},
		},
		{
			name:     "no notice when explicitly false",
			cfg:      validationConfig{strictResultsExplicit: true, failOnError: true},
			report:   failingStrictReport(),
			wantSame: true,
		},
		{
			name:    "no notice when the run already fails",
			cfg:     validationConfig{failOnError: true},
			report:  failingStrictReport(),
			exitErr: runErr, wantSame: true,
		},
		{
			name:     "no notice with no-cluster",
			cfg:      validationConfig{noCluster: true, failOnError: true},
			report:   failingStrictReport(),
			wantSame: true,
		},
		{
			name:     "no notice with fail-on-error off",
			report:   failingStrictReport(),
			wantSame: true,
		},
		{
			name:     "no notice without an outcome",
			cfg:      validationConfig{failOnError: true},
			report:   &ctrf.Report{},
			wantSame: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := loggingtest.CaptureJSON(t, slog.LevelInfo)

			err := strictExit(tt.cfg, tt.report, tt.exitErr)

			if tt.wantSame {
				if err != tt.exitErr { //nolint:errorlint // identity: the run's own exit must pass through unwrapped
					t.Errorf("strictExit() = %v, want %v itself", err, tt.exitErr)
				}
			} else {
				errorstest.WantError(t, err, tt.wantCode, tt.wantMessage)
			}
			// strictExit logs nothing but its one warning.
			lines := strings.Count(logs.String(), "\n")
			if tt.wantWarning == "" {
				if lines != 0 {
					t.Errorf("logged %q, want nothing", logs.String())
				}
				return
			}
			if lines != 1 {
				t.Fatalf("log lines = %d, want 1:\n%s", lines, logs.String())
			}
			rec := loggingtest.FindRecord(t, logs.Bytes(), tt.wantWarning)
			if rec["level"] != "WARN" {
				t.Errorf("level = %v, want WARN", rec["level"])
			}
			for key, want := range tt.wantAttrs {
				if rec[key] != want {
					t.Errorf("%s = %v, want %q", key, rec[key], want)
				}
			}
		})
	}
}

func TestLogOutcomeSummary(t *testing.T) {
	t.Run("outcome", func(t *testing.T) {
		logs := loggingtest.CaptureJSON(t, slog.LevelInfo)
		logOutcomeSummary(strictReport(
			ctrf.PhaseOutcome{Phase: "deployment", State: string(outcome.StateDemonstrated)},
			ctrf.PhaseOutcome{Phase: "conformance", State: string(outcome.StateSkipped)},
		))
		if got := strings.Count(logs.String(), "\n"); got != 1 {
			t.Fatalf("log lines = %d, want 1:\n%s", got, logs.String())
		}
		rec := loggingtest.FindRecord(t, logs.Bytes(), "validation outcome")
		for key, want := range map[string]string{
			"level": "INFO", "verdict": "test-verdict",
			"deployment": string(outcome.StateDemonstrated), "conformance": string(outcome.StateSkipped),
		} {
			if rec[key] != want {
				t.Errorf("%s = %v, want %q", key, rec[key], want)
			}
		}
	})
	t.Run("no outcome", func(t *testing.T) {
		logs := loggingtest.CaptureText(t, slog.LevelDebug)
		logOutcomeSummary(&ctrf.Report{})
		logOutcomeSummary(nil)
		if got := logs.String(); got != "" {
			t.Errorf("logged %q, want nothing", got)
		}
	})
}

// A submission run's aggregate can be clean (nil) while strict results fail;
// strict must still decide the exit.
func TestStrictExitOverridesCleanCNCFAggregate(t *testing.T) {
	cfg := validationConfig{strictResults: true, strictResultsExplicit: true, failOnError: true, cncfSubmission: true}

	err := strictExit(cfg, failingStrictReport(), validationExit(true, nil, false, nil))

	errorstest.WantError(t, err, errors.ErrCodeInternal, strictFailureText)
}

func TestResolveStrictResults(t *testing.T) {
	yes, no := true, false
	tests := []struct {
		name         string
		args         []string
		config       *bool
		wantStrict   bool
		wantExplicit bool
	}{
		{name: "flag unset and config nil"},
		{name: "config false", config: &no, wantExplicit: true},
		{name: "config true", config: &yes, wantStrict: true, wantExplicit: true},
		{name: "flag false", args: []string{"--strict-results=false"}, wantExplicit: true},
		{name: "flag false over config true", args: []string{"--strict-results=false"}, config: &yes, wantExplicit: true},
		{name: "flag true over config false", args: []string{"--strict-results"}, config: &no, wantStrict: true, wantExplicit: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var strict, explicit bool
			app := &cli.Command{
				Name:  "validate",
				Flags: validateCmdFlags(),
				Action: func(_ context.Context, cmd *cli.Command) error {
					strict, explicit = resolveStrictResults(cmd, aicr.ValidateInputOptions{StrictResults: tt.config})
					return nil
				},
			}
			if err := app.Run(t.Context(), append([]string{"validate"}, tt.args...)); err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if strict != tt.wantStrict || explicit != tt.wantExplicit {
				t.Errorf("resolveStrictResults() = (%v, %v), want (%v, %v)", strict, explicit, tt.wantStrict, tt.wantExplicit)
			}
		})
	}
}

func TestResolveExitRules(t *testing.T) {
	yes, no := true, false
	tests := []struct {
		name      string
		args      []string
		input     aicr.ValidateInputOptions
		noCluster bool
		want      validationConfig
		wantErr   bool
	}{
		{name: "defaults", want: validationConfig{failOnError: true}},
		{name: "no-cluster", noCluster: true, want: validationConfig{noCluster: true, failOnError: true}},
		{name: "flag set", args: []string{"--strict-results"},
			want: validationConfig{failOnError: true, strictResults: true, strictResultsExplicit: true}},
		{name: "flag false", args: []string{"--strict-results=false"},
			want: validationConfig{failOnError: true, strictResultsExplicit: true}},
		{name: "config true", input: aicr.ValidateInputOptions{StrictResults: &yes},
			want: validationConfig{failOnError: true, strictResults: true, strictResultsExplicit: true}},
		{name: "config false", input: aicr.ValidateInputOptions{StrictResults: &no},
			want: validationConfig{failOnError: true, strictResultsExplicit: true}},
		{name: "fail-on-error from config", input: aicr.ValidateInputOptions{FailOnError: &no}},
		{name: "rejected combination", args: []string{"--strict-results"}, noCluster: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got validationConfig
			var resolveErr error
			app := &cli.Command{
				Name:  "validate",
				Flags: validateCmdFlags(),
				Action: func(_ context.Context, cmd *cli.Command) error {
					got, resolveErr = resolveExitRules(cmd, tt.input, tt.noCluster)
					return nil
				},
			}
			if err := app.Run(t.Context(), append([]string{"validate"}, tt.args...)); err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if tt.wantErr {
				errorstest.WantReportedCode(t, resolveErr, errors.ErrCodeInvalidRequest)
			} else if resolveErr != nil {
				t.Fatalf("resolveExitRules() error = %v", resolveErr)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("resolveExitRules() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// The flag form is rejected before --recipe is required or read.
func TestValidateCmd_StrictResultsFlagRejected(t *testing.T) {
	tests := []struct {
		name         string
		args         []string
		wantMessages []string
	}{
		{name: "no-cluster with a recipe",
			args:         []string{"--no-cluster", "--recipe", filepath.Join(t.TempDir(), "missing-recipe.yaml")},
			wantMessages: []string{"--no-cluster", "spec.validate.execution.noCluster"}},
		{name: "no-cluster without a recipe", args: []string{"--no-cluster"},
			wantMessages: []string{"--no-cluster", "spec.validate.execution.noCluster"}},
		{name: "fail-on-error off without a recipe", args: []string{"--fail-on-error=false"},
			wantMessages: []string{"--fail-on-error=false", "spec.validate.execution.failOnError"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := &cli.Command{Name: "aicr", Commands: []*cli.Command{validateCmd()}}

			err := app.Run(t.Context(), append([]string{"aicr", "validate", "--strict-results"}, tt.args...))

			for _, want := range tt.wantMessages {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, want)
			}
		})
	}
}

// The config forms are rejected like the flags, before the recipe is read.
func TestValidateCmd_StrictResultsConfigRejected(t *testing.T) {
	tests := []struct {
		name         string
		execution    string
		wantMessages []string
	}{
		{name: "no-cluster", execution: "      noCluster: true\n",
			wantMessages: []string{"--no-cluster", "spec.validate.execution.noCluster"}},
		{name: "fail-on-error off", execution: "      failOnError: false\n",
			wantMessages: []string{"--fail-on-error=false", "spec.validate.execution.failOnError"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cfgPath := filepath.Join(dir, "config.yaml")
			doc := "apiVersion: aicr.run/v1beta1\nkind: AICRConfig\nmetadata:\n  name: test\nspec:\n  validate:\n" +
				"    input:\n      recipe: " + filepath.Join(dir, "missing-recipe.yaml") + "\n" +
				"    execution:\n      strictResults: true\n" + tt.execution
			if err := os.WriteFile(cfgPath, []byte(doc), 0o600); err != nil {
				t.Fatal(err)
			}

			app := &cli.Command{Name: "aicr", Commands: []*cli.Command{validateCmd()}}
			err := app.Run(t.Context(), []string{"aicr", "validate", "--config", cfgPath})

			for _, want := range tt.wantMessages {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, want)
			}
		})
	}
}
