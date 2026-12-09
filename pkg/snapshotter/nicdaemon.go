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
	"io/fs"
	"log/slog"
	"sort"
	"strings"
	"time"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	k8sclient "aicr.run/pkg/k8s/client"
	l8kconfig "github.com/nvidia/k8s-launch-kit/pkg/config"
	l8kkubeclient "github.com/nvidia/k8s-launch-kit/pkg/kubeclient"
	"github.com/nvidia/k8s-launch-kit/pkg/nicconfigdaemon"
	l8kassets "github.com/nvidia/k8s-launch-kit/pkg/nicconfigdaemon/assets"
	"golang.org/x/sync/errgroup"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// Seams over k8s-launch-kit, the client constructors and the wait bounds,
// replaced in tests.
var (
	newNICDaemonClient            = l8kkubeclient.New
	newNICDeviceClient            = k8sclient.NewDynamicClientForConfig
	ensureNICDaemon               = nicconfigdaemon.Ensure
	cleanupNICDaemon              = nicconfigdaemon.Cleanup
	waitNICDaemonNamespaceDeleted = nicconfigdaemon.WaitForNamespaceDeleted
	nicDaemonReadyTimeout         = defaults.NICDaemonReadyTimeout
	nicDeviceWaitTimeout          = defaults.NICDeviceWaitTimeout
)

// nicDaemonNamespaces is where k8s-launch-kit's read-only discovery looks for
// the daemon, in its search order (findDaemonSetNamespace). A daemon in any
// of them is one the in-pod collector would use, so it is never replaced.
var nicDaemonNamespaces = []string{"nvidia-network-operator", "network-operator", nicconfigdaemon.Namespace}

const attrNamespace = "namespace"

var nicDeviceGVR = schema.GroupVersionResource{
	Group:    "configuration.net.nvidia.com",
	Version:  "v1alpha1",
	Resource: "nicdevices",
}

// bootstrapNICDaemon installs k8s-launch-kit's discovery nic-configuration-daemon
// with the caller's credentials when no daemon exists, waits for it to publish
// NicDevice objects, and returns the teardown for what it created. With a
// daemon already present it changes nothing and the teardown is a no-op.
//
// The daemon applies NIC settings only for a matching NicConfigurationTemplate
// and none is created here, so it inventories and publishes, nothing else.
func bootstrapNICDaemon(ctx context.Context, clientset k8sclient.Interface, config *AgentConfig) (func(), error) {
	existing, err := existingNICDaemonNamespace(ctx, clientset)
	if err != nil {
		return nil, err
	}
	if existing != "" {
		slog.Info("nic-configuration-daemon already installed - not bootstrapping",
			slog.String(attrNamespace, existing))
		return func() {}, nil
	}

	if err = checkNICDaemonBootstrapPermissions(ctx, clientset); err != nil {
		return nil, err
	}

	crClient, restConfig, err := newNICDaemonClient(k8sclient.ResolveKubeconfigPath(config.Kubeconfig))
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to create client for nic-configuration-daemon bootstrap", err)
	}
	nicDevices, err := newNICDeviceClient(restConfig)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to create NicDevice client")
	}

	createdCRDs, err := missingNICDaemonCRDs(ctx, crClient)
	if err != nil {
		return nil, err
	}
	nodes, err := readySchedulableNodeNames(ctx, clientset)
	if err != nil {
		return nil, err
	}
	opts, err := nicDaemonOptions(nodes)
	if err != nil {
		return nil, err
	}

	//nolint:contextcheck // intentional: teardown must run when the parent context is canceled
	teardown := func() {
		if !config.Cleanup {
			slog.Info("leaving bootstrapped nic-configuration-daemon in place",
				slog.String(attrNamespace, nicconfigdaemon.Namespace))
			return
		}
		cleanupCtx, cancel := context.WithTimeout(context.Background(),
			defaults.NICDaemonTeardownTimeout+defaults.K8sCleanupTimeout)
		defer cancel()
		if tearErr := tearDownNICDaemon(cleanupCtx, crClient, createdCRDs); tearErr != nil {
			slog.Warn("nic-configuration-daemon teardown failed - resources may remain in cluster",
				slog.String("error", tearErr.Error()),
				slog.String(attrNamespace, nicconfigdaemon.Namespace))
		}
	}

	slog.Info("bootstrapping nic-configuration-daemon for network discovery",
		slog.String(attrNamespace, nicconfigdaemon.Namespace),
		slog.String("image", opts.Image()),
		slog.Int("nodes", len(nodes)))

	if err = ensureNICDaemon(ctx, crClient, opts); err != nil {
		teardown()
		code := errors.ErrCodeInternal
		if apierrors.IsForbidden(err) {
			code = errors.ErrCodeUnauthorized
		}
		return nil, errors.Wrap(code, "failed to bootstrap nic-configuration-daemon", err)
	}
	if err = waitNICDaemonReady(ctx, clientset); err != nil {
		teardown()
		return nil, err
	}
	waitNICDevices(ctx, nicDevices, nodes)

	return teardown, nil
}

