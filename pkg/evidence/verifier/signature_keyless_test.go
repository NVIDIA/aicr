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
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protocommon "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	protodsse "github.com/sigstore/protobuf-specs/gen/pb-go/dsse"
	protorekor "github.com/sigstore/protobuf-specs/gen/pb-go/rekor/v1"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/testing/ca"
	"github.com/sigstore/sigstore-go/pkg/tlog"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	bundleattest "aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/trustpolicy"
)

const keylessBundleMediaType = "application/vnd.dev.sigstore.bundle.v0.3+json"

// newVirtualSigstore returns an in-memory Fulcio, Rekor and timestamp
// authority, which signs keyless test bundles and is their trust root.
func newVirtualSigstore(t *testing.T) *ca.VirtualSigstore {
	t.Helper()
	vs, err := ca.NewVirtualSigstore()
	if err != nil {
		t.Fatalf("NewVirtualSigstore: %v", err)
	}
	return vs
}

// virtualRoot returns vs as the trust root a VerifyOptions.trustedRoot takes.
func virtualRoot(vs *ca.VirtualSigstore) bundleattest.TrustedRootSource {
	return func(context.Context) (root.TrustedMaterial, error) { return vs, nil }
}

// buildKeylessSignedBundle builds an evidence bundle and signs its statement
// keylessly through vs, with a certificate for identity and issuer, a Rekor
// entry with an inclusion proof and promise, and an RFC 3161 timestamp.
// Returns the bundle root, as buildKeySignedBundle does.
func buildKeylessSignedBundle(t *testing.T, vs *ca.VirtualSigstore, identity, issuer string) string {
	t.Helper()
	dir := buildTestBundle(t)
	summary := summaryDirOf(t, dir)
	stmt, err := os.ReadFile(filepath.Join(summary, attestation.StatementFilename))
	if err != nil {
		t.Fatalf("read statement: %v", err)
	}
	// The leaf certificate is valid for ten minutes from now, so the entry is
	// integrated inside that window.
	entity, err := vs.AttestAtTime(identity, issuer, stmt, time.Now().Add(5*time.Minute), true)
	if err != nil {
		t.Fatalf("AttestAtTime: %v", err)
	}
	data, err := protojson.Marshal(keylessProtoBundle(t, vs, entity))
	if err != nil {
		t.Fatalf("marshal sigstore bundle: %v", err)
	}
	if err := os.WriteFile(filepath.Join(summary, attestation.AttestationFilename), data, 0o600); err != nil {
		t.Fatalf("write signed attestation: %v", err)
	}
	return dir
}

// keylessProtoBundle converts e into a v0.3 Sigstore bundle. The tlog entries
// of e carry neither the kind and version a bundle needs nor their inclusion
// promise, so both are restored here, the promise signed by vs as Rekor.
func keylessProtoBundle(t *testing.T, vs *ca.VirtualSigstore, e *ca.TestEntity) *protobundle.Bundle {
	t.Helper()
	content, err := e.VerificationContent()
	if err != nil {
		t.Fatalf("VerificationContent: %v", err)
	}
	sigContent, err := e.SignatureContent()
	if err != nil {
		t.Fatalf("SignatureContent: %v", err)
	}
	env := sigContent.EnvelopeContent().RawEnvelope()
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

	entries, err := e.TlogEntries()
	if err != nil {
		t.Fatalf("TlogEntries: %v", err)
	}
	tles := make([]*protorekor.TransparencyLogEntry, 0, len(entries))
	for _, entry := range entries {
		tle, ok := proto.Clone(entry.TransparencyLogEntry()).(*protorekor.TransparencyLogEntry)
		if !ok {
			t.Fatal("tlog entry clone is not a TransparencyLogEntry")
		}
		var kind struct {
			Kind       string `json:"kind"`
			APIVersion string `json:"apiVersion"`
		}
		if jsonErr := json.Unmarshal(tle.GetCanonicalizedBody(), &kind); jsonErr != nil {
			t.Fatalf("decode tlog entry body: %v", jsonErr)
		}
		tle.KindVersion = &protorekor.KindVersion{Kind: kind.Kind, Version: kind.APIVersion}
		set, signErr := vs.RekorSignPayload(tlog.RekorPayload{
			Body:           base64.StdEncoding.EncodeToString(tle.GetCanonicalizedBody()),
			IntegratedTime: tle.GetIntegratedTime(),
			LogIndex:       tle.GetLogIndex(),
			LogID:          hex.EncodeToString(tle.GetLogId().GetKeyId()),
		})
		if signErr != nil {
			t.Fatalf("sign inclusion promise: %v", signErr)
		}
		tle.InclusionPromise = &protorekor.InclusionPromise{SignedEntryTimestamp: set}
		tles = append(tles, tle)
	}

	stamps, err := e.Timestamps()
	if err != nil {
		t.Fatalf("Timestamps: %v", err)
	}
	rfc3161 := make([]*protocommon.RFC3161SignedTimestamp, 0, len(stamps))
	for _, ts := range stamps {
		rfc3161 = append(rfc3161, &protocommon.RFC3161SignedTimestamp{SignedTimestamp: ts})
	}

	return &protobundle.Bundle{
		MediaType: keylessBundleMediaType,
		VerificationMaterial: &protobundle.VerificationMaterial{
			Content: &protobundle.VerificationMaterial_Certificate{
				Certificate: &protocommon.X509Certificate{RawBytes: content.Certificate().Raw},
			},
			TlogEntries:               tles,
			TimestampVerificationData: &protobundle.TimestampVerificationData{Rfc3161Timestamps: rfc3161},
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
	input := summaryDirOf(t, buildKeylessSignedBundle(t, vs, identity, trustpolicy.FirstPartyIssuer))

	tests := []struct {
		name      string
		issuer    string
		identity  string
		wantExit  int
		wantClass string
		wantTrust *TrustResult
	}{
		{
			name:     "pins that admit the signer",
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
