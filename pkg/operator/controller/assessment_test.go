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
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1alpha1 "aicr.run/api/operator/v1alpha1"
	"aicr.run/pkg/operator/aicrjob"
	"aicr.run/pkg/operator/defaults"
	"aicr.run/pkg/operator/engine/argocd"
	operrors "aicr.run/pkg/operator/errors"
	"aicr.run/pkg/operator/plan"
)

// Each step's class decides approval; blocked verdicts and
// identity changes stop the transition.
func TestAssessSteps(t *testing.T) {
	t.Parallel()
	rel := func(id, component, ns, repo, chart, values string, crds bool) plan.Release {
		return plan.Release{ID: id, Component: component, TargetNamespace: ns, OwnsCRDs: crds,
			Chart:  plan.Chart{Repository: "oci://r/charts/" + repo, Digest: plan.DigestOf([]byte(chart))},
			Values: plan.DigestedRef{Digest: plan.DigestOf([]byte(values))}}
	}
	from := &plan.Document{Releases: []plan.Release{
		rel("cert-manager", "cert-manager", "cert-manager", "cert-manager", "c1", "v1", true),
		rel("gpu-operator", "gpu-operator", "gpu-operator", "gpu-operator", "g1", "v1", true),
		rel("nfd", "nfd", "nfd", "node-feature-discovery", "n1", "v1", false),
		rel("kai-scheduler", "kai-scheduler", "kai", "kai-scheduler", "k1", "v1", false),
		rel("nvsentinel", "nvsentinel", "nvsentinel", "nvsentinel", "s1", "v1", false),
	}}
	to := &plan.Document{Releases: []plan.Release{
		rel("cert-manager", "cert-manager", "cert-manager", "cert-manager", "c1", "v1", true),
		rel("gpu-operator", "gpu-operator", "gpu-operator", "gpu-operator", "g2", "v1", true),
		rel("nfd", "nfd", "nfd", "node-feature-discovery", "n1", "v2", false),
		rel("kai-scheduler", "kai-scheduler", "kai", "kai-scheduler", "k2", "v1", false),
		rel("nvsentinel", "nvsentinel", "nvsentinel", "nvsentinel", "s1", "v1", false),
	}}
	upgrade := func(id string) v1alpha1.RolloutStep {
		return v1alpha1.RolloutStep{Release: id, Operation: v1alpha1.OperationUpgrade}
	}
	report := &aicrjob.UpgradeReport{Components: []aicrjob.ComponentChange{
		{Component: "gpu-operator", Change: "version", Verdict: "safe"},
		{Component: "kai-scheduler", Change: "version", Verdict: "safe"},
	}}

	steps := []v1alpha1.RolloutStep{upgrade("cert-manager"), upgrade("nfd"), upgrade("kai-scheduler")}
	approval, err := assessSteps(steps, from, to, report)
	if err != nil || !approval {
		t.Fatalf("assessSteps() = %v, %v; a values change needs approval", approval, err)
	}
	if steps[0].Assessment != v1alpha1.AssessmentNotApplicable || steps[1].Assessment != v1alpha1.AssessmentUnknown ||
		steps[2].Assessment != v1alpha1.AssessmentSafe || steps[2].CRDChange {

		t.Fatalf("steps = %+v", steps)
	}

	// Safe, unchanged and annotation-only steps are automatic.
	if approval, err = assessSteps([]v1alpha1.RolloutStep{upgrade("cert-manager"), upgrade("kai-scheduler")}, from, to, report); err != nil || approval {
		t.Errorf("safe transition: approval=%v, %v", approval, err)
	}
	// A safe chart change of a CRD owner needs approval.
	steps = []v1alpha1.RolloutStep{upgrade("gpu-operator")}
	if approval, _ = assessSteps(steps, from, to, report); !approval || !steps[0].CRDChange || steps[0].Assessment != v1alpha1.AssessmentSafe {
		t.Errorf("CRD owner: approval=%v, %+v", approval, steps[0])
	}
	// So does a safe chart change that stops owning the CRDs.
	dropped := &plan.Document{Releases: []plan.Release{rel("gpu-operator", "gpu-operator", "gpu-operator", "gpu-operator", "g2", "v1", false)}}
	steps = []v1alpha1.RolloutStep{upgrade("gpu-operator")}
	if approval, _ = assessSteps(steps, from, dropped, report); !approval || !steps[0].CRDChange || steps[0].Assessment != v1alpha1.AssessmentSafe {
		t.Errorf("CRDs dropped: approval=%v, %+v", approval, steps[0])
	}
	// No verdict for a changed chart is unknown.
	steps = []v1alpha1.RolloutStep{upgrade("kai-scheduler")}
	if approval, _ = assessSteps(steps, from, to, nil); !approval || steps[0].Assessment != v1alpha1.AssessmentUnknown {
		t.Errorf("no report: approval=%v, %+v", approval, steps[0])
	}
	for name, step := range map[string]v1alpha1.RolloutStep{
		"install": {Release: "x", Operation: v1alpha1.OperationInstall},
		"remove":  {Release: "x", Operation: v1alpha1.OperationRemove, UID: "u"},
	} {
		if approval, _ = assessSteps([]v1alpha1.RolloutStep{step}, from, to, report); !approval {
			t.Errorf("%s does not need approval", name)
		}
	}
	if approval, _ = assessSteps([]v1alpha1.RolloutStep{{Release: "x", Operation: v1alpha1.OperationVerify}}, from, to, report); approval {
		t.Error("a Verify step needs approval")
	}

	// A manual record's steps after the apply are recorded on its step, for
	// the approver to acknowledge once the release is ready.
	record := func(verdict string, ids ...string) *aicrjob.UpgradeReport {
		c := aicrjob.ComponentChange{Component: "kai-scheduler", Change: "version", Verdict: verdict}
		for _, id := range ids {
			c.Steps = append(c.Steps, aicrjob.UpgradeStep{ID: id, Description: id})
		}
		return &aicrjob.UpgradeReport{Components: []aicrjob.ComponentChange{c}}
	}
	for name, tc := range map[string]struct {
		report *aicrjob.UpgradeReport
		want   []string
	}{
		"steps on both sides": {record("manual", "before", "apply", "reset-breaker", "verify"), []string{"reset-breaker", "verify"}},
		"steps before only":   {record("manual", "before", "apply"), nil},
		"no apply step":       {record("manual", "before", "verify"), []string{"before", "verify"}},
		"a safe verdict":      {record("safe", "apply", "verify"), nil},
	} {
		steps = []v1alpha1.RolloutStep{upgrade("kai-scheduler")}
		if _, err = assessSteps(steps, from, to, tc.report); err != nil || !slices.Equal(steps[0].PostApplySteps, tc.want) {
			t.Errorf("%s: postApplySteps %v, want %v (%v)", name, steps[0].PostApplySteps, tc.want, err)
		}
	}

	blocked := &aicrjob.UpgradeReport{Components: []aicrjob.ComponentChange{{Component: "kai-scheduler", Change: "version", Verdict: "blocked"}}}
	if _, err = assessSteps([]v1alpha1.RolloutStep{upgrade("kai-scheduler")}, from, to, blocked); operrors.ReasonOf(err) != ReasonTransitionBlocked {
		t.Errorf("blocked verdict: %v", err)
	}
	// A replacement surfaces as a removal and an install, yet its record's
	// blocked verdict still blocks the transition.
	replaced := &aicrjob.UpgradeReport{Components: []aicrjob.ComponentChange{{Component: "kai-scheduler", Change: "replaced", Verdict: "blocked"}}}
	steps = []v1alpha1.RolloutStep{{Release: "x", Operation: v1alpha1.OperationInstall}, {Release: "y", Operation: v1alpha1.OperationRemove, UID: "u"}}
	if _, err = assessSteps(steps, from, to, replaced); operrors.ReasonOf(err) != ReasonTransitionBlocked {
		t.Errorf("blocked replacement: %v", err)
	}
	moved := &plan.Document{Releases: []plan.Release{rel("nfd", "nfd", "other", "node-feature-discovery", "n1", "v1", false)}}
	_, err = assessSteps([]v1alpha1.RolloutStep{upgrade("nfd")}, from, moved, report)
	if operrors.ReasonOf(err) != ReasonTransitionBlocked || !strings.Contains(err.Error(), "nfd moves from nfd/node-feature-discovery to other/node-feature-discovery") {
		t.Errorf("namespace change: %v", err)
	}
}

