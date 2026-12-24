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

package validator

import (
	"context"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"

	"aicr.run/pkg/validator/catalog"
	"aicr.run/pkg/validator/ctrf"
)

// skipReasons maps each test in r to its skipReason extra.
func skipReasons(r *ctrf.Report) map[string]string {
	out := map[string]string{}
	for _, tt := range r.Results.Tests {
		out[tt.Name] = tt.Extra[ctrf.ExtraKeySkipReason]
	}
	return out
}

// TestPhaseSkippedListsDeclaredOnly covers #4623: a phase fail-fast or
// --no-cluster skips lists the recipe's declared checks only, each with the
// reason code for why it did not run.
func TestPhaseSkippedListsDeclaredOnly(t *testing.T) {
	declared := validationWithChecks(map[Phase][]string{PhaseDeployment: {"operator-health", "check-nvidia-smi"}})
	for _, code := range []string{ctrf.SkipReasonFailFast, ctrf.SkipReasonNoCluster} {
		t.Run(code, func(t *testing.T) {
			pr := New().phaseSkipped(loadEmbeddedCatalog(t), PhaseDeployment, declared, "skipped", code)
			got := skipReasons(pr.Report)
			if len(got) != 2 || got["operator-health"] != code || got["check-nvidia-smi"] != code {
				t.Errorf("skipped tests = %v, want the two declared checks with %s", got, code)
			}
			if pr.Status != ctrf.StatusSkipped {
				t.Errorf("status = %q, want %q", pr.Status, ctrf.StatusSkipped)
			}
		})
	}
}

// TestPhaseSkippedKeepsWithheld keeps a check named in --skip-check withheld
// under fail-fast: the caller excluded it, and fail-fast did not.
func TestPhaseSkippedKeepsWithheld(t *testing.T) {
	declared := validationWithChecks(map[Phase][]string{PhaseDeployment: {"operator-health", "check-nvidia-smi"}})
	pr := New(WithSkipChecks("operator-health")).phaseSkipped(loadEmbeddedCatalog(t), PhaseDeployment, declared, "skipped", ctrf.SkipReasonFailFast)
	got := skipReasons(pr.Report)
	if got["operator-health"] != ctrf.SkipReasonWithheld || got["check-nvidia-smi"] != ctrf.SkipReasonFailFast {
		t.Errorf("skip reasons = %v, want operator-health withheld and check-nvidia-smi fail-fast", got)
	}
}

// TestInterruptedNotRunReasons records why each unstarted check of an
// interrupted phase did not run: canceled, or timed out.
func TestInterruptedNotRunReasons(t *testing.T) {
	notRun := []catalog.ValidatorEntry{{Name: "operator-health", Phase: "deployment"}}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, cancelExpired := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelExpired()
	tests := []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"canceled", canceled, ctrf.SkipReasonCanceled},
		{"timed out", expired, ctrf.SkipReasonTimedOut},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := ctrf.NewBuilder("aicr", "test", string(PhaseDeployment))
			result, _ := New().interruptedPhase(tt.ctx, t.Context(), fake.NewSimpleClientset(), builder, PhaseDeployment, notRun, time.Now())
			if got := skipReasons(result.Report)["operator-health"]; got != tt.want {
				t.Errorf("skipReason = %q, want %q", got, tt.want)
			}
		})
	}
}
