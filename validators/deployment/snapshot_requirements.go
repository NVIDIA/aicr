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
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"aicr.run/pkg/constraints"
	"aicr.run/pkg/errors"
	"aicr.run/validators"
	"aicr.run/validators/internal/allocmode"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
)

// snapshotComponent is the recipe componentRef for Snapshot
// (github.com/ai-dynamo/snapshot, GPU checkpoint/restore). It is not the
// `aicr snapshot` command, which captures cluster state.
const snapshotComponent = "snapshot"

// Names, labels and defaults of the Snapshot chart (v0.2.0), the documented
// prerequisites in its README, the node labels GPU Feature Discovery sets, and
// the admission probe.
const (
	snapshotDefaultNamespace = "snapshot"
	snapshotClaimName        = "snapshot-pvc"
	snapshotDefaultRuntime   = "containerd"

	snapshotComponentLabel    = "app.kubernetes.io/component"
	snapshotOperatorSuffix    = "-operator"
	snapshotOperatorComponent = "operator"
	snapshotAgentSuffix       = "-agent"
	snapshotAgentComponent    = "snapshot-agent"
	snapshotCheckpointVolume  = "checkpoints"

	snapshotKernelFloor      = ">= 5.13"
	snapshotKernelMajor      = 5
	snapshotKernelMinor      = 13
	snapshotGPUOperatorFloor = ">= v26.3.0"
	snapshotDriverMajorFloor = 580

	snapshotGPUPresentLabel        = "nvidia.com/gpu.present"
	snapshotDriverMajorLabel       = "nvidia.com/cuda.driver-version.major"
	snapshotLegacyDriverMajorLabel = "nvidia.com/cuda.driver.major"
	snapshotMIGConfigLabel         = "nvidia.com/mig.config"
	snapshotGPUProductLabel        = "nvidia.com/gpu.product"
	snapshotMIGDisabled            = "all-disabled"
	snapshotMIGResourcePrefix      = "nvidia.com/mig-"
	snapshotMIGCountSuffix         = ".count"
	snapshotHostnameLabel          = "kubernetes.io/hostname"
	snapshotNodeStateTaintPrefix   = "node.kubernetes.io/"

	snapshotPodSecurityLabel   = "pod-security.kubernetes.io/enforce"
	snapshotPrivilegedLevel    = "privileged"
	snapshotPodSecurityRefusal = "violates PodSecurity"
	snapshotFailedCreate       = "FailedCreate"
	snapshotProbePodPrefix     = "aicr-snapshot-admission-probe-"
	snapshotProbeImage         = "registry.k8s.io/pause:3.10"

	snapshotGPUNodesName = "gpu-nodes"
)

// snapshotAgentHostPaths are the host directories the agent mounts on every
// runtime, and snapshotRuntimeHostPaths the runtime socket and storage
// directories it mounts for each runtime the chart (v0.2.0) supports, keyed by
// the runtime name the kubelet reports. The probe mounts them too, because a
// policy can allow a privileged container and still refuse hostPath volumes.
var (
	snapshotAgentHostPaths = []string{
		"/proc",
		"/sys/fs/cgroup",
		"/var/lib/kubelet/pods",
		"/var/lib/kubelet/pod-resources",
		"/var/lib/kubelet/seccomp",
	}
	snapshotRuntimeHostPaths = map[string][]string{
		"containerd": {"/run/containerd", "/var/lib/containerd"},
		"cri-o":      {"/var/run/crio", "/var/lib/containers"},
	}
)

// snapshotRequirement is the outcome of one prerequisite. code is set when a
// read the outcome rests on failed, and empty when the cluster was read and
// does not meet the requirement. A failed read that only explains a failure,
// such as the agent DaemonSet's events, leaves it empty.
type snapshotRequirement struct {
	name   string
	ok     bool
	detail string
	code   errors.ErrorCode
}

// readErrorCode names the error code for a failed read of a prerequisite: a
// denied read is UNAUTHORIZED (the validator cannot see it, which is an RBAC
// problem, not a cluster fault), a timeout is TIMEOUT, an unavailable API
// server or a dropped connection is SERVICE_UNAVAILABLE (as in
// classifyCapabilityProbeError), anything else INTERNAL.
func readErrorCode(err error) errors.ErrorCode {
	switch {
	case apierrors.IsForbidden(err), apierrors.IsUnauthorized(err):
		return errors.ErrCodeUnauthorized
	case allocmode.IsK8sTimeoutErr(err):
		return errors.ErrCodeTimeout
	case apierrors.IsServiceUnavailable(err), utilnet.IsConnectionReset(err),
		utilnet.IsConnectionRefused(err), utilnet.IsHTTP2ConnectionLost(err):
		return errors.ErrCodeUnavailable
	default:
		return errors.ErrCodeInternal
	}
}

