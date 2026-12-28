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

package main

import (
	"context"
	goruntime "runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
	v1 "aicr.run/pkg/validator/v1"
	"aicr.run/validators"
)

// A replacement is a pod the workload's selector matches that did not exist
// when the action was issued. Everything else the watch reports — the pods
// that were already there, the departure of one, the many updates a single
// replacement produces as it starts — is not a second replacement.
func TestReplacementObserverCountsNewPodsOnly(t *testing.T) {
	tests := []struct {
		name       string
		baseline   []string
		events     []podEvent
		wantCount  int
		wantSample []string
	}{
		{
			name:      "a pod that was already there is not a replacement",
			baseline:  []string{"old"},
			events:    podEvents(watch.Modified, "old"),
			wantCount: 0,
		},
		{
			name:       "a pod created after the action is",
			baseline:   []string{"old"},
			events:     podEvents(watch.Added, "new"),
			wantCount:  1,
			wantSample: []string{"new"},
		},
		{
			name:       "one replacement is counted once however often it is updated",
			baseline:   []string{"old"},
			events:     podEvents(watch.Added, "new", "new", "new"),
			wantCount:  1,
			wantSample: []string{"new"},
		},
		{
			// A StatefulSet replaces a pod under the same name, so a
			// name-keyed count would report no replacement for exactly the
			// kind whose rollout is hardest to see.
			name:       "a replacement reusing the old pod's name is still a replacement",
			baseline:   []string{"uid-1"},
			events:     podEvents(watch.Added, "uid-2"),
			wantCount:  1,
			wantSample: []string{"uid-2"},
		},
		{
			// The departure is the disruption, not the recovery from it;
			// the pod lifecycle observations are what count departures.
			name:      "a deletion is not a replacement",
			baseline:  nil,
			events:    podEvents(watch.Deleted, "gone"),
			wantCount: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := newReplacementObserver(tt.baseline)
			for _, e := range tt.events {
				o.record(e.kind, replacedPod(e.uid))
			}

			got := o.result()
			if got.Count != tt.wantCount {
				t.Errorf("count = %d, want %d", got.Count, tt.wantCount)
			}
			if len(got.PodUIDs) != len(tt.wantSample) {
				t.Fatalf("podUIDs = %v, want %v", got.PodUIDs, tt.wantSample)
			}
			for i, uid := range tt.wantSample {
				if got.PodUIDs[i] != uid {
					t.Errorf("podUIDs[%d] = %q, want %q", i, got.PodUIDs[i], uid)
				}
			}
			if (got.ObservedAt != "") != (tt.wantCount > 0) {
				t.Errorf("observedAt = %q with count %d", got.ObservedAt, got.Count)
			}
			if !got.Complete {
				t.Errorf("complete = false (%q), want true: the watch was never interrupted", got.Detail)
			}
		})
	}
}

// The UID list is a sample that makes the count checkable against the
// cluster, not an inventory of it: a DaemonSet rollout on a large cluster
// must not put a thousand UIDs into a record bounded at 16 KiB.
func TestReplacementObserverBoundsTheUIDSample(t *testing.T) {
	o := newReplacementObserver(nil)
	const replacements = defaults.ScaleMaxReplacementPodUIDs * 3
	for i := range replacements {
		o.record(watch.Added, replacedPod("uid-"+strconv.Itoa(i)))
	}

	got := o.result()
	if got.Count != replacements {
		t.Errorf("count = %d, want the full %d: the cap is on the sample, not the count",
			got.Count, replacements)
	}
	if len(got.PodUIDs) != defaults.ScaleMaxReplacementPodUIDs {
		t.Errorf("podUIDs holds %d entries, want the cap of %d",
			len(got.PodUIDs), defaults.ScaleMaxReplacementPodUIDs)
	}
}

