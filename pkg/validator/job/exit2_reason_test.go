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

package job

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"aicr.run/pkg/validator/ctrf"
	v1 "aicr.run/pkg/validator/v1"
)

// stampLine is the result-contract stamp validators.Run prints, carrying nonce.
func stampLine(t *testing.T, nonce string) string {
	t.Helper()
	data, err := json.Marshal(map[string]string{
		ctrf.ExtraKeyResultSchema: ctrf.ResultSchemaVersion,
		ctrf.ExtraKeyInputVersion: strconv.Itoa(v1.ValidationInputVersion),
		ctrf.ExtraKeyResultNonce:  nonce,
	})
	if err != nil {
		t.Fatal(err)
	}
	return ctrf.ExtraLinePrefix + string(data)
}

// TestExtractResultExit2Reasons covers ADR-034's crash classification: an exit
// 2 with no termination message is a crash when the result carries the
// runner's stamp, and unattributed when it does not; a deliberate skip, which
// always writes a termination message, keeps the check's own reason.
func TestExtractResultExit2Reasons(t *testing.T) {
	const checkReason = ctrf.ExtraLinePrefix + `{"skipReason":"no-gpu-nodes"}`
	tests := []struct {
		name        string
		stamped     bool
		termination string
		want        string
	}{
		{"stamped, no termination message", true, "", ctrf.SkipReasonCrashed},
		{"unstamped, no termination message", false, "", ctrf.SkipReasonUnattributed},
		{"deliberate skip", true, "no GPU nodes", "no-gpu-nodes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := createUniqueNamespace(t)
			logs := scriptedLogs()
			d := deployTestJobWithLogs(t, ns, testEntry(), logs)
			out := checkReason
			if tt.stamped {
				out = stampLine(t, d.resultNonce) + "\n" + checkReason
			}
			logs.responses = []logResponse{{logs: out}}
			createPodForJob(t, ns, d.JobName(), corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name:  ValidatorContainerName,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 2, Message: tt.termination}},
			}}})

			result := d.ExtractResult(context.Background())
			if result.CTRFStatus() != ctrf.StatusSkipped {
				t.Errorf("CTRFStatus = %q, want %q", result.CTRFStatus(), ctrf.StatusSkipped)
			}
			if got := result.Extra[ctrf.ExtraKeySkipReason]; got != tt.want {
				t.Errorf("skipReason = %q, want %q", got, tt.want)
			}
		})
	}
}
