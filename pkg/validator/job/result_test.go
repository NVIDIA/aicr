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
	stderrors "errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/logging/loggingtest"
	"aicr.run/pkg/validator/catalog"
	"aicr.run/pkg/validator/ctrf"
	v1 "aicr.run/pkg/validator/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	runtime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func jobController(t *testing.T, ns, name string) metav1.OwnerReference {
	t.Helper()
	job, err := testClientset.BatchV1().Jobs(ns).Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to read test Pod's Job: %v", err)
	}
	return *metav1.NewControllerRef(job, batchv1.SchemeGroupVersion.WithKind("Job"))
}

// createPodForJob creates a Pod controlled by the Job.
func createPodForJob(t *testing.T, ns, jobName string, status corev1.PodStatus) {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName:    jobName + "-",
			Namespace:       ns,
			OwnerReferences: []metav1.OwnerReference{jobController(t, ns, jobName)},
			Labels: map[string]string{
				"batch.kubernetes.io/job-name": jobName,
			},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  ValidatorContainerName,
				Image: "busybox",
			}},
		},
		Status: status,
	}
	created, err := testClientset.CoreV1().Pods(ns).Create(context.Background(), pod, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("failed to create test pod: %v", err)
	}
	// Status must be set via UpdateStatus — the create call ignores .Status.
	created.Status = status
	_, err = testClientset.CoreV1().Pods(ns).UpdateStatus(context.Background(), created, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("failed to update pod status: %v", err)
	}
}

// deployTestJob deploys a Job via envtest and returns the Deployer.
// deployTestJob deploys entry with a log reader that returns no output: envtest
// runs no kubelet, so the real reader would fail every read and the
// fail-closed rule would turn every exit-0 result into `other`.
func deployTestJob(t *testing.T, ns string, entry catalog.ValidatorEntry) *Deployer {
	t.Helper()
	return deployTestJobWithLogs(t, ns, entry, scriptedLogs())
}

// deployTestJobWithLogs deploys entry with the given log reader.
func deployTestJobWithLogs(t *testing.T, ns string, entry catalog.ValidatorEntry, logs *logScript) *Deployer {
	t.Helper()
	d := NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: entry, LogReader: logs.read})
	if err := d.DeployJob(context.Background()); err != nil {
		t.Fatalf("DeployJob() failed: %v", err)
	}
	return d
}

// logResponse is one scripted answer of a fake log reader.
type logResponse struct {
	logs string
	err  error
}

// logScript answers successive log reads from a script; the last entry
// repeats once the script runs out. An empty script answers "" with no error.
// attempts counts the reads made.
type logScript struct {
	responses []logResponse
	attempts  int
}

func scriptedLogs(responses ...logResponse) *logScript {
	return &logScript{responses: responses}
}

func (s *logScript) read(context.Context, kubernetes.Interface, string, string, string) (string, error) {
	s.attempts++
	if len(s.responses) == 0 {
		return "", nil
	}
	i := min(s.attempts, len(s.responses)) - 1
	return s.responses[i].logs, s.responses[i].err
}

// errLogsUnavailable stands in for the apiserver refusing a log stream.
var errLogsUnavailable = errors.New(errors.ErrCodeInternal, "failed to get pod logs: the server could not find the requested resource")

func createPassedPod(t *testing.T, ns, jobName, message string) {
	t.Helper()
	now := metav1.Now()
	createPodForJob(t, ns, jobName, corev1.PodStatus{
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: ValidatorContainerName,
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{
					ExitCode:   0,
					Message:    message,
					StartedAt:  metav1.NewTime(now.Add(-15 * time.Second)),
					FinishedAt: now,
				},
			},
		}},
	})
}

// TestExtractResultUnreadableOutputFailsClosed is the #3703 acceptance: a
// passing exit code whose logs cannot be read renders `other`, never
// `passed`, and the message names the unavailable output and the read error.
func TestExtractResultUnreadableOutputFailsClosed(t *testing.T) {
	ns := createUniqueNamespace(t)
	logs := scriptedLogs(logResponse{err: errLogsUnavailable})
	d := deployTestJobWithLogs(t, ns, testEntry(), logs)
	createPassedPod(t, ns, d.JobName(), "all checks passed")

	result := d.ExtractResult(context.Background())

	if result.ExitCode != -1 {
		t.Errorf("ExitCode = %d, want -1", result.ExitCode)
	}
	if result.CTRFStatus() != ctrf.StatusOther {
		t.Errorf("CTRFStatus = %q, want %q", result.CTRFStatus(), ctrf.StatusOther)
	}
	for _, want := range []string{"result output unavailable", "after 2 attempt(s)", "could not find the requested resource", "not credited"} {
		if !strings.Contains(result.TerminationMsg, want) {
			t.Errorf("TerminationMsg = %q, want substring %q", result.TerminationMsg, want)
		}
	}
	if result.Extra != nil || len(result.Stdout) != 0 {
		t.Errorf("Extra = %v, Stdout = %v, want none from output that was never read", result.Extra, result.Stdout)
	}
	if logs.attempts != defaults.ValidatorLogReadAttempts {
		t.Errorf("log read attempts = %d, want %d", logs.attempts, defaults.ValidatorLogReadAttempts)
	}
}

// TestExtractResultLogReadRetried verifies the one bounded retry: a read
// that fails once and then succeeds credits the pass with its markers.
func TestExtractResultLogReadRetried(t *testing.T) {
	ns := createUniqueNamespace(t)
	logs := scriptedLogs(
		logResponse{err: errLogsUnavailable},
		logResponse{logs: "work\n" + ctrf.ExtraLinePrefix + `{"resultSchema":"` + ctrf.ResultSchemaVersion + `","observationOnly":"true"}` + "\n"},
	)
	d := deployTestJobWithLogs(t, ns, testEntry(), logs)
	createPassedPod(t, ns, d.JobName(), "all checks passed")

	result := d.ExtractResult(context.Background())

	if result.ExitCode != 0 || result.CTRFStatus() != ctrf.StatusPassed {
		t.Fatalf("ExitCode = %d, status %q, want a credited pass after the retry (message %q)", result.ExitCode, result.CTRFStatus(), result.TerminationMsg)
	}
	if result.Extra[ctrf.ExtraKeyResultSchema] != ctrf.ResultSchemaVersion || result.Extra[ctrf.ExtraKeyObservationOnly] != ctrf.ExtraValueTrue {
		t.Errorf("Extra = %v, want the markers read on the second attempt", result.Extra)
	}
	if logs.attempts != 2 {
		t.Errorf("log read attempts = %d, want 2", logs.attempts)
	}
}

// TestExtractResultUnreadableOutputKeepsFailure verifies the rule applies
// to passes only: a failed exit keeps its exit code and termination message
// when the logs cannot be read, since its verdict does not rest on them.
func TestExtractResultUnreadableOutputKeepsFailure(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := deployTestJobWithLogs(t, ns, testEntry(), scriptedLogs(logResponse{err: errLogsUnavailable}))
	now := metav1.Now()
	createPodForJob(t, ns, d.JobName(), corev1.PodStatus{
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: ValidatorContainerName,
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Message: "GPU count mismatch", StartedAt: now, FinishedAt: now},
			},
		}},
	})

	result := d.ExtractResult(context.Background())

	if result.ExitCode != 1 || result.CTRFStatus() != ctrf.StatusFailed {
		t.Errorf("ExitCode = %d, status %q, want the failure preserved", result.ExitCode, result.CTRFStatus())
	}
	if result.TerminationMsg != "GPU count mismatch" {
		t.Errorf("TerminationMsg = %q, want the container's own message", result.TerminationMsg)
	}
}

// TestHandleTimeoutUnreadableOutput applies the same rule on the timeout
// path: a container that finished with exit 0 while the wait failed is
// credited only from output that was read; a failed exit is preserved.
func TestHandleTimeoutUnreadableOutput(t *testing.T) {
	tests := []struct {
		name       string
		exitCode   int32
		wantExit   int32
		wantStatus string
		wantInMsg  string
	}{
		{"exit 0 renders other", 0, -1, ctrf.StatusOther, "result output unavailable"},
		{"exit 1 is preserved as failed", 1, 1, ctrf.StatusFailed, "killed by deadline"},
		{"exit 137 is preserved as other", 137, 137, ctrf.StatusOther, "killed by deadline"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := createUniqueNamespace(t)
			d := deployTestJobWithLogs(t, ns, testEntry(), scriptedLogs(logResponse{err: errLogsUnavailable}))
			now := metav1.Now()
			createPodForJob(t, ns, d.JobName(), corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: ValidatorContainerName,
					State: corev1.ContainerState{
						Terminated: &corev1.ContainerStateTerminated{ExitCode: tt.exitCode, Message: "killed by deadline", StartedAt: now, FinishedAt: now},
					},
				}},
			})

			result := d.HandleTimeout(context.Background(), context.DeadlineExceeded)

			if result.ExitCode != tt.wantExit || result.CTRFStatus() != tt.wantStatus {
				t.Errorf("ExitCode = %d, status %q, want %d/%q", result.ExitCode, result.CTRFStatus(), tt.wantExit, tt.wantStatus)
			}
			if !strings.Contains(result.TerminationMsg, tt.wantInMsg) {
				t.Errorf("TerminationMsg = %q, want substring %q", result.TerminationMsg, tt.wantInMsg)
			}
		})
	}
}

// TestReadValidatorLogsContextDoneSkipsRetry verifies the retry pause is
// bounded by the context: a context already done returns the first read's
// error without waiting out the delay.
func TestReadValidatorLogsContextDoneSkipsRetry(t *testing.T) {
	logs := scriptedLogs(logResponse{err: errLogsUnavailable})
	d := NewDeployer(Config{Namespace: "ns", LogReader: logs.read})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	_, attempts, err := d.readValidatorLogs(ctx, "pod")
	if !stderrors.Is(err, errLogsUnavailable) {
		t.Errorf("readValidatorLogs() error = %v, want the read error", err)
	}
	if logs.attempts != 1 || attempts != 1 {
		t.Errorf("log read attempts = %d (reported %d), want 1 with a done context", logs.attempts, attempts)
	}
	if elapsed := time.Since(start); elapsed >= defaults.ValidatorLogReadRetryDelay {
		t.Errorf("readValidatorLogs() waited %v, want the pause skipped", elapsed)
	}
}

