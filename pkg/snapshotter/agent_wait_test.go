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

package snapshotter

import (
	"context"
	"log/slog"
	"maps"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/k8s/agent"
	"aicr.run/pkg/k8s/labels"
	"aicr.run/pkg/k8s/pod"
	"aicr.run/pkg/logging/loggingtest"
	authv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// awaitReturnTimeout bounds how long a test waits for awaitAgentResult to
// return.
const awaitReturnTimeout = 5 * time.Second

// blockUntilDone models a wait that never finishes on its own.
func blockUntilDone(ctx context.Context) error {
	<-ctx.Done()
	return errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "waiting")
}

func returnAfter(d time.Duration, err error) func(context.Context) error {
	return func(ctx context.Context) error {
		select {
		case <-time.After(d):
			return err
		case <-ctx.Done():
			return errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "waiting")
		}
	}
}

type fakeAgentWaiter struct {
	completion  func(context.Context) error
	written     func(context.Context) error
	snapshot    []byte
	snapshotErr error
	reads       atomic.Int32
}

func (f *fakeAgentWaiter) WaitForCompletion(ctx context.Context, _ time.Duration) error {
	return f.completion(ctx)
}

func (f *fakeAgentWaiter) WaitForSnapshotWritten(ctx context.Context) error {
	return f.written(ctx)
}

func (f *fakeAgentWaiter) GetRunSnapshot(context.Context) ([]byte, error) {
	f.reads.Add(1)
	return f.snapshot, f.snapshotErr
}

