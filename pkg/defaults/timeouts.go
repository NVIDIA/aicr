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

import "time"

// Collector timeouts for data collection operations.
const (
	// CollectorTimeout is the default timeout for collector operations.
	// Collectors should respect parent context deadlines when shorter.
	CollectorTimeout = 10 * time.Second

	// CollectorK8sTimeout is the timeout for Kubernetes API calls in collectors.
	// Covers 6 sequential sub-collectors (server, image, policy, node, helm, argocd).
	CollectorK8sTimeout = 60 * time.Second

	// K8sPodListPageSize is the number of pods per List API page when paginating
	// cluster-wide pod listings (e.g., container image collection). Mirrors
	// TopologyListPageSize to bound memory on large clusters.
	K8sPodListPageSize = int64(500)

	// K8sWorkloadImageMaxRows bounds the retained per-container observations.
	K8sWorkloadImageMaxRows = 256
	// K8sWorkloadImageMaxBytes bounds the retained rows as compact JSON.
	K8sWorkloadImageMaxBytes = 64 << 10
	// K8sWorkloadImageMaxNodeReads bounds distinct optional Node reads per scan.
	K8sWorkloadImageMaxNodeReads = 8
	// K8sWorkloadImageNodeTimeout caps optional enrichment within the collector deadline.
	K8sWorkloadImageNodeTimeout = 2 * time.Second

	// NFDDetectionTimeout is the timeout for NFD-based hardware detection.
	// PCI enumeration and kernel module listing are fast local operations
	// reading from sysfs/procfs, so a short timeout is sufficient.
	NFDDetectionTimeout = 5 * time.Second

	// GPUDriverVersionMaxBytes bounds a driver-version read. The sysfs file
	// holds one short line and the procfs banner two; procfs reports size 0, so
	// the cap is the only bound available.
	GPUDriverVersionMaxBytes = int64(4 << 10)

	// HostReadTimeout is how long a collector waits on one sysfs or procfs read
	// before skipping the file — the OS collector's sysctl sweep and the GPU
	// collector's driver-version read. A healthy read returns in microseconds.
	HostReadTimeout = 1 * time.Second

	// MaxStalledHostReads is how many procfs reads the sysctl sweep abandons
	// before skipping the rest of the subtype. Each abandoned read holds an OS
	// thread until the kernel returns.
	MaxStalledHostReads = 3
)

// Node topology collector constants.
const (
	// CollectorTopologyTimeout is the timeout for node topology collection.
	// Longer than standard K8s collector because of paginated node listing.
	CollectorTopologyTimeout = 90 * time.Second

	// TopologyListPageSize is the number of nodes per List API page.
	TopologyListPageSize = int64(500)
)

// Network topology collector constants. Network discovery delegates to
// k8s-launch-kit's read-only path: a poll for an already-installed
// nic-configuration-daemon's pods to report Ready, then a handful of List
// calls. l8k bounds that poll at 5 minutes on its own (the collector hands it
// a deadline-free context so that bound applies — NVIDIA/k8s-launch-kit#305),
// so the collector's bound must sit above it with headroom for the Lists.
// Job mode's --timeout defaults to 5 minutes; on clusters where some daemon
// pods are not Ready, raise it above this value or the Job deadline fires
// first.
const (
	// CollectorNetworkTimeout is the upper bound for the network collector.
	CollectorNetworkTimeout = 7 * time.Minute

	// MaxClusterConfigBytes caps the size of an --cluster-config YAML file
	// the collector will read into memory. Used as the io.LimitReader bound
	// per the project rule against unbounded os.ReadFile.
	MaxClusterConfigBytes = int64(1 << 20) // 1 MiB

	// MaxAKSGPUPoolsBytes caps the size of an --aks-gpu-pools JSON file
	// (the `az aks nodepool list -o json` dump) read into memory. Same
	// io.LimitReader rule as MaxClusterConfigBytes; a real pool list is
	// a few KiB.
	MaxAKSGPUPoolsBytes = int64(1 << 20) // 1 MiB

	// MaxOKEAddonsBytes caps the size of an --oke-addons JSON file
	// (`oci ce cluster list-addons --cluster-id <cluster-ocid> --all --output json`); the dump is a
	// short per-cluster add-on list, so 1 MiB is generous.
	MaxOKEAddonsBytes = int64(1 << 20) // 1 MiB

	// MaxGKEGPUPoolsBytes caps the size of a --gke-gpu-pools JSON file
	// (the `gcloud container node-pools list --cluster <cluster>
	// --format=json` dump) read into memory via io.LimitReader. A real
	// pool list is a few KiB.
	MaxGKEGPUPoolsBytes = int64(1 << 20) // 1 MiB
)

// Handler timeouts for HTTP request processing.
const (
	// RecipeHandlerTimeout is the timeout for recipe generation requests.
	RecipeHandlerTimeout = 30 * time.Second

	// RecipeBuildTimeout is the internal timeout for recipe building.
	// Should be less than RecipeHandlerTimeout to allow error handling.
	RecipeBuildTimeout = 25 * time.Second

	// BundleHandlerTimeout is the timeout for bundle generation requests.
	// Longer than recipe due to file I/O operations.
	BundleHandlerTimeout = 60 * time.Second

	// RecipeCacheTTL is the default cache duration for recipe responses.
	RecipeCacheTTL = 10 * time.Minute
)

// Library facade timeouts for the top-level aicr.Client entry points.
// Each Client method context.WithTimeouts against these defaults so a
// caller passing context.Background() can't hang a controller reconcile
// on stuck I/O. Callers passing a tighter context deadline keep theirs
// (context.WithTimeout honors the smaller of the two).
const (
	// RecipeOperationTimeout is the upper bound for a single
	// Client.ResolveRecipe or Client.BundleComponents call when the
	// caller's context has no deadline. Sized for embedded + on-disk
	// recipe reads with cache misses; not appropriate for OCI fetches
	// (those will need a separate network-bound timeout once OCI sources
	// are implemented).
	RecipeOperationTimeout = 30 * time.Second

	// SnapshotLoadTimeout is the upper bound for a single
	// Client.LoadSnapshot call, and bounds the whole load whatever the
	// source: a local file read, an HTTP(S) fetch, or a
	// cm://namespace/name ConfigMap read against the Kubernetes API.
	//
	// Matches RecipeOperationTimeout, which bounds Client.LoadRecipe over
	// the same cm:// resolution path against the Kubernetes API. Named
	// separately because a snapshot load is not a recipe operation and
	// should not silently inherit a change made for recipe resolution.
	//
	// Distinct from SnapshotOperationTimeout below, which bounds
	// CollectSnapshot — deploying an agent Job and waiting for it, an
	// operation orders of magnitude longer than reading a file.
	SnapshotLoadTimeout = 30 * time.Second

	// SnapshotOperationTimeout is the facade-level upper bound for
	// Client.CollectSnapshot when neither the caller's context nor
	// AgentConfig.Timeout supplies one. Matches CLISnapshotTimeout so
	// library and CLI consumers see the same ceiling. Callers driving
	// long-running custom collectors should pass an explicit
	// AgentConfig.Timeout — that wins so long as it's smaller than any
	// deadline already on the parent context.
	SnapshotOperationTimeout = 5 * time.Minute

	// SnapshotOperationGrace is the headroom Client.CollectSnapshot adds on
	// top of AgentConfig.Timeout when bounding the whole operation.
	//
	// AgentConfig.Timeout budgets ONE step — waiting for the agent Job to
	// complete. Deploying RBAC and the Job, projecting an --aks-gpu-pools
	// file, and retrieving the result ConfigMap all sit outside it. Capping
	// the operation at exactly AgentConfig.Timeout would silently shrink the
	// Job-completion budget by however long deployment took, so a Job that
	// legitimately needs its full timeout on a slow cluster would fail. The
	// grace keeps the operation bounded for callers that pass an unbounded
	// context without eating into the budget the caller asked for.
	SnapshotOperationGrace = 1 * time.Minute

	// ValidationOperationTimeout is the facade-level upper bound for
	// Client.ValidateState when the caller's context has no deadline
	// (controller/library callers; the CLI runs uncapped). It must exceed the
	// LARGEST per-check orchestrator wait envelope — the catalog timeout plus
	// ValidatorJobDeadlineHeadroom, ValidatorTerminationGracePeriod and
	// ValidatorTerminationWaitMargin (v1.WaitEnvelopeFor) — plus the post-wait
	// result capture (K8sCleanupTimeout) and pod termination wait
	// (K8sPodTerminationWaitTimeout), so the per-check wait ends and surfaces
	// a structured per-check result rather than the wrapping context's bare
	// deadline-exceeded. The largest is the inference-perf catalog timeout
	// (65m, which covers the model-cache populate + cold-start benchmark
	// phases): 65m + 3m headroom + 60s grace + 5s margin + 30s capture + 90s
	// termination wait = 71m05s, plus 3m of workload-namespace cleanup
	// (ValidatorWorkloadNamespaceCleanupTimeout) when the wait failed or the
	// check's pod was killed =
	// 74m05s — not CheckExecutionTimeout (55m, the fallback when no catalog
	// timeout is set). 75m keeps margin above that for orchestration overhead
	// (snapshot agent, RBAC, namespace setup). The catalog-vs-facade
	// relationship is asserted in pkg/validator/catalog/catalog_test.go.
	ValidationOperationTimeout = 75 * time.Minute

	// VerifyOperationTimeout is the facade-level upper bound for a single
	// Client.VerifyBundle, Client.VerifyEvidence, Client.VerifyCatalog, or
	// Client.RecipeDigest call, and for Client.VerifyCatalogArtifact with a
	// Dir. VerifyCatalogArtifact with a Ref is capped by
	// OCIRecipeConstructionTimeout instead.
	//
	// It is an UNCONDITIONAL ceiling, not a fallback for deadline-less
	// callers: those methods always wrap the caller's context, and
	// context.WithTimeout takes the smaller of the two. A caller that
	// deliberately allows 20 minutes for a slow OCI pull is still capped
	// here. The trade is deliberate — an unbounded verify can hang a
	// controller reconcile — but it has one sharp edge worth knowing, called
	// out on Client.VerifyEvidence: a cap breach surfaces as an error, not as
	// the Incomplete verdict a CI gate uses to tell "could not check this"
	// from "checked it and it failed".
	//
	// Bundle and catalog verification are offline (locally cached or embedded
	// Sigstore trusted root), so their own work is sub-second; the budget
	// exists for the two paths that do reach the network — a KMS key URI in
	// BundleVerifyOptions.Key still makes a live GetPublicKey call, and
	// VerifyEvidence pulls an OCI artifact when its input is a pointer or a
	// registry reference.
	//
	// Deliberately NOT applied to Client.PublishEvidence or
	// Client.SignCatalog: keyless signing can block on a human completing a
	// browser or device-code OIDC flow, so a fixed cap there would cut short
	// an interactive run that works today.
	VerifyOperationTimeout = 5 * time.Minute

	// CatalogEvidenceTimeout bounds one Client.RequireCatalogEvidence or
	// Client.AddCatalogEvidence call; each index entry also keeps its own
	// VerifyOperationTimeout.
	CatalogEvidenceTimeout = 10 * time.Minute

	// ValidationSweepMinAge is the default minimum age an object must reach
	// before `aicr sweep` will delete it (the --older-than default). It must
	// exceed ValidationOperationTimeout, the facade-level cap on an entire
	// Client.ValidateState run, and with it the largest per-check wait
	// envelope (v1.WaitEnvelopeFor of the largest embedded catalog timeout —
	// a --data catalog may raise a timeout past it — plus result
	// capture and pod termination wait — see ValidationOperationTimeout
	// above): anything younger may still belong to a run whose own cleanup
	// has simply not reached it yet, and the sweeper must never race a live
	// run. That bound covers a per-run test namespace, whose life is one
	// check; it does NOT bound a whole `aicr validate` — the CLI runs
	// uncapped (WithValidationTimeout(0)), so an all-phase run can outlive
	// this floor. Run-scoped objects therefore rely on the Job liveness
	// guard plus the apply-time settle observation
	// (ValidationSweepSettleWindow), and this floor is the backstop for
	// everything those cannot see. The relationship to the facade cap and
	// the catalog envelopes is pinned in pkg/validator/catalog/catalog_test.go.
	ValidationSweepMinAge = 2 * time.Hour

	// ValidationSweepSettleWindow is how long `aicr sweep` watches for a
	// validator Job to appear before deleting run-scoped objects. With
	// cleanup on, a run deletes each validator Job right after its check —
	// a foreground delete, so the Job stays visible, with a deletion
	// timestamp, while its pods terminate — and the next check's Job appears
	// only after the remaining pod-termination wait
	// (K8sPodTerminationWaitTimeout), the workload-namespace cleanup that
	// follows a check whose wait failed or whose pod was killed
	// (ValidatorWorkloadNamespaceCleanupTimeout) and, between phases, the
	// result ConfigMap write, the node lookup (ControlPlaneNodeLookupTimeout),
	// the dependency-affinity scan and the Job apply.
	// Not all of those carry a hard budget, so the between-checks gap has no
	// proven bound: the window is a conservative margin over the usual gap,
	// and a run stalled between checks for longer cannot be told from a
	// dead one. The observation lists the run-labeled Jobs once and then
	// watches from the list's ResourceVersion for the whole window; a watch
	// the apiserver ends early is an anomaly (routine watch timeouts are
	// 30+ minutes), so it aborts the apply with nothing deleted rather than
	// re-watching.
	ValidationSweepSettleWindow = K8sPodTerminationWaitTimeout + 2*K8sCleanupTimeout +
		ValidatorWorkloadNamespaceCleanupTimeout
)

// Whole-catalog recipe timeouts bound reading and decoding every embedded and
// external catalog file; the reads inside have no deadline of their own.
// ArtifactCompositionTimeout bounds composing the catalog with an artifact
// inventory. StaticValidationTimeout bounds a complete static recipe
// validation run, including reading its input and any composition it runs.
// Composition alone ran past 30 seconds under the race detector on a loaded
// CI runner.
const (
	StaticValidationTimeout    = 2 * time.Minute
	ArtifactCompositionTimeout = 2 * time.Minute
)

// Health computation timeouts.
const (
	// HealthComputeTimeout is the upper bound for a single health.Compute
	// run across the whole recipe catalog when the caller's context has no
	// deadline. Health resolution is hermetic and in-memory (no network, no
	// cluster), but each of the ~50 leaf combos resolves through the recipe
	// builder, so the ceiling is sized well above the expected sub-second
	// run to absorb a cold metadata-store load. Each per-combo build is
	// independently bounded by RecipeBuildTimeout.
	HealthComputeTimeout = 5 * time.Minute
)

