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

package fingerprint

import (
	"testing"

	"aicr.run/pkg/recipe"
)

func h100Fingerprint() *Fingerprint {
	return &Fingerprint{
		Service:     Dimension{Value: "eks", Source: "k8s.node.provider"},
		Accelerator: Dimension{Value: "h100", Source: "gpu.hardware.model"},
		OS:          OSDimension{Value: "ubuntu", Version: "22.04", Source: "os.release"},
		K8sVersion:  Dimension{Value: "1.33.4", Source: "k8s.server.version"},
		NodeCount:   IntDimension{Value: 12, Source: "nodeTopology.summary.node-count"},
	}
}

// requireDim looks up a dimension diff via Find and fails the test if
// it is missing, so per-dimension assertions stay terse.
func requireDim(t *testing.T, r MatchResult, name DimensionName) DimensionDiff {
	t.Helper()
	d, ok := r.Find(name)
	if !ok {
		t.Fatalf("MatchResult missing dimension %q; perDimension = %+v", name, r.PerDimension)
	}
	return d
}

func TestMatch_AllDimensionsMatch(t *testing.T) {
	fp := h100Fingerprint()
	c := &recipe.Criteria{
		Service:     recipe.CriteriaServiceEKS,
		Accelerator: recipe.CriteriaAcceleratorH100,
		Intent:      recipe.CriteriaIntentTraining,
		OS:          recipe.CriteriaOSUbuntu,
		Platform:    recipe.CriteriaPlatformKubeflow,
		Nodes:       12,
	}
	got := fp.Match(c)
	if !got.Matched {
		t.Errorf("Matched = false, want true; perDimension = %+v", got.PerDimension)
	}
	// intent and platform are not in the fingerprint -> unknown
	if requireDim(t, got, DimensionIntent).Match != DimensionUnknown {
		t.Errorf("intent.Match = %q, want unknown", requireDim(t, got, DimensionIntent).Match)
	}
	if requireDim(t, got, DimensionPlatform).Match != DimensionUnknown {
		t.Errorf("platform.Match = %q, want unknown", requireDim(t, got, DimensionPlatform).Match)
	}
	for _, dim := range []DimensionName{DimensionService, DimensionAccelerator, DimensionOS, DimensionNodes} {
		if requireDim(t, got, dim).Match != DimensionMatched {
			t.Errorf("%s.Match = %q, want matched", dim, requireDim(t, got, dim).Match)
		}
	}
}

func TestMatch_DeterministicOrder(t *testing.T) {
	got := h100Fingerprint().Match(&recipe.Criteria{})
	wantOrder := []DimensionName{
		DimensionService, DimensionAccelerator, DimensionOS,
		DimensionIntent, DimensionPlatform, DimensionNodes,
	}
	if len(got.PerDimension) != len(wantOrder) {
		t.Fatalf("PerDimension length = %d, want %d", len(got.PerDimension), len(wantOrder))
	}
	for i, want := range wantOrder {
		if got.PerDimension[i].Dimension != want {
			t.Errorf("PerDimension[%d].Dimension = %q, want %q", i, got.PerDimension[i].Dimension, want)
		}
	}
}

func TestMatch_AcceleratorMismatch(t *testing.T) {
	fp := h100Fingerprint()
	c := &recipe.Criteria{Accelerator: recipe.CriteriaAcceleratorGB200}
	got := fp.Match(c)
	if got.Matched {
		t.Error("Matched = true, want false (recipe wants gb200, fingerprint has h100)")
	}
	if requireDim(t, got, DimensionAccelerator).Match != DimensionMismatched {
		t.Errorf("accelerator.Match = %q, want mismatched", requireDim(t, got, DimensionAccelerator).Match)
	}
}

func TestMatch_RecipeAnyMatchesAnyFingerprint(t *testing.T) {
	fp := h100Fingerprint()
	got := fp.Match(recipe.NewCriteria()) // every field "any"
	if !got.Matched {
		t.Error("Matched = false, want true (every recipe field is any)")
	}
	for _, diff := range got.PerDimension {
		if diff.Match != DimensionMatched {
			t.Errorf("%s.Match = %q, want matched (recipe is generic)", diff.Dimension, diff.Match)
		}
	}
}

