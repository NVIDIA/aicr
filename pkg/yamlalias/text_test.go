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

package yamlalias

import (
	"testing"

	"gopkg.in/yaml.v3"
)

func TestText(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		text string
		ok   bool
	}{
		{"string", `a: " x "`, " x ", true},
		{"empty string", `a: ""`, "", true},
		{"number", "a: 1.10", "1.10", true},
		{"quoted null", `a: "null"`, "null", true},
		{"null", "a: null", "", false},
		{"tilde", "a: ~", "", false},
		{"no value", "a:", "", false},
		{"alias to a string", "b: &x y\na: *x", "y", true},
		{"alias to a null", "b: &x null\na: *x", "", false},
		{"mapping", "a: {b: c}", "", false},
		{"sequence", "a: [b]", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var doc yaml.Node
			if err := yaml.Unmarshal([]byte(tt.yaml), &doc); err != nil {
				t.Fatal(err)
			}
			fields := doc.Content[0].Content
			if text, ok := Text(fields[len(fields)-1]); text != tt.text || ok != tt.ok {
				t.Errorf("Text() = %q, %v, want %q, %v", text, ok, tt.text, tt.ok)
			}
		})
	}
	if text, ok := Text(nil); text != "" || ok {
		t.Errorf("Text(nil) = %q, %v, want empty and false", text, ok)
	}
}