// existingNICDaemonNamespace returns the namespace holding a
// nic-configuration-daemon DaemonSet, or "" when there is none. A lookup that
// fails for any reason other than NotFound is an error: an unreadable
// namespace must not be mistaken for an absent daemon.
func existingNICDaemonNamespace(ctx context.Context, clientset k8sclient.Interface) (string, error) {
	for _, ns := range nicDaemonNamespaces {
		_, err := clientset.AppsV1().DaemonSets(ns).Get(ctx, nicconfigdaemon.DaemonSetName, metav1.GetOptions{})
		switch {
		case err == nil:
			return ns, nil
		case apierrors.IsNotFound(err):
			continue
		case apierrors.IsForbidden(err):
			return "", errors.WrapWithContext(errors.ErrCodeUnauthorized,
				"cannot check for an existing nic-configuration-daemon", err,
				map[string]any{attrNamespace: ns})
		default:
			return "", errors.WrapWithContext(errors.ErrCodeInternal,
				"failed to check for an existing nic-configuration-daemon", err,
				map[string]any{attrNamespace: ns})
		}
	}
	return "", nil
}

type nicDaemonAccess struct {
	group, resource, verb, namespace string
}

func (a nicDaemonAccess) String() string {
	resource := a.resource
	if a.group != "" {
		resource += "." + a.group
	}
	if a.namespace == "" {
		return a.verb + " " + resource
	}
	return a.verb + " " + resource + " in " + a.namespace
}

// nicDaemonBootstrapAccess lists what nicconfigdaemon.Ensure and the teardown
// issue: a get-then-create per object, and a delete for everything teardown
// removes (the namespace delete cascades the namespaced objects).
func nicDaemonBootstrapAccess() []nicDaemonAccess {
	const (
		rbacGroup = "rbac.authorization.k8s.io"
		crdGroup  = "apiextensions.k8s.io"
	)
	ns := nicconfigdaemon.Namespace
	clusterVerbs := []string{"get", "create", "delete"}
	namespacedVerbs := []string{"get", "create"}
	checks := make([]nicDaemonAccess, 0, 4*len(clusterVerbs)+3*len(namespacedVerbs))
	for _, verb := range clusterVerbs {
		checks = append(checks,
			nicDaemonAccess{resource: "namespaces", verb: verb},
			nicDaemonAccess{group: crdGroup, resource: "customresourcedefinitions", verb: verb},
			nicDaemonAccess{group: rbacGroup, resource: "clusterroles", verb: verb},
			nicDaemonAccess{group: rbacGroup, resource: "clusterrolebindings", verb: verb},
		)
	}
	for _, verb := range namespacedVerbs {
		checks = append(checks,
			nicDaemonAccess{resource: "serviceaccounts", verb: verb, namespace: ns},
			nicDaemonAccess{resource: "configmaps", verb: verb, namespace: ns},
			nicDaemonAccess{group: "apps", resource: "daemonsets", verb: verb, namespace: ns},
		)
	}
	return checks
}

