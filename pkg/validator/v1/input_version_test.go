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

package v1

import "testing"

func TestCatalogInputVersion(t *testing.T) {
	const check = "input-version-test-check"
	if version, ok := CatalogInputVersion(check); ok {
		t.Fatalf("CatalogInputVersion(%q) = %d, true before it is listed", check, version)
	}

	restore := SetCatalogInputVersionForTesting(check, 2)
	if version, ok := CatalogInputVersion(check); !ok || version != 2 {
		t.Errorf("CatalogInputVersion(%q) = %d, %v; want 2, true", check, version, ok)
	}
	restoreInner := SetCatalogInputVersionForTesting(check, 3)
	restoreInner()
	if version, _ := CatalogInputVersion(check); version != 2 {
		t.Errorf("after restoring an override, version = %d, want 2", version)
	}
	restore()
	if _, ok := CatalogInputVersion(check); ok {
		t.Errorf("CatalogInputVersion(%q) is still listed after restore", check)
	}
}

// Every listed check must name a version this build can write, or its
// verdict could never be credited with a layered or standalone catalog.
func TestCatalogInputVersionsAreWritable(t *testing.T) {
	for check, version := range catalogInputVersions {
		if version < 1 || version > ValidationInputVersion {
			t.Errorf("check %q needs input version %d, outside 1..%d", check, version, ValidationInputVersion)
		}
	}
}