// snapshotCodeRank orders the codes of failed reads for the aggregate failure:
// a denied read names RBAC and wins, then a timeout, then an unavailable API
// server. Unranked codes, including INTERNAL, rank lowest.
var snapshotCodeRank = map[errors.ErrorCode]int{
	errors.ErrCodeUnavailable:  1,
	errors.ErrCodeTimeout:      2,
	errors.ErrCodeUnauthorized: 3,
}

// snapshotFailureCode is the code for the aggregate failure: the highest ranked
// code among the failed reads, otherwise INTERNAL.
func snapshotFailureCode(failed []snapshotRequirement) errors.ErrorCode {
	code := errors.ErrCodeInternal
	for _, r := range failed {
		if snapshotCodeRank[r.code] > snapshotCodeRank[code] {
			code = r.code
		}
	}
	return code
}

// checkSnapshotRequirements verifies that the cluster meets Snapshot's
// prerequisites and reports every failure in one run. It skips only when the
// recipe does not declare snapshot. The deployment phase runs after the
// install, so a missing operator, checkpoint claim or namespace is a failure.
func checkSnapshotRequirements(ctx *validators.Context) error {
	if !validators.RecipeDeclares(ctx, snapshotComponent) {
		return validators.SkipWithReason(validators.SkipReasonComponentNotInRecipe,
			snapshotComponent+" not declared in recipe, so its requirements are not checked")
	}

	var results []snapshotRequirement
	var gpuNodes []corev1.Node
	nodes, err := ctx.Clientset.CoreV1().Nodes().List(ctx.Ctx, metav1.ListOptions{
		LabelSelector: snapshotGPUPresentLabel + "=true",
	})
	nodesKnown := err == nil
	if nodesKnown {
		gpuNodes = nodes.Items
		results = append(results, snapshotGPUNodesRequirement(gpuNodes))
		if len(gpuNodes) > 0 {
			results = append(results,
				snapshotKernelRequirement(gpuNodes),
				snapshotRuntimeRequirement(gpuNodes),
				snapshotDriverRequirement(gpuNodes),
				snapshotMIGRequirement(gpuNodes),
			)
		}
	} else {
		results = append(results, snapshotRequirement{name: snapshotGPUNodesName, code: readErrorCode(err),
			detail: "could not list GPU nodes, so the node requirements (kernel, container-runtime, driver, mig) were not evaluated: " + err.Error()})
	}
	namespace := snapshotNamespace(ctx)
	results = append(results,
		snapshotGPUOperatorRequirement(ctx),
		snapshotStoreRequirement(ctx, namespace, gpuNodes, nodesKnown),
		snapshotNamespaceRequirement(ctx, namespace, gpuNodes),
	)

	var failed []snapshotRequirement
	var details []string
	for _, r := range results {
		status := "PASS"
		if !r.ok {
			status = "FAIL"
			failed = append(failed, r)
			details = append(details, r.name+": "+r.detail)
		}
		fmt.Printf("%s %s: %s\n", status, r.name, r.detail)
	}
	if len(failed) > 0 {
		return errors.New(snapshotFailureCode(failed),
			"snapshot requirements not met: "+strings.Join(details, "; "))
	}
	return nil
}

// snapshotNamespace returns the namespace the recipe installs snapshot into.
func snapshotNamespace(ctx *validators.Context) string {
	if ctx.ValidationInput != nil {
		for _, ref := range ctx.ValidationInput.ComponentRefs {
			if ref.Name == snapshotComponent && ref.Namespace != "" {
				return ref.Namespace
			}
		}
	}
	return snapshotDefaultNamespace
}

func snapshotGPUNodesRequirement(nodes []corev1.Node) snapshotRequirement {
	if len(nodes) == 0 {
		return snapshotRequirement{name: snapshotGPUNodesName, detail: "no node carries " + snapshotGPUPresentLabel +
			"=true, so the node requirements (kernel, container-runtime, driver, mig) were not evaluated; " +
			"Snapshot's agent runs only on GPU nodes"}
	}
	return snapshotRequirement{name: snapshotGPUNodesName, ok: true, detail: fmt.Sprintf("%d GPU node(s)", len(nodes))}
}

func snapshotKernelRequirement(nodes []corev1.Node) snapshotRequirement {
	var bad []string
	for _, n := range nodes {
		if kernel := n.Status.NodeInfo.KernelVersion; !snapshotKernelSupported(kernel) {
			bad = append(bad, fmt.Sprintf("%s runs %q", n.Name, kernel))
		}
	}
	if len(bad) > 0 {
		return snapshotRequirement{name: "kernel", detail: strings.Join(bad, ", ") + "; Snapshot needs " + snapshotKernelFloor}
	}
	return snapshotRequirement{name: "kernel", ok: true, detail: "every GPU node meets " + snapshotKernelFloor}
}