// checkNICDaemonBootstrapPermissions verifies, before anything is written,
// that the caller may create and remove every object the bootstrap touches.
func checkNICDaemonBootstrapPermissions(ctx context.Context, clientset k8sclient.Interface) error {
	checks := nicDaemonBootstrapAccess()
	allowed := make([]bool, len(checks))

	g, gctx := errgroup.WithContext(ctx)
	for i, check := range checks {
		g.Go(func() error {
			review := &authorizationv1.SelfSubjectAccessReview{
				Spec: authorizationv1.SelfSubjectAccessReviewSpec{
					ResourceAttributes: &authorizationv1.ResourceAttributes{
						Group:     check.group,
						Resource:  check.resource,
						Verb:      check.verb,
						Namespace: check.namespace,
					},
				},
			}
			result, err := clientset.AuthorizationV1().SelfSubjectAccessReviews().Create(gctx, review, metav1.CreateOptions{})
			if err != nil {
				return errors.Wrap(errors.ErrCodeInternal,
					"failed to check permission to "+check.String(), err)
			}
			allowed[i] = result.Status.Allowed
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}

	var missing []string
	for i, check := range checks {
		if !allowed[i] {
			missing = append(missing, check.String())
		}
	}
	if len(missing) > 0 {
		return errors.NewWithContext(errors.ErrCodeUnauthorized,
			"missing permissions to bootstrap the nic-configuration-daemon: "+strings.Join(missing, "; "),
			map[string]any{"missing": missing})
	}
	return nil
}

// nicDaemonCRDNames returns the names of the CRDs nicconfigdaemon.Ensure
// creates, read from the manifests it embeds so the list follows the pin.
func nicDaemonCRDNames() ([]string, error) {
	entries, err := fs.ReadDir(l8kassets.CRDs, "crds")
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to read embedded nic-configuration-daemon CRDs", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, readErr := fs.ReadFile(l8kassets.CRDs, "crds/"+entry.Name())
		if readErr != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal, "failed to read embedded CRD "+entry.Name(), readErr)
		}
		var meta metav1.PartialObjectMetadata
		if unmarshalErr := yaml.Unmarshal(data, &meta); unmarshalErr != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal, "failed to parse embedded CRD "+entry.Name(), unmarshalErr)
		}
		if meta.Name == "" {
			return nil, errors.New(errors.ErrCodeInternal, "embedded CRD "+entry.Name()+" has no name")
		}
		names = append(names, meta.Name)
	}
	return names, nil
}

// missingNICDaemonCRDs returns the daemon CRDs absent from the cluster, which
// are the ones the bootstrap will create and so the only ones teardown may
// delete. nicconfigdaemon.Cleanup leaves every CRD in place.
func missingNICDaemonCRDs(ctx context.Context, c ctrlclient.Client) ([]string, error) {
	names, err := nicDaemonCRDNames()
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, name := range names {
		getErr := c.Get(ctx, ctrlclient.ObjectKey{Name: name}, &apiextv1.CustomResourceDefinition{})
		switch {
		case getErr == nil:
			continue
		case apierrors.IsNotFound(getErr):
			missing = append(missing, name)
		default:
			return nil, errors.WrapWithContext(errors.ErrCodeInternal,
				"failed to check for an existing CRD", getErr, map[string]any{"crd": name})
		}
	}
	return missing, nil
}

// readySchedulableNodeNames returns the nodes the daemon is restricted to.
// A DaemonSet pod pinned to a NotReady or cordoned node never becomes Ready
// and would hold the readiness wait to its timeout.
func readySchedulableNodeNames(ctx context.Context, clientset k8sclient.Interface) ([]string, error) {
	nodes, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to list nodes for nic-configuration-daemon bootstrap", err)
	}
	var names []string
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if node.Spec.Unschedulable || !nodeReady(node) {
			continue
		}
		names = append(names, node.Name)
	}
	if len(names) == 0 {
		return nil, errors.New(errors.ErrCodeUnavailable,
			"no Ready, schedulable node to run the nic-configuration-daemon on")
	}
	sort.Strings(names)
	return names, nil
}

