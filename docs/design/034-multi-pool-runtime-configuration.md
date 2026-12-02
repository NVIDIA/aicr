# ADR-034: Configure multiple GPU pools in one cluster

## Status

**Proposed** — 2026-12-01. Related to
[#2516](https://github.com/NVIDIA/aicr/issues/2516).
This is a design proposal, not implemented behavior or a support claim.
Maintainers have not accepted its model, scope or implementation estimates.

## Introduction

AICR currently describes a cluster using one GPU configuration. Multi-pool
support requires a cluster configuration containing a list of named node
pools, each with its own GPU model and software settings, such as driver
version and tuning options.

For example, a cluster could use H100 nodes for training and L40S nodes for
inference. Training and inference pools could also use the same GPU model but
need different driver versions or tuning. The GPU model alone therefore
cannot identify a pool: each pool needs its own identity and configuration.
These examples motivate the model; they do not promise support for every
hardware and software combination.

Some settings still belong to the cluster as a whole, including the shared
GPU Operator installation. Giving each pool a complete, independent stack
could install that operator twice, overwrite its settings, or remove
resources another pool needs. AICR must distinguish shared configuration
from pool-specific configuration and check that they can coexist.

This proposal adds named GPU pools and explicit shared settings to AICR's
cluster configuration, while preserving existing single-pool workflows.
Pool-specific settings must remain separate, and shared components must have
one compatible configuration and one deployment owner.

## Background and Existing Support

### Resolution and bundling

- **Recipe resolution** matches inputs such as GPU model, operating system
  and workload intent against the catalog and merges the selected layers
  into one concrete component configuration. See
  [Recipes, Overlays, and Mixins](../contributor/recipe.md).
- **Bundling** turns that resolved configuration into deployment artifacts,
  such as Helm values or Argo CD applications. The selected deployment tool
  applies them to the cluster. See [Generating Bundles](../user/bundling.md).

### Current AICR model

Source was reviewed at
[`f784d2f`](https://github.com/NVIDIA/aicr/tree/f784d2f).

| Surface | Current behavior | Required design change |
|---|---|---|
| Recipe selection | [`Criteria`](../../pkg/recipe/criteria.go) names one accelerator; [`RecipeResult`](../../pkg/recipe/metadata.go) contains one criteria set and merged component configuration. | Represent each pool's desired configuration and resolve shared requirements together. |
| Driver objects | The opt-in [driver manifest](../../recipes/components/gpu-operator/manifests/nvidia-driver.yaml) emits `NVIDIADriver/default` with `spec.default: true`. [Draft #4115](https://github.com/NVIDIA/aicr/pull/4115) adds named, selector-scoped policies. | Compose several policies safely; named-policy rendering alone does not supply multi-pool inputs or shared ownership. |
| AICR operator | [`Placement`](../../api/operator/v1alpha1/clusterruntime_types.go) has system and accelerated groups. [Discovery](../../pkg/operator/discovery/nodes.go) rejects heterogeneous observed tuples in the accelerated group. | Represent several accelerated pools and assess each against its own requirements. Do not simply remove the heterogeneity check. |
| Snapshot and validation | The [driver-loaded observation](../user/component-catalog.md#gpu-operator) samples one GPU node. [Issue #4063](https://github.com/NVIDIA/aicr/issues/4063) describes NCCL placement problems with mixed product labels. | Select the intended pool, preserve cluster inventory, and identify the nodes and scope actually checked. |
| Bundle ownership | [ADR-018](018-class-partitioned-bundles.md) proposes partitioning one resolved recipe without duplicating component ownership; it does not change recipe resolution. | Reconcile multi-pool composition with those ownership rules rather than independently deploying one complete recipe per pool. |

### GPU Operator already supports multiple driver configurations

AICR pins GPU Operator v26.7.3. Its documented
[NVIDIADriver model](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/26.7/nvidia-driver-configuration.html)
lets one operator manage several driver resources selected by node labels.
Driver versions, kernel parameters and upgrade policies can differ between
those resources. The operator creates the required driver DaemonSets; an
operator installation per pool is not needed for these differences.

The pinned chart can package extra resources through
[`extraObjects`](https://github.com/NVIDIA/gpu-operator/blob/v26.7.3/deployments/gpu-operator/templates/extra-objects.yaml).
An offline render of the unmodified chart with two scoped driver resources
produced one operator Deployment, one ClusterPolicy and two NVIDIADriver
objects. This demonstrates artifact generation, not successful driver loading
or GPU execution on the selected hardware.

| Configuration | Scope in the existing ClusterPolicy path |
|---|---|
| Driver version, kernel parameters and upgrade policy | Can vary through selector-scoped NVIDIADriver resources. |
| Toolkit, device-plugin and exporter image versions | Specified once in the shared [ClusterPolicy template](https://github.com/NVIDIA/gpu-operator/blob/v26.7.3/deployments/gpu-operator/templates/clusterpolicy.yaml); driver-CR support does not make these arbitrarily configurable per pool. |
| Default driver coverage | An optional default resource covers otherwise unmatched GPU nodes; explicitly selected resources take precedence. Non-default selectors must not overlap. |

AICR therefore needs to represent and compose an existing upstream driver
mechanism. Remaining component work depends on the particular non-driver
settings and hardware combinations required by the integration; no GPU
Operator code or chart change has been established as necessary.

## Requirements

- Describe multiple named GPU pools, including distinct software settings for
  the same model when the selected integration requires them.
- Install shared components once and reject incompatible shared settings.
- Keep pool-specific configuration and validation within the selected pool.
- Record reproducible desired configuration and accurately scoped results.
- Add, update or remove one pool's configuration without silently changing
  another pool or transferring ownership of shared components.
- Preserve existing single-pool behavior and the separation between AICR
  configuration generation, deployment engines and component operators.

## Non-Goals

- Dynamic workload placement, preferences, fallback or scheduler extensions.
  Workloads explicitly select a GPU type or pool in the initial integration.
- General fixes for single-node sampling, continuous per-node compliance,
  replacement-capacity gates or uninterrupted-workload guarantees. Pool
  scoping must be correct and coverage limitations must remain visible.
- New monitoring collectors, dashboards or alerting systems. Pool-specific
  configuration, installation and validation failures must still be identifiable
  in AICR results and, where applicable, AICR operator status.
- Migrating existing ClusterPolicy-managed drivers to NVIDIADriver ownership
  in the first POC. Fresh pools are the proposed starting point; maintainers
  must confirm whether migration is a prerequisite for the intended consumer.
- MIG, GPU sharing, or different GPU models inside one node in the first
  qualification matrix.
- Claiming hardware support from generated manifests or simulated GPUs.

## Alternatives Considered

| Approach | Benefit | Tradeoff |
|---|---|---|
| Compose pool-specific resolutions before bundling — proposed | Reuses per-environment catalog matching; makes shared conflicts and the complete desired state explicit before deployment. | Requires an aggregate model and changes to consumers, evidence and operator plans. Independent recipe results cannot simply be concatenated. |
| One recipe with embedded pool sections | Keeps one top-level desired-state artifact and can express shared settings directly. | Extends scalar matching, overlay composition and their consumers; the boundary between shared and pool fields still needs design. This remains a viable alternative for maintainer review. |
| Deploy one independent complete bundle per pool | Appears to reuse existing commands without a new composition model. | Duplicates ownership of shared components and cannot safely detect conflicts across deployments; not proposed. |
| Only move driver pins into accelerator layers | Useful smaller change for per-accelerator defaults. | Does not represent several pools, same-model overrides, shared ownership or scoped validation; insufficient for multi-pool enablement. |

## Proposed Decision

Compose pool-specific recipe resolutions into one cluster configuration
before generating deployment artifacts. Resolve every pool against the same
pinned catalog and AICR version, preserve each pool's identity and settings,
and reject incompatible shared requirements before producing a deployable
result.

This is the proposed mechanism for the named-pool model introduced above.
Whether the composed result extends `RecipeResult` or uses a new versioned
aggregate remains an API decision for review. The CLI, SDK, REST API and any
selected AICR operator integration must consume the same model.

### One desired configuration with explicit pool identity

The integration supplies a stable ID, node selection, recipe criteria and
software overrides for each pool. GPU product discovery verifies the declared
hardware; it does not define pool identity. Two pools may have the same GPU
product while requesting different driver settings.

For example, the desired state could contain the following information.
This table illustrates the information required, not a committed API schema.

| Scope | Identity | Configuration |
|---|---|---|
| Cluster | Shared runtime | One GPU Operator and NFD installation with agreed versions/settings. |
| Pool | `training` | A stable pool selector, H100 criteria, and its selected driver and tuning. |
| Pool | `inference` | A distinct pool selector, L40S criteria, and its selected driver and tuning. |

Require unambiguous pool membership. A first implementation can require an
integration-supplied pool label with a distinct value per pool, rather than
attempting to prove arbitrary selectors disjoint. Validate duplicate IDs,
missing selector identity, overlapping selection and observed mismatches.
Define empty-pool behavior separately from unmatched-node behavior: a declared
pool scaled to zero is not evidence of a configuration failure or available
GPU capacity.

An observed GPU node outside the configured pools must be reported; it must
not silently receive a default driver configuration from this composition.
Whether it blocks all changes or only prevents a complete-cluster support
claim remains an explicit review question. Discovery must also work before
GPU Feature Discovery has populated product labels.

### Resolve together and assign each resource one owner

The composition step records which requirements are shared and which may
vary by pool. This classification must
be explicit for the affected components; do not infer it merely from values
being equal in one example.

- Shared release identity, chart version and shared values must agree. On
  disagreement, report the pools and fields in conflict. Do not choose the
  newest version, the first pool, or the last applied values.
- Generate one managed instance of each shared component. Its deployment
  owner applies its Helm release and associated objects; each pool does not
  independently install or own another copy of that release.
- Generate stable, uniquely named pool objects with disjoint placement.
  For the explicitly scoped POC, disable automatic default-driver creation
  and generate the intended pool policies. Upstream also supports an explicit
  default fallback; adopting it requires a defined unmatched-node policy,
  rather than treating every default resource as a conflict.
- Shared components may need to reference the configured pools; shared does
  not mean immutable. Recompute those references explicitly when pools change
  and report the effect on all pools that depend on the component.

This requires a defined composition contract, not an unrestricted deep merge
of complete recipes. Network/fabric components, toolkit settings, NodeWright
rules and kernel tuning must be reviewed individually: some settings may be
shared while their generated node configuration must be scoped.

Reconcile this model with [ADR-018](018-class-partitioned-bundles.md). Its
resolve-once/partition invariant currently concerns one recipe; extending it
to multiple pool resolutions is a design change, not behavior already
provided by class partitioning.

### Generate and deploy one coherent configuration

The resulting artifact records pool identities, selectors, resolved pool
recipes, shared configuration, resource ownership and input digests. Exact
serialization and API versioning require review before implementation.
Existing single-pool inputs retain their behavior; introducing composition
must not silently reinterpret a saved single-pool recipe.

All supported deployers must preserve the same resource identities,
dependencies and ownership. Generation tests cover Helm, Argo CD,
Argo CD Helm, Flux, Helmfile, Terraform and Fleet. Deployment qualification
is separate and must identify which engine and configuration were exercised.

The CLI generates configuration; it does not acquire a reconciliation loop.
Under [ADR-027](027-aicr-operator.md), the AICR operator coordinates AICR jobs
and writes deployment-engine objects; the engine installs shared releases
and driver objects, and GPU Operator manages the GPU software. There must be
one authoritative deployment path per resource, including explicitly
preinstalled resources if that integration supports them.

If NVKE uses this operator path, adapting the scalar criteria, placement,
discovery gates, plans, readiness and status is required implementation.
Keep homogeneity checks within each declared pool where they are necessary;
do not accept heterogeneous nodes by weakening checks across the board.

### Keep results and updates scoped accurately

Snapshot consumers must distinguish the selected pool's observations from
cluster inventory. A validator for one pool must not schedule into another
because it happens to expose `nvidia.com/gpu`. Record pool identity, actual
checked nodes and the deployed recipe/bundle identity in results and signed
evidence. Review evidence-format compatibility with
[#3923](https://github.com/NVIDIA/aicr/issues/3923).

Recording a sampled result is not proof that every node passed. Preserve
sampling limitations and avoid relabeling a scoped observation as a
whole-cluster verdict. Correcting general sampling coverage is separate work,
not an implicit prerequisite to composing pool configurations.

Configuration and validation diagnostics identify the affected pool and
whether the failure concerns selection, conflicting shared settings,
installation or validation. The AICR operator preserves that identity in the
status it owns; a successful pool must not conceal another pool's failure.
These are reporting requirements for the selected workflow, not a new
continuous monitoring or compliance service.

Updates compare both shared and pool-specific resources using
[ADR-021](021-component-upgrade-safety.md). A pool change cannot silently
change another pool's desired driver or delete a shared release. A shared
change must expose the affected pools and keep the existing upgrade approval
rules. Infrastructure pool deletion and general drain/replacement policy
remain with the integration and existing lifecycle owners.
Existing guarantees must continue to hold across pools. A demonstrated
multi-pool regression or dependency remains in scope; general lifecycle
hardening is not added without establishing that connection.

## Consequences

The catalog can continue describing individual environments while the
composition step establishes cluster-wide ownership and compatibility. This
adds a shared contract for the resolver, artifact consumers, deployers and
operator plans; named driver policies alone do not implement that contract.
The exact schema and compatibility changes must be agreed before dividing
implementation work or assigning estimates.

Existing single-pool inputs retain their behavior. Multiple pools do not
implicitly add new monitoring systems, comprehensive sampling, migration or
infrastructure lifecycle guarantees; the boundaries above still apply.

## Validation and Implementation Planning

### Qualification boundaries

The existing multi-driver mechanism does not qualify every GPU stack
combination. For each required difference beyond driver-resource settings,
check the pinned toolkit, device-plugin, feature-discovery and fabric paths.
Record whether existing configuration suffices, an upstream change is needed,
or the combination cannot be supported. AICR rendering cannot overcome an
incompatible component.

Before committing to the implementation scope, record a small set of tested
combinations with exact component versions, intended pool differences and the
evidence still needed. This record documents qualification, not a configuration
allowlist: absence from it is not, by itself, a reason to reject an otherwise
valid configuration. Existing recipe constraints and known component
incompatibilities still apply; untested configurations gain no support claim.
Start with fresh pools and explicit placement. Which physical combinations qualify the first support claim, including whether
same-model/two-driver operation is required, remains to be agreed with the
integration and component maintainers.

### Acceptance cases and implementation planning

Agree the model and affected interfaces before splitting implementation into
tickets or assigning effort. The following are acceptance cases, not promised
PR boundaries:

1. Two selected pools retain distinct software settings; same-model pools are
   distinguished by pool ID, not a different accelerator name.
2. Shared components appear once. Incompatible settings and ambiguous pool
   membership fail before a deployable artifact is produced.
3. Reloading the saved configuration preserves identities and ownership.
   Updating/removing one pool leaves unrelated desired state intact; empty
   and unmatched pools follow the documented policy.
4. Each deployer preserves those invariants. The selected integration is
   replayed through its actual deployment path, including the AICR operator
   if used, rather than qualified only by rendering.
5. Validation workloads target the selected pool. Results and signed evidence
   retain configuration identity, checked-node scope and coverage limits.
6. Existing single-pool inputs retain their documented behavior. Simulation
   demonstrates control behavior; physical results identify exact tested
   recipes, bundles, component versions and remaining limitations. For each
   selected physical pool, compare intended and observed driver/software
   settings and run a GPU workload on that pool. Record which nodes were
   checked; this is not a new exhaustive per-node coverage guarantee.

Reuse existing AICR renderer, component and validator tests for behavior they
already cover. NVKE integration tests demonstrate that pool provisioning,
selection and the chosen deployment path work together; they do not duplicate
the full AICR qualification suite. Reuse the established simulated baseline
and add runtime-specific cases where integration introduces new behavior.

Coordinate discovery/placement with
[#3922](https://github.com/NVIDIA/aicr/issues/3922) and validation/evidence
with [#3923](https://github.com/NVIDIA/aicr/issues/3923). Reuse their contracts
where possible without absorbing their broader portability work. The design
does not accept the earlier prototype estimates as implementation estimates.

## Open Questions for Review

- Should the pool composition be a versioned aggregate of recipe resolutions
  or an extension of the existing recipe format? Where are shared choices
  authored, and which compatibility/versioning rules apply?
- Which per-pool differences beyond the supported driver-resource settings
  are required initially? Can the shared operands support them through
  existing configuration, or is upstream input needed?
- Does the initial NVKE integration require the AICR operator? If so, which
  operator API and migration changes belong in the first implementation?
- Is fresh-pool bringup sufficient initially, or is driver-ownership migration
  required? If required, add staged handoff, interruption and recovery tests.
- What should unmatched GPU nodes block, and who owns the required stable
  pool labels before GPU software is installed?
- Which hardware cases are required for the initial support claim, who runs
  them, and who maintains that qualification as component versions change?

Created with AI assistance
