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

package helm

import "testing"

func TestTruthy(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		value any
		want  bool
	}{
		{"nil", nil, false},
		{"bool true", true, true},
		{"bool false", false, false},
		{"empty string", "", false},
		{"string false", "false", true},
		{"string true", "true", true},
		{"zero int", 0, false},
		{"nonzero int", 1, true},
		{"zero float", float64(0), false},
		{"nonzero float", float64(1), true},
		{"empty map", map[string]any{}, false},
		{"non-empty map", map[string]any{"a": 1}, true},
		{"empty slice", []any{}, false},
		{"non-empty slice", []any{"x"}, true},
		{"zero int32", int32(0), false},
		{"zero uint", uint(0), false},
		{"zero float32", float32(0), false},
		{"nonzero int32", int32(3), true},
		{"nil pointer", (*bool)(nil), false},
		{"pointer to false", new(bool), true},
		{"empty struct", struct{}{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := Truthy(tt.value); got != tt.want {
				t.Errorf("Truthy(%#v) = %v, want %v", tt.value, got, tt.want)
			}
		})
	}
}
