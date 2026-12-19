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

package bom

import (
	"maps"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestGateOn(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		enabledBy *string
		values    map[string]any
		want      bool
		wantErr   string
	}{
		{"nil gate", nil, map[string]any{"x": "blocks"}, true, ""},
		{"empty gate", new(""), map[string]any{"x": "blocks"}, true, ""},
		{"true", new("x.enabled"), map[string]any{"x": map[string]any{"enabled": true}}, true, ""},
		{"false", new("x.enabled"), map[string]any{"x": map[string]any{"enabled": false}}, false, ""},
		{"absent leaf", new("x.enabled"), map[string]any{"x": map[string]any{}}, false, ""},
		{"absent ancestor", new("x.enabled"), map[string]any{"y": true}, false, ""},
		{"nil values", new("x.enabled"), nil, false, ""},
		{"null leaf", new("x.enabled"), map[string]any{"x": map[string]any{"enabled": nil}}, false,
			`enabledBy "x.enabled" is null in the values. A gate must be the bool true or false`},
		{"string true", new("x.enabled"), map[string]any{"x": map[string]any{"enabled": "true"}}, false,
			`enabledBy "x.enabled" is a string in the values`},
		{"empty string", new("x.enabled"), map[string]any{"x": map[string]any{"enabled": ""}}, false,
			`enabledBy "x.enabled" is a string in the values`},
		{"integer", new("x.enabled"), map[string]any{"x": map[string]any{"enabled": 1}}, false,
			`enabledBy "x.enabled" is a number in the values`},
		{"float", new("x.enabled"), map[string]any{"x": map[string]any{"enabled": 0.0}}, false,
			`enabledBy "x.enabled" is a number in the values`},
		{"unsigned integer", new("x.enabled"), map[string]any{"x": map[string]any{"enabled": uint64(1)}}, false,
			`enabledBy "x.enabled" is a number in the values`},
		{"map", new("x"), map[string]any{"x": map[string]any{"enabled": true}}, false,
			`enabledBy "x" is a map in the values`},
		{"list", new("x"), map[string]any{"x": []any{true}}, false, `enabledBy "x" is a list in the values`},
		{"other type", new("x"), map[string]any{"x": map[string]bool{"enabled": true}}, false,
			`enabledBy "x" is a map[string]bool in the values`},
		{"nested path", new("a.b.c.enabled"),
			map[string]any{"a": map[string]any{"b": map[string]any{"c": map[string]any{"enabled": true}}}}, true, ""},
		{"blocked by a scalar", new("x.enabled"), map[string]any{"x": true}, false,
			`enabledBy "x.enabled" cannot be read from the values`},
		{"blocked by a list", new("x.enabled"), map[string]any{"x": []any{map[string]any{"enabled": true}}}, false,
			`enabledBy "x.enabled" cannot be read from the values`},
		{"blocked by a null", new("a.x.enabled"), map[string]any{"a": map[string]any{"x": nil}}, false,
			`enabledBy "a.x.enabled" cannot be read from the values`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := GateOn(tt.enabledBy, tt.values)
			if tt.wantErr != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
				if got {
					t.Errorf("GateOn() = true with an error, want false")
				}
				return
			}
			if err != nil {
				t.Fatalf("GateOn() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("GateOn() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGateValues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		enabledBy []*string
		want      map[string]any
	}{
		{"no gates", nil, map[string]any{}},
		{"only nil and empty gates", []*string{nil, new("")}, map[string]any{}},
		{"one gate", []*string{new("x.enabled")}, map[string]any{"x.enabled": true}},
		{"two items on one gate", []*string{new("x.enabled"), nil, new("x.enabled")},
			map[string]any{"x.enabled": true}},
		{"sibling gates", []*string{new("x.b"), new("x.a")}, map[string]any{"x.a": true, "x.b": true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := GateValues(tt.enabledBy...)
			if got == nil || !maps.Equal(got, tt.want) {
				t.Errorf("GateValues() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestGateParsedItems covers a launched and a rendered item as the parser
// returns them, gated by different values.
func TestGateParsedItems(t *testing.T) {
	t.Parallel()

	d, err := ParseDeclaredImages("c", []byte(`component: c
charts:
  - repository: r
    chart: c
    sourceVersion: "1"
    launched:
      - {image: "a:1", enabledBy: agent.enabled, source: s}
      - {image: "b:1", source: s}
    rendered:
      - {image: "c:1", enabledBy: cache.enabled, pins: [{tag: cache.image.tag}]}
`))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	entry := d.Charts[0]
	agent, ungated, cache := entry.Launched[0], entry.Launched[1], entry.Rendered[0]

	values := map[string]any{"agent": map[string]any{"enabled": true}, "cache": map[string]any{"enabled": false}}
	for _, tt := range []struct {
		name      string
		enabledBy *string
		want      bool
	}{
		{"launched item on", agent.EnabledBy, true},
		{"ungated launched item", ungated.EnabledBy, true},
		{"rendered item off", cache.EnabledBy, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, onErr := GateOn(tt.enabledBy, values)
			if onErr != nil || got != tt.want {
				t.Errorf("GateOn() = %v, %v, want %v", got, onErr, tt.want)
			}
		})
	}

	got := GateValues(agent.EnabledBy, ungated.EnabledBy, cache.EnabledBy)
	if want := map[string]any{"agent.enabled": true, "cache.enabled": true}; !maps.Equal(got, want) {
		t.Errorf("GateValues() = %v, want %v", got, want)
	}
}
