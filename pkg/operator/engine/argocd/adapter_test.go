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

package argocd

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	v1alpha1 "aicr.run/api/operator/v1alpha1"
	"aicr.run/pkg/operator/defaults"
	operrors "aicr.run/pkg/operator/errors"
	"aicr.run/pkg/operator/plan"
)

const (
	uid         = "0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"
	chartDigest = "sha256:1c34b24e568ce41effdcd964e3613b278f2107444f9b89dd577dda10a07163a2"
	planDigest  = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

var (
	testNow = time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC)
	target  = Target{Namespace: "argocd", Project: "aicr", RuntimeName: "cluster"}
	values  = []byte(`{"crds":{"enabled":true},"ratio":0.5,"replicas":2}`)
)

func testPlan() (*plan.Document, *plan.Release) {
	p := &plan.Document{RuntimeUID: uid, DesiredStateDigest: planDigest, Engine: plan.EngineArgoCD, EnginePolicy: PolicyVersion}
	r := plan.Release{
		ID: "cert-manager", Component: "cert-manager", Phase: plan.PhasePrimary, TargetNamespace: "cert-manager",
		DependsOn: []string{"a", "b"}, OwnsCRDs: true,
		Chart:  plan.Chart{Source: plan.ChartMirrored, Repository: "oci://registry.local:5000/charts/cert-manager", Digest: chartDigest},
		Values: plan.ValuesContent("cert-manager", values).Ref(),
	}
	p.Releases = []plan.Release{r}
	return p, &p.Releases[0]
}

func TestApplicationCarriesPlanGraphAndPolicy(t *testing.T) {
	t.Parallel()
	p, r := testPlan()
	app, err := Application(target, p, r, values)
	if err != nil {
		t.Fatalf("Application() = %v", err)
	}
	a := app.GetAnnotations()
	if a[v1alpha1.AnnotationPlanDigest] != planDigest || a[v1alpha1.AnnotationRuntimeUID] != uid || a[v1alpha1.AnnotationDependsOn] != "a,b" ||
		a[v1alpha1.AnnotationOwnsCRDs] != "true" || a[v1alpha1.AnnotationPhase] != "Primary" || a[v1alpha1.AnnotationReleaseID] != "cert-manager" {

		t.Errorf("annotations = %v", a)
	}
	if len(app.GetFinalizers()) != 0 {
		t.Error("an Application must not carry the resources finalizer")
	}
	rev, _, _ := unstructured.NestedString(app.Object, "spec", "source", "targetRevision")
	path, _, _ := unstructured.NestedString(app.Object, "spec", "source", "path")
	opts, _, _ := unstructured.NestedStringSlice(app.Object, "spec", "syncPolicy", "syncOptions")
	if rev != chartDigest || path != "." || !slices.Equal(opts, []string{"ServerSideApply=true", "RespectIgnoreDifferences=true"}) {
		t.Errorf("source revision=%s path=%s syncOptions=%v", rev, path, opts)
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(app.Object, "spec", "syncPolicy", "syncOptions"); !found {
		t.Error("no syncOptions")
	}
	if _, err = Application(target, p, r, []byte(`[1]`)); operrors.CodeOf(err) != operrors.ErrCodeInvalidRequest {
		t.Errorf("Application(list values) = %v", err)
	}
}

// The spec fingerprint follows what an Application deploys (source, Helm
// values and destination) and ignores the sync policy a suspension toggles
// and the status Argo CD writes.
func TestSpecDigest(t *testing.T) {
	t.Parallel()
	p, r := testPlan()
	app, err := Application(target, p, r, values)
	if err != nil {
		t.Fatalf("Application() = %v", err)
	}
	base := SpecDigest(app)
	if base == "" {
		t.Fatal("an Application has no fingerprint")
	}
	tests := []struct {
		name    string
		edit    func(*unstructured.Unstructured)
		changed bool
	}{
		{"automated sync off", func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, false, "spec", "syncPolicy", "automated", "enabled")
		}, false},
		{"status", func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, "Synced", "status", "sync", "status")
		}, false},
		{"values", func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, int64(3), "spec", "source", "helm", "valuesObject", "replicas")
		}, true},
		{"chart revision", func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, "sha256:"+strings.Repeat("0", 64), "spec", "source", "targetRevision")
		}, true},
		{"destination", func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, "default", "spec", "destination", "namespace")
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			edited := app.DeepCopy()
			tt.edit(edited)
			if got := SpecDigest(edited) != base; got != tt.changed {
				t.Errorf("fingerprint changed = %v, want %v", got, tt.changed)
			}
		})
	}
	if got := SpecDigest(&unstructured.Unstructured{Object: map[string]any{}}); got != "" {
		t.Errorf("SpecDigest(no spec) = %q", got)
	}
}