// Tuning status computation timeouts.
const (
	// TuningComputeTimeout is the upper bound for a single tuning.Compute run
	// across the whole recipe catalog when the caller's context has no deadline.
	// Like health computation it is hermetic and in-memory (no network, no
	// cluster); the ceiling absorbs a cold metadata-store load plus a manifest
	// read per leaf.
	TuningComputeTimeout = 5 * time.Minute
)

// Server timeouts for HTTP server configuration.
const (
	// ServerReadTimeout is the maximum duration for reading request headers.
	ServerReadTimeout = 10 * time.Second

	// ServerReadHeaderTimeout prevents slow header attacks.
	ServerReadHeaderTimeout = 5 * time.Second

	// ServerWriteTimeout is the maximum duration for writing a response.
	// Must be ≥ ServerHandlerTimeout (and therefore ≥ the longest
	// per-handler timeout, currently BundleHandlerTimeout = 60s) so a
	// handler's deadline can actually run to completion before the
	// net/http server force-closes the connection.
	ServerWriteTimeout = 90 * time.Second

	// ServerIdleTimeout is the maximum duration to wait for the next request.
	ServerIdleTimeout = 120 * time.Second

	// ServerShutdownTimeout is the maximum duration for graceful shutdown.
	ServerShutdownTimeout = 30 * time.Second
)

// Kubernetes timeouts for K8s API operations.
const (
	// K8sJobCreationTimeout is the timeout for creating K8s Job resources.
	K8sJobCreationTimeout = 30 * time.Second

	// K8sPodReadyTimeout is the timeout for waiting for pods to be ready.
	// Needs headroom for image pull + scheduling in large clusters.
	K8sPodReadyTimeout = 2 * time.Minute

	// K8sJobCompletionTimeout is the default timeout for job completion.
	K8sJobCompletionTimeout = 5 * time.Minute

	// AgentExitGracePeriod is how long the snapshot CLI waits for the agent
	// Job to complete after the agent writes this run's snapshot. Past it, the
	// CLI returns the snapshot with a warning. A healthy Job completes within
	// seconds of the write.
	AgentExitGracePeriod = 30 * time.Second

	// K8sCleanupTimeout is the timeout for cleanup operations.
	K8sCleanupTimeout = 30 * time.Second

	// K8sRBACDeleteRetryBudget bounds how long one per-run RBAC delete (the
	// ClusterRoleBinding, then the ServiceAccount) keeps retrying a transient
	// apiserver failure during validation cleanup. Two of them fit inside
	// K8sCleanupTimeout, so the ServiceAccount delete still gets its turn
	// after a binding delete that used its whole budget.
	K8sRBACDeleteRetryBudget = 12 * time.Second

	// K8sRBACDeleteRetryInterval paces retries of a per-run RBAC delete.
	K8sRBACDeleteRetryInterval = time.Second

	// ClusterCleanupHelmUninstallTimeout bounds one helm uninstall --wait
	// issued by tools/cleanup.
	ClusterCleanupHelmUninstallTimeout = 2 * time.Minute

	// ClusterCleanupNamespaceDeleteWait is how long tools/cleanup waits for
	// deleted namespaces before clearing finalizers in any still Terminating.
	ClusterCleanupNamespaceDeleteWait = 10 * time.Second

	// ClusterCleanupHelmOutputLimit caps the stdout tools/cleanup reads from
	// one helm list or helm get values call.
	ClusterCleanupHelmOutputLimit int64 = 16 << 20

	// ClusterCleanupHelmListAttempts bounds the helm list calls tools/cleanup
	// makes before it gives up on the release list. A slow API server can
	// push one call past K8sCleanupTimeout.
	ClusterCleanupHelmListAttempts = 3

	// ClusterCleanupHelmListRetryWait is the pause between helm list attempts.
	ClusterCleanupHelmListRetryWait = 5 * time.Second

	// ClusterCleanupHelmStderrLogLimit caps the helm stderr tools/cleanup logs
	// for one failed helm uninstall.
	ClusterCleanupHelmStderrLogLimit = 4 << 10

	// ClusterCleanupNamedReleasesLimit caps how many releases a tools/cleanup
	// error names before it summarizes the rest as a count.
	ClusterCleanupNamedReleasesLimit = 5

	// K8sServiceAccountVerifyTimeout bounds the read-only ServiceAccount Get
	// and SubjectAccessReview that vet an administrator-provisioned validator
	// ServiceAccount before a run uses it.
	K8sServiceAccountVerifyTimeout = 30 * time.Second

	// DiscoveryRefreshCooldown rate-limits how often the shared cluster
	// fetcher (pkg/chainsaw) invalidates its cached discovery data after a
	// no-match. The refresh exists so a CRD installed by the component being
	// gated is picked up without a restart; the cooldown exists because an
	// assertion for a kind that genuinely does not exist retries every
	// AssertRetryInterval, and refreshing on each retry would turn one
	// missing CRD into a discovery storm.
	DiscoveryRefreshCooldown = 60 * time.Second

	// K8sClientRequestTimeout bounds a single request issued by the shared
	// read-only cluster fetcher (pkg/chainsaw). It exists because the
	// RESTMapper reaches the apiserver through the context-free
	// DiscoveryInterface: per-call contexts bound every other read, but not
	// those. Kept at or below client-go's own 32s discovery default so
	// setting it explicitly never loosens that backstop.
	K8sClientRequestTimeout = 30 * time.Second

	// K8sPodTerminationWaitTimeout is the maximum time to wait for a Job pod
	// to fully terminate after the Job is deleted. Prevents race conditions
	// where RBAC resources are cleaned up while the pod is still running
	// cleanup operations (e.g., chainsaw namespace deletion).
	// Must cover the validator pod's SIGTERM-to-SIGKILL window
	// (ValidatorTerminationGracePeriod) plus ValidatorTerminationWaitMargin.
	K8sPodTerminationWaitTimeout = 90 * time.Second

	// K8sJobWatchResumeBackoff paces each watch re-establishment after a Job
	// watch channel closes without the Job being terminal. Routine closures
	// (apiserver --min-request-timeout expiry) are isolated, but a flapping
	// load balancer or an apiserver rollout can close the stream immediately
	// on every reconnect; without pacing the resume loop would re-fire
	// Get+Watch back-to-back and hammer an already-degraded API server. A
	// small fixed delay bounds that call rate while staying negligible against
	// the multi-hour validator budgets the resume logic protects.
	K8sJobWatchResumeBackoff = 2 * time.Second

	// PodAffinitySelectorLookupTimeout bounds the per-namespace List call
	// the deployer makes to verify a dependencyAffinity selector matches at
	// least one running pod. Short because the lookup is a best-effort
	// diagnostic — a slow apiserver shouldn't delay Job deploy, and the
	// scheduler itself will eventually surface any mismatch as Pending.
	PodAffinitySelectorLookupTimeout = 5 * time.Second

	// GPUNodeDetectionTimeout bounds the pre-deployment node List call that
	// checks for nvidia.com/gpu.present=true nodes. A single paginated List
	// with limit=1 against a local apiserver is fast; 5s matches
	// PodAffinitySelectorLookupTimeout (same best-effort preflight category).
	GPUNodeDetectionTimeout = 5 * time.Second

	// ControlPlaneNodeLookupTimeout bounds the paginated node List that
	// decides whether validator Jobs must avoid control-plane nodes. Same
	// best-effort preflight category as GPUNodeDetectionTimeout.
	ControlPlaneNodeLookupTimeout = 5 * time.Second
)

// Local filesystem timeouts.
const (
	// FileReadTimeout bounds blocking reads against the local filesystem,
	// including paths that may resolve through symlinks, FUSE mounts, or
	// network filesystems (NFS, SMB). Generous because legitimate local
	// reads are sub-second; the timeout exists to protect against pathological
	// mounts and attacker-influenced paths.
	FileReadTimeout = 30 * time.Second
)

// HTTP client timeouts for outbound requests.
const (
	// HTTPClientTimeout is the default total timeout for HTTP requests.
	HTTPClientTimeout = 30 * time.Second

	// HTTPConnectTimeout is the timeout for establishing connections.
	HTTPConnectTimeout = 5 * time.Second

	// HTTPTLSHandshakeTimeout is the timeout for TLS handshake.
	HTTPTLSHandshakeTimeout = 5 * time.Second

	// HTTPResponseHeaderTimeout is the timeout for reading response headers.
	HTTPResponseHeaderTimeout = 10 * time.Second

	// HTTPIdleConnTimeout is the timeout for idle connections in the pool.
	HTTPIdleConnTimeout = 90 * time.Second

	// HTTPKeepAlive is the keep-alive duration for connections.
	HTTPKeepAlive = 30 * time.Second

	// HTTPExpectContinueTimeout is the timeout for Expect: 100-continue.
	HTTPExpectContinueTimeout = 1 * time.Second
)

// Trust / TUF timeouts for Sigstore trust-root refresh.
const (
	// TUFUpdateTimeout bounds the total time for Sigstore TUF metadata refresh.
	// TUF downloads several metadata files (root, timestamp, snapshot, targets)
	// from a CDN; allow more headroom than a single HTTP request.
	TUFUpdateTimeout = 2 * time.Minute
)

// ConfigMap timeouts for Kubernetes ConfigMap operations.
//
// Read and write budgets are kept as separate named constants — even at the
// same value today — so a future tuning of one path (e.g., raising the write
// budget to absorb rate-limiter backoff after heavy API usage) does not
// silently change the other.
const (
	// ConfigMapReadTimeout bounds a single ConfigMap GET. Applied when the
	// serializer resolves a cm:// URI so a hung apiserver cannot stall the
	// caller indefinitely.
	ConfigMapReadTimeout = 30 * time.Second

	// ConfigMapWriteTimeout bounds a single ConfigMap create/update. Sized
	// with headroom for client-side rate-limiter waits after bursty API
	// usage (e.g., during snapshot capture).
	ConfigMapWriteTimeout = 30 * time.Second
)

// CLI timeouts for command-line operations.
const (
	// CLISnapshotTimeout is the default timeout for snapshot operations.
	CLISnapshotTimeout = 5 * time.Minute

	// CLIUpgradeCheckTimeout bounds one `aicr upgrade-check` run that reads no
	// cluster. Such a run performs two recipe operations, each already bounded
	// by RecipeOperationTimeout, plus the registry's upgrade-record reads, so
	// the ceiling is derived from the operation it repeats rather than picked.
	CLIUpgradeCheckTimeout = 3 * RecipeOperationTimeout

	// OIDCAuthTimeout is the maximum time to wait for a user to complete
	// any interactive OIDC authentication flow — browser callback or
	// device-code (RFC 8628). Prevents indefinite blocking if the flow is
	// started but never completed. Same budget for both flows today; split
	// per-flow if a future tuning need (e.g., longer device-code window
	// for typing the user code) makes the shared ceiling cramped.
	OIDCAuthTimeout = 5 * time.Minute

	// SigstoreSignTimeout bounds the non-interactive Sigstore signing flow.
	// Keyless signing runs two steps in sequence, the Fulcio certificate
	// request and then the bundle signing with its Rekor submission. Each
	// step retries up to SigstoreRetryBudget attempts with exponential
	// backoff, and this ceiling covers both steps' worst case without
	// letting a hung peer block a CLI invocation indefinitely. Distinct from
	// OIDCAuthTimeout, which covers the interactive user-driven step that
	// precedes this flow.
	SigstoreSignTimeout = 4 * time.Minute

	// SigstoreAttemptTimeout bounds a single Sigstore request, either a
	// Fulcio certificate request or a sign.Bundle call. The AICR-side
	// wrapper in pkg/bundler/attestation/signing.go retries each step up
	// to SigstoreRetryBudget attempts, each bounded by this per-attempt
	// timeout. The outer SigstoreSignTimeout ceiling caps the total
	// wall-clock so a chain of slow Rekor responses can't blow past the
	// structured deadline contract.
	SigstoreAttemptTimeout = 35 * time.Second

	// SigstoreRetryBudget is the maximum number of attempts per signing
	// step the wrapper makes before returning the last error. Retries fire
	// only when the error classifies as ErrCodeUnavailable (transient
	// Fulcio/Rekor failure), never on ErrCodeTimeout (caller deadline,
	// not worth burning more budget) or other structured failure modes.
	// Three attempts absorbs the typical Sigstore Rekor flake window
	// without inflating wall-clock for the healthy path.
	SigstoreRetryBudget = 3

	// SigstoreRetryInitialBackoff is the wait between attempt 1 and
	// attempt 2. Subsequent backoffs scale by SigstoreRetryBackoffFactor.
	SigstoreRetryInitialBackoff = 1 * time.Second

	// SigstoreRetryBackoffFactor scales the wait between successive
	// retries: backoff for attempt N is
	// SigstoreRetryInitialBackoff * SigstoreRetryBackoffFactor^(N-1).
	// With initial=1s and factor=5: backoffs are 1s, 5s (3-attempt
	// budget → 2 backoffs).
	SigstoreRetryBackoffFactor = 5
)

// Validation phase timeouts for validation phase operations.
// Validation phase timeouts.
const (
	// ResourceVerificationTimeout is the timeout for verifying individual
	// expected resources exist and are healthy during deployment validation.
	ResourceVerificationTimeout = 10 * time.Second

	// ComponentRenderTimeout is the maximum time to render a single component
	// via helm template or manifest file rendering during resource discovery.
	ComponentRenderTimeout = 60 * time.Second

	// EvidenceRenderTimeout is the timeout for rendering conformance evidence.
	EvidenceRenderTimeout = 30 * time.Second

	// CNCFSubmissionTimeout bounds writing a CNCF submission directory,
	// including the pinned upstream validator's run: it fetches the CNCF
	// landscape and requests every URL the submission cites, each request
	// bounded by its own 30s timeout and retried on 429 with backoff.
	CNCFSubmissionTimeout = 10 * time.Minute

	// EvidenceBundleBuildTimeout bounds local bundle assembly. Local I/O
	// only; 60s is headroom over the typical few-second pipeline.
	EvidenceBundleBuildTimeout = 60 * time.Second

	// EvidenceBundleSignTimeout bounds Sigstore signing. Aliased to
	// SigstoreSignTimeout but kept distinct so the validate-time pipeline
	// can adjust independently of the bundle-attest path.
	EvidenceBundleSignTimeout = SigstoreSignTimeout

	// EvidenceBundlePushTimeout: multi-blob ORAS upload; 2 minutes covers
	// typical p99 against ghcr / Quay.
	EvidenceBundlePushTimeout = 2 * time.Minute

	// EvidenceIngestTimeout is the overall deadline for the evidence-project
	// ingest CLI: materialize (ORAS pull) + verify + synthesize for a single
	// bundle. Comfortably above the sum of the per-operation pull/verify
	// budgets so a hung pull is cut off well before the workflow's own
	// 20-minute job timeout.
	EvidenceIngestTimeout = 15 * time.Minute
)

