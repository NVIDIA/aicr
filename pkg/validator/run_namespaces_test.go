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
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/logging/loggingtest"
	"aicr.run/pkg/validator/catalog"
	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/labels"
	v1 "aicr.run/pkg/validator/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

const testRunID = "20261106-173024-0123456789abcdef"

var namespacesGVR = corev1.SchemeGroupVersion.WithResource("namespaces")

// ownedBy returns the labels a performance check's ensureNamespace stamps on
// the namespace it creates for runID.
func ownedBy(runID, component string) map[string]string {
	return map[string]string{
		labels.RunID:     runID,
		labels.ManagedBy: labels.ValueValidator,
		labels.Component: component,
	}
}

func testNamespace(name string, lbls map[string]string, terminating bool) *corev1.Namespace {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID(name + "-uid"), Labels: lbls}}
	if terminating {
		now := metav1.Now()
		ns.DeletionTimestamp = &now
		ns.Finalizers = []string{"kubernetes"}
	}
	return ns
}

func runSuffix(runID string) string { return v1.WorkloadNamespaceSuffix(runID) }

// inferenceNS and ncclNS are a run's namespaces, named and labeled as the
// performance checks create them; inferenceNS is always testRunID's.
func inferenceNS() *corev1.Namespace {
	return testNamespace(v1.InferencePerfNamespace(runSuffix(testRunID)), ownedBy(testRunID, labels.ValueInferencePerf), false)
}

func ncclNS(runID string) *corev1.Namespace {
	return testNamespace(v1.NCCLPerfNamespace("default", runSuffix(runID)), ownedBy(runID, labels.ValueNCCLPerf), false)
}

func namespaceExists(t *testing.T, cs *fake.Clientset, name string) bool {
	t.Helper()
	_, err := cs.Tracker().Get(namespacesGVR, "", name)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

func namespaceDeleted(cs *fake.Clientset) bool {
	for _, a := range cs.Actions() {
		if a.Matches("delete", "namespaces") {
			return true
		}
	}
	return false
}

func TestCleanupRunNamespaces(t *testing.T) {
	ours, ours2 := inferenceNS(), ncclNS(testRunID)
	otherRun := ncclNS("another-run")
	unlabeled := testNamespace("unlabeled", nil, false)
	// Carries the run's labels but a name no check derives for the run.
	decoyName := testNamespace("workloads", ownedBy(testRunID, labels.ValueNCCLPerf), false)
	// Named for the run but missing the ownership labels.
	decoyUnowned := testNamespace(v1.NCCLPerfNamespace("net", runSuffix(testRunID)), map[string]string{labels.RunID: testRunID}, false)
	emptyLabel := testNamespace("empty-run-id", ownedBy("", labels.ValueNCCLPerf), false)

	tests := []struct {
		name        string
		runID       string
		seed        []runtime.Object
		reactor     func(*testing.T, *fake.Clientset)
		wantCode    errors.ErrorCode // "" = success
		wantNamed   string           // namespace the error must name
		wantGone    []string
		wantKept    []string
		wantSkipped []string
		wantNoAPI   bool
	}{
		{
			name:     "deletes only this run's namespaces",
			runID:    testRunID,
			seed:     []runtime.Object{ours, ours2, otherRun, unlabeled},
			wantGone: []string{ours.Name, ours2.Name},
			wantKept: []string{otherRun.Name, unlabeled.Name},
		},
		{
			// A label alone proves nothing: the name must reconstruct from
			// the run ID, and the ownership labels must be present.
			name:        "decoys survive and the labeled one is reported",
			runID:       testRunID,
			seed:        []runtime.Object{ours, decoyName, decoyUnowned},
			wantGone:    []string{ours.Name},
			wantKept:    []string{decoyName.Name, decoyUnowned.Name},
			wantSkipped: []string{decoyName.Name},
		},
		{
			name:     "nothing labeled with the run is a no-op",
			runID:    testRunID,
			seed:     []runtime.Object{otherRun, unlabeled},
			wantKept: []string{otherRun.Name, unlabeled.Name},
		},
		{
			// An empty selector value would match a namespace labeled with
			// an empty run ID, which no run owns.
			name:      "empty run ID touches nothing",
			runID:     "",
			seed:      []runtime.Object{emptyLabel, unlabeled},
			wantKept:  []string{emptyLabel.Name, unlabeled.Name},
			wantNoAPI: true,
		},
		{
			name:  "refused delete names the namespace left behind",
			runID: testRunID,
			seed:  []runtime.Object{ours, ours2},
			reactor: func(_ *testing.T, cs *fake.Clientset) {
				cs.PrependReactor("delete", "namespaces", func(a clienttesting.Action) (bool, runtime.Object, error) {
					if a.(clienttesting.DeleteAction).GetName() != ours.Name {
						return false, nil, nil
					}
					return true, nil, apierrors.NewForbidden(corev1.Resource("namespaces"), ours.Name, nil)
				})
			},
			wantCode:  errors.ErrCodeUnauthorized,
			wantNamed: ours.Name,
			wantGone:  []string{ours2.Name},
			wantKept:  []string{ours.Name},
		},
		{
			name:  "refused list is reported with its code",
			runID: testRunID,
			seed:  []runtime.Object{ours},
			reactor: func(_ *testing.T, cs *fake.Clientset) {
				cs.PrependReactor("list", "namespaces", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(corev1.Resource("namespaces"), "", nil)
				})
			},
			wantCode: errors.ErrCodeUnauthorized,
			wantKept: []string{ours.Name},
		},
		{
			name:  "already-gone namespace is success",
			runID: testRunID,
			seed:  []runtime.Object{ours},
			reactor: func(t *testing.T, cs *fake.Clientset) {
				cs.PrependReactor("delete", "namespaces", func(clienttesting.Action) (bool, runtime.Object, error) {
					if err := cs.Tracker().Delete(namespacesGVR, "", ours.Name); err != nil {
						t.Error(err)
					}
					return true, nil, apierrors.NewNotFound(corev1.Resource("namespaces"), ours.Name)
				})
			},
			wantGone: []string{ours.Name},
		},
		{
			// The UID precondition failed: the name now holds a namespace
			// this run did not list, which is neither deleted nor waited for.
			name:  "replaced namespace is left alone",
			runID: testRunID,
			seed:  []runtime.Object{ours},
			reactor: func(t *testing.T, cs *fake.Clientset) {
				cs.PrependReactor("delete", "namespaces", func(clienttesting.Action) (bool, runtime.Object, error) {
					replacement := ours.DeepCopy()
					replacement.UID = "replacement-uid"
					if err := cs.Tracker().Update(namespacesGVR, replacement, ""); err != nil {
						t.Error(err)
					}
					return true, nil, apierrors.NewConflict(corev1.Resource("namespaces"), ours.Name, nil)
				})
			},
			wantKept: []string{ours.Name},
		},
		{
			name:  "transient wait-phase list failure is retried",
			runID: testRunID,
			seed:  []runtime.Object{ours},
			reactor: func(_ *testing.T, cs *fake.Clientset) {
				var lists atomic.Int32
				cs.PrependReactor("list", "namespaces", func(clienttesting.Action) (bool, runtime.Object, error) {
					if lists.Add(1) == 2 {
						return true, nil, apierrors.NewServiceUnavailable("apiserver restarting")
					}
					return false, nil, nil
				})
			},
			wantGone: []string{ours.Name},
		},
		{
			name:  "refused wait-phase list names the namespace",
			runID: testRunID,
			seed:  []runtime.Object{testNamespace(ours.Name, ours.Labels, true)},
			reactor: func(_ *testing.T, cs *fake.Clientset) {
				var lists atomic.Int32
				cs.PrependReactor("list", "namespaces", func(clienttesting.Action) (bool, runtime.Object, error) {
					if lists.Add(1) >= 2 {
						return true, nil, apierrors.NewForbidden(corev1.Resource("namespaces"), "", nil)
					}
					return false, nil, nil
				})
			},
			wantCode:  errors.ErrCodeUnauthorized,
			wantNamed: ours.Name,
			wantKept:  []string{ours.Name},
		},
	}
	old := runNamespaceRetryBackoff
	runNamespaceRetryBackoff = time.Millisecond
	t.Cleanup(func() { runNamespaceRetryBackoff = old })
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := fake.NewSimpleClientset(tt.seed...)
			if tt.reactor != nil {
				tt.reactor(t, cs)
			}
			v := New(WithRunID(tt.runID))

			res, err := v.cleanupRunNamespaces(t.Context(), cs,
				ours.Name, ours2.Name, decoyName.Name, decoyUnowned.Name, otherRun.Name)

			if tt.wantCode == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			} else {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				if !strings.Contains(err.Error(), tt.wantNamed) {
					t.Errorf("error %q does not name %q", err, tt.wantNamed)
				}
			}
			if !slices.Equal(res.Skipped, tt.wantSkipped) || len(res.Terminating) != 0 {
				t.Errorf("skipped=%v terminating=%v, want skipped=%v and none terminating", res.Skipped, res.Terminating, tt.wantSkipped)
			}
			for _, name := range tt.wantGone {
				if namespaceExists(t, cs, name) {
					t.Errorf("namespace %s survived", name)
				}
			}
			for _, name := range tt.wantKept {
				if !namespaceExists(t, cs, name) {
					t.Errorf("namespace %s was deleted", name)
				}
			}
			if tt.wantNoAPI && len(cs.Actions()) != 0 {
				t.Errorf("made API calls with no run ID: %v", cs.Actions())
			}
		})
	}
}

