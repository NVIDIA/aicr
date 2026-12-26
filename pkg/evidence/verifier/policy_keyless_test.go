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
	"cmp"
	stderrors "errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/trustpolicy"
)

const (
	firstPartySAN = "https://github.com/NVIDIA/aicr/.github/workflows/uat-aws.yaml@refs/heads/main"
	partnerSAN    = "https://github.com/example/v/.github/workflows/uat.yaml@refs/heads/main"
	googleIssuer  = "https://accounts.google.com"
)

// keylessPolicyYAML admits uat-aws as first party and one partner workflow.
const keylessPolicyYAML = `kind: EvidenceTrustPolicy
apiVersion: aicr.run/v1beta1
metadata: {name: keyless-policy}
spec:
  catalogs:
    - match: {name: nvidia, source: embedded}
      evidence:
        signers:
          - class: first-party
            firstParty: {workflows: [uat-aws], branches: ["*"]}
          - class: partner
            keyless:
              issuer: https://token.actions.githubusercontent.com
              identity: ^https://github\.com/example/v/\.github/workflows/uat\.yaml@refs/heads/main$
`

// overlappingPolicyYAML lists a partner rule that admits every NVIDIA/aicr
// workflow ahead of the first-party rule for uat-aws.
const overlappingPolicyYAML = `kind: EvidenceTrustPolicy
apiVersion: aicr.run/v1beta1
metadata: {name: overlapping-policy}
spec:
  catalogs:
    - match: {name: nvidia, source: embedded}
      evidence:
        signers:
          - class: partner
            keyless:
              issuer: https://token.actions.githubusercontent.com
              identity: ^https://github\.com/NVIDIA/aicr/\.github/workflows/.+$
          - class: first-party
            firstParty: {workflows: [uat-aws], branches: ["*"]}
`

func readPolicy(t *testing.T, doc string) *trustpolicy.Policy {
	t.Helper()
	p, err := trustpolicy.Read(t.Context(), "policy.yaml", strings.NewReader(doc), t.TempDir())
	if err != nil {
		t.Fatalf("trustpolicy.Read: %v", err)
	}
	return p
}

// signatureStep returns the step 2 row of res.
func signatureStep(t *testing.T, res *VerifyResult) StepResult {
	t.Helper()
	for _, s := range res.Steps {
		if s.Step == stepSignature {
			return s
		}
	}
	t.Fatalf("no signature step in %+v", res.Steps)
	return StepResult{}
}

func wantFailureClass(t *testing.T, res *VerifyResult, class string) {
	t.Helper()
	if res.Exit != ExitInvalid {
		t.Errorf("Exit = %d, want %d; steps = %+v", res.Exit, ExitInvalid, res.Steps)
	}
	if res.FailureCause == nil || res.FailureCause.Class != class {
		t.Errorf("FailureCause = %+v, want class %q", res.FailureCause, class)
	}
	if res.Pending {
		t.Error("Pending = true for a refused bundle")
	}
}

