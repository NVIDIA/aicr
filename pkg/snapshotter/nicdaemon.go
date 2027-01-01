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
	"encoding/json"
	stderrors "errors"
	"io/fs"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	k8sclient "aicr.run/pkg/k8s/client"
	"aicr.run/pkg/k8s/pod"
	"github.com/go-logr/logr"
	l8kconfig "github.com/nvidia/k8s-launch-kit/pkg/config"
	"github.com/nvidia/k8s-launch-kit/pkg/nicconfigdaemon"
	l8kassets "github.com/nvidia/k8s-launch-kit/pkg/nicconfigdaemon/assets"
	"golang.org/x/sync/errgroup"
	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apiextv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"
)

// Seams over k8s-launch-kit, the client constructors and the wait bounds,
// replaced in tests.
var (
	newNICDaemonClient            = newControllerRuntimeClient
	newNICDeviceClient            = k8sclient.NewDynamicClientForConfig
	ensureNICDaemon               = nicconfigdaemon.Ensure
	cleanupNICDaemon              = nicconfigdaemon.Cleanup
	waitNICDaemonNamespaceDeleted = nicconfigdaemon.WaitForNamespaceDeleted
	launchKitDefaults             = l8kconfig.DefaultLaunchKitConfig
	nicDaemonReadyTimeout         = defaults.NICDaemonReadyTimeout
	nicDeviceWaitTimeout          = defaults.NICDeviceWaitTimeout
	nicDeviceSettleTime           = defaults.NICDeviceSettleTime
)

// nicDaemonNamespaces is where k8s-launch-kit's read-only discovery looks for
// the daemon, in its search order (findDaemonSetNamespace). A daemon in any
// of them is never replaced.
var nicDaemonNamespaces = []string{"nvidia-network-operator", "network-operator", nicconfigdaemon.Namespace}

const (
	attrNamespace = "namespace"

	// openShiftConfigGroup is served only by OpenShift.
	openShiftConfigGroup = "config.openshift.io"

	// nicDaemonWaitLabel is the node label the daemon sets to
	// nicDaemonWaitLabelSet when it starts (NodeNicConfigurationWaitLabel in
	// nic-configuration-operator's pkg/consts). Nothing clears it when the
	// daemon is removed.
	nicDaemonWaitLabel    = "network.nvidia.com/operator.nic-configuration.wait"
	nicDaemonWaitLabelSet = "true"

	// nicDaemonQuotaName is the ResourceQuota the bootstrap creates in the
	// daemon's namespace.
	nicDaemonQuotaName = "aicr-nic-daemon-critical-pods"
)

// nicDaemonCriticalPriorityClasses are the classes GKE admits outside
// kube-system only in a namespace with a ResourceQuota scoped to them. The
// daemon's pods request system-node-critical.
var nicDaemonCriticalPriorityClasses = []string{"system-node-critical", "system-cluster-critical"}

// nicDaemonPodSecurityLabels admit the daemon's privileged hostPID pods on a
// cluster whose Pod Security default is baseline or restricted.
var nicDaemonPodSecurityLabels = func() map[string]string {
	const level = "privileged"
	return map[string]string{
		"pod-security.kubernetes.io/enforce": level,
		"pod-security.kubernetes.io/audit":   level,
		"pod-security.kubernetes.io/warn":    level,
	}
}()

var nicDeviceGVR = schema.GroupVersionResource{
	Group:    "configuration.net.nvidia.com",
	Version:  "v1alpha1",
	Resource: "nicdevices",
}

// newControllerRuntimeClient builds the client nicconfigdaemon writes with
// from the REST config the run's clientset was built from, so the checks and
// the writes cannot address different clusters.
func newControllerRuntimeClient(restConfig *rest.Config) (ctrlclient.Client, error) {
	if restConfig == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "no kubernetes client configuration available")
	}
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to register core types", err)
	}
	if err := apiextv1.AddToScheme(scheme); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to register CustomResourceDefinition types", err)
	}
	// Bounded because the client's lazy REST mapping runs discovery with
	// no context.
	c, err := ctrlclient.New(k8sclient.BoundedConfig(restConfig), ctrlclient.Options{Scheme: scheme})
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to create client for nic-configuration-daemon bootstrap", err)
	}
	return c, nil
}

// wrapNICDaemonErr classifies a bootstrap failure: a dead context first, so
// an operator abort is not reported as an internal error, then a denied or
// unauthenticated request.
func wrapNICDaemonErr(ctx context.Context, err error, message string) error {
	switch {
	case ctx.Err() != nil:
		return errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, message)
	case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
		return errors.Wrap(errors.ErrCodeUnauthorized, message, err)
	default:
		return errors.PropagateOrWrap(err, errors.ErrCodeInternal, message)
	}
}

