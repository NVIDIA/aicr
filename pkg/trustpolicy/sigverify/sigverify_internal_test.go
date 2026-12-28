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

package sigverify

import (
	"testing"

	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	protorekor "github.com/sigstore/protobuf-specs/gen/pb-go/rekor/v1"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/trustpolicy"
)

func TestIsCertChainError(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"x509: certificate signed by unknown authority", true},
		{"failed to validate certificate chain", true},
		{"some other error", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := isCertChainError(tt.in); got != tt.want {
			t.Errorf("isCertChainError(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

func TestSanitizeSigstoreError(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "tsa threshold artifact",
			in:   "threshold not met for verified signed timestamps: 0 < 1; error: %!w(<nil>)",
			want: "threshold not met for verified signed timestamps: 0 < 1",
		},
		{
			name: "bare artifact",
			in:   "some error: %!w(<nil>)",
			want: "some error",
		},
		{
			name: "no artifact",
			in:   "ordinary error",
			want: "ordinary error",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := sanitizeSigstoreError(errPlain{msg: tt.in})
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// errPlain is a tiny error wrapper that returns msg verbatim from
// Error(). Used to feed exact strings to sanitizeSigstoreError.
type errPlain struct{ msg string }

func (e errPlain) Error() string { return e.msg }

func TestSigstoreVerifyError(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"stale root", "x509: certificate signed by unknown authority", "trusted root may be stale"},
		{"other failure", "threshold not met: 0 < 1; error: %!w(<nil>)", "sigstore verification failed: threshold not met: 0 < 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errorstest.WantError(t, SigstoreVerifyError(errPlain{msg: tt.in}), errors.ErrCodeUnauthorized, tt.want)
		})
	}
}

// TestVerifiedRekorLogIndex pins that a Rekor index is reported only when the
// transparency log was verified: under IgnoreTLog the entry was never checked.
func TestVerifiedRekorLogIndex(t *testing.T) {
	withEntry := &bundle.Bundle{Bundle: &protobundle.Bundle{
		VerificationMaterial: &protobundle.VerificationMaterial{
			TlogEntries: []*protorekor.TransparencyLogEntry{{LogIndex: 42}},
		},
	}}
	noEntry := &bundle.Bundle{Bundle: &protobundle.Bundle{VerificationMaterial: &protobundle.VerificationMaterial{}}}

	if got := VerifiedRekorLogIndex(withEntry, false); got == nil || *got != 42 {
		t.Errorf("verified tlog: index = %v, want 42", got)
	}
	if got := VerifiedRekorLogIndex(withEntry, true); got != nil {
		t.Errorf("ignored tlog: index = %d, want nil", *got)
	}
	if got := VerifiedRekorLogIndex(noEntry, false); got != nil {
		t.Errorf("no entry: index = %d, want nil", *got)
	}
	if got := VerifiedRekorLogIndex(nil, false); got != nil {
		t.Errorf("nil bundle: index = %d, want nil", *got)
	}
}

// TestMatchKeylessSignerMalformedRule pins that a signer rule Read would have
// refused, in a policy an SDK caller built, fails the match instead of being
// skipped.
func TestMatchKeylessSignerMalformedRule(t *testing.T) {
	cert := certificate.Summary{SubjectAlternativeName: "https://github.com/NVIDIA/aicr/.github/workflows/uat-aws.yaml@refs/heads/main",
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
			s := Signers{
				List:   []trustpolicy.EvidenceSigner{tt.signer},
				Field:  "evidence.signers",
				Rule:   "nvidia (embedded)",
				Policy: "built",
			}
			_, _, err := matchKeylessSigner(s, cert)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "evidence trust policy built: catalog rule nvidia (embedded): evidence.signers[0]")
		})
	}
}
