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

package verifier

import (
	"reflect"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/trustpolicy"
	"aicr.run/pkg/trustpolicy/sigverify/sigverifytest"
)

const callerPolicyHead = "kind: EvidenceTrustPolicy\napiVersion: aicr.run/v1beta1\nmetadata: {name: caller-policy}\nspec:\n  catalogs:\n"

var (
	teamDigest  = "sha256:" + strings.Repeat("a", 64)
	plainDigest = "sha256:" + strings.Repeat("b", 64)
)

// callerRules returns the catalog rules of a policy, in order: the embedded
// rule, listing other, when embedded is set; a dir rule "team" listing key; a
// dir rule "plain" with no evidence block; and an oci rule "partner" whose
// catalog block lists other and whose evidence block lists key.
func callerRules(key, other string, embedded bool) string {
	evidence := func(signer string) string {
		return "      evidence:\n        transparencyLog: ignore\n        signers:\n" +
			"          - class: community\n            " + keySigner(signer) + "\n"
	}
	doc := callerPolicyHead
	if embedded {
		doc += "    - match: {name: nvidia, source: embedded}\n" + evidence(other)
	}
	return doc +
		"    - match: {name: team, source: dir, digest: '" + teamDigest + "'}\n" + evidence(key) +
		"    - match: {name: plain, source: dir, digest: '" + plainDigest + "'}\n" +
		"    - match: {name: partner, source: oci, repository: ghcr.io/partner/}\n" +
		"      catalog:\n        signers:\n          - class: partner\n            " + keySigner(other) + "\n" +
		evidence(key)
}

func TestVerifyUnderCallerRule(t *testing.T) {
	kp := sigverifytest.NewKeypair(t)
	dir, _ := buildKeySignedBundle(t, kp)
	key := sigverifytest.WritePublicKeyPEM(t, kp)
	other := sigverifytest.WritePublicKeyPEM(t, sigverifytest.NewKeypair(t))

	withEmbedded := readPolicy(t, callerRules(key, other, true))
	withoutEmbedded := readPolicy(t, callerRules(key, other, false))
	// The embedded rule alone: what a caller-chosen rule must leave unchanged.
	embeddedOnly, _, _ := strings.Cut(callerRules(key, other, true), "    - match: {name: team")

	tests := []struct {
		name        string
		policy      *trustpolicy.Policy
		rule        *trustpolicy.CatalogRule
		wantCatalog string
		wantSigner  string
		wantClass   string
		wantDetail  string
		wantSame    string
	}{
		{
			name:        "dir rule that lists the key",
			policy:      withEmbedded,
			rule:        &withEmbedded.Spec.Catalogs[1],
			wantCatalog: "team (dir " + teamDigest + ")",
			wantSigner:  "signers[0] community: key " + key,
		},
		{
			name:        "oci rule whose evidence block lists the key",
			policy:      withEmbedded,
			rule:        &withEmbedded.Spec.Catalogs[3],
			wantCatalog: "partner (oci ghcr.io/partner/)",
			wantSigner:  "signers[0] community: key " + key,
		},
		{
			name:        "no caller rule selects the embedded rule",
			policy:      withEmbedded,
			wantCatalog: "nvidia (embedded)",
			wantClass:   CauseSignature,
			wantDetail:  "no key signer in the policy verifies this bundle",
			wantSame:    embeddedOnly,
		},
		{
			name:       "no caller rule and no embedded rule",
			policy:     withoutEmbedded,
			wantClass:  CausePolicy,
			wantDetail: "evidence trust policy caller-policy: no spec.catalogs[].match for nvidia (embedded)",
			wantSame:   callerPolicyHead + "    - match: {name: plain, source: dir, digest: '" + plainDigest + "'}\n",
		},
		{
			name:        "caller rule with no evidence block",
			policy:      withEmbedded,
			rule:        &withEmbedded.Spec.Catalogs[2],
			wantCatalog: "plain (dir " + plainDigest + ")",
			wantClass:   CausePolicy,
			wantDetail:  "catalog rule plain (dir " + plainDigest + ") has no evidence block",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := Verify(t.Context(), VerifyOptions{Input: summaryDirOf(t, dir), Policy: tt.policy, CatalogRule: tt.rule})
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if res.Trust == nil || res.Trust.Catalog != tt.wantCatalog {
				t.Errorf("Trust = %+v, want catalog %q", res.Trust, tt.wantCatalog)
			}
			if tt.wantClass != "" {
				wantFailureClass(t, res, tt.wantClass)
				if step := signatureStep(t, res); !strings.Contains(step.Detail, tt.wantDetail) {
					t.Errorf("step 2 detail %q does not contain %q", step.Detail, tt.wantDetail)
				}
				if tt.wantSame != "" {
					want, verr := Verify(t.Context(), VerifyOptions{Input: summaryDirOf(t, dir), Policy: readPolicy(t, tt.wantSame)})
					if verr != nil {
						t.Fatalf("Verify: %v", verr)
					}
					if !reflect.DeepEqual(res.FailureCause, want.FailureCause) || !reflect.DeepEqual(res.Steps, want.Steps) ||
						!reflect.DeepEqual(res.Trust, want.Trust) {

						t.Errorf("result = %+v %+v %+v,\nwant %+v %+v %+v",
							res.FailureCause, res.Steps, res.Trust, want.FailureCause, want.Steps, want.Trust)
					}
				}
				return
			}
			if res.Exit != ExitValidPassed {
				t.Fatalf("Exit = %d, want %d; steps = %+v", res.Exit, ExitValidPassed, res.Steps)
			}
			if res.Trust.Signer != tt.wantSigner || res.Trust.Class != string(trustpolicy.ClassCommunity) {
				t.Errorf("Trust = %+v, want signer %q class community", res.Trust, tt.wantSigner)
			}
		})
	}
}

func TestVerifyCallerRuleOptions(t *testing.T) {
	kp := sigverifytest.NewKeypair(t)
	dir, _ := buildKeySignedBundle(t, kp)
	key := sigverifytest.WritePublicKeyPEM(t, kp)
	doc := callerRules(key, key, true)
	policy := readPolicy(t, doc)
	copied := readPolicy(t, doc)

	tests := []struct {
		name string
		opts VerifyOptions
		want string
	}{
		{"rule without a policy", VerifyOptions{CatalogRule: &policy.Spec.Catalogs[1]}, "CatalogRule requires Policy"},
		{"rule of another policy", VerifyOptions{Policy: policy, CatalogRule: &copied.Spec.Catalogs[1]},
			"CatalogRule must be a rule of Policy"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.opts.Input = summaryDirOf(t, dir)
			res, err := Verify(t.Context(), tt.opts)
			if res != nil {
				t.Errorf("Verify() result = %+v, want none", res)
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
		})
	}
}

func TestEvidenceRegistryRefusal(t *testing.T) {
	tests := []struct {
		name     string
		prefixes []string
		refused  bool
	}{
		{name: "no prefixes"},
		{name: "under a prefix", prefixes: []string{"ghcr.io/other/", "ghcr.io/partner/"}},
		{name: "under no prefix", prefixes: []string{"ghcr.io/other/"}, refused: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := EvidenceRegistryRefusal("ghcr.io/partner/evidence:v1", tt.prefixes, "partner-x")
			if (got != nil) != tt.refused {
				t.Fatalf("EvidenceRegistryRefusal() = %+v, want refused %v", got, tt.refused)
			}
			if got != nil && (got.Class != CausePolicy || got.Hint == "" || !strings.Contains(got.Detail, "registries.evidence")) {
				t.Errorf("cause = %+v", got)
			}
		})
	}
}
