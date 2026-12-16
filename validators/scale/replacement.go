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
	"log/slog"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/validator/ctrf"
	v1 "aicr.run/pkg/validator/v1"
	"aicr.run/validators"
)

// replacementObserver counts the pods a disrupted workload's controller
// replaced: the pods its selector matches that were not already there when
// the observation started.
//
// The baseline is taken just before the action is issued, never after, so a
// replacement that lands while the observer is still being set up is counted
// rather than missed. The cost is the other direction: a pod the namespace
// creates in that gap for its own reasons is counted too.
//
// Identity is by UID, not by name. A StatefulSet replaces a pod under the
// same name, so a name-keyed count would report no replacement for exactly
// the workload kind whose rollout is hardest to see.
type replacementObserver struct {
	mu sync.Mutex
	// baseline is the UID of every pod the selector matched when the
	// observation started, which is before the action was issued. Nothing in
	// it is a replacement, however it later changes.
	baseline map[string]bool
	// seen is every replacement UID, so the count is of pods and not of
	// events: a replacement is Modified many times as it starts.
	seen map[string]bool
	// sample is the first defaults.ScaleMaxReplacementPodUIDs replacement
	// UIDs, in the order they were first seen.
	sample []string
	// observedAt is when the first replacement was seen.
	observedAt time.Time
	complete   bool
	detail     string
}

// record folds one pod event into the count.
func (o *replacementObserver) record(eventType watch.EventType, pod *corev1.Pod) {
	o.mu.Lock()
	defer o.mu.Unlock()
	// A Deleted event is the pod going away, which is the disruption rather
	// than the recovery from it. The replacement is the pod that follows,
	// and the pod lifecycle observations are what count departures.
	if eventType == watch.Deleted {
		return
	}
	// A workload's selector may be loose enough to match pods another
	// controller owns, or none at all. A pod with no controller was not put
	// there by the one that was disrupted, so it is not its replacement; this
	// narrows an over-count rather than closing it, since two controllers
	// whose selectors overlap still match each other's pods.
	if metav1.GetControllerOf(pod) == nil {
		return
	}
	uid := string(pod.UID)
	if uid == "" || o.baseline[uid] || o.seen[uid] {
		return
	}
	o.seen[uid] = true
	if len(o.sample) < defaults.ScaleMaxReplacementPodUIDs {
		o.sample = append(o.sample, uid)
	}
	if o.observedAt.IsZero() {
		o.observedAt = time.Now().UTC()
	}
}

func (o *replacementObserver) markIncomplete(detail string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.complete = false
	if o.detail == "" {
		o.detail = detail
	}
}

// result returns what this observer saw. It is never nil: the caller only
// holds an observer for an action that was issued and whose pods it could
// watch, and for one of those "no replacement" is an observation.
//
// A count from an incomplete observation is kept rather than dropped: a pod
// whose UID was seen really did appear. What the incompleteness denies is the
// other direction — a zero that would read as a workload that never rolled —
// and Complete is what says so.
func (o *replacementObserver) result() *ctrf.ScaleReplacement {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := &ctrf.ScaleReplacement{
		Count:    len(o.seen),
		PodUIDs:  append([]string(nil), o.sample...),
		Complete: o.complete,
		Detail:   o.detail,
	}
	if !o.observedAt.IsZero() {
		out.ObservedAt = o.observedAt.Format(time.RFC3339)
	}
	return out
}

