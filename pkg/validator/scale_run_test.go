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
	stderrors "errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/serializer"
	"aicr.run/pkg/validator/catalog"
	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/labels"
	v1 "aicr.run/pkg/validator/v1"
)

// resolvedScaleScenario resolves one catalog scenario the way the preflight
// does, so a test works with the same digest, runner and image a run would.
func resolvedScaleScenario(t *testing.T, check string) scaleScenario {
	t.Helper()
	v := scaleValidator(t)
	cat, err := catalog.LoadWithDataProvider(t.Context(), v.dataProvider, v.Version, v.Commit)
	if err != nil {
		t.Fatalf("LoadWithDataProvider() = %v", err)
	}
	scenarios, err := v.resolveScaleScenarios(t.Context(), cat, scaleRecipeInput(check))
	if err != nil {
		t.Fatalf("resolveScaleScenarios() = %v", err)
	}
	if len(scenarios) != 1 {
		t.Fatalf("resolved %d scenarios, want 1", len(scenarios))
	}
	return scenarios[0]
}

// completingJobClient is a fake cluster whose applied Jobs complete at once
// with a succeeded pod, so a phase runs end to end without a kubelet.
func completingJobClient(t *testing.T) *fake.Clientset {
	t.Helper()
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("patch", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
		var j batchv1.Job
		if err := json.Unmarshal(a.(clienttesting.PatchAction).GetPatch(), &j); err != nil {
			t.Fatal(err)
		}
		j.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		if err := cs.Tracker().Add(&j); err != nil {
			t.Fatal(err)
		}
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      j.Name + "-pod",
				Namespace: j.Namespace,
				Labels:    map[string]string{"batch.kubernetes.io/job-name": j.Name},
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodSucceeded,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name:  "validator",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
				}},
			},
		}
		if err := cs.Tracker().Add(pod); err != nil {
			t.Fatal(err)
		}
		return true, &j, nil
	})
	cs.PrependWatchReactor("jobs", func(clienttesting.Action) (bool, watch.Interface, error) {
		return true, watch.NewRaceFreeFake(), nil
	})
	return cs
}

func appliedScaleJob(t *testing.T, cs *fake.Clientset) *batchv1.Job {
	t.Helper()
	for _, a := range cs.Actions() {
		patch, ok := a.(clienttesting.PatchAction)
		if !ok || a.GetResource().Resource != "jobs" {
			continue
		}
		var j batchv1.Job
		if err := json.Unmarshal(patch.GetPatch(), &j); err != nil {
			t.Fatal(err)
		}
		return &j
	}
	t.Fatal("no Job was applied")
	return nil
}

// The four orchestrator-owned fields are set by the orchestrator even when
// the pod emitted no record at all. A scenario whose runner never wrote a
// sentinel still has a definition digest, a runner and an execution state,
// and those are exactly what says the claim was not evaluated.
func TestRunScalePhaseStampsOrchestratorOwnedFields(t *testing.T) {
	s := resolvedScaleScenario(t, "ok")
	cs := completingJobClient(t)
	v := scaleValidator(t, WithRunID("scale-stamp"), WithCleanup(false))

	result, err := v.runScalePhase(t.Context(), cs, nil, []scaleScenario{s})
	if err != nil {
		t.Fatalf("runScalePhase() = %v", err)
	}
	tests := result.Report.Results.Tests
	if len(tests) != 1 {
		t.Fatalf("report lists %d tests, want one per scenario", len(tests))
	}
	record := tests[0].Scale
	if record == nil {
		t.Fatal("the scenario's result carries no scale record")
	}
	if record.DefinitionDigest != s.digest {
		t.Errorf("definitionDigest = %q, want %q", record.DefinitionDigest, s.digest)
	}
	if record.Runner.Type != s.runner.Type {
		t.Errorf("runner = %q, want %q", record.Runner.Type, s.runner.Type)
	}
	if record.InterpretationVersion != s.runner.InterpretationVersion {
		t.Errorf("interpretationVersion = %d, want %d", record.InterpretationVersion, s.runner.InterpretationVersion)
	}
	states := []string{ctrf.ScaleExecutionStarted, ctrf.ScaleExecutionNeverStarted, ctrf.ScaleExecutionUnknown}
	if !slices.Contains(states, record.Execution) {
		t.Errorf("execution = %q, want one of %v", record.Execution, states)
	}
	if tests[0].Suite[0] != string(PhaseScale) {
		t.Errorf("suite = %v, want the scale phase", tests[0].Suite)
	}
	// A scale claim is about a particular cluster, so the report that holds a
	// measured result is the one that must name it.
	env := result.Report.Results.Environment
	if env == nil || env.TestEnvironment != scaleTestEnvironment {
		t.Errorf("environment = %+v, want %q", env, scaleTestEnvironment)
	}
}