// bootstrapNICDaemon installs k8s-launch-kit's discovery nic-configuration-daemon
// with the caller's credentials when no daemon exists, on the nodes
// config.NodeSelector matches, waits for it to publish
// NicDevice objects, and returns the teardown for what it created. With a
// daemon already present it changes nothing and the teardown is a no-op.
//
// The daemon applies the spec of every NicDevice on its node and deletes the
// ones it does not observe, so the bootstrap refuses a cluster that already
// has NicDevice objects. With none, and no operator to write a spec, the
// daemon inventories and publishes, and sets nicDaemonWaitLabel on its node;
// teardown puts back what each node carried.
//
// A failure after the first write removes what was written whatever
// config.Cleanup says: Cleanup keeps a working daemon, not a partial install
// a later run would mistake for one.
func bootstrapNICDaemon(ctx context.Context, clientset k8sclient.Interface, restConfig *rest.Config, config *AgentConfig) (func(), error) {
	installNICDaemonLogger()
	if err := rejectOpenShift(ctx, clientset); err != nil {
		return nil, err
	}
	existing, found, err := existingNICDaemon(ctx, clientset)
	if err != nil {
		return nil, err
	}
	if found {
		logExistingNICDaemon(existing)
		return func() {}, nil
	}
	nodes, waitLabels, err := nicDaemonNodes(ctx, clientset, config.NodeSelector)
	if err != nil {
		return nil, err
	}
	if err = rejectNICDaemonLeftovers(ctx, clientset); err != nil {
		return nil, err
	}
	if err = checkNICDaemonBootstrapPermissions(ctx, clientset); err != nil {
		return nil, err
	}

	crClient, err := newNICDaemonClient(restConfig)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to create client for nic-configuration-daemon bootstrap")
	}
	nicDevices, err := newNICDeviceClient(restConfig)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to create NicDevice client")
	}

	if err = rejectExistingNICDaemonObjects(ctx, crClient, nicDevices); err != nil {
		return nil, err
	}
	missingCRDs, err := missingNICDaemonCRDs(ctx, crClient)
	if err != nil {
		return nil, err
	}
	opts, err := nicDaemonOptions(nodes)
	if err != nil {
		return nil, err
	}

	// Filled once Ensure has run; until then the names alone identify what
	// a rollback may delete.
	createdCRDs := make(map[string]types.UID, len(missingCRDs))
	for _, name := range missingCRDs {
		createdCRDs[name] = ""
	}

	//nolint:contextcheck // intentional: removal must run when the parent context is canceled
	remove := func() {
		if tearErr := tearDownNICDaemon(crClient, clientset, nicDevices, createdCRDs, waitLabels); tearErr != nil {
			slog.Warn("nic-configuration-daemon teardown failed - resources may remain in cluster",
				slog.String("error", tearErr.Error()),
				slog.String(attrNamespace, nicconfigdaemon.Namespace))
		}
	}
	teardown := func() {
		if !config.Cleanup {
			slog.Info("leaving bootstrapped nic-configuration-daemon in place",
				slog.String(attrNamespace, nicconfigdaemon.Namespace))
			return
		}
		remove()
	}

	slog.Info("bootstrapping nic-configuration-daemon for network discovery",
		slog.String(attrNamespace, nicconfigdaemon.Namespace),
		slog.String("image", opts.Image()),
		slog.Int("nodes", len(nodes)))

	if err = ensureNICDaemon(ctx, crClient, opts); err != nil {
		remove()
		return nil, wrapNICDaemonErr(ctx, err, "failed to bootstrap nic-configuration-daemon")
	}
	if err = recordNICDaemonCRDUIDs(ctx, crClient, createdCRDs); err != nil {
		remove()
		return nil, err
	}
	if err = admitNICDaemonPods(ctx, clientset, len(nodes)); err != nil {
		remove()
		return nil, err
	}
	if err = waitNICDaemonReady(ctx, clientset); err != nil {
		remove()
		return nil, err
	}
	waitNICDevices(ctx, nicDevices, nodes)
	if ctx.Err() != nil {
		remove()
		return nil, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "waiting for the nic-configuration-daemon to publish NicDevices")
	}

	return teardown, nil
}

// nicDaemonLogOnce guards the process-wide controller-runtime logger.
// nicconfigdaemon logs through it; without one controller-runtime prints a
// "log.SetLogger(...) was never called" warning with a stack trace.
var nicDaemonLogOnce sync.Once

func installNICDaemonLogger() {
	nicDaemonLogOnce.Do(func() {
		ctrllog.SetLogger(logr.FromSlogHandler(slog.Default().Handler()))
	})
}

// rejectNICDaemonNamespace refuses a run whose agent Job or result ConfigMap
// lives in the namespace the bootstrap creates, because teardown deletes that
// namespace and the result with it.
func rejectNICDaemonNamespace(agentNamespace, agentOutput string) error {
	outputNamespace, _, err := pod.ParseConfigMapURI(agentOutput)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "invalid ConfigMap output URI "+agentOutput, err)
	}
	if agentNamespace != nicconfigdaemon.Namespace && outputNamespace != nicconfigdaemon.Namespace {
		return nil
	}
	return errors.New(errors.ErrCodeInvalidRequest,
		"--bootstrap-nic-daemon creates and removes the namespace "+nicconfigdaemon.Namespace+
			"; run the agent and write its output in another namespace")
}

