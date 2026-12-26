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
	"path/filepath"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

const testCatalogKeyPath = "keys/partner-catalog.pub"

var testDigest = "sha256:" + strings.Repeat("0123456789abcdef", 4)

// catalogPolicy carries one rule per match source.
var catalogPolicy = `kind: EvidenceTrustPolicy
apiVersion: aicr.run/v1beta1
metadata: {name: example}
spec:
  catalogs:
    - match: {name: nvidia, source: embedded}
      evidence:
        signers:
          - class: community
            kms: ` + testKMS + `
    - match:
        name: partner-x
        source: oci
        repository: ghcr.io/partner/catalogs/
      catalog:
        signers:
          - class: partner
            keyless:
              issuer: https://token.actions.githubusercontent.com
              identity: '^https://github\.com/partner/catalog/\.github/workflows/release\.yaml@refs/tags/v.+$'
          - class: partner
            key: {publicKey: ` + testCatalogKeyPath + `}
          - class: community
            kms: gcpkms://projects/p/locations/l/keyRings/r/cryptoKeys/k
        transparencyLog: required
    - match:
        name: team-overlay
        source: dir
        digest: ` + testDigest + `
`

func readCatalogPolicy(t *testing.T, input string) *Policy {
	t.Helper()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, testCatalogKeyPath), readFile(t, writeKey(t, dir)))
	p, err := Read(t.Context(), "p", strings.NewReader(input), dir)
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	return p
}

func TestReadAcceptsCatalogRules(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  TransparencyLog
	}{
		{"design example", catalogPolicy, TransparencyLogRequired},
		{"default filled", strings.Replace(catalogPolicy, "        transparencyLog: required\n", "", 1), TransparencyLogRequired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := readCatalogPolicy(t, tt.input)
			rule := p.Spec.Catalogs[1]
			if rule.Evidence != nil || rule.Catalog == nil || len(rule.Catalog.Signers) != 3 {
				t.Fatalf("oci rule = %+v", rule)
			}
			if rule.Catalog.TransparencyLog != tt.want {
				t.Errorf("transparencyLog = %q, want %q", rule.Catalog.TransparencyLog, tt.want)
			}
			if rule.Catalog.Signers[1].Key.Parsed() == nil {
				t.Error("Parsed() = nil")
			}
			if dir := p.Spec.Catalogs[2]; dir.Evidence != nil || dir.Catalog != nil {
				t.Errorf("dir rule = %+v", dir)
			}
		})
	}
}

func TestReadKeepsCatalogTransparencyLogIgnore(t *testing.T) {
	p := readCatalogPolicy(t, "kind: EvidenceTrustPolicy\napiVersion: aicr.run/v1beta1\nmetadata: {name: t}\n"+
		"spec: {catalogs: [{match: {name: a, source: oci, repository: ghcr.io/a/}, catalog: {signers: ["+
		"{class: community, kms: '"+testKMS+"'}], transparencyLog: ignore}}]}\n")
	if got := p.Spec.Catalogs[0].Catalog.TransparencyLog; got != TransparencyLogIgnore {
		t.Errorf("transparencyLog = %q, want ignore", got)
	}
}

// Disjoint prefixes and one name across sources are not ambiguous.
func TestReadAcceptsDistinctRulesSharingAName(t *testing.T) {
	catalog := "catalog: {signers: [{class: community, kms: '" + testKMS + "'}]}"
	p := readCatalogPolicy(t, "kind: EvidenceTrustPolicy\napiVersion: aicr.run/v1beta1\nmetadata: {name: t}\n"+
		"spec:\n  catalogs:\n"+
		"    - {match: {name: a, source: oci, repository: ghcr.io/a/}, "+catalog+"}\n"+
		"    - {match: {name: a, source: oci, repository: ghcr.io/a-b/}, "+catalog+"}\n"+
		"    - {match: {name: a, source: dir, digest: '"+testDigest+"'}}\n")
	if len(p.Spec.Catalogs) != 3 {
		t.Fatalf("rules = %d, want 3", len(p.Spec.Catalogs))
	}
	_, err := p.SelectCatalog(nil)
	errorstest.WantError(t, err, errors.ErrCodeNotFound, "nvidia (embedded)")
}

func TestSelectCatalogSkipsRulesWithoutEvidence(t *testing.T) {
	p := readCatalogPolicy(t, catalogPolicy)
	for _, ref := range []CatalogRef{{Name: "partner-x", Source: CatalogSourceOCI}, {Name: "team-overlay", Source: CatalogSourceDir}} {
		t.Run(ref.Source, func(t *testing.T) {
			_, err := p.SelectCatalog(&ref)
			errorstest.WantReportedCode(t, err, errors.ErrCodeNotFound)
		})
	}
}

func TestCatalogRuleForRepository(t *testing.T) {
	p := readCatalogPolicy(t, catalogPolicy)
	tests := []struct {
		name       string
		repository string
		found      bool
	}{
		{"under the prefix", "ghcr.io/partner/catalogs/x", true},
		{"nested under the prefix", "ghcr.io/partner/catalogs/x/y", true},
		{"sibling sharing the text", "ghcr.io/partner/catalogs-other/x", false},
		{"prefix without its slash", "ghcr.io/partner/catalogs", false},
		{"other registry", "example.com/partner/catalogs/x", false},
		{"empty", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rule, err := p.CatalogRuleForRepository(tt.repository)
			if !tt.found {
				errorstest.WantError(t, err, errors.ErrCodeNotFound, tt.repository)
				return
			}
			if err != nil || rule != &p.Spec.Catalogs[1] {
				t.Errorf("CatalogRuleForRepository() = %v, %v", rule, err)
			}
		})
	}
}

func TestCatalogRuleForDigest(t *testing.T) {
	p := readCatalogPolicy(t, catalogPolicy)
	tests := []struct {
		name   string
		digest string
		found  bool
	}{
		{"pinned", testDigest, true},
		{"other", "sha256:" + strings.Repeat("b", 64), false},
		{"empty", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rule, err := p.CatalogRuleForDigest(tt.digest)
			if !tt.found {
				errorstest.WantError(t, err, errors.ErrCodeNotFound, "example")
				return
			}
			if err != nil || rule != &p.Spec.Catalogs[2] {
				t.Errorf("CatalogRuleForDigest() = %v, %v", rule, err)
			}
		})
	}
}

func TestCatalogRuleString(t *testing.T) {
	p := readCatalogPolicy(t, catalogPolicy)
	want := []string{
		"nvidia (embedded)",
		"partner-x (oci ghcr.io/partner/catalogs/)",
		"team-overlay (dir " + testDigest + ")",
	}
	for i, w := range want {
		if got := p.Spec.Catalogs[i].String(); got != w {
			t.Errorf("String() = %q, want %q", got, w)
		}
	}
}
