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

package pod_test

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aicr.run/pkg/k8s/pod"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// executionPod builds a pod of job "job" in the given phase.
func executionPod(name string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "ns",
			Labels: map[string]string{"batch.kubernetes.io/job-name": "job"},
		},
		Status: corev1.PodStatus{Phase: phase},
	}
}

// withContainer sets the validator container's status on p.
func withContainer(p *corev1.Pod, cs corev1.ContainerStatus) *corev1.Pod {
	cs.Name = "validator"
	p.Status.ContainerStatuses = []corev1.ContainerStatus{cs}
	return p
}

// withScheduled sets p's PodScheduled condition.
func withScheduled(p *corev1.Pod, status corev1.ConditionStatus, reason, message string) *corev1.Pod {
	p.Status.Conditions = []corev1.PodCondition{{
		Type: corev1.PodScheduled, Status: status, Reason: reason, Message: message,
	}}
	return p
}

// listSignal registers a reactor that closes the returned channel on the
// first Pods List, so a test can wait for the observer's initial List to
// complete before asserting on what it did or did not see.
func listSignal(cs *fake.Clientset) <-chan struct{} {
	listed := make(chan struct{})
	var once sync.Once
	cs.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		once.Do(func() { close(listed) })
		return false, nil, nil
	})
	return listed
}

func awaitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("observer never %s", what)
	}
}

func TestObserveJobExecutionPodStates(t *testing.T) {
	restore := pod.SetJobWatchResumeBackoffForTest(time.Millisecond)
	defer restore()

	otherJob := executionPod("x", corev1.PodRunning)
	otherJob.Labels["batch.kubernetes.io/job-name"] = "other"

	tests := []struct {
		name        string
		pods        []runtime.Object
		wantRunning bool
		wantReason  string
		wantMessage string
	}{
		{
			name:        "running pod counts as started",
			pods:        []runtime.Object{executionPod("a", corev1.PodRunning)},
			wantRunning: true,
		},
		{
			name:        "succeeded pod counts as started",
			pods:        []runtime.Object{executionPod("a", corev1.PodSucceeded)},
			wantRunning: true,
		},
		{
			name: "pending pod with a terminated container counts as started",
			pods: []runtime.Object{withContainer(executionPod("a", corev1.PodPending), corev1.ContainerStatus{
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
			})},
			wantRunning: true,
		},
		{
			name: "unschedulable pending pod reports the scheduler's reason",
			pods: []runtime.Object{withScheduled(executionPod("a", corev1.PodPending),
				corev1.ConditionFalse, "Unschedulable", "0/3 nodes are available")},
			wantReason:  "Unschedulable",
			wantMessage: "0/3 nodes are available",
		},
		{
			name: "scheduled pending pod reports the waiting container reason",
			pods: []runtime.Object{withContainer(
				withScheduled(executionPod("a", corev1.PodPending), corev1.ConditionTrue, "", ""),
				corev1.ContainerStatus{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
					Reason: "ImagePullBackOff", Message: "back-off pulling image",
				}}})},
			wantReason:  "ImagePullBackOff",
			wantMessage: "back-off pulling image",
		},
		{
			name: "pending pod with no stated reason reports none",
			pods: []runtime.Object{executionPod("a", corev1.PodPending)},
		},
		{
			name: "another job's running pod is ignored",
			pods: []runtime.Object{otherJob},
		},
		{
			name: "no pods at all",
			pods: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := fake.NewSimpleClientset(tt.pods...)
			listed := listSignal(cs)
			o := pod.ObserveJobExecution(t.Context(), cs, "ns", "job", "validator")
			awaitSignal(t, listed, "listed pods")
			got := o.Stop()
			if got.SawRunning != tt.wantRunning {
				t.Errorf("SawRunning = %v, want %v", got.SawRunning, tt.wantRunning)
			}
			if got.PendingReason != tt.wantReason || got.PendingMessage != tt.wantMessage {
				t.Errorf("pending = %q/%q, want %q/%q",
					got.PendingReason, got.PendingMessage, tt.wantReason, tt.wantMessage)
			}
			if !got.Continuous {
				t.Errorf("Continuous = false, want true for an uninterrupted observation")
			}
		})
	}
}

