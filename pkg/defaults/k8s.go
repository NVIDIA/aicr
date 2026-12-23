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

package defaults

import "os"

// Kubernetes REST client rate limits for validator containers.
//
// client-go's default client-side rate limiter (QPS 5, Burst 10) is tuned for
// controllers issuing a steady trickle of requests, not for a one-shot check
// that enumerates every component in a recipe. The expected-resources
// deployment validator, for example, runs health-check assertions across 18+
// components, each issuing several GETs (Deployments, DaemonSets, custom
// resources) within a single per-check context deadline. At 5 QPS the limiter
// queues the later requests until the deadline elapses, surfacing as
// "client rate limiter Wait returned an error: context deadline exceeded" and
// flipping an otherwise-healthy check to status=other even though the cluster
// is fine.
//
// Raising the limits lets these enumeration-heavy checks complete within their
// deadline. The apiserver's own API Priority and Fairness (APF) still protects
// the server from overload, so a higher client-side ceiling is safe.
const (
	// ValidatorClientQPS is the steady-state requests-per-second ceiling for a
	// validator container's Kubernetes REST client.
	ValidatorClientQPS = 50

	// ValidatorClientBurst is the burst capacity for a validator container's
	// Kubernetes REST client. Sized above QPS so the initial resource sweep
	// (discovery + the first batch of GETs) is not immediately throttled.
	ValidatorClientBurst = 100
)

const (
	// ValidationNamespace is the default namespace for aicr validate Jobs and
	// the snapshot agent it deploys.
	ValidationNamespace = "aicr-validation"

	// KubeDefaultServiceAccount is the ServiceAccount Kubernetes creates in
	// every namespace and assigns to pods that name none.
	KubeDefaultServiceAccount = "default"

	// GangSchedulingTestNamespacePrefix prefixes the per-run namespace the
	// gang-scheduling conformance check creates.
	GangSchedulingTestNamespacePrefix = "gang-scheduling-test-"

	// The gang-scheduling object name prefixes below are the names the
	// conformance check writes for one run: prefix + the run's 16-byte hex
	// token (+ a decimal member index for pods). `aicr sweep` matches
	// residue in Run:ai Project namespaces by exactly these names, not by
	// label alone, so a rename must move the check and the sweeper together.
	GangSchedulingPodPrefix           = "gang-worker-"
	GangSchedulingNegativePodPrefix   = "gang-neg-worker-"
	GangSchedulingGroupPrefix         = "gang-group-"
	GangSchedulingNegativeGroupPrefix = "gang-neg-group-"

	// GPUTestNamespacePrefix prefixes the PER-RUN test namespace the GPU
	// conformance checks and the secondary-network-attachment deployment check
	// create. A fresh namespace per run makes cleanup a
	// single bounded operation — delete the namespace and wait — and closes
	// the ambiguous-create leak window: once the namespace is Terminating,
	// the NamespaceLifecycle admission plugin rejects subsequent Creates in
	// it, and the namespace deletion controller durably garbage-collects any
	// content that still lands before finalizing.
	GPUTestNamespacePrefix = "aicr-gpu-test-"

	// ClusterAutoscalingTestNamespacePrefix prefixes the per-run namespace
	// the cluster-autoscaling conformance check creates. Unlike the other
	// per-run namespaces its token is 4 random bytes (8 hex chars), not 16.
	ClusterAutoscalingTestNamespacePrefix = "cluster-auto-test-"

	// PodAutoscalingTestNamespacePrefix prefixes the per-run namespace the
	// pod-autoscaling conformance check creates.
	PodAutoscalingTestNamespacePrefix = "hpa-test-"

	// AIServiceMetricsTestNamespacePrefix prefixes the per-run namespace the
	// ai-service-metrics conformance check creates.
	AIServiceMetricsTestNamespacePrefix = "ai-metrics-test-"

	// InferenceGatewayTestNamespacePrefix prefixes the per-run namespace the
	// inference-gateway traffic conformance check creates.
	InferenceGatewayTestNamespacePrefix = "gateway-traffic-"

	// EnvRunaiProjectNamespace names the Run:ai Project namespace the
	// gang-scheduling conformance check runs its test pods in.
	EnvRunaiProjectNamespace = "AICR_RUNAI_PROJECT_NAMESPACE"

	// EnvServiceMetricsQueryURL names the base URL of the Prometheus query
	// API the ai-service-metrics conformance check reads instead of NKTP's
	// otel-lgtm (the upstream -service-metrics-query-url flag).
	EnvServiceMetricsQueryURL = "AICR_SERVICE_METRICS_QUERY_URL"
)

