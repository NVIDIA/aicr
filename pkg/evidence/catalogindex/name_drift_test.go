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

package catalogindex_test

import (
	"fmt"
	"strings"
	"testing"

	"aicr.run/pkg/evidence/catalogindex"
	"aicr.run/pkg/recipe"
)

// pkg/evidence/catalogindex keeps its own copy of the catalog name grammar
// rather than importing pkg/recipe. This holds the two together. "nvidia" is
// left out: it is well formed, but refused by an index.
func TestCatalogNameGrammarMatchesRecipe(t *testing.T) {
	names := []string{
		"a", "acme", "acme-2", "0day", "a--b",
		strings.Repeat("a", 63), strings.Repeat("a", 64),
		"", "-", "-a", "a-", "ACME", "Acme", "acme+beta", "a.b", "a_b", "a b", "a/b", "a\n", "é",
	}
	for _, name := range names {
		t.Run(fmt.Sprintf("%q", name), func(t *testing.T) {
			err := catalogindex.New("t").Add(catalogindex.Entry{
				RecipeDigest: "sha256:" + strings.Repeat("0", 64),
				Catalog:      name,
				Bundle:       catalogindex.BundleRef{OCI: "ghcr.io/p/e", Digest: "sha256:" + strings.Repeat("0", 64)},
			})
			want := recipe.ValidateCatalogName(name)
			if (err == nil) != (want == nil) {
				t.Errorf("Add() error = %v, ValidateCatalogName() = %v", err, want)
			}
		})
	}
}
