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
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/validator/labels"
	validatorv1 "aicr.run/pkg/validator/v1"
	"aicr.run/validators"
	"aicr.run/validators/helper"
	"aicr.run/validators/internal/allocmode"
	"aicr.run/validators/internal/dynamoimage"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8slabels "k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
)

// Components and objects the check addresses. dynamoOperatorName is the
// Deployment the dynamo-platform release creates, and the DGD name is fixed
// because the namespace is per run.
const (
	snapshotComponentName    = "snapshot"
	snapshotDefaultNamespace = "snapshot"
	snapshotOperatorName     = "snapshot-operator"
	snapshotAgentName        = "snapshot-agent"
	dynamoOperatorName       = "dynamo-platform-dynamo-operator-controller-manager"
	dgdCRDName               = "dynamographdeployments.nvidia.com"
)

// The DynamoGraphDeployment the check creates.
const (
	dgdName            = "aicr-snapshot"
	dgdFrontend        = "Frontend"
	dgdWorker          = "VllmDecodeWorker"
	dgdMainContainer   = "main"
	dgdModel           = "Qwen/Qwen3-0.6B"
	dgdPrompt          = "What is the capital of France? Answer with the city name only."
	dgdExpectedAnswer  = "paris"
	dgdFrontendPort    = 8000
	dgdSharedMemory    = "2Gi"
	dgdGPUMemoryShare  = "0.3"
	dgdMaxModelLen     = "2048"
	dgdGroveAnnotation = "nvidia.com/enable-grove"
	keyType            = "type"
)

// Labels, annotations, reasons and condition names of the objects the check
// reads. The restore reasons are from Snapshot's api/podcontract (v0.2.0).
const (
	dgdNameLabel      = "nvidia.com/dynamo-graph-deployment-name"
	dgdComponentLabel = "nvidia.com/dynamo-component"
	snapshotJobLabel  = "nvidia.com/snapshot-job"

	snapshotRestoreFromAnnotation = "nvidia.com/restore-from"
	snapshotRestoredCondition     = "nvidia.com/Restored"
	snapshotRestoreFailedReason   = "RestoreFailed"
	snapshotRestoreIncompatReason = "RestoreIncompatible"
	snapshotRestorePartialReason  = "RestorePartiallySucceeded"

	checkpointDisabledMessage = "checkpoint functionality is disabled in the operator configuration"

	snapshotConditionTrue = "True"
	snapshotJobFailed     = "Failed"
	dgdReadyCondition     = "Ready"
	dgdStateFailed        = "failed"
)

// Waits, and limits on what the check quotes. A cold capture pulls the runtime
// image (about 10 GB), downloads the model and starts the engine. dgdWorkBudget
// is what is left of a 35 minute check after the cleanup reserve and teardown.
const (
	dgdCaptureTimeoutDefault  = 15 * time.Minute
	dgdRestoreTimeoutDefault  = 10 * time.Minute
	dgdAnswerTimeoutDefault   = 3 * time.Minute
	dgdTeardownTimeoutDefault = 3 * time.Minute
	dgdMinWorkBudget          = 10 * time.Minute
	dgdWorkBudget             = 30*time.Minute + 30*time.Second
	dgdFrontendExecTimeout    = 90 * time.Second

	snapshotLogTailLines = int64(20)
	noContainerState     = "no container state reported"
	truncateLimit        = 200
	unschedulableReason  = "Unschedulable"

	checkpointCaptureExitCode = 137
	restoreProxyUsedExitCode  = 112
	restoreProxyLostExitCode  = 113
)

// The waits are variables so tests can shorten them. dgdFailedGrace is how long
// a DGD may report state failed before the check believes it, because Dynamo's
// operator reports failed on any reconcile error and clears it on the next good
// one. askFrontend is replaced in tests, since a fake clientset has no exec, and
// signalContext too, since only a context from validators.LoadContext has a
// SIGTERM source apart from its deadline.
var (
	snapshotJobGVR = schema.GroupVersionResource{Group: apiGroupNVIDIA, Version: versionV1alpha1, Resource: "snapshotjobs"}

	dgdCaptureTimeout  = dgdCaptureTimeoutDefault
	dgdRestoreTimeout  = dgdRestoreTimeoutDefault
	dgdAnswerTimeout   = dgdAnswerTimeoutDefault
	dgdTeardownTimeout = dgdTeardownTimeoutDefault
	dgdPollInterval    = defaults.PodPollInterval
	dgdFailedGrace     = 30 * time.Second
	askFrontend        = execFrontendCompletion
	signalContext      = validators.SignalContext
)

// dgdTeardownOpTimeout bounds the teardown's DGD read and delete together,
// retries included: a quarter of cleanupTimeout, as the other checks bound the deletes they issue
// before the namespace cleanup. On SIGTERM they and the namespace cleanup then
// leave most of the termination grace's result-flush margin.
func dgdTeardownOpTimeout() time.Duration { return cleanupTimeout / 4 }

// frontendScript posts one chat completion to the frontend from inside its pod
// and prints the response body. python3 is in the Dynamo runtime image.
const frontendScript = `import json, sys, urllib.error, urllib.request
model, prompt, port = sys.argv[1], sys.argv[2], sys.argv[3]
body = json.dumps({"model": model, "messages": [{"role": "user", "content": prompt}],
                   "max_tokens": 64, "temperature": 0, "stream": False,
                   "chat_template_kwargs": {"enable_thinking": False}}).encode()
req = urllib.request.Request("http://127.0.0.1:%s/v1/chat/completions" % port, data=body,
                             headers={"Content-Type": "application/json"})
# The pod may set HTTP_PROXY without a loopback bypass; talk to the listener directly.
opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
try:
    print(opener.open(req, timeout=60).read().decode())
except urllib.error.HTTPError as exc:
    print("HTTP %d: %s" % (exc.code, exc.read().decode()[:300]))
    sys.exit(1)
`

// dgdRun carries the state of one run. runtimeClass is "" when the cluster has
// no nvidia RuntimeClass, checkpointName is what the DGD reported for the
// worker, and createAttempted is set just before the DGD Create is sent so a
// Create whose response was lost is still cleaned up. jobListErr is the error
// of the last SnapshotJob list, nil once one succeeds: while it is set a failed
// SnapshotJob cannot be seen, so the capture timeout names it.
type dgdRun struct {
	run             *gpuTestRun
	image           string
	runtimeClass    string
	checkpointName  string
	dgdSeen         bool // a DGD that has been read and is then gone failed
	createAttempted bool
	failedSince     time.Time // start of the current run of polls that saw state failed
	jobListErr      error
	jobListWarned   bool
}

