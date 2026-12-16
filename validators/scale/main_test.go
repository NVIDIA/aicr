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
	"fmt"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	fakediscovery "k8s.io/client-go/discovery/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/validator/ctrf"
	v1 "aicr.run/pkg/validator/v1"
	"aicr.run/validators"
)

const (
	testRunID    = "run-0123456789abcdef"
	testScenario = "controller-stability"
)

// newTestContext builds the validator Context a check runs under, with a fake
// cluster holding objects. The snapshot stays nil: the scale phase runs
// without one.
func newTestContext(t *testing.T, refs []recipe.ComponentRef, objects ...runtime.Object) *validators.Context {
	t.Helper()
	clientset := k8sfake.NewSimpleClientset(objects...)
	input := v1.NewValidationInput()
	input.ComponentRefs = refs
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	return &validators.Context{
		Ctx:             ctx,
		Cancel:          cancel,
		Clientset:       clientset,
		ValidationInput: input,
		Namespace:       "aicr-validation",
	}
}

// serveKinds registers the API resources the restriction checks read. name is
// the plural resource and namespaced says whether deleting a namespace
// reclaims it.
func serveKinds(t *testing.T, c *validators.Context, groupVersion string, kinds map[string]bool) {
	t.Helper()
	disc, ok := c.Clientset.Discovery().(*fakediscovery.FakeDiscovery)
	if !ok {
		t.Fatalf("discovery is %T, want the fake", c.Clientset.Discovery())
	}
	list := &metav1.APIResourceList{GroupVersion: groupVersion}
	for kind, namespaced := range kinds {
		list.APIResources = append(list.APIResources, metav1.APIResource{
			Name:       kind + "s",
			Kind:       kind,
			Namespaced: namespaced,
		})
	}
	disc.Resources = append(disc.Resources, list)
}

// newTestRun builds a run over entry, with the fake cluster serving a
// namespaced Pod kind unless the caller registers something else.
func newTestRun(t *testing.T, entry v1.ScaleEntry, refs []recipe.ComponentRef, objects ...runtime.Object) *scaleRun {
	t.Helper()
	c := newTestContext(t, refs, objects...)
	serveKinds(t, c, "v1", map[string]bool{"Pod": true, "Namespace": false})
	t.Setenv(runIDEnv, testRunID)
	run, err := newScaleRun(c, v1.NewScaleDefinition(entry, "", nil))
	if err != nil {
		t.Fatalf("newScaleRun: %v", err)
	}
	return run
}

// baseEntry is a minimal well-formed scenario: one create-only job of one
// inline Pod template.
func baseEntry() v1.ScaleEntry {
	return v1.ScaleEntry{
		Name:              testScenario,
		Timeout:           10 * time.Minute,
		Runner:            v1.ScaleRunner{Type: v1.ScaleRunnerKubeBurner, Config: runnerConfigMap(podTemplate)},
		DisruptiveActions: []v1.DisruptiveAction{},
	}
}

const podTemplate = "apiVersion: v1\nkind: Pod\nmetadata:\n  name: load-{{.Replica}}\nspec:\n  containers: []\n"

func runnerConfigMap(template string) map[string]any {
	return map[string]any{
		"jobs": []any{
			map[string]any{
				"name":       "create-pods",
				"iterations": 2,
				"objects": []any{
					map[string]any{"replicas": 1, "template": template},
				},
			},
		},
	}
}

// A scenario with no pass condition could not be made to fail by anything it
// observes, so a run of it would report a pass for a cluster that
// demonstrated nothing. The pod refuses it rather than trusting the catalog
// to have done so.
func TestAScenarioWithNoPassConditionIsRefused(t *testing.T) {
	entry := baseEntry()
	entry.Observations = []v1.ScaleObservation{
		{Name: "pods", Kind: v1.ScaleObservationPodLifecycle, ComponentRef: "gpu-operator"},
	}
	run := newTestRun(t, entry, []recipe.ComponentRef{{Name: "gpu-operator", Namespace: "gpu-operator"}})

	t.Setenv(scenarioEnv, testScenario)
	restore := loadScenario
	t.Cleanup(func() { loadScenario = restore })
	loadScenario = func(*validators.Context, string) (v1.ScaleDefinition, error) {
		return run.def, nil
	}
	errorstest.WantError(t, runKubeBurner(run.ctx), errors.ErrCodeInvalidRequest, "no pass condition")
}