// GPU deployment-readiness poll configuration. The deployment-phase Go checks
// verifyNodewrightReady (NodeWright status.status == "complete") and
// verifyDRAKubeletPluginReady (DRA kubelet-plugin DaemonSet fully rolled out)
// poll their signal until it is healthy *continuously* for the stability
// window, or the timeout elapses.
//
// Rationale: Nodewright node tuning reboots the GPU node one or more times (the
// tuning packages carry interrupt: reboot) and re-opens status=in_progress
// after each reboot and for each newly-joined GPU node. While a GPU node is
// draining/rebooting/rejoining, the DRA kubelet-plugin DaemonSet also churns:
// DesiredNumberScheduled drops to 0 (no schedulable GPU node) and NumberReady
// lags on rejoin. Both signals are therefore non-monotonic during rollout, so a
// single Get sample can land in a transient unhealthy window (e.g. mid-reboot)
// and fail the whole deployment phase even though the node converges moments
// later. The former one-shot Gets did exactly that; polling with a dwell rides
// through the reboot the way the components' chainsaw health-check siblings
// (retry-until-timeout, 5m) already do, hardened with a continuous-pass window
// so a check cannot pass on a momentary lull between reboots.
const (
	// GPUReadinessPollInterval is the sleep between readiness-signal samples.
	GPUReadinessPollInterval = 10 * time.Second

	// GPUReadinessStabilityWindow is how long a signal must report healthy
	// continuously before the check passes, absorbing the flaps a reboot
	// introduces.
	GPUReadinessStabilityWindow = 60 * time.Second

	// GPUReadinessTimeout bounds a single check's poll loop. Sized to ride
	// through a single tuning reboot (GPU node down + rejoin + kubelet ready,
	// ~5m) plus the stability window, with margin — while staying well under
	// CheckExecutionTimeout so the subsequent chainsaw asserts still fit the
	// phase budget. Convergence spanning multiple reboots is absorbed by the
	// UAT readiness gate's outer retry loop, which re-runs the phase.
	GPUReadinessTimeout = 8 * time.Minute
)

// Chainsaw assertion configuration for component health checks.
const (
	// ChainsawAssertTimeout is the fallback per-Test budget for the
	// in-process chainsaw runner when a health check YAML omits
	// spec.timeouts.assert. The runner caps each Test under a single
	// context.WithTimeout(ctx, effectiveTimeout) where effectiveTimeout
	// is the YAML's spec.timeouts.assert if set, otherwise this value.
	// Every in-tree check currently sets timeouts.assert (5m), so this
	// 6m default only kicks in for Tests that don't declare one.
	// Replaced the prior "outer timeout for the chainsaw binary
	// process" role; #1236 removed the binary entirely.
	ChainsawAssertTimeout = 6 * time.Minute

	// ChainsawMaxParallel is the maximum number of concurrent assertion
	// runs during component health checks.
	ChainsawMaxParallel = 4

	// AssertRetryInterval is the polling interval between health check
	// assertion retries. Assertions are retried at this interval until
	// they pass or the ChainsawAssertTimeout expires.
	AssertRetryInterval = 5 * time.Second

	// AbsentResourceGracePeriod bounds how long a health-check assertion
	// retries a resource that does not exist at all (the fetch returns
	// ErrCodeNotFound). A resource that is missing entirely — wrong
	// namespace, never installed — will not appear by waiting out the full
	// ChainsawAssertTimeout, and retrying it for minutes holds one of the
	// ChainsawMaxParallel worker slots and starves healthy components behind
	// it (and can push the check past the Job's activeDeadlineSeconds, which
	// surfaces as an opaque "other" status instead of a clean failure).
	//
	// This grace bounds ONLY the entirely-absent (NotFound) case. A resource
	// that EXISTS but is not yet ready returns a shape-mismatch error
	// (ErrCodeInternal), and a transient API failure returns
	// ErrCodeUnavailable — both keep the full ChainsawAssertTimeout so slow
	// but healthy rollouts are not failed prematurely. The grace allows brief
	// creation lag (a resource that appears within the window switches to the
	// full readiness budget) while failing permanently-absent resources fast.
	AbsentResourceGracePeriod = 30 * time.Second

	// JobEnvelopeMargin is the headroom added on top of ChainsawAssertTimeout
	// when computing the validator Job's outer activeDeadlineSeconds and the
	// expected-resources catalog timeout. Chainsaw needs time after the inner
	// assert deadline elapses to terminate the binary process, clean up the
	// temp test directory, and flush log output before the Job's SIGKILL
	// arrives. Without this headroom the binary is killed mid-cleanup and
	// operators see truncated output, masking the actual failure cause.
	//
	// 60s = 30s for the default Pod terminationGracePeriodSeconds (the
	// SIGTERM→SIGKILL window of the expected-resources path) plus 30s
	// headroom for pre-chainsaw helper.VerifyResource iteration and chainsaw
	// startup variance. Unrelated to the validator Job envelope
	// (ValidatorJobDeadlineHeadroom), which is sized from its own graces. Tune upward if chainsaw output
	// truncation is observed in CI runs.
	JobEnvelopeMargin = 60 * time.Second
)

// Readiness gate (deploy-time) configuration drives the `gate` CLI Job the
// bundler emits for components that ship a readiness.yaml (see #904). The gate
// re-runs the component's chainsaw Test in a poll loop until it passes
// continuously for the stability window, or the max-wait deadline elapses.
const (
	// ReadinessGateExecTimeout bounds a single chainsaw exec inside the gate's
	// poll loop. It only needs to cover one assert pass (the test's own
	// spec.timeouts.assert), not the whole convergence — the gate owns the
	// outer retry loop via ReadinessGateMaxWait.
	ReadinessGateExecTimeout = 2 * time.Minute

	// ReadinessGatePollInterval is the sleep between gate evaluations.
	ReadinessGatePollInterval = 10 * time.Second

	// ReadinessGateStabilityWindow is the continuous-pass duration the gate
	// requires before declaring readiness, absorbing transient flaps in a
	// CRD's status during rollout.
	ReadinessGateStabilityWindow = 30 * time.Second

	// ReadinessGateMaxWait is the gate's deadline — the single knob that owns
	// how long a deploy blocks on component readiness. Sized for the slowest
	// component gated today (gpu-operator, whose operand rollout — driver,
	// toolkit, and device-plugin across every GPU node — can exceed an hour
	// on a large cluster). The gate exits non-zero if this elapses before
	// readiness.
	ReadinessGateMaxWait = 90 * time.Minute

	// ReadinessGateHelmTimeoutBuffer is added to ReadinessGateMaxWait to derive
	// the helm --timeout for the gate's install. Helm cannot wait
	// indefinitely — --wait/--wait-for-jobs is bounded by --timeout (default
	// 5m; --timeout 0 is not infinite) — so the bundler sets
	// helm --timeout = ReadinessGateMaxWait + this buffer. Large enough that
	// helm never preempts the gate, small enough to still surface a genuinely
	// hung gate process shortly after its own deadline.
	ReadinessGateHelmTimeoutBuffer = 5 * time.Minute

	// ReadinessGateActiveDeadlineBuffer is added to ReadinessGateMaxWait to
	// derive the gate Job's activeDeadlineSeconds, which bounds the Job even
	// when its pod never schedules or never starts, so the gate's own deadline
	// never runs. Argo CD has no other bound on the sync. It must stay below
	// ReadinessGateHelmTimeoutBuffer so the Job, not helm --timeout, reports
	// the failure under the Helm deployer.
	ReadinessGateActiveDeadlineBuffer = 3 * time.Minute

	// ReadinessGateBackoffLimit is the Kubernetes Job backoffLimit for the gate
	// Job. The gate CLI handles its own retry loop internally; this limit
	// absorbs transient pod disruption (drain, evict, OOM) by allowing the Job
	// controller to create a fresh pod without failing the deploy outright.
	ReadinessGateBackoffLimit = 6
)

// Conformance test timeouts for DRA and gang scheduling validation.
const (
	// CheckExecutionTimeout is the parent context timeout for checks running
	// inside a K8s Job. Must be long enough for the slowest behavioral check
	// and shorter than the catalog's own check timeout (AICR_CHECK_TIMEOUT) —
	// not the Job's activeDeadlineSeconds, which adds
	// ValidatorJobDeadlineHeadroom on top of that check timeout.
	//
	// The ceiling is set by the cold-start inference benchmark, which runs
	// the following phases serially under the parent ctx:
	//   InferenceNamespaceTerminationWait ( 5m, prior run's namespace drain)
	// + ModelCachePopulateTimeout         (13m, model-cache populate: cold image
	//                                           pull + download — on by default)
	// + InferenceWorkloadReadyTimeout     (10m, image pull + worker model load)
	// + InferenceRouteAcceptTimeout       (30s, gateway-epp HTTPRoute accepted)
	// + InferenceHealthTimeout            ( 5m, endpoint readiness probe)
	// + InferencePerfPodTimeout           ( 5m, AIPerf pod scheduling)
	// + InferencePerfJobTimeout           (15m, AIPerf benchmark runtime)
	// ──────────────────────────────────────
	// = 53.5m worst-case phase sum; 55m ceiling gives 1.5m headroom for slow
	//   image registries and slog/K8s API round-trips between phases.
	// This is the fallback for a standalone validator invocation; normal runs
	// use the larger inference-perf catalog `timeout` (AICR_CHECK_TIMEOUT, 65m),
	// which also accounts for the cache-populate phase. Deferred cleanup
	// (K8sCleanupTimeout, ~30s) runs under a fresh context.Background and does
	// not consume this budget.
	CheckExecutionTimeout = 55 * time.Minute

	// DRATestPodTimeout is the timeout for the DRA test pod to complete.
	// The pod runs a simple CUDA device check but may need time for image pull.
	DRATestPodTimeout = 5 * time.Minute

	// TrainJobReconcileTimeout bounds the robust-controller reconciliation
	// case: a valid TrainJob on the default ClusterTrainingRuntime must reach
	// Complete=True within it, matching the 3-minute reconcile bound of the
	// upstream TestRobustCRDControllerOperation.
	TrainJobReconcileTimeout = 3 * time.Minute

	// TrainJobReconcilePollInterval is the interval between TrainJob status
	// reads while waiting for the reconciliation verdict.
	TrainJobReconcilePollInterval = 5 * time.Second

	// GangPositiveCompletionTimeout bounds the gang-scheduling positive case:
	// a fitting CPU-only PodGroup must have every member Succeeded within it,
	// matching the 2-minute Complete bound of the upstream TestGangScheduling.
	GangPositiveCompletionTimeout = 2 * time.Minute

	// SlurmAccountingRecordTimeout bounds the eventual-consistency window
	// between a completed Slurm job and its appearance in sacct via SlurmDBD.
	SlurmAccountingRecordTimeout = 2 * time.Minute

	// SlurmAccountingRecordPollInterval is the delay between sacct queries
	// while waiting for the completed job record to reach the accounting store.
	SlurmAccountingRecordPollInterval = 5 * time.Second
)

// AI service metrics conformance validation (CNCF ai_service_metrics): a CPU
// stub workload exposes a request counter, the check configures the recipe's
// Prometheus to scrape it, sends a fixed number of requests and requires the
// collected counter to rise by exactly that number.
const (
	// AIServiceMetricsWorkloadReadyTimeout bounds the stub workload's
	// readiness (image pull plus readiness probe).
	AIServiceMetricsWorkloadReadyTimeout = 3 * time.Minute

	// AIServiceMetricsCollectionTimeout bounds each wait for the monitoring
	// system to collect the stub's series: once for the baseline before
	// traffic and once for the raised counter after it. Covers several
	// AIServiceMetricsScrapeInterval periods plus ingestion delay.
	AIServiceMetricsCollectionTimeout = 3 * time.Minute

	// AIServiceMetricsPollInterval is the interval between Prometheus
	// queries while waiting for a collection.
	AIServiceMetricsPollInterval = 10 * time.Second

	// AIServiceMetricsScrapeInterval is the scrape interval the check sets
	// on the ServiceMonitor it creates for its stub workload.
	AIServiceMetricsScrapeInterval = 15 * time.Second

	// AIServiceMetricsRequestCount is the exact number of requests the check
	// sends through the stub's Service; the collected counter must rise by
	// exactly this many.
	AIServiceMetricsRequestCount = 10
)

// HPA behavioral test timeouts (CNCF pod_autoscaling): a Deployment of
// accelerator pods serving a per-pod gauge is scaled by an HPA on that gauge
// through the custom metrics API, in baseline, negative-control, scale-up and
// scale-down phases.
const (
	// HPAWorkloadReadyTimeout bounds the baseline accelerator pod becoming
	// Running and Ready (image pull, device injection, readiness probe).
	HPAWorkloadReadyTimeout = 3 * time.Minute

	// HPAMetricTimeout bounds each wait for a metric change to be reported by
	// the custom metrics API for every expected pod (a scrape and the
	// adapter's query after the change is pushed to the pods, or kubelet
	// ConfigMap propagation for a pod the push did not reach), and the HPA's
	// first reconcile on the metric.
	HPAMetricTimeout = 3 * time.Minute

	// HPAScaleTimeout bounds the HPA deciding on the raised metric and, after
	// it has, the new accelerator pods becoming Running and Ready.
	HPAScaleTimeout = 3 * time.Minute

	// HPAScaleDownTimeout bounds the scale-down after the lowered metric is
	// reported, including the HPAScaleDownStabilization window and the HPA
	// controller's sync period.
	HPAScaleDownTimeout = 4 * time.Minute

	// HPAScaleDownStabilization is the scale-down stabilization window set on
	// the test HPA (behavior.scaleDown.stabilizationWindowSeconds).
	HPAScaleDownStabilization = time.Minute

	// HPANegativeControlWindow is how long the HPA must keep deciding on one
	// replica while the metric is below target: several 15s sync periods.
	HPANegativeControlWindow = time.Minute

	// HPAMetricUnreadableGrace bounds how long the negative control
	// tolerates the HPA reporting it cannot read its metric
	// (FailedGetPodsMetric) while the Deployment stays at one replica: one
	// failed 15s sync period plus poll slack, enough to ride out a brief
	// aggregated-API outage without hiding a metric that stays unreadable.
	HPAMetricUnreadableGrace = 30 * time.Second

	// HPAPollInterval is the interval for observing the HPA, the Deployment,
	// its pods and the custom metrics API during the behavioral test.
	HPAPollInterval = 5 * time.Second

	// HPAScrapeInterval is the scrape interval the check sets on the
	// PodMonitor it creates for its metric-serving pods.
	HPAScrapeInterval = 15 * time.Second

	// HPAMetricPushTimeout bounds delivering one metric change to one Ready
	// workload pod through the API server's pod proxy, retries included.
	// A pod that has not accepted the value by then is left to the kubelet's
	// ConfigMap resync, which HPAMetricTimeout covers.
	HPAMetricPushTimeout = 15 * time.Second

	// HPAMetricPushRequestTimeout bounds each step of delivering a metric
	// change: the push-target read as a whole (the HPA, the Deployment and
	// the workload pods), one pod proxy call, or one re-read of a pod that
	// did not accept the value.
	HPAMetricPushRequestTimeout = 5 * time.Second

	// MetricsAPIWarmupTimeout bounds the retry while the aggregated custom
	// metrics API warms up: prometheus-adapter registers its APIService
	// before it is available, so a single-shot discovery right after the
	// deployment phase can race that window.
	MetricsAPIWarmupTimeout = 60 * time.Second
)

