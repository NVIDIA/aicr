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
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/logging/loggingtest"
	l8kconfig "github.com/nvidia/k8s-launch-kit/pkg/config"
	"github.com/nvidia/k8s-launch-kit/pkg/nicconfigdaemon"
	"gopkg.in/yaml.v3"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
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

var nicTemplateGVR = nicDeviceGVR.GroupVersion().WithResource("nicconfigurationtemplates")

func nicTestDynamicClient(objects ...runtime.Object) dynamic.Interface {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			nicDeviceGVR:   "NicDeviceList",
			nicTemplateGVR: "NicConfigurationTemplateList",
		}, objects...)
}

// nicTestCRD is the served CRD of a configuration.net.nvidia.com kind.
func nicTestCRD(gvr schema.GroupVersionResource) *apiextv1.CustomResourceDefinition {
	return &apiextv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: gvr.GroupResource().String()},
		Spec: apiextv1.CustomResourceDefinitionSpec{
			Group:    gvr.Group,
			Names:    apiextv1.CustomResourceDefinitionNames{Plural: gvr.Resource},
			Versions: []apiextv1.CustomResourceDefinitionVersion{{Name: gvr.Version, Served: true}},
		},
	}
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
	// notReady leaves the bootstrapped daemon without a Ready pod.
	notReady bool
	// crdGetErr, when set, fails every CRD read after the first
	// crdGetsBeforeErr.
	crdGetErr        error
	crdGetsBeforeErr int
}

func newNICDaemonHarness(t *testing.T, existingCRDs []string, clusterObjects ...runtime.Object) *nicDaemonHarness {
	t.Helper()

	scheme := runtime.NewScheme()
	if err := apiextv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add apiextensions scheme: %v", err)
	}
	h := &nicDaemonHarness{
		clientset: fake.NewClientset(clusterObjects...),
		devices:   nicTestDynamicClient(),
	}
	builder := ctrlfake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
			if h.crdGetErr != nil {
				if h.crdGetsBeforeErr == 0 {
					return h.crdGetErr
				}
				h.crdGetsBeforeErr--
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	for _, name := range existingCRDs {
		builder = builder.WithObjects(&apiextv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: name}})
	}
	h.crClient = builder.Build()
	allowNICDaemonAccess(h.clientset, true)

	crdNames, err := nicDaemonCRDNames()
	if err != nil {
		t.Fatalf("nicDaemonCRDNames: %v", err)
	}
	devices := h.devices

	origClient, origDevices := newNICDaemonClient, newNICDeviceClient
	origEnsure, origCleanup, origWait := ensureNICDaemon, cleanupNICDaemon, waitNICDaemonNamespaceDeleted
	origReady, origDeviceWait, origSettle := nicDaemonReadyTimeout, nicDeviceWaitTimeout, nicDeviceSettleTime
	origDefaults := launchKitDefaults
	t.Cleanup(func() {
		launchKitDefaults = origDefaults
		newNICDaemonClient, newNICDeviceClient = origClient, origDevices
		ensureNICDaemon, cleanupNICDaemon, waitNICDaemonNamespaceDeleted = origEnsure, origCleanup, origWait
		nicDaemonReadyTimeout, nicDeviceWaitTimeout, nicDeviceSettleTime = origReady, origDeviceWait, origSettle
	})

	nicDaemonReadyTimeout, nicDeviceWaitTimeout, nicDeviceSettleTime = 2*time.Second, 2*time.Second, 10*time.Millisecond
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
		if _, createErr := h.clientset.CoreV1().Namespaces().Create(ctx,
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nicconfigdaemon.Namespace}}, metav1.CreateOptions{}); createErr != nil {
			return createErr
		}
		// The daemon labels its node when it starts.
		for _, node := range opts.NodeNames {
			if _, patchErr := h.clientset.CoreV1().Nodes().Patch(ctx, node, types.MergePatchType,
				[]byte(`{"metadata":{"labels":{"`+nicDaemonWaitLabel+`":"true"}}}`), metav1.PatchOptions{}); patchErr != nil {
				return patchErr
			}
		}
		nodes := int32(len(opts.NodeNames)) //nolint:gosec // test node counts are tiny
		ready := nodes
		if h.notReady {
			ready = 0
		}
		if _, createErr := h.clientset.AppsV1().DaemonSets(nicconfigdaemon.Namespace).Create(ctx,
			nicTestDaemonSet(nicconfigdaemon.Namespace, nodes, ready), metav1.CreateOptions{}); createErr != nil {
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
	cleanupNICDaemon = func(ctx context.Context, _ ctrlclient.Client) error {
		h.cleanups++
		err := h.clientset.AppsV1().DaemonSets(nicconfigdaemon.Namespace).Delete(ctx, nicconfigdaemon.DaemonSetName, metav1.DeleteOptions{})
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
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

	labeled := nicTestNode("ready-b", true, false)
	labeled.Labels = map[string]string{"pool": "gpu", nicDaemonWaitLabel: "false"}
	h := newNICDaemonHarness(t, []string{preexisting},
		labeled,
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
	ns, err := h.clientset.CoreV1().Namespaces().Get(context.Background(), nicconfigdaemon.Namespace, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get namespace: %v", err)
	}
	for key, want := range nicDaemonPodSecurityLabels {
		if got := ns.Labels[key]; got != want {
			t.Errorf("namespace label %s = %q, want %q", key, got, want)
		}
	}
	quota, err := h.clientset.CoreV1().ResourceQuotas(nicconfigdaemon.Namespace).Get(context.Background(), nicDaemonQuotaName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get ResourceQuota: %v", err)
	}
	wantQuota := corev1.ResourceQuotaSpec{
		Hard: corev1.ResourceList{corev1.ResourcePods: resource.MustParse("4")},
		ScopeSelector: &corev1.ScopeSelector{MatchExpressions: []corev1.ScopedResourceSelectorRequirement{{
			ScopeName: corev1.ResourceQuotaScopePriorityClass,
			Operator:  corev1.ScopeSelectorOpIn,
			Values:    []string{"system-node-critical", "system-cluster-critical"},
		}}},
	}
	if !apiequality.Semantic.DeepEqual(quota.Spec, wantQuota) {
		t.Errorf("ResourceQuota spec = %+v, want %+v", quota.Spec, wantQuota)
	}

	teardown()

	if h.cleanups != 1 {
		t.Errorf("cleanup calls = %d, want 1", h.cleanups)
	}
	for node, want := range map[string]string{"ready-a": "", "ready-b": "false"} {
		got, getErr := h.clientset.CoreV1().Nodes().Get(context.Background(), node, metav1.GetOptions{})
		if getErr != nil {
			t.Fatalf("get node %s: %v", node, getErr)
		}
		value, isLabeled := got.Labels[nicDaemonWaitLabel]
		if value != want || isLabeled != (want != "") {
			t.Errorf("node %s carries %s = %q (present %v), want %q", node, nicDaemonWaitLabel, value, isLabeled, want)
		}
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
			name: "a namespace alone is not adopted",
			nodes: []runtime.Object{
				nicTestNode("n1", true, false),
				&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nicconfigdaemon.Namespace}},
			},
			wantCode: errors.ErrCodeConflict,
		},
		{
			name: "a ClusterRole alone is not adopted",
			nodes: []runtime.Object{
				nicTestNode("n1", true, false),
				&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: nicconfigdaemon.ClusterRoleName}},
			},
			wantCode: errors.ErrCodeConflict,
		},
		{
			name:  "existing NicDevices are not handed to a new daemon",
			nodes: []runtime.Object{nicTestNode("n1", true, false)},
			arrange: func(h *nicDaemonHarness) {
				_ = h.crClient.Create(context.Background(), nicTestCRD(nicDeviceGVR))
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
			name:  "API groups that cannot be listed do not pass for a cluster that is not OpenShift",
			nodes: []runtime.Object{nicTestNode("n1", true, false)},
			arrange: func(h *nicDaemonHarness) {
				h.clientset.PrependReactor("get", "group", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewServiceUnavailable("apiserver unavailable")
				})
			},
			wantCode: errors.ErrCodeInternal,
		},
		{
			name:  "a permission review that fails is not a grant",
			nodes: []runtime.Object{nicTestNode("n1", true, false)},
			arrange: func(h *nicDaemonHarness) {
				h.clientset.PrependReactor("create", "selfsubjectaccessreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewServiceUnavailable("apiserver unavailable")
				})
			},
			wantCode: errors.ErrCodeInternal,
		},
		{
			name: "a ClusterRoleBinding alone is not adopted",
			nodes: []runtime.Object{
				nicTestNode("n1", true, false),
				&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: nicconfigdaemon.ClusterRoleBindingName}},
			},
			wantCode: errors.ErrCodeConflict,
		},
		{
			name:  "a k8s-launch-kit release the digest was not recorded for",
			nodes: []runtime.Object{nicTestNode("n1", true, false)},
			arrange: func(*nicDaemonHarness) {
				launchKitDefaults = func() (*l8kconfig.LaunchKitConfig, error) {
					cfg, err := l8kconfig.DefaultLaunchKitConfig()
					if err == nil {
						cfg.NetworkOperator.ComponentVersion = "network-operator-v0.0.0"
					}
					return cfg, err
				}
			},
			wantCode: errors.ErrCodeInternal,
		},
		{
			name:  "a refused namespace label rolls the install back",
			nodes: []runtime.Object{nicTestNode("n1", true, false)},
			arrange: func(h *nicDaemonHarness) {
				h.clientset.PrependReactor("patch", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"},
						nicconfigdaemon.Namespace, stderrors.New("denied"))
				})
			},
			wantCode:    errors.ErrCodeUnauthorized,
			wantEnsures: 1,
			wantCleanup: 1,
		},
		{
			name:  "a refused ResourceQuota rolls the install back",
			nodes: []runtime.Object{nicTestNode("n1", true, false)},
			arrange: func(h *nicDaemonHarness) {
				h.clientset.PrependReactor("create", "resourcequotas", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "resourcequotas"},
						nicDaemonQuotaName, stderrors.New("denied"))
				})
			},
			wantCode:    errors.ErrCodeUnauthorized,
			wantEnsures: 1,
			wantCleanup: 1,
		},
		{
			name:  "an unreadable namespace is not an absent one",
			nodes: []runtime.Object{nicTestNode("n1", true, false)},
			arrange: func(h *nicDaemonHarness) {
				h.clientset.PrependReactor("get", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"},
						nicconfigdaemon.Namespace, stderrors.New("denied"))
				})
			},
			wantCode: errors.ErrCodeUnauthorized,
		},
		{
			name:  "an unreadable ClusterRole is not an absent one",
			nodes: []runtime.Object{nicTestNode("n1", true, false)},
			arrange: func(h *nicDaemonHarness) {
				h.clientset.PrependReactor("get", "clusterroles", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "rbac.authorization.k8s.io", Resource: "clusterroles"},
						nicconfigdaemon.ClusterRoleName, stderrors.New("denied"))
				})
			},
			wantCode: errors.ErrCodeUnauthorized,
		},
		{
			name:  "an unreadable CRD is not a missing one",
			nodes: []runtime.Object{nicTestNode("n1", true, false)},
			arrange: func(h *nicDaemonHarness) {
				h.crdGetErr = apierrors.NewForbidden(schema.GroupResource{Group: "apiextensions.k8s.io", Resource: "customresourcedefinitions"},
					"", stderrors.New("denied"))
			},
			wantCode: errors.ErrCodeUnauthorized,
		},
		{
			// The existing-objects check reads each CRD once and passes.
			name:  "a CRD that becomes unreadable is not recorded as missing",
			nodes: []runtime.Object{nicTestNode("n1", true, false)},
			arrange: func(h *nicDaemonHarness) {
				names, err := nicDaemonCRDNames()
				if err != nil {
					panic(err)
				}
				h.crdGetErr = apierrors.NewForbidden(schema.GroupResource{Group: "apiextensions.k8s.io", Resource: "customresourcedefinitions"},
					"", stderrors.New("denied"))
				h.crdGetsBeforeErr = len(names)
			},
			wantCode: errors.ErrCodeUnauthorized,
		},
		{
			name:  "created CRDs that cannot be read back roll the install back",
			nodes: []runtime.Object{nicTestNode("n1", true, false)},
			arrange: func(h *nicDaemonHarness) {
				h.onEnsure = func() { h.crdGetErr = stderrors.New("apiserver unavailable") }
			},
			wantCode:    errors.ErrCodeInternal,
			wantEnsures: 1,
			wantCleanup: 1,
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
			name: "daemon never becomes Ready",
			arrange: func(h *nicDaemonHarness, _ context.CancelFunc) {
				h.notReady = true
				nicDaemonReadyTimeout = 50 * time.Millisecond
			},
			wantCode: errors.ErrCodeTimeout,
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
		NodeSelector:       nicTestSelector,
		AKSGPUPoolsPath:    filepath.Join(t.TempDir(), "missing.json"),
	}, "run", "cm://aicr/aicr-snapshot", false)
	if err == nil {
		t.Fatal("deployAndWaitForResult() = nil error, want the pool file rejection")
	}
	if len(h.ensured) != 0 || h.cleanups != 0 {
		t.Errorf("daemon touched before the rejection: ensure calls=%d cleanup calls=%d", len(h.ensured), h.cleanups)
	}
}

