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

package catalogevidence

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sigstore/sigstore-go/pkg/sign"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/evidence/catalogindex"
	"aicr.run/pkg/evidence/verifier"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/snapshotter"
	"aicr.run/pkg/trustpolicy"
	"aicr.run/pkg/trustpolicy/sigverify/sigverifytest"
	"aicr.run/pkg/validator"
	"aicr.run/pkg/validator/baselinetest"
	"aicr.run/pkg/validator/catalog"
	"aicr.run/pkg/validator/ctrf"
)

const (
	testCatalog  = "partner-x"
	plainCatalog = "plain"
	otherCatalog = "other-x"
	testIndex    = "partner-x-evidence"
	testRepo     = "ghcr.io/partner/evidence"
	testSigner   = "signers[0] community: key /keys/partner.pub"
	testIdentity = "SHA256:partner-fingerprint"
)

var (
	recipeA = []byte("kind: RecipeResult\napiVersion: aicr.run/v1\nmetadata:\n  name: a\n")
	recipeB = []byte("kind: RecipeResult\napiVersion: aicr.run/v1\nmetadata:\n  name: b\n")
	recipeC = []byte("kind: RecipeResult\napiVersion: aicr.run/v1\nmetadata:\n  name: c\n")
)

// bundleDigest returns a sha256 digest of 64 c characters.
func bundleDigest(c byte) string { return "sha256:" + strings.Repeat(string(c), 64) }

// pinned is the verifier input an entry for bundle digest d of testRepo pins.
func pinned(d string) string { return "oci://" + testRepo + "@" + d }

func recipeHex(t *testing.T, recipeYAML []byte) string {
	t.Helper()
	hex, err := attestation.SubjectDigestV4(recipeYAML)
	if err != nil {
		t.Fatalf("SubjectDigestV4: %v", err)
	}
	return hex
}

// testPolicy returns a policy with a dir rule for testCatalog whose evidence
// block lists one key, and a dir rule for plainCatalog with no evidence block.
func testPolicy(t *testing.T) *trustpolicy.Policy {
	t.Helper()
	key := sigverifytest.WritePublicKeyPEM(t, sigverifytest.NewKeypair(t))
	doc := "kind: EvidenceTrustPolicy\napiVersion: aicr.run/v1beta1\nmetadata: {name: consumer}\nspec:\n  catalogs:\n" +
		"    - match: {name: " + testCatalog + ", source: dir, digest: '" + bundleDigest('a') + "'}\n" +
		"      evidence:\n        transparencyLog: ignore\n        signers:\n" +
		"          - class: community\n            key: {publicKey: " + key + "}\n" +
		"    - match: {name: " + plainCatalog + ", source: dir, digest: '" + bundleDigest('b') + "'}\n"
	p, err := trustpolicy.Read(t.Context(), "policy.yaml", strings.NewReader(doc), t.TempDir())
	if err != nil {
		t.Fatalf("trustpolicy.Read: %v", err)
	}
	return p
}

// catalogFor returns the admitted catalog for the rule of p named name.
func catalogFor(t *testing.T, p *trustpolicy.Policy, name string) Catalog {
	t.Helper()
	for i := range p.Spec.Catalogs {
		if p.Spec.Catalogs[i].Match.Name == name {
			return Catalog{Name: name, Rule: &p.Spec.Catalogs[i]}
		}
	}
	t.Fatalf("policy has no rule named %s", name)
	return Catalog{}
}

func entry(recipeHex, catalog string, d byte) catalogindex.Entry {
	return catalogindex.Entry{
		Recipe:       "h100-partner-ubuntu-training",
		RecipeDigest: "sha256:" + recipeHex,
		Catalog:      catalog,
		Bundle:       catalogindex.BundleRef{OCI: testRepo + ":run-" + string(d), Digest: bundleDigest(d)},
	}
}