func TestPolicyKeyless(t *testing.T) {
	partnerTrust := &TrustResult{Source: "policy", Policy: "keyless-policy", Catalog: "nvidia (embedded)",
		Signer: "signers[1] partner: keyless " + trustpolicy.FirstPartyIssuer +
			` ^https://github\.com/example/v/\.github/workflows/uat\.yaml@refs/heads/main$`,
		Class: "partner"}
	tests := []struct {
		name   string
		policy string
		cert   keylessCert
		// wantTrust is the whole trust record of an accepted signer; nil means
		// the policy refuses the signer.
		wantTrust *TrustResult
	}{
		{
			name:   "first-party workflow",
			policy: keylessPolicyYAML,
			cert:   firstPartyCert(),
			wantTrust: &TrustResult{Source: "policy", Policy: "keyless-policy", Catalog: "nvidia (embedded)",
				Signer: "signers[0] first-party: uat-aws on any branch", Class: "first-party"},
		},
		{
			name:   "first-party workflow from another source repository",
			policy: keylessPolicyYAML,
			cert:   keylessCert{identity: firstPartySAN, issuer: trustpolicy.FirstPartyIssuer, sourceRepository: forkRepository},
		},
		{
			name:   "first-party workflow without a source repository",
			policy: keylessPolicyYAML,
			cert:   keylessCert{identity: firstPartySAN, issuer: trustpolicy.FirstPartyIssuer},
		},
		{
			name:      "partner workflow",
			policy:    keylessPolicyYAML,
			cert:      keylessCert{identity: partnerSAN, issuer: trustpolicy.FirstPartyIssuer},
			wantTrust: partnerTrust,
		},
		{
			name:      "partner workflow from any source repository",
			policy:    keylessPolicyYAML,
			cert:      keylessCert{identity: partnerSAN, issuer: trustpolicy.FirstPartyIssuer, sourceRepository: forkRepository},
			wantTrust: partnerTrust,
		},
		{
			name:   "workflow no rule names",
			policy: keylessPolicyYAML,
			cert: keylessCert{identity: "https://github.com/NVIDIA/aicr/.github/workflows/uat-gcp.yaml@refs/heads/main",
				issuer: trustpolicy.FirstPartyIssuer, sourceRepository: aicrRepository},
		},
		{
			name:   "first-party workflow from another issuer",
			policy: keylessPolicyYAML,
			cert:   keylessCert{identity: firstPartySAN, issuer: googleIssuer, sourceRepository: aicrRepository},
		},
		{
			name:   "the first of two matching rules wins",
			policy: overlappingPolicyYAML,
			cert:   firstPartyCert(),
			wantTrust: &TrustResult{Source: "policy", Policy: "overlapping-policy", Catalog: "nvidia (embedded)",
				Signer: "signers[0] partner: keyless " + trustpolicy.FirstPartyIssuer +
					` ^https://github\.com/NVIDIA/aicr/\.github/workflows/.+$`,
				Class: "partner"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vs := newVirtualSigstore(t)
			policy := readPolicy(t, tt.policy)
			res, err := Verify(t.Context(), VerifyOptions{
				Input:       summaryDirOf(t, buildKeylessSignedBundle(t, vs, tt.cert)),
				Policy:      policy,
				trustedRoot: virtualRoot(vs),
			})
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			step := signatureStep(t, res)

			if tt.wantTrust == nil {
				wantFailureClass(t, res, CausePolicy)
				want := &TrustResult{Source: "policy", Policy: policy.Metadata.Name, Catalog: "nvidia (embedded)"}
				if !reflect.DeepEqual(res.Trust, want) {
					t.Errorf("Trust = %+v, want %+v", res.Trust, want)
				}
				for _, part := range []string{
					"matches no signer rule", tt.cert.identity, tt.cert.issuer,
					"source repository " + cmp.Or(tt.cert.sourceRepository, "none"),
				} {
					if !strings.Contains(step.Detail, part) {
						t.Errorf("step 2 detail %q does not contain %q", step.Detail, part)
					}
				}
				if res.FailureCause != nil {
					for _, part := range []string{"evidence.signers", "identity, issuer and source repository"} {
						if !strings.Contains(res.FailureCause.Hint, part) {
							t.Errorf("hint %q does not contain %q", res.FailureCause.Hint, part)
						}
					}
				}
				return
			}

			if res.Exit != ExitValidPassed || res.FailureCause != nil {
				t.Fatalf("Exit = %d, FailureCause = %+v, want %d; steps = %+v",
					res.Exit, res.FailureCause, ExitValidPassed, res.Steps)
			}
			if !reflect.DeepEqual(res.Trust, tt.wantTrust) {
				t.Errorf("Trust = %+v, want %+v", res.Trust, tt.wantTrust)
			}
			wantDetail := "signer " + tt.cert.identity + " (issuer " + tt.cert.issuer + "), class " + tt.wantTrust.Class
			if step.Status != StepPassed || step.Detail != wantDetail {
				t.Errorf("step 2 = %s %q, want %s %q", step.Status, step.Detail, StepPassed, wantDetail)
			}
			if res.Signer == nil || res.Signer.Identity != tt.cert.identity || res.Signer.Issuer != tt.cert.issuer {
				t.Errorf("Signer = %+v, want %s (issuer %s)", res.Signer, tt.cert.identity, tt.cert.issuer)
			}
		})
	}
}