// A run must be able to name the namespaces it creates, because `aicr sweep`
// A run must be able to name the namespaces it creates, because `aicr sweep`
// reclaims them by reconstructing that name from the run ID.
func TestNewScaleRunRequiresARunID(t *testing.T) {
	c := newTestContext(t, nil)
	t.Setenv(runIDEnv, "")
	_, err := newScaleRun(c, v1.NewScaleDefinition(baseEntry(), "", nil))
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, runIDEnv)
}

// The namespace a run derives is one `aicr sweep` accepts, which is what
// makes an interrupted run recoverable.
func TestScaleRunDerivesASweepableNamespace(t *testing.T) {
	run := newTestRun(t, baseEntry(), nil)
	if !v1.IsScaleLoadNamespace(run.namespace, testRunID, testScenario) {
		t.Errorf("namespace %q does not reconstruct for run %q check %q", run.namespace, testRunID, testScenario)
	}
	if !ownedNamespace(run.namespace, testRunID, testScenario) {
		t.Errorf("ownedNamespace(%q) = false", run.namespace)
	}
	if ownedNamespace("kube-system", testRunID, testScenario) {
		t.Error("ownedNamespace accepted a namespace this run did not derive")
	}
}

// The check reads the scenario the orchestrator sent, and refuses rather than
// invent one: the definition is what the digest binds and what says which
// objects the run may create and which workloads it may restart.
func TestScenarioFromInput(t *testing.T) {
	entry := v1.ScaleEntry{
		Name:              testScenario,
		Timeout:           30 * time.Minute,
		Runner:            v1.ScaleRunner{Type: v1.ScaleRunnerKubeBurner},
		DisruptiveActions: []v1.DisruptiveAction{},
	}
	def := v1.NewScaleDefinition(entry, "", nil)
	digest, err := v1.ScaleDefinitionDigest(def)
	if err != nil {
		t.Fatalf("ScaleDefinitionDigest() = %v", err)
	}

	tests := []struct {
		name    string
		prepare func(*v1.ValidationInput)
		want    string
	}{
		{"carried scenario", func(in *v1.ValidationInput) {
			in.InputVersion = v1.ScaleScenarioInputVersion
			in.Catalog = &v1.CatalogInputs{ScaleScenarios: []v1.ScaleScenarioInput{
				{Name: testScenario, Definition: def, DefinitionDigest: digest},
			}}
		}, ""},
		{"an input that predates scale scenarios", func(*v1.ValidationInput) {},
			fmt.Sprintf("needs version %d", v1.ScaleScenarioInputVersion)},
		{"an input carrying another scenario", func(in *v1.ValidationInput) {
			in.InputVersion = v1.ScaleScenarioInputVersion
			in.Catalog = &v1.CatalogInputs{ScaleScenarios: []v1.ScaleScenarioInput{
				{Name: "other", Definition: def, DefinitionDigest: digest},
			}}
		}, testScenario},
		{"a definition that changed in transit", func(in *v1.ValidationInput) {
			changed := def
			changed.Entry.Timeout = time.Hour
			in.InputVersion = v1.ScaleScenarioInputVersion
			in.Catalog = &v1.CatalogInputs{ScaleScenarios: []v1.ScaleScenarioInput{
				{Name: testScenario, Definition: changed, DefinitionDigest: digest},
			}}
		}, "the definition changed between resolution and this Job"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestContext(t, nil)
			tt.prepare(c.ValidationInput)
			got, err := scenarioFromInput(c, testScenario)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("scenarioFromInput() = %v", err)
				}
				if got.Entry.Name != testScenario {
					t.Errorf("definition is for %q, want %q", got.Entry.Name, testScenario)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
		})
	}
}

