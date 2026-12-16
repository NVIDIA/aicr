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
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/k8s/pod"
	"aicr.run/pkg/validator/ctrf"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
)

// executionObserveWindow is how long the deployer's wait is allowed to run so
// its execution observer completes its initial List against envtest. It is
// generous for a local API server; if the List somehow did not happen, the
// observation is not continuous and the case asserting never-started fails
// rather than passing on a claim nothing established.
const executionObserveWindow = 3 * time.Second

// nonceLogReader answers every log read with the Job's own result-contract
// stamp. It reads the nonce from d at call time, because DeployJob generates
// it, and only a process inside the container could otherwise know it.
func nonceLogReader(d *Deployer) PodLogReader {
	return func(context.Context, kubernetes.Interface, string, string, string) (string, error) {
		stamp, err := json.Marshal(map[string]string{
			ctrf.ExtraKeyResultSchema: "1",
			ctrf.ExtraKeyResultNonce:  d.resultNonce,
		})
		if err != nil {
			return "", err
		}
		return ctrf.ExtraLinePrefix + string(stamp) + "\nscale scenario finished\n", nil
	}
}

// runExecutionObservation runs the deployer's wait long enough for its
// execution observer to establish an observation, then returns the result
// HandleTimeout renders for it.
func runExecutionObservation(t *testing.T, d *Deployer) *ctrf.ValidatorResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), executionObserveWindow)
	defer cancel()
	// envtest runs no Job controller, so the Job never reaches a terminal
	// state and the wait ends on the context. That is the interrupted-wait
	// path HandleTimeout exists for.
	if err := d.WaitForCompletion(ctx, time.Minute); err == nil {
		t.Fatal("WaitForCompletion() = nil, want the interrupted wait")
	}
	return d.HandleTimeout(context.Background(), context.DeadlineExceeded)
}

// TestHandleTimeoutExecutionStates is the acceptance for the orchestrator-
// derived execution state. It proves all three against a real API server:
//
//   - never-started from a pod the scheduler could not place, which a
//     continuous observation never saw running;
//   - unknown from a pod that did reach Running but whose logs carry no
//     stamp, since running says nothing about the check body;
//   - started from logs carrying the Job's own nonce, which only the
//     container could have read.
//
// envtest runs no kubelet, so pod status is written through the status
// subresource and the logs come from the configured reader.
func TestHandleTimeoutExecutionStates(t *testing.T) {
	tests := []struct {
		name       string
		podStatus  func() corev1.PodStatus
		logs       func(d *Deployer) PodLogReader
		want       string
		wantInMsg  string
		wantNotMsg string
		// wantObserved asserts the observation the state was derived FROM,
		// so a case cannot pass on the right word reached by the wrong
		// route — an unknown that came from a gap in the watch rather than
		// from a pod that ran without stamping, say.
		wantObserved func(t *testing.T, got pod.JobExecution)
	}{
		{
			name: "unschedulable pod never started",
			podStatus: func() corev1.PodStatus {
				return corev1.PodStatus{
					Phase: corev1.PodPending,
					Conditions: []corev1.PodCondition{{
						Type:    corev1.PodScheduled,
						Status:  corev1.ConditionFalse,
						Reason:  "Unschedulable",
						Message: "0/3 nodes are available",
					}},
				}
			},
			want:      ctrf.ScaleExecutionNeverStarted,
			wantInMsg: "Unschedulable",
			wantObserved: func(t *testing.T, got pod.JobExecution) {
				t.Helper()
				// never-started is the only negative verdict here, and it
				// is credible only from an observation with no gap.
				if !got.Continuous || got.SawRunning {
					t.Errorf("observation = %+v, want continuous with no sighting", got)
				}
			},
		},
		{
			name: "running pod without the stamp is unknown",
			podStatus: func() corev1.PodStatus {
				return corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:  ValidatorContainerName,
						State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
					}},
				}
			},
			want:       ctrf.ScaleExecutionUnknown,
			wantNotMsg: "never-started",
			wantObserved: func(t *testing.T, got pod.JobExecution) {
				t.Helper()
				// unknown here must come from a pod that WAS seen running
				// and did not stamp, not from an observation that saw
				// nothing at all.
				if !got.SawRunning {
					t.Errorf("observation = %+v, want the running pod seen", got)
				}
			},
		},
		{
			name: "stamped logs prove it started",
			podStatus: func() corev1.PodStatus {
				return corev1.PodStatus{
					Phase: corev1.PodRunning,
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:  ValidatorContainerName,
						State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
					}},
				}
			},
			logs: nonceLogReader,
			want: ctrf.ScaleExecutionStarted,
			wantObserved: func(t *testing.T, got pod.JobExecution) {
				t.Helper()
				// started rests on the nonce alone, so the observation may
				// say anything; what it must not do is be consulted. The
				// sighting is asserted only to show the case reached a
				// running pod.
				if !got.SawRunning {
					t.Errorf("observation = %+v, want the running pod seen", got)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := createUniqueNamespace(t)
			d := NewDeployer(Config{
				Clientset:        testClientset,
				Factory:          testFactory(t, ns),
				Namespace:        ns,
				RunID:            "run1",
				Entry:            testEntry(),
				ObserveExecution: true,
			})
			if tt.logs != nil {
				d.config.LogReader = tt.logs(d)
			} else {
				d.config.LogReader = scriptedLogs(logResponse{logs: "no stamp here\n"}).read
			}
			if err := d.DeployJob(context.Background()); err != nil {
				t.Fatalf("DeployJob() failed: %v", err)
			}
			createPodForJob(t, ns, d.JobName(), tt.podStatus())

			result := runExecutionObservation(t, d)

			want := " (execution " + tt.want
			if !strings.Contains(result.TerminationMsg, want) {
				t.Errorf("TerminationMsg = %q, want it to carry %q", result.TerminationMsg, want)
			}
			if tt.wantInMsg != "" && !strings.Contains(result.TerminationMsg, tt.wantInMsg) {
				t.Errorf("TerminationMsg = %q, want substring %q", result.TerminationMsg, tt.wantInMsg)
			}
			if tt.wantNotMsg != "" && strings.Contains(result.TerminationMsg, tt.wantNotMsg) {
				t.Errorf("TerminationMsg = %q, must not contain %q", result.TerminationMsg, tt.wantNotMsg)
			}
			if tt.wantObserved != nil {
				tt.wantObserved(t, d.Execution())
			}
		})
	}
}

// TestHandleTimeoutWithoutObserveExecutionIsUnchanged pins that a phase that
// did not ask for the observation keeps its message exactly as before: the
// wording the deadline paragraphs pin must not move under it.
func TestHandleTimeoutWithoutObserveExecutionIsUnchanged(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := deployTestJob(t, ns, testEntry())

	result := d.HandleTimeout(context.Background(), context.DeadlineExceeded)

	if strings.Contains(result.TerminationMsg, "(execution ") {
		t.Errorf("TerminationMsg = %q, want no execution suffix without ObserveExecution", result.TerminationMsg)
	}
}
