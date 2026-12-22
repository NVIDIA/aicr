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

package fileformat

import (
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestDecodeOne(t *testing.T) {
	t.Parallel()
	type doc struct {
		A int `json:"a" yaml:"a"`
	}
	decoders := map[string]func(string) interface{ Decode(v any) error }{
		"yaml": func(s string) interface{ Decode(v any) error } { return yaml.NewDecoder(strings.NewReader(s)) },
		"json": func(s string) interface{ Decode(v any) error } { return json.NewDecoder(strings.NewReader(s)) },
	}
	tests := []struct {
		name      string
		format    string
		input     string
		extra     any // nil decodes a second document into a doc
		want      Documents
		wantErr   bool
		wantFirst int
		wantExtra int
	}{
		{"yaml no document", "yaml", "", nil, NoDocument, true, 0, 0},
		{"yaml first does not decode", "yaml", "a: [\n", nil, BadDocument, true, 0, 0},
		{"yaml one document", "yaml", "a: 1\n", nil, OneDocument, false, 1, 0},
		{"yaml second document", "yaml", "a: 1\n---\na: 2\n", nil, ExtraDocument, false, 1, 2},
		{"yaml second document of another shape", "yaml", "a: 1\n---\na: [2]\n", nil, BadExtraDocument, true, 1, 0},
		{"yaml second document into a node", "yaml", "a: 1\n---\na: [2]\n", new(yaml.Node), ExtraDocument, false, 1, 0},
		{"yaml bare trailing separator", "yaml", "a: 1\n---\n", nil, ExtraDocument, false, 1, 0},
		{"yaml bare trailing separator into a node", "yaml", "a: 1\n---\n", new(yaml.Node), ExtraDocument, false, 1, 0},
		{"yaml second does not decode", "yaml", "a: 1\n---\na: [\n", nil, BadExtraDocument, true, 1, 0},
		{"json no document", "json", " \n", nil, NoDocument, true, 0, 0},
		{"json first does not decode", "json", `{"a":`, nil, BadDocument, true, 0, 0},
		{"json one document", "json", `{"a":1}` + "\n", nil, OneDocument, false, 1, 0},
		{"json second document", "json", `{"a":1} {"a":2}`, nil, ExtraDocument, false, 1, 2},
		{"json second does not decode", "json", `{"a":1} ]`, nil, BadExtraDocument, true, 1, 0},
		{"json trailing scalar", "json", `{"a":1} 42`, nil, BadExtraDocument, true, 1, 0},
		{"json trailing scalar into any", "json", `{"a":1} 42`, new(any), ExtraDocument, false, 1, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var first, second doc
			extra := tt.extra
			if extra == nil {
				extra = &second
			}
			got, err := DecodeOne(decoders[tt.format](tt.input), &first, extra)
			if got != tt.want {
				t.Errorf("DecodeOne() = %d, want %d", got, tt.want)
			}
			if (err != nil) != tt.wantErr {
				t.Errorf("DecodeOne() error = %v, wantErr %v", err, tt.wantErr)
			}
			if (tt.want == NoDocument) != errors.Is(err, io.EOF) {
				t.Errorf("DecodeOne() error = %v, want io.EOF only for NoDocument", err)
			}
			if first.A != tt.wantFirst || second.A != tt.wantExtra {
				t.Errorf("decoded first %d and extra %d, want %d and %d", first.A, second.A, tt.wantFirst, tt.wantExtra)
			}
		})
	}
}
