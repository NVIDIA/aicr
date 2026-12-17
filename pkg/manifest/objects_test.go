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

package manifest

import (
	"encoding/binary"
	"reflect"
	"testing"
	"unicode/utf16"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

// TestReadObjects checks that ReadObjects reads a document as the
// unstructured scheme decodes it, and fails on a list item that names no
// kind or is itself a list. Each row runs with and without
// WithYAMLRoundTrip.
func TestReadObjects(t *testing.T) {
	t.Parallel()

	const (
		noKind     = "a rendered manifest document names no kind"
		itemNoKind = "a rendered list document has an item that names no kind"
		notDecoded = "failed to decode a rendered manifest document"
		notParsed  = "failed to parse a rendered manifest document"
		nestedList = "a rendered list document has an item that is itself a list"
	)
	type result struct {
		want    []map[string]any
		wantErr string
	}
	tests := []struct {
		name    string
		content string
		want    []map[string]any
		wantErr string
		// roundTrip is the result with WithYAMLRoundTrip, when it differs.
		roundTrip *result
	}{
		{
			name:    "typed list item naming neither kind nor apiVersion takes the list's",
			content: "apiVersion: example.com/v1\nkind: NodeWrightList\nitems:\n- metadata: {name: a}\n",
			want: []map[string]any{{"apiVersion": "example.com/v1", "kind": "NodeWright",
				"metadata": map[string]any{"name": "a"}}},
		},
		{
			name:    "typed list item whose kind and apiVersion are empty strings takes the list's",
			content: "apiVersion: example.com/v1\nkind: NodeWrightList\nitems:\n- {kind: \"\", apiVersion: \"\"}\n",
			want:    []map[string]any{{"apiVersion": "example.com/v1", "kind": "NodeWright"}},
		},
		{
			name:    "list item naming its own kind keeps it",
			content: "apiVersion: example.com/v1\nkind: NodeWrightList\nitems:\n- {kind: ConfigMap}\n",
			want:    []map[string]any{{"kind": "ConfigMap"}},
		},
		{
			name:    "list item naming only an apiVersion names no kind",
			content: "apiVersion: example.com/v1\nkind: NodeWrightList\nitems:\n- {apiVersion: v1}\n",
			wantErr: itemNoKind,
		},
		{
			name:    "list item whose kind is not a string beside an apiVersion names no kind",
			content: "apiVersion: example.com/v1\nkind: NodeWrightList\nitems:\n- {kind: 5, apiVersion: v1}\n",
			wantErr: itemNoKind,
		},
		{
			name:    "list item whose kind and apiVersion are not strings takes the list's",
			content: "apiVersion: example.com/v1\nkind: NodeWrightList\nitems:\n- {kind: true, apiVersion: 1}\n",
			want:    []map[string]any{{"apiVersion": "example.com/v1", "kind": "NodeWright"}},
		},
		{
			name:    "typed list whose apiVersion is not a string gives its items an empty one",
			content: "apiVersion: 1\nkind: NodeWrightList\nitems:\n- metadata: {name: a}\n",
			want: []map[string]any{{"apiVersion": "", "kind": "NodeWright",
				"metadata": map[string]any{"name": "a"}}},
		},
		{
			name:    "generic List item naming no kind",
			content: "apiVersion: v1\nkind: List\nitems:\n- metadata: {name: a}\n",
			wantErr: itemNoKind,
		},
		{
			name:    "null item in a typed list takes the list's kind and apiVersion",
			content: "apiVersion: example.com/v1\nkind: NodeWrightList\nitems:\n- null\n",
			want:    []map[string]any{{"apiVersion": "example.com/v1", "kind": "NodeWright"}},
		},
		{name: "null item in a generic List names no kind", content: "apiVersion: v1\nkind: List\nitems:\n- null\n", wantErr: itemNoKind},
		{
			name: "JSON stream",
			content: `{"kind": "A"}
{"kind": "List", "items": [{"kind": "NodeWright", "metadata": {"name": "a"}, "spec": {"n": 8}}]}`,
			want: []map[string]any{{"kind": "A"}, {"kind": "NodeWright", "metadata": map[string]any{"name": "a"},
				"spec": map[string]any{"n": int64(8)}}},
			roundTrip: &result{wantErr: notParsed},
		},
		{
			name:    "JSON document",
			content: `{"kind": "List", "items": [{"kind": "NodeWright", "metadata": {"name": "a"}, "spec": {"n": 8}}]}`,
			want: []map[string]any{{"kind": "NodeWright", "metadata": map[string]any{"name": "a"},
				"spec": map[string]any{"n": int64(8)}}},
		},
		{
			name:    "flow mapping that is not JSON",
			content: "{kind: NodeWright, metadata: {name: a}}\n",
			want:    []map[string]any{{"kind": "NodeWright", "metadata": map[string]any{"name": "a"}}},
		},
		{
			name:    "merge key",
			content: "base: &b {kind: NodeWright}\n<<: *b\n",
			want:    []map[string]any{{"base": map[string]any{"kind": "NodeWright"}, "kind": "NodeWright"}},
		},
		{
			name:    "quoted and flow-style fields",
			content: "apiVersion: 'example.com/v1'\nkind: \"NodeWright\"\nmetadata: {name: a}\n",
			want: []map[string]any{{"apiVersion": "example.com/v1", "kind": "NodeWright",
				"metadata": map[string]any{"name": "a"}}},
		},
		{
			name:    "kind spelled with an escape",
			content: "kind: \"Node\\u0057right\"\n",
			want:    []map[string]any{{"kind": "NodeWright"}},
		},
		{name: "null items field lists nothing", content: "kind: List\nitems: null\n"},
		{name: "empty list", content: "kind: List\nitems: []\n"},
		{
			name:    "object with an items field is a list whatever its kind",
			content: "apiVersion: apps/v1\nkind: Deployment\nitems:\n- metadata: {name: a}\n",
			want: []map[string]any{{"apiVersion": "apps/v1", "kind": "Deployment",
				"metadata": map[string]any{"name": "a"}}},
		},
		{
			name:    "list kind without an items field is an object",
			content: "kind: NodeWrightList\nmetadata: {name: a}\n",
			want:    []map[string]any{{"kind": "NodeWrightList", "metadata": map[string]any{"name": "a"}}},
		},
		{
			name:    "list item whose items field is null is an object",
			content: "kind: List\nitems:\n- {kind: List, items: null}\n",
			want:    []map[string]any{{"kind": "List", "items": nil}},
		},
		{
			name:    "list item whose items field is not a sequence is an object",
			content: "kind: List\nitems:\n- {kind: List, items: {a: b}}\n",
			want:    []map[string]any{{"kind": "List", "items": map[string]any{"a": "b"}}},
		},
		{
			name:    "integers decode as int64 and dates as strings",
			content: "kind: X\nspec: {numVfs: 8, mtu: 1.5, date: 2026-12-08}\n",
			want: []map[string]any{{"kind": "X",
				"spec": map[string]any{"numVfs": int64(8), "mtu": 1.5, "date": "2026-12-08"}}},
		},
		{
			name:    "repeated key, of which the last wins",
			content: "kind: ConfigMap\nkind: NodeWright\n",
			want:    []map[string]any{{"kind": "NodeWright"}},
		},
		{name: "empty, null and comment-only documents", content: "---\n# off\n---\nnull\n---\n"},
		{
			name:    "objects of every document in order",
			content: "kind: A\n---\nkind: List\nitems:\n- {kind: B}\n- {kind: C}\n---\nkind: D\n",
			want:    []map[string]any{{"kind": "A"}, {"kind": "B"}, {"kind": "C"}, {"kind": "D"}},
		},
		{
			name:      "%YAML directive",
			content:   "%YAML 1.1\n---\nkind: NodeWright\n",
			wantErr:   notParsed,
			roundTrip: &result{want: []map[string]any{{"kind": "NodeWright"}}},
		},
		{
			name:      "document on the line of its marker",
			content:   "kind: A\n--- {kind: B}\n",
			wantErr:   "invalid Yaml document separator",
			roundTrip: &result{want: []map[string]any{{"kind": "A"}, {"kind": "B"}}},
		},
		{
			name:    "list nested in a list",
			content: "kind: List\nitems:\n- kind: List\n  items:\n  - {kind: NodeWright}\n",
			wantErr: nestedList,
		},
		{name: "empty list nested in a list", content: "kind: List\nitems:\n- {kind: List, items: []}\n", wantErr: nestedList},
		{
			name:    "typed list nested in a list",
			content: "kind: List\nitems:\n- kind: NodeWrightList\n  items:\n  - metadata: {name: a}\n",
			wantErr: nestedList,
		},
		{name: "items field that is not a sequence", content: "kind: List\nitems: {a: b}\n", wantErr: notDecoded},
		{name: "list item that is not an object", content: "kind: List\nitems:\n- 5\n", wantErr: notDecoded},
		{name: "document naming no kind", content: "metadata: {name: a}\n", wantErr: noKind},
		{name: "document whose kind is not a string", content: "kind: 5\nmetadata: {name: a}\n", wantErr: noKind},
		{
			name:    "document whose apiVersion does not parse",
			content: "apiVersion: a/b/c\nkind: ConfigMap\n",
			wantErr: "names no kind, or an apiVersion that does not parse",
		},
		{name: "empty mapping document", content: "{}\n", wantErr: noKind},
		{name: "document naming no kind after one that does", content: "kind: X\n---\n{}\n", wantErr: noKind},
		{name: "document naming no kind before one that does", content: "{}\n---\nkind: A\n", wantErr: noKind},
		{name: "list naming no kind", content: "items:\n- {kind: NodeWright}\n", wantErr: noKind},
		{name: "scalar document", content: "just text\n", wantErr: notDecoded},
		{name: "invalid YAML", content: "kind: [unclosed\n", wantErr: notParsed},
		{name: "a key that is not a string", content: "? [a]\n: b\n", wantErr: notParsed},
		{name: "mapping as a key", content: "kind: Skyhook\nmetadata:\n  name: {{ .Chart.Name }}\n", wantErr: notParsed},
		{name: "empty input", content: ""},
		{
			name:      "document tagged null with other text",
			content:   "!!null x\n---\nkind: A\n",
			wantErr:   notParsed,
			roundTrip: &result{want: []map[string]any{{"kind": "A"}}},
		},
		{
			name:    "mapping tagged null",
			content: "!!null\nkind: A\n",
			want:    []map[string]any{{"kind": "A"}},
		},
		{
			name:      "text directly after a marker in a document tagged null",
			content:   "!!null\n---{\"kind\":\"A\"}\n",
			wantErr:   notParsed,
			roundTrip: &result{wantErr: notParsed + ", line 2 has text directly after its"},
		},
		{
			name:      "text directly after a marker after CR in a document tagged null",
			content:   "!!null\r---{\"kind\":\"A\"}\n",
			wantErr:   notParsed,
			roundTrip: &result{},
		},
		{
			name:      "comment directly after a marker in a document after one tagged null",
			content:   "!!null x\n---\nkind: A\n---#c: B\n",
			wantErr:   notParsed,
			roundTrip: &result{want: []map[string]any{{"kind": "A"}}},
		},
		{
			name:    "text directly after a marker after CR at the start",
			content: "\r---items:\n- {apiVersion: v1, kind: B}\nkind: A\n",
			wantErr: notParsed + ", line 2 has text directly after its",
		},
		{
			name:    "text directly after a marker after NEL at the start",
			content: "\u0085---items:\n- {apiVersion: v1, kind: B}\nkind: A\n",
			wantErr: notParsed + ", line 2 has text directly after its",
		},
		{
			name:    "text directly after a marker after LS at the start",
			content: "\u2028---items:\n- {apiVersion: v1, kind: B}\nkind: A\n",
			wantErr: notParsed + ", line 2 has text directly after its",
		},
		{
			name:    "text directly after a marker after PS at the start",
			content: "\u2029---items:\n- {apiVersion: v1, kind: B}\nkind: A\n",
			wantErr: notParsed + ", line 2 has text directly after its",
		},
		{
			name:    "text directly after a marker after a no-break space at the start",
			content: "\u00a0---items:\n- {apiVersion: v1, kind: B}\nkind: A\n",
			wantErr: notParsed + ", line 1 has text directly after its",
		},
		{
			name:    "text directly after a marker after blank lines and a space at the start",
			content: "\n\r\n ---x: z\n kind: A\n",
			wantErr: notParsed + ", line 3 has text directly after its",
		},
		{
			name:    "comment directly after a marker after a blank line at the start",
			content: "\n---#c: B\n---\nkind: A\n",
			want:    []map[string]any{{"kind": "A"}},
		},
		{name: "marker after CR at the start", content: "\r---\nkind: A\n", want: []map[string]any{{"kind": "A"}}},
		{name: "marker and a space after CR at the start", content: "\r--- \nkind: A\n", want: []map[string]any{{"kind": "A"}}},
		{name: "marker and a tab after CR at the start", content: "\r---\t\nkind: A\n", want: []map[string]any{{"kind": "A"}}},
		{name: "text directly after a marker", content: "kind: A\n---kind: B\n", wantErr: notParsed},
		{
			name:      "text directly after a marker at the start",
			content:   "---x: y\nkind: A\n",
			wantErr:   notParsed,
			roundTrip: &result{wantErr: notParsed + ", line 1 has text directly after its"},
		},
		{
			name:    "text directly after a marker after a byte order mark",
			content: "\ufeff---x: z\nkind: A\n",
			want:    []map[string]any{{"---x": "z", "kind": "A"}},
		},
		{
			name:      "text directly after a marker in a later document",
			content:   "kind: A\n---\nkind: B\n---x: y\n",
			wantErr:   notParsed,
			roundTrip: &result{wantErr: notParsed + ", line 4 has text directly after its"},
		},
		{
			name:    "comment directly after a marker",
			content: "kind: A\n---#c: B\n",
			want:    []map[string]any{{"kind": "A"}},
		},
		{
			name:      "comment directly after a marker before more keys",
			content:   "kind: A\n---#c: B\nkind: C\n",
			want:      []map[string]any{{"kind": "A"}, {"kind": "C"}},
			roundTrip: &result{wantErr: notParsed},
		},
		{
			name:      "comment directly after a marker before a block value",
			content:   "kind: A\n---#c:\n  kind: B\n",
			want:      []map[string]any{{"kind": "A"}, {"kind": "B"}},
			roundTrip: &result{wantErr: notParsed},
		},
		{
			name:      "comment directly after a marker before a block scalar",
			content:   "kind: A\n---#c: |\n  kind: B\n",
			want:      []map[string]any{{"kind": "A"}, {"kind": "B"}},
			roundTrip: &result{wantErr: notParsed},
		},
		{
			name:      "comment directly after a marker as the only key of a document",
			content:   "kind: A\n---\n---#c: B\n",
			wantErr:   noKind,
			roundTrip: &result{want: []map[string]any{{"kind": "A"}}},
		},
		{
			name:    "comment directly after a marker before comment lines",
			content: "kind: A\n---#c: B\n# d\n  # e\n",
			want:    []map[string]any{{"kind": "A"}},
		},
		{
			name:    "comment directly after a marker before a block scalar of comment lines",
			content: "kind: A\n---#c: |\n  # kind: B\n",
			want:    []map[string]any{{"kind": "A"}},
		},
		{
			name:    "comment directly after a marker with an alias value",
			content: "kind: A\nmetadata: &m {name: a}\n---#c: *m\n",
			want:    []map[string]any{{"kind": "A", "metadata": map[string]any{"name": "a"}}},
		},
		{
			name:    "comment directly after a marker with an alias in a flow value",
			content: "kind: A\nmetadata: &m {name: a}\n---#c: [*m]\n",
			want:    []map[string]any{{"kind": "A", "metadata": map[string]any{"name": "a"}}},
		},
		{
			name:    "comment directly after a marker before a document",
			content: "kind: A\n---#c: B\n---\nkind: C\n",
			want:    []map[string]any{{"kind": "A"}, {"kind": "C"}},
		},
		{
			name:    "comment directly after a marker before text directly after a marker",
			content: "kind: A\n---#c: B\n---kind: C\n",
			wantErr: notParsed,
		},
		{
			name:    "comment directly after a marker before a quoted value that spans a marker",
			content: "kind: A\n---#c: \"\n---#d\nkind: B\nnote: x\"\n",
			wantErr: notParsed,
		},
		{
			name:    "comment directly after a marker after CR",
			content: "kind: A\r---#c: B\r",
			want:    []map[string]any{{"kind": "A", "---#c": "B"}},
		},
		{
			name:    "comment directly after a marker after CRLF",
			content: "kind: A\r\n---#c: B\r\n",
			want:    []map[string]any{{"kind": "A"}},
		},
		{
			name:    "comment directly after a marker after NEL",
			content: "kind: A\u0085---#c: B\u0085",
			want:    []map[string]any{{"kind": "A", "---#c": "B"}},
		},
		{
			name:    "comment directly after a marker after LS",
			content: "kind: A\u2028---#c: B\u2028",
			want:    []map[string]any{{"kind": "A", "---#c": "B"}},
		},
		{
			name:    "comment directly after a marker after PS",
			content: "kind: A\u2029---#c: B\u2029",
			want:    []map[string]any{{"kind": "A", "---#c": "B"}},
		},
		{
			name:      "comment directly after a marker before a key after CR",
			content:   "kind: A\r\n---#c: B\rkind: C\n",
			wantErr:   notParsed + ", line 3 follows the comment on a",
			roundTrip: &result{wantErr: notParsed + ", line 2 has text directly after its"},
		},
		{
			name:      "comment directly after a marker before text directly after a marker after CR",
			content:   "kind: A\n---#c: B\r---x: y\rkind: C\n",
			wantErr:   notParsed + ", line 3 follows the comment on a",
			roundTrip: &result{wantErr: notParsed + ", line 2 has text directly after its"},
		},
		{
			name:    "comment directly after a marker before a comment after CR",
			content: "kind: A\n---#c: B\r# d\n",
			want:    []map[string]any{{"kind": "A"}},
		},
		{
			name:    "comment directly after a marker before an indented comment after CR",
			content: "kind: A\n---#c: B\r \t # d\n",
			want:    []map[string]any{{"kind": "A"}},
		},
		{
			name:      "comment directly after a marker before a no-break space and a comment after CR",
			content:   "kind: A\n---#c: B\r  \u00a0# d\n",
			wantErr:   notParsed + ", line 3 follows the comment on a",
			roundTrip: &result{wantErr: notParsed + ", line 2 has text directly after its"},
		},
		{
			name:      "form feed before a comment directly after a marker before a key after CR",
			content:   "kind: A\n---\f# c\rkind: C\n",
			wantErr:   notParsed + ", line 3 follows the comment on a",
			roundTrip: &result{wantErr: notParsed},
		},
		{
			name:      "marker, a space and a form feed before a comment and a key after CR",
			content:   "kind: A\n--- \f\r# c\rkind: C\n",
			wantErr:   notParsed + ", line 4 follows the comment on a",
			roundTrip: &result{wantErr: notParsed},
		},
		{
			name:      "comment after a marker before a comment and a key after CR",
			content:   "kind: A\n--- # c\r# d\rkind: C\n",
			wantErr:   notParsed + ", line 4 follows the comment on a",
			roundTrip: &result{want: []map[string]any{{"kind": "A"}, {"kind": "C"}}},
		},
		{
			name:      "comment after a marker at the start before a key after CR",
			content:   "--- # c\rkind: C\n",
			wantErr:   notParsed + ", line 2 follows the comment on a",
			roundTrip: &result{want: []map[string]any{{"kind": "C"}}},
		},
		{
			name:      "marker before a comment and a key after CR",
			content:   "kind: A\n---\r# c\rkind: C\n",
			wantErr:   notParsed + ", line 4 follows the comment on a",
			roundTrip: &result{want: []map[string]any{{"kind": "A"}, {"kind": "C"}}},
		},
		{
			name:    "text directly after a marker after NEL",
			content: "kind: A\u0085---x: z\n",
			want:    []map[string]any{{"kind": "A", "---x": "z"}},
		},
		{
			name:      "comment directly after a marker after NEL in UTF-16LE",
			content:   utf16Stream(binary.LittleEndian, "kind: A\u0085---#c: B\u0085"),
			wantErr:   notParsed,
			roundTrip: &result{want: []map[string]any{{"kind": "A", "---#c": "B"}}},
		},
		{
			name:    "comment directly after a marker in UTF-16BE",
			content: utf16Stream(binary.BigEndian, "kind: A\n---#c: B\n"),
			want:    []map[string]any{{"kind": "A", "---#c": "B"}},
		},
		{
			name:    "UTF-16 stream with an odd trailing byte",
			content: utf16Stream(binary.LittleEndian, "kind: A\n---#c: B\n") + "x",
			wantErr: notParsed,
		},
		{
			name:      "flow mapping line that starts with ---",
			content:   "kind: A\ndata: {\n---key: v}\n",
			wantErr:   notParsed,
			roundTrip: &result{want: []map[string]any{{"kind": "A", "data": map[string]any{"---key": "v"}}}},
		},
		{
			name:      "top-level flow mapping line that starts with ---",
			content:   "{kind: A,\n---a: b}\n",
			wantErr:   notParsed,
			roundTrip: &result{want: []map[string]any{{"kind": "A", "---a": "b"}}},
		},
		{
			name:      "quoted scalar line that starts with ---",
			content:   "kind: A\nnote: \"x\n---y\"\n",
			wantErr:   notParsed,
			roundTrip: &result{want: []map[string]any{{"kind": "A", "note": "x ---y"}}},
		},
		{
			name:    "quoted key that starts with ---",
			content: "\"---a\": b\nkind: A\n",
			want:    []map[string]any{{"---a": "b", "kind": "A"}},
		},
		{
			name:    "explicit key that starts with ---",
			content: "? ---a\n: b\nkind: A\n",
			want:    []map[string]any{{"---a": "b", "kind": "A"}},
		},
		{
			name:    "anchored key that starts with ---",
			content: "&k ---a: b\nkind: A\n",
			want:    []map[string]any{{"---a": "b", "kind": "A"}},
		},
		{
			name:    "alias key that starts with ---",
			content: "data: {key: &---kind kind}\n*---kind : A\n",
			want:    []map[string]any{{"data": map[string]any{"key": "kind"}, "kind": "A"}},
		},
	}

	for _, tc := range tests {
		for _, roundTrip := range []bool{false, true} {
			name := tc.name
			want := result{want: tc.want, wantErr: tc.wantErr}
			var opts []ReadOption
			if roundTrip {
				name += "/round trip"
				opts = append(opts, WithYAMLRoundTrip())
				if tc.roundTrip != nil {
					want = *tc.roundTrip
				}
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				got, err := ReadObjects([]byte(tc.content), opts...)
				if want.wantErr != "" {
					errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, want.wantErr)
					if got != nil {
						t.Errorf("objects = %v with an error, want none", got)
					}
					return
				}
				if err != nil {
					t.Fatalf("ReadObjects() error = %v", err)
				}
				if (len(got) != 0 || len(want.want) != 0) && !reflect.DeepEqual(got, want.want) {
					t.Errorf("ReadObjects() = %#v, want %#v", got, want.want)
				}
			})
		}
	}
}

func TestLineParses(t *testing.T) {
	t.Parallel()

	lines := streamLines("---#c: *m\n---#c: [*m, *n]\n---#c: *a-b_1\n---#c: \"")
	anchors := map[string]bool{"m": true, "n": true, "a-b_1": true}
	tests := []struct {
		name    string
		line    int
		anchors map[string]bool
		want    bool
	}{
		{"alias of a defined anchor", 1, anchors, true},
		{"aliases in a flow value", 2, anchors, true},
		{"alias whose name holds - and _", 3, anchors, true},
		{"alias of an anchor not defined", 1, nil, false},
		{"line that opens a quoted scalar", 4, anchors, false},
		{"line past the last", 5, anchors, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := lineParses(lines, tt.line, tt.anchors); got != tt.want {
				t.Errorf("lineParses(%d, %v) = %v, want %v", tt.line, tt.anchors, got, tt.want)
			}
		})
	}
}

// utf16Stream returns s encoded as UTF-16 in order, after a byte order mark.
func utf16Stream(order binary.AppendByteOrder, s string) string {
	out := order.AppendUint16(nil, 0xfeff)
	for _, unit := range utf16.Encode([]rune(s)) {
		out = order.AppendUint16(out, unit)
	}
	return string(out)
}