// The Job a scale scenario runs is planned by BuildScaleJobPlan, not the
// catalog path: it mounts no snapshot and names the scenario it runs. This is
// what job.Config.Plan exists for, so a regression that ignored it would
// deploy a Job waiting on a ConfigMap no scale run writes.
func TestRunScalePhaseDeploysTheScaleJobPlan(t *testing.T) {
	s := resolvedScaleScenario(t, "ok")
	cs := completingJobClient(t)
	v := scaleValidator(t, WithRunID("scale-plan"), WithCleanup(false),
		WithScaleRunnerNodeSelector(map[string]string{"pool": "cpu"}))

	if _, err := v.runScalePhase(t.Context(), cs, nil, []scaleScenario{s}); err != nil {
		t.Fatalf("runScalePhase() = %v", err)
	}
	job := appliedScaleJob(t, cs)
	spec := job.Spec.Template.Spec
	for _, vol := range spec.Volumes {
		if vol.Name == "snapshot" {
			t.Error("the deployed scale Job mounts a snapshot ConfigMap no scale run writes")
		}
	}
	if job.Labels[labels.Phase] != string(PhaseScale) {
		t.Errorf("phase label = %q, want %q", job.Labels[labels.Phase], PhaseScale)
	}
	var scenario string
	for _, e := range spec.Containers[0].Env {
		if e.Name == v1.ScaleScenarioEnv {
			scenario = e.Value
		}
		if e.Name == "AICR_NODE_SELECTOR" || e.Name == "AICR_TOLERATIONS" {
			t.Errorf("the scale Job forwards %s to its load", e.Name)
		}
	}
	if scenario != s.entry.Name {
		t.Errorf("%s = %q, want %q", v1.ScaleScenarioEnv, scenario, s.entry.Name)
	}
	if spec.Affinity == nil || spec.Affinity.NodeAffinity == nil ||
		spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {

		t.Errorf("affinity = %+v, want the runner node selector as a required term", spec.Affinity)
	}
}

// Every selected scenario reaches the ConfigMap the Jobs mount, with the
// digest the pod re-derives. Without this each Job would find no scenario and
// fail closed, which is the whole contract RequireScaleScenario enforces.
func TestSetScaleScenarioInputsCarriesEveryScenario(t *testing.T) {
	scenarios := []scaleScenario{resolvedScaleScenario(t, "ok"), resolvedScaleScenario(t, "restarts-alpha")}
	in := scaleRecipeInput("ok", "restarts-alpha")
	in.InputVersion = v1.ValidationInputVersion
	setScaleScenarioInputs(in, scenarios)

	if got := len(in.ScaleScenarios()); got != len(scenarios) {
		t.Fatalf("the input carries %d scenarios, want %d", got, len(scenarios))
	}
	for _, s := range scenarios {
		def, err := v1.RequireScaleScenario(in, s.entry.Name)
		if err != nil {
			t.Fatalf("RequireScaleScenario(%q) = %v", s.entry.Name, err)
		}
		if def.Entry.Name != s.entry.Name {
			t.Errorf("scenario %q carries the definition of %q", s.entry.Name, def.Entry.Name)
		}
	}
	// A nil input is what a caller that planned its own Jobs may pass; it
	// must not panic on the way to a run that will fail closed in the pod.
	setScaleScenarioInputs(nil, scenarios)
}

