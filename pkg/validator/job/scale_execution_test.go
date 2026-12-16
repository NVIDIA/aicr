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
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/k8s/pod"
	"aicr.run/pkg/validator/ctrf"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
)

// TestWaitForCompletionWiresTheExecutionObservation is the envtest half: it
// proves against a real API server that asking for the observation actually
// yields one, and that it sees a pod of the Job running.
//
// It deliberately asserts nothing about the execution VERDICT. The wait here
// ends because the test's context does, and an observation truncated from
// outside licenses no negative claim — so the verdict such a wait can reach
// is unknown, whatever the cluster did. The verdict itself is a function of
// the observation and is pinned in TestExecutionStatesFromObservation below,
// where every input is controlled.
//
// envtest runs no kubelet, so pod status is written through the status
// subresource.
func TestWaitForCompletionWiresTheExecutionObservation(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := NewDeployer(Config{
		Clientset:        testClientset,
		Factory:          testFactory(t, ns),
		Namespace:        ns,
		RunID:            "run1",
		Entry:            testEntry(),
		ObserveExecution: true,
	})
	d.config.LogReader = scriptedLogs(logResponse{logs: "no stamp here\n"}).read
	if err := d.DeployJob(context.Background()); err != nil {
		t.Fatalf("DeployJob() failed: %v", err)
	}
	createPodForJob(t, ns, d.JobName(), corev1.PodStatus{
		Phase: corev1.PodRunning,
		ContainerStatuses: []corev1.ContainerStatus{{
			Name:  ValidatorContainerName,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}},
	})

	// Long enough for the observer's initial List and the pod's event; the
	// assertion below fails rather than passes if it somehow was not.
	ctx, cancel := context.WithTimeout(context.Background(), observerWireWindow)
	defer cancel()
	if err := d.WaitForCompletion(ctx, time.Minute); err == nil {
		t.Fatal("WaitForCompletion() = nil, want the wait to end")
	}

	got := d.Execution()
	if !got.SawRunning {
		t.Errorf("Execution() = %+v, want the running pod seen", got)
	}
	if got.Continuous {
		t.Error("a wait ended by the caller's context must not report a whole observation")
	}
	if state := ClassifyExecution(d.sawResultStamp, d.observationFor(context.DeadlineExceeded)); state != ctrf.ScaleExecutionUnknown {
		t.Errorf("execution = %q, want %q from a truncated observation", state, ctrf.ScaleExecutionUnknown)
	}
}

// observerWireWindow is how long the wait above is given for the observer to
// list the Job's pods and see the one the test created. Nothing passes
// because of it: too short a window means no sighting, and the assertion
// fails.
const observerWireWindow = 3 * time.Second