func TestExtractResultTerminatedPass(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := deployTestJob(t, ns, testEntry())

	now := metav1.Now()
	start := metav1.NewTime(now.Add(-15 * time.Second))
	createPodForJob(t, ns, d.JobName(), corev1.PodStatus{
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: ValidatorContainerName,
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{
					ExitCode:   0,
					Message:    "all checks passed",
					StartedAt:  start,
					FinishedAt: now,
				},
			},
		}},
	})

	result := d.ExtractResult(context.Background())

	if result.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0", result.ExitCode)
	}
	if result.TerminationMsg != "all checks passed" {
		t.Errorf("TerminationMsg = %q, want %q", result.TerminationMsg, "all checks passed")
	}
	if result.CTRFStatus() != ctrf.StatusPassed {
		t.Errorf("CTRFStatus = %q, want %q", result.CTRFStatus(), ctrf.StatusPassed)
	}
	if result.Duration < 14*time.Second || result.Duration > 16*time.Second {
		t.Errorf("Duration = %v, want ~15s", result.Duration)
	}
}

func TestExtractResultTerminatedFail(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := deployTestJob(t, ns, testEntry())

	createPodForJob(t, ns, d.JobName(), corev1.PodStatus{
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: ValidatorContainerName,
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{
					ExitCode: 1,
					Message:  "DaemonSet check failed",
				},
			},
		}},
	})

	result := d.ExtractResult(context.Background())

	if result.ExitCode != 1 {
		t.Errorf("ExitCode = %d, want 1", result.ExitCode)
	}
	if result.CTRFStatus() != ctrf.StatusFailed {
		t.Errorf("CTRFStatus = %q, want %q", result.CTRFStatus(), ctrf.StatusFailed)
	}
	if result.TerminationMsg != "DaemonSet check failed" {
		t.Errorf("TerminationMsg = %q", result.TerminationMsg)
	}
	if !result.FromContainer {
		t.Error("FromContainer = false, want the container's own exit code marked")
	}
}

func TestExtractResultTerminatedSkip(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := deployTestJob(t, ns, testEntry())

	createPodForJob(t, ns, d.JobName(), corev1.PodStatus{
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: ValidatorContainerName,
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{
					ExitCode: 2,
				},
			},
		}},
	})

	result := d.ExtractResult(context.Background())

	if result.ExitCode != 2 {
		t.Errorf("ExitCode = %d, want 2", result.ExitCode)
	}
	if result.CTRFStatus() != ctrf.StatusSkipped {
		t.Errorf("CTRFStatus = %q, want %q", result.CTRFStatus(), ctrf.StatusSkipped)
	}
}

func TestExtractResultOOMKilled(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := deployTestJob(t, ns, testEntry())

	createPodForJob(t, ns, d.JobName(), corev1.PodStatus{
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: ValidatorContainerName,
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{
					ExitCode: 137,
					Reason:   "OOMKilled",
				},
			},
		}},
	})

	result := d.ExtractResult(context.Background())

	if result.ExitCode != 137 {
		t.Errorf("ExitCode = %d, want 137", result.ExitCode)
	}
	if result.CTRFStatus() != ctrf.StatusOther {
		t.Errorf("CTRFStatus = %q, want %q", result.CTRFStatus(), ctrf.StatusOther)
	}
	if result.TerminationMsg != "Container OOMKilled" {
		t.Errorf("TerminationMsg = %q, want %q", result.TerminationMsg, "Container OOMKilled")
	}
}

func TestExtractResultWaiting(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := deployTestJob(t, ns, testEntry())

	createPodForJob(t, ns, d.JobName(), corev1.PodStatus{
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: ValidatorContainerName,
			State: corev1.ContainerState{
				Waiting: &corev1.ContainerStateWaiting{
					Reason:  "ImagePullBackOff",
					Message: "Back-off pulling image",
				},
			},
		}},
	})

	result := d.ExtractResult(context.Background())

	if result.ExitCode != -1 {
		t.Errorf("ExitCode = %d, want -1", result.ExitCode)
	}
	if result.CTRFStatus() != ctrf.StatusOther {
		t.Errorf("CTRFStatus = %q, want %q", result.CTRFStatus(), ctrf.StatusOther)
	}
	if result.TerminationMsg != "ImagePullBackOff: Back-off pulling image" {
		t.Errorf("TerminationMsg = %q", result.TerminationMsg)
	}
}

func TestExtractResultRunning(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := deployTestJob(t, ns, testEntry())

	createPodForJob(t, ns, d.JobName(), corev1.PodStatus{
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: ValidatorContainerName,
			State: corev1.ContainerState{
				Running: &corev1.ContainerStateRunning{},
			},
		}},
	})

	result := d.ExtractResult(context.Background())

	if result.ExitCode != -1 {
		t.Errorf("ExitCode = %d, want -1", result.ExitCode)
	}
	if result.TerminationMsg != "container still running after wait completed" {
		t.Errorf("TerminationMsg = %q", result.TerminationMsg)
	}
}

func TestExtractResultValidatorContainerNotFound(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := deployTestJob(t, ns, testEntry())

	createPodForJob(t, ns, d.JobName(), corev1.PodStatus{
		ContainerStatuses: []corev1.ContainerStatus{},
	})

	result := d.ExtractResult(context.Background())

	if result.ExitCode != -1 {
		t.Errorf("ExitCode = %d, want -1", result.ExitCode)
	}
	if !strings.Contains(result.TerminationMsg, ValidatorContainerName) {
		t.Errorf("TerminationMsg = %q, want message containing %q", result.TerminationMsg, ValidatorContainerName)
	}
	if !strings.Contains(result.TerminationMsg, "not found") {
		t.Errorf("TerminationMsg = %q, want message containing 'not found'", result.TerminationMsg)
	}
}

func TestExtractResultPodNotFound(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := deployTestJob(t, ns, testEntry())
	// No pod created — simulates external deletion

	result := d.ExtractResult(context.Background())

	if result.ExitCode != -1 {
		t.Errorf("ExitCode = %d, want -1", result.ExitCode)
	}
	if result.CTRFStatus() != ctrf.StatusOther {
		t.Errorf("CTRFStatus = %q, want %q", result.CTRFStatus(), ctrf.StatusOther)
	}
	if result.TerminationMsg == "" {
		t.Error("TerminationMsg should contain pod not found message")
	}
	if !strings.Contains(result.TerminationMsg, "pod not found for Job") {
		t.Errorf("TerminationMsg = %q, want the original pod-not-found wording when the Job carries no Failed condition", result.TerminationMsg)
	}
}

// setJobFailedCondition stamps a terminal Failed condition on the deployed Job,
// standing in for the Job controller (envtest runs no controller-manager).
func setJobFailedCondition(t *testing.T, ns, jobName, reason, message string) {
	t.Helper()
	job, err := testClientset.BatchV1().Jobs(ns).Get(context.Background(), jobName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to get Job %s: %v", jobName, err)
	}
	// The apiserver rejects Failed=True without a preceding FailureTarget=True
	// and without startTime, mirroring the real controller's two-step
	// termination.
	now := metav1.Now()
	job.Status.StartTime = &now
	job.Status.Conditions = append(job.Status.Conditions,
		batchv1.JobCondition{
			Type:    batchv1.JobFailureTarget,
			Status:  corev1.ConditionTrue,
			Reason:  reason,
			Message: message,
		},
		batchv1.JobCondition{
			Type:    batchv1.JobFailed,
			Status:  corev1.ConditionTrue,
			Reason:  reason,
			Message: message,
		},
	)
	if _, err := testClientset.BatchV1().Jobs(ns).UpdateStatus(context.Background(), job, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("failed to update Job status: %v", err)
	}
}

