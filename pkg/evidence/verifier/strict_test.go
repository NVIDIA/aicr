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

package verifier

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/evidence/attestation"
)

const noPhasesFinding = "run: skipped (no phases requested)"

func emitted(scenario string) func(*testing.T) string {
	return func(t *testing.T) string { return emitBaselineBundle(t, scenario) }
}

func emittedWithoutResults(t *testing.T) string {
	t.Helper()
	return emitBaselineBundleWith(t, "all-pass", func(o *attestation.EmitOptions) { o.PhaseResults = nil })
}

func legacyUnparseableReport(t *testing.T) string {
	t.Helper()
	dir := legacyBundle(t, "all-pass")
	rewriteBundleFile(t, dir, attestation.CTRFRelPath(attestation.PhaseDeployment), []byte("not json"))
	return dir
}

func TestVerifyStrictResults(t *testing.T) {
	tamperedCounts := func(t *testing.T) string {
		t.Helper()
		dir := emitBaselineBundle(t, "all-pass")
		editPredicate(t, dir, func(p *attestation.Predicate) {
			s := p.Phases[attestation.PhaseDeployment]
			s.Passed++
			p.Phases[attestation.PhaseDeployment] = s
		})
		return dir
	}
	legacySkipped := func(t *testing.T) string { return legacyBundle(t, "all-skipped-live-phase") }

	tests := []struct {
		name        string
		bundle      func(*testing.T) string
		strict      bool
		wantExit    int
		wantPending bool
		// wantFinding, when set, must be contained in one of the findings.
		wantFinding string
		// wantNone requires no findings.
		wantNone bool
	}{
		{name: "all-pass", bundle: emitted("all-pass"), strict: true,
			wantExit: ExitValidPassed, wantPending: true, wantNone: true},
		{name: "all-skipped lenient", bundle: emitted("all-skipped-live-phase"),
			wantExit: ExitValidPassed, wantPending: true, wantFinding: "performance: skipped"},
		{name: "all-skipped strict", bundle: emitted("all-skipped-live-phase"), strict: true,
			wantExit: ExitValidPhaseFailures, wantFinding: "performance: skipped"},
		{name: "check-fails strict", bundle: emitted("check-fails"), strict: true,
			wantExit: ExitValidPhaseFailures, wantFinding: "deployment: failed"},
		{name: "tampered counts strict", bundle: tamperedCounts, strict: true,
			wantExit: ExitInvalid, wantNone: true},
		{name: "legacy all-skipped strict", bundle: legacySkipped, strict: true,
			wantExit: ExitValidPhaseFailures, wantFinding: "performance: skipped"},
		{name: "legacy unparseable report strict", bundle: legacyUnparseableReport, strict: true,
			wantExit: ExitValidPhaseFailures, wantFinding: "outcome could not be recomputed"},
		{name: "no phase results lenient", bundle: emittedWithoutResults,
			wantExit: ExitValidPassed, wantPending: true, wantFinding: noPhasesFinding},
		{name: "no phase results strict", bundle: emittedWithoutResults, strict: true,
			wantExit: ExitValidPhaseFailures, wantFinding: noPhasesFinding},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Verify(t.Context(), VerifyOptions{Input: tt.bundle(t), StrictResults: tt.strict})
			if err != nil {
				t.Fatalf("verify: %v", err)
			}
			if result.Exit != tt.wantExit {
				t.Errorf("Exit = %d, want %d", result.Exit, tt.wantExit)
			}
			if result.Pending != tt.wantPending {
				t.Errorf("Pending = %v, want %v", result.Pending, tt.wantPending)
			}
			if result.StrictResults != tt.strict {
				t.Errorf("StrictResults = %v, want %v", result.StrictResults, tt.strict)
			}
			if tt.wantNone && len(result.StrictFindings) != 0 {
				t.Errorf("StrictFindings = %q, want none", result.StrictFindings)
			}
			if tt.wantFinding != "" && !slices.ContainsFunc(result.StrictFindings, func(f string) bool {
				return strings.Contains(f, tt.wantFinding)
			}) {

				t.Errorf("StrictFindings = %q, want one containing %q", result.StrictFindings, tt.wantFinding)
			}
		})
	}
}

