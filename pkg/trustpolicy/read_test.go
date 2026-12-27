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
	"context"
	"crypto"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sigstore/sigstore-go/pkg/sign"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

const (
	testKeyPath = "keys/partner.pub"
	testKMS     = "awskms:///arn:aws:kms:us-east-1:111122223333:key/example"
)

const examplePolicy = `kind: EvidenceTrustPolicy
apiVersion: aicr.run/v1beta1
metadata:
  name: example                      # required
spec:
  catalogs:                          # required, at least one
    - match: {name: nvidia, source: embedded}
      evidence:
        signers:                     # required, at least one
          - class: first-party
            firstParty: {workflows: [uat-aws, uat-gcp], branches: [main, "release/*"]}
          - class: partner
            keyless:
              issuer: https://token.actions.githubusercontent.com
              identity: '^https://github\.com/example/validation/\.github/workflows/uat\.yaml@refs/heads/main$'
          - class: partner
            key: {publicKey: keys/partner.pub}
          - class: community
            kms: awskms:///arn:aws:kms:us-east-1:111122223333:key/example
        transparencyLog: required    # or: ignore. Default required
        registries:                  # optional; an empty or absent list allows any
          evidence: [ghcr.io/example/]
          validatorImages: [ghcr.io/nvidia/aicr-validators/]
        legacyEvidence: accept       # or: reject. Default accept
`

const exampleJSON = `{
  "kind": "EvidenceTrustPolicy",
  "apiVersion": "aicr.run/v1beta1",
  "metadata": {"name": "example"},
  "spec": {"catalogs": [{
    "match": {"name": "nvidia", "source": "embedded"},
    "evidence": {
      "signers": [
        {"class": "first-party", "firstParty": {"workflows": ["uat-aws", "uat-gcp"], "branches": ["main", "release/*"]}},
        {"class": "partner", "keyless": {
          "issuer": "https://token.actions.githubusercontent.com",
          "identity": "^https://github\\.com/example/validation/\\.github/workflows/uat\\.yaml@refs/heads/main$"}},
        {"class": "partner", "key": {"publicKey": "keys/partner.pub"}},
        {"class": "community", "kms": "awskms:///arn:aws:kms:us-east-1:111122223333:key/example"}
      ],
      "transparencyLog": "required",
      "registries": {"evidence": ["ghcr.io/example/"], "validatorImages": ["ghcr.io/nvidia/aicr-validators/"]},
      "legacyEvidence": "accept"
    }
  }]}
}`

// writeKey writes a fresh PEM public key at dir/keys/partner.pub.
func writeKey(t *testing.T, dir string) string {
	t.Helper()
	kp, err := sign.NewEphemeralKeypair(nil)
	if err != nil {
		t.Fatalf("NewEphemeralKeypair: %v", err)
	}
	pemStr, err := kp.GetPublicKeyPem()
	if err != nil {
		t.Fatalf("GetPublicKeyPem: %v", err)
	}
	path := filepath.Join(dir, testKeyPath)
	writeFile(t, path, []byte(pemStr))
	return path
}

