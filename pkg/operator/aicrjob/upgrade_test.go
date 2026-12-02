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

package aicrjob

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	v1alpha1 "aicr.run/api/operator/v1alpha1"
	operrors "aicr.run/pkg/operator/errors"
)

// The v0.22.0 -> v1.0.0 fixture records a safe and a blocked verdict.
func TestParseUpgradeReportFixture(t *testing.T) {
	t.Parallel()
	r, err := ParseUpgradeReport(fixture(t, "upgrade-check-v0.22.0-to-v1.0.0-eks.json"), "argocd")
	if err != nil {
		t.Fatalf("ParseUpgradeReport() = %v", err)
	}
	if r.ObjectNamesCompared {
		t.Error("recipe-to-recipe reports do not compare object names")
	}
	got := map[string]v1alpha1.Assessment{}
	for i := range r.Components {
		got[r.Components[i].Component] = r.Components[i].Assessment()
	}
	if got["gpu-operator"] != v1alpha1.AssessmentSafe || got["nvsentinel"] != v1alpha1.AssessmentBlocked {
		t.Fatalf("assessments = %v", got)
	}
	if r.Summary.Failing != 1 {
		t.Errorf("failing = %d, want 1", r.Summary.Failing)
	}

	added, err := ParseUpgradeReport(fixture(t, "upgrade-check-eks-training-to-kubeflow.json"), "argocd")
	if err != nil {
		t.Fatalf("ParseUpgradeReport(added) = %v", err)
	}
	if c := added.Components[0]; c.Change != "added" || c.Assessment() != v1alpha1.AssessmentNotApplicable {
		t.Fatalf("added component = %+v", c)
	}
}

// The v1.0.0 -> v1.1.2 EKS lane transition from AICR v1.1.2 records two
// safe verdicts and a manual one, which needs approval.
func TestParseUpgradeReportV112(t *testing.T) {
	t.Parallel()
	r, err := ParseUpgradeReport(fixtureAt(t, "v1.1.2", "upgrade-check-v1.0.0-to-v1.1.2-eks.json"), "argocd")
	if err != nil {
		t.Fatalf("ParseUpgradeReport() = %v", err)
	}
	got := map[string]v1alpha1.Assessment{}
	for i := range r.Components {
		got[r.Components[i].Component] = r.Components[i].Assessment()
	}
	want := map[string]v1alpha1.Assessment{
		"gpu-operator": v1alpha1.AssessmentSafe, "nodewright-operator": v1alpha1.AssessmentSafe, "nvsentinel": v1alpha1.AssessmentManual,
	}
	if !maps.Equal(got, want) || r.Summary.Failing != 1 {
		t.Fatalf("assessments = %v, failing = %d; want %v, 1", got, r.Summary.Failing, want)
	}
	// The manual record carries what approving takes on: a precondition and
	// the steps beyond the apply.
	for _, c := range r.Components {
		if c.Component == "nvsentinel" && (c.Precondition == "" || len(c.Steps) != 3 || c.Steps[0].ID != "apply" || c.Steps[2].Description == "") {
			t.Fatalf("nvsentinel record = %+v", c)
		}
	}
	added, err := ParseUpgradeReport(fixtureAt(t, "v1.1.2", "upgrade-check-eks-training-to-kubeflow.json"), "argocd")
	if err != nil {
		t.Fatalf("ParseUpgradeReport(added) = %v", err)
	}
	if c := added.Components[0]; c.Change != "added" || c.Assessment() != v1alpha1.AssessmentNotApplicable {
		t.Fatalf("added component = %+v", c)
	}
}

