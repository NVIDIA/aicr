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

package v1

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/validator/labels"
)

func scaleJobOptions() ScaleJobOptions {
	return ScaleJobOptions{
		Image:          "ghcr.io/nvidia/aicr-validators/scale:latest",
		RunID:          "20260101-000000-abcdef0123456789",
		Namespace:      "aicr-validation",
		ServiceAccount: "aicr-validator-20260101",
	}
}

func buildScalePlan(t *testing.T, mutate func(*ScaleEntry, *ScaleJobOptions)) JobPlan {
	t.Helper()
	entry, opts := validScaleEntry(), scaleJobOptions()
	if mutate != nil {
		mutate(&entry, &opts)
	}
	plan, err := BuildScaleJobPlan(entry, opts)
	if err != nil {
		t.Fatalf("BuildScaleJobPlan() = %v", err)
	}
	return plan
}

func envValue(plan JobPlan, name string) (string, bool) {
	for _, e := range plan.Env {
		if e.Name == name {
			return e.Value, true
		}
	}
	return "", false
}

// A scale Job mounts no snapshot and declares there is none. Leaving
// AICR_SNAPSHOT_PATH out instead would make the container fall back to the
// mounted path and fail on a file no scale Job writes.
func TestBuildScaleJobPlanIsSnapshotFree(t *testing.T) {
	plan := buildScalePlan(t, nil)

	for _, v := range plan.Volumes {
		if v.Name == "snapshot" {
			t.Error("the scale Job plan carries a snapshot volume")
		}
	}
	for _, m := range plan.VolumeMounts {
		if m.Name == "snapshot" {
			t.Error("the scale Job plan carries a snapshot mount")
		}
	}
	if len(plan.Volumes) != 1 || plan.Volumes[0].Name != "validation" {
		t.Errorf("volumes = %+v, want the validation ConfigMap alone", plan.Volumes)
	}
	path, declared := envValue(plan, SnapshotPathEnv)
	if !declared {
		t.Fatalf("%s is absent, so the container would fall back to the mounted path", SnapshotPathEnv)
	}
	if path != "" {
		t.Errorf("%s = %q, want the empty string that declares no snapshot", SnapshotPathEnv, path)
	}
}

// The generic scheduling inputs are rejected by a scale run and must never
// reach the load: a scenario that confined its own load would be measuring
// one node, not the cluster.
func TestBuildScaleJobPlanForwardsNoSchedulingInputs(t *testing.T) {
	plan := buildScalePlan(t, func(_ *ScaleEntry, o *ScaleJobOptions) {
		o.RunnerNodeSelector = map[string]string{"kubernetes.io/hostname": "runner-node"}
	})
	for _, name := range []string{"AICR_NODE_SELECTOR", "AICR_TOLERATIONS"} {
		if value, found := envValue(plan, name); found {
			t.Errorf("%s = %q, want it absent from a scale Job", name, value)
		}
	}
}

// The runner node selector is a hard constraint, not a preference: a
// preference the scheduler declined would place a disruptive runner on the
// nodes under test, which is the one outcome the selector exists to prevent.
func TestBuildScaleJobPlanRunnerNodeSelectorIsRequired(t *testing.T) {
	plan := buildScalePlan(t, func(_ *ScaleEntry, o *ScaleJobOptions) {
		o.RunnerNodeSelector = map[string]string{"pool": "cpu", "zone": "a"}
	})
	na := plan.Affinity.NodeAffinity
	if na == nil || na.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		t.Fatalf("affinity = %+v, want a required node affinity", plan.Affinity)
	}
	if len(na.PreferredDuringSchedulingIgnoredDuringExecution) != 0 {
		t.Errorf("preferred terms = %+v, want the selector to replace the prefer-CPU default",
			na.PreferredDuringSchedulingIgnoredDuringExecution)
	}
	terms := na.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) != 1 || len(terms[0].MatchExpressions) != 2 {
		t.Fatalf("terms = %+v, want one term with both requirements", terms)
	}
	for i, want := range []corev1.NodeSelectorRequirement{
		{Key: "pool", Operator: corev1.NodeSelectorOpIn, Values: []string{"cpu"}},
		{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{"a"}},
	} {
		got := terms[0].MatchExpressions[i]
		if got.Key != want.Key || got.Operator != want.Operator ||
			len(got.Values) != 1 || got.Values[0] != want.Values[0] {

			t.Errorf("matchExpressions[%d] = %+v, want %+v", i, got, want)
		}
	}
}

// Without a selector the runner is scheduled like any other orchestrator pod.
// It gets no tolerations: a disruptive runner must not land on a tainted node
// by accident, and a Pending Job on a fully tainted cluster is the honest
// failure (ADR-033 phase-two decision Q6).
func TestBuildScaleJobPlanSchedulesNormallyWithoutASelector(t *testing.T) {
	plan := buildScalePlan(t, nil)
	if len(plan.Tolerations) != 0 {
		t.Errorf("tolerations = %+v, want none", plan.Tolerations)
	}
	na := plan.Affinity.NodeAffinity
	if na == nil || na.RequiredDuringSchedulingIgnoredDuringExecution != nil {
		t.Errorf("affinity = %+v, want the prefer-CPU default and no required term", plan.Affinity)
	}
}

