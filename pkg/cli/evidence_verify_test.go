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
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/logging/loggingtest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/snapshotter"
	"aicr.run/pkg/validator"
	"aicr.run/pkg/validator/baselinetest"
	"aicr.run/pkg/validator/ctrf"
)

func TestEvidenceCmd_RegistersVerifySubcommand(t *testing.T) {
	cmd := evidenceCmd()
	if cmd.Name != "evidence" {
		t.Errorf("Name = %q, want evidence", cmd.Name)
	}
	found := false
	for _, sub := range cmd.Commands {
		if sub.Name == "verify" {
			found = true
		}
	}
	if !found {
		t.Errorf("evidence verify subcommand not registered")
	}
}

func TestEvidenceVerifyCmd_HasExpectedFlags(t *testing.T) {
	cmd := evidenceVerifyCmd()
	wanted := []string{
		"output", "format",
		"expected-issuer", "expected-identity-regexp", "bundle",
		"registry-plain-http", "registry-insecure-tls", "allow-unpinned-tag",
	}
	for _, name := range wanted {
		found := false
		for _, f := range cmd.Flags {
			if f.Names()[0] == name {
				found = true
			}
		}
		if !found {
			t.Errorf("missing expected flag: --%s", name)
		}
	}
}

func buildCLITestBundle(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()

	rec := &recipe.RecipeResult{
		Kind:       "RecipeResult",
		APIVersion: "aicr.run/v1",
		Criteria: &recipe.Criteria{
			Service:     recipe.CriteriaServiceEKS,
			Accelerator: recipe.CriteriaAcceleratorH100,
			OS:          "ubuntu",
			Intent:      "training",
		},
	}
	bom := []byte(`{"bomFormat":"CycloneDX","specVersion":"1.6","components":[{"name":"a"}]}`)
	report := &ctrf.Report{}
	report.Results.Summary = ctrf.Summary{Tests: 1, Passed: 1}
	bundle, err := attestation.Build(context.Background(), attestation.BuildOptions{
		OutputDir:    dir,
		Recipe:       rec,
		RecipeYAML:   []byte("apiVersion: aicr.run/v1\nkind: RecipeResult\n"),
		Snapshot:     &snapshotter.Snapshot{},
		SnapshotYAML: []byte("measurements: []\n"),
		BOM:          attestation.BOMInputs{Body: bom, CycloneDXVersion: "1.6"},
		PhaseResults: []*validator.PhaseResult{
			{Phase: validator.PhaseDeployment, Status: "passed", Report: report, Duration: time.Second},
		},
		AICRVersion: "v0.13.0",
		AttestedAt:  time.Date(2026, 5, 8, 10, 23, 11, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("build bundle: %v", err)
	}
	return bundle.SummaryDir
}

func TestEvidenceVerifyCmd_RunAgainstFixture(t *testing.T) {
	bundleDir := buildCLITestBundle(t)

	root := newRootCmd()
	var out bytes.Buffer
	root.Writer = &out

	err := root.Run(context.Background(), []string{"aicr", "evidence", "verify", bundleDir})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "Evidence verification") {
		t.Errorf("output missing header; got %q", got)
	}
	if !strings.Contains(got, "bundle valid") {
		t.Errorf("output missing verdict; got %q", got)
	}
}

func TestEvidenceVerifyCmd_RunJSON(t *testing.T) {
	bundleDir := buildCLITestBundle(t)

	root := newRootCmd()
	var out bytes.Buffer
	root.Writer = &out

	err := root.Run(context.Background(), []string{"aicr", "evidence", "verify", "--format", "json", bundleDir})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, `"steps":`) {
		t.Errorf("JSON output missing steps array; got %q", got)
	}
}

func TestEvidenceVerifyCmd_RejectsEmptyInput(t *testing.T) {
	root := newRootCmd()
	var out bytes.Buffer
	root.Writer = &out
	root.ErrWriter = &out
	if err := root.Run(context.Background(), []string{"aicr", "evidence", "verify"}); err == nil {
		t.Errorf("expected error for missing positional arg")
	}
}