// CheckDynamoSnapshotRestore proves that Snapshot works through Dynamo. It
// deploys a DynamoGraphDeployment whose worker has checkpointing on, and passes
// when Dynamo reports the worker's checkpoint ready, the worker pod is Ready with
// nvidia.com/Restored=True and restored from that checkpoint, the DGD is Ready,
// and the frontend answers a chat completion with the capital of France.
// startupPolicy WaitForCheckpoint keeps the serving worker from starting until
// the capture is done, so the worker that serves is a restored one.
//
// The worker runs Dynamo's own entrypoint (python3 -m dynamo.vllm) unwrapped,
// because the operator's restore admission accepts a worker container only when
// it runs python -m <module> directly. Grove is switched off for the DGD. The
// request goes from inside the frontend pod, so the validator needs no route to
// the pod network. The DGD is deleted and waited on before the namespace cleanup,
// because Dynamo's finalizer tears down the pods and the stored checkpoint.
//
// It skips unless the recipe declares both snapshot and dynamo-platform.
func CheckDynamoSnapshotRestore(ctx *validators.Context) error {
	if ctx.Clientset == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "kubernetes client is not available")
	}
	for _, component := range []string{snapshotComponentName, dynamoimage.PlatformComponent} {
		if !validators.RecipeDeclares(ctx, component) {
			return validators.SkipWithReason(validators.SkipReasonComponentNotInRecipe, fmt.Sprintf(
				"%s is not declared in the recipe: this check tests Snapshot through Dynamo, so it needs both snapshot and dynamo-platform", component))
		}
	}

	budget, err := dgdWorkBudgetFor(ctx.Ctx)
	if err != nil {
		return err
	}
	workCtx, cancelWork := ctx.Timeout(budget)
	defer cancelWork()
	work := *ctx
	work.Ctx = workCtx
	ctx = &work

	dynClient, err := getDynamicClient(ctx)
	if err != nil {
		return err
	}
	if err = verifyDynamoSnapshotInstalled(ctx, dynClient); err != nil {
		return err
	}

	mode, err := detectGPUAllocationMode(ctx.Ctx, ctx.Clientset, dynClient)
	if err != nil {
		return err
	}
	recordRawTextArtifact(ctx, "GPU allocation mode",
		"kubectl get nodes -o custom-columns=NAME:.metadata.name,GPU:.status.allocatable.nvidia\\.com/gpu",
		mode.Summary())
	policy := ctx.ValidationInput.GetGPUAllocationPolicy()
	validators.EmitExtraOrWarn(validators.GPUAllocationPolicyExtra(policy))
	if verifyErr := verifyGPUAllocationPolicy(policy, mode); verifyErr != nil {
		return verifyErr
	}
	if err = requireDevicePluginWorker(policy, mode); err != nil {
		return err
	}
	validators.EmitExtraOrWarn(validators.GPUAllocationResolvedExtra(false, false))

	tag, err := dynamoimage.RuntimeTag(ctx)
	if err != nil {
		return err
	}
	image := dynamoimage.RuntimeImage(dynamoimage.VLLMRuntime, tag)
	recordRawTextArtifact(ctx, "Dynamo runtime image", "",
		fmt.Sprintf("image: %s (the recipe's dynamo-platform version; AICR_VALIDATOR_IMAGE_REGISTRY applies)", image))
	nodes, placement, err := restoreCompatibleNodes(ctx, mode.DevicePluginNodes)
	if err != nil {
		return err
	}
	recordRawTextArtifact(ctx, "Graph nodes",
		"kubectl get nodes -o wide -L "+gfdGPUProductLabel+","+gfdDriverVersionLabel, placement)
	return runDynamoSnapshotTest(ctx, dynClient, nodes, image)
}

// gfdGPUProductLabel is the GPU model GPU Feature Discovery labels a node with.
const gfdGPUProductLabel = "nvidia.com/gpu.product"

// restoreTarget is what Snapshot (v0.2.0) requires to be equal on the capture
// node and the restore node, and refuses a restore over: the CPU architecture,
// the kernel, the GPU model and the driver. The worker sees one GPU on either
// node, so the GPU count matches by construction. An empty field is unknown.
// Snapshot also refuses an image of another digest and lower memory or CPU
// limits; the capture and restore pods share one spec, so only the digest can
// differ, on a node that holds an older pull of the runtime image's tag.
type restoreTarget struct {
	arch, kernel, gpuModel, driver string
}

// known reports whether every field is known. Nodes alike only in leaving a
// field unknown may still differ in it, so such a node is grouped alone.
func (t restoreTarget) known() bool {
	return t.arch != "" && t.kernel != "" && t.gpuModel != "" && t.driver != ""
}

func (t restoreTarget) String() string {
	known := func(s string) string {
		if s == "" {
			return "unknown"
		}
		return s
	}
	return fmt.Sprintf("GPU %s, driver %s, kernel %s, %s", known(t.gpuModel), known(t.driver), known(t.kernel), known(t.arch))
}

func restoreTargetOf(n *corev1.Node) restoreTarget {
	_, driver := nodeDriverVersion(n)
	return restoreTarget{
		arch:     n.Status.NodeInfo.Architecture,
		kernel:   n.Status.NodeInfo.KernelVersion,
		gpuModel: strings.TrimSpace(n.Labels[gfdGPUProductLabel]),
		driver:   driver,
	}
}

// nodeGroup is a set of device-plugin GPU nodes alike in what Snapshot compares,
// with the nvidia.com/gpu they have unallocated between them.
type nodeGroup struct {
	target restoreTarget
	nodes  []string
	free   int64
}

func (g *nodeGroup) String() string {
	return fmt.Sprintf("(%s): %s; %d unallocated %s", g.target, strings.Join(g.nodes, ", "), g.free, resourceNVIDIAGPU)
}

// restoreCompatibleNodes returns the GPU nodes the graph may run on, and the
// evidence text. It takes the device-plugin GPU nodes that match
// --node-selector and carry no NoSchedule or NoExecute taint the graph's
// tolerations miss, groups them by what Snapshot compares before a restore (a
// node with any of it unknown forms a group of its own), and picks the group
// with the most unallocated nvidia.com/gpu. The graph is
// confined to that group, so the capture and the restore land on alike nodes,
// Snapshot does not refuse the restore as incompatible on a mixed GPU pool, and
// the worker has a GPU to start on. A tie goes to the group with more nodes,
// then to the group of the first node by name. It fails before the graph is
// created when no node matches the selector, every matching node is tainted
// against the graph, or no group has a free GPU, since the worker would
// otherwise wait out the capture timeout unscheduled. In the last case it also
// names the nodes left out for a taint that have a free GPU, each with every
// taint --toleration would have to cover to make it usable.
func restoreCompatibleNodes(ctx *validators.Context, names []string) ([]string, string, error) {
	list, err := ctx.Clientset.CoreV1().Nodes().List(ctx.Ctx, metav1.ListOptions{})
	if err != nil {
		if k8serrors.IsForbidden(err) {
			return nil, "", errors.Wrap(errors.ErrCodeUnauthorized,
				"not permitted to list nodes (verb list, resource nodes): grant it to the validator", err)
		}
		return nil, "", classifyK8sReadError(err, "nodes")
	}
	byName := make(map[string]*corev1.Node, len(list.Items))
	for i := range list.Items {
		byName[list.Items[i].Name] = &list.Items[i]
	}
	selector := k8slabels.SelectorFromSet(ctx.NodeSelector)
	// The graph's pods get these tolerations (tolerate-all without --toleration).
	tolerations := podTolerations(ctx.Tolerations)
	var listed, unselected, untolerated []string
	var candidates, tainted []*corev1.Node
	taintOf := map[string]string{}
	for _, name := range names {
		n, ok := byName[name]
		if !ok {
			continue
		}
		listed = append(listed, name)
		if !selector.Matches(k8slabels.Set(n.Labels)) {
			unselected = append(unselected, name)
			continue
		}
		if taints := untoleratedTaints(n, tolerations); len(taints) > 0 {
			taint := strings.Join(taints, ", ")
			untolerated = append(untolerated, fmt.Sprintf("%s (%s)", name, taint))
			tainted = append(tainted, n)
			taintOf[name] = taint
			continue
		}
		candidates = append(candidates, n)
	}
	if len(listed) == 0 {
		return nil, "", errors.New(errors.ErrCodeUnavailable,
			"none of the device-plugin GPU nodes ("+strings.Join(names, ", ")+") is in the node list")
	}
	if len(candidates) == 0 && len(untolerated) == 0 {
		return nil, "", errors.New(errors.ErrCodeInternal, fmt.Sprintf(
			"none of the device-plugin GPU nodes (%s) matches --node-selector %s", strings.Join(listed, ", "), selector))
	}
	if len(candidates) == 0 {
		scope := "every device-plugin GPU node"
		if !selector.Empty() {
			scope += " that matches --node-selector " + selector.String()
		}
		return nil, "", errors.New(errors.ErrCodeInternal, fmt.Sprintf(
			"%s carries a NoSchedule or NoExecute taint --toleration does not cover, so the worker could not be scheduled: %s",
			scope, strings.Join(untolerated, ", ")))
	}

	free, err := unallocatedGPUs(ctx, slices.Concat(candidates, tainted))
	if err != nil {
		return nil, "", err
	}
	byTarget := map[restoreTarget]*nodeGroup{}
	var groups []*nodeGroup
	for _, n := range candidates {
		t := restoreTargetOf(n)
		g, seen := byTarget[t]
		if !seen {
			g = &nodeGroup{target: t}
			if t.known() {
				byTarget[t] = g
			}
			groups = append(groups, g)
		}
		g.nodes = append(g.nodes, n.Name)
		g.free += free[n.Name]
	}
	var best *nodeGroup
	for _, g := range groups {
		if g.free > 0 && (best == nil || g.free > best.free || (g.free == best.free && len(g.nodes) > len(best.nodes))) {
			best = g
		}
	}
	if best == nil {
		return nil, "", noFreeGPUError(selector, groups, tainted, taintOf, free)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "the graph runs on %d of %d device-plugin GPU node(s), alike in what Snapshot compares before a restore %s",
		len(best.nodes), len(names), best)
	for _, g := range groups {
		if g != best {
			fmt.Fprintf(&b, "\nleft out %s", g)
		}
	}
	if len(unselected) > 0 {
		fmt.Fprintf(&b, "\nleft out by --node-selector %s: %s", selector, strings.Join(unselected, ", "))
	}
	if len(untolerated) > 0 {
		fmt.Fprintf(&b, "\nleft out for a taint --toleration does not cover: %s", strings.Join(untolerated, ", "))
	}
	return best.nodes, b.String(), nil
}

