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

package controller

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	v1alpha1 "aicr.run/api/operator/v1alpha1"
	"aicr.run/pkg/operator/aicrjob"
	"aicr.run/pkg/operator/engine/argocd"
	operrors "aicr.run/pkg/operator/errors"
	"aicr.run/pkg/operator/plan"
)

// deleteRuntime requests the runtime's deletion; its cleanup finalizer
// keeps it until the controller runs the deletion policy.
func deleteRuntime(t *testing.T, ctx context.Context) {
	t.Helper()
	if err := k8s.Delete(ctx, getRuntime(t, ctx)); err != nil {
		t.Fatal(err)
	}
}

func runtimeGone(t *testing.T, ctx context.Context) bool {
	t.Helper()
	err := k8s.Get(ctx, request.NamespacedName, &v1alpha1.ClusterRuntime{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return apierrors.IsNotFound(err)
}

// Orphan (the default) ends the rollout in flight Orphaned without waiting
// for the engine, annotates the engine objects, deletes none of them, and
// lets the runtime go.
func TestDeletionOrphans(t *testing.T) {
	ctx := testContext(t)
	rt := freshRuntime(t, ctx, stabilized)
	target := twoReleases(t, ctx, rt)
	resolved(t, ctx, target)
	engine := newEngine()
	engine.state = argocd.StateProgressing
	r, clk := newRollout(t, engine, true)
	clk.now = time.Now().Add(2 * time.Second)
	reconcileRollout(t, ctx, r) // finalizer, rollout
	if !controllerutil.ContainsFinalizer(getRuntime(t, ctx), v1alpha1.FinalizerCleanup) {
		t.Fatal("the runtime has no cleanup finalizer")
	}
	reconcileRollout(t, ctx, r) // first step in flight

	deleteRuntime(t, ctx)
	reconcileRollout(t, ctx, r)
	ro := onlyRollout(t, ctx, target)
	if ro.Labels[v1alpha1.LabelOutcome] != string(v1alpha1.PhaseOrphaned) || !runtimeGone(t, ctx) {
		t.Fatalf("after deletion: rollout %v, runtime gone %t", ro.Labels, runtimeGone(t, ctx))
	}
	if want := []string{"Ensure cert-manager", "Orphan " + string(rt.UID)}; !slices.Equal(engine.order, want) {
		t.Fatalf("engine calls = %v, want %v", engine.order, want)
	}
}

// refusingOrphan is an engine on which the API server refuses the
// orphaned-from annotation for one object, as an admission policy can.
type refusingOrphan struct{ *fakeEngine }

func (e refusingOrphan) Orphan(ctx context.Context, runtimeUID string) ([]string, error) {
	names, err := e.fakeEngine.Orphan(ctx, runtimeUID)
	if err != nil {
		return names, err
	}
	return names, operrors.New(operrors.ErrCodeUnauthorized, "Applications nfd refused the orphaned-from annotation").
		WithReason(argocd.ReasonOrphanAnnotationRefused)
}

// An engine object refused the orphaned-from annotation is named in a
// Warning Event and does not keep the runtime from going.
func TestDeletionOrphansPastARefusedAnnotation(t *testing.T) {
	ctx := testContext(t)
	freshRuntime(t, ctx, stabilized)
	engine := newEngine()
	recorder := events.NewFakeRecorder(10)
	r, _ := newRollout(t, engine, true)
	r.Engine, r.Events = refusingOrphan{engine}, recorder
	reconcileRollout(t, ctx, r)
	if !controllerutil.ContainsFinalizer(getRuntime(t, ctx), v1alpha1.FinalizerCleanup) {
		t.Fatal("the runtime has no cleanup finalizer")
	}
	deleteRuntime(t, ctx)
	reconcileRollout(t, ctx, r)
	if !runtimeGone(t, ctx) {
		t.Fatalf("the runtime stayed Terminating: finalizers %v", getRuntime(t, ctx).Finalizers)
	}
	for {
		select {
		case e := <-recorder.Events:
			if strings.HasPrefix(e, corev1.EventTypeWarning+" "+argocd.ReasonOrphanAnnotationRefused) && strings.Contains(e, "nfd") {
				return
			}
		default:
			t.Fatal("no Warning Event names the object refused the annotation")
		}
	}
}

// A runtime created with the cleanup finalizer already present, as one
// restored from `kubectl get -o yaml` is, has that entry owned by another
// field manager. Its deletion still releases the finalizer.
func TestDeletionReleasesAFinalizerAnotherManagerOwns(t *testing.T) {
	ctx := testContext(t)
	freshRuntime(t, ctx, func(rt *v1alpha1.ClusterRuntime) {
		stabilized(rt)
		rt.Finalizers = []string{v1alpha1.FinalizerCleanup}
	})
	r, _ := newRollout(t, newEngine(), true)
	reconcileRollout(t, ctx, r)
	deleteRuntime(t, ctx)
	reconcileRollout(t, ctx, r)
	if !runtimeGone(t, ctx) {
		t.Fatalf("the runtime stayed Terminating: finalizers %v", getRuntime(t, ctx).Finalizers)
	}
}

// Delete supersedes the rollout in flight at its step boundary, then runs a
// removal rollout over the live objects in reverse order of the active
// plan, which requires approval; only when everything is retired does the
// runtime go.
func TestDeletionRemovesInReverseOrder(t *testing.T) {
	ctx := testContext(t)
	rt := freshRuntime(t, ctx, func(rt *v1alpha1.ClusterRuntime) {
		stabilized(rt)
		rt.Spec.DeletionPolicy = v1alpha1.DeletionDelete
	})
	active := putReleases(t, ctx, rt, testRelease("cert-manager", plan.PhasePrimary, "", `{"cpu":"50m"}`),
		testRelease("nfd", plan.PhasePrimary, "", `{}`))
	succeedTo(t, ctx, rt, active)
	target := putReleases(t, ctx, rt, testRelease("cert-manager", plan.PhasePrimary, "", `{"cpu":"60m"}`),
		testRelease("nfd", plan.PhasePrimary, "", `{}`))
	resolved(t, ctx, target)
	engine := newEngine()
	engine.inventory = []argocd.InventoryItem{
		{ReleaseID: "cert-manager", UID: "u-c", PlanDigest: active}, {ReleaseID: "nfd", UID: "u-n", PlanDigest: active},
	}
	engine.state = argocd.StateProgressing
	r, clk := newRollout(t, engine, true)
	clk.now = time.Now().Add(2 * time.Second)
	reconcileRollout(t, ctx, r) // finalizer, rollout to target
	reconcileRollout(t, ctx, r) // its first step in flight

	deleteRuntime(t, ctx)
	reconcileRollout(t, ctx, r)
	if ro := onlyRollout(t, ctx, target); ro.Labels[v1alpha1.LabelOutcome] != "" {
		t.Fatalf("the step in flight was abandoned: %v", ro.Labels)
	}
	engine.state = argocd.StateReady
	reconcileRollout(t, ctx, r) // the step finishes; the boundary supersedes
	if ro := onlyRollout(t, ctx, target); ro.Labels[v1alpha1.LabelOutcome] != string(v1alpha1.PhaseSuperseded) {
		t.Fatalf("the rollout in progress was not superseded: %v %+v", ro.Labels, ro.Status)
	}

	reconcileRollout(t, ctx, r) // removal rollout
	removal := onlyRollout(t, ctx, removalDigest(string(rt.UID)))
	steps := removal.Spec.Steps
	ordered := len(steps) == 2 && steps[0].Release == "nfd" && steps[0].UID == "u-n" &&
		steps[1].Release == "cert-manager" && steps[1].Operation == v1alpha1.OperationRemove
	if !removal.Spec.ApprovalRequired || !ordered {
		t.Fatalf("removal rollout = %+v", removal.Spec)
	}
	engine.gone["nfd"], engine.gone["cert-manager"] = true, true
	for range 6 {
		if runtimeGone(t, ctx) {
			break
		}
		reconcileRollout(t, ctx, r)
	}
	removal = onlyRollout(t, ctx, removalDigest(string(rt.UID)))
	if removal.Labels[v1alpha1.LabelOutcome] != string(v1alpha1.PhaseSucceeded) || !runtimeGone(t, ctx) {
		t.Fatalf("after the removal: %v %+v, runtime gone %t", removal.Labels, removal.Status, runtimeGone(t, ctx))
	}
	if want := []string{"Ensure cert-manager", "Remove nfd", "Remove cert-manager"}; !slices.Equal(engine.order, want) {
		t.Fatalf("engine calls = %v, want %v", engine.order, want)
	}
}

// A runtime deleted with no readable active plan removes its releases
// dependents first, by what the live Applications follow.
func TestDeletionWithoutAReadableActivePlanRemovesDependentsFirst(t *testing.T) {
	tests := []struct {
		name string
		// active sets up the active plan, if any, and returns its digest.
		active func(*testing.T, context.Context, *v1alpha1.ClusterRuntime) string
	}{
		{name: "no active plan", active: func(*testing.T, context.Context, *v1alpha1.ClusterRuntime) string { return "" }},
		{name: "the active plan is gone", active: func(t *testing.T, ctx context.Context, rt *v1alpha1.ClusterRuntime) string {
			t.Helper()
			active := putReleases(t, ctx, rt, testRelease("cert-manager", plan.PhasePrimary, "", `{}`))
			succeedTo(t, ctx, rt, active)
			name, err := plan.Name(active)
			if err != nil {
				t.Fatal(err)
			}
			if err = k8s.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: operatorNS, Name: name}}); err != nil {
				t.Fatal(err)
			}
			return active
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testContext(t)
			rt := freshRuntime(t, ctx, func(rt *v1alpha1.ClusterRuntime) {
				stabilized(rt)
				rt.Spec.DeletionPolicy = v1alpha1.DeletionDelete
			})
			active := tt.active(t, ctx, rt)
			engine := newEngine()
			engine.inventory = []argocd.InventoryItem{
				{ReleaseID: "cert-manager", UID: "u-c", PlanDigest: active},
				{ReleaseID: "gpu-operator", UID: "u-g", PlanDigest: active, Follows: []string{"nfd", "cert-manager"}},
				{ReleaseID: "nfd", UID: "u-n", PlanDigest: active},
			}
			r, _ := newRollout(t, engine, true)
			reconcileRollout(t, ctx, r) // finalizer

			deleteRuntime(t, ctx)
			reconcileRollout(t, ctx, r) // removal rollout
			removal := onlyRollout(t, ctx, removalDigest(string(rt.UID)))
			order := make([]string, 0, len(removal.Spec.Steps))
			for _, step := range removal.Spec.Steps {
				order = append(order, step.Release)
			}
			if want := []string{"gpu-operator", "nfd", "cert-manager"}; removal.Spec.FromPlanDigest != active || !slices.Equal(order, want) {
				t.Fatalf("removal rollout from %q removes %v, want %v from %q", removal.Spec.FromPlanDigest, order, want, active)
			}
			for _, id := range order {
				engine.gone[id] = true
			}
			for range 8 {
				if runtimeGone(t, ctx) {
					break
				}
				reconcileRollout(t, ctx, r)
			}
			if want := []string{"Remove gpu-operator", "Remove nfd", "Remove cert-manager"}; !slices.Equal(engine.order, want) || !runtimeGone(t, ctx) {
				t.Fatalf("engine calls = %v, want %v; runtime gone %t", engine.order, want, runtimeGone(t, ctx))
			}
		})
	}
}

