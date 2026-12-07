# ADR-034: Configure multiple GPU pools in one cluster

## Status

**Proposed** — 2026-12-01. Related to
[#2516](https://github.com/NVIDIA/aicr/issues/2516).
This is a proposed implementation direction, supported by local generation and
schema tests. It is not accepted or qualified on mixed GPU hardware. This PR
changes documentation; the preparation helper, catalog and tests remain local
prototypes rather than shipped AICR features.

## Introduction

NVKE needs to support clusters containing multiple GPU node pools, each
with its own hardware and software settings. For example, a cluster might have
H100 nodes for training and L40S nodes for inference, or separate pools using
the same GPU model with different drivers or tuning. Each pool therefore needs
its own identity and configuration, alongside settings shared by the cluster.

To configure these pools through AICR, use one recipe for the shared runtime
and explicit driver settings for each pool. AICR should combine common driver
defaults with those settings, validate the result, and generate named
`NVIDIADriver` resources through its own manifest renderer. One GPU Operator manages the drivers. The design uses existing
catalog and structured-value mechanisms, with focused preparation and
validation changes rather than a new recipe matcher or top-level result kind.

Local experiments support this approach. They also show why rendering alone is
insufficient: pool-specific hardware checks, image targeting and lifecycle
validation remain necessary. Independent recipe resolution and composition is
an alternative if required combinations exceed this model.

## Background and Existing Support

- **Criteria** select catalog overlays. AICR combines matching overlays, their
  inherited configuration and mixins into one resolved recipe. See
  [Recipes, Overlays, and Mixins](../contributor/recipe.md).
- **Bundling** turns that recipe into deployment artifacts. `--set-json` accepts
  objects and arrays; `--set-file` reads JSON or YAML values. Object overrides
  deep-merge and arrays replace existing arrays. These overrides do not select
  new overlays. See [Generating Bundles](../user/bundling.md#override-values).
- **Component manifests** are AICR-owned templates attached through
  `manifestFiles`. AICR packages them in a post-manifest component after the
  primary chart. This is the existing pattern for driver resources; it does not
  require access to the upstream chart’s internal templates. See
  [Components](../contributor/component.md) and the
  [driver-resource convention](../user/component-catalog.md#opt-in-nvidiadriver-cr-ownership).

| Existing mechanism | Reuse and required extension |
|---|---|
| Component values and structured overrides | Carry common defaults and pool inputs. The proposed pool fields are an opt-in component convention, not existing AICRConfig fields. |
| AICR [driver manifest](../../recipes/components/gpu-operator/manifests/nvidia-driver.yaml) | Establishes the native manifest pattern. Extend rendering to named policies while preserving the existing single-policy path. [Draft #4115](https://github.com/NVIDIA/aicr/pull/4115) covers limited naming/selection work, not the full design. |
| [Manifest renderer](../../pkg/manifest/render.go) and [typed overrides](../../pkg/component/overrides.go) | Render the resources and merge nested pool settings without modifying inputs. The new preparation step still needs integration. |
| [RecipeResult](../../pkg/recipe/metadata.go), snapshots and validation | Keep the existing result kind. Scalar criteria and driver-state metadata cannot stand for observations of several different pools. |

GPU Operator supports several
[selector-scoped NVIDIADriver resources](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/26.7/nvidia-driver-configuration.html)
under one operator. Driver settings can vary by resource. Toolkit, device-plugin
and exporter versions remain shared through the ClusterPolicy. The remaining
upstream dependencies are this public API, supported chart settings and
compatible component versions.

## Requirements and Scope

- Configure named pools independently, including pools using the same GPU model.
- Install shared components once and check that their settings suit every pool.
- Give each pool stable driver resources, explicit node selection, tolerations
  and any required auxiliary configuration.
- Preserve legacy single-pool behavior and avoid changing another pool’s
  configuration when a pool is edited, reordered or removed.
- Reject invalid names, selection, types and references before deployment.
- Bind validation to the effective configuration and actual nodes checked.

The initial scope is fresh pools with whole GPUs, one GPU model per node, and
GPU Operator-managed drivers. Workloads explicitly select a GPU type or pool.
Mixed preinstalled/operator-managed driver ownership, existing-cluster ownership
migration, dynamic scheduling, MIG/sharing and broader lifecycle guarantees are
follow-on work unless a required initial case depends on them. Preserve existing
guarantees and address regressions caused by this change.

This ADR covers runtime configuration. Driver-policy selection does not select
nodes for a job: workload templates must separately carry the requested GPU
resources and worker node selectors or affinity. The POC must check both paths.
No scheduler extension or automatic GPU choice is proposed here.

## Proposed Decision

Use one shared runtime recipe with a list of named GPU pools in the GPU Operator
component values. For each pool, AICR merges common driver defaults with explicit
pool settings, validates the result, and generates a separate `NVIDIADriver`
resource that selects that pool’s nodes. A single GPU Operator manages all pools;
AICR packages the driver resources and their supporting configuration through
its existing post-manifest mechanism. This requires focused preparation and
validation changes while preserving the existing recipe model.

### Configuration flow

1. Select a common recipe, without a GPU-specific leaf, for the shared runtime.
2. Supply named pool configurations through component values or structured
   bundle overrides. Require an explicit driver version and a nonempty selector
   for each pool. Hardware-specific settings belong to that pool.
3. Prepare each driver specification from a fresh copy of common defaults and
   its pool overrides. Reuse AICR’s typed deep-merge semantics: nested objects
   merge, arrays replace, and explicit false/zero values remain meaningful.
4. Validate the complete pool set, then render AICR-owned manifests. Keep the
   renderer declarative; implement normalization and substantive checks in Go.
5. Package driver policies and pool-owned auxiliary objects through the existing
   post-manifest mechanism, dependent on the shared operator installation.

Store common defaults in component catalog values and maintain them explicitly
with the component’s version pins. Do not obtain them at deployment time by
calling an internal Helm template. A local helper using
`component.ApplyTypedOverrides` demonstrated nested merging, but it is not yet
part of AICR’s bundle preparation.

Pool mode must explicitly enable operator-managed drivers and driver-CR mode,
disable automatic default-policy creation, and clear chart-level legacy driver
fields that conflict with the generated policies. Keep legacy behavior unchanged when pool mode is
not selected. The catalog’s existing scalar driver-version pin is not a fallback
for missing pool versions. Generate selector-scoped policies with
`spec.default: false`. Common defaults are inherited field values; the
operator’s `spec.default` flag controls fallback node coverage.

The existing `RecipeResult` kind remains. Record the effective pool values with
the bundle, not just the common recipe that preceded bundle overrides. The
preparer, renderer, validation and image inventory must consume the same
normalized values. Review the saved component configuration and downstream
consumers before claiming complete round-trip support; no new aggregate result
kind is required by the demonstrated generation path.

### Worked example

An existing single-GPU deployment selects a hardware-specific recipe:

```bash
aicr recipe --service nvke --accelerator gb200 --os ubuntu --intent training --output recipe.yaml
aicr bundle --recipe recipe.yaml --deployer helm --output ./single-gpu-bundle
```

The `gb200-nvke-ubuntu-training` leaf inherits the common NVKE configuration and
adds GB200 driver, kernel, fabric and OS requirements. GPU Operator receives one
driver configuration. The proposed path separates those responsibilities:

| | Existing single-GPU path | Proposed multi-pool path |
|---|---|---|
| Catalog selection | Common configuration plus a hardware-specific leaf | Common runtime configuration and an opt-in pool manifest |
| Driver settings | One configuration from the recipe | Common defaults merged independently with each pool’s explicit settings |
| Auxiliary objects | Declared by the hardware-specific recipe | Declared with the owning pool or as explicitly shared resources |
| Hardware validation | Constraints on one resolved recipe | Checks against each pool’s expected hardware, OS and software |
| Output ownership | Existing single-GPU deployment | Shared operator plus the normal AICR post-manifest component |

A proposed catalog overlay would attach the native manifest in the usual way:

```yaml
kind: RecipeMetadata
apiVersion: aicr.run/v1beta1
metadata:
  name: nvke-gpu-pools
spec:
  base: nvke
  criteria:
    service: nvke
  componentRefs:
    - name: gpu-operator
      valuesFile: components/gpu-operator/values-pools.yaml
      manifestFiles:
        - components/gpu-operator/manifests/pool-drivers.yaml
```

These are design fragments, not a complete installation catalog shipped by
this PR. The values file would contain driver-ownership settings, common NVKE
runtime settings, complete shared driver defaults and the pool list. Its
`poolDrivers` entries could be supplied from a file with
`--set-file gpuoperator:poolDrivers=pool-drivers.yaml`:

```yaml
- name: aicr-gb200
  nodeSelector:
    example.com/gpu-pool: gb200
  driver:
    version: "580.173.02"
    kernelModuleConfig:
      name: aicr-gb200-kernel-params
  objects:
    - apiVersion: v1
      kind: ConfigMap
      metadata:
        name: aicr-gb200-kernel-params
        namespace: gpu-operator
      data:
        nvidia.conf: |-
          options nvidia NVreg_GrdmaPciTopoCheckOverride=1
- name: aicr-gb300
  nodeSelector:
    example.com/gpu-pool: gb300
  driver:
    version: "595.91.07"
```

Both pools specify their version. Only GB200 declares a kernel reference and
its ConfigMap; GB300 has nothing to clear. Names need not contain GPU models,
and list order does not determine defaults. The integrating system supplies the
pool labels. Versions here are experimental inputs, not a qualified combination.

With the proposed overlay, values file and native manifest in
`./pool-catalog`, save the pool list above as `pool-drivers.yaml` and run:

```bash
aicr recipe --data ./pool-catalog --service nvke --output multi-pool-recipe.yaml
aicr bundle --data ./pool-catalog --recipe multi-pool-recipe.yaml \
  --deployer helm --set-file gpuoperator:poolDrivers=pool-drivers.yaml \
  --output ./multi-pool-bundle
```

Here, `--data` loads the opt-in catalog configuration. Unlike the single-GPU
command, recipe selection has no cluster-wide `--accelerator` setting. The
pool-specific driver settings enter at bundling through `--set-file`. These
commands require the proposed catalog additions; they do not enable multi-pool
support with the stock catalog alone.

Pool `driver` fields use the `NVIDIADriver.spec` vocabulary, excluding fields
owned by the preparer, such as `default` and `nodeSelector`. They are not
arbitrary GPU Operator chart values: for example, the CR uses
`upgradePolicy.podDeletion`. Common manager images, probes, sidecars, tolerations
and upgrade settings are inherited without repeating them in every pool.

The result is one GPU Operator installation, two named non-default driver
policies, and a GB200-owned ConfigMap. Policies and their auxiliary objects are
owned by AICR’s post-manifest component, not by the upstream chart release.

### Validation, placement and ownership

Use stable names and one permitted membership label key, with distinct values
per pool. This makes pool selectors disjoint before nodes exist. Validate names,
label syntax, field types, reserved fields, supported overrides and resource
identities. Restrict pool-owned auxiliary objects to supported kinds and scopes;
`objects` is not an unrestricted Kubernetes manifest input. Check references and
ownership for ConfigMaps and Secrets, including explicitly allowed existing/shared
objects. The prototype’s kernel-reference
checks cover only objects supplied by the owning pool; that is not full
reference validation.

Keep selectors and tolerations separate for shared controllers, shared node
services and individual drivers. Per-pool toleration overrides, including an
explicit empty list, worked in the native prototype. Driver selectors do not
scope NFD rules, RDMA resources, fabric configuration or workload placement.

The existing GB200 leaf includes fabric/NFD configuration and Ubuntu 24.04
constraints; the GB300 leaf omits that fabric stack and requires Ubuntu 26.04.
The common recipe inherits neither leaf. Supply the needed resources with
explicit targeting and check each pool’s expected GPU, OS, kernel and software.
Removing a leaf’s constraints does not make its hardware requirements optional.
NVKE’s pool definitions and node inventory provide the expected/observed inputs;
a driver version alone cannot identify them.

Do not use scalar driver autodetection to switch ownership for a mixed pool
set. Initial generation uses explicit criteria and ownership settings, not a
single sampled GPU node as proof of every pool’s state. Keep scalar metadata
meanings unchanged. Coordinate pool discovery and evidence with
[#3922](https://github.com/NVIDIA/aicr/issues/3922) and
[#3923](https://github.com/NVIDIA/aicr/issues/3923).

A declared pool may have zero observed nodes. Offline generation is allowed,
but live validation must report unavailable/not exercised, not a GPU pass.
Reject an empty pool declaration list in pool mode. NVKE retains desired counts;
this proposal adds no AICR `desiredNodes` field. Report GPU nodes outside the
configured policies as uncovered when default-policy creation is disabled.
Checks must identify the pool, configuration, nodes tested and any limits of
sampling; snapshot-agent placement does not restrict topology inventory.

Settings edits retain resource identity. Renaming replaces a resource; removing
a pool must affect only its managed objects, retain shared resources and follow
existing upgrade approval. Validate post-manifest installation/readiness and
removal ordering. Review aggregate upgrade concurrency: a per-policy limit can
allow more simultaneous upgrades across several pools. Shared sizing uses
aggregate counts under [ADR-030](030-node-count-sizing.md).

### Image inventory and tooling

Existing BOM extraction recognizes `NVIDIADriver` resources and found both driver
versions in the prototype. Exact driver image tags also depend on node OS,
version and sometimes architecture. Today,
[`DriverTargetForRecipe`](../../pkg/mirror/driver.go) derives one target from the
recipe’s constraints and accelerator criterion. A service-only recipe cannot
provide targets for distinct pools.

Supply per-pool target information to image enumeration and mirroring, and use
the same effective values as rendering. `mirror list` currently accepts scalar
`--set` overrides, not typed `--set-json`/`--set-file`, so it cannot simply replay
the example’s bundle flags. Persisted effective component configuration or a
supported bundle-input path must close that gap before claiming mirroring or
air-gap support. Preserve normal image-pin and BOM-documentation conventions.

### Deployment path

Start with NVKE’s existing CLI/bundle/`deploy.sh` workflow. The CLI generates
artifacts; deployment engines apply them. The primary operator must install
its APIs before the post-manifest component applies driver resources. Confirm
readiness gates do not wait for those resources before allowing them to apply.

Native generation and wrapper rendering passed for all seven deployment formats.
This does not qualify live reconciliation, upgrades or uninstall for any of
them. Initial runtime validation should use the selected NVKE deployment path.
The [AICR operator](027-aicr-operator.md) is a separate integration; this design
does not remove or qualify its homogeneous-group assumptions.

The guarded prototype failed with NVKE’s pinned AICR 1.2.0 because its native
renderer lacks the `fail` helper. Released AICR 1.4.0 generated it successfully.
Use a verified compatible baseline and test the complete NVKE integration
before changing its pin. The experiment establishes 1.4.0 as a working
candidate, not the earliest compatible release.

## Consequences

The design reuses catalog overlays, component values, native manifests and
existing merge helpers. It needs maintained pool preparation/validation and
pool-aware consumers, but does not require general recipe composition to emit
the driver resources. The pool-value convention is a new configuration contract
and needs documentation, validation and legacy-compatibility tests.

Coupling moves from private chart templates to the public driver CRD, chart
ownership settings and explicit component/image versions. AICR owns the driver
manifest and default mapping; upgrades require schema and regression checks.
Native post-manifest packaging also gives policies different release ownership
from the earlier `extraObjects` experiment, so existing deployments must not be
silently switched between those modes.

The prototype contains validation in its template to exercise failure cases.
Production checks should use AICR’s normal Go validation facilities. Plain
whole-field replacement can discard nested defaults: a partial manager override
lost its image settings until normalization was added. Reuse typed merging and
validate the resulting object; do not grow a second inheritance engine in
Go templates.

## Validation and Implementation Planning

### Completed local checks

Tests used unmodified AICR source at
[`0e1cdf1`](https://github.com/NVIDIA/aicr/tree/0e1cdf152be892d3a1f1aa546bded7d209f13b0e),
a released 1.4.0 binary and pinned GPU Operator schemas. The prototype catalog,
preparation helper and test harness are local exploration artifacts, not tests
wired into this PR’s CI.

| Check | Result and limit |
|---|---|
| Single-GPU policy comparison | Driver fields match the previously verified single-GPU output; pool names, selectors, ownership annotation and kernel ConfigMap name differ intentionally. |
| Pool independence | Reordering, removing either pool, same-model pools and a three-pool case passed. |
| Overrides and defaults | Explicit false/zero, empty or pool-specific tolerations, sidecars, registry settings and independent upgrades passed. The preparation helper preserved defaults under nested manager/upgrade overrides. |
| Invalid inputs | Native bundle rendering rejected missing/duplicate names, missing versions, ambiguous selectors, unsupported fields, owned-reference failures, duplicate auxiliary identities and incomplete guarded objects. Full name/type/reference validation still needs implementation. |
| Public API shape | Positive policies passed the v26.7.2 and v26.7.3 CRD OpenAPI schemas. These checks do not emulate all admission, CEL or controller behavior. |
| Deployment formats | All seven generated matching driver resources when their post-manifest wrappers were rendered, including Flux’s deferred template. No controller applied them. |
| Chart coupling | Renaming the upstream driver-template file broke the earlier adapter but not the native path. Native generation did not invoke Helm. |
| Image handling | BOM extraction found both versions. The shared recipe could not determine per-pool image targets; that remains a tooling gap. |

The Go suite passed with the race detector: 13 test functions and 11 table
subcases. No cluster was accessed, no Mokka integration was qualified and no GPU
workload ran. Image-name formatting is not proof that a particular image exists
or works on the intended hardware.

### Remaining implementation and acceptance checks

1. **Maintain the catalog and preparation path.** Add the native pool manifest,
   explicit common defaults and opt-in wiring; integrate typed normalization and
   Go validation. Preserve legacy single-pool behavior and store effective pool
   configuration for downstream consumers.
2. **Promote the tests.** Add regression coverage to normal repository checks,
   including invalid names/types/references, nested merging, defaults, ownership,
   pool removal and compatible AICR/GPU Operator versions. Keep prototypes and
   CI results distinguishable until that work is merged.
3. **Complete NVKE targeting and validation.** Handle required OS, fabric, RDMA
   and NFD differences; propagate explicit workload selection; verify each
   pool’s actual nodes, software and desired counts. Report unavailable or
   uncovered nodes accurately.
4. **Complete image tooling.** Enumerate all pool driver/sidecar images from the
   effective configuration and per-pool targets; verify the mirroring path.
5. **Exercise deployment.** Use simulation for targeting, dependencies, identity
   and lifecycle checks. On physical pools, compare intended and observed
   software and run GPU workloads. Record exact inputs, versions, nodes checked
   and limitations. Check upgrade readiness and concurrency as well as install.

Extend existing AICR and NVKE tests rather than creating a second qualification
system. Record tested configurations as evidence becomes available. Otherwise
valid but untested inputs remain unqualified; the evidence record is not an
allowlist. Existing constraints and known incompatibilities still apply.

## Alternatives Considered

| Strategy | Assessment |
|---|---|
| GPU Operator `extraObjects` with an internal template include | Demonstrated generation using existing overrides, including AICR 1.2.0. Rejected as maintained packaging because it depends on an internal template name and defers checks to Helm. |
| Resolve each pool and compose the results | Supports independently selected recipes, but introduces shared-setting comparison, resource associations and result-format work. Retain if required combinations exceed component configuration. |
| Independent complete bundles per pool | Duplicates ownership of shared operators and other cluster-wide resources. |
| Pool-aware replacement matcher | Changes matching and overlay behavior without a demonstrated need. |

### Per-pool recipe composition

This alternative would add named pools with criteria, placement and software
settings to `AICRConfig.spec.recipe`, alongside shared configuration. The
existing scalar matcher would resolve each pool against the same catalog and
AICR version. A composition step would separate pool-specific resources,
require shared settings to agree, combine dependencies and preserve resource
names/references and manifest ordering. Conflicts and unsupported cross-pool
references would fail explicitly.

A proposed `ClusterRecipeResult` would record pool results, shared components,
resource associations and input digests, preserving existing `RecipeResult`
meanings. A new kind would follow
[ADR-022](022-artifact-maturity-and-deprecation.md) and accommodate the existing
partitioning of one recipe under
[ADR-018](018-class-partitioned-bundles.md). CLI, SDK, API, bundler and validation
changes would follow. This remains an option for independently selected fabric,
NodeWright or workload stacks; current driver-generation evidence does not
establish it as a prerequisite.

## Decisions Requiring External Agreement

- Which configurations customers need most, and which to support first.
- Whether existing-cluster driver-ownership migration is required initially.
- Who provides hardware, runs qualification and repeats it after changes.

Maintainer review should assess the common-recipe/pool-values boundary, native
resource ownership and proposed preparation/validation work. Broader input and
result-model changes should follow demonstrated requirements.

Created with AI assistance