func TestPolicyRefusesUnsigned(t *testing.T) {
	res, err := Verify(t.Context(), VerifyOptions{
		Input:  summaryDirOf(t, buildTestBundle(t)),
		Policy: readPolicy(t, keylessPolicyYAML),
	})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	wantFailureClass(t, res, CausePolicy)
	if step := signatureStep(t, res); step.Status != StepFailed || !strings.Contains(step.Detail, "unsigned") {
		t.Errorf("step 2 = %s %q, want failed naming the unsigned bundle", step.Status, step.Detail)
	}
	if res.Trust == nil || res.Trust.Signer != "" || res.Trust.Class != "" {
		t.Errorf("Trust = %+v, want no accepted signer", res.Trust)
	}
}

func TestPolicyKeylessWrongRoot(t *testing.T) {
	signer, other := newVirtualSigstore(t), newVirtualSigstore(t)
	input := summaryDirOf(t, buildKeylessSignedBundle(t, signer, firstPartyCert()))

	tests := []struct {
		name  string
		trust *virtualSigstore
		// wantDetail, when set, is in the step 2 detail.
		wantDetail string
	}{
		{name: "another trust root", trust: other},
		{
			name:       "the signer's log and timestamp with another Fulcio CA",
			trust:      &virtualSigstore{VirtualSigstore: signer.VirtualSigstore, fulcio: other.fulcio},
			wantDetail: "failed to verify leaf certificate",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := Verify(t.Context(), VerifyOptions{
				Input:       input,
				Policy:      readPolicy(t, keylessPolicyYAML),
				trustedRoot: virtualRoot(tt.trust),
			})
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			wantFailureClass(t, res, CauseSignature)
			if step := signatureStep(t, res); !strings.Contains(step.Detail, tt.wantDetail) {
				t.Errorf("step 2 detail %q does not contain %q", step.Detail, tt.wantDetail)
			}
			if res.Trust == nil || res.Trust.Signer != "" || res.Trust.Class != "" {
				t.Errorf("Trust = %+v, want no accepted signer", res.Trust)
			}
		})
	}
}

func TestPolicyKeylessNoKeylessSigner(t *testing.T) {
	keyPath := writePublicKeyPEM(t, newLocalKeypair(t))
	policy := readPolicy(t, `kind: EvidenceTrustPolicy
apiVersion: aicr.run/v1beta1
metadata: {name: key-only}
spec:
  catalogs:
    - match: {name: nvidia, source: embedded}
      evidence:
        signers:
          - class: partner
            key: {publicKey: `+keyPath+`}
`)
	vs := newVirtualSigstore(t)
	res, err := Verify(t.Context(), VerifyOptions{
		Input:       summaryDirOf(t, buildKeylessSignedBundle(t, vs, firstPartyCert())),
		Policy:      policy,
		trustedRoot: virtualRoot(vs),
	})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	wantFailureClass(t, res, CausePolicy)
	if step := signatureStep(t, res); !strings.Contains(step.Detail, "lists no keyless or firstParty signer") {
		t.Errorf("step 2 detail %q does not name the missing keyless signer", step.Detail)
	}
}

func TestPolicyKeySignedBundleNoKeySigner(t *testing.T) {
	dir, _ := buildKeySignedBundle(t, newLocalKeypair(t))
	res, err := Verify(t.Context(), VerifyOptions{
		Input:  summaryDirOf(t, dir),
		Policy: readPolicy(t, keylessPolicyYAML),
	})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	wantFailureClass(t, res, CausePolicy)
	if step := signatureStep(t, res); !strings.Contains(step.Detail, "lists no key or kms signer") {
		t.Errorf("step 2 detail %q does not name the missing key signer", step.Detail)
	}
}

