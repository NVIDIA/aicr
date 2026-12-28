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

package attestation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	stderrors "errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/defaults"
	apperrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/fingerprint"
	"aicr.run/pkg/header"
	"aicr.run/pkg/measurement"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/snapshotter"
	"aicr.run/pkg/validator"
	"aicr.run/pkg/validator/ctrf"
)

// buildTestRecipeYAML carries metadata.catalog so its V4 and V3 digests differ.
var buildTestRecipeYAML = []byte("apiVersion: " + header.GroupVersionV1 + "\nkind: RecipeResult\nmetadata:\n  catalog:\n    mode: embedded\n    digest: sha256:" + strings.Repeat("a", 64) + "\n")

func TestBuild_RejectsMissingRequiredFields(t *testing.T) {
	cases := []struct {
		name string
		opts BuildOptions
	}{
		{"no OutputDir", BuildOptions{Recipe: &recipe.RecipeResult{}, RecipeYAML: []byte("a: b"), SnapshotYAML: []byte("a: b"), BOM: BOMInputs{Body: []byte("{}")}}},
		{"no Recipe", BuildOptions{OutputDir: "/tmp/x", RecipeYAML: []byte("a: b"), SnapshotYAML: []byte("a: b"), BOM: BOMInputs{Body: []byte("{}")}}},
		{"no RecipeYAML", BuildOptions{OutputDir: "/tmp/x", Recipe: &recipe.RecipeResult{}, SnapshotYAML: []byte("a: b"), BOM: BOMInputs{Body: []byte("{}")}}},
		{"no SnapshotYAML", BuildOptions{OutputDir: "/tmp/x", Recipe: &recipe.RecipeResult{}, RecipeYAML: []byte("a: b"), BOM: BOMInputs{Body: []byte("{}")}}},
		{"no BOM body", BuildOptions{OutputDir: "/tmp/x", Recipe: &recipe.RecipeResult{}, RecipeYAML: []byte("a: b"), SnapshotYAML: []byte("a: b")}},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Build(context.Background(), tt.opts); err == nil {
				t.Errorf("expected error for missing required field")
			}
		})
	}
}

