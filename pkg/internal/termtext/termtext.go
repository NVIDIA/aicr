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

// Package termtext makes text from a source the reader did not write, such as
// a file, an artifact or an error that quotes one, safe to print to a terminal.
package termtext

import (
	"fmt"
	"strings"
	"unicode"
)

// continuationIndent starts every line of EscapeLines output after the first.
const continuationIndent = "    "

// Escape returns s as one line that cannot move the cursor, change colors or
// hide text. Control characters, Unicode line and paragraph separators and
// invisible format characters, such as bidi overrides and zero-width
// characters, are written as escapes, and invalid UTF-8 is replaced. A
// backslash is kept as is, so a newline and the two characters "\n" give the
// same text.
//
// Markup is kept, so a caller that writes HTML or Markdown must escape it.
func Escape(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case unicode.IsControl(r):
			fmt.Fprintf(&b, `\x%02x`, r)
		case unicode.Is(unicode.Cf, r) && r > 0xFFFF:
			fmt.Fprintf(&b, `\U%08x`, r)
		case unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// EscapeLines is Escape for text that may span lines. It keeps each newline
// and indents the line after it, so no line but the first starts at the left
// margin.
func EscapeLines(s string) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = Escape(line)
	}
	return strings.Join(lines, "\n"+continuationIndent)
}