func TestMatch_RecipeAnyLiteralMatches(t *testing.T) {
	fp := h100Fingerprint()
	got := fp.Match(&recipe.Criteria{Accelerator: recipe.CriteriaAcceleratorAny})
	if requireDim(t, got, DimensionAccelerator).Match != DimensionMatched {
		t.Errorf("accelerator.Match = %q, want matched (recipe explicitly any)", requireDim(t, got, DimensionAccelerator).Match)
	}
}

func TestMatch_FingerprintMissingDimensionIsUnknown(t *testing.T) {
	// fingerprint did not detect a service
	fp := &Fingerprint{Accelerator: Dimension{Value: "h100"}}
	got := fp.Match(&recipe.Criteria{Service: recipe.CriteriaServiceEKS})
	if got.Matched != true {
		t.Error("Matched = false, want true (unknown does not flip overall match)")
	}
	if requireDim(t, got, DimensionService).Match != DimensionUnknown {
		t.Errorf("service.Match = %q, want unknown", requireDim(t, got, DimensionService).Match)
	}
}

func TestMatch_NilFingerprint(t *testing.T) {
	var fp *Fingerprint
	got := fp.Match(&recipe.Criteria{Service: recipe.CriteriaServiceEKS})
	if got.Matched != true {
		t.Error("Matched = false, want true (nil fingerprint -> unknown, not mismatched)")
	}
	if requireDim(t, got, DimensionService).Match != DimensionUnknown {
		t.Errorf("service.Match = %q, want unknown for nil fingerprint", requireDim(t, got, DimensionService).Match)
	}
}

func TestMatch_NilCriteria(t *testing.T) {
	fp := h100Fingerprint()
	got := fp.Match(nil)
	if !got.Matched {
		t.Error("Matched = false, want true (nil criteria = fully generic recipe)")
	}
}

func TestMatch_NodesComparison(t *testing.T) {
	tests := []struct {
		name         string
		recipeNodes  int
		fingerprintN int
		wantMatch    DimensionMatch
		wantOverall  bool
	}{
		{"both zero (any)", 0, 0, DimensionMatched, true},
		{"recipe zero, fingerprint specific", 0, 12, DimensionMatched, true},
		{"recipe specific, fingerprint zero", 12, 0, DimensionUnknown, true},
		{"both specific match", 12, 12, DimensionMatched, true},
		{"both specific mismatch", 12, 8, DimensionMismatched, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fp := &Fingerprint{NodeCount: IntDimension{Value: tt.fingerprintN}}
			got := fp.Match(&recipe.Criteria{Nodes: tt.recipeNodes})
			if requireDim(t, got, DimensionNodes).Match != tt.wantMatch {
				t.Errorf("nodes.Match = %q, want %q", requireDim(t, got, DimensionNodes).Match, tt.wantMatch)
			}
			if got.Matched != tt.wantOverall {
				t.Errorf("Matched = %v, want %v", got.Matched, tt.wantOverall)
			}
		})
	}
}

func TestMatch_PerDimensionDiffPopulated(t *testing.T) {
	fp := h100Fingerprint()
	got := fp.Match(&recipe.Criteria{Service: recipe.CriteriaServiceGKE})
	d := requireDim(t, got, DimensionService)
	if d.Dimension != DimensionService {
		t.Errorf("Dimension = %q, want service", d.Dimension)
	}
	if d.RecipeRequires != "gke" {
		t.Errorf("RecipeRequires = %q, want gke", d.RecipeRequires)
	}
	if d.FingerprintProvides != "eks" {
		t.Errorf("FingerprintProvides = %q, want eks", d.FingerprintProvides)
	}
	if d.Match != DimensionMismatched {
		t.Errorf("Match = %q, want mismatched", d.Match)
	}
}

func TestMatch_IntentSpecificIsUnknown(t *testing.T) {
	fp := h100Fingerprint()
	got := fp.Match(&recipe.Criteria{Intent: recipe.CriteriaIntentTraining})
	if requireDim(t, got, DimensionIntent).Match != DimensionUnknown {
		t.Errorf("intent.Match = %q, want unknown (intent is not detectable)", requireDim(t, got, DimensionIntent).Match)
	}
	if !got.Matched {
		t.Error("Matched = false, want true (unknown intent should not flip overall)")
	}
}