func TestBuild_OptInOnlyServiceIsNotInferable(t *testing.T) {
	t.Log("Building evidence for the generic GB300 recipe against a metal3 snapshot")
	rec := &recipe.RecipeResult{
		Kind:       "RecipeResult",
		APIVersion: header.GroupVersionV1,
		Criteria: &recipe.Criteria{
			Service:     recipe.CriteriaServiceGeneric,
			Accelerator: recipe.CriteriaAcceleratorGB300,
			OS:          recipe.CriteriaOSUbuntu,
			Intent:      recipe.CriteriaIntentTraining,
		},
	}
	snap := &snapshotter.Snapshot{Measurements: []*measurement.Measurement{
		measurement.NewMeasurement(measurement.TypeK8s).WithSubtypeBuilder(
			measurement.NewSubtypeBuilder("node").Set("provider", measurement.Str("metal3")),
		).Build(),
	}}
	bundle, err := Build(context.Background(), BuildOptions{
		OutputDir:    t.TempDir(),
		Recipe:       rec,
		RecipeYAML:   []byte("apiVersion: " + header.GroupVersionV1 + "\nkind: RecipeResult\n"),
		Snapshot:     snap,
		SnapshotYAML: []byte("measurements: []\n"),
		BOM:          BOMInputs{Body: []byte(`{"bomFormat":"CycloneDX","specVersion":"1.6","components":[]}`), CycloneDXVersion: "1.6"},
		AICRVersion:  "v0.22.0",
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	t.Log("Testing that the predicate qualifies the recipe and records the observed provider")
	cm := bundle.Predicate.CriteriaMatch
	if !cm.Matched {
		t.Errorf("CriteriaMatch.Matched = false, want true; perDimension = %+v", cm.PerDimension)
	}
	service, ok := cm.Find(fingerprint.DimensionService)
	if !ok {
		t.Fatalf("service dimension missing from %+v", cm.PerDimension)
	}
	if service.Match != fingerprint.DimensionNotInferable || service.RecipeRequires != "generic" || service.FingerprintProvides != "metal3" {
		t.Errorf("service diff = %+v, want not-inferable generic/metal3", service)
	}
}

func TestBuild_HappyPathWritesExpectedTree(t *testing.T) {
	dir := t.TempDir()
	rec := &recipe.RecipeResult{
		Kind:       "RecipeResult",
		APIVersion: header.GroupVersionV1,
		Criteria: &recipe.Criteria{
			Service:     recipe.CriteriaServiceEKS,
			Accelerator: recipe.CriteriaAcceleratorH100,
			OS:          "ubuntu",
			Intent:      "training",
		},
	}
	snap := &snapshotter.Snapshot{}

	bom := []byte(`{"bomFormat":"CycloneDX","specVersion":"1.6","components":[{"name":"a"},{"name":"b"}]}`)
	report := &ctrf.Report{}
	report.Results.Summary = ctrf.Summary{Tests: 3, Passed: 2, Failed: 1, Skipped: 0}
	phaseResults := []*validator.PhaseResult{
		{Phase: validator.PhaseDeployment, Status: "passed", Report: report, Duration: time.Second},
	}

	bundle, err := Build(context.Background(), BuildOptions{
		OutputDir:    dir,
		Recipe:       rec,
		RecipeYAML:   buildTestRecipeYAML,
		Snapshot:     snap,
		SnapshotYAML: []byte("measurements: []\n"),
		BOM:          BOMInputs{Body: bom, CycloneDXVersion: "1.6"},
		PhaseResults: phaseResults,
		AICRVersion:  "v0.13.0",
		AttestedAt:   time.Date(2026, 5, 8, 10, 23, 11, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	if bundle.RecipeName != "h100-eks-ubuntu-training" {
		t.Errorf("RecipeName = %q, want h100-eks-ubuntu-training", bundle.RecipeName)
	}

	mustReadFile(t, filepath.Join(bundle.SummaryDir, RecipeFilename))
	mustReadFile(t, filepath.Join(bundle.SummaryDir, SnapshotFilename))
	mustReadFile(t, filepath.Join(bundle.SummaryDir, BOMFilename))
	mustReadFile(t, filepath.Join(bundle.SummaryDir, "ctrf", "deployment.json"))

	manifestBytes := mustReadFile(t, filepath.Join(bundle.SummaryDir, ManifestFilename))
	var m Manifest
	if err := json.Unmarshal(manifestBytes, &m); err != nil {
		t.Fatalf("manifest unmarshal: %v", err)
	}
	if len(m.Files) == 0 {
		t.Errorf("manifest has no files")
	}
	for _, f := range m.Files {
		body := mustReadFile(t, filepath.Join(bundle.SummaryDir, f.Path))
		want := "sha256:" + hex.EncodeToString(sha256ToBytes(body))
		if f.SHA256 != want {
			t.Errorf("manifest hash mismatch for %s: got %s want %s", f.Path, f.SHA256, want)
		}
	}

	wantDigest := "sha256:" + hex.EncodeToString(sha256OfFile(t, filepath.Join(bundle.SummaryDir, ManifestFilename)))
	if bundle.Predicate.Manifest.Digest != wantDigest {
		t.Errorf("predicate manifest digest mismatch: got %s want %s", bundle.Predicate.Manifest.Digest, wantDigest)
	}
	if bundle.Predicate.Manifest.FileCount != len(m.Files) {
		t.Errorf("predicate manifest fileCount = %d, want %d", bundle.Predicate.Manifest.FileCount, len(m.Files))
	}

	// fingerprint.Match treats empty fingerprint slots as "unknown" rather
	// than "mismatch", so Matched stays true here.
	if !bundle.Predicate.CriteriaMatch.Matched {
		t.Errorf("expected matched=true when fingerprint is empty (unknowns are tolerated)")
	}
	accel, ok := bundle.Predicate.CriteriaMatch.Find(fingerprint.DimensionAccelerator)
	if !ok {
		t.Errorf("expected accelerator entry in PerDimension")
	} else if accel.Match != fingerprint.DimensionUnknown {
		t.Errorf("accelerator without fingerprint should be unknown; got %v", accel.Match)
	}

	// The recipe carries metadata.catalog, as CLI and SDK recipes do, so
	// the V4 digest differs from V3 and a regression to V3 is visible.
	wantV4, _ := SubjectDigestV4(buildTestRecipeYAML)
	v3, _ := SubjectDigestV3(buildTestRecipeYAML)
	if bundle.SubjectDigest != wantV4 || bundle.SubjectDigest == v3 {
		t.Errorf("subject digest = %s, want the V4 digest %s (V3 is %s)", bundle.SubjectDigest, wantV4, v3)
	}

	var stmt map[string]any
	if err := json.Unmarshal(bundle.StatementJSON, &stmt); err != nil {
		t.Fatalf("statement unmarshal: %v", err)
	}
	if stmt["predicateType"] != PredicateTypeV4 {
		t.Errorf("statement predicateType = %v, want %v", stmt["predicateType"], PredicateTypeV4)
	}

	if bundle.Predicate.BOM.ImageCount != 2 {
		t.Errorf("BOM imageCount = %d, want 2", bundle.Predicate.BOM.ImageCount)
	}
	if bundle.Predicate.BOM.Format != BOMFormat {
		t.Errorf("BOM format = %q", bundle.Predicate.BOM.Format)
	}
}

func TestBuild_RejectsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Build(ctx, BuildOptions{
		OutputDir:    t.TempDir(),
		Recipe:       &recipe.RecipeResult{Criteria: &recipe.Criteria{Accelerator: "h100"}},
		RecipeYAML:   []byte("a: b\n"),
		Snapshot:     &snapshotter.Snapshot{},
		SnapshotYAML: []byte("a: b\n"),
		BOM:          BOMInputs{Body: []byte("{}"), CycloneDXVersion: "1.6"},
	})
	if err == nil {
		t.Errorf("expected error on canceled context")
	}
}

func TestNormalizeManifestBuildError(t *testing.T) {
	helperTimeout := apperrors.New(apperrors.ErrCodeTimeout, "manifest helper timed out")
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
			name: "caller cancellation becomes unavailable",
			ctx: func(*testing.T) context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			wantCode:  apperrors.ErrCodeUnavailable,
			wantCause: context.Canceled,
		},
		{
			name: "caller deadline becomes unavailable",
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
			got := normalizeManifestBuildError(tt.ctx(t), helperTimeout)
			if errorstest.ReportedCode(got) != tt.wantCode {
				t.Fatalf("normalizeManifestBuildError() = %v, want code %s", got, tt.wantCode)
			}
			if tt.wantSame && got.Error() != helperTimeout.Error() {
				t.Fatalf("normalizeManifestBuildError() = %v, want original %v", got, helperTimeout)
			}
			if tt.wantCause != nil && !stderrors.Is(got, tt.wantCause) {
				t.Errorf("normalizeManifestBuildError() = %v, want cause %v", got, tt.wantCause)
			}
		})
	}
}

func TestNoOpSigner_ProducesEmptyBundle(t *testing.T) {
	res, err := NoOpSigner{}.Sign(context.Background(), []byte("any"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(res.BundleJSON) != 0 {
		t.Errorf("expected empty BundleJSON for NoOpSigner, got %d bytes", len(res.BundleJSON))
	}
}

func TestSignBundle_NoOpDoesNotWriteAttestation(t *testing.T) {
	dir := t.TempDir()
	bundle := &Bundle{
		SummaryDir:    dir,
		StatementJSON: []byte("{}"),
	}
	if _, err := SignBundle(context.Background(), bundle, NoOpSigner{}); err != nil {
		t.Fatalf("SignBundle: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, AttestationFilename)); !os.IsNotExist(err) {
		t.Errorf("NoOpSigner should not write attestation file; stat err=%v", err)
	}
}

func TestBuild_WritesUnsignedStatement(t *testing.T) {
	dir := t.TempDir()
	rec := &recipe.RecipeResult{Criteria: &recipe.Criteria{Accelerator: "h100"}}
	bundle, err := Build(context.Background(), BuildOptions{
		OutputDir:    dir,
		Recipe:       rec,
		RecipeYAML:   []byte("a: b\n"),
		Snapshot:     &snapshotter.Snapshot{},
		SnapshotYAML: []byte("a: b\n"),
		BOM:          BOMInputs{Body: []byte("{}"), CycloneDXVersion: "1.6"},
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	stmtPath := filepath.Join(bundle.SummaryDir, StatementFilename)
	onDisk, err := os.ReadFile(stmtPath)
	if err != nil {
		t.Fatalf("expected unsigned statement on disk: %v", err)
	}
	if string(onDisk) != string(bundle.StatementJSON) {
		t.Errorf("on-disk statement diverges from bundle.StatementJSON")
	}

	// statement.intoto.json must NOT appear in the manifest (it's
	// outside the integrity chain — its hash derives from the manifest
	// digest, not the other way around).
	manifestBody := mustReadFile(t, filepath.Join(bundle.SummaryDir, ManifestFilename))
	var m Manifest
	if jErr := json.Unmarshal(manifestBody, &m); jErr != nil {
		t.Fatalf("unmarshal manifest: %v", jErr)
	}
	for _, f := range m.Files {
		if f.Path == StatementFilename || f.Path == AttestationFilename {
			t.Errorf("manifest must not enumerate %s", f.Path)
		}
	}
}

func TestRecipeNameFor_NilAndEmpty(t *testing.T) {
	if got := RecipeNameFor(nil); got != "" {
		t.Errorf("nil RecipeResult: got %q, want empty", got)
	}
	if got := RecipeNameFor(&recipe.RecipeResult{}); got != "" {
		t.Errorf("nil Criteria: got %q, want empty", got)
	}
	if got := RecipeNameFor(&recipe.RecipeResult{Criteria: &recipe.Criteria{}}); got != "recipe" {
		t.Errorf("empty Criteria: got %q, want %q", got, "recipe")
	}
	if got := RecipeNameFor(&recipe.RecipeResult{Criteria: &recipe.Criteria{
		Service: "any", Accelerator: "any",
	}}); got != "recipe" {
		t.Errorf("all-any Criteria: got %q, want %q", got, "recipe")
	}
}

func TestCriteriaOf_Nil(t *testing.T) {
	if criteriaOf(nil) != nil {
		t.Errorf("nil RecipeResult should yield nil criteria")
	}
}

func TestCountBOMComponents_MalformedErrors(t *testing.T) {
	if _, err := countBOMComponents([]byte("not json")); err == nil {
		t.Errorf("expected error on malformed BOM JSON")
	}
}

func TestCountBOMComponents_EmptyComponents(t *testing.T) {
	count, err := countBOMComponents([]byte(`{"bomFormat":"CycloneDX"}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if count != 0 {
		t.Errorf("count = %d, want 0", count)
	}
}

func TestBuild_RejectsMalformedBOM(t *testing.T) {
	rec := &recipe.RecipeResult{Criteria: &recipe.Criteria{Accelerator: "h100"}}
	_, err := Build(context.Background(), BuildOptions{
		OutputDir:    t.TempDir(),
		Recipe:       rec,
		RecipeYAML:   []byte("a: b\n"),
		Snapshot:     &snapshotter.Snapshot{},
		SnapshotYAML: []byte("a: b\n"),
		BOM:          BOMInputs{Body: []byte("not json"), CycloneDXVersion: "1.6"},
	})
	if err == nil {
		t.Errorf("expected error on malformed BOM")
	}
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return body
}

func sha256OfFile(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	h := sha256.Sum256(body)
	return h[:]
}

func contains(haystack []byte, needle string) bool {
	return indexOf(haystack, []byte(needle)) >= 0
}

func indexOf(haystack, needle []byte) int {
	if len(needle) == 0 {
		return 0
	}
	for i := 0; i+len(needle) <= len(haystack); i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func TestRecipeNameFor_Profiled(t *testing.T) {
	tests := []struct {
		name   string
		recipe *recipe.RecipeResult
		want   string
	}{
		{
			name: "profiled recipe appends lowercase segment",
			recipe: &recipe.RecipeResult{
				Criteria: &recipe.Criteria{
					Service: "aks", Accelerator: "h100", OS: "ubuntu", Intent: "training",
				},
				Metadata: recipe.RecipeResultMetadata{SelectedProfile: &recipe.SelectedProfile{
					Name: "gpuStack", Value: "operator-managed",
				}},
			},
			want: "h100-aks-ubuntu-training-gpustack-operator-managed",
		},
		{
			name: "default profile value still suffixed",
			recipe: &recipe.RecipeResult{
				Criteria: &recipe.Criteria{
					Service: "aks", Accelerator: "h100", OS: "ubuntu", Intent: "training",
				},
				Metadata: recipe.RecipeResultMetadata{SelectedProfile: &recipe.SelectedProfile{
					Name: "gpuStack", Value: "azure-managed",
				}},
			},
			want: "h100-aks-ubuntu-training-gpustack-azure-managed",
		},
		{
			name: "invalid selection fails closed to empty name",
			recipe: &recipe.RecipeResult{
				Criteria: &recipe.Criteria{
					Service: "aks", Accelerator: "h100", Intent: "training",
				},
				Metadata: recipe.RecipeResultMetadata{SelectedProfile: &recipe.SelectedProfile{
					Name: "gpu stack", Value: "operator",
				}},
			},
			want: "",
		},
		{
			name: "unprofiled recipe unchanged",
			recipe: &recipe.RecipeResult{
				Criteria: &recipe.Criteria{
					Service: "aks", Accelerator: "h100", OS: "ubuntu", Intent: "training",
				},
			},
			want: "h100-aks-ubuntu-training",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := RecipeNameFor(tt.recipe); got != tt.want {
				t.Errorf("RecipeNameFor() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestProfileSegment(t *testing.T) {
	tests := []struct {
		name    string
		sp      *recipe.SelectedProfile
		want    string
		wantErr bool
	}{
		{"nil selection is empty", nil, "", false},
		{"mixed case lowered", &recipe.SelectedProfile{Name: "gpuStack", Value: "Azure-Managed"}, "gpustack-azure-managed", false},
		{"already lowercase", &recipe.SelectedProfile{Name: "gpustack", Value: "operator-managed"}, "gpustack-operator-managed", false},
		{"invalid characters rejected", &recipe.SelectedProfile{Name: "gpu stack", Value: "operator"}, "", true},
		{"embedded equals rejected", &recipe.SelectedProfile{Name: "gpu=stack", Value: "operator"}, "", true},
		{"empty value rejected", &recipe.SelectedProfile{Name: "gpuStack", Value: ""}, "", true},
		{"empty name rejected", &recipe.SelectedProfile{Name: "", Value: "operator"}, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ProfileSegment(tt.sp)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ProfileSegment() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				if errorstest.ReportedCode(err) != apperrors.ErrCodeInvalidRequest {
					t.Errorf("error code = %v, want ErrCodeInvalidRequest", err)
				}
				return
			}
			if got != tt.want {
				t.Errorf("ProfileSegment() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestProfileSelectionString(t *testing.T) {
	if got := ProfileSelectionString(nil); got != "" {
		t.Errorf("nil recipe: got %q, want empty", got)
	}
	if got := ProfileSelectionString(&recipe.RecipeResult{}); got != "" {
		t.Errorf("unprofiled recipe: got %q, want empty", got)
	}
	profiled := &recipe.RecipeResult{
		Metadata: recipe.RecipeResultMetadata{SelectedProfile: &recipe.SelectedProfile{
			Name: "gpuStack", Value: "operator-managed",
		}},
	}
	if got := ProfileSelectionString(profiled); got != "gpuStack=operator-managed" {
		t.Errorf("profiled recipe: got %q, want %q", got, "gpuStack=operator-managed")
	}
}

// TestBuild_PhaseSummaryCountsOther covers issue #3709: a check that ended
// without a verdict is counted in the signed phase summary, and a phase with
// none serializes without the field, as before schema 1.1.0. The counts come
// from the report's tests, not its summary block, which these reports leave
// zero.
func TestBuild_PhaseSummaryCountsOther(t *testing.T) {
	tests := []struct {
		name       string
		statuses   []string
		wantPassed int
		wantOther  int
	}{
		{"one other result", []string{ctrf.StatusPassed, ctrf.StatusPassed, ctrf.StatusOther}, 2, 1},
		{"no other result", []string{ctrf.StatusPassed, ctrf.StatusPassed}, 2, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			report := &ctrf.Report{}
			for i, status := range tt.statuses {
				report.Results.Tests = append(report.Results.Tests,
					ctrf.TestResult{Name: "check-" + strconv.Itoa(i), Status: status})
			}
			bundle, err := Build(context.Background(), BuildOptions{
				OutputDir:    t.TempDir(),
				Recipe:       &recipe.RecipeResult{Criteria: &recipe.Criteria{Accelerator: "h100"}},
				RecipeYAML:   []byte("a: b\n"),
				Snapshot:     &snapshotter.Snapshot{},
				SnapshotYAML: []byte("a: b\n"),
				BOM:          BOMInputs{Body: []byte("{}"), CycloneDXVersion: "1.6"},
				PhaseResults: []*validator.PhaseResult{{Phase: validator.PhasePerformance, Report: report}},
			})
			if err != nil {
				t.Fatalf("Build: %v", err)
			}
			got := bundle.Predicate.Phases[PhasePerformance]
			if got.Other != tt.wantOther || got.Passed != tt.wantPassed {
				t.Errorf("phase summary = %+v, want other=%d passed=%d", got, tt.wantOther, tt.wantPassed)
			}
			// A literal, not the constant, so a schema bump is a deliberate
			// edit here: the other count arrived in 1.1.0, and 1.2.0 counts it
			// from the tests.
			if bundle.Predicate.SchemaVersion != "1.2.0" {
				t.Errorf("schemaVersion = %q, want 1.2.0", bundle.Predicate.SchemaVersion)
			}
			body, err := json.Marshal(bundle.Predicate.Phases[PhasePerformance])
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]any
			if err = json.Unmarshal(body, &fields); err != nil {
				t.Fatal(err)
			}
			if _, has := fields["other"]; has != (tt.wantOther > 0) {
				t.Errorf("serialized phase %s: other present = %v, want %v", body, has, tt.wantOther > 0)
			}
		})
	}
}

// minimalBuildOptions is the smallest BuildOptions Build accepts, with one
// report per phase.
func minimalBuildOptions(dir string, phases ...validator.Phase) BuildOptions {
	results := make([]*validator.PhaseResult, 0, len(phases))
	for _, p := range phases {
		results = append(results, &validator.PhaseResult{Phase: p, Status: ctrf.StatusPassed, Report: &ctrf.Report{}})
	}
	return BuildOptions{
		OutputDir: dir,
		Recipe: &recipe.RecipeResult{
			Kind:       "RecipeResult",
			APIVersion: header.GroupVersionV1,
			Criteria:   &recipe.Criteria{Service: recipe.CriteriaServiceEKS},
		},
		RecipeYAML:   buildTestRecipeYAML,
		SnapshotYAML: []byte("measurements: []\n"),
		BOM:          BOMInputs{Body: []byte(`{"components":[]}`), CycloneDXVersion: "1.6"},
		PhaseResults: results,
	}
}

func TestBuild_ReusedOutputDirDropsStaleReports(t *testing.T) {
	dir := t.TempDir()
	if _, err := Build(t.Context(), minimalBuildOptions(dir, validator.PhaseDeployment, validator.PhasePerformance)); err != nil {
		t.Fatalf("first Build: %v", err)
	}
	bundle, err := Build(t.Context(), minimalBuildOptions(dir, validator.PhaseDeployment))
	if err != nil {
		t.Fatalf("second Build: %v", err)
	}

	stale := CTRFRelPath(PhasePerformance)
	if _, err = os.Stat(filepath.Join(bundle.SummaryDir, filepath.FromSlash(stale))); !os.IsNotExist(err) {
		t.Errorf("Stat(%s) = %v, want not exist", stale, err)
	}
	manifest, err := os.ReadFile(filepath.Join(bundle.SummaryDir, ManifestFilename))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(manifest), stale) {
		t.Errorf("manifest.json still lists %s:\n%s", stale, manifest)
	}
	if !strings.Contains(string(manifest), CTRFRelPath(PhaseDeployment)) {
		t.Errorf("manifest.json does not list the deployment report:\n%s", manifest)
	}
}

func TestBuild_ReportSizeLimit(t *testing.T) {
	// withReport gives the run one report whose check message is n bytes.
	withReport := func(dir string, n int) BuildOptions {
		opts := minimalBuildOptions(dir, validator.PhaseDeployment)
		opts.PhaseResults[0].Report.Results.Tests = []ctrf.TestResult{
			{Name: "deployment-check", Status: ctrf.StatusPassed, Message: strings.Repeat("a", n)},
		}
		return opts
	}
	bundle, err := Build(t.Context(), withReport(t.TempDir(), 1))
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	info, err := os.Stat(filepath.Join(bundle.SummaryDir, filepath.FromSlash(CTRFRelPath(PhaseDeployment))))
	if err != nil {
		t.Fatal(err)
	}
	atLimit := int(defaults.MaxAttestationFileBytes-info.Size()) + 1

	tests := []struct {
		name    string
		message int
		wantErr bool
	}{
		{"at the limit", atLimit, false},
		{"one byte over", atLimit + 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			_, err := Build(t.Context(), withReport(dir, tt.message))
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("Build: %v", err)
				}
				return
			}
			for _, want := range []string{
				string(PhaseDeployment),
				strconv.FormatInt(defaults.MaxAttestationFileBytes+1, 10),
				strconv.FormatInt(defaults.MaxAttestationFileBytes, 10),
			} {
				errorstest.WantError(t, err, apperrors.ErrCodeInvalidRequest, want)
			}
			entries, readErr := os.ReadDir(dir)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if len(entries) != 0 {
				t.Errorf("OutputDir holds %v, want nothing written", entries)
			}
		})
	}
}