// snapshotRuntimeRequirement checks that every GPU node runs the same runtime,
// one Snapshot supports; the agent DaemonSet is configured for a single runtime.
func snapshotRuntimeRequirement(nodes []corev1.Node) snapshotRequirement {
	const name = "container-runtime"
	var bad []string
	byRuntime := map[string][]string{}
	for _, n := range nodes {
		rt := n.Status.NodeInfo.ContainerRuntimeVersion
		if !snapshotRuntimeSupported(rt) {
			bad = append(bad, fmt.Sprintf("%s runs %q", n.Name, rt))
			continue
		}
		runtimeName := snapshotRuntimeName(rt)
		byRuntime[runtimeName] = append(byRuntime[runtimeName], n.Name)
	}
	if len(bad) > 0 {
		return snapshotRequirement{name: name, detail: strings.Join(bad, ", ") + "; Snapshot needs containerd or CRI-O"}
	}
	runtimes := slices.Sorted(maps.Keys(byRuntime))
	if len(runtimes) > 1 {
		groups := make([]string, 0, len(runtimes))
		for _, rt := range runtimes {
			groups = append(groups, rt+" on "+strings.Join(byRuntime[rt], ", "))
		}
		return snapshotRequirement{name: name, detail: "the GPU nodes run more than one container runtime (" +
			strings.Join(groups, "; ") + "); Snapshot's agent is configured for one runtime (runtime.type)"}
	}
	return snapshotRequirement{name: name, ok: true, detail: "every GPU node runs " + strings.Join(runtimes, ", ")}
}

func snapshotDriverRequirement(nodes []corev1.Node) snapshotRequirement {
	var bad []string
	for _, n := range nodes {
		label := snapshotDriverMajorLabel
		raw, found := n.Labels[label]
		if !found {
			label = snapshotLegacyDriverMajorLabel
			raw, found = n.Labels[label]
		}
		major, err := strconv.Atoi(raw)
		switch {
		case !found:
			bad = append(bad, fmt.Sprintf("%s does not report %s", n.Name, snapshotDriverMajorLabel))
		case err != nil:
			bad = append(bad, fmt.Sprintf("%s reports a non-numeric %s: %q", n.Name, label, raw))
		case major < snapshotDriverMajorFloor:
			bad = append(bad, fmt.Sprintf("%s runs driver %d", n.Name, major))
		}
	}
	if len(bad) > 0 {
		return snapshotRequirement{name: "driver", detail: strings.Join(bad, ", ") +
			fmt.Sprintf("; Snapshot needs driver %d or newer", snapshotDriverMajorFloor)}
	}
	return snapshotRequirement{name: "driver", ok: true, detail: fmt.Sprintf("every GPU node reports driver %d or newer", snapshotDriverMajorFloor)}
}

func snapshotMIGRequirement(nodes []corev1.Node) snapshotRequirement {
	var bad []string
	for _, n := range nodes {
		if snapshotMIGEnabled(n.Labels) {
			bad = append(bad, n.Name)
		}
	}
	if len(bad) > 0 {
		return snapshotRequirement{name: "mig", detail: "MIG is enabled on " + strings.Join(bad, ", ") + "; Snapshot needs MIG disabled"}
	}
	return snapshotRequirement{name: "mig", ok: true, detail: "no GPU node has MIG enabled"}
}

func snapshotGPUOperatorRequirement(ctx *validators.Context) snapshotRequirement {
	version, pinnedImage, err := getGPUOperatorVersion(ctx.Ctx, ctx.Clientset)
	if err != nil {
		return snapshotRequirement{name: gpuOperatorComponent, detail: "could not detect the GPU Operator version: " + err.Error(), code: readErrorCode(err)}
	}
	// A digest is not a version, so the floor cannot be evaluated: fail closed.
	if version == "" {
		return snapshotRequirement{name: gpuOperatorComponent, detail: fmt.Sprintf(
			"could not read the GPU Operator version: image %s is pinned by digest only; reference it as repo:tag@sha256:<digest>, or set the Deployment's app.kubernetes.io/version label or nvidia.com/gpu-operator-version annotation to the deployed version (on an OLM install, OLM drops either when it rewrites the Deployment at an operator install or upgrade, so set it again after each)",
			pinnedImage)}
	}
	parsed, err := constraints.ParseConstraintExpression(snapshotGPUOperatorFloor)
	if err != nil {
		return snapshotRequirement{name: gpuOperatorComponent, detail: "invalid version floor " + snapshotGPUOperatorFloor + ": " + err.Error()}
	}
	ok, err := parsed.Evaluate(version)
	if err != nil {
		return snapshotRequirement{name: gpuOperatorComponent, detail: fmt.Sprintf("could not compare GPU Operator %s with %s: %v", version, snapshotGPUOperatorFloor, err)}
	}
	if !ok {
		return snapshotRequirement{name: gpuOperatorComponent, detail: fmt.Sprintf("GPU Operator %s; Snapshot needs %s", version, snapshotGPUOperatorFloor)}
	}
	return snapshotRequirement{name: gpuOperatorComponent, ok: true, detail: fmt.Sprintf("GPU Operator %s meets %s", version, snapshotGPUOperatorFloor)}
}