// AICR v1.2.0's nfd record (0.19.0 to 0.20.1) names its deployer step
// sync-nfd, not apply, so the operator cannot tell which steps follow the
// apply: the upgrade needs approval, and every step waits to be acknowledged
// after the apply.
func TestAssessStepsV120NFDRecord(t *testing.T) {
	t.Parallel()
	nfd := func(chart string) *plan.Document {
		return &plan.Document{Releases: []plan.Release{{ID: "nfd", Component: "nfd", TargetNamespace: "node-feature-discovery",
			Chart:  plan.Chart{Repository: "oci://r/charts/node-feature-discovery", Digest: plan.DigestOf([]byte(chart))},
			Values: plan.DigestedRef{Digest: plan.DigestOf([]byte("v1"))}}}}
	}
	for _, lane := range []string{"eks", "gke"} {
		t.Run(lane, func(t *testing.T) {
			t.Parallel()
			report, err := aicrjob.ParseUpgradeReport(fixture(t, "..", "aicrjob", "testdata", "v1.2.0", "upgrade-check-v1.1.2-to-v1.2.0-"+lane+".json"), "argocd")
			if err != nil {
				t.Fatal(err)
			}
			steps := []v1alpha1.RolloutStep{{Release: "nfd", Operation: v1alpha1.OperationUpgrade}}
			approval, err := assessSteps(steps, nfd("0.19.0"), nfd("0.20.1"), report)
			want := []string{"widen-nrt-rbac", "sync-nfd", "narrow-nrt-rbac"}
			if err != nil || !approval || steps[0].Assessment != v1alpha1.AssessmentManual || !slices.Equal(steps[0].PostApplySteps, want) {
				t.Fatalf("assessSteps() = %v, %v; step %+v", approval, err, steps[0])
			}
		})
	}
}

// AICR v1.3.0's kube-prometheus-stack record (84.4.0 to 84.5.0) names no
// apply step, so every step waits to be acknowledged after the apply.
// nvsentinel's record (1.28.0 to 1.31.0) ends with its apply step, so
// nothing waits after it.
func TestAssessStepsV130Records(t *testing.T) {
	t.Parallel()
	doc := func(component, namespace, chart string) *plan.Document {
		return &plan.Document{Releases: []plan.Release{{ID: component, Component: component, TargetNamespace: namespace,
			Chart:  plan.Chart{Repository: "oci://r/charts/" + component, Digest: plan.DigestOf([]byte(chart))},
			Values: plan.DigestedRef{Digest: plan.DigestOf([]byte("v1"))}}}}
	}
	for _, lane := range []string{"eks", "gke"} {
		report, err := aicrjob.ParseUpgradeReport(fixture(t, "..", "aicrjob", "testdata", "v1.3.0", "upgrade-check-v1.2.0-to-v1.3.0-"+lane+".json"), "argocd")
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			component, namespace, from, to string
			want                           []string
		}{
			{"kube-prometheus-stack", "monitoring", "84.4.0", "84.5.0", []string{"export", "upgrade", "clean-up"}},
			{"nvsentinel", "nvsentinel", "v1.28.0", "v1.31.0", nil},
		} {
			t.Run(lane+"/"+tc.component, func(t *testing.T) {
				t.Parallel()
				steps := []v1alpha1.RolloutStep{{Release: tc.component, Operation: v1alpha1.OperationUpgrade}}
				approval, err := assessSteps(steps, doc(tc.component, tc.namespace, tc.from), doc(tc.component, tc.namespace, tc.to), report)
				if err != nil || !approval || steps[0].Assessment != v1alpha1.AssessmentManual || !slices.Equal(steps[0].PostApplySteps, tc.want) {
					t.Fatalf("assessSteps() = %v, %v; step %+v", approval, err, steps[0])
				}
			})
		}
	}
}

// AICR v1.4.0 blocks the lane's move from v1.3.0: kai-scheduler (v0.16.9 to
// v0.18.8) crosses three recorded boundaries and kubeflow-trainer's record
// (2.2.0 to 2.4.0) is blocked, so the transition stops with no rollout. The
// manual records alone would not stop it: aws-ebs-csi-driver's, on EKS only,
// holds verify-taint after its apply step, and nvsentinel's ends with its own
// apply step, so it holds nothing.
func TestAssessStepsV140Records(t *testing.T) {
	t.Parallel()
	rel := func(component, namespace, chart string) plan.Release {
		return plan.Release{ID: component, Component: component, TargetNamespace: namespace,
			Chart:  plan.Chart{Repository: "oci://r/charts/" + component, Digest: plan.DigestOf([]byte(chart))},
			Values: plan.DigestedRef{Digest: plan.DigestOf([]byte("v1"))}}
	}
	doc := func(rels ...plan.Release) *plan.Document { return &plan.Document{Releases: rels} }
	upgrades := func(ids ...string) []v1alpha1.RolloutStep {
		steps := make([]v1alpha1.RolloutStep, 0, len(ids))
		for _, id := range ids {
			steps = append(steps, v1alpha1.RolloutStep{Release: id, Operation: v1alpha1.OperationUpgrade})
		}
		return steps
	}
	for _, lane := range []string{"eks", "gke"} {
		report, err := aicrjob.ParseUpgradeReport(fixture(t, "..", "aicrjob", "testdata", "v1.4.0", "upgrade-check-v1.3.0-to-v1.4.0-"+lane+".json"), "argocd")
		if err != nil {
			t.Fatal(err)
		}
		t.Run(lane+"/blocked", func(t *testing.T) {
			t.Parallel()
			from := doc(rel("kai-scheduler", "kai-scheduler", "v0.16.9"), rel("kubeflow-trainer", "kubeflow", "2.2.0"))
			to := doc(rel("kai-scheduler", "kai-scheduler", "v0.18.8"), rel("kubeflow-trainer", "kubeflow", "2.4.0"))
			_, err := assessSteps(upgrades("kai-scheduler", "kubeflow-trainer"), from, to, report)
			named := err != nil && strings.Contains(err.Error(), "kai-scheduler is blocked") && strings.Contains(err.Error(), "kubeflow-trainer is blocked")
			if operrors.ReasonOf(err) != ReasonTransitionBlocked || !named {
				t.Fatalf("assessSteps() = %v, want TransitionBlocked naming kai-scheduler and kubeflow-trainer", err)
			}
		})
		manual := []struct {
			component, namespace, from, to string
			want                           []string
		}{
			{"nvsentinel", "nvsentinel", "v1.31.0", "v1.32.0", nil},
		}
		if lane == "eks" {
			manual = append(manual, struct {
				component, namespace, from, to string
				want                           []string
			}{"aws-ebs-csi-driver", "kube-system", "2.59.0", "2.68.1", []string{"verify-taint"}})
		}
		for _, tc := range manual {
			t.Run(lane+"/"+tc.component, func(t *testing.T) {
				t.Parallel()
				steps := upgrades(tc.component)
				approval, err := assessSteps(steps, doc(rel(tc.component, tc.namespace, tc.from)), doc(rel(tc.component, tc.namespace, tc.to)), report)
				if err != nil || !approval || steps[0].Assessment != v1alpha1.AssessmentManual || !slices.Equal(steps[0].PostApplySteps, tc.want) {
					t.Fatalf("assessSteps() = %v, %v; step %+v", approval, err, steps[0])
				}
			})
		}
	}
}