func TestMatch_OptInOnlyServiceIsNotInferable(t *testing.T) {
	t.Log("Matching a generic recipe against a metal3 bare-metal fingerprint")
	fp := &Fingerprint{
		Service:     Dimension{Value: "metal3", Source: "k8s.node.provider"},
		Accelerator: Dimension{Value: "gb300", Source: "gpu.hardware.model"},
		OS:          OSDimension{Value: "ubuntu", Version: "24.04", Source: "os.release"},
	}
	got := fp.Match(&recipe.Criteria{
		Service:     recipe.CriteriaServiceGeneric,
		Accelerator: recipe.CriteriaAcceleratorGB300,
		OS:          recipe.CriteriaOSUbuntu,
	})

	t.Log("Testing that the service dimension is not-inferable and keeps the observed provider")
	service := requireDim(t, got, DimensionService)
	if service.Match != DimensionNotInferable {
		t.Errorf("service.Match = %q, want not-inferable", service.Match)
	}
	if service.RecipeRequires != "generic" || service.FingerprintProvides != "metal3" {
		t.Errorf("service diff = %+v, want recipeRequires=generic fingerprintProvides=metal3", service)
	}

	t.Log("Testing that not-inferable does not flip the overall outcome")
	if !got.Matched {
		t.Errorf("Matched = false, want true; perDimension = %+v", got.PerDimension)
	}
	for _, dim := range []DimensionName{DimensionAccelerator, DimensionOS} {
		if requireDim(t, got, dim).Match != DimensionMatched {
			t.Errorf("%s.Match = %q, want matched", dim, requireDim(t, got, dim).Match)
		}
	}
}

func TestMatch_OptInOnlyServiceUncapturedStaysUnknown(t *testing.T) {
	fp := &Fingerprint{Accelerator: Dimension{Value: "gb300"}}
	got := fp.Match(&recipe.Criteria{Service: recipe.CriteriaServiceGeneric})
	if requireDim(t, got, DimensionService).Match != DimensionUnknown {
		t.Errorf("service.Match = %q, want unknown when the fingerprint captured no provider", requireDim(t, got, DimensionService).Match)
	}
}

func TestMatch_ConcreteServiceStillMismatches(t *testing.T) {
	fp := &Fingerprint{Service: Dimension{Value: "metal3"}}
	got := fp.Match(&recipe.Criteria{Service: recipe.CriteriaServiceEKS})
	if requireDim(t, got, DimensionService).Match != DimensionMismatched {
		t.Errorf("service.Match = %q, want mismatched (eks is inferable)", requireDim(t, got, DimensionService).Match)
	}
	if got.Matched {
		t.Error("Matched = true, want false")
	}
}

func TestMatchWith_NilRegistryUsesEmbedded(t *testing.T) {
	fp := &Fingerprint{Service: Dimension{Value: "rke2"}}
	got := fp.MatchWith(&recipe.Criteria{Service: recipe.CriteriaServiceGeneric}, nil)
	if requireDim(t, got, DimensionService).Match != DimensionNotInferable {
		t.Errorf("service.Match = %q, want not-inferable with the embedded registry", requireDim(t, got, DimensionService).Match)
	}
}

func TestMatchResult_Find_Missing(t *testing.T) {
	r := MatchResult{}
	if _, ok := r.Find(DimensionService); ok {
		t.Error("Find on empty MatchResult should return ok=false")
	}
}

