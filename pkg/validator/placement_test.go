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
	stderrors "errors"
	"log/slog"
	"net"
	"strings"
	"testing"
	"testing/synctest"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/informers"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	clienttesting "k8s.io/client-go/testing"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/logging/loggingtest"
	"aicr.run/pkg/validator/catalog"
	"aicr.run/pkg/validator/ctrf"
)

const nodeLookupWarning = "node lookup failed; validator Jobs are not kept off control-plane nodes"

type nodeOpt func(*corev1.Node)

func controlPlane(value string) nodeOpt {
	return func(n *corev1.Node) { n.Labels[defaults.ControlPlaneNodeLabelKey] = value }
}

func withLabel(k, v string) nodeOpt {
	return func(n *corev1.Node) { n.Labels[k] = v }
}

func readyStatus(s corev1.ConditionStatus) nodeOpt {
	return func(n *corev1.Node) {
		n.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: s}}
	}
}

func noConditions() nodeOpt {
	return func(n *corev1.Node) { n.Status.Conditions = nil }
}

func cordoned() nodeOpt {
	return func(n *corev1.Node) { n.Spec.Unschedulable = true }
}

// testNode returns a Ready, schedulable, unlabeled node; opts change that.
func testNode(name string, opts ...nodeOpt) *corev1.Node {
	n := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
			{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
		}},
	}
	for _, o := range opts {
		o(n)
	}
	return n
}