func TestCleanupRunNamespacesDeleteAndSelector(t *testing.T) {
	ns := inferenceNS()
	cs := fake.NewSimpleClientset(ns)
	var opts metav1.DeleteOptions
	var selector string
	cs.PrependReactor("delete", "namespaces", func(a clienttesting.Action) (bool, runtime.Object, error) {
		opts = a.(clienttesting.DeleteAction).GetDeleteOptions()
		return false, nil, nil
	})
	cs.PrependReactor("list", "namespaces", func(a clienttesting.Action) (bool, runtime.Object, error) {
		selector = a.(clienttesting.ListAction).GetListRestrictions().Labels.String()
		return false, nil, nil
	})

	if _, err := New(WithRunID(testRunID)).cleanupRunNamespaces(t.Context(), cs, ns.Name); err != nil {
		t.Fatal(err)
	}
	want := "aicr.run/run-id=" + testRunID +
		",app.kubernetes.io/component in (inference-perf,nccl-perf),app.kubernetes.io/managed-by=aicr-validator"
	if selector != want {
		t.Errorf("selector = %q, want %q", selector, want)
	}
	if opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != ns.UID {
		t.Errorf("delete preconditions = %+v, want UID %s", opts.Preconditions, ns.UID)
	}
	if opts.PropagationPolicy == nil || *opts.PropagationPolicy != metav1.DeletePropagationBackground {
		t.Errorf("propagation = %v, want Background", opts.PropagationPolicy)
	}
}

// TestCleanupRunNamespacesRetriesTransientDelete pins that a Delete refused
// for a transient reason is retried within the budget, pinned to the listed
// UID on every attempt, and that one still refused when the budget runs out
// is a failure naming the namespace, never one reported as terminating.
func TestCleanupRunNamespacesRetriesTransientDelete(t *testing.T) {
	old := runNamespaceRetryBackoff
	runNamespaceRetryBackoff = time.Millisecond
	t.Cleanup(func() { runNamespaceRetryBackoff = old })

	tests := []struct {
		name string
		// failures is how many Deletes answer 503 before one goes through;
		// negative answers 503 until the deadline.
		failures int
		wantErr  bool
	}{
		{name: "503 then accepted", failures: 1},
		{name: "503 until the deadline", failures: -1, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := inferenceNS()
			cs := fake.NewSimpleClientset(ns)
			var attempts atomic.Int32
			cs.PrependReactor("delete", "namespaces", func(a clienttesting.Action) (bool, runtime.Object, error) {
				n := attempts.Add(1)
				if pre := a.(clienttesting.DeleteAction).GetDeleteOptions().Preconditions; pre == nil || pre.UID == nil || *pre.UID != ns.UID {
					t.Errorf("delete attempt %d preconditions = %+v, want UID %s", n, pre, ns.UID)
				}
				if tt.failures < 0 || int(n) <= tt.failures {
					return true, nil, apierrors.NewServiceUnavailable("apiserver restarting")
				}
				return false, nil, nil
			})
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()

			res, err := New(WithRunID(testRunID)).cleanupRunNamespaces(ctx, cs, ns.Name)

			if len(res.Terminating) != 0 {
				t.Errorf("terminating = %v, want none: the delete was never accepted", res.Terminating)
			}
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got := attempts.Load(); got != int32(tt.failures+1) {
					t.Errorf("delete attempts = %d, want %d", got, tt.failures+1)
				}
				if namespaceExists(t, cs, ns.Name) {
					t.Errorf("namespace %s survived", ns.Name)
				}
				return
			}
			errorstest.WantReportedCode(t, err, errors.ErrCodeTimeout)
			if !strings.Contains(err.Error(), "deletion not accepted: "+ns.Name) {
				t.Errorf("error %q, want the namespace named as not accepted", err)
			}
			if attempts.Load() < 2 || !namespaceExists(t, cs, ns.Name) {
				t.Errorf("attempts=%d exists=%v, want retries and the namespace kept", attempts.Load(), namespaceExists(t, cs, ns.Name))
			}
		})
	}
}

