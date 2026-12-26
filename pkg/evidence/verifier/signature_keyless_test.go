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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/secure-systems-lab/go-securesystemslib/dsse"
	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	protodsse "github.com/sigstore/protobuf-specs/gen/pb-go/dsse"
	protorekor "github.com/sigstore/protobuf-specs/gen/pb-go/rekor/v1"
	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/tlog"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	bundleattest "aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/trustpolicy"
)

const (
	keylessBundleMediaType = "application/vnd.dev.sigstore.bundle.v0.3+json"
	inTotoPayloadType      = "application/vnd.in-toto+json"
	aicrRepository         = "https://github.com/NVIDIA/aicr"
	forkRepository         = "https://github.com/example/fork"
)

// virtualSigstore is an in-memory Rekor and timestamp authority, the
// VirtualSigstore, with a test Fulcio CA beside it. The VirtualSigstore's own
// CA cannot add Fulcio extensions to the certificates it issues, so the test
// CA issues every leaf.
type virtualSigstore struct {
	*ca.VirtualSigstore
	fulcio *testFulcio
}

// testFulcio is a Fulcio certificate authority: an ECDSA P-256 root and
// intermediate.
type testFulcio struct {
	root.BaseTrustedMaterial
	authority       *root.FulcioCertificateAuthority
	intermediateKey *ecdsa.PrivateKey
}

func (f *testFulcio) FulcioCertificateAuthorities() []root.CertificateAuthority {
	return []root.CertificateAuthority{f.authority}
}

// keylessCert is what the leaf certificate of a keyless test bundle says.
type keylessCert struct {
	identity string
	issuer   string
	// sourceRepository is the Source Repository URI extension; empty omits it.
	sourceRepository string
}

// firstPartyCert is the certificate of a run of the uat-aws workflow in
// NVIDIA/aicr.
func firstPartyCert() keylessCert {
	return keylessCert{identity: firstPartySAN, issuer: trustpolicy.FirstPartyIssuer, sourceRepository: aicrRepository}
}

// newVirtualSigstore returns an in-memory Fulcio, Rekor and timestamp
// authority, which signs keyless test bundles and is their trust root.
func newVirtualSigstore(t *testing.T) *virtualSigstore {
	t.Helper()
	vs, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatalf("NewVirtualSigstore: %v", err)
	}
	rootCert, rootKey, err := ca.GenerateRootCa()
	if err != nil {
		t.Fatalf("GenerateRootCa: %v", err)
	}
	intermediate, intermediateKey, err := ca.GenerateFulcioIntermediate(rootCert, rootKey)
	if err != nil {
		t.Fatalf("GenerateFulcioIntermediate: %v", err)
	}
	return &virtualSigstore{
		VirtualSigstore: vs,
		fulcio: &testFulcio{
			authority: &root.FulcioCertificateAuthority{
				Root:                rootCert,
				Intermediates:       []*x509.Certificate{intermediate},
				ValidityPeriodStart: time.Now().Add(-5 * time.Hour),
				ValidityPeriodEnd:   time.Now().Add(time.Hour),
				URI:                 "https://fulcio.test",
			},
			intermediateKey: intermediateKey,
		},
	}
}

// virtualRoot returns vs as the trust root a VerifyOptions.trustedRoot takes.
func virtualRoot(vs *virtualSigstore) bundleattest.TrustedRootSource {
	return func(context.Context) (root.TrustedMaterial, error) {
		return root.TrustedMaterialCollection{vs.VirtualSigstore, vs.fulcio}, nil
	}
}

// issueLeaf returns a leaf certificate for cert, and its key. It is valid from
// a minute ago for ten minutes.
func (vs *virtualSigstore) issueLeaf(t *testing.T, cert keylessCert) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	san, err := url.Parse(cert.identity)
	if err != nil || san.Scheme == "" {
		t.Fatalf("identity %q is not a URI: %v", cert.identity, err)
	}
	extensions := []pkix.Extension{derStringExtension(t, certificate.OIDIssuerV2, cert.issuer)}
	if cert.sourceRepository != "" {
		extensions = append(extensions, derStringExtension(t, certificate.OIDSourceRepositoryURI, cert.sourceRepository))
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate leaf key: %v", err)
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber:    big.NewInt(now.UnixNano()),
		URIs:            []*url.URL{san},
		NotBefore:       now.Add(-time.Minute),
		NotAfter:        now.Add(10 * time.Minute),
		KeyUsage:        x509.KeyUsageDigitalSignature,
		ExtKeyUsage:     []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		ExtraExtensions: extensions,
	}
	intermediate := vs.fulcio.authority.Intermediates[0]
	der, err := x509.CreateCertificate(rand.Reader, template, intermediate, &key.PublicKey, vs.fulcio.intermediateKey)
	if err != nil {
		t.Fatalf("issue leaf certificate: %v", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse leaf certificate: %v", err)
	}
	return leaf, key
}

