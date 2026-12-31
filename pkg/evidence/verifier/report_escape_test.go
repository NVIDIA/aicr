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

func TestEscapeMD(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"plain", "sha256 mismatch: a.json (2)", "sha256 mismatch: a.json (2)"},
		{"newlines", "a\nb\r\nc\rd", "a b c d"},
		{"pipe", "a|b", `a\|b`},
		{"html", "<img src=x> & &lt;", "&lt;img src=x&gt; &amp; &amp;lt;"},
		{"link", "[x](http://y)", `[x]\(http://y)`},
		{"image", "![x](http://y)", `![x]\(http://y)`},
		{"backslash pipe", `a\|b`, `a\\\|b`},
		{"two backslashes pipe", `a\\|b`, `a\\\\\|b`},
		{"backslash away from a pipe", `a\b\`, `a\b\`},
		{"error code and identity stay readable", "[TIMEOUT] repo/release_build.yaml *a* `c` a\\b",
			"[TIMEOUT] repo/release_build.yaml *a* `c` a\\b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := escapeMD(tt.in); got != tt.want {
				t.Errorf("escapeMD(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestCodeSpan(t *testing.T) {
	tests := []struct{ name, in, want string }{
		{"plain", "ctrf/deployment.json", "`ctrf/deployment.json`"},
		{"html stays literal", "<img>", "`<img>`"},
		{"backtick", "a`<img>", "``a`<img>``"},
		{"longer run", "a``b`c", "```a``b`c```"},
		{"backtick at the edges", "`a`", "`` `a` ``"},
		{"newline", "a\n\n# b", "`a  # b`"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := codeSpan(tt.in); got != tt.want {
				t.Errorf("codeSpan(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// Every bundle-derived value renders inert, wherever the report puts it.
func TestRenderMarkdown_BundleTextIsInert(t *testing.T) {
	const raw = "<img src=x> [x](http://y)\x1b[2K"
	const inert = `&lt;img src=x&gt; [x]\(http://y)\x1b[2K`
	const code = `<img src=x> [x](http://y)\x1b[2K`
	r := &VerifyResult{
		Exit:          ExitInvalid,
		RecipeName:    raw,
		BundleDigest:  raw,
		Signer:        &SignerClaims{Identity: raw, Issuer: raw},
		StrictResults: true, StrictFindings: []string{raw},
		FailureCause: &FailureCause{Class: CauseIntegrity, Detail: "`" + raw + "`"},
		Predicate: &attestation.Predicate{
			AICRVersion:   raw,
			SchemaVersion: raw,
			CriteriaMatch: fingerprint.MatchResult{Matched: true, PerDimension: []fingerprint.DimensionDiff{{
				Dimension: raw, Match: raw, RecipeRequires: raw, FingerprintProvides: raw,
			}, {Dimension: raw, Match: fingerprint.DimensionUnknown}}},
			BOM:       attestation.BOMRef{Format: raw, Version: raw, Digest: raw},
			Redaction: &attestation.RedactionInfo{Policy: raw, Version: raw, Applied: []string{"a`" + raw}},
		},
		Steps: []StepResult{{Step: stepRecount, Name: "results-recount", Status: StepFailed, Detail: raw,
			SubRows: []KV{{Key: "k`" + raw, Value: raw}}}},
	}
	md := RenderMarkdown(r)
	for _, keep := range []string{"``k`" + code + "``", "``a`" + code + "``", "Detail: `" + code + "`", "— " + inert, "(`--strict-results`)"} {
		if !strings.Contains(md, keep) {
			t.Errorf("missing %q in:\n%s", keep, md)
		}
		md = strings.ReplaceAll(md, keep, "")
	}
	for _, active := range []string{"<img", "[x](", "\x1b"} {
		if strings.Contains(md, active) {
			t.Errorf("unescaped %q in:\n%s", active, md)
		}
	}
}

// A bundle-derived value must not open a code fence, which would swallow the
// rest of the report.
func TestRenderMarkdown_BundleTextCannotOpenAFence(t *testing.T) {
	for _, fence := range []string{"~~~", "```"} {
		t.Run(fence, func(t *testing.T) {
			r := &VerifyResult{
				Exit:       ExitInvalid,
				RecipeName: fence, BundleDigest: fence,
				Signer:        &SignerClaims{Identity: fence, Issuer: fence},
				StrictResults: true, StrictFindings: []string{"deployment: " + fence},
				FailureCause: &FailureCause{Class: CauseIntegrity, Detail: fence},
				Predicate: &attestation.Predicate{
					AICRVersion: fence, SchemaVersion: fence,
					BOM:       attestation.BOMRef{Format: fence, Version: fence, Digest: fence},
					Redaction: &attestation.RedactionInfo{Policy: fence, Version: fence, Applied: []string{fence}},
				},
				Steps: []StepResult{{Step: stepRecount, Name: "results-recount", Status: StepFailed, Detail: fence,
					SubRows: []KV{{Key: fence, Value: fence}}}},
			}
			md := RenderMarkdown(r)
			for _, line := range strings.Split(md, "\n") {
				// A fence opens after any quote or list markers.
				content := strings.TrimLeft(line, " >-")
				if strings.HasPrefix(content, "~~~") || (strings.HasPrefix(content, "```") && strings.Count(content, "```") < 2) {
					t.Errorf("line opens a fence: %q", line)
				}
			}
		})
	}
}