// The v1.1.2 -> v1.2.0 transition from AICR v1.2.0, on both lanes, records
// a safe verdict and a manual one, which needs approval. v1.2.0 reports add
// a per-component route, which the operator does not read.
func TestParseUpgradeReportV120(t *testing.T) {
	t.Parallel()
	for _, lane := range []string{"eks", "gke"} {
		t.Run(lane, func(t *testing.T) {
			t.Parallel()
			r, err := ParseUpgradeReport(fixtureAt(t, "v1.2.0", "upgrade-check-v1.1.2-to-v1.2.0-"+lane+".json"), "argocd")
			if err != nil {
				t.Fatalf("ParseUpgradeReport() = %v", err)
			}
			got := map[string]v1alpha1.Assessment{}
			for i := range r.Components {
				got[r.Components[i].Component] = r.Components[i].Assessment()
			}
			want := map[string]v1alpha1.Assessment{
				"nfd": v1alpha1.AssessmentManual, "nvidia-dra-driver-gpu": v1alpha1.AssessmentSafe,
			}
			if !maps.Equal(got, want) || r.Summary.Failing != 1 {
				t.Fatalf("assessments = %v, failing = %d; want %v, 1", got, r.Summary.Failing, want)
			}
			// The manual record carries a precondition and three steps, the
			// sync between widening and narrowing the topology-updater RBAC.
			for _, c := range r.Components {
				if c.Component == "nfd" && (c.Precondition == "" || len(c.Steps) != 3 || c.Steps[1].ID != "sync-nfd" || c.Steps[2].Description == "") {
					t.Fatalf("nfd record = %+v", c)
				}
			}
		})
	}
	added, err := ParseUpgradeReport(fixtureAt(t, "v1.2.0", "upgrade-check-eks-training-to-kubeflow.json"), "argocd")
	if err != nil {
		t.Fatalf("ParseUpgradeReport(added) = %v", err)
	}
	if c := added.Components[0]; c.Change != "added" || c.Assessment() != v1alpha1.AssessmentNotApplicable {
		t.Fatalf("added component = %+v", c)
	}
}

// The v1.2.0 -> v1.3.0 transition from AICR v1.3.0, on both lanes, records
// two manual verdicts, a safe one and an added component, so it needs
// approval. kube-prometheus-stack's record names no apply step;
// nvsentinel's ends with it.
func TestParseUpgradeReportV130(t *testing.T) {
	t.Parallel()
	for _, lane := range []string{"eks", "gke"} {
		t.Run(lane, func(t *testing.T) {
			t.Parallel()
			r, err := ParseUpgradeReport(fixtureAt(t, "v1.3.0", "upgrade-check-v1.2.0-to-v1.3.0-"+lane+".json"), "argocd")
			if err != nil {
				t.Fatalf("ParseUpgradeReport() = %v", err)
			}
			got := map[string]v1alpha1.Assessment{}
			steps := map[string][]string{}
			for i := range r.Components {
				c := &r.Components[i]
				got[c.Component] = c.Assessment()
				for _, st := range c.Steps {
					steps[c.Component] = append(steps[c.Component], st.ID)
				}
			}
			want := map[string]v1alpha1.Assessment{
				"kube-prometheus-stack": v1alpha1.AssessmentManual, "nodewright-operator": v1alpha1.AssessmentSafe,
				"nvsentinel": v1alpha1.AssessmentManual, "nktp": v1alpha1.AssessmentNotApplicable,
			}
			if !maps.Equal(got, want) || r.Summary.Failing != 2 {
				t.Fatalf("assessments = %v, failing = %d; want %v, 2", got, r.Summary.Failing, want)
			}
			if kps := steps["kube-prometheus-stack"]; !slices.Equal(kps, []string{"export", "upgrade", "clean-up"}) {
				t.Errorf("kube-prometheus-stack steps = %v", kps)
			}
			if nvs := steps["nvsentinel"]; len(nvs) == 0 || nvs[len(nvs)-1] != ApplyStepID {
				t.Errorf("nvsentinel steps = %v, want the apply step last", nvs)
			}
		})
	}
	added, err := ParseUpgradeReport(fixtureAt(t, "v1.3.0", "upgrade-check-eks-training-to-kubeflow.json"), "argocd")
	if err != nil {
		t.Fatalf("ParseUpgradeReport(added) = %v", err)
	}
	if c := added.Components[0]; c.Component != "kubeflow-trainer" || c.Change != "added" || c.Assessment() != v1alpha1.AssessmentNotApplicable {
		t.Fatalf("added component = %+v", c)
	}
}