// admitNICDaemonPods sets nicDaemonPodSecurityLabels on the daemon's
// namespace and creates a ResourceQuota there for
// nicDaemonCriticalPriorityClasses, sized for the daemon's pods on nodes
// nodes. It runs after nicconfigdaemon.Ensure, which creates the namespace
// and replaces the labels of one that already exists, so neither can be set
// first. Pods the DaemonSet controller was refused before then are retried by
// it. The quota is removed with the namespace.
func admitNICDaemonPods(ctx context.Context, clientset k8sclient.Interface, nodes int) error {
	patch, err := json.Marshal(map[string]any{
		"metadata": map[string]any{"labels": nicDaemonPodSecurityLabels},
	})
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to encode the Pod Security labels", err)
	}
	if _, err = clientset.CoreV1().Namespaces().Patch(ctx, nicconfigdaemon.Namespace,
		types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return wrapNICDaemonErr(ctx, err, "failed to label namespace "+nicconfigdaemon.Namespace+" for privileged pods")
	}

	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: nicDaemonQuotaName, Namespace: nicconfigdaemon.Namespace},
		Spec: corev1.ResourceQuotaSpec{
			Hard: corev1.ResourceList{
				corev1.ResourcePods: *resource.NewQuantity(int64(nodes)*defaults.NICDaemonQuotaPodsPerNode, resource.DecimalSI),
			},
			ScopeSelector: &corev1.ScopeSelector{
				MatchExpressions: []corev1.ScopedResourceSelectorRequirement{{
					ScopeName: corev1.ResourceQuotaScopePriorityClass,
					Operator:  corev1.ScopeSelectorOpIn,
					Values:    nicDaemonCriticalPriorityClasses,
				}},
			},
		},
	}
	if _, err = clientset.CoreV1().ResourceQuotas(nicconfigdaemon.Namespace).Create(ctx, quota, metav1.CreateOptions{}); err != nil {
		return wrapNICDaemonErr(ctx, err, "failed to create ResourceQuota "+nicDaemonQuotaName+" in namespace "+nicconfigdaemon.Namespace)
	}
	return nil
}

// rejectOpenShift refuses the bootstrap on OpenShift, where the daemon's pods
// need a privileged SecurityContextConstraints grant this path does not make.
func rejectOpenShift(ctx context.Context, clientset k8sclient.Interface) error {
	groups, err := clientset.Discovery().ServerGroups()
	if err != nil {
		return wrapNICDaemonErr(ctx, err, "failed to list API groups for nic-configuration-daemon bootstrap")
	}
	for i := range groups.Groups {
		if groups.Groups[i].Name == openShiftConfigGroup {
			return errors.New(errors.ErrCodeInvalidRequest,
				"--bootstrap-nic-daemon is not supported on OpenShift; install the NVIDIA Network Operator, then use --discover-network alone")
		}
	}
	return nil
}

// existingNICDaemon returns the nic-configuration-daemon DaemonSet already in
// the cluster and whether there is one. A lookup that fails for any reason
// other than NotFound is an error: an unreadable namespace must not be
// mistaken for an absent daemon.
func existingNICDaemon(ctx context.Context, clientset k8sclient.Interface) (*appsv1.DaemonSet, bool, error) {
	for _, ns := range nicDaemonNamespaces {
		ds, err := clientset.AppsV1().DaemonSets(ns).Get(ctx, nicconfigdaemon.DaemonSetName, metav1.GetOptions{})
		switch {
		case err == nil:
			return ds, true, nil
		case apierrors.IsNotFound(err):
			continue
		default:
			return nil, false, wrapNICDaemonErr(ctx, err, "failed to check for an existing nic-configuration-daemon in namespace "+ns)
		}
	}
	return nil, false, nil
}

func logExistingNICDaemon(ds *appsv1.DaemonSet) {
	attrs := []any{
		slog.String(attrNamespace, ds.Namespace),
		slog.Int("ready", int(ds.Status.NumberReady)),
		slog.Int("desired", int(ds.Status.DesiredNumberScheduled)),
	}
	switch {
	case ds.Status.NumberReady == 0:
		slog.Warn("nic-configuration-daemon is installed but has no Ready pod - not bootstrapping; "+
			"network discovery will fail until the existing daemon is fixed or removed", attrs...)
	case ds.Namespace == nicconfigdaemon.Namespace:
		slog.Warn("using a nic-configuration-daemon left by an earlier bootstrap; it runs only on the nodes "+
			"that were Ready when it was installed and is not removed by this run - see the documentation to remove it", attrs...)
	default:
		slog.Info("nic-configuration-daemon already installed - not bootstrapping", attrs...)
	}
}

// rejectNICDaemonLeftovers fails when a fixed-name object the bootstrap would
// create exists without the DaemonSet. nicconfigdaemon.Ensure would overwrite
// it and nicconfigdaemon.Cleanup would delete it, and this run owns neither.
func rejectNICDaemonLeftovers(ctx context.Context, clientset k8sclient.Interface) error {
	lookups := []struct {
		what string
		get  func() error
	}{
		{"namespace " + nicconfigdaemon.Namespace, func() error {
			_, err := clientset.CoreV1().Namespaces().Get(ctx, nicconfigdaemon.Namespace, metav1.GetOptions{})
			return err
		}},
		{"ClusterRole " + nicconfigdaemon.ClusterRoleName, func() error {
			_, err := clientset.RbacV1().ClusterRoles().Get(ctx, nicconfigdaemon.ClusterRoleName, metav1.GetOptions{})
			return err
		}},
		{"ClusterRoleBinding " + nicconfigdaemon.ClusterRoleBindingName, func() error {
			_, err := clientset.RbacV1().ClusterRoleBindings().Get(ctx, nicconfigdaemon.ClusterRoleBindingName, metav1.GetOptions{})
			return err
		}},
	}
	var found []string
	for _, lookup := range lookups {
		err := lookup.get()
		switch {
		case err == nil:
			found = append(found, lookup.what)
		case apierrors.IsNotFound(err):
		default:
			return wrapNICDaemonErr(ctx, err, "failed to check for an existing "+lookup.what)
		}
	}
	if len(found) > 0 {
		return errors.NewWithContext(errors.ErrCodeConflict,
			"cannot bootstrap the nic-configuration-daemon: "+strings.Join(found, ", ")+
				" already exist without the daemon; remove them or install the daemon, then retry",
			map[string]any{"existing": found})
	}
	return nil
}

