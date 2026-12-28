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

// Package fileformat reports a file's format from its name and decodes a
// stream that must hold one document. It imports only the standard library.
package fileformat

import "path/filepath"

// IsYAML reports whether name ends in .yaml or .yml. The match is
// case-sensitive, so a caller that accepts .YAML lowercases name first.
func IsYAML(name string) bool {
	switch filepath.Ext(name) {
	case ".yaml", ".yml":
		return true
	}
	return false
}

// IsJSON reports whether name ends in .json. The match is case-sensitive.
func IsJSON(name string) bool {
	return filepath.Ext(name) == ".json"
}

// IsYAMLOrJSON reports whether IsYAML or IsJSON holds for name.
func IsYAMLOrJSON(name string) bool {
	return IsYAML(name) || IsJSON(name)
}