// TestExtractResultPodNotFoundDeadlineExceeded covers issue #2186: a validator
// Job killed on activeDeadlineSeconds has its pod deleted by the Job
// controller, so the pod lookup finds nothing. Every case must be reported as a
// failed check naming the deadline, not an inconclusive "pod not found".
//
// Each subtest creates its own namespace and Job rather than sharing a fixture:
// the catalog timeout is a per-case input baked into the deployed Job, and the
// condition is stamped on that specific Job's status.
func TestExtractResultPodNotFoundDeadlineExceeded(t *testing.T) {
	tests := []struct {
		name            string
		timeout         time.Duration // 0 exercises the runPhase default fallback
		condMessage     string
		wantContains    []string
		wantNotContains []string
	}{
		{
			name:        "names the deadline, reason and controller message",
			timeout:     2 * time.Minute,
			condMessage: "Job was active longer than specified deadline",
			wantContains: []string{
				"Job condition Failed/DeadlineExceeded: Job was active longer than specified deadline",
				// Pins the neutral phrasing: ErrCodeNotFound does not establish
				// WHY the pod is gone, so the message must not name a cause.
				"no pod remains for it",
			},
			wantNotContains: []string{"pod not found for Job", "the Job controller deleted the pod"},
		},
		{
			name:         "unpinned catalog timeout reports the default, not 0s",
			timeout:      0,
			condMessage:  "Job was active longer than specified deadline",
			wantContains: []string{"Job condition Failed/DeadlineExceeded: Job was active longer than specified deadline"},
		},
		{
			// The reason substitutes for an empty message, so the rendered
			// detail repeats it. Asserting the full "reason: reason" phrase is
			// what makes this case meaningful — a bare "DeadlineExceeded" is
			// already present in the Failed/<reason> prefix, so the fallback
			// could be deleted without failing the test.
			name:         "empty controller message falls back to the reason",
			timeout:      2 * time.Minute,
			condMessage:  "",
			wantContains: []string{"Job condition Failed/DeadlineExceeded: DeadlineExceeded)"},
		},
		{
			// Whitespace-only is what makes the TrimSpace load-bearing: a bare
			// `cond.Message == ""` check would render "Failed/DeadlineExceeded:
			// (   )" here instead of falling back to the reason.
			name:         "whitespace-only controller message falls back to the reason",
			timeout:      2 * time.Minute,
			condMessage:  "   ",
			wantContains: []string{"Job condition Failed/DeadlineExceeded: DeadlineExceeded)"},
		},
		{
			// BuildJobPlan truncates the catalog timeout with
			// int64(timeout.Seconds()), so the Job's activeDeadlineSeconds is
			// 90s here. Reporting the raw 1m30.5s would name a deadline
			// Kubernetes never enforced.
			name:            "sub-second precision reports the truncated deadline the Job enforced",
			timeout:         90500 * time.Millisecond,
			condMessage:     "Job was active longer than specified deadline",
			wantContains:    []string{"1m30s"},
			wantNotContains: []string{"1m30.5s"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := createUniqueNamespace(t)
			entry := testEntry()
			entry.Timeout = tt.timeout
			d := deployTestJob(t, ns, entry)
			// No pod created — the Job controller deleted it on deadline expiry.
			setJobFailedCondition(t, ns, d.JobName(), batchv1.JobReasonDeadlineExceeded, tt.condMessage)

			result := d.ExtractResult(context.Background())

			if result.ExitCode != 1 {
				t.Errorf("ExitCode = %d, want 1", result.ExitCode)
			}
			if result.CTRFStatus() != ctrf.StatusFailed {
				t.Errorf("CTRFStatus = %q, want %q", result.CTRFStatus(), ctrf.StatusFailed)
			}
			if result.FromContainer {
				t.Error("FromContainer = true for an outcome derived from the Job's deadline")
			}
			if got := result.Extra[ctrf.ExtraKeyFailReason]; got != ctrf.FailReasonDeadlineExceeded {
				t.Errorf("failReason = %q, want %q", got, ctrf.FailReasonDeadlineExceeded)
			}
			// The message must name BOTH clocks: the deadline Kubernetes
			// enforced (now the Job deadline) and the check's own budget from
			// the catalog. Naming only one leaves an operator comparing an 11m30s
			// message against an 8m catalog entry.
			want := tt.timeout
			if want == 0 {
				want = defaults.ValidatorDefaultTimeout
			}
			checkBudget := (time.Duration(int64(want.Seconds())) * time.Second)
			wantDeadline := v1.JobDeadlineFor(checkBudget).String()
			if !strings.Contains(result.TerminationMsg, wantDeadline) {
				t.Errorf("TerminationMsg = %q, want it to name the enforced deadline %s", result.TerminationMsg, wantDeadline)
			}
			if !strings.Contains(result.TerminationMsg, checkBudget.String()) {
				t.Errorf("TerminationMsg = %q, want it to name the check budget %s", result.TerminationMsg, checkBudget)
			}
			for _, want := range tt.wantContains {
				if !strings.Contains(result.TerminationMsg, want) {
					t.Errorf("TerminationMsg = %q, want it to contain %q", result.TerminationMsg, want)
				}
			}
			for _, notWant := range tt.wantNotContains {
				if strings.Contains(result.TerminationMsg, notWant) {
					t.Errorf("TerminationMsg = %q, should not contain %q", result.TerminationMsg, notWant)
				}
			}
		})
	}
}

// TestExtractResultPodNotFoundJobFailedConditionFalse pins the
// Status == ConditionTrue guard in jobFailedCondition. A JobFailed condition
// stamped False is not a terminal failure, so it must not license a
// DeadlineExceeded verdict — the original inconclusive pod-not-found wording
// stands. Without the status check this presence-only match would flip an
// exit -1 / other into a product exit 1 / failed.
func TestExtractResultPodNotFoundJobFailedConditionFalse(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := deployTestJob(t, ns, testEntry())
	// No pod created, and the Job carries a non-terminal Failed=False condition.
	job, err := testClientset.BatchV1().Jobs(ns).Get(context.Background(), d.JobName(), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("failed to get Job %s: %v", d.JobName(), err)
	}
	now := metav1.Now()
	job.Status.StartTime = &now
	job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{
		Type:    batchv1.JobFailed,
		Status:  corev1.ConditionFalse,
		Reason:  batchv1.JobReasonDeadlineExceeded,
		Message: "Job was active longer than specified deadline",
	})
	if _, err := testClientset.BatchV1().Jobs(ns).UpdateStatus(context.Background(), job, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("failed to update Job status: %v", err)
	}

	result := d.ExtractResult(context.Background())

	if result.ExitCode != -1 {
		t.Errorf("ExitCode = %d, want -1", result.ExitCode)
	}
	if result.CTRFStatus() != ctrf.StatusOther {
		t.Errorf("CTRFStatus = %q, want %q", result.CTRFStatus(), ctrf.StatusOther)
	}
	if !strings.Contains(result.TerminationMsg, "pod not found for Job") {
		t.Errorf("TerminationMsg = %q, want the original pod-not-found wording for a Failed=False condition", result.TerminationMsg)
	}
}

// TestExtractResultPodNotFoundJobAlreadyReaped proves diagnosis is never
// blocked on the extra Job Get succeeding: with the Job itself gone, the
// original pod-not-found wording and StatusOther are preserved.
func TestExtractResultPodNotFoundJobAlreadyReaped(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := deployTestJob(t, ns, testEntry())
	d.jobName = "no-such-job"

	result := d.ExtractResult(context.Background())

	if result.ExitCode != -1 {
		t.Errorf("ExitCode = %d, want -1", result.ExitCode)
	}
	if result.CTRFStatus() != ctrf.StatusOther {
		t.Errorf("CTRFStatus = %q, want %q", result.CTRFStatus(), ctrf.StatusOther)
	}
	if !strings.Contains(result.TerminationMsg, "pod not found for Job no-such-job") {
		t.Errorf("TerminationMsg = %q, want the original pod-not-found wording", result.TerminationMsg)
	}
}

// TestExtractResultPodNotFoundBoundsConditionText proves an oversized Job
// condition message cannot bypass ValidatorMaxTerminationMsgBytes on its way
// into the CTRF result and the ConfigMap that carries it — the pod-status
// branch already bounds its own message, and this path must not be the gap.
func TestExtractResultPodNotFoundBoundsConditionText(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := deployTestJob(t, ns, testEntry())
	huge := strings.Repeat("x", defaults.ValidatorMaxTerminationMsgBytes*2)
	setJobFailedCondition(t, ns, d.JobName(), batchv1.JobReasonDeadlineExceeded, huge)

	result := d.ExtractResult(context.Background())

	if len(result.TerminationMsg) > defaults.ValidatorMaxTerminationMsgBytes+truncationSuffixSlack {
		t.Errorf("TerminationMsg is %d bytes, want it bounded near %d",
			len(result.TerminationMsg), defaults.ValidatorMaxTerminationMsgBytes)
	}
	if !strings.Contains(result.TerminationMsg, "truncated") {
		// Bounded preview: this branch runs precisely when the message is not
		// what was expected, so it must not assume a minimum length — an
		// unguarded slice would panic on a short message and hide the very
		// regression the assertion exists to report.
		preview := result.TerminationMsg
		if len(preview) > 80 {
			preview = preview[:80]
		}
		t.Errorf("TerminationMsg = %q..., want a truncation suffix", preview)
	}
}

// truncationSuffixSlack allows for the "... [truncated N bytes]" suffix
// boundTerminationMsg appends past the cap, matching how the pod-status branch
// behaves.
const truncationSuffixSlack = 64

// TestExtractResultPodListFailsStaysInconclusive is the control for the
// fail-closed lookup rule: when the pod List itself fails, absence was never
// established, so even a terminal Failed/DeadlineExceeded Job must NOT be
// promoted to a definitive verdict. An apiserver hiccup stays StatusOther.
func TestExtractResultPodListFailsStaysInconclusive(t *testing.T) {
	deadlineJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default"},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{{
				Type:    batchv1.JobFailed,
				Status:  corev1.ConditionTrue,
				Reason:  batchv1.JobReasonDeadlineExceeded,
				Message: "Job was active longer than specified deadline",
			}},
		},
	}
	//nolint:staticcheck // SA1019: fake.NewSimpleClientset is sufficient for tests
	client := fake.NewSimpleClientset(deadlineJob)
	client.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewInternalError(stderrors.New("apiserver hiccup"))
	})

	d := NewDeployer(Config{Clientset: client, Namespace: "default", Entry: testEntry()})
	d.jobName = "j"

	result := d.ExtractResult(context.Background())

	if result.ExitCode != -1 {
		t.Errorf("ExitCode = %d, want -1 — a failed List establishes no absence", result.ExitCode)
	}
	if result.CTRFStatus() != ctrf.StatusOther {
		t.Errorf("CTRFStatus = %q, want %q", result.CTRFStatus(), ctrf.StatusOther)
	}
	// Anchored on the Job-condition diagnosis itself, not on any one phrase
	// inside it: the message wording is free to change, but a failed List must
	// never reach the deadline verdict at all.
	if strings.Contains(result.TerminationMsg, "Job condition Failed/") {
		t.Errorf("TerminationMsg = %q, must not render the deadline verdict for a pod whose absence was never confirmed", result.TerminationMsg)
	}
}

// TestExtractResultPodNotFoundOtherJobFailure proves a non-deadline Job
// failure surfaces its reason for diagnosis while staying StatusOther — with
// the pod gone, the container's own verdict is genuinely unknown.
func TestExtractResultPodNotFoundOtherJobFailure(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := deployTestJob(t, ns, testEntry())
	setJobFailedCondition(t, ns, d.JobName(), batchv1.JobReasonBackoffLimitExceeded, "Job has reached the specified backoff limit")

	result := d.ExtractResult(context.Background())

	if result.ExitCode != -1 {
		t.Errorf("ExitCode = %d, want -1", result.ExitCode)
	}
	if result.CTRFStatus() != ctrf.StatusOther {
		t.Errorf("CTRFStatus = %q, want %q", result.CTRFStatus(), ctrf.StatusOther)
	}
	for _, want := range []string{"BackoffLimitExceeded", "Job has reached the specified backoff limit"} {
		if !strings.Contains(result.TerminationMsg, want) {
			t.Errorf("TerminationMsg = %q, want it to contain %q", result.TerminationMsg, want)
		}
	}
}