// Inference gateway traffic conformance validation (CNCF ai_inference): two
// CPU backends and one HTTPRoute on the recipe's Gateway, probed from a pod
// with header-matched and weighted requests. Weights, request counts,
// tolerance, rounds and consecutive successes follow the upstream
// TestGatewayAPIInference, which takes them from the Gateway API
// HTTPRouteWeight conformance test.
const (
	// GatewayTrafficBackendReadyTimeout bounds both backend Deployments
	// becoming available (image pull plus readiness probe).
	GatewayTrafficBackendReadyTimeout = 3 * time.Minute

	// GatewayTrafficRouteAcceptTimeout bounds the HTTPRoute reporting
	// Accepted and ResolvedRefs for the recipe's Gateway.
	GatewayTrafficRouteAcceptTimeout = 2 * time.Minute

	// GatewayTrafficRouteReadyWindow is how long the probe pod waits for the
	// accepted route to serve from the data plane before it starts counting:
	// GatewayTrafficConsecutive consecutive header and default requests must
	// each reach a test backend.
	GatewayTrafficRouteReadyWindow = 2 * time.Minute

	// GatewayTrafficProbeTimeout bounds the probe pod from creation to a
	// terminal phase: the readiness window, the header rounds and the
	// weighted rounds.
	GatewayTrafficProbeTimeout = 6 * time.Minute

	// GatewayTrafficHeaderRequests is the number of requests sent with the
	// canary header; every one must reach the alternate backend.
	GatewayTrafficHeaderRequests = 20

	// GatewayTrafficRequests is the number of unmatched requests per weighted
	// round.
	GatewayTrafficRequests = 500

	// GatewayTrafficPrimaryWeight and GatewayTrafficAlternateWeight are the
	// HTTPRoute backend weights of the default rule.
	GatewayTrafficPrimaryWeight   = 70
	GatewayTrafficAlternateWeight = 30

	// GatewayTrafficRounds bounds the header and the weighted rounds; the
	// probe stops at the first header round with no error and the first
	// weighted round within tolerance.
	GatewayTrafficRounds = 10

	// GatewayTrafficConsecutive is the number of consecutive routed request
	// pairs the probe needs before it counts.
	GatewayTrafficConsecutive = 3

	// GatewayTrafficTolerance is the allowed deviation of the primary
	// backend's share from its weight, as a fraction (5 percentage points).
	GatewayTrafficTolerance = 0.05
)

// Prometheus Operator monitor loading, shared by the conformance checks that
// create a ServiceMonitor or PodMonitor and wait for the recipe's Prometheus
// to collect from it (ai_service_metrics, pod_autoscaling).
const (
	// PrometheusMonitorLoadTimeout bounds the wait for a monitor the check
	// created to appear among Prometheus's configured scrape pools.
	// prometheus-operator reconciles the Prometheus configuration on its own
	// schedule (gaps of about three minutes were observed, #3671) and
	// Prometheus then reloads it; the collection waits start only once the
	// monitor is loaded, so they measure scraping, not reconciliation.
	PrometheusMonitorLoadTimeout = 5 * time.Minute
)

// Karpenter behavioral test timeouts for conformance validation.
const (
	// KarpenterNodeTimeout is the timeout for Karpenter to provision KWOK nodes.
	KarpenterNodeTimeout = 3 * time.Minute

	// KarpenterPollInterval is the interval for polling Karpenter node provisioning.
	KarpenterPollInterval = 10 * time.Second
)

// Gang scheduling co-scheduling validation.
const (
	// CoScheduleWindow is the maximum time span between PodScheduled timestamps
	// for gang-scheduled pods. If pods are scheduled further apart than this,
	// they are not considered co-scheduled.
	CoScheduleWindow = 30 * time.Second

	// GangNegativeWindow is how long the gang-scheduling negative case watches
	// a non-fitting PodGroup: no member may bind or run for the whole window.
	// Matches the upstream TestGangScheduling default verification window.
	GangNegativeWindow = 30 * time.Second
)

// Kubeflow Trainer install timeouts for NCCL performance validation.
const (
	// TrainerCRDEstablishedTimeout is the time to wait for Kubeflow Trainer CRDs
	// to reach the Established condition after installation.
	TrainerCRDEstablishedTimeout = 2 * time.Minute

	// TrainerControllerReadyTimeout is the time to wait for the Kubeflow Trainer
	// controller-manager Deployment to have at least one ready replica after
	// installation. Widened from 2m to 3m: on cold start the cert-controller
	// sidecar's webhook-cert get-or-create can race a not-yet-synced informer
	// cache, producing a resourceVersion conflict that the sidecar's own
	// reconcile loop retries and self-heals from unassisted. This is expected
	// behavior under cert-controller's optimistic-concurrency retry, not a
	// defect in Trainer or in this validator — but each retry adds latency
	// that could otherwise push first-ready past a tighter budget.
	TrainerControllerReadyTimeout = 3 * time.Minute

	// TrainerInstallPollInterval is the sleep between checks that a
	// recipe-declared Kubeflow Trainer installation has become complete. The
	// benchmark polls rather than failing on the first incomplete read, because a
	// CRD that is present but not yet Established — or a controller Deployment
	// that has not appeared — is an ordinary rollout state, not a failed deploy.
	TrainerInstallPollInterval = 5 * time.Second

	// NCCLTrainJobTimeout is the maximum time to wait for the NCCL all-reduce TrainJob to complete.
	NCCLTrainJobTimeout = 30 * time.Minute

	// NCCLStaleNamespacePruneAge is how old a leftover aicr-nccl-perf-* namespace
	// must be before the best-effort prune in runNCCLTrainJob deletes it. Sized
	// well past NCCLTrainJobTimeout so a namespace still owned by an in-progress
	// sibling variant, or a run that is simply slow, is never touched.
	NCCLStaleNamespacePruneAge = 2 * NCCLTrainJobTimeout

	// NCCLExecutionLockStaleAge is how long an unrenewed run execution lock
	// (see claimNCCLExecutionLock) is honored before a new caller may take
	// it over. It only needs to cover the gaps between renewals, not the
	// full run, since a live pod protects the namespace on its own via
	// verifyNCCLNamespaceNotLive regardless of lock staleness. Kept short
	// so a retry after a hard kill isn't stuck waiting out
	// NCCLStaleNamespacePruneAge instead.
	NCCLExecutionLockStaleAge = 20 * time.Minute

	// NCCLLauncherPodTimeout is the maximum time to wait for the NCCL launcher pod to be created.
	// A runtime whose launcher declares a JobSet dependsOn on the workers creates
	// it only once every worker is Ready, so this also covers worker image pull
	// and any runtime sshd install. Kept under NCCLExecutionLockStaleAge.
	NCCLLauncherPodTimeout = 15 * time.Minute

	// NCCLTrainerArchiveDownloadTimeout is the timeout for downloading the Kubeflow Trainer
	// source archive from GitHub. The archive is several MB, so a longer timeout than the
	// standard HTTPClientTimeout is appropriate.
	NCCLTrainerArchiveDownloadTimeout = 5 * time.Minute

	// TrainJobAdmissionRetryTimeout bounds retrying the NCCL TrainJob create when the
	// Kubeflow Trainer validating webhook rejects it because the webhook's informer cache
	// has not yet observed the just-created TrainingRuntime. waitForTrainingRuntime already
	// confirms the runtime is visible at the API server, but the webhook validates runtimeRef
	// against a separate lister that lags that strongly-consistent read — a freshness the
	// client cannot observe. This bounds how long we let the webhook cache catch up.
	TrainJobAdmissionRetryTimeout = 1 * time.Minute

	// NCCLResourceRecreateWait bounds waitForResourceGone in createUnstructured's
	// same-run TrainJob reclaim. A controller-serviced finalizer (Trainer v2 /
	// JobSet ownership) can hold the delete for a while, so this gets its own
	// bound instead of the much shorter DiagnosticTimeout used for the rest of
	// createUnstructured's calls.
	NCCLResourceRecreateWait = 5 * time.Minute

	// CRECertificationTimeout is AICR's wait budget for a Cluster Readiness
	// Engine Certification to reach Succeeded or Failed. The same duration is
	// written on spec.timeoutPerJob, but that is a backstop against a job left
	// running forever, not a deadline matched to this one: CRE starts the
	// per-job clock when the workload is first observed running, and starts it
	// over when a workload is replaced, while AICR's starts at creation. CRE's
	// bound can therefore fire well after AICR gives up, which is why teardown
	// confirms the workloads stopped rather than trusting it.
	CRECertificationTimeout = 30 * time.Minute

	// CRECertificationDeleteTimeout bounds the removal of the Certification
	// object itself. The shorter DiagnosticTimeout would expire while the CR is
	// still held by finalizers.
	CRECertificationDeleteTimeout = 5 * time.Minute

	// CRECertificationTeardownTimeout bounds the whole teardown: removing the
	// Certification and then confirming the TrainJobs and GPU pods it started
	// are gone. It must outlast CRE's own drain barrier, which waits up to five
	// minutes for workload pods to exit and then proceeds regardless
	// (podDrainGracePeriod in pkg/controller/pod_drain.go), plus the
	// termination grace of the multi-node GPU pods left behind.
	CRECertificationTeardownTimeout = 10 * time.Minute

	// CREMeasurementFinalizeTimeout bounds the wait for CRE to finalize a
	// BandwidthMeasurement or GoodputMeasurement after its Job succeeded.
	// Certification success does not imply the measurement is final: CRE marks
	// the Job Succeeded first and only then performs the final log read, which
	// it retries for as long as the measurement's own measurementTimeout (5m by
	// default, and never less than two minutes) before completing as
	// LogsUnavailable. Sized to that retry window, because expiry here fails
	// the check rather than falling back to the provisional results.
	CREMeasurementFinalizeTimeout = 5 * time.Minute

	// CREOrphanReclaimAge is how old an AICR-labeled Certification must be
	// before a later run treats it as abandoned and tears it down. A validator
	// pod killed mid-run never runs its deferred teardown, and the names carry
	// a nonce, so the only way the GPUs come back is for a subsequent run to
	// reclaim what it finds.
	//
	// The sum of every phase a live run is allowed, so nothing still in
	// progress can reach this age. That matters because two validators can
	// share a namespace, and a sweep that is merely "old enough" would delete
	// a healthy concurrent run's Certification.
	CREOrphanReclaimAge = CRECertificationTimeout +
		CREMeasurementFinalizeTimeout +
		CRECertificationTeardownTimeout
)

// Inference performance validation timeouts.
const (
	// InferenceHealthTimeout is the maximum time to wait for the inference
	// endpoint to start serving real requests before running the benchmark.
	// Readiness is determined by a real /v1/chat/completions probe — a /health
	// 200 is insufficient because the frontend serves /health before backend
	// workers register.
	InferenceHealthTimeout = 5 * time.Minute

	// InferenceHealthPollInterval is the polling interval for the readiness
	// probe described on InferenceHealthTimeout.
	InferenceHealthPollInterval = 10 * time.Second

	// InferenceRouteAcceptTimeout bounds the wait for the Gateway to report an
	// Accepted condition on the benchmark's HTTPRoute (gateway-epp routing
	// only). A rejection fails the run at once with the listener's reason
	// instead of as a readiness timeout; a route still without a condition
	// when the wait expires proceeds to the readiness probe.
	InferenceRouteAcceptTimeout = 30 * time.Second

	// InferenceEndpointProbeTimeout is the per-request timeout for the readiness
	// probe's chat-completion against the inference endpoint. It must exceed the
	// cold-start first-token latency: a fresh worker captures CUDA graphs / JIT-
	// warms kernels on its first inference, which was measured at ~40s and can
	// reach 60-90s on some GPUs (e.g. RTX PRO 6000). The generic 30s
	// HTTPClientTimeout canceled that legitimate first request, so the probe
	// never saw a success and the phase failed before AIPerf (which has its own
	// warmup) could start. 120s clears observed cold-start with margin while
	// still fitting several polls inside InferenceHealthTimeout.
	InferenceEndpointProbeTimeout = 120 * time.Second

	// InferencePerfJobTimeout is the maximum time for the AIPerf benchmark Job
	// to complete. AIPerf with 100 requests at concurrency 16 typically finishes
	// in a few minutes; this provides headroom for model loading and warmup.
	InferencePerfJobTimeout = 15 * time.Minute

	// InferencePerfPodTimeout is the maximum time to wait for the AIPerf pod
	// to be created and scheduled.
	InferencePerfPodTimeout = 5 * time.Minute

	// InferenceWorkloadReadyTimeout is the maximum time to wait for the
	// DynamoGraphDeployment to reach the "successful" state. Includes image
	// pull, model loading, and health check readiness for all workers.
	InferenceWorkloadReadyTimeout = 10 * time.Minute

	// ModelCachePopulateTimeout bounds the one-time model-cache populate Job (a
	// cold vLLM/cache image pull plus the first-ever Hugging Face snapshot
	// download into the PVC). It is deliberately larger than, and separate from,
	// InferenceWorkloadReadyTimeout: the populate Job pays a cold image pull *and*
	// a multi-GB anonymous download, so sharing the 10m workload-ready budget made
	// it flake on slow-pull / throttled-download nights (issue #1859). Providing
	// the optional HF token (already wired into the populate Job) removes the
	// anonymous-download throttling; this larger budget covers the pull + download
	// even without it. Sized to keep the inference sequential worst case under
	// CheckExecutionTimeout (asserted in timeouts_test.go).
	ModelCachePopulateTimeout = 13 * time.Minute

	// InferenceNamespaceTerminationWait is the maximum time to wait for a
	// prior run's benchmark namespace to finish terminating before a new run
	// re-creates it. Dynamo CRs with finalizers can hold the namespace in
	// Terminating state for 2-3 minutes while cascade deletion propagates;
	// waiting avoids the "... forbidden: ... because it is being terminated"
	// race on subsequent resource creates.
	InferenceNamespaceTerminationWait = 5 * time.Minute
)

// Deployment and pod scheduling test timeouts for conformance validation.
const (
	// PodScheduleTimeout is the timeout for waiting for test pods to be scheduled
	// on Karpenter-provisioned nodes after the HPA scales up.
	PodScheduleTimeout = 2 * time.Minute
)