// An auto-injected selector is not the caller's: with GPU nodes present and
// none Ready, the run asks for --node-selector, as it does when nothing is
// injected.
func TestDeployAndWaitForResult_BootstrapIgnoresInjectedSelector(t *testing.T) {
	gpuNode := nicTestNode("gpu", false, false)
	gpuNode.Labels = map[string]string{"nvidia.com/gpu.present": "true"}
	h := newNICDaemonHarness(t, nil, gpuNode)

	_, err := deployAndWaitForResult(context.Background(), h.clientset, &rest.Config{}, &AgentConfig{
		Namespace:          "aicr",
		Image:              "ghcr.io/nvidia/aicr:test",
		Cleanup:            true,
		DiscoverNetwork:    true,
		BootstrapNICDaemon: true,
	}, "20260821-142233-9f3a1c0b7e2d4a55", "cm://aicr/aicr-snapshot", false)

	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "pass --node-selector")
	if len(h.ensured) != 0 {
		t.Errorf("ensure calls = %d, want 0", len(h.ensured))
	}
}

// Only a bootstrapped run makes a failed discovery fail the in-pod snapshot.
func TestBuildAgentConfig_RequireNetworkTopologyFollowsBootstrap(t *testing.T) {
	for _, bootstrap := range []bool{false, true} {
		got := buildAgentConfig(&AgentConfig{DiscoverNetwork: true, BootstrapNICDaemon: bootstrap}, "run", "cm://aicr/out", false)
		if got.RequireNetworkTopology != bootstrap {
			t.Errorf("BootstrapNICDaemon=%v: RequireNetworkTopology = %v", bootstrap, got.RequireNetworkTopology)
		}
	}
}

// The agent's own preflight rejects the run before the daemon is installed.
func TestDeployAndWaitForResult_BootstrapRunsAfterAgentPreflight(t *testing.T) {
	h := newNICDaemonHarness(t, nil, nicTestNode("n1", true, false))

	_, err := deployAndWaitForResult(context.Background(), h.clientset, &rest.Config{}, &AgentConfig{
		Namespace:          "aicr",
		Image:              "ghcr.io/nvidia/aicr:test",
		Cleanup:            true,
		DiscoverNetwork:    true,
		BootstrapNICDaemon: true,
		NodeSelector:       nicTestSelector,
		RuntimeClassName:   "missing",
	}, "20260821-142233-9f3a1c0b7e2d4a55", "cm://aicr/aicr-snapshot", false)
	if err == nil {
		t.Fatal("deployAndWaitForResult() = nil error, want the missing RuntimeClass rejection")
	}
	if len(h.ensured) != 0 || h.cleanups != 0 {
		t.Errorf("daemon touched before the rejection: ensure calls=%d cleanup calls=%d", len(h.ensured), h.cleanups)
	}
}