// The v1.3.0 -> v1.4.0 transition from AICR v1.4.0 blocks kai-scheduler,
// which crosses three recorded boundaries, and kubeflow-trainer, whose record
// blocks the move from 2.2.0. On EKS aws-ebs-csi-driver adds a manual verdict
// whose record holds verify-taint after its apply step.
func TestParseUpgradeReportV140(t *testing.T) {
	t.Parallel()
	for lane, failing := range map[string]int{"eks": 4, "gke": 3} {
		t.Run(lane, func(t *testing.T) {
			t.Parallel()
			r, err := ParseUpgradeReport(fixtureAt(t, "v1.4.0", "upgrade-check-v1.3.0-to-v1.4.0-"+lane+".json"), "argocd")
			if err != nil {
				t.Fatalf("ParseUpgradeReport() = %v", err)
			}
			got := map[string]v1alpha1.Assessment{}
			byName := map[string]*ComponentChange{}
			for i := range r.Components {
				c := &r.Components[i]
				got[c.Component], byName[c.Component] = c.Assessment(), c
			}
			want := map[string]v1alpha1.Assessment{
				"cert-manager": v1alpha1.AssessmentSafe, "gpu-operator": v1alpha1.AssessmentSafe,
				"kai-scheduler": v1alpha1.AssessmentBlocked, "kube-prometheus-stack": v1alpha1.AssessmentSafe,
				"kubeflow-trainer": v1alpha1.AssessmentBlocked, "nodewright-operator": v1alpha1.AssessmentSafe,
				"nvsentinel": v1alpha1.AssessmentManual, "prometheus-operator-crds": v1alpha1.AssessmentSafe,
			}
			if lane == "eks" {
				want["aws-ebs-csi-driver"] = v1alpha1.AssessmentManual
				held, every := HeldSteps(byName["aws-ebs-csi-driver"].Steps)
				if every || !slices.Equal(held, []string{"verify-taint"}) {
					t.Errorf("aws-ebs-csi-driver held steps = %v (every %t), want [verify-taint]", held, every)
				}
			}
			if !maps.Equal(got, want) || r.Summary.Failing != failing {
				t.Fatalf("assessments = %v, failing = %d; want %v, %d", got, r.Summary.Failing, want, failing)
			}
			if kai := byName["kai-scheduler"]; kai.Reason != "multiple-boundaries" || kai.StoppedAt != "=0.17.1" {
				t.Errorf("kai-scheduler = %+v, want multiple-boundaries stopping at =0.17.1", kai)
			}
			if kft := byName["kubeflow-trainer"]; kft.Summary == "" || len(kft.Steps) != 2 || kft.Steps[0].ID != "land-on-2-3-0" {
				t.Errorf("kubeflow-trainer record = %+v", kft)
			}
		})
	}
	added, err := ParseUpgradeReport(fixtureAt(t, "v1.4.0", "upgrade-check-eks-training-to-kubeflow.json"), "argocd")
	if err != nil {
		t.Fatalf("ParseUpgradeReport(added) = %v", err)
	}
	if c := added.Components[0]; c.Component != "kubeflow-trainer" || c.Change != "added" || c.Assessment() != v1alpha1.AssessmentNotApplicable {
		t.Fatalf("added component = %+v", c)
	}
}

func TestParseUpgradeReportRejects(t *testing.T) {
	t.Parallel()
	base := fixture(t, "upgrade-check-v0.22.0-to-v1.0.0-eks.json")
	edit := func(f func(map[string]any)) []byte {
		var m map[string]any
		if err := json.Unmarshal(base, &m); err != nil {
			t.Fatal(err)
		}
		f(m)
		out, _ := json.Marshal(m)
		return out
	}
	tests := []struct {
		name     string
		data     []byte
		deployer string
	}{
		{"other deployer", base, "flux"},
		{"missing components", edit(func(m map[string]any) { delete(m, "components") }), "argocd"},
		{"missing summary", edit(func(m map[string]any) { delete(m, "summary") }), "argocd"},
		{"summary mismatch", edit(func(m map[string]any) { m["summary"].(map[string]any)["components"] = 5 }), "argocd"},
		{"unnamed component", edit(func(m map[string]any) { m["components"].([]any)[0].(map[string]any)["component"] = "" }), "argocd"},
		{"not JSON", []byte("components: []"), "argocd"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := ParseUpgradeReport(tt.data, tt.deployer); operrors.CodeOf(err) != operrors.ErrCodeInvalidRequest {
				t.Fatalf("ParseUpgradeReport() = %v, want INVALID_REQUEST", err)
			}
		})
	}
}