// derStringExtension encodes value as the DER UTF8String Fulcio writes.
func derStringExtension(t *testing.T, id asn1.ObjectIdentifier, value string) pkix.Extension {
	t.Helper()
	der, err := asn1.MarshalWithParams(value, "utf8")
	if err != nil {
		t.Fatalf("encode extension %s: %v", id, err)
	}
	return pkix.Extension{Id: id, Value: der}
}

// buildKeylessSignedBundle builds an evidence bundle and signs its statement
// keylessly with a leaf certificate for cert, a Rekor entry with an inclusion
// proof and promise, and an RFC 3161 timestamp, all from vs. Returns the
// bundle root, as buildKeySignedBundle does.
func buildKeylessSignedBundle(t *testing.T, vs *virtualSigstore, cert keylessCert) string {
	t.Helper()
	dir := buildTestBundle(t)
	summary := summaryDirOf(t, dir)
	stmt, err := os.ReadFile(filepath.Join(summary, attestation.StatementFilename))
	if err != nil {
		t.Fatalf("read statement: %v", err)
	}

	leaf, key := vs.issueLeaf(t, cert)
	digest := sha256.Sum256(dsse.PAE(inTotoPayloadType, stmt))
	sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatalf("sign statement: %v", err)
	}
	env := &dsse.Envelope{
		PayloadType: inTotoPayloadType,
		Payload:     base64.StdEncoding.EncodeToString(stmt),
		Signatures:  []dsse.Signature{{Sig: base64.StdEncoding.EncodeToString(sig)}},
	}
	// Integrated inside the leaf's validity window.
	entry, err := vs.GenerateTlogEntry(leaf, env, sig, time.Now().Add(5*time.Minute).Unix(), true)
	if err != nil {
		t.Fatalf("GenerateTlogEntry: %v", err)
	}
	stamp, err := vs.TimestampResponse(sig)
	if err != nil {
		t.Fatalf("TimestampResponse: %v", err)
	}

	data, err := protojson.Marshal(keylessProtoBundle(t, vs, leaf, env, entry, stamp))
	if err != nil {
		t.Fatalf("marshal sigstore bundle: %v", err)
	}
	if err := os.WriteFile(filepath.Join(summary, attestation.AttestationFilename), data, 0o600); err != nil {
		t.Fatalf("write signed attestation: %v", err)
	}
	return dir
}

// keylessProtoBundle assembles a v0.3 Sigstore bundle. The tlog entry carries
// neither the kind and version a bundle needs nor its inclusion promise, so
// both are restored here, the promise signed by vs as Rekor.
func keylessProtoBundle(
	t *testing.T,
	vs *virtualSigstore,
	leaf *x509.Certificate,
	env *dsse.Envelope,
	entry *tlog.Entry,
	stamp []byte,
) *protobundle.Bundle {

	t.Helper()
	payload, err := base64.StdEncoding.DecodeString(env.Payload)
	if err != nil {
		t.Fatalf("decode DSSE payload: %v", err)
	}
	signatures := make([]*protodsse.Signature, 0, len(env.Signatures))
	for _, s := range env.Signatures {
		sig, decErr := base64.StdEncoding.DecodeString(s.Sig)
		if decErr != nil {
			t.Fatalf("decode DSSE signature: %v", decErr)
		}
		signatures = append(signatures, &protodsse.Signature{Sig: sig, Keyid: s.KeyID})
	}

	tle, ok := proto.Clone(entry.TransparencyLogEntry()).(*protorekor.TransparencyLogEntry)
	if !ok {
		t.Fatal("tlog entry clone is not a TransparencyLogEntry")
	}
	var kind struct {
		Kind       string `json:"kind"`
		APIVersion string `json:"apiVersion"`
	}
	if err = json.Unmarshal(tle.GetCanonicalizedBody(), &kind); err != nil {
		t.Fatalf("decode tlog entry body: %v", err)
	}
	tle.KindVersion = &protorekor.KindVersion{Kind: kind.Kind, Version: kind.APIVersion}
	set, err := vs.RekorSignPayload(tlog.RekorPayload{
		Body:           base64.StdEncoding.EncodeToString(tle.GetCanonicalizedBody()),
		IntegratedTime: tle.GetIntegratedTime(),
		LogIndex:       tle.GetLogIndex(),
		LogID:          hex.EncodeToString(tle.GetLogId().GetKeyId()),
	})
	if err != nil {
		t.Fatalf("sign inclusion promise: %v", err)
	}
	tle.InclusionPromise = &protorekor.InclusionPromise{SignedEntryTimestamp: set}

	return &protobundle.Bundle{
		MediaType: keylessBundleMediaType,
		VerificationMaterial: &protobundle.VerificationMaterial{
			Content: &protobundle.VerificationMaterial_Certificate{
				Certificate: &protocommon.X509Certificate{RawBytes: leaf.Raw},
			},
			TlogEntries: []*protorekor.TransparencyLogEntry{tle},
			TimestampVerificationData: &protobundle.TimestampVerificationData{
				Rfc3161Timestamps: []*protocommon.RFC3161SignedTimestamp{{SignedTimestamp: stamp}},
			},
		},
		Content: &protobundle.Bundle_DsseEnvelope{DsseEnvelope: &protodsse.Envelope{
			Payload:     payload,
			PayloadType: env.PayloadType,
			Signatures:  signatures,
		}},
	}
}

