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

// Package valuepath looks up values at dotted paths, such as driver.version,
// in Helm values maps.
//
// A path is split on every dot, and each segment is a key of a map[string]any.
// No path names a key that contains a dot. An empty path, or an empty segment,
// names the key "".
//
// The package imports no other package of this module, so that every package
// can import it without a cycle.
package valuepath

import "strings"

// State is the result of looking up a dotted path.
type State string

const (
	// Present means the last key exists, including when its value is nil.
	Present State = "present"
	// Absent means the lookup reached a map that lacks the next key.
	Absent State = "absent"
	// Blocked means a value on the way is not a map[string]any, such as a
	// scalar, a list or a null.
	Blocked State = "blocked"
)

// Lookup returns the value at path in values and the State of path. The value
// is nil unless the state is Present. A nil values is Absent.
func Lookup(values map[string]any, path string) (any, State) {
	keys := strings.Split(path, ".")
	last := len(keys) - 1
	current := values
	for _, key := range keys[:last] {
		value, ok := current[key]
		if !ok {
			return nil, Absent
		}
		next, ok := value.(map[string]any)
		if !ok {
			return nil, Blocked
		}
		current = next
	}
	value, ok := current[keys[last]]
	if !ok {
		return nil, Absent
	}
	return value, Present
}

// Get returns the value at path in values and reports whether path is
// Present.
func Get(values map[string]any, path string) (any, bool) {
	value, state := Lookup(values, path)
	return value, state == Present
}
