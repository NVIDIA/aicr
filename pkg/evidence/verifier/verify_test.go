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
	"context"
	stderrors "errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	apperrors "aicr.run/pkg/errors"

	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/logging/loggingtest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/validator"
)

func stepByNumber(t *testing.T, r *VerifyResult, step int) *StepResult {
	t.Helper()
	for i := range r.Steps {
		if r.Steps[i].Step == step {
			return &r.Steps[i]
		}
	}
	t.Fatalf("step %d not recorded; got %+v", step, r.Steps)
	return nil
}

func TestVerify_DirectoryHappyPath(t *testing.T) {
	bundleDir := buildTestBundle(t)
	summary := summaryDirOf(t, bundleDir)

	res, err := Verify(context.Background(), VerifyOptions{Input: summary})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.Input != InputFormDir {
		t.Errorf("Input = %v, want dir", res.Input)
	}
	if got := stepByNumber(t, res, stepMaterialize).Status; got != StepPassed {
		t.Errorf("materialize = %v, want passed", got)
	}
	if got := stepByNumber(t, res, stepSignature).Status; got != StepSkipped {
		t.Errorf("signature = %v, want skipped (unsigned bundle)", got)
	}
	if got := stepByNumber(t, res, stepPredicate).Status; got != StepPassed {
		t.Errorf("predicate = %v, want passed", got)
	}
	if got := stepByNumber(t, res, stepInventory).Status; got != StepPassed {
		t.Errorf("inventory = %v, want passed", got)
	}
	if res.Exit != ExitValidPassed {
		t.Errorf("Exit = %d, want %d", res.Exit, ExitValidPassed)
	}
	if res.Signer != nil {
		t.Errorf("Signer should be nil for unsigned bundle; got %+v", res.Signer)
	}
	if res.Predicate == nil {
		t.Errorf("Predicate is nil; expected parsed predicate")
	}
}

// TestVerify_PendingOnlyWhenExitZero guards the contract that "pending
// signature" is strictly an exit-0 state: an unsigned bundle that verifies
// cleanly is Pending, but one that also fails the manifest hash check is
// reported as that failure (exit 2) and must NOT serialize as pending.
func TestVerify_PendingOnlyWhenExitZero(t *testing.T) {
	tests := []struct {
		name        string
		build       func(t *testing.T) string             // bundle root; defaults to buildTestBundle
		tamper      func(t *testing.T, summaryDir string) // nil = leave the bundle intact
		wantExit    int
		wantPending bool
	}{
		{
			name:        "clean unsigned bundle is pending",
			wantExit:    ExitValidPassed,
			wantPending: true,
		},
		{
			name: "unsigned bundle with phase failures is not pending",
			// An unsigned bundle that records a failed phase verifies as the
			// informational exit-1, which must not be reported as pending.
			build:       buildTestBundleFailedPhase,
			wantExit:    ExitValidPhaseFailures,
			wantPending: false,
		},
		{
			// A check that ended without a verdict blocks like a failed
			// one (issue #3709), so it is not a clean exit 0 either.
			name:        "unsigned bundle with an other result reports phase failures",
			build:       buildTestBundleOtherPhase,
			wantExit:    ExitValidPhaseFailures,
			wantPending: false,
		},
		{
			name: "unsigned bundle that fails integrity is not pending",
			// Tamper a bundle file so the manifest hash check fails (exit 2)
			// while the signature step still skips as unsigned.
			tamper: func(t *testing.T, summaryDir string) {
				if err := os.WriteFile(filepath.Join(summaryDir, "recipe.yaml"),
					[]byte("apiVersion: aicr.run/v1\nkind: RecipeResult\nmaterialEdit: 1\n"), 0o600); err != nil {
					t.Fatalf("write recipe: %v", err)
				}
			},
			wantExit:    ExitInvalid,
			wantPending: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			build := tt.build
			if build == nil {
				build = buildTestBundle
			}
			summary := summaryDirOf(t, build(t))
			if tt.tamper != nil {
				tt.tamper(t, summary)
			}
			res, err := Verify(context.Background(), VerifyOptions{Input: summary})
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if res.Exit != tt.wantExit {
				t.Fatalf("Exit = %d, want %d", res.Exit, tt.wantExit)
			}
			if res.Pending != tt.wantPending {
				t.Errorf("Pending = %v, want %v (exit %d)", res.Pending, tt.wantPending, res.Exit)
			}
		})
	}
}