func TestBuildScaleJobPlanLabelsAndEnv(t *testing.T) {
	plan := buildScalePlan(t, nil)
	entry := validScaleEntry()

	want := map[string]string{
		labels.Phase:     string(PhaseScale),
		labels.Validator: entry.Name,
		labels.RunID:     scaleJobOptions().RunID,
	}
	for key, value := range want {
		if plan.Labels[key] != value {
			t.Errorf("label %s = %q, want %q", key, plan.Labels[key], value)
		}
	}
	if scenario, _ := envValue(plan, ScaleScenarioEnv); scenario != entry.Name {
		t.Errorf("%s = %q, want the scenario name", ScaleScenarioEnv, scenario)
	}
	if len(plan.Args) != 1 || plan.Args[0] != entry.Runner.Type {
		t.Errorf("args = %v, want the runner type alone", plan.Args)
	}
	if plan.Phase != string(PhaseScale) {
		t.Errorf("phase = %q, want %q", plan.Phase, PhaseScale)
	}
}

func TestBuildScaleJobPlanRejects(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*ScaleEntry, *ScaleJobOptions)
		want   string
	}{
		{"entry that does not validate", func(e *ScaleEntry, _ *ScaleJobOptions) {
			e.Runner.Type = ""
		}, "runner.type is required"},
		{"no runner image", func(_ *ScaleEntry, o *ScaleJobOptions) {
			o.Image = "  "
		}, "no runner image"},
		{"name too long for a Job name", func(e *ScaleEntry, _ *ScaleJobOptions) {
			e.Name = strings.Repeat("a", 50)
		}, "must fit in 49"},
		{"name with a dot", func(e *ScaleEntry, _ *ScaleJobOptions) {
			e.Name = "scale.one"
		}, "single lowercase DNS-1123 label"},
		{"selector with an illegal key", func(_ *ScaleEntry, o *ScaleJobOptions) {
			o.RunnerNodeSelector = map[string]string{"a//b": "x"}
		}, "not a valid label key"},
		{"selector with an illegal value", func(_ *ScaleEntry, o *ScaleJobOptions) {
			o.RunnerNodeSelector = map[string]string{"pool": strings.Repeat("v", 64)}
		}, "not a valid label value"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entry, opts := validScaleEntry(), scaleJobOptions()
			tt.mutate(&entry, &opts)
			_, err := BuildScaleJobPlan(entry, opts)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
		})
	}
}

// A name that cannot form a Job name is rejected offline, by the same
// function the preflight calls, because generateJobName panics on one — and a
// panic mid-phase takes the scenarios that had already reported with it.
func TestScaleJobNameProblem(t *testing.T) {
	tests := []struct {
		name  string
		check string
		want  string
	}{
		{"ordinary name", "controller-stability", ""},
		{"longest accepted", strings.Repeat("a", 49), ""},
		{"one over", strings.Repeat("a", 50), "must fit in 49"},
		{"subdomain with a dot", "a.b", "single lowercase DNS-1123 label"},
		{"uppercase", "Alpha", "single lowercase DNS-1123 label"},
		{"empty", "", "single lowercase DNS-1123 label"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ScaleJobNameProblem(tt.check)
			if tt.want == "" && got != "" {
				t.Errorf("ScaleJobNameProblem(%q) = %q, want none", tt.check, got)
			}
			if tt.want != "" && !strings.Contains(got, tt.want) {
				t.Errorf("ScaleJobNameProblem(%q) = %q, want it to mention %q", tt.check, got, tt.want)
			}
		})
	}
}

// Every name ScaleJobNameProblem accepts must survive generateJobName, which
// panics rather than returning an error.
func TestScaleJobNameProblemAcceptsOnlyNamesGenerateJobNameSurvives(t *testing.T) {
	for _, check := range []string{"a", "controller-stability", strings.Repeat("a", 49)} {
		if problem := ScaleJobNameProblem(check); problem != "" {
			t.Fatalf("ScaleJobNameProblem(%q) = %q", check, problem)
		}
		name := generateJobName(check)
		if len(name) > 63 {
			t.Errorf("generateJobName(%q) is %d characters, over the DNS label limit", check, len(name))
		}
	}
}

// Every option here decides something about a pod that patches real
// workloads under a cluster-admin binding, and each has a harmful default
// rather than an obvious one. BuildScaleJobPlan is documented as an external
// controller's entry point, so none may be left to a zero value.
func TestBuildScaleJobPlanRequiresEveryIdentityBearingOption(t *testing.T) {
	tests := []struct {
		name  string
		blank func(*ScaleJobOptions)
		want  string
	}{
		{"no image", func(o *ScaleJobOptions) { o.Image = "" }, "no runner image"},
		{"no namespace", func(o *ScaleJobOptions) { o.Namespace = "" }, "no namespace to run in"},
		{"no service account", func(o *ScaleJobOptions) { o.ServiceAccount = "" }, "no service account"},
		{"no run ID", func(o *ScaleJobOptions) { o.RunID = "" }, "no run ID"},
		{"blank is not a value", func(o *ScaleJobOptions) { o.ServiceAccount = "   " }, "no service account"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := scaleJobOptions()
			tt.blank(&opts)
			_, err := BuildScaleJobPlan(validScaleEntry(), opts)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
		})
	}
}
