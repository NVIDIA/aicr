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
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/validator/ctrf"
	v1 "aicr.run/pkg/validator/v1"
)

// Quantity names of the observed load. They are a closed set so a later
// consumer of the signed evidence reads the same name for the same thing
// across runs and runners.
const (
	quantityReadyNodes  = "ready-nodes"
	quantityOwnedPods   = "owned-pods"
	quantityPodsPerNode = "owned-pods-per-node"
)

// sampleLoad records the scenario's observed load from one measurement
// window, sampled at a single instant.
//
// Every quantity is read from one list call, so the tuple describes a state
// the cluster was actually in. ADR-033 forbids combining independent peaks:
// a node count from one moment and a pod count from another would describe a
// cluster that never existed, and that is precisely the claim the evidence
// would be read as making.
func (r *scaleRun) sampleLoad(windowStart time.Time) {
	ctx, cancel := r.ctx.Timeout(defaults.ScaleLoadSampleTimeout)
	defer cancel()

	observedAt := time.Now().UTC()
	ready, err := describeCluster(ctx, r.ctx.Clientset)
	if err != nil {
		slog.Warn("no observed load recorded: the node read failed", "error", err)
		return
	}
	pods, err := r.ctx.Clientset.CoreV1().Pods(r.namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		slog.Warn("no observed load recorded: the owned pod read failed", "error", err)
		return
	}
	perNode := map[string]float64{}
	for i := range pods.Items {
		if node := pods.Items[i].Spec.NodeName; node != "" {
			perNode[node]++
		}
	}
	var busiest float64
	for _, count := range perNode {
		if count > busiest {
			busiest = count
		}
	}
	r.result.Window = &ctrf.ScaleWindow{
		Start: windowStart.UTC().Format(time.RFC3339),
		End:   observedAt.Format(time.RFC3339),
	}
	stamp := observedAt.Format(time.RFC3339)
	r.appendQuantityAt(quantityReadyNodes, "nodes", ready, stamp)
	r.appendQuantityAt(quantityOwnedPods, "pods", float64(len(pods.Items)), stamp)
	r.appendQuantityAt(quantityPodsPerNode, "pods", busiest, stamp)
}

// appendQuantity records one quantity the load generator reported, sampled
// when the generator finished.
func (r *scaleRun) appendQuantity(name, unit string, value float64) {
	r.appendQuantityAt(name, unit, value, time.Now().UTC().Format(time.RFC3339))
}

// appendQuantityAt is the one path onto the observed load, so the cap the
// orchestrator enforces on the parsed record is the same cap the pod applies
// when writing it. Two caps that can disagree would let the pod emit entries
// the orchestrator silently drops.
func (r *scaleRun) appendQuantityAt(name, unit string, value float64, stamp string) {
	if len(r.result.ObservedLoad) >= defaults.ScaleMaxResultEntries {
		return
	}
	r.result.ObservedLoad = append(r.result.ObservedLoad, ctrf.ScaleQuantity{
		Name:       name,
		Unit:       unit,
		Value:      value,
		ObservedAt: stamp,
	})
}

// unmetPrerequisite evaluates the scenario's prerequisites and returns the
// first unmet one. A scenario whose prerequisite does not hold was never
// evaluated, so the run reports it skipped rather than failed: a cluster that
// cannot run a scenario has not disproved its claim.
//
// Errors:
//   - ErrCodeInvalidRequest for a prerequisite this build cannot evaluate,
//     including the snapshot prerequisite no release satisfies.
//   - ErrCodeInternal when the cluster read fails. An unreadable cluster is
//     not an unmet prerequisite: reporting it as one would turn a broken
//     connection into a skipped claim.
func (r *scaleRun) unmetPrerequisite() (reason string, unmet bool, err error) {
	for _, p := range r.def.Entry.Prerequisites {
		switch p.Kind {
		case v1.ScalePrerequisiteComponentReady:
			reason, unmet, err = r.componentReady(p.ComponentRef)
		case v1.ScalePrerequisiteAPIGroupServed:
			reason, unmet, err = r.apiGroupServed(p.APIGroup)
		case v1.ScalePrerequisiteSnapshot:
			return "", false, errors.New(errors.ErrCodeInvalidRequest,
				"no release satisfies the snapshot prerequisite: capture at scale is blocked on "+
					"https://github.com/NVIDIA/aicr/issues/3253")
		default:
			return "", false, errors.New(errors.ErrCodeInvalidRequest,
				"this runner has no code for prerequisite kind "+string(p.Kind))
		}
		if err != nil || unmet {
			return reason, unmet, err
		}
	}
	return "", false, nil
}

