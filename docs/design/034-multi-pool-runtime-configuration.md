# ADR-034: Configure multiple GPU pools in one cluster

## Status

**Proposed** — 2026-12-01. Related to
[#2516](https://github.com/NVIDIA/aicr/issues/2516).
Documentation only: the catalog, preparation helper and tests are local
prototypes, not shipped features. The design is not accepted or qualified on
mixed GPU hardware.

## Introduction

NVKE needs to support clusters containing multiple GPU node pools, each
with its own hardware and software settings. For example, a cluster might have
H100 nodes for training and L40S nodes for inference, or separate pools using
the same GPU model with different drivers or tuning. Each pool therefore needs
its own identity and configuration, alongside settings shared by the cluster.

This proposal uses one shared runtime recipe and explicit settings for each
pool, managed by one GPU Operator. Local generation tests support this approach;
pool-specific hardware checks, image targeting and lifecycle validation remain
implementation work. Recipe composition remains an alternative if required
combinations exceed component configuration.

## Background and Existing Support

AICR resolves criteria into a recipe by selecting and combining
[catalog overlays](../contributor/recipe.md). Bundling turns the recipe into
deployment artifacts. This proposal reuses
[structured bundle overrides](../user/bundling.md#override-values) and
[component manifests](../contributor/component.md). Overrides supply values;
they do not select additional overlays. The proposed pool fields are an opt-in
component convention, not existing AICRConfig fields.

AICR already renders [driver manifests](../../recipes/components/gpu-operator/manifests/nvidia-driver.yaml)
and packages them after the primary chart. See the
[driver-resource convention](../user/component-catalog.md#opt-in-nvidiadriver-cr-ownership).
[Draft #4115](https://github.com/NVIDIA/aicr/pull/4115) covers limited naming and
selection, not this complete design.

GPU Operator supports multiple
[selector-scoped NVIDIADriver resources](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/26.7/nvidia-driver-configuration.html).
Driver settings vary per resource; toolkit, device-plugin and exporter versions
remain shared through the ClusterPolicy.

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
GPU Operator-managed drivers. Workloads explicitly select a GPU type or pool:
job templates must carry GPU resource requests and worker selectors or affinity
separately from driver-policy selection. The POC must check both paths.

Mixed preinstalled/operator-managed ownership, existing-cluster ownership
migration, dynamic scheduling, MIG/sharing and broader lifecycle guarantees are
follow-on work unless an initial case requires them. Preserve existing guarantees
and fix regressions introduced by this change.

## Proposed Decision

Use one shared runtime recipe with named GPU pools in the GPU Operator
component values. AICR merges common defaults with each pool’s explicit driver
settings, validates the result, and generates a `NVIDIADriver` resource selecting
that pool’s nodes. One GPU Operator manages all pools; AICR packages policies and
supporting configuration through its existing post-manifest mechanism. This needs
preparation and validation changes, while retaining the existing recipe model.

### Configuration flow

1. Select the common runtime recipe, without a GPU-specific leaf.
2. Supply named pools through component values or structured overrides. Require
   an explicit driver version and nonempty selector for each pool. Keep
   hardware-specific settings with their pool.
3. Merge each pool from a fresh copy of common defaults, without modifying the
   inputs, using [typed overrides](../../pkg/component/overrides.go): objects deep-merge,
   arrays replace, and explicit false/zero values are preserved.
4. Normalize and validate the complete pool set in Go, then render declarative
   native manifests.
5. Package policies and pool-owned objects after the shared operator.

Maintain common defaults in catalog values alongside version pins, rather than
calling an internal Helm template. The local `component.ApplyTypedOverrides`
helper demonstrates merging; bundle integration remains to be implemented.

Pool mode must enable operator-managed drivers and driver-CR mode, disable
automatic default-policy creation, and clear conflicting chart-level legacy
driver fields. Require pool versions even when a scalar catalog pin exists.
Generate policies with `spec.default: false`: this flag controls fallback node
coverage, independently of inherited field defaults. Preserve legacy behavior
when pool mode is absent.

Retain the existing [RecipeResult](../../pkg/recipe/metadata.go). Save effective pool values
with the bundle and use the same normalized configuration for preparation,
rendering, validation and image inventory. Verify persistence and downstream
consumers before claiming complete round-trip support.

### Worked example

An existing single-GPU deployment selects a hardware-specific recipe:

```bash
aicr recipe --service nvke --accelerator gb200 --os ubuntu --intent training --output recipe.yaml
aicr bundle --recipe recipe.yaml --deployer helm --output ./single-gpu-bundle
```

The `gb200-nvke-ubuntu-training` leaf adds GB200 driver, kernel, fabric and OS
requirements to the common NVKE configuration:

| | Existing single-GPU path | Proposed multi-pool path |
|---|---|---|
| Catalog selection | Common configuration plus a hardware-specific leaf | Common runtime configuration and an opt-in pool manifest |
| Driver settings | One configuration from the recipe | Common defaults merged independently with each pool’s explicit settings |
| Auxiliary objects | Declared by the hardware-specific recipe | Declared with the owning pool or as explicitly shared resources |
| Hardware validation | Constraints on one resolved recipe | Checks against each pool’s expected hardware, OS and software |
| Output ownership | Existing single-GPU deployment | Shared operator plus the normal AICR post-manifest component |

The proposed overlay attaches the native manifest:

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

These design fragments are not a complete installable catalog. The values file
would contain ownership settings, common runtime settings, shared driver defaults
and `poolDrivers`. Supply the latter from `pool-drivers.yaml`:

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

Both pools specify their version; only GB200 declares a kernel ConfigMap. Names
need not contain GPU models, and order does not determine defaults. The integrating
system supplies pool labels. These versions are experimental, not qualified.

With the proposed overlay, values file and native manifest in
`./pool-catalog`, save the pool list above as `pool-drivers.yaml` and run:

```bash
aicr recipe --data ./pool-catalog --service nvke --output multi-pool-recipe.yaml
aicr bundle --data ./pool-catalog --recipe multi-pool-recipe.yaml \
  --deployer helm --set-file gpuoperator:poolDrivers=pool-drivers.yaml \
  --output ./multi-pool-bundle
```

`--data` loads the proposed catalog additions; the stock catalog alone does not
enable this path. There is no cluster-wide `--accelerator` setting: pool driver
settings enter at bundling through `--set-file`.

Pool `driver` fields use `NVIDIADriver.spec`, not arbitrary chart values (for
example, `upgradePolicy.podDeletion`). The preparer owns `default` and
`nodeSelector`. Manager images, probes, sidecars, tolerations and upgrade settings
inherit common defaults.

This produces two non-default policies and a GB200 ConfigMap, owned by AICR’s
post-manifest component separately from the shared operator chart release.

### Validation, placement and ownership

Use stable names and one permitted membership label key with one distinct value
per pool, so selectors cannot overlap before nodes exist. Validate names, labels,
types, reserved fields, supported overrides and resource identities. Restrict auxiliary
objects to supported kinds and scopes. Check ConfigMap and Secret references
and ownership, including explicitly allowed existing or shared objects. The
prototype checks only pool-owned kernel references, not all references.

Keep selectors and tolerations separate for shared controllers, shared node
services and drivers. Driver selectors do not scope NFD, RDMA, fabric resources
or workloads. The GB200 leaf includes fabric/NFD configuration and Ubuntu 24.04
constraints; GB300 omits that fabric stack and requires Ubuntu 26.04. The common
recipe inherits neither leaf. Supply the required resources with explicit node
targeting, and check each pool’s GPU, OS, kernel and software against NVKE’s pool
definitions and node inventory. Omitting a hardware leaf must not remove the
checks needed for that hardware.

Do not let scalar driver autodetection switch ownership based on one sampled
node. Initially use explicit criteria and ownership settings; retain scalar
metadata meanings. Coordinate pool discovery and evidence with
[#3922](https://github.com/NVIDIA/aicr/issues/3922) and
[#3923](https://github.com/NVIDIA/aicr/issues/3923).

Reject an empty declaration list. A declared pool with no observed nodes may
generate offline, but live checks must report unavailable or not exercised,
not a GPU pass. Report GPU nodes outside configured policies as uncovered. Evidence must identify pools,
effective configuration, checked nodes and sampling limits; snapshot-agent
placement does not restrict topology inventory. NVKE retains desired counts;
no AICR `desiredNodes` field is added.

Edits retain resource identity; renames replace resources. Removal affects only
the pool’s managed objects, retains shared resources and follows upgrade approval.
Check installation, readiness and removal ordering. Review aggregate upgrade
concurrency: per-policy limits can allow more simultaneous upgrades across pools. Shared
sizing uses aggregate counts under [ADR-030](030-node-count-sizing.md).

### Image inventory and tooling

BOM extraction recognizes `NVIDIADriver` resources. Exact driver image tags also
depend on the node OS, OS version and sometimes architecture.
[`DriverTargetForRecipe`](../../pkg/mirror/driver.go) derives one target from
scalar recipe constraints and accelerator criteria; a service-only recipe cannot
supply distinct pool targets.

Image enumeration and mirroring need per-pool targets and the effective rendered
configuration. `mirror list` accepts scalar `--set`, not typed
`--set-json`/`--set-file`. Persisted configuration or a supported bundle-input path
must close that gap before claiming mirroring or air-gap support. Preserve
existing image-pin and BOM-documentation conventions.

### Deployment path

Start with NVKE’s CLI/bundle/`deploy.sh` workflow. Install operator APIs before
post-manifest resources; ensure readiness gates cannot deadlock waiting for
resources not yet applied. Generation and wrapper rendering passed for seven
formats; live reconciliation, upgrades and uninstall remain untested. Start
runtime validation with the NVKE deployment path. The
[AICR operator](027-aicr-operator.md) is a separate integration; its assumptions
about homogeneous groups still need review for mixed pools.

The guarded prototype fails on NVKE’s pinned AICR 1.2.0 (missing `fail` helper)
and works on released 1.4.0. Verify the complete NVKE integration before updating
the pin; 1.4.0 is a tested candidate, not a proven minimum.

## Consequences

- Pool values become a new configuration contract requiring preparation,
  validation, pool-aware consumers, documentation and legacy regression tests.
- Coupling is to the public driver CRD, chart ownership settings and version
  pins. AICR maintains the driver manifests and default mappings; upgrades
  require schema and regression checks.
- Native post-manifest ownership differs from the earlier `extraObjects`
  experiment. Do not silently switch existing releases between ownership modes.
- Keep substantive validation in Go. Template guards are prototype checks;
  whole-field replacement lost a partial manager override’s image settings.
  Reuse typed merging rather than building another template inheritance engine.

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
settings to `AICRConfig.spec.recipe`. The scalar matcher would resolve each
against the same catalog and AICR version. Composition would separate pool
resources, require shared settings to agree, combine dependencies and preserve
names, references and ordering. Conflicts and unsupported cross-pool references
would fail explicitly.

A new `ClusterRecipeResult` would record pool results, shared components, resource
associations and input digests, preserving `RecipeResult` meanings. It would require
CLI, SDK, API, bundler and validation changes under
[ADR-022](022-artifact-maturity-and-deprecation.md), accommodating
[ADR-018](018-class-partitioned-bundles.md). Retain this option for independently
selected fabric, NodeWright or workload stacks; driver generation does not
require it.

## Decisions Requiring External Agreement

- Which configurations customers need most, and which to support first.
- Whether existing-cluster driver-ownership migration is required initially.
- Who provides hardware, runs qualification and repeats it after changes.

Maintainer review should assess the common-recipe/pool-values boundary, native
resource ownership and proposed preparation/validation work. Broader input and
result-model changes should follow demonstrated requirements.

Created with AI assistance
