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
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/trustpolicy/sigverify/sigverifytest"
	"aicr.run/pkg/validator/ctrf"
)

// predicateStep returns the step 3 row of res.
func predicateStep(t *testing.T, res *VerifyResult) StepResult {
	t.Helper()
	for _, s := range res.Steps {
		if s.Step == stepPredicate {
			return s
		}
	}
	t.Fatalf("no predicate step in %+v", res.Steps)
	return StepResult{}
}

// wantPredicateStep checks that res passed step 3, or, when wantDetail is not
// empty, that step 3 refused it under the policy with every listed substring.
func wantPredicateStep(t *testing.T, res *VerifyResult, wantDetail []string) {
	t.Helper()
	step := predicateStep(t, res)
	if len(wantDetail) == 0 {
		if res.Exit != ExitValidPassed || step.Status != StepPassed {
			t.Errorf("Exit = %d, step 3 = %s, want a pass; steps = %+v", res.Exit, step.Status, res.Steps)
		}
		return
	}
	wantFailureClass(t, res, CausePolicy)
	if step.Status != StepFailed {
		t.Errorf("step 3 = %s, want failed", step.Status)
	}
	for _, want := range wantDetail {
		if !strings.Contains(step.Detail, want) {
			t.Errorf("step 3 detail %q does not contain %q", step.Detail, want)
		}
	}
}

func TestPolicyLegacyEvidence(t *testing.T) {
	kp := sigverifytest.NewKeypair(t)
	keyPath := sigverifytest.WritePublicKeyPEM(t, kp)
	legacy := legacyBundle(t, "all-pass")
	signSummaryWithKey(t, legacy, kp)
	currentDir, _ := buildKeySignedBundle(t, kp)
	current := summaryDirOf(t, currentDir)

	tests := []struct {
		name       string
		dir        string
		setting    string
		wantDetail []string
	}{
		{
			name:       "reject refuses 1.1.0 evidence",
			dir:        legacy,
			setting:    "reject",
			wantDetail: []string{"legacyEvidence", "1.1.0", "nvidia (embedded)"},
		},
		{name: "accept admits 1.1.0 evidence", dir: legacy, setting: "accept"},
		{name: "reject admits current evidence", dir: current, setting: "reject"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc := keyPolicyDoc("ignore", keySigner(keyPath)) + "        legacyEvidence: " + tt.setting + "\n"
			res, err := Verify(t.Context(), VerifyOptions{Input: tt.dir, Policy: readPolicy(t, doc)})
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			wantPredicateStep(t, res, tt.wantDetail)
		})
	}
}

func TestPolicyValidatorImages(t *testing.T) {
	const (
		allowed = "ghcr.io/nvidia/aicr-validators/conformance:v1.6.0"
		other   = "ghcr.io/other/x:1"
		prefix  = "[ghcr.io/nvidia/aicr-validators/]"
	)
	kp := sigverifytest.NewKeypair(t)
	keyPath := sigverifytest.WritePublicKeyPEM(t, kp)

	tests := []struct {
		name       string
		prefixes   string
		images     []string
		wantDetail []string
	}{
		{
			name:       "an image outside the prefixes",
			prefixes:   prefix,
			images:     []string{allowed, other},
			wantDetail: []string{other, "registries.validatorImages", "nvidia (embedded)"},
		},
		{name: "every image under a prefix", prefixes: prefix, images: []string{allowed}},
		{name: "no recorded images", prefixes: prefix},
		{name: "an empty list admits any image", prefixes: "[]", images: []string{other}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var images []attestation.ValidatorImage
			for _, image := range tt.images {
				images = append(images, attestation.ValidatorImage{Image: image})
			}
			summary := summaryDirOf(t, buildBundle(t, ctrf.StatusPassed, images...))
			signSummaryWithKey(t, summary, kp)
			doc := keyPolicyDoc("ignore", keySigner(keyPath)) +
				"        registries: {validatorImages: " + tt.prefixes + "}\n"
			res, err := Verify(t.Context(), VerifyOptions{Input: summary, Policy: readPolicy(t, doc)})
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if res.Predicate == nil || len(res.Predicate.ValidatorImages) != len(tt.images) {
				t.Fatalf("predicate = %+v, want %d validator images", res.Predicate, len(tt.images))
			}
			wantPredicateStep(t, res, tt.wantDetail)
		})
	}
}

// TestPolicyRulesSkippedForRefusedSigner pins that a bundle step 2 refused is
// not also judged by the step 3 policy rules, so the later steps still run.
func TestPolicyRulesSkippedForRefusedSigner(t *testing.T) {
	legacy := legacyBundle(t, "all-pass")
	signSummaryWithKey(t, legacy, sigverifytest.NewKeypair(t))
	other := sigverifytest.WritePublicKeyPEM(t, sigverifytest.NewKeypair(t))
	doc := keyPolicyDoc("ignore", keySigner(other)) + "        legacyEvidence: reject\n"

	res, err := Verify(t.Context(), VerifyOptions{Input: legacy, Policy: readPolicy(t, doc)})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	wantFailureClass(t, res, CauseSignature)
	if step := predicateStep(t, res); step.Status == StepFailed {
		t.Errorf("step 3 = failed %q, want the policy rules skipped", step.Detail)
	}
	if !slices.ContainsFunc(res.Steps, func(s StepResult) bool { return s.Step == stepInventory }) {
		t.Errorf("manifest-hash-check did not run; steps = %+v", res.Steps)
	}
}
