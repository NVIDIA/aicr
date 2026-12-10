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
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"github.com/nvidia/k8s-launch-kit/pkg/nicconfigdaemon"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

var nicTestSelector = map[string]string{"pool": "gpu"}

func nicTestNode(name string, ready, unschedulable bool) *corev1.Node {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: nicTestSelector},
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
	return nicTestDeviceIn(nicconfigdaemon.Namespace, name, node)
}

func nicTestDeviceIn(namespace, name, node string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": nicDeviceGVR.GroupVersion().String(),
		"kind":       "NicDevice",
		"metadata":   map[string]any{"name": name, "namespace": namespace, "uid": namespace + "/" + name},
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
	devices   dynamic.Interface
	ensured   []nicconfigdaemon.Options
	cleanups  int
	ensureErr error
	// onEnsure runs inside the Ensure stub, after it has created the CRDs.
	onEnsure func()
	// unpublished leaves the bootstrapped daemon without NicDevices.
	unpublished bool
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
		devices:   nicTestDynamicClient(),
	}
	allowNICDaemonAccess(h.clientset, true)

	crdNames, err := nicDaemonCRDNames()
	if err != nil {
		t.Fatalf("nicDaemonCRDNames: %v", err)
	}
	devices := h.devices

	origClient, origDevices := newNICDaemonClient, newNICDeviceClient
	origEnsure, origCleanup, origWait := ensureNICDaemon, cleanupNICDaemon, waitNICDaemonNamespaceDeleted
	origReady, origDeviceWait := nicDaemonReadyTimeout, nicDeviceWaitTimeout
	t.Cleanup(func() {
		newNICDaemonClient, newNICDeviceClient = origClient, origDevices
		ensureNICDaemon, cleanupNICDaemon, waitNICDaemonNamespaceDeleted = origEnsure, origCleanup, origWait
		nicDaemonReadyTimeout, nicDeviceWaitTimeout = origReady, origDeviceWait
	})

	nicDaemonReadyTimeout, nicDeviceWaitTimeout = 2*time.Second, 2*time.Second
	newNICDaemonClient = func(*rest.Config) (ctrlclient.Client, error) { return h.crClient, nil }
	newNICDeviceClient = func(*rest.Config) (dynamic.Interface, error) { return devices, nil }
	ensureNICDaemon = func(ctx context.Context, c ctrlclient.Client, opts nicconfigdaemon.Options) error {
		h.ensured = append(h.ensured, opts)
		for _, name := range crdNames {
			crd := &apiextv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name)}}
			if createErr := c.Create(ctx, crd); createErr != nil && !apierrors.IsAlreadyExists(createErr) {
				return createErr
			}
		}
		if h.onEnsure != nil {
			h.onEnsure()
		}
		// A failing Ensure has already created the CRDs, as the real one
		// has by the time a later manifest is refused.
		if h.ensureErr != nil {
			return h.ensureErr
		}
		nodes := int32(len(opts.NodeNames)) //nolint:gosec // test node counts are tiny
		if _, createErr := h.clientset.AppsV1().DaemonSets(nicconfigdaemon.Namespace).Create(ctx,
			nicTestDaemonSet(nicconfigdaemon.Namespace, nodes, nodes), metav1.CreateOptions{}); createErr != nil {
			return createErr
		}
		if h.unpublished {
			return nil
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

			teardown, err := bootstrapNICDaemon(context.Background(), h.clientset, &rest.Config{}, &AgentConfig{Cleanup: true, NodeSelector: nicTestSelector})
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
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "ready-unselected"},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			},
		},
	)

	teardown, err := bootstrapNICDaemon(context.Background(), h.clientset, &rest.Config{}, &AgentConfig{Cleanup: true, NodeSelector: nicTestSelector})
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
	if opts.Repository == "" || !strings.HasSuffix(opts.Image(), "@"+defaults.NICDaemonImageDigest) {
		t.Errorf("daemon image %q is not pinned to %s", opts.Image(), defaults.NICDaemonImageDigest)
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

// With no selector the daemon goes to the GPU-labeled nodes, also in the
// modes where the agent Job itself is not auto-targeted to them.
func TestBootstrapNICDaemon_NoSelectorUsesGPUNodes(t *testing.T) {
	gpuNode := nicTestNode("gpu", true, false)
	gpuNode.Labels = map[string]string{defaults.GPUPresentNodeLabelKey: "true"}
	h := newNICDaemonHarness(t, nil, gpuNode, nicTestNode("cpu", true, false))

	teardown, err := bootstrapNICDaemon(context.Background(), h.clientset, &rest.Config{},
		&AgentConfig{Cleanup: true, RuntimeClassName: "nvidia"})
	if err != nil {
		t.Fatalf("bootstrapNICDaemon: %v", err)
	}
	teardown()

	if len(h.ensured) != 1 {
		t.Fatalf("ensure calls = %d, want 1", len(h.ensured))
	}
	if want := []string{"gpu"}; !slices.Equal(h.ensured[0].NodeNames, want) {
		t.Errorf("NodeNames = %v, want %v", h.ensured[0].NodeNames, want)
	}
}

func TestBootstrapNICDaemon_NoCleanupLeavesDaemon(t *testing.T) {
	h := newNICDaemonHarness(t, nil, nicTestNode("n1", true, false))

	teardown, err := bootstrapNICDaemon(context.Background(), h.clientset, &rest.Config{}, &AgentConfig{Cleanup: false, NodeSelector: nicTestSelector})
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
		selector    map[string]string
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
			name:     "no node selector",
			nodes:    []runtime.Object{nicTestNode("n1", true, false)},
			selector: map[string]string{},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "node selector matches no node",
			nodes:    []runtime.Object{nicTestNode("n1", true, false)},
			selector: map[string]string{"pool": "other"},
			wantCode: errors.ErrCodeUnavailable,
		},
		{
			name:     "no Ready schedulable node",
			nodes:    []runtime.Object{nicTestNode("not-ready", false, false), nicTestNode("cordoned", true, true)},
			wantCode: errors.ErrCodeUnavailable,
		},
		{
			name: "fixed-name objects without the daemon are not adopted",
			nodes: []runtime.Object{
				nicTestNode("n1", true, false),
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nicconfigdaemon.Namespace}},
				&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: nicconfigdaemon.ClusterRoleName}},
			},
			wantCode: errors.ErrCodeConflict,
		},
		{
			name:  "existing NicDevices are not handed to a new daemon",
			nodes: []runtime.Object{nicTestNode("n1", true, false)},
			arrange: func(h *nicDaemonHarness) {
				_, _ = h.devices.Resource(nicDeviceGVR).Namespace("custom-network-operator").Create(context.Background(),
					nicTestDeviceIn("custom-network-operator", "left-behind", "n1"), metav1.CreateOptions{})
			},
			wantCode: errors.ErrCodeConflict,
		},
		{
			name:  "OpenShift is refused",
			nodes: []runtime.Object{nicTestNode("n1", true, false)},
			arrange: func(h *nicDaemonHarness) {
				h.clientset.Resources = []*metav1.APIResourceList{{GroupVersion: openShiftConfigGroup + "/v1"}}
			},
			wantCode: errors.ErrCodeInvalidRequest,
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

			selector := tt.selector
			if selector == nil {
				selector = nicTestSelector
			}

			teardown, err := bootstrapNICDaemon(context.Background(), h.clientset, &rest.Config{},
				&AgentConfig{Cleanup: true, NodeSelector: selector})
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

// A failed or aborted bootstrap is rolled back even with Cleanup disabled,
// which keeps only a working daemon.
func TestBootstrapNICDaemon_RollsBackWithoutCleanup(t *testing.T) {
	tests := []struct {
		name     string
		arrange  func(h *nicDaemonHarness, cancel context.CancelFunc)
		wantCode errors.ErrorCode
	}{
		{
			name:     "ensure fails",
			arrange:  func(h *nicDaemonHarness, _ context.CancelFunc) { h.ensureErr = stderrors.New("apply failed") },
			wantCode: errors.ErrCodeInternal,
		},
		{
			name: "canceled during ensure",
			arrange: func(h *nicDaemonHarness, cancel context.CancelFunc) {
				h.onEnsure = cancel
				h.ensureErr = context.Canceled
			},
			wantCode: errors.ErrCodeCanceled,
		},
		{
			name: "canceled while waiting for NicDevices",
			arrange: func(h *nicDaemonHarness, cancel context.CancelFunc) {
				h.unpublished = true
				fakeDevices, ok := h.devices.(*dynamicfake.FakeDynamicClient)
				if !ok {
					panic("harness NicDevice client is not the fake")
				}
				fakeDevices.PrependWatchReactor(nicDeviceGVR.Resource, func(k8stesting.Action) (bool, watch.Interface, error) {
					cancel()
					return false, nil, nil
				})
			},
			wantCode: errors.ErrCodeCanceled,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newNICDaemonHarness(t, nil, nicTestNode("n1", true, false))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tt.arrange(h, cancel)

			teardown, err := bootstrapNICDaemon(ctx, h.clientset, &rest.Config{}, &AgentConfig{Cleanup: false, NodeSelector: nicTestSelector})
			if teardown != nil {
				t.Error("teardown returned alongside an error")
			}
			errorstest.WantReportedCode(t, err, tt.wantCode)
			if len(h.ensured) != 1 {
				t.Errorf("ensure calls = %d, want 1", len(h.ensured))
			}
			if h.cleanups != 1 {
				t.Errorf("cleanup calls = %d, want 1", h.cleanups)
			}
			if got := h.crdNames(t); len(got) != 0 {
				t.Errorf("CRDs left after rollback: %v", got)
			}
		})
	}
}