// Each Application carries the comparison exceptions AICR's releases need,
// and Argo CD respects them when it syncs: no argocd-cm key is shared with
// other Argo CD users. A plan written under the first policy renders
// as it was written, without them.
func TestApplicationIgnoresControllerFilledFields(t *testing.T) {
	t.Parallel()
	p, r := testPlan()
	app, err := Application(target, p, r, values)
	if err != nil {
		t.Fatal(err)
	}
	ignores, _, _ := unstructured.NestedSlice(app.Object, "spec", "ignoreDifferences")
	want := map[string]string{
		"Secret/kubeflow-trainer-webhook-cert": "/data", "Secret/jobset-webhook-server-cert": "/data",
		"storage.k8s.io/CSIDriver/": "/spec/preventPodSchedulingIfMissing",
	}
	got := map[string]string{}
	for _, i := range ignores {
		m := i.(map[string]any)
		key := m["kind"].(string) + "/"
		if g, ok := m["group"].(string); ok {
			key = g + "/" + key
		}
		if n, ok := m["name"].(string); ok {
			key += n
		}
		pointers := m["jsonPointers"].([]any)
		got[key] = pointers[0].(string)
	}
	if !maps.Equal(got, want) {
		t.Errorf("ignoreDifferences = %v, want %v", got, want)
	}

	p.EnginePolicy = "argocd.v1"
	app, err = Application(target, p, r, values)
	if err != nil {
		t.Fatal(err)
	}
	opts, _, _ := unstructured.NestedStringSlice(app.Object, "spec", "syncPolicy", "syncOptions")
	if _, found, _ := unstructured.NestedFieldNoCopy(app.Object, "spec", "ignoreDifferences"); found || !slices.Equal(opts, []string{"ServerSideApply=true"}) {
		t.Errorf("a plan of policy argocd.v1 renders ignores %t, syncOptions %v", found, opts)
	}
}

// readyApp is an Application Argo CD reports as current at the chart digest.
func readyApp(t *testing.T, at time.Time) *unstructured.Unstructured {
	t.Helper()
	return readyAppWith(t, at, values)
}

// readyAppWith is readyApp for the given release values.
func readyAppWith(t *testing.T, at time.Time, vals []byte) *unstructured.Unstructured {
	t.Helper()
	p, r := testPlan()
	app, err := Application(target, p, r, vals)
	if err != nil {
		t.Fatal(err)
	}
	// Round-trip through JSON as the API server would return it.
	obj, err := normalize(app.Object)
	if err != nil {
		t.Fatal(err)
	}
	app.Object = obj.(map[string]any)
	src, _, _ := unstructured.NestedMap(app.Object, "spec", "source")
	dst, _, _ := unstructured.NestedMap(app.Object, "spec", "destination")
	stamp := at.UTC().Format(time.RFC3339)
	app.Object["status"] = map[string]any{
		"sync": map[string]any{
			"status": "Synced", "revision": chartDigest,
			"comparedTo": map[string]any{"source": src, "destination": dst},
		},
		"health":       map[string]any{"status": "Healthy"},
		"reconciledAt": stamp,
		"operationState": map[string]any{
			"phase": "Succeeded", "startedAt": stamp,
			"syncResult": map[string]any{"revision": chartDigest, "source": runtime.DeepCopyJSONValue(src)},
		},
	}
	return app
}

// sourceOf is the source of the release's Application for vals, as the API
// server returns it.
func sourceOf(t *testing.T, vals []byte) map[string]any {
	t.Helper()
	src, _, _ := unstructured.NestedMap(readyAppWith(t, time.Time{}, vals).Object, "spec", "source")
	return src
}

// recorded is the source Argo CD keeps for the last sync after it synced
// vals: each operation's state is merged into the last as a JSON merge patch,
// so entries of earlier syncs that vals lacks stay, given in earlier as Helm
// values, and a null in vals deletes its entry.
func recorded(t *testing.T, vals []byte, earlier map[string]any) map[string]any {
	t.Helper()
	src := sourceOf(t, vals)
	got, _, _ := unstructured.NestedMap(src, "helm", "valuesObject")
	for k, v := range earlier {
		if _, ok := got[k]; !ok {
			got[k] = v
		}
	}
	_ = unstructured.SetNestedMap(src, withoutNulls(got).(map[string]any), "helm", "valuesObject")
	return src
}