// Pod operation timeouts for validation and agent operations.
const (
	// PodWaitTimeout is the maximum time to wait for pod operations to complete.
	PodWaitTimeout = 10 * time.Minute

	// PodPollInterval is the interval for polling pod status.
	// Used in legacy polling code (to be replaced with watch API in Phase 3).
	PodPollInterval = 500 * time.Millisecond

	// ValidationPodTimeout is the timeout for validation pod operations.
	ValidationPodTimeout = 10 * time.Minute

	// DiagnosticTimeout is the timeout for collecting diagnostic information.
	DiagnosticTimeout = 2 * time.Minute

	// PodReadyTimeout is the timeout for waiting for pods to become ready.
	PodReadyTimeout = 2 * time.Minute

	// PreflightCleanupTimeout bounds the best-effort probe-pod delete in
	// deferred validator preflight cleanup paths, which run with
	// context.Background() so they still fire after the parent context
	// has been canceled.
	PreflightCleanupTimeout = 30 * time.Second
)

// ConfigMapMaxBytes is the most the values of one ConfigMap may total (the
// API server's limit of 1 MiB; keys are not counted). The validation input is checked against
// it before validator Jobs launch.
const ConfigMapMaxBytes = 1 << 20

// Scale scenario bounds (ADR-033). A scale scenario deliberately disrupts
// running workloads, so its destructive surface is capped in the catalog
// rather than left to the runner: the cap is the offline gate every caller
// shares, and a scenario rejected here can never reach a cluster.
const (
	// ScaleMaxDisruptiveActions is the most disruptive actions one scale
	// scenario may declare. The ConfigMap limit alone would admit roughly
	// twenty thousand, which is a workload roll with no rate limit and a
	// preflight block no operator can read.
	ScaleMaxDisruptiveActions = 64

	// ScaleMaxNameLength bounds a componentRef or object name in a scale
	// entry at the RFC 1123 subdomain limit the API server enforces, so an
	// unusable name is rejected offline rather than at the first call.
	ScaleMaxNameLength = 253

	// ScaleEnvironmentMaxBytes bounds the environment a scale run records
	// verbatim. It is one line naming the cluster a claim was measured on,
	// read beside the result, and it reaches a CTRF report and in time a
	// signed predicate — so it is a label, not a description.
	ScaleEnvironmentMaxBytes = 256
)

// Scale runner bounds, read inside the scale validator image (ADR-033). They
// bound what the pinned load generator is allowed to do and how long the
// check spends on work that is not the load itself.
const (
	// ScaleRunnerQPS is the client-side request rate the load runner uses
	// when a scenario's load block names none. It matches the runner's own
	// documented default, so an unset value behaves the same whether the
	// rate is rendered or left out.
	ScaleRunnerQPS = 20

	// ScaleRunnerBurst is the burst that pairs with ScaleRunnerQPS, on the
	// same reasoning.
	ScaleRunnerBurst = 20

	// ScaleRunnerMaxJobs is the most load jobs one scenario's runner
	// configuration may declare. A scenario is one measured thing; a
	// configuration with dozens of jobs is a program, and nothing in the
	// result model could attribute an observation to one of them.
	ScaleRunnerMaxJobs = 8

	// ScaleRunnerMaxObjects is the most object templates one load job may
	// declare, on the same reasoning as ScaleRunnerMaxJobs.
	ScaleRunnerMaxObjects = 8

	// ScaleRunnerMaxIterations bounds a load job's iteration count. It is
	// the one number that decides how much the run creates, so it is capped
	// in the runner as well as described in the catalog.
	ScaleRunnerMaxIterations = 100000

	// ScaleRunnerMaxReplicas bounds one object template's replica count
	// within a single iteration, on the same reasoning.
	ScaleRunnerMaxReplicas = 1000

	// ScaleRunnerMaxTotalObjects bounds what one scenario creates in all,
	// across every job, iteration, object template and replica. The
	// per-field caps multiply: at their individual limits a scenario could
	// ask for billions of objects, which no cluster survives and no
	// scenario means. This is a backstop against that arithmetic, not a
	// sizing policy — a scenario anywhere near it is misdeclared.
	ScaleRunnerMaxTotalObjects = 1000000

	// ScaleRelayMaxLineBytes bounds one relayed line of the load
	// generator's output. It is a memory bound on this process, unrelated
	// to what a scale result may carry: the generator's log is diagnostic
	// and is never parsed.
	ScaleRelayMaxLineBytes = 64 * 1024

	// ScaleLoadSampleTimeout bounds the single measurement window's reads.
	// The window is one instant, so this is a transport bound, not a
	// settling period: a read that needs longer than this did not observe
	// the instant it was asked about.
	ScaleLoadSampleTimeout = 2 * time.Minute

	// ScaleActionTimeout bounds issuing one disruptive action. Issuing is a
	// single patch; waiting for its effect is the observers' job.
	ScaleActionTimeout = 30 * time.Second

	// ScalePrerequisiteTimeout bounds evaluating one scenario prerequisite.
	ScalePrerequisiteTimeout = time.Minute

	// ScaleInPodCleanupTimeout bounds the check's own best-effort deletion
	// of the load it created. It is deliberately short: the container has
	// only its termination grace period, and the orchestrator's inventory,
	// not this deletion, is what the result's cleanup state reports.
	ScaleInPodCleanupTimeout = 20 * time.Second
)

// HTTP response limits for conformance checks.
const (
	// HTTPResponseBodyLimit is the maximum size in bytes for HTTP response bodies
	// read by conformance checks (e.g., Prometheus metric scrapes). Prevents
	// unbounded reads from in-cluster services.
	HTTPResponseBodyLimit = 1 * 1024 * 1024 // 1 MiB

	// MaxErrorBodySize is the maximum size in bytes for HTTP error response bodies.
	// Bounds io.ReadAll on error paths to prevent unbounded memory allocation.
	MaxErrorBodySize = 4096

	// InferenceProbeBodyLimit caps the response read by the inference-perf
	// readiness probe (POST /v1/chat/completions before launching AIPerf).
	// A successful probe with max_tokens=4 is well under 1 KiB; the cap is
	// generous enough for any reasonable OpenAI-compatible frontend yet small
	// enough that a runaway/streaming frontend can't blow memory before the
	// probe gives up.
	InferenceProbeBodyLimit = 8 * 1024 // 8 KiB
)

// DashboardIndexBodyLimit caps the evidence dashboard's data/index.json as
// read by the weekly link check. The live index was 2.9 MB in December 2026
// and grows with each recipe and evidence source.
const DashboardIndexBodyLimit int64 = 16 << 20 // 16 MiB

// Job configuration constants.
const (
	// JobTTLAfterFinished is the time-to-live for completed Jobs.
	// Jobs are kept for debugging purposes before automatic cleanup.
	JobTTLAfterFinished = 1 * time.Hour

	// AgentJobActiveDeadline is the active deadline for K8s agent Jobs.
	// Prevents runaway Jobs from consuming cluster resources indefinitely.
	AgentJobActiveDeadline = 5 * time.Hour
)

// Server size limits.
const (
	// ServerMaxHeaderBytes is the maximum size of request headers (64KB).
	// Prevents header-based attacks.
	ServerMaxHeaderBytes = 1 << 16

	// MaxBundlePOSTBytes is the maximum size in bytes for a bundle POST
	// request body. Bundle bodies carry a fully resolved RecipeResult which
	// can include component values; 8 MiB provides generous headroom while
	// preventing unbounded memory allocation by malicious or buggy clients.
	MaxBundlePOSTBytes int64 = 8 * 1024 * 1024 // 8 MiB

	// MaxRecipePOSTBytes is the maximum size in bytes for recipe / query POST
	// request bodies. Recipe criteria and query selectors are small structured
	// inputs; 1 MiB is well above any legitimate payload while bounding
	// per-request memory.
	MaxRecipePOSTBytes int64 = 1 * 1024 * 1024 // 1 MiB

	// ServerMaxBodyBytes is the default per-request body cap applied as a
	// fallback when a handler does not configure its own MaxBytesReader.
	// Derived from MaxBundlePOSTBytes (the largest legitimate body) so the
	// fallback cannot drift if the bundle limit is ever retuned.
	ServerMaxBodyBytes = MaxBundlePOSTBytes

	// MaxBOMBytes caps the size of an operator-supplied CycloneDX BOM file
	// (the --bom path on `aicr validate --emit-attestation`). Real BOMs for
	// the typical cluster are a few hundred KiB; 8 MiB covers the largest
	// observed surfaces with headroom while bounding an attacker-influenced
	// path (e.g., /proc symlink, NFS mount) before os.ReadFile would
	// allocate the whole file into memory.
	MaxBOMBytes int64 = 8 * 1024 * 1024 // 8 MiB

	// MaxClusterExportBytes caps each file tools/mirror-coverage reads, an
	// `aicr mirror list` document or a `kubectl get pods -o json` export. A
	// pod export runs about 14 KiB per pod, so 1 GiB holds roughly 75,000
	// pods while bounding a path such as /dev/zero before it exhausts memory.
	MaxClusterExportBytes int64 = 1024 * 1024 * 1024 // 1 GiB

	// MaxOpenVEXBytes caps the size of an OpenVEX document read from disk
	// (the `.openvex.json` source that tools/openvex-bind projects onto a
	// platform manifest digest). The committed document is well under
	// 100 KiB even with per-statement impact prose; 1 MiB is generous
	// headroom while bounding an attacker-influenced path before
	// os.ReadFile would allocate the whole file into memory.
	MaxOpenVEXBytes int64 = 1 * 1024 * 1024 // 1 MiB

	// MaxImageMetadataBytes caps one OCI index, manifest or image config blob
	// that tools/image-unpack reads from a local layout. Release image
	// manifests and configs are a few KiB; 4 MiB bounds a corrupt or hostile
	// layout before the blob is decoded.
	MaxImageMetadataBytes int64 = 4 * 1024 * 1024 // 4 MiB

	// MaxConfigBytes caps the size of a user-supplied --config file. Real
	// configs are well under 100 KiB; 1 MiB is generous headroom while
	// preventing a hostile symlink (/proc, FUSE, NFS) from forcing the CLI
	// or server to allocate an unbounded buffer.
	MaxConfigBytes int64 = 1 * 1024 * 1024 // 1 MiB

	// MaxChartYAMLBytes caps the size of a Chart.yaml file that
	// pkg/oci.PackageAndPushHelmChart reads from a caller-supplied
	// SourceDir before pushing as an OCI artifact. Real Chart.yaml
	// files are well under 4 KiB (apiVersion + name + version +
	// maybe dependencies); 1 MiB is generous headroom while bounding
	// an attacker-influenced SourceDir (symlink to /proc, NFS mount,
	// FUSE filesystem) before os.ReadFile would OOM the process.
	MaxChartYAMLBytes int64 = 1 * 1024 * 1024 // 1 MiB

	// MaxChecksumFileBytes caps the size of a bundle checksums.txt file.
	// One entry is ~80 bytes; 1 MiB allows ~12k entries — well above any
	// realistic bundle while bounding attacker-influenced inputs at the
	// verifier/checksum read paths.
	MaxChecksumFileBytes int64 = 1 * 1024 * 1024 // 1 MiB

	// MaxAttestationFileBytes caps the size of in-bundle attestation
	// artifacts (binary attestation, intoto statements) that are copied
	// into the output and signed. Real attestations are tens of KiB;
	// 10 MiB matches MaxSigstoreBundleSize for parity across signed
	// supply-chain artifacts.
	MaxAttestationFileBytes int64 = 10 * 1024 * 1024 // 10 MiB

	// MaxBundleInfoBytes caps the size of a bundle's bundle-info.yaml, on
	// write as well as on read, so an oversize record is refused before it
	// ships rather than on the consumer's side. The record is a build stamp
	// plus one entry per emitted release,
	// bounded in practice by the 999-folder NNN- prefix limit; 1 MiB is
	// orders of magnitude above a real one and matches MaxChecksumFileBytes
	// for parity across bundle-root metadata reads.
	MaxBundleInfoBytes int64 = 1 * 1024 * 1024 // 1 MiB

	// MaxBundleValuesBytes caps a single rendered per-release values file read
	// back out of a bundle. The largest the shipped registry produces is the
	// gpu-operator's, at roughly 6 KiB; 1 MiB matches MaxBundleInfoBytes for
	// parity across bundle reads. The bound matters because the file arrives
	// from an OCI registry or a GitOps clone alongside the record naming it.
	MaxBundleValuesBytes int64 = 1 * 1024 * 1024 // 1 MiB

	// MaxBundleManifestAliasedNodes caps the YAML nodes that a walk of one
	// rendered manifest read back out of a bundle reaches through aliases,
	// across all of its documents. No manifest a component ships uses an
	// anchor, and the heaviest anchor use in the repository reaches about
	// 200 nodes. The cap is some 500 times that, so it stops only alias
	// fan-out, where a few hundred bytes reach millions of nodes.
	MaxBundleManifestAliasedNodes = 100_000

	// MaxManifestFileBytes caps the size of an in-bundle manifest.json
	// file read by the verifier. A manifest entry is ~150 bytes (path +
	// size + sha256); 1 MiB allows ~6k entries — well above any realistic
	// bundle while bounding an attacker-influenced bundle root (extracted
	// from an untrusted archive, symlink-rich tarball) before os.ReadFile
	// would allocate the whole file into memory.
	MaxManifestFileBytes int64 = 1 * 1024 * 1024 // 1 MiB

	// MaxPublicKeyPEMBytes caps the size of a local PEM public-key file passed
	// to `aicr verify --key` (#1152). A PEM-encoded ECDSA P-256 or RSA-4096
	// public key is well under 2 KiB; 64 KiB is generous headroom while
	// bounding an attacker-influenced --key path (symlink to /proc, NFS mount,
	// FUSE filesystem) before the bytes are read into memory.
	MaxPublicKeyPEMBytes int64 = 64 * 1024 // 64 KiB

	// MaxTrustedRootBytes caps the size of a user-supplied Sigstore
	// trusted_root.json passed to `aicr verify --trust-root`. A real trusted
	// root is a few KB; 1 MiB is generous headroom while bounding an
	// attacker-influenced path (a /proc symlink, an NFS mount) so it cannot
	// OOM the process the way os.ReadFile would.
	MaxTrustedRootBytes int64 = 1 * 1024 * 1024 // 1 MiB

	// MaxSigningConfigBytes caps the size of a user-supplied Sigstore
	// signing_config.json passed to `aicr bundle --signing-config` (#1650). A
	// real signing config is a few KB; 1 MiB is generous headroom while bounding
	// an attacker-influenced path (a /proc symlink, an NFS mount) so it cannot
	// OOM the process the way sigstore-go's bare os.ReadFile would.
	MaxSigningConfigBytes int64 = 1 * 1024 * 1024 // 1 MiB

	// MaxExternalDataFileBytes caps the size of recipe/registry data files
	// read from the external data directory by LayeredDataProvider. This is
	// the single source of truth for the external-data size limit:
	// LayeredProviderConfig.MaxFileSize falls back here when zero, and
	// readExternalFile uses it when its caller passes a non-positive
	// bound. Bounds attacker-controlled file content when a network mount
	// swaps a file between walk-time validation and the read at
	// consumption time.
	MaxExternalDataFileBytes int64 = 10 * 1024 * 1024 // 10 MiB
)