// writePublicKey writes pub as a PEM public key at path.
func writePublicKey(t *testing.T, path string, pub crypto.PublicKey) {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatalf("MarshalPKIXPublicKey: %v", err)
	}
	writeFile(t, path, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

// policyWith returns a minimal valid policy with evidence, a YAML flow
// mapping, as its evidence rule.
func policyWith(evidence string) string {
	return "kind: EvidenceTrustPolicy\napiVersion: aicr.run/v1beta1\nmetadata: {name: t}\n" +
		"spec:\n  catalogs:\n    - match: {name: nvidia, source: embedded}\n      evidence: " + evidence + "\n"
}

func signerPolicy(signer string) string { return policyWith("{signers: [" + signer + "]}") }

// flowPolicy returns a valid policy written as one YAML flow mapping, which
// starts with "{" but is not JSON. extra is appended to its top level.
func flowPolicy(extra string) string {
	return "{kind: EvidenceTrustPolicy, apiVersion: aicr.run/v1beta1, metadata: {name: t}, spec: {catalogs: [" +
		"{match: {name: nvidia, source: embedded}, evidence: {signers: [{class: partner, key: {publicKey: " +
		testKeyPath + "}}]}}]}" + extra + "}\n"
}

func TestReadAccepts(t *testing.T) {
	dir := t.TempDir()
	absKey := writeKey(t, dir)
	edPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	writePublicKey(t, filepath.Join(dir, "keys/ed25519.pub"), edPub)

	tests := []struct {
		name    string
		input   string
		baseDir string
		signers int
		keyAt   int
	}{
		{"design example YAML", examplePolicy, dir, 4, 2},
		{"design example JSON", exampleJSON, dir, 4, 2},
		{"absolute publicKey ignores baseDir",
			signerPolicy("{class: partner, key: {publicKey: " + absKey + "}}"), t.TempDir(), 1, 0},
		{"anchored alternation",
			signerPolicy("{class: partner, keyless: {issuer: i, identity: '^(?:https://x/a|https://x/b)$'}}"), "", 1, -1},
		{"defaults filled",
			signerPolicy("{class: community, key: {publicKey: keys/partner.pub}}"), dir, 1, 0},
		{"tab-indented JSON", strings.ReplaceAll(exampleJSON, "  ", "\t") + "\n", dir, 4, 2},
		{"JSON with escaped slashes", strings.ReplaceAll(exampleJSON, "https://", `https:\/\/`), dir, 4, 2},
		{"YAML flow mapping document", flowPolicy(""), dir, 1, 0},
		{"Ed25519 key", signerPolicy("{class: partner, key: {publicKey: keys/ed25519.pub}}"), dir, 1, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := Read(t.Context(), "p", strings.NewReader(tt.input), tt.baseDir)
			if err != nil {
				t.Fatalf("Read() error = %v", err)
			}
			ev := p.Spec.Catalogs[0].Evidence
			if len(ev.Signers) != tt.signers {
				t.Fatalf("signers = %d, want %d", len(ev.Signers), tt.signers)
			}
			if ev.TransparencyLog != TransparencyLogRequired || ev.LegacyEvidence != LegacyEvidenceAccept {
				t.Errorf("effective values = %q, %q", ev.TransparencyLog, ev.LegacyEvidence)
			}
			if tt.keyAt >= 0 && ev.Signers[tt.keyAt].Key.Parsed() == nil {
				t.Error("Parsed() = nil")
			}
		})
	}
}

// A firstParty rule is expanded to a keyless identity, so the expansion must
// meet the rule a written identity does.
func TestFirstPartyIdentityIsAnchored(t *testing.T) {
	rule, err := FirstParty([]string{"uat-aws", "uat-gcp"}, []string{"main", "release/*"})
	if err != nil {
		t.Fatalf("FirstParty() error = %v", err)
	}
	if err := rule.check("keyless"); err != nil {
		t.Errorf("check(%q) = %v", rule.Identity, err)
	}
}

func TestReadKeepsExplicitValues(t *testing.T) {
	input := policyWith("{signers: [{class: community, kms: '" + testKMS + "'}]," +
		" transparencyLog: ignore, legacyEvidence: reject}")
	p, err := Read(t.Context(), "p", strings.NewReader(input), "")
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	ev := p.Spec.Catalogs[0].Evidence
	if ev.TransparencyLog != TransparencyLogIgnore || ev.LegacyEvidence != LegacyEvidenceReject {
		t.Errorf("values = %q, %q, want ignore, reject", ev.TransparencyLog, ev.LegacyEvidence)
	}
}

