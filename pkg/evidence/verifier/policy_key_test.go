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
	"context"
	"slices"
	"strings"
	"testing"

	bundleattest "aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/trustpolicy"
	"aicr.run/pkg/trustpolicy/sigverify"
	"aicr.run/pkg/trustpolicy/sigverify/sigverifytest"
)

const testKMSURI = "awskms:///alias/partner-evidence"

func keyPolicyDoc(transparencyLog string, signers ...string) string {
	doc := `kind: EvidenceTrustPolicy
apiVersion: aicr.run/v1beta1
metadata: {name: key-policy}
spec:
  catalogs:
    - match: {name: nvidia, source: embedded}
      evidence:
        transparencyLog: ` + transparencyLog + `
        signers:
`
	for _, s := range signers {
		doc += "          - class: partner\n            " + s + "\n"
	}
	return doc
}

func keySigner(path string) string { return "key: {publicKey: " + path + "}" }

func fingerprintOf(t *testing.T, path string) string {
	t.Helper()
	id, err := bundleattest.NewKeyVerificationIdentity(t.Context(), path, nil)
	if err != nil {
		t.Fatalf("NewKeyVerificationIdentity: %v", err)
	}
	fp, ok := id.(interface{ KeyFingerprint() string })
	if !ok {
		t.Fatalf("%T carries no key fingerprint", id)
	}
	return fp.KeyFingerprint()
}

func TestPolicyKeySigned(t *testing.T) {
	kpA := sigverifytest.NewKeypair(t)
	dir, _ := buildKeySignedBundle(t, kpA)
	keyA := sigverifytest.WritePublicKeyPEM(t, kpA)
	keyB := sigverifytest.WritePublicKeyPEM(t, sigverifytest.NewKeypair(t))
	fingerprintA := fingerprintOf(t, keyA)

	tests := []struct {
		name       string
		policy     string
		wantSigner string
		wantClass  string
		wantDetail string
	}{
		{
			name:       "the listed key",
			policy:     keyPolicyDoc("ignore", keySigner(keyA)),
			wantSigner: "signers[0] partner: key " + keyA,
		},
		{
			name:       "the second listed key",
			policy:     keyPolicyDoc("ignore", keySigner(keyB), keySigner(keyA)),
			wantSigner: "signers[1] partner: key " + keyA,
		},
		{
			name:       "only another key",
			policy:     keyPolicyDoc("ignore", keySigner(keyB)),
			wantClass:  CauseSignature,
			wantDetail: "no key signer in the policy verifies this bundle",
		},
		{
			name:       "no key or kms signer",
			policy:     keylessPolicyYAML,
			wantClass:  CausePolicy,
			wantDetail: "lists no key or kms signer",
		},
		{
			name:       "transparency log required of a bundle with no entry",
			policy:     keyPolicyDoc("required", keySigner(keyA)),
			wantClass:  CauseSignature,
			wantDetail: "no key signer in the policy verifies this bundle",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := Verify(t.Context(), VerifyOptions{
				Input:  summaryDirOf(t, dir),
				Policy: readPolicy(t, tt.policy),
			})
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if res.Trust == nil {
				t.Fatal("Trust is nil")
			}
			if len(res.Trust.Warnings) != 0 {
				t.Errorf("Warnings = %q, want none", res.Trust.Warnings)
			}
			if tt.wantClass != "" {
				wantFailureClass(t, res, tt.wantClass)
				if step := signatureStep(t, res); !strings.Contains(step.Detail, tt.wantDetail) {
					t.Errorf("step 2 detail %q does not contain %q", step.Detail, tt.wantDetail)
				}
				if res.Trust.Signer != "" || res.Trust.Class != "" {
					t.Errorf("Trust = %+v, want no accepted signer", res.Trust)
				}
				return
			}
			if res.Exit != ExitValidPassed {
				t.Fatalf("Exit = %d, want %d; steps = %+v", res.Exit, ExitValidPassed, res.Steps)
			}
			if res.Trust.Signer != tt.wantSigner || res.Trust.Class != string(trustpolicy.ClassPartner) {
				t.Errorf("Trust = %+v, want signer %q class partner", res.Trust, tt.wantSigner)
			}
			if res.Signer == nil || res.Signer.Identity != fingerprintA ||
				res.Signer.Issuer != attestation.KeySignerIssuer || res.Signer.RekorLogIndex != nil {

				t.Errorf("Signer = %+v, want %s under %s", res.Signer, fingerprintA, attestation.KeySignerIssuer)
			}
		})
	}
}