// rejectExistingNICDaemonObjects fails when the cluster already has an object
// of a kind in nicDaemonCRDNames. The daemon applies the spec of a NicDevice
// on its node and deletes the ones it does not observe, and a
// nic-configuration-operator writes the other kinds into the spec of every
// NicDevice they select, the bootstrap's included.
func rejectExistingNICDaemonObjects(ctx context.Context, c ctrlclient.Client, nicDevices dynamic.Interface) error {
	names, err := nicDaemonCRDNames()
	if err != nil {
		return err
	}
	for _, name := range names {
		var crd apiextv1.CustomResourceDefinition
		if getErr := c.Get(ctx, ctrlclient.ObjectKey{Name: name}, &crd); getErr != nil {
			if apierrors.IsNotFound(getErr) {
				continue
			}
			return wrapNICDaemonErr(ctx, getErr, "failed to check for an existing CRD "+name)
		}
		first, listErr := firstNICDaemonObject(ctx, nicDevices, &crd)
		if listErr != nil {
			return wrapNICDaemonErr(ctx, listErr, "failed to check for existing objects of CRD "+name)
		}
		if first == "" {
			continue
		}
		return errors.NewWithContext(errors.ErrCodeConflict,
			"cannot bootstrap the nic-configuration-daemon: objects of "+name+" already exist (for example "+first+
				") although no daemon was found in "+strings.Join(nicDaemonNamespaces, ", ")+
				". The daemon applies the spec of the NicDevices on its node and deletes the ones it does not observe, "+
				"and a nic-configuration-operator applies the other kinds to every NicDevice they select; "+
				"remove them, or run the daemon that owns them, then retry",
			map[string]any{"crd": name, "object": first})
	}
	return nil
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

// nicDaemonBootstrapAccess lists what the bootstrap issues itself: the
// get-then-create nicconfigdaemon.Ensure makes per object, the namespace
// patch and the ResourceQuota that admit the pods, the reads and watches the
// waits make, a delete for everything teardown removes (the namespace delete
// cascades the namespaced objects), the node patch that restores
// nicDaemonWaitLabel, and the list of each kind in crdNames that decides whether teardown may delete
// its CRD. Delete and the node patch are required even without cleanup,
// because a failed install is always rolled back.
//
// It cannot cover the apiserver's RBAC escalation checks: creating the
// ClusterRole needs the caller to hold every rule the role grants or the
// escalate verb, and creating the ClusterRoleBinding needs the same rules or
// the bind verb.
func nicDaemonBootstrapAccess(crdNames []string) []nicDaemonAccess {
	const (
		rbacGroup  = "rbac.authorization.k8s.io"
		crdGroup   = "apiextensions.k8s.io"
		appsGroup  = "apps"
		daemonSets = "daemonsets"
		create     = "create"
		list       = "list"
		watch      = "watch"
	)
	ns := nicconfigdaemon.Namespace
	checks := make([]nicDaemonAccess, 0, 25+len(crdNames))
	checks = append(checks,
		nicDaemonAccess{resource: "nodes", verb: list},
		nicDaemonAccess{resource: "nodes", verb: "patch"},
		nicDaemonAccess{resource: "namespaces", verb: "patch"},
		nicDaemonAccess{resource: "resourcequotas", verb: create, namespace: ns},
		nicDaemonAccess{group: appsGroup, resource: daemonSets, verb: list, namespace: ns},
		nicDaemonAccess{group: appsGroup, resource: daemonSets, verb: watch, namespace: ns},
		nicDaemonAccess{group: nicDeviceGVR.Group, resource: nicDeviceGVR.Resource, verb: watch},
	)
	for _, name := range crdNames {
		resource, group, _ := strings.Cut(name, ".")
		checks = append(checks, nicDaemonAccess{group: group, resource: resource, verb: list})
	}
	for _, verb := range []string{"get", create, "delete"} {
		checks = append(checks,
			nicDaemonAccess{resource: "namespaces", verb: verb},
			nicDaemonAccess{group: crdGroup, resource: "customresourcedefinitions", verb: verb},
			nicDaemonAccess{group: rbacGroup, resource: "clusterroles", verb: verb},
			nicDaemonAccess{group: rbacGroup, resource: "clusterrolebindings", verb: verb},
		)
	}
	for _, verb := range []string{"get", create} {
		checks = append(checks,
			nicDaemonAccess{resource: "serviceaccounts", verb: verb, namespace: ns},
			nicDaemonAccess{resource: "configmaps", verb: verb, namespace: ns},
			nicDaemonAccess{group: appsGroup, resource: daemonSets, verb: verb, namespace: ns},
		)
	}
	return checks
}

// checkNICDaemonBootstrapPermissions verifies, before anything is written,
// the permissions listed by nicDaemonBootstrapAccess.
func checkNICDaemonBootstrapPermissions(ctx context.Context, clientset k8sclient.Interface) error {
	crdNames, err := nicDaemonCRDNames()
	if err != nil {
		return err
	}
	checks := nicDaemonBootstrapAccess(crdNames)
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
			result, reviewErr := clientset.AuthorizationV1().SelfSubjectAccessReviews().Create(gctx, review, metav1.CreateOptions{})
			if reviewErr != nil {
				return wrapNICDaemonErr(ctx, reviewErr, "failed to check permission to "+check.String())
			}
			allowed[i] = result.Status.Allowed
			return nil
		})
	}
	if err = g.Wait(); err != nil {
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
			return nil, wrapNICDaemonErr(ctx, getErr, "failed to check for an existing CRD "+name)
		}
	}
	return missing, nil
}