func TestScaleCleanupState(t *testing.T) {
	tests := []struct {
		name        string
		res         runNamespaceCleanup
		err         error
		wantState   string
		wantResidue []string
	}{
		{"nothing left", runNamespaceCleanup{}, nil, ctrf.ScaleCleanupClean, nil},
		{"still terminating", runNamespaceCleanup{Terminating: []string{"aicr-scale-a-0001"}}, nil,
			ctrf.ScaleCleanupPending, []string{"aicr-scale-a-0001"}},
		{"a labeled namespace this run does not derive", runNamespaceCleanup{Skipped: []string{"aicr-scale-decoy"}}, nil,
			ctrf.ScaleCleanupResidue, []string{"aicr-scale-decoy"}},
		{"residue outranks pending", runNamespaceCleanup{
			Skipped: []string{"aicr-scale-decoy"}, Terminating: []string{"aicr-scale-a-0001"}}, nil,
			ctrf.ScaleCleanupResidue, []string{"aicr-scale-a-0001", "aicr-scale-decoy"}},
		{"a failed read is never clean", runNamespaceCleanup{}, errScaleCleanupTest,
			ctrf.ScaleCleanupUnreadable, nil},
		{"a failed read outranks what it did see", runNamespaceCleanup{Terminating: []string{"aicr-scale-a-0001"}},
			errScaleCleanupTest, ctrf.ScaleCleanupUnreadable, []string{"aicr-scale-a-0001"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state, residue := scaleCleanupState(tt.res, tt.err)
			if state != tt.wantState {
				t.Errorf("state = %q, want %q", state, tt.wantState)
			}
			if !slices.Equal(residue, tt.wantResidue) {
				t.Errorf("residue = %v, want %v", residue, tt.wantResidue)
			}
		})
	}
}

// errScaleCleanupTest stands in for a failed inventory read.
var errScaleCleanupTest = stderrors.New("the inventory could not be read")

// scaleLoadNamespace builds a namespace with the ownership labels a scale run
// stamps, letting a test override one of them to make a decoy.
func scaleLoadNamespace(name, runID, token, check string, override map[string]string) *corev1.Namespace {
	nsLabels := v1.ScaleLoadNamespaceLabels(runID, token, check)
	maps.Copy(nsLabels, override)
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: nsLabels}}
}

// TestReclaimScaleLoadDeletesOnlyWhatTheRunDerived is the destructive-path
// gate. A scale scenario's load lives in a namespace whose deletion takes
// everything in it, so the labels alone may not license one: anyone can stamp
// a label on a namespace they own. Each decoy below fails at least one of the
// requirements — the selector's, the name's, or the label-to-name agreement —
// and every one of them must survive.
func TestReclaimScaleLoadDeletesOnlyWhatTheRunDerived(t *testing.T) {
	const (
		runID = "20260101-000000-abcdef0123456789"
		other = "20260101-000000-0123456789abcdef"
		check = "ok"
		token = "token-0123456789"
	)
	owned := v1.ScaleLoadNamespace(runID, check, 0)
	ownedIteration := v1.ScaleLoadNamespace(runID, check, 2)
	decoys := []*corev1.Namespace{
		// A name this run does derive, with no ownership labels at all: the
		// name alone must never license a delete.
		{ObjectMeta: metav1.ObjectMeta{Name: v1.ScaleLoadNamespace(runID, check, 3)}},
		// Every label copied, but a name this run does not derive.
		scaleLoadNamespace("aicr-scale-lookalike", runID, token, check, nil),
		// Another run's namespace, correctly labeled for that run.
		scaleLoadNamespace(v1.ScaleLoadNamespace(other, check, 0), other, token, check, nil),
		// This run, another check: one scenario's cleanup must not reach
		// another's load, because scenarios of one run share a run ID.
		scaleLoadNamespace(v1.ScaleLoadNamespace(runID, "restarts-alpha", 0), runID, token, "restarts-alpha", nil),
		// This run and check by name, but the label claims another check.
		scaleLoadNamespace(owned+"-x", runID, token, check,
			map[string]string{labels.ScaleCheck: v1.ScaleCheckHash("restarts-alpha")}),
	}
	objs := make([]runtime.Object, 0, 2+len(decoys))
	objs = append(objs,
		scaleLoadNamespace(owned, runID, token, check, nil),
		scaleLoadNamespace(ownedIteration, runID, token, check, nil),
	)
	for _, d := range decoys {
		objs = append(objs, d)
	}
	cs := fake.NewSimpleClientset(objs...)

	v := scaleValidator(t, WithRunID(runID))
	builder := ctrf.NewBuilder("aicr", "test", string(PhaseScale))
	builder.AddResult(&ctrf.ValidatorResult{Name: check, Phase: string(PhaseScale)})
	v.reclaimScaleLoad(t.Context(), cs, builder, check)

	list, err := cs.CoreV1().Namespaces().List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("List() = %v", err)
	}
	survived := make([]string, 0, len(list.Items))
	for _, ns := range list.Items {
		survived = append(survived, ns.Name)
	}
	slices.Sort(survived)
	for _, d := range decoys {
		if !slices.Contains(survived, d.Name) {
			t.Errorf("decoy namespace %q was deleted; survivors: %v", d.Name, survived)
		}
	}
	for _, name := range []string{owned, ownedIteration} {
		if slices.Contains(survived, name) {
			t.Errorf("owned namespace %q survived cleanup; survivors: %v", name, survived)
		}
	}
	// The lookalike is the only decoy the server-side selector returns at
	// all, so it is the only one the name test has to refuse — and refusing
	// it is reported, not silently swallowed.
	record := builder.Build().Results.Tests[0].Scale
	if record == nil || record.Cleanup != ctrf.ScaleCleanupResidue {
		t.Fatalf("cleanup record = %+v, want %q", record, ctrf.ScaleCleanupResidue)
	}
	if !slices.Equal(record.Residue, []string{"aicr-scale-lookalike"}) {
		t.Errorf("residue = %v, want the refused lookalike alone", record.Residue)
	}
}