func TestExtractResultPreservesNameAndPhase(t *testing.T) {
	ns := createUniqueNamespace(t)
	entry := testEntry()
	d := deployTestJob(t, ns, entry)

	createPodForJob(t, ns, d.JobName(), corev1.PodStatus{
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: ValidatorContainerName,
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{ExitCode: 0},
			},
		}},
	})

	result := d.ExtractResult(context.Background())

	if result.Name != entry.Name {
		t.Errorf("Name = %q, want %q", result.Name, entry.Name)
	}
	if result.Phase != entry.Phase {
		t.Errorf("Phase = %q, want %q", result.Phase, entry.Phase)
	}
}

func TestExtractResultPodNotFoundOnlyUsesAppliedJobCondition(t *testing.T) {
	const message = "confirmed Job failure"
	for _, tt := range []struct {
		name string
		uid  types.UID
		want string
	}{
		{"applied Job", "applied", message},
		{"replacement Job", "replacement", "pod not found for Job"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			job := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default", UID: tt.uid},
				Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
					Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
					Reason: batchv1.JobReasonBackoffLimitExceeded, Message: message,
				}}},
			}
			d := NewDeployer(Config{Clientset: fake.NewClientset(job), Namespace: job.Namespace})
			d.jobName, d.jobUID = job.Name, "applied"
			result := d.ExtractResult(t.Context())
			if result.CTRFStatus() != ctrf.StatusOther || !strings.Contains(result.TerminationMsg, tt.want) {
				t.Fatalf("result = %+v, want an inconclusive result containing %q", result, tt.want)
			}
			if tt.uid != d.jobUID && strings.Contains(result.TerminationMsg, message) {
				t.Errorf("result contains the replacement Job's failure: %q", result.TerminationMsg)
			}
		})
	}
}

func TestHandleTimeoutUsesOnlyResultsFromAnUnconflictedJob(t *testing.T) {
	for _, tt := range []struct {
		name     string
		ownerUID types.UID
		cause    error
		want     string
	}{
		{"applied pod after identity conflict", "applied", errors.New(errors.ErrCodeConflict, "Job was replaced"), "[CONFLICT] Job was replaced"},
		{"replacement pod after timeout", "replacement", context.DeadlineExceeded, "timeout"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			owner := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default", UID: tt.ownerUID}}
			passed := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "passed-pod", Namespace: owner.Namespace,
					Labels:          map[string]string{"batch.kubernetes.io/job-name": owner.Name},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(owner, batchv1.SchemeGroupVersion.WithKind("Job"))},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodSucceeded,
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:  ValidatorContainerName,
						State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: "pod passed"}},
					}},
				},
			}
			cs := fake.NewClientset(passed)
			d := NewDeployer(Config{Clientset: cs, Namespace: owner.Namespace})
			d.jobName, d.jobUID = owner.Name, "applied"
			got := d.HandleTimeout(t.Context(), tt.cause)
			if got.ExitCode != -1 || got.FromContainer || !strings.Contains(got.TerminationMsg, tt.want) {
				t.Errorf("timeout result = %+v, want a non-passing result describing %q", got, tt.want)
			}
			if tt.ownerUID == d.jobUID && strings.Contains(got.TerminationMsg, "pod never reached running state") {
				t.Errorf("message describes a confirmed absence after an identity conflict: %q", got.TerminationMsg)
			}
		})
	}
}

func TestHandleTimeoutPodNotFound(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := deployTestJob(t, ns, testEntry())

	result := d.HandleTimeout(context.Background(), context.DeadlineExceeded)

	if result.ExitCode != -1 {
		t.Errorf("ExitCode = %d, want -1", result.ExitCode)
	}
	if !strings.Contains(result.TerminationMsg, "pod never reached running state") ||
		strings.Contains(result.TerminationMsg, "could not be read") {

		t.Errorf("TerminationMsg = %q, want only the confirmed-absence wording", result.TerminationMsg)
	}
}

// TestHandleTimeoutContainerNotTerminated verifies that a validator whose
// container never reached a terminal state renders a message reflecting the
// ACTUAL wait cause: a genuine context-deadline expiry reports the configured
// timeout, while an infra/unavailable cause reports that failure verbatim and
// must NOT masquerade as the catalog timeout (issue #1966).
func TestHandleTimeoutContainerNotTerminated(t *testing.T) {
	tests := []struct {
		name          string
		cause         error
		wantContains  []string // substrings that MUST all appear
		wantExclusion string   // substring that must NOT appear
	}{
		{
			name:         "genuine deadline (stdlib sentinel)",
			cause:        context.DeadlineExceeded,
			wantContains: []string{"timeout: validator did not complete within"},
		},
		{
			name:         "genuine deadline (ErrCodeTimeout)",
			cause:        errors.New(errors.ErrCodeTimeout, "wait deadline exceeded"),
			wantContains: []string{"timeout: validator did not complete within"},
		},
		{
			name:         "nil cause falls back to timeout wording",
			cause:        nil,
			wantContains: []string{"timeout: validator did not complete within"},
		},
		{
			name:          "infra/unavailable cause is surfaced verbatim",
			cause:         errors.New(errors.ErrCodeUnavailable, "apiserver watch closed: connection refused"),
			wantContains:  []string{"validation failed:", "apiserver watch closed: connection refused"},
			wantExclusion: "timeout: validator did not complete within",
		},
		{
			// Production shape: WaitForJobTerminal wraps the context error under
			// ErrCodeTimeout — isDeadlineCause must see through the wrap chain.
			name:         "wrapped ErrCodeTimeout (production wait shape)",
			cause:        errors.Wrap(errors.ErrCodeTimeout, "waiting for job to reach a terminal state", context.DeadlineExceeded),
			wantContains: []string{"timeout: validator did not complete within"},
		},
		{
			// Production shape: a transient re-check Get failure classified as
			// ErrCodeUnavailable and wrapped by classifyReGetError — must render
			// verbatim, not as the catalog timeout.
			name:          "wrapped ErrCodeUnavailable (production resume shape)",
			cause:         errors.Wrap(errors.ErrCodeUnavailable, "job watch closed and Job re-check failed", stderrors.New("connection refused")),
			wantContains:  []string{"validation failed:", "connection refused"},
			wantExclusion: "timeout: validator did not complete within",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := createUniqueNamespace(t)
			d := deployTestJob(t, ns, testEntry())

			createPodForJob(t, ns, d.JobName(), corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: ValidatorContainerName,
					State: corev1.ContainerState{
						Running: &corev1.ContainerStateRunning{},
					},
				}},
			})

			result := d.HandleTimeout(context.Background(), tt.cause)

			if result.ExitCode != -1 {
				t.Errorf("ExitCode = %d, want -1", result.ExitCode)
			}
			for _, want := range tt.wantContains {
				if !strings.Contains(result.TerminationMsg, want) {
					t.Errorf("TerminationMsg = %q, want substring %q", result.TerminationMsg, want)
				}
			}
			if tt.wantExclusion != "" && strings.Contains(result.TerminationMsg, tt.wantExclusion) {
				t.Errorf("TerminationMsg = %q, must NOT contain %q", result.TerminationMsg, tt.wantExclusion)
			}
		})
	}
}

// TestHandleTimeoutContainerNotFoundReflectsCause verifies the validator-
// container-absent branch routes through the actual wait cause (issue #1976
// item 3): a genuine deadline still reports the configured timeout, while an
// infra/unavailable cause is surfaced verbatim rather than misreported as the
// catalog timeout. The container-contract detail is retained as a suffix in
// both cases.
func TestHandleTimeoutContainerNotFoundReflectsCause(t *testing.T) {
	tests := []struct {
		name          string
		cause         error
		wantContains  []string
		wantExclusion string
	}{
		{
			name:         "genuine deadline reports configured timeout",
			cause:        context.DeadlineExceeded,
			wantContains: []string{"timeout: validator did not complete within", "not found - validator package contract"},
		},
		{
			name:          "infra/unavailable cause surfaced verbatim",
			cause:         errors.New(errors.ErrCodeUnavailable, "apiserver watch closed: connection refused"),
			wantContains:  []string{"validation failed:", "apiserver watch closed: connection refused", "not found - validator package contract"},
			wantExclusion: "timeout: validator did not complete within",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := createUniqueNamespace(t)
			d := deployTestJob(t, ns, testEntry())

			// Pod exists but carries only a non-validator container status, so
			// pod.ContainerStatus reports the validator container as absent.
			createPodForJob(t, ns, d.JobName(), corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:  "sidecar",
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				}},
			})

			result := d.HandleTimeout(context.Background(), tt.cause)

			if result.ExitCode != -1 {
				t.Errorf("ExitCode = %d, want -1", result.ExitCode)
			}
			for _, want := range tt.wantContains {
				if !strings.Contains(result.TerminationMsg, want) {
					t.Errorf("TerminationMsg = %q, want substring %q", result.TerminationMsg, want)
				}
			}
			if tt.wantExclusion != "" && strings.Contains(result.TerminationMsg, tt.wantExclusion) {
				t.Errorf("TerminationMsg = %q, must NOT contain %q", result.TerminationMsg, tt.wantExclusion)
			}
		})
	}
}

