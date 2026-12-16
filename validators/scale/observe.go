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
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/validator/ctrf"
	v1 "aicr.run/pkg/validator/v1"
	"aicr.run/validators"
)

// reading is what one observation reports: a value per declared field, and
// whether the observation is complete enough to support a pass.
//
// Complete is the load-bearing part. A watch that lost its history saw an
// unknown number of transitions, and ADR-033 holds that an incomplete
// observation cannot support a pass: reporting "0 restarts" from a watch that
// missed half the run would be an unearned pass, not a cautious one.
type reading struct {
	fields   map[string]float64
	complete bool
	detail   string
}

// observation is one running observer and what it reports.
type observation struct {
	name string
	stop func()
	read func() reading
}

// observerSet is every observer a scenario declared, in declaration order.
type observerSet struct {
	observers []observation
	once      sync.Once
}

// stop stops every observer. It is safe to call more than once, because the
// run stops the observers before reading them and again from a defer.
func (s *observerSet) stop() {
	if s == nil {
		return
	}
	s.once.Do(func() {
		for _, o := range s.observers {
			o.stop()
		}
	})
}

// readings returns each observation's current reading, by observation name.
func (s *observerSet) readings() map[string]reading {
	out := make(map[string]reading, len(s.observers))
	for _, o := range s.observers {
		out[o.name] = o.read()
	}
	return out
}

// startObservers starts every declared observation before any load is
// applied, so nothing a scenario measures happens before something watches
// for it.
//
// Errors:
//   - ErrCodeInvalidRequest when an observation names a component the recipe
//     does not place in a namespace.
//   - ErrCodeInternal when a watch cannot be established.
func (r *scaleRun) startObservers() (*observerSet, error) {
	set := &observerSet{}
	for _, decl := range r.def.Entry.Observations {
		switch decl.Kind {
		case v1.ScaleObservationPodLifecycle, v1.ScaleObservationReadyTransition:
			namespace, err := r.componentNamespace(decl.ComponentRef)
			if err != nil {
				set.stop()
				return nil, err
			}
			obs, err := startPodObserver(r.ctx, decl, namespace)
			if err != nil {
				set.stop()
				return nil, err
			}
			set.observers = append(set.observers, obs)
		case v1.ScaleObservationRunnerMeasurement:
			set.observers = append(set.observers, r.runnerObservation(decl))
		default:
			set.stop()
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				"this runner has no code for observation kind "+string(decl.Kind))
		}
	}
	return set, nil
}

// componentNamespace returns the namespace the recipe places component in.
// It reads the resolved componentRefs the orchestrator sent, the same source
// v1.BuildOrchestratorAffinity uses, so an overlay that moves a component is
// followed rather than guessed at.
//
// Errors:
//   - ErrCodeInvalidRequest when no enabled componentRef of that name
//     carries a namespace.
func (r *scaleRun) componentNamespace(component string) (string, error) {
	for _, ref := range r.ctx.ValidationInput.GetComponentRefs() {
		if ref.Name != component || !ref.IsEnabled() {
			continue
		}
		if ns := strings.TrimSpace(ref.Namespace); ns != "" {
			return ns, nil
		}
	}
	return "", errors.New(errors.ErrCodeInvalidRequest,
		"no enabled componentRef "+component+" with a namespace: the scenario observes a component this recipe "+
			"does not deploy")
}

// podState is what the observer remembers about one pod between events.
type podState struct {
	ready    bool
	restarts int32
	// oomKills is per container, not per pod: every container of a pod
	// restarts on its own count, so one counter would let a second
	// container's kills hide behind a first container's higher count.
	oomKills   map[string]int
	terminated bool
}

// podObserver watches one component's pods and counts what the closed
// vocabulary of pass-condition fields reads: restarts, OOM kills, evictions,
// failures, Ready transitions and the time to the first of them.
type podObserver struct {
	mu        sync.Mutex
	pods      map[string]*podState
	started   time.Time
	complete  bool
	detail    string
	counters  map[string]float64
	firstPod  time.Time
	anyReady  bool
	readySeen bool
	// readAt freezes the elapsed time the first reading uses, so a second
	// reading of the same observer cannot report a larger unreadySeconds
	// than the one already written into the record.
	readAt time.Time
}