// A failed sync is a failure of the Application's source unless the source
// that sync recorded proves it applied other values: a write that restores
// the values of a failed rollout with the same chart starts no sync when the
// live objects already match, so the failed operation stays the last one.
// Entries the recorded source has beyond the Application's prove nothing,
// since Argo CD keeps those of earlier syncs.
func TestObserveFailedSyncOfAnotherSource(t *testing.T) {
	t.Parallel()
	failedAt := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	refused := []byte(`{"crds":{"enabled":true},"ratio":0.5,"replicas":-1}`)
	added := []byte(`{"crds":{"enabled":true},"extra":"x","ratio":0.5,"replicas":2}`)
	nulled := []byte(`{"affinity":{"nodeAffinity":null},"crds":{"enabled":true},"ratio":0.5,"replicas":2}`)
	listed := []byte(`{"crds":{"enabled":true},"ratio":0.5,"replicas":2,"tolerations":[{"key":"k","value":null}]}`)
	outOfSync := func(u *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(u.Object, "OutOfSync", "status", "sync", "status")
	}
	pending := func(u *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(u.Object, chartDigest, "operation", "sync", "revision")
	}
	tests := []struct {
		name   string
		spec   []byte                          // the Application's values; nil is values
		synced func(*testing.T) map[string]any // the source the failed sync recorded; nil records none
		mutate func(*unstructured.Unstructured)
		since  time.Time
		want   State
		reason string
	}{
		{name: "values restored after the failure", synced: func(t *testing.T) map[string]any { return recorded(t, refused, nil) },
			want: StateReady},
		{name: "values restored, not yet in sync", synced: func(t *testing.T) map[string]any { return recorded(t, refused, nil) },
			mutate: outOfSync, want: StateProgressing, reason: "NotSynced"},
		{name: "failure of the values it carries", synced: func(t *testing.T) map[string]any { return recorded(t, values, nil) },
			mutate: outOfSync, want: StateFailed, reason: "SyncFailed"},
		// A failed hook, such as a readiness gate's, leaves the resources in sync.
		{name: "failure of the values it carries, resources in sync",
			synced: func(t *testing.T) map[string]any { return recorded(t, values, nil) }, want: StateFailed, reason: "SyncFailed"},
		{name: "failure of the values it carries, with an entry an earlier sync applied",
			synced: func(t *testing.T) map[string]any { return recorded(t, values, map[string]any{"dropped": "x"}) },
			want:   StateFailed, reason: "SyncFailed"},
		{name: "failure of the values it carries, without the null Argo CD deleted", spec: nulled,
			synced: func(t *testing.T) map[string]any { return recorded(t, nulled, nil) }, want: StateFailed, reason: "SyncFailed"},
		{name: "failure of the values it carries, without a null in a list", spec: listed,
			synced: func(t *testing.T) map[string]any { return recorded(t, listed, nil) }, want: StateFailed, reason: "SyncFailed"},
		// Indistinguishable from an entry an earlier sync applied.
		{name: "failed sync that only added an entry", synced: func(t *testing.T) map[string]any { return recorded(t, added, nil) },
			want: StateFailed, reason: "SyncFailed"},
		{name: "failure with no recorded source", mutate: outOfSync, want: StateFailed, reason: "SyncFailed"},
		{name: "step: failed sync of the values it replaced", synced: func(t *testing.T) map[string]any { return recorded(t, refused, nil) },
			mutate: outOfSync, since: failedAt.Add(-time.Minute), want: StateProgressing, reason: "NotSynced"},
		// Automated sync retries a source whose sync never ran, so the step
		// starts none; it does not retry the source that failed.
		{name: "step: failed before it, of the values it replaced",
			synced: func(t *testing.T) map[string]any { return recorded(t, refused, nil) }, mutate: outOfSync,
			since: failedAt.Add(2 * time.Minute), want: StateProgressing, reason: "NotSynced"},
		{name: "step: failed before it, of the values it replaced, compared since",
			synced: func(t *testing.T) map[string]any { return recorded(t, refused, nil) },
			since:  failedAt.Add(30 * time.Second), want: StateReady},
		{name: "step: failed before it, of the values it carries",
			synced: func(t *testing.T) map[string]any { return recorded(t, values, map[string]any{"dropped": "x"}) },
			mutate: outOfSync, since: failedAt.Add(2 * time.Minute), want: StateProgressing, reason: ReasonPriorSyncFailed},
		// A failed hook leaves the resources Synced; nothing but a sync shows
		// the release works at its values.
		{name: "step: failed before it, of the values it carries, resources in sync",
			synced: func(t *testing.T) map[string]any { return recorded(t, values, nil) },
			since:  failedAt.Add(30 * time.Second), want: StateProgressing, reason: ReasonPriorSyncFailed},
		// The sync the step started has not begun: its result decides.
		{name: "step: failed before it, the sync it started still pending", mutate: pending,
			synced: func(t *testing.T) map[string]any { return recorded(t, values, nil) },
			since:  failedAt.Add(30 * time.Second), want: StateProgressing, reason: "SyncPending"},
		{name: "step: failed before it, a sync that only added an entry, resources in sync",
			synced: func(t *testing.T) map[string]any { return recorded(t, added, nil) },
			since:  failedAt.Add(30 * time.Second), want: StateProgressing, reason: ReasonPriorSyncFailed},
	}
	p, r := testPlan()
	for _, tt := range tests {
		spec := tt.spec
		if spec == nil {
			spec = values
		}
		desired, err := Application(target, p, r, spec)
		if err != nil {
			t.Fatal(err)
		}
		app := readyAppWith(t, failedAt.Add(time.Minute), spec)
		op := map[string]any{
			"phase": "Failed", "startedAt": failedAt.Format(time.RFC3339), "message": "one or more objects failed to apply",
			"syncResult": map[string]any{"revision": chartDigest},
		}
		if tt.synced != nil {
			op["syncResult"].(map[string]any)["source"] = tt.synced(t)
		}
		app.Object["status"].(map[string]any)["operationState"] = op
		if tt.mutate != nil {
			tt.mutate(app)
		}
		got := observe(app, desired, r, tt.since, false)
		if got.State != tt.want || (tt.reason != "" && got.Reason != tt.reason) {
			t.Errorf("%s: observe() = %+v, want %s %s", tt.name, got, tt.want, tt.reason)
		}
	}
}

// Argo CD records the source it compared without null map entries, while a
// Helm valuesObject keeps the null that deletes a chart default: the
// comparison ignores them, or such a release is never Ready.
func TestObserveIgnoresNullsArgoCDDrops(t *testing.T) {
	t.Parallel()
	step := time.Date(2026, 10, 26, 18, 0, 0, 0, time.UTC)
	vals := []byte(`{"affinity":{"nodeAffinity":null},"replicas":2}`)
	p, r := testPlan()
	desired, err := Application(target, p, r, vals)
	if err != nil {
		t.Fatal(err)
	}
	app := readyAppWith(t, step.Add(time.Minute), vals)
	if err := unstructured.SetNestedField(app.Object, map[string]any{}, "status", "sync", "comparedTo", "source", "helm", "valuesObject", "affinity"); err != nil {
		t.Fatal(err)
	}
	if got := observe(app, desired, r, step, false); got.State != StateReady {
		t.Fatalf("observe() = %+v, want Ready", got)
	}
	if err := unstructured.SetNestedField(app.Object, int64(3), "status", "sync", "comparedTo", "source", "helm", "valuesObject", "replicas"); err != nil {
		t.Fatal(err)
	}
	if got := observe(app, desired, r, step, false); got.Reason != "ComparisonStale" {
		t.Fatalf("observe() with a real difference = %+v, want ComparisonStale", got)
	}
}

