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

package valuepath

import (
	"reflect"
	"testing"
)

func TestLookup(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		values    map[string]any
		path      string
		wantValue any
		wantState State
	}{
		{
			name:      "top-level key",
			values:    map[string]any{"clusterName": "prod"},
			path:      "clusterName",
			wantValue: "prod",
			wantState: Present,
		},
		{
			name:      "nested key",
			values:    map[string]any{"network": map[string]any{"subnet": map[string]any{"id": "subnet-123"}}},
			path:      "network.subnet.id",
			wantValue: "subnet-123",
			wantState: Present,
		},
		{
			name:      "value is a map",
			values:    map[string]any{"driver": map[string]any{"config": map[string]any{"a": "b"}}},
			path:      "driver.config",
			wantValue: map[string]any{"a": "b"},
			wantState: Present,
		},
		{
			name:      "null at the end is present",
			values:    map[string]any{"driver": map[string]any{"version": nil}},
			path:      "driver.version",
			wantState: Present,
		},
		{
			name:      "missing top-level key",
			values:    map[string]any{"other": "value"},
			path:      "missing",
			wantState: Absent,
		},
		{
			name:      "missing key below a map",
			values:    map[string]any{"driver": map[string]any{"version": "580"}},
			path:      "driver.missing.field",
			wantState: Absent,
		},
		{
			name:      "nil map",
			path:      "driver.version",
			wantState: Absent,
		},
		{
			name:      "nil map on the way is a map",
			values:    map[string]any{"driver": map[string]any(nil)},
			path:      "driver.version",
			wantState: Absent,
		},
		{
			name:      "scalar on the way",
			values:    map[string]any{"driver": "scalar"},
			path:      "driver.version",
			wantState: Blocked,
		},
		{
			name:      "null on the way",
			values:    map[string]any{"driver": nil},
			path:      "driver.version",
			wantState: Blocked,
		},
		{
			name:      "list on the way",
			values:    map[string]any{"driver": []any{map[string]any{"version": "580"}}},
			path:      "driver.version",
			wantState: Blocked,
		},
		{
			name:      "empty path names the empty key",
			values:    map[string]any{"": "root"},
			path:      "",
			wantValue: "root",
			wantState: Present,
		},
		{
			name:      "empty segment names the empty key",
			values:    map[string]any{"a": map[string]any{"": map[string]any{"b": "x"}}},
			path:      "a..b",
			wantValue: "x",
			wantState: Present,
		},
		{
			name:      "trailing dot names the empty key",
			values:    map[string]any{"a": map[string]any{"": "x"}},
			path:      "a.",
			wantValue: "x",
			wantState: Present,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			value, state := Lookup(tt.values, tt.path)
			if state != tt.wantState || !reflect.DeepEqual(value, tt.wantValue) {
				t.Errorf("Lookup(%v, %q) = (%v, %q), want (%v, %q)",
					tt.values, tt.path, value, state, tt.wantValue, tt.wantState)
			}
			value, found := Get(tt.values, tt.path)
			if wantFound := tt.wantState == Present; found != wantFound || !reflect.DeepEqual(value, tt.wantValue) {
				t.Errorf("Get(%v, %q) = (%v, %v), want (%v, %v)",
					tt.values, tt.path, value, found, tt.wantValue, wantFound)
			}
		})
	}
}
