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

package sigverify_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	stderrors "errors"
	"slices"
	"strings"
	"testing"

	"github.com/sigstore/sigstore-go/pkg/bundle"

	bundleattest "aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/trustpolicy"
	"aicr.run/pkg/trustpolicy/sigverify"
	"aicr.run/pkg/trustpolicy/sigverify/sigverifytest"
)

const (
	testIssuer   = "https://token.actions.githubusercontent.com"
	testIdentity = "https://github.com/partner/catalog/.github/workflows/release.yaml@refs/tags/v1.0.0"
	testRepo     = "https://github.com/partner/catalog"
	testKMSURI   = "awskms:///alias/partner-catalog"
	testRule     = "partner-x (oci ghcr.io/partner/catalogs/)"
	testPolicy   = "sigverify-test"

	keylessSigner = `keyless:
              issuer: https://token.actions.githubusercontent.com
              identity: ^https://github\.com/partner/catalog/\.github/workflows/release\.yaml@refs/tags/v.+$`
	otherKeylessSigner = `keyless:
              issuer: https://token.actions.githubusercontent.com
              identity: ^https://github\.com/other/catalog/\.github/workflows/release\.yaml@refs/tags/v.+$`
)

// statement returns a minimal in-toto statement whose subject is a fixed
// digest, and that digest.
func statement() (payload, digest []byte) {
	sum := sha256.Sum256([]byte("sigverify test artifact"))
	return []byte(`{"_type":"https://in-toto.io/Statement/v1",` +
		`"subject":[{"name":"artifact","digest":{"sha256":"` + hex.EncodeToString(sum[:]) + `"}}],` +
		`"predicateType":"https://aicr.run/sigverify-test/v1","predicate":{}}`), sum[:]
}

func keySigner(path string) string { return "key: {publicKey: " + path + "}" }

// signers reads a policy whose one oci catalog rule lists signers, each as
// partner, and returns that rule's Signers.
func signers(t *testing.T, tlog trustpolicy.TransparencyLog, list ...string) sigverify.Signers {
	t.Helper()
	doc := `kind: EvidenceTrustPolicy
apiVersion: aicr.run/v1beta1
metadata: {name: ` + testPolicy + `}
spec:
  catalogs:
    - match: {name: partner-x, source: oci, repository: ghcr.io/partner/catalogs/}
      catalog:
        transparencyLog: ` + string(tlog) + `
        signers:
`
	for _, s := range list {
		doc += "          - class: partner\n            " + s + "\n"
	}
	p, err := trustpolicy.Read(t.Context(), "policy.yaml", strings.NewReader(doc), t.TempDir())
	if err != nil {
		t.Fatalf("trustpolicy.Read: %v", err)
	}
	rule := &p.Spec.Catalogs[0]
	return sigverify.Signers{
		List:            rule.Catalog.Signers,
		TransparencyLog: rule.Catalog.TransparencyLog,
		Field:           "catalog.signers",
		Subject:         "catalog",
		Rule:            rule.String(),
		Policy:          p.Metadata.Name,
	}
}

func parse(t *testing.T, data []byte) *bundle.Bundle {
	t.Helper()
	b, err := sigverify.ParseBundle(data)
	if err != nil {
		t.Fatalf("ParseBundle: %v", err)
	}
	return b
}

func wantRefusal(t *testing.T, err error, parts ...string) *sigverify.Refusal {
	t.Helper()
	var r *sigverify.Refusal
	if !stderrors.As(err, &r) {
		t.Fatalf("error = %v, want a *Refusal", err)
	}
	for _, part := range parts {
		if !strings.Contains(r.Msg+"\n"+r.Hint, part) {
			t.Errorf("refusal %q (hint %q) does not contain %q", r.Msg, r.Hint, part)
		}
	}
	return r
}