// TestHandleTimeoutZeroTimeoutRendersDefault verifies that a catalog entry with
// no explicit timeout renders the effective default runPhase applies
// (ValidatorDefaultTimeout), not a misleading "within 0s".
func TestHandleTimeoutZeroTimeoutRendersDefault(t *testing.T) {
	entry := testEntry()
	entry.Timeout = 0

	ns := createUniqueNamespace(t)
	d := deployTestJob(t, ns, entry)
	createPodForJob(t, ns, d.JobName(), corev1.PodStatus{
		ContainerStatuses: []corev1.ContainerStatus{{
			Name:  ValidatorContainerName,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}},
	})

	result := d.HandleTimeout(context.Background(), context.DeadlineExceeded)

	wantTimeout := defaults.ValidatorDefaultTimeout.String()
	if !strings.Contains(result.TerminationMsg, wantTimeout) {
		t.Errorf("TerminationMsg = %q, want effective timeout %q", result.TerminationMsg, wantTimeout)
	}
	if strings.Contains(result.TerminationMsg, "within 0s") {
		t.Errorf("TerminationMsg = %q, must not render a bare 0s timeout", result.TerminationMsg)
	}
}

func TestHandleTimeoutContainerTerminated(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := deployTestJob(t, ns, testEntry())

	now := metav1.Now()
	start := metav1.NewTime(now.Add(-120 * time.Second))
	createPodForJob(t, ns, d.JobName(), corev1.PodStatus{
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: ValidatorContainerName,
			State: corev1.ContainerState{
				Terminated: &corev1.ContainerStateTerminated{
					ExitCode:   137,
					Message:    "killed by deadline",
					StartedAt:  start,
					FinishedAt: now,
				},
			},
		}},
	})

	result := d.HandleTimeout(context.Background(), context.DeadlineExceeded)

	if result.ExitCode != 137 {
		t.Errorf("ExitCode = %d, want 137", result.ExitCode)
	}
	if result.TerminationMsg != "killed by deadline" {
		t.Errorf("TerminationMsg = %q", result.TerminationMsg)
	}
	if !result.FromContainer {
		t.Error("FromContainer = false, want the container's own exit code marked")
	}
}

func TestExtractResultWithSidecar(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := deployTestJob(t, ns, testEntry())

	now := metav1.Now()
	start := metav1.NewTime(now.Add(-10 * time.Second))
	createPodForJob(t, ns, d.JobName(), corev1.PodStatus{
		ContainerStatuses: []corev1.ContainerStatus{
			{
				Name: "log-sidecar",
				State: corev1.ContainerState{
					Running: &corev1.ContainerStateRunning{},
				},
			},
			{
				Name: ValidatorContainerName,
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode:   0,
						Message:    "validation passed",
						StartedAt:  start,
						FinishedAt: now,
					},
				},
			},
		},
	})

	result := d.ExtractResult(context.Background())

	if result.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0", result.ExitCode)
	}
	if result.TerminationMsg != "validation passed" {
		t.Errorf("TerminationMsg = %q, want %q", result.TerminationMsg, "validation passed")
	}
	if result.CTRFStatus() != ctrf.StatusPassed {
		t.Errorf("CTRFStatus = %q, want %q", result.CTRFStatus(), ctrf.StatusPassed)
	}
}

func TestExtractResultSidecarOnlyNoValidator(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := deployTestJob(t, ns, testEntry())

	createPodForJob(t, ns, d.JobName(), corev1.PodStatus{
		ContainerStatuses: []corev1.ContainerStatus{
			{
				Name: "log-sidecar",
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode: 0,
						Message:  "sidecar terminated",
					},
				},
			},
		},
	})

	result := d.ExtractResult(context.Background())

	if result.ExitCode != -1 {
		t.Errorf("ExitCode = %d, want -1", result.ExitCode)
	}
	if !strings.Contains(result.TerminationMsg, ValidatorContainerName) {
		t.Errorf("TerminationMsg = %q, want message containing %q", result.TerminationMsg, ValidatorContainerName)
	}
	if !strings.Contains(result.TerminationMsg, "not found") {
		t.Errorf("TerminationMsg = %q, want message containing 'not found'", result.TerminationMsg)
	}
	if result.CTRFStatus() != ctrf.StatusOther {
		t.Errorf("CTRFStatus = %q, want %q", result.CTRFStatus(), ctrf.StatusOther)
	}
}

func TestHandleTimeoutWithSidecar(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := deployTestJob(t, ns, testEntry())

	now := metav1.Now()
	start := metav1.NewTime(now.Add(-120 * time.Second))
	createPodForJob(t, ns, d.JobName(), corev1.PodStatus{
		ContainerStatuses: []corev1.ContainerStatus{
			{
				Name: "log-sidecar",
				State: corev1.ContainerState{
					Running: &corev1.ContainerStateRunning{},
				},
			},
			{
				Name: ValidatorContainerName,
				State: corev1.ContainerState{
					Terminated: &corev1.ContainerStateTerminated{
						ExitCode:   137,
						Message:    "killed by deadline",
						StartedAt:  start,
						FinishedAt: now,
					},
				},
			},
		},
	})

	result := d.HandleTimeout(context.Background(), context.DeadlineExceeded)

	if result.ExitCode != 137 {
		t.Errorf("ExitCode = %d, want 137", result.ExitCode)
	}
	if result.TerminationMsg != "killed by deadline" {
		t.Errorf("TerminationMsg = %q", result.TerminationMsg)
	}
}

func TestHandleTimeoutSidecarOnlyNoValidator(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := deployTestJob(t, ns, testEntry())

	createPodForJob(t, ns, d.JobName(), corev1.PodStatus{
		ContainerStatuses: []corev1.ContainerStatus{
			{
				Name: "log-sidecar",
				State: corev1.ContainerState{
					Running: &corev1.ContainerStateRunning{},
				},
			},
		},
	})

	result := d.HandleTimeout(context.Background(), context.DeadlineExceeded)

	if result.ExitCode != -1 {
		t.Errorf("ExitCode = %d, want -1", result.ExitCode)
	}
	if !strings.Contains(result.TerminationMsg, ValidatorContainerName) {
		t.Errorf("TerminationMsg = %q, want message containing %q", result.TerminationMsg, ValidatorContainerName)
	}
	if !strings.Contains(result.TerminationMsg, "not found") {
		t.Errorf("TerminationMsg = %q, want message containing 'not found'", result.TerminationMsg)
	}
}

func TestParseExtraSentinels(t *testing.T) {
	const p = ctrf.ExtraLinePrefix
	tests := []struct {
		name        string
		logs        string
		wantCleaned string
		wantExtra   map[string]string
	}{
		{
			name:        "no sentinel leaves logs intact and extra nil",
			logs:        "Found 2 GPU node(s):\nAll OK",
			wantCleaned: "Found 2 GPU node(s):\nAll OK",
			wantExtra:   nil,
		},
		{
			name:        "valid sentinel populates extra and is stripped",
			logs:        "Found 2 GPU node(s):\n" + p + `{"nodesValidated":"1","nodesTotal":"2"}` + "\nSuccessfully verified",
			wantCleaned: "Found 2 GPU node(s):\nSuccessfully verified",
			wantExtra:   map[string]string{"nodesValidated": "1", "nodesTotal": "2"},
		},
		{
			name:        "malformed sentinel drops extra but is still stripped",
			logs:        "line before\n" + p + `{"nodesValidated":` + "\nline after",
			wantCleaned: "line before\nline after",
			wantExtra:   nil,
		},
		{
			name:        "repeated key: later value wins",
			logs:        p + `{"skipReason":"stale"}` + "\nwork\n" + p + `{"skipReason":"nodes-busy"}`,
			wantCleaned: "work",
			wantExtra:   map[string]string{"skipReason": "nodes-busy"},
		},
		{
			name:        "distinct keys across sentinels are merged",
			logs:        p + `{"runtimeSource":"cluster-capability"}` + "\nwork\n" + p + `{"achievedGbps":"305.4","workerNodes":"2"}`,
			wantCleaned: "work",
			wantExtra:   map[string]string{"runtimeSource": "cluster-capability", "achievedGbps": "305.4", "workerNodes": "2"},
		},
		{
			name:        "partial overlap keeps earlier keys and updates repeated ones",
			logs:        p + `{"nodesValidated":"0","nodesTotal":"2"}` + "\n" + p + `{"draReady":"8"}` + "\n" + p + `{"nodesValidated":"2","nodesTotal":"2"}`,
			wantCleaned: "",
			wantExtra:   map[string]string{"nodesValidated": "2", "nodesTotal": "2", "draReady": "8"},
		},
		{
			name:        "valid then malformed: last valid payload is kept",
			logs:        p + `{"nodesValidated":"1","nodesTotal":"2"}` + "\nwork\n" + p + `{"nodesValidated":`,
			wantCleaned: "work",
			wantExtra:   map[string]string{"nodesValidated": "1", "nodesTotal": "2"},
		},
		{
			name:        "empty-object sentinel yields nil extra",
			logs:        "work\n" + p + `{}`,
			wantCleaned: "work",
			wantExtra:   nil,
		},
		{
			// Only the orchestrator records failReason.
			name:        "printed failReason is dropped",
			logs:        p + `{"failReason":"deadline-exceeded","nodesTotal":"2"}` + "\nwork",
			wantCleaned: "work",
			wantExtra:   map[string]string{"nodesTotal": "2"},
		},
		{
			name:        "printed failReason alone yields nil extra",
			logs:        "work\n" + p + `{"failReason":"deadline-exceeded"}`,
			wantCleaned: "work",
			wantExtra:   nil,
		},
		{
			// Prefix mid-line (not line-initial) is human stdout, never parsed.
			name:        "prefix mid-line is kept, not stripped",
			logs:        "note: " + p + "appears mid-line\nreal",
			wantCleaned: "note: " + p + "appears mid-line\nreal",
			wantExtra:   nil,
		},
		{
			// The prefix requires its trailing space: a line-initial "##AICR-EXTRA##"
			// without the space is not a sentinel and stays in stdout.
			name:        "prefix without trailing space is not a sentinel",
			logs:        p + `{"skipReason":"nodes-busy"}` + "\n" + `##AICR-EXTRA##nospace`,
			wantCleaned: `##AICR-EXTRA##nospace`,
			wantExtra:   map[string]string{"skipReason": "nodes-busy"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cleaned, s := parseSentinels(tt.logs)
			extra := s.extra
			if cleaned != tt.wantCleaned {
				t.Errorf("cleaned = %q, want %q", cleaned, tt.wantCleaned)
			}
			if len(extra) != len(tt.wantExtra) {
				t.Fatalf("extra = %v, want %v", extra, tt.wantExtra)
			}
			for k, v := range tt.wantExtra {
				if extra[k] != v {
					t.Errorf("extra[%q] = %q, want %q", k, extra[k], v)
				}
			}
		})
	}
}