// A cleanup state is recorded even when the pod emitted no record, and even
// when nothing was found: "clean" is a reading, and its absence would leave
// the operator unable to tell a clean run from an unexamined one.
func TestReclaimScaleLoadAlwaysRecordsAState(t *testing.T) {
	cs := fake.NewSimpleClientset()
	v := scaleValidator(t, WithRunID("20260101-000000-abcdef0123456789"))
	builder := ctrf.NewBuilder("aicr", "test", string(PhaseScale))
	builder.AddResult(&ctrf.ValidatorResult{Name: "ok", Phase: string(PhaseScale)})

	v.reclaimScaleLoad(t.Context(), cs, builder, "ok")

	record := builder.Build().Results.Tests[0].Scale
	if record == nil {
		t.Fatal("no scale record was created for a result the pod did not report one on")
	}
	if record.Cleanup != ctrf.ScaleCleanupClean {
		t.Errorf("cleanup = %q, want %q", record.Cleanup, ctrf.ScaleCleanupClean)
	}
}

// Cleanup is a fact about the cluster, not a judgement on the claim: a
// scenario that passed and left residue behind still passed, and conflating
// the two would turn a slow namespace deletion into a failed scale claim.
func TestReclaimScaleLoadDoesNotChangeTheVerdict(t *testing.T) {
	const runID = "20260101-000000-abcdef0123456789"
	cs := fake.NewSimpleClientset(scaleLoadNamespace("aicr-scale-lookalike", runID, "token", "ok", nil))
	v := scaleValidator(t, WithRunID(runID))
	builder := ctrf.NewBuilder("aicr", "test", string(PhaseScale))
	builder.AddResult(&ctrf.ValidatorResult{Name: "ok", Phase: string(PhaseScale)})

	v.reclaimScaleLoad(t.Context(), cs, builder, "ok")

	test := builder.Build().Results.Tests[0]
	if test.Status != ctrf.StatusPassed {
		t.Errorf("status = %q, want the verdict left alone", test.Status)
	}
	if test.Scale == nil || test.Scale.Cleanup != ctrf.ScaleCleanupResidue {
		t.Errorf("cleanup record = %+v, want %q", test.Scale, ctrf.ScaleCleanupResidue)
	}
	if !strings.Contains(test.Message, "aicr-scale-lookalike") {
		t.Errorf("message = %q, want it to name what was left behind", test.Message)
	}
}