func TestObserveCurrentRevisionReadiness(t *testing.T) {
	t.Parallel()
	step := time.Date(2026, 10, 14, 12, 0, 0, 700_000_000, time.UTC)
	after := step.Add(5 * time.Second)
	before := step.Add(-time.Hour)
	set := func(path ...string) func(*unstructured.Unstructured, any) {
		return func(u *unstructured.Unstructured, v any) {
			if err := unstructured.SetNestedField(u.Object, v, path...); err != nil {
				t.Fatal(err)
			}
		}
	}
	tests := []struct {
		name   string
		at     time.Time
		verify bool
		mutate func(*unstructured.Unstructured)
		want   State
		reason string
	}{
		{name: "current", at: after, want: StateReady},
		{name: "same second as the step", at: step.Truncate(time.Second), want: StateReady},
		{name: "older plan digest", at: after, mutate: func(u *unstructured.Unstructured) {
			u.SetAnnotations(map[string]string{v1alpha1.AnnotationPlanDigest: "sha256:old", v1alpha1.AnnotationRuntimeUID: uid})
		}, want: StateProgressing, reason: "SpecNotWritten"},
		{name: "old values in spec", at: after, mutate: func(u *unstructured.Unstructured) {
			set("spec", "source", "helm", "valuesObject", "replicas")(u, int64(3))
		}, want: StateProgressing, reason: ReasonSpecDrifted},
		{name: "automated sync disabled by hand", at: after, mutate: func(u *unstructured.Unstructured) {
			set("spec", "syncPolicy", "automated", "enabled")(u, false)
		}, want: StateProgressing, reason: ReasonSpecDrifted},
		{name: "ownership label removed", at: after, mutate: func(u *unstructured.Unstructured) {
			u.SetLabels(map[string]string{v1alpha1.LabelRuntime: "cluster"})
		}, want: StateProgressing, reason: ReasonSpecDrifted},
		{name: "compared against old values", at: after, mutate: func(u *unstructured.Unstructured) {
			set("status", "sync", "comparedTo", "source", "helm", "valuesObject", "replicas")(u, int64(1))
		}, want: StateProgressing, reason: "ComparisonStale"},
		{name: "compared against old destination", at: after, mutate: func(u *unstructured.Unstructured) {
			set("status", "sync", "comparedTo", "destination", "namespace")(u, "other")
		}, want: StateProgressing, reason: "ComparisonStale"},
		{name: "synced to an older revision", at: after, mutate: func(u *unstructured.Unstructured) {
			set("status", "sync", "revision")(u, "sha256:old")
		}, want: StateProgressing, reason: "NotSynced"},
		{name: "out of sync", at: after, mutate: func(u *unstructured.Unstructured) {
			set("status", "sync", "status")(u, "OutOfSync")
		}, want: StateProgressing, reason: "NotSynced"},
		{name: "degraded", at: after, mutate: func(u *unstructured.Unstructured) {
			set("status", "health", "status")(u, "Degraded")
		}, want: StateProgressing, reason: "HealthDegraded"},
		{name: "comparison error", at: after, mutate: func(u *unstructured.Unstructured) {
			set("status", "conditions")(u, []any{map[string]any{"type": "ComparisonError", "message": "x"}})
		}, want: StateProgressing, reason: "ComparisonError"},
		{name: "sync running", at: after, mutate: func(u *unstructured.Unstructured) {
			set("status", "operationState", "phase")(u, "Running")
		}, want: StateProgressing, reason: "SyncRunning"},
		{name: "sync failed for this step", at: after, mutate: func(u *unstructured.Unstructured) {
			set("status", "operationState", "phase")(u, "Failed")
		}, want: StateFailed, reason: "SyncFailed"},
		{name: "evidence older than the step", at: before, want: StateProgressing, reason: "ReconcileStale"},
		{name: "old operation but fresh reconcile", at: before, mutate: func(u *unstructured.Unstructured) {
			set("status", "reconciledAt")(u, after.Format(time.RFC3339))
		}, want: StateReady},
		// A failed hook leaves the resources Synced, and automated sync never
		// retries the failed sync: the step starts one.
		{name: "failed before the step, resources in sync since", at: before, mutate: func(u *unstructured.Unstructured) {
			set("status", "operationState", "phase")(u, "Failed")
			set("status", "reconciledAt")(u, after.Format(time.RFC3339))
		}, want: StateProgressing, reason: ReasonPriorSyncFailed},
		{name: "failed before the step, still out of sync", at: before, mutate: func(u *unstructured.Unstructured) {
			set("status", "operationState", "phase")(u, "Failed")
			set("status", "sync", "status")(u, "OutOfSync")
		}, want: StateProgressing, reason: ReasonPriorSyncFailed},
		{name: "failed before the step, sync error kept", at: before, mutate: func(u *unstructured.Unstructured) {
			set("status", "operationState", "phase")(u, "Error")
			set("status", "conditions")(u, []any{map[string]any{"type": "SyncError", "message": "x"}})
		}, want: StateProgressing, reason: ReasonPriorSyncFailed},
		{name: "failed before the step, revision only in the operation", at: before, mutate: func(u *unstructured.Unstructured) {
			set("status", "operationState", "phase")(u, "Failed")
			set("status", "operationState", "syncResult", "revision")(u, "")
			set("status", "operationState", "operation", "sync", "revision")(u, chartDigest)
			set("status", "sync", "status")(u, "OutOfSync")
		}, want: StateProgressing, reason: ReasonPriorSyncFailed},
		{name: "failed before the step, retry pending", at: before, mutate: func(u *unstructured.Unstructured) {
			set("status", "operationState", "phase")(u, "Failed")
			set("status", "sync", "status")(u, "OutOfSync")
			set("operation", "sync", "revision")(u, chartDigest)
		}, want: StateProgressing, reason: "SyncPending"},
		{name: "sync pending on a synced Application", at: after, mutate: func(u *unstructured.Unstructured) {
			set("operation", "sync", "revision")(u, chartDigest)
		}, want: StateProgressing, reason: "SyncPending"},
		{name: "older revision failed before the step", at: before, mutate: func(u *unstructured.Unstructured) {
			set("status", "operationState", "phase")(u, "Failed")
			set("status", "operationState", "syncResult", "revision")(u, "sha256:old")
			set("status", "sync", "status")(u, "OutOfSync")
		}, want: StateProgressing, reason: "NotSynced"},
		{name: "verify: failed before the step", at: before, verify: true, mutate: func(u *unstructured.Unstructured) {
			set("status", "operationState", "phase")(u, "Failed")
			set("status", "sync", "status")(u, "OutOfSync")
		}, want: StateProgressing, reason: ReasonSyncNotStarted},
		{name: "no status", at: after, mutate: func(u *unstructured.Unstructured) { delete(u.Object, "status") },
			want: StateProgressing, reason: "NotSynced"},
		{name: "verify: sync since the step", at: after, verify: true, want: StateReady},
		{name: "verify: fresh reconcile without a sync", at: before, verify: true, mutate: func(u *unstructured.Unstructured) {
			set("status", "reconciledAt")(u, after.Format(time.RFC3339))
		}, want: StateProgressing, reason: ReasonSyncNotStarted},
		{name: "verify: sync requested, not started", at: before, verify: true, mutate: func(u *unstructured.Unstructured) {
			set("operation", "sync", "revision")(u, chartDigest)
		}, want: StateProgressing, reason: "SyncPending"},
		{name: "verify: gate failed", at: after, verify: true, mutate: func(u *unstructured.Unstructured) {
			set("status", "operationState", "phase")(u, "Failed")
		}, want: StateFailed, reason: "SyncFailed"},
	}
	p, r := testPlan()
	desired, err := Application(target, p, r, values)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range tests {
		app := readyApp(t, tt.at)
		if tt.mutate != nil {
			tt.mutate(app)
		}
		got := observe(app, desired, r, step, tt.verify)
		if got.State != tt.want || (tt.reason != "" && got.Reason != tt.reason) {
			t.Errorf("%s: observe() = %+v, want %s %s", tt.name, got, tt.want, tt.reason)
		}
	}
}

