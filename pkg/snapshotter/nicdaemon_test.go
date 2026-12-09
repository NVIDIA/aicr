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

package snapshotter

import (
	"context"
	stderrors "errors"
	"slices"
	"testing"
	"time"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"github.com/nvidia/k8s-launch-kit/pkg/nicconfigdaemon"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func nicTestNode(name string, ready, unschedulable bool) *corev1.Node {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       corev1.NodeSpec{Unschedulable: unschedulable},
		Status: corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}},
		},
	}
}

func nicTestDaemonSet(namespace string, desired, ready int32) *appsv1.DaemonSet {
	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: nicconfigdaemon.DaemonSetName, Namespace: namespace},
		Status:     appsv1.DaemonSetStatus{DesiredNumberScheduled: desired, NumberReady: ready},
	}
}

func nicTestDevice(name, node string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": nicDeviceGVR.GroupVersion().String(),
		"kind":       "NicDevice",
		"metadata":   map[string]any{"name": name, "namespace": nicconfigdaemon.Namespace},
		"status":     map[string]any{"node": node},
	}}
}

func nicTestDynamicClient(objects ...runtime.Object) dynamic.Interface {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{nicDeviceGVR: "NicDeviceList"}, objects...)
}

func allowNICDaemonAccess(clientset *fake.Clientset, allowed bool) {
	clientset.PrependReactor("create", "selfsubjectaccessreviews",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			review, _ := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
			review.Status.Allowed = allowed
			return true, review, nil
		})
}

// nicDaemonHarness replaces the launch-kit seams with fakes and records what
// the bootstrap asked of them.
type nicDaemonHarness struct {
	clientset *fake.Clientset
	crClient  ctrlclient.Client
	ensured   []nicconfigdaemon.Options
	cleanups  int
	ensureErr error
}

func newNICDaemonHarness(t *testing.T, existingCRDs []string, clusterObjects ...runtime.Object) *nicDaemonHarness {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := apiextv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add apiextensions scheme: %v", err)
	}
	builder := ctrlfake.NewClientBuilder().WithScheme(scheme)
	for _, name := range existingCRDs {
		builder = builder.WithObjects(&apiextv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: name}})
	}

	h := &nicDaemonHarness{
		clientset: fake.NewClientset(clusterObjects...),
		crClient:  builder.Build(),
	}
	allowNICDaemonAccess(h.clientset, true)

	crdNames, err := nicDaemonCRDNames()
	if err != nil {
		t.Fatalf("nicDaemonCRDNames: %v", err)
	}
	devices := nicTestDynamicClient()

	origClient, origDevices := newNICDaemonClient, newNICDeviceClient
	origEnsure, origCleanup, origWait := ensureNICDaemon, cleanupNICDaemon, waitNICDaemonNamespaceDeleted
	origReady, origDeviceWait := nicDaemonReadyTimeout, nicDeviceWaitTimeout
	t.Cleanup(func() {
		newNICDaemonClient, newNICDeviceClient = origClient, origDevices
		ensureNICDaemon, cleanupNICDaemon, waitNICDaemonNamespaceDeleted = origEnsure, origCleanup, origWait
		nicDaemonReadyTimeout, nicDeviceWaitTimeout = origReady, origDeviceWait
	})

	nicDaemonReadyTimeout, nicDeviceWaitTimeout = 2*time.Second, 2*time.Second
	newNICDaemonClient = func(string) (ctrlclient.Client, *rest.Config, error) {
		return h.crClient, &rest.Config{}, nil
	}
	newNICDeviceClient = func(*rest.Config) (dynamic.Interface, error) { return devices, nil }
	ensureNICDaemon = func(ctx context.Context, c ctrlclient.Client, opts nicconfigdaemon.Options) error {
		h.ensured = append(h.ensured, opts)
		if h.ensureErr != nil {
			return h.ensureErr
		}
		for _, name := range crdNames {
			crd := &apiextv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: name}}
			if createErr := c.Create(ctx, crd); createErr != nil && !apierrors.IsAlreadyExists(createErr) {
				return createErr
			}
		}
		nodes := int32(len(opts.NodeNames)) //nolint:gosec // test node counts are tiny
		if _, createErr := h.clientset.AppsV1().DaemonSets(nicconfigdaemon.Namespace).Create(ctx,
			nicTestDaemonSet(nicconfigdaemon.Namespace, nodes, nodes), metav1.CreateOptions{}); createErr != nil {
			return createErr
		}
		for _, node := range opts.NodeNames {
			if _, createErr := devices.Resource(nicDeviceGVR).Namespace(nicconfigdaemon.Namespace).Create(ctx,
				nicTestDevice("dev-"+node, node), metav1.CreateOptions{}); createErr != nil {
				return createErr
			}
		}
		return nil
	}
	cleanupNICDaemon = func(context.Context, ctrlclient.Client) error {
		h.cleanups++
		return nil
	}
	waitNICDaemonNamespaceDeleted = func(context.Context, ctrlclient.Client, time.Duration) error { return nil }

	return h
}