func TestKeylessFixtureUnderFlags(t *testing.T) {
	const identity = "https://github.com/example/v/.github/workflows/uat.yaml@refs/heads/main"
	vs := newVirtualSigstore(t)
	// The flags pin the issuer and identity only, so the source repository
	// does not matter to them.
	input := summaryDirOf(t, buildKeylessSignedBundle(t, vs,
		keylessCert{identity: identity, issuer: trustpolicy.FirstPartyIssuer, sourceRepository: forkRepository}))

	tests := []struct {
		name      string
		issuer    string
		identity  string
		wantExit  int
		wantClass string
		wantTrust *TrustResult
	}{
		{
			name:     "pins that admit the signer from any source repository",
			issuer:   trustpolicy.FirstPartyIssuer,
			identity: `^https://github\.com/example/v/\.github/workflows/uat\.yaml@refs/heads/main$`,
			wantExit: ExitValidPassed,
			wantTrust: &TrustResult{Source: "flags", Catalog: "any catalog",
				Signer: "flags: keyless issuer " + trustpolicy.FirstPartyIssuer +
					`, identity ^https://github\.com/example/v/\.github/workflows/uat\.yaml@refs/heads/main$`,
				Class: "community"},
		},
		{
			name:      "an identity regexp that excludes the signer",
			identity:  `^https://github\.com/other/.*$`,
			wantExit:  ExitInvalid,
			wantClass: CauseSignature,
			wantTrust: &TrustResult{Source: "flags", Catalog: "any catalog"},
		},
		{
			name:     "no pins",
			wantExit: ExitValidPassed,
			wantTrust: &TrustResult{Source: "none", Catalog: "any catalog",
				Signer: "any keyless identity", Class: "community",
				Warnings: []string{warnNoSignerPinned}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := Verify(t.Context(), VerifyOptions{
				Input:                  input,
				ExpectedIssuer:         tt.issuer,
				ExpectedIdentityRegexp: tt.identity,
				trustedRoot:            virtualRoot(vs),
			})
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if res.Exit != tt.wantExit {
				t.Fatalf("Exit = %d, want %d; steps = %+v", res.Exit, tt.wantExit, res.Steps)
			}
			if tt.wantClass != "" && (res.FailureCause == nil || res.FailureCause.Class != tt.wantClass) {
				t.Errorf("FailureCause = %+v, want class %q", res.FailureCause, tt.wantClass)
			}
			if tt.wantExit == ExitValidPassed {
				if res.Signer == nil || res.Signer.Identity != identity || res.Signer.Issuer != trustpolicy.FirstPartyIssuer {
					t.Errorf("Signer = %+v, want %s (issuer %s)", res.Signer, identity, trustpolicy.FirstPartyIssuer)
				}
			}
			if !reflect.DeepEqual(res.Trust, tt.wantTrust) {
				t.Errorf("Trust = %+v, want %+v", res.Trust, tt.wantTrust)
			}
		})
	}
}