func TestObserveCarriesBoundedArgoMessage(t *testing.T) {
	t.Parallel()
	step := time.Date(2026, 10, 14, 12, 0, 0, 700_000_000, time.UTC)
	after := step.Add(5 * time.Second)
	p, r := testPlan()
	desired, err := Application(target, p, r, values)
	if err != nil {
		t.Fatal(err)
	}
	long := strings.Repeat("x", 3*MaxMessageLen)
	tests := []struct {
		name   string
		mutate func(*unstructured.Unstructured)
		state  State
		want   string
	}{
		{name: "failed operation, multi-line", mutate: func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, "Failed", "status", "operationState", "phase")
			_ = unstructured.SetNestedField(u.Object, "one\n  two\n\tthree", "status", "operationState", "message")
		}, state: StateFailed, want: "one two three"},
		{name: "failed operation, long", mutate: func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, "Failed", "status", "operationState", "phase")
			_ = unstructured.SetNestedField(u.Object, long, "status", "operationState", "message")
		}, state: StateFailed, want: strings.Repeat("x", MaxMessageLen) + "…"},
		{name: "comparison error condition", mutate: func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, []any{map[string]any{"type": "ComparisonError", "message": "chart\nnot found"}}, "status", "conditions")
		}, state: StateProgressing, want: "chart not found"},
	}
	for _, tt := range tests {
		app := readyApp(t, after)
		tt.mutate(app)
		got := observe(app, desired, r, step, false)
		if got.State != tt.state || got.Message != tt.want {
			t.Errorf("%s: observe() = %+v, want %s with message %q", tt.name, got, tt.state, tt.want)
		}
	}
	if got := (Observation{Reason: "SyncFailed", Message: "boom"}).Text(); got != "SyncFailed: boom" {
		t.Errorf("Text() = %q", got)
	}
	if got := (Observation{Reason: "SyncFailed"}).Text(); got != "SyncFailed" {
		t.Errorf("Text() without a message = %q", got)
	}
}

