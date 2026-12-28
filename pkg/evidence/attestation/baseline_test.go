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
	"os"
	"path/filepath"
	"testing"
	"time"

	"aicr.run/pkg/recipe"
	"aicr.run/pkg/serializer"
	"aicr.run/pkg/snapshotter"
	"aicr.run/pkg/validator"
	"aicr.run/pkg/validator/baselinetest"
	"aicr.run/pkg/validator/catalog"
)

// baselineVersion pins every version the baseline's evidence records.
const baselineVersion = "0.0.0-baseline"

// baselineBOM is the fixed BOM body the baseline's bundles carry, in place of
// BuildAutoBOM's, whose serial number and timestamp change on every run.
const baselineBOM = `{"bomFormat":"CycloneDX","specVersion":"1.6","version":1}`

// baselineInputs loads the frozen recipe, the baseline snapshot and one
// baseline scenario's phase results.
func baselineInputs(t *testing.T, scenario string) (*recipe.RecipeResult, *snapshotter.Snapshot, []*validator.PhaseResult) {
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
	run := baselinetest.Load(t, scenario)
	results := make([]*validator.PhaseResult, 0, len(run.Phases))
	for _, p := range run.Phases {
		results = append(results, &validator.PhaseResult{Phase: validator.Phase(p.Phase), Status: p.Status, Report: p.Report})
	}
	return rec, snap, results
}

// buildBaselineBundle builds the default (minimal) evidence bundle for one
// baseline scenario as Emit does, with a fixed BOM and attestation time.
func buildBaselineBundle(t *testing.T, scenario string) (string, *Bundle) {
	t.Helper()
	ctx := t.Context()
	rec, snap, results := baselineInputs(t, scenario)
	cat, err := catalog.LoadWithDataProvider(ctx, nil, baselineVersion, "")
	if err != nil {
		t.Fatalf("load the validator catalog: %v", err)
	}

	snapshotForBundle, phaseResults, redaction := applyRedaction(EmitOptions{Recipe: rec, Snapshot: snap, PhaseResults: results})
	recipeYAML, err := serializer.MarshalYAMLDeterministic(rec)
	if err != nil {
		t.Fatal(err)
	}
	snapshotYAML, err := serializer.MarshalYAMLDeterministic(snapshotForBundle)
	if err != nil {
		t.Fatal(err)
	}
	attestedAt, err := time.Parse(time.RFC3339, baselinetest.FixedTime)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bundle, err := Build(context.WithoutCancel(ctx), BuildOptions{
		OutputDir:               dir,
		Recipe:                  rec,
		RecipeYAML:              recipeYAML,
		Snapshot:                snap,
		SnapshotYAML:            snapshotYAML,
		BOM:                     BOMInputs{Body: []byte(baselineBOM), CycloneDXVersion: DefaultCycloneDXVersion},
		PhaseResults:            phaseResults,
		AICRVersion:             baselineVersion,
		AICRCommit:              "baseline",
		ValidatorCatalogVersion: CatalogVersion(cat),
		ValidatorImages:         ValidatorImagesForPredicate(bundledReports(phaseResults)),
		Redaction:               redaction,
		AttestedAt:              attestedAt,
	})
	if err != nil {
		t.Fatalf("build the evidence bundle: %v", err)
	}
	return dir, bundle
}

// Tokens for the predicate's digests that move with the frozen recipe's
// canonical form rather than with validation behavior.
const (
	recipeDigestToken   = "<recipe-digest>"
	manifestDigestToken = "<manifest-digest>"
)

// baselinePredicate is a bundle's predicate type and predicate, with the
// recipe and manifest digests replaced by tokens. The per-phase CTRF digests
// and the BOM digest stay: their inputs are fixed, and the recount reads them.
func baselinePredicate(b *Bundle) any {
	p := *b.Predicate
	p.Recipe.Digest = recipeDigestToken
	p.Manifest.Digest = manifestDigestToken
	return struct {
		PredicateType string     `json:"predicateType"`
		Predicate     *Predicate `json:"predicate"`
	}{b.PredicateType, &p}
}

// TestBaselinePredicate pins, for every baseline scenario, the predicate of the
// default minimal evidence bundle and the redacted reports the bundle carries.
func TestBaselinePredicate(t *testing.T) {
	root := filepath.Join("testdata", "baseline")
	for _, scenario := range baselinetest.Scenarios(t) {
		t.Run(scenario, func(t *testing.T) {
			_, bundle := buildBaselineBundle(t, scenario)
			golden := filepath.Join(root, scenario)
			baselinetest.Compare(t, filepath.Join(golden, "predicate.json"), baselinetest.MarshalGolden(t, baselinePredicate(bundle)))
			ctrfDir := filepath.Join(bundle.SummaryDir, "ctrf")
			entries, err := os.ReadDir(ctrfDir)
			if err != nil {
				t.Fatalf("read the bundled reports: %v", err)
			}
			for _, e := range entries {
				data, err := os.ReadFile(filepath.Join(ctrfDir, e.Name()))
				if err != nil {
					t.Fatal(err)
				}
				baselinetest.Compare(t, filepath.Join(golden, "ctrf", e.Name()), data)
			}
		})
	}
	baselinetest.CheckScenarioSet(t, root)
}