// noFreeGPUError reports that no group of nodes the graph may run on has an
// unallocated GPU, and names the --node-selector that narrowed them, if any. It
// also names the nodes left out for a taint that have a free GPU, each with
// every taint --toleration would have to cover to make it usable.
func noFreeGPUError(selector k8slabels.Selector, groups []*nodeGroup, tainted []*corev1.Node, taintOf map[string]string, free map[string]int64) error {
	busy := make([]string, 0, len(groups))
	for _, g := range groups {
		busy = append(busy, g.String())
	}
	scope := "no device-plugin GPU node"
	if !selector.Empty() {
		scope += " that matches --node-selector " + selector.String()
	}
	msg := fmt.Sprintf(
		"%s has an unallocated %s for the Dynamo worker, which would wait for one until the capture timeout; free a GPU on one of these nodes: %s",
		scope, resourceNVIDIAGPU, strings.Join(busy, " | "))
	var usable []string
	for _, n := range tainted {
		if free[n.Name] > 0 {
			usable = append(usable, fmt.Sprintf("%s (%s; %d unallocated %s)", n.Name, taintOf[n.Name], free[n.Name], resourceNVIDIAGPU))
		}
	}
	if len(usable) > 0 {
		msg += "; or add a --toleration for every taint of one of these nodes, left out for them with a GPU free: " + strings.Join(usable, ", ")
	}
	return errors.New(errors.ErrCodeUnavailable, msg)
}

// untoleratedTaints returns the NoSchedule and NoExecute taints on node that no
// toleration covers, any of which keeps the scheduler from placing a pod there.
func untoleratedTaints(node *corev1.Node, tolerations []corev1.Toleration) []string {
	var untolerated []string
	for i := range node.Spec.Taints {
		taint := &node.Spec.Taints[i]
		if taint.Effect != corev1.TaintEffectNoSchedule && taint.Effect != corev1.TaintEffectNoExecute {
			continue
		}
		tolerated := slices.ContainsFunc(tolerations, func(t corev1.Toleration) bool {
			return t.ToleratesTaint(logr.Discard(), taint, false)
		})
		if !tolerated {
			untolerated = append(untolerated, taint.ToString())
		}
	}
	return untolerated
}

// unallocatedGPUs returns the nvidia.com/gpu each node has unallocated: its
// allocatable less the effective requests (helper.PodEffectiveRequests) of the
// pods bound to it that have not ended, which is how the scheduler counts it.
// An over-committed node reads 0.
func unallocatedGPUs(ctx *validators.Context, nodes []*corev1.Node) (map[string]int64, error) {
	listCtx, cancel := context.WithTimeout(ctx.Ctx, defaults.DiagnosticTimeout)
	defer cancel()
	// Fake clients and older API servers may ignore the field selector, so the
	// phase is checked below as well.
	pods, err := ctx.Clientset.CoreV1().Pods("").List(listCtx, metav1.ListOptions{
		FieldSelector: "status.phase!=" + string(corev1.PodSucceeded) + ",status.phase!=" + string(corev1.PodFailed),
	})
	if err != nil {
		if k8serrors.IsForbidden(err) {
			return nil, errors.Wrap(errors.ErrCodeUnauthorized,
				"not permitted to list pods in all namespaces (verb list, resource pods), which the check reads to find a free GPU: grant it to the validator", err)
		}
		return nil, classifyK8sReadError(err, "pods")
	}
	gpu := corev1.ResourceName(resourceNVIDIAGPU)
	free := make(map[string]int64, len(nodes))
	for _, n := range nodes {
		allocatable := n.Status.Allocatable[gpu]
		free[n.Name] = allocatable.Value()
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if _, ok := free[pod.Spec.NodeName]; !ok || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			continue
		}
		requested := helper.PodEffectiveRequests(pod)[gpu]
		free[pod.Spec.NodeName] -= requested.Value()
	}
	for name, n := range free {
		free[name] = max(n, 0)
	}
	return free, nil
}

// dgdWorkBudgetFor derives the work budget from the check's deadline: what is
// left after the DGD teardown and the namespace cleanup reserve. A deadline that
// leaves less than dgdMinWorkBudget fails before anything is created.
func dgdWorkBudgetFor(parent context.Context) (time.Duration, error) {
	budget, err := gpuCheckWorkBudget(parent, dgdWorkBudget)
	if err != nil {
		return 0, err
	}
	if _, ok := parent.Deadline(); !ok {
		return budget, nil
	}
	budget -= dgdTeardownTimeout
	if budget < dgdMinWorkBudget {
		return 0, errors.New(errors.ErrCodeTimeout, fmt.Sprintf(
			"check timeout too short for a cold Dynamo checkpoint and restore: %s of work time remain after the cleanup and teardown reserve but at least %s is needed — no test resources were created; raise the check's catalog timeout",
			budget.Round(time.Second), dgdMinWorkBudget))
	}
	return budget, nil
}

// requireDevicePluginWorker fails when the worker cannot be allocated through
// the device plugin: a recipe that pins DRA allocation, or a cluster without
// device-plugin GPUs.
func requireDevicePluginWorker(policy string, mode *allocmode.Mode) error {
	if policy == validatorv1.GPUAllocationPolicyDRAResourceClaim {
		return errors.New(errors.ErrCodeUnavailable,
			"the Dynamo worker of this check is allocated through the device plugin (nvidia.com/gpu), but the recipe's GPU allocation policy is "+policy)
	}
	if !mode.DevicePluginUsable || len(mode.DevicePluginNodes) == 0 {
		return errors.New(errors.ErrCodeUnavailable, fmt.Sprintf(
			"no device-plugin GPU node for the Dynamo worker: %s", mode.DevicePluginDetail))
	}
	return nil
}

// componentNamespace returns the namespace the recipe installs a component
// into, or def.
func componentNamespace(ctx *validators.Context, component, def string) string {
	if ctx.ValidationInput != nil {
		for _, ref := range ctx.ValidationInput.ComponentRefs {
			if ref.Name == component && ref.Namespace != "" {
				return ref.Namespace
			}
		}
	}
	return def
}

// verifyDynamoSnapshotInstalled requires Dynamo's operator, the DGD API and
// Snapshot's operator and node agent to be up before any GPU is requested, so a
// missing install reads as one.
func verifyDynamoSnapshotInstalled(ctx *validators.Context, dynClient dynamic.Interface) error {
	dynamoNS := componentNamespace(ctx, dynamoimage.PlatformComponent, namespaceDynamoSystem)
	if err := verifyDeploymentAvailable(ctx, dynamoNS, dynamoOperatorName); err != nil {
		return wrapWithCode(err, errors.ErrCodeUnavailable,
			fmt.Sprintf("Dynamo operator %s/%s is not available", dynamoNS, dynamoOperatorName))
	}
	if _, err := requireCRDEstablished(ctx.Ctx, dynClient, dgdCRDName); err != nil {
		return wrapWithCode(err, errors.ErrCodeUnavailable,
			"the DynamoGraphDeployment API is not served: is dynamo-platform installed?")
	}
	snapshotNS := componentNamespace(ctx, snapshotComponentName, snapshotDefaultNamespace)
	if err := verifyDeploymentAvailable(ctx, snapshotNS, snapshotOperatorName); err != nil {
		return wrapWithCode(err, errors.ErrCodeUnavailable,
			fmt.Sprintf("snapshot operator %s/%s is not available", snapshotNS, snapshotOperatorName))
	}
	if err := verifyDaemonSetReady(ctx, snapshotNS, snapshotAgentName); err != nil {
		return wrapWithCode(err, errors.ErrCodeUnavailable,
			fmt.Sprintf("snapshot node agent %s/%s is not ready", snapshotNS, snapshotAgentName))
	}
	return nil
}