// The daemon is installed before the agent Job and removed after it, also
// when the Job does not succeed, and the error blames the agent only when the
// Job itself failed.
func TestDeployAndWaitForResult_BootstrapIsTornDownAfterAgentJob(t *testing.T) {
	const agentHint = "the agent exited with an error"
	tests := []struct {
		name      string
		jobFails  bool
		wantCode  errors.ErrorCode
		wantAgent bool
	}{
		{name: "the Job fails", jobFails: true, wantCode: errors.ErrCodeInternal, wantAgent: true},
		{name: "the Job wait times out", wantCode: errors.ErrCodeTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newNICDaemonHarness(t, nil, nicTestNode("n1", true, false))
			daemonAtJobCreate := stderrors.New("no Job was created")
			daemonAtJobDelete := stderrors.New("no Job was deleted")
			h.clientset.PrependReactor("delete", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
				_, daemonAtJobDelete = h.clientset.Tracker().Get(appsv1.SchemeGroupVersion.WithResource("daemonsets"),
					nicconfigdaemon.Namespace, nicconfigdaemon.DaemonSetName)
				return false, nil, nil
			})
			h.clientset.PrependReactor("create", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
				_, daemonAtJobCreate = h.clientset.Tracker().Get(appsv1.SchemeGroupVersion.WithResource("daemonsets"),
					nicconfigdaemon.Namespace, nicconfigdaemon.DaemonSetName)
				return false, nil, nil
			})
			if tt.jobFails {
				h.clientset.PrependReactor("create", "jobs", func(action k8stesting.Action) (bool, runtime.Object, error) {
					job, _ := action.(k8stesting.CreateAction).GetObject().(*batchv1.Job)
					job.Status.Conditions = append(job.Status.Conditions, batchv1.JobCondition{
						Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded",
					})
					return false, nil, nil
				})
			}

			_, err := deployAndWaitForResult(context.Background(), h.clientset, &rest.Config{}, &AgentConfig{
				Namespace:          "aicr",
				Image:              "ghcr.io/nvidia/aicr:test",
				Cleanup:            true,
				DiscoverNetwork:    true,
				BootstrapNICDaemon: true,
				NodeSelector:       nicTestSelector,
				Timeout:            200 * time.Millisecond,
			}, "20260821-142233-9f3a1c0b7e2d4a55", "cm://aicr/aicr-snapshot", false)

			errorstest.WantReportedCode(t, err, tt.wantCode)
			if got := err != nil && strings.Contains(err.Error(), agentHint); got != tt.wantAgent {
				t.Errorf("error blames the agent = %v, want %v: %v", got, tt.wantAgent, err)
			}
			if daemonAtJobCreate != nil {
				t.Errorf("the daemon was not installed when the agent Job was created: %v", daemonAtJobCreate)
			}
			if daemonAtJobDelete != nil {
				t.Errorf("the daemon was not still installed when the agent Job was deleted: %v", daemonAtJobDelete)
			}
			if len(h.ensured) != 1 || h.cleanups != 1 {
				t.Errorf("ensure calls=%d cleanup calls=%d, want 1 and 1", len(h.ensured), h.cleanups)
			}
		})
	}
}

func TestDeleteNICDaemonCRD(t *testing.T) {
	const name = "nicdevices.configuration.net.nvidia.com"
	unservedGVR := nicDeviceGVR.GroupVersion().WithResource(nicDeviceGVR.Resource)
	unservedGVR.Version = "v0"
	served := []apiextv1.CustomResourceDefinitionVersion{{Name: nicDeviceGVR.Version, Served: true}}
	tests := []struct {
		name       string
		createdUID types.UID
		versions   []apiextv1.CustomResourceDefinitionVersion
		devices    []runtime.Object
		listErr    error
		getErr     error
		wantKept   bool
		wantErr    bool
	}{
		{name: "unused and unchanged is deleted", createdUID: "uid-1", versions: served},
		{name: "replaced since the bootstrap is kept", createdUID: "uid-0", versions: served, wantKept: true},
		{
			name:       "kind still in use is kept",
			createdUID: "uid-1",
			versions:   served,
			devices:    []runtime.Object{nicTestDeviceIn("other", "a", "n1")},
			wantKept:   true,
		},
		{
			name:       "an unserved version is not the one listed",
			createdUID: "uid-1",
			versions: []apiextv1.CustomResourceDefinitionVersion{
				{Name: unservedGVR.Version},
				{Name: nicDeviceGVR.Version, Served: true},
			},
			devices:  []runtime.Object{nicTestDeviceIn("other", "a", "n1")},
			wantKept: true,
		},
		{
			name:       "a kind the apiserver no longer serves is unused",
			createdUID: "uid-1",
			versions:   served,
			listErr:    apierrors.NewNotFound(nicDeviceGVR.GroupResource(), ""),
		},
		{
			name:       "an unreadable kind is not an unused one",
			createdUID: "uid-1",
			versions:   served,
			listErr:    apierrors.NewForbidden(nicDeviceGVR.GroupResource(), "", stderrors.New("denied")),
			wantKept:   true,
			wantErr:    true,
		},
		{
			name:       "an unreadable CRD is reported and kept",
			createdUID: "uid-1",
			versions:   served,
			getErr:     stderrors.New("apiserver unavailable"),
			wantKept:   true,
			wantErr:    true,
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
					Versions: tt.versions,
				},
			}
			var deletedWith *types.UID
			getErr := tt.getErr
			c := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(crd).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(ctx context.Context, c ctrlclient.WithWatch, key ctrlclient.ObjectKey, obj ctrlclient.Object, opts ...ctrlclient.GetOption) error {
					if getErr != nil {
						return getErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
				Delete: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.DeleteOption) error {
					applied := (&ctrlclient.DeleteOptions{}).ApplyOptions(opts)
					if applied.Preconditions != nil {
						deletedWith = applied.Preconditions.UID
					}
					return c.Delete(ctx, obj, opts...)
				},
			}).Build()
			devices := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
				map[schema.GroupVersionResource]string{nicDeviceGVR: "NicDeviceList", unservedGVR: "NicDeviceList"}, tt.devices...)
			if tt.listErr != nil {
				devices.PrependReactor("list", nicDeviceGVR.Resource,
					func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, tt.listErr })
			}

			err := deleteNICDaemonCRD(context.Background(), c, devices, name, tt.createdUID)
			if (err != nil) != tt.wantErr {
				t.Fatalf("deleteNICDaemonCRD() error = %v, wantErr %v", err, tt.wantErr)
			}

			getErr = nil
			err = c.Get(context.Background(), ctrlclient.ObjectKey{Name: name}, &apiextv1.CustomResourceDefinition{})
			if kept := err == nil; kept != tt.wantKept {
				t.Errorf("CRD kept = %v (get error %v), want %v", kept, err, tt.wantKept)
			}
			if !tt.wantKept && (deletedWith == nil || *deletedWith != crd.UID) {
				t.Errorf("CRD deleted with UID precondition %v, want %q", deletedWith, crd.UID)
			}
		})
	}
}

// Every node is patched whatever happens to the others, a node that is gone
// is not a failure, and the error names each node that kept the label.
// A failed teardown step is reported and does not stop the steps after it.
func TestTearDownNICDaemon_FailedStepDoesNotStopTheRest(t *testing.T) {
	stepErr := stderrors.New("step failed")
	tests := []struct {
		name       string
		fail       func(h *nicDaemonHarness)
		keepsLabel bool
	}{
		{name: "the daemon cleanup fails", fail: func(*nicDaemonHarness) {
			cleanupNICDaemon = func(context.Context, ctrlclient.Client) error { return stepErr }
		}},
		{name: "the namespace wait fails", fail: func(*nicDaemonHarness) {
			waitNICDaemonNamespaceDeleted = func(context.Context, ctrlclient.Client, time.Duration) error { return stepErr }
		}},
		{name: "the label restore fails", keepsLabel: true, fail: func(h *nicDaemonHarness) {
			h.clientset.PrependReactor("patch", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, stepErr
			})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newNICDaemonHarness(t, nil, nicTestNode("n1", true, false))
			if _, err := bootstrapNICDaemon(context.Background(), h.clientset, &rest.Config{},
				&AgentConfig{Cleanup: true, NodeSelector: nicTestSelector}); err != nil {
				t.Fatalf("bootstrapNICDaemon: %v", err)
			}
			created := map[string]types.UID{}
			for _, name := range h.crdNames(t) {
				created[name] = types.UID("uid-" + name)
			}
			if len(created) == 0 {
				t.Fatal("the bootstrap created no CRDs")
			}
			tt.fail(h)

			err := tearDownNICDaemon(h.crClient, h.clientset, h.devices, created, map[string]*string{"n1": nil})

			if !stderrors.Is(err, stepErr) {
				t.Errorf("tearDownNICDaemon() = %v, want the failed step's error", err)
			}
			node, getErr := h.clientset.CoreV1().Nodes().Get(context.Background(), "n1", metav1.GetOptions{})
			if getErr != nil {
				t.Fatalf("get node: %v", getErr)
			}
			if _, labeled := node.Labels[nicDaemonWaitLabel]; labeled != tt.keepsLabel {
				t.Errorf("node n1 carries %s = %v, want %v", nicDaemonWaitLabel, labeled, tt.keepsLabel)
			}
			if got := h.crdNames(t); len(got) != 0 {
				t.Errorf("CRDs after teardown = %v, want none", got)
			}
		})
	}
}