// A watch that lost its history saw an unknown number of replacements. What
// it did see is still real and is kept as a lower bound; what it may not
// claim is the other direction, a zero that would read as a workload that
// never rolled (ADR-033).
func TestReplacementObserverLosingContinuity(t *testing.T) {
	o := newReplacementObserver(nil)
	o.record(watch.Added, replacedPod("new"))
	o.markIncomplete("the pod watch history expired, so transitions may be missing")

	got := o.result()
	if got.Complete {
		t.Error("complete = true after the watch history was lost")
	}
	if got.Detail == "" {
		t.Error("an incomplete replacement observation carries no detail")
	}
	if got.Count != 1 {
		t.Errorf("count = %d, want the 1 that was seen as a lower bound", got.Count)
	}
}

// The record must tell "nothing watched" from "watched and saw none". An
// action that was issued against a workload whose pods could be watched gets
// a record either way, and a zero in it is an observation.
func TestIssueActionsObservesTheReplacement(t *testing.T) {
	c, target := newReplacementTarget(t, map[string]string{"app": "controller"},
		runningPod("existing", map[string]string{"app": "controller"}))
	watched := recordWatchSelectors(t, c)

	issued := issueActions(c, []v1.ResolvedScaleTarget{target})
	// Created after the action, matching the target's selector: this is the
	// pod the controller rolled in.
	if _, err := c.Clientset.CoreV1().Pods("gpu-operator").Create(c.Ctx,
		runningPod("replacement", map[string]string{"app": "controller"}), metav1.CreateOptions{}); err != nil {
		t.Fatalf("create the replacement pod: %v", err)
	}
	waitForReplacements(t, issued, 1)
	records := issued.finish()

	if len(records) != 1 {
		t.Fatalf("got %d records, want 1", len(records))
	}
	got := records[0].Replacement
	if got == nil {
		t.Fatal("replacement = nil, want an observation: the action was issued and its pods were watched")
	}
	if got.Count != 1 {
		t.Errorf("count = %d, want 1: the pod that already existed is not a replacement", got.Count)
	}
	if len(got.PodUIDs) != 1 || got.PodUIDs[0] != "replacement" {
		t.Errorf("podUIDs = %v, want the replacement's UID", got.PodUIDs)
	}
	if got.ObservedAt == "" {
		t.Error("observedAt is empty, want when the replacement was first seen")
	}
	if !got.Complete {
		t.Errorf("complete = false (%q), want true", got.Detail)
	}
	// The fake apiserver delivers every pod in the namespace whatever the
	// watch asked for, so the count above would be the same on an empty
	// selector -- the one thing workloadPodSelector exists to refuse. Only
	// the request itself says which pods this observation is of.
	if sel := watched(); len(sel) != 1 || sel[0] != "app=controller" {
		t.Errorf("watch selectors = %q, want one watch on the workload's own selector", sel)
	}
}

// An action nobody could watch gets no replacement record, whether or not
// it reached the apiserver. A record with count 0 would say the workload was
// restarted and did not roll.
//
// The rows are deliberately not alike in that respect: two never issued, and
// the third patched the workload for real and could only not watch what it
// did. Absent-versus-zero is the distinction the record exists to carry, and
// issued-versus-not is the one only IssuedAt carries, so each row pins both.
func TestIssueActionsRecordsNoReplacementWithoutAWatch(t *testing.T) {
	tests := []struct {
		name       string
		selector   map[string]string
		refs       []recipe.ComponentRef
		prepare    func(*testing.T, *validators.Context)
		wantIssued bool
	}{
		{
			// The target's pods are watchable, so the observer is started
			// before the patch — and must be thrown away when the apiserver
			// refuses it, because nothing it goes on to see belongs to an
			// action that never happened. Only a refusal says that; see
			// TestIssueActionsKeepsTheObserverWhenThePatchMayHaveLanded.
			name:     "the apiserver refused the patch",
			selector: map[string]string{"app": "controller"},
			refs:     []recipe.ComponentRef{{Name: "gpu-operator", Namespace: "gpu-operator"}},
			prepare:  refuseThePatch,
		},
		{
			// No componentRef places the target, so the namespace gate
			// refuses the action before anything is watched.
			name:     "the target's namespace is not the recipe's",
			selector: map[string]string{"app": "controller"},
			refs:     nil,
		},
		{
			// metav1.LabelSelectorAsSelector turns an empty selector into
			// one that matches everything, so observing on it would count
			// every pod created in the namespace as this workload's
			// replacement.
			name:       "the workload declares no pod selector",
			selector:   nil,
			refs:       []recipe.ComponentRef{{Name: "gpu-operator", Namespace: "gpu-operator"}},
			wantIssued: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, target := newReplacementTargetWithRefs(t, tt.selector, tt.refs)
			if tt.prepare != nil {
				tt.prepare(t, c)
			}

			issued := issueActions(c, []v1.ResolvedScaleTarget{target})
			records := issued.finish()

			if len(records) != 1 {
				t.Fatalf("got %d records, want 1", len(records))
			}
			if records[0].Replacement != nil {
				t.Errorf("replacement = %+v, want nil: nothing observed one", records[0].Replacement)
			}
			if issuedAt := records[0].IssuedAt; (issuedAt != "") != tt.wantIssued {
				t.Errorf("IssuedAt = %q, want issued = %v: an unwatched action that "+
					"still restarted the workload must not read as one that never ran",
					issuedAt, tt.wantIssued)
			}
			// Dropping the observer is not enough: one that was started and
			// is merely unreferenced still holds a watch and a goroutine for
			// the life of the pod.
			if len(issued.watchers) != 0 {
				t.Errorf("watchers = %d, want none left running", len(issued.watchers))
			}
			assertNoLingeringWatchConsumers(t)
		})
	}
}