// Argo CD v3.6 runs a server-side apply dry run for every Application with
// ServerSideApply=true and reports the API server's rejection as a
// ComparisonError; no sync starts until the spec changes.
func TestObserveResourceRejectedAtComparison(t *testing.T) {
	t.Parallel()
	step := time.Date(2026, 10, 14, 12, 0, 0, 700_000_000, time.UTC)
	after := step.Add(5 * time.Second)
	before := step.Add(-time.Hour)
	const prefix = "Failed to compare desired state to live state: failed to calculate diff: " +
		"error calculating server side diff: serverSideDiff error: " +
		"error running server side apply in dryrun mode for resource "
	const invalid = `Deployment/cert-manager: Deployment.apps "cert-manager" is invalid: ` +
		`spec.template.spec.containers[0].resources.requests: Invalid value: "100m": must be less than or equal to cpu limit of 50m`
	const webhook = `Certificate/serving: admission webhook "webhook.cert-manager.io" denied the request: spec.dnsNames: Required value`
	const policy = `Deployment/cert-manager: deployments.apps "cert-manager" is forbidden: ` +
		`ValidatingAdmissionPolicy 'replica-cap' with binding 'replica-cap' denied request: too many replicas`
	tests := []struct {
		name      string
		condition string
		message   string
		at        time.Time
		verify    bool
		mutate    func(*unstructured.Unstructured)
		want      State
		reason    string
		detail    string
	}{
		{name: "invalid resource", message: prefix + invalid, at: after,
			want: StateFailed, reason: ReasonResourceRejected, detail: invalid},
		{name: "webhook denial", message: prefix + webhook, at: after,
			want: StateFailed, reason: ReasonResourceRejected, detail: webhook},
		{name: "admission policy denial", message: prefix + policy, at: after,
			want: StateFailed, reason: ReasonResourceRejected, detail: policy},
		{name: "verify: invalid resource", message: prefix + invalid, at: after, verify: true,
			want: StateFailed, reason: ReasonResourceRejected, detail: invalid},
		{name: "compared before the step", message: prefix + invalid, at: before,
			want: StateProgressing, reason: "ComparisonError"},
		{name: "compared in the second the step began", message: prefix + invalid, at: step,
			want: StateProgressing, reason: ReasonReconcileStale},
		{name: "compared against old values", message: prefix + invalid, at: after, mutate: func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, int64(1), "status", "sync", "comparedTo", "source", "helm", "valuesObject", "replicas")
		}, want: StateProgressing, reason: "ComparisonError"},
		{name: "compared against old destination", message: prefix + invalid, at: after, mutate: func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, "other", "status", "sync", "comparedTo", "destination", "namespace")
		}, want: StateProgressing, reason: "ComparisonError"},
		{name: "namespace terminating", at: after, message: prefix + `ConfigMap/x: configmaps "x" is forbidden: ` +
			`unable to create new content in namespace cert-manager because it is being terminated`,
			want: StateProgressing, reason: "ComparisonError"},
		{name: "webhook unreachable", at: after, message: prefix + `Certificate/serving: Internal error occurred: ` +
			`failed calling webhook "webhook.cert-manager.io": connection refused`,
			want: StateProgressing, reason: "ComparisonError"},
		{name: "repo server unreachable", at: after,
			message: "Failed to load target state: rpc error: code = Unavailable desc = connection refused",
			want:    StateProgressing, reason: "ComparisonError"},
		{name: "rejection without the dry-run marker", at: after,
			message: "Failed to compare desired state to live state: " + invalid,
			want:    StateProgressing, reason: "ComparisonError"},
		{name: "sync error with the dry-run marker", condition: "SyncError", message: prefix + invalid, at: after,
			want: StateProgressing, reason: "SyncError"},
		{name: "sync failed before the step, rejected since", message: prefix + invalid, at: before, mutate: func(u *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(u.Object, "Failed", "status", "operationState", "phase")
			_ = unstructured.SetNestedField(u.Object, after.Format(time.RFC3339), "status", "reconciledAt")
		}, want: StateProgressing, reason: ReasonPriorSyncFailed},
		// Argo CD v3.6.4 controller/state.go: a comparison that cannot load
		// its settings records comparedTo and reconciledAt for the current
		// spec, lists no resources, and leaves an earlier ComparisonError.
		{name: "earlier rejection kept by a comparison without settings", message: prefix + invalid, at: after,
			mutate: func(u *unstructured.Unstructured) {
				unstructured.RemoveNestedField(u.Object, "status", "resources")
			}, want: StateProgressing, reason: "ComparisonError"},
	}
	p, r := testPlan()
	desired, err := Application(target, p, r, values)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range tests {
		app := readyApp(t, tt.at)
		_ = unstructured.SetNestedField(app.Object, "Unknown", "status", "sync", "status")
		_ = unstructured.SetNestedSlice(app.Object, []any{map[string]any{
			"group": "apps", "version": "v1", "kind": "Deployment", "namespace": "cert-manager", "name": "cert-manager", "status": "Unknown",
		}}, "status", "resources")
		condition := tt.condition
		if condition == "" {
			condition = "ComparisonError"
		}
		_ = unstructured.SetNestedField(app.Object, []any{map[string]any{"type": condition, "message": tt.message}}, "status", "conditions")
		if tt.mutate != nil {
			tt.mutate(app)
		}
		got := observe(app, desired, r, step, tt.verify)
		if got.State != tt.want || got.Reason != tt.reason {
			t.Errorf("%s: observe() = %+v, want %s %s", tt.name, got, tt.want, tt.reason)
		}
		if tt.detail != "" && got.Message != tt.detail {
			t.Errorf("%s: message = %q, want the API server's rejection %q", tt.name, got.Message, tt.detail)
		}
	}
}

func fakeAdapter(t *testing.T, objs ...client.Object) *Adapter {
	t.Helper()
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(ApplicationGVK, meta.RESTScopeNamespace)
	mapper.Add(AppProjectGVK, meta.RESTScopeNamespace)
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	mapper.Add(corev1.SchemeGroupVersion.WithKind("ConfigMap"), meta.RESTScopeNamespace)
	c := fake.NewClientBuilder().WithScheme(scheme).WithRESTMapper(mapper).WithObjects(objs...).Build()
	return &Adapter{Writer: c, Reader: c, Mapper: mapper, Target: target}
}