func TestHasUsableWorkerNode(t *testing.T) {
	tests := []struct {
		name  string
		nodes []*corev1.Node
		want  bool
	}{
		{"no nodes", nil, false},
		{"single control-plane node", []*corev1.Node{testNode("cp", controlPlane(""))}, false},
		{"several control-plane nodes", []*corev1.Node{
			testNode("cp1", controlPlane("")), testNode("cp2", controlPlane("true")), testNode("cp3", controlPlane("")),
		}, false},
		{"control plane plus NotReady worker", []*corev1.Node{
			testNode("cp", controlPlane("")), testNode("w", readyStatus(corev1.ConditionFalse)),
		}, false},
		{"control plane plus Unknown worker", []*corev1.Node{
			testNode("cp", controlPlane("")), testNode("w", readyStatus(corev1.ConditionUnknown)),
		}, false},
		{"control plane plus worker without Ready condition", []*corev1.Node{
			testNode("cp", controlPlane("")), testNode("w", noConditions()),
		}, false},
		{"control plane plus cordoned worker", []*corev1.Node{
			testNode("cp", controlPlane("")), testNode("w", cordoned()),
		}, false},
		{"control plane plus Ready worker", []*corev1.Node{
			testNode("cp", controlPlane("")), testNode("w"),
		}, true},
		{"control plane plus Ready GPU worker", []*corev1.Node{
			testNode("cp", controlPlane("")), testNode("gpu", withLabel(defaults.GPUPresentNodeLabelKey, "true")),
		}, true},
		{"single unlabeled node (managed control plane)", []*corev1.Node{testNode("w")}, true},
		{"node labeled only with the legacy master role", []*corev1.Node{
			testNode("m", withLabel("node-role.kubernetes.io/master", "")),
		}, true},
		{"usable worker after unusable ones", []*corev1.Node{
			testNode("cp", controlPlane("")), testNode("a", cordoned()), testNode("b", readyStatus(corev1.ConditionFalse)), testNode("c"),
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := k8sfake.NewClientset()
			for _, n := range tt.nodes {
				if err := cs.Tracker().Add(n); err != nil {
					t.Fatalf("seed node %s: %v", n.Name, err)
				}
			}
			got, err := hasUsableWorkerNode(t.Context(), cs)
			if err != nil {
				t.Fatalf("hasUsableWorkerNode() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("hasUsableWorkerNode() = %v, want %v", got, tt.want)
			}
		})
	}
}

// The client-side label check must hold even when the server ignores the
// label selector, as a selector-less apiserver or a proxy could.
// The typed fake filters by label after any reactor, so a wrapper returns the
// nodes unfiltered.
func TestHasUsableWorkerNodeRechecksLabelClientSide(t *testing.T) {
	cs := staticNodeListClient{k8sfake.NewClientset(), []corev1.Node{
		*testNode("cp-empty", controlPlane("")),
		*testNode("cp-true", controlPlane("true")),
	}}
	got, err := hasUsableWorkerNode(t.Context(), cs)
	if err != nil {
		t.Fatalf("hasUsableWorkerNode() error = %v", err)
	}
	if got {
		t.Error("hasUsableWorkerNode() = true for control-plane nodes the selector did not filter, want false")
	}
}

func TestHasUsableWorkerNodeListOptions(t *testing.T) {
	cs := k8sfake.NewClientset()
	if _, err := hasUsableWorkerNode(t.Context(), cs); err != nil {
		t.Fatalf("hasUsableWorkerNode() error = %v", err)
	}
	lists := nodeLists(cs)
	if len(lists) != 1 {
		t.Fatalf("list nodes calls = %d, want 1", len(lists))
	}
	restr := lists[0].GetListRestrictions()
	if got, want := restr.Labels.String(), "!"+defaults.ControlPlaneNodeLabelKey; got != want {
		t.Errorf("label selector = %q, want %q", got, want)
	}
	if got := lists[0].(clienttesting.ListActionImpl).ListOptions.Limit; got != defaults.TopologyListPageSize {
		t.Errorf("page limit = %d, want %d", got, defaults.TopologyListPageSize)
	}
}

func TestHasUsableWorkerNodePagination(t *testing.T) {
	tests := []struct {
		name      string
		pages     [][]corev1.Node
		want      bool
		wantCalls int
	}{
		{
			name: "usable worker on the second page",
			pages: [][]corev1.Node{
				{*testNode("a", cordoned()), *testNode("b", readyStatus(corev1.ConditionFalse))},
				{*testNode("c")},
			},
			want: true, wantCalls: 2,
		},
		{
			name:  "empty first page still follows the token",
			pages: [][]corev1.Node{{}, {*testNode("c")}},
			want:  true, wantCalls: 2,
		},
		{
			name:  "no usable worker on any page",
			pages: [][]corev1.Node{{*testNode("a", cordoned())}, {*testNode("b", noConditions())}, {}},
			want:  false, wantCalls: 3,
		},
		{
			name:  "stops at the first usable node",
			pages: [][]corev1.Node{{*testNode("a")}, {*testNode("b")}},
			want:  true, wantCalls: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := k8sfake.NewClientset()
			var tokens []string
			cs.PrependReactor("list", "nodes", func(a clienttesting.Action) (bool, runtime.Object, error) {
				i := len(tokens)
				tokens = append(tokens, a.(clienttesting.ListActionImpl).ListOptions.Continue)
				list := &corev1.NodeList{Items: tt.pages[i]}
				if i+1 < len(tt.pages) {
					list.Continue = pageToken(i + 1)
				}
				return true, list, nil
			})
			got, err := hasUsableWorkerNode(t.Context(), cs)
			if err != nil {
				t.Fatalf("hasUsableWorkerNode() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("hasUsableWorkerNode() = %v, want %v", got, tt.want)
			}
			if len(tokens) != tt.wantCalls {
				t.Fatalf("list calls = %d, want %d", len(tokens), tt.wantCalls)
			}
			for i, tok := range tokens {
				want := ""
				if i > 0 {
					want = pageToken(i)
				}
				if tok != want {
					t.Errorf("call %d continue = %q, want %q", i, tok, want)
				}
			}
		})
	}
}

func pageToken(i int) string { return "page-" + string(rune('0'+i)) }

func TestHasUsableWorkerNodeErrors(t *testing.T) {
	tests := []struct {
		name     string
		listErr  error
		wantCode errors.ErrorCode
	}{
		{"forbidden", apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", stderrors.New("no list")), errors.ErrCodeUnauthorized},
		{"unauthorized credentials", apierrors.NewUnauthorized("bad token"), errors.ErrCodeUnauthorized},
		{"network failure", &net.OpError{Op: "dial", Net: "tcp", Err: stderrors.New("connection refused")}, errors.ErrCodeUnavailable},
		{"other server error", apierrors.NewInternalError(stderrors.New("boom")), errors.ErrCodeInternal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := k8sfake.NewClientset()
			cs.PrependReactor("list", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, tt.listErr
			})
			got, err := hasUsableWorkerNode(t.Context(), cs)
			if got {
				t.Error("hasUsableWorkerNode() = true on error, want false")
			}
			errorstest.WantReportedCode(t, err, tt.wantCode)
		})
	}
}