// The scale phase is the one run whose Jobs mount no snapshot, so it writes
// no snapshot ConfigMap. The write is keyed on the parameter rather than on a
// nil snapshot: a non-scale run given no snapshot still mounts the ConfigMap,
// so skipping the write there would strand its pods.
func TestEnsureDataConfigMapsHonoursTheSnapshotParameter(t *testing.T) {
	const runID = "20260101-000000-abcdef0123456789"
	tests := []struct {
		name         string
		withSnapshot bool
		want         []string
	}{
		{
			name:         "a scale run writes the validation input alone",
			withSnapshot: false,
			want:         []string{defaults.ValidationConfigMapPrefix + runID},
		},
		{
			name:         "every other run writes both, even without a snapshot",
			withSnapshot: true,
			want: []string{
				defaults.SnapshotConfigMapPrefix + runID,
				defaults.ValidationConfigMapPrefix + runID,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := fake.NewSimpleClientset()
			v := New(WithRunID(runID), WithNamespace("aicr-validation"))

			if err := v.ensureDataConfigMaps(
				t.Context(), cs, nil, scaleRecipeInput("ok"), tt.withSnapshot,
			); err != nil {
				t.Fatalf("ensureDataConfigMaps() = %v", err)
			}
			list, err := cs.CoreV1().ConfigMaps(v.Namespace).List(t.Context(), metav1.ListOptions{})
			if err != nil {
				t.Fatalf("List() = %v", err)
			}
			names := make([]string, 0, len(list.Items))
			for _, cm := range list.Items {
				names = append(names, cm.Name)
			}
			slices.Sort(names)
			if !slices.Equal(names, tt.want) {
				t.Errorf("ConfigMaps = %v, want %v", names, tt.want)
			}
		})
	}
}

// The option copies the caller's map: a caller that reused it for a second
// run would otherwise change where the first run's Job was allowed to land,
// after the plan had been printed.
func TestWithScaleRunnerNodeSelectorCopies(t *testing.T) {
	selector := map[string]string{"pool": "cpu"}
	v := New(WithScaleRunnerNodeSelector(selector))
	selector["pool"] = "gpu"

	if got := v.ScaleRunnerNodeSelector["pool"]; got != "cpu" {
		t.Errorf("selector = %q, want the value at the time of the call", got)
	}
}

// ADR-033 requires a scale record to tell a runner that never started from
// one whose outcome is merely unknown, and the second pod observation is the
// only thing that can: without it an empty observation establishes nothing
// and every scale record reports "unknown" forever.
//
// The assertion is on the configuration rather than on a produced verdict,
// because never-started needs an observation that was established and never
// interrupted, and against a fake cluster whose Job is already complete when
// the wait begins the observer may be stopped before its first List returns.
func TestScaleDeployerObservesWhetherTheRunnerStarted(t *testing.T) {
	s := resolvedScaleScenario(t, "ok")
	v := scaleValidator(t, WithRunID("scale-observe"))

	if !v.scaleDeployer(fake.NewSimpleClientset(), nil, s).ObservesExecution() {
		t.Error("the scale Job does not observe its pods, so no scenario can report never-started")
	}
}

// Scenarios run one after another, in recipe order, and each one's load is
// reclaimed before the next begins: two scenarios applying load at once
// measure each other. The reclaim is keyed on the scenario, so one
// scenario's cleanup must never reach another's load.
func TestRunScalePhaseReclaimsEachScenariosOwnLoad(t *testing.T) {
	const runID = "20260101-000000-abcdef0123456789"
	const token = "token-0123456789"
	first := resolvedScaleScenario(t, "ok")
	second := resolvedScaleScenario(t, "restarts-alpha")

	cs := completingJobClient(t)
	for _, check := range []string{first.entry.Name, second.entry.Name} {
		ns := scaleLoadNamespace(v1.ScaleLoadNamespace(runID, check, 0), runID, token, check, nil)
		if err := cs.Tracker().Add(ns); err != nil {
			t.Fatal(err)
		}
	}
	v := scaleValidator(t, WithRunID(runID), WithCleanup(true))

	result, err := v.runScalePhase(t.Context(), cs, nil, []scaleScenario{first, second})
	if err != nil {
		t.Fatalf("runScalePhase() = %v", err)
	}

	tests := result.Report.Results.Tests
	if len(tests) != 2 {
		t.Fatalf("report lists %d tests, want one per scenario", len(tests))
	}
	for i, want := range []string{first.entry.Name, second.entry.Name} {
		if tests[i].Name != want {
			t.Errorf("test %d = %q, want %q: scenarios report in recipe order", i, tests[i].Name, want)
		}
		if tests[i].Scale == nil || tests[i].Scale.Cleanup != ctrf.ScaleCleanupClean {
			t.Errorf("%s cleanup = %+v, want %q", want, tests[i].Scale, ctrf.ScaleCleanupClean)
		}
	}

	list, err := cs.CoreV1().Namespaces().List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("List() = %v", err)
	}
	for _, ns := range list.Items {
		t.Errorf("load namespace %q survived the phase", ns.Name)
	}

	jobs := 0
	for _, a := range cs.Actions() {
		if _, ok := a.(clienttesting.PatchAction); ok && a.GetResource().Resource == "jobs" {
			jobs++
		}
	}
	if jobs != 2 {
		t.Errorf("applied %d Jobs, want one per scenario", jobs)
	}
}

