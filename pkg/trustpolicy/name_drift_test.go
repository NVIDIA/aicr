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

package trustpolicy_test

import (
	"fmt"
	"strings"
	"testing"

	"aicr.run/pkg/recipe"
	"aicr.run/pkg/trustpolicy"
)

// pkg/trustpolicy cannot import pkg/recipe, so it keeps its own copy of the
// catalog name grammar. This holds the two together. "nvidia" is left out: it
// is well formed, but reserved for the embedded source.
func TestCatalogNameGrammarMatchesRecipe(t *testing.T) {
	names := []string{
		"a", "acme", "acme-2", "0day", "a--b",
		strings.Repeat("a", 63), strings.Repeat("a", 64),
		"", "-", "-a", "a-", "ACME", "Acme", "acme+beta", "a.b", "a_b", "a b", "a/b", "a\n", "é",
	}
	for _, name := range names {
		t.Run(fmt.Sprintf("%q", name), func(t *testing.T) {
			input := "kind: EvidenceTrustPolicy\napiVersion: aicr.run/v1beta1\nmetadata: {name: t}\n" +
				fmt.Sprintf("spec: {catalogs: [{match: {name: %q, source: dir, digest: 'sha256:%s'}}]}\n",
					name, strings.Repeat("0", 64))
			_, err := trustpolicy.Read(t.Context(), "p", strings.NewReader(input), "")
			want := recipe.ValidateCatalogName(name)
			if (err == nil) != (want == nil) {
				t.Errorf("Read() error = %v, ValidateCatalogName() = %v", err, want)
			}
		})
	}
}
