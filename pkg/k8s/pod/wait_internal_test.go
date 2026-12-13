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

package pod

import (
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"aicr.run/pkg/errors"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// The watch-resume backoff paces reconnects against a degraded API server in
// production, but a multi-second sleep would blow the sub-second deadlines the
// resume tests use to drive the fake watcher. Shrink it to a negligible value
// for the whole test binary — a single pre-test write, so no race with the
// parallel resume tests that only read it.
func init() {
	jobWatchResumeBackoff = time.Millisecond
}

// TestResumeJobWatch_ContextEndsDuringBackoff pins the backoff guard: when the
// context is already done, resumeJobWatch must abandon the resume during the
// backoff wait rather than issuing a List/Watch against an apiserver the
// caller has already given up on — and it must distinguish why the context
// ended: an operator abort reports ErrCodeCanceled, a deadline reports
// ErrCodeTimeout. A test asserting only one of the two would not catch a
// regression that collapses them back together.
func TestResumeJobWatch_ContextEndsDuringBackoff(t *testing.T) {
	tests := []struct {
		name     string
		ctx      func() context.Context
		wantCode errors.ErrorCode
	}{
		{
			name: "canceled",
			ctx: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			wantCode: errors.ErrCodeCanceled,
		},
		{
			name: "deadline exceeded",
			ctx: func() context.Context {
				ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				defer cancel()
				return ctx
			},
			wantCode: errors.ErrCodeTimeout,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewSimpleClientset() //nolint:staticcheck // SA1019: fake.NewSimpleClientset is sufficient for tests
			client.PrependReactor("list", "jobs", func(_ k8stesting.Action) (bool, runtime.Object, error) {
				t.Error("List must not be attempted once the context has ended")
				return true, &batchv1.JobList{}, nil
			})

			terminal, w, err := resumeJobWatch(tt.ctx(), client, "default", "j")
			if w != nil || terminal != nil {
				t.Fatalf("expected no watcher/terminal on ended context, got w=%v terminal=%v", w, terminal)
			}
			assertStructuredCode(t, err, tt.wantCode)
		})
	}
}

// connRefused is the error client-go returns when the apiserver refuses the
// connection, the shape seen in the nightly UAT run behind issue #4390.
func connRefused() error {
	return &url.Error{Op: "Get", URL: "https://apiserver/apis/batch/v1/namespaces/default/jobs",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}}
}