// A run that disables cleanup takes no inventory, and not knowing is the one
// thing a cleanup state must never report as nothing.
func TestRunScalePhaseReportsNoInventoryWhenCleanupIsDisabled(t *testing.T) {
	s := resolvedScaleScenario(t, "ok")
	cs := completingJobClient(t)
	v := scaleValidator(t, WithRunID("scale-retain"), WithCleanup(false))

	result, err := v.runScalePhase(t.Context(), cs, nil, []scaleScenario{s})
	if err != nil {
		t.Fatalf("runScalePhase() = %v", err)
	}
	record := result.Report.Results.Tests[0].Scale
	if record == nil || record.Cleanup != ctrf.ScaleCleanupUnreadable {
		t.Fatalf("cleanup = %+v, want %q", record, ctrf.ScaleCleanupUnreadable)
	}
	if !strings.Contains(result.Report.Results.Tests[0].Message, "took no inventory") {
		t.Errorf("message = %q, want it to say no inventory was taken", result.Report.Results.Tests[0].Message)
	}
}

// A live scale run writes the validation ConfigMap its Jobs mount and no
// snapshot ConfigMap: the scale Job plan mounts none, so writing one would
// leave a per-run object nothing reads -- and a Job mounting a ConfigMap that
// was never written waits on a volume that does not exist.
func TestRunScaleWritesScenariosAndNoSnapshot(t *testing.T) {
	s := resolvedScaleScenario(t, "ok")
	cs := completingJobClient(t)
	// The fake has no server-side apply, which prepareCluster uses for the
	// namespace and the per-run RBAC.
	cs.PrependReactor("patch", "*", func(a clienttesting.Action) (bool, runtime.Object, error) {
		pa, ok := a.(clienttesting.PatchAction)
		if !ok || pa.GetPatchType() != types.ApplyPatchType {
			return false, nil, nil
		}
		var obj runtime.Object
		switch pa.GetResource().Resource {
		case "namespaces":
			obj = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: pa.GetName()}}
		case "serviceaccounts":
			obj = &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: pa.GetName(), Namespace: pa.GetNamespace()}}
		case "clusterrolebindings":
			obj = &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: pa.GetName()}}
		default:
			return false, nil, nil
		}
		_ = cs.Tracker().Create(pa.GetResource(), obj, pa.GetNamespace())
		return true, obj, nil
	})
	v := scaleValidator(t, WithRunID("scale-live"), WithCleanup(false), WithKubeconfig("in-memory"))
	v.kubeClientFactory = func(string) (kubernetes.Interface, error) { return cs, nil }

	input := scaleRecipeInput(s.entry.Name)
	result, err := v.runScale(t.Context(), []scaleScenario{s}, input)
	if err != nil {
		t.Fatalf("runScale() = %v", err)
	}
	if result == nil || len(result.Report.Results.Tests) != 1 {
		t.Fatalf("result = %+v, want one test", result)
	}

	written, err := cs.CoreV1().ConfigMaps(v.Namespace).List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("List() = %v", err)
	}
	var validation *corev1.ConfigMap
	for i := range written.Items {
		cm := &written.Items[i]
		if strings.HasPrefix(cm.Name, defaults.SnapshotConfigMapPrefix) {
			t.Errorf("a snapshot ConfigMap %q was written for a phase whose Jobs mount none", cm.Name)
		}
		if strings.HasPrefix(cm.Name, defaults.ValidationConfigMapPrefix) {
			validation = cm
		}
	}
	if validation == nil {
		t.Fatal("no validation ConfigMap was written, so the Jobs would find no scenario")
	}
	// Read it back the way the pod does, so the transport is tested and not
	// a decoder this test chose.
	path := filepath.Join(t.TempDir(), "validation.yaml")
	for _, data := range validation.Data {
		if writeErr := os.WriteFile(path, []byte(data), 0o600); writeErr != nil {
			t.Fatal(writeErr)
		}
	}
	mountedPtr, err := serializer.FromFile[v1.ValidationInput](path)
	if err != nil {
		t.Fatalf("the validation input the Jobs mount does not load: %v", err)
	}
	mounted := *mountedPtr
	if mounted.InputVersion < v1.ScaleScenarioInputVersion {
		t.Errorf("inputVersion = %d, want at least %d", mounted.InputVersion, v1.ScaleScenarioInputVersion)
	}
	got, err := v1.RequireScaleScenario(&mounted, s.entry.Name)
	if err != nil {
		t.Fatalf("the scenario the Jobs would read does not survive transport: %v", err)
	}
	if digest, _ := v1.ScaleDefinitionDigest(got); digest != s.digest {
		t.Errorf("transported digest = %q, want %q", digest, s.digest)
	}
}

