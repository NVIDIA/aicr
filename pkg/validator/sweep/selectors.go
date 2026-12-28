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

package sweep

import (
	"fmt"
	"regexp"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/job"
	"aicr.run/pkg/validator/labels"
	v1 "aicr.run/pkg/validator/v1"
)

// Kinds the sweeper selects. The values are the metav1 Kind strings so a
// report reads like kubectl output.
const (
	kindNamespace          = "Namespace"
	kindPod                = "Pod"
	kindPodGroup           = "PodGroup"
	kindClusterRoleBinding = "ClusterRoleBinding"
	kindClusterRole        = "ClusterRole"
	kindServiceAccount     = "ServiceAccount"
	kindRole               = "Role"
	kindRoleBinding        = "RoleBinding"
	kindConfigMap          = "ConfigMap"
)

// podGroupGVR is the Run:ai (KAI) PodGroup resource the gang-scheduling check
// creates in a Project namespace. Absent on clusters without Run:ai, which
// Plan tolerates.
var podGroupGVR = schema.GroupVersionResource{
	Group: "scheduling.run.ai", Version: "v2alpha2", Resource: "podgroups",
}

// Server-side label selectors, one per family. A bare key is an "exists"
// requirement. Selection is deliberately narrower than "stamped by aicr":
// only the run-scoped shapes the sweeper can prove ownership of.
const (
	// testNamespaceSelector selects every per-run check test
	// namespace, including any a user stamped by hand — which is why the
	// name-and-token check in acceptTestNamespace decides candidacy.
	testNamespaceSelector = labels.GPUTestRun

	// runAIResidueSelector selects the gang-scheduling pods and PodGroups a
	// run leaves in a Run:ai Project namespace. Both labels are stamped
	// together by the check; requiring both keeps a stray hand-stamped object
	// out of scope.
	runAIResidueSelector = labels.GPUTestRun + "," + labels.GangSchedulingPhase

	// runJobSelector selects the validator (and snapshot-agent) Jobs whose
	// existence proves a run is still alive. Any Job carrying the run ID
	// counts, finished ones included — but a finished Job persists only for
	// a --no-cleanup run (until the TTL controller reaps it after
	// defaults.JobTTLAfterFinished): with cleanup on, the validator deletes
	// each Job right after its check, so Job existence is a point-in-time
	// signal and Execute adds the settle observation for the gap between a
	// run's checks.
	runJobSelector = labels.RunID

	// validatorRBACSelector selects the per-run validator ServiceAccount and
	// ClusterRoleBinding. They carry no run-id label; the run ID comes from
	// the name (job.ServiceAccountName / job.ClusterRoleBindingName).
	validatorRBACSelector = labels.Name + "=" + labels.ValueValidator +
		"," + labels.ManagedBy + "=" + labels.ValueAICR

	// dataConfigMapSelector selects the per-run data and CTRF ConfigMaps.
	// The run ID comes from the labels.RunID label, required below, and the
	// name must be exactly one the validator writes for it
	// (dataConfigMapOwnsName).
	dataConfigMapSelector = labels.Name + "=" + labels.ValueAICR +
		"," + labels.Component + "=" + labels.ValueValidation +
		"," + labels.ManagedBy + "=" + labels.ValueAICR

	// agentObjectSelector selects the snapshot agent's run-scoped objects.
	// The operator-owned agent RBAC rendered by `aicr snapshot
	// --add-roles-to-service-account` carries component=agent-rbac
	// (labels.ValueAgentRBAC), so this selector never matches it — the
	// exclusion the tools/cleanup predicates make explicit is inherent here.
	// The name must still be one the agent writes for the label's run ID
	// (agentNamespacedOwnsName / agentClusterOwnsName).
	agentObjectSelector = labels.Name + "=" + labels.ValueAICR +
		"," + labels.Component + "=" + labels.ValueSnapshotAgent +
		"," + labels.ManagedBy + "=" + labels.ValueAICR
)

// token32 and token8 are the hex shapes the checks' random namespace tokens
// take: 16 bytes for every run out of newGPUTestRun/newGangTestRun, 4 for
// cluster-autoscaling.
var (
	token32 = regexp.MustCompile(`^[0-9a-f]{32}$`)
	token8  = regexp.MustCompile(`^[0-9a-f]{8}$`)
)

// acceptTestNamespace reports whether a namespace named name carrying
// nsLabels is one the sweeper may delete: the name must be a known
// test-namespace prefix followed by exactly the labels.GPUTestRun token, in
// the hex shape the producing check generates. A bare label proves nothing —
// a user can stamp it on anything — so the name must reconstruct from it.
//
// Scale load namespaces are named from the run and the check rather than from
// the token, so they have their own predicate; the prefix selects which one
// applies, and a name under no known prefix is kept.
func acceptTestNamespace(name string, nsLabels map[string]string) bool {
	if strings.HasPrefix(name, v1.ScaleLoadNamespacePrefix+"-") {
		return acceptScaleLoadNamespace(name, nsLabels)
	}
	token := nsLabels[labels.GPUTestRun]
	for _, p := range []struct {
		prefix string
		shape  *regexp.Regexp
	}{
		{defaults.GPUTestNamespacePrefix, token32},
		{defaults.GangSchedulingTestNamespacePrefix, token32},
		{defaults.ClusterAutoscalingTestNamespacePrefix, token8},
		{defaults.PodAutoscalingTestNamespacePrefix, token32},
		{defaults.AIServiceMetricsTestNamespacePrefix, token32},
		{defaults.InferenceGatewayTestNamespacePrefix, token32},
	} {
		if strings.HasPrefix(name, p.prefix) {
			return name == p.prefix+token && p.shape.MatchString(token)
		}
	}
	return false
}