// workloadPodSelector reads the selector the controller owns its pods by. A
// workload that declares none is refused rather than watched on everything
// in the namespace.
func TestWorkloadPodSelector(t *testing.T) {
	tests := []struct {
		name     string
		kind     v1.ScaleTargetKind
		selector map[string]string
		want     string
		wantErr  bool
	}{
		{"a Deployment's selector", v1.ScaleTargetDeployment,
			map[string]string{"app": "controller"}, "app=controller", false},
		{"a StatefulSet's selector", v1.ScaleTargetStatefulSet,
			map[string]string{"app": "store"}, "app=store", false},
		{"a DaemonSet's selector", v1.ScaleTargetDaemonSet,
			map[string]string{"app": "agent"}, "app=agent", false},
		{"an absent selector is refused", v1.ScaleTargetDeployment, nil, "", true},
		{"an empty selector is refused", v1.ScaleTargetDeployment, map[string]string{}, "", true},
		{"a kind this runner cannot target is refused", v1.ScaleTargetKind("CronJob"),
			map[string]string{"app": "controller"}, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, target := newReplacementTarget(t, tt.selector)
			target.Kind = tt.kind

			got, err := workloadPodSelector(c.Ctx, c.Clientset, target)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("selector = %q, want %q", got, tt.want)
			}
		})
	}
}

// newReplacementObserver builds an observer whose baseline is the given pod
// UIDs, as watchReplacement builds it from the List it takes before the
// action is issued.
func newReplacementObserver(baseline []string) *replacementObserver {
	o := &replacementObserver{baseline: map[string]bool{}, seen: map[string]bool{}, complete: true}
	for _, uid := range baseline {
		o.baseline[uid] = true
	}
	return o
}

// podEvent is one watch event in a table case: its type and the pod UID it
// carries.
type podEvent struct {
	kind watch.EventType
	uid  string
}

func podEvents(kind watch.EventType, uids ...string) []podEvent {
	out := make([]podEvent, 0, len(uids))
	for _, uid := range uids {
		out = append(out, podEvent{kind, uid})
	}
	return out
}

func replacedPod(uid string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "gpu-operator", Name: uid, UID: types.UID(uid),
		OwnerReferences: ownedByAController()}}
}

func runningPod(name string, labels map[string]string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "gpu-operator", Name: name, UID: types.UID(name), Labels: labels,
		OwnerReferences: ownedByAController()}}
}

// ownedByAController is the owner reference a controller stamps on the pods
// it creates, which is what tells a replacement from a bare pod that merely
// matches the selector.
func ownedByAController() []metav1.OwnerReference {
	controller := true
	return []metav1.OwnerReference{{
		APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "controller-abc",
		UID: types.UID("rs-uid"), Controller: &controller,
	}}
}