func nodeReady(node *corev1.Node) bool {
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

// nicDaemonOptions takes the daemon image from k8s-launch-kit's default
// configuration, so it tracks the pinned module's Network Operator release.
func nicDaemonOptions(nodes []string) (nicconfigdaemon.Options, error) {
	cfg, err := l8kconfig.DefaultLaunchKitConfig()
	if err != nil {
		return nicconfigdaemon.Options{}, errors.Wrap(errors.ErrCodeInternal,
			"failed to load k8s-launch-kit default configuration", err)
	}
	return nicconfigdaemon.Options{
		Repository: cfg.NetworkOperator.Repository,
		Version:    cfg.NetworkOperator.ComponentVersion,
		NodeNames:  nodes,
	}, nil
}

// awaitCluster lists, then watches from the listed resourceVersion, until
// either reports the condition met. A watch the apiserver closes early is
// re-established from a fresh list.
func awaitCluster(
	ctx context.Context,
	list func(context.Context) (resourceVersion string, met bool, err error),
	startWatch func(ctx context.Context, resourceVersion string) (watch.Interface, error),
	onEvent func(watch.Event) bool,
) error {

	for {
		resourceVersion, met, err := list(ctx)
		if err != nil {
			return err
		}
		if met {
			return nil
		}
		watcher, err := startWatch(ctx, resourceVersion)
		if err != nil {
			return err
		}
		met, err = drainWatch(ctx, watcher, onEvent)
		watcher.Stop()
		if err != nil || met {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(defaults.NICDaemonWatchRetryDelay):
		}
	}
}

func drainWatch(ctx context.Context, watcher watch.Interface, onEvent func(watch.Event) bool) (bool, error) {
	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case event, open := <-watcher.ResultChan():
			if !open {
				return false, nil
			}
			if onEvent(event) {
				return true, nil
			}
		}
	}
}

func nicDaemonRolledOut(ds *appsv1.DaemonSet) bool {
	return ds.Status.DesiredNumberScheduled > 0 && ds.Status.NumberReady == ds.Status.DesiredNumberScheduled
}

// waitNICDaemonReady waits for every bootstrapped daemon pod to be Ready. At
// the timeout it proceeds with a warning when at least one is Ready, the rule
// k8s-launch-kit's own discovery applies, and fails when none is.
func waitNICDaemonReady(ctx context.Context, clientset k8sclient.Interface) error {
	daemonSets := clientset.AppsV1().DaemonSets(nicconfigdaemon.Namespace)
	selector := fields.OneTermEqualSelector("metadata.name", nicconfigdaemon.DaemonSetName).String()

	waitCtx, cancel := context.WithTimeout(ctx, nicDaemonReadyTimeout)
	defer cancel()

	err := awaitCluster(waitCtx,
		func(ctx context.Context) (string, bool, error) {
			list, listErr := daemonSets.List(ctx, metav1.ListOptions{FieldSelector: selector})
			if listErr != nil {
				return "", false, listErr
			}
			for i := range list.Items {
				if nicDaemonRolledOut(&list.Items[i]) {
					return "", true, nil
				}
			}
			return list.ResourceVersion, false, nil
		},
		func(ctx context.Context, resourceVersion string) (watch.Interface, error) {
			return daemonSets.Watch(ctx, metav1.ListOptions{FieldSelector: selector, ResourceVersion: resourceVersion})
		},
		func(event watch.Event) bool {
			ds, ok := event.Object.(*appsv1.DaemonSet)
			return ok && event.Type != watch.Deleted && nicDaemonRolledOut(ds)
		},
	)
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "waiting for nic-configuration-daemon pods")
	}
	if !stderrors.Is(err, context.DeadlineExceeded) {
		return errors.Wrap(errors.ErrCodeInternal, "failed to watch nic-configuration-daemon rollout", err)
	}

	ds, getErr := daemonSets.Get(ctx, nicconfigdaemon.DaemonSetName, metav1.GetOptions{})
	if getErr == nil && ds.Status.NumberReady > 0 {
		slog.Warn("not every nic-configuration-daemon pod is Ready - continuing with the Ready ones",
			slog.Int("ready", int(ds.Status.NumberReady)),
			slog.Int("desired", int(ds.Status.DesiredNumberScheduled)))
		return nil
	}
	return errors.NewWithContext(errors.ErrCodeTimeout,
		"no nic-configuration-daemon pod became Ready",
		map[string]any{attrNamespace: nicconfigdaemon.Namespace, "timeout": nicDaemonReadyTimeout.String()})
}

