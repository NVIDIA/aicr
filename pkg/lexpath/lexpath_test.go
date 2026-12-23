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

package lexpath

import (
	"path/filepath"
	"testing"
)

func TestContains(t *testing.T) {
	t.Parallel()

	sep := string(filepath.Separator)
	root := filepath.Clean(sep)
	dir := filepath.Join(root, "work", "out")
	tests := []struct {
		name string
		dir  string
		path string
		want bool
	}{
		{name: "path is dir", dir: dir, path: dir, want: true},
		{name: "child below filesystem root", dir: root, path: filepath.Join(root, "var", "lib", "aicr"), want: true},
		{name: "descendant", dir: dir, path: filepath.Join(dir, "cache", "layer"), want: true},
		{name: "sibling sharing the name as a prefix", dir: dir, path: filepath.Join(root, "work", "out-other"), want: false},
		{name: "parent", dir: dir, path: filepath.Join(root, "work"), want: false},
		{name: "escape that cleans outside", dir: dir, path: dir + sep + ".." + sep + "other", want: false},
		{name: "relative path against absolute dir", dir: dir, path: filepath.Join("work", "out", "x"), want: false},
		{name: "absolute path against relative dir", dir: filepath.Join("work", "out"), path: filepath.Join(dir, "x"), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := Contains(tt.dir, tt.path); got != tt.want {
				t.Fatalf("Contains(%q, %q) = %v, want %v", tt.dir, tt.path, got, tt.want)
			}
		})
	}
}