// startPodObserver starts a watch over the pods decl selects. The watch is
// established before the function returns, so the caller can rely on the
// observation covering everything after it.
//
// Errors:
//   - ErrCodeInternal when the watch cannot be established.
func startPodObserver(c *validators.Context, decl v1.ScaleObservation, namespace string) (observation, error) {
	selector := labels.Set(decl.PodSelector).String()
	ctx, cancel := context.WithCancel(validators.SignalContext(c.Ctx))
	o := &podObserver{
		pods:     map[string]*podState{},
		started:  time.Now().UTC(),
		complete: true,
		counters: map[string]float64{},
	}
	w, err := c.Clientset.CoreV1().Pods(namespace).Watch(ctx, metav1.ListOptions{
		LabelSelector: selector,
		FieldSelector: fields.Everything().String(),
	})
	if err != nil {
		cancel()
		return observation{}, errors.Wrap(errors.ErrCodeInternal,
			"failed to watch the pods of "+decl.ComponentRef+" in "+namespace, err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		o.consume(ctx, w)
	}()
	return observation{
		name: decl.Name,
		stop: func() {
			cancel()
			w.Stop()
			<-done
		},
		read: o.reading,
	}, nil
}

// consume drains the watch until the context ends. A channel that closes on
// its own means the watch history was lost — an apiserver 410, a load
// balancer drop, a rolling restart — and the observation can no longer say
// how many transitions it saw, so it is marked incomplete rather than
// relisted into a number that looks whole.
func (o *podObserver) consume(ctx context.Context, w watch.Interface) {
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-w.ResultChan():
			if !ok {
				// A channel this process just closed is not lost history.
				// stop() cancels the context AND stops the watch, so both
				// cases are ready at once and the select picks between them
				// at random: without this check a clean end of a healthy run
				// is reported as an incomplete observation about two times in
				// five, and every pass condition then reads as unmet.
				if ctx.Err() != nil {
					return
				}
				o.markIncomplete("the pod watch closed before the scenario ended, so transitions may be missing")
				return
			}
			if event.Type == watch.Error {
				o.markIncomplete("the pod watch reported an error, so transitions may be missing")
				continue
			}
			pod, isPod := event.Object.(*corev1.Pod)
			if !isPod {
				continue
			}
			o.record(event.Type, pod)
		}
	}
}

func (o *podObserver) markIncomplete(detail string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.complete = false
	if o.detail == "" {
		o.detail = detail
	}
}

// record folds one pod event into the counters.
func (o *podObserver) record(eventType watch.EventType, pod *corev1.Pod) {
	o.mu.Lock()
	defer o.mu.Unlock()
	key := string(pod.UID)
	state, known := o.pods[key]
	if !known {
		state = &podState{}
		o.pods[key] = state
		if o.firstPod.IsZero() {
			o.firstPod = time.Now().UTC()
		}
	}
	if eventType == watch.Deleted {
		state.terminated = true
		return
	}
	o.recordRestarts(state, pod)
	o.recordPhase(state, pod)
	o.recordReady(state, pod)
}

func (o *podObserver) recordRestarts(state *podState, pod *corev1.Pod) {
	var restarts int32
	for _, cs := range pod.Status.ContainerStatuses {
		restarts += cs.RestartCount
		if cs.LastTerminationState.Terminated != nil &&
			cs.LastTerminationState.Terminated.Reason == "OOMKilled" {
			// Count each container's OOM kill once per restart it caused.
			if state.oomKills == nil {
				state.oomKills = map[string]int{}
			}
			if int(cs.RestartCount) > state.oomKills[cs.Name] {
				o.counters["oomKills"] += float64(int(cs.RestartCount) - state.oomKills[cs.Name])
				state.oomKills[cs.Name] = int(cs.RestartCount)
			}
		}
	}
	if restarts > state.restarts {
		o.counters["restarts"] += float64(restarts - state.restarts)
		state.restarts = restarts
	}
}

