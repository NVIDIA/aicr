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

package termtext

import (
	"strings"
	"testing"
)

func TestEscape(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"nothing to escape", `  a — "b" \ c: d \n  `, `  a — "b" \ c: d \n  `},
		{"newline, return, tab", "a\nb\rc\td", `a\nb\rc\td`},
		{"C0 and C1 controls", "a\x00b\x1bc\x7fd\u0085e", `a\x00b\x1bc\x7fd\x85e`},
		{"format characters", "a\u200bb\u202ec\ufeffd", `a\u200bb\u202ec\ufeffd`},
		{"line and paragraph separators", "a\u2028b\u2029c", `a\u2028b\u2029c`},
		{"supplementary format character", "a\U000E0001b", `a\U000e0001b`},
		{"invalid UTF-8", "a\xffb", "a\uFFFDb"},
		{"long text not truncated", strings.Repeat("x", 200*1024), strings.Repeat("x", 200*1024)},
		{"empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Escape(tt.in); got != tt.want {
				t.Errorf("Escape(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestEscapeLines(t *testing.T) {
	const in = "first\x1b[2K\n[cli] second\r\n\n  - third"
	const want = `first\x1b[2K` + "\n    [cli] second\\r\n    \n      - third"
	if got := EscapeLines(in); got != want {
		t.Errorf("EscapeLines(%q) = %q, want %q", in, got, want)
	}
}