// snapshotChartObject reports whether an object carries the name suffix and the
// app.kubernetes.io/component label the Snapshot chart gives it. The name's
// prefix is the release's full name, which the deployer chooses.
func snapshotChartObject(meta *metav1.ObjectMeta, suffix, component string) bool {
	return strings.HasSuffix(meta.Name, suffix) && meta.Labels[snapshotComponentLabel] == component
}

// snapshotFindOperator returns the Snapshot operator Deployment in namespace;
// found is false when there is none.
func snapshotFindOperator(ctx *validators.Context, namespace string) (deploy *appsv1.Deployment, found bool, err error) {
	list, err := ctx.Clientset.AppsV1().Deployments(namespace).List(ctx.Ctx, metav1.ListOptions{})
	if err != nil {
		return nil, false, err
	}
	for i := range list.Items {
		if snapshotChartObject(&list.Items[i].ObjectMeta, snapshotOperatorSuffix, snapshotOperatorComponent) {
			return &list.Items[i], true, nil
		}
	}
	return nil, false, nil
}

// snapshotOperatorClaim returns the claim the operator mounts as its checkpoint
// volume, or the chart's default claim name when it names none.
func snapshotOperatorClaim(deploy *appsv1.Deployment) string {
	for _, v := range deploy.Spec.Template.Spec.Volumes {
		if v.Name == snapshotCheckpointVolume && v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName != "" {
			return v.PersistentVolumeClaim.ClaimName
		}
	}
	return snapshotClaimName
}

// snapshotSharedNodeProblem decides whether a ReadWriteOnce claim can serve both
// the agent on each GPU node and the operator Deployment. It can only with one
// GPU node that is the only node the operator's node selector and required node
// affinity match, and whose NoSchedule and NoExecute taints the operator
// tolerates. A cordoned, not Ready or otherwise node.kubernetes.io-tainted GPU
// node whose taint the operator does not tolerate is reported with its state,
// never a toleration to add: alone when nothing else blocks the exception,
// otherwise after the other reasons. Taints on other nodes are not
// considered, so a node the operator could match but not tolerate still fails
// the exception. It returns "" when the exception holds,
// otherwise the reason it does not or why it was not evaluated; code is set
// when the reason is a failed read.
func snapshotSharedNodeProblem(ctx *validators.Context, deploy *appsv1.Deployment, gpuNodes []corev1.Node, nodesKnown bool) (problem string, code errors.ErrorCode) {
	if !nodesKnown {
		return "the GPU nodes could not be listed, so whether the agent and the operator share a node is unknown", ""
	}
	if len(gpuNodes) == 0 {
		return "no node carries " + snapshotGPUPresentLabel + "=true, so whether the agent and the operator share one was not evaluated", ""
	}
	if len(gpuNodes) > 1 {
		return fmt.Sprintf("the cluster has %d GPU nodes, whose agents all mount it", len(gpuNodes)), ""
	}
	gpu := gpuNodes[0].Name
	// The hostname label need not equal the node name.
	gpuHost := gpuNodes[0].Labels[snapshotHostnameLabel]
	if gpuHost == "" {
		gpuHost = gpu
	}
	all, err := ctx.Clientset.CoreV1().Nodes().List(ctx.Ctx, metav1.ListOptions{})
	if err != nil {
		return "could not list the nodes to see where the snapshot operator can run: " + err.Error(), readErrorCode(err)
	}
	affinity := nodeaffinity.GetRequiredNodeAffinity(&corev1.Pod{Spec: deploy.Spec.Template.Spec})
	gpuMatches := false
	var others []string
	for i := range all.Items {
		match, err := affinity.Match(&all.Items[i])
		if err != nil {
			return "the snapshot operator's required node affinity could not be evaluated, so where it can run is unknown: " + err.Error(), ""
		}
		if !match {
			continue
		}
		if all.Items[i].Name == gpu {
			gpuMatches = true
		} else {
			others = append(others, all.Items[i].Name)
		}
	}
	// GPU pools are often tainted (GKE: nvidia.com/gpu=present:NoSchedule), and
	// the chart's operator tolerates nothing by default. Taints Kubernetes sets
	// for the node's state are reported as that state, never as a toleration
	// to add.
	var taints, state []string
	for _, t := range untoleratedTaints(snapshotNodeWithCordonTaint(&gpuNodes[0]), deploy.Spec.Template.Spec.Tolerations) {
		if !strings.HasPrefix(t.Key, snapshotNodeStateTaintPrefix) {
			taints = append(taints, t.ToString())
			continue
		}
		s := t.ToString()
		switch t.Key {
		case corev1.TaintNodeUnschedulable:
			s = "cordoned"
		case corev1.TaintNodeNotReady:
			s = "not Ready"
		case corev1.TaintNodeUnreachable:
			s = "unreachable"
		}
		if !slices.Contains(state, s) {
			state = append(state, s)
		}
	}
	pin := fmt.Sprintf("operator.nodeSelector %s=%s", snapshotHostnameLabel, gpuHost)
	if len(taints) > 0 {
		pin += ", and operator.tolerations covering " + strings.Join(taints, ", ")
	}
	advice := "pin it to the GPU node (" + pin + ") or use a ReadWriteMany claim"
	var placement string
	switch {
	case !gpuMatches && len(others) == 0:
		placement = "the snapshot operator's node selector and required node affinity match no node; " + advice
	case !gpuMatches:
		placement = fmt.Sprintf("the snapshot operator can run only on %s, not the GPU node (%s); %s", strings.Join(others, ", "), gpu, advice)
	case len(taints) > 0 && len(others) == 0:
		placement = fmt.Sprintf("the snapshot operator does not tolerate %s on the GPU node (%s), the only node its node selector and required node affinity match; %s", strings.Join(taints, ", "), gpu, advice)
	case len(taints) > 0:
		placement = fmt.Sprintf("the snapshot operator does not tolerate %s on the GPU node (%s), so it can run only on %s; %s", strings.Join(taints, ", "), gpu, strings.Join(others, ", "), advice)
	case len(others) > 0:
		placement = fmt.Sprintf("the snapshot operator can be scheduled on %d nodes, not only the GPU node (%s); %s", len(others)+1, gpu, advice)
	}
	switch {
	case len(state) == 0:
		return placement, ""
	case placement == "":
		return fmt.Sprintf("the GPU node (%s) is not schedulable now (%s), so the snapshot operator cannot run on it; rerun once it is", gpu, strings.Join(state, ", ")), ""
	}
	return fmt.Sprintf("%s; the GPU node is also not schedulable now (%s)", placement, strings.Join(state, ", ")), ""
}