// TestCleanupRunNamespacesWaitsForTermination covers a namespace still
// terminating after its delete was accepted: the cleanup waits on the watch
// until it is gone, re-lists when the watch closes or expires without
// cancellation rather than failing, fails on a watch error it cannot retry,
// and reports the namespace as terminating when the deadline comes first.
func TestCleanupRunNamespacesWaitsForTermination(t *testing.T) {
	old := runNamespaceRetryBackoff
	runNamespaceRetryBackoff = time.Millisecond
	t.Cleanup(func() { runNamespaceRetryBackoff = old })

	tests := []struct {
		name string
		// end is how the first watch ends: "deleted", "closed", "expired"
		// (the Watch call itself returns 410), "error" (a non-410
		// watch.Error event) or "never".
		end             string
		wantCode        errors.ErrorCode
		wantTerminating bool
	}{
		{name: "deleted event ends the wait", end: "deleted"},
		{name: "closed watch is re-listed, not failed", end: "closed"},
		{name: "expired watch is re-established", end: "expired"},
		{name: "non-410 watch error fails with its code", end: "error", wantCode: errors.ErrCodeUnauthorized},
		{name: "deadline reports the namespace terminating", end: "never", wantTerminating: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := testNamespace(v1.InferencePerfNamespace(runSuffix(testRunID)), ownedBy(testRunID, labels.ValueInferencePerf), true)
			cs := fake.NewSimpleClientset(ns)
			watches := make(chan *watch.RaceFreeFakeWatcher, 4)
			var watchCalls atomic.Int32
			cs.PrependWatchReactor("namespaces", func(clienttesting.Action) (bool, watch.Interface, error) {
				if tt.end == "expired" && watchCalls.Add(1) == 1 {
					return true, nil, apierrors.NewResourceExpired("too old resource version")
				}
				w := watch.NewRaceFreeFake()
				watches <- w
				return true, w, nil
			})
			ctx := t.Context()
			if tt.end == "never" {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 100*time.Millisecond)
				defer cancel()
			}
			type outcome struct {
				res runNamespaceCleanup
				err error
			}
			done := make(chan outcome, 1)
			go func() {
				res, err := New(WithRunID(testRunID)).cleanupRunNamespaces(ctx, cs, ns.Name)
				done <- outcome{res, err}
			}()

			w := <-watches
			if namespaceDeleted(cs) {
				t.Error("re-deleted a namespace already terminating")
			}
			switch tt.end {
			case "deleted", "closed", "expired":
				if err := cs.Tracker().Delete(namespacesGVR, "", ns.Name); err != nil {
					t.Fatal(err)
				}
				if tt.end == "closed" {
					w.Stop()
				} else {
					w.Delete(ns)
				}
			case "error":
				w.Error(&apierrors.NewForbidden(corev1.Resource("namespaces"), "", nil).ErrStatus)
			}

			got := <-done
			switch {
			case tt.wantCode != "":
				errorstest.WantReportedCode(t, got.err, tt.wantCode)
				if !apierrors.IsForbidden(got.err) || !strings.Contains(got.err.Error(), ns.Name) {
					t.Errorf("error %v, want the Forbidden cause and %s named", got.err, ns.Name)
				}
			case got.err != nil:
				t.Fatalf("unexpected error: %v", got.err)
			case tt.wantTerminating:
				if !slices.Equal(got.res.Terminating, []string{ns.Name}) {
					t.Errorf("terminating = %v, want [%s]", got.res.Terminating, ns.Name)
				}
			case len(got.res.Terminating) != 0:
				t.Errorf("terminating = %v, want none", got.res.Terminating)
			}
		})
	}
}

// TestCleanupAbandonedCheckMessages pins how each cleanup outcome is worded
// on the abandoned check's CTRF entry: a refusal is a cleanup failure, an
// accepted deletion that outlasts the budget is reported as still
// terminating, a run-labeled namespace not named for the run is reported as
// left in place, and the status never changes.
func TestCleanupAbandonedCheckMessages(t *testing.T) {
	tests := []struct {
		name    string
		seed    []runtime.Object
		reactor func(*testing.T, *fake.Clientset)
		want    string
		notWant string
		// wantNoDelete asserts that no namespace delete was sent.
		wantNoDelete bool
	}{
		{
			// The budget runs out between the List and the first Delete: a
			// namespace whose deletion was never sent is a failure, not one
			// "still terminating".
			name: "budget ending before the deletes is a cleanup failure",
			seed: []runtime.Object{inferenceNS(), ncclNS(testRunID)},
			reactor: func(_ *testing.T, cs *fake.Clientset) {
				var listed atomic.Bool
				cs.PrependReactor("list", "namespaces", func(clienttesting.Action) (bool, runtime.Object, error) {
					if !listed.Swap(true) {
						time.Sleep(defaults.ValidatorWorkloadNamespaceCleanupTimeout + time.Second)
					}
					return false, nil, nil
				})
			},
			want: "workload namespace cleanup failed: [TIMEOUT] deletion not attempted: " +
				inferenceNS().Name,
			notWant:      "deletion requested",
			wantNoDelete: true,
		},
		{
			name: "refused delete is a cleanup failure",
			seed: []runtime.Object{inferenceNS()},
			reactor: func(_ *testing.T, cs *fake.Clientset) {
				cs.PrependReactor("delete", "namespaces", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(corev1.Resource("namespaces"), "", nil)
				})
			},
			want:    "workload namespace cleanup failed: ",
			notWant: "still terminating",
		},
		{
			// The apiserver accepts the delete, but finalizers hold the
			// namespace past the budget.
			name: "accepted delete that outlasts the budget is still terminating",
			seed: []runtime.Object{inferenceNS()},
			reactor: func(t *testing.T, cs *fake.Clientset) {
				cs.PrependReactor("delete", "namespaces", func(a clienttesting.Action) (bool, runtime.Object, error) {
					obj, err := cs.Tracker().Get(namespacesGVR, "", a.(clienttesting.DeleteAction).GetName())
					if err != nil {
						t.Error(err)
						return true, nil, err
					}
					ns := obj.(*corev1.Namespace).DeepCopy()
					now := metav1.Now()
					ns.DeletionTimestamp = &now
					ns.Finalizers = []string{"kubernetes"}
					if err := cs.Tracker().Update(namespacesGVR, ns, ""); err != nil {
						t.Error(err)
					}
					return true, nil, nil
				})
			},
			want: "workload namespace deletion requested but still terminating after " +
				defaults.ValidatorWorkloadNamespaceCleanupTimeout.String() + ": " + inferenceNS().Name,
			notWant: "cleanup failed",
		},
		{
			name:    "labeled namespace not named for the run is reported",
			seed:    []runtime.Object{testNamespace("workloads", ownedBy(testRunID, labels.ValueNCCLPerf), false)},
			want:    "run-labeled namespaces not named for this run left in place: workloads",
			notWant: "cleanup failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cs := fake.NewSimpleClientset(tt.seed...)
				if tt.reactor != nil {
					tt.reactor(t, cs)
				}
				builder := ctrf.NewBuilder("aicr", "test", string(PhasePerformance))
				result := &ctrf.ValidatorResult{Name: "inference-perf", Phase: string(PhasePerformance), ExitCode: -1, TerminationMsg: "validation failed: x"}
				builder.AddResult(result)

				New(WithRunID(testRunID)).cleanupAbandonedCheck(t.Context(), cs, builder, result, inferenceNS().Name)

				got := builder.Build().Results.Tests[0]
				if !strings.HasPrefix(got.Message, "validation failed: x; ") || !strings.Contains(got.Message, tt.want) ||
					strings.Contains(got.Message, tt.notWant) {

					t.Errorf("message = %q, want %q and not %q", got.Message, tt.want, tt.notWant)
				}
				if got.Status != ctrf.StatusOther {
					t.Errorf("status = %s, want %s unchanged", got.Status, ctrf.StatusOther)
				}
				if tt.wantNoDelete && namespaceDeleted(cs) {
					t.Error("sent a namespace delete after the budget ran out")
				}
			})
		})
	}
}