// orphanPod matches the selector but no controller put it there, so it is
// not a replacement for one.
func orphanPod(name string, labels map[string]string) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "gpu-operator", Name: name, UID: types.UID(name), Labels: labels}}
}

// A patch that fails without an answer from the apiserver may have been
// applied. Dropping its observer would leave the record saying the run
// touched nothing, at the one moment the observation is the only thing that
// could say otherwise.
func TestIssueActionsKeepsTheObserverWhenThePatchMayHaveLanded(t *testing.T) {
	c, target := newReplacementTargetWithRefs(t, map[string]string{"app": "controller"},
		[]recipe.ComponentRef{{Name: "gpu-operator", Namespace: "gpu-operator"}})
	timeOutThePatch(t, c)

	issued := issueActions(c, []v1.ResolvedScaleTarget{target})
	if len(issued.watchers) != 1 {
		t.Fatalf("watchers = %d, want the observer kept", len(issued.watchers))
	}
	records := issued.finish()

	if len(records) != 1 {
		t.Fatalf("got %d records, want 1", len(records))
	}
	if records[0].IssuedAt != "" {
		t.Errorf("IssuedAt = %q, want empty: the patch was never confirmed", records[0].IssuedAt)
	}
	r := records[0].Replacement
	if r == nil {
		t.Fatal("Replacement = nil: an action that may have disrupted the cluster must keep its observation")
	}
	if r.Complete {
		t.Error("Complete = true: the run cannot claim a complete observation of a patch it never saw answered")
	}
	if r.Detail == "" {
		t.Error("Detail is empty: the record has to say why the observation is incomplete")
	}
}

// recordWatchSelectors captures the label selector of every pod watch the
// run opens, and returns a reader for them.
//
// The fake clientset's tracker keys its watches on resource and namespace
// and never evaluates ListOptions.LabelSelector, so a test that only checks
// which pods arrive cannot tell a correct selector from an empty one. This
// reads what was asked for rather than what came back.
func recordWatchSelectors(t *testing.T, c *validators.Context) func() []string {
	t.Helper()
	fake, ok := c.Clientset.(*k8sfake.Clientset)
	if !ok {
		t.Fatalf("clientset is %T, want the fake", c.Clientset)
	}
	var mu sync.Mutex
	var seen []string
	fake.PrependWatchReactor("pods", func(a k8stesting.Action) (bool, watch.Interface, error) {
		if w, isWatch := a.(k8stesting.WatchActionImpl); isWatch {
			mu.Lock()
			seen = append(seen, w.WatchRestrictions.Labels.String())
			mu.Unlock()
		}
		// Not handled here: the tracker still serves the watch.
		return false, nil, nil
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}
}

// refuseThePatch makes the fake cluster reject the restart patch, so the
// action is attempted and fails after its observer has already started.
func refuseThePatch(t *testing.T, c *validators.Context) {
	t.Helper()
	fake, ok := c.Clientset.(*k8sfake.Clientset)
	if !ok {
		t.Fatalf("clientset is %T, want the fake", c.Clientset)
	}
	fake.PrependReactor("patch", "deployments",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			// A real APIStatus, not a bare structured error: the runner
			// keeps the observer unless the apiserver is the one that said
			// no, and only a status carries that.
			return true, nil, apierrors.NewForbidden(
				schema.GroupResource{Group: "apps", Resource: "deployments"}, "controller",
				errors.New(errors.ErrCodeUnauthorized, "no"))
		})
}

// timeOutThePatch makes the patch fail the way a deadline or a dropped
// connection does: no answer from the apiserver, so the change may have
// landed anyway.
func timeOutThePatch(t *testing.T, c *validators.Context) {
	t.Helper()
	fake, ok := c.Clientset.(*k8sfake.Clientset)
	if !ok {
		t.Fatalf("clientset is %T, want the fake", c.Clientset)
	}
	fake.PrependReactor("patch", "deployments",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, context.DeadlineExceeded
		})
}

