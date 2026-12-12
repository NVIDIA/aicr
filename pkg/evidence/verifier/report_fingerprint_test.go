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
			wantVerdict: "✓ criteria satisfied; opt-in-only dimensions recorded as not-inferable",
			wantRow:     "| service | not-inferable recipe=generic snapshot=metal3 |",
		},
		{
			// The shipped vera-rubin-nvl72-rke2-* bundles are this case: the
			// recipe names an accelerator, the driver reported no product name
			// for the board, and the dimension never resolved. Matched stays
			// true, so without its own branch this prints as fully satisfied.
			name: "unknown dimension",
			match: fingerprint.MatchResult{Matched: true, PerDimension: []fingerprint.DimensionDiff{
				{Dimension: fingerprint.DimensionAccelerator, RecipeRequires: "vera-rubin-nvl72", FingerprintProvides: "", Match: fingerprint.DimensionUnknown},
			}},
			wantVerdict: "✓ no criteria dimensions mismatched; dimensions recorded as unknown were not verified",
			wantRow:     "| accelerator | unknown recipe=vera-rubin-nvl72 snapshot=(not captured) |",
		},
		{
			// unknown outranks not-inferable: one dimension went unverified,
			// which the weaker verdict would not say.
			name: "unknown outranks not-inferable",
			match: fingerprint.MatchResult{Matched: true, PerDimension: []fingerprint.DimensionDiff{
				{Dimension: fingerprint.DimensionService, RecipeRequires: "generic", FingerprintProvides: "metal3", Match: fingerprint.DimensionNotInferable},
				{Dimension: fingerprint.DimensionAccelerator, RecipeRequires: "vera-rubin-nvl72", FingerprintProvides: "", Match: fingerprint.DimensionUnknown},
			}},
			wantVerdict: "✓ no criteria dimensions mismatched; dimensions recorded as unknown were not verified",
			wantRow:     "| accelerator | unknown recipe=vera-rubin-nvl72 snapshot=(not captured) |",
		},
		{
			// A mismatch outranks unknown: the run is not merely unverified.
			name: "mismatch outranks unknown",
			match: fingerprint.MatchResult{Matched: false, PerDimension: []fingerprint.DimensionDiff{
				{Dimension: fingerprint.DimensionAccelerator, RecipeRequires: "h100", FingerprintProvides: "", Match: fingerprint.DimensionUnknown},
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
			if !strings.Contains(md, tt.wantVerdict) {
				t.Errorf("verdict %q missing from:\n%s", tt.wantVerdict, md)
			}
			if !strings.Contains(md, tt.wantRow) {
				t.Errorf("row %q missing from:\n%s", tt.wantRow, md)
			}
		})
	}
}