// waitNICDevices waits for each daemon node to publish a NicDevice. The
// in-pod collector lists NicDevice objects once, so deploying the agent
// before they exist would report an empty fabric. It never fails the
// snapshot: the collector decides what a node without a NicDevice means.
func waitNICDevices(ctx context.Context, nicDevices dynamic.Interface, nodes []string) {
	devices := nicDevices.Resource(nicDeviceGVR).Namespace(nicconfigdaemon.Namespace)
	published := make(map[string]struct{}, len(nodes))
	covered := func() bool {
		for _, node := range nodes {
			if _, ok := published[node]; !ok {
				return false
			}
		}
		return true
	}
	record := func(obj *unstructured.Unstructured) {
		if node, _, _ := unstructured.NestedString(obj.Object, "status", "node"); node != "" {
			published[node] = struct{}{}
		}
	}

	waitCtx, cancel := context.WithTimeout(ctx, nicDeviceWaitTimeout)
	defer cancel()

	err := awaitCluster(waitCtx,
		func(ctx context.Context) (string, bool, error) {
			list, listErr := devices.List(ctx, metav1.ListOptions{})
			if listErr != nil {
				return "", false, listErr
			}
			clear(published)
			for i := range list.Items {
				record(&list.Items[i])
			}
			return list.GetResourceVersion(), covered(), nil
		},
		func(ctx context.Context, resourceVersion string) (watch.Interface, error) {
			return devices.Watch(ctx, metav1.ListOptions{ResourceVersion: resourceVersion})
		},
		func(event watch.Event) bool {
			obj, ok := event.Object.(*unstructured.Unstructured)
			if !ok || event.Type == watch.Deleted {
				return false
			}
			record(obj)
			return covered()
		},
	)
	if err == nil {
		slog.Info("nic-configuration-daemon published NicDevice objects", slog.Int("nodes", len(nodes)))
		return
	}

	var unpublished []string
	for _, node := range nodes {
		if _, ok := published[node]; !ok {
			unpublished = append(unpublished, node)
		}
	}
	slog.Warn("not every node published a NicDevice - network discovery will fail if one is still missing",
		slog.String("error", err.Error()),
		slog.Any("nodesWithoutNicDevice", unpublished))
}

// tearDownNICDaemon removes the bootstrapped daemon and the CRDs the
// bootstrap created. CRDs that predate the bootstrap are left alone.
func tearDownNICDaemon(ctx context.Context, c ctrlclient.Client, createdCRDs []string) error {
	var errs []error
	if err := cleanupNICDaemon(ctx, c); err != nil {
		errs = append(errs, err)
	}
	if err := waitNICDaemonNamespaceDeleted(ctx, c, defaults.NICDaemonTeardownTimeout); err != nil {
		errs = append(errs, err)
	}
	for _, name := range createdCRDs {
		crd := &apiextv1.CustomResourceDefinition{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if err := c.Delete(ctx, crd); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Wrap(errors.ErrCodeInternal, "failed to remove the bootstrapped nic-configuration-daemon", stderrors.Join(errs...))
	}
	return nil
}