// newReplacementTarget builds a context holding one Deployment with the
// given pod selector, in a namespace the recipe declares, and the resolved
// target naming it.
func newReplacementTarget(
	t *testing.T, selector map[string]string, pods ...*corev1.Pod,
) (*validators.Context, v1.ResolvedScaleTarget) {

	t.Helper()
	return newReplacementTargetWithRefs(t, selector,
		[]recipe.ComponentRef{{Name: "gpu-operator", Namespace: "gpu-operator"}}, pods...)
}

func newReplacementTargetWithRefs(
	t *testing.T, selector map[string]string, refs []recipe.ComponentRef, pods ...*corev1.Pod,
) (*validators.Context, v1.ResolvedScaleTarget) {

	t.Helper()
	// All three kinds under one name, so a case can switch the target's
	// kind without a second fixture. Each carries its own selector, which
	// is what proves the right branch read the right workload.
	meta := func() metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: "gpu-operator", Name: "controller"}
	}
	labelSelector := func(match map[string]string) *metav1.LabelSelector {
		if match == nil {
			return nil
		}
		return &metav1.LabelSelector{MatchLabels: match}
	}
	deployment := &appsv1.Deployment{ObjectMeta: meta()}
	deployment.Spec.Selector = labelSelector(selector)
	statefulSet := &appsv1.StatefulSet{ObjectMeta: meta()}
	statefulSet.Spec.Selector = labelSelector(map[string]string{"app": "store"})
	daemonSet := &appsv1.DaemonSet{ObjectMeta: meta()}
	daemonSet.Spec.Selector = labelSelector(map[string]string{"app": "agent"})
	objects := make([]runtime.Object, 0, 3+len(pods))
	objects = append(objects, deployment, statefulSet, daemonSet)
	for _, p := range pods {
		objects = append(objects, p)
	}
	c := newTestContext(t, refs, objects...)
	return c, v1.ResolvedScaleTarget{
		Operation: v1.ScaleOperationRestart, ComponentRef: "gpu-operator",
		Namespace: "gpu-operator", Kind: v1.ScaleTargetDeployment, Name: "controller",
	}
}

