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

import "testing"

func TestFileFormat(t *testing.T) {
	tests := []struct {
		name     string
		wantYAML bool
		wantJSON bool
	}{
		{"values.yaml", true, false},
		{"ci.yml", true, false},
		{"dir/sub/Chart.yaml", true, false},
		{"Chart.YAML", false, false},
		{"WORKFLOW.Yml", false, false},
		{"bom.cdx.json", false, true},
		{"crds/Thing.JSON", false, false},
		{"archive.yaml.gz", false, false},
		{"yaml", false, false},
		{".yaml", true, false},
		{"README.md", false, false},
		{"dir.yaml/file", false, false},
		{"", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsYAML(tt.name); got != tt.wantYAML {
				t.Errorf("IsYAML(%q) = %v, want %v", tt.name, got, tt.wantYAML)
			}
			if got := IsJSON(tt.name); got != tt.wantJSON {
				t.Errorf("IsJSON(%q) = %v, want %v", tt.name, got, tt.wantJSON)
			}
			if got, want := IsYAMLOrJSON(tt.name), tt.wantYAML || tt.wantJSON; got != want {
				t.Errorf("IsYAMLOrJSON(%q) = %v, want %v", tt.name, got, want)
			}
		})
	}
}