// brokenRecipe fails the manifest hash check, which skips the recount.
func brokenRecipe(t *testing.T) string {
	t.Helper()
	dir := emitBaselineBundle(t, "all-pass")
	if err := os.WriteFile(filepath.Join(dir, attestation.RecipeFilename), []byte("kind: RecipeResult\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// unsupportedSchema fails predicate parse, before the recount is recorded.
func unsupportedSchema(t *testing.T) string {
	t.Helper()
	dir := emitBaselineBundle(t, "all-pass")
	editPredicate(t, dir, func(p *attestation.Predicate) { p.SchemaVersion = "9.0.0" })
	return dir
}

// A run that never reached the recount has nothing to judge.
func TestVerifyStrictResultsRecountSkipped(t *testing.T) {
	result, err := Verify(t.Context(), VerifyOptions{Input: brokenRecipe(t), StrictResults: true})
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	wantRecountStep(t, result, StepSkipped)
	if result.Exit != ExitInvalid || len(result.StrictFindings) != 0 {
		t.Errorf("Exit = %d, StrictFindings = %q, want %d and none", result.Exit, result.StrictFindings, ExitInvalid)
	}
}

func TestRenderStrictResults(t *testing.T) {
	const heading = "### Strict results"
	tests := []struct {
		name    string
		bundle  func(*testing.T) string
		strict  bool
		want    []string
		notWant []string
	}{
		{name: "not applied", bundle: emitted("all-skipped-live-phase"),
			want: []string{heading, "performance: skipped", "Not applied", "--strict-results", "pending signature"}},
		{name: "applied", bundle: emitted("all-skipped-live-phase"), strict: true,
			want:    []string{heading, "performance: skipped", "Applied", "fail strict results (exit 1)"},
			notWant: []string{"Not applied"}},
		{name: "applied with recorded failures", bundle: emitted("check-fails"), strict: true,
			want: []string{heading, "Applied", "show failures"}},
		{name: "applied without findings", bundle: emitted("all-pass"), strict: true,
			want: []string{heading, "Applied", "No findings"}},
		{name: "recount skipped", bundle: brokenRecipe, strict: true,
			want:    []string{heading, "Not evaluated: the results recount did not run."},
			notWant: []string{"Applied", "No findings"}},
		{name: "failed before the recount", bundle: unsupportedSchema, strict: true,
			want:    []string{heading, "Not evaluated: the results recount did not run."},
			notWant: []string{"Applied", "No findings"}},
		{name: "recount skipped lenient", bundle: brokenRecipe, notWant: []string{heading}},
		{name: "nothing to say", bundle: emitted("all-pass"), notWant: []string{heading}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Verify(t.Context(), VerifyOptions{Input: tt.bundle(t), StrictResults: tt.strict})
			if err != nil {
				t.Fatalf("verify: %v", err)
			}
			md := RenderMarkdown(result)
			for _, s := range tt.want {
				if !strings.Contains(md, s) {
					t.Errorf("missing %q in:\n%s", s, md)
				}
			}
			for _, s := range tt.notWant {
				if strings.Contains(md, s) {
					t.Errorf("unexpected %q in:\n%s", s, md)
				}
			}
		})
	}
}

// Older evidence reports a recount mismatch as a warning, which the default
// text output must show.
func TestRenderInformationalStepDetails(t *testing.T) {
	dir := legacyBundle(t, "all-pass")
	editPredicate(t, dir, func(p *attestation.Predicate) {
		s := p.Phases[attestation.PhaseDeployment]
		s.Passed++
		p.Phases[attestation.PhaseDeployment] = s
	})
	result := verifyBundle(t, dir)
	wantRecountStep(t, result, StepInformational)
	md := RenderMarkdown(result)
	for _, s := range []string{"### Check warnings", "**results-recount**", "`phases.deployment.passed`"} {
		if !strings.Contains(md, s) {
			t.Errorf("missing %q in:\n%s", s, md)
		}
	}
	if strings.Contains(md, "Failed check details") {
		t.Errorf("a warning rendered as a failure:\n%s", md)
	}
}
