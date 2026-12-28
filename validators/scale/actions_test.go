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
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"aicr.run/pkg/recipe"
	v1 "aicr.run/pkg/validator/v1"
	"aicr.run/validators"
)

// A restart is a rollout-restart annotation patch on the one workload the
// orchestrator resolved, and the record says when it was issued.
func TestIssueActionsRestartsEachResolvedTarget(t *testing.T) {
	tests := []struct {
		name   string
		kind   v1.ScaleTargetKind
		object runtime.Object
	}{
		{"a Deployment", v1.ScaleTargetDeployment, &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Namespace: "gpu-operator", Name: "controller"}}},
		{"a StatefulSet", v1.ScaleTargetStatefulSet, &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Namespace: "gpu-operator", Name: "controller"}}},
		{"a DaemonSet", v1.ScaleTargetDaemonSet, &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Namespace: "gpu-operator", Name: "controller"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The recipe must declare the component whose workload the
			// scenario disrupts: a target outside the declared namespaces
			// is refused (see TestIssueActionsRefusesAnUndeclaredNamespace).
			c := newTestContext(t, []recipe.ComponentRef{
				{Name: "gpu-operator", Namespace: "gpu-operator"},
			}, tt.object)
			target := v1.ResolvedScaleTarget{
				Operation: v1.ScaleOperationRestart, ComponentRef: "gpu-operator",
				Namespace: "gpu-operator", Kind: tt.kind, Name: "controller",
			}

			got := issueActions(c, []v1.ResolvedScaleTarget{target}).finish()

			if len(got) != 1 {
				t.Fatalf("got %d records, want 1", len(got))
			}
			if got[0].IssuedAt == "" {
				t.Errorf("record = %+v, want an issue time", got[0])
			}
			if got[0].Target != "gpu-operator/"+string(tt.kind)+"/controller" {
				t.Errorf("target = %q, want the resolved triple", got[0].Target)
			}
			if annotation := restartedAt(t, c, tt.kind); annotation == "" {
				t.Error("the workload's pod template carries no restart annotation")
			}
		})
	}
}

func restartedAt(t *testing.T, c *validators.Context, kind v1.ScaleTargetKind) string {
	t.Helper()
	apps := c.Clientset.AppsV1()
	switch kind {
	case v1.ScaleTargetDeployment:
		d, err := apps.Deployments("gpu-operator").Get(c.Ctx, "controller", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		return d.Spec.Template.Annotations[restartedAtAnnotation]
	case v1.ScaleTargetStatefulSet:
		s, err := apps.StatefulSets("gpu-operator").Get(c.Ctx, "controller", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		return s.Spec.Template.Annotations[restartedAtAnnotation]
	case v1.ScaleTargetDaemonSet:
		d, err := apps.DaemonSets("gpu-operator").Get(c.Ctx, "controller", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		return d.Spec.Template.Annotations[restartedAtAnnotation]
	default:
		t.Fatalf("unexpected kind %q", kind)
		return ""
	}
}

// An action that cannot be issued is recorded without an issue time, so the
// result says the disruption was declared and did not happen. The run goes
// on: a half-performed disruption reported as such beats a measurement that
// aborts.
func TestIssueActionsRecordsAnActionThatDidNotHappen(t *testing.T) {
	c := newTestContext(t, nil)
	targets := []v1.ResolvedScaleTarget{
		{Operation: v1.ScaleOperationRestart, Namespace: "gpu-operator",
			Kind: v1.ScaleTargetDeployment, Name: "absent"},
		{Operation: "evict", Namespace: "gpu-operator",
			Kind: v1.ScaleTargetDeployment, Name: "also-absent"},
	}

	got := issueActions(c, targets).finish()

	if len(got) != 2 {
		t.Fatalf("got %d records, want one per declared action", len(got))
	}
	for i, record := range got {
		if record.IssuedAt != "" {
			t.Errorf("record[%d] = %+v, want no issue time", i, record)
		}
		if record.Operation == "" || record.Target == "" {
			t.Errorf("record[%d] = %+v, want the declared operation and target", i, record)
		}
	}
}

// A scenario that declares no action performs none and records none.
func TestIssueActionsWithNoneDeclared(t *testing.T) {
	if got := issueActions(newTestContext(t, nil), nil).finish(); got != nil {
		t.Errorf("records = %+v, want none", got)
	}
}

// TestIssueActionsRefusesAnUndeclaredNamespace is the acceptance for the one
// path that mutates objects the run did not create. The create path is gated
// to an owned namespace and to namespaced kinds; this path reaches
// pre-existing workloads with the pod's own service account, so it must not
// be the weaker check.
func TestIssueActionsRefusesAnUndeclaredNamespace(t *testing.T) {
	tests := []struct {
		name      string
		refs      []recipe.ComponentRef
		namespace string
		wantIssue bool
	}{
		{
			name:      "a declared namespace is disrupted",
			refs:      []recipe.ComponentRef{{Name: "gpu-operator", Namespace: "gpu-operator"}},
			namespace: "gpu-operator",
			wantIssue: true,
		},
		{
			name:      "kube-system is refused",
			refs:      []recipe.ComponentRef{{Name: "gpu-operator", Namespace: "gpu-operator"}},
			namespace: "kube-system",
		},
		{
			name:      "a disabled component's namespace is refused",
			refs:      []recipe.ComponentRef{{Name: "gpu-operator", Namespace: "gpu-operator", Overrides: map[string]any{"enabled": false}}},
			namespace: "gpu-operator",
		},
		{
			name:      "no declared namespaces disables every action",
			refs:      nil,
			namespace: "gpu-operator",
		},
		{
			// The union of declared namespaces would accept this: the
			// namespace belongs to a component the recipe deploys, just not
			// to the one the target names.
			name: "another component's namespace is refused",
			refs: []recipe.ComponentRef{
				{Name: "gpu-operator", Namespace: "gpu-operator"},
				{Name: "nvsentinel", Namespace: "nvsentinel"},
			},
			namespace: "nvsentinel",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			workload := &appsv1.DaemonSet{
				ObjectMeta: metav1.ObjectMeta{Namespace: tt.namespace, Name: "victim"},
			}
			c := newTestContext(t, tt.refs, workload)
			target := v1.ResolvedScaleTarget{
				Operation: v1.ScaleOperationRestart, ComponentRef: "gpu-operator",
				Namespace: tt.namespace, Kind: v1.ScaleTargetDaemonSet, Name: "victim",
			}

			records := issueActions(c, []v1.ResolvedScaleTarget{target}).finish()

			if len(records) != 1 {
				t.Fatalf("records = %d, want the attempt recorded either way", len(records))
			}
			if issued := records[0].IssuedAt != ""; issued != tt.wantIssue {
				t.Errorf("issued = %v, want %v for namespace %q", issued, tt.wantIssue, tt.namespace)
			}

			got, err := c.Clientset.AppsV1().DaemonSets(tt.namespace).Get(
				context.Background(), "victim", metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get workload: %v", err)
			}
			_, patched := got.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"]
			if patched != tt.wantIssue {
				t.Errorf("workload patched = %v, want %v: an undeclared workload must be untouched",
					patched, tt.wantIssue)
			}
		})
	}
}