func TestAwaitAgentResult(t *testing.T) {
	snap := []byte("kind: Snapshot\n")
	notFound := errors.New(errors.ErrCodeNotFound, "no snapshot from this run")

	tests := []struct {
		name          string
		waiter        *fakeAgentWaiter
		exitGrace     time.Duration
		wantRecovered bool
		wantCode      errors.ErrorCode
		wantReads     int32
	}{
		{
			name: "job completes",
			waiter: &fakeAgentWaiter{
				completion: returnAfter(0, nil),
				written:    blockUntilDone,
			},
			exitGrace: time.Hour,
		},
		{
			name: "snapshot written and job completes within the grace",
			waiter: &fakeAgentWaiter{
				completion: returnAfter(20*time.Millisecond, nil),
				written:    returnAfter(0, nil),
				snapshot:   snap,
			},
			exitGrace: time.Hour,
		},
		{
			name: "snapshot written and job never completes",
			waiter: &fakeAgentWaiter{
				completion: blockUntilDone,
				written:    returnAfter(0, nil),
				snapshot:   snap,
			},
			exitGrace:     10 * time.Millisecond,
			wantRecovered: true,
			wantReads:     1,
		},
		{
			name: "snapshot written but unreadable, then job completes",
			waiter: &fakeAgentWaiter{
				completion:  returnAfter(50*time.Millisecond, nil),
				written:     returnAfter(0, nil),
				snapshotErr: notFound,
			},
			exitGrace: time.Millisecond,
			wantReads: 1,
		},
		{
			name: "job wait times out with this run's snapshot written",
			waiter: &fakeAgentWaiter{
				completion: returnAfter(0, errors.New(errors.ErrCodeTimeout, "waiting for job completion")),
				written:    blockUntilDone,
				snapshot:   snap,
			},
			exitGrace:     time.Hour,
			wantRecovered: true,
			wantReads:     1,
		},
		{
			name: "job wait times out with no snapshot from this run",
			waiter: &fakeAgentWaiter{
				completion:  returnAfter(0, errors.New(errors.ErrCodeTimeout, "waiting for job completion")),
				written:     blockUntilDone,
				snapshotErr: notFound,
			},
			exitGrace: time.Hour,
			wantCode:  errors.ErrCodeTimeout,
			wantReads: 1,
		},
		{
			name: "job wait errors with this run's snapshot written",
			waiter: &fakeAgentWaiter{
				completion: returnAfter(0, errors.New(errors.ErrCodeInternal, "watch stream error")),
				written:    blockUntilDone,
				snapshot:   snap,
			},
			exitGrace:     time.Hour,
			wantRecovered: true,
			wantReads:     1,
		},
		{
			name: "job wait errors with no snapshot from this run",
			waiter: &fakeAgentWaiter{
				completion:  returnAfter(0, errors.New(errors.ErrCodeUnavailable, "Job re-list failed")),
				written:     blockUntilDone,
				snapshotErr: notFound,
			},
			exitGrace: time.Hour,
			wantCode:  errors.ErrCodeUnavailable,
			wantReads: 1,
		},
		{
			name: "job fails",
			waiter: &fakeAgentWaiter{
				completion: returnAfter(0, errors.Wrap(errors.ErrCodeInternal, "job failed", pod.ErrJobFailed)),
				written:    blockUntilDone,
				snapshot:   snap,
			},
			exitGrace: time.Hour,
			wantCode:  errors.ErrCodeInternal,
		},
		{
			name: "caller cancels",
			waiter: &fakeAgentWaiter{
				completion: returnAfter(0, errors.New(errors.ErrCodeCanceled, "canceled")),
				written:    blockUntilDone,
				snapshot:   snap,
			},
			exitGrace: time.Hour,
			wantCode:  errors.ErrCodeCanceled,
		},
		{
			name: "watch unavailable falls back to the job",
			waiter: &fakeAgentWaiter{
				completion: returnAfter(20*time.Millisecond, nil),
				written:    returnAfter(0, errors.New(errors.ErrCodeUnavailable, "forbidden")),
			},
			exitGrace: time.Millisecond,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			type result struct {
				data      []byte
				recovered bool
				err       error
			}
			done := make(chan result, 1)
			go func() {
				data, recovered, err := awaitAgentResult(context.Background(), tt.waiter, time.Hour, tt.exitGrace)
				done <- result{data, recovered, err}
			}()

			var got result
			select {
			case got = <-done:
			case <-time.After(awaitReturnTimeout):
				t.Fatal("awaitAgentResult did not return")
			}

			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, got.err, tt.wantCode)
			} else if got.err != nil {
				t.Fatalf("awaitAgentResult() error = %v", got.err)
			}
			if got.recovered != tt.wantRecovered {
				t.Errorf("recovered = %v, want %v", got.recovered, tt.wantRecovered)
			}
			if tt.wantRecovered && string(got.data) != string(snap) {
				t.Errorf("snapshot = %q, want %q", got.data, snap)
			}
			if !tt.wantRecovered && got.data != nil {
				t.Errorf("snapshot = %q, want none outside recovery", got.data)
			}
			if n := tt.waiter.reads.Load(); n != tt.wantReads {
				t.Errorf("GetRunSnapshot calls = %d, want %d", n, tt.wantReads)
			}
		})
	}
}

