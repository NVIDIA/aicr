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
	"net/http"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	v1 "aicr.run/pkg/validator/v1"
)

// The observer counts what the closed vocabulary of pass-condition fields
// reads. A replacement that was OOM-killed is the case the scenario exists
// for, so it is counted as both a restart and an OOM kill.
func TestPodObserverCounters(t *testing.T) {
	o := &podObserver{pods: map[string]*podState{}, complete: true, counters: map[string]float64{}}

	// The first event about a pod is its baseline and is not counted, so
	// every pod below is introduced before the change under test.
	o.record(watch.Added, pod("a", corev1.PodRunning, false, 0, ""))
	o.record(watch.Modified, pod("a", corev1.PodRunning, true, 0, ""))
	o.record(watch.Modified, pod("a", corev1.PodRunning, false, 2, "OOMKilled"))
	o.record(watch.Added, pod("b", corev1.PodRunning, false, 0, ""))
	o.record(watch.Modified, pod("b", corev1.PodFailed, false, 0, ""))
	o.record(watch.Added, pod("c", corev1.PodRunning, false, 0, ""))
	o.record(watch.Modified, evictedPod("c"))

	got := o.reading()
	if !got.complete {
		t.Errorf("complete = false (%s), want true: the watch was never interrupted", got.detail)
	}
	want := map[string]float64{"restarts": 2, "oomKills": 2, "failures": 1, "evictions": 1, "transitions": 2}
	for field, value := range want {
		if got.fields[field] != value {
			t.Errorf("%s = %v, want %v", field, got.fields[field], value)
		}
	}
	if got.fields["readySeconds"] <= 0 {
		t.Errorf("readySeconds = %v, want the time to the first Ready transition", got.fields["readySeconds"])
	}
}

// A watch opened without a resourceVersion replays a synthetic Added event
// for every pod that already exists. None of that history belongs to this
// run: counting it would let a scenario report a recovery it never caused,
// which is the unearned pass ADR-033 exists to prevent.
func TestPreExistingPodStateIsNotCounted(t *testing.T) {
	o := &podObserver{pods: map[string]*podState{}, complete: true, counters: map[string]float64{}}

	// A pod that has been Ready for a week, restarted seven times and was
	// OOM-killed at some point before this run started.
	old := pod("a", corev1.PodRunning, true, 0, "")
	old.Status.ContainerStatuses = []corev1.ContainerStatus{oomContainer("main", 7)}
	o.record(watch.Added, old)
	// A pod that failed before the run.
	o.record(watch.Added, pod("b", corev1.PodFailed, false, 0, ""))
	// A pod that was evicted before the run.
	o.record(watch.Added, evictedPod("c"))

	got := o.reading()
	for field, value := range got.fields {
		switch field {
		case "restarts", "oomKills", "failures", "evictions", "transitions":
			if value != 0 {
				t.Errorf("%s = %v, want 0: it happened before the run", field, value)
			}
		}
	}
	if got.fields["readySeconds"] != 0 {
		t.Errorf("readySeconds = %v, want 0: no Ready transition was observed",
			got.fields["readySeconds"])
	}
	if got.fields["unreadySeconds"] <= 0 {
		t.Error("unreadySeconds = 0: a pod that was already Ready must not read as having just recovered")
	}

	// The baseline is what change is measured against, so a restart after it
	// still counts, and counts once.
	after := pod("a", corev1.PodRunning, true, 0, "")
	after.Status.ContainerStatuses = []corev1.ContainerStatus{oomContainer("main", 8)}
	o.record(watch.Modified, after)
	if got := o.reading(); got.fields["restarts"] != 1 || got.fields["oomKills"] != 1 {
		t.Errorf("restarts = %v, oomKills = %v, want 1 and 1 after the baseline",
			got.fields["restarts"], got.fields["oomKills"])
	}
}