// watchReplacement starts watching for the pods target's controller will
// replace, and returns nil when it cannot — which leaves the action's record
// without a replacement rather than with an empty one.
//
// It lists before it watches so the baseline is a set the apiserver reported
// at one resourceVersion, and the watch continues from that same version. A
// watch opened without one replays the existing pods instead, and nothing in
// the replay says which of those events describe pods that predate the
// action.
//
// Every failure here is logged and left as no observation. The action itself
// still goes ahead: the scenario asked for the disruption, and a disruption
// performed without a record of its effect is still better reported than a
// scenario that aborts before it (see issueActions).
func watchReplacement(c *validators.Context, target v1.ResolvedScaleTarget) *replacementWatch {
	ctx, cancel := c.Timeout(defaults.ScaleActionTimeout)
	defer cancel()
	name := target.Namespace + "/" + string(target.Kind) + "/" + target.Name

	selector, err := workloadPodSelector(ctx, c.Clientset, target)
	if err != nil {
		slog.Warn("not observing the replacement of a disrupted workload", "target", name, "error", err)
		return nil
	}
	pods, err := c.Clientset.CoreV1().Pods(target.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: selector,
	})
	if err != nil {
		slog.Warn("not observing the replacement of a disrupted workload", "target", name,
			"error", clusterErr(ctx, "failed to list the target's pods", err))
		return nil
	}
	o := &replacementObserver{
		baseline: make(map[string]bool, len(pods.Items)),
		seen:     map[string]bool{},
		complete: true,
	}
	for i := range pods.Items {
		o.baseline[string(pods.Items[i].UID)] = true
	}
	// Deliberately not ctx: that one is bounded by the action timeout, and
	// the replacement arrives over the scenario's observation window.
	stop, err := watchPods(c, target.Namespace, selector, pods.ResourceVersion,
		"the pods of "+string(target.Kind)+"/"+target.Name, o)
	if err != nil {
		slog.Warn("not observing the replacement of a disrupted workload", "target", name, "error", err)
		return nil
	}
	return &replacementWatch{obs: o, stop: stop}
}

// workloadPodSelector returns the label selector the workload's controller
// owns its pods by, as a selector string.
//
// An empty selector is refused rather than used. metav1.LabelSelectorAsSelector
// turns an empty-but-present selector into one that matches everything, so
// using it would watch every pod in the namespace and count anything created
// there — another component's rollout, the run's own load — as this
// workload's replacement.
//
// Errors:
//   - ErrCodeInvalidRequest for a kind this runner cannot target, and for a
//     workload whose selector is absent or empty.
//   - ErrCodeTimeout when ctx is already dead, ErrCodeInternal otherwise.
func workloadPodSelector(
	ctx context.Context, client kubernetes.Interface, target v1.ResolvedScaleTarget,
) (string, error) {

	apps := client.AppsV1()
	opts := metav1.GetOptions{}
	var raw *metav1.LabelSelector
	var err error
	switch target.Kind {
	case v1.ScaleTargetDeployment:
		var workload *appsv1.Deployment
		if workload, err = apps.Deployments(target.Namespace).Get(ctx, target.Name, opts); err == nil {
			raw = workload.Spec.Selector
		}
	case v1.ScaleTargetStatefulSet:
		var workload *appsv1.StatefulSet
		if workload, err = apps.StatefulSets(target.Namespace).Get(ctx, target.Name, opts); err == nil {
			raw = workload.Spec.Selector
		}
	case v1.ScaleTargetDaemonSet:
		var workload *appsv1.DaemonSet
		if workload, err = apps.DaemonSets(target.Namespace).Get(ctx, target.Name, opts); err == nil {
			raw = workload.Spec.Selector
		}
	default:
		return "", errors.New(errors.ErrCodeInvalidRequest,
			"this runner cannot target kind "+string(target.Kind))
	}
	if err != nil {
		return "", clusterErr(ctx, "failed to read "+string(target.Kind)+"/"+target.Name, err)
	}
	selector, err := metav1.LabelSelectorAsSelector(raw)
	if err != nil {
		return "", errors.Wrap(errors.ErrCodeInvalidRequest,
			"the workload's pod selector cannot be parsed", err)
	}
	// Both failure shapes render as the empty string: an absent selector
	// becomes labels.Nothing() and an empty one becomes labels.Everything().
	if selector.String() == "" {
		return "", errors.New(errors.ErrCodeInvalidRequest,
			"the workload declares no pod selector, so its pods cannot be told from the namespace's")
	}
	return selector.String(), nil
}