// runDynamoSnapshotTest creates the per-run namespace and the DGD, follows the
// checkpoint and the restore through Dynamo, and asks the frontend. err is named
// so the deferred cleanup can fail an otherwise-passing check.
func runDynamoSnapshotTest(ctx *validators.Context, dynClient dynamic.Interface, nodes []string, image string) (err error) {
	run, runErr := newGPUTestRun()
	if runErr != nil {
		return runErr
	}
	r := &dgdRun{run: run, image: image}

	// Registered before the first Create: an ambiguously created DGD would
	// otherwise hold a GPU.
	defer func() { //nolint:contextcheck // cleanup runs on its own bounded context
		teardown := deleteDGDAndWait(ctx, dynClient, r)
		recordRawTextArtifact(ctx, "Delete DynamoGraphDeployment",
			fmt.Sprintf("kubectl get dynamographdeployment %s -n %s --ignore-not-found", dgdName, run.namespace), teardown)
		status, cleanupErr := cleanupGPUTestNamespace(ctx.Clientset, run)
		recordRawTextArtifact(ctx, "Cleanup test namespace", cleanupInspectEquivalent(run.namespace), status)
		if cleanupErr != nil && err == nil {
			err = cleanupErr
		}
	}()

	if err = createGPUTestNamespace(ctx.Ctx, ctx.Clientset, run); err != nil {
		return err
	}
	if r.runtimeClass, err = detectNvidiaRuntimeClass(ctx); err != nil {
		return err
	}

	start := time.Now()
	dgd, err := buildDGD(r, ctx.Tolerations, nodes, ctx.NodeSelector)
	if err != nil {
		return err
	}
	r.createAttempted = true
	if _, err = dynClient.Resource(dgdGVR).Namespace(run.namespace).Create(ctx.Ctx, dgd, metav1.CreateOptions{}); err != nil {
		if strings.Contains(err.Error(), checkpointDisabledMessage) {
			return errors.Wrap(errors.ErrCodeUnavailable,
				"the Dynamo operator has checkpointing disabled: set dynamo-operator.checkpoint.enabled to true on dynamo-platform (the dynamo-snapshot mixin does)", err)
		}
		return errors.Wrap(errors.ErrCodeInternal, "failed to create the DynamoGraphDeployment", err)
	}
	last, captureErr := waitForCheckpoint(ctx, dynClient, r)
	captureTook := time.Since(start).Round(time.Second)
	recordRawTextArtifact(ctx, "DynamoGraphDeployment after capture",
		fmt.Sprintf("kubectl get dynamographdeployment %s -n %s -o yaml", dgdName, run.namespace), describeDGD(last))
	if captureErr != nil {
		return captureErr
	}
	r.checkpointName = dgdCheckpoint(last).name
	recordRawTextArtifact(ctx, "Checkpoint",
		fmt.Sprintf("kubectl get podsnapshot %s -n %s", r.checkpointName, run.namespace),
		fmt.Sprintf("PodSnapshot: %s/%s\nCapture took: %s (image pull, model download, engine start and the checkpoint)", run.namespace, r.checkpointName, captureTook))

	restoreStart := time.Now()
	worker, restoreErr := waitForRestoredWorker(ctx, dynClient, r)
	restoreTook := time.Since(restoreStart).Round(time.Second)
	recordRawTextArtifact(ctx, "Restored worker",
		fmt.Sprintf("kubectl get pods -n %s -l %s=%s,%s=%s", run.namespace, dgdNameLabel, dgdName, dgdComponentLabel, dgdWorker),
		describeWorker(worker, r.checkpointName))
	if restoreErr != nil {
		return restoreErr
	}

	answer, askErr := waitForAnswer(ctx, r)
	if askErr != nil {
		return askErr
	}
	recordRawTextArtifact(ctx, "Frontend answer", "",
		fmt.Sprintf("prompt: %q\nanswer: %q\nrestore took: %s (checkpoint ready to graph Ready, including the worker's scale-up and scheduling)\nverdict: PASS", dgdPrompt, answer, restoreTook))
	return nil
}

// detectNvidiaRuntimeClass returns the nvidia RuntimeClass name when the cluster
// has it, else "". Only NotFound falls back to the default runtime; a denied or
// failed read is an error.
func detectNvidiaRuntimeClass(ctx *validators.Context) (string, error) {
	_, err := ctx.Clientset.NodeV1().RuntimeClasses().Get(ctx.Ctx, nvidiaRuntimeClassName, metav1.GetOptions{})
	switch {
	case err == nil:
		return nvidiaRuntimeClassName, nil
	case k8serrors.IsNotFound(err):
		return "", nil
	case k8serrors.IsForbidden(err):
		return "", errors.Wrap(errors.ErrCodeUnauthorized,
			"not permitted to get RuntimeClass "+nvidiaRuntimeClassName+" (verb get, resource runtimeclasses.node.k8s.io): grant it to the validator", err)
	default:
		return "", classifyK8sReadError(err, "RuntimeClass "+nvidiaRuntimeClassName)
	}
}

// podTolerations returns the pod tolerations: the context's when set, else
// tolerate-all, as the other GPU probes do.
func podTolerations(tolerations []corev1.Toleration) []corev1.Toleration {
	if tolerations != nil {
		return tolerations
	}
	return []corev1.Toleration{{Operator: corev1.TolerationOpExists}}
}

func runtimeClassPtr(name string) *string {
	if name == "" {
		return nil
	}
	return &name
}

// buildDGD returns the DynamoGraphDeployment: a frontend and one vLLM worker
// whose checkpoint Dynamo takes before the worker serves. Both are confined to
// nodes and to the context's node selector, when set: the frontend runs the
// worker's runtime image (about 10 GB), which a node outside the GPU nodes
// would pull cold.
func buildDGD(r *dgdRun, tolerations []corev1.Toleration, nodes []string, nodeSelector map[string]string) (*unstructured.Unstructured, error) {
	env := []corev1.EnvVar{
		{Name: "DYN_REQUEST_PLANE", Value: "tcp"},
		{Name: "DYN_EVENT_PLANE", Value: "zmq"},
	}
	frontend := corev1.PodSpec{
		NodeSelector:     nodeSelector,
		Tolerations:      podTolerations(tolerations),
		Affinity:         nodeNameAffinity(nodes),
		ImagePullSecrets: r.run.imagePullSecretRefs(),
		Containers: []corev1.Container{{
			Name:  dgdMainContainer,
			Image: r.image,
			Env: append([]corev1.EnvVar{
				{Name: "SERVED_MODEL_NAME", Value: dgdModel},
				{Name: "DYN_ROUTER_MODE", Value: "round-robin"},
			}, env...),
		}},
	}
	worker := corev1.PodSpec{
		RuntimeClassName: runtimeClassPtr(r.runtimeClass),
		NodeSelector:     nodeSelector,
		Tolerations:      podTolerations(tolerations),
		Affinity:         nodeNameAffinity(nodes),
		ImagePullSecrets: r.run.imagePullSecretRefs(),
		Containers: []corev1.Container{{
			Name:       dgdMainContainer,
			Image:      r.image,
			WorkingDir: "/workspace/examples/backends/vllm",
			// Dynamo's own entrypoint, unwrapped: restore admission accepts a
			// worker container only when it runs python -m <module> directly.
			Command: []string{gatewayTrafficInterpreter, "-m", "dynamo.vllm"},
			Args:    []string{"--model", dgdModel, "--gpu-memory-utilization", dgdGPUMemoryShare, "--max-model-len", dgdMaxModelLen},
			Env:     env,
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{
				corev1.ResourceName(resourceNVIDIAGPU): resource.MustParse("1"),
			}},
		}},
	}
	frontendMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&frontend)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to convert the frontend pod spec", err)
	}
	workerMap, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&worker)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to convert the worker pod spec", err)
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": dgdGVR.Group + "/" + dgdGVR.Version,
		"kind":       "DynamoGraphDeployment",
		keyMetadata: map[string]any{
			keyName:       dgdName,
			"namespace":   r.run.namespace,
			"labels":      map[string]any{labels.GPUTestRun: r.run.token},
			"annotations": map[string]any{dgdGroveAnnotation: "false"},
		},
		keySpec: map[string]any{
			"backendFramework": "vllm",
			"components": []any{
				map[string]any{
					keyName: dgdFrontend, keyType: "frontend", "replicas": int64(1),
					"podTemplate": map[string]any{keySpec: frontendMap},
				},
				map[string]any{
					keyName: dgdWorker, keyType: "worker", "replicas": int64(1),
					"sharedMemorySize": dgdSharedMemory,
					"experimental": map[string]any{"checkpoint": map[string]any{
						"enabled": true, "startupPolicy": "WaitForCheckpoint",
					}},
					"podTemplate": map[string]any{keySpec: workerMap},
				},
			},
		},
	}}, nil
}