func TestVerifyKeyless(t *testing.T) {
	ks := sigverifytest.NewKeyless(t)
	payload, digest := statement()
	signed := parse(t, ks.Sign(t, payload, testIdentity, testIssuer, testRepo))
	otherKey := sigverifytest.WritePublicKeyPEM(t, sigverifytest.NewKeypair(t))

	t.Run("match records the label and class", func(t *testing.T) {
		s := signers(t, trustpolicy.TransparencyLogRequired, otherKeylessSigner, keylessSigner)
		m, warnings, err := sigverify.Verify(t.Context(), signed, digest, s, ks.TrustedRoot())
		if err != nil {
			t.Fatalf("Verify: %v", err)
		}
		wantLabel := "signers[1] " + s.List[1].Describe()
		if m.Label != wantLabel || m.Class != trustpolicy.ClassPartner {
			t.Errorf("Match = %q %q, want %q %q", m.Label, m.Class, wantLabel, trustpolicy.ClassPartner)
		}
		if m.Identity != testIdentity || m.Issuer != testIssuer {
			t.Errorf("Match signer = %s (issuer %s), want %s (issuer %s)", m.Identity, m.Issuer, testIdentity, testIssuer)
		}
		if len(warnings) != 0 {
			t.Errorf("warnings = %q, want none", warnings)
		}
	})

	t.Run("no match names the field, rule and policy", func(t *testing.T) {
		_, _, err := sigverify.Verify(t.Context(), signed, digest,
			signers(t, trustpolicy.TransparencyLogRequired, otherKeylessSigner), ks.TrustedRoot())
		r := wantRefusal(t, err, "matches no signer rule", testIdentity, "source repository "+testRepo,
			"catalog.signers", "catalog rule "+testRule, "evidence trust policy "+testPolicy,
			"check that the catalog came from the expected signer")
		if r.Error() != r.Msg {
			t.Errorf("Error() = %q, want the message %q", r.Error(), r.Msg)
		}
	})

	t.Run("key-only list refuses the signing mode", func(t *testing.T) {
		_, _, err := sigverify.Verify(t.Context(), signed, digest,
			signers(t, trustpolicy.TransparencyLogRequired, keySigner(otherKey)), ks.TrustedRoot())
		wantRefusal(t, err, "lists no keyless or firstParty signer", "catalog.signers", testRule)
	})

	t.Run("another trust root is a signature failure", func(t *testing.T) {
		other := sigverifytest.NewKeyless(t)
		_, _, err := sigverify.Verify(t.Context(), signed, digest,
			signers(t, trustpolicy.TransparencyLogRequired, keylessSigner), ks.WithFulcio(other).TrustedRoot())
		if stderrors.As(err, new(*sigverify.Refusal)) {
			t.Fatalf("error = %v, want a signature failure, not a refusal", err)
		}
		errorstest.WantReportedCode(t, err, errors.ErrCodeUnauthorized)
	})
}

func TestVerifyKey(t *testing.T) {
	kp := sigverifytest.NewKeypair(t)
	keyPath := sigverifytest.WritePublicKeyPEM(t, kp)
	otherKey := sigverifytest.WritePublicKeyPEM(t, sigverifytest.NewKeypair(t))
	payload, digest := statement()
	signed := parse(t, sigverifytest.SignWithKey(t, payload, kp))
	// An in-memory root keeps the key path off the public-good root cache.
	root := sigverifytest.NewKeyless(t).TrustedRoot()
	fingerprint, err := bundleattest.PublicKeyFingerprint(kp.GetPublicKey())
	if err != nil {
		t.Fatalf("PublicKeyFingerprint: %v", err)
	}

	t.Run("a key signer verifies", func(t *testing.T) {
		s := signers(t, trustpolicy.TransparencyLogIgnore, keySigner(otherKey), keySigner(keyPath))
		m, warnings, err := sigverify.Verify(t.Context(), signed, digest, s, root)
		if err != nil {
			t.Fatalf("Verify: %v", err)
		}
		want := sigverify.Match{Label: "signers[1] partner: key " + keyPath, Class: trustpolicy.ClassPartner,
			Identity: fingerprint, Issuer: sigverify.KeySignerIssuer}
		if *m != want {
			t.Errorf("Match = %+v, want %+v", *m, want)
		}
		if len(warnings) != 0 {
			t.Errorf("warnings = %q, want none", warnings)
		}
	})

	t.Run("no listed key verifies", func(t *testing.T) {
		_, _, err := sigverify.Verify(t.Context(), signed, digest,
			signers(t, trustpolicy.TransparencyLogIgnore, keySigner(otherKey)), root)
		errorstest.WantError(t, err, errors.ErrCodeUnauthorized, "may be missing from catalog.signers of catalog rule "+testRule)
	})

	t.Run("a required transparency log fails a bundle without an entry", func(t *testing.T) {
		_, _, err := sigverify.Verify(t.Context(), signed, digest,
			signers(t, trustpolicy.TransparencyLogRequired, keySigner(keyPath)), root)
		errorstest.WantError(t, err, errors.ErrCodeUnauthorized, "no key signer in the policy verifies this bundle")
	})

	t.Run("keyless-only list refuses the signing mode", func(t *testing.T) {
		_, _, err := sigverify.Verify(t.Context(), signed, digest,
			signers(t, trustpolicy.TransparencyLogRequired, keylessSigner), root)
		wantRefusal(t, err, "lists no key or kms signer", "catalog.signers", testRule)
	})
}