func TestVerify_TamperedFileFails(t *testing.T) {
	bundleDir := buildTestBundle(t)
	summary := summaryDirOf(t, bundleDir)

	recipePath := filepath.Join(summary, "recipe.yaml")
	if err := os.WriteFile(recipePath, []byte("apiVersion: aicr.run/v1\nkind: RecipeResult\nmaterialEdit: 1\n"), 0o600); err != nil {
		t.Fatalf("write recipe: %v", err)
	}

	res, err := Verify(context.Background(), VerifyOptions{Input: summary})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.Exit != ExitInvalid {
		t.Errorf("Exit = %d, want %d", res.Exit, ExitInvalid)
	}
	if got := stepByNumber(t, res, stepInventory).Status; got != StepFailed {
		t.Errorf("inventory = %v, want failed", got)
	}
}

func TestVerify_StrayFileFails(t *testing.T) {
	bundleDir := buildTestBundle(t)
	summary := summaryDirOf(t, bundleDir)

	if err := os.WriteFile(filepath.Join(summary, "stray.txt"), []byte("rogue"), 0o600); err != nil {
		t.Fatalf("write stray: %v", err)
	}

	res, err := Verify(context.Background(), VerifyOptions{Input: summary})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.Exit != ExitInvalid {
		t.Errorf("Exit = %d, want %d", res.Exit, ExitInvalid)
	}
	inv := stepByNumber(t, res, stepInventory)
	found := false
	for _, row := range inv.SubRows {
		if row.Key == "stray.txt" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected stray.txt in inventory sub-rows; got %+v", inv.SubRows)
	}
}

func TestVerify_RendersMarkdownAndJSON(t *testing.T) {
	bundleDir := buildTestBundle(t)
	res, err := Verify(context.Background(), VerifyOptions{Input: summaryDirOf(t, bundleDir)})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	md := RenderMarkdown(res)
	if !strings.Contains(md, "Evidence verification") {
		t.Errorf("Markdown missing header; got %q", md)
	}
	if !strings.Contains(md, "Verification steps") {
		t.Errorf("Markdown missing steps section")
	}
	js, err := RenderJSON(res)
	if err != nil {
		t.Fatalf("RenderJSON: %v", err)
	}
	if !strings.Contains(string(js), `"steps":`) {
		t.Errorf("JSON output missing steps array")
	}
}

func TestVerify_EmptyInputErrors(t *testing.T) {
	if _, err := Verify(context.Background(), VerifyOptions{}); err == nil {
		t.Errorf("expected error for empty Input")
	}
}

