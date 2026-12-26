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

package sigverifytest_test

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/sigstore/sigstore-go/pkg/verify"

	bundleattest "aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/trustpolicy/sigverify"
	"aicr.run/pkg/trustpolicy/sigverify/sigverifytest"
)

const (
	testIdentity = "https://github.com/example/repo/.github/workflows/release.yaml@refs/heads/main"
	testIssuer   = "https://token.actions.githubusercontent.com"
	testRepo     = "https://github.com/example/repo"
)

func statement() (payload, digest []byte) {
	sum := sha256.Sum256([]byte("sigverifytest artifact"))
	return []byte(`{"_type":"https://in-toto.io/Statement/v1",` +
		`"subject":[{"name":"artifact","digest":{"sha256":"` + hex.EncodeToString(sum[:]) + `"}}],` +
		`"predicateType":"https://aicr.run/sigverifytest/v1","predicate":{}}`), sum[:]
}

// verifyWith parses data and verifies it with sigstore-go under tm, tlog and
// opt.
func verifyWith(t *testing.T, data, digest []byte, tm bundleattest.TrustedRootSource,
	tlog bundleattest.VerifyTransparencyPolicy, opt verify.PolicyOption) (*verify.VerificationResult, error) {

	t.Helper()
	b, err := sigverify.ParseBundle(data)
	if err != nil {
		t.Fatalf("ParseBundle: %v", err)
	}
	material, err := tm(t.Context())
	if err != nil {
		t.Fatalf("trusted material: %v", err)
	}
	v, err := verify.NewVerifier(material, tlog.VerifierOptions()...)
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}
	return v.Verify(b, verify.NewPolicy(verify.WithArtifactDigest("sha256", digest), opt))
}

func TestKeylessSign(t *testing.T) {
	ks := sigverifytest.NewKeyless(t)
	payload, digest := statement()
	data := ks.Sign(t, payload, testIdentity, testIssuer, testRepo)

	res, err := verifyWith(t, data, digest, ks.TrustedRoot(), bundleattest.NewRequireTLogPolicy(),
		verify.WithoutIdentitiesUnsafe())
	if err != nil {
		t.Fatalf("Verify under the signing root: %v", err)
	}
	cert := res.Signature.Certificate
	if cert.SubjectAlternativeName != testIdentity || cert.Issuer != testIssuer || cert.SourceRepositoryURI != testRepo {
		t.Errorf("certificate = %s (issuer %s, repository %s), want %s (issuer %s, repository %s)",
			cert.SubjectAlternativeName, cert.Issuer, cert.SourceRepositoryURI, testIdentity, testIssuer, testRepo)
	}

	noRepo := ks.Sign(t, payload, testIdentity, testIssuer, "")
	res, err = verifyWith(t, noRepo, digest, ks.TrustedRoot(), bundleattest.NewRequireTLogPolicy(),
		verify.WithoutIdentitiesUnsafe())
	if err != nil {
		t.Fatalf("Verify without a source repository: %v", err)
	}
	if repo := res.Signature.Certificate.SourceRepositoryURI; repo != "" {
		t.Errorf("source repository = %q, want none", repo)
	}

	other := sigverifytest.NewKeyless(t)
	if _, err := verifyWith(t, data, digest, ks.WithFulcio(other).TrustedRoot(), bundleattest.NewRequireTLogPolicy(),
		verify.WithoutIdentitiesUnsafe()); err == nil {
		t.Error("Verify under another Fulcio CA succeeded, want a certificate failure")
	}
}

func TestSignWithKey(t *testing.T) {
	kp := sigverifytest.NewKeypair(t)
	payload, digest := statement()

	id, err := bundleattest.NewKeyVerificationIdentity(t.Context(), sigverifytest.WritePublicKeyPEM(t, kp),
		sigverifytest.NewKeyless(t).TrustedRoot())
	if err != nil {
		t.Fatalf("NewKeyVerificationIdentity: %v", err)
	}
	want, err := bundleattest.PublicKeyFingerprint(kp.GetPublicKey())
	if err != nil {
		t.Fatalf("PublicKeyFingerprint: %v", err)
	}
	if got, fpErr := sigverify.KeyFingerprint(id); fpErr != nil || got != want {
		t.Errorf("written key fingerprint = %q, %v, want %q", got, fpErr, want)
	}

	signed := sigverifytest.SignAttestationWithKey(t, payload, kp)
	if signed.KeyFingerprint != want {
		t.Errorf("KeyFingerprint = %q, want %q", signed.KeyFingerprint, want)
	}
	if _, err := verifyWith(t, sigverifytest.SignWithKey(t, payload, kp), digest, id.TrustedMaterial,
		bundleattest.NewNoTLogVerifyPolicy(), id.PolicyOption()); err != nil {
		t.Errorf("Verify a key-signed bundle: %v", err)
	}
}