// The inventory reads what each Application follows from the annotations
// the operator wrote: its dependencies and a readiness release's parent.
func TestInventoryReadsWhatAnApplicationFollows(t *testing.T) {
	t.Parallel()
	p, r := testPlan()
	readiness := *r
	readiness.ID, readiness.Phase, readiness.ReadinessFor, readiness.DependsOn = "cert-manager-readiness", plan.PhaseReadiness, "cert-manager", nil
	alone := *r
	alone.ID, alone.DependsOn = "nfd", nil
	releases := []*plan.Release{r, &readiness, &alone}
	apps := make([]client.Object, 0, len(releases))
	for _, rel := range releases {
		app, err := Application(target, p, rel, values)
		if err != nil {
			t.Fatalf("Application(%s) = %v", rel.ID, err)
		}
		apps = append(apps, app)
	}
	inv, err := fakeAdapter(t, apps...).Inventory(context.Background(), uid)
	if err != nil {
		t.Fatalf("Inventory() = %v", err)
	}
	want := map[string][]string{"cert-manager": {"a", "b"}, "cert-manager-readiness": {"cert-manager"}, "nfd": nil}
	got := map[string][]string{}
	for _, it := range inv {
		got[it.ReleaseID] = it.Follows
	}
	if !maps.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Errorf("Inventory() follows %v, want %v", got, want)
	}
}

// Unowned names the Applications that exist without this runtime's
// ownership, however they lack it, and neither its own nor missing ones; a
// read that fails is an error, never an empty answer.
func TestUnownedNamesApplicationsOfOthers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p, r := testPlan()
	own, err := Application(target, p, r, values)
	if err != nil {
		t.Fatalf("Application() = %v", err)
	}
	app := func(name string, labels, annotations map[string]string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(ApplicationGVK)
		u.SetNamespace(target.Namespace)
		u.SetName(name)
		u.SetLabels(labels)
		u.SetAnnotations(annotations)
		return u
	}
	managed := map[string]string{v1alpha1.LabelManagedBy: v1alpha1.ManagedByValue, v1alpha1.LabelRuntime: target.RuntimeName}
	a := fakeAdapter(t, own,
		app("unlabeled", nil, nil),
		app("label-only", managed, nil),
		app("uid-only", nil, map[string]string{v1alpha1.AnnotationRuntimeUID: uid}),
		app("another-runtime", managed, map[string]string{v1alpha1.AnnotationRuntimeUID: "someone-else"}),
	)
	names := []string{"unlabeled", "cert-manager", "absent", "uid-only", "label-only", "another-runtime"}
	got, err := a.Unowned(ctx, uid, names)
	if want := []string{"another-runtime", "label-only", "uid-only", "unlabeled"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("Unowned() = %v, %v, want %v", got, err, want)
	}
	if got, err = a.Unowned(ctx, uid, nil); err != nil || len(got) != 0 {
		t.Fatalf("Unowned(no names) = %v, %v", got, err)
	}

	a.Reader = interceptor.NewClient(a.Reader.(client.WithWatch), interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
			if key.Name == "absent" {
				return apierrors.NewTimeoutError("injected", 1)
			}
			return apierrors.NewNotFound(schema.GroupResource{Resource: "applications"}, key.Name)
		},
	})
	if got, err = a.Unowned(ctx, uid, names); operrors.CodeOf(err) != operrors.ErrCodeUnavailable || got != nil {
		t.Fatalf("Unowned(failed read) = %v, %v, want UNAVAILABLE", got, err)
	}
}

// Unowned never has more than defaults.EngineReadConcurrency reads in
// flight, however many names it is given. Every read is held until that
// many have started, so the bound is observed, not inferred from timing.
func TestUnownedBoundsItsReads(t *testing.T) {
	t.Parallel()
	a := fakeAdapter(t)
	names := make([]string, 4*defaults.EngineReadConcurrency)
	for i := range names {
		names[i] = "release-" + strconv.Itoa(i)
	}
	var inFlight, peak atomic.Int32
	started, release := make(chan struct{}, len(names)), make(chan struct{})
	a.Reader = interceptor.NewClient(a.Reader.(client.WithWatch), interceptor.Funcs{
		Get: func(_ context.Context, _ client.WithWatch, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
			now := inFlight.Add(1)
			defer inFlight.Add(-1)
			for {
				seen := peak.Load()
				if now <= seen || peak.CompareAndSwap(seen, now) {
					break
				}
			}
			started <- struct{}{}
			<-release
			return apierrors.NewNotFound(schema.GroupResource{Resource: "applications"}, key.Name)
		},
	})
	type result struct {
		names []string
		err   error
	}
	done := make(chan result, 1)
	go func() {
		got, err := a.Unowned(context.Background(), uid, names)
		done <- result{got, err}
	}()
	for n := range defaults.EngineReadConcurrency {
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			close(release)
			t.Fatalf("only %d reads started, want %d at once", n, defaults.EngineReadConcurrency)
		}
	}
	// With the bound reached and every read held, one more must not start.
	select {
	case <-started:
		t.Errorf("more than %d reads in flight", defaults.EngineReadConcurrency)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if r := <-done; r.err != nil || len(r.names) != 0 {
		t.Fatalf("Unowned() = %v, %v", r.names, r.err)
	}
	if got := int(peak.Load()); got != defaults.EngineReadConcurrency {
		t.Errorf("peak reads in flight = %d, want the bound %d", got, defaults.EngineReadConcurrency)
	}
}