// swapKMSResolution replaces the KMS seam, so callers must not be parallel.
func swapKMSResolution(t *testing.T, fn func(context.Context, string, bundleattest.TrustedRootSource) (bundleattest.VerificationIdentity, error)) {
	t.Helper()
	orig := sigverify.ResolveKMSIdentity
	sigverify.ResolveKMSIdentity = fn
	t.Cleanup(func() { sigverify.ResolveKMSIdentity = orig })
}

func TestVerifyKMSResolution(t *testing.T) {
	kp := sigverifytest.NewKeypair(t)
	keyPath := sigverifytest.WritePublicKeyPEM(t, kp)
	payload, digest := statement()
	signed := parse(t, sigverifytest.SignWithKey(t, payload, kp))
	root := sigverifytest.NewKeyless(t).TrustedRoot()
	unresolved := "signers[0] partner: kms " + testKMSURI + " could not be resolved"

	tests := []struct {
		name         string
		signers      []string
		cancel       bool
		wantLabel    string
		wantCode     errors.ErrorCode
		wantWarnings []string
	}{
		{
			name:         "unresolved then a PEM key verifies",
			signers:      []string{"kms: " + testKMSURI, keySigner(keyPath)},
			wantLabel:    "signers[1] partner: key " + keyPath,
			wantWarnings: []string{unresolved},
		},
		{
			name:         "unresolved only returns the resolution error",
			signers:      []string{"kms: " + testKMSURI},
			wantCode:     errors.ErrCodeUnavailable,
			wantWarnings: []string{unresolved},
		},
		{
			name:         "canceled during resolution",
			signers:      []string{"kms: " + testKMSURI},
			cancel:       true,
			wantCode:     errors.ErrCodeCanceled,
			wantWarnings: []string{unresolved},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			swapKMSResolution(t, func(_ context.Context, uri string, _ bundleattest.TrustedRootSource) (bundleattest.VerificationIdentity, error) {
				calls++
				if uri != testKMSURI {
					t.Errorf("resolved %q, want %q", uri, testKMSURI)
				}
				if tt.cancel {
					cancel()
				}
				return nil, errors.New(errors.ErrCodeUnavailable, "kms provider did not start")
			})
			m, warnings, err := sigverify.Verify(ctx, signed, digest,
				signers(t, trustpolicy.TransparencyLogIgnore, tt.signers...), root)
			if calls != 1 {
				t.Errorf("ResolveKMSIdentity calls = %d, want 1", calls)
			}
			if !slices.Equal(warnings, tt.wantWarnings) {
				t.Errorf("warnings = %q, want %q", warnings, tt.wantWarnings)
			}
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				return
			}
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if m.Label != tt.wantLabel {
				t.Errorf("Label = %q, want %q", m.Label, tt.wantLabel)
			}
		})
	}
}

func TestVerifyNilBundle(t *testing.T) {
	_, digest := statement()
	_, _, err := sigverify.Verify(t.Context(), nil, digest, sigverify.Signers{}, nil)
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
}

func TestParseBundle(t *testing.T) {
	kp := sigverifytest.NewKeypair(t)
	payload, _ := statement()
	tests := []struct {
		name    string
		data    []byte
		wantErr bool
	}{
		{name: "signed bundle", data: sigverifytest.SignWithKey(t, payload, kp)},
		{name: "garbage", data: []byte("not a bundle"), wantErr: true},
		{name: "JSON that is no bundle", data: []byte(`{}`), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, err := sigverify.ParseBundle(tt.data)
			if tt.wantErr {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				return
			}
			if err != nil || b == nil {
				t.Fatalf("ParseBundle = %v, %v, want a bundle", b, err)
			}
		})
	}
}