// snapshotNodeWithCordonTaint returns node with the unschedulable taint
// Kubernetes sets on a cordoned node, in case it is not set yet.
func snapshotNodeWithCordonTaint(node *corev1.Node) *corev1.Node {
	if !node.Spec.Unschedulable || slices.ContainsFunc(node.Spec.Taints, func(t corev1.Taint) bool { return t.Key == corev1.TaintNodeUnschedulable }) {
		return node
	}
	n := node.DeepCopy()
	n.Spec.Taints = append(n.Spec.Taints, corev1.Taint{Key: corev1.TaintNodeUnschedulable, Effect: corev1.TaintEffectNoSchedule})
	return n
}

// snapshotStoreRequirement checks that the operator is installed and that the
// checkpoint claim it mounts exists, is bound, a filesystem claim, and
// ReadWriteMany (ReadWriteOnce only where snapshotSharedNodeProblem allows).
// The claim is read only once the operator is found, so a claim waiting for its
// first consumer is not judged before the operator exists. gpuNodes is
// meaningful only when nodesKnown is true.
func snapshotStoreRequirement(ctx *validators.Context, namespace string, gpuNodes []corev1.Node, nodesKnown bool) snapshotRequirement {
	name := "checkpoint-store"
	deploy, found, err := snapshotFindOperator(ctx, namespace)
	if err != nil {
		return snapshotRequirement{name: name, code: readErrorCode(err),
			detail: fmt.Sprintf("could not list the Deployments in %s, so the snapshot operator and the checkpoint claim it mounts are unknown: %v",
				namespace, err)}
	}
	if !found {
		return snapshotRequirement{name: name, detail: fmt.Sprintf(
			"no snapshot operator Deployment (*%s, %s=%s) in %s, so Snapshot is not installed there and its checkpoint claim was not read",
			snapshotOperatorSuffix, snapshotComponentLabel, snapshotOperatorComponent, namespace)}
	}
	claimName := snapshotOperatorClaim(deploy)
	claim, err := ctx.Clientset.CoreV1().PersistentVolumeClaims(namespace).Get(ctx.Ctx, claimName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return snapshotRequirement{name: name, detail: fmt.Sprintf(
			"claim %s/%s, which the snapshot operator mounts, does not exist", namespace, claimName)}
	}
	if err != nil {
		return snapshotRequirement{name: name, code: readErrorCode(err),
			detail: fmt.Sprintf("could not read claim %s/%s: %v", namespace, claimName, err)}
	}
	if claim.Status.Phase != corev1.ClaimBound {
		return snapshotRequirement{name: name, detail: fmt.Sprintf("claim %s/%s is %s; %s",
			namespace, claimName, claim.Status.Phase, snapshotUnboundAdvice(claim.Spec.AccessModes))}
	}
	// Snapshot mounts the claim as a filesystem.
	if claim.Spec.VolumeMode != nil && *claim.Spec.VolumeMode == corev1.PersistentVolumeBlock {
		return snapshotRequirement{name: name, detail: fmt.Sprintf(
			"claim %s/%s has volumeMode Block; Snapshot mounts the checkpoint claim as a filesystem", namespace, claimName)}
	}
	readWriteOnce := false
	for _, mode := range claim.Spec.AccessModes {
		if mode == corev1.ReadWriteMany {
			return snapshotRequirement{name: name, ok: true, detail: fmt.Sprintf("claim %s/%s is bound and ReadWriteMany", namespace, claimName)}
		}
		if mode == corev1.ReadWriteOnce {
			readWriteOnce = true
		}
	}
	// ReadOnlyMany and ReadWriteOncePod claims do not qualify for the exception.
	if readWriteOnce {
		problem, code := snapshotSharedNodeProblem(ctx, deploy, gpuNodes, nodesKnown)
		if problem == "" {
			return snapshotRequirement{name: name, ok: true, detail: fmt.Sprintf(
				"claim %s/%s is bound and ReadWriteOnce; accepted because the agent and the operator share the only GPU node", namespace, claimName)}
		}
		return snapshotRequirement{name: name, code: code, detail: fmt.Sprintf(
			"claim %s/%s is ReadWriteOnce, which works only when the agent and the operator share one node, and %s", namespace, claimName, problem)}
	}
	return snapshotRequirement{name: name, detail: fmt.Sprintf(
		"claim %s/%s is bound with access modes %v; Snapshot writes checkpoints to it, so it needs ReadWriteMany (ReadWriteOnce is accepted when the agent and the operator share the only GPU node)",
		namespace, claimName, claim.Spec.AccessModes)}
}

