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
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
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

			terminal, w, err := resumeJobWatch(tt.ctx(), client, "default", "j", "")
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

			terminal, w, err := resumeJobWatch(context.Background(), client, "default", "j", "")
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

// dialTimeout returns the error a dial that hits its deadline produces, as
// seen in a black-holed outage. Its net error matches context.DeadlineExceeded.
func dialTimeout(t *testing.T) error {
	t.Helper()
	_, err := (&net.Dialer{Deadline: time.Now().Add(-time.Second)}).Dial("tcp", "10.0.0.1:443")
	if err == nil || !stderrors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("dial error = %v, want one matching context.DeadlineExceeded", err)
	}
	return &url.Error{Op: "Get", URL: "https://apiserver/apis/batch/v1/namespaces/default/jobs", Err: err}
}

// TestResumeJobWatch_ListTransientUntilDeadline pins that the caller's
// deadline, not the retry, ends a resume against an apiserver that stays
// unreachable, after more than one attempt. The result is ErrCodeUnavailable
// naming the last apiserver error, with nothing in its chain matching
// context.DeadlineExceeded, so the outage is not reported as the caller's own
// timeout. That includes a dial timeout, whose net error does match it.
func TestResumeJobWatch_ListTransientUntilDeadline(t *testing.T) {
	tests := []struct {
		name     string
		err      func(*testing.T) error
		wantText string
	}{
		{"connection refused", func(*testing.T) error { return connRefused() }, "connection refused"},
		{"dial timeout", dialTimeout, "i/o timeout"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			listErr := tt.err(t)
			var lists atomic.Int32
			client := fake.NewSimpleClientset() //nolint:staticcheck
			client.PrependReactor("list", "jobs", func(_ k8stesting.Action) (bool, runtime.Object, error) {
				lists.Add(1)
				return true, nil, listErr
			})

			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			terminal, w, err := resumeJobWatch(ctx, client, "default", "j", "")
			if w != nil || terminal != nil {
				t.Fatalf("expected no watcher/terminal, got w=%v terminal=%v", w, terminal)
			}
			assertUntilDeadlineOutage(t, err, tt.wantText)
			if got := lists.Load(); got < 2 {
				t.Errorf("List calls = %d, want at least 2 (retried until the deadline)", got)
			}
		})
	}
}

// assertUntilDeadlineOutage fails unless err reports an outage that lasted to
// the deadline: ErrCodeUnavailable, naming wantText, and not classifiable as a
// timeout.
func assertUntilDeadlineOutage(t *testing.T, err error, wantText string) {
	t.Helper()
	assertStructuredCode(t, err, errors.ErrCodeUnavailable)
	if err != nil && !strings.Contains(err.Error(), wantText) {
		t.Errorf("error %q does not name the apiserver failure %q", err, wantText)
	}
	if stderrors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error %v matches context.DeadlineExceeded, so callers would report a timeout", err)
	}
}

// TestResumeJobWatch_InFlightAtDeadline covers an outage whose last request
// is still in flight when the deadline passes, after an earlier transient
// failure: on the resync List, and on the replacement Watch after a successful
// List. Each must still report the outage, not a timeout.
func TestResumeJobWatch_InFlightAtDeadline(t *testing.T) {
	const deadline = time.Minute
	// hang blocks the request past the deadline, then fails as client-go does
	// when the request context ends.
	hang := func() error {
		time.Sleep(2 * deadline)
		return &url.Error{Op: "Get", URL: "https://apiserver/apis", Err: context.DeadlineExceeded}
	}
	tests := []struct {
		name  string
		setup func(*fake.Clientset)
	}{
		{"List", func(c *fake.Clientset) {
			var lists atomic.Int32
			c.PrependReactor("list", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
				if lists.Add(1) == 1 {
					return true, nil, connRefused()
				}
				return true, nil, hang()
			})
		}},
		{"Watch", func(c *fake.Clientset) {
			c.PrependReactor("list", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, runningJobList(), nil
			})
			var watches atomic.Int32
			c.PrependWatchReactor("jobs", func(k8stesting.Action) (bool, watch.Interface, error) {
				if watches.Add(1) == 1 {
					return true, nil, connRefused()
				}
				return true, nil, hang()
			})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := fake.NewSimpleClientset() //nolint:staticcheck
				tt.setup(client)
				ctx, cancel := context.WithTimeout(t.Context(), deadline)
				defer cancel()
				_, _, err := resumeJobWatch(ctx, client, "default", "j", "")
				assertUntilDeadlineOutage(t, err, "connection refused")
			})
		})
	}
}

// TestResumeJobWatch_CanceledDuringOutage pins that an operator abort during a
// streak of transient failures still reports ErrCodeCanceled; only a deadline
// turns the streak into ErrCodeUnavailable.
func TestResumeJobWatch_CanceledDuringOutage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var lists atomic.Int32
	client := fake.NewSimpleClientset() //nolint:staticcheck
	client.PrependReactor("list", "jobs", func(_ k8stesting.Action) (bool, runtime.Object, error) {
		if lists.Add(1) == 2 {
			cancel()
		}
		return true, nil, connRefused()
	})

	_, _, err := resumeJobWatch(ctx, client, "default", "j", "")
	assertStructuredCode(t, err, errors.ErrCodeCanceled)
}