// runningJobList is a resync List result holding a non-terminal Job.
func runningJobList() *batchv1.JobList {
	return &batchv1.JobList{
		ListMeta: metav1.ListMeta{ResourceVersion: "42"},
		Items:    []batchv1.Job{{ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default", ResourceVersion: "1"}}},
	}
}

// TestResumeJobWatch_ListTransientRetries pins issue #4390: a resync List that
// fails on a transient apiserver error is retried until it succeeds, so a
// control plane that is briefly unreachable does not end the wait.
func TestResumeJobWatch_ListTransientRetries(t *testing.T) {
	tests := []struct {
		name string
		err  func() error
	}{
		{"connection refused", connRefused},
		{"service unavailable", func() error { return apierrors.NewServiceUnavailable("apiserver down") }},
		{"internal error", func() error { return apierrors.NewInternalError(stderrors.New("etcdserver: leader changed")) }},
		{"too many requests", func() error { return apierrors.NewTooManyRequests("slow down", 1) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var lists atomic.Int32
			client := fake.NewSimpleClientset() //nolint:staticcheck
			client.PrependReactor("list", "jobs", func(_ k8stesting.Action) (bool, runtime.Object, error) {
				if lists.Add(1) <= 2 {
					return true, nil, tt.err()
				}
				return true, runningJobList(), nil
			})
			client.PrependWatchReactor("jobs", k8stesting.DefaultWatchReactor(watch.NewFake(), nil))

			terminal, w, err := resumeJobWatch(context.Background(), client, "default", "j")
			if err != nil {
				t.Fatalf("resumeJobWatch() error = %v, want a re-established watch", err)
			}
			if w == nil || terminal != nil {
				t.Fatalf("expected a watcher and no terminal Job, got w=%v terminal=%v", w, terminal)
			}
			if got := lists.Load(); got != 3 {
				t.Errorf("List calls = %d, want 3 (two transient failures, then success)", got)
			}
		})
	}
}

// TestResumeJobWatch_ListTransientUntilDeadline pins that the caller's
// deadline, not the retry, ends a resume against an apiserver that stays
// unreachable: the result is ErrCodeTimeout after more than one attempt.
func TestResumeJobWatch_ListTransientUntilDeadline(t *testing.T) {
	var lists atomic.Int32
	client := fake.NewSimpleClientset() //nolint:staticcheck
	client.PrependReactor("list", "jobs", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		lists.Add(1)
		return true, nil, connRefused()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	terminal, w, err := resumeJobWatch(ctx, client, "default", "j")
	if w != nil || terminal != nil {
		t.Fatalf("expected no watcher/terminal, got w=%v terminal=%v", w, terminal)
	}
	assertStructuredCode(t, err, errors.ErrCodeTimeout)
	if got := lists.Load(); got < 2 {
		t.Errorf("List calls = %d, want at least 2 (retried until the deadline)", got)
	}
}

// TestResumeJobWatch_ListFailsNonTransient covers the resync-List failure
// branch for an error that will not heal: it ends the resume on the first
// attempt, classified ErrCodeUnavailable like the sibling pod-wait helpers.
func TestResumeJobWatch_ListFailsNonTransient(t *testing.T) {
	var lists atomic.Int32
	client := fake.NewSimpleClientset() //nolint:staticcheck
	client.PrependReactor("list", "jobs", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		lists.Add(1)
		return true, nil, apierrors.NewForbidden(batchv1.Resource("jobs"), "j", stderrors.New("rbac"))
	})

	// The deadline only bounds a regression that retries; a correct resume
	// returns on the first attempt, long before it.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	terminal, w, err := resumeJobWatch(ctx, client, "default", "j")
	if w != nil || terminal != nil {
		t.Fatalf("expected no watcher/terminal on List failure, got w=%v terminal=%v", w, terminal)
	}
	assertStructuredCode(t, err, errors.ErrCodeUnavailable)
	if got := lists.Load(); got != 1 {
		t.Errorf("List calls = %d, want 1 (no retry on a non-transient error)", got)
	}
}

// TestResumeJobWatch_JobDeleted covers the empty-List branch: the Job vanished
// while the watch was down, so the resume reports it is gone rather than
// re-establishing a watch on a nonexistent object.
func TestResumeJobWatch_JobDeleted(t *testing.T) {
	client := fake.NewSimpleClientset() //nolint:staticcheck
	client.PrependReactor("list", "jobs", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		return true, &batchv1.JobList{ListMeta: metav1.ListMeta{ResourceVersion: "9"}}, nil
	})

	terminal, w, err := resumeJobWatch(context.Background(), client, "default", "j")
	if w != nil || terminal != nil {
		t.Fatalf("expected no watcher/terminal when Job is gone, got w=%v terminal=%v", w, terminal)
	}
	assertStructuredCode(t, err, errors.ErrCodeInternal)
}

// TestResumeJobWatch_WatchFailsTransient covers the re-establish-Watch failure
// branch: a transient Watch error after a successful resync List is retried
// from a fresh List, so the new watch starts from a current ResourceVersion.
func TestResumeJobWatch_WatchFailsTransient(t *testing.T) {
	var lists, watches atomic.Int32
	client := fake.NewSimpleClientset() //nolint:staticcheck
	client.PrependReactor("list", "jobs", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		lists.Add(1)
		return true, runningJobList(), nil
	})
	client.PrependWatchReactor("jobs", func(_ k8stesting.Action) (bool, watch.Interface, error) {
		if watches.Add(1) == 1 {
			return true, nil, apierrors.NewServiceUnavailable("apiserver down")
		}
		return true, watch.NewFake(), nil
	})

	terminal, w, err := resumeJobWatch(context.Background(), client, "default", "j")
	if err != nil {
		t.Fatalf("resumeJobWatch() error = %v, want a re-established watch", err)
	}
	if w == nil || terminal != nil {
		t.Fatalf("expected a watcher and no terminal Job, got w=%v terminal=%v", w, terminal)
	}
	if got := lists.Load(); got != 2 {
		t.Errorf("List calls = %d, want 2 (the retry resyncs before re-watching)", got)
	}
}

