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

package deprecationtest

import (
	"regexp"
	"testing"
)

// TestEntries asserts only what holds for any version of the page, since
// entries leave it once their removal has shipped.
func TestEntries(t *testing.T) {
	entries := Entries(t)
	if len(entries) == 0 {
		t.Fatal("Entries() found no entry on docs/user/deprecations.md")
	}
	anchor := regexp.MustCompile(`^[a-z0-9_-]+$`)
	released := false
	for a, removedIn := range entries {
		if !anchor.MatchString(a) {
			t.Errorf("anchor %q is not a slug", a)
		}
		released = released || removedIn != ""
	}
	if !released {
		t.Error("Entries() read no Removed in release on docs/user/deprecations.md")
	}
}