// passing returns a result that passes every check for recipeHex and bundle
// digest d, after mutate.
func passing(recipeHex, d string, mutate ...func(*verifier.VerifyResult)) *verifier.VerifyResult {
	demonstrated := func(phase string, checks ...string) ctrf.PhaseOutcome {
		p := ctrf.PhaseOutcome{Phase: phase, State: "demonstrated"}
		for _, c := range checks {
			p.Checks = append(p.Checks, ctrf.CheckOutcome{Name: c, Result: "demonstrated"})
		}
		return p
	}
	r := &verifier.VerifyResult{
		Input:         verifier.InputFormOCI,
		Predicate:     &attestation.Predicate{SchemaVersion: "1.2.0", Recipe: attestation.RecipeRef{Name: "h100", Digest: recipeHex}},
		PredicateType: attestation.PredicateTypeV4,
		Signer:        &verifier.SignerClaims{Identity: testIdentity, Issuer: attestation.KeySignerIssuer},
		Trust: &verifier.TrustResult{Source: verifier.TrustSourcePolicy, Policy: "consumer",
			Catalog: testCatalog, Signer: testSigner, Class: string(trustpolicy.ClassCommunity)},
		BundleDigest: d,
		Exit:         verifier.ExitValidPassed,
		Outcome: &ctrf.Outcome{ResultVocabulary: 1, Verdict: "demonstrated", Phases: []ctrf.PhaseOutcome{
			demonstrated("deployment", "operator-health"),
			demonstrated("conformance", "gang-scheduling", "dra-support"),
		}},
		ValidationPhases: []string{"deployment", "conformance"},
	}
	for _, m := range mutate {
		m(r)
	}
	return r
}

func failed(class, detail, hint string) *verifier.VerifyResult {
	exit := verifier.ExitInvalid
	if class == verifier.CauseTransient || class == verifier.CauseCanceled {
		exit = verifier.ExitIncomplete
	}
	return &verifier.VerifyResult{Input: verifier.InputFormOCI, Exit: exit,
		FailureCause: &verifier.FailureCause{Class: class, Detail: detail, Hint: hint}}
}

type stubResult struct {
	result *verifier.VerifyResult
	err    error
}

// stubVerifier answers the verify seam from results, keyed by input, and
// records every input it is asked for.
type stubVerifier struct {
	t         *testing.T
	policy    *trustpolicy.Policy
	rule      *trustpolicy.CatalogRule
	trustRoot string
	results   map[string]stubResult
	calls     []string
	onCall    func()
}

func (s *stubVerifier) verify(_ context.Context, opts verifier.VerifyOptions) (*verifier.VerifyResult, error) {
	s.calls = append(s.calls, opts.Input)
	if opts.Policy != s.policy || opts.CatalogRule != s.rule || opts.TrustRoot != s.trustRoot {
		s.t.Errorf("verify options = policy %p rule %p trustRoot %q, want %p %p %q",
			opts.Policy, opts.CatalogRule, opts.TrustRoot, s.policy, s.rule, s.trustRoot)
	}
	if s.onCall != nil {
		s.onCall()
	}
	r, ok := s.results[opts.Input]
	if !ok {
		s.t.Errorf("verify called for unexpected input %s", opts.Input)
		return nil, errors.New(errors.ErrCodeInternal, "unexpected input")
	}
	return r.result, r.err
}

