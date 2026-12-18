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

// Package digestform checks the form of a content digest string, an
// algorithm, a colon and an encoded part, such as
// sha256:<64 lowercase hex characters>. It does not compute or verify a hash.
//
// Use IsAccepted for the digest of content such as an image, and IsSHA256
// where what consumes the value takes only sha256, such as code that computes
// or compares a sha256 hash.
//
// The package imports no other package of this module, so that every package
// can import it without a cycle.
package digestform

import (
	"strconv"
	"strings"
)

const sha256Algorithm = "sha256"

// hexLengths holds the digest algorithms AICR accepts, keyed by their OCI
// algorithm identifier, each with the number of lowercase hex characters its
// encoded part has. IsAccepted follows this table, and what is linked into
// the binary plays no part. To accept another algorithm, add one entry, such
// as "blake3": 64. Every IsAccepted caller then accepts it, except a caller
// that picks a branch by a "sha256:" prefix before asking.
var hexLengths = map[string]int{
	sha256Algorithm: 64,
	"sha512":        128,
}

// IsAccepted reports whether s is a digest of an algorithm AICR accepts, with
// an encoded part of the length that algorithm requires in lowercase hex.
func IsAccepted(s string) bool {
	algorithm, encoded, ok := strings.Cut(s, ":")
	n, known := hexLengths[algorithm]
	return ok && known && isLowerHex(encoded, n)
}

// IsSHA256 reports whether s is "sha256:" followed by 64 lowercase hex
// characters. It accepts only sha256, whatever the table holds, for a caller
// whose consumer takes only sha256.
func IsSHA256(s string) bool {
	encoded, ok := strings.CutPrefix(s, sha256Algorithm+":")
	return ok && isLowerHex(encoded, hexLengths[sha256Algorithm])
}

// SHA256Pattern returns a regular expression, valid in RE2 and in JSON Schema,
// that matches exactly the strings IsSHA256 accepts.
func SHA256Pattern() string {
	return "^" + sha256Algorithm + ":[0-9a-f]{" + strconv.Itoa(hexLengths[sha256Algorithm]) + "}$"
}

func isLowerHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := range len(s) {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