// A recipe change runs AICR's upgrade-check before the rollout exists; the
// report is kept, referenced from the rollout, and decides approval. A
// blocked verdict stalls without a rollout.
func TestRolloutAssessesRecipeChange(t *testing.T) {
	ctx := testContext(t)
	rt := freshRuntime(t, ctx, func(rt *v1alpha1.ClusterRuntime) {
		rt.Spec.Rollout.StabilizationWindow = &metav1.Duration{Duration: time.Millisecond}
	})
	gpu := func(chart string) releaseWithValues {
		r := testRelease("gpu-operator", plan.PhasePrimary, "", `{}`)
		r.Chart.Digest, r.OwnsCRDs = plan.DigestOf([]byte(chart)), true
		return r
	}
	active := putResolved(t, ctx, rt, map[string]string{"service": "eks", "version": "1"}, gpu("g1"))
	target := putResolved(t, ctx, rt, map[string]string{"service": "eks", "version": "2"}, gpu("g2"))
	succeedTo(t, ctx, rt, active)
	resolved(t, ctx, target)
	engine := newEngine()
	engine.inventory = []argocd.InventoryItem{{ReleaseID: "gpu-operator", UID: "u-g", PlanDigest: active}}
	r, clk := newRollout(t, engine, true)
	clk.now = time.Now().Add(2 * time.Second)

	reconcileRollout(t, ctx, r)
	jobs := liveJobs(t, ctx, "assessment")
	if len(jobs) != 1 || len(rollouts(t, ctx)) != 1 {
		t.Fatalf("assessment Jobs = %d, rollouts = %d; want one assessment and no new rollout", len(jobs), len(rollouts(t, ctx)))
	}
	if c := cond(getRuntime(t, ctx), v1alpha1.ConditionReconciling); c.Reason != ReasonAssessing {
		t.Fatalf("Reconciling = %+v", c)
	}
	report := `{"deployer":"argocd","objectNamesCompared":false,"components":[` +
		`{"component":"gpu-operator","change":"version","from":"v25.10.1","to":"v26.7.1","verdict":"safe","breaking":false,"downgrade":false,"failsRun":false}],` +
		`"summary":{"components":1,"failing":0}}`
	succeed(t, ctx, &jobs[0], []byte(report))
	reconcileRollout(t, ctx, r)
	var ro *v1alpha1.RuntimeRollout
	for _, x := range rollouts(t, ctx) {
		if x.Spec.ToPlanDigest == target {
			ro = x.DeepCopy()
		}
	}
	if ro == nil || ro.Spec.AssessmentRef == nil || ro.Spec.Steps[0].Assessment != v1alpha1.AssessmentSafe || !ro.Spec.Steps[0].CRDChange ||
		!ro.Spec.ApprovalRequired {

		t.Fatalf("rollout = %+v", ro)
	}
	if len(liveJobs(t, ctx, "assessment")) != 0 {
		t.Error("the assessment Job outlived its stored report")
	}

	// The same transition, assessed blocked, stalls.
	rt = freshRuntime(t, ctx, func(rt *v1alpha1.ClusterRuntime) {
		rt.Spec.Rollout.StabilizationWindow = &metav1.Duration{Duration: time.Millisecond}
	})
	active = putResolved(t, ctx, rt, map[string]string{"service": "eks", "version": "1"}, gpu("g1"))
	target = putResolved(t, ctx, rt, map[string]string{"service": "eks", "version": "2"}, gpu("g2"))
	succeedTo(t, ctx, rt, active)
	resolved(t, ctx, target)
	engine.inventory = []argocd.InventoryItem{{ReleaseID: "gpu-operator", UID: "u-g", PlanDigest: active}}
	reconcileRollout(t, ctx, r)
	job := liveJobs(t, ctx, "assessment")[0]
	succeed(t, ctx, &job, []byte(strings.Replace(report, `"safe"`, `"blocked"`, 1)))
	reconcileRollout(t, ctx, r)
	if c := cond(getRuntime(t, ctx), v1alpha1.ConditionStalled); c.Reason != ReasonTransitionBlocked {
		t.Fatalf("Stalled = %+v", c)
	}
	for _, x := range rollouts(t, ctx) {
		if x.Spec.ToPlanDigest == target {
			t.Fatal("a blocked transition got a rollout")
		}
	}
}

// A blocked transition has no rollout to reference its assessment report,
// yet retention keeps the report: the transition stays blocked and is not
// assessed again once the grace period for unreferenced content passes.
func TestBlockedTransitionKeepsItsReport(t *testing.T) {
	ctx := testContext(t)
	rt := freshRuntime(t, ctx, stabilized)
	gpu := func(chart string) releaseWithValues {
		r := testRelease("gpu-operator", plan.PhasePrimary, "", `{}`)
		r.Chart.Digest = plan.DigestOf([]byte(chart))
		return r
	}
	active := putResolved(t, ctx, rt, map[string]string{"service": "eks", "version": "1"}, gpu("g1"))
	target := putResolved(t, ctx, rt, map[string]string{"service": "eks", "version": "2"}, gpu("g2"))
	succeedTo(t, ctx, rt, active)
	resolved(t, ctx, target)
	engine := newEngine()
	engine.ensured["gpu-operator"] = active
	engine.inventory = []argocd.InventoryItem{{ReleaseID: "gpu-operator", UID: "u-g", PlanDigest: active}}
	r, clk := newRollout(t, engine, true)
	clk.now = time.Now().Add(2 * time.Second)
	reconcileRollout(t, ctx, r)
	job := liveJobs(t, ctx, "assessment")[0]
	succeed(t, ctx, &job, []byte(`{"deployer":"argocd","objectNamesCompared":false,"components":[`+
		`{"component":"gpu-operator","change":"version","from":"v25.10.1","to":"v26.7.1","verdict":"blocked","breaking":false,"downgrade":false,"failsRun":false}],`+
		`"summary":{"components":1,"failing":0}}`))
	reconcileRollout(t, ctx, r)
	if c := cond(getRuntime(t, ctx), v1alpha1.ConditionStalled); c.Reason != ReasonTransitionBlocked {
		t.Fatalf("Stalled = %+v", c)
	}

	clk.now = clk.now.Add(2 * time.Hour)
	for range 2 {
		reconcileRollout(t, ctx, r)
	}
	reports := &corev1.ConfigMapList{}
	if err := k8s.List(ctx, reports, client.InNamespace(operatorNS), client.MatchingLabels{v1alpha1.LabelRole: v1alpha1.RoleAssessment}); err != nil {
		t.Fatal(err)
	}
	if len(reports.Items) != 1 || len(liveJobs(t, ctx, "assessment")) != 0 {
		t.Fatalf("%d assessment reports, %d assessment Jobs; want the report kept and no new run", len(reports.Items), len(liveJobs(t, ctx, "assessment")))
	}
	if c := cond(getRuntime(t, ctx), v1alpha1.ConditionStalled); c.Reason != ReasonTransitionBlocked {
		t.Fatalf("Stalled = %+v", c)
	}
}