// abandonClient is a fake cluster whose validator Jobs either complete with a
// passing pod or, when waitFails, cannot be watched, so the orchestrator
// abandons them with no pod ever found.
func abandonClient(t *testing.T, waitFails bool, objs ...runtime.Object) *fake.Clientset {
	t.Helper()
	if !waitFails {
		return jobOutcomeClient(t, batchv1.JobComplete, &corev1.PodStatus{
			Phase: corev1.PodSucceeded,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name: "validator", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0, Message: "completed"}},
			}},
		}, objs...)
	}
	cs := jobOutcomeClient(t, "", nil, objs...)
	cs.PrependWatchReactor("jobs", func(clienttesting.Action) (bool, watch.Interface, error) {
		return true, nil, apierrors.NewServiceUnavailable("injected wait failure")
	})
	return cs
}

// jobOutcomeClient is a fake cluster whose validator Jobs are created already
// carrying cond, when it is not empty, and one pod with podStatus, when it is
// not nil.
func jobOutcomeClient(t *testing.T, cond batchv1.JobConditionType, podStatus *corev1.PodStatus, objs ...runtime.Object) *fake.Clientset {
	t.Helper()
	cs := fake.NewSimpleClientset(objs...)
	cs.PrependReactor("patch", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
		var j batchv1.Job
		if err := json.Unmarshal(a.(clienttesting.PatchAction).GetPatch(), &j); err != nil {
			t.Error(err)
			return true, nil, err
		}
		if cond != "" {
			j.Status.Conditions = []batchv1.JobCondition{{Type: cond, Status: corev1.ConditionTrue}}
		}
		if podStatus != nil {
			p := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: j.Name + "-pod", Namespace: j.Namespace, Labels: map[string]string{"batch.kubernetes.io/job-name": j.Name}},
				Status:     *podStatus.DeepCopy(),
			}
			if err := cs.Tracker().Add(p); err != nil {
				t.Error(err)
				return true, nil, err
			}
		}
		if err := cs.Tracker().Add(&j); err != nil {
			t.Error(err)
			return true, nil, err
		}
		return true, &j, nil
	})
	cs.PrependReactor("patch", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &corev1.ConfigMap{}, nil
	})
	return cs
}

// unknownFateLog is the warning runPhase logs when it cannot tell whether a
// failed check's pod was killed.
const unknownFateLog = "leaving workload namespaces of failed validator: could not tell whether its pod was killed"

// TestRunPhaseKilledCheckCleansRunNamespaces covers issue #4395: a check whose
// Job ends Failed because its pod was killed, not because the check exited on
// its own, never ran its own teardown, so the orchestrator deletes the run's
// workload namespaces as it does for an abandoned check.
func TestRunPhaseKilledCheckCleansRunNamespaces(t *testing.T) {
	const ncclCheck = "nccl-all-reduce-bw"
	terminated := func(exitCode int32, reason string) []corev1.ContainerStatus {
		return []corev1.ContainerStatus{{Name: "validator", State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: exitCode, Reason: reason},
		}}}
	}
	oomKilled := &corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: terminated(137, "OOMKilled")}
	tests := []struct {
		name      string
		check     string
		cond      batchv1.JobConditionType
		pod       *corev1.PodStatus
		podLists  podListFailure
		noCleanup bool
		retain    string // AICR_INFERENCE_PERF_NO_CLEANUP
		wantGone  bool
		wantWarn  bool
	}{
		{
			name: "check that exited non-zero on its own leaves cleanup to the check",
			cond: batchv1.JobFailed,
			pod:  &corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: terminated(1, "Error")},
		},
		{
			name:     "OOMKilled check's namespace is deleted",
			cond:     batchv1.JobFailed,
			pod:      &corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: terminated(137, "OOMKilled")},
			wantGone: true,
		},
		{
			name:     "SIGKILLed check's namespace is deleted",
			cond:     batchv1.JobFailed,
			pod:      &corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: terminated(137, "Error")},
			wantGone: true,
		},
		{
			name: "evicted check's namespace is deleted",
			cond: batchv1.JobFailed,
			pod: &corev1.PodStatus{
				Phase: corev1.PodFailed, Reason: "Evicted",
				ContainerStatuses: terminated(3, "Error"),
			},
			wantGone: true,
		},
		{
			name: "lost node with no terminated record is deleted",
			cond: batchv1.JobFailed,
			pod: &corev1.PodStatus{
				Phase:      corev1.PodFailed,
				Conditions: []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "DeletionByPodGC"}},
				ContainerStatuses: []corev1.ContainerStatus{{Name: "validator", State: corev1.ContainerState{
					Running: &corev1.ContainerStateRunning{},
				}}},
			},
			wantGone: true,
		},
		{
			// A lingering DisruptionTarget must not turn a same-run retry's
			// own exit into a reap of the live worker's namespace.
			name: "disrupted check that exited non-zero on its own leaves the live namespace",
			cond: batchv1.JobFailed,
			pod: &corev1.PodStatus{
				Phase:             corev1.PodFailed,
				Conditions:        []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "DeletionByPodGC"}},
				ContainerStatuses: terminated(1, "Error"),
			},
		},
		{
			name: "disrupted check that caught SIGTERM leaves cleanup to the check",
			cond: batchv1.JobFailed,
			pod: &corev1.PodStatus{
				Phase:             corev1.PodFailed,
				Conditions:        []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "DeletionByPodGC"}},
				ContainerStatuses: terminated(3, "Error"),
			},
		},
		{
			name: "disrupted check that was SIGKILLed is deleted",
			cond: batchv1.JobFailed,
			pod: &corev1.PodStatus{
				Phase:             corev1.PodFailed,
				Conditions:        []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "DeletionByPodGC"}},
				ContainerStatuses: terminated(137, "Error"),
			},
			wantGone: true,
		},
		{
			name:     "check with no pod termination record is deleted",
			cond:     batchv1.JobFailed,
			wantGone: true,
		},
		{
			name: "succeeded check with no pod termination record leaves cleanup to the check",
			cond: batchv1.JobComplete,
		},
		{
			name: "succeeded check leaves cleanup to the check",
			cond: batchv1.JobComplete,
			pod:  &corev1.PodStatus{Phase: corev1.PodSucceeded, ContainerStatuses: terminated(0, "Completed")},
		},
		{
			name:      "no-cleanup keeps the killed check's namespace",
			cond:      batchv1.JobFailed,
			pod:       oomKilled,
			noCleanup: true,
		},
		{
			// A same-run retry that exits on a conflict protects a live
			// worker's namespace; a later failed pod List must not reap it.
			name:     "exited check is classified from the pod already read",
			cond:     batchv1.JobFailed,
			pod:      &corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: terminated(1, "Error")},
			podLists: failSecondPodLookup,
		},
		{
			name:     "unknown pod fate is not reaped and is logged",
			cond:     batchv1.JobFailed,
			pod:      oomKilled,
			podLists: failEveryPodList,
			wantWarn: true,
		},
		{
			name:      "no-cleanup skips the classification",
			cond:      batchv1.JobFailed,
			pod:       oomKilled,
			podLists:  failEveryPodList,
			noCleanup: true,
		},
		{
			name:     "retained namespace skips the classification",
			check:    v1.InferencePerfCheckName,
			cond:     batchv1.JobFailed,
			pod:      oomKilled,
			podLists: failEveryPodList,
			retain:   "1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AICR_INFERENCE_PERF_NO_CLEANUP", tt.retain)
			logs := loggingtest.CaptureJSON(t, slog.LevelInfo)
			check := tt.check
			if check == "" {
				check = ncclCheck
			}
			ours := ncclNS(testRunID)
			otherRun := ncclNS("another-run")
			cs := jobOutcomeClient(t, tt.cond, tt.pod, ours, otherRun)
			failPodLists(cs, tt.podLists)
			cat := &catalog.ValidatorCatalog{Validators: []catalog.ValidatorEntry{
				{Name: check, Phase: "performance", Image: "example.com/check:v1"},
			}}
			v := New(WithRunID(testRunID), WithCleanup(!tt.noCleanup))

			if _, err := v.runPhase(t.Context(), cs, nil, cat, catalogSelection{}, PhasePerformance,
				validationWithChecks(map[Phase][]string{PhasePerformance: {check}})); err != nil {
				t.Fatalf("runPhase: %v", err)
			}

			if warned := strings.Contains(logs.String(), unknownFateLog); warned != tt.wantWarn {
				t.Errorf("logged unknown pod fate = %v, want %v", warned, tt.wantWarn)
			}
			if tt.wantWarn {
				if rec := loggingtest.FindRecord(t, logs.Bytes(), unknownFateLog); rec["name"] != check || rec["runID"] != testRunID {
					t.Errorf("unknown pod fate log = %v, want name %s and runID %s", rec, check, testRunID)
				}
			}

			if exists := namespaceExists(t, cs, ours.Name); exists == tt.wantGone {
				t.Errorf("run namespace exists = %v, want gone = %v", exists, tt.wantGone)
			}
			if !tt.wantGone && namespaceDeleted(cs) {
				t.Error("issued a namespace delete")
			}
			if !namespaceExists(t, cs, otherRun.Name) {
				t.Errorf("namespace %s of another run was deleted", otherRun.Name)
			}
		})
	}
}