// TestAwaitAgentResult_RealDeployer checks, against a Job that never
// completes, that this run's snapshot is recovered and an earlier run's
// snapshot at the same caller-named destination is not.
func TestAwaitAgentResult_RealDeployer(t *testing.T) {
	const (
		ns       = "aicr"
		cmName   = "operator-snapshot"
		runID    = "20260821-142233-9f3a1c0b7e2d4a55"
		staleRun = "20260820-101010-0000000000000000"
	)
	tests := []struct {
		name          string
		stamp         string
		jobTimeout    time.Duration
		wantRecovered bool
	}{
		// A Job timeout recovery could never reach, so returning at all
		// proves the grace path fired.
		{"this run's snapshot", runID, time.Minute, true},
		{"earlier run's snapshot", staleRun, 300 * time.Millisecond, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := agent.Config{
				Namespace: ns,
				RunID:     runID,
				Output:    "cm://" + ns + "/" + cmName,
			}
			jobName := agent.NewDeployer(fake.NewClientset(), cfg).JobName()
			clientset := fake.NewClientset(
				&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: ns}},
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:        cmName,
						Namespace:   ns,
						Annotations: map[string]string{labels.RunID: tt.stamp},
					},
					Data: map[string]string{"snapshot.yaml": "kind: Snapshot\n"},
				},
			)
			d := agent.NewDeployer(clientset, cfg)

			start := time.Now()
			data, recovered, err := awaitAgentResult(context.Background(), d, tt.jobTimeout, 10*time.Millisecond)

			if recovered != tt.wantRecovered {
				t.Fatalf("recovered = %v (err %v), want %v", recovered, err, tt.wantRecovered)
			}
			if tt.wantRecovered {
				if err != nil {
					t.Fatalf("awaitAgentResult() error = %v", err)
				}
				if string(data) != "kind: Snapshot\n" {
					t.Errorf("snapshot = %q", data)
				}
				if elapsed := time.Since(start); elapsed >= awaitReturnTimeout {
					t.Errorf("recovery took %v, want it well before the %v Job timeout", elapsed, tt.jobTimeout)
				}
				return
			}
			errorstest.WantReportedCode(t, err, errors.ErrCodeTimeout)
			if data != nil {
				t.Errorf("snapshot = %q, want an earlier run's snapshot never returned", data)
			}
		})
	}
}

// TestDeployAndWaitForResult_AutoInjectedSelectorTimeout checks a Job wait
// timeout on the auto-injected GPU selector. The error names the selector and
// suggests --require-gpu only when privileged. The pod targets GPU nodes
// without a GPU request, and the caller's NodeSelector stays nil.
func TestDeployAndWaitForResult_AutoInjectedSelectorTimeout(t *testing.T) {
	const runID = "20260821-142233-9f3a1c0b7e2d4a55"
	tests := []struct {
		name           string
		privileged     bool
		requireGPU     bool
		wantRequireGPU bool
	}{
		{name: "privileged", privileged: true, wantRequireGPU: true},
		{name: "restricted with RequireGPU", requireGPU: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientset := fake.NewClientset(gpuNode())
			clientset.PrependReactor("create", "selfsubjectaccessreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, &authv1.SelfSubjectAccessReview{
					Status: authv1.SubjectAccessReviewStatus{Allowed: true},
				}, nil
			})
			cfg := &AgentConfig{
				Namespace:  "aicr",
				Image:      "ghcr.io/nvidia/aicr:test",
				Privileged: tt.privileged,
				RequireGPU: tt.requireGPU,
				Timeout:    100 * time.Millisecond,
			}
			agentOutput, ownsOutput, err := agentConfigMapTarget(cfg, runID)
			if err != nil {
				t.Fatalf("agentConfigMapTarget() error = %v", err)
			}

			_, err = deployAndWaitForResult(t.Context(), clientset, nil, cfg, runID, agentOutput, ownsOutput)
			if err == nil {
				t.Fatal("deployAndWaitForResult() = nil error, want a Job wait timeout")
			}

			errorstest.WantReportedCode(t, err, errors.ErrCodeTimeout)
			msg := err.Error()
			if !strings.Contains(msg, "auto-injected node selector nvidia.com/gpu.present=true") {
				t.Errorf("error = %q, want it to name the auto-injected selector", msg)
			}
			if got := strings.Contains(msg, "--require-gpu"); got != tt.wantRequireGPU {
				t.Errorf("error mentions --require-gpu = %v, want %v: %q", got, tt.wantRequireGPU, msg)
			}

			jobs, err := clientset.BatchV1().Jobs(cfg.Namespace).List(t.Context(), metav1.ListOptions{})
			if err != nil {
				t.Fatalf("list Jobs: %v", err)
			}
			if len(jobs.Items) != 1 {
				t.Fatalf("Jobs = %d, want 1", len(jobs.Items))
			}
			podSpec := jobs.Items[0].Spec.Template.Spec
			if got := podSpec.NodeSelector; len(got) != 1 || got["nvidia.com/gpu.present"] != "true" {
				t.Errorf("pod NodeSelector = %v, want only nvidia.com/gpu.present=true", got)
			}
			for _, c := range podSpec.Containers {
				if _, ok := c.Resources.Limits["nvidia.com/gpu"]; ok {
					t.Errorf("container %q limits = %v, want no nvidia.com/gpu", c.Name, c.Resources.Limits)
				}
			}
			if cfg.NodeSelector != nil {
				t.Errorf("caller's NodeSelector = %v after the run, want it left nil", cfg.NodeSelector)
			}
		})
	}
}

