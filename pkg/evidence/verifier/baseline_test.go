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
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/snapshotter"
	"aicr.run/pkg/validator"
	"aicr.run/pkg/validator/baselinetest"
	"aicr.run/pkg/validator/catalog"
)

// baselineVersion pins every version the baseline's evidence records.
const baselineVersion = "0.0.0-baseline"

// Tokens for what moves between runs, or with the frozen recipe's canonical
// form, in the verifier's output: the bundle's temporary directory, the
// attestation time Emit takes from the clock, and the recipe and manifest
// digests.
const (
	bundleToken         = "<bundle>"
	attestedAtToken     = "<attested-at>"
	recipeDigestToken   = "<recipe-digest>"
	manifestDigestToken = "<manifest-digest>"
)

// tokenizeVerifyJSON replaces the values tokens stand for in RenderJSON output,
// keeping its formatting.
func tokenizeVerifyJSON(t *testing.T, data []byte, dir string) []byte {
	t.Helper()
	var doc struct {
		Predicate struct {
			AttestedAt string `json:"attestedAt"`
			Recipe     struct {
				Digest string `json:"digest"`
			} `json:"recipe"`
			Manifest struct {
				Digest string `json:"digest"`
			} `json:"manifest"`
		} `json:"predicate"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("decode the verifier output: %v", err)
	}
	for value, token := range map[string]string{
		dir:                           bundleToken,
		doc.Predicate.AttestedAt:      attestedAtToken,
		doc.Predicate.Recipe.Digest:   recipeDigestToken,
		doc.Predicate.Manifest.Digest: manifestDigestToken,
	} {
		if value != "" {
			data = bytes.ReplaceAll(data, []byte(value), []byte(token))
		}
	}
	return append(bytes.TrimRight(data, "\n"), '\n')
}

// emitBaselineBundle writes one baseline scenario's default (minimal, unsigned,
// unpushed) evidence bundle through attestation.Emit, as aicr validate
// --emit-attestation does, with a fixed BOM, and returns its directory.
func emitBaselineBundle(t *testing.T, scenario string) string {
	t.Helper()
	return emitBaselineBundleWith(t, scenario, nil)
}

// emitBaselineBundleWith is emitBaselineBundle with override, when not nil,
// applied to the options before Emit runs.
func emitBaselineBundleWith(t *testing.T, scenario string, override func(*attestation.EmitOptions)) string {
	t.Helper()
	ctx := t.Context()
	rec, err := recipe.LoadFromFileWithProvider(ctx, baselinetest.RecipePath(), "", baselineVersion, nil)
	if err != nil {
		t.Fatalf("load the frozen recipe: %v", err)
	}
	snap, err := snapshotter.LoadFromFile(ctx, filepath.Join(baselinetest.Dir(), "snapshot.yaml"))
	if err != nil {
		t.Fatalf("load the baseline snapshot: %v", err)
	}
	cat, err := catalog.LoadWithDataProvider(ctx, nil, baselineVersion, "")
	if err != nil {
		t.Fatalf("load the validator catalog: %v", err)
	}
	run := baselinetest.Load(t, scenario)
	results := make([]*validator.PhaseResult, 0, len(run.Phases))
	for _, p := range run.Phases {
		results = append(results, &validator.PhaseResult{Phase: validator.Phase(p.Phase), Status: p.Status, Report: p.Report})
	}
	dir := t.TempDir()
	bom := filepath.Join(dir, "bom.json")
	if err = os.WriteFile(bom, []byte(`{"bomFormat":"CycloneDX","specVersion":"1.6","version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := attestation.EmitOptions{
		OutDir: filepath.Join(dir, "evidence"), BOMPath: bom, NoSign: true,
		Recipe: rec, Snapshot: snap, PhaseResults: results, Catalog: cat,
		AICRVersion: baselineVersion, AICRCommit: "baseline",
	}
	if override != nil {
		override(&opts)
	}
	res, err := attestation.Emit(ctx, opts)
	if err != nil {
		t.Fatalf("emit the evidence bundle: %v", err)
	}
	return res.Bundle.SummaryDir
}

// TestBaselineVerify pins, for every baseline scenario, what aicr evidence
// verify reports for its unsigned default bundle.
func TestBaselineVerify(t *testing.T) {
	root := filepath.Join("testdata", "baseline")
	for _, scenario := range baselinetest.Scenarios(t) {
		t.Run(scenario, func(t *testing.T) {
			dir := emitBaselineBundle(t, scenario)
			result, err := Verify(t.Context(), VerifyOptions{Input: dir})
			if err != nil {
				t.Fatalf("verify: %v", err)
			}
			data, err := RenderJSON(result)
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			baselinetest.Compare(t, filepath.Join(root, scenario, "verify.json"), tokenizeVerifyJSON(t, data, dir))
		})
	}
	baselinetest.CheckScenarioSet(t, root)
}