// Without the development bypass a removal waits for an approver: the
// runtime stalls AwaitingApproval, nothing is removed and the cleanup
// finalizer stays. A failed engine check meanwhile is retried and changes
// nothing. Once approved, every release is removed and the runtime goes.
func TestDeletionRemovalWaitsForApproval(t *testing.T) {
	ctx := testContext(t)
	rt := freshRuntime(t, ctx, func(rt *v1alpha1.ClusterRuntime) {
		stabilized(rt)
		rt.Spec.DeletionPolicy = v1alpha1.DeletionDelete
	})
	active := putPlan(t, ctx, rt, "50m")
	succeedTo(t, ctx, rt, active)
	resolved(t, ctx, active)
	engine := newEngine()
	engine.ensured["cert-manager"] = active
	engine.inventory = []argocd.InventoryItem{{ReleaseID: "cert-manager", UID: "u-c", PlanDigest: active}}
	r, clk := newRollout(t, engine, false)
	reconcileRollout(t, ctx, r) // finalizer
	deleteRuntime(t, ctx)
	reconcileRollout(t, ctx, r) // removal rollout
	reconcileRollout(t, ctx, r) // awaiting approval
	removal := onlyRollout(t, ctx, removalDigest(string(rt.UID)))
	waiting := getRuntime(t, ctx)
	if c := cond(waiting, v1alpha1.ConditionStalled); removal.Status.Phase != v1alpha1.PhaseAwaitingApproval || c.Reason != ReasonAwaitingApproval ||
		len(engine.removed) != 0 || !controllerutil.ContainsFinalizer(waiting, v1alpha1.FinalizerCleanup) {

		t.Fatalf("before approval: rollout %+v, Stalled %+v, removed %v, finalizers %v", removal.Status, c, engine.removed, waiting.Finalizers)
	}

	engine.capabilities = operrors.New(operrors.ErrCodeUnavailable, "read Argo CD project aicr: timeout")
	if _, err := r.Reconcile(ctx, request); err == nil || !reflect.DeepEqual(getRuntime(t, ctx).Status.Conditions, waiting.Status.Conditions) {
		t.Fatalf("a failed engine check: Reconcile() = %v, conditions %+v", err, getRuntime(t, ctx).Status.Conditions)
	}
	// An engine outage that names its reason stalls the runtime, and the
	// removal keeps reporting how long it has waited.
	engine.capabilities = operrors.New(operrors.ErrCodeUnavailable, "read Argo CD project aicr: not found").WithReason(argocd.ReasonProjectMissing)
	clk.now = clk.now.Add(time.Hour)
	reconcileRollout(t, ctx, r)
	if got, want := runtimeState.approvalWait(clk.now), clk.now.Sub(removal.CreationTimestamp.Time).Seconds(); got != want {
		t.Fatalf("removal approval wait during the outage: %g, want %g", got, want)
	}
	engine.capabilities = nil

	approve(t, ctx, removal.Name, clk.now.Add(time.Hour))
	engine.gone["cert-manager"] = true
	for range 5 {
		if runtimeGone(t, ctx) {
			break
		}
		reconcileRollout(t, ctx, r)
	}
	if !runtimeGone(t, ctx) || engine.removed["cert-manager"] != "u-c" {
		t.Fatalf("after approval: runtime gone %t, removed %v", runtimeGone(t, ctx), engine.removed)
	}
}

