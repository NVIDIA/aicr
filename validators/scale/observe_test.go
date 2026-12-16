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

	o.record(watch.Added, pod("a", corev1.PodRunning, false, 0, ""))
	o.record(watch.Modified, pod("a", corev1.PodRunning, true, 0, ""))
	o.record(watch.Modified, pod("a", corev1.PodRunning, false, 2, "OOMKilled"))
	o.record(watch.Modified, pod("b", corev1.PodFailed, false, 0, ""))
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
			o.record(watch.Added, pod("a", corev1.PodRunning, true, 0, ""))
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

	p := pod("a", corev1.PodRunning, false, 0, "")
	p.Status.ContainerStatuses = []corev1.ContainerStatus{
		oomContainer("main", 2),
		oomContainer("sidecar", 2),
	}
	o.record(watch.Added, p)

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
		w := watch.NewFake()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			o.consume(ctx, w)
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

// TestLostWatchStillMarksIncomplete guards the repair above from being
// over-broad: a watch that closes on its own, with the context still alive,
// is genuinely lost history and must still invalidate the observation.
func TestLostWatchStillMarksIncomplete(t *testing.T) {
	o := &podObserver{pods: map[string]*podState{}, complete: true, counters: map[string]float64{}}
	w := watch.NewFake()
	done := make(chan struct{})
	go func() {
		defer close(done)
		o.consume(context.Background(), w)
	}()

	w.Stop()
	<-done

	got := o.reading()
	if got.complete {
		t.Error("a watch that closed on its own left the observation looking whole")
	}
	if !strings.Contains(got.detail, "closed before the scenario ended") {
		t.Errorf("reason = %q, want it to name the lost watch", got.detail)
	}
}