// A watch that lost its history saw an unknown number of transitions. The
// observation is incomplete rather than relisted into a number that looks
// whole, because an unearned pass is worse than no verdict (ADR-033).
func TestPodObserverLosesContinuity(t *testing.T) {
	tests := []struct {
		name string
		mark func(o *podObserver)
	}{
		{"the watch channel closed", func(o *podObserver) {
			o.markIncomplete("the pod watch closed before the scenario ended, so transitions may be missing")
		}},
		{"the watch reported an error", func(o *podObserver) {
			o.markIncomplete("the pod watch reported an error, so transitions may be missing")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := &podObserver{pods: map[string]*podState{}, complete: true, counters: map[string]float64{}}
			o.record(watch.Added, pod("a", corev1.PodRunning, false, 0, ""))
			o.record(watch.Modified, pod("a", corev1.PodRunning, true, 0, ""))
			tt.mark(o)

			got := o.reading()
			if got.complete {
				t.Error("complete = true after the watch history was lost")
			}
			if got.detail == "" {
				t.Error("an incomplete observation carries no detail")
			}
			// The counters are still reported: they are a lower bound, and
			// the condition evaluation is what refuses to pass on them.
			if got.fields["transitions"] != 1 {
				t.Errorf("transitions = %v, want the 1 that was seen", got.fields["transitions"])
			}
		})
	}
}

// Observers start before any load is applied, so nothing a scenario measures
// happens before something watches for it.
func TestStartObserversCoversEveryDeclaredKind(t *testing.T) {
	entry := baseEntry()
	entry.Observations = []v1.ScaleObservation{
		{Name: "pods", Kind: v1.ScaleObservationPodLifecycle, ComponentRef: "gpu-operator",
			PodSelector: map[string]string{"app": "controller"}},
		{Name: "ready", Kind: v1.ScaleObservationReadyTransition, ComponentRef: "gpu-operator"},
		{Name: "latency", Kind: v1.ScaleObservationRunnerMeasurement, Measurement: "Ready.P99"},
	}
	refs := []recipe.ComponentRef{{Name: "gpu-operator", Namespace: "gpu-operator"}}
	run := newTestRun(t, entry, refs)

	set, err := run.startObservers()
	if err != nil {
		t.Fatalf("startObservers: %v", err)
	}
	defer set.stop()

	readings := set.readings()
	for _, name := range []string{"pods", "ready", "latency"} {
		if _, ok := readings[name]; !ok {
			t.Errorf("no reading for declared observation %q", name)
		}
	}
	// Stopping twice is safe: the run stops the observers before reading
	// them and again from a defer.
	set.stop()
	set.stop()
}

// An observation of a component the recipe does not deploy could never
// resolve to a namespace, so it is rejected rather than watched on a guess.
func TestStartObserversRejectsAnUnplacedComponent(t *testing.T) {
	entry := baseEntry()
	entry.Observations = []v1.ScaleObservation{
		{Name: "pods", Kind: v1.ScaleObservationPodLifecycle, ComponentRef: "absent"},
	}
	run := newTestRun(t, entry, nil)

	_, err := run.startObservers()
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "absent")
}

// The observed load is one tuple from one instant: a node count from one
// moment and a pod count from another would describe a cluster that never
// existed (ADR-033).
func TestSampleLoadRecordsOneInstant(t *testing.T) {
	run := newTestRun(t, baseEntry(), nil,
		readyNode("node-a"), readyNode("node-b"),
		loadPod(v1.ScaleLoadNamespace(testRunID, testScenario, 0), "p1", "node-a"),
		loadPod(v1.ScaleLoadNamespace(testRunID, testScenario, 0), "p2", "node-a"),
		loadPod(v1.ScaleLoadNamespace(testRunID, testScenario, 0), "p3", "node-b"),
	)

	run.sampleLoad(time.Now().UTC())

	if run.result.Window == nil || run.result.Window.Start == "" || run.result.Window.End == "" {
		t.Fatalf("window = %+v, want both bounds", run.result.Window)
	}
	byName := map[string]float64{}
	stamps := map[string]bool{}
	for _, q := range run.result.ObservedLoad {
		byName[q.Name] = q.Value
		stamps[q.ObservedAt] = true
	}
	if len(stamps) != 1 {
		t.Errorf("quantities carry %d instants, want one: independent peaks are never combined", len(stamps))
	}
	for name, want := range map[string]float64{
		quantityReadyNodes: 2, quantityOwnedPods: 3, quantityPodsPerNode: 2,
	} {
		if byName[name] != want {
			t.Errorf("%s = %v, want %v", name, byName[name], want)
		}
	}
}