// An agent that exits before its logs stream leaves a Failed pod, which
// cleanup then deletes. Its logs are printed first, and the error points at
// them only when they were.
func TestDeployAndWaitForResult_FailedAgentLogs(t *testing.T) {
	const runID = "20260821-142233-9f3a1c0b7e2d4a55"
	exited := []corev1.ContainerStatus{{
		Name:  "aicr",
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"}},
	}}
	tests := []struct {
		name     string
		statuses []corev1.ContainerStatus
		wantMsg  string
		wantLogs bool
	}{
		{"the agent container terminated", exited, "its logs above show the cause", true},
		{"no container terminated, as when the pod is evicted", nil, "no logs that could be read", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stderr := captureStderr(t)
			logs := loggingtest.CaptureText(t, slog.LevelInfo)
			clientset := fake.NewClientset()
			clientset.PrependReactor("create", "selfsubjectaccessreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, &authv1.SelfSubjectAccessReview{
					Status: authv1.SubjectAccessReviewStatus{Allowed: true},
				}, nil
			})
			clientset.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
				job := action.(k8stesting.CreateAction).GetObject().(*batchv1.Job)
				job.UID = "job-uid"
				job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
				labelSet := map[string]string{"batch.kubernetes.io/job-name": job.Name}
				maps.Copy(labelSet, job.Spec.Template.Labels)
				return false, nil, clientset.Tracker().Add(&corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: "agent-pod", Namespace: job.Namespace, Labels: labelSet,
						OwnerReferences: []metav1.OwnerReference{{Kind: "Job", UID: job.UID, Controller: new(true)}},
					},
					Status: corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: tt.statuses},
				})
			})
			cfg := &AgentConfig{Namespace: "aicr", Image: "ghcr.io/nvidia/aicr:test", Cleanup: true, Timeout: 5 * time.Second}
			agentOutput, ownsOutput, err := agentConfigMapTarget(cfg, runID)
			if err != nil {
				t.Fatalf("agentConfigMapTarget() error = %v", err)
			}

			_, err = deployAndWaitForResult(t.Context(), clientset, nil, cfg, runID, agentOutput, ownsOutput)

			errorstest.WantError(t, err, errors.ErrCodeInternal, tt.wantMsg)
			// The fake clientset serves this text as every pod's logs.
			if got := strings.Contains(stderr(), "fake logs"); got != tt.wantLogs {
				t.Errorf("agent logs printed = %v, want %v", got, tt.wantLogs)
			}
			if got := strings.Contains(logs.String(), "agent-pod exited with code 137 (OOMKilled)"); got != tt.wantLogs {
				t.Errorf("termination reported = %v, want %v: %s", got, tt.wantLogs, logs.String())
			}
		})
	}
}

// captureStderr redirects os.Stderr, which logWriter returns, until the
// returned function reads back what was written.
func captureStderr(t *testing.T) func() string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	orig := os.Stderr
	os.Stderr = f
	t.Cleanup(func() { os.Stderr = orig; _ = f.Close() })
	return func() string {
		data, readErr := os.ReadFile(f.Name())
		if readErr != nil {
			t.Fatalf("ReadFile: %v", readErr)
		}
		return string(data)
	}
}
