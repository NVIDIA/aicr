# ADR-025: NVIDIA Cluster Readiness Engine Component

## Status

**Proposed** — 2026-09-02. Amended 2026-10-26: AICR's own run limits satisfy
the node-cap, run-deadline, and cleanup bullets of the execution-safety gate, so
upstream bounds no longer gate stock adoption;
see [Amendment: AICR's limits](#amendment-aicrs-limits). Amendment proposed
2026-11-18, pending maintainer approval: one stock leaf adopts `nvcre`, with open
gates recorded;
see [Amendment: stock adoption on EKS GB300 kubeflow](#amendment-stock-adoption-on-eks-gb300-kubeflow).
Amendment proposed 2026-12-02, pending maintainer approval: the EKS and AKS H100
kubeflow leaves adopt `nvcre` as well;
see [Amendment: stock adoption on EKS and AKS H100 kubeflow](#amendment-stock-adoption-on-eks-and-aks-h100-kubeflow).

Reviews upstream
[`NVIDIA/cluster-readiness-engine`](https://github.com/NVIDIA/cluster-readiness-engine)
v0.1.0, published 2026-09-01 at source commit `45726bfe`. Implementation
follows acceptance as a separate change; see
[PR #2524](https://github.com/NVIDIA/aicr/pull/2524).

## Decision Summary

AICR admits `nvcre` as an optional, opt-in Helm component. The first
implementation is **registry-only**: the entry will exist, but no stock recipe
will reference it, and custom or external recipes must declare a
`ComponentRef` explicitly. Recipes that do not declare it — including every
stock recipe — are unchanged and acquire none of its CRDs, RBAC, or runtime
cost. No registry entry is added by this ADR; it is proposed here and
implemented separately.

This ADR does not authorize stock-recipe adoption. That is a separate decision,
recorded as an amendment.

## Context

NVIDIA Cluster Readiness Engine (NVCRE, formerly Excalibur) is a
Kubernetes-native GPU cluster burn-in certification controller. It runs real
training and NCCL communication workloads across topology-aware node groups,
measures goodput and bandwidth, and bisects failing groups to isolate
individual bad nodes. v0.1.0 is its first public release.

The chart is `cluster-readiness-engine` at
`oci://ghcr.io/nvidia/cluster-readiness-engine`. It ships seven CRDs under the
`nvcre.nvidia.com` group and four cluster-scoped `LogProfile` CRs.

The named first consumer is the internal DGX Cloud recipes repository, which
already runs NVCRE against AICR bundles through its own external overlay. A
proof of concept there produced one finding this ADR carries forward: the tuned
per-fabric configuration — image, `mpirun` path, fabric environment, and
per-platform runtime patches — lives only in the Certification workload
catalog. A generic `WorkloadRun` resolving through its own override set
measured ~3 GB/s over TCP on the same AWS H100 nodes where Certification
measured 489 GB/s over EFA; on AWS H100 that path did not use EFA at all.

`Certification` is therefore the integration surface. `WorkloadRun` is a
lower-level API for advanced cases and is not a certification path, so AICR
drives `Certification` and reads its report.

NVCRE reported a well-formed number for a run silently on the wrong transport,
so any AICR check built on its output must assert the expected network plugin
loaded, not merely that a number was produced.

## Decision

### 1. Registry-only adoption

The implementation adds a registry entry, component values, and a health check.
It does not touch `recipes/overlays/base.yaml`, any leaf overlay, or any mixin
used by stock recipes.

Opt-in scope follows the declaring overlay's `criteria`, not a single recipe,
so an adopter must scope that overlay narrowly and avoid `intent: any`.

### 2. Upstream ownership boundary

NVCRE owns the certification catalog and its per-platform tuning, fault
isolation, measurement and log parse rules, its seven APIs, and the Kubeflow
Trainer integration.

AICR owns release selection, the chart and image pins recorded in AICR, AICR
values and placement, health assertions, bundle rendering across deployers,
mirror and BOM coverage, and AICR-side qualification.

AICR consumes only public, versioned contracts — no upstream `internal/`
imports, no private chart, no republished upstream release under an AICR
identity.

### 3. Ordering contract

Two constraints are properties of the chart, not of any recipe.

A registry entry **records** these constraints; it cannot enforce them.
`ComponentConfig` has no dependency or ordering field, and `hasSelfRefCRDs`
does not help here — that flag covers a chart referencing CRDs it ships itself,
whereas both constraints below are cross-chart. Ordering is enforced only by
`ComponentRef.DependencyRefs`, declared on an overlay's `componentRefs` entry
and read by the helmfile bundler's DAG-stratified sub-helmfile layout.

**Any overlay referencing `nvcre` must therefore declare
`dependencyRefs: [kubeflow-trainer, prometheus-operator-crds]` on that
`componentRefs` entry**, dropping `prometheus-operator-crds` only where
`metrics.serviceMonitor.enabled` is left at AICR's `false`. An overlay that
omits them can render the `ServiceMonitor` before its CRDs exist, or submit a
`TrainJob` before Trainer is installed.

- **Kubeflow Trainer.** NVCRE creates `TrainJob`s against a `TrainingRuntime`
  and the chart does not install Trainer. AICR already supplies it via
  `recipes/mixins/platform-kubeflow.yaml`.
- **ServiceMonitor.** The chart renders one under
  `metrics.serviceMonitor.enabled`, whose chart default is `true` and requires
  the prometheus-operator CRDs. AICR values pin it to `false`, so a bare
  install needs no monitoring CRDs.

### 4. The registry entry does not enforce manager placement

The chart's Deployment template renders `affinity` and `tolerations` but has no
`nodeSelector` block, so a system node selector would be silently dropped. The
registry entry therefore declares `nodeScheduling.system.tolerationPaths` only.

**Tolerations are taint compatibility, not placement.** They permit scheduling
onto matching tainted nodes; they never select a node. The chart default is a
blanket `tolerations: [{operator: Exists}]`, which tolerates every taint in the
cluster — so by default nothing keeps the manager off GPU or general nodes.
Replacing that default with the recipe's system tolerations narrows which
taints are tolerated, but still does not confine the manager to system nodes.

An adopter that requires system-node isolation must set `manager.affinity`
explicitly, through component values or `--set-json` — it is object-valued and
is not settable through scalar `--set`. AICR injects no such affinity, so
placement isolation is the adopter's responsibility, not a property of the
registry entry.

Only the manager is in scope either way. NVCRE schedules its own benchmarks
through Kubeflow Trainer onto GPU nodes, and those must not inherit system
placement.

### 5. Non-vacuous health check

The check asserts the manager Deployment is ready, the `certifications`,
`workloadruns`, and `bandwidthmeasurements` CRDs are `Established`, and the
cluster-scoped `nccl-bandwidth` `LogProfile` is present — without it the
BandwidthMeasurement controller has no parse rules and `status.results[]` stays
empty.

Readiness asserts both `readyReplicas > 0` and `readyReplicas == replicas`, so
a partially rolled-out Deployment does not pass. The first conjunct is what
fails closed: `readyReplicas` is `omitempty` and therefore absent on a
Deployment that has never had a ready pod, where `unavailableReplicas == 0`
would pass vacuously.

The check is read-only and creates no benchmark workload.

### 6. AICR bounds Certification execution

NVCRE's API bounds neither the node footprint of a run nor its total duration,
and deleting a `Certification` does not establish that its GPU workloads have
stopped. Until upstream closes these, an AICR caller supplies the bounds and
verifies the outcome itself.

The rules below are stated against the **API**, because the opt-in validators
this ADR places in scope create the CR directly. `nvcrectl` flags are a
convenience wrapper over the same fields, not the contract.

**Cap the footprint with `target.nodeNames`.** Setting `nodesPerJob` is not
sufficient and does not bound anything at the run level: partitioning chunks
the entire matched node list and adds an overflow group that borrows from the
last full group, so `nodesPerJob` sizes each group while the run still spans
every targeted node. `execution.maxConcurrent` defaults to `0`, meaning
unlimited, so those groups can all run at once. On a 64-node target,
`nodesPerJob: 2` yields 32 groups covering the fleet. An explicit
`nodesPerJob` is clamped to `min(nodesPerJob, matchingNodes)`, which is a
per-job ceiling, not a total-footprint bound. `target.nodeNames` is the only
field that caps the total, so an AICR caller sets it to an explicit node list.

**Bound the wait, and treat expiry as failure.** A timeout yields a partial
report and is reported as a failure, never as a pass.

**Verify the workloads actually stopped.** Deleting the `Certification` is not
proof. The delete carries no propagation policy; the controller issues its
child deletes and removes its own finalizer in the same reconcile without
observing that they completed, so the parent can disappear while `TrainJob`s
and pods still hold GPUs. The controller's drain barrier gives up by design
after a five-minute grace period and proceeds with cleanup regardless. On
success, failure, cancellation, or timeout the caller must therefore confirm
directly that the run's `TrainJob`s and GPU pods are gone within a bounded
wait, and report cleanup failure — not a warning, and never a pass — when they
are not.

An AICR check that omits any of these can strand GPU capacity indefinitely,
which is why they are stated here rather than left to each caller.

### 7. One threshold means the same under either backend

A recipe constraint is a statement about the cluster, not about the tool that
measured it. `nccl-cre-all-reduce-bw` therefore judges bandwidth with the same
verdict as `nccl-all-reduce-bw`: it passes at the same fraction of the constraint
value (`ncclBandwidthFloorFraction`, 0.9) and publishes `achievedGbps`,
`thresholdGbps`, `tolerancePct`, and `passMargin`, even when the transport
assertion then fails the run.
The one demand that differs is the transport assertion, which only the CRE check
can make, because the default TrainJob template logs at `NCCL_DEBUG=WARN`. A
constraint is still calibrated per service and accelerator; this decision makes
the number portable between backends, not between hardware. The goodput check
has no TrainJob counterpart and passes at the value itself.

## Adoption Gates

These gates bound **stock-overlay adoption**, not registry-only admission.

Registry-only admission proceeds on the current pin: the entry is inert until
an overlay declares a `ComponentRef`, so an unmet gate cannot reach a stock
recipe. Gates not yet met on the reviewed pin are recorded in
[Status](#status-against-v010) and tracked in
[Follow-Up Decisions](#follow-up-decisions); none of them blocks the
registry-only implementation. The full set must pass before the stock-adoption
amendment, except the node-cap, run-deadline, and cleanup bullets that AICR's own
limits meet; see [Amendment: AICR's limits](#amendment-aicrs-limits).

The category structure follows
[ADR-019](019-k8s-aibom-runtime-inventory.md), which set the
registry-admission precedent. *Release and supply chain* and *AICR
qualification* are relied on as ADR-019 defines them. *Chart and CRD
lifecycle* and *Security* are narrowed to NVCRE's surface, dropping the
AIBOM-specific data-handling clauses. *Benchmark execution safety* has no
ADR-019 analogue — k8s-aibom observes workloads, while NVCRE creates them.

**Release and supply chain**

- Source tag, chart, and image are one coherent release at the same version.
- The image is immutable, multi-architecture, and selectable by digest through
  public values without patching the chart.
- Signature, SBOM, and build provenance cover both the image and the chart.
  Image attestations bind the qualified image digest; chart attestations bind
  the qualified chart digest — not a tag, and not the image digest. Each names
  the source release it was built from and verifies against the upstream
  release workflow's signer identity.
- No floating tag, branch, `latest`, or locally built artifact appears in the
  component definition.

**Chart and CRD lifecycle**

- `helm lint` and render succeed for the selected release.
- The seven CRDs are established before the four `LogProfile` CRs apply. The
  chart ships both, so `hasSelfRefCRDs: true` is required on the registry entry
  to bypass the helm-diff live-mapper check on a fresh cluster (issue #914).
- Ownership of the cluster-scoped `LogProfile` CRs on install, upgrade, and
  uninstall is documented — they are not namespaced by release.
- The Decision 3 ordering constraints are exercised, not merely documented.

**Benchmark execution safety**

- A stated maximum node count and run deadline per certification. Met by AICR's
  own limits, not by an upstream bound; see
  [Amendment: AICR's limits](#amendment-aicrs-limits). The deadline is the
  validator's in-process wait, so it holds while the validator pod lives: a
  killed pod is bounded only by CRE's `spec.timeoutPerJob`, whose clock restarts
  when a workload is replaced (gap 4), and by the orphan reclaim below.
- Documented `TrainJob` cleanup on completion, failure, and cancellation. Met
  the same way while the validator pod lives: the caller confirms the workloads
  stopped. A killed pod is covered only by the orphan reclaim, which needs a
  later CRE check in the same namespace and an orphan at least 45 minutes old.
- A bounded termination condition for adaptive fault isolation's bisection,
  in both total runs and wall-clock.
- The controller creates no workload without an explicit `Certification`,
  `WorkloadRun`, or `Workflow` resource.
- **The workload runtime closure is inventoried, digest-qualified, and
  relocatable.** The catalog is `go:embed`-compiled into the manager, so its
  contents never appear in rendered chart output and AICR's mirror discovery —
  which extracts images from rendered YAML — cannot see them. Catalog entries
  carry tag-only images, including a `:latest` pin in one platform-specific
  runtime patch, and the training entry clones Megatron-LM at pod start. Every
  image, fetched source, and runtime download reachable from a supported
  `Certification` category and platform path must be discoverable, pinned by
  digest, and mirrorable. Scope is the supported paths, not every dormant
  catalog entry. This does not bind registry-only admission — the controller
  creates nothing without an explicit CR — but it binds before any opt-in
  validator ships, which is why it sits in the gate set.

**Security**

- Rendered RBAC is minimal for the controller's function. The chart ships a
  manager `ClusterRole` plus admin, editor, and viewer `ClusterRole`s for each
  of the seven CRDs.
- Pod security is non-root with a read-only root filesystem and all
  capabilities dropped.
- No credential dependency by default.

**AICR qualification**

- The component renders correctly across every supported deployer.
- Mirror and BOM coverage include the controller image.
- The health check is non-vacuous and read-only, per Decision 5.
- A representative certification runs to completion on real GPU hardware and
  reports the expected transport.

### Status against v0.1.0

| Artifact | Digest |
|---|---|
| Chart `v0.1.0` | `sha256:a9c7f23753dc4fafccba8b600644af265fa26a13bf95748392f37d010635d02c` |
| Image index `manager:v0.1.0` | `sha256:ed1e5928d9658988a18fe253b2dbaee729cf4ce14da368511b113f96a8bf07a0` |

Verified: a keyless cosign signature on the image against OIDC issuer
`https://token.actions.githubusercontent.com` with a certificate identity under
`https://github.com/NVIDIA/cluster-readiness-engine/`; a CycloneDX SBOM
attestation binding the image digest; `linux/amd64` and `linux/arm64`; coherent
chart `version` and `appVersion`; digest pinning through public values by
setting `manager.image.tag` to `v0.1.0@sha256:ed1e5928…`; and anonymous public
pull for both chart and image.

Four gates are unmet on this pin. None blocks registry-only admission; all are
tracked in [Follow-Up Decisions](#follow-up-decisions). Gaps 1 and 2 must close
before the stock-adoption amendment. Gaps 3 and 4 are met by AICR's own limits
(see [Amendment: AICR's limits](#amendment-aicrs-limits)) and do not block
stock adoption.

Supply chain — upstream release-workflow changes, not AICR work:

1. **No build provenance on the image.** The only attestation predicates
   present are `cyclonedx.org/bom` and `sigstore.dev/cosign/sign/v1`; a
   `slsaprovenance` query returns no match.
2. **No supply-chain artifacts on the chart.** `cosign tree` against the chart
   reports none — no signature, SBOM, or provenance. The chart is published by
   a `helm push` with no signing step.

#### Gap 1 closes at the shipped pin and gap 2 partly

The findings above are v0.1.0. Rechecked at the pin AICR ships:

| Artifact | Digest |
|---|---|
| Chart `v0.16.0` | `sha256:68dabb8bf3a8d3d1a0c4a955bda703a34a5cf28dffc2a928f3786c5927cfa90e` |
| Image index `manager:v0.16.0` | `sha256:a4c7661e3f72c319e661d139bf3b6495376f5cf3af627450923df352765aa97e` |

Both carry a cosign signature and a SLSA v1.0 provenance attestation, and both
verify against certificate identity
`https://github.com/NVIDIA/cluster-readiness-engine/.github/workflows/attest.yml@refs/tags/v0.16.0`
at the GitHub Actions OIDC issuer. The chart attestations bind the chart digest
— confirmed by running `cosign tree` against the digest rather than the tag.
Anonymous `helm pull` succeeds with an empty registry config, so no pull secret
is required.

Two details make the recheck non-obvious:

- `cosign verify-attestation --type slsaprovenance` **fails** on this pin. That
  shorthand resolves to SLSA v0.2 and the predicate here is
  `https://slsa.dev/provenance/v1`; use `--type slsaprovenance1`. A query by the
  shorthand reports no provenance on an image that has it.
- SBOMs bind the per-platform children, not the index. `cosign tree` on the
  index shows only the signature and provenance; the CycloneDX attestation is on
  `linux/amd64` and `linux/arm64` individually.

Gap 2 therefore closes only in part. The release-and-supply-chain gate above
asks for signature, SBOM, **and** provenance on both artifacts; the chart has
the first and third and no SBOM at all, so that gate still does not pass and
follow-up 2 stays open.

Execution safety — these live in the `Certification` API, so driving
`Certification` rather than `WorkloadRun` does not close them:

3. **No bound on a run's node footprint.** `CategoryOptions.NodesPerJob`
   carries `Minimum=1` and no maximum, but it sizes each group rather than the
   run: partitioning covers the whole matched node list, and
   `execution.maxConcurrent` defaults to `0` (unlimited). Only
   `target.nodeNames` caps the total.
4. **No total run deadline, and no cleanup guarantee.** `CertificationSpec`
   exposes only `timeoutPerJob` and `measurementTimeout`; `ExecutionSpec` adds
   `maxConcurrent` but no aggregate bound. Deleting a `Certification` does not
   confirm its workloads stopped — the delete carries no propagation policy,
   the controller drops its finalizer without observing child deletion, and
   the pod-drain barrier proceeds after a five-minute grace period regardless.

AICR bounds items 3 and 4 from the caller side per
[Decision 6](#6-aicr-bounds-certification-execution), which is what makes them
non-blocking here rather than merely deferred. The
[amendment below](#amendment-aicrs-limits) makes that permanent for the gate:
they stay upstream asks, and neither holds up stock adoption.

This list is not a full adjudication. The remaining gate categories —
Security, and the parts of Chart and CRD lifecycle and AICR qualification not
named above — are neither verified nor listed as gaps; they are adjudicated at
amendment time. Unassessed is not the same as passed. Nothing turns on this
for registry-only admission, since the entry stays inert until an overlay
references it.

## Amendment: AICR's limits

Gaps 3 and 4 above ask NVCRE for a run-level node cap, a
total run deadline, and a cleanup guarantee. AICR does not wait for them. Every
opt-in check that drives a `Certification` carries the limits below, each
enforced in the validator and none depending on a future NVCRE release:

| Limit | Value | Where |
|---|---|---|
| Node footprint | An explicit `target.nodeNames` list, capped at the node count each combination was qualified at (two on `eks` × `h100`); an empty list is refused | `creQualifiedEntries`, `buildCRECertification` |
| Wait for a terminal state | 30 minutes from creation, expiry reported as a failure; the same value is written to `spec.timeoutPerJob` as a backstop | `defaults.CRECertificationTimeout` |
| Measurement finalization | 5 minutes after the `Certification`'s terminal state is observed; expiry fails the check rather than falling back to provisional results | `defaults.CREMeasurementFinalizeTimeout` |
| Teardown | 10 minutes to delete the `Certification` and confirm its `TrainJob`s and GPU pods are gone; an unconfirmed teardown fails the check | `defaults.CRECertificationTeardownTimeout` |
| Orphans | A `Certification` labeled `app.kubernetes.io/managed-by=aicr-validator` and older than the sum of the three bounds above (45 minutes) is reclaimed by the next CRE check in the same namespace that reaches the reclaim step: one with a constraint, a qualified combination, and enough nodes | `defaults.CREOrphanReclaimAge` |

These satisfy the first two *Benchmark execution safety* bullets for a check
that observes them, while its validator pod lives. A pod that is killed never
runs its wait or its teardown, so for that case the run deadline falls back to
CRE's `spec.timeoutPerJob` (whose clock restarts when a workload is replaced)
and the cleanup bullet rests on the orphan reclaim alone, which needs a later
CRE check in the same namespace that gets as far as the reclaim step.

The gate attaches to the check, not to the pin: a new opt-in validator that
omits a limit does not meet it. Upstream bounds remain
welcome and stay tracked as follow-ups 3 and 4, but they are no longer
conditions for the stock-adoption amendment.

This amendment does not touch the other gate categories. The bisection
termination bullet is neither asserted nor claimed here, the chart SBOM (follow-up
2) is still absent, and *Security* and the unlisted parts of *Chart and CRD
lifecycle* and *AICR qualification* are still adjudicated at amendment time.

## Amendment: stock adoption on EKS GB300 kubeflow

This amendment is proposed with the change that adds it and takes effect on
maintainer approval. It admits `nvcre` to one stock recipe,
`gb300-eks-ubuntu-training-kubeflow` (`eks`, `gb300`, `ubuntu`, `training`,
`kubeflow`), and has it declare `nccl-cre-all-reduce-bw` with `>= 700` and
`nccl-cre-all-reduce-bw-net` with `>= 30`. No other overlay changes.

CRE reports one peak bus bandwidth per run. On GB300 the default peak is the
NVLS path over the NVL72 IMEX domain, so `nccl-cre-all-reduce-bw` stands in for
the TrainJob `nccl-all-reduce-bw-nvls` check. A second check,
`nccl-cre-all-reduce-bw-net`, stands in for the EFA-only
`nccl-all-reduce-bw-net`: its qualified entry sets `spec.env`
`NCCL_NVLS_ENABLE=0` and `NCCL_MNNVL_ENABLE=0` so the single reported peak is the
network path. An overlay cannot drop an inherited check (a non-empty `checks`
list is unioned with the parent's), so both TrainJob checks stay listed and the
validator skips each with the `superseded-by-cre` reason when the recipe declares
the matching CRE check and `creQualifiedEntries` qualifies the service and
accelerator for exactly that variant. A recipe whose CRE check would only skip,
or that does not declare it, keeps its TrainJob coverage. The skip code is added
to the redaction allowlist (`redact.PolicyVersion` v12).

The qualified entry names `spec.fabric: efa` so the run selects the EFA variant
explicitly instead of depending on CRE's node-label detection
([cluster-readiness-engine#576](https://github.com/NVIDIA/cluster-readiness-engine/issues/576),
[#591](https://github.com/NVIDIA/cluster-readiness-engine/pull/591), first in
v0.12.0). The `nccl-tests` image is pinned by digest from the committed `aws` /
`gb300` closure (`recipes/components/nvcre/workload-images-gb300.yaml`).

The choice of leaf follows from the wiring. `nvcre` needs Kubeflow Trainer, and
AICR has no optional-component mechanism, so attaching it to a shared base would
install its CRDs and cluster-scoped RBAC for every consumer, including the Slurm
and inference leaves. This leaf already carries `kubeflow-trainer` through the
`platform-kubeflow` mixin.

Measurement on CRE v0.12.0, 2026-11-18, 2× `p6e-gb300.36xlarge` (8 GPUs, one EFA
device per node), `Libfabric` transport asserted:

| Run | Image (NCCL, aws-ofi-nccl) | Peak bus bandwidth |
|---|---|---|
| CRE `Certification`, default (NVLS allowed), as run by the check | 2.31.2, 1.21.1 | 840.83 GB/s |
| TrainJob `nccl-all-reduce-bw-nvls`, same nodes | 2.27.7, 1.16.3 | 841.17 GB/s |
| CRE, NVLS and MNNVL disabled (EFA only) | 2.31.2, 1.21.1 | about 31 GB/s |
| CRE, NVLS and MNNVL disabled, TrainJob's image | 2.27.7, 1.16.3 | about 45 GB/s |
| CRE, NVLS and MNNVL disabled, intermediate image | 2.30.4, 1.19.0 | about 45 GB/s |
| TrainJob `nccl-all-reduce-bw-net`, same nodes | 2.27.7, 1.16.3 | 44.04 GB/s |

The EFA-only figure on the catalog's image is below the TrainJob floor of 40 and
recovers on both older images, so the drop arrives in the step from NCCL 2.30.4 /
aws-ofi-nccl 1.19.0 to 2.31.2 / 1.21.1. Setting `NCCL_IGNORE_DISABLED_P2P`,
`NCCL_SOCKET_IFNAME`, `NCCL_PXN_C2C=0`, `FI_EFA_USE_DATA_PATH_DIRECT=0` or
`NCCL_GIN_ENABLE=0` did not move it. The qualified entry stays on the latest
image rather than pinning back, and `nccl-cre-all-reduce-bw-net` declares a floor
of 30 (the verdict passes at 90% of the constraint, 27 GB/s) instead of 40. The
floor is a stopgap: raise it to 40 when the regression is fixed upstream. The
net entry also sets `spec.maxBytes: 4G`: at 31 GB/s the default 32G sweep did
not finish inside the 30-minute run budget (the first live attempt timed out),
and bandwidth is flat from 16M upward, so the cap does not change the peak. Which
of NCCL and aws-ofi-nccl regressed is unresolved, and the run used one EFA device
per node, so multi-EFA behavior is unmeasured.

Gate status at the `v0.12.0` pin, for this adoption:

| Gate | Status |
|---|---|
| Release and supply chain, chart and CRD lifecycle, security | Not re-adjudicated at v0.12.0; the v0.8.2 findings above are the last recorded assessment |
| Benchmark execution safety: node cap, run deadline, cleanup | Met by AICR's own limits (amendment above) |
| Benchmark execution safety: runtime closure inventoried and digest-qualified | Met for `aws` / `gb300` (`recipes/components/nvcre/workload-images-gb300.yaml`) |
| Benchmark execution safety: bounded fault-isolation bisection | Not asserted: the check drives `communication/nccl-all-reduce` only |
| AICR qualification: real GPU run on the expected transport | Met for both checks on EKS GB300 (2× p6e-gb300.36xlarge), run end to end with teardown confirmed (2026-11-18/19): `nccl-cre-all-reduce-bw` measured 840.83 GB/s vs `>= 700`; `nccl-cre-all-reduce-bw-net` measured 31.46 GB/s vs `>= 30`, in about 18 minutes |

The rows marked not re-adjudicated or not asserted are accepted risk if the
maintainers adopt, not passed gates; this amendment does not claim them.

Consequences for consumers of this leaf: a bundle installs the `nvcre` chart
(CRDs, `ClusterRole`s, `ClusterRoleBinding`s and `LogProfile`s) and a performance
run uses two nodes' GPUs for the CRE `Certification` as well as the TrainJob.

## Amendment: stock adoption on EKS and AKS H100 kubeflow

This amendment is proposed with the change that adds it and takes effect on
maintainer approval. It admits `nvcre` to two more stock recipes,
`h100-eks-ubuntu-training-kubeflow` and `h100-aks-ubuntu-training-kubeflow`
(`h100`, `ubuntu`, `training`, `kubeflow`; service `eks` and `aks`), and has each
declare `nccl-cre-all-reduce-bw` with `>= 300` and `cre-training-goodput` with
`>= 0.4`. No other overlay changes. `h100-gke-cos-training-kubeflow` is not
admitted: no committed closure covers `gcp`, because CRE derives that image from
the cluster's TCPXO plugin release, so the closure gate below would not be met.

Each CRE NCCL check stands in for the leaf's inherited TrainJob
`nccl-all-reduce-bw` on the same terms as the GB300 amendment: the TrainJob
check stays listed and is skipped as `superseded-by-cre`, and the CRE check
asserts the transport from the launcher log. `cre-training-goodput` has no
TrainJob counterpart, so it adds coverage rather than replacing any.

Unlike the GB300 leaf, both leaves keep the `platform-kubeflow` mixin and so
the registry's Kubeflow Trainer `2.4.0`, although NVCRE v0.12.0 documents
`2.2.1` only (#3949) and its `setup status` reports `2.4.0` as unsupported.
Holding `2.2.1` would bring back the Argo CD reconcile loop on Trainer's webhook
certificate Secrets (#3425) and would lower Trainer for every consumer of these
leaves. Both checks passed with Trainer `2.4.0` on AKS with CRE v0.12.0 and on
EKS with CRE v0.16.0. The earlier EKS runs with CRE v0.12.0 used Trainer
`2.2.0` and `2.2.1`.

The AKS entries set `spec.nicResourceName: rdma/hca_shared_devices_a`. CRE
requests `nvidia.com/mlnxnics` by default and does not detect the NIC resource on
Azure, and the Network Operator's shared RDMA device plugin advertises the
ND-series InfiniBand NICs under the `rdma/` name, so without it the workers stay
Pending. Both H100 combinations pin their images by digest from committed
closures: `workload-images.yaml` (`aws` / `h100`) and
`workload-images-azure.yaml` (`azure` / `h100`).

Measurements on CRE v0.12.0, 2026-12-02, 2 nodes each. The EKS cluster ran the
NodeWright tuning profile and Kubeflow Trainer `2.2.0`, installed by hand; the
AKS cluster ran Trainer `2.4.0` and the shipped `tuningEnabled: false`, which
keeps NodeWright's RDMA host preparation and drops the `nvidia-tuned` profile:

| Leaf | Hardware | `nccl-cre-all-reduce-bw` | `cre-training-goodput` |
|---|---|---|---|
| `h100-eks-ubuntu-training-kubeflow` | 2× p5.48xlarge, `Libfabric` | 490.00 GB/s | 0.5761 and 0.5807 |
| `h100-aks-ubuntu-training-kubeflow` | 2× Standard_ND96isr_H100_v5, `IBext_v11` | 461.86 GB/s | 0.6272 |

A later EKS run on a cluster installed from an earlier revision of
`h100-eks-ubuntu-training-kubeflow` that held Kubeflow Trainer `2.2.1`, so Trainer
`2.2.1` and CRE v0.12.0 came from the bundle rather than a manual install,
measured 489.64 GB/s and a goodput ratio of 0.6128 (459.3 TFLOPS per GPU). That
run disabled `dcgmExporter` in the gpu-operator values, because the exporter
crash-loops on the NodeWright-tuned `7.0.0-1014-aws` kernel and blocks the chart's
wait; neither check uses it.

On 2026-12-04 the AKS cluster was reset to its freshly provisioned state and
installed from the shipped `h100-aks-ubuntu-training-kubeflow` bundle, so
Kubeflow Trainer `2.4.0`, CRE v0.12.0 and `tuningEnabled: false` all came from the
recipe. `nccl-cre-all-reduce-bw` measured 457.68 GB/s over `IBext_v11` and
`cre-training-goodput` 0.6106 (435.40 TFLOPS per GPU). Neither pinned workload
image carries `/opt/megatron-lm`, so that goodput run cloned Megatron-LM from
GitHub at `core_v0.15.2`.

On 2026-12-15, an [EKS H100 fresh-install UAT](https://github.com/NVIDIA/aicr/actions/runs/49556445714)
ran CRE v0.16.0 with Kubeflow Trainer `2.4.0`. `nccl-cre-all-reduce-bw` measured
489.6 GB/s against the 300 GB/s floor. `cre-training-goodput` passed its
`>= 0.4` constraint; the published evidence records the verdict but not the
exact ratio. Teardown succeeded. This run did not test an in-place upgrade.

The AKS leaf's inherited TrainJob floor of 150 is provisional, taken from an
untuned 157 GB/s run (#1337); the CRE floor of 300 is the figure the EKS and GKE
H100 leaves hold and sits below the tuned measurement. Goodput figures are single
measurements, and startup time counts against the ratio, so `>= 0.4` is a floor
well below them.

Gate status for this adoption:

| Gate | Status |
|---|---|
| Release and supply chain | Not met at v0.12.0: the chart is signed and carries provenance but has no SBOM ([gap 2](#gap-1-closes-at-the-shipped-pin-and-gap-2-partly)), so follow-up 2 stays open |
| Chart and CRD lifecycle | Not re-adjudicated at v0.12.0; the v0.8.2 findings above are the last recorded assessment |
| Security | Never adjudicated |
| Benchmark execution safety: node cap, run deadline, cleanup | Met by AICR's own limits |
| Benchmark execution safety: runtime closure inventoried and digest-qualified | Met for the images on `aws` / `h100` and `azure` / `h100`; not met for the Megatron-LM source the goodput workload clones at a mutable tag when the workspace and image provide none |
| Benchmark execution safety: bounded fault-isolation bisection | Not asserted: the checks drive `communication/nccl-all-reduce` and `training/nemotron5-8b` only |
| AICR qualification: real GPU run on the expected transport | Met for both checks on both leaves, run end to end with teardown confirmed: Trainer `2.4.0` on AKS (CRE v0.12.0) and EKS (CRE v0.16.0); earlier EKS runs used Trainer `2.2.0` and `2.2.1` |

The rows marked not met, not re-adjudicated, never adjudicated or not asserted
are accepted risk if the maintainers adopt, not passed gates. For the Megatron-LM source the risk
is concrete: neither pinned workload image carries `/opt/megatron-lm`, so a
stock goodput run executes code cloned from a mutable tag. AICR's check cannot
run on a disconnected cluster: the `Certification` it generates mounts no
workspace and takes no custom image, so it fails at the clone. Only a
`Certification` written by hand can supply the source.

Consequences for consumers of these leaves: a bundle installs the `nvcre` chart
(CRDs, `ClusterRole`s, `ClusterRoleBinding`s and `LogProfile`s), runs it
against a Trainer NVCRE does not list as supported, and a performance run
uses two nodes' GPUs for the CRE `Certification`s as well as the TrainJob.
AICR ships `rbac.scope: cluster`, under which the chart binds `nvcre-run-role`
cluster-wide: the NVCRE manager can create and delete ConfigMaps,
PersistentVolumeClaims, ResourceClaimTemplates, ComputeDomains,
TrainingRuntimes and TrainJobs, and read pod logs, in every namespace.

## Non-Goals

- Adding `nvcre` to any stock recipe other than the ones in
  [Amendment: stock adoption on EKS GB300 kubeflow](#amendment-stock-adoption-on-eks-gb300-kubeflow)
  and
  [Amendment: stock adoption on EKS and AKS H100 kubeflow](#amendment-stock-adoption-on-eks-and-aks-h100-kubeflow).
- Introducing certification results into [ADR-007](007-recipe-evidence.md)
  recipe evidence.
- Vendoring, patching, or republishing the upstream chart.
- Replacing the existing NCCL bandwidth checks on the current TrainJob path
  outside the adopted leaves.

Opt-in AICR validators that drive `Certification` are **in scope** and are not
a non-goal. Outside the adopted leaves they stay off stock overlays, assert
the expected transport per [Context](#context), and observe Decision 6.
Flipping any other overlay to them is a separate stock-adoption amendment.

## Consequences

**Positive.** Stock recipes are unchanged, so no existing user acquires
NVCRE's CRDs, cluster-scoped RBAC, or runtime cost. Registry-only admission
does not wait on upstream, so opt-in adopters get the component now. All four
open gaps are named concretely with verifiable close conditions.

**Negative.** AICR carries a component whose pin does not yet pass every gate.
Two of the four gaps are mitigated only by caller discipline (Decision 6), so
an opt-in validator that ignores it can strand GPU capacity — a risk that
exists until upstream adds a run-level node-footprint cap, a run deadline, and a
deletion that confirms child workloads stopped. A validator that observes
Decision 6 can still strand it when its pod is killed, until a later CRE check
in the same namespace reclaims the orphan. Since the amendment, the node cap,
run deadline, and cleanup bullets no longer block stock adoption for a
validator that observes them, because AICR's own limits satisfy the gate; the
chart SBOM, the runtime closure (follow-up 5), and the gates still unassessed
do, so the PoC's measured value is not yet available to stock recipes.

## Follow-Up Decisions

1. ~~Upstream: add build provenance to the controller image, attributable to
   the release workflow and meeting a stated SLSA build level.~~ Closed at
   v0.2.0 and still verifying at the v0.16.0 pin — SLSA v1.0 provenance
   verifies against the release workflow identity.
2. Upstream: publish a chart SBOM. ~~Sign the Helm chart and publish chart
   provenance.~~ Signature and SLSA v1.0 provenance have been present since
   v0.2.0 and bind the chart digest; the **SBOM** is still absent at v0.16.0,
   because the CycloneDX attestation covers the image's per-platform children
   only. Open, so item 6 is not yet reached.
3. Upstream: add a run-level cap on the node footprint, so a `Certification`
   cannot span every matched node without an explicit `target.nodeNames`. Not
   a stock-adoption gate; AICR's own cap applies.
4. Upstream: add a total run deadline to `CertificationSpec`, and make
   deletion establish that child workloads stopped — foreground propagation,
   a finalizer held until children are gone, or an equivalent guarantee. Not
   a stock-adoption gate; AICR's own teardown confirmation applies.
5. Upstream: publish the workload runtime closure as digest-pinned,
   discoverable artifacts, so the catalog's images and fetched source can be
   inventoried and mirrored. AICR now derives the closure for the supported
   paths itself (`recipes/components/nvcre/workload-images.yaml`), which makes
   the images mirrorable but does not remove the upstream ask: the inventory
   has to be re-derived on every chart bump because the catalog ships inside
   the manager image.
6. AICR: record the qualified artifact set in this ADR's Status once items 1, 2,
   and 5 close, and re-run the gates against that pin. Items 3 and 4 are not
   conditions.
7. AICR: a separate amendment for any stock-recipe adoption, which requires
   the full gate set to pass. The EKS GB300 kubeflow leaf is proposed by the
   2026-11-18 amendment with open gates recorded there; every other recipe still
   needs its own.