func TestReadRejects(t *testing.T) {
	dir := t.TempDir()
	writeKey(t, dir)
	writeFile(t, filepath.Join(dir, "junk.pub"), []byte("not a key"))
	writeFile(t, filepath.Join(dir, "big.pub"), make([]byte, defaults.MaxPublicKeyPEMBytes+1))
	x25519, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("X25519 GenerateKey: %v", err)
	}
	writePublicKey(t, filepath.Join(dir, "x25519.pub"), x25519.PublicKey())

	kms := "{class: community, kms: '" + testKMS + "'}"
	valid := signerPolicy(kms)
	keyless := func(issuer, identity string) string {
		return signerPolicy("{class: partner, keyless: {issuer: '" + issuer + "', identity: '" + identity + "'}}")
	}
	key := func(path string) string {
		return signerPolicy("{class: partner, key: {publicKey: '" + path + "'}}")
	}
	evidence := func(extra string) string { return policyWith("{signers: [" + kms + "], " + extra + "}") }
	firstParty := "{class: first-party, firstParty: {workflows: [uat-aws], branches: [main]}}"
	catalog := func(match string) string {
		return strings.Replace(valid, "{name: nvidia, source: embedded}", match, 1)
	}
	head, rule, found := strings.Cut(valid, "    - match")
	if !found {
		t.Fatal("signerPolicy() has no catalog rule")
	}
	rule = "    - match" + rule

	const (
		signer     = "spec.catalogs[0].evidence.signers[0]"
		ev         = "spec.catalogs[0].evidence."
		catSigners = "spec.catalogs[0].catalog.signers"
		ociMatch   = "{name: partner-x, source: oci, repository: ghcr.io/p/}"
	)
	digest := "sha256:" + strings.Repeat("a", 64)
	dirMatch := "{name: team, source: dir, digest: '" + digest + "'}"
	catalogBlock := "catalog: {signers: [" + kms + "]}"
	another := func(match, block string) string {
		return "    - match: " + match + "\n      " + block + "\n"
	}
	ruleWith := func(match, block string) string { return head + another(match, block) }
	ociRule := func(name, repository string) string {
		return ruleWith("{name: '"+name+"', source: oci, repository: '"+repository+"'}", catalogBlock)
	}
	dirRule := func(name, sum string) string {
		return ruleWith("{name: '"+name+"', source: dir, digest: '"+sum+"'}", "")
	}
	evidenceAnd := func(block string) string { return valid + "      " + block + "\n" }

	type rejection struct{ name, input, want string }
	tests := []rejection{
		{"over the cap", valid + "#" + strings.Repeat("x", int(defaults.MaxTrustPolicyBytes)), "exceeds"},
		{"two YAML documents", valid + "---\n" + valid, "one document"},
		{"malformed second YAML document", valid + "---\nkind: [\n", "one document"},
		{"JSON then a second value", exampleJSON + "{}", "one document"},
		{"malformed trailing JSON", exampleJSON + "]", "one document"},
		{"empty input", "", "decode evidence trust policy"},
		{"wrong kind", strings.Replace(valid, "kind: EvidenceTrustPolicy", "kind: RecipeResult", 1), `kind "RecipeResult"`},
		{"apiVersion v1", strings.Replace(valid, "aicr.run/v1beta1", "aicr.run/v1", 1), `apiVersion "aicr.run/v1"`},
		{"apiVersion empty", strings.Replace(valid, "aicr.run/v1beta1", `""`, 1), `apiVersion ""`},
		{"apiVersion retired", strings.Replace(valid, "aicr.run/v1beta1", "aicr.run/v1alpha2", 1), "was retired in"},
		{"unknown top-level field", valid + "extra: 1\n", "extra"},
		{"unknown signer field", signerPolicy("{class: community, kms: 'awskms://k', tlog: x}"), "tlog"},
		{"unknown signer field JSON", strings.Replace(exampleJSON, `"class": "community",`, `"class": "community", "tlog": 1,`, 1), "tlog"},
		{"unknown field YAML flow mapping", flowPolicy(", extra: 1"), "extra"},
		{"JSON keys differing only in case", strings.Replace(exampleJSON, `main$"}},`, `main$", "Identity": "^.*$"}},`, 1),
			`spec.catalogs[0].evidence.signers[1].keyless.Identity: differs from "identity" only in case`},
		{"JSON key repeated", strings.Replace(exampleJSON, `main$"}},`, `main$", "identity": "^.*$"}},`, 1),
			`spec.catalogs[0].evidence.signers[1].keyless.identity: is repeated`},
		{"flow YAML key repeated", signerPolicy("{class: partner, keyless: {issuer: i, identity: '^a$', identity: '^b$'}}"),
			`mapping key "identity" already defined`},
		{"block YAML key repeated",
			policyWith("\n        signers:\n          - class: partner\n            keyless:\n" +
				"              issuer: i\n              identity: '^a$'\n              identity: '^b$'"),
			`mapping key "identity" already defined`},
		{"JSON objects differing only in case",
			strings.Replace(exampleJSON, `"release/*"]}},`, `"release/*"]}, "FirstParty": {"branches": ["*"]}},`, 1),
			`spec.catalogs[0].evidence.signers[0].FirstParty: differs from "firstParty" only in case`},
		{"JSON kind repeated", strings.Replace(exampleJSON, `"kind":`, `"kind": "RecipeResult", "kind":`, 1),
			`kind: is repeated`},
		{"JSON Kind", strings.Replace(exampleJSON, `"kind":`, `"Kind":`, 1), `Kind: is not a field; use "kind"`},
		{"JSON KMS", strings.Replace(exampleJSON, `"kms":`, `"KMS":`, 1),
			`spec.catalogs[0].evidence.signers[3].KMS: is not a field; use "kms"`},
		{"match digest", catalog("{name: nvidia, source: embedded, digest: x}"), "digest"},
		{"match signer", catalog("{name: nvidia, source: embedded, signer: x}"), "signer"},

		{"empty name", strings.Replace(valid, "{name: t}", `{name: ""}`, 1), "metadata.name"},
		{"no catalogs", strings.TrimSuffix(head, "  catalogs:\n") + "  catalogs: []\n", "spec.catalogs"},
		{"duplicate match", valid + rule, "spec.catalogs[1].match"},
		{"match name", catalog("{name: partner-x, source: embedded}"), "spec.catalogs[0].match.name"},
		{"match source", catalog("{name: nvidia, source: s3}"), "spec.catalogs[0].match.source"},
		{"embedded with repository", catalog("{name: nvidia, source: embedded, repository: ghcr.io/p/}"),
			"spec.catalogs[0].match.repository"},
		{"embedded with catalog", evidenceAnd("catalog: {signers: [" + kms + "]}"), "spec.catalogs[0].catalog"},
		{"embedded without evidence", ruleWith("{name: nvidia, source: embedded}", ""), "spec.catalogs[0].evidence"},

		{"oci without repository", ruleWith("{name: partner-x, source: oci}", catalogBlock),
			"spec.catalogs[0].match.repository"},
		{"oci repository without slash", ociRule("partner-x", "ghcr.io/p"), "spec.catalogs[0].match.repository"},
		{"oci repository with scheme", ociRule("partner-x", "oci://ghcr.io/p/"), "spec.catalogs[0].match.repository"},
		{"oci named nvidia", ociRule("nvidia", "ghcr.io/p/"), "spec.catalogs[0].match.name"},
		{"oci without name", ociRule("", "ghcr.io/p/"), "spec.catalogs[0].match.name"},
		{"oci name uppercase", ociRule("Partner", "ghcr.io/p/"), "spec.catalogs[0].match.name"},
		{"oci name leading hyphen", ociRule("-x", "ghcr.io/p/"), "spec.catalogs[0].match.name"},
		{"oci name too long", ociRule(strings.Repeat("a", 64), "ghcr.io/p/"), "spec.catalogs[0].match.name"},
		{"oci without catalog", ruleWith(ociMatch, ""), "spec.catalogs[0].catalog"},
		{"oci with evidence", ruleWith(ociMatch, catalogBlock+"\n      evidence: {signers: ["+kms+"]}"),
			"spec.catalogs[0].evidence"},
		{"oci with digest", ruleWith("{name: partner-x, source: oci, repository: ghcr.io/p/, digest: '"+digest+"'}", catalogBlock),
			"spec.catalogs[0].match.digest"},

		{"dir without digest", ruleWith("{name: team, source: dir}", ""), "spec.catalogs[0].match.digest"},
		{"dir named nvidia", dirRule("nvidia", digest), "spec.catalogs[0].match.name"},
		{"dir name uppercase", dirRule("Team", digest), "spec.catalogs[0].match.name"},
		{"dir digest not hex", dirRule("team", "sha256:XYZ"), "spec.catalogs[0].match.digest"},
		{"dir digest uppercase", dirRule("team", "sha256:"+strings.Repeat("A", 64)), "spec.catalogs[0].match.digest"},
		{"dir digest short", dirRule("team", "sha256:"+strings.Repeat("a", 63)), "spec.catalogs[0].match.digest"},
		{"dir digest long", dirRule("team", digest+"a"), "spec.catalogs[0].match.digest"},
		{"dir with catalog", ruleWith(dirMatch, catalogBlock), "spec.catalogs[0].catalog"},
		{"dir with evidence", ruleWith(dirMatch, "evidence: {signers: ["+kms+"]}"), "spec.catalogs[0].evidence"},
		{"dir with repository", ruleWith("{name: team, source: dir, digest: '"+digest+"', repository: ghcr.io/p/}", ""),
			"spec.catalogs[0].match.repository"},

		{"oci prefix nested", ociRule("a", "ghcr.io/p/") + another("{name: b, source: oci, repository: ghcr.io/p/x/}", catalogBlock),
			"spec.catalogs[1].match.repository"},
		{"oci prefix enclosing", ociRule("a", "ghcr.io/p/x/") + another("{name: b, source: oci, repository: ghcr.io/p/}", catalogBlock),
			"spec.catalogs[1].match.repository"},
		{"dir digest twice", dirRule("a", digest) + another("{name: b, source: dir, digest: '"+digest+"'}", ""),
			"spec.catalogs[1].match.digest"},

		{"catalog without signers", ruleWith(ociMatch, "catalog: {signers: []}"), catSigners},
		{"catalog signer class", ruleWith(ociMatch, "catalog: {signers: [{kms: 'awskms://k'}]}"), catSigners + "[0].class"},
		{"catalog signer key missing", ruleWith(ociMatch, "catalog: {signers: [{class: partner, key: {publicKey: absent.pub}}]}"),
			catSigners + "[0].key.publicKey"},
		{"catalog transparencyLog optional", ruleWith(ociMatch, "catalog: {signers: ["+kms+"], transparencyLog: optional}"),
			"spec.catalogs[0].catalog.transparencyLog"},
		{"catalog ignore with keyless",
			ruleWith(ociMatch, "catalog: {signers: [{class: partner, keyless: {issuer: i, identity: '^a$'}}], transparencyLog: ignore}"),
			"spec.catalogs[0].catalog.transparencyLog"},
		{"catalog ignore with firstParty", ruleWith(ociMatch, "catalog: {signers: ["+firstParty+"], transparencyLog: ignore}"),
			"spec.catalogs[0].catalog.transparencyLog"},
		{"catalog unknown field", ruleWith(ociMatch, "catalog: {signers: ["+kms+"], legacyEvidence: accept}"), "legacyEvidence"},
		{"JSON keys differing only in case inside catalog",
			`{"kind": "EvidenceTrustPolicy", "apiVersion": "aicr.run/v1beta1", "metadata": {"name": "t"}, "spec": {"catalogs": [` +
				`{"match": {"name": "partner-x", "source": "oci", "repository": "ghcr.io/p/"}, "catalog": {"signers": [` +
				`{"class": "community", "kms": "awskms://k"}], "transparencyLog": "required", "TransparencyLog": "ignore"}}]}}`,
			`spec.catalogs[0].catalog.TransparencyLog: differs from "transparencyLog" only in case`},

		{"no signers", policyWith("{signers: []}"), ev + "signers"},
		{"two signer kinds", signerPolicy("{class: community, kms: 'awskms://k', key: {publicKey: k}}"), signer + ":"},
		{"no signer kind", signerPolicy("{class: community}"), signer + ":"},
		{"missing class", signerPolicy("{kms: 'awskms://k'}"), signer + ".class"},
		{"class vendor", signerPolicy("{class: vendor, kms: 'awskms://k'}"), signer + ".class"},
		{"firstParty as partner", signerPolicy(strings.Replace(firstParty, "first-party", "partner", 1)), signer + ".class"},
		{"invalid firstParty", policyWith("{signers: [" + kms + ", " + strings.Replace(firstParty, "uat-aws", "UAT", 1) + "]}"),
			`spec.catalogs[0].evidence.signers[1].firstParty: workflows: "UAT"`},
		{"keyless empty issuer", keyless("", "^a$"), signer + ".keyless.issuer"},
		{"identity empty", keyless("i", ""), signer + ".keyless.identity"},
		{"identity missing ^", keyless("i", "a$"), signer + ".keyless.identity"},
		{"identity missing $", keyless("i", "^a"), signer + ".keyless.identity"},
		{"identity not compiling", keyless("i", "^($"), signer + ".keyless.identity"},
		{"identity top-level alternation", keyless("i", "^good$|other$"), signer + ".keyless.identity"},
		{"identity anchored per alternative", keyless("i", "^a$|^b$"), signer + ".keyless.identity"},
		{"identity escaped end", keyless("i", `^https://x/a\$`), signer + ".keyless.identity"},
		{"identity multi-line anchors", keyless("i", "(?m)^https://x/a$"), signer + ".keyless.identity"},
		{"keyless sourceRepository",
			signerPolicy("{class: partner, keyless: {issuer: i, identity: '^a$', sourceRepository: 'https://github.com/NVIDIA/aicr'}}"),
			"sourceRepository"},
		{"keyless sourceRepository JSON",
			strings.Replace(exampleJSON, `main$"}},`, `main$", "sourceRepository": "https://github.com/NVIDIA/aicr"}},`, 1),
			"sourceRepository"},
		{"key path empty", key(""), signer + ".key.publicKey"},
		{"key missing", key("absent.pub"), signer + ".key.publicKey: open " + filepath.Join(dir, "absent.pub")},
		{"key not PEM", key("junk.pub"), signer + ".key.publicKey: " + filepath.Join(dir, "junk.pub") + " is not a PEM public key"},
		{"key over the cap", key("big.pub"), signer + ".key.publicKey: " + filepath.Join(dir, "big.pub") + " exceeds"},
		{"key that cannot verify", key("x25519.pub"),
			signer + ".key.publicKey: " + filepath.Join(dir, "x25519.pub") + " cannot verify signatures"},
		{"kms file scheme", signerPolicy("{class: community, kms: 'file:///k.pem'}"), signer + ".kms"},

		{"transparencyLog optional", evidence("transparencyLog: optional"), ev + "transparencyLog"},
		{"ignore with keyless", policyWith("{signers: [{class: partner, keyless: {issuer: i, identity: '^a$'}}], transparencyLog: ignore}"),
			ev + "transparencyLog"},
		{"ignore with firstParty", policyWith("{signers: [" + firstParty + "], transparencyLog: ignore}"), ev + "transparencyLog"},
		{"legacyEvidence maybe", evidence("legacyEvidence: maybe"), ev + "legacyEvidence"},
	}
	run := func(name, input, want string) {
		t.Run(name, func(t *testing.T) {
			_, err := Read(t.Context(), "p", strings.NewReader(input), dir)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, want)
			if err == nil {
				return
			}
			if n := strings.Count(err.Error(), "["+string(errors.ErrCodeInvalidRequest)+"]"); n != 1 {
				t.Errorf("error %q carries its code %d times, want once", err, n)
			}
		})
	}
	for _, tt := range tests {
		run(tt.name, tt.input, tt.want)
	}
	for _, list := range []string{"evidence", "validatorImages"} {
		for _, bad := range []rejection{
			{"empty prefix", "''", "[0]"},
			{"scheme prefix", "'oci://ghcr.io/x/'", "[0]"},
			{"no trailing slash", "ghcr.io/x", "[0]"},
			{"duplicate prefix", "ghcr.io/x/, ghcr.io/x/", "[1]"},
		} {
			run(list+" "+bad.name,
				evidence("registries: {"+list+": ["+bad.input+"]}"),
				ev+"registries."+list+bad.want)
		}
	}
}