// Server-wide handler defaults.
const (
	// ServerHandlerTimeout is the default per-request handler timeout used
	// by the timeout middleware. Acts as the server-wide upper bound:
	// per-handler context.WithTimeout calls (RecipeHandlerTimeout,
	// BundleHandlerTimeout, ...) must be ≤ this value, otherwise
	// context.WithTimeout's smaller-of-two semantic silently clamps them.
	// Sized for the longest handler (BundleHandlerTimeout = 60s) with
	// headroom for error-path response writing.
	ServerHandlerTimeout = 90 * time.Second

	// ServerRateLimitWindow is the rate-limit window length advertised to
	// clients via X-RateLimit-Reset. Mirrors the limiter's per-second model.
	ServerRateLimitWindow = 1 * time.Second
)

// Server rate limiting constants.
const (
	// ServerDefaultRateLimit is the default requests per second for the rate limiter.
	ServerDefaultRateLimit = 100

	// ServerDefaultRateLimitBurst is the maximum burst size for the rate limiter.
	ServerDefaultRateLimitBurst = 200

	// ServerRetryAfterSeconds is the Retry-After header value when rate limited.
	ServerRetryAfterSeconds = "1"
)

// Server listen address and env-var override names.
const (
	// ServerDefaultPort is the default TCP port the API server binds on.
	// Override via the PORT environment variable. Matches the convention
	// used by Cloud Run, App Engine, Heroku, and the project's published
	// K8s deployment manifests, so renaming would be a breaking surface
	// change for documented operators.
	ServerDefaultPort = 8080

	// EnvServerPort is the environment variable that overrides
	// ServerDefaultPort.
	EnvServerPort = "PORT"

	// EnvServerShutdownTimeoutSeconds is the environment variable that
	// overrides ServerShutdownTimeout (value parsed as seconds).
	EnvServerShutdownTimeoutSeconds = "SHUTDOWN_TIMEOUT_SECONDS"

	// ServerDefaultBindAddress is the default listen address for aicrd.
	// Empty means bind every interface — required for Kubernetes deployment
	// because kubelet probes (livenessProbe/readinessProbe httpGet) dial
	// the pod IP directly, kube-proxy routes Service traffic to the pod IP,
	// and Cloud Run / Fargate style runtimes route inbound requests to the
	// container's advertised interface. A loopback-only default would
	// CrashLoop every in-tree Deployment because probes cannot reach a
	// service bound to 127.0.0.1. Operators who need a tighter bind on a
	// bare-host or sidecar deployment set EnvServerAddress explicitly.
	// The SSRF hardening for /v1/bundle?vendor-charts=true does not rely
	// on the bind address; the opt-in gate + egress policy + index
	// pre-check + artifact cap are the acute controls (see issue #2118).
	ServerDefaultBindAddress = ""

	// EnvServerAddress overrides ServerDefaultBindAddress. Both "unset"
	// and "set to empty string" resolve to the same all-interfaces bind
	// — parseConfig uses os.LookupEnv (not os.Getenv) so the two cases
	// are distinguishable at parse time, but the resulting cfg.Address
	// is the same empty string in either case. Set to "127.0.0.1" for a
	// loopback-only bind on a sidecar/bare-host deployment, or to a
	// specific interface to constrain listener binding. Any pod-network
	// deployment should leave this unset (or empty) so kubelet probes
	// and kube-proxy can reach the container.
	EnvServerAddress = "AICR_SERVER_ADDRESS"

	// EnvAllowVendorCharts opts the server into honoring vendor-charts=true
	// on bundle requests. Off by default because vendor-charts drives
	// server-side helm pull against a caller-supplied URL — see the SSRF
	// egress-policy check in pkg/bundler/deployer/localformat.vendor.go.
	// Even with the egress-policy filter and artifact size cap, an operator
	// must explicitly acknowledge the network egress this endpoint performs.
	// Parsed by strconv.ParseBool — accepts 1/t/T/TRUE/true/True to enable
	// (and 0/f/F/FALSE/false/False to disable). Any other value (including
	// "yes", "on", or a typo) fails closed to disabled with a WARN log.
	EnvAllowVendorCharts = "AICR_ALLOW_VENDOR_CHARTS"

	// EnvHelmRepositoryHost names the single repository host the vendor
	// path is allowed to send EnvHelmRepositoryUsername /
	// EnvHelmRepositoryPassword to during the index.yaml pre-check.
	// Unset (default) suppresses credentials even when the username env
	// is set, so a caller-supplied Repository URL cannot steer operator
	// credentials at an attacker-controlled host. Credentials are also
	// only attached over HTTPS; a scheme mismatch or host mismatch
	// suppresses them silently. Go's http.Client strips Authorization on
	// cross-origin redirects automatically, so this env var is the
	// initial-URL gate.
	EnvHelmRepositoryHost = "AICR_HELM_REPOSITORY_HOST"

	// EnvHelmRepositoryUsername / EnvHelmRepositoryPassword are the
	// commonly-documented Helm repository-auth env vars. The upstream
	// helm CLI does NOT read these for `helm pull --repo <url>` — the
	// subprocess sends no Authorization header regardless. They are
	// consumed only by the vendor path's own index.yaml pre-check when
	// EnvHelmRepositoryHost gates the attachment (see attachHelmBasicAuth
	// in pkg/bundler/deployer/localformat/vendor.go). Named here as
	// constants so the raw string literals do not drift between the
	// production call site, the attachment gate, and the test coverage.
	EnvHelmRepositoryUsername = "HELM_REPOSITORY_USERNAME"
	EnvHelmRepositoryPassword = "HELM_REPOSITORY_PASSWORD"
)

// Recipe catalog the API server serves, selected at startup as the CLI's
// --data and --external-only flags select it.
const (
	// EnvServerDataDir names an external catalog directory. Unset or empty
	// serves the embedded catalog.
	EnvServerDataDir = "AICR_DATA_DIR"

	// EnvServerExternalOnly serves EnvServerDataDir without the embedded
	// catalog. Parsed by strconv.ParseBool; any other value, or a true value
	// without EnvServerDataDir, stops the server from starting.
	EnvServerExternalOnly = "AICR_EXTERNAL_ONLY"
)

// Server-side bundle-signing configuration (see "Server-Side Signing" in docs/user/api-reference.md).
const (
	// EnvSigningKey selects KMS-backed (Mode A) signing. Value is a cosign
	// KMS URI (awskms:// | gcpkms:// | azurekms:// | hashivault://).
	EnvSigningKey = "AICR_SIGNING_KEY"

	// EnvFulcioURL is the private Fulcio CA endpoint; its presence (with a
	// token source) selects keyless (Mode B) signing.
	EnvFulcioURL = "AICR_FULCIO_URL"

	// EnvRekorURL overrides the Rekor transparency-log endpoint (both modes).
	EnvRekorURL = "AICR_REKOR_URL"

	// EnvIdentityTokenFile is the path to the server's own OIDC token
	// (projected ServiceAccount token, audience "sigstore") for Mode B.
	// Read fresh per request.
	EnvIdentityTokenFile = "AICR_IDENTITY_TOKEN_FILE"

	// EnvTLogUpload=false disables the Rekor upload for KMS (Mode A) signing
	// (air-gapped). KMS-only; keyless always uploads.
	EnvTLogUpload = "AICR_TLOG_UPLOAD"

	// EnvSigningConfigPath points signing at a Sigstore SigningConfig JSON
	// (Rekor v2 targeting). Honored by both modes.
	EnvSigningConfigPath = "AICR_SIGNING_CONFIG_PATH"

	// EnvGitHubActionsIDTokenRequestURL / …RequestToken are the GitHub Actions
	// ambient OIDC endpoint env vars used for keyless (Mode B) signing when
	// aicrd itself runs in a GitHub Actions job.
	EnvGitHubActionsIDTokenRequestURL   = "ACTIONS_ID_TOKEN_REQUEST_URL"
	EnvGitHubActionsIDTokenRequestToken = "ACTIONS_ID_TOKEN_REQUEST_TOKEN"

	// EnvBinaryAttestationFile overrides the path to the server's own binary
	// attestation (tool provenance). Unset falls back to the conventional
	// <executable>-attestation.sigstore.json next to the running binary. Set it
	// when the attestation ships elsewhere in the image (e.g. a ko build's
	// KO_DATA_PATH: /var/run/ko/aicrd-attestation.sigstore.json).
	EnvBinaryAttestationFile = "AICR_BINARY_ATTESTATION_FILE"

	// EnvKoDataPath is ko's runtime data directory env var (set automatically
	// inside ko-built images). AICR ships the server's per-architecture binary
	// attestation there so a multi-arch image needs no per-deployment config.
	EnvKoDataPath = "KO_DATA_PATH"

	// BinaryAttestationKoDataNameFormat is the per-architecture filename for the
	// aicrd binary attestation shipped in ko's KO_DATA_PATH. The %s is GOARCH
	// (e.g. amd64, arm64). The .goreleaser.yaml aicrd build hook writes files
	// with this exact convention into cmd/aicrd/kodata/; keep the two in sync.
	BinaryAttestationKoDataNameFormat = "aicrd-%s-attestation.sigstore.json"

	// EnvBinaryAttestationIdentityRegexp overrides the certificate-identity
	// pattern the server pins its own binary attestation to. Unset uses the
	// release-workflow default (verifier.TrustedRepositoryPattern). A custom
	// value MUST still begin with the https://github.com/NVIDIA/aicr/ prefix
	// (enforced by verifier.ValidateIdentityPattern) so it stays pinned to that
	// repository; it retargets WHICH NVIDIA/aicr workflow attested the binary
	// (e.g. an e2e workflow), not the repository. Mirrors the CLI's --certificate-identity-regexp.
	EnvBinaryAttestationIdentityRegexp = "AICR_BINARY_ATTESTATION_IDENTITY_REGEXP"
)

// Log scanner buffer sizes.
const (
	// LogReadChunkSize is the read size pod.GetPodLogs drains a completed
	// pod's log stream with; it bounds one Read, not a line, so no line length
	// fails the read.
	LogReadChunkSize = 64 << 10 // 64KiB

	// LogScannerBufferSize is the maximum line size for reading pod logs.
	// Larger than the default 64KB to handle container runtime line splitting
	// and long go test -json output events.
	LogScannerBufferSize = 1 << 20 // 1MB
)