func TestCheckEvidenceRegistry(t *testing.T) {
	const rule = "nvidia (embedded)"
	digest := "@sha256:" + strings.Repeat("a", 64)
	prefixes := []string{"ghcr.io/example/"}
	tests := []struct {
		name     string
		ref      string
		prefixes []string
		wantMsg  string
	}{
		{name: "reference under a prefix", ref: "ghcr.io/example/aicr-evidence" + digest, prefixes: prefixes},
		{name: "reference sharing a prefix's text only", ref: "ghcr.io/example-evil/x" + digest, prefixes: prefixes,
			wantMsg: "registries.evidence"},
		{name: "directory input", ref: "", prefixes: prefixes, wantMsg: "directory"},
		{name: "no prefixes admit any reference", ref: "docker.io/anyone/x" + digest},
		{name: "no prefixes admit a directory"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkEvidenceRegistry(tt.ref, tt.prefixes, rule)
			if tt.wantMsg == "" {
				if err != nil {
					t.Fatalf("checkEvidenceRegistry = %v, want nil", err)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeUnauthorized, tt.wantMsg)
			if err == nil {
				return
			}
			if c := classifyFailure(stepSignature, err); c.Class != CausePolicy || c.Hint == "" {
				t.Errorf("classified as %+v, want class %q with a hint", c, CausePolicy)
			}
			if !strings.Contains(err.Error(), rule) {
				t.Errorf("error %q does not name the catalog rule %q", err, rule)
			}
		})
	}
}

func TestPolicyDirectoryInputWithRegistries(t *testing.T) {
	policy := readPolicy(t, strings.Replace(keylessPolicyYAML, "        signers:\n",
		"        registries: {evidence: [ghcr.io/example/]}\n        signers:\n", 1))
	vs := newVirtualSigstore(t)
	res, err := Verify(t.Context(), VerifyOptions{
		Input:       summaryDirOf(t, buildKeylessSignedBundle(t, vs, firstPartyCert())),
		Policy:      policy,
		trustedRoot: virtualRoot(vs),
	})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	wantFailureClass(t, res, CausePolicy)
	if step := signatureStep(t, res); !strings.Contains(step.Detail, "registries.evidence") {
		t.Errorf("step 2 detail %q does not name registries.evidence", step.Detail)
	}
	if res.Trust == nil || res.Trust.Catalog != "nvidia (embedded)" || res.Trust.Signer != "" {
		t.Errorf("Trust = %+v, want the selected catalog and no accepted signer", res.Trust)
	}
}

// TestVerifySignatureEnforcesPolicy pins that the exported entry point applies
// a policy too, and still reports an unsigned bundle as ErrUnsignedBundle.
func TestVerifySignatureEnforcesPolicy(t *testing.T) {
	vs := newVirtualSigstore(t)
	policy := readPolicy(t, keylessPolicyYAML)

	signed := &MaterializedBundle{BundleDir: summaryDirOf(t,
		buildKeylessSignedBundle(t, vs, keylessCert{identity: partnerSAN, issuer: googleIssuer}))}
	_, err := VerifySignature(t.Context(), signed, VerifyOptions{Policy: policy, trustedRoot: virtualRoot(vs)})
	if err == nil || classifyFailure(stepSignature, err).Class != CausePolicy {
		t.Errorf("VerifySignature = %v, want a policy refusal", err)
	}

	accepted := &MaterializedBundle{BundleDir: summaryDirOf(t,
		buildKeylessSignedBundle(t, vs, keylessCert{identity: partnerSAN, issuer: trustpolicy.FirstPartyIssuer}))}
	sig, err := VerifySignature(t.Context(), accepted, VerifyOptions{Policy: policy, trustedRoot: virtualRoot(vs)})
	if err != nil {
		t.Fatalf("VerifySignature: %v", err)
	}
	if !strings.HasPrefix(sig.SignerRule, "signers[1] ") || sig.Class != trustpolicy.ClassPartner {
		t.Errorf("SignerRule = %q, Class = %q, want signers[1] and %q", sig.SignerRule, sig.Class, trustpolicy.ClassPartner)
	}

	unsigned := &MaterializedBundle{BundleDir: summaryDirOf(t, buildTestBundle(t))}
	if _, err := VerifySignature(t.Context(), unsigned, VerifyOptions{Policy: policy}); !stderrors.Is(err, ErrUnsignedBundle) {
		t.Errorf("VerifySignature on an unsigned bundle = %v, want ErrUnsignedBundle", err)
	}
}