// The image dispatches on the runner type, so a scenario naming a runner it
// does not ship never runs the wrong one.
func TestScaleRunnersCoverEveryRunnerThisBuildDeclares(t *testing.T) {
	runners := scaleRunners()
	for _, declared := range v1.ScaleRunnerTypes() {
		if _, ok := runners[declared]; !ok {
			t.Errorf("no entry point for declared runner %q", declared)
		}
	}
	if len(runners) != len(v1.ScaleRunnerTypes()) {
		t.Errorf("the image ships %d runners, the build declares %d", len(runners), len(v1.ScaleRunnerTypes()))
	}
}

// A Job with no scenario name has nothing to run, and the scenario it was
// given must be the one it loaded.
func TestRunKubeBurnerRejectsAMissingOrMismatchedScenario(t *testing.T) {
	tests := []struct {
		name     string
		scenario string
		loaded   string
		want     string
	}{
		{name: "no scenario named", scenario: "", want: scenarioEnv},
		{name: "a definition for another scenario", scenario: testScenario, loaded: "other", want: "other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestContext(t, nil)
			t.Setenv(scenarioEnv, tt.scenario)
			t.Setenv(runIDEnv, testRunID)
			restore := loadScenario
			t.Cleanup(func() { loadScenario = restore })
			loadScenario = func(*validators.Context, string) (v1.ScaleDefinition, error) {
				entry := baseEntry()
				entry.Name = tt.loaded
				return v1.NewScaleDefinition(entry, "", nil), nil
			}
			err := runKubeBurner(c)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
		})
	}
}

// A scenario whose prerequisite does not hold was never evaluated, so it is
// skipped with the reason rather than failed: a cluster that cannot run a
// scenario has not disproved its claim (ADR-033).
func TestUnmetPrerequisiteSkips(t *testing.T) {
	entry := baseEntry()
	entry.Prerequisites = []v1.ScalePrerequisite{
		{Kind: v1.ScalePrerequisiteComponentReady, ComponentRef: "gpu-operator"},
	}
	refs := []recipe.ComponentRef{{Name: "gpu-operator", Namespace: "gpu-operator"}}
	run := newTestRun(t, entry, refs)

	reason, unmet, err := run.unmetPrerequisite()
	if err != nil {
		t.Fatalf("unmetPrerequisite: %v", err)
	}
	if !unmet {
		t.Fatal("unmet = false, want true when the component has no pod")
	}
	if reason == "" {
		t.Error("the skip carries no reason")
	}
}

// The snapshot prerequisite names a capability no release has. It is rejected
// by name rather than silently running without the snapshot it asked for.
func TestSnapshotPrerequisiteIsRejected(t *testing.T) {
	entry := baseEntry()
	entry.Prerequisites = []v1.ScalePrerequisite{{Kind: v1.ScalePrerequisiteSnapshot}}
	run := newTestRun(t, entry, nil)

	_, _, err := run.unmetPrerequisite()
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "3253")
}

// An unreadable cluster is not an unmet prerequisite: reporting it as one
// would turn a broken connection into a skipped claim.
func TestComponentPrerequisiteNeedsANamespace(t *testing.T) {
	entry := baseEntry()
	entry.Prerequisites = []v1.ScalePrerequisite{
		{Kind: v1.ScalePrerequisiteComponentReady, ComponentRef: "absent"},
	}
	run := newTestRun(t, entry, nil)

	_, unmet, err := run.unmetPrerequisite()
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "absent")
	if unmet {
		t.Error("unmet = true, want false: the scenario was rejected, not skipped")
	}
}