// The record and the verdict read an observer separately. A pod that never
// became Ready must report the same unreadySeconds to both, or the evidence
// and the judgement disagree about the same run.
func TestUnreadySecondsIsFixedAtTheFirstRead(t *testing.T) {
	o := &podObserver{
		pods:     map[string]*podState{},
		complete: true,
		counters: map[string]float64{},
		started:  time.Now().Add(-time.Second),
	}
	o.record(watch.Added, pod("a", corev1.PodRunning, false, 0, ""))

	first := o.reading().fields["unreadySeconds"]
	if first <= 0 {
		t.Fatalf("unreadySeconds = %v, want the elapsed time", first)
	}
	time.Sleep(20 * time.Millisecond)
	if second := o.reading().fields["unreadySeconds"]; second != first {
		t.Errorf("a second read reported %v, want %v", second, first)
	}
}

// A pod's containers restart on their own counts. A second container's OOM
// kills must not hide behind a first container's higher restart count, which
// is what one per-pod counter would do.
func TestPodObserverCountsOOMKillsPerContainer(t *testing.T) {
	o := &podObserver{pods: map[string]*podState{}, complete: true, counters: map[string]float64{}}

	o.record(watch.Added, pod("a", corev1.PodRunning, false, 0, ""))
	p := pod("a", corev1.PodRunning, false, 0, "")
	p.Status.ContainerStatuses = []corev1.ContainerStatus{
		oomContainer("main", 2),
		oomContainer("sidecar", 2),
	}
	o.record(watch.Modified, p)

	if got := o.reading().fields["oomKills"]; got != 4 {
		t.Errorf("oomKills = %v, want 4: two containers killed twice each", got)
	}

	// A re-read of the same state must not count the same kills again.
	o.record(watch.Modified, p)
	if got := o.reading().fields["oomKills"]; got != 4 {
		t.Errorf("oomKills = %v after an unchanged update, want 4", got)
	}

	// Only the sidecar restarts again: one more kill, not two.
	p.Status.ContainerStatuses[1] = oomContainer("sidecar", 3)
	o.record(watch.Modified, p)
	if got := o.reading().fields["oomKills"]; got != 5 {
		t.Errorf("oomKills = %v, want 5: only the sidecar was killed again", got)
	}
}

func oomContainer(name string, restarts int32) corev1.ContainerStatus {
	return corev1.ContainerStatus{
		Name:         name,
		RestartCount: restarts,
		LastTerminationState: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled"},
		},
	}
}

func pod(name string, phase corev1.PodPhase, ready bool, restarts int32, lastReason string) *corev1.Pod {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "gpu-operator", Name: name, UID: types.UID(name)},
		Status: corev1.PodStatus{
			Phase:      phase,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: status}},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:         "main",
				RestartCount: restarts,
			}},
		},
	}
	if lastReason != "" {
		p.Status.ContainerStatuses[0].LastTerminationState = corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{Reason: lastReason},
		}
	}
	return p
}

func evictedPod(name string) *corev1.Pod {
	p := pod(name, corev1.PodFailed, false, 0, "")
	p.Status.Reason = "Evicted"
	return p
}

func readyNode(name string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		},
	}
}

func loadPod(namespace, name, node string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       corev1.PodSpec{NodeName: node},
	}
}