// condition is one entry of a status.conditions list.
type condition struct {
	Status  string
	Reason  string
	Message string
}

// conditionsOf indexes obj's status.conditions by type.
func conditionsOf(obj *unstructured.Unstructured) map[string]condition {
	out := map[string]condition{}
	if obj == nil {
		return out
	}
	items, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		t, _ := m["type"].(string)
		out[t] = condition{Status: stringField(m, "status"), Reason: stringField(m, "reason"), Message: stringField(m, "message")}
	}
	return out
}

// sanitizeLine replaces every control character, line breaks included, with a
// space, so controller or pod text cannot forge a line of the output (CWE-117).
func sanitizeLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
}

// sanitizeLog is sanitizeLine for a multi-line log tail: line breaks and tabs
// stay, other control characters (terminal escapes among them) become spaces.
func sanitizeLog(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return ' '
		}
		return r
	}, s)
}

func stringField(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// checkpointStatus is what the DGD reports for the worker's checkpoint.
type checkpointStatus struct {
	name  string
	ready bool
}

// dgdCheckpoint reads status.checkpoints.<worker> of a DGD.
func dgdCheckpoint(obj *unstructured.Unstructured) checkpointStatus {
	if obj == nil {
		return checkpointStatus{}
	}
	m, found, _ := unstructured.NestedMap(obj.Object, "status", "checkpoints", dgdWorker)
	if !found {
		return checkpointStatus{}
	}
	ready, _ := m["ready"].(bool)
	return checkpointStatus{name: stringField(m, "checkpointName"), ready: ready}
}

// describeDGD renders the DGD's state, conditions and checkpoint for evidence.
func describeDGD(obj *unstructured.Unstructured) string {
	if obj == nil {
		return "the DynamoGraphDeployment was never read"
	}
	state, _, _ := unstructured.NestedString(obj.Object, "status", "state")
	var b strings.Builder
	fmt.Fprintf(&b, "Name: %s/%s\nState: %s\n", obj.GetNamespace(), obj.GetName(), sanitizeLine(valueOrUnknown(state)))
	if c, ok := conditionsOf(obj)[dgdReadyCondition]; ok {
		fmt.Fprintf(&b, "Ready: %s (%s) %s\n", sanitizeLine(c.Status), sanitizeLine(c.Reason), sanitizeLine(c.Message))
	}
	cp := dgdCheckpoint(obj)
	fmt.Fprintf(&b, "Checkpoint: %s ready=%t", sanitizeLine(valueOrUnknown(cp.name)), cp.ready)
	return b.String()
}

// getDGD reads the DGD, tolerating a read that could not land: it returns
// (nil, true, nil) for a DGD not visible yet or a transient failure (a timeout,
// throttling, a 500 or 503, or a lost connection, as during an apiserver
// restart).
func getDGD(c context.Context, dynClient dynamic.Interface, r *dgdRun) (obj *unstructured.Unstructured, retry bool, err error) {
	obj, getErr := dynClient.Resource(dgdGVR).Namespace(r.run.namespace).Get(c, dgdName, metav1.GetOptions{})
	switch {
	case getErr == nil:
		r.dgdSeen = true
		r.trackFailedState(obj)
		return obj, false, nil
	case k8serrors.IsNotFound(getErr):
		if r.dgdSeen {
			return nil, false, errors.Wrap(errors.ErrCodeNotFound,
				"the DynamoGraphDeployment disappeared after it was created: something deleted it", getErr)
		}
		return nil, true, nil
	case !isPermanentAPIError(getErr):
		return nil, true, nil
	case k8serrors.IsForbidden(getErr):
		return nil, false, errors.Wrap(errors.ErrCodeUnauthorized, fmt.Sprintf(
			"not permitted to get DynamoGraphDeployment %s in namespace %s: grant it to the validator", dgdName, r.run.namespace), getErr)
	default:
		return nil, false, classifyK8sReadError(getErr, "DynamoGraphDeployment "+dgdName)
	}
}

// dgdPods lists the pods of the DGD. A list that failed is an error, not an
// empty list: a poll that could not see the pods must not judge them.
func dgdPods(c context.Context, ctx *validators.Context, r *dgdRun) ([]corev1.Pod, error) {
	pods, err := ctx.Clientset.CoreV1().Pods(r.run.namespace).List(c, metav1.ListOptions{LabelSelector: dgdNameLabel + "=" + dgdName})
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to list the DynamoGraphDeployment pods", err)
	}
	return pods.Items, nil
}

// isCapturePod reports whether the pod is the one the operator runs to take the
// checkpoint.
func isCapturePod(pod *corev1.Pod) bool {
	_, ok := pod.Labels[snapshotJobLabel]
	return ok
}

// newestPod returns the newest pod of the component that is not the capture
// pod, or nil.
func newestPod(pods []corev1.Pod, component string) *corev1.Pod {
	var newest *corev1.Pod
	for i := range pods {
		pod := &pods[i]
		if pod.Labels[dgdComponentLabel] != component || isCapturePod(pod) {
			continue
		}
		if newest == nil || pod.CreationTimestamp.After(newest.CreationTimestamp.Time) {
			newest = pod
		}
	}
	return newest
}

// workerPod returns the pod that serves the worker component: the newest worker
// pod that is not the capture pod.
func workerPod(pods []corev1.Pod) *corev1.Pod {
	return newestPod(pods, dgdWorker)
}

// frontendPod returns a Ready frontend pod, or nil.
func frontendPod(pods []corev1.Pod) *corev1.Pod {
	for i := range pods {
		if pods[i].Labels[dgdComponentLabel] == dgdFrontend && podIsReady(&pods[i]) {
			return &pods[i]
		}
	}
	return nil
}

// checkpointKilledCapturePod reports whether the capture pod ended the way a
// successful checkpoint ends it: Snapshot terminates the checkpointed process, so
// the container exits 137 with reason Error before Dynamo reports the checkpoint
// ready. Another exit code, or an OOM kill, is the engine failing.
func checkpointKilledCapturePod(pod *corev1.Pod) bool {
	for _, cs := range pod.Status.ContainerStatuses {
		if t := cs.State.Terminated; t != nil && t.ExitCode == checkpointCaptureExitCode && t.Reason == "Error" {
			return true
		}
	}
	return false
}