// A prerequisite whose component is ready lets the scenario run.
func TestReadyComponentPrerequisiteHolds(t *testing.T) {
	entry := baseEntry()
	entry.Prerequisites = []v1.ScalePrerequisite{
		{Kind: v1.ScalePrerequisiteComponentReady, ComponentRef: "gpu-operator"},
		{Kind: v1.ScalePrerequisiteAPIGroupServed, APIGroup: ""},
	}
	refs := []recipe.ComponentRef{{Name: "gpu-operator", Namespace: "gpu-operator"}}
	run := newTestRun(t, entry, refs, readyPod("gpu-operator", "controller"))
	disc, ok := run.ctx.Clientset.Discovery().(*fakediscovery.FakeDiscovery)
	if !ok {
		t.Fatalf("discovery is %T, want the fake", run.ctx.Clientset.Discovery())
	}
	disc.Resources = append(disc.Resources, &metav1.APIResourceList{GroupVersion: "v1"})

	reason, unmet, err := run.unmetPrerequisite()
	if err != nil {
		t.Fatalf("unmetPrerequisite: %v", err)
	}
	if unmet {
		t.Errorf("unmet = true (%s), want false", reason)
	}
}

func readyPod(namespace, name string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
}

// TestObserveAfterActions covers the wait that makes a disruption
// measurable, including the case the window exists to rule out: a run that
// stopped watching before the effect could arrive must not reach the
// conditions, because the observers would report a complete observation of a
// period in which nothing had happened yet.
func TestObserveAfterActions(t *testing.T) {
	issued := []ctrf.ScaleActionResult{{Operation: "restart", Target: "ns/Deployment/d", IssuedAt: "2026-01-01T00:00:00Z"}}
	refused := []ctrf.ScaleActionResult{{Operation: "restart", Target: "ns/Deployment/d"}}

	tests := []struct {
		name     string
		window   time.Duration
		actions  []ctrf.ScaleActionResult
		dead     bool
		wantErr  bool
		wantCode errors.ErrorCode
	}{
		{"a window with an issued action is waited out", time.Millisecond, issued, false, false, ""},
		{"no window is not waited on", 0, issued, false, false, ""},
		{"no action issued is nothing to wait for", time.Hour, refused, false, false, ""},
		{"no action at all is nothing to wait for", time.Hour, nil, false, false, ""},
		{"an expired deadline cuts the window short", time.Hour, issued, true, true, errors.ErrCodeTimeout},
		{"an interrupted run cuts the window short", time.Hour, issued, true, true, errors.ErrCodeCanceled},
		// A dead context must not turn a run with nothing to watch into a
		// failure: the guard is read before the wait, not after it.
		{"a dead context with no action issued is still no wait", time.Hour, refused, true, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.dead {
				if tt.wantCode == errors.ErrCodeTimeout {
					// A deadline that has already passed, which is what the
					// check's own timeout expiring looks like from here.
					var deadlined context.CancelFunc
					ctx, deadlined = context.WithDeadline(ctx, time.Now().Add(-time.Second))
					defer deadlined()
				} else {
					cancel()
				}
			}
			r := &scaleRun{
				ctx:    &validators.Context{Ctx: ctx, Cancel: cancel},
				def:    v1.ScaleDefinition{Entry: v1.ScaleEntry{ObservationWindow: tt.window}},
				result: &ctrf.ScaleResult{},
			}
			// Passed in rather than read from r.result: the replacement
			// observers do not fill Actions until the window has closed.
			err := r.observeAfterActions(tt.actions)
			if (err != nil) != tt.wantErr {
				t.Fatalf("observeAfterActions() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				errorstest.WantReportedCode(t, err, tt.wantCode)
			}
		})
	}
}