// TestCleanStopKeepsTheObservationComplete is the acceptance for the verdict
// being usable at all. stop() cancels the context and stops the watch, so
// consume's select has two ready cases and Go picks between them uniformly
// at random. Treating the closed channel as lost history therefore made a
// healthy run report an incomplete observation roughly two times in five,
// and conditions.go reads an incomplete observation as unmet — a passing
// cluster failing its claims, non-deterministically.
//
// The loop runs the sequence many times because the defect is a coin flip:
// a single iteration passed about 59% of the time.
func TestCleanStopKeepsTheObservationComplete(t *testing.T) {
	const runs = 200
	for i := range runs {
		o := &podObserver{pods: map[string]*podState{}, complete: true, counters: map[string]float64{}}
		// A healthy run has seen its pods by the time it is stopped. An
		// observer that saw none reports an incomplete reading whatever the
		// stop did, which is a different verdict than the one under test.
		o.record(watch.Added, loadPod("ns", "pod-a", "node-a"))
		w := watch.NewFake()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			consumePodWatch(ctx, w, "", failToReopen, o)
		}()

		cancel()
		w.Stop()
		<-done

		if got := o.reading(); !got.complete {
			t.Fatalf("run %d of %d: a clean stop reported an incomplete observation (%q)",
				i+1, runs, got.detail)
		}
	}
}

func failToReopen(string) (watch.Interface, error) {
	return nil, errors.New(errors.ErrCodeInternal, "no")
}

// TestLostWatchStillMarksIncomplete guards the repair above from being
// over-broad: a watch that closes with the context still alive, and that
// cannot be re-opened, is genuinely lost history and must still invalidate
// the observation.
func TestLostWatchStillMarksIncomplete(t *testing.T) {
	o := &podObserver{pods: map[string]*podState{}, complete: true, counters: map[string]float64{}}
	w := watch.NewFake()
	done := make(chan struct{})
	go func() {
		defer close(done)
		consumePodWatch(context.Background(), w, "", failToReopen, o)
	}()

	w.Stop()
	<-done

	got := o.reading()
	if got.complete {
		t.Error("a watch that closed on its own left the observation looking whole")
	}
	if !strings.Contains(got.detail, "could not be re-opened") {
		t.Errorf("reason = %q, want it to name the lost watch", got.detail)
	}
}

// The apiserver ends every watch after its own request timeout, minutes at a
// time, which is far shorter than a scale scenario. A watch re-opened at the
// resourceVersion already seen continues the same history, so the run must
// not be failed for it — and must keep counting across the seam.
func TestAReopenedWatchKeepsTheObservationWhole(t *testing.T) {
	o := &podObserver{pods: map[string]*podState{}, complete: true, counters: map[string]float64{}}
	first, second := watch.NewFake(), watch.NewFake()

	var gotRV string
	reopened := make(chan struct{})
	calls := 0
	reopen := func(rv string) (watch.Interface, error) {
		calls++
		if calls > 1 {
			// The second watcher's own close ends the run.
			return nil, errors.New(errors.ErrCodeInternal, "no")
		}
		gotRV = rv
		close(reopened)
		return second, nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		consumePodWatch(context.Background(), first, "", reopen, o)
	}()

	baseline := pod("a", corev1.PodRunning, false, 0, "")
	baseline.ResourceVersion = "17"
	first.Modify(baseline)
	first.Stop()
	<-reopened

	restarted := pod("a", corev1.PodRunning, false, 1, "OOMKilled")
	restarted.ResourceVersion = "18"
	second.Modify(restarted)
	second.Stop()
	<-done

	if gotRV != "17" {
		t.Errorf("the watch was re-opened at %q, want the last resourceVersion seen, 17", gotRV)
	}
	got := o.reading()
	if got.fields["restarts"] != 1 || got.fields["oomKills"] != 1 {
		t.Errorf("restarts = %v, oomKills = %v, want 1 and 1 counted across the re-open",
			got.fields["restarts"], got.fields["oomKills"])
	}
}