// acceptScaleLoadNamespace reports whether a namespace under the scale load
// prefix is one a scale run owns. Every requirement is conjunctive and each
// one must hold exactly, because the only thing standing between this
// predicate and a user's namespace is that it says no: the ownership labels a
// scale run stamps must all be present with their exact values, the run token
// must have the shape the run generates, and the name must reconstruct from
// the run ID and the check hash the namespace itself carries. A namespace
// missing any of them — including one that merely copied the labels onto a
// name of another shape, or kept the name while dropping a label — is kept.
func acceptScaleLoadNamespace(name string, nsLabels map[string]string) bool {
	if nsLabels[labels.Component] != labels.ValueScaleLoad ||
		nsLabels[labels.ManagedBy] != labels.ValueValidator ||
		nsLabels[labels.Name] != labels.ValueAICR {

		return false
	}
	if !token32.MatchString(nsLabels[labels.GPUTestRun]) {
		return false
	}
	return v1.IsScaleLoadNamespaceForCheckHash(name, nsLabels[labels.RunID], nsLabels[labels.ScaleCheck])
}

// validatorRunName extracts the run ID from a validator ServiceAccount or
// ClusterRoleBinding name. Both derive from the same prefix in
// pkg/validator/job, so one check serves either kind; ok is false for any
// name that merely carries the prefix with an empty suffix.
func validatorRunName(name string) (runID string, ok bool) {
	runID, found := strings.CutPrefix(name, job.ServiceAccountName(""))
	if !found || runID == "" {
		return "", false
	}
	return runID, true
}

// dataConfigMapOwnsName reports whether name is exactly one of the ConfigMap
// names a validation run writes for runID: the snapshot and validation data
// ConfigMaps and the per-phase CTRF reports. The PhaseAll wildcard never
// reaches the CTRF writer — the CLI parser collapses it to a nil selection
// before any report is written — so only concrete phases appear. PhaseScale is
// one of them even though it is explicit-only and never part of a default run:
// a run that requested it writes its report under the same name, and a phase
// left out here is a ConfigMap no sweep recovers.
func dataConfigMapOwnsName(name, runID string) bool {
	if name == defaults.SnapshotConfigMapPrefix+runID || name == defaults.ValidationConfigMapPrefix+runID {
		return true
	}
	for _, phase := range v1.ReportingPhases {
		if name == ctrf.ConfigMapName(runID, string(phase)) {
			return true
		}
	}
	return false
}

// agentNamespacedOwnsName reports whether name is what the snapshot agent
// writes for runID at namespace scope (ServiceAccount, Role, RoleBinding).
// The producer (pkg/k8s/agent nameWithRunID) joins a caller-configurable
// prefix and the run ID, possibly truncating the prefix to fit the name
// ceiling, and an empty prefix yields the bare run ID — so the shape is the
// run ID itself or any name ending in "-"+runID.
func agentNamespacedOwnsName(name, runID string) bool {
	return name == runID || strings.HasSuffix(name, "-"+runID)
}

// agentClusterOwnsName reports whether name is exactly the snapshot agent's
// ClusterRole/ClusterRoleBinding name for runID: defaults.AgentClusterRoleName
// + "-" + runID (pkg/k8s/agent clusterRoleName). No truncation applies to a
// runid.Generate ID (16+1+32 = 49 chars, under the 63-char ceiling), and a
// caller-supplied run ID long enough to truncate the prefix fails this check
// and is skipped fail-closed, as is any other name.
func agentClusterOwnsName(name, runID string) bool {
	return name == defaults.AgentClusterRoleName+"-"+runID
}

// deletionRank orders deletion: the ClusterRoleBinding first, mirroring
// job.CleanupRBAC — revoking the binding closes the cluster-admin escalation
// window immediately, whereas an orphaned ServiceAccount carries no
// privileges. Namespaces go before the Run:ai residue so a swept test
// namespace takes its contents with it.
func deletionRank(kind string) int {
	switch kind {
	case kindClusterRoleBinding:
		return 0
	case kindClusterRole:
		return 1
	case kindServiceAccount:
		return 2
	case kindRole, kindRoleBinding:
		return 3
	case kindConfigMap:
		return 4
	case kindNamespace:
		return 5
	case kindPod, kindPodGroup:
		return 6
	default:
		return 7
	}
}

// reasonForeignNamespace is why a namespace carrying the ownership label is
// kept when its name does not reconstruct from the label value.
const reasonForeignNamespace = "labeled but not a validator test namespace"

// reasonTerminating is why an object whose deletion already started is kept.
const reasonTerminating = "deletion already in progress"

// terminatingReason summarizes a namespace stuck in deletion: how long it has
// been terminating and what is still holding it. The sweeper never strips
// finalizers — that is a human call, per namespace.
func terminatingReason(ts *metav1.Time, finalizers, conditions []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "deletion in progress since %s", ts.UTC().Format("2006-01-02T15:04:05Z"))
	if len(finalizers) > 0 {
		fmt.Fprintf(&b, "; finalizers: %s", strings.Join(finalizers, ", "))
	}
	if len(conditions) > 0 {
		fmt.Fprintf(&b, "; conditions: %s", strings.Join(conditions, ", "))
	}
	return b.String()
}