// A failed rollout to a plan on another recipe
// left its release there, and the target is the active plan again.
// upgrade-check runs from the recipe of the plan the release is on, and its
// verdict on the downgrade decides approval; nothing is written before it.
func TestConvergenceAssessesFromTheLivePlansRecipe(t *testing.T) {
	ctx := testContext(t)
	rt := freshRuntime(t, ctx, stabilized)
	gpu := func(chart string) releaseWithValues {
		r := testRelease("gpu-operator", plan.PhasePrimary, "", `{}`)
		r.Chart.Digest, r.OwnsCRDs = plan.DigestOf([]byte(chart)), true
		return r
	}
	active := putResolved(t, ctx, rt, map[string]string{"service": "eks", "version": "1"}, gpu("g1"))
	failed := putResolved(t, ctx, rt, map[string]string{"service": "eks", "version": "2"}, gpu("g2"))
	succeedTo(t, ctx, rt, active)
	resolved(t, ctx, active)
	engine := newEngine()
	engine.ensured["gpu-operator"] = failed
	engine.inventory = []argocd.InventoryItem{{ReleaseID: "gpu-operator", UID: "u-g", PlanDigest: failed}}
	r, clk := newRollout(t, engine, false)
	clk.now = time.Now().Add(2 * time.Second)

	reconcileRollout(t, ctx, r)
	jobs := liveJobs(t, ctx, "assessment")
	if len(jobs) != 1 {
		t.Fatalf("%d assessment Jobs; want one from the failed plan's recipe", len(jobs))
	}
	from := &corev1.ConfigMap{}
	name := aicrjob.InputName(aicrjob.StageAssessment, jobs[0].Labels[v1alpha1.LabelRunID], aicrjob.InputFrom)
	if err := k8s.Get(ctx, client.ObjectKey{Namespace: jobs[0].Namespace, Name: name}, from); err != nil {
		t.Fatal(err)
	}
	var fromRecipe string
	for _, data := range from.Data {
		fromRecipe += data
	}
	if !strings.Contains(fromRecipe, `"version":"2"`) {
		t.Fatalf("assessment from recipe %s; want the failed plan's (version 2)", fromRecipe)
	}
	report := `{"deployer":"argocd","objectNamesCompared":false,"components":[` +
		`{"component":"gpu-operator","change":"version","from":"v26.7.2","to":"v26.7.1","verdict":"unknown","breaking":false,"downgrade":true,"failsRun":false}],` +
		`"summary":{"components":1,"failing":0}}`
	succeed(t, ctx, &jobs[0], []byte(report))
	reconcileRollout(t, ctx, r)
	var converge *v1alpha1.RuntimeRollout
	for _, x := range rollouts(t, ctx) {
		if x.Spec.ToPlanDigest == active && x.Spec.FromPlanDigest == active {
			converge = x.DeepCopy()
		}
	}
	if converge == nil || converge.Spec.AssessmentRef == nil || converge.Spec.Steps[0].Assessment != v1alpha1.AssessmentUnknown ||
		!converge.Spec.Steps[0].CRDChange || !converge.Spec.ApprovalRequired || len(engine.order) != 0 {

		t.Fatalf("convergence = %+v, writes %v", converge, engine.order)
	}
}

// A permanent assessment failure stalls the transition with AICR's exit
// category, before any rollout or engine write; a transient one waits.
func TestRolloutAssessmentFailures(t *testing.T) {
	ctx := testContext(t)
	for exit, want := range map[int32]string{aicrjob.ExitInvalidInput: "AICRInvalidRequest", aicrjob.ExitUnavailable: ReasonAssessing} {
		rt := freshRuntime(t, ctx, func(rt *v1alpha1.ClusterRuntime) {
			rt.Spec.Rollout.StabilizationWindow = &metav1.Duration{Duration: time.Millisecond}
		})
		active := putResolved(t, ctx, rt, map[string]string{"service": "eks", "version": "1"}, testRelease("gpu-operator", plan.PhasePrimary, "", `{"a":1}`))
		target := putResolved(t, ctx, rt, map[string]string{"service": "eks", "version": "2"}, testRelease("gpu-operator", plan.PhasePrimary, "", `{"a":2}`))
		succeedTo(t, ctx, rt, active)
		resolved(t, ctx, target)
		engine := newEngine()
		engine.inventory = []argocd.InventoryItem{{ReleaseID: "gpu-operator", UID: "u-g", PlanDigest: active}}
		r, clk := newRollout(t, engine, true)
		clk.now = time.Now().Add(2 * time.Second)
		reconcileRollout(t, ctx, r)
		job := liveJobs(t, ctx, "assessment")[0]
		fail(t, ctx, &job, exit)
		reconcileRollout(t, ctx, r)
		got := getRuntime(t, ctx)
		reason := cond(got, v1alpha1.ConditionStalled).Reason
		if want == ReasonAssessing {
			reconciling := cond(got, v1alpha1.ConditionReconciling)
			reason = reconciling.Reason
			if !strings.Contains(reconciling.Message, "retrying after a transient failure") {
				t.Errorf("assessment exiting %d: Reconciling message %q does not report the retry", exit, reconciling.Message)
			}
		}
		if reason != want || len(engine.order) != 0 {
			t.Fatalf("assessment exiting %d: reason %q, engine writes %v", exit, reason, engine.order)
		}
		for _, x := range rollouts(t, ctx) {
			if x.Spec.ToPlanDigest == target {
				t.Fatalf("assessment exiting %d: a rollout started", exit)
			}
		}
	}
}