func TestRequire(t *testing.T) {
	policy := testPolicy(t)
	hexA, hexB, hexC := recipeHex(t, recipeA), recipeHex(t, recipeB), recipeHex(t, recipeC)
	d1, d2, d9 := bundleDigest('1'), bundleDigest('2'), bundleDigest('9')
	e1, e2 := entry(hexA, testCatalog, '1'), entry(hexA, testCatalog, '2')
	// Entries with the right digest under another catalog, or the reverse,
	// must never be verified: the stub fails on their inputs.
	distractors := []catalogindex.Entry{entry(hexA, otherCatalog, 'e'), entry(hexB, testCatalog, 'f')}

	notFound := failed(verifier.CauseNotFound, "OCI pull failed: 404", "bundle not found at the referenced digest")
	observed := passing(hexA, d1, func(r *verifier.VerifyResult) { r.Outcome.Verdict = "observed" })

	tests := []struct {
		name      string
		recipe    []byte
		catalog   string
		entries   []catalogindex.Entry
		results   map[string]stubResult
		wantCalls []string
		wantCode  errors.ErrorCode
		wantMsg   []string
		wantEntry catalogindex.Entry
	}{
		{
			name:     "no entry for the key",
			recipe:   recipeC,
			entries:  []catalogindex.Entry{e1},
			wantCode: errors.ErrCodeUnauthorized,
			wantMsg:  []string{"sha256:" + hexC, testCatalog, testIndex, "aicr evidence index add"},
		},
		{
			name:      "one passing entry",
			entries:   []catalogindex.Entry{e1},
			results:   map[string]stubResult{pinned(d1): {result: passing(hexA, d1)}},
			wantCalls: []string{pinned(d1)},
			wantEntry: e1,
		},
		{
			name:      "first refused, second passes",
			entries:   []catalogindex.Entry{e1, e2},
			results:   map[string]stubResult{pinned(d1): {result: observed}, pinned(d2): {result: passing(hexA, d2)}},
			wantCalls: []string{pinned(d1), pinned(d2)},
			wantEntry: e2,
		},
		{
			name:      "verdict observed",
			entries:   []catalogindex.Entry{e1},
			results:   map[string]stubResult{pinned(d1): {result: observed}},
			wantCalls: []string{pinned(d1)},
			wantCode:  errors.ErrCodeUnauthorized,
			wantMsg:   []string{"verdict observed, want demonstrated", d1, "catalog rule " + testCatalog},
		},
		{
			name:    "a withheld check",
			entries: []catalogindex.Entry{e1},
			results: map[string]stubResult{pinned(d1): {result: passing(hexA, d1, func(r *verifier.VerifyResult) {
				r.Outcome.Phases[1].Checks[0].Result = "withheld"
			})}},
			wantCalls: []string{pinned(d1)},
			wantCode:  errors.ErrCodeUnauthorized,
			wantMsg:   []string{"withheld", "conformance/gang-scheduling"},
		},
		{
			name:    "a declared phase missing from the outcome",
			entries: []catalogindex.Entry{e1},
			results: map[string]stubResult{pinned(d1): {result: passing(hexA, d1, func(r *verifier.VerifyResult) {
				r.ValidationPhases = []string{"deployment", "conformance", "performance"}
			})}},
			wantCalls: []string{pinned(d1)},
			wantCode:  errors.ErrCodeUnauthorized,
			wantMsg:   []string{"declared phase performance", "missing"},
		},
		{
			name:    "a declared phase skipped",
			entries: []catalogindex.Entry{e1},
			results: map[string]stubResult{pinned(d1): {result: passing(hexA, d1, func(r *verifier.VerifyResult) {
				r.Outcome.Phases[1].State = "skipped"
			})}},
			wantCalls: []string{pinned(d1)},
			wantCode:  errors.ErrCodeUnauthorized,
			wantMsg:   []string{"declared phase conformance is skipped, want demonstrated or observed"},
		},
		{
			name:    "predicate 1.1.0",
			entries: []catalogindex.Entry{e1},
			results: map[string]stubResult{pinned(d1): {result: passing(hexA, d1, func(r *verifier.VerifyResult) {
				r.Predicate.SchemaVersion = "1.1.0"
			})}},
			wantCalls: []string{pinned(d1)},
			wantCode:  errors.ErrCodeUnauthorized,
			wantMsg:   []string{"predicate schema 1.1.0 predates run verdicts"},
		},
		{
			name:    "pending bundle",
			entries: []catalogindex.Entry{e1},
			results: map[string]stubResult{pinned(d1): {result: passing(hexA, d1, func(r *verifier.VerifyResult) {
				r.Pending, r.Signer = true, nil
			})}},
			wantCalls: []string{pinned(d1)},
			wantCode:  errors.ErrCodeUnauthorized,
			wantMsg:   []string{"unsigned"},
		},
		{
			name:    "verifier exit 1",
			entries: []catalogindex.Entry{e1},
			results: map[string]stubResult{pinned(d1): {result: passing(hexA, d1, func(r *verifier.VerifyResult) {
				r.Exit = verifier.ExitValidPhaseFailures
			})}},
			wantCalls: []string{pinned(d1)},
			wantCode:  errors.ErrCodeUnauthorized,
			wantMsg:   []string{"phase failures (verifier exit 1)"},
		},
		{
			name:      "recipe digest mismatch",
			entries:   []catalogindex.Entry{e1},
			results:   map[string]stubResult{pinned(d1): {result: passing(hexB, d1)}},
			wantCalls: []string{pinned(d1)},
			wantCode:  errors.ErrCodeUnauthorized,
			wantMsg:   []string{"sha256:" + hexB, "sha256:" + hexA},
		},
		{
			name:      "pulled bundle digest differs from bundle.digest",
			entries:   []catalogindex.Entry{e1},
			results:   map[string]stubResult{pinned(d1): {result: passing(hexA, d9)}},
			wantCalls: []string{pinned(d1)},
			wantCode:  errors.ErrCodeUnauthorized,
			wantMsg:   []string{d9, "bundle.digest " + d1},
		},
		{
			name:      "every entry not found",
			entries:   []catalogindex.Entry{e1, e2},
			results:   map[string]stubResult{pinned(d1): {result: notFound}, pinned(d2): {result: notFound}},
			wantCalls: []string{pinned(d1), pinned(d2)},
			wantCode:  errors.ErrCodeNotFound,
			wantMsg:   []string{"could not be checked", d1, d2},
		},
		{
			name:      "one not found and one refused",
			entries:   []catalogindex.Entry{e1, e2},
			results:   map[string]stubResult{pinned(d1): {result: notFound}, pinned(d2): {result: passing(hexA, d2, func(r *verifier.VerifyResult) { r.Outcome.Verdict = "observed" })}},
			wantCalls: []string{pinned(d1), pinned(d2)},
			wantCode:  errors.ErrCodeUnauthorized,
			wantMsg: []string{"spec.entries[0] " + testRepo + ":run-1@" + d1 + ": could not be checked (not-found)",
				"spec.entries[1] " + testRepo + ":run-2@" + d2 + ": verdict observed"},
		},
		{
			name:    "bundled recipe declares no phases",
			entries: []catalogindex.Entry{e1},
			results: map[string]stubResult{pinned(d1): {result: passing(hexA, d1, func(r *verifier.VerifyResult) {
				r.ValidationPhases = nil
			})}},
			wantCalls: []string{pinned(d1)},
			wantCode:  errors.ErrCodeUnauthorized,
			wantMsg:   []string{"declares no validation phases"},
		},
		{
			name:    "verifier refuses the signer",
			entries: []catalogindex.Entry{e1},
			results: map[string]stubResult{pinned(d1): {result: failed(verifier.CausePolicy,
				"no key signer in the policy verifies this bundle", "add the signer to evidence.signers")}},
			wantCalls: []string{pinned(d1)},
			wantCode:  errors.ErrCodeUnauthorized,
			wantMsg:   []string{"does not verify (policy)", "add the signer to evidence.signers"},
		},
		{
			name:    "trust root does not load",
			entries: []catalogindex.Entry{e1, e2},
			results: map[string]stubResult{
				pinned(d1): {err: errors.New(errors.ErrCodeInvalidRequest, "bad trusted_root.json")},
				pinned(d2): {err: errors.New(errors.ErrCodeInvalidRequest, "bad trusted_root.json")},
			},
			wantCalls: []string{pinned(d1), pinned(d2)},
			wantCode:  errors.ErrCodeInvalidRequest,
			wantMsg:   []string{"bad trusted_root.json"},
		},
		{
			name:      "registry unreachable",
			entries:   []catalogindex.Entry{e1},
			results:   map[string]stubResult{pinned(d1): {result: failed(verifier.CauseTransient, "dial tcp: connection refused", "retry")}},
			wantCalls: []string{pinned(d1)},
			wantCode:  errors.ErrCodeUnavailable,
			wantMsg:   []string{"connection refused"},
		},
		{
			name:     "catalog rule without an evidence block",
			catalog:  plainCatalog,
			entries:  []catalogindex.Entry{entry(hexA, plainCatalog, '1')},
			wantCode: errors.ErrCodeUnauthorized,
			wantMsg:  []string{"catalog rule " + plainCatalog, "has no evidence block", "consumer"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := tt.catalog
			if name == "" {
				name = testCatalog
			}
			c := catalogFor(t, policy, name)
			idx := catalogindex.New(testIndex)
			for _, e := range append(slices.Clone(tt.entries), distractors...) {
				if err := idx.Add(e); err != nil {
					t.Fatalf("Add: %v", err)
				}
			}
			stub := &stubVerifier{t: t, policy: policy, rule: c.Rule, trustRoot: "/roots/private.json", results: tt.results}
			recipeYAML := tt.recipe
			if recipeYAML == nil {
				recipeYAML = recipeA
			}

			got, err := Require(t.Context(), recipeYAML, c,
				Options{Index: idx, Policy: policy, TrustRoot: "/roots/private.json", verify: stub.verify})

			if !slices.Equal(stub.calls, tt.wantCalls) {
				t.Errorf("verified %v, want %v", stub.calls, tt.wantCalls)
			}
			if tt.wantCode != "" {
				if got != nil {
					t.Errorf("Require() = %+v, want none", got)
				}
				errorstest.WantReportedCode(t, err, tt.wantCode)
				for _, m := range tt.wantMsg {
					if err == nil || !strings.Contains(err.Error(), m) {
						t.Errorf("error = %v, want it to contain %q", err, m)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("Require() error = %v", err)
			}
			want := &Verification{
				Entry: tt.wantEntry, Signer: testSigner, SignerIdentity: testIdentity,
				Class: string(trustpolicy.ClassCommunity), Verdict: "demonstrated",
				Phases: []string{"deployment", "conformance"},
			}
			if got.Entry != want.Entry || got.Signer != want.Signer || got.SignerIdentity != want.SignerIdentity ||
				got.Class != want.Class || got.Verdict != want.Verdict || !slices.Equal(got.Phases, want.Phases) {

				t.Errorf("Require() = %+v, want %+v", got, want)
			}
		})
	}
}

func TestRequireOptions(t *testing.T) {
	policy := testPolicy(t)
	c := catalogFor(t, policy, testCatalog)
	idx := catalogindex.New(testIndex)

	tests := []struct {
		name    string
		recipe  []byte
		catalog Catalog
		opts    Options
		wantMsg string
	}{
		{"no index", recipeA, c, Options{Policy: policy}, "index"},
		{"no policy", recipeA, c, Options{Index: idx}, "policy"},
		{"no rule", recipeA, Catalog{Name: testCatalog}, Options{Index: idx, Policy: policy}, "catalog rule"},
		{"name is not the rule's", recipeA, Catalog{Name: otherCatalog, Rule: c.Rule}, Options{Index: idx, Policy: policy},
			"catalog " + otherCatalog},
		{"empty recipe", nil, c, Options{Index: idx, Policy: policy}, "recipe"},
		{"recipe that does not parse", []byte("a: [b"), c, Options{Index: idx, Policy: policy}, "recipe"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := &stubVerifier{t: t, policy: policy, rule: c.Rule}
			tt.opts.verify = stub.verify
			got, err := Require(t.Context(), tt.recipe, tt.catalog, tt.opts)
			if got != nil {
				t.Errorf("Require() = %+v, want none", got)
			}
			if len(stub.calls) > 0 {
				t.Errorf("verified %v for invalid options", stub.calls)
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
		})
	}
}

func TestVerifyEntry(t *testing.T) {
	policy := testPolicy(t)
	c := catalogFor(t, policy, testCatalog)
	hexA, hexB := recipeHex(t, recipeA), recipeHex(t, recipeB)
	d1 := bundleDigest('1')
	refused := passing(hexA, d1, func(r *verifier.VerifyResult) { r.Outcome.Verdict = "observed" })

	tests := []struct {
		name       string
		entry      func(*catalogindex.Entry)
		wantRecipe string
		catalog    *Catalog
		input      string
		result     stubResult
		wantCode   errors.ErrorCode
		wantMsg    string
	}{
		{name: "matching recipe digest", wantRecipe: "sha256:" + hexA, input: pinned(d1), result: stubResult{result: passing(hexA, d1)}},
		{name: "no recipe digest skips the recipe match", input: pinned(d1), result: stubResult{result: passing(hexB, d1)}},
		{
			name:  "oci scheme and tag are replaced by the pin",
			entry: func(e *catalogindex.Entry) { e.Bundle.OCI = "oci://" + testRepo + ":latest" },
			input: pinned(d1), result: stubResult{result: passing(hexA, d1)},
		},
		{
			name:  "short name is normalized",
			entry: func(e *catalogindex.Entry) { e.Bundle.OCI = "partner/evidence:v1" },
			input: "oci://docker.io/partner/evidence@" + d1, result: stubResult{result: passing(hexA, d1)},
		},
		{
			name: "refused", wantRecipe: "sha256:" + hexA, input: pinned(d1), result: stubResult{result: refused},
			wantCode: errors.ErrCodeUnauthorized,
			wantMsg:  "evidence bundle " + testRepo + ":run-1@" + d1 + " is refused for catalog " + testCatalog,
		},
		{
			name: "could not be checked", input: pinned(d1),
			result:   stubResult{result: failed(verifier.CauseNotFound, "OCI pull failed: 404", "")},
			wantCode: errors.ErrCodeNotFound, wantMsg: "could not be checked (not-found)",
		},
		{
			name: "entry for another catalog", entry: func(e *catalogindex.Entry) { e.Catalog = otherCatalog },
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "catalog " + otherCatalog,
		},
		{
			name: "bundle.oci with a digest", entry: func(e *catalogindex.Entry) { e.Bundle.OCI = testRepo + "@" + d1 },
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "bundle.oci",
		},
		{
			name: "bundle.oci that does not parse", entry: func(e *catalogindex.Entry) { e.Bundle.OCI = "Not A Ref" },
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "bundle.oci",
		},
		{
			name: "malformed bundle.digest", entry: func(e *catalogindex.Entry) { e.Bundle.Digest = "sha256:abc" },
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "bundle.digest",
		},
		{
			name: "malformed recipe digest", wantRecipe: hexA,
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "recipe digest",
		},
		{
			name: "no policy", catalog: &Catalog{Name: testCatalog, Rule: c.Rule},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "policy",
		},
		{
			name: "no predicate", input: pinned(d1),
			result:   stubResult{result: passing(hexA, d1, func(r *verifier.VerifyResult) { r.Predicate = nil })},
			wantCode: errors.ErrCodeUnauthorized, wantMsg: "no predicate",
		},
		{
			name: "predicate recipe digest that is not a digest", input: pinned(d1),
			result:   stubResult{result: passing("abc", d1)},
			wantCode: errors.ErrCodeUnauthorized, wantMsg: `bundle recipe digest "abc"`,
		},
		{
			name: "predicate schema that is not a version", input: pinned(d1),
			result:   stubResult{result: passing(hexA, d1, func(r *verifier.VerifyResult) { r.Predicate.SchemaVersion = "v1" })},
			wantCode: errors.ErrCodeUnauthorized, wantMsg: `predicate schema "v1"`,
		},
		{
			name: "no recomputed outcome", input: pinned(d1),
			result:   stubResult{result: passing(hexA, d1, func(r *verifier.VerifyResult) { r.Outcome = nil })},
			wantCode: errors.ErrCodeUnauthorized, wantMsg: "could not recompute the outcome",
		},
		{
			name: "exit 2 without a cause", input: pinned(d1),
			result:   stubResult{result: &verifier.VerifyResult{Exit: verifier.ExitInvalid}},
			wantCode: errors.ErrCodeUnauthorized, wantMsg: "does not verify (verifier exit 2)",
		},
		{
			name: "exit 3 without a cause", input: pinned(d1),
			result:   stubResult{result: &verifier.VerifyResult{Exit: verifier.ExitIncomplete}},
			wantCode: errors.ErrCodeUnavailable, wantMsg: "could not be checked (verifier exit 3)",
		},
		{
			name: "no result", input: pinned(d1),
			wantCode: errors.ErrCodeInternal, wantMsg: "the verifier returned no result",
		},
		{
			name: "uncoded verifier error", input: pinned(d1),
			result:   stubResult{err: context.DeadlineExceeded},
			wantCode: errors.ErrCodeInternal, wantMsg: "could not be checked: context deadline exceeded",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := entry(hexA, testCatalog, '1')
			if tt.entry != nil {
				tt.entry(&e)
			}
			stub := &stubVerifier{t: t, policy: policy, rule: c.Rule, results: map[string]stubResult{}}
			if tt.input != "" {
				stub.results[tt.input] = tt.result
			}
			opts := Options{Policy: policy, verify: stub.verify}
			cat := c
			if tt.catalog != nil {
				cat, opts.Policy = *tt.catalog, nil
			}

			got, err := VerifyEntry(t.Context(), e, tt.wantRecipe, cat, opts)

			if tt.input == "" && len(stub.calls) > 0 {
				t.Errorf("verified %v, want no call", stub.calls)
			}
			if tt.wantCode != "" {
				if got != nil {
					t.Errorf("VerifyEntry() = %+v, want none", got)
				}
				errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("VerifyEntry() error = %v", err)
			}
			if got != tt.result.result {
				t.Errorf("VerifyEntry() = %+v, want the verifier's result", got)
			}
		})
	}
}

// An entry outside the evidence rule's registry prefixes is refused before the
// verifier, which pulls the bundle, is called.
func TestRegistryPrefixRefusedBeforePull(t *testing.T) {
	policy := testPolicy(t)
	c := catalogFor(t, policy, testCatalog)
	c.Rule.Evidence.Registries.Evidence = []string{"ghcr.io/allowed/"}
	hexA, d1 := recipeHex(t, recipeA), bundleDigest('1')
	e := entry(hexA, testCatalog, '1')
	idx := catalogindex.New(testIndex)
	if err := idx.Add(e); err != nil {
		t.Fatalf("Add: %v", err)
	}
	const want = "does not verify (policy): [UNAUTHORIZED] evidence reference " + testRepo + "@"

	tests := []struct {
		name string
		run  func(Options) error
	}{
		{name: "Require", run: func(o Options) error {
			o.Index = idx
			_, err := Require(t.Context(), recipeA, c, o)
			return err
		}},
		{name: "VerifyEntry", run: func(o Options) error {
			_, err := VerifyEntry(t.Context(), e, "", c, o)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := &stubVerifier{t: t, policy: policy, rule: c.Rule}
			err := tt.run(Options{Policy: policy, verify: stub.verify})
			errorstest.WantError(t, err, errors.ErrCodeUnauthorized, want+d1+" is under none of registries.evidence")
			if len(stub.calls) > 0 {
				t.Errorf("verified %v, want no call", stub.calls)
			}
		})
	}
}

func TestVerifyEntryStoppedContext(t *testing.T) {
	policy := testPolicy(t)
	c := catalogFor(t, policy, testCatalog)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	stub := &stubVerifier{t: t, policy: policy, rule: c.Rule}
	_, err := VerifyEntry(ctx, entry(recipeHex(t, recipeA), testCatalog, '1'), "", c, Options{Policy: policy, verify: stub.verify})
	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
	if len(stub.calls) > 0 {
		t.Errorf("verified %v, want no call", stub.calls)
	}
}

// TestVerifyEntryDefaultVerifier runs the real verifier against a registry
// that refuses the connection, so the entry could not be checked.
func TestVerifyEntryDefaultVerifier(t *testing.T) {
	policy := testPolicy(t)
	e := entry(recipeHex(t, recipeA), testCatalog, '1')
	e.Bundle.OCI = "127.0.0.1:1/partner/evidence:run-1"
	_, err := VerifyEntry(t.Context(), e, "", catalogFor(t, policy, testCatalog), Options{Policy: policy})
	errorstest.WantError(t, err, errors.ErrCodeUnavailable, "could not be checked")
}

func TestRequireContext(t *testing.T) {
	policy := testPolicy(t)
	c := catalogFor(t, policy, testCatalog)
	hexA := recipeHex(t, recipeA)
	d1, d2 := bundleDigest('1'), bundleDigest('2')
	idx := catalogindex.New(testIndex)
	for _, e := range []catalogindex.Entry{entry(hexA, testCatalog, '1'), entry(hexA, testCatalog, '2')} {
		if err := idx.Add(e); err != nil {
			t.Fatalf("Add: %v", err)
		}
	}
	transient := failed(verifier.CauseTransient, "read interrupted", "retry")

	t.Run("canceled before the first entry", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		stub := &stubVerifier{t: t, policy: policy, rule: c.Rule}
		_, err := Require(ctx, recipeA, c, Options{Index: idx, Policy: policy, verify: stub.verify})
		errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
		if len(stub.calls) > 0 {
			t.Errorf("verified %v, want no call", stub.calls)
		}
	})
	t.Run("canceled during an entry", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		stub := &stubVerifier{t: t, policy: policy, rule: c.Rule, onCall: cancel,
			results: map[string]stubResult{pinned(d1): {result: transient}, pinned(d2): {result: passing(hexA, d2)}}}
		_, err := Require(ctx, recipeA, c, Options{Index: idx, Policy: policy, verify: stub.verify})
		errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
		if !slices.Equal(stub.calls, []string{pinned(d1)}) {
			t.Errorf("verified %v, want only %s", stub.calls, pinned(d1))
		}
	})
}