// Label removal and CRD deletion follow the namespace wait: a daemon pod
// would set the label again, and a CRD with NicDevices left is kept. Each
// step has its own deadline, so the wait cannot use up the later ones.
func TestTearDownNICDaemon_StepOrderAndDeadlines(t *testing.T) {
	h := newNICDaemonHarness(t, nil, nicTestNode("n1", true, false))
	crd := nicTestCRD(nicDeviceGVR)
	crd.UID = "uid-nicdevices"
	scheme := runtime.NewScheme()
	if err := apiextv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add apiextensions scheme: %v", err)
	}
	devices := nicTestDynamicClient(nicTestDevice("dev-n1", "n1"))

	var (
		steps                       []string
		cleanupCtx, waitCtx, crdCtx context.Context
		liveAtEntry                 = map[string]time.Duration{}
	)
	enter := func(ctx context.Context, step string) {
		steps = append(steps, step)
		if deadline, ok := ctx.Deadline(); ok {
			liveAtEntry[step] = time.Until(deadline)
		}
	}
	crClient := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(crd).WithInterceptorFuncs(interceptor.Funcs{
		Delete: func(ctx context.Context, c ctrlclient.WithWatch, obj ctrlclient.Object, opts ...ctrlclient.DeleteOption) error {
			crdCtx = ctx
			enter(ctx, "crd")
			if waitCtx == nil || waitCtx.Err() == nil {
				t.Error("the CRD deletion shares the namespace wait's context")
			}
			return c.Delete(ctx, obj, opts...)
		},
	}).Build()
	cleanupNICDaemon = func(ctx context.Context, _ ctrlclient.Client) error {
		cleanupCtx = ctx
		enter(ctx, "cleanup")
		return nil
	}
	waitNICDaemonNamespaceDeleted = func(ctx context.Context, _ ctrlclient.Client, _ time.Duration) error {
		waitCtx = ctx
		enter(ctx, "wait")
		if cleanupCtx == nil || cleanupCtx.Err() == nil {
			t.Error("the namespace wait shares the daemon cleanup's context")
		}
		// Deleting the namespace deletes the daemon's NicDevices.
		return devices.Resource(nicDeviceGVR).Namespace(nicconfigdaemon.Namespace).Delete(ctx, "dev-n1", metav1.DeleteOptions{})
	}
	h.clientset.PrependReactor("patch", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		steps = append(steps, "label")
		return false, nil, nil
	})

	if err := tearDownNICDaemon(crClient, h.clientset, devices, map[string]types.UID{crd.Name: crd.UID}, map[string]*string{"n1": nil}); err != nil {
		t.Fatalf("tearDownNICDaemon() = %v", err)
	}

	if want := []string{"cleanup", "wait", "label", "crd"}; !slices.Equal(steps, want) {
		t.Errorf("teardown steps = %v, want %v", steps, want)
	}
	var left apiextv1.CustomResourceDefinitionList
	if err := crClient.List(context.Background(), &left); err != nil {
		t.Fatalf("list CRDs: %v", err)
	}
	if len(left.Items) != 0 {
		t.Errorf("CRDs after teardown = %d, want 0", len(left.Items))
	}
	if crdCtx == nil {
		t.Fatal("no CRD was deleted")
	}
	for step, want := range map[string]time.Duration{"cleanup": 30 * time.Second, "wait": 2 * time.Minute, "crd": 30 * time.Second} {
		if got := liveAtEntry[step]; got > want || got < want-5*time.Second {
			t.Errorf("%s step started with %v to its deadline, want about %v", step, got, want)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The label step's deadline is sized to the nodes it restores.
func TestTearDownNICDaemon_LabelStepDeadlineGrowsWithTheNodes(t *testing.T) {
	const nodeCount = 100
	h := newNICDaemonHarness(t, nil)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"Node","apiVersion":"v1","metadata":{"name":"n"}}`))
	}))
	t.Cleanup(server.Close)
	var longest atomic.Int64
	clientset, err := kubernetes.NewForConfig(&rest.Config{
		Host: server.URL,
		QPS:  -1,
		WrapTransport: func(rt http.RoundTripper) http.RoundTripper {
			return roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if deadline, ok := r.Context().Deadline(); ok && r.Method == http.MethodPatch {
					if left := int64(time.Until(deadline)); left > longest.Load() {
						longest.Store(left)
					}
				}
				return rt.RoundTrip(r)
			})
		},
	})
	if err != nil {
		t.Fatalf("NewForConfig: %v", err)
	}
	waitLabels := make(map[string]*string, nodeCount)
	for i := range nodeCount {
		waitLabels[fmt.Sprintf("n%d", i)] = nil
	}

	if err = tearDownNICDaemon(h.crClient, clientset, h.devices, nil, waitLabels); err != nil {
		t.Fatalf("tearDownNICDaemon() = %v", err)
	}

	want := nicDaemonLabelRemovalTimeout(nodeCount)
	if got := time.Duration(longest.Load()); got > want || got < want-5*time.Second {
		t.Errorf("node patches started with %v to their deadline, want about %v", got, want)
	}
}

// The clientset keeps client-go's default rate limit, so the removal's
// deadline has to cover every patch at that rate.
func TestNICDaemonLabelRemovalTimeout(t *testing.T) {
	for _, nodes := range []int{0, 1, 160, 5000} {
		atDefaultRate := time.Duration(float64(nodes) / float64(rest.DefaultQPS) * float64(time.Second))
		if got := nicDaemonLabelRemovalTimeout(nodes); got < 30*time.Second+atDefaultRate {
			t.Errorf("nicDaemonLabelRemovalTimeout(%d) = %v, want at least 30s + %v", nodes, got, atDefaultRate)
		}
	}
}

// More nodes than the rate limiter's burst, through a rate-limited client
// and within the per-node part of the deadline alone.
func TestRestoreNICDaemonWaitLabel_MoreNodesThanTheClientBurst(t *testing.T) {
	const nodeCount = rest.DefaultBurst + 15
	var patched atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPatch {
			patched.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"kind":"Node","apiVersion":"v1","metadata":{"name":"n"}}`))
	}))
	t.Cleanup(server.Close)
	clientset, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatalf("NewForConfig: %v", err)
	}
	nodes := make(map[string]*string, nodeCount)
	for i := range nodeCount {
		nodes[fmt.Sprintf("n%d", i)] = nil
	}

	perNode := nicDaemonLabelRemovalTimeout(nodeCount) - nicDaemonLabelRemovalTimeout(0)
	ctx, cancel := context.WithTimeout(context.Background(), perNode)
	defer cancel()
	if err = restoreNICDaemonWaitLabel(ctx, clientset, nodes); err != nil {
		t.Fatalf("restoreNICDaemonWaitLabel() = %v", err)
	}
	if got := int(patched.Load()); got != nodeCount {
		t.Errorf("patched %d nodes, want %d", got, nodeCount)
	}
}

func TestRestoreNICDaemonWaitLabel(t *testing.T) {
	labeled := func(name string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{nicDaemonWaitLabel: "true"}}}
	}
	clientset := fake.NewClientset(labeled("a"), labeled("b"), labeled("c"), labeled("d"), labeled("was-false"))
	clientset.PrependReactor("patch", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if name := action.(k8stesting.PatchAction).GetName(); name == "b" || name == "d" {
			return true, nil, apierrors.NewServiceUnavailable("apiserver unavailable")
		}
		return false, nil, nil
	})

	wasFalse := "false"
	err := restoreNICDaemonWaitLabel(context.Background(), clientset,
		map[string]*string{"a": nil, "b": nil, "gone": nil, "c": nil, "d": nil, "was-false": &wasFalse})
	if err == nil {
		t.Fatal("restoreNICDaemonWaitLabel() = nil, want the failed patches")
	}
	for _, node := range []string{"node b", "node d"} {
		if !strings.Contains(err.Error(), node) {
			t.Errorf("error %q does not name %s", err, node)
		}
	}
	if strings.Contains(err.Error(), "gone") {
		t.Errorf("error %q reports the node that no longer exists", err)
	}
	for node, want := range map[string]string{"a": "", "b": "true", "c": "", "d": "true", "was-false": "false"} {
		got, getErr := clientset.CoreV1().Nodes().Get(context.Background(), node, metav1.GetOptions{})
		if getErr != nil {
			t.Fatalf("get node %s: %v", node, getErr)
		}
		value, isLabeled := got.Labels[nicDaemonWaitLabel]
		if value != want || isLabeled != (want != "") {
			t.Errorf("node %s carries %s = %q (present %v), want %q", node, nicDaemonWaitLabel, value, isLabeled, want)
		}
	}
}