// An assessment that was waiting to be retried and whose next run is then
// refused for good stalls the runtime; the Reconciling condition, no longer
// True, drops the retry it was reporting.
func TestAssessmentRetryThatCannotStart(t *testing.T) {
	ctx := testContext(t)
	rt := freshRuntime(t, ctx, func(rt *v1alpha1.ClusterRuntime) {
		rt.Spec.Rollout.StabilizationWindow = &metav1.Duration{Duration: time.Millisecond}
	})
	active := putResolved(t, ctx, rt, map[string]string{"service": "eks", "version": "1"}, testRelease("gpu-operator", plan.PhasePrimary, "", `{"a":1}`))
	target := putResolved(t, ctx, rt, map[string]string{"service": "eks", "version": "2"}, testRelease("gpu-operator", plan.PhasePrimary, "", `{"a":2}`))
	succeedTo(t, ctx, rt, active)
	resolved(t, ctx, target)
	engine := newEngine()
	engine.inventory = []argocd.InventoryItem{{ReleaseID: "gpu-operator", UID: "u-g", PlanDigest: active}}
	r, clk := newRollout(t, engine, true)
	clk.now = time.Now().Add(2 * time.Second)
	reconcileRollout(t, ctx, r)
	job := liveJobs(t, ctx, string(aicrjob.StageAssessment))[0]
	clk.now = time.Now()
	fail(t, ctx, &job, aicrjob.ExitUnavailable)
	reconcileRollout(t, ctx, r)
	if c := cond(getRuntime(t, ctx), v1alpha1.ConditionReconciling); c.Reason != ReasonAssessing || !strings.HasPrefix(c.Message, retryingNote) {
		t.Fatalf("Reconciling while the assessment waits to retry = %+v", c)
	}

	base, err := client.NewWithWatch(restConfig, client.Options{Scheme: k8s.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	r.Client = interceptor.NewClient(base, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, isJob := obj.(*batchv1.Job); isJob {
				return apierrors.NewForbidden(batchv1.Resource("jobs"), obj.GetName(), errors.New("exceeded quota"))
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	clk.now = time.Now().Add(defaults.StageRetryMaxBackoff + time.Minute)
	reconcileRollout(t, ctx, r)
	got := getRuntime(t, ctx)
	stalled, reconciling := cond(got, v1alpha1.ConditionStalled), cond(got, v1alpha1.ConditionReconciling)
	if stalled.Status != metav1.ConditionTrue || !strings.Contains(stalled.Message, "exceeded quota") ||
		reconciling.Status != metav1.ConditionFalse || reconciling.Message != "" {

		t.Fatalf("Stalled %+v, Reconciling %+v; want stalled on the refused Job and no Reconciling message", stalled, reconciling)
	}
}

// An assessment that stalls while its pod was not running reports the stall
// alone: the Reconciling condition, no longer True, carries no message about
// what the run was waiting on.
func TestAssessmentThatStallsDropsWhatItWaitedOn(t *testing.T) {
	const unschedulable = "0/9 nodes are available: 9 node(s) had untolerated taint {CriticalAddonsOnly: }"
	ctx := testContext(t)
	rt := freshRuntime(t, ctx, func(rt *v1alpha1.ClusterRuntime) {
		rt.Spec.Rollout.StabilizationWindow = &metav1.Duration{Duration: time.Millisecond}
	})
	active := putResolved(t, ctx, rt, map[string]string{"service": "eks", "version": "1"}, testRelease("gpu-operator", plan.PhasePrimary, "", `{"a":1}`))
	target := putResolved(t, ctx, rt, map[string]string{"service": "eks", "version": "2"}, testRelease("gpu-operator", plan.PhasePrimary, "", `{"a":2}`))
	succeedTo(t, ctx, rt, active)
	resolved(t, ctx, target)
	engine := newEngine()
	engine.inventory = []argocd.InventoryItem{{ReleaseID: "gpu-operator", UID: "u-g", PlanDigest: active}}
	r, clk := newRollout(t, engine, true)
	clk.now = time.Now().Add(2 * time.Second)
	reconcileRollout(t, ctx, r)
	job := liveJobs(t, ctx, string(aicrjob.StageAssessment))[0]
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-pod", Namespace: job.Namespace,
			Labels: map[string]string{"batch.kubernetes.io/job-name": job.Name}},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "aicr", Image: aicrImage}}},
	}
	if err := k8s.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Phase = corev1.PodPending
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable", Message: unschedulable}}
	if err := k8s.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	reconcileRollout(t, ctx, r)
	if c := cond(getRuntime(t, ctx), v1alpha1.ConditionReconciling); c.Reason != ReasonAssessing || !strings.Contains(c.Message, unschedulable) {
		t.Fatalf("Reconciling while the assessment's pod is not running = %+v", c)
	}

	// The reason is recorded on the Job when it changes; that write is now
	// refused for good.
	if err := k8s.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
		t.Fatal(err)
	}
	const pulling = "ImagePullBackOff: back-off pulling the AICR image"
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable", Message: pulling}}
	if err := k8s.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	base, err := client.NewWithWatch(restConfig, client.Options{Scheme: k8s.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	r.Client = interceptor.NewClient(base, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, isJob := obj.(*batchv1.Job); isJob {
				return apierrors.NewForbidden(batchv1.Resource("jobs"), obj.GetName(), errors.New("denied by policy"))
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	reconcileRollout(t, ctx, r)
	got := getRuntime(t, ctx)
	stalled, reconciling := cond(got, v1alpha1.ConditionStalled), cond(got, v1alpha1.ConditionReconciling)
	if stalled.Status != metav1.ConditionTrue || !strings.Contains(stalled.Message, "denied by policy") ||
		reconciling.Status != metav1.ConditionFalse || reconciling.Message != "" {

		t.Fatalf("Stalled %+v, Reconciling %+v; want the stall and no Reconciling message", stalled, reconciling)
	}
}

// A manual record with steps after the apply pauses the rollout once that
// release is ready: the plan is not active until the approver acknowledges
// those steps, and then the rollout finishes.
func TestManualPostApplyStepsAwaitAcknowledgement(t *testing.T) {
	ctx := testContext(t)
	rt := freshRuntime(t, ctx, func(rt *v1alpha1.ClusterRuntime) {
		rt.Spec.Rollout.StabilizationWindow = &metav1.Duration{Duration: time.Millisecond}
	})
	sentinel := func(chart string) releaseWithValues {
		r := testRelease("nvsentinel", plan.PhasePrimary, "", `{}`)
		r.Chart.Digest = plan.DigestOf([]byte(chart))
		return r
	}
	active := putResolved(t, ctx, rt, map[string]string{"service": "gke", "version": "1"}, sentinel("s1"))
	target := putResolved(t, ctx, rt, map[string]string{"service": "gke", "version": "2"}, sentinel("s2"))
	succeedTo(t, ctx, rt, active)
	resolved(t, ctx, target)
	engine := newEngine()
	engine.ensured["nvsentinel"] = active
	engine.inventory = []argocd.InventoryItem{{ReleaseID: "nvsentinel", UID: "u-s", PlanDigest: active}}
	r, clk := newRollout(t, engine, false)
	clk.now = time.Now().Add(2 * time.Second)

	reconcileRollout(t, ctx, r)
	job := liveJobs(t, ctx, "assessment")[0]
	succeed(t, ctx, &job, []byte(`{"deployer":"argocd","objectNamesCompared":false,"components":[`+
		`{"component":"nvsentinel","change":"version","from":"v1.25.0","to":"v1.28.0","verdict":"manual","breaking":false,"downgrade":false,"failsRun":false,`+
		`"steps":[{"id":"before","description":"no GPUReset in progress"},{"id":"apply","description":"sync"},`+
		`{"id":"reset-breaker","description":"reset a tripped circuit breaker"},{"id":"verify","description":"check the CRD"}]}],`+
		`"summary":{"components":1,"failing":0}}`))
	reconcileRollout(t, ctx, r)
	ro := onlyRollout(t, ctx, target)
	if got := ro.Spec.Steps[0].PostApplySteps; !slices.Equal(got, []string{"reset-breaker", "verify"}) || !ro.Spec.ApprovalRequired {
		t.Fatalf("rollout steps = %+v", ro.Spec.Steps)
	}
	approve(t, ctx, ro.Name, clk.now.Add(time.Hour))
	for range 3 {
		reconcileRollout(t, ctx, r)
	}
	ro = onlyRollout(t, ctx, target)
	got := getRuntime(t, ctx)
	stalled := cond(got, v1alpha1.ConditionStalled)
	if ro.Status.Phase != v1alpha1.PhaseAwaitingAcknowledgement ||
		!strings.Contains(ro.Status.Message, "acknowledge its post-apply steps: reset-breaker, verify") ||
		stalled.Reason != ReasonAwaitingAcknowledgement || got.Status.ActivePlanDigest != active {

		t.Fatalf("after the apply: rollout %+v, Stalled %+v, active %s", ro.Status, stalled, got.Status.ActivePlanDigest)
	}

	patch := client.MergeFrom(ro.DeepCopy())
	ro.Spec.Approval.Acknowledgements = []v1alpha1.Acknowledgement{{Release: "nvsentinel", AcknowledgedBy: "alice"}}
	if err := k8s.Patch(ctx, ro, patch); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		reconcileRollout(t, ctx, r)
	}
	if ro = onlyRollout(t, ctx, target); ro.Labels[v1alpha1.LabelOutcome] != string(v1alpha1.PhaseSucceeded) || getRuntime(t, ctx).Status.ActivePlanDigest != target {
		t.Fatalf("after the acknowledgement: %v %+v", ro.Labels, ro.Status)
	}
}

// A retry needs a fresh approval and keeps the post-apply steps nobody
// acknowledged: after a manual release is applied and the rollout is
// revoked while it awaits acknowledgement, the retry to the same target
// finds the release already at the target, yet still needs approval and
// still waits for the acknowledgement before the plan becomes active.
func TestRetriedManualRolloutKeepsItsAcknowledgementAndApproval(t *testing.T) {
	ctx := testContext(t)
	rt := freshRuntime(t, ctx, func(rt *v1alpha1.ClusterRuntime) {
		rt.Spec.Rollout.StabilizationWindow = &metav1.Duration{Duration: time.Millisecond}
	})
	sentinel := func(chart string) releaseWithValues {
		r := testRelease("nvsentinel", plan.PhasePrimary, "", `{}`)
		r.Chart.Digest = plan.DigestOf([]byte(chart))
		return r
	}
	active := putResolved(t, ctx, rt, map[string]string{"service": "gke", "version": "1"}, sentinel("s1"))
	target := putResolved(t, ctx, rt, map[string]string{"service": "gke", "version": "2"}, sentinel("s2"))
	succeedTo(t, ctx, rt, active)
	resolved(t, ctx, target)
	engine := newEngine()
	engine.ensured["nvsentinel"] = active
	engine.inventory = []argocd.InventoryItem{{ReleaseID: "nvsentinel", UID: "u-s", PlanDigest: active}}
	r, clk := newRollout(t, engine, false)
	clk.now = time.Now().Add(2 * time.Second)

	reconcileRollout(t, ctx, r)
	job := liveJobs(t, ctx, "assessment")[0]
	succeed(t, ctx, &job, []byte(`{"deployer":"argocd","objectNamesCompared":false,"components":[`+
		`{"component":"nvsentinel","change":"version","from":"v1.25.0","to":"v1.28.0","verdict":"manual","breaking":false,"downgrade":false,"failsRun":false,`+
		`"steps":[{"id":"before","description":"no GPUReset in progress"},{"id":"apply","description":"sync"},`+
		`{"id":"reset-breaker","description":"reset a tripped circuit breaker"},{"id":"verify","description":"check the CRD"}]}],`+
		`"summary":{"components":1,"failing":0}}`))
	reconcileRollout(t, ctx, r)
	first := onlyRollout(t, ctx, target)
	approve(t, ctx, first.Name, clk.now.Add(time.Hour))
	for range 3 {
		reconcileRollout(t, ctx, r)
	}
	if first = onlyRollout(t, ctx, target); first.Status.Phase != v1alpha1.PhaseAwaitingAcknowledgement {
		t.Fatalf("before the revocation: %+v", first.Status)
	}
	revoke(t, ctx, first.Name)
	reconcileRollout(t, ctx, r)
	if first = onlyRollout(t, ctx, target); first.Labels[v1alpha1.LabelOutcome] != string(v1alpha1.PhaseRevoked) {
		t.Fatalf("after the revocation: %v %+v", first.Labels, first.Status)
	}

	got := getRuntime(t, ctx)
	patch := client.MergeFrom(got.DeepCopy())
	got.Annotations = map[string]string{v1alpha1.AnnotationRetry: "after-revoke"}
	if err := k8s.Patch(ctx, got, patch); err != nil {
		t.Fatal(err)
	}
	reconcileRollout(t, ctx, r)
	reconcileRollout(t, ctx, r)
	var retried *v1alpha1.RuntimeRollout
	for _, x := range rolloutsTo(t, ctx, target) {
		if x.Annotations[v1alpha1.AnnotationRetry] == "after-revoke" {
			retried = &x
		}
	}
	if retried == nil || !retried.Spec.ApprovalRequired || retried.Status.Phase != v1alpha1.PhaseAwaitingApproval ||
		!slices.Equal(retried.Spec.Steps[0].PostApplySteps, []string{"reset-breaker", "verify"}) ||
		retried.Spec.Steps[0].Assessment != v1alpha1.AssessmentManual {

		t.Fatalf("retry rollout = %+v", retried)
	}

	approve(t, ctx, retried.Name, clk.now.Add(time.Hour))
	for range 3 {
		reconcileRollout(t, ctx, r)
	}
	ro := &v1alpha1.RuntimeRollout{}
	if err := k8s.Get(ctx, client.ObjectKey{Name: retried.Name}, ro); err != nil {
		t.Fatal(err)
	}
	if ro.Status.Phase != v1alpha1.PhaseAwaitingAcknowledgement || getRuntime(t, ctx).Status.ActivePlanDigest != active {
		t.Fatalf("the retry finished without the acknowledgement: %v %+v", ro.Labels, ro.Status)
	}
}

// An assessment belongs to the AICR that ran it: a transition assessed, or
// refused, by one AICR image is assessed again by another, since its
// verdicts come from that release's transition records.
func TestAssessmentIsRunAgainForAnotherAICRImage(t *testing.T) {
	ctx := testContext(t)
	rt := freshRuntime(t, ctx, func(rt *v1alpha1.ClusterRuntime) {
		rt.Spec.Rollout.StabilizationWindow = &metav1.Duration{Duration: time.Millisecond}
	})
	gpu := func(chart string) releaseWithValues {
		r := testRelease("gpu-operator", plan.PhasePrimary, "", `{}`)
		r.Chart.Digest = plan.DigestOf([]byte(chart))
		return r
	}
	active := putResolved(t, ctx, rt, map[string]string{"service": "gke", "version": "1"}, gpu("g1"))
	target := putResolved(t, ctx, rt, map[string]string{"service": "gke", "version": "2"}, gpu("g2"))
	succeedTo(t, ctx, rt, active)
	resolved(t, ctx, target)
	engine := newEngine()
	engine.inventory = []argocd.InventoryItem{{ReleaseID: "gpu-operator", UID: "u-g", PlanDigest: active}}
	r, clk := newRollout(t, engine, true)
	clk.now = time.Now().Add(2 * time.Second)

	reconcileRollout(t, ctx, r)
	first := liveJobs(t, ctx, "assessment")
	if len(first) != 1 {
		t.Fatalf("assessment Jobs = %d", len(first))
	}
	fail(t, ctx, &first[0], 2)
	reconcileRollout(t, ctx, r)
	if c := cond(getRuntime(t, ctx), v1alpha1.ConditionStalled); c.Status != metav1.ConditionTrue {
		t.Fatalf("a refused assessment: Stalled %+v", c)
	}

	r.Config.AICRImage = "ghcr.io/nvidia/aicr:v1.0.1@sha256:" + strings.Repeat("b", 64)
	reconcileRollout(t, ctx, r)
	again := slices.DeleteFunc(liveJobs(t, ctx, "assessment"), func(j batchv1.Job) bool { return j.Name == first[0].Name })
	if len(again) != 1 || again[0].Spec.Template.Spec.Containers[0].Image != r.Config.AICRImage {
		t.Fatalf("assessment Jobs for the new AICR image = %+v", again)
	}
}

// A manual record holding more steps than a rollout records stalls the
// transition with TransitionBlocked, naming the release, and creates no
// rollout for the API server to refuse and the controller to retry.
func TestOversizedHoldStallsTheTransition(t *testing.T) {
	ctx := testContext(t)
	rt := freshRuntime(t, ctx, stabilized)
	gpu := func(chart string) releaseWithValues {
		r := testRelease("gpu-operator", plan.PhasePrimary, "", `{}`)
		r.Chart.Digest = plan.DigestOf([]byte(chart))
		return r
	}
	active := putResolved(t, ctx, rt, map[string]string{"service": "eks", "version": "1"}, gpu("g1"))
	target := putResolved(t, ctx, rt, map[string]string{"service": "eks", "version": "2"}, gpu("g2"))
	succeedTo(t, ctx, rt, active)
	resolved(t, ctx, target)
	engine := newEngine()
	engine.ensured["gpu-operator"] = active
	engine.inventory = []argocd.InventoryItem{{ReleaseID: "gpu-operator", UID: "u-g", PlanDigest: active}}
	r, clk := newRollout(t, engine, true)
	clk.now = time.Now().Add(2 * time.Second)
	reconcileRollout(t, ctx, r)
	steps := `{"id":"apply","description":"apply"}`
	for _, id := range heldIDs(maxHeldSteps+1, 10) {
		steps += `,{"id":"` + id + `","description":"` + id + `"}`
	}
	job := liveJobs(t, ctx, "assessment")[0]
	succeed(t, ctx, &job, []byte(`{"deployer":"argocd","objectNamesCompared":false,"components":[`+
		`{"component":"gpu-operator","change":"version","from":"v25.10.1","to":"v26.7.1","verdict":"manual","breaking":true,"downgrade":false,"failsRun":false,`+
		`"steps":[`+steps+`]}],"summary":{"components":1,"failing":0}}`))
	for range 2 {
		reconcileRollout(t, ctx, r)
	}
	c := cond(getRuntime(t, ctx), v1alpha1.ConditionStalled)
	if c.Reason != ReasonTransitionBlocked || !strings.Contains(c.Message, fmt.Sprintf("gpu-operator holds %d steps", maxHeldSteps+1)) {
		t.Fatalf("Stalled = %+v", c)
	}
	for _, x := range rollouts(t, ctx) {
		if x.Spec.ToPlanDigest == target {
			t.Fatal("a transition whose hold a rollout cannot record got a rollout")
		}
	}
}

// A manual record that names no apply step holds all of its steps after the
// apply, and the stall says so instead of calling steps meant for before the
// upgrade post-apply steps.
func TestRecordWithoutApplyAwaitsAllItsSteps(t *testing.T) {
	for _, tc := range []struct {
		name       string
		reportGone bool
		want       string
	}{
		{"the report names the record", false,
			"release nfd is applied; its record names no apply step, so acknowledge all of its steps: widen-nrt-rbac, sync-nfd, narrow-nrt-rbac"},
		// Without the report the operator cannot tell which steps it holds.
		{"the report is gone", true,
			"release nfd is applied; acknowledge the steps its record holds: widen-nrt-rbac, sync-nfd, narrow-nrt-rbac"},
	} {
		t.Run(tc.name, func(t *testing.T) { recordWithoutApplyAwaits(t, tc.reportGone, tc.want) })
	}
}

func recordWithoutApplyAwaits(t *testing.T, reportGone bool, want string) {
	t.Helper()
	ctx := testContext(t)
	rt := freshRuntime(t, ctx, stabilized)
	nfd := func(chart string) releaseWithValues {
		r := testRelease("nfd", plan.PhasePrimary, "", `{}`)
		r.Chart.Digest = plan.DigestOf([]byte(chart))
		return r
	}
	active := putResolved(t, ctx, rt, map[string]string{"service": "gke", "version": "1"}, nfd("n1"))
	target := putResolved(t, ctx, rt, map[string]string{"service": "gke", "version": "2"}, nfd("n2"))
	succeedTo(t, ctx, rt, active)
	resolved(t, ctx, target)
	engine := newEngine()
	engine.ensured["nfd"] = active
	engine.inventory = []argocd.InventoryItem{{ReleaseID: "nfd", UID: "u-n", PlanDigest: active}}
	r, clk := newRollout(t, engine, false)
	clk.now = time.Now().Add(2 * time.Second)

	reconcileRollout(t, ctx, r)
	job := liveJobs(t, ctx, "assessment")[0]
	succeed(t, ctx, &job, []byte(`{"deployer":"argocd","objectNamesCompared":false,"components":[`+
		`{"component":"nfd","change":"version","from":"0.19.0","to":"0.20.1","verdict":"manual","breaking":true,"downgrade":false,"failsRun":false,`+
		`"steps":[{"id":"widen-nrt-rbac","description":"widen"},{"id":"sync-nfd","description":"sync"},{"id":"narrow-nrt-rbac","description":"narrow"}]}],`+
		`"summary":{"components":1,"failing":0}}`))
	reconcileRollout(t, ctx, r)
	approve(t, ctx, onlyRollout(t, ctx, target).Name, clk.now.Add(time.Hour))
	if reportGone {
		ref := onlyRollout(t, ctx, target).Spec.AssessmentRef
		gone := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: operatorNS, Name: ref.ConfigMap}}
		if err := k8s.Delete(ctx, gone); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		reconcileRollout(t, ctx, r)
	}
	ro := onlyRollout(t, ctx, target)
	stalled := cond(getRuntime(t, ctx), v1alpha1.ConditionStalled)
	if ro.Status.Phase != v1alpha1.PhaseAwaitingAcknowledgement || !strings.Contains(ro.Status.Message, want) ||
		stalled.Reason != ReasonAwaitingAcknowledgement || !strings.Contains(stalled.Message, want) {

		t.Fatalf("rollout %+v, Stalled %+v; want %q", ro.Status, stalled, want)
	}
}