// An unusable runner node selector is a caller's mistake, and the preflight
// is where a caller's mistakes are reported: BuildScaleJobPlan would reject
// it too, but only after the namespace, the per-run RBAC and the ConfigMap
// exist and an operator has been shown a plan block saying the run proceeds.
func TestScaleRejectsAnUnusableRunnerNodeSelectorOffline(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("*", "*", func(a clienttesting.Action) (bool, runtime.Object, error) {
		t.Errorf("%s reached the cluster", a.GetVerb())
		return false, nil, nil
	})
	v := scaleValidator(t, WithRunID("scale-selector"), WithKubeconfig("in-memory"),
		WithScaleRunnerNodeSelector(map[string]string{"bad key": "x"}))
	v.kubeClientFactory = func(string) (kubernetes.Interface, error) { return cs, nil }

	_, err := v.ValidatePhases(t.Context(), []Phase{PhaseScale}, scaleRecipeInput("ok"), nil)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "scale runner node selector")
	if len(cs.Actions()) != 0 {
		t.Errorf("cluster actions = %v, want none", cs.Actions())
	}
}

// A scale run that errors after it has reported still returns its report: it
// is the only record of what the run did to the cluster, and ValidatePhase is
// the single-phase entry point a scale-only caller uses.
func TestValidatePhaseKeepsThePartialScaleReport(t *testing.T) {
	cs := completingJobClient(t)
	cs.PrependReactor("patch", "*", func(a clienttesting.Action) (bool, runtime.Object, error) {
		pa, ok := a.(clienttesting.PatchAction)
		if !ok || pa.GetPatchType() != types.ApplyPatchType {
			return false, nil, nil
		}
		var obj runtime.Object
		switch pa.GetResource().Resource {
		case "namespaces":
			obj = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: pa.GetName()}}
		case "serviceaccounts":
			obj = &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: pa.GetName(), Namespace: pa.GetNamespace()}}
		case "clusterrolebindings":
			obj = &rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: pa.GetName()}}
		default:
			return false, nil, nil
		}
		_ = cs.Tracker().Create(pa.GetResource(), obj, pa.GetNamespace())
		return true, obj, nil
	})
	// The run reports, and then its own cleanup fails.
	cs.PrependReactor("delete", "clusterrolebindings", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, stderrors.New("the binding could not be revoked")
	})
	v := scaleValidator(t, WithRunID("scale-partial"), WithCleanup(true), WithKubeconfig("in-memory"))
	v.kubeClientFactory = func(string) (kubernetes.Interface, error) { return cs, nil }

	result, err := v.ValidatePhase(t.Context(), PhaseScale, scaleRecipeInput("ok"), nil)
	if err == nil {
		t.Fatal("the failed cleanup was not reported")
	}
	if result == nil {
		t.Fatal("the scale report was dropped with the error, leaving no record of what the run did")
	}
	if len(result.Report.Results.Tests) != 1 {
		t.Errorf("report lists %d tests, want the scenario that ran", len(result.Report.Results.Tests))
	}
}