// Only a node the daemon's start changes is restored: one already at the
// daemon's value is left alone, and any other value is kept to put back.
func TestReadySchedulableNodeNames_RecordsWaitLabels(t *testing.T) {
	node := func(name, value string) *corev1.Node {
		n := nicTestNode(name, true, false)
		if value != "" {
			n.Labels = map[string]string{"pool": "gpu", nicDaemonWaitLabel: value}
		}
		return n
	}
	clientset := fake.NewClientset(node("none", ""), node("was-false", "false"), node("was-true", "true"))

	names, waitLabels, err := readySchedulableNodeNames(context.Background(), clientset, "pool=gpu")
	if err != nil {
		t.Fatalf("readySchedulableNodeNames() = %v", err)
	}
	if want := []string{"none", "was-false", "was-true"}; !slices.Equal(names, want) {
		t.Errorf("names = %v, want %v", names, want)
	}
	if len(waitLabels) != 2 {
		t.Fatalf("waitLabels = %v, want entries for none and was-false only", waitLabels)
	}
	if value, ok := waitLabels["none"]; !ok || value != nil {
		t.Errorf("waitLabels[none] = %v (present %v), want nil", value, ok)
	}
	if value := waitLabels["was-false"]; value == nil || *value != "false" {
		t.Errorf("waitLabels[was-false] = %v, want false", value)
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
			name: "a repeated warning is quoted once",
			events: []runtime.Object{
				warning("first", "FailedCreate", "pods are forbidden", now.Add(-time.Minute)),
				warning("second", "FailedCreate", "pods are forbidden", now),
			},
			want:    []string{"latest warnings: FailedCreate: pods are forbidden"},
			notWant: "pods are forbidden | ",
		},
		{
			name: "no more warnings than the limit are quoted",
			events: func() []runtime.Object {
				events := make([]runtime.Object, 0, defaults.NICDaemonFailureEventLimit+2)
				for i := range defaults.NICDaemonFailureEventLimit + 2 {
					// The fake lists by name, so the newest come last.
					events = append(events, warning("w"+strconv.Itoa(i), "FailedCreate", "rejection "+strconv.Itoa(i),
						now.Add(time.Duration(i)*time.Minute)))
				}
				return events
			}(),
			want:    []string{"rejection " + strconv.Itoa(defaults.NICDaemonFailureEventLimit+1), "rejection 2"},
			notWant: "rejection 1",
		},
		{
			name: "no pod was created",
			events: []runtime.Object{
				warning("a-old", "FailedCreate", "older rejection", now.Add(-time.Minute)),
				warning("b-new", "FailedCreate", "pods are forbidden", now),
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
			if err == nil {
				t.Fatal("waitNICDaemonReady() = nil, want a timeout")
			}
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

// A list the apiserver refuses is reported as such, not as a rollout that
// timed out.
func TestWaitNICDaemonReady_ListErrorIsNotATimeout(t *testing.T) {
	clientset := fake.NewClientset()
	clientset.PrependReactor("list", "daemonsets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "apps", Resource: "daemonsets"}, "", stderrors.New("denied"))
	})

	err := waitNICDaemonReady(context.Background(), clientset)
	errorstest.WantReportedCode(t, err, errors.ErrCodeUnauthorized)
}

// The last state of a DaemonSet that was deleted is not a rollout.
func TestWaitNICDaemonReady_DeletedDaemonSetIsNotRolledOut(t *testing.T) {
	orig := nicDaemonReadyTimeout
	nicDaemonReadyTimeout = 50 * time.Millisecond
	t.Cleanup(func() { nicDaemonReadyTimeout = orig })

	clientset := fake.NewClientset(nicTestDaemonSet(nicconfigdaemon.Namespace, 1, 0))
	clientset.PrependWatchReactor("daemonsets", func(k8stesting.Action) (bool, watch.Interface, error) {
		watcher := watch.NewFakeWithChanSize(1, false)
		watcher.Delete(nicTestDaemonSet(nicconfigdaemon.Namespace, 1, 1))
		return true, watcher, nil
	})

	err := waitNICDaemonReady(context.Background(), clientset)
	errorstest.WantReportedCode(t, err, errors.ErrCodeTimeout)
}

// The rollout usually completes while the wait is watching.
func TestWaitNICDaemonReady_RolloutSeenByTheWatch(t *testing.T) {
	clientset := fake.NewClientset(nicTestDaemonSet(nicconfigdaemon.Namespace, 1, 0))
	clientset.PrependWatchReactor("daemonsets", func(k8stesting.Action) (bool, watch.Interface, error) {
		watcher := watch.NewFakeWithChanSize(1, false)
		watcher.Modify(nicTestDaemonSet(nicconfigdaemon.Namespace, 1, 1))
		return true, watcher, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := waitNICDaemonReady(ctx, clientset); err != nil {
		t.Errorf("waitNICDaemonReady() = %v, want nil", err)
	}
}

// A list after the watch ended replaces what the earlier one recorded: a
// device deleted in between must not keep covering its node.
func TestWaitNICDevices_RelistForgetsDeletedDevices(t *testing.T) {
	orig, origSettle := nicDeviceWaitTimeout, nicDeviceSettleTime
	nicDeviceWaitTimeout, nicDeviceSettleTime = defaults.NICDaemonWatchRetryDelay+500*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { nicDeviceWaitTimeout, nicDeviceSettleTime = orig, origSettle })

	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{nicDeviceGVR: "NicDeviceList"})
	lists := 0
	client.PrependReactor("list", nicDeviceGVR.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
		lists++
		device := nicTestDevice("a", "n1")
		if lists > 1 {
			device = nicTestDevice("b", "n2")
		}
		return true, &unstructured.UnstructuredList{Items: []unstructured.Unstructured{*device}}, nil
	})
	client.PrependWatchReactor(nicDeviceGVR.Resource, func(k8stesting.Action) (bool, watch.Interface, error) {
		watcher := watch.NewFake()
		watcher.Stop()
		return true, watcher, nil
	})

	start := time.Now()
	waitNICDevices(context.Background(), client, []string{"n1", "n2"})
	if elapsed := time.Since(start); elapsed < nicDeviceWaitTimeout {
		t.Errorf("waitNICDevices returned after %v with n1 unpublished at the second list, want the %v timeout",
			elapsed, nicDeviceWaitTimeout)
	}
	if lists < 2 {
		t.Errorf("lists = %d, want at least 2", lists)
	}
}

// nicconfigdaemon logs through controller-runtime, which discards everything
// until a logger is installed.
func TestBootstrapNICDaemon_InstallsControllerRuntimeLogger(t *testing.T) {
	h := newNICDaemonHarness(t, nil, nicTestNode("n1", true, false))
	teardown, err := bootstrapNICDaemon(context.Background(), h.clientset, &rest.Config{},
		&AgentConfig{Cleanup: true, NodeSelector: nicTestSelector})
	if err != nil {
		t.Fatalf("bootstrapNICDaemon: %v", err)
	}
	teardown()

	if !ctrllog.Log.Enabled() {
		t.Error("controller-runtime has no logger after the bootstrap")
	}
}

func TestWaitNICDevices(t *testing.T) {
	cleared := nicTestDevice("a", "n1")
	unstructured.RemoveNestedField(cleared.Object, "status", "node")

	tests := []struct {
		name string
		// devices is what the first List returns.
		devices []runtime.Object
		// update, remove and late are applied, in that order, once the watch is
		// registered, so neither event can fall between the list and it.
		update      *unstructured.Unstructured
		remove      *unstructured.Unstructured
		late        *unstructured.Unstructured
		timeout     time.Duration
		wantWaits   bool
		wantWatches int
	}{
		{
			name:        "a deleted device no longer covers its node",
			devices:     []runtime.Object{nicTestDevice("a", "n1")},
			remove:      nicTestDevice("a", "n1"),
			late:        nicTestDevice("b", "n2"),
			timeout:     300 * time.Millisecond,
			wantWaits:   true,
			wantWatches: 1,
		},
		{
			name:        "every node published ends the wait",
			devices:     []runtime.Object{nicTestDevice("a", "n1"), nicTestDevice("b", "n2"), nicTestDevice("c", "n1")},
			timeout:     time.Minute,
			wantWatches: 1,
		},
		{
			name:        "a device in another namespace counts",
			devices:     []runtime.Object{nicTestDevice("a", "n1"), nicTestDeviceIn("nvidia-network-operator", "b", "n2")},
			timeout:     time.Minute,
			wantWatches: 1,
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
			orig, origSettle := nicDeviceWaitTimeout, nicDeviceSettleTime
			nicDeviceWaitTimeout, nicDeviceSettleTime = tt.timeout, 10*time.Millisecond
			t.Cleanup(func() { nicDeviceWaitTimeout, nicDeviceSettleTime = orig, origSettle })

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
				if tt.remove != nil {
					if deleteErr := client.Tracker().Delete(nicDeviceGVR, tt.remove.GetNamespace(), tt.remove.GetName()); deleteErr != nil {
						return true, nil, deleteErr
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

// The daemon publishes a node's devices one at a time, so the wait outlasts
// the first device of each node. Times are on synctest's clock.
func TestWaitNICDevices_Settles(t *testing.T) {
	const settle = defaults.NICDeviceSettleTime
	updated := nicTestDevice("a", "n1")
	updated.SetLabels(map[string]string{"changed": "true"})
	endless := make([]*unstructured.Unstructured, int(defaults.NICDeviceWaitTimeout/time.Second))
	for i := range endless {
		endless[i] = nicTestDevice(fmt.Sprintf("late-%d", i), "n1")
	}

	tests := []struct {
		name string
		// late is written one object every interval, replacing one that exists.
		late     []*unstructured.Unstructured
		interval time.Duration
		// closeWatches ends every watch as it starts.
		closeWatches bool
		// listsFailFrom and listsFailUntil bound an apiserver outage.
		listsFailFrom, listsFailUntil time.Duration
		want                          time.Duration
		wantLog                       string
	}{
		{
			name:    "no further device",
			want:    settle,
			wantLog: "devices=2",
		},
		{
			name:     "each further device restarts the settle time",
			late:     []*unstructured.Unstructured{nicTestDevice("c", "n1"), nicTestDevice("d", "n2"), nicTestDevice("e", "n2")},
			interval: 3 * time.Second,
			want:     9*time.Second + settle,
			wantLog:  "devices=5",
		},
		{
			name:     "an update of a known device does not",
			late:     []*unstructured.Unstructured{updated},
			interval: 3 * time.Second,
			want:     settle,
			wantLog:  "devices=2",
		},
		{
			name:         "a reopened watch does not",
			closeWatches: true,
			want:         settle,
			wantLog:      "devices=2",
		},
		{
			name:           "time without a successful list is not quiet time",
			closeWatches:   true,
			listsFailFrom:  time.Second,
			listsFailUntil: 9 * time.Second,
			want:           10*time.Second + settle,
			wantLog:        "devices=2",
		},
		{
			name:     "devices that keep appearing end at the timeout",
			late:     endless,
			interval: time.Second,
			want:     defaults.NICDeviceWaitTimeout,
			wantLog:  "before the published NicDevice objects settled",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := loggingtest.CaptureText(t, slog.LevelInfo)
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
					map[schema.GroupVersionResource]string{nicDeviceGVR: "NicDeviceList"},
					nicTestDevice("a", "n1"), nicTestDevice("b", "n2"))
				client.PrependReactor("list", nicDeviceGVR.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
					if at := time.Since(start); at >= tt.listsFailFrom && at < tt.listsFailUntil {
						return true, nil, apierrors.NewServiceUnavailable("apiserver unavailable")
					}
					return false, nil, nil
				})
				if tt.closeWatches {
					client.PrependWatchReactor(nicDeviceGVR.Resource, func(k8stesting.Action) (bool, watch.Interface, error) {
						watcher := watch.NewFake()
						watcher.Stop()
						return true, watcher, nil
					})
				}

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				go func() {
					for _, device := range tt.late {
						select {
						case <-ctx.Done():
							return
						case <-time.After(tt.interval):
						}
						err := client.Tracker().Create(nicDeviceGVR, device, device.GetNamespace())
						if apierrors.IsAlreadyExists(err) {
							err = client.Tracker().Update(nicDeviceGVR, device, device.GetNamespace())
						}
						if err != nil {
							t.Errorf("writing %s: %v", device.GetName(), err)
						}
					}
				}()

				waitNICDevices(ctx, client, []string{"n1", "n2"})
				if got := time.Since(start); got != tt.want {
					t.Errorf("waitNICDevices took %v, want %v", got, tt.want)
				}
			})
			if !strings.Contains(logs.String(), tt.wantLog) {
				t.Errorf("logs = %q, want %q", logs.String(), tt.wantLog)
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
		{
			name: "an unauthenticated watch is an error",
			event: watch.Event{Type: watch.Error, Object: &metav1.Status{
				Status: metav1.StatusFailure, Reason: metav1.StatusReasonUnauthorized, Code: 401,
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
			if tt.wantErr {
				errorstest.WantReportedCode(t, wrapNICDaemonErr(context.Background(), err, "watch"), errors.ErrCodeUnauthorized)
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
		Kubeconfig:         filepath.Join(t.TempDir(), "absent"),
	})
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "requires --discover-network")
}

func TestDeployAndCollect_BootstrapRejectsDaemonNamespace(t *testing.T) {
	tests := []struct {
		name      string
		namespace string
		output    string
	}{
		{name: "agent namespace", namespace: nicconfigdaemon.Namespace},
		{name: "cm output", namespace: "default", output: "cm://" + nicconfigdaemon.Namespace + "/result"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := DeployAndCollect(context.Background(), &AgentConfig{
				Namespace:          tt.namespace,
				Output:             tt.output,
				DiscoverNetwork:    true,
				BootstrapNICDaemon: true,
				Kubeconfig:         filepath.Join(t.TempDir(), "absent"),
			})
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "creates and removes the namespace")
		})
	}
}

func TestRejectExistingNICDaemonObjects(t *testing.T) {
	template := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": nicTemplateGVR.GroupVersion().String(),
		"kind":       "NicConfigurationTemplate",
		"metadata":   map[string]any{"name": "tuned", "namespace": "other"},
	}}
	both := []schema.GroupVersionResource{nicDeviceGVR, nicTemplateGVR}
	forbidden := func(gvr schema.GroupVersionResource) error {
		return apierrors.NewForbidden(gvr.GroupResource(), "", stderrors.New("denied"))
	}
	tests := []struct {
		name     string
		crds     []schema.GroupVersionResource
		objects  []runtime.Object
		listErr  error
		failList schema.GroupVersionResource
		wantCode errors.ErrorCode
		wantName string
	}{
		{name: "no CRD"},
		{name: "CRDs without objects", crds: both},
		{
			name:     "the kind is not served",
			crds:     both,
			listErr:  apierrors.NewNotFound(nicDeviceGVR.GroupResource(), ""),
			failList: nicDeviceGVR,
		},
		{
			name:     "an unreadable NicDevice kind is not an empty one",
			crds:     both,
			listErr:  forbidden(nicDeviceGVR),
			failList: nicDeviceGVR,
			wantCode: errors.ErrCodeUnauthorized,
		},
		{
			name:     "an unreadable template kind is not an empty one",
			crds:     both,
			listErr:  forbidden(nicTemplateGVR),
			failList: nicTemplateGVR,
			wantCode: errors.ErrCodeUnauthorized,
		},
		{
			name:     "a NicDevice exists",
			crds:     both,
			objects:  []runtime.Object{nicTestDeviceIn("other", "a", "n1")},
			wantCode: errors.ErrCodeConflict,
			wantName: "other/a",
		},
		{
			name:     "a template exists and no NicDevice",
			crds:     both,
			objects:  []runtime.Object{template},
			wantCode: errors.ErrCodeConflict,
			wantName: "other/tuned",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := apiextv1.AddToScheme(scheme); err != nil {
				t.Fatalf("add apiextensions scheme: %v", err)
			}
			builder := ctrlfake.NewClientBuilder().WithScheme(scheme)
			for _, gvr := range tt.crds {
				builder = builder.WithObjects(nicTestCRD(gvr))
			}
			devices := nicTestDynamicClient(tt.objects...)
			if tt.listErr != nil {
				devices.(*dynamicfake.FakeDynamicClient).PrependReactor("list", tt.failList.Resource,
					func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, tt.listErr })
			}
			err := rejectExistingNICDaemonObjects(context.Background(), builder.Build(), devices)
			if tt.wantCode == "" {
				if err != nil {
					t.Fatalf("rejectExistingNICDaemonObjects() = %v, want nil", err)
				}
				return
			}
			errorstest.WantError(t, err, tt.wantCode, tt.wantName)
		})
	}
}