// Deletion starts no Job with an AICR image outside the supported range. A
// rollout that validates and is caught by the deletion with aicr.version out
// of range is superseded without validating, whether it was validating or
// its last step was in flight, which finishes first. The removal follows.
func TestDeletionUnderAnUnsupportedVersionStartsNoAICRJob(t *testing.T) {
	tests := []struct {
		name     string
		inFlight bool
	}{
		{name: "validating"},
		{name: "last step in flight", inFlight: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := testContext(t)
			rt := freshRuntime(t, ctx, func(rt *v1alpha1.ClusterRuntime) {
				rt.Spec.Rollout.StabilizationWindow = &metav1.Duration{Duration: time.Millisecond}
				rt.Spec.Validation.Deployment = v1alpha1.DeploymentValidationRequired
				rt.Spec.DeletionPolicy = v1alpha1.DeletionDelete
			})
			target := putResolved(t, ctx, rt, map[string]string{"accelerator": "h100"}, testRelease("cert-manager", plan.PhasePrimary, "", `{"cpu":"50m"}`))
			putSnapshot(t, ctx, rt, `{"kind":"Snapshot","n":1}`)
			resolved(t, ctx, target)
			engine := newEngine()
			r, _ := newValidating(t, engine, true)
			if tt.inFlight {
				engine.state = argocd.StateProgressing
				reconcileRollout(t, ctx, r) // create
				reconcileRollout(t, ctx, r) // the only step started
				if ro := onlyRollout(t, ctx, target); ro.Status.Current == nil {
					t.Fatalf("no step in flight: %+v", ro.Status)
				}
			} else {
				untilValidating(t, ctx, r)
			}

			rejected := "ghcr.io/nvidia/aicr:v1.2.0@sha256:" + strings.Repeat("d", 64)
			noRejectedJob := func(what string) {
				t.Helper()
				for _, ns := range []string{jobsNS, discoveryNS, validateNS} {
					jobs := &batchv1.JobList{}
					if err := k8s.List(ctx, jobs, client.InNamespace(ns)); err != nil {
						t.Fatal(err)
					}
					for _, j := range jobs.Items {
						for _, c := range j.Spec.Template.Spec.Containers {
							if c.Image == rejected {
								t.Fatalf("%s: Job %s/%s runs the rejected image", what, ns, j.Name)
							}
						}
					}
				}
			}
			r.Config.AICRVersion, r.Config.AICRImage = "v1.2.0", rejected
			deleteRuntime(t, ctx)
			reconcileRollout(t, ctx, r)
			noRejectedJob("after the deletion")
			if tt.inFlight {
				ro := onlyRollout(t, ctx, target)
				if c := cond(getRuntime(t, ctx), v1alpha1.ConditionStalled); c.Reason != aicrjob.ReasonVersionMismatch || ro.Labels[v1alpha1.LabelOutcome] != "" {
					t.Fatalf("the step in flight under the hold: Stalled %+v, rollout %v %+v", c, ro.Labels, ro.Status)
				}
				engine.state = argocd.StateReady
				reconcileRollout(t, ctx, r) // the step finishes
				noRejectedJob("once the step finished")
				reconcileRollout(t, ctx, r) // the boundary supersedes
			}
			if ro := onlyRollout(t, ctx, target); ro.Labels[v1alpha1.LabelOutcome] != string(v1alpha1.PhaseSuperseded) {
				t.Fatalf("the held rollout was not superseded: %v %+v", ro.Labels, ro.Status)
			}
			engine.gone["cert-manager"] = true
			for range 5 {
				if runtimeGone(t, ctx) {
					break
				}
				reconcileRollout(t, ctx, r)
			}
			removal := onlyRollout(t, ctx, removalDigest(string(rt.UID)))
			if removal.Labels[v1alpha1.LabelOutcome] != string(v1alpha1.PhaseSucceeded) || !runtimeGone(t, ctx) {
				t.Fatalf("after the removal: %v %+v, runtime gone %t", removal.Labels, removal.Status, runtimeGone(t, ctx))
			}
			noRejectedJob("after the removal")
		})
	}
}