// recordNICDaemonCRDUIDs stores the UID of each CRD the bootstrap created, so
// teardown deletes that object and not a same-named one created since.
func recordNICDaemonCRDUIDs(ctx context.Context, c ctrlclient.Client, created map[string]types.UID) error {
	for name := range created {
		var crd apiextv1.CustomResourceDefinition
		if err := c.Get(ctx, ctrlclient.ObjectKey{Name: name}, &crd); err != nil {
			return wrapNICDaemonErr(ctx, err, "failed to read the bootstrap-created CRD "+name)
		}
		created[name] = crd.UID
	}
	return nil
}

// withoutInjectedSelector returns config with only a NodeSelector the caller
// chose, because nicDaemonNodes words its error by whether one was given.
func withoutInjectedSelector(config *AgentConfig, injected bool) *AgentConfig {
	if !injected {
		return config
	}
	callers := *config
	callers.NodeSelector = nil
	return &callers
}

// nicDaemonNodes returns the nodes the daemon is restricted to: those the
// run's node selector matches, because a node without an NVIDIA NIC publishes
// no NicDevice and fails read-only discovery, and the selector is where the
// operator names the accelerated nodes. With no selector it is the nodes the
// GPU Operator labeled, whether or not the agent Job was auto-targeted to
// them. waitLabels is what teardown restores, see readySchedulableNodeNames.
func nicDaemonNodes(ctx context.Context, clientset k8sclient.Interface, selector map[string]string) (names []string, waitLabels map[string]*string, err error) {
	explicit := len(selector) > 0
	if !explicit {
		selector = map[string]string{defaults.GPUPresentNodeLabelKey: "true"}
	}
	labelSelector := labels.SelectorFromSet(selector).String()
	names, waitLabels, err = readySchedulableNodeNames(ctx, clientset, labelSelector)
	switch {
	case err != nil:
		return nil, nil, err
	case len(names) > 0:
		return names, waitLabels, nil
	case explicit:
		return nil, nil, errors.NewWithContext(errors.ErrCodeUnavailable,
			"no Ready, schedulable node matches the node selector "+labelSelector+
				", so there is nowhere to run the nic-configuration-daemon",
			map[string]any{"nodeSelector": labelSelector})
	default:
		return nil, nil, errors.New(errors.ErrCodeInvalidRequest,
			"--bootstrap-nic-daemon installs the daemon on the nodes --node-selector matches; none was given and no Ready, "+
				"schedulable node carries "+labelSelector+", so pass --node-selector matching the GPU nodes")
	}
}

// readySchedulableNodeNames leaves out NotReady and cordoned nodes: a
// DaemonSet pod pinned to one never becomes Ready and would hold the
// readiness wait to its timeout.
//
// waitLabels holds, for each returned node the daemon's start changes, the
// nicDaemonWaitLabel value it carried: nil for a node without the label. A
// node already at nicDaemonWaitLabelSet has no entry.
func readySchedulableNodeNames(ctx context.Context, clientset k8sclient.Interface, labelSelector string) (names []string, waitLabels map[string]*string, err error) {
	nodes, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: labelSelector})
	if err != nil {
		return nil, nil, wrapNICDaemonErr(ctx, err, "failed to list nodes for nic-configuration-daemon bootstrap")
	}
	waitLabels = make(map[string]*string)
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if node.Spec.Unschedulable || !nodeReady(node) {
			continue
		}
		names = append(names, node.Name)
		switch value, labeled := node.Labels[nicDaemonWaitLabel]; {
		case !labeled:
			waitLabels[node.Name] = nil
		case value != nicDaemonWaitLabelSet:
			waitLabels[node.Name] = &value
		}
	}
	sort.Strings(names)
	return names, waitLabels, nil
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
// configuration, so it tracks the pinned module's Network Operator release,
// and pins it to the digest recorded for that release.
func nicDaemonOptions(nodes []string) (nicconfigdaemon.Options, error) {
	cfg, err := launchKitDefaults()
	if err != nil {
		return nicconfigdaemon.Options{}, errors.Wrap(errors.ErrCodeInternal,
			"failed to load k8s-launch-kit default configuration", err)
	}
	version := cfg.NetworkOperator.ComponentVersion
	if version != defaults.NICDaemonImageVersion {
		return nicconfigdaemon.Options{}, errors.New(errors.ErrCodeInternal,
			"k8s-launch-kit defaults to nic-configuration-daemon "+version+" but the pinned image digest is for "+
				defaults.NICDaemonImageVersion)
	}
	return nicconfigdaemon.Options{
		Repository: cfg.NetworkOperator.Repository,
		Version:    version + "@" + defaults.NICDaemonImageDigest,
		NodeNames:  nodes,
	}, nil
}