// heldIDs returns n distinct step ids, each length characters long when
// length leaves room for the index.
func heldIDs(n, length int) []string {
	ids := make([]string, 0, n)
	for i := range n {
		ids = append(ids, fmt.Sprintf("s%0*d", length-1, i))
	}
	return ids
}

// A manual record's held steps must fit the RuntimeRollout CRD. Past either
// bound, the transition is blocked, naming the release, instead of creating
// a rollout the API server refuses and the controller retries.
func TestAssessStepsHeldStepLimits(t *testing.T) {
	t.Parallel()
	rel := func(chart string) plan.Release {
		return plan.Release{ID: "kai-scheduler", Component: "kai-scheduler", TargetNamespace: "kai",
			Chart: plan.Chart{Repository: "oci://r/charts/kai-scheduler", Digest: plan.DigestOf([]byte(chart))}}
	}
	from, to := &plan.Document{Releases: []plan.Release{rel("k1")}}, &plan.Document{Releases: []plan.Release{rel("k2")}}
	tests := []struct {
		name string
		held []string
		want string
	}{
		{"at both limits", heldIDs(maxHeldSteps, maxHeldStepIDLength), ""},
		{"one step too many", heldIDs(maxHeldSteps+1, 10), fmt.Sprintf("kai-scheduler holds %d steps", maxHeldSteps+1)},
		{"an id too long", heldIDs(1, maxHeldStepIDLength+1), fmt.Sprintf("is %d characters", maxHeldStepIDLength+1)},
		// Characters, not bytes, as the API server counts them.
		{"a multibyte id at the limit", []string{strings.Repeat("é", maxHeldStepIDLength)}, ""},
		{"a multibyte id too long", []string{strings.Repeat("é", maxHeldStepIDLength+1)}, fmt.Sprintf("is %d characters", maxHeldStepIDLength+1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := aicrjob.ComponentChange{Component: "kai-scheduler", Change: "version", Verdict: "manual",
				Steps: []aicrjob.UpgradeStep{{ID: "apply", Description: "apply"}}}
			for _, id := range tt.held {
				c.Steps = append(c.Steps, aicrjob.UpgradeStep{ID: id, Description: id})
			}
			steps := []v1alpha1.RolloutStep{{Release: "kai-scheduler", Operation: v1alpha1.OperationUpgrade}}
			_, err := assessSteps(steps, from, to, &aicrjob.UpgradeReport{Components: []aicrjob.ComponentChange{c}})
			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("assessSteps() = %v", err)
			case tt.want == "" && !slices.Equal(steps[0].PostApplySteps, tt.held):
				t.Fatalf("postApplySteps %v, want %v", steps[0].PostApplySteps, tt.held)
			case tt.want != "" && (operrors.ReasonOf(err) != ReasonTransitionBlocked || !strings.Contains(err.Error(), tt.want)):
				t.Fatalf("assessSteps() = %v, want %s naming %q", err, ReasonTransitionBlocked, tt.want)
			}
		})
	}
}