// readManifestDigest computes "sha256:<hex>" of the bundle's
// manifest.json file. Test helper for cases that need the digest the
// predicate would carry for the (possibly mutated) manifest on disk.
func readManifestDigest(t *testing.T, bundleDir string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(bundleDir, "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	return attestation.HashBytesSHA256(body)
}

func TestCheckInventory_TamperedManifestDigestFails(t *testing.T) {
	bundleDir := buildTestBundle(t)
	summary := summaryDirOf(t, bundleDir)

	// Pass a digest that does not match manifest.json's actual sha256.
	// Simulates a producer rewriting the manifest after the predicate
	// was signed (or a bundle paired with the wrong predicate).
	rows, err := CheckInventory(context.Background(),
		&MaterializedBundle{BundleDir: summary},
		"sha256:0000000000000000000000000000000000000000000000000000000000000000")
	if err == nil {
		t.Fatalf("expected error for manifest-digest mismatch")
	}
	found := false
	for _, r := range rows {
		if r.Key == "manifest.json" && strings.Contains(r.Value, "sha256 mismatch") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected manifest.json sub-row reporting sha256 mismatch; got %+v", rows)
	}
}

func TestCheckInventory_RejectsTraversal(t *testing.T) {
	bundleDir := buildTestBundle(t)
	summary := summaryDirOf(t, bundleDir)

	// Replace manifest.json with one that names a path outside the
	// bundle, then compute its digest so the manifest-digest gate
	// passes and the per-entry traversal check is what fires.
	mfPath := filepath.Join(summary, "manifest.json")
	body := []byte(`{
  "schemaVersion": "1.0.0",
  "files": [
    {
      "path": "../../../etc/passwd",
      "size": 1,
      "sha256": "sha256:0000000000000000000000000000000000000000000000000000000000000000"
    }
  ]
}
`)
	if err := os.WriteFile(mfPath, body, 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	rows, err := CheckInventory(context.Background(),
		&MaterializedBundle{BundleDir: summary},
		readManifestDigest(t, summary))
	if err == nil {
		t.Fatalf("expected error for traversal entry")
	}
	found := false
	for _, r := range rows {
		if strings.Contains(r.Value, "not a local path") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected sub-row to report rejected traversal; got %+v", rows)
	}
}

func TestCheckInventory_RejectsUnsupportedSchema(t *testing.T) {
	bundleDir := buildTestBundle(t)
	summary := summaryDirOf(t, bundleDir)

	mfPath := filepath.Join(summary, "manifest.json")
	body := []byte(`{
  "schemaVersion": "2.0.0",
  "files": [{"path": "recipe.yaml", "size": 1, "sha256": "sha256:0"}]
}
`)
	if err := os.WriteFile(mfPath, body, 0o600); err != nil {
		t.Fatalf("write manifest: %v", err)
	}

	_, err := CheckInventory(context.Background(),
		&MaterializedBundle{BundleDir: summary},
		readManifestDigest(t, summary))
	if err == nil {
		t.Fatalf("expected error for unsupported manifest schemaVersion")
	}
	if !strings.Contains(err.Error(), "schemaVersion") {
		t.Errorf("expected error to mention schemaVersion; got %v", err)
	}
}

func TestCheckInventory_RespectsCancellation(t *testing.T) {
	bundleDir := buildTestBundle(t)
	summary := summaryDirOf(t, bundleDir)
	mat := &MaterializedBundle{BundleDir: summary}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := CheckInventory(ctx, mat, readManifestDigest(t, summary))
	if err == nil {
		t.Errorf("CheckInventory(canceled ctx) = nil, want error")
	}
}

func TestNormalizeInventoryHashError(t *testing.T) {
	helperTimeout := apperrors.New(apperrors.ErrCodeTimeout, "hash helper timed out")
	tests := []struct {
		name      string
		ctx       func(t *testing.T) context.Context
		wantCode  apperrors.ErrorCode
		wantCause error
		wantSame  bool
	}{
		{
			name:     "live caller preserves helper timeout",
			ctx:      func(*testing.T) context.Context { return context.Background() },
			wantCode: apperrors.ErrCodeTimeout,
			wantSame: true,
		},
		{
			name: "caller cancellation becomes canceled",
			ctx: func(*testing.T) context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			// A deliberate abort must NOT read as SERVICE_UNAVAILABLE: that is
			// the retryable bucket, and re-running a command the operator
			// stopped on purpose is the wrong remediation.
			wantCode:  apperrors.ErrCodeCanceled,
			wantCause: context.Canceled,
		},
		{
			name: "caller deadline stays unavailable (retryable)",
			ctx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
				t.Cleanup(cancel)
				return ctx
			},
			wantCode:  apperrors.ErrCodeUnavailable,
			wantCause: context.DeadlineExceeded,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := normalizeInventoryHashError(tt.ctx(t), helperTimeout)
			if errorstest.ReportedCode(got) != tt.wantCode {
				t.Fatalf("normalizeInventoryHashError() = %v, want code %s", got, tt.wantCode)
			}
			if tt.wantSame && got.Error() != helperTimeout.Error() {
				t.Fatalf("normalizeInventoryHashError() = %v, want original %v", got, helperTimeout)
			}
			if tt.wantCause != nil && !stderrors.Is(got, tt.wantCause) {
				t.Errorf("normalizeInventoryHashError() = %v, want cause %v", got, tt.wantCause)
			}
		})
	}
}

func TestIsInventoryAbortError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil},
		{name: "timeout", err: apperrors.New(apperrors.ErrCodeTimeout, "timed out"), want: true},
		{name: "unavailable", err: apperrors.New(apperrors.ErrCodeUnavailable, "canceled"), want: true},
		{name: "internal", err: apperrors.New(apperrors.ErrCodeInternal, "walk failed")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isInventoryAbortError(tt.err); got != tt.want {
				t.Errorf("isInventoryAbortError() = %t, want %t", got, tt.want)
			}
		})
	}
}