func TestEvidenceVerifyCmd_OutputMarkdownToFile(t *testing.T) {
	bundleDir := buildCLITestBundle(t)
	out := filepath.Join(t.TempDir(), "summary.md")

	root := newRootCmd()
	var w bytes.Buffer
	root.Writer = &w

	err := root.Run(context.Background(), []string{
		"aicr", "evidence", "verify", "-o", out, bundleDir,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	body, readErr := os.ReadFile(out)
	if readErr != nil {
		t.Fatalf("read markdown: %v", readErr)
	}
	if !strings.Contains(string(body), "Evidence verification") {
		t.Errorf("--output file missing header; got %q", body)
	}
	// Stdout should be empty when -o is set (no double-rendering).
	if w.Len() != 0 {
		t.Errorf("stdout should be empty when -o is set; got %q", w.String())
	}
}

func TestEvidenceVerifyCmd_OutputJSONToFile(t *testing.T) {
	bundleDir := buildCLITestBundle(t)
	out := filepath.Join(t.TempDir(), "result.json")

	root := newRootCmd()
	var w bytes.Buffer
	root.Writer = &w

	err := root.Run(context.Background(), []string{
		"aicr", "evidence", "verify", "-o", out, "-t", "json", bundleDir,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	body, readErr := os.ReadFile(out)
	if readErr != nil {
		t.Fatalf("read json: %v", readErr)
	}
	if !strings.Contains(string(body), `"steps":`) {
		t.Errorf("--output json file missing steps; got %q", body)
	}
}

// emitBaselineScenario emits the current-schema evidence bundle of one
// validator baseline scenario and returns its directory.
func emitBaselineScenario(t *testing.T, scenario string) string {
	t.Helper()
	rec, err := recipe.LoadFromFileWithProvider(t.Context(), baselinetest.RecipePath(), "", baselineCLIVersion, nil)
	if err != nil {
		t.Fatalf("load the frozen recipe: %v", err)
	}
	snap, err := snapshotter.LoadFromFile(t.Context(), filepath.Join(baselinetest.Dir(), "snapshot.yaml"))
	if err != nil {
		t.Fatalf("load the baseline snapshot: %v", err)
	}
	run := baselinetest.Load(t, scenario)
	results := make([]*validator.PhaseResult, 0, len(run.Phases))
	for _, p := range run.Phases {
		results = append(results, &validator.PhaseResult{Phase: validator.Phase(p.Phase), Status: p.Status, Report: p.Report})
	}
	res, err := attestation.Emit(t.Context(), attestation.EmitOptions{
		OutDir: t.TempDir(), Recipe: rec, Snapshot: snap, PhaseResults: results,
		AICRVersion: baselineCLIVersion,
	})
	if err != nil {
		t.Fatalf("emit the %s bundle: %v", scenario, err)
	}
	return res.Bundle.SummaryDir
}

func TestEvidenceVerifyStrictFlag(t *testing.T) {
	const notice = "this bundle would fail under --strict-results, which becomes the default in v2.0.0; " +
		"pass --strict-results=false to keep today's rule"
	skipped := emitBaselineScenario(t, "all-skipped-live-phase")
	passed := emitBaselineScenario(t, "all-pass")

	tests := []struct {
		name       string
		args       []string
		bundle     string
		wantCode   errors.ErrorCode
		wantExit   float64
		wantNotice bool
	}{
		{name: "strict", args: []string{"--strict-results"}, bundle: skipped, wantCode: errors.ErrCodeConflict, wantExit: 1},
		{name: "unset", bundle: skipped, wantNotice: true},
		{name: "opted out", args: []string{"--strict-results=false"}, bundle: skipped},
		{name: "all pass", bundle: passed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := loggingtest.CaptureJSON(t, slog.LevelWarn)
			// newRootCmd installs its own logger, so run the command on its own.
			cmd := evidenceVerifyCmd()
			var out bytes.Buffer
			cmd.Writer = &out

			args := append([]string{"verify", "--format", "json"}, tt.args...)
			err := cmd.Run(t.Context(), append(args, tt.bundle))

			if tt.wantCode == "" {
				if err != nil {
					t.Fatalf("Run: %v", err)
				}
			} else {
				errorstest.WantReportedCode(t, err, tt.wantCode)
			}
			var result map[string]any
			if jsonErr := json.Unmarshal(out.Bytes(), &result); jsonErr != nil {
				t.Fatalf("decode the result: %v", jsonErr)
			}
			if result["exit"] != tt.wantExit {
				t.Errorf("exit = %v, want %v", result["exit"], tt.wantExit)
			}
			if got := strings.Count(logs.String(), "--strict-results"); (got > 0) != tt.wantNotice {
				t.Fatalf("logs = %q, want notice %v", logs.String(), tt.wantNotice)
			}
			if tt.wantNotice {
				record := loggingtest.FindRecord(t, logs.Bytes(), notice)
				if findings, ok := record["findings"].([]any); !ok || len(findings) == 0 {
					t.Errorf("findings = %v, want the strict findings", record["findings"])
				}
				if n := strings.Count(logs.String(), notice); n != 1 {
					t.Errorf("notice logged %d times, want once", n)
				}
			}
		})
	}
}

func TestEvidenceVerifyPolicyConflicts(t *testing.T) {
	bundleDir := buildCLITestBundle(t)
	policy := filepath.Join(t.TempDir(), "policy.yaml")
	body := `kind: EvidenceTrustPolicy
apiVersion: aicr.run/v1beta1
metadata: {name: test-policy}
spec:
  catalogs:
    - match: {name: nvidia, source: embedded}
      evidence:
        signers:
          - class: first-party
            firstParty: {workflows: [uat-aws], branches: ["*"]}
`
	if err := os.WriteFile(policy, []byte(body), 0o600); err != nil {
		t.Fatalf("write policy: %v", err)
	}
	refusal := func(flag string) string {
		return "--policy cannot be combined with --" + flag + ": the policy names the signers"
	}

	tests := []struct {
		name     string
		args     []string
		wantMsg  string
		wantExit float64
	}{
		{name: "issuer", args: []string{"--expected-issuer", "i"}, wantMsg: refusal("expected-issuer")},
		{name: "identity", args: []string{"--expected-identity-regexp", "r"}, wantMsg: refusal("expected-identity-regexp")},
		{name: "key", args: []string{"--key", "k"}, wantMsg: refusal("key")},
		{
			name: "ignore tlog",
			args: []string{"--insecure-ignore-tlog"},
			wantMsg: "--policy cannot be combined with --insecure-ignore-tlog: " +
				"the policy sets the transparency log per catalog rule (transparencyLog: ignore)",
		},
		{
			name:    "first conflict wins",
			args:    []string{"--insecure-ignore-tlog", "--key", "k", "--expected-issuer", "i"},
			wantMsg: refusal("expected-issuer"),
		},
		{
			name:     "tlog explicitly off reaches the verdict",
			args:     []string{"--insecure-ignore-tlog=false"},
			wantMsg:  "bundle verification failed",
			wantExit: 2,
		},
		{name: "policy twice", args: []string{"--policy", policy}, wantMsg: "flag --policy can only be specified once"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := evidenceVerifyCmd()
			var out bytes.Buffer
			cmd.Writer = &out

			args := append([]string{"verify", "--format", "json", "--policy", policy}, tt.args...)
			err := cmd.Run(t.Context(), append(args, bundleDir))

			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
			if tt.wantExit == 0 {
				if out.Len() != 0 {
					t.Errorf("output = %q, want none before verification", out.String())
				}
				return
			}
			var result map[string]any
			if jsonErr := json.Unmarshal(out.Bytes(), &result); jsonErr != nil {
				t.Fatalf("decode the result: %v", jsonErr)
			}
			if result["exit"] != tt.wantExit {
				t.Errorf("exit = %v, want %v", result["exit"], tt.wantExit)
			}
			if cause, ok := result["failureCause"].(map[string]any); !ok || cause["class"] != "policy" {
				t.Errorf("failureCause = %v, want class policy", result["failureCause"])
			}
		})
	}
}

func TestEvidenceVerifyEmptyPolicy(t *testing.T) {
	bundleDir := buildCLITestBundle(t)

	tests := []struct {
		name  string
		value string
	}{
		{name: "empty"},
		{name: "whitespace", value: "  "},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := evidenceVerifyCmd()
			var out bytes.Buffer
			cmd.Writer = &out

			err := cmd.Run(t.Context(), []string{"verify", "--policy", tt.value, bundleDir})

			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest,
				"--policy requires a path to an EvidenceTrustPolicy file")
			if out.Len() != 0 {
				t.Errorf("output = %q, want none before verification", out.String())
			}
		})
	}
}

func TestVerdictErrorStrict(t *testing.T) {
	err := verdictError(&aicr.EvidenceVerification{
		Exit:           aicr.EvidenceExitValidPhaseFailures,
		StrictResults:  true,
		StrictFindings: []string{"performance: skipped", "conformance: skipped"},
	})
	errorstest.WantError(t, err, errors.ErrCodeConflict, "strict results")
	errorstest.WantError(t, err, errors.ErrCodeConflict, "performance: skipped")

	// A recorded failure is verdict 1 with or without strict results.
	err = verdictError(&aicr.EvidenceVerification{
		Exit: aicr.EvidenceExitValidPhaseFailures, StrictResults: true,
		StrictFindings: []string{"deployment: failed"},
		Predicate: &attestation.Predicate{
			Phases: map[attestation.Phase]attestation.PhaseSummary{attestation.PhaseDeployment: {Failed: 1}},
		},
	})
	errorstest.WantError(t, err, errors.ErrCodeConflict, "recorded validator results show failures")
}
