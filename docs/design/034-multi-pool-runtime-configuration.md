# ADR-034: Configure multiple GPU pools in one cluster

## Status

**Proposed** — 2026-12-01. Related to
[#2516](https://github.com/NVIDIA/aicr/issues/2516).
The model and defaults below are proposals for maintainer review, not
implemented behavior, accepted estimates or hardware support claims.

## Introduction

AICR’s cluster configuration needs to support multiple GPU node pools, each
with its own hardware and software settings. For example, a cluster might have
H100 nodes for training and L40S nodes for inference, or separate pools using
the same GPU model with different drivers or tuning. Each pool therefore needs
its own identity and configuration, alongside settings shared by the cluster.

This proposal extends AICR’s cluster configuration to include named GPU
pools, each with its own criteria, placement and software settings, while
retaining shared settings at cluster scope. The existing recipe engine resolves
each pool separately. AICR then combines the results into one deployment bundle,
keeping each pool’s resources separate and checking that shared settings agree.
One shared GPU Operator manages the driver objects for all pools. Existing
single-pool workflows retain their behavior.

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
| [AICRConfig](../../pkg/config/config.go) / [Criteria](../../pkg/recipe/criteria.go) | The input document describes one accelerator and one set of selectors and tolerations for accelerated nodes. |
| [RecipeResult](../../pkg/recipe/metadata.go) | Stores one merged component set and one driver state. These fields cannot represent independent results for several pools without changing their meaning. |
| [Driver manifest](../../recipes/components/gpu-operator/manifests/nvidia-driver.yaml) | Generates one default driver policy. [Draft #4115](https://github.com/NVIDIA/aicr/pull/4115) adds named policies with node selectors; combining several pool configurations remains separate work. |
| [AICR operator placement](../../api/operator/v1alpha1/clusterruntime_types.go) and [discovery](../../pkg/operator/discovery/nodes.go) | Uses fixed system and accelerated groups. The accelerated group must be nonempty and pass the existing homogeneity checks. |
| Snapshot / validation | [Driver observation](../user/component-catalog.md#gpu-operator) samples one node; [#4063](https://github.com/NVIDIA/aicr/issues/4063) records mixed-product NCCL placement problems. |

AICR pins GPU Operator v26.7.3, which already supports several
[selector-scoped NVIDIADriver resources](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/26.7/nvidia-driver-configuration.html)
under one operator. Driver versions, kernel parameters and upgrade policies
can vary. Toolkit, device-plugin and exporter image versions remain shared
in the existing
[ClusterPolicy template](https://github.com/NVIDIA/gpu-operator/blob/v26.7.3/deployments/gpu-operator/templates/clusterpolicy.yaml).
The chart's
[`extraObjects`](https://github.com/NVIDIA/gpu-operator/blob/v26.7.3/deployments/gpu-operator/templates/extra-objects.yaml)
can package the additional resources, so the reviewed behavior does not require
a chart change.

## Requirements and Scope

- Define named pools that can use different software settings even when their
  GPU models are the same.
- Apply shared components once; reject incompatible settings before bundling.
- Track placement, observed state, validation results and resource identity
  separately for each pool.
- Preserve other pools and existing single-pool behavior during updates.
- Identify the configuration and nodes checked in each validation result.

The initial scope covers newly configured pools using whole GPUs, with one GPU
model per node. Workloads explicitly select a GPU type or pool. Dynamic
scheduling, MIG and GPU sharing, new monitoring systems, comprehensive
per-node compliance, and stronger infrastructure drain or replacement guarantees
are separate work. This proposal must preserve existing guarantees and address
regressions caused by multi-pool support. Migrating existing driver ownership
is follow-on work unless the first required configuration depends on it.

## Alternatives Considered

The input format does not dictate how resolution works: AICR can accept one
list of pools and still resolve each pool separately.

| Strategy | Assessment |
|---|---|
| One shared recipe plus a list of driver policies | Smallest solution when differences are limited to drivers, kernel parameters and upgrade policy. Does not express independently selected fabric, NodeWright or workload stacks. |
| Resolve each pool, then combine the results — proposed | Reuses catalog matching for each pool, including differences beyond drivers. Requires rules for separating shared and pool-specific settings, and a result that holds both. |
| Deploy independent complete bundles per pool | Duplicates shared-resource ownership and discovers conflicts too late. |
| Replace the resolver with a pool-aware matching engine | Could produce the same aggregate directly, but changes matching and overlay behavior without a demonstrated need. |

The proposed strategy supports simple driver differences as well as pools with
independent recipe criteria. Existing NVIDIA Kubernetes Engine (NVKE) recipes
for GB200 and GB300 already differ in kernel, fabric and NodeWright requirements;
a list of driver versions would not capture those differences. AICR combines
settings only where the rules below define how to do so. It rejects differences
that those rules do not cover.

## Proposed Decision

### Input, resolution and saved result

Extend `AICRConfig.spec.recipe` with a `pools` list and typed fields for `shared`
settings. The `service` criterion identifies the cluster environment and cannot
vary by pool. Cluster-level criteria supply defaults for OS, intent and platform,
which individual pools may override. Each pool selects its own accelerator.

Each pool must have a unique ID and a nonempty node selector. It can also specify
tolerations and an optional `desiredNodes` count; an explicit zero has a different
meaning from an omitted count. Existing single-pool input remains valid and
retains its behavior.

Process the complete request in this order:

1. Validate identities, placement and supported configuration fields.
2. Resolve each pool with scalar `Criteria`, its placement and pool-scoped
   observations, using one pinned catalog and AICR version.
3. Separate settings and resources that belong to individual pools from those
   shared by the cluster. Normalize and compare the remaining shared settings.
   Explicit shared choices must pass normal recipe validation and satisfy the
   requirements of every pool.
4. Produce one combined result that records which resources belong to each
   pool and which are shared, then generate the bundle.

Store the combined result in a new `ClusterRecipeResult`. It contains digests
identifying the common input and catalog, each pool’s result, shared components,
and the association between pools and resources. Existing `RecipeResult` fields
and scalar metadata retain their meanings. Introduce the new kind on the default
beta track defined by [ADR-022](022-artifact-maturity-and-deprecation.md)
(`aicr.run/v1beta1` at the reviewed baseline), with the required maturity-map
row and read-gate entry. Older binaries must reject inputs or results they do
not support. Exact field names are provisional, but the separation between
shared and pool-specific configuration, and the compatibility rules above, are
part of this decision. The CLI, SDK and REST API use the same model.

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

`training-kernel` refers to kernel configuration included in the training
pool’s resolved component settings or manifests. AICR must have the configuration
needed to generate that object; the reference alone is insufficient. The two
pools must still agree on shared component settings.

| Generated resource or result | Purpose |
|---|---|
| One GPU Operator release and ClusterPolicy; one NFD installation | Shared cluster configuration, with driver-CR mode enabled and automatic default driver creation disabled. |
| `NVIDIADriver/aicr-training` | Driver for pool `training`, using its selector, tolerations and version `595.91.07`. |
| `ConfigMap/aicr-training-kernel` | Pool `training`; referenced by its driver object. |
| `NVIDIADriver/aicr-inference` | Driver for pool `inference`, using its selector, tolerations and version `580.126.20`. |
| `ClusterRecipeResult` | Both pool results, shared releases, source digests and the associations above. |

The two driver versions are allowed because they belong to separate pools.
If the pools instead require different shared toolkit versions, generation fails
with an error naming both pool IDs and the conflicting field. Duplicate pool IDs
or ambiguous selectors also prevent AICR from generating a deployable bundle.

### Field ownership and composition

Current recipes put driver settings and shared settings in the same
`gpu-operator` component. The existing overlay merge uses component names as
keys, so merging complete pool results would collapse these entries into one.
AICR must separate pool-specific settings before comparing shared values or
combining resources.

| Settings | How AICR combines them |
|---|---|
| GPU Operator and NFD release identities, versions and common settings; toolkit, device-plugin and exporter versions | Use one shared configuration. Final normalized values must agree. AICR must not choose a value based on version order or pool order. |
| Driver version and type, module configuration, supported driver sidecars and upgrade policy | Extract values from legacy driver configuration or existing `NVIDIADriver` configuration into each pool’s driver objects. A typed pool override takes precedence over that pool’s recipe default and passes normal validation. |
| Driver selectors, tolerations and auxiliary manifests | Use the pool’s placement settings. Give resources stable names that include the pool ID, and update references to those names. Reject references to missing resources. |
| Other NodeWright, network or fabric differences | Require reviewed rules defining which settings are shared and which belong to a pool. Reject conflicts and differences without such rules rather than applying a generic deep merge. |

An explicit shared value cannot override a conflicting pool requirement. The
combined result includes every required component and dependency. Generation
fails if configuration disables a required component or introduces a dependency
cycle. Identical shared objects may be combined into one; objects with the same
identity but different content are conflicts.

Bundling must preserve pre- and post-manifest ordering. References from one pool
to another pool’s resources are rejected unless explicitly supported. The
combined result must also work with [ADR-018](018-class-partitioned-bundles.md), which
currently partitions a single resolved recipe into bundles.

Pools may have different placement settings even when they use a shared
component. Shared controllers retain cluster-level placement. Shared node
services must run across the selected pools, with the necessary tolerations,
using the placement options supported by that component. If those options
cannot cover the required nodes, AICR rejects the combination.

### Membership, observations and updates

The system integrating AICR supplies a permitted node-label key that identifies
pool membership. Every pool uses that key with a distinct value, and each pool’s
selector must include it. NVKE already accepts pool labels and taints and checks
that they reach the nodes. AICR uses those labels rather than creating
infrastructure pools. Pool tolerations apply to both drivers and validators.

| Situation | Proposed behavior |
|---|---|
| Declared pool has no observed nodes | Allow offline generation. Live validation reports the pool as not exercised or unavailable, never as passing GPU validation. Explicit `desiredNodes: 0` distinguishes an intentionally empty pool from a missing required pool. |
| GPU node matches no configured pool | Generate no driver policy for that node and report it as outside configured coverage. Continue generation for configured pools unless a shared safety check fails. Results cannot claim whole-cluster qualification. |
| Duplicate ID or overlapping pool selection | Reject the configuration. Requiring distinct values for the common pool-label key prevents overlap even before nodes exist. |
| Pool is renamed or removed | Treat a rename as an explicit replacement of the pool’s resources. Removal affects only resources managed for that pool. Retain shared objects and review these transitions through the existing upgrade approval process. |

Choosing where the snapshot agent runs does not restrict what it observes:
topology collection lists Nodes across the cluster. Keep that inventory and
select the relevant nodes for each pool’s recipe matching and validation.
Results must identify the pool, the nodes checked and the configuration used.
An observation from one node is not evidence that every node in its pool was
checked. Pool checks use per-pool node counts; shared sizing uses aggregate
counts, following [ADR-030](030-node-count-sizing.md).

Within the existing release for one cluster, resource names derive
deterministically from pool IDs. Generation rejects invalid names and any names
that collide after normalization. Changing a pool’s settings retains its
resource identities. Errors identify the affected pool and whether selection,
configuration, installation or validation failed.

### Deployment path

For the initial NVKE proof of concept, extend the existing
[tenant-runtime path](https://github.com/dsx-ai-factory/nvke/blob/00d375a74311c6f6acec85a65e510a5fb4c9f2ab/controller/test/e2e/tenant_gpu_runtime_test.go#L124):
generate with the AICR CLI, apply using the bundled `deploy.sh`, then validate
with AICR. This establishes the initial deployment path; future NVKE deployment
choices remain open.

Preserve ownership, dependencies and identities across all seven generators:
Helm, Helmfile, Argo CD, Argo CD Helm, Flux, Terraform and Fleet.

The CLI generates deployment artifacts, and deployment engines apply them.
If the [AICR operator](027-aicr-operator.md) is used later, it must consume the
same combined result and adapt its criteria, placement and readiness checks
for multiple pools. The current checks for empty groups and mixed GPU models
need pool-aware replacements. Testing the CLI path alone does not qualify
this operator path.

## Consequences

This design requires a combined result format, rules for shared and pool-specific
settings, and updates to the code that consumes resolved results. Each additional
component that supports pool-specific configuration needs rules for its resource
ownership, references and validation.

Some recipes that work independently will be incompatible in one cluster because
their shared requirements conflict. AICR must explain those conflicts. Upgrades
must also account for stable pool identities and the resources attached to them.
Implementation estimates need to cover this work; earlier estimates for the
driver-manifest prototype do not cover the full proposal.

## Validation and Implementation Planning

Tests must verify that the worked example produces one shared installation
and separate driver resources, allows different driver versions, and rejects
conflicting shared settings. A case with two pools of the same GPU model must
verify that pool identity is independent of accelerator type. Regression tests
must preserve existing single-pool behavior and cover saving and reloading
results, stable resource identities, empty pools, unmatched nodes, tolerations,
validation limited to the intended pool, and resource removal.

Coordinate discovery and placement changes with [#3922](https://github.com/NVIDIA/aicr/issues/3922)
and evidence compatibility with [#3923](https://github.com/NVIDIA/aicr/issues/3923).

Extend existing AICR renderer and component tests, and NVKE’s simulated baseline,
with the integration cases above. A second full AICR qualification suite is
unnecessary.

Simulation can verify control behavior. Validation on selected physical pools
must compare intended and observed software and run a GPU workload. Results
must record the nodes checked, exact recipes and bundles, component versions
and limitations.

Select a small set of configurations for qualification and record results as
testing proceeds. An otherwise valid configuration is not rejected simply
because it has not been tested, but it remains unqualified. Existing constraints
and known incompatibilities still apply. Qualification must check required
settings beyond the driver against the pinned component versions; successful
rendering alone does not establish hardware compatibility.

## Decisions Requiring External Agreement

- Which configurations customers need most, and which to support first.
- Whether the first release must migrate driver ownership in existing clusters.
- Who provides hardware, runs qualification and repeats it when configurations
  change.

Maintainer review should establish whether the configuration model, combination
rules and compatibility behavior above are suitable for implementation. Field
names, package boundaries and the division into tickets and pull requests can
be refined during that review.

Created with AI assistance