func TestProcessValidatorLogs(t *testing.T) {
	const p = ctrf.ExtraLinePrefix
	// Emit the sentinel AFTER more than ValidatorMaxStdoutLines of output: the
	// invariant is that Extra is parsed from the full logs before truncation, so
	// a parse-after-truncate regression would silently drop this evidence.
	var b strings.Builder
	for i := range defaults.ValidatorMaxStdoutLines + 100 {
		fmt.Fprintf(&b, "log line %d\n", i)
	}
	b.WriteString(p + `{"nodesValidated":"1","nodesTotal":"2"}`)

	s, stdout := processValidatorLogs(b.String())
	extra := s.extra

	if extra["nodesValidated"] != "1" || extra["nodesTotal"] != "2" {
		t.Fatalf("late sentinel beyond truncation window was lost: extra=%v", extra)
	}
	if len(stdout) > defaults.ValidatorMaxStdoutLines {
		t.Errorf("stdout not truncated: %d lines > max %d", len(stdout), defaults.ValidatorMaxStdoutLines)
	}
	for _, line := range stdout {
		if strings.Contains(line, p) {
			t.Errorf("sentinel transport line leaked into stdout: %q", line)
		}
	}
}

func TestFilterStdoutLines(t *testing.T) {
	tests := []struct {
		name       string
		lines      []string
		maxLineLen int
		want       []string
	}{
		{
			name:       "empty input",
			lines:      []string{},
			maxLineLen: 100,
			want:       []string{},
		},
		{
			name:       "nil input",
			lines:      nil,
			maxLineLen: 100,
			want:       nil,
		},
		{
			name: "lines below max length pass through",
			lines: []string{
				`time=2026-03-10T10:00:00Z level=INFO msg="check started"`,
				`time=2026-03-10T10:00:01Z level=INFO msg="check completed"`,
			},
			maxLineLen: 512,
			want: []string{
				`time=2026-03-10T10:00:00Z level=INFO msg="check started"`,
				`time=2026-03-10T10:00:01Z level=INFO msg="check completed"`,
			},
		},
		{
			name: "long line gets truncated with suffix",
			lines: []string{
				"short line",
				strings.Repeat("x", 600),
			},
			maxLineLen: 100,
			want: []string{
				"short line",
				strings.Repeat("x", 100) + "... [truncated 500 chars]",
			},
		},
		{
			name: "line exactly at max length not truncated",
			lines: []string{
				strings.Repeat("a", 100),
			},
			maxLineLen: 100,
			want: []string{
				strings.Repeat("a", 100),
			},
		},
		{
			name: "line one over max length truncated",
			lines: []string{
				strings.Repeat("b", 101),
			},
			maxLineLen: 100,
			want: []string{
				strings.Repeat("b", 100) + "... [truncated 1 chars]",
			},
		},
		{
			name: "multiple long lines all truncated",
			lines: []string{
				strings.Repeat("a", 200),
				"ok",
				strings.Repeat("b", 300),
			},
			maxLineLen: 50,
			want: []string{
				strings.Repeat("a", 50) + "... [truncated 150 chars]",
				"ok",
				strings.Repeat("b", 50) + "... [truncated 250 chars]",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := filterStdoutLines(tt.lines, tt.maxLineLen)

			if len(got) != len(tt.want) {
				t.Fatalf("filterStdoutLines() returned %d lines, want %d\ngot:  %v\nwant: %v",
					len(got), len(tt.want), got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("line[%d]:\n  got:  %q\n  want: %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestBoundTerminationMsg(t *testing.T) {
	tests := []struct {
		name          string
		msg           string
		maxBytes      int
		wantContains  string // substring that must appear (empty = none)
		wantPrefixLen int    // exact retained prefix length, 0 = only bounded check
	}{
		{
			name:     "under limit passes through unchanged",
			msg:      "container exited with code 1",
			maxBytes: 4096,
		},
		{
			name:     "exactly at limit passes through unchanged",
			msg:      strings.Repeat("x", 100),
			maxBytes: 100,
		},
		{
			name:         "over limit is truncated with byte-count suffix",
			msg:          strings.Repeat("y", 5000),
			maxBytes:     4096,
			wantContains: "... [truncated 904 bytes]",
		},
		{
			// Cut lands mid-rune: "€" is 3 bytes, so a maxBytes that splits it
			// must trim back to the rune boundary and never emit an invalid rune.
			// Only the 1-byte partial is dropped (10 → 9), nothing more.
			name:          "cut mid multibyte rune trims to boundary",
			msg:           strings.Repeat("€", 10), // 30 bytes
			maxBytes:      10,                      // splits the 4th rune (bytes 9-11)
			wantContains:  "... [truncated",
			wantPrefixLen: 9,
		},
		{
			// Regression for #1976: an invalid UTF-8 byte (0xFF) sits well before
			// maxBytes. The old whole-prefix validation trimmed head to empty and
			// kept only the suffix; the readable prefix — including the earlier
			// invalid byte — must survive.
			name:          "invalid byte before cut preserves prefix",
			msg:           "ok\xffmore" + strings.Repeat("z", 5000),
			maxBytes:      100,
			wantContains:  "... [truncated",
			wantPrefixLen: 100,
		},
		{
			// A complete-but-invalid byte (0xFF) landing exactly at maxBytes-1 is
			// NOT a cut-split partial rune — it is a full width-1 error rune that
			// was in the original message, so it must be preserved, not trimmed.
			// DecodeLastRuneInString alone cannot tell it apart from an incomplete
			// sequence; the FullRuneInString guard is what keeps the full prefix.
			name:          "invalid byte at boundary is preserved",
			msg:           strings.Repeat("a", 99) + "\xff" + strings.Repeat("z", 50),
			maxBytes:      100,
			wantContains:  "... [truncated",
			wantPrefixLen: 100,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := boundTerminationMsg(tt.msg, tt.maxBytes)
			if len(tt.msg) <= tt.maxBytes {
				if got != tt.msg {
					t.Errorf("expected passthrough, got %q", got)
				}
				return
			}
			// A valid-UTF-8 input must stay valid after trimming only a trailing
			// partial rune; an input already carrying invalid bytes is preserved
			// verbatim, so validity is not required there.
			if utf8.ValidString(tt.msg) && !utf8.ValidString(got) {
				t.Errorf("truncated output is not valid UTF-8: %q", got)
			}
			if tt.wantContains != "" && !strings.Contains(got, tt.wantContains) {
				t.Errorf("output missing suffix %q, got %q", tt.wantContains, got)
			}
			// The readable prefix (everything before the truncation suffix) must
			// survive. A regression that validates the whole prefix and trims it
			// to empty would leave only the suffix — assert the prefix is
			// non-empty and that at most an incomplete trailing rune (< UTFMax
			// bytes) was trimmed back from maxBytes, not the entire message.
			suffixIdx := strings.LastIndex(got, "... [truncated")
			if suffixIdx <= 0 {
				t.Fatalf("readable prefix was discarded, got only the suffix: %q", got)
			}
			if tt.wantPrefixLen != 0 && suffixIdx != tt.wantPrefixLen {
				t.Errorf("retained prefix = %d bytes, want %d", suffixIdx, tt.wantPrefixLen)
			}
			if trimmed := tt.maxBytes - suffixIdx; trimmed < 0 || trimmed >= utf8.UTFMax {
				t.Errorf("trimmed %d bytes back from maxBytes=%d; want an incomplete-rune trim (0..%d)",
					trimmed, tt.maxBytes, utf8.UTFMax-1)
			}
		})
	}
}

func TestParseProvenanceSentinel(t *testing.T) {
	const p = ctrf.ProvenanceLinePrefix
	const x = ctrf.ExtraLinePrefix
	good := p + `{"shippedDigest":"aa","derivedDigest":"bb","inheritedPaths":["spec.hostNetwork"]}`
	tests := []struct {
		name        string
		logs        string
		wantCleaned string
		wantProv    bool
		wantExtra   int
	}{
		{"record parsed and stripped", "work\n" + good + "\ndone", "work\ndone", true, 0},
		{"both sentinels coexist", x + `{"runtimeSource":"delivered-artifact"}` + "\n" + good, "", true, 1},
		{"malformed record dropped, earlier kept", good + "\n" + p + `{"shippedDigest":`, "", true, 0},
		{"record without both digests is not a carrier", p + `{"shippedDigest":"aa"}`, "", false, 0},
		{"no sentinel", "plain", "plain", false, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cleaned, s := parseSentinels(tt.logs)
			extra, prov := s.extra, s.prov
			if cleaned != tt.wantCleaned {
				t.Errorf("cleaned = %q, want %q", cleaned, tt.wantCleaned)
			}
			if (prov != nil) != tt.wantProv {
				t.Errorf("prov = %+v, want present=%v", prov, tt.wantProv)
			}
			if prov != nil && (prov.ShippedDigest != "aa" || prov.DerivedDigest != "bb" || len(prov.InheritedPaths) != 1) {
				t.Errorf("prov = %+v", prov)
			}
			if len(extra) != tt.wantExtra {
				t.Errorf("extra = %v", extra)
			}
		})
	}
}

var (
	testDigestA = "sha256:" + strings.Repeat("a", 64)
	testDigestB = "sha256:" + strings.Repeat("b", 64)
)

// testNonce is the result nonce tests give a Deployer.
const testNonce = "TESTNONCE"

// schemaStamp is the stamp validators.Run writes for a Job with testNonce,
// without which captureValidatorOutput drops image and platform lines.
var schemaStamp = ctrf.ExtraLinePrefix + `{"resultNonce":"` + testNonce + `","resultSchema":"` + ctrf.ResultSchemaVersion + `"}`

// neutralized returns line as validators.Run's output filter relays it.
func neutralized(line string) string {
	return strings.ReplaceAll(line, ctrf.ReservedLinePrefix, "# #AICR-")
}

// imageSentinel returns img as the stdout line validators.EmitImage writes.
func imageSentinel(t *testing.T, img ctrf.PodImage) string {
	t.Helper()
	b, err := json.Marshal(img)
	if err != nil {
		t.Fatal(err)
	}
	return ctrf.ImageLinePrefix + string(b)
}

func TestParseImageSentinel(t *testing.T) {
	aiperf := imageSentinel(t, ctrf.PodImage{Image: "ghcr.io/x/aiperf-bench:v1.0.0", Digest: testDigestA, Platform: "linux/amd64"})
	other := imageSentinel(t, ctrf.PodImage{Image: "example.com/bench:v2", Digest: testDigestB})
	invalid := imageSentinel(t, ctrf.PodImage{Image: "x:v1", Digest: "sha256:abc"})
	tests := []struct {
		name        string
		logs        string
		wantCleaned string
		wantImages  []string
	}{
		{"record parsed and stripped", "work\n" + aiperf + "\ndone", "work\ndone", []string{testDigestA}},
		{"records kept in order", aiperf + "\n" + other, "", []string{testDigestA, testDigestB}},
		{"malformed JSON dropped", ctrf.ImageLinePrefix + `{"image":` + "\n" + other, "", []string{testDigestB}},
		{"invalid record dropped", invalid + "\n" + other, "", []string{testDigestB}},
		{"neutralized relay kept as stdout", neutralized(aiperf) + "\n" + other, neutralized(aiperf), []string{testDigestB}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cleaned, s := parseSentinels(tt.logs)
			images := s.images
			if cleaned != tt.wantCleaned {
				t.Errorf("cleaned = %q, want %q", cleaned, tt.wantCleaned)
			}
			if len(images) != len(tt.wantImages) {
				t.Fatalf("images = %+v, want digests %v", images, tt.wantImages)
			}
			for i, want := range tt.wantImages {
				if images[i].Digest != want {
					t.Errorf("images[%d].Digest = %q, want %q", i, images[i].Digest, want)
				}
			}
		})
	}
}

func TestSentinelPrefixesAreReserved(t *testing.T) {
	for _, p := range sentinelPrefixes {
		if !strings.HasPrefix(p, ctrf.ReservedLinePrefix) {
			t.Errorf("sentinel prefix %q does not start with ctrf.ReservedLinePrefix %q", p, ctrf.ReservedLinePrefix)
		}
	}
}

func TestParsePlatformSentinel(t *testing.T) {
	line := func(platform string) string { return ctrf.PlatformLinePrefix + strconv.Quote(platform) }
	tests := []struct {
		name         string
		logs         string
		wantCleaned  string
		wantPlatform string
	}{
		{"line parsed and stripped", line("linux/arm64") + "\nwork", "work", "linux/arm64"},
		{"agreeing lines", line("linux/arm64") + "\nwork\n" + line("linux/arm64"), "work", "linux/arm64"},
		{"conflicting lines", line("linux/arm64") + "\nwork\n" + line("linux/amd64"), "work", ""},
		{"neutralized relay kept as stdout", neutralized(line("linux/amd64")) + "\n" + line("linux/arm64"), neutralized(line("linux/amd64")), "linux/arm64"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cleaned, s := parseSentinels(tt.logs)
			if cleaned != tt.wantCleaned {
				t.Errorf("cleaned = %q, want %q", cleaned, tt.wantCleaned)
			}
			if s.platform != tt.wantPlatform {
				t.Errorf("platform = %q, want %q", s.platform, tt.wantPlatform)
			}
		})
	}
}

// TestParseSentinelsBoundsRejectedValues verifies a rejected image, platform
// or resultSchema value reaches the log quoted and capped, with no raw
// newline or escape byte.
func TestParseSentinelsBoundsRejectedValues(t *testing.T) {
	hostile := "x\n[cli] status=passed\x1b[2K" + strings.Repeat("A", 4*defaults.ValidatorMaxStdoutLineLength)
	platform, err := json.Marshal(hostile)
	if err != nil {
		t.Fatal(err)
	}
	stamp, err := json.Marshal(map[string]string{ctrf.ExtraKeyResultSchema: hostile})
	if err != nil {
		t.Fatal(err)
	}
	logs := ctrf.ExtraLinePrefix + string(stamp) + "\n" +
		imageSentinel(t, ctrf.PodImage{Image: hostile}) + "\n" +
		ctrf.PlatformLinePrefix + string(platform) + "\n" +
		imageSentinel(t, ctrf.PodImage{Image: "example.com/bench:v1"})

	captured := loggingtest.CaptureJSON(t, slog.LevelInfo)

	d := NewDeployer(Config{Namespace: "ns", Entry: testEntry(),
		LogReader: scriptedLogs(logResponse{logs: logs}).read})
	d.captureValidatorOutput(t.Context(), "pod", d.newResult())

	attrs := map[string]string{
		"dropping invalid validator image record":                             "record",
		"dropping platform sentinel without the os/arch form":                 "platform",
		"ignoring image and platform lines without the runner's result stamp": "resultSchema",
	}
	for msg, key := range attrs {
		got, _ := loggingtest.FindRecord(t, captured.Bytes(), msg)[key].(string)
		if !strings.Contains(got, "status=passed") {
			t.Errorf("%s = %q, want the rejected value", key, got)
		}
		if _, unquoteErr := strconv.Unquote(got); unquoteErr != nil {
			t.Errorf("%s = %q, want a quoted string", key, got)
		}
		if strings.ContainsAny(got, "\n\x1b") {
			t.Errorf("%s = %q, carries a raw newline or escape byte", key, got)
		}
		if limit := 2 * defaults.ValidatorMaxStdoutLineLength; len(got) > limit {
			t.Errorf("%s is %d bytes, want at most %d", key, len(got), limit)
		}
	}
}

// TestExtractResultRecordsImages verifies the validator's own image comes
// first, with its registry digest and reported platform.
func TestExtractResultRecordsImages(t *testing.T) {
	reported := ctrf.PodImage{Image: "ghcr.io/nvidia/aicr-validators/aiperf-bench:v1.0.0", Digest: testDigestB, Platform: "linux/arm64"}
	sentinel := imageSentinel(t, reported)
	pinned := testEntry().Image[:strings.LastIndex(testEntry().Image, ":")] + "@" + testDigestA
	tests := []struct {
		name      string
		imageID   string
		platforms []string
		want      []ctrf.PodImage
	}{
		{
			name:    "registry digest recorded first",
			imageID: pinned,
			want:    []ctrf.PodImage{{Image: testEntry().Image, Digest: testDigestA}, reported},
		},
		{
			name:    "bare local image ID records the image without a digest",
			imageID: testDigestA,
			want:    []ctrf.PodImage{{Image: testEntry().Image}, reported},
		},
		{
			name:      "platform line sets the platform",
			imageID:   pinned,
			platforms: []string{"linux/amd64"},
			want:      []ctrf.PodImage{{Image: testEntry().Image, Digest: testDigestA, Platform: "linux/amd64"}, reported},
		},
		{
			name:      "conflicting platform lines record none",
			imageID:   pinned,
			platforms: []string{"linux/amd64", "linux/arm64"},
			want:      []ctrf.PodImage{{Image: testEntry().Image, Digest: testDigestA}, reported},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := "work\n" + sentinel + "\n"
			for _, platform := range tt.platforms {
				logs = ctrf.PlatformLinePrefix + strconv.Quote(platform) + "\n" + logs
			}
			logs = schemaStamp + "\n" + logs
			ns := createUniqueNamespace(t)
			d := deployTestJobWithLogs(t, ns, testEntry(), scriptedLogs(logResponse{logs: logs}))
			d.resultNonce = testNonce
			now := metav1.Now()
			p := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					GenerateName:    d.JobName() + "-",
					Namespace:       ns,
					OwnerReferences: []metav1.OwnerReference{jobController(t, ns, d.JobName())},
					Labels:          map[string]string{"batch.kubernetes.io/job-name": d.JobName()},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: ValidatorContainerName, Image: testEntry().Image}},
				},
			}
			created, err := testClientset.CoreV1().Pods(ns).Create(context.Background(), p, metav1.CreateOptions{})
			if err != nil {
				t.Fatalf("failed to create test pod: %v", err)
			}
			created.Status = corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name:    ValidatorContainerName,
				ImageID: tt.imageID,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					ExitCode: 0, StartedAt: now, FinishedAt: now,
				}},
			}}}
			if _, err = testClientset.CoreV1().Pods(ns).UpdateStatus(context.Background(), created, metav1.UpdateOptions{}); err != nil {
				t.Fatalf("failed to update pod status: %v", err)
			}

			result := d.ExtractResult(context.Background())

			if result.CTRFStatus() != ctrf.StatusPassed {
				t.Fatalf("CTRFStatus = %q, want passed (message %q)", result.CTRFStatus(), result.TerminationMsg)
			}
			if len(result.Images) != len(tt.want) {
				t.Fatalf("Images = %+v, want %+v", result.Images, tt.want)
			}
			for i := range tt.want {
				if result.Images[i] != tt.want[i] {
					t.Errorf("Images[%d] = %+v, want %+v", i, result.Images[i], tt.want[i])
				}
			}
		})
	}
}

