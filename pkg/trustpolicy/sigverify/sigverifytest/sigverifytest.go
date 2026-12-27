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

// Package sigverifytest signs test payloads offline, keylessly against an
// in-memory Sigstore or with an in-memory key, for tests of signature
// verification. It imports testing, so only _test.go files may import it.
package sigverifytest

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
	"testing"
	"time"

	"github.com/secure-systems-lab/go-securesystemslib/dsse"
	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	protodsse "github.com/sigstore/protobuf-specs/gen/pb-go/dsse"
	protorekor "github.com/sigstore/protobuf-specs/gen/pb-go/rekor/v1"
	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/sign"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/tlog"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	bundleattest "aicr.run/pkg/bundler/attestation"
)

const (
	keylessBundleMediaType = "application/vnd.dev.sigstore.bundle.v0.3+json"
	inTotoPayloadType      = "application/vnd.in-toto+json"
)

// Keyless is an in-memory Rekor and timestamp authority, the VirtualSigstore,
// with a test Fulcio CA beside it. The VirtualSigstore's own CA cannot add
// Fulcio extensions to the certificates it issues, so the test CA issues
// every leaf.
type Keyless struct {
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

// NewKeyless returns an in-memory Fulcio, Rekor and timestamp authority,
// which signs keyless test bundles and is their trust root.
func NewKeyless(t *testing.T) *Keyless {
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
	return &Keyless{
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

// TrustedRoot returns vs as a trust root.
func (vs *Keyless) TrustedRoot() bundleattest.TrustedRootSource {
	return func(context.Context) (root.TrustedMaterial, error) {
		return root.TrustedMaterialCollection{vs.VirtualSigstore, vs.fulcio}, nil
	}
}

// WithFulcio returns vs's log and timestamp authority with other's Fulcio CA,
// a trust root that fails only the certificate chain of vs's bundles.
func (vs *Keyless) WithFulcio(other *Keyless) *Keyless {
	return &Keyless{VirtualSigstore: vs.VirtualSigstore, fulcio: other.fulcio}
}

// Sign signs payload, an in-toto statement, keylessly with a leaf
// certificate for identity, issuer and sourceRepo, a Rekor entry with an
// inclusion proof and promise, and an RFC 3161 timestamp, all from vs. An
// empty sourceRepo omits the Source Repository URI extension. Returns the
// protojson Sigstore bundle.
func (vs *Keyless) Sign(t *testing.T, payload []byte, identity, issuer, sourceRepo string) []byte {
	t.Helper()
	leaf, key := vs.issueLeaf(t, identity, issuer, sourceRepo)
	digest := sha256.Sum256(dsse.PAE(inTotoPayloadType, payload))
	sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatalf("sign statement: %v", err)
	}
	env := &dsse.Envelope{
		PayloadType: inTotoPayloadType,
		Payload:     base64.StdEncoding.EncodeToString(payload),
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
	return data
}

// issueLeaf returns a leaf certificate for identity, issuer and
// sourceRepository, and its key. It is valid from a minute ago for ten
// minutes.
func (vs *Keyless) issueLeaf(t *testing.T, identity, issuer, sourceRepository string) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	san, err := url.Parse(identity)
	if err != nil || san.Scheme == "" {
		t.Fatalf("identity %q is not a URI: %v", identity, err)
	}
	extensions := []pkix.Extension{derStringExtension(t, certificate.OIDIssuerV2, issuer)}
	if sourceRepository != "" {
		extensions = append(extensions, derStringExtension(t, certificate.OIDSourceRepositoryURI, sourceRepository))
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

// keylessProtoBundle assembles a v0.3 Sigstore bundle. The tlog entry carries
// neither the kind and version a bundle needs nor its inclusion promise, so
// both are restored here, the promise signed by vs as Rekor.
func keylessProtoBundle(
	t *testing.T,
	vs *Keyless,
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

// localKeyIdentity signs with an in-memory key and no certificate, the same
// shape a KMS key signature takes, so a key-signed bundle can be produced
// offline.
type localKeyIdentity struct{ kp *sign.EphemeralKeypair }

func (l localKeyIdentity) Keypair(context.Context) (sign.Keypair, error) { return l.kp, nil }

func (localKeyIdentity) CertProvider() (sign.CertificateProvider, *sign.CertificateProviderOptions) {
	return nil, nil
}

func (localKeyIdentity) FallbackIdentity() string { return "awskms:///alias/test-evidence" }

// NewKeypair returns an in-memory signing key.
func NewKeypair(t *testing.T) *sign.EphemeralKeypair {
	t.Helper()
	kp, err := sign.NewEphemeralKeypair(nil)
	if err != nil {
		t.Fatalf("NewEphemeralKeypair: %v", err)
	}
	return kp
}

// WritePublicKeyPEM writes kp's public key to a PEM file and returns its path.
func WritePublicKeyPEM(t *testing.T, kp *sign.EphemeralKeypair) string {
	t.Helper()
	pemStr, err := kp.GetPublicKeyPem()
	if err != nil {
		t.Fatalf("GetPublicKeyPem: %v", err)
	}
	path := filepath.Join(t.TempDir(), "evidence-signer.pub")
	if err := os.WriteFile(path, []byte(pemStr), 0o600); err != nil {
		t.Fatalf("write public key: %v", err)
	}
	return path
}

// SignAttestationWithKey signs payload, an in-toto statement, with kp and no
// transparency-log entry, the shape `--signing-key --tlog-upload=false`
// produces.
func SignAttestationWithKey(t *testing.T, payload []byte, kp *sign.EphemeralKeypair) *bundleattest.SignedAttestation {
	t.Helper()
	signed, err := bundleattest.SignStatementWith(t.Context(), payload, localKeyIdentity{kp: kp}, bundleattest.NewNoTLogPolicy())
	if err != nil {
		t.Fatalf("SignStatementWith: %v", err)
	}
	return signed
}

// SignWithKey is SignAttestationWithKey's protojson Sigstore bundle.
func SignWithKey(t *testing.T, payload []byte, kp *sign.EphemeralKeypair) []byte {
	t.Helper()
	return SignAttestationWithKey(t, payload, kp).BundleJSON
}