// TestTargetsMatchActions covers the gate between the entry the pod
// validates and the targets it actually disrupts. The dangerous direction is
// a definition that disrupts LESS than it declares: that run reaches the
// conditions with an untouched cluster, which reads as a pass.
func TestTargetsMatchActions(t *testing.T) {
	action := v1.DisruptiveAction{
		Operation: v1.ScaleOperationRestart,
		Target:    "component:nfd/Deployment/nfd-master",
	}
	resolved := v1.ResolvedScaleTarget{
		Operation:    v1.ScaleOperationRestart,
		ComponentRef: "nfd",
		Namespace:    "node-feature-discovery",
		Kind:         v1.ScaleTargetDeployment,
		Name:         "nfd-master",
	}
	second := action
	second.Target = "component:nfd/Deployment/nfd-worker"
	secondResolved := resolved
	secondResolved.Name = "nfd-worker"

	tests := []struct {
		name    string
		actions []v1.DisruptiveAction
		targets []v1.ResolvedScaleTarget
		want    string
	}{
		{"a matching pair", []v1.DisruptiveAction{action}, []v1.ResolvedScaleTarget{resolved}, ""},
		{"no actions and no targets", nil, nil, ""},
		{"in declaration order", []v1.DisruptiveAction{action, second},
			[]v1.ResolvedScaleTarget{resolved, secondResolved}, ""},
		{"an action with no target resolved", []v1.DisruptiveAction{action}, nil,
			"resolves 0 disruptive targets for 1 declared actions"},
		{"a truncated target list", []v1.DisruptiveAction{action, second},
			[]v1.ResolvedScaleTarget{resolved}, "resolves 1 disruptive targets for 2 declared actions"},
		{"a target the entry never declared", nil, []v1.ResolvedScaleTarget{resolved},
			"resolves 1 disruptive targets for 0 declared actions"},
		{"a target swapped for another workload", []v1.DisruptiveAction{action},
			[]v1.ResolvedScaleTarget{secondResolved}, "disruptiveActions[0] declares"},
		{"targets out of declaration order", []v1.DisruptiveAction{action, second},
			[]v1.ResolvedScaleTarget{secondResolved, resolved}, "resolved target 0 is"},
		{"a target under another component", []v1.DisruptiveAction{action},
			[]v1.ResolvedScaleTarget{{
				Operation: v1.ScaleOperationRestart, ComponentRef: "other",
				Namespace: "other", Kind: v1.ScaleTargetDeployment, Name: "nfd-master",
			}}, "resolved target 0 is"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			def := v1.ScaleDefinition{
				Entry:   v1.ScaleEntry{DisruptiveActions: tt.actions},
				Targets: tt.targets,
			}
			err := targetsMatchActions(def)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("targetsMatchActions() = %v, want nil", err)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
		})
	}
}

// TestUnissuedActionsFailTheRun is the issue-time half of what
// TestTargetsMatchActions covers at definition time. issueActions records a
// refused or failed action and lets the run continue, so without this the
// conditions would be evaluated over a cluster that was disrupted less than
// the scenario declared — and an undisrupted cluster reports no restarts and
// no OOM kills, which is what a passing scenario looks like.
func TestUnissuedActionsFailTheRun(t *testing.T) {
	issued := ctrf.ScaleActionResult{
		Operation: "restart",
		Target:    "ns/Deployment/alpha",
		IssuedAt:  "2026-12-21T00:00:00Z",
	}
	refused := ctrf.ScaleActionResult{Operation: "restart", Target: "ns/Deployment/beta"}

	for _, tt := range []struct {
		name    string
		actions []ctrf.ScaleActionResult
		wantErr string
	}{
		{"no action declared", nil, ""},
		{"every action issued", []ctrf.ScaleActionResult{issued, issued}, ""},
		{"one of two refused", []ctrf.ScaleActionResult{issued, refused},
			"1 of 2 disruptive actions were never issued (restart ns/Deployment/beta)"},
		{"every action refused", []ctrf.ScaleActionResult{refused, refused},
			"2 of 2 disruptive actions were never issued"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := unissuedActionsError(tt.actions)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unissuedActionsError() = %v, want nil", err)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInternal, tt.wantErr)
		})
	}
}