func (o *podObserver) recordPhase(state *podState, pod *corev1.Pod) {
	if state.terminated {
		return
	}
	switch {
	case pod.Status.Phase == corev1.PodFailed && pod.Status.Reason == "Evicted":
		o.counters["evictions"]++
		state.terminated = true
	case pod.Status.Phase == corev1.PodFailed:
		o.counters["failures"]++
		state.terminated = true
	}
}

func (o *podObserver) recordReady(state *podState, pod *corev1.Pod) {
	ready := false
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			ready = cond.Status == corev1.ConditionTrue
			break
		}
	}
	if ready == state.ready {
		return
	}
	state.ready = ready
	o.counters["transitions"]++
	if !ready {
		return
	}
	o.anyReady = true
	if !o.readySeen {
		o.readySeen = true
		o.counters["readySeconds"] = time.Since(o.started).Seconds()
	}
}

// reading reports the counters this observer accumulated. unreadySeconds is
// derived rather than counted: it is the time the scenario ran before the
// first Ready transition, and stays the whole elapsed time when none came.
// The record and the verdict read this separately, so the elapsed time is
// fixed at the first read rather than recomputed per call.
func (o *podObserver) reading() reading {
	o.mu.Lock()
	defer o.mu.Unlock()
	fieldsOut := map[string]float64{
		"restarts":  o.counters["restarts"],
		"oomKills":  o.counters["oomKills"],
		"evictions": o.counters["evictions"],
		"failures":  o.counters["failures"],
	}
	fieldsOut["transitions"] = o.counters["transitions"]
	if o.readySeen {
		fieldsOut["readySeconds"] = o.counters["readySeconds"]
		fieldsOut["unreadySeconds"] = o.counters["readySeconds"]
	} else {
		if o.readAt.IsZero() {
			o.readAt = time.Now()
		}
		fieldsOut["unreadySeconds"] = o.readAt.Sub(o.started).Seconds()
	}
	return reading{fields: fieldsOut, complete: o.complete, detail: o.detail}
}

// runnerMeasurements holds the quantities the load generator reported, by
// measurement name. It is filled after the generator exits, so the
// observation reads whatever is there when the conditions are evaluated.
type runnerMeasurements struct {
	mu     sync.Mutex
	values map[string]float64
	read   bool
}

// runnerObservation returns the observation that reads one quantity the load
// generator reported. There is nothing to start: the generator writes its
// measurements as it finishes, and this reads them back.
func (r *scaleRun) runnerObservation(decl v1.ScaleObservation) observation {
	return observation{
		name: decl.Name,
		stop: func() {},
		read: func() reading {
			return r.measurements.lookup(decl.Measurement)
		},
	}
}

// lookup returns the named measurement as a reading. A measurement the
// generator never reported is incomplete, not zero: ADR-033 holds that
// missing load is not an observation of no load.
func (m *runnerMeasurements) lookup(name string) reading {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.read {
		return reading{complete: false, detail: "the load generator reported no measurements"}
	}
	value, ok := m.values[name]
	if !ok {
		return reading{complete: false, detail: "the load generator did not report " + name}
	}
	return reading{fields: map[string]float64{"value": value}, complete: true}
}

// quantileRecord is one entry of the generator's local measurement output.
// Only the fields a runnerMeasurement observation can read are named; the
// rest of the record is the generator's own.
type quantileRecord struct {
	QuantileName string  `json:"quantileName"`
	MetricName   string  `json:"metricName"`
	P50          float64 `json:"P50"`
	P95          float64 `json:"P95"`
	P99          float64 `json:"P99"`
	Max          float64 `json:"max"`
	Avg          float64 `json:"avg"`
}