func replaceAppliedJob(t *testing.T, cs *fake.Clientset) {
	t.Helper()
	cs.PrependReactor("patch", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
		var applied batchv1.Job
		if err := json.Unmarshal(a.(clienttesting.PatchAction).GetPatch(), &applied); err != nil {
			return true, nil, err
		}
		applied.UID = "applied"
		current := applied.DeepCopy()
		current.UID = "replacement"
		current.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		return true, &applied, cs.Tracker().Add(current)
	})
}

func TestCleanupAbandonedCheckWithoutTarget(t *testing.T) {
	cs := fake.NewSimpleClientset()
	builder := ctrf.NewBuilder("aicr", "test", string(PhasePerformance))
	result := &ctrf.ValidatorResult{Name: "deployment", Phase: string(PhasePerformance), ExitCode: -1}
	builder.AddResult(result)
	New(WithRunID(testRunID)).cleanupAbandonedCheck(t.Context(), cs, builder, result, "")
	if actions := cs.Actions(); len(actions) != 0 {
		t.Errorf("empty target made %d API calls, first was %s", len(actions), actions[0].GetVerb())
	}
}

// TestRunPhaseAbandonCleansRunNamespaces covers issue #3709: a check the
// orchestrator abandons after a wait failure has its pod killed with its Job,
// so the workload namespace it created for the run is deleted by the
// orchestrator, and a failure to do so is recorded on the check's result.
func TestRunPhaseAbandonCleansRunNamespaces(t *testing.T) {
	const ncclCheck = "nccl-all-reduce-bw"
	tests := []struct {
		name             string
		check            string
		waitFails        bool
		noCleanup        bool
		retain           string // AICR_INFERENCE_PERF_NO_CLEANUP
		deleteFails      bool
		jobDeleteFails   bool
		terminationFails bool
		uidConflict      bool
		deleteConflict   bool
		wantGone         bool
		wantCleanupMsg   bool
		wantSkipped      string
	}{
		{name: "abandoned check's namespace is deleted", check: ncclCheck, waitFails: true, wantGone: true},
		{name: "abandoned NVLS namespace is deleted", check: v1.NCCLAllReduceBWNvlsCheckName, waitFails: true, wantGone: true},
		{name: "abandoned inference namespace is deleted", check: v1.InferencePerfCheckName, waitFails: true, wantGone: true},
		{name: "unrelated check cannot delete an NCCL namespace", check: "other-check", waitFails: true},
		{name: "no workload namespace on refused delete", check: "deployment", waitFails: true, jobDeleteFails: true},
		{name: "no workload namespace on identity change", check: "conformance", uidConflict: true},
		{name: "delete failure is recorded on the result", check: ncclCheck, waitFails: true, deleteFails: true, wantCleanupMsg: true},
		{name: "a failed Job deletion leaves the workload namespace", check: ncclCheck, waitFails: true, jobDeleteFails: true, wantSkipped: "validator Job deletion was not confirmed"},
		{name: "unknown Pod termination leaves the workload namespace", check: ncclCheck, waitFails: true, terminationFails: true, wantSkipped: "validator Pod termination was not confirmed"},
		{name: "a Job UID conflict leaves the workload namespace", check: ncclCheck, uidConflict: true, wantSkipped: "validator Job identity changed"},
		{name: "identity change takes precedence over delete conflict", check: ncclCheck, uidConflict: true, deleteConflict: true, wantSkipped: "validator Job identity changed"},
		{name: "retained inference-perf namespace is kept", check: v1.InferencePerfCheckName, waitFails: true, retain: "1"},
		{name: "no-cleanup keeps the abandoned check's namespace", check: ncclCheck, waitFails: true, noCleanup: true},
		{name: "completed check leaves cleanup to the check", check: ncclCheck},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AICR_INFERENCE_PERF_NO_CLEANUP", tt.retain)
			logs := loggingtest.CaptureJSON(t, slog.LevelInfo)
			ours := ncclNS(testRunID)
			switch tt.check {
			case v1.InferencePerfCheckName:
				ours = inferenceNS()
			case v1.NCCLAllReduceBWNvlsCheckName:
				ours = testNamespace(v1.NCCLPerfNamespace("nvls", runSuffix(testRunID)), ownedBy(testRunID, labels.ValueNCCLPerf), false)
			}
			otherRun := ncclNS("another-run")
			unlabeled := testNamespace("unlabeled", nil, false)
			cs := abandonClient(t, tt.waitFails, ours, otherRun, unlabeled)
			if tt.uidConflict {
				replaceAppliedJob(t, cs)
				cs.PrependReactor("delete", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
					del := a.(clienttesting.DeleteAction)
					if tt.deleteConflict {
						pre := del.GetDeleteOptions().Preconditions
						if pre == nil || pre.UID == nil || *pre.UID != "applied" {
							t.Errorf("delete preconditions = %+v, want applied UID", pre)
						}
						return true, nil, apierrors.NewConflict(batchv1.Resource("jobs"), del.GetName(), nil)
					}
					return true, nil, apierrors.NewNotFound(batchv1.Resource("jobs"), del.GetName())
				})
			}
			if tt.jobDeleteFails {
				cs.PrependReactor("delete", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(batchv1.Resource("jobs"), a.(clienttesting.DeleteAction).GetName(), nil)
				})
			}
			if tt.terminationFails {
				var requested atomic.Bool
				cs.PrependReactor("delete", "jobs", func(clienttesting.Action) (bool, runtime.Object, error) {
					requested.Store(true)
					return false, nil, nil
				})
				cs.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
					if requested.Load() {
						return true, nil, apierrors.NewForbidden(corev1.Resource("pods"), "", nil)
					}
					return false, nil, nil
				})
			}
			if tt.deleteFails {
				cs.PrependReactor("delete", "namespaces", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(corev1.Resource("namespaces"), ours.Name, nil)
				})
			}
			cat := &catalog.ValidatorCatalog{Validators: []catalog.ValidatorEntry{
				{Name: tt.check, Phase: "performance", Image: "example.com/check:v1"},
			}}
			v := New(WithRunID(testRunID), WithCleanup(!tt.noCleanup))

			got, err := v.runPhase(t.Context(), cs, nil, cat, catalogSelection{}, PhasePerformance,
				validationWithChecks(map[Phase][]string{PhasePerformance: {tt.check}}))
			if err != nil {
				t.Fatalf("runPhase: %v", err)
			}

			result := got.Report.Results.Tests[0]
			wantStatus := ctrf.StatusPassed
			if tt.uidConflict {
				if !slices.ContainsFunc(cs.Actions(), func(a clienttesting.Action) bool { return a.Matches("delete", "jobs") }) {
					t.Fatal("missing Job delete attempt")
				}
				wantStatus = ctrf.StatusOther
				if !strings.Contains(result.Message, "Job was replaced") {
					t.Errorf("message=%q, want the Job identity conflict", result.Message)
				}
			}
			if tt.waitFails {
				wantStatus = ctrf.StatusOther
				if !strings.Contains(result.Message, "injected wait failure") {
					t.Errorf("message=%q, want the wait cause", result.Message)
				}
				if rec := loggingtest.FindRecord(t, logs.Bytes(), "validator wait failed"); rec["runID"] != testRunID || rec["name"] != tt.check {
					t.Errorf("wait failure log = %v, want runID %s and name %s", rec, testRunID, tt.check)
				}
			}
			if result.Status != wantStatus {
				t.Errorf("status=%s, want %s", result.Status, wantStatus)
			}
			if has := strings.Contains(result.Message, "workload namespace cleanup failed: "); has != tt.wantCleanupMsg {
				t.Errorf("message=%q, cleanup failure recorded = %v, want %v", result.Message, has, tt.wantCleanupMsg)
			}
			if checkWorkloadNamespace(cat.Validators[0], testRunID) == "" && slices.ContainsFunc(cs.Actions(), func(a clienttesting.Action) bool {
				return a.Matches("list", "namespaces")
			}) {

				t.Error("listed namespaces for a check without a workload namespace")
			}
			const skipPrefix = "workload namespace cleanup skipped: "
			if tt.wantSkipped != "" {
				if !strings.Contains(result.Message, skipPrefix+tt.wantSkipped) {
					t.Errorf("message=%q, want %q", result.Message, skipPrefix+tt.wantSkipped)
				}
			} else if strings.Contains(result.Message, skipPrefix) {
				t.Errorf("message=%q, unexpected cleanup skip", result.Message)
			}
			if tt.wantCleanupMsg {
				rec := loggingtest.FindRecord(t, logs.Bytes(), "failed to clean up workload namespaces of abandoned or killed validator")
				if rec["runID"] != testRunID {
					t.Errorf("cleanup failure log = %v, want runID %s", rec, testRunID)
				}
			}
			if exists := namespaceExists(t, cs, ours.Name); exists == tt.wantGone {
				t.Errorf("run namespace exists = %v, want gone = %v", exists, tt.wantGone)
			}
			if !tt.wantGone && !tt.deleteFails && namespaceDeleted(cs) {
				t.Error("issued a namespace delete")
			}
			for _, name := range []string{otherRun.Name, unlabeled.Name} {
				if !namespaceExists(t, cs, name) {
					t.Errorf("namespace %s not owned by the run was deleted", name)
				}
			}
		})
	}
}