// snapshotUnboundAdvice words the advice for a claim that is not bound by the
// access modes it asks for.
func snapshotUnboundAdvice(modes []corev1.PersistentVolumeAccessMode) string {
	if slices.Contains(modes, corev1.ReadWriteMany) {
		return "it asks for ReadWriteMany and needs a storage class that supports it"
	}
	names := make([]string, 0, len(modes))
	for _, m := range modes {
		names = append(names, string(m))
	}
	if len(names) == 0 {
		return "it names no access mode; check its storage class"
	}
	return "check that its storage class can provision a " + strings.Join(names, ", ") + " volume"
}

// snapshotNamespaceRequirement checks that the namespace exists and admits the
// privileged node agent. The evidence is the agent's own pods: admission can
// weigh who creates a pod (OpenShift SCCs grant the requester's as well as the
// pod's), and the DaemonSet controller, not the validator, creates them. When
// the agent targets no node yet, a privileged label passes, and with no label
// the API server is asked to admit a privileged pod as a dry run, which shows
// admission for the validator's identity only.
func snapshotNamespaceRequirement(ctx *validators.Context, namespace string, gpuNodes []corev1.Node) snapshotRequirement {
	name := "privileged-namespace"
	ns, err := ctx.Clientset.CoreV1().Namespaces().Get(ctx.Ctx, namespace, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return snapshotRequirement{name: name, detail: "namespace " + namespace + " does not exist, so Snapshot is not installed there"}
	}
	if err != nil {
		return snapshotRequirement{name: name, code: readErrorCode(err),
			detail: fmt.Sprintf("could not read namespace %s: %v", namespace, err)}
	}
	level := ns.Labels[snapshotPodSecurityLabel]
	if level != "" && level != snapshotPrivilegedLevel {
		return snapshotRequirement{name: name, detail: fmt.Sprintf(
			"namespace %s enforces the %q Pod Security level; the node agent is privileged and needs %q", namespace, level, snapshotPrivilegedLevel)}
	}
	agent, found, err := snapshotFindAgent(ctx, namespace)
	if err != nil {
		return snapshotRequirement{name: name, code: readErrorCode(err),
			detail: fmt.Sprintf("could not read the snapshot agent DaemonSet in %s, so whether its pods were admitted is unknown: %v", namespace, err)}
	}
	if found && agent.Status.DesiredNumberScheduled > 0 {
		return snapshotAgentAdmission(ctx, name, namespace, level, agent)
	}
	if level == snapshotPrivilegedLevel {
		return snapshotRequirement{name: name, ok: true, detail: "namespace " + namespace + " enforces the privileged Pod Security level"}
	}
	// A policy may admit privileged pods for the agent's service account only.
	// Without an agent the probe uses the namespace default, because admission
	// refuses a pod that names an account that does not exist.
	serviceAccount := ""
	if found {
		serviceAccount = agent.Spec.Template.Spec.ServiceAccountName
	}
	return snapshotAdmitsPrivilegedPod(ctx, name, namespace, serviceAccount, snapshotProbeHostPaths(gpuNodes))
}

// snapshotFindAgent returns the Snapshot node agent DaemonSet in namespace;
// found is false when there is none.
func snapshotFindAgent(ctx *validators.Context, namespace string) (agent *appsv1.DaemonSet, found bool, err error) {
	sets, err := ctx.Clientset.AppsV1().DaemonSets(namespace).List(ctx.Ctx, metav1.ListOptions{})
	if err != nil {
		return nil, false, err
	}
	for i := range sets.Items {
		if snapshotChartObject(&sets.Items[i].ObjectMeta, snapshotAgentSuffix, snapshotAgentComponent) {
			return &sets.Items[i], true, nil
		}
	}
	return nil, false, nil
}