func TestObserveJobExecutionContinuity(t *testing.T) {
	restore := pod.SetJobWatchResumeBackoffForTest(time.Millisecond)
	defer restore()

	t.Run("an uninterrupted observation stays continuous", func(t *testing.T) {
		cs := fake.NewSimpleClientset(executionPod("a", corev1.PodPending))
		listed := listSignal(cs)
		o := pod.ObserveJobExecution(t.Context(), cs, "ns", "job", "validator")
		awaitSignal(t, listed, "listed pods")
		if got := o.Stop(); !got.Continuous || got.SawRunning {
			t.Errorf("Stop() = %+v, want continuous with no sighting", got)
		}
	})

	t.Run("a relist breaks continuity", func(t *testing.T) {
		expired := watch.NewFake()
		watches := make(chan watch.Interface, 1)
		watches <- expired
		cs := fake.NewSimpleClientset(executionPod("a", corev1.PodPending))
		cs.PrependWatchReactor("pods", func(k8stesting.Action) (bool, watch.Interface, error) {
			select {
			case w := <-watches:
				return true, w, nil
			default:
				return true, watch.NewFake(), nil
			}
		})
		listed := listSignal(cs)
		o := pod.ObserveJobExecution(t.Context(), cs, "ns", "job", "validator")
		defer o.Stop()
		// The List establishes the observation, so the break asserted below
		// is a transition and not the state the observer starts in.
		awaitSignal(t, listed, "listed pods")
		// The unbuffered fake blocks until the observer reads the 410, which
		// ends the watch and sends it back through List.
		expired.Error(&apierrors.NewResourceExpired("too old resource version").ErrStatus)
		awaitBroken(t, o)
	})

	t.Run("a failing relist breaks the observation", func(t *testing.T) {
		// The FIRST List succeeds, so the observation is established and the
		// break below is a transition. A reactor that failed every List
		// would leave Continuous false from the start, and the assertion
		// would hold without the observer doing anything at all.
		var lists atomic.Int32
		cs := fake.NewSimpleClientset()
		cs.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			if lists.Add(1) == 1 {
				return false, nil, nil
			}
			return true, nil, context.DeadlineExceeded
		})
		// The observer parks on this watch after its first List, which is
		// what holds the observation continuous long enough to be seen.
		live := watch.NewFake()
		cs.PrependWatchReactor("pods", func(k8stesting.Action) (bool, watch.Interface, error) {
			return true, live, nil
		})
		o := pod.ObserveJobExecution(t.Context(), cs, "ns", "job", "validator")
		defer o.Stop()
		awaitContinuous(t, o)
		// Ending the watch sends the observer back through List, which now
		// fails: the gap that follows is what must break continuity.
		live.Stop()
		awaitBroken(t, o)
	})

	t.Run("a failing watch breaks continuity", func(t *testing.T) {
		cs := fake.NewSimpleClientset()
		cs.PrependWatchReactor("pods", func(k8stesting.Action) (bool, watch.Interface, error) {
			return true, nil, context.DeadlineExceeded
		})
		listed := listSignal(cs)
		o := pod.ObserveJobExecution(t.Context(), cs, "ns", "job", "validator")
		defer o.Stop()
		awaitSignal(t, listed, "listed pods")
		// The outcome, not the path: a failed watch is always followed by a
		// relist, and that relist breaks continuity by itself. The case
		// pins that a watch the observer could not open leaves no
		// observation claiming to be whole, which is what a verdict reads.
		awaitBroken(t, o)
	})

	t.Run("a sighting survives a broken observation", func(t *testing.T) {
		fakeWatch := watch.NewFake()
		cs := fake.NewSimpleClientset()
		cs.PrependWatchReactor("pods", func(k8stesting.Action) (bool, watch.Interface, error) {
			return true, fakeWatch, nil
		})
		o := pod.ObserveJobExecution(t.Context(), cs, "ns", "job", "validator")
		defer o.Stop()
		fakeWatch.Modify(executionPod("a", corev1.PodRunning))
		deadline := time.Now().Add(5 * time.Second)
		for !o.SnapshotForTest().SawRunning {
			if time.Now().After(deadline) {
				t.Fatal("observer never saw the running pod")
			}
			time.Sleep(5 * time.Millisecond)
		}
	})

	t.Run("canceled context stops observation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		o := pod.ObserveJobExecution(ctx, fake.NewSimpleClientset(), "ns", "job", "validator")
		cancel()
		stopped := make(chan struct{})
		go func() { o.Stop(); close(stopped) }()
		awaitSignal(t, stopped, "returned from Stop after cancellation")
	})
}