func TestHasUsableWorkerNodeCanceledParentIssuesNoList(t *testing.T) {
	cs := k8sfake.NewClientset(testNode("w"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got, err := hasUsableWorkerNode(ctx, cs)
	if got {
		t.Error("hasUsableWorkerNode() = true with a canceled context, want false")
	}
	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
	if n := len(nodeLists(cs)); n != 0 {
		t.Errorf("list nodes calls = %d, want 0", n)
	}
}

func TestExcludeControlPlaneNodes(t *testing.T) {
	tests := []struct {
		name     string
		nodes    []*corev1.Node
		listErr  error
		want     bool
		wantWarn bool
		wantHint bool
	}{
		{name: "usable worker", nodes: []*corev1.Node{testNode("cp", controlPlane("")), testNode("w")}, want: true},
		{name: "no usable worker", nodes: []*corev1.Node{testNode("cp", controlPlane(""))}},
		{name: "forbidden warns with a hint",
			listErr:  apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", stderrors.New("no list")),
			wantWarn: true, wantHint: true},
		{name: "rejected credentials warn without the permission hint",
			listErr: apierrors.NewUnauthorized("bad token"), wantWarn: true},
		{name: "server error warns",
			listErr: apierrors.NewInternalError(stderrors.New("boom")), wantWarn: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := k8sfake.NewClientset()
			for _, n := range tt.nodes {
				if err := cs.Tracker().Add(n); err != nil {
					t.Fatalf("seed node %s: %v", n.Name, err)
				}
			}
			if tt.listErr != nil {
				cs.PrependReactor("list", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, tt.listErr
				})
			}
			logs := loggingtest.CaptureJSON(t, slog.LevelWarn)
			if got := excludeControlPlaneNodes(t.Context(), cs, PhaseDeployment); got != tt.want {
				t.Errorf("excludeControlPlaneNodes() = %v, want %v", got, tt.want)
			}
			assertNodeLookupWarning(t, logs.Bytes(), PhaseDeployment, tt.wantWarn, tt.wantHint)
		})
	}
}

// The lookup's own deadline is a lookup failure, so it warns with a timeout
// code; it must not be mistaken for the caller canceling the run.
func TestExcludeControlPlaneNodesLookupDeadlineWarns(t *testing.T) {
	logs := loggingtest.CaptureJSON(t, slog.LevelWarn)
	synctest.Test(t, func(t *testing.T) {
		cs := blockingNodeListClient{k8sfake.NewClientset()}
		_, err := hasUsableWorkerNode(t.Context(), cs)
		errorstest.WantReportedCode(t, err, errors.ErrCodeTimeout)
		if excludeControlPlaneNodes(t.Context(), cs, PhaseDeployment) {
			t.Error("excludeControlPlaneNodes() = true after the lookup timed out, want false")
		}
	})
	loggingtest.FindRecord(t, logs.Bytes(), nodeLookupWarning)
}

func TestExcludeControlPlaneNodesCanceledParentIsSilent(t *testing.T) {
	logs := loggingtest.CaptureJSON(t, slog.LevelWarn)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cs := k8sfake.NewClientset(testNode("cp", controlPlane("")), testNode("w"))
	if excludeControlPlaneNodes(ctx, cs, PhaseDeployment) {
		t.Error("excludeControlPlaneNodes() = true with a canceled parent, want false")
	}
	if out := strings.TrimSpace(logs.String()); out != "" {
		t.Errorf("canceled parent logged %q, want nothing", out)
	}
}