// The values other components define, written out so a typo in the package's
// own copy fails here: the Pod Security level, the node label the daemon
// sets, the namespaces k8s-launch-kit searches, and OpenShift's API group.
func TestNICDaemonExternalNames(t *testing.T) {
	if want := map[string]string{
		"pod-security.kubernetes.io/enforce": "privileged",
		"pod-security.kubernetes.io/audit":   "privileged",
		"pod-security.kubernetes.io/warn":    "privileged",
	}; !maps.Equal(nicDaemonPodSecurityLabels, want) {
		t.Errorf("nicDaemonPodSecurityLabels = %v, want %v", nicDaemonPodSecurityLabels, want)
	}
	if want := "network.nvidia.com/operator.nic-configuration.wait"; nicDaemonWaitLabel != want {
		t.Errorf("nicDaemonWaitLabel = %q, want %q", nicDaemonWaitLabel, want)
	}
	if want := []string{"nvidia-network-operator", "network-operator", "nvidia-k8s-launch-kit"}; !slices.Equal(nicDaemonNamespaces, want) {
		t.Errorf("nicDaemonNamespaces = %v, want %v", nicDaemonNamespaces, want)
	}
	if want := "config.openshift.io"; openShiftConfigGroup != want {
		t.Errorf("openShiftConfigGroup = %q, want %q", openShiftConfigGroup, want)
	}
}