// emitSignedBaselineBundle emits the all-pass baseline evidence bundle, a
// predicate 1.2.0 bundle with a demonstrated outcome over every phase its
// recipe declares, signs it with kp and no transparency-log entry, and returns
// its summary directory.
func emitSignedBaselineBundle(t *testing.T, kp *sign.EphemeralKeypair) string {
	t.Helper()
	const version = "0.0.0-baseline"
	ctx := t.Context()
	rec, err := recipe.LoadFromFileWithProvider(ctx, baselinetest.RecipePath(), "", version, nil)
	if err != nil {
		t.Fatalf("load the baseline recipe: %v", err)
	}
	snap, err := snapshotter.LoadFromFile(ctx, filepath.Join(baselinetest.Dir(), "snapshot.yaml"))
	if err != nil {
		t.Fatalf("load the baseline snapshot: %v", err)
	}
	cat, err := catalog.LoadWithDataProvider(ctx, nil, version, "")
	if err != nil {
		t.Fatalf("load the validator catalog: %v", err)
	}
	run := baselinetest.Load(t, "all-pass")
	results := make([]*validator.PhaseResult, 0, len(run.Phases))
	for _, p := range run.Phases {
		results = append(results, &validator.PhaseResult{Phase: validator.Phase(p.Phase), Status: p.Status, Report: p.Report})
	}
	dir := t.TempDir()
	bom := filepath.Join(dir, "bom.json")
	if werr := os.WriteFile(bom, []byte(`{"bomFormat":"CycloneDX","specVersion":"1.6","version":1}`), 0o600); werr != nil {
		t.Fatal(werr)
	}
	res, err := attestation.Emit(ctx, attestation.EmitOptions{
		OutDir: filepath.Join(dir, "evidence"), BOMPath: bom, NoSign: true,
		Recipe: rec, Snapshot: snap, PhaseResults: results, Catalog: cat,
		AICRVersion: version, AICRCommit: "baseline",
	})
	if err != nil {
		t.Fatalf("emit the evidence bundle: %v", err)
	}
	summary := res.Bundle.SummaryDir
	stmt, err := os.ReadFile(filepath.Join(summary, attestation.StatementFilename))
	if err != nil {
		t.Fatalf("read the statement: %v", err)
	}
	signed := sigverifytest.SignWithKey(t, stmt, kp)
	if err := os.WriteFile(filepath.Join(summary, attestation.AttestationFilename), signed, 0o600); err != nil {
		t.Fatalf("write the attestation: %v", err)
	}
	return summary
}