// A run that a provider file rejects must not have installed the daemon first.
func TestDeployAndWaitForResult_BootstrapRunsAfterFreeRejections(t *testing.T) {
	h := newNICDaemonHarness(t, nil, nicTestNode("n1", true, false))

	_, err := deployAndWaitForResult(context.Background(), h.clientset, &rest.Config{}, &AgentConfig{
		Namespace:          "aicr",
		Image:              "ghcr.io/nvidia/aicr:test",
		Cleanup:            true,
		DiscoverNetwork:    true,
		BootstrapNICDaemon: true,
		AKSGPUPoolsPath:    filepath.Join(t.TempDir(), "missing.json"),
	}, "run", "cm://aicr/aicr-snapshot", false)
	if err == nil {
		t.Fatal("deployAndWaitForResult() = nil error, want the pool file rejection")
	}
	if len(h.ensured) != 0 || h.cleanups != 0 {
		t.Errorf("daemon touched before the rejection: ensure calls=%d cleanup calls=%d", len(h.ensured), h.cleanups)
	}
}

func TestDeleteNICDaemonCRD(t *testing.T) {
	const name = "nicdevices.configuration.net.nvidia.com"
	tests := []struct {
		name       string
		createdUID types.UID
		devices    []runtime.Object
		wantKept   bool
	}{
		{name: "unused and unchanged is deleted", createdUID: "uid-1"},
		{name: "replaced since the bootstrap is kept", createdUID: "uid-0", wantKept: true},
		{
			name:       "kind still in use is kept",
			createdUID: "uid-1",
			devices:    []runtime.Object{nicTestDeviceIn("other", "a", "n1")},
			wantKept:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := apiextv1.AddToScheme(scheme); err != nil {
				t.Fatalf("add apiextensions scheme: %v", err)
			}
			crd := &apiextv1.CustomResourceDefinition{
				ObjectMeta: metav1.ObjectMeta{Name: name, UID: "uid-1"},
				Spec: apiextv1.CustomResourceDefinitionSpec{
					Group:    nicDeviceGVR.Group,
					Names:    apiextv1.CustomResourceDefinitionNames{Plural: nicDeviceGVR.Resource},
					Versions: []apiextv1.CustomResourceDefinitionVersion{{Name: nicDeviceGVR.Version, Served: true}},
				},
			}
			c := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(crd).Build()

			if err := deleteNICDaemonCRD(context.Background(), c, nicTestDynamicClient(tt.devices...), name, tt.createdUID); err != nil {
				t.Fatalf("deleteNICDaemonCRD: %v", err)
			}

			err := c.Get(context.Background(), ctrlclient.ObjectKey{Name: name}, &apiextv1.CustomResourceDefinition{})
			if kept := err == nil; kept != tt.wantKept {
				t.Errorf("CRD kept = %v (get error %v), want %v", kept, err, tt.wantKept)
			}
		})
	}
}

