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
	"strings"
	"testing"

	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/fingerprint"
)

func TestRenderMarkdown_FingerprintVerdicts(t *testing.T) {
	tests := []struct {
		name        string
		match       fingerprint.MatchResult
		wantVerdict string
		wantRow     string
	}{
		{
			name: "all matched",
			match: fingerprint.MatchResult{Matched: true, PerDimension: []fingerprint.DimensionDiff{
				{Dimension: fingerprint.DimensionService, RecipeRequires: "eks", FingerprintProvides: "eks", Match: fingerprint.DimensionMatched},
			}},
			wantVerdict: "✓ all recipe criteria dimensions satisfied",
			wantRow:     "| service | matched recipe=eks snapshot=eks |",
		},
		{
			name: "opt-in-only service",
			match: fingerprint.MatchResult{Matched: true, PerDimension: []fingerprint.DimensionDiff{
				{Dimension: fingerprint.DimensionService, RecipeRequires: "generic", FingerprintProvides: "metal3", Match: fingerprint.DimensionNotInferable},
			}},
			wantVerdict: "✓ no criteria dimensions mismatched; opt-in-only, not inferable: service (see rows)",
			wantRow:     "| service | not-inferable recipe=generic snapshot=metal3 |",
		},
		{
			// The shape MatchWith actually emits: all six dimensions. Intent
			// and platform are unknown whenever the recipe declares them,
			// since MatchWith passes fingerprintCaptured=false for both; a
			// recipe that leaves one wildcard matches instead, as platform
			// does here. A healthy run still carries unknowns, so the verdict
			// has to name them to say anything.
			name: "healthy run still has intent unknown",
			match: fingerprint.MatchResult{Matched: true, PerDimension: []fingerprint.DimensionDiff{
				{Dimension: fingerprint.DimensionService, RecipeRequires: "eks", FingerprintProvides: "eks", Match: fingerprint.DimensionMatched},
				{Dimension: fingerprint.DimensionAccelerator, RecipeRequires: "h100", FingerprintProvides: "h100", Match: fingerprint.DimensionMatched},
				{Dimension: fingerprint.DimensionOS, RecipeRequires: "ubuntu", FingerprintProvides: "ubuntu", Match: fingerprint.DimensionMatched},
				{Dimension: fingerprint.DimensionIntent, RecipeRequires: "training", Match: fingerprint.DimensionUnknown},
				{Dimension: fingerprint.DimensionPlatform, Match: fingerprint.DimensionMatched},
				{Dimension: fingerprint.DimensionNodes, Match: fingerprint.DimensionMatched},
			}},
			wantVerdict: "✓ no criteria dimensions mismatched; not verified: intent (see rows)",
			wantRow:     "| accelerator | matched recipe=h100 snapshot=h100 |",
		},
		{
			// The motivating case (#4356): the accelerator never resolved. It
			// must be distinguishable from the healthy run above, which is
			// what naming the dimensions buys.
			name: "unresolved accelerator is named beside the routine unknown",
			match: fingerprint.MatchResult{Matched: true, PerDimension: []fingerprint.DimensionDiff{
				{Dimension: fingerprint.DimensionService, RecipeRequires: "rke2", FingerprintProvides: "rke2", Match: fingerprint.DimensionMatched},
				{Dimension: fingerprint.DimensionAccelerator, RecipeRequires: "vera-rubin-nvl72", Match: fingerprint.DimensionUnknown},
				{Dimension: fingerprint.DimensionOS, RecipeRequires: "ubuntu", FingerprintProvides: "ubuntu", Match: fingerprint.DimensionMatched},
				{Dimension: fingerprint.DimensionIntent, RecipeRequires: "training", Match: fingerprint.DimensionUnknown},
				{Dimension: fingerprint.DimensionPlatform, Match: fingerprint.DimensionMatched},
				{Dimension: fingerprint.DimensionNodes, Match: fingerprint.DimensionMatched},
			}},
			wantVerdict: "✓ no criteria dimensions mismatched; not verified: accelerator, intent (see rows)",
			wantRow:     "| accelerator | unknown recipe=vera-rubin-nvl72 snapshot=(not captured) |",
		},
		{
			// os and intent are unknown in that order in PerDimension, which is
			// not alphabetical. Sorting the names in dimensionsWith would
			// render "intent, os" and fail here; the previous two-name fixture
			// happened to be alphabetical and could not catch it.
			name: "names follow PerDimension order, not alphabetical",
			match: fingerprint.MatchResult{Matched: true, PerDimension: []fingerprint.DimensionDiff{
				{Dimension: fingerprint.DimensionService, RecipeRequires: "eks", FingerprintProvides: "eks", Match: fingerprint.DimensionMatched},
				{Dimension: fingerprint.DimensionOS, RecipeRequires: "ubuntu", Match: fingerprint.DimensionUnknown},
				{Dimension: fingerprint.DimensionIntent, RecipeRequires: "training", Match: fingerprint.DimensionUnknown},
			}},
			wantVerdict: "✓ no criteria dimensions mismatched; not verified: os, intent (see rows)",
			wantRow:     "| os | unknown recipe=ubuntu snapshot=(not captured) |",
		},
		{
			// Both caveats at once. The generic-service disclosure that
			// cli-reference.md documents must survive beside an unknown
			// rather than be shadowed by it.
			name: "unknown and not-inferable are both reported",
			match: fingerprint.MatchResult{Matched: true, PerDimension: []fingerprint.DimensionDiff{
				{Dimension: fingerprint.DimensionService, RecipeRequires: "generic", FingerprintProvides: "metal3", Match: fingerprint.DimensionNotInferable},
				{Dimension: fingerprint.DimensionIntent, RecipeRequires: "training", Match: fingerprint.DimensionUnknown},
			}},
			wantVerdict: "✓ no criteria dimensions mismatched; not verified: intent; opt-in-only, not inferable: service (see rows)",
			wantRow:     "| service | not-inferable recipe=generic snapshot=metal3 |",
		},
		{
			// A mismatch subsumes any caveat and is reported alone.
			name: "mismatch subsumes unknown",
			match: fingerprint.MatchResult{Matched: false, PerDimension: []fingerprint.DimensionDiff{
				{Dimension: fingerprint.DimensionAccelerator, RecipeRequires: "h100", Match: fingerprint.DimensionUnknown},
				{Dimension: fingerprint.DimensionService, RecipeRequires: "eks", FingerprintProvides: "gke", Match: fingerprint.DimensionMismatched},
			}},
			wantVerdict: "✗ one or more criteria dimensions mismatched",
			wantRow:     "| service | mismatched recipe=eks snapshot=gke |",
		},
		{
			name: "mismatch",
			match: fingerprint.MatchResult{Matched: false, PerDimension: []fingerprint.DimensionDiff{
				{Dimension: fingerprint.DimensionService, RecipeRequires: "eks", FingerprintProvides: "metal3", Match: fingerprint.DimensionMismatched},
			}},
			wantVerdict: "✗ one or more criteria dimensions mismatched",
			wantRow:     "| service | mismatched recipe=eks snapshot=metal3 |",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			md := RenderMarkdown(&VerifyResult{
				Predicate: &attestation.Predicate{CriteriaMatch: tt.match},
				Exit:      ExitValidPassed,
			})
			// The whole line, not a substring of it. Contains alone would pass
			// when caveats are appended to a verdict that claims to stand
			// alone — which is exactly what "mismatch subsumes unknown" is
			// there to rule out. writeFingerprint renders the verdict on its
			// own line between the heading and the table.
			if !strings.Contains(md, "\n"+tt.wantVerdict+"\n") {
				t.Errorf("verdict line %q missing from:\n%s", tt.wantVerdict, md)
			}
			if !strings.Contains(md, tt.wantRow) {
				t.Errorf("row %q missing from:\n%s", tt.wantRow, md)
			}
		})
	}
}
