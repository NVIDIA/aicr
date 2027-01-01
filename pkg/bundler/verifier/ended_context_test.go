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
	"os"
	"path/filepath"
	"testing"

	"aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

// TestVerificationEndedBetweenChecks covers a context that ends between a
// step's first context check and its next one.
func TestVerificationEndedBetweenChecks(t *testing.T) {
	statement := writeBundleWithStatement(t,
		`{"predicate":{"buildDefinition":{"resolvedDependencies":[{"digest":{"sha256":"afa80429badccee47ca11075328a0d337af1786223bdae6e32076d042dc26996"}}]}}}`)
	bundle := createTestBundle(t)
	tests := []struct {
		name string
		call func(t *testing.T, ctx context.Context, dir string, result *VerifyResult) error
	}{
		{"checksums", func(_ *testing.T, ctx context.Context, _ string, result *VerifyResult) error {
			_, _, err := verifyChecksumStep(ctx, bundle, result)
			return err
		}},
		{"bundle attestation", func(_ *testing.T, ctx context.Context, dir string, result *VerifyResult) error {
			path := filepath.Join(dir, filepath.FromSlash(attestation.BundleAttestationFile))
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
				return err
			}
			_, err := verifyStagedSnapshot(ctx, &verificationSnapshot{stagedDir: dir}, result,
				&VerifyOptions{}, attestation.PublicGoodTrustedRoot, TrustedRepositoryPattern)
			return err
		}},
		{"binary attestation", func(t *testing.T, ctx context.Context, dir string, result *VerifyResult) error {
			writeFakeBinaryAttestation(t, dir)
			_, err := verifyBinaryStep(ctx, dir, statement, TrustedRepositoryPattern, result)
			return err
		}},
	}
	for _, tt := range tests {
		for end, want := range map[error]errors.ErrorCode{
			context.Canceled:         errors.ErrCodeCanceled,
			context.DeadlineExceeded: errors.ErrCodeTimeout,
		} {
			t.Run(tt.name+"/"+string(want), func(t *testing.T) {
				ctx := &endAfterVerifierErrContext{Context: t.Context(), end: end, endAfter: 1}
				result := &VerifyResult{}
				errorstest.WantReportedCode(t, tt.call(t, ctx, t.TempDir(), result), want)
				if result.TrustLevel != "" || len(result.Errors) != 0 {
					t.Errorf("result = %+v, want no verdict", result)
				}
			})
		}
	}
}