func TestResumeJobWatch_RefusesDifferentJobUID(t *testing.T) {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default", UID: "observed"},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobComplete, Status: corev1.ConditionTrue},
		}},
	}
	client := fake.NewClientset(job)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	terminal, watcher, err := resumeJobWatch(ctx, client, "default", "j", "applied")
	assertStructuredCode(t, err, errors.ErrCodeConflict)
	if terminal != nil || watcher != nil {
		t.Fatalf("returned a different Job or watcher, got terminal=%v watcher=%v", terminal, watcher)
	}

	terminal, watcher, err = resumeJobWatch(ctx, client, "default", "j", job.UID)
	if err != nil || terminal == nil || terminal.UID != job.UID || watcher != nil {
		t.Fatalf("did not return the original terminal Job: terminal=%v watcher=%v err=%v", terminal, watcher, err)
	}
}

// TestResumeJobWatch_ListFailsNonTransient covers the resync-List failure
// branch for an error that will not heal: it ends the resume on the first
// attempt with ErrCodeUnavailable, without waiting for the deadline.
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
	terminal, w, err := resumeJobWatch(ctx, client, "default", "j", "")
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

	terminal, w, err := resumeJobWatch(context.Background(), client, "default", "j", "")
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

	terminal, w, err := resumeJobWatch(context.Background(), client, "default", "j", "")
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
	terminal, w, err := resumeJobWatch(ctx, client, "default", "j", "")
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
		{"bare EOF", io.EOF, true},
		{"wrapped unexpected EOF without body-read text", fmt.Errorf("decoding list: %w", io.ErrUnexpectedEOF), true},
		{"GOAWAY", &url.Error{Op: "Get", URL: "https://apiserver/apis",
			Err: stderrors.New("http2: server sent GOAWAY and closed the connection; LastStreamID=5, ErrCode=NO_ERROR")}, true},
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
			if got := IsTransientAPIError(tt.err); got != tt.want {
				t.Errorf("IsTransientAPIError(%v) = %v, want %v", tt.err, got, tt.want)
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

// clientWatchErrorEvent builds the watch.Error event client-go's stream
// watcher emits when reading the watch stream fails with cause.
func clientWatchErrorEvent(cause string) watch.Event {
	reporter := apierrors.NewClientErrorReporter(500, "GET", clientWatchDecodingCause)
	return watch.Event{Type: watch.Error,
		Object: reporter.AsObject(fmt.Errorf("unable to decode an event from the watch stream: %s", cause))}
}

// TestIsRetryableWatchError pins which watch.Error events resume the wait: a
// 410, and client-go's stream read error when the connection was lost. A
// decode failure of a received event, or a server-sent error, stays fatal.
func TestIsRetryableWatchError(t *testing.T) {
	tests := []struct {
		name  string
		event watch.Event
		want  bool
	}{
		{"resource expired", watch.Event{Type: watch.Error,
			Object: &apierrors.NewResourceExpired("too old resource version").ErrStatus}, true},
		{"client connection lost", clientWatchErrorEvent("http2: client connection lost"), true},
		{"client connection refused", clientWatchErrorEvent("dial tcp 10.0.0.1:443: connect: connection refused"), true},
		{"client decode failure", clientWatchErrorEvent("json: cannot unmarshal string into Go value of type int"), false},
		{"server internal error", watch.Event{Type: watch.Error,
			Object: &apierrors.NewInternalError(stderrors.New("http2: client connection lost")).ErrStatus}, false},
		{"not an error event", watch.Event{Type: watch.Modified, Object: &batchv1.Job{}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isRetryableWatchError(tt.event); got != tt.want {
				t.Errorf("isRetryableWatchError() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestWaitForJobTerminal_WatchConnectionLostResumes covers an outage that
// black-holes the watch connection: client-go ends the watch with an error
// event rather than a close. The wait must resync and see the Job finish; a
// decode failure of a received event still ends the wait.
func TestWaitForJobTerminal_WatchConnectionLostResumes(t *testing.T) {
	tests := []struct {
		name     string
		cause    string
		wantCode errors.ErrorCode // empty: the wait returns the completed Job
	}{
		{"connection lost resumes", "http2: client connection lost", ""},
		{"decode failure is fatal", "json: cannot unmarshal string into Go value of type int", errors.ErrCodeInternal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewSimpleClientset(&batchv1.Job{ //nolint:staticcheck
				ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default", ResourceVersion: "1"},
			})
			client.PrependWatchReactor("jobs", func(k8stesting.Action) (bool, watch.Interface, error) {
				w := watch.NewFakeWithChanSize(1, false)
				ev := clientWatchErrorEvent(tt.cause)
				w.Error(ev.Object)
				return true, w, nil
			})
			client.PrependReactor("list", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, &batchv1.JobList{
					ListMeta: metav1.ListMeta{ResourceVersion: "2"},
					Items: []batchv1.Job{{
						ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default", ResourceVersion: "2"},
						Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
							{Type: batchv1.JobComplete, Status: corev1.ConditionTrue},
						}},
					}},
				}, nil
			})

			job, err := WaitForJobTerminal(context.Background(), client, "default", "j", 2*time.Second)
			if tt.wantCode != "" {
				assertStructuredCode(t, err, tt.wantCode)
				return
			}
			if err != nil {
				t.Fatalf("WaitForJobTerminal() error = %v, want the completed Job", err)
			}
			if job == nil || !isJobTerminal(job) {
				t.Fatalf("WaitForJobTerminal() = %v, want a terminal Job", job)
			}
		})
	}
}

func TestWaitForJobTerminalVerifiesObservedUID(t *testing.T) {
	for _, tt := range []struct {
		name  string
		uid   types.UID
		list  bool
		event watch.EventType
	}{
		{name: "modified event", uid: "applied", event: watch.Modified},
		{name: "deleted event", uid: "applied", event: watch.Deleted},
		{name: "resumed watch", uid: "applied", list: true},
		{name: "legacy name-only caller", event: watch.Modified},
	} {
		t.Run(tt.name, func(t *testing.T) {
			applied := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default", UID: "applied"}}
			observed := applied.DeepCopy()
			observed.UID = "replacement"
			observed.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
			client := fake.NewClientset(applied)
			client.PrependWatchReactor("jobs", func(k8stesting.Action) (bool, watch.Interface, error) {
				w := watch.NewFakeWithChanSize(1, false)
				if tt.list {
					w.Stop()
				} else {
					w.Action(tt.event, observed)
				}
				return true, w, nil
			})
			client.PrependReactor("list", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, &batchv1.JobList{Items: []batchv1.Job{*observed}}, nil
			})

			got, err := WaitForJobTerminalWithUID(t.Context(), client, "default", "j", tt.uid, time.Second)
			if tt.uid == "" {
				if err != nil || got == nil || got.UID != observed.UID {
					t.Fatalf("name-only wait returned %v, %v", got, err)
				}
				return
			}
			errorstest.WantReportedCode(t, err, errors.ErrCodeConflict)
			if got != nil {
				t.Errorf("wait returned a replacement Job: %v", got)
			}
		})
	}
}

// TestResumeJobWatch_OutageBackoffGrows pins that the resync backoff grows
// during an outage. At the production 2s base, delays of ~2s, 4s, 8s, 16s and
// 30s make about 5 Lists in a virtual minute; a delay stuck at the base would
// make about 25. It changes the package backoff, so it must not run in
// parallel.
func TestResumeJobWatch_OutageBackoffGrows(t *testing.T) {
	old := jobWatchResumeBackoff
	jobWatchResumeBackoff = defaults.K8sJobWatchResumeBackoff
	defer func() { jobWatchResumeBackoff = old }()

	var lists atomic.Int32
	synctest.Test(t, func(t *testing.T) {
		client := fake.NewSimpleClientset() //nolint:staticcheck
		client.PrependReactor("list", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
			lists.Add(1)
			return true, nil, connRefused()
		})
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		_, _, err := resumeJobWatch(ctx, client, "default", "j", "")
		assertStructuredCode(t, err, errors.ErrCodeUnavailable)
	})
	if got := lists.Load(); got < 2 || got > 8 {
		t.Errorf("List calls in a virtual minute = %d, want the backoff to grow (2..8)", got)
	}
}

// TestResumeJobWatch_OutageLogLevels pins the log levels of a failure streak:
// the first failure warns, repeats log at debug. It replaces the default
// logger, so it must not run in parallel.
func TestResumeJobWatch_OutageLogLevels(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	var lists atomic.Int32
	client := fake.NewSimpleClientset() //nolint:staticcheck
	client.PrependReactor("list", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		if lists.Add(1) <= 3 {
			return true, nil, connRefused()
		}
		return true, runningJobList(), nil
	})
	if _, _, err := resumeJobWatch(context.Background(), client, "default", "j", ""); err != nil {
		t.Fatalf("resumeJobWatch() error = %v", err)
	}

	var levels []string
	for _, line := range strings.Split(buf.String(), "\n") {
		if !strings.Contains(line, "Job watch resume failed on a transient apiserver error") {
			continue
		}
		for _, lvl := range []string{"WARN", "DEBUG"} {
			if strings.Contains(line, "level="+lvl) {
				levels = append(levels, lvl)
			}
		}
	}
	if got, want := strings.Join(levels, ","), "WARN,DEBUG,DEBUG"; got != want {
		t.Errorf("retry log levels = %s, want %s", got, want)
	}
}