func assertNodeLookupWarning(t *testing.T, logs []byte, phase Phase, wantWarn, wantHint bool) {
	t.Helper()
	if !wantWarn {
		if strings.Contains(string(logs), nodeLookupWarning) {
			t.Errorf("unexpected warning; captured:\n%s", logs)
		}
		return
	}
	rec := loggingtest.FindRecord(t, logs, nodeLookupWarning)
	if rec["level"] != "WARN" {
		t.Errorf("level = %v, want WARN", rec["level"])
	}
	if rec["phase"] != string(phase) {
		t.Errorf("phase = %v, want %q", rec["phase"], phase)
	}
	if _, has := rec["hint"]; has != wantHint {
		t.Errorf("hint present = %v, want %v; record = %v", has, wantHint, rec)
	}
}

// blockingNodeListClient's node List returns only when its context ends.
type blockingNodeListClient struct{ *k8sfake.Clientset }

func (c blockingNodeListClient) CoreV1() corev1client.CoreV1Interface {
	return blockingCoreV1{c.Clientset.CoreV1()}
}

type blockingCoreV1 struct{ corev1client.CoreV1Interface }

func (c blockingCoreV1) Nodes() corev1client.NodeInterface {
	return blockingNodes{c.CoreV1Interface.Nodes()}
}

type blockingNodes struct{ corev1client.NodeInterface }

func (blockingNodes) List(ctx context.Context, _ metav1.ListOptions) (*corev1.NodeList, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// staticNodeListClient's node List returns items as given, ignoring the
// label selector.
type staticNodeListClient struct {
	*k8sfake.Clientset
	items []corev1.Node
}

func (c staticNodeListClient) CoreV1() corev1client.CoreV1Interface {
	return staticCoreV1{c.Clientset.CoreV1(), c.items}
}

type staticCoreV1 struct {
	corev1client.CoreV1Interface
	items []corev1.Node
}

func (c staticCoreV1) Nodes() corev1client.NodeInterface {
	return staticNodes{c.CoreV1Interface.Nodes(), c.items}
}

type staticNodes struct {
	corev1client.NodeInterface
	items []corev1.Node
}

func (n staticNodes) List(context.Context, metav1.ListOptions) (*corev1.NodeList, error) {
	return &corev1.NodeList{Items: n.items}, nil
}

func nodeLists(cs *k8sfake.Clientset) []clienttesting.ListAction {
	var out []clienttesting.ListAction
	for _, a := range cs.Actions() {
		if la, ok := a.(clienttesting.ListAction); ok && a.GetVerb() == "list" && a.GetResource().Resource == "nodes" {
			out = append(out, la)
		}
	}
	return out
}

// runPhase looks nodes up once per phase and hands the outcome to every
// deployer: each Job apply carries the exclusion exactly when the lookup
// succeeds and finds a usable worker.
func TestRunPhaseControlPlaneExclusion(t *testing.T) {
	tests := []struct {
		name        string
		nodes       []*corev1.Node
		forbidden   bool
		wantExclude bool
		wantWarn    bool
	}{
		{name: "control plane plus Ready worker", nodes: []*corev1.Node{testNode("cp", controlPlane("")), testNode("w")}, wantExclude: true},
		{name: "control plane only", nodes: []*corev1.Node{testNode("cp", controlPlane(""))}},
		{name: "nodes cannot be listed", nodes: []*corev1.Node{testNode("cp", controlPlane("")), testNode("w")}, forbidden: true, wantWarn: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := k8sfake.NewClientset()
			for _, n := range tt.nodes {
				if err := cs.Tracker().Add(n); err != nil {
					t.Fatalf("seed node %s: %v", n.Name, err)
				}
			}
			if tt.forbidden {
				cs.PrependReactor("list", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", stderrors.New("no list"))
				})
			}
			var applied []string
			cs.PrependReactor("patch", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
				applied = append(applied, string(a.(clienttesting.PatchAction).GetPatch()))
				return true, nil, apierrors.NewInternalError(stderrors.New("fake clientset: Job apply refused"))
			})

			logs := loggingtest.CaptureJSON(t, slog.LevelWarn)
			v := New(WithVersion("1.0.0"), WithCleanup(false))
			_, err := v.runPhase(t.Context(), cs, informers.NewSharedInformerFactory(k8sfake.NewClientset(), 0),
				twoCheckCatalog(), catalogSelection{}, PhaseConformance,
				validationWithChecks(map[Phase][]string{PhaseConformance: {"check-a", "check-b"}}))
			if err != nil {
				t.Fatalf("runPhase() error = %v", err)
			}

			if n := len(nodeLists(cs)); n != 1 {
				t.Errorf("list nodes calls = %d, want 1 per phase", n)
			}
			if len(applied) != 2 {
				t.Fatalf("applied Jobs = %d, want 2", len(applied))
			}
			for i, body := range applied {
				if got := strings.Contains(body, defaults.ControlPlaneNodeLabelKey); got != tt.wantExclude {
					t.Errorf("Job %d carries the control-plane exclusion = %v, want %v", i, got, tt.wantExclude)
				}
				if !strings.Contains(body, defaults.GPUPresentNodeLabelKey) {
					t.Errorf("Job %d lost the prefer-CPU term", i)
				}
			}
			assertNodeLookupWarning(t, logs.Bytes(), PhaseConformance, tt.wantWarn, tt.wantWarn)
		})
	}
}