// awaitCluster lists, then watches from the listed resourceVersion, until
// either reports the condition met or ctx ends. A list or watch the apiserver
// fails, and a watch it closes early, are retried from a fresh list: one 5xx
// must not end a wait that has minutes left. A denied or unauthenticated
// request is returned, because retrying cannot fix it.
func awaitCluster(
	ctx context.Context,
	list func(context.Context) (resourceVersion string, met bool, err error),
	startWatch func(ctx context.Context, resourceVersion string) (watch.Interface, error),
	onEvent func(watch.Event) bool,
) error {

	for {
		met, err := listThenWatch(ctx, list, startWatch, onEvent)
		switch {
		case err == nil && met:
			return nil
		case ctx.Err() != nil:
			return ctx.Err()
		case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
			return err
		case err != nil && !apierrors.IsResourceExpired(err) && !apierrors.IsGone(err):
			slog.Warn("retrying after a failed request to the apiserver", slog.String("error", err.Error()))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(defaults.NICDaemonWatchRetryDelay):
		}
	}
}

func listThenWatch(
	ctx context.Context,
	list func(context.Context) (resourceVersion string, met bool, err error),
	startWatch func(ctx context.Context, resourceVersion string) (watch.Interface, error),
	onEvent func(watch.Event) bool,
) (bool, error) {

	resourceVersion, met, err := list(ctx)
	if err != nil || met {
		return met, err
	}
	watcher, err := startWatch(ctx, resourceVersion)
	if err != nil {
		return false, err
	}
	defer watcher.Stop()
	return drainWatch(ctx, watcher, onEvent)
}

// drainWatch returns false with no error when the watch ends, whether the
// apiserver closed it or sent an error event, so the caller lists again. An
// error event that denies access is returned: listing again cannot fix it.
func drainWatch(ctx context.Context, watcher watch.Interface, onEvent func(watch.Event) bool) (bool, error) {
	for {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case event, open := <-watcher.ResultChan():
			if !open {
				return false, nil
			}
			if event.Type == watch.Error {
				if err := apierrors.FromObject(event.Object); apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
					return false, err
				}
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

// waitNICDaemonReady waits for every bootstrapped daemon pod to be Ready and
// fails at the timeout. It does not continue with the Ready ones:
// k8s-launch-kit's discovery would wait for the others again, inside the
// agent Job's own timeout.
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
	if ctx.Err() != nil || !stderrors.Is(err, context.DeadlineExceeded) {
		return wrapNICDaemonErr(ctx, err, "failed to watch nic-configuration-daemon rollout")
	}

	return errors.NewWithContext(errors.ErrCodeTimeout,
		"the nic-configuration-daemon did not become Ready on every selected node"+nicDaemonRolloutDiagnosis(ctx, clientset),
		map[string]any{attrNamespace: nicconfigdaemon.Namespace, "timeout": nicDaemonReadyTimeout.String()})
}

// nicDaemonRolloutDiagnosis describes a rollout that timed out: the
// DaemonSet's pod counts and the latest warning events in its namespace. It
// is best effort, and returns what it could read.
func nicDaemonRolloutDiagnosis(ctx context.Context, clientset k8sclient.Interface) string {
	ctx, cancel := context.WithTimeout(ctx, defaults.NICDaemonDiagnosisTimeout)
	defer cancel()

	var b strings.Builder
	ds, err := clientset.AppsV1().DaemonSets(nicconfigdaemon.Namespace).Get(ctx, nicconfigdaemon.DaemonSetName, metav1.GetOptions{})
	if err == nil {
		b.WriteString(": " + strconv.Itoa(int(ds.Status.NumberReady)) + " of " +
			strconv.Itoa(int(ds.Status.DesiredNumberScheduled)) + " pods Ready, " +
			strconv.Itoa(int(ds.Status.CurrentNumberScheduled)) + " created")
	}

	events, err := clientset.CoreV1().Events(nicconfigdaemon.Namespace).List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("type", corev1.EventTypeWarning).String(),
	})
	if err != nil {
		return b.String()
	}
	sort.SliceStable(events.Items, func(i, j int) bool {
		return eventTime(&events.Items[i]).After(eventTime(&events.Items[j]))
	})
	seen := make(map[string]struct{})
	var warnings []string
	for i := range events.Items {
		if events.Items[i].Type != corev1.EventTypeWarning {
			continue
		}
		warning := events.Items[i].Reason + ": " + events.Items[i].Message
		if _, dup := seen[warning]; dup {
			continue
		}
		seen[warning] = struct{}{}
		warnings = append(warnings, warning)
		if len(warnings) == defaults.NICDaemonFailureEventLimit {
			break
		}
	}
	if len(warnings) > 0 {
		b.WriteString("; latest warnings: " + strings.Join(warnings, " | "))
	}
	return b.String()
}

func eventTime(event *corev1.Event) time.Time {
	switch {
	case !event.LastTimestamp.IsZero():
		return event.LastTimestamp.Time
	case !event.EventTime.IsZero():
		return event.EventTime.Time
	default:
		return event.CreationTimestamp.Time
	}
}

// errNICDevicesSettled is the cancellation cause that ends waitNICDevices
// when it succeeds.
var errNICDevicesSettled = errors.New(errors.ErrCodeCanceled, "the published NicDevice objects settled")