func TestUnverifiedDimensions(t *testing.T) {
	tests := []struct {
		name string
		in   []DimensionDiff
		want []DimensionName
	}{
		{
			// The ordinary result: intent is unknown on every run that names
			// one, and says nothing about whether verification succeeded.
			name: "structural unknowns alone report nothing",
			in: []DimensionDiff{
				{Dimension: DimensionService, Match: DimensionMatched},
				{Dimension: DimensionIntent, Match: DimensionUnknown},
				{Dimension: DimensionPlatform, Match: DimensionUnknown},
			},
			want: nil,
		},
		{
			// The case worth acting on (#4356): the recipe named an
			// accelerator and the snapshot never resolved it.
			name: "a dimension that should have resolved is reported",
			in: []DimensionDiff{
				{Dimension: DimensionAccelerator, Match: DimensionUnknown},
				{Dimension: DimensionIntent, Match: DimensionUnknown},
			},
			want: []DimensionName{DimensionAccelerator},
		},
		{
			name: "order follows PerDimension",
			in: []DimensionDiff{
				{Dimension: DimensionService, Match: DimensionUnknown},
				{Dimension: DimensionAccelerator, Match: DimensionUnknown},
				{Dimension: DimensionIntent, Match: DimensionUnknown},
				{Dimension: DimensionOS, Match: DimensionUnknown},
			},
			want: []DimensionName{DimensionService, DimensionAccelerator, DimensionOS},
		},
		{
			name: "other outcomes are not unverified",
			in: []DimensionDiff{
				{Dimension: DimensionService, Match: DimensionNotInferable},
				{Dimension: DimensionAccelerator, Match: DimensionMismatched},
				{Dimension: DimensionOS, Match: DimensionMatched},
			},
			want: nil,
		},
		{
			// service: generic with no providerID stays unknown rather than
			// not-inferable (MatchWith reaches that only on a mismatch), so
			// without the registry exclusion this would report a permanently
			// unverified service on every generic run.
			name: "opt-in-only service is not unverified",
			in: []DimensionDiff{
				{Dimension: DimensionService, RecipeRequires: string(recipe.CriteriaServiceGeneric), Match: DimensionUnknown},
				{Dimension: DimensionAccelerator, RecipeRequires: "h100", Match: DimensionUnknown},
			},
			want: []DimensionName{DimensionAccelerator},
		},
		{
			// nodes has no entry in dimensionCriteriaFields, so the opt-in-only
			// exclusion must not drop it.
			name: "an unresolved dimension the registry cannot classify is reported",
			in: []DimensionDiff{
				{Dimension: DimensionNodes, RecipeRequires: "12", Match: DimensionUnknown},
			},
			want: []DimensionName{DimensionNodes},
		},
		{name: "empty result", in: nil, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := MatchResult{PerDimension: tt.in}.UnverifiedDimensions()
			if len(got) != len(tt.want) {
				t.Fatalf("UnverifiedDimensions() = %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("UnverifiedDimensions()[%d] = %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

// TestUnmeasurableDimensionsMatchMatchWith guards the duplication: the
// unmeasurableDimensions set names what MatchWith passes
// fingerprintCaptured=false for.
//
// What it catches, given criteria that name every dimension — which it asserts
// rather than assumes: a listed dimension MatchWith stops recording unknown
// for, a dimension dropped from MatchWith, and a dimension added to the set
// that does not belong.
//
// What it does not catch: MatchWith learning to capture intent or platform
// from a new Fingerprint field, since h100Fingerprint would leave that field
// empty and both would stay unknown. Extending the fixture is part of adding
// such a field; this test cannot force it.
func TestUnmeasurableDimensionsMatchMatchWith(t *testing.T) {
	got := h100Fingerprint().Match(&recipe.Criteria{
		Service:     recipe.CriteriaServiceEKS,
		Accelerator: recipe.CriteriaAcceleratorH100,
		Intent:      recipe.CriteriaIntentTraining,
		OS:          recipe.CriteriaOSUbuntu,
		Platform:    recipe.CriteriaPlatformKubeflow,
		Nodes:       12,
	})

	// The guard is only meaningful for dimensions the criteria actually names:
	// matchDim checks isAny first, so a dimension this fixture leaves unset
	// resolves to matched and never reaches the unknown branch. Fail loudly
	// rather than silently skipping it, so a dimension added later forces both
	// the fixture and the unmeasurableDimensions decision.
	for _, d := range got.PerDimension {
		if isAny(d.RecipeRequires) {
			t.Fatalf("criteria fixture does not name dimension %q; the guard is vacuous for it", d.Dimension)
		}
	}

	unknown := map[DimensionName]struct{}{}
	for _, d := range got.PerDimension {
		if d.Match == DimensionUnknown {
			unknown[d.Dimension] = struct{}{}
		}
	}
	if len(unknown) != len(unmeasurableDimensions) {
		t.Fatalf("unknown dimensions = %v, want exactly %v", unknown, unmeasurableDimensions)
	}
	for name := range unmeasurableDimensions {
		if _, ok := unknown[name]; !ok {
			t.Errorf("%q is listed unmeasurable but MatchWith did not record it unknown", name)
		}
	}
	// And the helper reports nothing for a result whose unknowns are all structural.
	if u := got.UnverifiedDimensions(); len(u) != 0 {
		t.Errorf("UnverifiedDimensions() = %v, want empty for a fully captured fingerprint", u)
	}
}