// A phase that deploys nothing looks nothing up.
func TestRunPhaseNoEntriesSkipsNodeLookup(t *testing.T) {
	cs := k8sfake.NewClientset(testNode("cp", controlPlane("")), testNode("w"))
	v := New(WithVersion("1.0.0"), WithCleanup(false))
	_, err := v.runPhase(t.Context(), cs, informers.NewSharedInformerFactory(k8sfake.NewClientset(), 0),
		twoCheckCatalog(), catalogSelection{}, PhaseConformance, validationWithChecks(nil))
	if err != nil {
		t.Fatalf("runPhase() error = %v", err)
	}
	if n := len(nodeLists(cs)); n != 0 {
		t.Errorf("list nodes calls = %d, want 0", n)
	}
}

// A cancel that lands while the node List is in flight interrupts the phase
// before any Job is applied, and the lookup failure it causes stays silent.
func TestRunPhaseCanceledDuringNodeLookup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cs := k8sfake.NewClientset(testNode("cp", controlPlane("")), testNode("w"))
	cs.PrependReactor("list", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) {
		cancel()
		return true, nil, context.Canceled
	})
	logs := loggingtest.CaptureJSON(t, slog.LevelWarn)
	v := New(WithVersion("1.0.0"), WithCleanup(false))
	result, err := v.runPhase(ctx, cs, informers.NewSharedInformerFactory(k8sfake.NewClientset(), 0),
		twoCheckCatalog(), catalogSelection{}, PhaseConformance,
		validationWithChecks(map[Phase][]string{PhaseConformance: {"check-a", "check-b"}}))
	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
	if result == nil || result.Status != ctrf.StatusOther {
		t.Fatalf("result = %+v, want an interrupted phase", result)
	}
	tests := result.Report.Results.Tests
	if len(tests) != 3 || tests[0].Message != notRunCanceledReason || tests[1].Message != notRunCanceledReason ||
		tests[2].Name != interruptedTestName {

		t.Errorf("report tests = %+v, want both checks not run plus the interruption entry", tests)
	}
	if n := len(nodeLists(cs)); n != 1 {
		t.Errorf("list nodes calls = %d, want 1", n)
	}
	for _, a := range cs.Actions() {
		if a.GetResource().Resource == "jobs" {
			t.Errorf("unexpected Job action after cancel: %v", a)
		}
	}
	assertNodeLookupWarning(t, logs.Bytes(), PhaseConformance, false, false)
}

func twoCheckCatalog() *catalog.ValidatorCatalog {
	return &catalog.ValidatorCatalog{Validators: []catalog.ValidatorEntry{
		{Name: "check-a", Phase: "conformance", Image: "example.com/aicr/check:v1"},
		{Name: "check-b", Phase: "conformance", Image: "example.com/aicr/check:v1"},
	}}
}