// snapshotAgentAdmission judges the namespace by the agent DaemonSet: a pod on
// every node it targets means admission admitted them. A DaemonSet controller
// whose pods are refused creates none and records a FailedCreate event, whose
// newest message says why; only a Pod Security refusal in a namespace with no
// enforce label gets the advice to label it.
func snapshotAgentAdmission(ctx *validators.Context, name, namespace, level string, agent *appsv1.DaemonSet) snapshotRequirement {
	want, have := agent.Status.DesiredNumberScheduled, agent.Status.CurrentNumberScheduled
	if have >= want {
		return snapshotRequirement{name: name, ok: true, detail: fmt.Sprintf(
			"the snapshot agent DaemonSet %s/%s has a pod on all %d node(s) it targets, so its pods were admitted", namespace, agent.Name, want)}
	}
	detail := fmt.Sprintf("the snapshot agent DaemonSet %s/%s has a pod on %d of the %d node(s) it targets", namespace, agent.Name, have, want)
	message, err := snapshotLastFailedCreate(ctx, namespace, agent)
	switch {
	case err != nil:
		detail += "; its events could not be read to say why: " + err.Error()
	case message == "":
		detail += "; no " + snapshotFailedCreate + " event says why"
	default:
		detail += "; the API server refused its pods: " + message
		if level == "" && strings.Contains(message, snapshotPodSecurityRefusal) {
			detail += fmt.Sprintf("; label the namespace %s=%s", snapshotPodSecurityLabel, snapshotPrivilegedLevel)
		}
	}
	return snapshotRequirement{name: name, detail: detail}
}

// snapshotLastFailedCreate returns the message of the newest FailedCreate event
// on the agent DaemonSet, or "" when there is none.
func snapshotLastFailedCreate(ctx *validators.Context, namespace string, agent *appsv1.DaemonSet) (string, error) {
	events, err := ctx.Clientset.CoreV1().Events(namespace).List(ctx.Ctx, metav1.ListOptions{
		FieldSelector: "involvedObject.name=" + agent.Name,
	})
	if err != nil {
		return "", err
	}
	var last *corev1.Event
	for i := range events.Items {
		e := &events.Items[i]
		if e.Reason != snapshotFailedCreate || e.InvolvedObject.Kind != "DaemonSet" || e.InvolvedObject.Name != agent.Name {
			continue
		}
		// A DaemonSet of the same name from an earlier install is another object.
		if agent.UID != "" && e.InvolvedObject.UID != "" && e.InvolvedObject.UID != agent.UID {
			continue
		}
		if last == nil || snapshotEventTime(e).After(snapshotEventTime(last)) {
			last = e
		}
	}
	if last == nil {
		return "", nil
	}
	return last.Message, nil
}

// snapshotEventTime is when an event last occurred, whichever field its
// recorder set.
func snapshotEventTime(e *corev1.Event) time.Time {
	switch {
	case !e.LastTimestamp.IsZero():
		return e.LastTimestamp.Time
	case !e.EventTime.IsZero():
		return e.EventTime.Time
	}
	return e.FirstTimestamp.Time
}

// snapshotProbeHostPaths returns the host directories the agent mounts on the
// GPU nodes: those of every runtime, plus those of each supported runtime the
// nodes report, or of containerd, the chart's default runtime, when none does.
func snapshotProbeHostPaths(gpuNodes []corev1.Node) []string {
	paths := slices.Clone(snapshotAgentHostPaths)
	seen := map[string]bool{}
	for _, n := range gpuNodes {
		rt := snapshotRuntimeName(n.Status.NodeInfo.ContainerRuntimeVersion)
		if runtimePaths, ok := snapshotRuntimeHostPaths[rt]; ok && !seen[rt] {
			seen[rt] = true
			paths = append(paths, runtimePaths...)
		}
	}
	if len(seen) == 0 {
		paths = append(paths, snapshotRuntimeHostPaths[snapshotDefaultRuntime]...)
	}
	return paths
}

