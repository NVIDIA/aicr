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

// Package lexpath compares file paths by their text alone. It reads no file,
// resolves no symlink, and imports only the standard library.
package lexpath

import (
	"path/filepath"
	"strings"
)

// Contains reports whether path is dir or lies below it, once both are
// cleaned. Letter case counts on Unix. It reports false when filepath.Rel
// cannot relate the two, as when one is absolute and the other relative, so
// a caller that refuses a path inside dir passes absolute paths.
func Contains(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
