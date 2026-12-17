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

package job

import (
	"encoding/json"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"aicr.run/pkg/defaults"
	v1 "aicr.run/pkg/validator/v1"
)

func controlPlaneExclusion() *corev1.NodeSelector {
	return &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
		MatchExpressions: []corev1.NodeSelectorRequirement{{
			Key:      defaults.ControlPlaneNodeLabelKey,
			Operator: corev1.NodeSelectorOpDoesNotExist,
		}},
	}}}
}

func TestRequireNonControlPlaneNode(t *testing.T) {
	plan, err := v1.BuildJobPlan(testEntry(), "run1", "ns", "v1.0.0", "abc", "sa", nil, nil, nil, "", "", nil)
	if err != nil {
		t.Fatalf("BuildJobPlan() error = %v", err)
	}
	podAffinity := &corev1.PodAffinity{PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
		Weight:          50,
		PodAffinityTerm: corev1.PodAffinityTerm{TopologyKey: "kubernetes.io/hostname"},
	}}}
	tests := []struct {
		name string
		in   *corev1.Affinity
	}{
		{"BuildJobPlan output", plan.Affinity},
		{"with pod affinity", &corev1.Affinity{NodeAffinity: plan.Affinity.NodeAffinity.DeepCopy(), PodAffinity: podAffinity.DeepCopy()}},
		{"nil node affinity", &corev1.Affinity{PodAffinity: podAffinity.DeepCopy()}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := tt.in.DeepCopy()
			requireNonControlPlaneNode(tt.in)

			if got := tt.in.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution; !equality.Semantic.DeepEqual(got, controlPlaneExclusion()) {
				t.Errorf("required node term = %+v, want exactly the control-plane exclusion", got)
			}
			var wantPreferred []corev1.PreferredSchedulingTerm
			if before.NodeAffinity != nil {
				wantPreferred = before.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution
			}
			if !equality.Semantic.DeepEqual(tt.in.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution, wantPreferred) {
				t.Errorf("preferred node terms changed: got %+v, want %+v", tt.in.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution, wantPreferred)
			}
			if !equality.Semantic.DeepEqual(tt.in.PodAffinity, before.PodAffinity) {
				t.Errorf("pod affinity changed: got %+v, want %+v", tt.in.PodAffinity, before.PodAffinity)
			}
		})
	}
}

// The term must survive rendering into the server-side apply configuration.
func TestRequireNonControlPlaneNodeRendersIntoApplyConfig(t *testing.T) {
	plan, err := v1.BuildJobPlan(testEntry(), "run1", "ns", "v1.0.0", "abc", "sa", nil, nil, nil, "", "", nil)
	if err != nil {
		t.Fatalf("BuildJobPlan() error = %v", err)
	}
	requireNonControlPlaneNode(plan.Affinity)
	ac := v1.RenderPlanToApplyConfig(plan, plan.JobName)
	req := ac.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	if req == nil || len(req.NodeSelectorTerms) != 1 || len(req.NodeSelectorTerms[0].MatchExpressions) != 1 {
		t.Fatalf("rendered required node term = %+v, want one term with one expression", req)
	}
	expr := req.NodeSelectorTerms[0].MatchExpressions[0]
	if expr.Key == nil || *expr.Key != defaults.ControlPlaneNodeLabelKey ||
		expr.Operator == nil || *expr.Operator != corev1.NodeSelectorOpDoesNotExist || len(expr.Values) != 0 {

		t.Errorf("rendered expression = %+v, want %s DoesNotExist with no values", expr, defaults.ControlPlaneNodeLabelKey)
	}
}

func TestControlPlaneNodeLabelKey(t *testing.T) {
	if defaults.ControlPlaneNodeLabelKey != "node-role.kubernetes.io/control-plane" {
		t.Errorf("ControlPlaneNodeLabelKey = %q", defaults.ControlPlaneNodeLabelKey)
	}
}

// The exclusion is decided before DeployJob runs, so DeployJob makes the same
// API calls either way and never touches nodes.
func TestDeployJobExclusionAddsNoAPICall(t *testing.T) {
	run := func(exclude bool) ([]string, string) {
		//nolint:staticcheck // SA1019: fake.NewSimpleClientset is sufficient for tests
		cs := fake.NewSimpleClientset()
		var body string
		cs.PrependReactor("patch", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
			body = string(a.(clienttesting.PatchAction).GetPatch())
			var j batchv1.Job
			if err := json.Unmarshal([]byte(body), &j); err != nil {
				return true, nil, err
			}
			return true, &j, nil
		})
		d := NewDeployer(Config{Clientset: cs, Namespace: "ns", RunID: "run1", Entry: testEntry(), ExcludeControlPlaneNodes: exclude})
		if err := d.DeployJob(t.Context()); err != nil {
			t.Fatalf("DeployJob(exclude=%v) error = %v", exclude, err)
		}
		calls := make([]string, 0, len(cs.Actions()))
		for _, a := range cs.Actions() {
			calls = append(calls, a.GetVerb()+" "+a.GetResource().Resource)
		}
		return calls, body
	}
	withCalls, withBody := run(true)
	withoutCalls, withoutBody := run(false)
	if strings.Join(withCalls, ",") != strings.Join(withoutCalls, ",") {
		t.Errorf("API calls differ: exclude=true %v, exclude=false %v", withCalls, withoutCalls)
	}
	if len(withCalls) != 1 || withCalls[0] != "patch jobs" {
		t.Errorf("API calls = %v, want exactly one patch jobs", withCalls)
	}
	if !strings.Contains(withBody, defaults.ControlPlaneNodeLabelKey) {
		t.Error("exclude=true apply body lacks the control-plane exclusion")
	}
	if strings.Contains(withoutBody, defaults.ControlPlaneNodeLabelKey) {
		t.Error("exclude=false apply body carries the control-plane exclusion")
	}
}