// An expired resourceVersion is the one watch error that really did lose
// events: nothing can continue from a history the apiserver has dropped.
func TestAnExpiredWatchHistoryMarksIncomplete(t *testing.T) {
	o := &podObserver{pods: map[string]*podState{}, complete: true, counters: map[string]float64{}}
	w := watch.NewFake()
	done := make(chan struct{})
	go func() {
		defer close(done)
		consumePodWatch(context.Background(), w, "", failToReopen, o)
	}()

	w.Error(&metav1.Status{
		Status: metav1.StatusFailure,
		Code:   http.StatusGone,
		Reason: metav1.StatusReasonExpired,
	})
	w.Stop()
	<-done

	if got := o.reading(); !strings.Contains(got.detail, "history expired") {
		t.Errorf("reason = %q, want it to name the expired history", got.detail)
	}
}

// A watch opened at a List's resourceVersion must reopen from that version
// until an event supplies a newer one. Reopening from "" instead replays
// every existing pod, which is exactly the history the List already
// accounted for.
func TestAReopenedWatchContinuesFromTheStartingVersion(t *testing.T) {
	o := &podObserver{pods: map[string]*podState{}, complete: true, counters: map[string]float64{}}
	first := watch.NewFake()
	reopened := make(chan string, 1)
	// Kept so the test can stop it: consumePodWatch blocks on the reopened
	// watch's channel, and an unstopped one leaves this goroutine alive for
	// the rest of the binary -- which assertNoLingeringGoroutines in
	// replacement_test.go would then read as somebody else's leak.
	var second *watch.FakeWatcher
	//nolint:unparam // consumePodWatch's reopen takes an error; this one never fails.
	reopen := func(rv string) (watch.Interface, error) {
		reopened <- rv
		second = watch.NewFake()
		return second, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		consumePodWatch(ctx, first, "77", reopen, o)
	}()
	first.Stop()

	select {
	case got := <-reopened:
		if got != "77" {
			t.Errorf("reopened from %q, want the resourceVersion the watch started at", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the watch was never reopened")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("consumePodWatch did not return after its context ended")
	}
	if second != nil {
		second.Stop()
	}
}

// TestReadinessFieldsCarryTheSameQuantity pins what readySeconds and
// unreadySeconds actually report, because the pair reads like two
// measurements and is one. Both are the seconds before the first Ready
// transition; neither is the time anything spent ready. A reader who
// assumes otherwise writes a condition that means the opposite of what
// they intended, and the catalog cannot catch it.
func TestReadinessFieldsCarryTheSameQuantity(t *testing.T) {
	t.Run("ready: both report the time until the transition", func(t *testing.T) {
		// firstPod: a complete observation that saw no pod reports no
		// field at all, which is the emptiness guard, not this quantity.
		o := &podObserver{
			pods: map[string]*podState{}, complete: true,
			counters: map[string]float64{}, firstPod: time.Now(),
		}
		// Started 10s ago, ready 8s ago: ready for 8s, unready for 2s.
		o.started = time.Now().Add(-10 * time.Second)
		o.readySeen = true
		o.counters["readySeconds"] = 2

		got := o.reading()
		if got.fields["unreadySeconds"] != 2 {
			t.Errorf("unreadySeconds = %v, want 2 (the seconds before ready, not the 8 spent ready)",
				got.fields["unreadySeconds"])
		}
		if got.fields["readySeconds"] != got.fields["unreadySeconds"] {
			t.Errorf("readySeconds = %v and unreadySeconds = %v; they are one quantity, so a test "+
				"pinning them apart would hide that from a catalog author",
				got.fields["readySeconds"], got.fields["unreadySeconds"])
		}
	})

	t.Run("never ready: readySeconds is absent, which no condition satisfies", func(t *testing.T) {
		o := &podObserver{
			pods: map[string]*podState{}, complete: true,
			counters: map[string]float64{}, firstPod: time.Now(),
		}
		o.started = time.Now().Add(-3 * time.Second)

		got := o.reading()
		if _, ok := got.fields["readySeconds"]; ok {
			t.Error("readySeconds is present without a Ready transition; a ceiling on it would be met")
		}
		if got.fields["unreadySeconds"] < 3 {
			t.Errorf("unreadySeconds = %v, want the whole elapsed run (>= 3)", got.fields["unreadySeconds"])
		}
	})
}