// terminatedSummary lists the containers whose state is terminated, as
// "<name> exited <code> (<reason>): <message>", or "" when none is.
func terminatedSummary(pod *corev1.Pod, last bool) string {
	var parts []string
	for _, cs := range pod.Status.ContainerStatuses {
		state := cs.State.Terminated
		if last {
			state = cs.LastTerminationState.Terminated
		}
		if state == nil {
			continue
		}
		part := fmt.Sprintf("%s exited %d (%s)", cs.Name, state.ExitCode, sanitizeLine(state.Reason))
		if state.Message != "" {
			part += ": " + sanitizeLine(state.Message)
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "; ")
}

// trackFailedState times an unbroken stretch of the DGD's state failed, restarting
// after any other state, and reports whether it has lasted dgdFailedGrace. It runs
// on every DGD read, so a recovery seen by one wait is not charged to the next.
func (r *dgdRun) trackFailedState(dgd *unstructured.Unstructured) bool {
	if state, _, _ := unstructured.NestedString(dgd.Object, "status", "state"); state != dgdStateFailed {
		r.failedSince = time.Time{}
		return false
	}
	if r.failedSince.IsZero() {
		r.failedSince = time.Now()
	}
	return time.Since(r.failedSince) >= dgdFailedGrace
}

// forbiddenListError returns an ErrCodeUnauthorized error naming the resource
// when a list failed as Forbidden, else nil: a denied list must be reported as
// the permission it lacks, not retried until a timeout hides it.
func forbiddenListError(err error, resource, namespace string) error {
	if !k8serrors.IsForbidden(err) {
		return nil
	}
	return errors.Wrap(errors.ErrCodeUnauthorized, fmt.Sprintf(
		"not permitted to list %s in namespace %s: grant it to the validator", resource, namespace), err)
}

// dgdFailureOfPods returns why the graph cannot reach the state the check waits
// for, or "" while it may still: a DGD that stays failed, a failed checkpoint
// SnapshotJob, or a pod that cannot start or has failed. A capture pod the
// checkpoint ended is not a failure, and once the checkpoint is ready the capture
// pod is ignored. An unscheduled pod is left to the wait's own timeout. The error
// is set when the check lacks the permission to look. It judges the pod list the
// caller took, so a wait judges its verdict and the failure scan from one
// snapshot; podsListed is false when that list failed for a reason other than a
// denial.
func dgdFailureOfPods(c context.Context, ctx *validators.Context, dynClient dynamic.Interface, r *dgdRun, dgd *unstructured.Unstructured, checkpointReady bool, pods []corev1.Pod, podsListed bool) (string, error) {
	if r.trackFailedState(dgd) {
		return fmt.Sprintf("the DynamoGraphDeployment stayed failed for %s: %s", dgdFailedGrace, describeDGD(dgd)), nil
	}
	jobs, err := dynClient.Resource(snapshotJobGVR).Namespace(r.run.namespace).List(c, metav1.ListOptions{LabelSelector: dgdNameLabel + "=" + dgdName})
	if denied := forbiddenListError(err, "snapshotjobs."+apiGroupNVIDIA, r.run.namespace); denied != nil {
		return "", denied
	}
	switch {
	case err == nil:
		r.jobListErr = nil
		for i := range jobs.Items {
			if f, ok := conditionsOf(&jobs.Items[i])[snapshotJobFailed]; ok && f.Status == snapshotConditionTrue {
				return fmt.Sprintf("Dynamo's checkpoint SnapshotJob %s failed (%s): %s", jobs.Items[i].GetName(), sanitizeLine(f.Reason), sanitizeLine(f.Message)), nil
			}
		}
	case c.Err() == nil: // a list cut off by the end of the wait says nothing about the list
		r.jobListErr = err
		if !r.jobListWarned {
			r.jobListWarned = true
			slog.Warn("could not list the checkpoint SnapshotJobs; judging the graph without them until a list succeeds", "error", err)
		}
	}
	if !podsListed {
		return "", nil
	}
	// A pod that a newer pod of its component has replaced (an evicted pod stays
	// Failed next to its replacement) says nothing about the graph: the verdict is
	// about the newest worker and the newest frontend.
	current := map[string]string{}
	for _, component := range []string{dgdWorker, dgdFrontend} {
		if pod := newestPod(pods, component); pod != nil {
			current[component] = pod.Name
		}
	}
	for _, pod := range pods {
		if isCapturePod(&pod) && checkpointReady {
			continue
		}
		if newest, ok := current[pod.Labels[dgdComponentLabel]]; ok && !isCapturePod(&pod) && pod.Name != newest {
			continue
		}
		if reason := podStuckReason(&pod); reason != "" && !strings.HasPrefix(reason, unschedulableReason) {
			detail := ""
			if last := terminatedSummary(&pod, true); last != "" {
				detail += "; last exit: " + last
			}
			if strings.Contains(reason, waitingReasonCrashLoopBackOff) {
				detail += "\nlogs: " + podLogs(c, ctx, &pod, true)
			}
			return fmt.Sprintf("pod %s stuck: %s%s", pod.Name, sanitizeLine(reason), detail), nil
		}
		if pod.Status.Phase == corev1.PodFailed && (!isCapturePod(&pod) || !checkpointKilledCapturePod(&pod)) {
			return fmt.Sprintf("pod %s failed: %s\nlogs: %s", pod.Name, podContainerStateSummary(&pod), podLogs(c, ctx, &pod, false)), nil
		}
	}
	return "", nil
}

// waitForCheckpoint polls the DGD until Dynamo reports the worker's checkpoint
// ready, or the capture timeout elapses. It returns the last DGD read.
func waitForCheckpoint(ctx *validators.Context, dynClient dynamic.Interface, r *dgdRun) (*unstructured.Unstructured, error) {
	waitCtx, cancel := context.WithTimeout(ctx.Ctx, dgdCaptureTimeout)
	defer cancel()

	var last *unstructured.Unstructured
	err := wait.PollUntilContextCancel(waitCtx, dgdPollInterval, true, func(c context.Context) (bool, error) {
		obj, retry, getErr := getDGD(c, dynClient, r)
		if getErr != nil {
			return false, getErr
		}
		if retry {
			return false, nil
		}
		last = obj
		if cp := dgdCheckpoint(obj); cp.ready && cp.name != "" {
			return true, nil
		}
		pods, listErr := dgdPods(c, ctx, r)
		if denied := forbiddenListError(listErr, "pods", r.run.namespace); denied != nil {
			return false, denied
		}
		failure, failErr := dgdFailureOfPods(c, ctx, dynClient, r, obj, false, pods, listErr == nil)
		if failErr != nil {
			return false, failErr
		}
		if failure != "" {
			return false, errors.New(errors.ErrCodeInternal, "the Dynamo checkpoint did not complete: "+failure)
		}
		return false, nil
	})
	if err == nil {
		return last, nil
	}
	if ctx.Ctx.Err() != nil {
		return last, errors.WrapCtxErr(ctx.Ctx.Err(), errors.ErrCodeTimeout, "waiting for the Dynamo checkpoint canceled")
	}
	if waitCtx.Err() != nil {
		jobs := ""
		if r.jobListErr != nil {
			jobs = "; the checkpoint SnapshotJobs could not be listed, so a failed one would not show: " + sanitizeLine(r.jobListErr.Error())
		}
		return last, errors.New(errors.ErrCodeTimeout, fmt.Sprintf(
			"Dynamo did not report the worker's checkpoint ready in %s (the capture pulls %s, downloads %s and starts the engine); the DGD was: %s%s%s",
			dgdCaptureTimeout, dynamoimage.VLLMRuntime, dgdModel, strings.ReplaceAll(describeDGD(last), "\n", "; "), jobs, podsSummary(ctx, r)))
	}
	return last, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed waiting for the Dynamo checkpoint")
}

// waitForRestoredWorker polls until the DGD is Ready and the worker pod is Ready,
// restored (nvidia.com/Restored=True) and restored from the checkpoint the DGD
// reported. It returns the last worker pod seen.
func waitForRestoredWorker(ctx *validators.Context, dynClient dynamic.Interface, r *dgdRun) (*corev1.Pod, error) {
	waitCtx, cancel := context.WithTimeout(ctx.Ctx, dgdRestoreTimeout)
	defer cancel()

	var lastPod *corev1.Pod
	var lastDGD *unstructured.Unstructured
	err := wait.PollUntilContextCancel(waitCtx, dgdPollInterval, true, func(c context.Context) (bool, error) {
		obj, retry, getErr := getDGD(c, dynClient, r)
		if getErr != nil {
			return false, getErr
		}
		if retry {
			return false, nil
		}
		lastDGD = obj
		pods, listErr := dgdPods(c, ctx, r)
		if denied := forbiddenListError(listErr, "pods", r.run.namespace); denied != nil {
			return false, denied // a denied list never recovers: name the permission now
		}
		if listErr != nil {
			return false, nil // this poll could not see the pods; judge the next one
		}
		// The verdict uses the worker of THIS poll; lastPod is kept for the evidence
		// only, so a worker that vanished since an earlier poll cannot be what a
		// Ready graph is credited to.
		pod := workerPod(pods)
		if pod != nil {
			lastPod = pod
			if failure := snapshotRestoreFailure(pod); failure != "" {
				return false, errors.New(errors.ErrCodeInternal, fmt.Sprintf(
					"the Dynamo worker %s did not restore from checkpoint %s: %s", pod.Name, r.checkpointName, failure))
			}
		}
		// The same list gives the verdict's worker and the failure scan, so a worker
		// deleted between two lists cannot pass one and escape the other.
		failure, failErr := dgdFailureOfPods(c, ctx, dynClient, r, obj, true, pods, true)
		if failErr != nil {
			return false, failErr
		}
		if failure != "" {
			return false, errors.New(errors.ErrCodeInternal, "the Dynamo graph did not come up from the checkpoint: "+failure)
		}
		return restoredWorkerReady(pod, r.checkpointName) && dgdIsReady(obj), nil
	})
	if err == nil {
		return lastPod, nil
	}
	if ctx.Ctx.Err() != nil {
		return lastPod, errors.WrapCtxErr(ctx.Ctx.Err(), errors.ErrCodeTimeout, "waiting for the Dynamo restore canceled")
	}
	if waitCtx.Err() != nil {
		return lastPod, errors.New(errors.ErrCodeTimeout, fmt.Sprintf(
			"the Dynamo graph was not Ready with a restored worker in %s: worker: %s; %s%s",
			dgdRestoreTimeout, describeWorker(lastPod, r.checkpointName), strings.ReplaceAll(describeDGD(lastDGD), "\n", "; "), podsSummary(ctx, r)))
	}
	return lastPod, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed waiting for the Dynamo restore")
}

// dgdIsReady reports whether the DGD's Ready condition is True.
func dgdIsReady(obj *unstructured.Unstructured) bool {
	c, ok := conditionsOf(obj)[dgdReadyCondition]
	return ok && c.Status == snapshotConditionTrue
}

// restoredWorkerReady reports whether the worker pod is Ready, restored, and
// restored from the named checkpoint.
func restoredWorkerReady(pod *corev1.Pod, checkpointName string) bool {
	if pod == nil || !podIsReady(pod) || pod.Annotations[snapshotRestoreFromAnnotation] != checkpointName {
		return false
	}
	for _, cond := range pod.Status.Conditions {
		if string(cond.Type) == snapshotRestoredCondition {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

// snapshotRestoreFailure returns why the restore cannot succeed, or "" while it
// may still: a failed Restored condition or a worker pod that has ended.
func snapshotRestoreFailure(pod *corev1.Pod) string {
	for _, cond := range pod.Status.Conditions {
		if string(cond.Type) != snapshotRestoredCondition || cond.Status == corev1.ConditionTrue {
			continue
		}
		switch cond.Reason {
		case snapshotRestoreFailedReason, snapshotRestoreIncompatReason, snapshotRestorePartialReason:
			return fmt.Sprintf("%s: %s", sanitizeLine(cond.Reason), sanitizeLine(cond.Message))
		}
	}
	if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
		return fmt.Sprintf("the worker pod ended (%s); a restored pod's container ends when the restored process does, and the restore proxy exits %d when the pod's one restore was already used and %d when it lost the restored process", podContainerStateSummary(pod), restoreProxyUsedExitCode, restoreProxyLostExitCode)
	}
	return ""
}

// describeWorker summarizes how far the worker pod got.
func describeWorker(pod *corev1.Pod, checkpointName string) string {
	if pod == nil {
		return "no worker pod was created"
	}
	restoredFrom := pod.Annotations[snapshotRestoreFromAnnotation]
	msg := fmt.Sprintf("Name: %s/%s\nNode: %s\nPhase: %s, ready=%t\nrestore-from: %q (the checkpoint is %q)",
		pod.Namespace, pod.Name, valueOrUnknown(pod.Spec.NodeName), sanitizeLine(string(pod.Status.Phase)), podIsReady(pod), restoredFrom, checkpointName)
	for _, cond := range pod.Status.Conditions {
		if string(cond.Type) == snapshotRestoredCondition {
			msg += fmt.Sprintf("\nRestored: %s (%s) %s", sanitizeLine(string(cond.Status)), sanitizeLine(cond.Reason), sanitizeLine(cond.Message))
		}
	}
	if waiting := podWaitingStatus(pod); waiting != valueNone {
		msg += "\nwaiting: " + sanitizeLine(waiting)
	}
	return msg
}

// podsSummary lists the DGD's pods for a timeout message.
func podsSummary(ctx *validators.Context, r *dgdRun) string {
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx.Ctx), defaults.K8sCleanupTimeout)
	defer cancel()
	var b strings.Builder
	pods, listErr := dgdPods(c, ctx, r)
	if listErr != nil {
		return "\n  (could not list the pods: " + sanitizeLine(listErr.Error()) + ")"
	}
	for _, pod := range pods {
		role := pod.Labels[dgdComponentLabel]
		if isCapturePod(&pod) {
			role += " (capture)"
		}
		fmt.Fprintf(&b, "\n  pod %s [%s]: phase=%s, %s", pod.Name, role, sanitizeLine(string(pod.Status.Phase)), sanitizeLine(podWaitingStatus(&pod)))
		for _, cond := range pod.Status.Conditions {
			if cond.Type == corev1.PodScheduled && cond.Status == corev1.ConditionFalse {
				fmt.Fprintf(&b, "; not scheduled: %s", sanitizeLine(cond.Message))
			}
		}
	}
	if b.Len() == 0 {
		return "\n  no pods were created"
	}
	return "\npods:" + b.String()
}

// podContainerStateSummary describes the pod's terminated containers.
func podContainerStateSummary(pod *corev1.Pod) string {
	if summary := terminatedSummary(pod, false); summary != "" {
		return summary
	}
	return noContainerState
}

// podLogs returns the tail of the pod's main container logs (those of the
// previous container when previous is set, for a pod in CrashLoopBackOff), or the
// read error, for a failure message.
func podLogs(c context.Context, ctx *validators.Context, pod *corev1.Pod, previous bool) string {
	tail := snapshotLogTailLines
	raw, err := ctx.Clientset.CoreV1().Pods(pod.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
		Container: dgdMainContainer, TailLines: &tail, Previous: previous,
	}).DoRaw(c)
	if err != nil {
		return fmt.Sprintf("(could not read logs: %s)", sanitizeLine(err.Error()))
	}
	return sanitizeLog(strings.TrimSpace(string(raw)))
}