// TestTrustSignerFollowsPointerCrossCheck pins that a signer the pointer
// contradicts is never reported as accepted, with or without a policy.
func TestTrustSignerFollowsPointerCrossCheck(t *testing.T) {
	vs := newVirtualSigstore(t)
	mat := &MaterializedBundle{BundleDir: summaryDirOf(t,
		buildKeylessSignedBundle(t, vs, firstPartyCert()))}
	pointer := &attestation.Pointer{Attestations: []attestation.PointerAttestation{{
		Signer: &attestation.PointerSigner{Identity: partnerSAN, Issuer: trustpolicy.FirstPartyIssuer},
	}}}

	tests := []struct {
		name         string
		opts         VerifyOptions
		wantWarnings []string
	}{
		{name: "flags", opts: VerifyOptions{ExpectedIssuer: trustpolicy.FirstPartyIssuer, trustedRoot: virtualRoot(vs)}},
		{name: "no pins", opts: VerifyOptions{trustedRoot: virtualRoot(vs)}, wantWarnings: []string{warnNoSignerPinned}},
		{name: "policy", opts: VerifyOptions{Policy: readPolicy(t, keylessPolicyYAML), trustedRoot: virtualRoot(vs)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sp, err := resolveSignerPolicy(t.Context(), tt.opts)
			if err != nil {
				t.Fatalf("resolveSignerPolicy: %v", err)
			}
			r := &VerifyResult{Pointer: pointer}
			pred, _, _, _ := stepSignatureCheck(t.Context(), r, mat, tt.opts, sp)
			if pred != nil {
				t.Error("a predicate the pointer contradicts reached step 3")
			}
			wantFailureClass(t, r, CauseSignature)
			if step := signatureStep(t, r); !strings.Contains(step.Detail, "identity mismatch") {
				t.Errorf("step 2 detail %q does not name the identity mismatch", step.Detail)
			}
			if r.Trust == nil {
				t.Fatalf("Trust is nil")
			}
			if r.Trust.Signer != "" || r.Trust.Class != "" {
				t.Errorf("Trust = %+v, want no accepted signer", r.Trust)
			}
			// The log warns whenever a signature verifies with no pins, so the
			// report does too.
			if !slices.Equal(r.Trust.Warnings, tt.wantWarnings) {
				t.Errorf("Warnings = %q, want %q", r.Trust.Warnings, tt.wantWarnings)
			}
		})
	}
}

// TestStepSignatureCatalog pins the catalog rule step 2 hands to step 3: the
// rule the policy selected, even when it refused the signer, and nil when no
// rule was selected.
func TestStepSignatureCatalog(t *testing.T) {
	vs := newVirtualSigstore(t)
	policy := readPolicy(t, keylessPolicyYAML)
	selected := &policy.Spec.Catalogs[0]

	tests := []struct {
		name     string
		dir      string
		opts     VerifyOptions
		wantRule *trustpolicy.CatalogRule
		// wantCatalog is Trust.Catalog, which names the selected rule even
		// when its signers refuse the bundle.
		wantCatalog string
		wantPred    bool
	}{
		{
			name:        "accepted signer",
			dir:         buildKeylessSignedBundle(t, vs, firstPartyCert()),
			opts:        VerifyOptions{Policy: policy, trustedRoot: virtualRoot(vs)},
			wantRule:    selected,
			wantCatalog: selected.String(),
			wantPred:    true,
		},
		{
			name:        "refused signer",
			dir:         buildKeylessSignedBundle(t, vs, keylessCert{identity: partnerSAN, issuer: googleIssuer}),
			opts:        VerifyOptions{Policy: policy, trustedRoot: virtualRoot(vs)},
			wantCatalog: selected.String(),
		},
		{
			name: "unsigned bundle",
			dir:  buildTestBundle(t),
			opts: VerifyOptions{Policy: policy},
		},
		{
			name:        "no policy",
			dir:         buildKeylessSignedBundle(t, vs, firstPartyCert()),
			opts:        VerifyOptions{trustedRoot: virtualRoot(vs)},
			wantCatalog: "any catalog",
			wantPred:    true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sp, err := resolveSignerPolicy(t.Context(), tt.opts)
			if err != nil {
				t.Fatalf("resolveSignerPolicy: %v", err)
			}
			r := &VerifyResult{}
			pred, _, _, rule := stepSignatureCheck(t.Context(), r, &MaterializedBundle{BundleDir: summaryDirOf(t, tt.dir)}, tt.opts, sp)
			if (pred != nil) != tt.wantPred {
				t.Errorf("verified predicate = %v, want one: %v", pred != nil, tt.wantPred)
			}
			if rule != tt.wantRule {
				t.Errorf("catalog rule = %v, want %v", rule, tt.wantRule)
			}
			if r.Trust == nil || r.Trust.Catalog != tt.wantCatalog {
				t.Errorf("Trust = %+v, want catalog %q", r.Trust, tt.wantCatalog)
			}
		})
	}
}