// swapKMSResolution replaces the KMS seam, so callers must not be parallel.
func swapKMSResolution(t *testing.T, fn func(context.Context, string, bundleattest.TrustedRootSource) (bundleattest.VerificationIdentity, error)) {
	t.Helper()
	orig := sigverify.ResolveKMSIdentity
	sigverify.ResolveKMSIdentity = fn
	t.Cleanup(func() { sigverify.ResolveKMSIdentity = orig })
}

func TestPolicyKeySignedKMSResolution(t *testing.T) {
	kpA := sigverifytest.NewKeypair(t)
	keyDir, _ := buildKeySignedBundle(t, kpA)
	keyA := sigverifytest.WritePublicKeyPEM(t, kpA)
	vs := sigverifytest.NewKeyless(t)
	keylessDir := buildKeylessSignedBundle(t, vs, firstPartyCert())

	kms := "kms: " + testKMSURI
	unresolved := "signers[0] partner: kms " + testKMSURI + " could not be resolved"

	tests := []struct {
		name         string
		signers      []string
		dir          string
		resolves     bool
		wantExit     int
		wantClass    string
		wantSigner   string
		wantWarnings []string
		wantCalls    int
	}{
		{
			name:         "a later key verifies past an unavailable provider",
			signers:      []string{kms, keySigner(keyA)},
			dir:          keyDir,
			wantExit:     ExitValidPassed,
			wantSigner:   "signers[1] partner: key " + keyA,
			wantWarnings: []string{unresolved},
			wantCalls:    1,
		},
		{
			name:         "an unavailable provider and no other signer",
			signers:      []string{kms},
			dir:          keyDir,
			wantExit:     ExitIncomplete,
			wantClass:    CauseTransient,
			wantWarnings: []string{unresolved},
			wantCalls:    1,
		},
		{
			name: "an unavailable provider and a key that does not verify",
			signers: []string{kms,
				keySigner(sigverifytest.WritePublicKeyPEM(t, sigverifytest.NewKeypair(t)))},
			dir:          keyDir,
			wantExit:     ExitIncomplete,
			wantClass:    CauseTransient,
			wantWarnings: []string{unresolved},
			wantCalls:    1,
		},
		{
			name:       "the kms key verifies",
			signers:    []string{kms},
			dir:        keyDir,
			resolves:   true,
			wantExit:   ExitValidPassed,
			wantSigner: "signers[0] partner: kms " + testKMSURI,
			wantCalls:  1,
		},
		{
			name:      "a keyless bundle resolves no key",
			signers:   []string{kms},
			dir:       keylessDir,
			wantExit:  ExitInvalid,
			wantClass: CausePolicy,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := 0
			swapKMSResolution(t, func(_ context.Context, uri string, src bundleattest.TrustedRootSource) (bundleattest.VerificationIdentity, error) {
				calls++
				if uri != testKMSURI {
					t.Errorf("resolved %q, want %q", uri, testKMSURI)
				}
				if !tt.resolves {
					return nil, errors.New(errors.ErrCodeUnavailable, "kms provider did not start")
				}
				return bundleattest.NewPublicKeyVerificationIdentity(kpA.GetPublicKey(), src)
			})
			// "required" keeps the keyless row loadable; the key-signed bundle
			// has no log entry, so its rows ignore the log.
			tlog := "ignore"
			if tt.dir == keylessDir {
				tlog = "required"
			}
			res, err := Verify(t.Context(), VerifyOptions{
				Input:       summaryDirOf(t, tt.dir),
				Policy:      readPolicy(t, keyPolicyDoc(tlog, tt.signers...)),
				trustedRoot: vs.TrustedRoot(),
			})
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if res.Trust == nil {
				t.Fatal("Trust is nil")
			}
			if res.Exit != tt.wantExit {
				t.Errorf("Exit = %d, want %d; steps = %+v", res.Exit, tt.wantExit, res.Steps)
			}
			class := ""
			if res.FailureCause != nil {
				class = res.FailureCause.Class
			}
			if class != tt.wantClass {
				t.Errorf("failure class = %q, want %q", class, tt.wantClass)
			}
			if res.Trust.Signer != tt.wantSigner {
				t.Errorf("Trust.Signer = %q, want %q", res.Trust.Signer, tt.wantSigner)
			}
			if !slices.Equal(res.Trust.Warnings, tt.wantWarnings) {
				t.Errorf("Warnings = %q, want %q", res.Trust.Warnings, tt.wantWarnings)
			}
			if calls != tt.wantCalls {
				t.Errorf("ResolveKMSIdentity calls = %d, want %d", calls, tt.wantCalls)
			}
		})
	}
}