// waitForAnswer asks the frontend for a chat completion until it answers with
// the expected content or the answer timeout elapses. The frontend can answer
// "model not found" for a moment after the graph is Ready, so it retries.
func waitForAnswer(ctx *validators.Context, r *dgdRun) (string, error) {
	waitCtx, cancel := context.WithTimeout(ctx.Ctx, dgdAnswerTimeout)
	defer cancel()

	var lastProblem string
	var answer string
	err := wait.PollUntilContextCancel(waitCtx, dgdPollInterval, true, func(c context.Context) (bool, error) {
		pods, listErr := dgdPods(c, ctx, r)
		if denied := forbiddenListError(listErr, "pods", r.run.namespace); denied != nil {
			return false, denied
		}
		if listErr != nil {
			lastProblem = "could not list the graph's pods: " + listErr.Error()
			return false, nil
		}
		frontend := frontendPod(pods)
		if frontend == nil {
			lastProblem = "no Ready frontend pod"
			return false, nil
		}
		body, askErr := askFrontend(c, ctx, r, frontend)
		if k8serrors.IsForbidden(askErr) {
			return false, errors.Wrap(errors.ErrCodeUnauthorized, fmt.Sprintf(
				"not permitted to exec into frontend pod %s in namespace %s (verb create, resource pods/exec): grant it to the validator",
				frontend.Name, r.run.namespace), askErr)
		}
		if askErr != nil {
			lastProblem = askErr.Error()
			return false, nil
		}
		content, parseErr := completionContent(body)
		if parseErr != nil {
			lastProblem = parseErr.Error()
			return false, nil
		}
		if normalizeAnswer(content) != dgdExpectedAnswer {
			return false, errors.New(errors.ErrCodeInternal, fmt.Sprintf(
				"the restored Dynamo graph answered %q to %q, want %q", truncate(content), dgdPrompt, dgdExpectedAnswer))
		}
		answer = strings.TrimSpace(content)
		return true, nil
	})
	if err == nil {
		return answer, nil
	}
	if ctx.Ctx.Err() != nil {
		return "", errors.WrapCtxErr(ctx.Ctx.Err(), errors.ErrCodeTimeout, "waiting for the frontend's answer canceled")
	}
	if waitCtx.Err() != nil {
		return "", errors.New(errors.ErrCodeTimeout, fmt.Sprintf(
			"the frontend gave no answer in %s (last problem: %s)", dgdAnswerTimeout, sanitizeLine(lastProblem)))
	}
	return "", errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed waiting for the frontend's answer")
}