// TestExecutionStatesFromObservation is the acceptance for the three
// orchestrator-derived execution states and the message they render into.
// Every input is supplied directly, so each case pins the rule and not a
// cluster's timing:
//
//   - never-started from a whole observation that never saw a pod run;
//   - unknown from a pod that did reach Running but whose logs carry no
//     stamp, since running says nothing about the check body;
//   - unknown again whenever the observation has a gap, whatever it saw;
//   - started from logs carrying the Job's own nonce, which only the
//     container could have read.
func TestExecutionStatesFromObservation(t *testing.T) {
	tests := []struct {
		name       string
		stamped    bool
		observed   pod.JobExecution
		want       string
		wantInMsg  string
		wantNotMsg string
	}{
		{
			name: "a whole observation that saw nothing run",
			observed: pod.JobExecution{
				Continuous:     true,
				PendingReason:  "Unschedulable",
				PendingMessage: "0/3 nodes are available",
			},
			want:      ctrf.ScaleExecutionNeverStarted,
			wantInMsg: "Unschedulable",
		},
		{
			name:       "a running pod that did not stamp",
			observed:   pod.JobExecution{Continuous: true, SawRunning: true},
			want:       ctrf.ScaleExecutionUnknown,
			wantNotMsg: "never-started",
		},
		{
			name:       "a gap in the observation licenses nothing",
			observed:   pod.JobExecution{Continuous: false, SawRunning: false},
			want:       ctrf.ScaleExecutionUnknown,
			wantNotMsg: "never-started",
		},
		{
			name:     "the stamp proves it started",
			stamped:  true,
			observed: pod.JobExecution{Continuous: true, SawRunning: true},
			want:     ctrf.ScaleExecutionStarted,
		},
		{
			name:     "the stamp outranks an observation that saw nothing",
			stamped:  true,
			observed: pod.JobExecution{Continuous: true, SawRunning: false},
			want:     ctrf.ScaleExecutionStarted,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ClassifyExecution(tt.stamped, tt.observed); got != tt.want {
				t.Errorf("ClassifyExecution() = %q, want %q", got, tt.want)
			}

			msg := appendExecution("timeout: validator did not complete",
				ClassifyExecution(tt.stamped, tt.observed), tt.observed)
			if want := " (execution " + tt.want; !strings.Contains(msg, want) {
				t.Errorf("message = %q, want it to carry %q", msg, want)
			}
			if tt.wantInMsg != "" && !strings.Contains(msg, tt.wantInMsg) {
				t.Errorf("message = %q, want substring %q", msg, tt.wantInMsg)
			}
			if tt.wantNotMsg != "" && strings.Contains(msg, tt.wantNotMsg) {
				t.Errorf("message = %q, must not contain %q", msg, tt.wantNotMsg)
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

// TestExtractResultCarriesTheExecutionOfAJobThatOutlivedItsDeadline covers the
// path a runner that never schedules actually takes. The Job controller
// gives up before the orchestrator's wait envelope does, so the wait returns
// normally and the result comes from ExtractResult, not HandleTimeout. The
// pending reason is the only thing that says why nothing ran, so it must
// reach the message there too, while the deadline verdict stays as it was.
func TestExtractResultCarriesTheExecutionOfAJobThatOutlivedItsDeadline(t *testing.T) {
	unschedulable := pod.JobExecution{
		Continuous:     true,
		PendingReason:  "Unschedulable",
		PendingMessage: "0/3 nodes are available: 3 node(s) didn't match Pod's node affinity/selector",
	}
	tests := []struct {
		name       string
		observe    bool
		podStatus  *corev1.PodStatus // nil: the Job controller deleted the pod
		wantInMsg  []string
		wantNotMsg string
	}{
		{
			name:    "a never-started runner names its pending reason",
			observe: true,
			wantInMsg: []string{
				"no pod remains for it",
				" (execution " + ctrf.ScaleExecutionNeverStarted + ": Unschedulable: 0/3 nodes are available",
			},
		},
		{
			name:       "a run that did not ask for the observation is unchanged",
			observe:    false,
			wantInMsg:  []string{"no pod remains for it"},
			wantNotMsg: "(execution ",
		},
		{
			name:    "a verdict the container reported carries no suffix",
			observe: true,
			podStatus: &corev1.PodStatus{
				Phase: corev1.PodFailed,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: ValidatorContainerName,
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 1, Message: "pass condition unmet",
					}},
				}},
			},
			wantInMsg:  []string{"pass condition unmet"},
			wantNotMsg: "(execution ",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := createUniqueNamespace(t)
			d := deployTestJobWithLogs(t, ns, testEntry(), scriptedLogs(logResponse{logs: "no stamp here\n"}))
			d.config.ObserveExecution = tt.observe
			d.execution = unschedulable
			if tt.podStatus != nil {
				createPodForJob(t, ns, d.JobName(), *tt.podStatus)
			} else {
				setJobFailedCondition(t, ns, d.JobName(), batchv1.JobReasonDeadlineExceeded,
					"Job was active longer than specified deadline")
			}

			result := d.ExtractResult(context.Background())

			for _, want := range tt.wantInMsg {
				if !strings.Contains(result.TerminationMsg, want) {
					t.Errorf("TerminationMsg = %q, want substring %q", result.TerminationMsg, want)
				}
			}
			if tt.wantNotMsg != "" && strings.Contains(result.TerminationMsg, tt.wantNotMsg) {
				t.Errorf("TerminationMsg = %q, must not contain %q", result.TerminationMsg, tt.wantNotMsg)
			}
			if result.CTRFStatus() != ctrf.StatusFailed {
				t.Errorf("CTRFStatus = %q, want %q: the suffix must not move the verdict", result.CTRFStatus(), ctrf.StatusFailed)
			}
		})
	}
}

// ObservesExecution is how a caller that requires the never-started verdict
// asserts it asked for the observation, without having to provoke one: no
// fake cluster reproduces an established observation reliably, because the
// observer is stopped as soon as the wait returns.
func TestObservesExecutionReportsTheConfiguration(t *testing.T) {
	for _, want := range []bool{true, false} {
		d := NewDeployer(Config{Entry: testEntry(), ObserveExecution: want})
		if got := d.ObservesExecution(); got != want {
			t.Errorf("ObservesExecution() = %v, want %v", got, want)
		}
		if obs := d.Execution(); obs.SawRunning || obs.Continuous {
			t.Errorf("Execution() = %+v before any wait, want the zero observation", obs)
		}
	}
}