// The data ConfigMap prefixes below are the names a validation run writes
// for its run ID (prefix + run ID): the snapshot input and the validation
// recipe its validator Jobs mount, created and cleaned up by pkg/validator's
// EnsureDataConfigMaps and cleanupDataConfigMaps. `aicr sweep` selects these
// ConfigMaps by label AND exact name, so a rename must move the producer and
// the sweeper together. The per-phase CTRF report ConfigMaps are named
// separately, by pkg/validator/ctrf's ConfigMapName.
const (
	SnapshotConfigMapPrefix   = "aicr-snapshot-"
	ValidationConfigMapPrefix = "aicr-validation-"
)

// K8sAccessReviewConcurrency bounds how many Self/SubjectAccessReview
// requests a pre-flight permission gate keeps in flight at once.
//
// An access review is read-only, so the checks fan out concurrently: N
// sequential reviews cost N round trips against the apiserver while one
// batch costs roughly one. The bound exists because the set is not small —
// the snapshot agent expands the agent ServiceAccount's own PolicyRules into
// one review per (apiGroup, resource, verb), which reaches several dozen on
// a --discover-network run — and opening that many connections at once buys
// nothing over a handful of waves while adding avoidable apiserver load.
const K8sAccessReviewConcurrency = 16

// SecondaryNetworkProbeConcurrency bounds how many attachment probe pods the
// secondary-network-attachment check runs at once, one per
// NetworkAttachmentDefinition the recipe ships. Eight covers every rail of the
// widest shipped shape in a single wave.
const SecondaryNetworkProbeConcurrency = 8

// MaxK8sNameLength is the maximum length of a Kubernetes object name built
// from a run-scoped prefix. 63 characters is the general DNS label ceiling
// (RFC 1123) that Kubernetes enforces on object names, but the binding
// constraint here is narrower: Jobs propagate their name into the
// batch.kubernetes.io/job-name label on every Pod they create, and label
// values share the same 63-character ceiling. A run-scoped Job name that
// fits the object-name limit but not the label limit would fail Pod
// creation, so name helpers must budget against this constant.
const MaxK8sNameLength = 63

// Layout of the RBAC manifest directory that
// `aicr snapshot --add-roles-to-service-account` writes.
//
// That invocation applies nothing and contacts no cluster: it renders the
// Role, RoleBinding, ClusterRole and ClusterRoleBinding that grant the
// snapshot agent's permissions to an operator-supplied ServiceAccount, and
// leaves applying them — and later deleting them — to the operator. The
// directory is what makes both halves a single `kubectl -f` argument.
const (
	// AgentRBACManifestDirPrefix is prepended to the run ID to form the
	// output directory name (`snapshot-rbac-<run-id>`). The run ID makes
	// the name unique per invocation, so a second run never overwrites a
	// set of manifests an operator is still reviewing.
	AgentRBACManifestDirPrefix = "snapshot-rbac-"

	// AgentRBACManifestDirMode is the permission of that directory.
	// Owner-only: the manifests describe a permission grant, and there is
	// no reason for another local user to read or replace them between
	// generation and `kubectl apply`.
	AgentRBACManifestDirMode os.FileMode = 0o700

	// AgentRBACManifestFileMode is the permission of each manifest file,
	// owner read/write only for the same reason as the directory.
	AgentRBACManifestFileMode os.FileMode = 0o600
)