func TestEnsureWritesOwnedAndRefusesForeign(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p, r := testPlan()
	a := fakeAdapter(t)
	ensured, err := a.Ensure(ctx, p, r, values)
	if err != nil || ensured.Application.GetName() != "cert-manager" || len(ensured.Overridden) != 0 {
		t.Fatalf("Ensure() = %+v, %v", ensured, err)
	}
	obs, err := a.Observe(ctx, p, r, values, time.Now(), false)
	if err != nil || obs.State != StateProgressing {
		t.Fatalf("Observe() after Ensure = %+v, %v; want Progressing until Argo CD reports", obs, err)
	}
	if live, _ := a.get(ctx, r.ID); live.GetAnnotations()[RefreshAnnotation] != "" {
		t.Error("creating the Application requested a refresh")
	}
	if _, err = a.Ensure(ctx, p, r, values); err != nil {
		t.Fatalf("second Ensure() = %v", err)
	}
	// The same spec starts no sync: Ensure asks Argo CD to refresh, outside
	// the desired state, so drift detection never sees the annotation.
	live, err := a.get(ctx, r.ID)
	if err != nil || live.GetAnnotations()[RefreshAnnotation] != "normal" {
		t.Fatalf("second Ensure() did not request a refresh: %v", err)
	}
	desired, _ := Application(target, p, r, values)
	if drifted(live, desired) {
		t.Error("the refresh request reads as drift")
	}

	foreign := &unstructured.Unstructured{}
	foreign.SetGroupVersionKind(ApplicationGVK)
	foreign.SetNamespace("argocd")
	foreign.SetName("cert-manager")
	foreign.SetAnnotations(map[string]string{v1alpha1.AnnotationRuntimeUID: "someone-else"})
	b := fakeAdapter(t, foreign)
	_, err = b.Ensure(ctx, p, r, values)
	if operrors.CodeOf(err) != operrors.ErrCodeConflict || !strings.Contains(err.Error(), "ownership") {
		t.Fatalf("Ensure(foreign) = %v, want CONFLICT", err)
	}
	if err = b.Verify(ctx, p, r, values); operrors.CodeOf(err) != operrors.ErrCodeConflict {
		t.Fatalf("Verify(foreign) = %v, want CONFLICT", err)
	}
	if _, err = b.Observe(ctx, p, r, values, time.Now(), false); operrors.CodeOf(err) != operrors.ErrCodeConflict {
		t.Fatalf("Observe(foreign) = %v, want CONFLICT", err)
	}
	inv, err := a.Inventory(ctx, uid)
	if err != nil || len(inv) != 1 || inv[0].ReleaseID != "cert-manager" || inv[0].PlanDigest != planDigest {
		t.Fatalf("Inventory() = %+v, %v", inv, err)
	}
	if inv, _ = b.Inventory(ctx, uid); len(inv) != 0 {
		t.Fatalf("Inventory() listed a foreign Application: %+v", inv)
	}
	missing, err := fakeAdapter(t).Observe(ctx, p, r, values, time.Now(), false)
	if err != nil || missing.State != StateMissing {
		t.Fatalf("Observe(missing) = %+v, %v", missing, err)
	}
}

// lookupFailing is a REST mapper whose lookups fail, as discovery does
// while the API server is unreachable.
type lookupFailing struct{ meta.RESTMapper }

func (lookupFailing) RESTMapping(schema.GroupKind, ...string) (*meta.RESTMapping, error) {
	return nil, errors.New("discovery: connection refused")
}

// Only a kind that is not served or a project that is not found is reported
// with a reason; a read that failed carries none, so it changes no condition.
func TestCapabilities(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	project := &unstructured.Unstructured{}
	project.SetGroupVersionKind(AppProjectGVK)
	project.SetNamespace("argocd")
	project.SetName("aicr")
	timingOut := fakeAdapter(t, project.DeepCopy())
	timingOut.Reader = interceptor.NewClient(timingOut.Reader.(client.WithWatch), interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return apierrors.NewTimeoutError("injected", 1)
		},
	})
	unreachable := fakeAdapter(t, project.DeepCopy())
	unreachable.Mapper = lookupFailing{unreachable.Mapper}
	tests := []struct {
		name    string
		adapter *Adapter
		wantErr bool
		reason  string
	}{
		{"ready", fakeAdapter(t, project.DeepCopy()), false, ""},
		{"no project", fakeAdapter(t), true, ReasonProjectMissing},
		{"no CRD", &Adapter{Mapper: meta.NewDefaultRESTMapper(nil), Target: target}, true, ReasonEngineMissing},
		{"project read timed out", timingOut, true, ""},
		{"kind lookup failed", unreachable, true, ""},
	}
	for _, tt := range tests {
		err := tt.adapter.Capabilities(ctx)
		if (err != nil) != tt.wantErr || operrors.ReasonOf(err) != tt.reason {
			t.Errorf("%s: Capabilities() = %v, want reason %q", tt.name, err, tt.reason)
		}
		if err != nil && operrors.IsPermanent(err) {
			t.Errorf("%s: Capabilities() = %v; an engine that is not ready yet is not permanent", tt.name, err)
		}
	}
}

// Refresh asks Argo CD to compare an Application the step did not write, and
// fails for one that is gone.
func TestRefreshRequestsAComparison(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	p, r := testPlan()
	a := fakeAdapter(t)
	if err := a.Refresh(ctx, r); err == nil {
		t.Fatal("Refresh() of a missing Application succeeded")
	}
	if _, err := a.Ensure(ctx, p, r, values); err != nil {
		t.Fatalf("Ensure() = %v", err)
	}
	if err := a.Refresh(ctx, r); err != nil {
		t.Fatalf("Refresh() = %v", err)
	}
	live, err := a.get(ctx, r.ID)
	if err != nil || live.GetAnnotations()[RefreshAnnotation] != "normal" {
		t.Fatalf("Refresh() did not request a refresh: %v", err)
	}
	desired, _ := Application(target, p, r, values)
	if drifted(live, desired) {
		t.Error("the refresh request reads as drift")
	}
}
