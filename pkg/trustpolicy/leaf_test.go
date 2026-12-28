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

package trustpolicy

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// Catalog code imports this package, so it may reach no aicr.run package but
// these, which import none outside this list.
func TestPackageStaysLeaf(t *testing.T) {
	out, err := exec.CommandContext(t.Context(), "go", "list", "-deps", "aicr.run/pkg/trustpolicy").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	allowed := []string{
		"aicr.run/pkg/trustpolicy", "aicr.run/pkg/errors", "aicr.run/pkg/header", "aicr.run/pkg/defaults",
		"aicr.run/pkg/internal/boundedio", "aicr.run/pkg/internal/strictdoc", "aicr.run/pkg/fileformat",
	}
	for _, dep := range strings.Fields(string(out)) {
		if strings.HasPrefix(dep, "aicr.run/") && !slices.Contains(allowed, dep) {
			t.Errorf("pkg/trustpolicy depends on %s", dep)
		}
	}
}