// A rollout that does not complete fails, also when some pods are Ready, and
// says why.
func TestWaitNICDaemonReady_Timeout(t *testing.T) {
	warning := func(name, reason, message string, at time.Time) *corev1.Event {
		return &corev1.Event{
			ObjectMeta:    metav1.ObjectMeta{Name: name, Namespace: nicconfigdaemon.Namespace},
			Type:          corev1.EventTypeWarning,
			Reason:        reason,
			Message:       message,
			LastTimestamp: metav1.NewTime(at),
		}
	}
	now := time.Now()
	tests := []struct {
		name    string
		desired int32
		ready   int32
		events  []runtime.Object
		want    []string
		notWant string
	}{
		{name: "some pods Ready", desired: 3, ready: 1, want: []string{"1 of 3 pods Ready"}},
		{
			name: "no pod was created",
			events: []runtime.Object{
				warning("old", "FailedCreate", "older rejection", now.Add(-time.Minute)),
				warning("new", "FailedCreate", "pods are forbidden", now),
				&corev1.Event{
					ObjectMeta: metav1.ObjectMeta{Name: "normal", Namespace: nicconfigdaemon.Namespace},
					Type:       corev1.EventTypeNormal,
					Reason:     "SuccessfulCreate",
					Message:    "created pod",
				},
			},
			want:    []string{"0 of 0 pods Ready", "FailedCreate: pods are forbidden | FailedCreate: older rejection"},
			notWant: "SuccessfulCreate",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := nicDaemonReadyTimeout
			nicDaemonReadyTimeout = 50 * time.Millisecond
			t.Cleanup(func() { nicDaemonReadyTimeout = orig })

			objects := append([]runtime.Object{nicTestDaemonSet(nicconfigdaemon.Namespace, tt.desired, tt.ready)}, tt.events...)
			err := waitNICDaemonReady(context.Background(), fake.NewClientset(objects...))
			errorstest.WantReportedCode(t, err, errors.ErrCodeTimeout)
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
			if tt.notWant != "" && strings.Contains(err.Error(), tt.notWant) {
				t.Errorf("error %q contains %q", err, tt.notWant)
			}
		})
	}
}