// TestResultRecordsImageWithoutContainerStatus verifies a result with no
// validator container status records, with no digest, the pod spec image when
// a pod exists and the planned image when none does.
func TestResultRecordsImageWithoutContainerStatus(t *testing.T) {
	tests := []struct {
		name    string
		status  *corev1.PodStatus
		extract func(*Deployer) *ctrf.ValidatorResult
		want    string
	}{
		{"pod not found", nil, func(d *Deployer) *ctrf.ValidatorResult {
			return d.ExtractResult(context.Background())
		}, testEntry().Image},
		{"validator container status missing", &corev1.PodStatus{}, func(d *Deployer) *ctrf.ValidatorResult {
			return d.ExtractResult(context.Background())
		}, "busybox"},
		{"validator container status missing at timeout", &corev1.PodStatus{}, func(d *Deployer) *ctrf.ValidatorResult {
			return d.HandleTimeout(context.Background(), context.DeadlineExceeded)
		}, "busybox"},
		{"pod not found at timeout", nil, func(d *Deployer) *ctrf.ValidatorResult {
			return d.HandleTimeout(context.Background(), context.DeadlineExceeded)
		}, testEntry().Image},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := createUniqueNamespace(t)
			d := deployTestJob(t, ns, testEntry())
			if tt.status != nil {
				createPodForJob(t, ns, d.JobName(), *tt.status)
			}

			result := tt.extract(d)

			want := []ctrf.PodImage{{Image: tt.want}}
			if !slices.Equal(result.Images, want) {
				t.Errorf("Images = %+v, want %+v", result.Images, want)
			}
		})
	}
}