// TestRequireRealBundle runs Require through the real verifier on a key-signed
// bundle. The seam only redirects the pinned OCI input to the bundle on disk
// and reports the pin as the pulled digest; everything else is the verifier's.
func TestRequireRealBundle(t *testing.T) {
	kp := sigverifytest.NewKeypair(t)
	summary := emitSignedBaselineBundle(t, kp)
	key := sigverifytest.WritePublicKeyPEM(t, kp)
	otherKey := sigverifytest.WritePublicKeyPEM(t, sigverifytest.NewKeypair(t))
	recipeYAML, err := os.ReadFile(filepath.Join(summary, attestation.RecipeFilename))
	if err != nil {
		t.Fatalf("read the bundled recipe: %v", err)
	}
	e := entry(recipeHex(t, recipeYAML), testCatalog, '1')

	tests := []struct {
		name     string
		signer   string
		wantCode errors.ErrorCode
		wantMsg  string
	}{
		{name: "signer listed in the rule's evidence block", signer: key},
		{name: "signer not listed", signer: otherKey, wantCode: errors.ErrCodeUnauthorized, wantMsg: "does not verify (signature)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc := "kind: EvidenceTrustPolicy\napiVersion: aicr.run/v1beta1\nmetadata: {name: consumer}\nspec:\n  catalogs:\n" +
				"    - match: {name: " + testCatalog + ", source: dir, digest: '" + bundleDigest('a') + "'}\n" +
				"      evidence:\n        transparencyLog: ignore\n        signers:\n" +
				"          - class: community\n            key: {publicKey: " + tt.signer + "}\n"
			policy, err := trustpolicy.Read(t.Context(), "policy.yaml", strings.NewReader(doc), t.TempDir())
			if err != nil {
				t.Fatalf("trustpolicy.Read: %v", err)
			}
			idx := catalogindex.New(testIndex)
			if aerr := idx.Add(e); aerr != nil {
				t.Fatalf("Add: %v", aerr)
			}
			local := func(ctx context.Context, opts verifier.VerifyOptions) (*verifier.VerifyResult, error) {
				if opts.Input != pinned(e.Bundle.Digest) {
					t.Errorf("verify input = %s, want %s", opts.Input, pinned(e.Bundle.Digest))
				}
				opts.Input = summary
				r, verr := verifier.Verify(ctx, opts)
				if r != nil {
					r.BundleDigest = e.Bundle.Digest
				}
				return r, verr
			}

			got, err := Require(t.Context(), recipeYAML, catalogFor(t, policy, testCatalog),
				Options{Index: idx, Policy: policy, verify: local})

			if tt.wantCode != "" {
				errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("Require() error = %v", err)
			}
			want := []string{"deployment", "conformance", "performance"}
			if got.Entry != e || got.Signer != "signers[0] community: key "+key || got.SignerIdentity == "" ||
				got.Class != string(trustpolicy.ClassCommunity) || got.Verdict != "demonstrated" || !slices.Equal(got.Phases, want) {

				t.Errorf("Require() = %+v, want entry %+v, key signer, class community, demonstrated %v", got, e, want)
			}
		})
	}
}