// Validator constants.
const (
	// ValidatorStartupGrace is the delay between Job creation and the validator
	// container's first instruction that a check's Job deadline absorbs.
	// Scheduling and image pull consume the Job's activeDeadlineSeconds clock,
	// which starts at pod creation, before the check's own clock
	// (AICR_CHECK_TIMEOUT) starts.
	ValidatorStartupGrace = K8sPodReadyTimeout

	// ValidatorCleanupGrace is the time a check's deferred cleanup is given
	// after its own context expires, before the Job deadline fires. It equals
	// the in-pod cleanup bound (K8sCleanupTimeout).
	ValidatorCleanupGrace = K8sCleanupTimeout

	// ValidatorResultFlushMargin is the time after ValidatorCleanupGrace for
	// the check to write its termination message and flush stdout before
	// SIGKILL.
	ValidatorResultFlushMargin = 30 * time.Second

	// ValidatorJobDeadlineHeadroom is the gap between a check's own budget
	// (AICR_CHECK_TIMEOUT) and the Job's activeDeadlineSeconds:
	// ValidatorStartupGrace + ValidatorCleanupGrace + ValidatorResultFlushMargin.
	// AICR_CHECK_TIMEOUT stays bare, so a check that starts as late as the
	// startup grace allows still expires its own context first and runs its
	// deferred cleanup to completion before the Job deadline fires (issue #1632).
	ValidatorJobDeadlineHeadroom = ValidatorStartupGrace + ValidatorCleanupGrace + ValidatorResultFlushMargin

	// ValidatorMinCompletionWait floors the orchestrator's Job-completion wait
	// once that wait has been rebased onto the Job's observed start time. The
	// rebase subtracts however long the create/apply response took to arrive,
	// and the floor engages as soon as the rebased remainder drops below it —
	// not only once that remainder goes zero or negative — since an unfloored
	// wait that short risks reporting an orchestrator timeout before the check
	// ran. One SIGTERM-to-SIGKILL window is the shortest span in which the
	// orchestrator can still read the terminal condition Kubernetes stamped on
	// the Job.
	ValidatorMinCompletionWait = ValidatorTerminationGracePeriod

	// ValidatorDefaultTimeout is the default per-validator timeout if not
	// specified in the catalog. Used as fallback only.
	ValidatorDefaultTimeout = 5 * time.Minute

	// ValidatorTerminationGracePeriod is the time between SIGTERM and SIGKILL
	// for validator containers (terminationGracePeriodSeconds). Validators trap
	// SIGTERM, run their deferred cleanup (ValidatorCleanupGrace) and then
	// write partial results (ValidatorResultFlushMargin) within this window.
	ValidatorTerminationGracePeriod = ValidatorCleanupGrace + ValidatorResultFlushMargin

	// ValidatorTerminationWaitMargin extends an interrupted run's pod
	// termination wait past ValidatorTerminationGracePeriod, counted from the
	// moment the validator Job's deletion returns. It covers the lag before the
	// kubelet delivers SIGTERM and before the pod's terminal status is visible,
	// so per-run RBAC is not revoked while a cooperative check is still running
	// its in-grace cleanup. It is a delivery margin, not a work budget.
	ValidatorTerminationWaitMargin = 5 * time.Second

	// ValidationCancellationBudget is the longest an interrupted `aicr validate`
	// run spends on cooperative cleanup after its first signal: the shared
	// phase cleanup window (K8sCleanupTimeout), the pod termination wait that
	// keeps per-run RBAC alive through the validator pod's SIGTERM grace
	// (ValidatorTerminationGracePeriod + ValidatorTerminationWaitMargin), and
	// the separate privileged RBAC/data teardown window (K8sCleanupTimeout).
	// A Job running the CLI needs ValidateJobTerminationGrace, which covers it.
	ValidationCancellationBudget = 2*K8sCleanupTimeout +
		ValidatorTerminationGracePeriod + ValidatorTerminationWaitMargin

	// ValidateJobTerminationGrace is the terminationGracePeriodSeconds that
	// lets an interrupted `aicr validate` running in a Job finish its cleanup
	// (ValidationCancellationBudget) and flush its result
	// (ValidatorResultFlushMargin) before SIGKILL. It is a published limit
	// for callers: pkg/validator/catalog fails when those budgets outgrow it,
	// so raising it is a deliberate, documented change.
	ValidateJobTerminationGrace = 155 * time.Second

	// ValidateJobDeploymentDeadline is the activeDeadlineSeconds that lets a
	// Job running `aicr validate --phase deployment --snapshot` receive every
	// embedded check's result even when each check runs to the end of its wait
	// envelope. A run that captures its own snapshot needs that capture's
	// budget on top. It is a published limit for callers: pkg/validator/catalog
	// fails when the embedded deployment phase outgrows it.
	ValidateJobDeploymentDeadline = 70 * time.Minute

	// ValidatorWorkloadNamespaceCleanupTimeout bounds the orchestrator's
	// deletion of, and wait for, the namespaces labeled with a run's ID after
	// it abandons a check whose wait failed, or finds a check's Job failed
	// because its pod was killed: either way the pod died before its own
	// namespace cleanup ran. It covers the 2-3
	// minute Dynamo finalizer cascade InferenceNamespaceTerminationWait
	// allows for, but stays shorter so the longest embedded check's
	// abandon-path envelope fits under ValidationOperationTimeout (asserted
	// in pkg/validator/catalog). Expiry stops only the wait, not the deletion,
	// and is reported on the check's result.
	ValidatorWorkloadNamespaceCleanupTimeout = 3 * time.Minute

	// ValidatorMaxStdoutLines is the maximum number of stdout lines captured
	// per validator. Lines beyond this are truncated (keeping the last N lines)
	// to prevent ConfigMap overflow.
	ValidatorMaxStdoutLines = 1000

	// ValidatorMaxStdoutLineLength is the maximum length of a single stdout
	// line. Lines exceeding this are truncated with a suffix indicating the
	// number of dropped characters. Prevents oversized report output from
	// inline JSON payloads (e.g., Prometheus metric scrapes).
	ValidatorMaxStdoutLineLength = 512

	// ValidatorMaxImageRecords is the maximum number of image records kept
	// per validator result. Records past it are dropped.
	ValidatorMaxImageRecords = 16

	// ValidatorMaxImageRefLength is the maximum length of an image reference
	// kept in a validator result. It fits a 253-character registry host with
	// a port, a 255-character repository path, a 128-character tag and a
	// digest.
	ValidatorMaxImageRefLength = 1024

	// ValidatorMaxTerminationMsgBytes bounds the container termination message
	// copied into a validator result. kubelet caps the message at 4 KiB
	// upstream, but the result flows into ConfigMaps and rendered reports, so
	// this bounds it defensively at the source regardless of upstream behavior.
	ValidatorMaxTerminationMsgBytes = 4096

	// ScaleResultMaxBytes bounds the JSON payload of one scale sentinel line
	// (ctrf.ScaleLinePrefix) the orchestrator will parse. The record is
	// pod-supplied and flows into ConfigMaps and rendered reports, so an
	// oversized line is dropped rather than decoded.
	ScaleResultMaxBytes = 16384

	// ScaleMaxResultEntries bounds each repeated list of a parsed scale
	// result — observed quantities, condition results and action results.
	// Entries past it are dropped.
	ScaleMaxResultEntries = 64

	// ScaleMaxResidueEntries bounds the residue list of a parsed scale
	// result. It is smaller than ScaleMaxResultEntries because residue is a
	// diagnostic sample, not an inventory: the cleanup state already says
	// that residue remains.
	ScaleMaxResidueEntries = 32

	// ScaleMaxReplacementPodUIDs bounds the replacement pod UIDs one
	// disruptive action's record carries. Like residue it is a sample, not
	// an inventory: the observed count is the quantity, and the UIDs are
	// there to make the count checkable against the cluster. It is small
	// because every action in a scenario carries its own list, and at
	// ScaleMaxResultEntries actions even this sample does not fit under
	// ScaleResultMaxBytes -- which is why EmitScaleResult sheds the samples
	// rather than let the orchestrator drop the whole record.
	ScaleMaxReplacementPodUIDs = 8

	// ScaleMaxResultFieldBytes bounds one string field of a parsed scale
	// result, and the pending-execution reason and message appended to a
	// termination message. A truncated field carries a note saying so, so
	// the rendered field runs about truncationNoteReserve bytes past this.
	ScaleMaxResultFieldBytes = 512

	// ValidatorLogReadAttempts is how many times the orchestrator reads a
	// finished validator pod's logs before reporting the result output
	// unavailable: one read plus one retry, enough for a transient apiserver
	// or kubelet hiccup and short enough that a dead kubelet does not stall
	// the phase. A pass whose output could not be read is reported as
	// `other`, never credited (#3703).
	ValidatorLogReadAttempts = 2

	// ValidatorLogReadRetryDelay is the pause between those attempts.
	ValidatorLogReadRetryDelay = 2 * time.Second

	// ValidatorOutputDrainTimeout bounds how long validators.Run waits, after
	// the check returns, for the check's filtered output to reach the
	// container's stdout and stderr before exiting. When it expires, Run waits
	// up to the same time again for a held partial line to be written.
	ValidatorOutputDrainTimeout = 5 * time.Second

	// ValidatorOutputLineLimit is the partial-line length, in bytes, at which
	// validators.Run stops waiting for a newline and writes the line with one
	// added.
	ValidatorOutputLineLimit = 64 << 10

	// ImagePullSecretCopyTimeout bounds copying one --image-pull-secret Secret
	// from the validator namespace into a check's per-run namespace (one Get
	// and one Create or Update).
	ImagePullSecretCopyTimeout = 30 * time.Second

	// ValidatorDefaultCPU is the default CPU request/limit for validator containers
	// when not specified in the catalog entry.
	ValidatorDefaultCPU = "1"

	// ValidatorDefaultMemory is the default memory request/limit for validator
	// containers when not specified in the catalog entry.
	ValidatorDefaultMemory = "1Gi"
)

// File parser limits.
const (
	// FileParserMaxSize is the maximum file size in bytes for the file collector parser.
	FileParserMaxSize = 1 << 20 // 1MB
)

// Validator runtime class check timeout.
const (
	// RuntimeClassCheckTimeout is the timeout for verifying RuntimeClass
	// existence in the cluster during agent deployment.
	RuntimeClassCheckTimeout = 5 * time.Second
)

// Evidence I/O bounds.
const (
	// EvidenceMaxOutputBytes caps a file read while synthesizing a recipe
	// evidence project (bundle recipe and CTRF report), so an oversized
	// artifact cannot grow memory unbounded.
	EvidenceMaxOutputBytes = 10 * 1024 * 1024 // 10 MiB
)

// Retry poll intervals for validator wait loops.
const (
	// TrainerControllerPollInterval is the retry interval when waiting
	// for the Kubeflow Trainer controller-manager to become ready.
	TrainerControllerPollInterval = 2 * time.Second

	// TrainingRuntimePollInterval is the retry interval when waiting
	// for a TrainingRuntime resource to become visible via the API.
	TrainingRuntimePollInterval = 500 * time.Millisecond

	// TrainJobAdmissionRetryInterval is the backoff between NCCL TrainJob create
	// attempts while the Kubeflow Trainer validating webhook's informer cache
	// catches up to a freshly-created TrainingRuntime.
	TrainJobAdmissionRetryInterval = 500 * time.Millisecond

	// NCCLLauncherLogReadInterval is the backoff between re-reads of a succeeded
	// NCCL launcher pod's log while waiting for the results table to be fully
	// captured. A pod that has just reached Succeeded can briefly serve an empty
	// or truncated log if its container is being torn down mid-read.
	NCCLLauncherLogReadInterval = 2 * time.Second

	// NCCLLauncherLogReadAttempts bounds how many times the succeeded launcher
	// pod's log is re-read before giving up and returning the last read for
	// diagnosis (the parser then fails and the log is surfaced).
	NCCLLauncherLogReadAttempts = 5
)

// Termination and truncation limits for validator output.
const (
	// TerminationLogMaxSize is the maximum size in bytes of the K8s
	// termination log message written to /dev/termination-log.
	TerminationLogMaxSize = 4096

	// ConfigMapStatusTruncateLen is the maximum length for ConfigMap
	// status data before truncation in autoscaler status collection.
	ConfigMapStatusTruncateLen = 2000

	// AutoscalerMaxEvents is the maximum number of autoscaler events
	// to capture when collecting cluster autoscaler evidence.
	AutoscalerMaxEvents = 10
)

// Well-known Kubernetes resource names shared across validators.
const (
	// GPUOperatorNamespace is the default namespace for the GPU operator.
	GPUOperatorNamespace = "gpu-operator"

	// KubeSystemNamespace is the standard kube-system namespace.
	KubeSystemNamespace = "kube-system"
)

// Attestation file size limits.
const (
	// MaxSigstoreBundleSize is the maximum size in bytes for a .sigstore.json file.
	// Prevents unbounded memory allocation when reading attestation bundles.
	// A typical Sigstore bundle is under 100KB; 10 MiB provides generous headroom.
	MaxSigstoreBundleSize = 10 * 1024 * 1024 // 10 MiB
)

// Recipe component value-resolution defaults.
const (
	// HelmValueResolutionConcurrency caps concurrent values-file reads performed
	// by the public client facade. External catalogs may contain many Helm
	// components, so unbounded fan-out can exhaust file descriptors or overload a
	// remote-backed DataProvider. Eight preserves useful parallelism while
	// keeping per-request resource use predictable.
	HelmValueResolutionConcurrency = 8
)

// Bundle deploy-time timeouts.
const (
	// BundleCRDStepTimeout bounds every helm and kubectl call in a bundle's
	// generated apply-crds.sh: the release lookup, the registry read, and the
	// apply. That script runs inside the deploy path, where a command that
	// never returns hangs the whole rollout instead of failing it, since
	// deploy.sh retries a component that exits non-zero but cannot interrupt
	// one still running. A wedged registry and a wedged apiserver both produce
	// that, so reads and the write are bounded alike. Matches
	// MirrorHelmTemplateTimeout, the other per-chart helm invocation.
	// Operators can override per-run with AICR_CRD_STEP_TIMEOUT.
	//
	// 30s rather than the 90s a lone helm invocation would justify, because
	// deploy.sh multiplies it: a component that keeps failing is retried six
	// times with backoff, so three bounded calls at 90s each can consume ~31
	// minutes and exceed the CI job budget before the retry loop ever reports
	// anything. A CRD read or apply that needs more than 30s is already
	// pathological, and the override exists for the exception.
	BundleCRDStepTimeout = 30 * time.Second
)

// Mirror discovery timeouts and defaults.
const (
	// MirrorHelmTemplateTimeout is the per-component timeout for helm
	// template rendering during mirror list discovery. Matches the
	// defaultHelmTimeout used by tools/bom (90s).
	MirrorHelmTemplateTimeout = 90 * time.Second

	// MirrorDefaultKubeVersion is the Kubernetes version passed to
	// `helm template --kube-version` when no version can be inferred from
	// recipe constraints. Without this flag Helm uses its compiled-in
	// default (currently v1.27.0 in Helm 3.x), which is too old for
	// charts that declare a kubeVersion constraint (e.g., >=1.32.0-0).
	//
	// This is a render-safe floor, not a support floor. This constant must
	// stay at or above the strictest kubeVersion any bundled chart declares.
	// Do NOT tie it to the recipe floor in recipes/overlays/base.yaml:
	// recipes are validated against their own constraints, while mirror
	// discovery raises lower versions to this value solely for Helm
	// rendering (see mirror.KubeVersionFromConstraints).
	MirrorDefaultKubeVersion = "1.33.0"

	// MirrorDiscoveryConcurrency caps the number of components rendered in
	// parallel during mirror discovery. Each render forks a `helm template`
	// subprocess and reads YAML output; unbounded fan-out across recipes
	// with many components can saturate CPU and exhaust file descriptors
	// in CI runners. The bound trades wall-clock for predictable resource
	// use; 8 is a balance that keeps a typical 30-component recipe under
	// a minute on a 4-vCPU runner.
	MirrorDiscoveryConcurrency = 8
)

// MirrorExtraAPIVersions lists API group/versions passed to
// `helm template --api-versions` so that offline rendering succeeds for
// charts that gate templates on `.Capabilities.APIVersions`.
//
// Helm's offline `template` command has no cluster to query, so
// `.Capabilities.APIVersions` is empty by default. Charts that validate
// the presence of specific APIs (e.g., nvidia-dra-driver-gpu checking
// for resource.k8s.io) fail at template time unless we declare them.
//
// This list covers APIs checked by charts in recipes/registry.yaml.
// Update it when a new chart adds an APIVersion gate.
var MirrorExtraAPIVersions = []string{
	// Dynamic Resource Allocation (DRA) — checked by nvidia-dra-driver-gpu.
	// v1beta1 shipped in K8s 1.32, v1 went GA in K8s 1.34.
	"resource.k8s.io/v1",
	"resource.k8s.io/v1beta1",
	// Prometheus Operator monitors. Charts gate them on the full
	// group/version/kind string, so the group/version alone is not enough.
	"monitoring.coreos.com/v1/ServiceMonitor",
	"monitoring.coreos.com/v1/PodMonitor",
}

// Shared Helm template rendering timeout. Used as the default deadline
// fallback in pkg/helm.RenderChart when the caller's context carries no
// deadline (or a deadline that exceeds this cap). Callers that need a
// tighter or looser budget (e.g., MirrorHelmTemplateTimeout) should set
// their own context.WithTimeout before calling RenderChart; this constant
// serves as a safety net so the subprocess is never unbounded.
const HelmTemplateTimeout = 90 * time.Second

// HelmRenderAttempts and HelmRenderRetryBackoff configure helm.WithRetry. The
// wait before retry n is n times HelmRenderRetryBackoff.
const (
	HelmRenderAttempts     = 3
	HelmRenderRetryBackoff = 2 * time.Second
)

// HelmTemplateOutputLimit caps the bytes written to the stdout buffer of
// a helm-template subprocess. --recipe accepts user-provided chart sources
// with no allowlist, so the subprocess is not a trusted source. The 90s
// context deadline bounds time but not memory; this limit bounds memory.
// 100 MiB is generous — real charts are single-digit MB — while still
// preventing a malicious or buggy chart from exhausting memory.
const HelmTemplateOutputLimit int64 = 100 * 1024 * 1024 // 100 MiB

// ImageWalkAliasNodeLimit caps the YAML nodes pkg/bom's image walk of one
// rendered manifest may reach through aliases, embedded YAML documents
// included. The walk follows each alias into its anchor again, so nested
// aliases that each repeat the one below make the work grow exponentially with
// the depth of nesting in a document of a few hundred bytes. Exceeding the
// limit is an error, or a warning and a walk with no limit for a caller that
// asks for one, since stopping early would leave images out of the BOM.
// The chart renders `make bom-docs` walks reach at most 8 nodes through
// aliases.
const ImageWalkAliasNodeLimit = 100000

