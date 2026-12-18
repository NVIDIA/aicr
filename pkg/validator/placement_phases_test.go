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
	stderrors "errors"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"strings"
	"testing"

	authorizationv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"aicr.run/pkg/defaults"
)

// phaseJob is one validator Job the fake cluster received, in apply order.
type phaseJob struct {
	name    string
	exclude bool
}

// phaseRunClient seeds a control plane, one worker and the existing validator
// ServiceAccount into cs, approves the binding check, records every applied
// Job and, when afterFirstJob is set, runs it once while the first apply is
// handled.
func phaseRunClient(t *testing.T, cs *fake.Clientset, afterFirstJob func(*fake.Clientset)) *[]phaseJob {
	t.Helper()
	for _, obj := range []runtime.Object{
		testNode("cp", controlPlane("")),
		testNode("w"),
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: existingServiceAccountName, Namespace: "aicr-validation"}},
	} {
		if err := cs.Tracker().Add(obj); err != nil {
			t.Fatal(err)
		}
	}
	cs.PrependReactor("create", "subjectaccessreviews", func(a clienttesting.Action) (bool, runtime.Object, error) {
		review := a.(clienttesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
		review.Status.Allowed = true
		return true, review, nil
	})
	jobs := &[]phaseJob{}
	cs.PrependReactor("patch", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
		body := string(a.(clienttesting.PatchAction).GetPatch())
		*jobs = append(*jobs, phaseJob{name: a.(clienttesting.PatchAction).GetName(), exclude: strings.Contains(body, defaults.ControlPlaneNodeLabelKey)})
		if len(*jobs) == 1 && afterFirstJob != nil {
			afterFirstJob(cs)
		}
		return false, nil, nil
	})
	return jobs
}

func cordonNode(t *testing.T, name string, unschedulable bool) func(*fake.Clientset) {
	return func(cs *fake.Clientset) {
		gvr := corev1.SchemeGroupVersion.WithResource("nodes")
		obj, err := cs.Tracker().Get(gvr, "", name)
		if err != nil {
			t.Error(err)
			return
		}
		n := obj.(*corev1.Node).DeepCopy()
		n.Spec.Unschedulable = unschedulable
		if err := cs.Tracker().Update(gvr, n, ""); err != nil {
			t.Error(err)
		}
	}
}

// Each phase looks the nodes up again, so a change between phases changes
// the next phase's Jobs.
func TestValidatePhasesReevaluatesNodesPerPhase(t *testing.T) {
	tests := []struct {
		name     string
		startCor bool
		flip     bool
		want     []bool
	}{
		{"worker cordoned after the first phase", false, true, []bool{true, false}},
		{"worker uncordoned after the first phase", true, false, []bool{false, true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := New(WithRunID(testRunID), WithKubeconfig("in-memory"), WithCleanup(false),
				WithServiceAccountName(existingServiceAccountName))
			cs := abandonClient(t, false)
			jobs := phaseRunClient(t, cs, cordonNode(t, "w", tt.flip))
			if tt.startCor {
				cordonNode(t, "w", true)(cs)
			}
			v.kubeClientFactory = func(string) (kubernetes.Interface, error) { return cs, nil }

			declared := validationWithChecks(map[Phase][]string{
				PhaseDeployment:  {"operator-health"},
				PhaseConformance: {"dra-support"},
			})
			if _, err := v.ValidatePhases(t.Context(), []Phase{PhaseDeployment, PhaseConformance}, declared, nil); err != nil {
				t.Fatalf("ValidatePhases() error = %v", err)
			}
			if n := len(nodeLists(cs)); n != 2 {
				t.Errorf("list nodes calls = %d, want 1 per phase (2)", n)
			}
			if len(*jobs) != 2 {
				t.Fatalf("applied Jobs = %+v, want 2", *jobs)
			}
			for i, want := range tt.want {
				if (*jobs)[i].exclude != want {
					t.Errorf("Job %d (%s) exclude = %v, want %v", i, (*jobs)[i].name, (*jobs)[i].exclude, want)
				}
			}
		})
	}
}

// A phase that fail-fast skips deploys nothing, so it looks nothing up.
func TestValidatePhasesFailFastSkipsNextLookup(t *testing.T) {
	for _, failFast := range []bool{true, false} {
		t.Run(map[bool]string{true: "fail-fast", false: "no fail-fast"}[failFast], func(t *testing.T) {
			v := New(WithRunID(testRunID), WithKubeconfig("in-memory"), WithCleanup(false),
				WithServiceAccountName(existingServiceAccountName), WithFailFast(failFast))
			cs := jobOutcomeClient(t, batchv1.JobFailed, &corev1.PodStatus{
				Phase: corev1.PodFailed,
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: "validator", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, Reason: "Error"}},
				}},
			})
			jobs := phaseRunClient(t, cs, nil)
			v.kubeClientFactory = func(string) (kubernetes.Interface, error) { return cs, nil }

			declared := validationWithChecks(map[Phase][]string{
				PhaseDeployment:  {"operator-health"},
				PhaseConformance: {"dra-support"},
			})
			_, _ = v.ValidatePhases(t.Context(), []Phase{PhaseDeployment, PhaseConformance}, declared, nil)

			wantPhases := 2
			if failFast {
				wantPhases = 1
			}
			if n := len(nodeLists(cs)); n != wantPhases {
				t.Errorf("list nodes calls = %d, want %d", n, wantPhases)
			}
			if len(*jobs) != wantPhases {
				t.Errorf("applied Jobs = %d, want %d", len(*jobs), wantPhases)
			}
			for _, j := range *jobs {
				if !j.exclude {
					t.Errorf("Job %s lacks the control-plane exclusion", j.name)
				}
			}
		})
	}
}

// --no-cluster never builds a client, so it never looks nodes up.
func TestValidatePhasesNoClusterSkipsNodeLookup(t *testing.T) {
	v := New(WithNoCluster(true), WithKubeconfig("in-memory"))
	v.kubeClientFactory = func(string) (kubernetes.Interface, error) {
		t.Fatal("NoCluster run built a Kubernetes client")
		return nil, stderrors.New("unreachable")
	}
	declared := validationWithChecks(map[Phase][]string{PhaseDeployment: {"operator-health"}})
	if _, err := v.ValidatePhases(t.Context(), []Phase{PhaseDeployment}, declared, nil); err != nil {
		t.Fatalf("ValidatePhases() error = %v", err)
	}
}

// pkg/validator keeps a copy of allocmode's predicate because it cannot
// import validators/internal; the two must not drift.
func TestNodeReadySchedulableMatchesAllocmode(t *testing.T) {
	local := funcSource(t, "placement.go", "nodeReadySchedulable")
	original := funcSource(t, "../../validators/internal/allocmode/allocmode.go", "nodeReadySchedulable")
	if local != original {
		t.Errorf("nodeReadySchedulable drifted from allocmode:\n--- pkg/validator\n%s\n--- allocmode\n%s", local, original)
	}
	if mutated := strings.Replace(local, "==", "!=", 1); mutated == original {
		t.Fatal("comparison cannot detect a changed body")
	}
}

// funcSource prints the named function's signature and body with its
// parameter renamed to p, so renaming the parameter alone is not drift.
func funcSource(t *testing.T, path, name string) string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Name.Name != name {
			continue
		}
		param := fn.Type.Params.List[0].Names[0].Name
		ast.Inspect(fn, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && id.Name == param {
				id.Name = "p"
			}
			return true
		})
		fn.Doc = nil
		var b strings.Builder
		if err := printer.Fprint(&b, fset, fn); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	t.Fatalf("%s not found in %s", name, path)
	return ""
}
