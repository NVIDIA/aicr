# ADR-034: Configure multiple GPU pools in one cluster

## Status

**Proposed** — 2026-12-01. Related to
[#2516](https://github.com/NVIDIA/aicr/issues/2516).
The model and defaults below are proposals for maintainer review, not
implemented behavior, accepted estimates or hardware support claims.

## Introduction

AICR currently resolves one GPU configuration at a time. A cluster may need
H100 nodes for training and L40S nodes for inference, or two pools of the same
GPU model with different drivers or tuning. GPU model alone cannot identify
these pools.

This proposal extends AICR’s cluster configuration to include named GPU
pools, each with its own criteria, placement and software settings, while
retaining shared settings at cluster scope. Resolve each pool using the
existing recipe engine, separate pool-owned resources,
and combine compatible shared configuration before bundling. One shared GPU
Operator manages the pool-specific driver objects. Existing single-pool
workflows retain their behavior.

## Background and Existing Support

- **Resolution** matches criteria against the catalog and merges the selected
  layers into concrete component settings. See
  [Recipes, Overlays, and Mixins](../contributor/recipe.md).
- **Bundling** turns a resolved configuration into deployment artifacts that
  Helm or another deployment tool applies. See
  [Generating Bundles](../user/bundling.md).

Source was reviewed at
[`f784d2f`](https://github.com/NVIDIA/aicr/tree/f784d2f).

| Current AICR surface | Limitation |
|---|---|
| [AICRConfig](../../pkg/config/config.go) / [Criteria](../../pkg/recipe/criteria.go) | Desired inputs already have a configuration document, but each resolution names one accelerator and one accelerated-node selector/toleration set. |
| [RecipeResult](../../pkg/recipe/metadata.go) | One merged component set and scalar driver-state metadata cannot describe several independent pool results without changing their meaning. |
| [Driver manifest](../../recipes/components/gpu-operator/manifests/nvidia-driver.yaml) | Emits one default policy. [Draft #4115](https://github.com/NVIDIA/aicr/pull/4115) adds named, scoped policies, not multi-pool composition. |
| [AICR operator placement](../../api/operator/v1alpha1/clusterruntime_types.go) and [discovery](../../pkg/operator/discovery/nodes.go) | Fixed system/accelerated groups; the accelerated group must be nonempty and homogeneous. |
| Snapshot / validation | [Driver observation](../user/component-catalog.md#gpu-operator) samples one node; [#4063](https://github.com/NVIDIA/aicr/issues/4063) records mixed-product NCCL placement problems. |

GPU Operator v26.7.3, pinned by AICR, already supports several
[selector-scoped NVIDIADriver resources](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/26.7/nvidia-driver-configuration.html)
under one operator. Driver versions, kernel parameters and upgrade policies
can vary. Toolkit, device-plugin and exporter image versions remain shared
in the existing
[ClusterPolicy template](https://github.com/NVIDIA/gpu-operator/blob/v26.7.3/deployments/gpu-operator/templates/clusterpolicy.yaml).
The chart's
[`extraObjects`](https://github.com/NVIDIA/gpu-operator/blob/v26.7.3/deployments/gpu-operator/templates/extra-objects.yaml)
can package additional resources; no chart change is established as necessary.

## Requirements and Scope

- Express distinct named pools, including same-model software differences.
- Apply shared components once; reject incompatible settings before bundling.
- Keep pool placement, observations, validation and resource identity distinct.
- Preserve other pools and existing single-pool behavior during updates.
- Bind results to the configuration and nodes actually checked.

The initial scope is fresh pools, whole GPUs, one model per node and explicit
workload selection. Dynamic scheduling, MIG/sharing, new monitoring systems,
comprehensive per-node compliance and new infrastructure drain/replacement
guarantees are separate. Existing guarantees and demonstrated multi-pool
regressions remain in scope. Driver-ownership migration is follow-on unless
the first required support case establishes it as a prerequisite.

## Alternatives Considered

Authoring shape, resolution strategy and saved representation are separate
choices. A single input with a pool list can still resolve each pool separately.

| Strategy | Assessment |
|---|---|
| One shared recipe plus a list of driver policies | Smallest solution when differences are limited to drivers, kernel parameters and upgrade policy. Does not express independently selected fabric, NodeWright or workload stacks. |
| Resolve each pool, then compose declared scopes — proposed | Reuses catalog matching for each environment and exposes non-driver differences. Requires explicit component-scope rules and an aggregate result. |
| Deploy independent complete bundles per pool | Duplicates shared-resource ownership and discovers conflicts too late. |
| Replace the resolver with a pool-aware matching engine | Could produce the same aggregate directly, but changes matching and overlay behavior without a demonstrated need. |

The proposed strategy keeps the small driver-policy case while allowing
independent pool criteria. Existing GB200/GB300 NVKE recipes already differ in
kernel, fabric and NodeWright requirements, so driver pins alone are not a
sufficient general model. Initial composition supports the explicit scopes
below; unhandled differences fail rather than being merged speculatively.

## Proposed Decision

### Input, resolution and saved result

Extend `AICRConfig.spec.recipe` with `pools` and typed `shared` choices.
Service identifies the cluster environment and cannot vary by pool. Cluster
criteria provide OS, intent and platform defaults, which pools may override;
accelerator selection belongs to each pool. Require unique pool IDs and
nonempty selectors. Include tolerations and optional `desiredNodes`; explicit
zero differs from omission. Keep legacy single-pool input unchanged.

Process the complete request in this order:

1. Validate identities, placement and supported configuration fields.
2. Resolve each pool with scalar `Criteria`, its placement and pool-scoped
   observations, using one pinned catalog and AICR version.
3. Extract declared pool-owned settings/resources; normalize remaining shared
   defaults and compare them. Explicit shared choices go through normal
   recipe validation and must agree with resolved requirements.
4. Produce one resolved aggregate and resource ownership map, then bundle it.

Propose a new `ClusterRecipeResult` containing common input/catalog digests,
the pool results, shared components and pool-to-resource associations. Keep
existing `RecipeResult` fields and scalar metadata meanings unchanged. Apply
[ADR-022](022-artifact-maturity-and-deprecation.md): introduce the new kind on
its default beta track (`aicr.run/v1beta1` at this baseline), with a maturity-map
row and read-gate entry. Old binaries must reject unsupported input/results.
Exact field spelling is provisional; this ownership and compatibility boundary
is the proposed decision. CLI, SDK and REST API use the same contract.

### Worked example

The following is proposed authoring syntax, not input accepted by today's CLI.
It assumes matching catalog entries; versions illustrate differences rather
than qualify a hardware/driver pair.

```yaml
kind: AICRConfig
apiVersion: aicr.run/v1beta1
spec:
  recipe:
    criteria: {service: nvke, os: ubuntu}
    shared:
      components:
        gpu-operator: {version: v26.7.3}
    pools:
      - id: training
        criteria: {accelerator: h100, intent: training}
        nodeSelector: {example.com/gpu-pool: training}
        tolerations: ["dedicated=gpu:NoSchedule"]
        desiredNodes: 2
        driver: {version: "595.91.07", kernelConfig: training-kernel}
      - id: inference
        criteria: {accelerator: l40s, intent: inference}
        nodeSelector: {example.com/gpu-pool: inference}
        tolerations: ["dedicated=gpu:NoSchedule"]
        desiredNodes: 1
        driver: {version: "580.126.20"}
```

`training-kernel` denotes pool-owned kernel configuration carried by that
pool's resolved component/manifests. It must exist; arbitrary references are
not enough to construct it. Shared-component agreement is still required.

| Generated inventory | Owner / association |
|---|---|
| One GPU Operator release and ClusterPolicy; one NFD installation | Shared cluster configuration. Driver-CR mode on; automatic default driver off. |
| `NVIDIADriver/aicr-training` | Pool `training`, its selector/tolerations and version `595.91.07`. |
| `ConfigMap/aicr-training-kernel` | Pool `training`; referenced by its driver object. |
| `NVIDIADriver/aicr-inference` | Pool `inference`, its selector/tolerations and version `580.126.20`. |
| ClusterRecipeResult | Both pool results, shared releases, source digests and the associations above. |

Different driver versions are allowed after extraction. Different final shared
toolkit versions fail with the two pool IDs and conflicting field; duplicate
pool IDs or ambiguous selectors fail before generating a deployable bundle.

### Field ownership and composition

Current recipes put driver and shared settings inside the same `gpu-operator`
component. Ordinary name-keyed overlay merging would collapse those entries.
Composition must split the scopes first, not compare or concatenate complete
resolved components.

| Initial scope | Composition rule |
|---|---|
| GPU Operator / NFD release identities, versions and common settings; toolkit/device-plugin/exporter versions | One shared configuration. Final normalized values must agree; no newest-version, first-pool or last-writer selection. |
| Driver version/type, module configuration, supported driver sidecars and upgrade policy | Extract legacy driver values or existing NVIDIADriver values into pool-owned driver objects. A typed pool override takes precedence over that pool's recipe default and is validated normally. |
| Driver selectors/tolerations and auxiliary manifests | Use the pool placement; assign stable pool-qualified names and rewrite references. Missing references fail. |
| Other NodeWright/network/fabric differences | Require a reviewed component-specific scope rule. Reject conflicting or unclassified differences; do not invent a generic deep merge. |

Conflicting shared explicit values are errors, not overrides that hide another
pool's requirements. Combine required component identities and dependencies;
an explicit disable conflicting with a requirement, or a dependency cycle,
fails. Identical shared objects may coalesce; same-identity objects with
different content fail. Preserve pre/post-manifest ordering and reject
cross-pool references to a pool-owned object unless explicitly supported.
Reconcile this aggregate with [ADR-018](018-class-partitioned-bundles.md), which
partitions one resolved recipe today; leave that historical decision unchanged.

Pool placement is not a shared-value conflict. Shared controllers retain
cluster-level placement. Shared node services must cover the selected pools,
including their required tolerations, using that component's supported
placement mechanism. If it cannot express the required placement, reject the
combination rather than silently using one pool's selector.

### Membership, observations and updates

The integration provisions one permitted pool-label key, common to all pools,
with a distinct value per pool; each selector must include it. NVKE already
accepts pool labels and taints and checks their propagation. AICR consumes them rather than creating
infrastructure pools. Carry tolerations into driver and validator placement.

| Situation | Proposed behavior |
|---|---|
| Declared pool has no observed nodes | Offline generation allowed. Live results say not exercised/unavailable, never a GPU-validation pass. Explicit `desiredNodes: 0` distinguishes intentional zero from a missing required pool. |
| GPU node matches no configured pool | No generated driver policy; report outside configured coverage. Targeted generation continues unless a shared safety check fails. No whole-cluster qualification claim. |
| Duplicate ID or overlapping pool selection | Reject. Distinct values on the required label key make selectors disjoint even before nodes exist. |
| Pool is renamed or removed | Rename is explicit resource replacement; removal affects only its managed objects. Retain shared objects and assess transitions through existing upgrade approval. |

Snapshot-agent placement is not inventory scoping: topology collection lists
cluster Nodes. Retain that inventory and derive pool views for matching and
validation. Record pool ID, checked nodes and configuration identity; do not
reinterpret one sampled observation as evidence for an entire pool. Per-pool
counts drive pool checks; aggregate counts drive shared sizing under
[ADR-030](030-node-count-sizing.md).

Resource names derive deterministically from pool ID within the existing
single-cluster release ownership boundary. Invalid or colliding normalized
names fail. Settings edits retain identity. Results identify which pool failed
selection, configuration, installation or validation.

### Deployment path

For the initial NVIDIA Kubernetes Engine (NVKE) POC, extend the existing
[tenant-runtime path](https://github.com/dsx-ai-factory/nvke/blob/00d375a74311c6f6acec85a65e510a5fb4c9f2ab/controller/test/e2e/tenant_gpu_runtime_test.go#L124):
AICR CLI generation, bundled `deploy.sh`, then AICR validation. This is a
concrete starting path, not a decision about all future NVKE deployment.
Preserve ownership, dependencies and identities across all seven generators:
Helm, Helmfile, Argo CD, Argo CD Helm, Flux, Terraform and Fleet.

The CLI generates artifacts; deployment engines apply them. If subsequently
used, the [AICR operator](027-aicr-operator.md) consumes the same aggregate and
must adapt its scalar criteria, placement and readiness gates. Current empty
and homogeneous-group checks cannot simply be removed. Do not qualify that
future path using CLI-only evidence.

## Consequences

AICR gains a maintained field-scope contract, an aggregate artifact and consumer
updates. Each newly supported pool-specific component needs explicit ownership,
reference and validation rules. Some independently valid recipes will fail
composition because their shared requirements conflict; diagnostics must name
that conflict rather than silently choose a winner. Stable pool identities
also become part of upgrade assessment. Implementation effort follows this
contract and component review, not the earlier manifest prototype estimates.

## Validation and Implementation Planning

Test the example's split, allowed driver differences and rejected shared
conflicts; add two same-model pools with different settings to catch accidental
keying by accelerator. Preserve legacy single-pool behavior. Cover stable
reload/identity, empty and unmatched pools, tolerations, scoped validation and
resource removal.
Coordinate discovery/placement with [#3922](https://github.com/NVIDIA/aicr/issues/3922)
and evidence compatibility with [#3923](https://github.com/NVIDIA/aicr/issues/3923).

Reuse existing AICR renderer/component tests and NVKE's simulated baseline.
Add integration-specific cases, not a second full AICR qualification suite.
Simulation proves control behavior. For selected physical pools, compare
intended and observed software, run a GPU workload, and record checked nodes,
exact recipes/bundles, component versions and limitations.

Select a small set of qualification cases, then attach results as obtained.
That record is not a configuration allowlist: unlisted otherwise-valid inputs
remain unqualified rather than rejected solely for being unlisted. Existing
constraints and known incompatibilities still apply. Check required non-driver
settings against the pinned components before claiming support; rendering does
not establish hardware compatibility.

## Decisions Requiring External Agreement

- Customer-priority combinations and the first supported configuration set.
- Whether existing-cluster driver-ownership migration is required initially.
- Hardware access, execution ownership and responsibility for requalification.

Maintainers are asked to review the concrete contract above. Field names,
package boundaries and ticket/PR breakdown can be refined without asking
reviewers to supply the missing architecture or compatibility research.

Created with AI assistance