func TestRenderMarkdown_FailedStepDetailsListsFiles(t *testing.T) {
	// Build a result with a failed inventory step that carries per-file
	// sub-rows. The rendered Markdown must list the file names — not
	// just count them — so the maintainer can see what failed.
	r := &VerifyResult{
		Exit: ExitInvalid,
		Steps: []StepResult{
			{Step: 4, Name: "manifest-hash-check", Status: StepFailed,
				Detail: "manifest inventory check failed for 2 file(s)",
				SubRows: []KV{
					{Key: "ctrf/deployment.json", Value: "sha256 mismatch"},
					{Key: "stray.txt", Value: "file not in manifest.json (unsigned)"},
				}},
		},
	}
	md := RenderMarkdown(r)
	if !strings.Contains(md, "Failed check details") {
		t.Errorf("missing Failed check details section; got %q", md)
	}
	if !strings.Contains(md, "ctrf/deployment.json") {
		t.Errorf("rendered Markdown should name ctrf/deployment.json; got %q", md)
	}
	if !strings.Contains(md, "stray.txt") {
		t.Errorf("rendered Markdown should name stray.txt; got %q", md)
	}
}

// Sub-row values can quote report content, so each is escaped whatever the
// step's status.
func TestRenderMarkdown_StepDetailsEscapeValues(t *testing.T) {
	const raw = "report is not valid CTRF JSON: a|b\nc"
	const escaped = `report is not valid CTRF JSON: a\|b c`
	for _, status := range []StepStatus{StepFailed, StepInformational} {
		t.Run(string(status), func(t *testing.T) {
			r := &VerifyResult{Steps: []StepResult{{Step: stepRecount, Name: "results-recount", Status: status,
				SubRows: []KV{{Key: "ctrf/deployment.json", Value: raw}}}}}
			md := RenderMarkdown(r)
			if !strings.Contains(md, "`ctrf/deployment.json` — "+escaped+"\n") {
				t.Errorf("want the escaped value %q in:\n%s", escaped, md)
			}
		})
	}
}

func TestRenderMarkdown_HeaderDistinguishesFailedFromUnsigned(t *testing.T) {
	tests := []struct {
		name       string
		steps      []StepResult
		signer     *SignerClaims
		wantSub    string
		wantNotSub string
	}{
		{
			name:    "passed signature shows identity",
			steps:   []StepResult{{Step: stepSignature, Name: "signature-verify", Status: StepPassed}},
			signer:  &SignerClaims{Identity: "alice@example.com", Issuer: "https://issuer"},
			wantSub: "alice@example.com",
		},
		{
			name:    "skipped signature shows unsigned bundle",
			steps:   []StepResult{{Step: stepSignature, Name: "signature-verify", Status: StepSkipped}},
			wantSub: "unsigned bundle",
		},
		{
			name:       "failed signature does NOT claim unsigned",
			steps:      []StepResult{{Step: stepSignature, Name: "signature-verify", Status: StepFailed, Detail: "x"}},
			wantSub:    "signature verification failed",
			wantNotSub: "unsigned",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &VerifyResult{Steps: tt.steps, Signer: tt.signer}
			md := RenderMarkdown(r)
			if !strings.Contains(md, tt.wantSub) {
				t.Errorf("output should contain %q; got %q", tt.wantSub, md)
			}
			if tt.wantNotSub != "" && strings.Contains(md, tt.wantNotSub) {
				t.Errorf("output should NOT contain %q; got %q", tt.wantNotSub, md)
			}
		})
	}
}

func TestRenderMarkdown_NoFailedStepDetailsSectionWhenAllPass(t *testing.T) {
	r := &VerifyResult{
		Exit: ExitValidPassed,
		Steps: []StepResult{
			{Step: 1, Name: "materialize-bundle", Status: StepPassed},
		},
	}
	md := RenderMarkdown(r)
	if strings.Contains(md, "Failed check details") {
		t.Errorf("should not render Failed check details when nothing failed; got %q", md)
	}
}

