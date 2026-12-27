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
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/trustpolicy"
	"aicr.run/pkg/trustpolicy/sigverify/sigverifytest"
)

const (
	aicrRepository = "https://github.com/NVIDIA/aicr"
	forkRepository = "https://github.com/example/fork"
)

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

// buildKeylessSignedBundle builds an evidence bundle and signs its statement
// keylessly with a leaf certificate for cert, a Rekor entry with an inclusion
// proof and promise, and an RFC 3161 timestamp, all from vs. Returns the
// bundle root, as buildKeySignedBundle does.
func buildKeylessSignedBundle(t *testing.T, vs *sigverifytest.Keyless, cert keylessCert) string {
	t.Helper()
	dir := buildTestBundle(t)
	summary := summaryDirOf(t, dir)
	stmt, err := os.ReadFile(filepath.Join(summary, attestation.StatementFilename))
	if err != nil {
		t.Fatalf("read statement: %v", err)
	}
	data := vs.Sign(t, stmt, cert.identity, cert.issuer, cert.sourceRepository)
	if err := os.WriteFile(filepath.Join(summary, attestation.AttestationFilename), data, 0o600); err != nil {
		t.Fatalf("write signed attestation: %v", err)
	}
	return dir
}

func TestKeylessFixtureUnderFlags(t *testing.T) {
	const identity = "https://github.com/example/v/.github/workflows/uat.yaml@refs/heads/main"
	vs := sigverifytest.NewKeyless(t)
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
				trustedRoot:            vs.TrustedRoot(),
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
