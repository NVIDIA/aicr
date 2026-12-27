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

package strictdoc

import (
	"reflect"
	"strings"
	"testing"
)

// TestStrictDecode covers the refusals Decode promises, in both encodings.
func TestStrictDecode(t *testing.T) {
	type rule struct {
		Identity string `json:"identity" yaml:"identity"`
	}
	type doc struct {
		Kind string `json:"kind" yaml:"kind"`
		Rule rule   `json:"rule" yaml:"rule"`
	}
	// A want of "" expects success.
	tests := []struct {
		name, input, want string
	}{
		{"JSON", `{"kind": "a", "rule": {"identity": "b"}}`, ""},
		{"YAML", "kind: a\nrule: {identity: b}\n", ""},
		{"YAML flow mapping", "{kind: a, rule: {identity: b}}", ""},
		{"JSON keys differing only in case", `{"rule": {"identity": "a", "Identity": "b"}}`,
			`rule.Identity: differs from "identity" only in case`},
		{"JSON key repeated", `{"rule": {"identity": "a", "identity": "b"}}`, "rule.identity: is repeated"},
		{"JSON top-level key repeated", `{"kind": "a", "kind": "b"}`, "kind: is repeated"},
		{"JSON key in another case", `{"Kind": "a"}`, `Kind: is not a field; use "kind"`},
		{"JSON unknown field", `{"extra": 1}`, "extra"},
		{"YAML unknown field", "extra: 1\n", "extra"},
		{"flow YAML unknown field", "{extra: 1}", "extra"},
		{"flow YAML key repeated", "{rule: {identity: a, identity: b}}", `mapping key "identity" already defined`},
		{"block YAML key repeated", "rule:\n  identity: a\n  identity: b\n", `mapping key "identity" already defined`},
		{"YAML key in another case", "Kind: a\n", "Kind"},
		{"two YAML documents", "kind: a\n---\nkind: b\n", "one document"},
		{"malformed second YAML document", "kind: a\n---\nkind: [\n", "one document"},
		{"JSON then a second value", `{"kind": "a"}{}`, "one document"},
		{"empty input", "", "EOF"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got doc
			err := Decode([]byte(tt.input), &got)
			if tt.want == "" {
				if err != nil || got.Kind != "a" || got.Rule.Identity != "b" {
					t.Errorf("Decode() = %+v, %v", got, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("Decode() error = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}

// DecodeLenient reads a document's header ahead of Decode, so it must accept
// fields its target does not declare.
func TestDecodeLenient(t *testing.T) {
	for _, input := range []string{`{"kind": "a", "extra": 1}`, "kind: a\nextra: 1\n"} {
		var got struct {
			Kind string `json:"kind" yaml:"kind"`
		}
		if err := DecodeLenient([]byte(input), &got); err != nil || got.Kind != "a" {
			t.Errorf("DecodeLenient(%q) = %q, %v", input, got.Kind, err)
		}
	}
}

// TestCheckJSONKeys covers the key walk apart from Decode, whose strict decode
// refuses unknown keys before the walk sees them.
func TestCheckJSONKeys(t *testing.T) {
	type inner struct {
		Value string `json:"value"`
	}
	type doc struct {
		Named    string `json:"named"`
		Untagged string
		Skipped  string         `json:"-"`
		Inner    *inner         `json:"inner"`
		List     []inner        `json:"list"`
		Free     map[string]any `json:"free"`
	}
	// A want of "" expects success; malformed input expects any error.
	tests := []struct {
		name, input, want string
		malformed         bool
	}{
		{"valid", `{"named": "a", "Untagged": "b", "inner": {"value": "c"}, "list": [{"value": "d"}], "free": {"x": {"y": [1]}}}`, "", false},
		{"unnamed field in another case", `{"untagged": "b"}`, `untagged: is not a field; use "Untagged"`, false},
		{"skipped field", `{"Skipped": "x"}`, "Skipped: is not a field", false},
		{"unknown field", `{"other": 1}`, "other: is not a field", false},
		{"repeat in a pointer field", `{"inner": {"value": "a", "value": "b"}}`, "inner.value: is repeated", false},
		{"repeat in a list item", `{"list": [{"value": "a"}, {"value": "a", "value": "b"}]}`, "list[1].value: is repeated", false},
		{"repeat in a free-form object", `{"free": {"x": 1, "x": 2}}`, "free.x: is repeated", false},
		{"case in a free-form object", `{"free": {"a": {"x": 1, "X": 2}}}`, `free.a.X: differs from "x" only in case`, false},
		{"empty input", ``, "", true},
		{"non-string key", `{1: 2}`, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkJSONKeys([]byte(tt.input), reflect.TypeFor[*doc]())
			if tt.malformed {
				if err == nil {
					t.Error("checkJSONKeys() error = nil, want one")
				}
				return
			}
			if tt.want == "" {
				if err != nil {
					t.Errorf("checkJSONKeys() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("checkJSONKeys() error = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}