func TestWaitNICDevices(t *testing.T) {
	cleared := nicTestDevice("a", "n1")
	unstructured.RemoveNestedField(cleared.Object, "status", "node")

	tests := []struct {
		name string
		// devices is what the first List returns.
		devices []runtime.Object
		// update and late are applied, in that order, once the watch is
		// registered, so neither event can fall between the list and it.
		update      *unstructured.Unstructured
		late        *unstructured.Unstructured
		timeout     time.Duration
		wantWaits   bool
		wantWatches int
	}{
		{
			name:    "every node published returns at once",
			devices: []runtime.Object{nicTestDevice("a", "n1"), nicTestDevice("b", "n2"), nicTestDevice("c", "n1")},
			timeout: time.Minute,
		},
		{
			name:    "a device in another namespace counts",
			devices: []runtime.Object{nicTestDevice("a", "n1"), nicTestDeviceIn("nvidia-network-operator", "b", "n2")},
			timeout: time.Minute,
		},
		{
			name:        "a device published during the wait ends it",
			devices:     []runtime.Object{nicTestDevice("a", "n1")},
			late:        nicTestDevice("b", "n2"),
			timeout:     time.Minute,
			wantWatches: 1,
		},
		{
			name:        "a device that stops naming its node no longer covers it",
			devices:     []runtime.Object{nicTestDevice("a", "n1")},
			update:      cleared,
			late:        nicTestDevice("b", "n2"),
			timeout:     300 * time.Millisecond,
			wantWaits:   true,
			wantWatches: 1,
		},
		{
			name:        "a node that never publishes waits out the timeout and is not fatal",
			devices:     []runtime.Object{nicTestDevice("a", "n1")},
			timeout:     200 * time.Millisecond,
			wantWaits:   true,
			wantWatches: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := nicDeviceWaitTimeout
			nicDeviceWaitTimeout = tt.timeout
			t.Cleanup(func() { nicDeviceWaitTimeout = orig })

			client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
				map[schema.GroupVersionResource]string{nicDeviceGVR: "NicDeviceList"}, tt.devices...)
			watches := 0
			client.PrependWatchReactor(nicDeviceGVR.Resource, func(k8stesting.Action) (bool, watch.Interface, error) {
				watches++
				watcher, watchErr := client.Tracker().Watch(nicDeviceGVR, metav1.NamespaceAll)
				if watchErr != nil {
					return true, nil, watchErr
				}
				if tt.update != nil {
					if updateErr := client.Tracker().Update(nicDeviceGVR, tt.update, tt.update.GetNamespace()); updateErr != nil {
						return true, nil, updateErr
					}
				}
				if tt.late != nil {
					if createErr := client.Tracker().Create(nicDeviceGVR, tt.late, tt.late.GetNamespace()); createErr != nil {
						return true, nil, createErr
					}
				}
				return true, watcher, nil
			})

			start := time.Now()
			waitNICDevices(context.Background(), client, []string{"n1", "n2"})
			elapsed := time.Since(start)
			if waited := elapsed >= tt.timeout; waited != tt.wantWaits {
				t.Errorf("waitNICDevices took %v with a %v timeout, waited out = %v, want %v",
					elapsed, tt.timeout, waited, tt.wantWaits)
			}
			if watches != tt.wantWatches {
				t.Errorf("watches opened = %d, want %d", watches, tt.wantWatches)
			}
		})
	}
}