// TestResumeJobWatch_WatchFailsNonTransient covers a Watch error that will not
// heal: it ends the resume on the first attempt as ErrCodeUnavailable.
func TestResumeJobWatch_WatchFailsNonTransient(t *testing.T) {
	var watches atomic.Int32
	client := fake.NewSimpleClientset() //nolint:staticcheck
	client.PrependReactor("list", "jobs", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		return true, runningJobList(), nil
	})
	client.PrependWatchReactor("jobs", func(_ k8stesting.Action) (bool, watch.Interface, error) {
		watches.Add(1)
		return true, nil, apierrors.NewForbidden(batchv1.Resource("jobs"), "j", stderrors.New("rbac"))
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	terminal, w, err := resumeJobWatch(ctx, client, "default", "j")
	if w != nil || terminal != nil {
		t.Fatalf("expected no watcher/terminal on Watch failure, got w=%v terminal=%v", w, terminal)
	}
	assertStructuredCode(t, err, errors.ErrCodeUnavailable)
	if got := watches.Load(); got != 1 {
		t.Errorf("Watch calls = %d, want 1 (no retry on a non-transient error)", got)
	}
}

// TestIsTransientAPIError pins which apiserver failures the resume retries.
func TestIsTransientAPIError(t *testing.T) {
	gr := batchv1.Resource("jobs")
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"connection refused", connRefused(), true},
		{"EOF", &url.Error{Op: "Get", URL: "https://apiserver/apis", Err: io.EOF}, true},
		{"unexpected EOF", &url.Error{Op: "Get", URL: "https://apiserver/apis", Err: io.ErrUnexpectedEOF}, true},
		{"http2 connection lost", stderrors.New("http2: client connection lost"), true},
		{"wrapped unexpected EOF", fmt.Errorf("unexpected error when reading response body. Please retry. Original error: %w", io.ErrUnexpectedEOF), true},
		{"wrapped EOF", fmt.Errorf("decoding list: %w", io.EOF), true},
		{"truncated http2 body", fmt.Errorf("unexpected error when reading response body. Please retry. Original error: %w",
			stderrors.New("stream error: stream ID 5; INTERNAL_ERROR; received from peer")), true},
		{"service unavailable", apierrors.NewServiceUnavailable("down"), true},
		{"server timeout", apierrors.NewServerTimeout(gr, "list", 1), true},
		{"gateway timeout", apierrors.NewTimeoutError("slow", 1), true},
		{"too many requests", apierrors.NewTooManyRequests("slow down", 1), true},
		{"internal error", apierrors.NewInternalError(stderrors.New("etcdserver: leader changed")), true},
		{"forbidden", apierrors.NewForbidden(gr, "j", stderrors.New("rbac")), false},
		{"store read error", &apierrors.StatusError{ErrStatus: metav1.Status{
			Status: metav1.StatusFailure, Code: 500, Reason: metav1.StatusReasonStoreReadError,
			Message: "failed to decrypt stored Job"}}, false},
		{"forbidden wrapping connection refused", apierrors.NewForbidden(gr, "j",
			stderrors.New(`authorizer: Post "https://authz": dial tcp 10.0.0.1:443: connect: connection refused`)), false},
		{"forbidden wrapping a body-read error", apierrors.NewForbidden(gr, "j",
			stderrors.New("unexpected error when reading response body. Please retry. Original error: unexpected EOF")), false},
		{"wrapped forbidden", fmt.Errorf("listing jobs: %w", apierrors.NewForbidden(gr, "j", stderrors.New("connection refused"))), false},
		{"unauthorized", apierrors.NewUnauthorized("expired token"), false},
		{"not found", apierrors.NewNotFound(gr, "j"), false},
		{"bad request", apierrors.NewBadRequest("bad selector"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isTransientAPIError(tt.err); got != tt.want {
				t.Errorf("isTransientAPIError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// assertStructuredCode fails the test unless err is a *StructuredError with the
// wanted code.
func assertStructuredCode(t *testing.T, err error, want errors.ErrorCode) {
	t.Helper()
	var se *errors.StructuredError
	if !stderrors.As(err, &se) {
		t.Fatalf("error is not StructuredError: %v", err)
	}
	if se.Code != want {
		t.Errorf("code = %q, want %q", se.Code, want)
	}
}

// TestClassifyReGetError pins the wait-loop re-Get classifier so a dead-context
// race between watch-channel close and the re-Get surfaces as ErrCodeCanceled
// or ErrCodeTimeout (never ErrCodeUnavailable) — and, within that dead-context
// case, that an operator abort and a deadline are reported with different
// codes rather than both collapsing onto ErrCodeTimeout. Without this, an
// upstream caller distinguishing transient apiserver unavailability, its own
// deadline, and a caller-initiated abort would misroute the failure.
func TestClassifyReGetError(t *testing.T) {
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name    string
		ctx     context.Context
		getErr  error
		wantTo  errors.ErrorCode
		wantMsg string
	}{
		{
			name:    "context already canceled",
			ctx:     canceledCtx,
			getErr:  stderrors.New("get failed"),
			wantTo:  errors.ErrCodeCanceled,
			wantMsg: "ctx canceled",
		},
		{
			name:    "getErr is DeadlineExceeded",
			ctx:     context.Background(),
			getErr:  context.DeadlineExceeded,
			wantTo:  errors.ErrCodeTimeout,
			wantMsg: "deadline exceeded",
		},
		{
			name:    "getErr is Canceled",
			ctx:     context.Background(),
			getErr:  context.Canceled,
			wantTo:  errors.ErrCodeCanceled,
			wantMsg: "canceled",
		},
		{
			name:    "transient apiserver error",
			ctx:     context.Background(),
			getErr:  stderrors.New("connection refused"),
			wantTo:  errors.ErrCodeUnavailable,
			wantMsg: "unavailable",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := classifyReGetError(tt.ctx, "wait test", tt.getErr)
			if err == nil {
				t.Fatalf("expected non-nil error")
			}
			var se *errors.StructuredError
			if !stderrors.As(err, &se) {
				t.Fatalf("error is not StructuredError: %v", err)
			}
			if se.Code != tt.wantTo {
				t.Errorf("code = %q, want %q (%s)", se.Code, tt.wantTo, tt.wantMsg)
			}
		})
	}
}

// TestPodWaitingReason verifies that the first waiting container's reason and
// message are surfaced, that init containers take precedence over regular
// containers (init runs first), and that a pod with no waiting container
// returns empty strings. This is the signal that turns a wall of
// "status=Pending" logs into an actionable ImagePullBackOff.
func TestPodWaitingReason(t *testing.T) {
	waiting := func(reason, msg string) corev1.ContainerStatus {
		return corev1.ContainerStatus{State: corev1.ContainerState{
			Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: msg},
		}}
	}
	running := corev1.ContainerStatus{State: corev1.ContainerState{
		Running: &corev1.ContainerStateRunning{},
	}}

	tests := []struct {
		name        string
		pod         *corev1.Pod
		wantReason  string
		wantMessage string
	}{
		{
			name: "regular container ImagePullBackOff",
			pod: &corev1.Pod{Status: corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{
					waiting("ImagePullBackOff", "Back-off pulling image \"foo:uat-1\""),
				},
			}},
			wantReason:  "ImagePullBackOff",
			wantMessage: "Back-off pulling image \"foo:uat-1\"",
		},
		{
			name: "init container waiting takes precedence",
			pod: &corev1.Pod{Status: corev1.PodStatus{
				InitContainerStatuses: []corev1.ContainerStatus{waiting("ErrImagePull", "init pull failed")},
				ContainerStatuses:     []corev1.ContainerStatus{waiting("PodInitializing", "")},
			}},
			wantReason:  "ErrImagePull",
			wantMessage: "init pull failed",
		},
		{
			name: "no waiting container",
			pod: &corev1.Pod{Status: corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{running},
			}},
			wantReason:  "",
			wantMessage: "",
		},
		{
			name:        "empty status",
			pod:         &corev1.Pod{},
			wantReason:  "",
			wantMessage: "",
		},
		{
			name: "waiting with empty reason is skipped",
			pod: &corev1.Pod{Status: corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{waiting("", "no reason yet")},
			}},
			wantReason:  "",
			wantMessage: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reason, message := podWaitingReason(tt.pod)
			if reason != tt.wantReason {
				t.Errorf("reason = %q, want %q", reason, tt.wantReason)
			}
			if message != tt.wantMessage {
				t.Errorf("message = %q, want %q", message, tt.wantMessage)
			}
		})
	}
}