// componentReady reports whether the named component's pods are all Ready.
func (r *scaleRun) componentReady(component string) (string, bool, error) {
	namespace, err := r.componentNamespace(component)
	if err != nil {
		return "", false, err
	}
	ctx, cancel := r.ctx.Timeout(defaults.ScalePrerequisiteTimeout)
	defer cancel()
	pods, err := r.ctx.Clientset.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", false, clusterErr(ctx, "failed to read the pods of "+component+" in "+namespace, err)
	}
	// Terminating pods are skipped, so they are also not evidence that the
	// component is there: a component every one of whose pods is being
	// evicted must not read as ready because the loop skipped them all.
	live := 0
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.DeletionTimestamp != nil {
			continue
		}
		live++
		if !podReady(pod) {
			return component + " pod " + pod.Name + " is not ready", true, nil
		}
	}
	if live == 0 {
		return component + " has no pod that is not terminating in " + namespace, true, nil
	}
	return "", false, nil
}

func podReady(pod *corev1.Pod) bool {
	for _, cond := range pod.Status.Conditions {
		if cond.Type == corev1.PodReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

// apiGroupServed reports whether the API server serves the named group. The
// core group is written as the empty string, as it is everywhere else in
// Kubernetes.
//
// The bound on the call is the client's, not a context's: ServerGroups takes
// no context, so boundedDiscovery carries it.
func (r *scaleRun) apiGroupServed(group string) (string, bool, error) {
	disco, err := boundedDiscovery(r.ctx)
	if err != nil {
		return "", false, err
	}
	groups, err := disco.ServerGroups()
	if err != nil {
		return "", false, errors.Wrap(errors.ErrCodeInternal, "failed to read the served API groups", err)
	}
	for _, g := range groups.Groups {
		if g.Name == group {
			return "", false, nil
		}
	}
	name := group
	if name == "" {
		name = "the core group"
	}
	return "the API server does not serve " + name, true, nil
}

// cleanup makes a best-effort deletion of the load this run created, and
// records what the pod could still see.
//
// The orchestrator's inventory is authoritative, not this: the pod has only
// its termination grace period, and a namespace holding thousands of pods
// takes far longer than that to disappear. What this contributes is the
// delete request and an honest state — pending while deletion is in
// progress, unreadable when the read itself failed.
func (r *scaleRun) cleanup() {
	if !r.owns {
		// The namespace was never this run's to delete: either nothing was
		// created, or ensureNamespace found the name held by a namespace
		// whose labels said it belonged to somebody else. Refusing a write
		// and then deleting the thing refused would be the worst of both.
		return
	}
	if !ownedNamespace(r.namespace, r.runID, r.def.Entry.Name) {
		// Unreachable: the name was derived from the same two inputs. The
		// check stands between a derivation bug and a delete.
		slog.Error("refusing to delete a namespace this run did not derive", "namespace", r.namespace)
		r.result.Cleanup = ctrf.ScaleCleanupUnreadable
		return
	}

	// A fresh context: Ctx is already canceled when the container is
	// terminating, and cleanup is exactly the work that must still run then.
	ctx, cancel := context.WithTimeout(context.Background(), defaults.ScaleInPodCleanupTimeout)
	defer cancel()

	policy := metav1.DeletePropagationBackground
	err := r.ctx.Clientset.CoreV1().Namespaces().Delete(ctx, r.namespace, metav1.DeleteOptions{
		PropagationPolicy: &policy,
	})
	switch {
	case err == nil || apierrors.IsNotFound(err):
	default:
		slog.Warn("failed to delete the scale load namespace", "namespace", r.namespace, "error", err)
		r.result.Cleanup = ctrf.ScaleCleanupUnreadable
		return
	}
	existing, getErr := r.ctx.Clientset.CoreV1().Namespaces().Get(ctx, r.namespace, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(getErr):
		r.result.Cleanup = ctrf.ScaleCleanupClean
	case getErr != nil:
		slog.Warn("failed to read back the scale load namespace", "namespace", r.namespace, "error", getErr)
		r.result.Cleanup = ctrf.ScaleCleanupUnreadable
	case existing.Status.Phase == corev1.NamespaceTerminating:
		r.result.Cleanup = ctrf.ScaleCleanupPending
		r.result.Residue = []string{"Namespace/" + r.namespace}
	default:
		r.result.Cleanup = ctrf.ScaleCleanupResidue
		r.result.Residue = []string{"Namespace/" + r.namespace}
	}
}

// ownedNamespace reports whether name is one this run derived, guarding the
// deletion path against anything else. The prefix check is redundant with
// v1.IsScaleLoadNamespace and kept anyway, because deleting a namespace is
// the one thing in this package that cannot be undone.
func ownedNamespace(name, runID, check string) bool {
	return strings.HasPrefix(name, v1.ScaleLoadNamespacePrefix+"-") &&
		v1.IsScaleLoadNamespace(name, runID, check)
}