func (h *nicDaemonHarness) crdNames(t *testing.T) []string {
	t.Helper()
	var list apiextv1.CustomResourceDefinitionList
	if err := h.crClient.List(context.Background(), &list); err != nil {
		t.Fatalf("list CRDs: %v", err)
	}
	names := make([]string, 0, len(list.Items))
	for i := range list.Items {
		names = append(names, list.Items[i].Name)
	}
	slices.Sort(names)
	return names
}

func TestBootstrapNICDaemon_ExistingDaemonIsLeftAlone(t *testing.T) {
	for _, namespace := range nicDaemonNamespaces {
		t.Run(namespace, func(t *testing.T) {
			h := newNICDaemonHarness(t, nil, nicTestDaemonSet(namespace, 1, 1), nicTestNode("n1", true, false))

			teardown, err := bootstrapNICDaemon(context.Background(), h.clientset, &AgentConfig{Cleanup: true})
			if err != nil {
				t.Fatalf("bootstrapNICDaemon: %v", err)
			}
			teardown()

			if len(h.ensured) != 0 || h.cleanups != 0 {
				t.Errorf("existing daemon was touched: ensure calls=%d cleanup calls=%d", len(h.ensured), h.cleanups)
			}
		})
	}
}

func TestBootstrapNICDaemon_InstallsAndRemovesOnlyWhatItCreated(t *testing.T) {
	crdNames, err := nicDaemonCRDNames()
	if err != nil || len(crdNames) < 2 {
		t.Fatalf("nicDaemonCRDNames = %v, %v; want at least two names", crdNames, err)
	}
	preexisting := crdNames[0]

	h := newNICDaemonHarness(t, []string{preexisting},
		nicTestNode("ready-b", true, false),
		nicTestNode("ready-a", true, false),
		nicTestNode("not-ready", false, false),
		nicTestNode("cordoned", true, true),
	)

	teardown, err := bootstrapNICDaemon(context.Background(), h.clientset, &AgentConfig{Cleanup: true})
	if err != nil {
		t.Fatalf("bootstrapNICDaemon: %v", err)
	}

	if len(h.ensured) != 1 {
		t.Fatalf("ensure calls = %d, want 1", len(h.ensured))
	}
	opts := h.ensured[0]
	if want := []string{"ready-a", "ready-b"}; !slices.Equal(opts.NodeNames, want) {
		t.Errorf("NodeNames = %v, want %v", opts.NodeNames, want)
	}
	if opts.Repository == "" || opts.Version == "" {
		t.Errorf("daemon image not set: repository=%q version=%q", opts.Repository, opts.Version)
	}
	if got := h.crdNames(t); !slices.Equal(got, crdNames) {
		t.Fatalf("CRDs after bootstrap = %v, want %v", got, crdNames)
	}

	teardown()

	if h.cleanups != 1 {
		t.Errorf("cleanup calls = %d, want 1", h.cleanups)
	}
	if got := h.crdNames(t); !slices.Equal(got, []string{preexisting}) {
		t.Errorf("CRDs after teardown = %v, want only the pre-existing %q", got, preexisting)
	}
}

func TestBootstrapNICDaemon_NoCleanupLeavesDaemon(t *testing.T) {
	h := newNICDaemonHarness(t, nil, nicTestNode("n1", true, false))

	teardown, err := bootstrapNICDaemon(context.Background(), h.clientset, &AgentConfig{Cleanup: false})
	if err != nil {
		t.Fatalf("bootstrapNICDaemon: %v", err)
	}
	teardown()

	if h.cleanups != 0 {
		t.Errorf("cleanup calls = %d, want 0 with Cleanup disabled", h.cleanups)
	}
	if got := h.crdNames(t); len(got) == 0 {
		t.Error("CRDs were removed with Cleanup disabled")
	}
}