// A transition that is both blocked and holds more than a rollout records
// names the migration it needs: recording the steps would not make it
// startable.
func TestAssessStepsBlockedBeforeHold(t *testing.T) {
	t.Parallel()
	rel := func(id, chart string) plan.Release {
		return plan.Release{ID: id, Component: id, TargetNamespace: id,
			Chart: plan.Chart{Repository: "oci://r/charts/" + id, Digest: plan.DigestOf([]byte(chart))}}
	}
	from := &plan.Document{Releases: []plan.Release{rel("kai-scheduler", "k1"), rel("nfd", "n1")}}
	to := &plan.Document{Releases: []plan.Release{rel("kai-scheduler", "k2"), rel("nfd", "n2")}}
	held := aicrjob.ComponentChange{Component: "kai-scheduler", Change: "version", Verdict: "manual",
		Steps: []aicrjob.UpgradeStep{{ID: "apply", Description: "apply"}}}
	for _, id := range heldIDs(maxHeldSteps+1, 10) {
		held.Steps = append(held.Steps, aicrjob.UpgradeStep{ID: id, Description: id})
	}
	report := &aicrjob.UpgradeReport{Components: []aicrjob.ComponentChange{held,
		{Component: "nfd", Change: "version", Verdict: "blocked"}}}
	steps := []v1alpha1.RolloutStep{
		{Release: "kai-scheduler", Operation: v1alpha1.OperationUpgrade},
		{Release: "nfd", Operation: v1alpha1.OperationUpgrade},
	}
	_, err := assessSteps(steps, from, to, report)
	if operrors.ReasonOf(err) != ReasonTransitionBlocked || !strings.Contains(err.Error(), "needs a separately qualified migration") ||
		strings.Contains(err.Error(), "cannot record the steps") {

		t.Fatalf("assessSteps() = %v, want the blocked verdict's migration, not the hold", err)
	}
}

