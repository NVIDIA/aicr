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

package digestform

import (
	"regexp"
	"strings"
	"testing"
)

var hex64 = strings.Repeat("0123456789abcdef", 4)

var forms = []struct {
	name         string
	in           string
	wantAccepted bool
	wantSHA256   bool
}{
	{"sha256", "sha256:" + hex64, true, true},
	{"sha512", "sha512:" + hex64 + hex64, true, false},
	{"sha384 is not accepted", "sha384:" + hex64 + hex64[:32], false, false},
	{"blake3 is not accepted", "blake3:" + hex64, false, false},
	{"unknown algorithm", "md5:" + hex64[:32], false, false},
	{"uppercase hex", "sha256:" + strings.ToUpper(hex64), false, false},
	{"uppercase algorithm", "SHA256:" + hex64, false, false},
	{"non-hex character", "sha256:" + hex64[:63] + "g", false, false},
	{"slash in the encoded part", "sha256:" + hex64[:63] + "/", false, false},
	{"dot in the encoded part", "sha256:" + hex64[:63] + ".", false, false},
	{"non-ASCII byte in the encoded part", "sha256:" + hex64[:62] + "\u00e9", false, false},
	{"sha256 encoded part too short", "sha256:" + hex64[:63], false, false},
	{"sha256 encoded part too long", "sha256:" + hex64 + "0", false, false},
	{"sha256 with the sha512 length", "sha256:" + hex64 + hex64, false, false},
	{"sha512 with the sha256 length", "sha512:" + hex64, false, false},
	{"empty algorithm", ":" + hex64, false, false},
	{"missing algorithm", hex64, false, false},
	{"missing colon", "sha256" + hex64, false, false},
	{"empty encoded part", "sha256:", false, false},
	{"second colon", "sha256:" + hex64[:31] + ":" + hex64[32:], false, false},
	{"leading whitespace", " sha256:" + hex64, false, false},
	{"trailing whitespace", "sha256:" + hex64 + " ", false, false},
	{"trailing newline", "sha256:" + hex64 + "\n", false, false},
	{"empty", "", false, false},
}

func TestIsAccepted(t *testing.T) {
	t.Parallel()
	for _, tt := range forms {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := IsAccepted(tt.in); got != tt.wantAccepted {
				t.Errorf("IsAccepted(%q) = %v, want %v", tt.in, got, tt.wantAccepted)
			}
		})
	}
}

func TestIsSHA256(t *testing.T) {
	t.Parallel()
	for _, tt := range forms {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := IsSHA256(tt.in); got != tt.wantSHA256 {
				t.Errorf("IsSHA256(%q) = %v, want %v", tt.in, got, tt.wantSHA256)
			}
		})
	}
}

func TestSHA256PatternMatchesIsSHA256(t *testing.T) {
	t.Parallel()
	if got, want := SHA256Pattern(), `^sha256:[0-9a-f]{64}$`; got != want {
		t.Fatalf("SHA256Pattern() = %q, want %q", got, want)
	}
	re := regexp.MustCompile(SHA256Pattern())
	for _, tt := range forms {
		if got := re.MatchString(tt.in); got != tt.wantSHA256 {
			t.Errorf("SHA256Pattern() matches %q = %v, want %v", tt.in, got, tt.wantSHA256)
		}
	}
}