// HelmStderrLimit caps the stderr pkg/helm.Run keeps from one helm command.
const HelmStderrLimit = 64 * 1024 // 64 KiB

// HelmWaitDelay bounds how long a helm command's output pipes stay open
// after the command exits or is killed. A descendant that inherits a pipe
// would otherwise hold it open, and the caller with it, indefinitely.
const HelmWaitDelay = 2 * time.Second

// HelmReleaseDecodeLimit caps the decompressed size of a single Helm release
// record. The encoded record embeds the release's full rendered manifest and
// every hook, none of which this project reads, so the cap bounds work the
// decoder is obliged to do rather than data it wants. Exceeding it is an
// error: a release whose metadata cannot be read must not go silently missing
// from an upgrade comparison, where it would render as a new component.
//
// 32 MiB is derived, not a round number. A record has to fit one Kubernetes
// Secret (~1 MiB serialized, so ~768 KiB of gzipped payload once base64
// expansion is taken out), and measured gzip ratios on real content in this
// repo run ~7x for dense CRD YAML
// (recipes/components/agentgateway-crds/manifests/gateway-api-crds.yaml) and
// ~32x for the most repetitive YAML in the tree. A maximal Secret holding
// worst-case-compressible content therefore inflates to roughly 24 MiB, which
// this clears without letting an arbitrary ratio through.
const HelmReleaseDecodeLimit int64 = 32 * 1024 * 1024 // 32 MiB

// HelmReleaseListPageSize caps how many Helm storage records one List pulls
// while reading the installed inventory. The owner=helm selector matches every
// retained revision, not only the current one, and each record carries the
// release's full rendered manifest as base64(gzip(...)) up to the ~1 MiB
// ceiling a Secret can hold: 300 releases at Helm's default 10 retained
// revisions would materialize gigabytes in a single response. Paging bounds
// the peak to one page, because the reduction to the newest revision per
// release runs per page and keeps only the winners.
//
// 100 holds a worst-case page (every record at the ceiling) near
// HelmTemplateOutputLimit, the largest single buffer this project already
// tolerates, while a realistic page of tens-of-KiB records is a few MiB and
// the round trips stay few. Paging bounds the page, not the peak: the winning
// revision of every release is held until the walk finishes, so the high-water
// mark is one page plus one record per release across both drivers.
const HelmReleaseListPageSize int64 = 100

// HelmInventoryTimeout bounds the whole read of the installed inventory: a
// paged cluster-wide List per storage driver, plus decoding the newest
// revision of each release. Longer than CollectorTopologyTimeout, whose
// paginated node walk it otherwise resembles, because it makes that walk twice
// over objects that carry rendered manifests rather than node metadata.
//
// It is also the backstop on a server that never stops paging: the per-page
// continue-token check refuses a token it has already been handed, but only a
// deadline bounds one that cycles.
const HelmInventoryTimeout = 2 * time.Minute

// ArgoApplicationListPageSize caps how many Argo CD Applications one List
// pulls while reading the installed inventory. One Application exists per
// deployed component, not one per revision, so the object count is small; the
// objects are not. An Application's status carries an entry for every resource
// it manages, which for a chart the size of gpu-operator or
// kube-prometheus-stack is hundreds of entries, so a management cluster's
// Applications add up to tens of megabytes in a single unpaged response.
//
// Larger than HelmReleaseListPageSize because no Application approaches the
// ~1 MiB ceiling that sizes the Helm page, and the reduction there that keeps
// only the newest revision has no counterpart here: every Application is
// retained, so paging bounds the response rather than the peak.
const ArgoApplicationListPageSize int64 = 200

// ArgoInventoryTimeout bounds the whole read of the Applications Argo CD
// deploys: one paged cluster-wide List, plus the projection of each item.
// Shorter than HelmInventoryTimeout, which makes two such walks over objects
// carrying rendered manifests and decompresses one record per release.
//
// It is also the backstop on a server that never stops paging, for the reason
// HelmInventoryTimeout is: the per-page continue-token check refuses a token
// it has already been handed, but only a deadline bounds one that cycles.
const ArgoInventoryTimeout = 60 * time.Second

// Helm chart-pull timeouts for the bundle-time --vendor-charts path.
// Sized for one chart pull from a remote Helm or OCI registry, including
// repo index fetch (HTTPS) or registry resolution (OCI), tarball download,
// and SHA256 hashing. Applies to whichever puller implementation backs
// localformat.ChartPuller — today the CLI shim, later the in-process
// Helm SDK if/when licensing clears.
const (
	// HelmChartPullTimeout bounds a single upstream chart fetch. Charts are
	// typically 0.5–5 MB, but slow or geographically distant registries plus
	// repo-index downloads on cold starts can extend the wall time well
	// beyond the default HTTPClientTimeout.
	HelmChartPullTimeout = 5 * time.Minute

	// HelmChartArtifactLimit caps the size of a single vendored chart .tgz.
	// Real charts on the AICR registry are single-digit MB; the cap sits well
	// above headroom for future growth (multi-arch bundles, embedded CRDs)
	// while still bounding server memory. An attacker who can steer the
	// vendor path at a large blob is otherwise limited only by disk and
	// HelmChartPullTimeout — see localformat.(*CLIChartPuller).Pull.
	HelmChartArtifactLimit int64 = 64 * 1024 * 1024 // 64 MiB

	// HelmChartIndexBodyLimit caps the response body for a repository
	// index.yaml pre-fetch (used by the vendor path to validate every
	// declared chart tarball URL against the egress policy before invoking
	// helm). Real indexes range from ~50 KB (single-chart repos) to ~450 KB
	// (charts.jetstack.io); mega-repos with tens of thousands of charts can
	// hit tens of MB. 32 MiB gives multi-decade growth headroom for real
	// repos while bounding memory against a hostile index-of-the-index-of.
	HelmChartIndexBodyLimit int64 = 32 * 1024 * 1024 // 32 MiB

	// HelmChartIndexMaxRedirects bounds how many HTTP redirect hops the
	// vendor pre-check will follow when fetching a repository's index.yaml.
	// helm's own default is 10; matching it avoids rejecting legitimate
	// charts served behind CDN chains while still bounding both time and
	// the CheckRedirect callback fanout.
	HelmChartIndexMaxRedirects = 10

	// HelmChartIndexPreCheckTimeout bounds the pre-check GET of a
	// repository's index.yaml. Sized for a small YAML fetch through a
	// CDN or geographically distant registry, not a large tarball —
	// HelmChartPullTimeout (5 minutes) is the wrong ceiling here. Real
	// indexes come back in well under a second; the buffer covers cold
	// resolver caches and slow-start CDN edges without letting a stalled
	// upstream tie up an aicrd request slot for minutes.
	HelmChartIndexPreCheckTimeout = 30 * time.Second

	// HelmChartIndexRetryBudget is the maximum number of index fetch
	// attempts before failing permanently. Retryable errors are transport
	// failures, connection resets, and 5xx / 408 / 429 responses from the upstream.
	//
	// WARNING: Retry shares the parent timeout budget. On the HTTP server path,
	// the pre-check shares the 60s BundleHandlerTimeout with the subsequent helm
	// pull; a maxed-out pre-check (30s + 1s backoff + 29s) leaves ~0s for the
	// chart download. Consider capping total pre-check wall-clock if upstream
	// latency becomes a concern.
	HelmChartIndexRetryBudget = 3

	// HelmChartIndexRetryInitialBackoff is the wait between the first and
	// second index fetch attempts. Subsequent backoffs scale by
	// exponential factor 2: HelmChartIndexRetryInitialBackoff * 2^(attempt-1).
	HelmChartIndexRetryInitialBackoff = 1 * time.Second
)

// OCI publication phase budgets. The whole-publish ceiling covers two source
// stages (the CLI verification snapshot and the packageer's retained copy),
// local archive/store construction, every registry attempt and maximum-jitter
// backoff, and atomic image-reference output.
const (
	// OCISourceStageTimeout bounds one verified source-to-private-workspace
	// copy. The CLI and the OCI packager each perform one such stage.
	OCISourceStageTimeout = 2 * time.Minute

	// OCILocalPackageTimeout bounds deterministic archive generation and
	// insertion into the retained local OCI store.
	OCILocalPackageTimeout = 4 * time.Minute

	// RegistryPushTimeout is the per-attempt timeout for a single oras.Copy
	// invocation against a remote registry. Each retry receives a fresh
	// budget of this size.
	RegistryPushTimeout = 7 * time.Minute

	// RegistryPushRetries is the maximum number of oras.Copy attempts
	// (initial attempt plus retries) for transient registry failures.
	RegistryPushRetries = 3

	// RegistryPushBackoff is the initial backoff between retry attempts.
	// The backoff is doubled per attempt and jittered by +/-25%.
	RegistryPushBackoff = 1 * time.Second

	// OCIPushConcurrency is the maximum number of concurrent blob copy
	// tasks within a single oras.Copy invocation.
	OCIPushConcurrency = 3

	// OCIImageRefsWriteTimeout bounds the final write of an image-reference file.
	OCIImageRefsWriteTimeout = 30 * time.Second

	// OCIBundlePublishTimeout bounds the complete verify, stage, package,
	// registry-push, and image-reference publication sequence.
	OCIBundlePublishTimeout = 35 * time.Minute
)

// OCI recipe-source pull budgets and resource limits. Recipe catalogs are
// small text trees; these ceilings leave substantial headroom while bounding
// network, memory, and filesystem use by an untrusted registry artifact.
const (
	// OCIRecipeConstructionTimeout bounds complete OCI recipe-source
	// construction: staging, digest authorization, the signature check,
	// materialization, layered provider creation, and catalog validation.
	// Eight minutes reserves more than three minutes for the signature check,
	// materialization and validation after the maximum-jitter registry retry
	// budget is exhausted. It also caps Client.VerifyCatalogArtifact with a
	// Ref, which runs the same staging, check and extraction.
	OCIRecipeConstructionTimeout = 8 * time.Minute

	// OCIRecipePullTimeout bounds each OCI recipe-source phase independently,
	// including staging and materialization. It remains a per-phase ceiling;
	// OCIRecipeConstructionTimeout is the separate complete-operation bound.
	OCIRecipePullTimeout = 5 * time.Minute

	// OCIRecipePullAttemptTimeout bounds one registry graph-copy attempt.
	OCIRecipePullAttemptTimeout = 90 * time.Second

	// OCIRecipePullRetries is the total attempts, including the first.
	OCIRecipePullRetries = 3

	// OCIRecipePullBackoff is the initial exponential retry backoff.
	OCIRecipePullBackoff = 1 * time.Second

	// MaxOCIRecipeManifestBytes caps one fetched OCI manifest.
	MaxOCIRecipeManifestBytes int64 = 1 * 1024 * 1024

	// MaxOCIRecipeLayerBytes caps the compressed recipe layer.
	MaxOCIRecipeLayerBytes int64 = 64 * 1024 * 1024

	// MaxOCIRecipeDownloadBytes caps compressed artifact content per attempt.
	MaxOCIRecipeDownloadBytes int64 = 64 * 1024 * 1024

	// MaxOCIRecipeRetryTrafficBytes caps response traffic across all attempts.
	MaxOCIRecipeRetryTrafficBytes int64 = OCIRecipePullRetries *
		(MaxOCIRecipeManifestBytes + MaxOCIRecipeDownloadBytes + 1)

	// MaxOCIRecipeExtractedBytes caps the complete expanded tar stream.
	MaxOCIRecipeExtractedBytes int64 = 128 * 1024 * 1024

	// MaxOCIRecipeFileBytes caps one materialized recipe file.
	MaxOCIRecipeFileBytes int64 = MaxExternalDataFileBytes

	// MaxOCIRecipeFiles caps all materialized filesystem nodes.
	MaxOCIRecipeFiles = 4096

	// MaxOCIRecipeReferrers caps the referrers of one type an artifact lists.
	MaxOCIRecipeReferrers = 32

	// MaxOCIRecipeReferrerBytes caps all referrer manifests and layers read.
	MaxOCIRecipeReferrerBytes int64 = 16 * 1024 * 1024
)

// Image digest lookup bounds.
const (
	// ImageDigestLookupTimeout bounds one tag-to-digest lookup against a
	// registry, from the credential read to the manifest requests, retries
	// included. A lookup in a retry wait ends when that wait does.
	ImageDigestLookupTimeout = 30 * time.Second

	// ImageDigestLookupConcurrency caps the lookups one list resolves at
	// once, so a long list of images neither sends a registry a burst of
	// requests nor holds many connections open.
	ImageDigestLookupConcurrency = 8

	// ImageManifestMaxBytes caps each registry response body read while
	// looking up a digest, the manifest included. The OCI distribution
	// specification asks registries to accept manifests of at least 4 MiB.
	ImageManifestMaxBytes int64 = 4 << 20

	// ImageLookupErrorBodyMaxBytes is where a lookup cuts off an error
	// response's body. It must not exceed go-containerregistry's own 64 KiB
	// cap on error bodies, past which the response's status is lost.
	ImageLookupErrorBodyMaxBytes int64 = 64 << 10

	// ImageLookupMaxRedirects is the most redirects one registry request
	// follows.
	ImageLookupMaxRedirects = 10
)

// Secondary-network attachment probe budget (the deployment-phase
// secondary-network-attachment check). Both sit inside the check's catalog
// timeout, which TestSecondaryNetworkAttachmentCatalogEnvelope in
// pkg/validator/catalog pins above their sum.
const (
	// SecondaryNetworkProbeTimeout bounds one attachment probe pod reaching a
	// terminal phase: the probe image pull, sandbox creation through Multus
	// and the network's CNI, and a shell that lists the pod's interfaces.
	SecondaryNetworkProbeTimeout = 75 * time.Second

	// SecondaryNetworkProbeReportReserve is the part of the check budget the
	// probe wait leaves unused, so the events of a probe stuck in sandbox
	// creation can still be read and reported before the check's own deadline.
	SecondaryNetworkProbeReportReserve = 15 * time.Second
)

// AtRiskListPageSize is the most objects the at-risk scan asks for in one List
// request.
const AtRiskListPageSize int64 = 200

// AtRiskStepTimeout bounds each step of the at-risk scan, which is resolving
// one kind or listing one page with its retries. The scan has no total budget.
const AtRiskStepTimeout = 60 * time.Second

// AtRiskExpiredContinueRetries is the most expired-continue-token 410s in a
// row, with no page served between them, that the at-risk scan resumes from
// before it fails the list.
const AtRiskExpiredContinueRetries = 3

// CRDOwnersListRestarts is the most times the CRD owner scan reads the CRD
// list again from its first page after the apiserver expires its continue
// token, before it fails the scan.
const CRDOwnersListRestarts = 3

// ImageAssessmentTimeout bounds one image assessment: rendering every chart,
// then a digest lookup and a platform listing for each image, each also
// bounded by ImageDigestLookupTimeout.
const ImageAssessmentTimeout = 10 * time.Minute