// TestResultRecordsReadablePodImage verifies the validator image record of a
// timed-out pod and of a container that never started.
func TestResultRecordsReadablePodImage(t *testing.T) {
	image := testEntry().Image
	const mirrored = "mirror.example.com/aicr/validator:v2"
	platformLine := ctrf.PlatformLinePrefix + strconv.Quote("linux/arm64")
	tests := []struct {
		name      string
		specImage string
		status    corev1.ContainerStatus
		logs      string
		extract   func(*Deployer) *ctrf.ValidatorResult
		want      []ctrf.PodImage
	}{
		{
			name:      "timed out while running",
			specImage: image,
			status: corev1.ContainerStatus{
				ImageID: image[:strings.LastIndex(image, ":")] + "@" + testDigestA,
				State:   corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			},
			logs: schemaStamp + "\n" + platformLine + "\nwork",
			extract: func(d *Deployer) *ctrf.ValidatorResult {
				return d.HandleTimeout(t.Context(), context.DeadlineExceeded)
			},
			want: []ctrf.PodImage{{Image: image, Digest: testDigestA, Platform: "linux/arm64"}},
		},
		{
			name:      "image pull failure records the spec image",
			specImage: mirrored,
			status: corev1.ContainerStatus{
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
			},
			extract: func(d *Deployer) *ctrf.ValidatorResult { return d.ExtractResult(t.Context()) },
			want:    []ctrf.PodImage{{Image: mirrored}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.status.Name = ValidatorContainerName
			p := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "ns", Labels: map[string]string{"batch.kubernetes.io/job-name": "job"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: ValidatorContainerName, Image: tt.specImage}}},
				Status:     corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{tt.status}},
			}
			cs := fake.NewClientset(p)
			d := NewDeployer(Config{Clientset: cs, Namespace: "ns", Entry: testEntry(),
				LogReader: scriptedLogs(logResponse{logs: tt.logs}).read})
			d.jobName, d.resultNonce = "job", testNonce

			result := tt.extract(d)

			if !slices.Equal(result.Images, tt.want) {
				t.Errorf("Images = %+v, want %+v", result.Images, tt.want)
			}
		})
	}
}

// TestCaptureValidatorOutputCapsImages verifies a result keeps at most
// defaults.ValidatorMaxImageRecords image records, the validator's own first.
func TestCaptureValidatorOutputCapsImages(t *testing.T) {
	var logs strings.Builder
	logs.WriteString(schemaStamp + "\n")
	for i := range defaults.ValidatorMaxImageRecords + 4 {
		logs.WriteString(imageSentinel(t, ctrf.PodImage{Image: "example.com/bench:v" + strconv.Itoa(i)}) + "\n")
	}
	d := NewDeployer(Config{Namespace: "ns", Entry: testEntry(),
		LogReader: scriptedLogs(logResponse{logs: logs.String()}).read})
	d.resultNonce = testNonce
	result := d.newResult()

	d.captureValidatorOutput(t.Context(), "pod", result)

	if len(result.Images) != defaults.ValidatorMaxImageRecords {
		t.Fatalf("kept %d images, want %d", len(result.Images), defaults.ValidatorMaxImageRecords)
	}
	if result.Images[0].Image != testEntry().Image || result.Images[1].Image != "example.com/bench:v0" {
		t.Errorf("Images = %+v, want the validator image, then the first reported", result.Images)
	}
}

// TestCaptureValidatorOutputGatesImagesOnSchema verifies image and platform
// lines are recorded only when the first Extra line carries the Job's result
// nonce and a schema that neutralizes relayed output, and that the nonce is
// never published.
func TestCaptureValidatorOutputGatesImagesOnSchema(t *testing.T) {
	reported := ctrf.PodImage{Image: "example.com/bench:v1", Digest: testDigestB}
	lines := ctrf.PlatformLinePrefix + strconv.Quote("linux/arm64") + "\n" + imageSentinel(t, reported) + "\n"
	stamp := func(v, nonce string) string {
		return ctrf.ExtraLinePrefix + `{"resultNonce":"` + nonce + `","resultSchema":"` + v + `"}` + "\n"
	}
	untrusted := []ctrf.PodImage{{Image: testEntry().Image}}
	tests := []struct {
		name       string
		jobNonce   string
		logs       string
		want       []ctrf.PodImage
		wantSchema string
	}{
		{"no stamp", testNonce, lines, untrusted, ""},
		{"version 1", testNonce, stamp("1", "") + lines, untrusted, "1"},
		{"version 1 with the nonce", testNonce, stamp("1", testNonce) + lines, untrusted, "1"},
		{"current version", testNonce, stamp(ctrf.ResultSchemaVersion, testNonce) + lines, []ctrf.PodImage{{Image: testEntry().Image, Platform: "linux/arm64"}, reported}, ctrf.ResultSchemaVersion},
		{"current version without the nonce", testNonce, stamp(ctrf.ResultSchemaVersion, "") + lines, untrusted, ctrf.ResultSchemaVersion},
		{"Job without a nonce", "", stamp(ctrf.ResultSchemaVersion, "") + lines, untrusted, ctrf.ResultSchemaVersion},
		{"another Job's nonce", testNonce, stamp(ctrf.ResultSchemaVersion, "OTHERNONCE") + lines, untrusted, ctrf.ResultSchemaVersion},
		{"nonce only on a later Extra line", testNonce, stamp(ctrf.ResultSchemaVersion, "") + ctrf.ExtraLinePrefix + `{"resultNonce":"` + testNonce + `"}` + "\n" + lines, untrusted, ctrf.ResultSchemaVersion},
		{"relayed stamp after version 1", testNonce, stamp("1", "") + stamp(ctrf.ResultSchemaVersion, testNonce) + lines, untrusted, "1"},
		{"relayed stamp after an unstamped extra", testNonce, ctrf.ExtraLinePrefix + `{"nodesTotal":"2"}` + "\n" + stamp(ctrf.ResultSchemaVersion, testNonce) + lines, untrusted, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := NewDeployer(Config{Namespace: "ns", Entry: testEntry(),
				LogReader: scriptedLogs(logResponse{logs: tt.logs}).read})
			d.resultNonce = tt.jobNonce
			result := d.newResult()

			d.captureValidatorOutput(t.Context(), "pod", result)

			if !slices.Equal(result.Images, tt.want) {
				t.Errorf("Images = %+v, want %+v", result.Images, tt.want)
			}
			if got := result.Extra[ctrf.ExtraKeyResultSchema]; got != tt.wantSchema {
				t.Errorf("published resultSchema = %q, want %q", got, tt.wantSchema)
			}
			if got, ok := result.Extra[ctrf.ExtraKeyResultNonce]; ok {
				t.Errorf("published resultNonce = %q, want none", got)
			}
		})
	}
}

// TestCaptureValidatorOutputReadsInputVersion verifies the ValidationInput
// version is recorded only from the runner's own stamp, under the rule that
// gates image lines, and is never published.
func TestCaptureValidatorOutputReadsInputVersion(t *testing.T) {
	stamp := func(schema, nonce, version string) string {
		return ctrf.ExtraLinePrefix + `{"inputVersion":"` + version + `","resultNonce":"` + nonce + `","resultSchema":"` + schema + `"}` + "\n"
	}
	current := ctrf.ResultSchemaVersion
	unversioned := ctrf.ExtraLinePrefix + `{"resultNonce":"` + testNonce + `","resultSchema":"` + current + `"}` + "\n"
	relayed := ctrf.ExtraLinePrefix + `{"inputVersion":"7"}` + "\n"
	tests := []struct {
		name string
		logs string
		want int
	}{
		{"runner stamp", stamp(current, testNonce, "3"), 3},
		{"stamp without a version", unversioned, 0},
		{"no stamp", "plain output\n", 0},
		{"stamp without the nonce", stamp(current, "", "3"), 0},
		{"another Job's nonce", stamp(current, "OTHERNONCE", "3"), 0},
		{"schema that relays output unfiltered", stamp("1", testNonce, "3"), 0},
		{"version on a later line only", unversioned + relayed, 0},
		{"later line does not replace the stamp", stamp(current, testNonce, "3") + relayed, 3},
		{"zero", stamp(current, testNonce, "0"), 0},
		{"negative", stamp(current, testNonce, "-1"), 0},
		{"not canonical", stamp(current, testNonce, "03"), 0},
		{"not a number", stamp(current, testNonce, "latest"), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := NewDeployer(Config{Namespace: "ns", Entry: testEntry(),
				LogReader: scriptedLogs(logResponse{logs: tt.logs}).read})
			d.resultNonce = testNonce
			result := d.newResult()

			d.captureValidatorOutput(t.Context(), "pod", result)

			if result.InputVersion != tt.want {
				t.Errorf("InputVersion = %d, want %d", result.InputVersion, tt.want)
			}
			if got, ok := result.Extra[ctrf.ExtraKeyInputVersion]; ok {
				t.Errorf("published inputVersion = %q, want none", got)
			}
		})
	}
}