// The rows are written out, not read from nicDaemonBootstrapAccess, so a
// check dropped from it fails here.
func TestCheckNICDaemonBootstrapPermissions_NamesDeniedVerb(t *testing.T) {
	const (
		ns       = "nvidia-k8s-launch-kit"
		nicGroup = "configuration.net.nvidia.com"
		crdGroup = "apiextensions.k8s.io"
		rbac     = "rbac.authorization.k8s.io"
	)
	tests := []struct {
		verb, group, resource, namespace string
		want                             string
	}{
		{"list", "", "nodes", "", "list nodes"},
		{"patch", "", "nodes", "", "patch nodes"},
		{"patch", "", "namespaces", "", "patch namespaces"},
		{"create", "", "resourcequotas", ns, "create resourcequotas in " + ns},
		{"get", "", "namespaces", "", "get namespaces"},
		{"create", "", "namespaces", "", "create namespaces"},
		{"delete", "", "namespaces", "", "delete namespaces"},
		{"get", crdGroup, "customresourcedefinitions", "", "get customresourcedefinitions." + crdGroup},
		{"create", crdGroup, "customresourcedefinitions", "", "create customresourcedefinitions." + crdGroup},
		{"delete", crdGroup, "customresourcedefinitions", "", "delete customresourcedefinitions." + crdGroup},
		{"get", rbac, "clusterroles", "", "get clusterroles." + rbac},
		{"create", rbac, "clusterroles", "", "create clusterroles." + rbac},
		{"delete", rbac, "clusterroles", "", "delete clusterroles." + rbac},
		{"get", rbac, "clusterrolebindings", "", "get clusterrolebindings." + rbac},
		{"create", rbac, "clusterrolebindings", "", "create clusterrolebindings." + rbac},
		{"delete", rbac, "clusterrolebindings", "", "delete clusterrolebindings." + rbac},
		{"get", "", "serviceaccounts", ns, "get serviceaccounts in " + ns},
		{"create", "", "serviceaccounts", ns, "create serviceaccounts in " + ns},
		{"get", "", "configmaps", ns, "get configmaps in " + ns},
		{"create", "", "configmaps", ns, "create configmaps in " + ns},
		{"get", "apps", "daemonsets", ns, "get daemonsets.apps in " + ns},
		{"create", "apps", "daemonsets", ns, "create daemonsets.apps in " + ns},
		{"list", "apps", "daemonsets", ns, "list daemonsets.apps in " + ns},
		{"watch", "apps", "daemonsets", ns, "watch daemonsets.apps in " + ns},
		{"watch", nicGroup, "nicdevices", "", "watch nicdevices." + nicGroup},
		{"list", nicGroup, "nicdevices", "", "list nicdevices." + nicGroup},
		{"list", nicGroup, "nicconfigurationtemplates", "", "list nicconfigurationtemplates." + nicGroup},
		{"list", nicGroup, "nicfirmwaresources", "", "list nicfirmwaresources." + nicGroup},
		{"list", nicGroup, "nicfirmwaretemplates", "", "list nicfirmwaretemplates." + nicGroup},
		{"list", nicGroup, "nicinterfacenametemplates", "", "list nicinterfacenametemplates." + nicGroup},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			clientset := fake.NewClientset()
			clientset.PrependReactor("create", "selfsubjectaccessreviews",
				func(action k8stesting.Action) (bool, runtime.Object, error) {
					review, _ := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
					attrs := review.Spec.ResourceAttributes
					review.Status.Allowed = attrs.Verb != tt.verb || attrs.Group != tt.group ||
						attrs.Resource != tt.resource || attrs.Namespace != tt.namespace
					return true, review, nil
				})
			err := checkNICDaemonBootstrapPermissions(context.Background(), clientset)
			errorstest.WantError(t, err, errors.ErrCodeUnauthorized, "missing permissions to bootstrap the nic-configuration-daemon: "+tt.want)
		})
	}
}

// A CRD someone replaced after the bootstrap created it is not this run's.
func TestBootstrapNICDaemon_LeavesReplacedCRD(t *testing.T) {
	h := newNICDaemonHarness(t, nil, nicTestNode("n1", true, false))

	teardown, err := bootstrapNICDaemon(context.Background(), h.clientset, &rest.Config{},
		&AgentConfig{Cleanup: true, NodeSelector: nicTestSelector})
	if err != nil {
		t.Fatalf("bootstrapNICDaemon: %v", err)
	}
	replaced := h.crdNames(t)[0]
	ctx := context.Background()
	if err = h.crClient.Delete(ctx, &apiextv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: replaced}}); err != nil {
		t.Fatalf("delete CRD: %v", err)
	}
	if err = h.crClient.Create(ctx, &apiextv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: replaced, UID: "someone-else"},
	}); err != nil {
		t.Fatalf("recreate CRD: %v", err)
	}

	teardown()

	if got := h.crdNames(t); !slices.Equal(got, []string{replaced}) {
		t.Errorf("CRDs after teardown = %v, want only the replaced %q", got, replaced)
	}
}

// A watch the apiserver ends is followed by a fresh list, not a failure.
func TestAwaitCluster_RelistsAfterWatchEnds(t *testing.T) {
	t.Parallel()
	expired := apierrors.NewResourceExpired("too old")
	tests := []struct {
		name       string
		startWatch func() (watch.Interface, error)
	}{
		{"the resource version expired", func() (watch.Interface, error) { return nil, expired }},
		{"the watch is gone", func() (watch.Interface, error) {
			return nil, &apierrors.StatusError{ErrStatus: metav1.Status{
				Status: metav1.StatusFailure, Reason: metav1.StatusReasonGone, Code: 410,
			}}
		}},
		{"the watch could not start", func() (watch.Interface, error) {
			return nil, apierrors.NewServiceUnavailable("apiserver unavailable")
		}},
		{"the apiserver closed the watch", func() (watch.Interface, error) {
			watcher := watch.NewFake()
			watcher.Stop()
			return watcher, nil
		}},
		{"the watch sent an expired error event", func() (watch.Interface, error) {
			watcher := watch.NewFakeWithChanSize(1, false)
			watcher.Error(&expired.ErrStatus)
			return watcher, nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			lists, watches := 0, 0
			err := awaitCluster(context.Background(),
				func(context.Context) (string, bool, error) {
					lists++
					return "1", lists > 1, nil
				},
				func(context.Context, string) (watch.Interface, error) {
					watches++
					return tt.startWatch()
				},
				func(watch.Event) bool { return false },
			)
			if err != nil {
				t.Fatalf("awaitCluster() = %v, want nil", err)
			}
			if lists != 2 || watches != 1 {
				t.Errorf("lists=%d watches=%d, want 2 and 1", lists, watches)
			}
		})
	}
}

