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

	bundleattest "aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/trustpolicy"
	"aicr.run/pkg/trustpolicy/sigverify/sigverifytest"
)

const testPolicyYAML = `kind: EvidenceTrustPolicy
apiVersion: aicr.run/v1beta1
metadata: {name: test-policy}
spec:
  catalogs:
    - match: {name: nvidia, source: embedded}
      evidence:
        signers:
          - class: first-party
            firstParty: {workflows: [uat-aws], branches: ["*"]}
`

func readTestPolicy(t *testing.T) *trustpolicy.Policy {
	t.Helper()
	p, err := trustpolicy.Read(t.Context(), "policy.yaml", strings.NewReader(testPolicyYAML), t.TempDir())
	if err != nil {
		t.Fatalf("trustpolicy.Read: %v", err)
	}
	return p
}

func TestTrustWithoutPolicy(t *testing.T) {
	kp := sigverifytest.NewKeypair(t)
	signedDir, _ := buildKeySignedBundle(t, kp)
	fp, err := bundleattest.PublicKeyFingerprint(kp.GetPublicKey())
	if err != nil {
		t.Fatalf("PublicKeyFingerprint: %v", err)
	}

	tests := []struct {
		name        string
		opts        VerifyOptions
		wantExit    int
		wantPending bool
		want        *TrustResult
	}{
		{
			name:        "unsigned bundle without pins",
			opts:        VerifyOptions{Input: summaryDirOf(t, buildTestBundle(t))},
			wantExit:    ExitValidPassed,
			wantPending: true,
			want:        &TrustResult{Source: "none", Catalog: "any catalog"},
		},
		{
			name: "key-signed bundle",
			opts: VerifyOptions{
				Input:      summaryDirOf(t, signedDir),
				Key:        sigverifytest.WritePublicKeyPEM(t, kp),
				IgnoreTLog: true,
			},
			wantExit: ExitValidPassed,
			want: &TrustResult{Source: "flags", Catalog: "any catalog",
				Signer: "flags: key " + fp, Class: "community"},
		},
		{
			name:     "key-signed bundle without the key",
			opts:     VerifyOptions{Input: summaryDirOf(t, signedDir)},
			wantExit: ExitInvalid,
			want:     &TrustResult{Source: "none", Catalog: "any catalog"},
		},
		{
			name:     "policy run records the policy",
			opts:     VerifyOptions{Input: summaryDirOf(t, buildTestBundle(t)), Policy: readTestPolicy(t)},
			wantExit: ExitInvalid,
			want:     &TrustResult{Source: "policy", Policy: "test-policy"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := Verify(t.Context(), tt.opts)
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if res.Exit != tt.wantExit || res.Pending != tt.wantPending {
				t.Errorf("Exit = %d, Pending = %v, want %d, %v; steps = %+v",
					res.Exit, res.Pending, tt.wantExit, tt.wantPending, res.Steps)
			}
			if !reflect.DeepEqual(res.Trust, tt.want) {
				t.Errorf("Trust = %+v, want %+v", res.Trust, tt.want)
			}
		})
	}
}

func TestTrustRecordSigner(t *testing.T) {
	const issuer, identity = "https://issuer.example", "^https://example/.*$"
	keyless := &SignatureResult{Signer: &SignerClaims{Identity: "someone@example.com", Issuer: issuer}}
	tests := []struct {
		name string
		opts VerifyOptions
		sig  *SignatureResult
		want TrustResult
	}{
		{
			name: "keyless without pins",
			sig:  keyless,
			want: TrustResult{Source: "none", Catalog: "any catalog", Signer: "any keyless identity", Class: "community"},
		},
		{
			name: "issuer pin only",
			opts: VerifyOptions{ExpectedIssuer: issuer},
			sig:  keyless,
			want: TrustResult{Source: "flags", Catalog: "any catalog",
				Signer: "flags: keyless issuer " + issuer + ", identity any identity", Class: "community"},
		},
		{
			name: "identity pin only",
			opts: VerifyOptions{ExpectedIdentityRegexp: identity},
			sig:  keyless,
			want: TrustResult{Source: "flags", Catalog: "any catalog",
				Signer: "flags: keyless issuer any issuer, identity " + identity, Class: "community"},
		},
		{
			name: "key",
			opts: VerifyOptions{Key: "k.pub"},
			sig:  &SignatureResult{Signer: &SignerClaims{Identity: "sha256:abc", Issuer: attestation.KeySignerIssuer}},
			want: TrustResult{Source: "flags", Catalog: "any catalog",
				Signer: "flags: key sha256:abc", Class: "community"},
		},
		{
			name: "a keyless issuer spelled like the key issuer is not a key",
			sig:  &SignatureResult{Signer: &SignerClaims{Identity: "someone", Issuer: attestation.KeySignerIssuer}},
			want: TrustResult{Source: "none", Catalog: "any catalog", Signer: "any keyless identity", Class: "community"},
		},
		{
			name: "policy run records the matched rule",
			opts: VerifyOptions{Policy: &trustpolicy.Policy{Metadata: trustpolicy.Metadata{Name: "p"}}},
			sig: &SignatureResult{Signer: keyless.Signer,
				SignerRule: "signers[1] partner: keyless " + issuer + " " + identity, Class: trustpolicy.ClassPartner},
			want: TrustResult{Source: "policy", Policy: "p",
				Signer: "signers[1] partner: keyless " + issuer + " " + identity, Class: "partner"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := newTrustResult(tt.opts)
			got.recordSigner(tt.opts, tt.sig)
			if !reflect.DeepEqual(*got, tt.want) {
				t.Errorf("TrustResult = %+v, want %+v", *got, tt.want)
			}
		})
	}
}

func TestTrustNilWhenStepOneFails(t *testing.T) {
	res, err := Verify(t.Context(), VerifyOptions{Input: t.TempDir()})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if len(res.Steps) != 1 || res.Steps[0].Step != stepMaterialize || res.Steps[0].Status != StepFailed {
		t.Fatalf("Steps = %+v, want only a failed materialize step", res.Steps)
	}
	if res.Trust != nil {
		t.Errorf("Trust = %+v, want nil", res.Trust)
	}
}

func TestPolicyExclusiveOptions(t *testing.T) {
	input := "oci://127.0.0.1:1/x@sha256:" + strings.Repeat("0", 64)
	policy := readTestPolicy(t)
	tests := []struct {
		field string
		opts  VerifyOptions
	}{
		{"ExpectedIssuer", VerifyOptions{ExpectedIssuer: "https://issuer.example"}},
		{"ExpectedIdentityRegexp", VerifyOptions{ExpectedIdentityRegexp: ".*"}},
		{"Key", VerifyOptions{Key: "absent.pub"}},
		{"IgnoreTLog", VerifyOptions{IgnoreTLog: true}},
	}
	for _, tt := range tests {
		t.Run(tt.field, func(t *testing.T) {
			opts := tt.opts
			opts.Input, opts.Policy = input, policy
			res, err := Verify(t.Context(), opts)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest,
				"Policy cannot be combined with "+tt.field)
			if res != nil {
				t.Errorf("result = %+v, want nil: nothing may be pulled", res)
			}
		})
	}
}