// awaitBroken polls until the observation is no longer continuous.
//
// Continuity starts false and turns true on the first successful List, so
// this alone cannot tell a break from the state the observer starts in.
// Every caller must therefore establish the observation first — by waiting
// for a List that succeeded — or the assertion is vacuous.
func awaitBroken(t *testing.T, o *pod.JobExecutionObserver) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !o.SnapshotForTest().Continuous {
			// A latched break must survive every later success.
			time.Sleep(20 * time.Millisecond)
			if got := o.SnapshotForTest(); got.Continuous {
				t.Fatalf("continuity was un-broken after a gap: %+v", got)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("observation never lost continuity (%+v)", o.SnapshotForTest())
}

// awaitContinuous polls until the observation has been established, so a
// later assertion that it broke is a transition rather than the state the
// observer starts in.
func awaitContinuous(t *testing.T, o *pod.JobExecutionObserver) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if o.SnapshotForTest().Continuous {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("observation was never established (%+v)", o.SnapshotForTest())
}

// TestParentContextDeathBreaksContinuity pins that an observation the caller
// did not end licenses nothing. Continuity is the whole basis of a negative
// verdict, and a parent context that expires or is canceled under the
// observer truncates the window to however much of the run had elapsed — a
// pod that had not started yet may have been seconds away.
//
// The common path is exactly the one with no error in it: the observer parked
// on a healthy watch, the parent dying, the loop exiting. Nothing fails, so
// nothing would mark the gap without the deferred break.
func TestParentContextDeathBreaksContinuity(t *testing.T) {
	restore := pod.SetJobWatchResumeBackoffForTest(time.Millisecond)
	defer restore()

	t.Run("a dying parent truncates the observation", func(t *testing.T) {
		live := watch.NewFake()
		cs := fake.NewSimpleClientset(executionPod("a", corev1.PodPending))
		cs.PrependWatchReactor("pods", func(k8stesting.Action) (bool, watch.Interface, error) {
			return true, live, nil
		})
		ctx, cancel := context.WithCancel(context.Background())
		o := pod.ObserveJobExecution(ctx, cs, "ns", "job", "validator")
		awaitContinuous(t, o)
		cancel()
		if got := o.Stop(); got.Continuous {
			t.Errorf("Stop() = %+v, want continuity broken by the dying parent", got)
		}
	})

	t.Run("the caller's own Stop leaves it whole", func(t *testing.T) {
		live := watch.NewFake()
		cs := fake.NewSimpleClientset(executionPod("a", corev1.PodPending))
		cs.PrependWatchReactor("pods", func(k8stesting.Action) (bool, watch.Interface, error) {
			return true, live, nil
		})
		o := pod.ObserveJobExecution(t.Context(), cs, "ns", "job", "validator")
		awaitContinuous(t, o)
		if got := o.Stop(); !got.Continuous {
			t.Errorf("Stop() = %+v, want the observation whole", got)
		}
	})
}

// TestCancellationErrorEventIsNotAGap pins that the Error event a watch
// stream emits for its own cancellation does not break the observation.
// client-go's stream watcher does not count a "context canceled" read as an
// end of stream, so it delivers an Error event once the caller stops the
// observer. Counting it as a broken stream turned a runner that genuinely
// never started into "unknown" whenever the event won the race with the
// drain. The event is queued before consume runs, so whichever ready case
// select picks, the outcome is the one asserted.
func TestCancellationErrorEventIsNotAGap(t *testing.T) {
	tests := []struct {
		name       string
		canceled   bool
		wantBroken bool
	}{
		{name: "an error while the observation is live is a gap", canceled: false, wantBroken: true},
		{name: "an error after the caller ended it is not", canceled: true, wantBroken: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.canceled {
				cancel()
			}
			w := watch.NewFakeWithChanSize(1, false)
			w.Error(&metav1.Status{Status: metav1.StatusFailure, Message: "unable to decode an event from the watch stream: context canceled"})
			if got := pod.ConsumeWatchForTest(ctx, w); got != tt.wantBroken {
				t.Errorf("consume reported broken = %v, want %v", got, tt.wantBroken)
			}
		})
	}
}