// maxHeldSteps and maxHeldStepIDLength are the RuntimeRollout CRD's own
// bounds on a step's postApplySteps: a rollout at both is stored, and one
// past either is refused.
func TestHeldStepLimitsMatchTheCRD(t *testing.T) {
	ctx := testContext(t)
	rt := freshRuntime(t, ctx, nil)
	create := func(name string, held []string) error {
		ro := &v1alpha1.RuntimeRollout{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{v1alpha1.LabelRuntime: rt.Name}},
			Spec: v1alpha1.RuntimeRolloutSpec{
				SchemaVersion: v1alpha1.RolloutSchemaVersion, RuntimeUID: string(rt.UID), ToPlanDigest: plan.DigestOf([]byte("to")),
				StartingInventoryDigest: plan.DigestOf([]byte("to")), Deadline: metav1.NewTime(time.Now().Add(time.Hour)),
				ActionTimeout: metav1.Duration{Duration: time.Minute},
				Steps: []v1alpha1.RolloutStep{{Release: "kai-scheduler", Operation: v1alpha1.OperationUpgrade,
					Assessment: v1alpha1.AssessmentManual, PostApplySteps: held}},
			},
		}
		return k8s.Create(ctx, ro)
	}
	if err := create("rollout-held-limits-1", heldIDs(maxHeldSteps, maxHeldStepIDLength)); err != nil {
		t.Fatalf("a rollout at both limits: %v", err)
	}
	if err := create("rollout-held-limits-4", []string{strings.Repeat("é", maxHeldStepIDLength)}); err != nil {
		t.Fatalf("a rollout holding an id of %d two-byte characters: %v", maxHeldStepIDLength, err)
	}
	for name, held := range map[string][]string{
		"rollout-held-limits-2": heldIDs(maxHeldSteps+1, 10),
		"rollout-held-limits-3": heldIDs(1, maxHeldStepIDLength+1),
	} {
		if err := create(name, held); !apierrors.IsInvalid(err) {
			t.Errorf("%s holding %d steps, the longest %d characters: %v, want the API server to refuse it",
				name, len(held), len(held[len(held)-1]), err)
		}
	}
}