// readMeasurements reads the generator's local indexer output. A measurement
// name is "<quantileName>.<statistic>", for example "Ready.P99": the
// generator reports a distribution per lifecycle stage, and a condition reads
// one number from it.
//
// A failure to read is logged and left as no measurement, which makes every
// condition that reads one unmet. That is the honest outcome: the run
// happened, and what it measured could not be recovered.
func (r *scaleRun) readMeasurements(dir string, plan *loadPlan) {
	values := map[string]float64{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		slog.Warn("failed to read the load generator's measurements", "dir", dir, "error", err)
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		mergeQuantiles(values, filepath.Join(dir, entry.Name()))
	}
	slog.Info("read the load generator's measurements", "count", len(values), "jobs", plan.jobNames)
	r.measurements.mu.Lock()
	defer r.measurements.mu.Unlock()
	r.measurements.values = values
	r.measurements.read = true
}

// mergeQuantiles folds one measurement file into values. A file that is not a
// quantile list is skipped: the generator writes several kinds of record into
// the same directory.
func mergeQuantiles(values map[string]float64, path string) {
	raw, err := os.ReadFile(path) //nolint:gosec // path is under a directory this process created
	if err != nil {
		slog.Warn("failed to read a measurement file", "path", path, "error", err)
		return
	}
	var records []quantileRecord
	if err := json.Unmarshal(raw, &records); err != nil {
		slog.Debug("skipping a measurement file this runner does not read", "path", path)
		return
	}
	for _, rec := range records {
		if rec.QuantileName == "" {
			continue
		}
		for statistic, value := range map[string]float64{
			"P50": rec.P50, "P95": rec.P95, "P99": rec.P99, "max": rec.Max, "avg": rec.Avg,
		} {
			values[rec.QuantileName+"."+statistic] = value
		}
	}
}

// collectMeasurements records the quantities the scenario declared, in the
// order it declared them, as the run's observed load. A declared measurement
// nothing reported is left out rather than recorded as zero.
func (r *scaleRun) collectMeasurements(_ *loadPlan, set *observerSet) {
	readings := set.readings()
	for _, m := range r.def.Entry.Measurements {
		if m.Source != v1.ScaleMeasurementFromRunner {
			continue
		}
		// Walked in declaration order, which is the order the doc comment
		// promises. A runner measurement's reading is derived from the
		// measurement's own name, so several observations naming one
		// measurement read alike and the order is not observable today;
		// the loop does not depend on that staying true.
		for _, decl := range r.def.Entry.Observations {
			if decl.Kind != v1.ScaleObservationRunnerMeasurement || decl.Measurement != m.Name {
				continue
			}
			read := readings[decl.Name]
			if !read.complete {
				continue
			}
			r.appendQuantity(m.Name, m.Unit, read.fields["value"])
		}
	}
}

// describeCluster reads how many nodes are Ready, which is the one number
// every scale scenario's observed load carries.
//
// Errors:
//   - ErrCodeInternal when the nodes cannot be listed.
func describeCluster(ctx context.Context, client kubernetes.Interface) (float64, error) {
	nodes, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, errors.Wrap(errors.ErrCodeInternal, "failed to list nodes", err)
	}
	var ready float64
	for i := range nodes.Items {
		for _, cond := range nodes.Items[i].Status.Conditions {
			if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
				ready++
				break
			}
		}
	}
	return ready, nil
}

// unmetConditionsError turns the evaluated conditions into the check's
// verdict. It names the unmet ones, because the exit code alone says only
// that the scenario did not pass.
//
// Errors:
//   - ErrCodeInternal when any declared condition is unmet.
func unmetConditionsError(results []ctrf.ScaleConditionResult) error {
	var unmet []string
	for _, c := range results {
		if c.Met {
			continue
		}
		unmet = append(unmet, fmt.Sprintf("%s.%s %s (%s)", c.Observation, c.Field, c.Value, c.Detail))
	}
	if len(unmet) == 0 {
		return nil
	}
	return errors.New(errors.ErrCodeInternal,
		"the scenario did not meet "+strings.Join(unmet, "; "))
}