func TestDrainWatch(t *testing.T) {
	tests := []struct {
		name    string
		event   watch.Event
		wantErr bool
	}{
		{
			name: "an expired resource version ends the watch for a relist",
			event: watch.Event{Type: watch.Error, Object: &metav1.Status{
				Status: metav1.StatusFailure, Reason: metav1.StatusReasonExpired, Code: 410,
			}},
		},
		{
			name: "a denied watch is an error",
			event: watch.Event{Type: watch.Error, Object: &metav1.Status{
				Status: metav1.StatusFailure, Reason: metav1.StatusReasonForbidden, Code: 403,
			}},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			watcher := watch.NewFakeWithChanSize(1, false)
			watcher.Action(tt.event.Type, tt.event.Object)

			met, err := drainWatch(context.Background(), watcher, func(watch.Event) bool { return true })
			if met {
				t.Error("drainWatch reported the condition met on an error event")
			}
			if (err != nil) != tt.wantErr {
				t.Errorf("drainWatch() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr && !apierrors.IsForbidden(err) {
				t.Errorf("drainWatch() error = %v, want Forbidden", err)
			}
		})
	}
}

func TestRejectNICDaemonNamespace(t *testing.T) {
	tests := []struct {
		name      string
		namespace string
		output    string
		wantErr   bool
	}{
		{"other namespaces", "gpu-operator", "cm://gpu-operator/aicr-snapshot", false},
		{"agent in the daemon namespace", nicconfigdaemon.Namespace, "cm://gpu-operator/aicr-snapshot", true},
		{"output in the daemon namespace", "gpu-operator", "cm://" + nicconfigdaemon.Namespace + "/result", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := rejectNICDaemonNamespace(tt.namespace, tt.output)
			if (err != nil) != tt.wantErr {
				t.Fatalf("rejectNICDaemonNamespace() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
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
