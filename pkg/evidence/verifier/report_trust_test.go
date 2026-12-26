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
)

func TestRenderTrust(t *testing.T) {
	tests := []struct {
		name  string
		trust *TrustResult
		want  []string
	}{
		{
			name: "every value escaped onto one line",
			trust: &TrustResult{
				Source:   "policy",
				Policy:   "a|b\nc",
				Catalog:  "x|y",
				Signer:   "flags: keyless issuer any issuer, identity ^(a|b)$",
				Class:    "community",
				Warnings: []string{"first\nsecond", "third"},
			},
			want: []string{
				"### Trust",
				"- Source: policy (a\\|b c)",
				"- Catalog: x\\|y",
				"- Signer: " + escapeMD("flags: keyless issuer any issuer, identity ^(a|b)$"),
				"- Class: community",
				"- Warning: first second",
				"- Warning: third",
			},
		},
		{
			name:  "empty fields are omitted",
			trust: &TrustResult{Source: "none", Catalog: "any catalog"},
			want:  []string{"### Trust", "- Source: none", "- Catalog: any catalog"},
		},
		{name: "nil trust renders no section"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RenderMarkdown(&VerifyResult{Trust: tt.trust})
			if tt.trust == nil {
				if strings.Contains(got, "### Trust") {
					t.Errorf("unexpected Trust section:\n%s", got)
				}
				return
			}
			section := strings.Join(tt.want, "\n") + "\n\n"
			if !strings.Contains(got, section) {
				t.Errorf("missing section %q in:\n%s", section, got)
			}
		})
	}
}