func TestVerify_PredicateParseFailureRecordedAsPredicateStep(t *testing.T) {
	bundleDir := buildTestBundle(t)
	summary := summaryDirOf(t, bundleDir)

	// Corrupt the in-toto Statement so loadPredicate fails.
	if err := os.WriteFile(filepath.Join(summary, "statement.intoto.json"),
		[]byte("not json"), 0o600); err != nil {
		t.Fatalf("write statement: %v", err)
	}

	res, err := Verify(context.Background(), VerifyOptions{Input: summary})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.Exit != ExitInvalid {
		t.Errorf("Exit = %d, want %d", res.Exit, ExitInvalid)
	}
	pred := stepByNumber(t, res, stepPredicate)
	if pred.Status != StepFailed {
		t.Errorf("predicate step status = %v, want failed", pred.Status)
	}
	if pred.Name != "predicate-parse" {
		t.Errorf("predicate step name = %q, want predicate-parse", pred.Name)
	}
}

// TestVerifyResultCatalogDigest pins that CatalogDigest and ValidationPhases
// are read from the manifest-verified recipe.yaml, and are left empty when its
// bytes do not verify.
func TestVerifyResultCatalogDigest(t *testing.T) {
	catalogDigest := "sha256:" + strings.Repeat("c", 64)
	recorded := func(o *attestation.EmitOptions) {
		o.Recipe.Metadata.Catalog = &recipe.CatalogIdentity{Mode: recipe.CatalogModeLayered, Digest: catalogDigest}
	}
	tests := []struct {
		name       string
		override   func(*attestation.EmitOptions)
		tamper     bool
		wantDigest string
		wantPhases []string
	}{
		{
			name:       "recorded",
			override:   recorded,
			wantDigest: catalogDigest,
			wantPhases: []string{"deployment", "conformance", "performance"},
		},
		{
			name: "absent",
			override: func(o *attestation.EmitOptions) {
				o.Recipe.Metadata.Catalog = nil
				o.Recipe.Validation = nil
			},
		},
		{
			name: "two phases declared",
			override: func(o *attestation.EmitOptions) {
				recorded(o)
				o.Recipe.Validation.Performance = nil
				o.Phases = []validator.Phase{validator.PhaseDeployment, validator.PhaseConformance}
				o.PhaseResults = slices.DeleteFunc(o.PhaseResults, func(pr *validator.PhaseResult) bool {
					return pr.Phase == validator.PhasePerformance
				})
			},
			wantDigest: catalogDigest,
			wantPhases: []string{"deployment", "conformance"},
		},
		{
			name:     "recipe changed after the manifest was written",
			override: recorded,
			tamper:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := emitBaselineBundleWith(t, "all-pass", tt.override)
			if tt.tamper {
				path := filepath.Join(dir, attestation.RecipeFilename)
				body, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				edited := strings.Replace(string(body), catalogDigest, "sha256:"+strings.Repeat("d", 64), 1)
				if edited == string(body) {
					t.Fatal("recipe.yaml records no catalog digest to change")
				}
				if err = os.WriteFile(path, []byte(edited), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			result := verifyBundle(t, dir)
			if inventory := stepByNumber(t, result, stepInventory); (inventory.Status == StepPassed) == tt.tamper {
				t.Fatalf("manifest hash check = %s (%s), want passed %t", inventory.Status, inventory.Detail, !tt.tamper)
			}
			if result.CatalogDigest != tt.wantDigest {
				t.Errorf("CatalogDigest = %q, want %q", result.CatalogDigest, tt.wantDigest)
			}
			if !slices.Equal(result.ValidationPhases, tt.wantPhases) {
				t.Errorf("ValidationPhases = %q, want %q", result.ValidationPhases, tt.wantPhases)
			}
		})
	}
}

func TestVerify_WarnsOnExtraRecipeDocument(t *testing.T) {
	dir := summaryDirOf(t, buildTestBundle(t))
	body, err := os.ReadFile(filepath.Join(dir, attestation.RecipeFilename))
	if err != nil {
		t.Fatal(err)
	}
	rewriteBundleFile(t, dir, attestation.RecipeFilename, append(body, "---\nkind: Other\n"...))
	logs := loggingtest.CaptureText(t, slog.LevelWarn)

	if got := verifyBundle(t, dir).Exit; got != ExitValidPassed {
		t.Errorf("Exit = %d, want %d", got, ExitValidPassed)
	}
	want := "reading only the first document of the recipe of evidence " + strconv.Quote(dir)
	if got := strings.ReplaceAll(logs.String(), `\"`, `"`); !strings.Contains(got, want) {
		t.Errorf("logs = %s, want %s", got, want)
	}
}