// podListFailure selects which pod Lists failPodLists fails.
type podListFailure int

const (
	podListsSucceed podListFailure = iota
	// failSecondPodLookup fails, once, the second pod List made without a
	// field selector (the first is the result capture's), and every List the
	// Job pod observer makes, so the observer records nothing.
	failSecondPodLookup
	// failEveryPodList fails every pod List with a non-transient error.
	failEveryPodList
)

func failPodLists(cs *fake.Clientset, mode podListFailure) {
	if mode == podListsSucceed {
		return
	}
	var lookups atomic.Int32
	cs.PrependReactor("list", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if mode == failEveryPodList {
			return true, nil, apierrors.NewForbidden(corev1.Resource("pods"), "", nil)
		}
		if !a.(clienttesting.ListAction).GetListRestrictions().Fields.Empty() {
			return true, nil, apierrors.NewServiceUnavailable("injected observer List failure")
		}
		if lookups.Add(1) == 2 {
			return true, nil, apierrors.NewServiceUnavailable("injected pod lookup failure")
		}
		return false, nil, nil
	})
}

// TestRunPhaseCanceledSkipsKilledClassification checks that a run canceled
// while capturing a failed check's result neither classifies its pod nor
// deletes its workload namespace: the capture's pod lookup cancels the run and
// fails, so a classification would log the unknown-fate warning.
func TestRunPhaseCanceledSkipsKilledClassification(t *testing.T) {
	const ncclCheck = "nccl-all-reduce-bw"
	t.Setenv("AICR_INFERENCE_PERF_NO_CLEANUP", "")
	logs := loggingtest.CaptureJSON(t, slog.LevelInfo)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ours := ncclNS(testRunID)
	cs := jobOutcomeClient(t, batchv1.JobFailed, &corev1.PodStatus{
		Phase: corev1.PodFailed,
		ContainerStatuses: []corev1.ContainerStatus{{Name: "validator", State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"},
		}}},
	}, ours)
	cs.PrependReactor("list", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.(clienttesting.ListAction).GetListRestrictions().Fields.Empty() {
			cancel()
		}
		return true, nil, apierrors.NewServiceUnavailable("injected pod List failure")
	})
	cat := &catalog.ValidatorCatalog{Validators: []catalog.ValidatorEntry{
		{Name: ncclCheck, Phase: "performance", Image: "example.com/check:v1"},
	}}
	v := New(WithRunID(testRunID), WithCleanup(true))

	// The run is interrupted, so its error is expected and not the subject.
	_, _ = v.runPhase(ctx, cs, nil, cat, catalogSelection{}, PhasePerformance,
		validationWithChecks(map[Phase][]string{PhasePerformance: {ncclCheck}}))

	if ctx.Err() == nil {
		t.Fatal("the pod lookup never ran, so the run was not canceled")
	}
	if strings.Contains(logs.String(), unknownFateLog) {
		t.Error("classified a check's pod after the run was canceled")
	}
	if !namespaceExists(t, cs, ours.Name) {
		t.Error("deleted the run's workload namespace after the run was canceled")
	}
}