// Unknown is not safe: an unrecognized future verdict requires approval.
func TestAssessmentMapping(t *testing.T) {
	t.Parallel()
	tests := map[string]v1alpha1.Assessment{
		"":            v1alpha1.AssessmentNotApplicable,
		"safe":        v1alpha1.AssessmentSafe,
		"manual":      v1alpha1.AssessmentManual,
		"blocked":     v1alpha1.AssessmentBlocked,
		"unknown":     v1alpha1.AssessmentUnknown,
		"unversioned": v1alpha1.AssessmentUnversioned,
		"probably":    v1alpha1.AssessmentUnknown,
	}
	for verdict, want := range tests {
		c := ComponentChange{Verdict: verdict}
		if got := c.Assessment(); got != want {
			t.Errorf("verdict %q -> %s, want %s", verdict, got, want)
		}
	}
	// A version change AICR did not assess is not safe; an added or removed
	// component's approval comes from its step operation.
	for change, want := range map[string]v1alpha1.Assessment{
		"version": v1alpha1.AssessmentUnknown,
		"added":   v1alpha1.AssessmentNotApplicable,
		"removed": v1alpha1.AssessmentNotApplicable,
	} {
		c := ComponentChange{Change: change}
		if got := c.Assessment(); got != want {
			t.Errorf("a %s change without a verdict -> %s, want %s", change, got, want)
		}
	}
}

// Only a manual version change whose record has steps and names no apply
// step holds every step for acknowledgement; a component the report does not
// list holds nothing.
// A manual record's steps after its apply step wait for an acknowledgement.
// A record that names no apply step cannot say which steps follow the apply,
// so every step waits.
func TestHeldSteps(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		ids   []string
		want  []string
		every bool
	}{
		{"steps after the apply", []string{"check-host-port", ApplyStepID, "reset-breaker", "verify"}, []string{"reset-breaker", "verify"}, false},
		{"apply is the last step", []string{"check-aws-replace-vm", ApplyStepID}, nil, false},
		{"no apply step", []string{"widen-nrt-rbac", "sync-nfd", "narrow-nrt-rbac"}, []string{"widen-nrt-rbac", "sync-nfd", "narrow-nrt-rbac"}, true},
		{"no steps", nil, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var steps []UpgradeStep
			for _, id := range tt.ids {
				steps = append(steps, UpgradeStep{ID: id})
			}
			if got, every := HeldSteps(steps); !slices.Equal(got, tt.want) || every != tt.every {
				t.Errorf("HeldSteps(%v) = %v, %t; want %v, %t", tt.ids, got, every, tt.want, tt.every)
			}
		})
	}
}

func TestUpgradeReportHoldsEveryStep(t *testing.T) {
	t.Parallel()
	steps := func(ids ...string) []UpgradeStep {
		out := make([]UpgradeStep, 0, len(ids))
		for _, id := range ids {
			out = append(out, UpgradeStep{ID: id, Description: id})
		}
		return out
	}
	report := &UpgradeReport{Components: []ComponentChange{
		{Component: "nfd", Change: "version", Verdict: "manual", Steps: steps("widen-nrt-rbac", "sync-nfd", "narrow-nrt-rbac")},
		{Component: "nvsentinel", Change: "version", Verdict: "manual", Steps: steps("check", ApplyStepID, "verify")},
		{Component: "kube-prometheus-stack", Change: "version", Verdict: "safe", Steps: steps("export")},
		{Component: "kai-scheduler", Change: "replaced", Verdict: "manual", Steps: steps("migrate-queues")},
		{Component: "dynamo-platform", Change: "version", Verdict: "manual"},
	}}
	nfd := []string{"widen-nrt-rbac", "sync-nfd", "narrow-nrt-rbac"}
	tests := []struct {
		component string
		held      []string
		every, ok bool
	}{
		{"nfd", nfd, true, true},
		{"nvsentinel", []string{"verify"}, false, true},
		// Steps carried from an earlier rollout need not be this record's.
		{"nfd", []string{"widen-nrt-rbac"}, false, false},
		{"nvsentinel", []string{"check", ApplyStepID, "verify"}, false, false},
		{"kube-prometheus-stack", []string{"export"}, false, false},
		{"kai-scheduler", []string{"migrate-queues"}, false, false},
		{"dynamo-platform", nil, false, false},
		{"absent", nfd, false, false},
	}
	for _, tt := range tests {
		if every, ok := report.HoldsEveryStep(tt.component, tt.held); every != tt.every || ok != tt.ok {
			t.Errorf("HoldsEveryStep(%q, %v) = %t, %t; want %t, %t", tt.component, tt.held, every, ok, tt.every, tt.ok)
		}
	}
}