func TestBootstrapNICDaemon_Failures(t *testing.T) {
	tests := []struct {
		name        string
		nodes       []runtime.Object
		arrange     func(h *nicDaemonHarness)
		wantCode    errors.ErrorCode
		wantEnsures int
		wantCleanup int
	}{
		{
			name:     "permission denied before any write",
			nodes:    []runtime.Object{nicTestNode("n1", true, false)},
			arrange:  func(h *nicDaemonHarness) { allowNICDaemonAccess(h.clientset, false) },
			wantCode: errors.ErrCodeUnauthorized,
		},
		{
			name:  "unreadable namespace is not an absent daemon",
			nodes: []runtime.Object{nicTestNode("n1", true, false)},
			arrange: func(h *nicDaemonHarness) {
				h.clientset.PrependReactor("get", "daemonsets", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "daemonsets"},
						nicconfigdaemon.DaemonSetName, stderrors.New("denied"))
				})
			},
			wantCode: errors.ErrCodeUnauthorized,
		},
		{
			name:     "no Ready schedulable node",
			nodes:    []runtime.Object{nicTestNode("not-ready", false, false), nicTestNode("cordoned", true, true)},
			wantCode: errors.ErrCodeUnavailable,
		},
		{
			name:        "ensure fails and partial install is removed",
			nodes:       []runtime.Object{nicTestNode("n1", true, false)},
			arrange:     func(h *nicDaemonHarness) { h.ensureErr = stderrors.New("apply failed") },
			wantCode:    errors.ErrCodeInternal,
			wantEnsures: 1,
			wantCleanup: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newNICDaemonHarness(t, nil, tt.nodes...)
			if tt.arrange != nil {
				tt.arrange(h)
			}

			teardown, err := bootstrapNICDaemon(context.Background(), h.clientset, &AgentConfig{Cleanup: true})
			if teardown != nil {
				t.Error("teardown returned alongside an error")
			}
			errorstest.WantReportedCode(t, err, tt.wantCode)
			if len(h.ensured) != tt.wantEnsures {
				t.Errorf("ensure calls = %d, want %d", len(h.ensured), tt.wantEnsures)
			}
			if h.cleanups != tt.wantCleanup {
				t.Errorf("cleanup calls = %d, want %d", h.cleanups, tt.wantCleanup)
			}
		})
	}
}

func TestWaitNICDaemonReady_Timeout(t *testing.T) {
	tests := []struct {
		name    string
		ready   int32
		wantErr bool
	}{
		{name: "some pods Ready proceeds", ready: 1},
		{name: "no pod Ready fails", ready: 0, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := nicDaemonReadyTimeout
			nicDaemonReadyTimeout = 50 * time.Millisecond
			t.Cleanup(func() { nicDaemonReadyTimeout = orig })

			clientset := fake.NewClientset(nicTestDaemonSet(nicconfigdaemon.Namespace, 3, tt.ready))
			err := waitNICDaemonReady(context.Background(), clientset)
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("waitNICDaemonReady: %v", err)
				}
				return
			}
			errorstest.WantReportedCode(t, err, errors.ErrCodeTimeout)
		})
	}
}

func TestWaitNICDevices(t *testing.T) {
	tests := []struct {
		name    string
		devices []runtime.Object
		wantMax time.Duration
	}{
		{
			name:    "every node published returns at once",
			devices: []runtime.Object{nicTestDevice("a", "n1"), nicTestDevice("b", "n2"), nicTestDevice("c", "n1")},
			wantMax: time.Second,
		},
		{
			name:    "a node that never publishes is not fatal",
			devices: []runtime.Object{nicTestDevice("a", "n1")},
			wantMax: 5 * time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := nicDeviceWaitTimeout
			nicDeviceWaitTimeout = 100 * time.Millisecond
			t.Cleanup(func() { nicDeviceWaitTimeout = orig })

			start := time.Now()
			waitNICDevices(context.Background(), nicTestDynamicClient(tt.devices...), []string{"n1", "n2"})
			if elapsed := time.Since(start); elapsed > tt.wantMax {
				t.Errorf("waitNICDevices took %v, want under %v", elapsed, tt.wantMax)
			}
		})
	}
}

func TestDeployAndCollect_BootstrapRequiresDiscoverNetwork(t *testing.T) {
	_, _, err := DeployAndCollect(context.Background(), &AgentConfig{
		Namespace:          "default",
		BootstrapNICDaemon: true,
	})
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
}