// TestPolicyWithoutMatchingCatalog pins that a policy built without a rule for
// the evidence's catalog refuses it, naming spec.catalogs. Read never returns
// such a policy, but an SDK caller can build one.
func TestPolicyWithoutMatchingCatalog(t *testing.T) {
	vs := newVirtualSigstore(t)
	mat := &MaterializedBundle{BundleDir: summaryDirOf(t,
		buildKeylessSignedBundle(t, vs, firstPartyCert()))}
	policy := &trustpolicy.Policy{Metadata: trustpolicy.Metadata{Name: "no-catalogs"}}

	_, err := VerifySignature(t.Context(), mat, VerifyOptions{Policy: policy, trustedRoot: virtualRoot(vs)})
	errorstest.WantError(t, err, errors.ErrCodeUnauthorized, "spec.catalogs")
	if err == nil {
		return
	}
	if strings.Contains(err.Error(), string(errors.ErrCodeNotFound)) {
		t.Errorf("error %q carries the selection's code as well as its own", err)
	}
	if c := classifyFailure(stepSignature, err); c.Class != CausePolicy || c.Hint == "" {
		t.Errorf("classified as %+v, want class %q with a hint", c, CausePolicy)
	}
}

// TestMatchKeylessSignerMalformedRule pins that a signer rule Read would have
// refused, in a policy an SDK caller built, fails the match instead of being
// skipped.
func TestMatchKeylessSignerMalformedRule(t *testing.T) {
	cert := certificate.Summary{SubjectAlternativeName: firstPartySAN,
		Extensions: certificate.Extensions{Issuer: trustpolicy.FirstPartyIssuer}}
	tests := []struct {
		name   string
		signer trustpolicy.EvidenceSigner
	}{
		{"identity that does not compile", trustpolicy.EvidenceSigner{Class: trustpolicy.ClassPartner,
			SignerRule: trustpolicy.SignerRule{Keyless: &trustpolicy.KeylessRule{
				Issuer: trustpolicy.FirstPartyIssuer, Identity: "^(unclosed$"}}}},
		{"firstParty without workflows", trustpolicy.EvidenceSigner{Class: trustpolicy.ClassFirstParty,
			SignerRule: trustpolicy.SignerRule{FirstParty: &trustpolicy.FirstPartyRule{Branches: []string{"main"}}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			policy := &trustpolicy.Policy{Metadata: trustpolicy.Metadata{Name: "built"}}
			rule := &trustpolicy.CatalogRule{
				Match:    trustpolicy.CatalogMatch{Name: trustpolicy.CatalogNVIDIA, Source: trustpolicy.CatalogSourceEmbedded},
				Evidence: &trustpolicy.EvidenceRule{Signers: []trustpolicy.EvidenceSigner{tt.signer}},
			}
			_, _, err := matchKeylessSigner(policy, rule, cert)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "evidence.signers[0]")
		})
	}
}