// waitNICDevices waits until each daemon node has published a NicDevice and
// none has appeared or gone for nicDeviceSettleTime. The in-pod collector
// lists NicDevice objects once, and the daemon publishes a node's devices one
// at a time, so an agent deployed earlier could record part of the fabric. It
// lists in every namespace, as the collector does. A timeout is not an error:
// the collector decides what a node without a NicDevice means.
func waitNICDevices(ctx context.Context, nicDevices dynamic.Interface, nodes []string) {
	devices := nicDevices.Resource(nicDeviceGVR)
	nodeOf := make(map[types.UID]string)
	covered := func() bool {
		published := make(map[string]struct{}, len(nodeOf))
		for _, node := range nodeOf {
			published[node] = struct{}{}
		}
		for _, node := range nodes {
			if _, ok := published[node]; !ok {
				return false
			}
		}
		return true
	}
	record := func(obj *unstructured.Unstructured) {
		if node, _, _ := unstructured.NestedString(obj.Object, "status", "node"); node != "" {
			nodeOf[obj.GetUID()] = node
		} else {
			delete(nodeOf, obj.GetUID())
		}
	}

	timeoutCtx, cancel := context.WithTimeout(ctx, nicDeviceWaitTimeout)
	defer cancel()
	waitCtx, settle := context.WithCancelCause(timeoutCtx)
	defer settle(nil)

	var quiet *time.Timer
	stopQuiet := func() {
		if quiet != nil {
			quiet.Stop()
			quiet = nil
		}
	}
	defer stopQuiet()
	// Only a change to nodeOf restarts the timer, so neither a status update
	// of a known device nor a reopened watch can hold the wait open.
	updateQuiet := func(before map[types.UID]string) {
		if quiet != nil && maps.Equal(before, nodeOf) {
			return
		}
		stopQuiet()
		if covered() {
			quiet = time.AfterFunc(nicDeviceSettleTime, func() { settle(errNICDevicesSettled) })
		}
	}

	err := awaitCluster(waitCtx,
		func(ctx context.Context) (string, bool, error) {
			list, listErr := devices.List(ctx, metav1.ListOptions{})
			if listErr != nil {
				// Time spent unable to see the devices is not quiet time.
				stopQuiet()
				return "", false, listErr
			}
			before := maps.Clone(nodeOf)
			clear(nodeOf)
			for i := range list.Items {
				record(&list.Items[i])
			}
			updateQuiet(before)
			return list.GetResourceVersion(), false, nil
		},
		func(ctx context.Context, resourceVersion string) (watch.Interface, error) {
			return devices.Watch(ctx, metav1.ListOptions{ResourceVersion: resourceVersion})
		},
		func(event watch.Event) bool {
			obj, ok := event.Object.(*unstructured.Unstructured)
			if !ok {
				return false
			}
			before := maps.Clone(nodeOf)
			if event.Type == watch.Deleted {
				delete(nodeOf, obj.GetUID())
			} else {
				record(obj)
			}
			updateQuiet(before)
			return false
		},
	)
	if stderrors.Is(context.Cause(waitCtx), errNICDevicesSettled) {
		slog.Info("nic-configuration-daemon published NicDevice objects",
			slog.Int("nodes", len(nodes)), slog.Int("devices", len(nodeOf)))
		return
	}
	if ctx.Err() != nil {
		return
	}

	published := make(map[string]struct{}, len(nodeOf))
	for _, node := range nodeOf {
		published[node] = struct{}{}
	}
	var unpublished []string
	for _, node := range nodes {
		if _, ok := published[node]; !ok {
			unpublished = append(unpublished, node)
		}
	}
	if len(unpublished) == 0 {
		slog.Warn("the wait ended before the published NicDevice objects settled - network discovery may miss devices",
			slog.String("error", err.Error()),
			slog.Int("devices", len(nodeOf)))
		return
	}
	slog.Warn("not every node published a NicDevice - network discovery may fail or miss those nodes",
		slog.String("error", err.Error()),
		slog.Any("nodesWithoutNicDevice", unpublished))
}

// tearDownNICDaemon removes the bootstrapped daemon, restores waitLabels, and
// deletes the CRDs the bootstrap created. Each step has its
// own deadline, because nicconfigdaemon.WaitForNamespaceDeleted polls to its
// context's deadline and would otherwise leave none for the later steps. The
// label goes after the namespace, once no daemon pod is left to set it again.
func tearDownNICDaemon(
	c ctrlclient.Client,
	clientset k8sclient.Interface,
	nicDevices dynamic.Interface,
	createdCRDs map[string]types.UID,
	waitLabels map[string]*string,
) error {

	var errs []error

	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), defaults.K8sCleanupTimeout)
	if err := cleanupNICDaemon(cleanupCtx, c); err != nil {
		errs = append(errs, err)
	}
	cancelCleanup()

	waitCtx, cancelWait := context.WithTimeout(context.Background(), defaults.NICDaemonTeardownTimeout)
	if err := waitNICDaemonNamespaceDeleted(waitCtx, c, defaults.NICDaemonTeardownTimeout); err != nil {
		errs = append(errs, err)
	}
	cancelWait()

	labelCtx, cancelLabels := context.WithTimeout(context.Background(), nicDaemonLabelRemovalTimeout(len(waitLabels)))
	if err := restoreNICDaemonWaitLabel(labelCtx, clientset, waitLabels); err != nil {
		errs = append(errs, err)
	}
	cancelLabels()

	crdCtx, cancelCRDs := context.WithTimeout(context.Background(), defaults.K8sCleanupTimeout)
	defer cancelCRDs()
	for name, uid := range createdCRDs {
		if err := deleteNICDaemonCRD(crdCtx, c, nicDevices, name, uid); err != nil {
			errs = append(errs, err)
		}
	}

	if len(errs) > 0 {
		return errors.Wrap(errors.ErrCodeInternal, "failed to remove the bootstrapped nic-configuration-daemon", stderrors.Join(errs...))
	}
	return nil
}