// One failed list does not end a wait that has time left.
func TestAwaitCluster_RetriesAFailedList(t *testing.T) {
	t.Parallel()
	lists := 0
	err := awaitCluster(context.Background(),
		func(context.Context) (string, bool, error) {
			lists++
			if lists == 1 {
				return "", false, apierrors.NewServiceUnavailable("apiserver unavailable")
			}
			return "1", true, nil
		},
		func(context.Context, string) (watch.Interface, error) {
			t.Error("a watch was started after a failed list")
			return nil, stderrors.New("unexpected watch")
		},
		func(watch.Event) bool { return false },
	)
	if err != nil || lists != 2 {
		t.Errorf("awaitCluster() = %v after %d lists, want nil after 2", err, lists)
	}
}

// Requests that keep failing end with the wait's deadline, not sooner.
func TestAwaitCluster_FailingListEndsAtTheDeadline(t *testing.T) {
	t.Parallel()
	const deadline = 100 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	lists := 0
	err := awaitCluster(ctx,
		func(context.Context) (string, bool, error) {
			lists++
			return "", false, apierrors.NewServiceUnavailable("apiserver unavailable")
		},
		func(context.Context, string) (watch.Interface, error) { return nil, stderrors.New("unexpected watch") },
		func(watch.Event) bool { return false },
	)
	if !stderrors.Is(err, context.DeadlineExceeded) {
		t.Errorf("awaitCluster() = %v, want the deadline", err)
	}
	if limit := int(deadline/defaults.NICDaemonWatchRetryDelay) + 1; lists > limit {
		t.Errorf("listed %d times in %v, want at most %d: retries are spaced by NICDaemonWatchRetryDelay", lists, deadline, limit)
	}
}

func TestAwaitCluster_WatchErrorIsReturned(t *testing.T) {
	denied := apierrors.NewForbidden(nicDeviceGVR.GroupResource(), "", stderrors.New("denied"))
	err := awaitCluster(context.Background(),
		func(context.Context) (string, bool, error) { return "1", false, nil },
		func(context.Context, string) (watch.Interface, error) { return nil, denied },
		func(watch.Event) bool { return false },
	)
	if !apierrors.IsForbidden(err) {
		t.Errorf("awaitCluster() = %v, want the Forbidden watch error", err)
	}
}

// The digest is recorded here and in every recipe manifest that pins the
// same release, which Renovate updates. Two digests for one tag cannot both
// be right. A release no recipe pins has nothing to compare against. The
// air-gap guide quotes the reference operators mirror.
func TestNICDaemonImageDigestMatchesRecipePins(t *testing.T) {
	const root = "../../recipes"
	// The annotation as .github/renovate.json5 matches it, which allows
	// trailing whitespace; the line after it is the pin.
	pin := regexp.MustCompile(`# renovate: datasource=docker depName=nvcr\.io/nvidia/mellanox/nic-configuration-operator-daemon tag=` +
		regexp.QuoteMeta(defaults.NICDaemonImageVersion) + `\s*\n([^\n]*)`)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || filepath.Ext(path) != ".yaml" {
			return walkErr
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		for _, match := range pin.FindAllStringSubmatch(string(data), -1) {
			got := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(match[1]), "version:"))
			if got != defaults.NICDaemonImageDigest {
				t.Errorf("%s pins %s at %s, defaults.NICDaemonImageDigest is %s",
					path, defaults.NICDaemonImageVersion, got, defaults.NICDaemonImageDigest)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}

	opts, err := nicDaemonOptions(nil)
	if err != nil {
		t.Fatalf("nicDaemonOptions: %v", err)
	}
	guide := filepath.Join("../..", nicDaemonImageGuide)
	data, err := os.ReadFile(guide)
	if err != nil {
		t.Fatalf("read %s: %v", guide, err)
	}
	if want := opts.Image(); !strings.Contains(string(data), want) {
		t.Errorf("%s does not name the daemon image as %s", guide, want)
	}
}

// nicDaemonImageGuide is the guide TestNICDaemonImageDigestMatchesRecipePins
// reads, relative to the repository root.
const nicDaemonImageGuide = "docs/user/air-gap-mirror.md"

// A docs-only pull request skips the tests job, so the merge gate's nicdigest
// path filter is what runs the pin test when the guide changes.
func TestMergeGateWatchesNICDaemonImageGuide(t *testing.T) {
	const (
		filter  = "nicdigest"
		pinJob  = "nic-daemon-image-pin"
		skipJob = "nic-daemon-image-pin-skip"
		output  = "needs.check-paths.outputs." + filter
	)
	data, err := os.ReadFile("../../.github/workflows/merge-gate.yaml")
	if err != nil {
		t.Fatalf("read merge gate: %v", err)
	}
	var wf struct {
		Jobs map[string]struct {
			If      string            `yaml:"if"`
			Needs   yaml.Node         `yaml:"needs"`
			Outputs map[string]string `yaml:"outputs"`
			Steps   []struct {
				With struct {
					Filters string `yaml:"filters"`
				} `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err = yaml.Unmarshal(data, &wf); err != nil {
		t.Fatalf("parse merge gate: %v", err)
	}
	needs := func(job string) []string {
		node := wf.Jobs[job].Needs
		var list []string
		if node.Kind == yaml.ScalarNode {
			return []string{node.Value}
		}
		if decodeErr := node.Decode(&list); decodeErr != nil {
			t.Fatalf("parse needs of job %s: %v", job, decodeErr)
		}
		return list
	}

	var found [][]string
	for _, job := range wf.Jobs {
		for _, step := range job.Steps {
			if step.With.Filters == "" {
				continue
			}
			var filters map[string][]string
			if err = yaml.Unmarshal([]byte(step.With.Filters), &filters); err != nil {
				t.Fatalf("parse paths-filter filters: %v", err)
			}
			if paths, ok := filters[filter]; ok {
				found = append(found, paths)
			}
		}
	}
	if len(found) != 1 {
		t.Fatalf("merge gate defines the %s filter %d times, want 1", filter, len(found))
	}
	if !slices.Contains(found[0], nicDaemonImageGuide) {
		t.Errorf("%s filter %v does not list %s", filter, found[0], nicDaemonImageGuide)
	}

	if got := wf.Jobs["check-paths"].Outputs[filter]; !strings.Contains(got, "steps.changes.outputs."+filter) {
		t.Errorf("check-paths output %s = %q, want it to carry the filter result", filter, got)
	}
	for job, want := range map[string]string{pinJob: output + " == 'true'", skipJob: output + " != 'true'"} {
		if got := wf.Jobs[job].If; got != want {
			t.Errorf("job %s runs if %q, want %q", job, got, want)
		}
		if !slices.Contains(needs(job), "check-paths") {
			t.Errorf("job %s does not need check-paths", job)
		}
		if !slices.Contains(needs("gate"), job) {
			t.Errorf("the gate job does not need %s", job)
		}
	}
}

// A reused daemon that cannot serve discovery, or that an earlier bootstrap
// left behind, is reported as a warning.
func TestLogExistingNICDaemon(t *testing.T) {
	tests := []struct {
		name      string
		namespace string
		ready     int32
		want      string
	}{
		{"no Ready pod", "nvidia-network-operator", 0, "level=WARN msg=\"nic-configuration-daemon is installed but has no Ready pod"},
		{"left by an earlier bootstrap", nicconfigdaemon.Namespace, 1, "level=WARN msg=\"using a nic-configuration-daemon left by an earlier bootstrap"},
		{"Network Operator daemon", "nvidia-network-operator", 1, "level=INFO msg=\"nic-configuration-daemon already installed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := loggingtest.CaptureText(t, slog.LevelInfo)
			logExistingNICDaemon(nicTestDaemonSet(tt.namespace, 1, tt.ready))
			if !strings.Contains(logs.String(), tt.want) {
				t.Errorf("logs = %q, want them to contain %q", logs.String(), tt.want)
			}
		})
	}
}
