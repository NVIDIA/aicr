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

package v1

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"aicr.run/pkg/recipe"
	"aicr.run/pkg/serializer"
	"aicr.run/pkg/validator/baselinetest"
)

// baselineRecipe is the representative recipe the validation baseline runs
// its scenarios on; baselinetest.RecipePath holds its frozen copy.
const baselineRecipe = "h100-eks-ubuntu-training-kubeflow"

const refreezeEnv = "AICR_REFREEZE_BASELINE_RECIPE"

// baselinePhase is one validation phase's checks in a declared-checks row.
type baselinePhase struct {
	Phase  string   `json:"phase"`
	Checks []string `json:"checks"`
}

// declaredChecks returns a recipe's declared checks per phase, in
// pkg/validator's PhaseOrder with readiness first, leaving out empty phases.
func declaredChecks(t *testing.T, r *recipe.RecipeResult) []baselinePhase {
	t.Helper()
	input, err := ToValidationInputWithContext(context.Background(), r)
	if err != nil {
		t.Fatalf("validation input: %v", err)
	}
	if input == nil {
		return nil
	}
	var rows []baselinePhase
	for _, p := range []struct {
		name  string
		phase *ValidationPhase
	}{
		{"readiness", input.Config.Readiness},
		{"deployment", input.Config.Deployment},
		{"conformance", input.Config.Conformance},
		{"performance", input.Config.Performance},
	} {
		if p.phase != nil && len(p.phase.Checks) > 0 {
			rows = append(rows, baselinePhase{Phase: p.name, Checks: p.phase.Checks})
		}
	}
	return rows
}

func resolveBaselineLeaves(t *testing.T) []recipe.ResolvedLeaf {
	t.Helper()
	leaves, err := recipe.ResolveLeaves(context.Background(), recipe.ResolveLeavesOptions{Version: "0.0.0-baseline"})
	if err != nil {
		t.Fatalf("resolve leaves: %v", err)
	}
	for _, leaf := range leaves {
		if leaf.Err != nil {
			t.Errorf("leaf %s does not resolve: %v", leaf.Entry.Name, leaf.Err)
		}
	}
	return leaves
}

// TestBaselineDeclaredChecks pins every stock leaf recipe's declared checks per
// phase, the table #3923's validation baseline measures deltas against.
func TestBaselineDeclaredChecks(t *testing.T) {
	type row struct {
		Leaf   string          `json:"leaf"`
		Phases []baselinePhase `json:"phases"`
	}
	var table []row
	for _, leaf := range resolveBaselineLeaves(t) {
		if leaf.Err != nil {
			continue
		}
		table = append(table, row{Leaf: leaf.Entry.Name, Phases: declaredChecks(t, leaf.Result)})
	}
	slices.SortFunc(table, func(a, b row) int {
		switch {
		case a.Leaf < b.Leaf:
			return -1
		case a.Leaf > b.Leaf:
			return 1
		}
		return 0
	})
	got, err := serializer.MarshalYAMLDeterministic(table)
	if err != nil {
		t.Fatalf("marshal declared checks: %v", err)
	}
	baselinetest.Compare(t, filepath.Join("testdata", "baseline", "declared-checks.yaml"), got)
}

// TestBaselineFrozenRecipeMatchesLiveLeaf keeps the frozen representative
// recipe honest: its declared checks must match the live leaf's. Set
// AICR_REFREEZE_BASELINE_RECIPE=1 to rewrite the frozen copy from the live leaf.
func TestBaselineFrozenRecipeMatchesLiveLeaf(t *testing.T) {
	var live *recipe.RecipeResult
	for _, leaf := range resolveBaselineLeaves(t) {
		if leaf.Entry.Name == baselineRecipe {
			live = leaf.Result
		}
	}
	if live == nil {
		t.Fatalf("leaf %s not found", baselineRecipe)
	}
	if os.Getenv(refreezeEnv) == "1" {
		data, err := serializer.MarshalYAMLDeterministic(live)
		if err != nil {
			t.Fatalf("marshal %s: %v", baselineRecipe, err)
		}
		if err := os.MkdirAll(filepath.Dir(baselinetest.RecipePath()), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(baselinetest.RecipePath(), data, 0o644); err != nil { //nolint:gosec // committed fixture
			t.Fatal(err)
		}
		return
	}
	frozen, err := recipe.LoadFromFileWithProvider(context.Background(), baselinetest.RecipePath(), "", "0.0.0-baseline", nil)
	if err != nil {
		t.Fatalf("load the frozen baseline recipe (set %s=1 to write it): %v", refreezeEnv, err)
	}
	got := baselinetest.MarshalGolden(t, declaredChecks(t, frozen))
	want := baselinetest.MarshalGolden(t, declaredChecks(t, live))
	if string(got) != string(want) {
		t.Errorf("the frozen %s declares different checks from the live leaf; refresh it with %s=1 and regenerate the baseline\nfrozen:\n%s\nlive:\n%s",
			baselineRecipe, refreezeEnv, got, want)
	}
}