// A Job whose apply fails produces no capture, so neither hook runs. The
// scenario still owes the four orchestrator-owned fields and a cleanup
// state: the apply may have persisted before its response was lost, so its
// load may exist and nothing read for it. Cleanup is omitempty, so an unset
// state would be absent from the report rather than visibly unknown.
func TestRunScalePhaseStampsAScenarioWhoseJobNeverDeployed(t *testing.T) {
	s := resolvedScaleScenario(t, "ok")
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("patch", "jobs", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, stderrors.New("apply refused")
	})
	// Cleanup stays on: the no-inventory branch would otherwise set the
	// cleanup state itself and the stamp would prove nothing.
	v := scaleValidator(t, WithRunID("scale-nodeploy"), WithCleanup(true))

	result, err := v.runScalePhase(t.Context(), cs, nil, []scaleScenario{s})
	if err != nil {
		t.Fatalf("runScalePhase() = %v", err)
	}
	record := result.Report.Results.Tests[0].Scale
	if record == nil {
		t.Fatal("no scale record was stamped for a scenario whose Job never deployed")
	}
	if record.DefinitionDigest != s.digest {
		t.Errorf("digest = %q, want %q", record.DefinitionDigest, s.digest)
	}
	if record.Execution != ctrf.ScaleExecutionUnknown {
		t.Errorf("execution = %q, want %q", record.Execution, ctrf.ScaleExecutionUnknown)
	}
	if record.Cleanup != ctrf.ScaleCleanupUnreadable {
		t.Errorf("cleanup = %q, want %q", record.Cleanup, ctrf.ScaleCleanupUnreadable)
	}
}

// An interrupted apply never reaches the stamp after the loop: onInterrupt
// returns the partial phase. A scenario cut short is where "the claim was
// not evaluated" most needs saying, so it is stamped there too.
func TestRunScalePhaseStampsAScenarioWhoseApplyWasInterrupted(t *testing.T) {
	s := resolvedScaleScenario(t, "ok")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("patch", "jobs", func(clienttesting.Action) (bool, runtime.Object, error) {
		// Canceled during the apply, not before it: the loop top would
		// otherwise return before any Job was attempted.
		cancel()
		return true, nil, stderrors.New("apply interrupted")
	})
	v := scaleValidator(t, WithRunID("scale-cut"), WithCleanup(false))

	result, _ := v.runScalePhase(ctx, cs, nil, []scaleScenario{s})
	if result == nil || len(result.Report.Results.Tests) == 0 {
		t.Fatal("an interrupted run reported no partial result")
	}
	record := result.Report.Results.Tests[0].Scale
	if record == nil {
		t.Fatal("no scale record was stamped for an interrupted apply")
	}
	if record.DefinitionDigest != s.digest {
		t.Errorf("digest = %q, want %q", record.DefinitionDigest, s.digest)
	}
	if record.Runner.Type != s.entry.Runner.Type {
		t.Errorf("runner = %q, want %q", record.Runner.Type, s.entry.Runner.Type)
	}
	if record.Execution != ctrf.ScaleExecutionUnknown {
		t.Errorf("execution = %q, want %q", record.Execution, ctrf.ScaleExecutionUnknown)
	}
}

// TestInterruptedNoCleanupRunKeepsItsLoad pins that --no-cleanup means the
// same thing on both paths. afterTermination is gated on Cleanup, so an
// uninterrupted run leaves the load for a person to look at; an interrupt
// must not quietly delete the one thing the operator asked to keep, on the
// run where the evidence matters most.
func TestInterruptedNoCleanupRunKeepsItsLoad(t *testing.T) {
	s := resolvedScaleScenario(t, "ok")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("patch", "jobs", func(clienttesting.Action) (bool, runtime.Object, error) {
		cancel()
		return true, nil, stderrors.New("apply interrupted")
	})
	var deleted []string
	cs.PrependReactor("delete", "namespaces", func(a clienttesting.Action) (bool, runtime.Object, error) {
		deleted = append(deleted, a.(clienttesting.DeleteAction).GetName())
		return true, nil, nil
	})
	v := scaleValidator(t, WithRunID("scale-keep"), WithCleanup(false))

	result, _ := v.runScalePhase(ctx, cs, nil, []scaleScenario{s})
	if len(deleted) > 0 {
		t.Errorf("deleted %v, want nothing: --no-cleanup leaves the load for inspection", deleted)
	}
	if result == nil || len(result.Report.Results.Tests) == 0 {
		t.Fatal("an interrupted run reported no partial result")
	}
	record := result.Report.Results.Tests[0].Scale
	if record == nil || record.Cleanup != ctrf.ScaleCleanupUnreadable {
		t.Errorf("cleanup = %v, want %q: not knowing is never reported as nothing", record, ctrf.ScaleCleanupUnreadable)
	}
}