// A removal that fails keeps the finalizer and stalls the runtime; nothing
// removes the finalizer silently, and a retry makes a new removal rollout.
func TestDeletionFailureKeepsFinalizer(t *testing.T) {
	ctx := testContext(t)
	rt := freshRuntime(t, ctx, func(rt *v1alpha1.ClusterRuntime) {
		stabilized(rt)
		rt.Spec.DeletionPolicy = v1alpha1.DeletionDelete
	})
	active := putPlan(t, ctx, rt, "50m")
	succeedTo(t, ctx, rt, active)
	resolved(t, ctx, active)
	engine := newEngine()
	engine.inventory = []argocd.InventoryItem{{ReleaseID: "cert-manager", UID: "u-c", PlanDigest: active}}
	r, clk := newRollout(t, engine, true)
	reconcileRollout(t, ctx, r) // finalizer
	deleteRuntime(t, ctx)
	reconcileRollout(t, ctx, r) // removal rollout
	reconcileRollout(t, ctx, r) // Remove step started
	clk.now = clk.now.Add(time.Hour)
	reconcileRollout(t, ctx, r) // the step times out
	reconcileRollout(t, ctx, r)
	rt = getRuntime(t, ctx)
	if c := cond(rt, v1alpha1.ConditionStalled); c.Reason != ReasonRemovalFailed || !controllerutil.ContainsFinalizer(rt, v1alpha1.FinalizerCleanup) {
		t.Fatalf("after a failed removal: Stalled %+v, finalizers %v", c, rt.Finalizers)
	}

	patch := client.MergeFrom(rt.DeepCopy())
	rt.Annotations = map[string]string{v1alpha1.AnnotationRetry: "remove-again"}
	if err := k8s.Patch(ctx, rt, patch); err != nil {
		t.Fatal(err)
	}
	engine.gone["cert-manager"] = true
	for range 5 {
		if runtimeGone(t, ctx) {
			break
		}
		reconcileRollout(t, ctx, r)
	}
	if !runtimeGone(t, ctx) || len(rolloutsTo(t, ctx, removalDigest(string(rt.UID)))) != 2 {
		t.Fatalf("retry: runtime gone %t, %d removal rollouts", runtimeGone(t, ctx), len(rolloutsTo(t, ctx, removalDigest(string(rt.UID)))))
	}
}

// With the finalizer removed by hand, nothing cascades: no engine object is
// removed or annotated.
func TestFinalizerRemovedByHandDeletesNothing(t *testing.T) {
	ctx := testContext(t)
	rt := freshRuntime(t, ctx, stabilized)
	active := putPlan(t, ctx, rt, "50m")
	succeedTo(t, ctx, rt, active)
	resolved(t, ctx, active)
	engine := newEngine()
	engine.inventory = []argocd.InventoryItem{{ReleaseID: "cert-manager", UID: "u-c", PlanDigest: active}}
	r, _ := newRollout(t, engine, true)
	reconcileRollout(t, ctx, r)
	forceDelete(ctx)
	waitGone(t, ctx)
	reconcileRollout(t, ctx, r)
	if len(engine.order) != 0 || len(engine.removed) != 0 {
		t.Fatalf("engine calls after a forced deletion: %v", engine.order)
	}
}