// nicDaemonLabelRemovalTimeout grows with the node count, because the
// client's rate limiter spaces the patches.
func nicDaemonLabelRemovalTimeout(nodes int) time.Duration {
	return defaults.K8sCleanupTimeout + time.Duration(nodes)*defaults.NICDaemonNodePatchInterval
}

// restoreNICDaemonWaitLabel sets nicDaemonWaitLabel on each node back to the
// value in waitLabels, removing it where that is nil. A node that no longer
// exists is skipped. Every node is patched whatever happens to the others,
// and the error names each node that may still carry the daemon's value.
func restoreNICDaemonWaitLabel(ctx context.Context, clientset k8sclient.Interface, waitLabels map[string]*string) error {
	nodes := slices.Sorted(maps.Keys(waitLabels))
	errs := make([]error, len(nodes))
	var g errgroup.Group
	g.SetLimit(defaults.NICDaemonNodePatchConcurrency)
	for i, node := range nodes {
		g.Go(func() error {
			patch, err := json.Marshal(map[string]any{
				"metadata": map[string]any{"labels": map[string]any{nicDaemonWaitLabel: waitLabels[node]}},
			})
			if err != nil {
				errs[i] = errors.Wrap(errors.ErrCodeInternal, "failed to encode the label patch for node "+node, err)
				return nil
			}
			_, patchErr := clientset.CoreV1().Nodes().Patch(ctx, node, types.MergePatchType, patch, metav1.PatchOptions{})
			if patchErr != nil && !apierrors.IsNotFound(patchErr) {
				errs[i] = errors.Wrap(errors.ErrCodeInternal,
					"failed to restore the label "+nicDaemonWaitLabel+" on node "+node, patchErr)
			}
			return nil
		})
	}
	_ = g.Wait()
	return stderrors.Join(errs...)
}

// deleteNICDaemonCRD deletes a CRD the bootstrap created. It leaves the CRD,
// with a warning, when it is no longer the object the bootstrap created or
// when objects of its kind still exist: deleting a CRD deletes every object
// of that kind in the cluster, and those are not this run's.
func deleteNICDaemonCRD(ctx context.Context, c ctrlclient.Client, nicDevices dynamic.Interface, name string, uid types.UID) error {
	var crd apiextv1.CustomResourceDefinition
	if err := c.Get(ctx, ctrlclient.ObjectKey{Name: name}, &crd); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return errors.Wrap(errors.ErrCodeInternal, "failed to read CRD "+name, err)
	}
	if uid != "" && crd.UID != uid {
		slog.Warn("leaving a CRD that was replaced during the bootstrap", slog.String("crd", name))
		return nil
	}
	inUse, err := nicDaemonCRDInUse(ctx, nicDevices, &crd)
	if err != nil {
		return err
	}
	if inUse {
		slog.Warn("leaving a CRD the bootstrap created because objects of its kind exist", slog.String("crd", name))
		return nil
	}

	opts := &ctrlclient.DeleteOptions{}
	if crd.UID != "" {
		opts.Preconditions = &metav1.Preconditions{UID: &crd.UID}
	}
	if err = c.Delete(ctx, &crd, opts); err != nil && !apierrors.IsNotFound(err) {
		return errors.Wrap(errors.ErrCodeInternal, "failed to delete CRD "+name, err)
	}
	return nil
}

func nicDaemonCRDInUse(ctx context.Context, nicDevices dynamic.Interface, crd *apiextv1.CustomResourceDefinition) (bool, error) {
	first, err := firstNICDaemonObject(ctx, nicDevices, crd)
	if err != nil {
		return false, errors.Wrap(errors.ErrCodeInternal, "failed to list objects of CRD "+crd.Name, err)
	}
	return first != "", nil
}

// firstNICDaemonObject returns the namespace/name of one object of crd's
// first served version, or "" when there is none or the kind is not served.
// The list error is returned as is: each caller wraps it with its own code.
func firstNICDaemonObject(ctx context.Context, nicDevices dynamic.Interface, crd *apiextv1.CustomResourceDefinition) (string, error) {
	for _, version := range crd.Spec.Versions {
		if !version.Served {
			continue
		}
		gvr := schema.GroupVersionResource{Group: crd.Spec.Group, Version: version.Name, Resource: crd.Spec.Names.Plural}
		list, err := nicDevices.Resource(gvr).List(ctx, metav1.ListOptions{Limit: 1})
		switch {
		case apierrors.IsNotFound(err):
			return "", nil
		case err != nil:
			return "", err
		case len(list.Items) == 0:
			return "", nil
		}
		return list.Items[0].GetNamespace() + "/" + list.Items[0].GetName(), nil
	}
	return "", nil
}