// TestCheckJSONKeys covers the key walk apart from Policy, whose strict decode
// refuses unknown keys before the walk sees them.
func TestCheckJSONKeys(t *testing.T) {
	type inner struct {
		Value string `json:"value"`
	}
	type doc struct {
		Named    string `json:"named"`
		Untagged string
		Skipped  string         `json:"-"`
		Inner    *inner         `json:"inner"`
		List     []inner        `json:"list"`
		Free     map[string]any `json:"free"`
	}
	// A want of "" expects success; malformed input expects any error.
	tests := []struct {
		name, input, want string
		malformed         bool
	}{
		{"valid", `{"named": "a", "Untagged": "b", "inner": {"value": "c"}, "list": [{"value": "d"}], "free": {"x": {"y": [1]}}}`, "", false},
		{"unnamed field in another case", `{"untagged": "b"}`, `untagged: is not a field; use "Untagged"`, false},
		{"skipped field", `{"Skipped": "x"}`, "Skipped: is not a field", false},
		{"unknown field", `{"other": 1}`, "other: is not a field", false},
		{"repeat in a pointer field", `{"inner": {"value": "a", "value": "b"}}`, "inner.value: is repeated", false},
		{"repeat in a list item", `{"list": [{"value": "a"}, {"value": "a", "value": "b"}]}`, "list[1].value: is repeated", false},
		{"repeat in a free-form object", `{"free": {"x": 1, "x": 2}}`, "free.x: is repeated", false},
		{"case in a free-form object", `{"free": {"a": {"x": 1, "X": 2}}}`, `free.a.X: differs from "x" only in case`, false},
		{"empty input", ``, "", true},
		{"non-string key", `{1: 2}`, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkJSONKeys([]byte(tt.input), reflect.TypeFor[*doc]())
			if tt.malformed {
				if err == nil {
					t.Error("checkJSONKeys() error = nil, want one")
				}
				return
			}
			if tt.want == "" {
				if err != nil {
					t.Errorf("checkJSONKeys() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("checkJSONKeys() error = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	writeKey(t, dir)
	path := filepath.Join(dir, "policy.yaml")
	writeFile(t, path, []byte(signerPolicy("{class: partner, key: {publicKey: keys/partner.pub}}")))

	p, err := Load(t.Context(), path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if p.Spec.Catalogs[0].Evidence.Signers[0].Key.Parsed() == nil {
		t.Error("Parsed() = nil")
	}

	missing := filepath.Join(dir, "absent.yaml")
	_, err = Load(t.Context(), missing)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, missing)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = Load(ctx, missing)
	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
}

func TestSelectCatalog(t *testing.T) {
	p, err := Read(t.Context(), "p", strings.NewReader(signerPolicy("{class: community, kms: 'awskms://k'}")), "")
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	tests := []struct {
		name     string
		ref      *CatalogRef
		wantCode errors.ErrorCode
	}{
		{"none recorded", nil, ""},
		{"embedded nvidia", &CatalogRef{Name: "nvidia", Source: "embedded"}, ""},
		{"no match", &CatalogRef{Name: "other", Source: "oci"}, errors.ErrCodeNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rule, err := p.SelectCatalog(tt.ref)
			if tt.wantCode != "" {
				errorstest.WantError(t, err, tt.wantCode, "other (oci)")
				return
			}
			if err != nil {
				t.Fatalf("SelectCatalog() error = %v", err)
			}
			if rule != &p.Spec.Catalogs[0] || rule.String() != "nvidia (embedded)" {
				t.Errorf("rule = %v", rule)
			}
		})
	}
}

func TestDescribe(t *testing.T) {
	tests := []struct {
		name   string
		signer EvidenceSigner
		want   string
	}{
		{"firstParty any branch",
			EvidenceSigner{Class: ClassFirstParty, SignerRule: SignerRule{FirstParty: &FirstPartyRule{
				Workflows: []string{"uat-aws"}, Branches: []string{"*"}}}},
			"first-party: uat-aws on any branch"},
		{"firstParty lists",
			EvidenceSigner{Class: ClassFirstParty, SignerRule: SignerRule{FirstParty: &FirstPartyRule{
				Workflows: []string{"uat-aws", "uat-gcp"}, Branches: []string{"main", "release/*"}}}},
			"first-party: uat-aws, uat-gcp on main, release/*"},
		{"keyless",
			EvidenceSigner{Class: ClassPartner, SignerRule: SignerRule{Keyless: &KeylessRule{Issuer: "https://i", Identity: "^a$"}}},
			"partner: keyless https://i ^a$"},
		{"key",
			EvidenceSigner{Class: ClassPartner, SignerRule: SignerRule{Key: &KeyRule{PublicKey: "keys/partner.pub"}}},
			"partner: key keys/partner.pub"},
		{"kms",
			EvidenceSigner{Class: ClassCommunity, SignerRule: SignerRule{KMS: "gcpkms://k"}},
			"community: kms gcpkms://k"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.signer.Describe(); got != tt.want {
				t.Errorf("Describe() = %q, want %q", got, tt.want)
			}
		})
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	return data
}