func TestRunPhaseAbandonKeepsOtherChecksNamespaces(t *testing.T) {
	const ordinary, network = v1.NCCLAllReduceBWCheckName, v1.NCCLAllReduceBWNetCheckName
	for _, tt := range []struct{ name, first, second string }{
		{"catalog names", ordinary, network},
		{"swapped names", network, ordinary},
		{"aliases", "site-default", "site-net"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			first, second := tt.first, tt.second
			earlier := ncclNS(testRunID)
			later := testNamespace(v1.NCCLPerfNamespace("net", runSuffix(testRunID)), ownedBy(testRunID, labels.ValueNCCLPerf), false)
			cs := abandonClient(t, true, earlier, later, inferenceNS())
			var deletes atomic.Int32
			cs.PrependReactor("delete", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
				if deletes.Add(1) == 1 {
					return true, nil, apierrors.NewForbidden(batchv1.Resource("jobs"), a.(clienttesting.DeleteAction).GetName(), nil)
				}
				return false, nil, nil
			})
			cat := &catalog.ValidatorCatalog{Validators: []catalog.ValidatorEntry{
				{Name: first, Args: []string{ordinary}, Phase: "performance", Image: "example.com/check:v1"},
				{Name: second, Args: []string{network}, Phase: "performance", Image: "example.com/check:v1"},
			}}
			v := New(WithRunID(testRunID), WithCleanup(true))
			got, err := v.runPhase(t.Context(), cs, nil, cat, catalogSelection{}, PhasePerformance,
				validationWithChecks(map[Phase][]string{PhasePerformance: {first, second}}))
			if err != nil {
				t.Fatal(err)
			}
			results := got.Report.Results.Tests
			var commands []string
			for _, action := range cs.Actions() {
				if action.Matches("patch", "jobs") {
					var applied batchv1.Job
					if err := json.Unmarshal(action.(clienttesting.PatchAction).GetPatch(), &applied); err != nil {
						t.Fatal(err)
					}
					commands = append(commands, applied.Spec.Template.Spec.Containers[0].Args[0])
				}
			}
			if !slices.Equal(commands, []string{ordinary, network}) {
				t.Fatalf("dispatched checks = %v, want default then NET", commands)
			}
			if len(results) != 2 || results[0].Name != first || results[1].Name != second {
				t.Fatalf("expected report names %s and %s, got %+v", first, second, results)
			}
			if !strings.Contains(results[0].Message, "validator Job deletion was not confirmed") {
				t.Fatalf("expected the first check to skip cleanup, got %+v", results)
			}
			if !namespaceExists(t, cs, earlier.Name) || !namespaceExists(t, cs, inferenceNS().Name) {
				t.Error("the second check deleted another check's namespace")
			}
			if namespaceExists(t, cs, later.Name) {
				t.Error("the second check left its own abandoned namespace")
			}
		})
	}
}

func TestRunPhaseRetriesTransientPodListAfterJobDeletion(t *testing.T) {
	for _, tt := range []struct {
		name       string
		check      string
		persistent bool
	}{
		{name: "recovers", check: v1.NCCLAllReduceBWCheckName},
		{name: "alias recovers", check: "site-default"},
		{name: "exhausts the original budget", check: v1.NCCLAllReduceBWCheckName, persistent: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ns := ncclNS(testRunID)
				cs := abandonClient(t, true, ns)
				var deleted atomic.Bool
				var attempts atomic.Int32
				cs.PrependReactor("delete", "jobs", func(clienttesting.Action) (bool, runtime.Object, error) {
					deleted.Store(true)
					return false, nil, nil
				})
				cs.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
					if deleted.Load() && (attempts.Add(1) == 1 || tt.persistent) {
						return true, nil, apierrors.NewServiceUnavailable("temporary Pod list failure")
					}
					return false, nil, nil
				})
				check := tt.check
				cat := &catalog.ValidatorCatalog{Validators: []catalog.ValidatorEntry{
					{Name: check, Args: []string{v1.NCCLAllReduceBWCheckName}, Phase: "performance", Image: "example.com/check:v1"},
				}}
				v := New(WithRunID(testRunID), WithCleanup(true))
				start := time.Now()
				got, err := v.runPhase(t.Context(), cs, nil, cat, catalogSelection{}, PhasePerformance,
					validationWithChecks(map[Phase][]string{PhasePerformance: {check}}))
				if err != nil {
					t.Fatal(err)
				}
				result := got.Report.Results.Tests[0]
				if tt.persistent {
					if elapsed := time.Since(start); elapsed != defaults.K8sPodTerminationWaitTimeout || attempts.Load() < 2 {
						t.Errorf("Pod lists after delete = %d over %v, want retries within the termination budget", attempts.Load(), elapsed)
					}
					if !namespaceExists(t, cs, ns.Name) || !strings.Contains(result.Message, "validator Pod termination was not confirmed") {
						t.Errorf("expected skipped cleanup after retries: %+v", result)
					}
					return
				}
				if attempts.Load() != 2 || namespaceExists(t, cs, ns.Name) {
					t.Errorf("Pod lists after delete = %d, want a retry and namespace removal", attempts.Load())
				}
				if result.Status != ctrf.StatusOther || strings.Contains(result.Message, "cleanup skipped") {
					t.Errorf("unexpected result after retry: %+v", result)
				}
			})
		})
	}
}