// snapshotAdmitsPrivilegedPod asks the API server, as a server-side dry run,
// whether the namespace admits a privileged pod that mounts hostPaths.
func snapshotAdmitsPrivilegedPod(ctx *validators.Context, name, namespace, serviceAccount string, hostPaths []string) snapshotRequirement {
	privileged := true
	hostPathType := corev1.HostPathUnset
	volumes := make([]corev1.Volume, 0, len(hostPaths))
	for i, path := range hostPaths {
		volumes = append(volumes, corev1.Volume{
			Name:         fmt.Sprintf("host-%d", i),
			VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: path, Type: &hostPathType}},
		})
	}
	// The probe mirrors the agent's host access. Requests and limits keep a
	// ResourceQuota from refusing the dry run.
	probe := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: snapshotProbePodPrefix, Namespace: namespace},
		Spec: corev1.PodSpec{
			RestartPolicy:      corev1.RestartPolicyNever,
			ServiceAccountName: serviceAccount,
			HostPID:            true,
			HostIPC:            true,
			HostNetwork:        true,
			Volumes:            volumes,
			Containers: []corev1.Container{{
				Name:            "probe",
				Image:           snapshotProbeImage,
				SecurityContext: &corev1.SecurityContext{Privileged: &privileged},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("16Mi")},
					Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
				},
			}},
		},
	}
	if _, err := ctx.Clientset.CoreV1().Pods(namespace).Create(ctx.Ctx, probe, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}}); err != nil {
		switch {
		// Only a Pod Security refusal is fixed by the label. An exhausted
		// ResourceQuota or a LimitRange also answers Forbidden, and a webhook
		// or policy denial may carry any code.
		case apierrors.IsForbidden(err) && strings.Contains(err.Error(), snapshotPodSecurityRefusal):
			return snapshotRequirement{name: name, detail: fmt.Sprintf(
				"namespace %s has no %s label and Pod Security would not admit a privileged pod there (dry run): %v; the node agent is privileged, so label the namespace %s=%s",
				namespace, snapshotPodSecurityLabel, err, snapshotPodSecurityLabel, snapshotPrivilegedLevel)}
		case snapshotAdmissionRefused(err):
			return snapshotRequirement{name: name, detail: fmt.Sprintf(
				"namespace %s has no %s label and admission refused a privileged pod there (dry run) for a reason other than Pod Security, so the label would not fix it: %v",
				namespace, snapshotPodSecurityLabel, err)}
		}
		return snapshotRequirement{name: name, code: readErrorCode(err), detail: fmt.Sprintf(
			"namespace %s has no %s label and the privileged-pod admission dry run failed, so admission could not be evaluated: %v",
			namespace, snapshotPodSecurityLabel, err)}
	}
	return snapshotRequirement{name: name, ok: true, detail: "namespace " + namespace +
		" admits a privileged pod (server-side dry run sent by the validator; no snapshot agent pods to judge by)"}
}

// snapshotAdmissionRefused reports whether admission refused the dry run. A
// webhook denial carries the code the webhook set, 400 when it set none, and a
// ValidatingAdmissionPolicy's carries the reason its validation names, 422 by
// default, so those two are known by their message.
func snapshotAdmissionRefused(err error) bool {
	msg := err.Error()
	return apierrors.IsForbidden(err) ||
		(strings.Contains(msg, "admission webhook") && strings.Contains(msg, "denied the request")) ||
		(strings.Contains(msg, "ValidatingAdmissionPolicy") && strings.Contains(msg, "denied request"))
}

// snapshotKernelRelease picks major and minor off a kernel release; Azure Linux
// reports 6.6.78.1-1.azl3, which a three-part version parser rejects.
var snapshotKernelRelease = regexp.MustCompile(`^(\d+)\.(\d+)`)

// snapshotKernelSupported reports whether a node's kernel release meets
// snapshotKernelFloor. A release that does not parse does not.
func snapshotKernelSupported(kernel string) bool {
	m := snapshotKernelRelease.FindStringSubmatch(strings.TrimSpace(kernel))
	if m == nil {
		return false
	}
	major, errMajor := strconv.Atoi(m[1])
	minor, errMinor := strconv.Atoi(m[2])
	if errMajor != nil || errMinor != nil {
		return false
	}
	return major > snapshotKernelMajor || (major == snapshotKernelMajor && minor >= snapshotKernelMinor)
}

// snapshotRuntimeName returns the runtime name in a node's container runtime
// version as the kubelet reports it ("containerd" for "containerd://2.3.7"), or
// "" when it names none.
func snapshotRuntimeName(version string) string {
	name, _, found := strings.Cut(version, "://")
	if !found {
		return ""
	}
	return name
}

// snapshotRuntimeSupported reports whether a node's container runtime is one
// Snapshot drives.
func snapshotRuntimeSupported(version string) bool {
	_, ok := snapshotRuntimeHostPaths[snapshotRuntimeName(version)]
	return ok
}

// snapshotMIGEnabled reports clear evidence that MIG is on: a MIG config other
// than all-disabled, a GPU product naming a MIG slice, or a MIG profile resource
// with a positive count (the mixed strategy). A bare strategy label is not.
func snapshotMIGEnabled(labels map[string]string) bool {
	if cfg := labels[snapshotMIGConfigLabel]; cfg != "" && cfg != snapshotMIGDisabled {
		return true
	}
	if strings.Contains(labels[snapshotGPUProductLabel], "-MIG-") {
		return true
	}
	for key, value := range labels {
		if !strings.HasPrefix(key, snapshotMIGResourcePrefix) || !strings.HasSuffix(key, snapshotMIGCountSuffix) {
			continue
		}
		if count, err := strconv.Atoi(value); err == nil && count > 0 {
			return true
		}
	}
	return false
}