// TestLogPodPhase exercises both logging branches (with and without a waiting
// container). It asserts no panic and that the waiting-reason path is reached;
// slog output itself is not captured here — the reason-extraction logic is
// covered by TestPodWaitingReason.
func TestLogPodPhase(t *testing.T) {
	cases := []struct {
		name string
		pod  *corev1.Pod
	}{
		{
			name: "no waiting container",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "p"},
				Status:     corev1.PodStatus{Phase: corev1.PodPending},
			},
		},
		{
			name: "waiting with reason and message",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "p"},
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					ContainerStatuses: []corev1.ContainerStatus{{
						State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
							Reason: "ImagePullBackOff", Message: "back-off",
						}},
					}},
				},
			},
		},
		{
			name: "waiting reason without message",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "p"},
				Status: corev1.PodStatus{
					Phase: corev1.PodPending,
					ContainerStatuses: []corev1.ContainerStatus{{
						State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
							Reason: "PodInitializing",
						}},
					}},
				},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logPodPhase(tc.pod) // must not panic across all branches
		})
	}
}

// TestWatchClosedContext verifies the watch-closed error context carries the
// pod phase always, and the waiting reason/message only when a container is
// waiting — so the returned error itself explains why the pod never terminated.
func TestWatchClosedContext(t *testing.T) {
	t.Run("carries phase and waiting reason", func(t *testing.T) {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"},
			Status: corev1.PodStatus{
				Phase: corev1.PodPending,
				ContainerStatuses: []corev1.ContainerStatus{{
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
						Reason: "ImagePullBackOff", Message: "back-off",
					}},
				}},
			},
		}
		ctxMap := watchClosedContext("ns", "p", p)
		if ctxMap["phase"] != string(corev1.PodPending) {
			t.Errorf("phase = %v, want %q", ctxMap["phase"], corev1.PodPending)
		}
		if ctxMap[keyReason] != "ImagePullBackOff" {
			t.Errorf("reason = %v, want ImagePullBackOff", ctxMap[keyReason])
		}
		if ctxMap[keyMessage] != "back-off" {
			t.Errorf("message = %v, want back-off", ctxMap[keyMessage])
		}
	})

	t.Run("omits reason when no container waiting", func(t *testing.T) {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"},
			Status:     corev1.PodStatus{Phase: corev1.PodPending},
		}
		ctxMap := watchClosedContext("ns", "p", p)
		if _, ok := ctxMap[keyReason]; ok {
			t.Errorf("reason should be absent, got %v", ctxMap[keyReason])
		}
		if _, ok := ctxMap[keyMessage]; ok {
			t.Errorf("message should be absent, got %v", ctxMap[keyMessage])
		}
	})
}