// A lost DELETE response does not tell us whether the Job still exists.
// Only a confirmed absence followed by Pod termination permits cleanup.
func TestRunPhaseConfirmsJobDeletion(t *testing.T) {
	const unconfirmed = "validator Job deletion was not confirmed"
	for _, tt := range []struct {
		name         string
		remove       bool
		replace      bool
		forbidGet    bool
		forbidPods   bool
		forbidDelete bool
		wantSkip     string
	}{
		{name: "lost acknowledgement", remove: true},
		{name: "unknown Pods", remove: true, forbidPods: true, wantSkip: "validator Pod termination was not confirmed"},
		{name: "replacement", remove: true, replace: true, wantSkip: unconfirmed},
		{name: "still present", wantSkip: unconfirmed},
		{name: "unreadable", remove: true, forbidGet: true, wantSkip: unconfirmed},
		{name: "denied delete", forbidDelete: true, wantSkip: unconfirmed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ns := ncclNS(testRunID)
			cs := abandonClient(t, true, ns)
			jobs := batchv1.SchemeGroupVersion.WithResource("jobs")
			var deletes, reads atomic.Int32
			cs.PrependReactor("patch", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
				var j batchv1.Job
				if err := json.Unmarshal(a.(clienttesting.PatchAction).GetPatch(), &j); err != nil {
					return true, nil, err
				}
				j.UID = "applied"
				return true, &j, cs.Tracker().Add(&j)
			})
			cs.PrependReactor("delete", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
				d := a.(clienttesting.DeleteAction)
				pre := d.GetDeleteOptions().Preconditions
				if deletes.Add(1) != 1 || pre == nil || pre.UID == nil || *pre.UID != "applied" {
					t.Error("expected exactly one delete pinned to the applied UID")
				}
				if tt.forbidDelete {
					// A network-related message must not override a definitive status.
					return true, nil, apierrors.NewForbidden(batchv1.Resource("jobs"), d.GetName(), fmt.Errorf("policy check: i/o timeout"))
				}
				if tt.remove {
					if err := cs.Tracker().Delete(jobs, d.GetNamespace(), d.GetName()); err != nil {
						t.Error(err)
					}
				}
				if tt.replace {
					next := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: d.GetName(), Namespace: d.GetNamespace(), UID: "replacement"}}
					if err := cs.Tracker().Add(next); err != nil {
						t.Error(err)
					}
				}
				return true, nil, apierrors.NewServiceUnavailable("lost delete response")
			})
			cs.PrependReactor("get", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
				if deletes.Load() > 0 {
					reads.Add(1)
					if tt.forbidGet {
						return true, nil, apierrors.NewForbidden(batchv1.Resource("jobs"), a.(clienttesting.GetAction).GetName(), nil)
					}
				}
				return false, nil, nil
			})
			if tt.forbidPods {
				cs.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
					if deletes.Load() > 0 {
						return true, nil, apierrors.NewForbidden(corev1.Resource("pods"), "", nil)
					}
					return false, nil, nil
				})
			}
			const check = v1.NCCLAllReduceBWCheckName
			cat := &catalog.ValidatorCatalog{Validators: []catalog.ValidatorEntry{{Name: check, Phase: "performance", Image: "example.com/check:v1"}}}
			got, err := New(WithRunID(testRunID), WithCleanup(true)).runPhase(t.Context(), cs, nil, cat, catalogSelection{}, PhasePerformance,
				validationWithChecks(map[Phase][]string{PhasePerformance: {check}}))
			if err != nil {
				t.Fatal(err)
			}
			wantReads := int32(1)
			if tt.forbidDelete {
				wantReads = 0
			}
			if deletes.Load() != 1 || reads.Load() != wantReads {
				t.Errorf("Job deletes and confirmation reads = %d, %d, want 1, %d", deletes.Load(), reads.Load(), wantReads)
			}
			result := got.Report.Results.Tests[0]
			if result.Status != ctrf.StatusOther || !strings.Contains(result.Message, "injected wait failure") {
				t.Errorf("unexpected verdict or cleanup report: %+v", result)
			}
			wantGone := tt.wantSkip == ""
			if strings.Contains(result.Message, "cleanup skipped") == wantGone || !strings.Contains(result.Message, tt.wantSkip) {
				t.Errorf("message = %q, want skip reason %q", result.Message, tt.wantSkip)
			}
			if namespaceDeleted(cs) != wantGone || namespaceExists(t, cs, ns.Name) == wantGone {
				t.Errorf("namespace deletion, want %v", wantGone)
			}
		})
	}
}

// A transient API error only warrants extra work if cleanup can still proceed.
func TestRunPhaseSkipsIneligibleCleanupRetries(t *testing.T) {
	for _, tt := range []struct {
		name                                                 string
		completed, noNamespace, conflict, refused, permanent bool
	}{
		{name: "completed", completed: true},
		{name: "no workload namespace", noNamespace: true},
		{name: "identity conflict", conflict: true},
		{name: "delete refused", refused: true},
		{name: "permanent Pod list error", permanent: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				check := v1.NCCLAllReduceBWCheckName
				if tt.noNamespace {
					check = "deployment"
				}
				cs := abandonClient(t, !tt.completed, ncclNS(testRunID))
				if tt.conflict {
					replaceAppliedJob(t, cs)
				}
				var deleted atomic.Bool
				var lists, reads atomic.Int32
				cs.PrependReactor("delete", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
					deleted.Store(true)
					if tt.permanent {
						return false, nil, nil
					}
					if tt.refused {
						return true, nil, apierrors.NewForbidden(batchv1.Resource("jobs"), a.(clienttesting.DeleteAction).GetName(), nil)
					}
					// A successful DELETE would never exercise the confirmation GET gate.
					return true, nil, apierrors.NewServiceUnavailable("lost delete response")
				})
				cs.PrependReactor("get", "jobs", func(clienttesting.Action) (bool, runtime.Object, error) {
					if deleted.Load() {
						reads.Add(1)
					}
					return false, nil, nil
				})
				cs.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
					if deleted.Load() && lists.Add(1) == 1 {
						if tt.permanent {
							return true, nil, apierrors.NewForbidden(corev1.Resource("pods"), "", nil)
						}
						return true, nil, apierrors.NewServiceUnavailable("transient list failure")
					}
					return false, nil, nil
				})
				cat := &catalog.ValidatorCatalog{Validators: []catalog.ValidatorEntry{{Name: check, Phase: "performance", Image: "example.com/check:v1"}}}
				got, err := New(WithRunID(testRunID), WithCleanup(true)).runPhase(t.Context(), cs, nil, cat, catalogSelection{}, PhasePerformance,
					validationWithChecks(map[Phase][]string{PhasePerformance: {check}}))
				if err != nil {
					t.Fatal(err)
				}
				if lists.Load() != 1 || reads.Load() != 0 {
					t.Errorf("after Job DELETE got %d Pod lists and %d Job reads, want one list and no reads", lists.Load(), reads.Load())
				}
				if namespaceDeleted(cs) {
					t.Error("unexpected namespace deletion")
				}
				result := got.Report.Results.Tests[0]
				if tt.noNamespace && strings.Contains(result.Message, "workload namespace cleanup") {
					t.Errorf("unexpected cleanup message: %q", result.Message)
				}
			})
		})
	}
}