// TestPolicyKeySignedIgnoredTLogDropsPointerIndex pins that the rule's
// transparencyLog, not VerifyOptions.IgnoreTLog, decides whether a pointer's
// Rekor index is compared.
func TestPolicyKeySignedIgnoredTLogDropsPointerIndex(t *testing.T) {
	kp := sigverifytest.NewKeypair(t)
	dir, _ := buildKeySignedBundle(t, kp)
	keyPath := sigverifytest.WritePublicKeyPEM(t, kp)
	idx := int64(42)
	opts := VerifyOptions{Policy: readPolicy(t, keyPolicyDoc("ignore", keySigner(keyPath)))}
	sp, err := resolveSignerPolicy(t.Context(), opts)
	if err != nil {
		t.Fatalf("resolveSignerPolicy: %v", err)
	}
	r := &VerifyResult{Pointer: &attestation.Pointer{Attestations: []attestation.PointerAttestation{{
		Signer: &attestation.PointerSigner{
			Identity: fingerprintOf(t, keyPath), Issuer: attestation.KeySignerIssuer, RekorLogIndex: &idx,
		},
	}}}}
	stepSignatureCheck(t.Context(), r, &MaterializedBundle{BundleDir: summaryDirOf(t, dir)}, opts, sp)
	if step := signatureStep(t, r); step.Status != StepPassed {
		t.Errorf("step 2 = %s %q, want passed", step.Status, step.Detail)
	}
}

// An operator abort while a provider was being resolved reaches no verdict, so
// it must classify as canceled, not as the provider's transient failure.
func TestPolicyKeySignedKMSResolutionCanceled(t *testing.T) {
	kp := sigverifytest.NewKeypair(t)
	dir, _ := buildKeySignedBundle(t, kp)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	swapKMSResolution(t, func(context.Context, string, bundleattest.TrustedRootSource) (bundleattest.VerificationIdentity, error) {
		cancel()
		return nil, errors.New(errors.ErrCodeUnavailable, "kms provider did not start")
	})

	res, err := Verify(ctx, VerifyOptions{
		Input:  summaryDirOf(t, dir),
		Policy: readPolicy(t, keyPolicyDoc("ignore", "kms: "+testKMSURI)),
	})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.Exit != ExitIncomplete {
		t.Errorf("Exit = %d, want %d; steps = %+v", res.Exit, ExitIncomplete, res.Steps)
	}
	if res.FailureCause == nil || res.FailureCause.Class != CauseCanceled {
		t.Errorf("FailureCause = %+v, want class %q", res.FailureCause, CauseCanceled)
	}
}

// When no signer verifies, the first signer's resolution error is the one
// reported.
func TestPolicyKeySignedKMSFirstResolutionError(t *testing.T) {
	kp := sigverifytest.NewKeypair(t)
	dir, _ := buildKeySignedBundle(t, kp)
	const otherKMSURI = "gcpkms://projects/p/locations/l/keyRings/r/cryptoKeys/k"
	swapKMSResolution(t, func(_ context.Context, uri string, _ bundleattest.TrustedRootSource) (bundleattest.VerificationIdentity, error) {
		return nil, errors.New(errors.ErrCodeUnavailable, "provider for "+uri+" did not start")
	})

	res, err := Verify(t.Context(), VerifyOptions{
		Input:  summaryDirOf(t, dir),
		Policy: readPolicy(t, keyPolicyDoc("ignore", "kms: "+testKMSURI, "kms: "+otherKMSURI)),
	})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.FailureCause == nil || res.FailureCause.Class != CauseTransient {
		t.Fatalf("FailureCause = %+v, want class %q", res.FailureCause, CauseTransient)
	}
	if detail := res.FailureCause.Detail; !strings.Contains(detail, "provider for "+testKMSURI) ||
		strings.Contains(detail, otherKMSURI) {

		t.Errorf("FailureCause.Detail = %q, want the error for %s only", detail, testKMSURI)
	}
	if len(res.Trust.Warnings) != 2 {
		t.Errorf("Warnings = %q, want one per signer", res.Trust.Warnings)
	}
}