// normalizeAnswer lowercases a one-word answer and drops the whitespace,
// punctuation and markdown emphasis a model puts around it, so "Paris.", " **Paris** "
// and "paris" are the same answer while "Paris is not the capital" is not.
func normalizeAnswer(s string) string {
	return strings.ToLower(strings.Trim(s, " \t\r\n.!*_`\"'"))
}

// completionContent returns choices[0].message.content of a chat completion.
func completionContent(body string) (string, error) {
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(body)), &resp); err != nil {
		return "", errors.Wrap(errors.ErrCodeInternal, "the frontend's response is not a chat completion: "+truncate(body), err)
	}
	if len(resp.Choices) == 0 || strings.TrimSpace(resp.Choices[0].Message.Content) == "" {
		return "", errors.New(errors.ErrCodeInternal, "the frontend's chat completion has no content: "+truncate(body))
	}
	return resp.Choices[0].Message.Content, nil
}

// truncate quotes pod text in a message: control characters become spaces
// (sanitizeLine), so the text cannot forge an output line, and it is cut at
// truncateLimit.
func truncate(s string) string {
	s = strings.TrimSpace(sanitizeLine(s))
	if len(s) <= truncateLimit {
		return s
	}
	return s[:truncateLimit] + "..."
}

// execFrontendCompletion posts the chat completion from inside the frontend pod
// and returns the response body.
func execFrontendCompletion(c context.Context, ctx *validators.Context, r *dgdRun, frontend *corev1.Pod) (string, error) {
	execCtx, cancel := context.WithTimeout(c, dgdFrontendExecTimeout)
	defer cancel()
	res, err := execPodCommand(execCtx, ctx, r.run.namespace, frontend.Name,
		[]string{gatewayTrafficInterpreter, "-c", frontendScript, dgdModel, dgdPrompt, fmt.Sprint(dgdFrontendPort)},
		podExecOptions{PreferredContainerName: dgdMainContainer})
	return frontendResponse(res, err)
}

// frontendResponse returns the body of the frontend request run by
// execFrontendCompletion, or why there is none.
func frontendResponse(res podExecResult, err error) (string, error) {
	if err != nil {
		msg := "could not ask the frontend"
		if out := truncate(res.Stdout + res.Stderr); out != "" {
			msg += ": " + out
		}
		return "", errors.Wrap(errors.ErrCodeInternal, msg, err)
	}
	if res.ExitCode != 0 {
		// A process that flushed a completion and then failed is not a clean answer.
		return "", errors.New(errors.ErrCodeInternal, fmt.Sprintf(
			"the frontend request exited with status %d: %s", res.ExitCode, truncate(res.Stdout+" "+res.Stderr)))
	}
	if strings.TrimSpace(res.Stdout) == "" {
		return "", errors.New(errors.ErrCodeInternal, "the frontend returned nothing (is python3 missing from the image, or the frontend not listening?): "+truncate(res.Stderr))
	}
	return res.Stdout, nil
}

// retryTransientAPI calls op until it returns nil, NotFound or a permanent API
// error, or c ends, and returns op's last error. A throttled, timed-out, 500 or
// 503 call, or a lost connection, is retried every dgdPollInterval.
func retryTransientAPI(c context.Context, op func(context.Context) error) error {
	var last error
	_ = wait.PollUntilContextCancel(c, dgdPollInterval, true, func(c context.Context) (bool, error) {
		last = op(c)
		return last == nil || k8serrors.IsNotFound(last) || isPermanentAPIError(last), nil
	})
	return last
}

// deleteDGDAndWait deletes the DGD this run created and waits for Dynamo to remove
// it and its pods, which frees the GPU. It returns the text recorded as evidence;
// the namespace cleanup that follows removes whatever is left. It deletes only if
// the run attempted a Create, and only a DGD with the run's ownership label, by
// UID. A read or delete that fails transiently is retried within
// dgdTeardownOpTimeout, so one failed call does not skip the wait for the pods.
func deleteDGDAndWait(ctx *validators.Context, dynClient dynamic.Interface, r *dgdRun) string {
	if r.run.nsForeign || r.run.nsNeverCreated || !r.createAttempted {
		return "this run created no DynamoGraphDeployment: nothing to delete"
	}
	// SIGTERM is read from the signal source, not from the work context: a deadline
	// that passed earlier leaves that context's error as DeadlineExceeded for good,
	// so a later SIGTERM could not be seen there.
	terminated := signalContext(ctx.Ctx)
	res := dynClient.Resource(dgdGVR).Namespace(r.run.namespace)

	// The ownership read and the delete must be issued even when the check was
	// canceled, so they run under a bounded context that neither the deadline nor
	// SIGTERM cancels. Only the passive wait for the pods stops on SIGTERM.
	opCtx, cancelOp := context.WithTimeout(context.WithoutCancel(ctx.Ctx), dgdTeardownOpTimeout())
	defer cancelOp()
	var existing *unstructured.Unstructured
	getErr := retryTransientAPI(opCtx, func(c context.Context) error {
		var err error
		existing, err = res.Get(c, dgdName, metav1.GetOptions{})
		return err
	})
	deleted := false // the DGD is gone or its delete was issued, so only the pods remain
	absent := false  // the DGD was already gone when the teardown began
	switch {
	case k8serrors.IsNotFound(getErr):
		deleted, absent = true, true
	case getErr != nil:
		return fmt.Sprintf("could not read the DynamoGraphDeployment (%v); the namespace cleanup removes it", getErr)
	case existing.GetLabels()[labels.GPUTestRun] != r.run.token:
		return "a DynamoGraphDeployment named " + dgdName + " exists without this run's ownership label: left untouched"
	}
	if !deleted {
		opts := metav1.DeleteOptions{}
		if uid := existing.GetUID(); uid != "" {
			opts.Preconditions = &metav1.Preconditions{UID: &uid}
		}
		if err := retryTransientAPI(opCtx, func(c context.Context) error {
			return res.Delete(c, dgdName, opts)
		}); err != nil && !k8serrors.IsNotFound(err) {
			return fmt.Sprintf("could not delete the DynamoGraphDeployment (%v); the namespace cleanup removes it", err)
		}
	}
	// A canceled check (SIGTERM) has only the pod's termination grace left, and the
	// restored worker alone takes about a minute to end: the delete is issued, which
	// Dynamo finishes server-side, and the namespace cleanup follows at once.
	if terminated.Err() != nil {
		return "the check was canceled: the DynamoGraphDeployment delete was issued and Dynamo finishes it; not waiting for the pods"
	}

	// The graph's pods may still be ending even when the DGD object is already
	// gone, so the wait covers both orderings. The restored worker takes about a
	// minute to end, and the GPU is free only once the pods are gone. The wait
	// outlives a check that ran out of time but not one that was canceled
	// (SIGTERM), which has only its termination grace left.
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx.Ctx), dgdTeardownTimeout)
	defer cancel()
	stopOnCancel := context.AfterFunc(terminated, cancel)
	defer stopOnCancel()
	pollErr := wait.PollUntilContextCancel(c, dgdPollInterval, true, func(c context.Context) (bool, error) {
		if _, getErr := res.Get(c, dgdName, metav1.GetOptions{}); !k8serrors.IsNotFound(getErr) {
			return false, nil
		}
		pods, listErr := ctx.Clientset.CoreV1().Pods(r.run.namespace).List(c, metav1.ListOptions{LabelSelector: dgdNameLabel + "=" + dgdName})
		return listErr == nil && len(pods.Items) == 0, nil
	})
	if pollErr != nil {
		if terminated.Err() != nil {
			return "the check was canceled while the DynamoGraphDeployment was being removed; the namespace cleanup continues"
		}
		return fmt.Sprintf("the DynamoGraphDeployment was still being removed after %s; the namespace cleanup continues", dgdTeardownTimeout)
	}
	if absent {
		return "no DynamoGraphDeployment to delete; its pods are gone"
	}
	return "DynamoGraphDeployment deleted and its pods are gone; Dynamo issued the deletion of its SnapshotJob and PodSnapshot"
}