// waitForReplacements blocks until the issued actions' observers have seen
// want replacements. The watch delivers asynchronously, so a test that read
// the record straight after creating a pod would be racing the delivery it
// is asserting about.
func waitForReplacements(t *testing.T, issued *issuedActions, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		seen := 0
		for _, w := range issued.watchers {
			seen += w.obs.result().Count
		}
		if seen >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("observed %d replacements, want %d", seen, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A pod no controller created is not a controller's replacement, however
// well it matches the selector. The selector is the workload's own and may
// be loose, so this narrows what a count can include.
func TestReplacementObserverIgnoresAPodWithNoController(t *testing.T) {
	o := newReplacementObserver(nil)

	o.record(watch.Added, orphanPod("stray", map[string]string{"app": "controller"}))

	if got := o.result(); got.Count != 0 {
		t.Errorf("count = %d, want 0: nothing owns that pod", got.Count)
	}
}

// The half of the contract a zero carries: an action that was issued against
// watchable pods gets a record even when nothing rolled, and that record is
// an observation rather than the absence of one.
func TestIssueActionsRecordsAnObservedAbsenceOfReplacement(t *testing.T) {
	c, target := newReplacementTarget(t, map[string]string{"app": "controller"},
		runningPod("existing", map[string]string{"app": "controller"}))

	records := issueActions(c, []v1.ResolvedScaleTarget{target}).finish()

	if len(records) != 1 {
		t.Fatalf("got %d records, want 1", len(records))
	}
	got := records[0].Replacement
	if got == nil {
		t.Fatal("replacement = nil, want an observation of none: the action was issued and watched")
	}
	if got.Count != 0 {
		t.Errorf("count = %d, want 0: no pod replaced the one already there", got.Count)
	}
	if got.ObservedAt != "" {
		t.Errorf("observedAt = %q, want empty: nothing was seen", got.ObservedAt)
	}
	if !got.Complete {
		t.Errorf("complete = false (%q), want true: the watch was never broken", got.Detail)
	}
}

// An interrupted run stopped watching before the window closed, so a zero in
// its record is ignorance rather than a measurement. Reporting it complete
// would say the workload was restarted and did not roll -- in signed
// evidence, for a run that was killed.
func TestIssuedActionsMarkIncompleteOnACutShortWindow(t *testing.T) {
	c, target := newReplacementTarget(t, map[string]string{"app": "controller"},
		runningPod("existing", map[string]string{"app": "controller"}))

	issued := issueActions(c, []v1.ResolvedScaleTarget{target})
	issued.markIncomplete("the observation window was cut short")
	records := issued.finish()

	got := records[0].Replacement
	if got == nil {
		t.Fatal("replacement = nil, want the cut-short observation")
	}
	if got.Complete {
		t.Error("complete = true, want false: the window did not run to term")
	}
	if got.Detail == "" {
		t.Error("detail is empty, want the reason the observation is incomplete")
	}
}

// abandon is the lifecycle backstop: a path that leaves execute() between
// issuing and finishing must not leak the watch and its goroutine, and must
// not lose the record of what the run already did to the cluster.
func TestIssuedActionsAbandonIsANoOpAfterFinish(t *testing.T) {
	c, target := newReplacementTarget(t, map[string]string{"app": "controller"})

	issued := issueActions(c, []v1.ResolvedScaleTarget{target})
	if len(issued.watchers) != 1 {
		t.Fatalf("watchers = %d, want the one started for the target", len(issued.watchers))
	}
	issued.finish()
	if len(issued.watchers) != 0 {
		t.Errorf("watchers = %d after finish, want none left to stop", len(issued.watchers))
	}
	// A second stop must not panic or block on an already-stopped watch,
	// and must return the records finish() already completed.
	again := issued.abandon("the run ended before the observation window closed")
	if len(again) != 1 {
		t.Fatalf("abandon after finish returned %d records, want the one that was issued", len(again))
	}
	if r := again[0].Replacement; r == nil || !r.Complete {
		t.Errorf("abandon after finish downgraded a completed observation: %+v", r)
	}
}

// TestIssuedActionsAbandonKeepsTheRecordItCouldNotFinish covers the path
// abandon exists for: a run that stops between issuing and finishing has
// already disrupted the cluster, so its records must survive -- marked as
// the incomplete observations they are.
func TestIssuedActionsAbandonKeepsTheRecordItCouldNotFinish(t *testing.T) {
	c, target := newReplacementTarget(t, map[string]string{"app": "controller"})

	issued := issueActions(c, []v1.ResolvedScaleTarget{target})
	records := issued.abandon("the run ended before the observation window closed")
	if len(records) != 1 {
		t.Fatalf("abandon returned %d records, want the one that was issued", len(records))
	}
	if records[0].IssuedAt == "" {
		t.Error("IssuedAt is empty: abandon must keep what the run actually did")
	}
	r := records[0].Replacement
	if r == nil {
		t.Fatal("Replacement = nil: an action that was watched must not read as one that was not")
	}
	if r.Complete {
		t.Error("Complete = true: the window never closed, so the observation is a lower bound")
	}
	if r.Detail == "" {
		t.Error("detail is empty, want the reason the observation is incomplete")
	}
	if len(issued.watchers) != 0 {
		t.Errorf("watchers = %d after abandon, want none left to leak", len(issued.watchers))
	}
}

// assertNoLingeringWatchConsumers fails while any watch consumer is still
// running, allowing time for a stopped one to finish. A watch whose observer
// was dropped without being stopped shows up here and nowhere else.
//
// It reads the stacks rather than runtime.NumGoroutine(). A count compared
// against a snapshot is wrong in both directions: an unrelated goroutine
// exiting during the poll brings the total under the snapshot and reports
// success over a live leak, and an unrelated one starting fails a test for
// something it did not do. Naming the function is what makes the assertion
// about this package. The tests in this file are sequential, so a consumer
// in the stacks is one of theirs.
func assertNoLingeringWatchConsumers(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	buf := make([]byte, 1<<20)
	for {
		stacks := string(buf[:goruntime.Stack(buf, true)])
		running := strings.Count(stacks, "scale.consumePodWatch(")
		if running == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("%d watch consumer(s) still running, want none: a dropped observer "+
				"holds its watch and its goroutine for the life of the pod", running)
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}
