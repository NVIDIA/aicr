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

package attestation

import (
	"bytes"
	"testing"

	"aicr.run/pkg/evidence/canonical"
)

func TestSubjectDigestForType_DispatchesOnPredicateType(t *testing.T) {
	// metadata.version and metadata.catalog make the three algorithms
	// disagree, so a wrong dispatch cannot pass by coincidence.
	in := []byte("metadata:\n  catalog:\n    digest: sha256:aaaa\n  version: 1.0.0\nfoo: bar\n")

	v3, err := SubjectDigestForType(in, PredicateTypeV3)
	if err != nil {
		t.Fatalf("SubjectDigestForType(v3) error = %v", err)
	}
	if want, _ := SubjectDigestV3(in); v3 != want {
		t.Errorf("SubjectDigestForType(v3) = %q, want %q", v3, want)
	}
	v4, err := SubjectDigestForType(in, PredicateTypeV4)
	if err != nil {
		t.Fatalf("SubjectDigestForType(v4) error = %v", err)
	}
	if want, _ := SubjectDigestV4(in); v4 != want {
		t.Errorf("SubjectDigestForType(v4) = %q, want %q", v4, want)
	}
	if v3 == v4 {
		t.Fatalf("test input must give different V3 and V4 digests, both %q", v3)
	}

	for _, pt := range []string{PredicateTypeV1, PredicateTypeV2, "unknown"} {
		got, err := SubjectDigestForType(in, pt)
		if err != nil {
			t.Fatalf("SubjectDigestForType(%s) error = %v", pt, err)
		}
		if want, _ := SubjectDigest(in); got != want {
			t.Errorf("SubjectDigestForType(%s) = %q, want legacy digest %q", pt, got, want)
		}
	}
}

func TestCanonicalizeRecipeYAMLV4_DelegatesToV4(t *testing.T) {
	recipeYAML := []byte("apiVersion: aicr.run/v1\nkind: RecipeResult\nmetadata:\n  version: v1.5.0\n" +
		"  catalog:\n    mode: embedded\n    digest: sha256:0123\n")
	got, err := CanonicalizeRecipeYAMLV4(recipeYAML)
	if err != nil {
		t.Fatalf("CanonicalizeRecipeYAMLV4: %v", err)
	}
	want, err := canonical.CanonicalizeRecipeYAMLV4(recipeYAML)
	if err != nil {
		t.Fatalf("canonical.CanonicalizeRecipeYAMLV4: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("CanonicalizeRecipeYAMLV4 = %q, want the canonical V4 form %q", got, want)
	}
	v3, err := CanonicalizeRecipeYAMLV3(recipeYAML)
	if err != nil {
		t.Fatalf("CanonicalizeRecipeYAMLV3: %v", err)
	}
	if bytes.Equal(got, v3) {
		t.Error("CanonicalizeRecipeYAMLV4 equals the V3 form for a recipe carrying metadata.catalog")
	}
}
