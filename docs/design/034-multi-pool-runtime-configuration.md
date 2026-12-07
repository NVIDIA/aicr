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
implementation work.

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
- Bind validation and signed evidence to each pool’s effective configuration,
  actual nodes checked and coverage limits.

The initial scope is fresh pools with whole GPUs, one GPU model per node, and
GPU Operator-managed drivers. Workloads explicitly select a GPU type or pool:
job templates must carry GPU resource requests and worker selectors or affinity
separately from driver-policy selection. The POC must check both paths.

Mixed preinstalled/operator-managed ownership, existing-cluster ownership
migration, dynamic scheduling, MIG/sharing and broader lifecycle guarantees are
follow-on work unless an initial case requires them. Preserve existing guarantees
and fix regressions introduced by this change.

## Proposed Decision

Use one shared runtime recipe with a list of named GPU pools in the GPU
Operator component values. AICR merges common defaults with each pool’s explicit
driver settings, validates the result, and generates a `NVIDIADriver` resource
selecting that pool’s nodes. One GPU Operator manages all pools; AICR packages policies and
supporting configuration through its existing post-manifest mechanism. This needs
preparation and validation changes, while retaining the existing recipe model.

### Configuration flow

1. Select the common runtime recipe, without a GPU-specific leaf.
2. Supply named pools through component values or structured overrides. Require
   an explicit driver version and nonempty selector for each pool. Keep
   hardware-specific settings with their pool.
3. Merge each pool from a fresh copy of common defaults, without modifying the
   inputs, using [typed overrides](../../pkg/component/overrides.go). Objects
   deep-merge, arrays replace, and explicit false/zero values are preserved.
4. Normalize and validate the complete pool set in Go, then render declarative
   native manifests.
5. Package policies and pool-owned objects after the shared operator.

Maintain common defaults in catalog values alongside version pins. Reuse
`component.ApplyTypedOverrides` for merging; the local preparation helper
demonstrates this, but bundle integration remains to be implemented.

Supplying `poolDrivers` selects pool mode, which must enable operator-managed
drivers and driver-CR mode, disable automatic default-policy creation, and clear
conflicting chart-level legacy driver fields. Each pool must specify its version,
even if the catalog pins a single-driver version. Generate policies with
`spec.default: false`: this controls fallback node coverage, independently of
inherited field defaults. Preserve legacy behavior when pool mode is absent.

Retain the existing [RecipeResult](../../pkg/recipe/metadata.go). Persist the
normalized pool specifications, defaults and ownership settings in the GPU
Operator component’s `overrides` in the bundle’s `recipe.yaml`. This lets
rebundling, validation and image inventory recover the configuration actually
rendered, rather than the recipe before CLI overrides. Copy caller-owned maps
before modifying them; test save/reload equivalence.

### Worked example

An existing single-GPU deployment selects a hardware-specific recipe:

```bash
aicr recipe --service nvke --accelerator gb200 --os ubuntu --intent training --output recipe.yaml
aicr bundle --recipe recipe.yaml --deployer helm --output ./single-gpu-bundle
```

The `gb200-nvke-ubuntu-training` leaf adds GB200 driver, kernel, fabric and OS
requirements to the common NVKE configuration:

| Concern | Existing single-GPU path | Proposed multi-pool path |
|---|---|---|
| Catalog selection | Common configuration plus a hardware-specific leaf | Common runtime configuration and an opt-in pool manifest |
| Driver configuration | `ClusterPolicy.spec.driver` from the hardware-specific recipe | One `NVIDIADriver` resource per pool, using common defaults and explicit pool settings |
| Auxiliary objects | Declared by the hardware-specific recipe | Declared with the owning pool or as explicitly shared resources |
| Hardware validation | Constraints on one resolved recipe | Checks against each pool’s expected hardware, OS and software |
| Resource ownership | Operator chart and existing auxiliary manifests | Shared operator chart and pool resources in AICR’s post-manifest component |

The implementation will add shared driver defaults, ownership settings and the
native manifest to AICR’s central NVKE catalog. Users will create only the
cluster-specific `pool-drivers.yaml` file.

Supported `driver` fields follow the public `NVIDIADriver.spec` schema, including
keys such as `upgradePolicy.podDeletion`. The preparer owns `default` and
`nodeSelector`. Manager images, probes, sidecars, tolerations and upgrade settings
inherit common defaults.

For example:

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

After the catalog and preparation changes are integrated, the CLI will be:

```bash
aicr recipe --service nvke --output multi-pool-recipe.yaml
aicr bundle --recipe multi-pool-recipe.yaml \
  --deployer helm --set-file gpuoperator:poolDrivers=pool-drivers.yaml \
  --output ./multi-pool-bundle
```

The recipe command creates `multi-pool-recipe.yaml`; bundling reads it and
`pool-drivers.yaml` to create `multi-pool-bundle/`. There is no custom catalog
directory or cluster-wide `--accelerator` setting. This workflow requires the
proposed implementation; the current stock catalog does not support it.

The output contains one shared operator, two non-default driver policies and a
GB200 ConfigMap. AICR’s post-manifest component owns the policies and ConfigMap
separately from the operator chart release. This does not reproduce the GB200
leaf’s network/fabric configuration, which needs separate targeting below.

### Validation, placement and ownership

Use stable names and one permitted membership label key with one distinct value
per pool, so selectors cannot overlap before nodes exist. Validate names, labels,
types, reserved fields, supported overrides and resource identities. Restrict
auxiliary objects to supported kinds and scopes. Check ConfigMap and Secret
references and ownership, including explicitly allowed existing or shared objects.
The prototype checks only pool-owned kernel references, not all references.

Keep selectors and tolerations separate for shared controllers, shared node
services and drivers. Driver selectors do not scope NFD, RDMA, fabric resources
or workloads. The GB200 leaf includes fabric/NFD configuration and Ubuntu 24.04
constraints; GB300 omits that fabric stack and requires Ubuntu 26.04. The common
recipe inherits neither leaf. Supply the required resources with explicit node
targeting, and check each pool’s GPU, OS, kernel and software against NVKE’s pool
definitions and node inventory. Omitting a hardware leaf must not remove the
checks needed for that hardware.

Do not infer every pool’s driver ownership from one sampled node. Keep existing
single-driver metadata meanings; add scoped observations rather than relabeling
a cluster-wide sample. Coordinate with
[#3922](https://github.com/NVIDIA/aicr/issues/3922) and
[#3923](https://github.com/NVIDIA/aicr/issues/3923). NVKE retains desired counts;
this proposal adds no AICR `desiredNodes` field.

Edits retain resource identity; renames replace resources. Removal affects only
the pool’s managed objects, retains shared resources and follows upgrade approval.
Check installation, readiness and removal ordering. Review aggregate upgrade
concurrency: per-policy limits can allow more simultaneous upgrades across pools.
Shared sizing uses aggregate counts under [ADR-030](030-node-count-sizing.md).

### Pool-scoped validation and evidence

Use the saved bundle recipe as validation input. Derive each pool’s name,
selector and expected driver configuration from its component overrides. NVKE
supplies expected GPU, OS and architecture from its pool definitions; do not
infer these from a pool name or driver version. Missing expected hardware data
leaves the corresponding compatibility check unavailable. When validation
captures a snapshot, forward this pool context to the agent; an older scalar-only
snapshot cannot establish pool coverage. No second cluster configuration file is
required.

**Collection and targeting.** Add a `GPU.pool-node` snapshot subtype using
existing [structured measurement items](../../pkg/measurement/types.go).
Record every selected Node, including cordoned nodes and nodes with no
allocatable GPUs. Each item carries pool name, Node name/UID, observation time,
source and available hardware/driver readings; missing readings remain explicit.
Keep legacy scalar readings unchanged. Use API observations where available and
node-local agent jobs for host-only readings, recording any sampling. Derive
membership from the complete Node inventory and configured selectors; confirm it
at the end of the run. Node UIDs distinguish replacements that reuse a name.

Evaluate pool-specific constraints against those observations. Retain shared
cluster checks, and restrict each pool’s validator workers and discovery to its
members. Apply that restriction to every NCCL worker; evaluate model/fabric
requirements within the selected pool rather than rejecting an otherwise valid
mixed cluster ([#4063](https://github.com/NVIDIA/aicr/issues/4063)). Existing
node-selection limits remain explicit sampling, never evidence about omitted
nodes. Driver-version labels identify reported state, not successful GPU
execution; physical execution checks remain required for hardware qualification.

**Result contract.** Add an optional, versioned `poolScope` object to each
pool-specific [CTRF test result](../../pkg/validator/ctrf/types.go). These are
proposed fields, not existing output. Identify each result by pool and check
name; run shared checks once without `poolScope`:

| Field | Meaning |
|---|---|
| `version`, `poolName` | Scope-contract version and the matching configured pool. |
| `recipeDigest`, `snapshotDigest` | Existing canonical recipe digest, including effective overrides, and the digest of the accompanying snapshot. |
| `bundleDigest` | Deployed bundle identity supplied by the integrator; absent means deployment identity was not established. |
| `expectedHardware` | NVKE-supplied GPU/OS/architecture expectations used by the check; absent means that compatibility is unverified. |
| `members`, `checkedNodes` | Node-reference sets for observed membership and nodes with completed checks. |
| `nodeResults` | Per-node status, observation source/time and a reason code for unavailable or skipped checks. Readings are referenced from the accompanying snapshot. |
| `coverage` | `all`, `sampled` or `none`, derived from membership and the recorded node results. |

Node references use `name`/`uid` in full results and `alias` in minimal results,
never both forms. Reuse existing CTRF statuses. Node coverage counts must agree
with the recorded sets; they are separate from the report’s count of checks.
A pool-wide check passes only when every member has the required
observations and passes. A mismatch fails; missing evidence, truncated membership
or membership changing during the run makes a required pool-wide check
inconclusive (`other`), which blocks acceptance. A sampled check may pass for
its checked nodes but cannot produce a pool-wide pass. Legitimately inapplicable
checks remain `skipped`. A zero-node pool has no live GPU pass; NVKE separately
compares observed membership with desired capacity. General all-node compliance
redesign is outside this change.

**Signed evidence.** Extend the existing
[recipe-evidence pipeline](../user/validation.md#emitting-recipe-evidence), not
its signing system. Bind the saved effective recipe, scoped snapshot and CTRF
reports through the existing manifest hashes. When supplied, include the deployed
bundle identity in that signed content. The verifier must cross-check pool names,
configuration identities, membership, counts and coverage before accepting a
pool-wide claim. Neither a global fingerprint match nor an old scalar pass proves
mixed-pool support.

Keep identities out of CTRF’s low-cardinality `extra` map. Full/local results
retain Node identities; minimal evidence uses run-local Node aliases consistently
across snapshot and reports, with the identity mapping kept private. Update the
redaction policy and result-contract versions together. Compute snapshot
references from the payload actually published after redaction. If scoped
coverage cannot survive minimization, reject emission of a pool-support claim
rather than drop its scope. Legacy evidence remains legacy evidence.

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
resources not yet applied. Live reconciliation, upgrades and uninstall remain
untested. The [AICR operator](027-aicr-operator.md) is a separate integration; its
assumptions about homogeneous groups still need review for mixed pools.

The guarded prototype fails on AICR 1.2.0 (missing `fail` helper) and works on
released 1.4.0. Verify the complete NVKE integration before updating the pin;
1.4.0 is a tested candidate, not a proven minimum.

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
a released 1.4.0 binary and pinned GPU Operator schemas. Tests loaded the proposed
catalog additions through a local `--data` directory. The prototype catalog,
preparation helper and test harness are local exploration artifacts, not tests
wired into this PR’s CI.

| Check | Result and limit |
|---|---|
| Single-GPU comparison | Pool driver specs match stock GB200/GB300 driver-CR references, apart from names, annotations, default flag, selectors and kernel ConfigMap reference. The operator Deployment and non-driver ClusterPolicy fields match; whole bundles differ in hardware-specific components. |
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

### Implementation changes

These are production code and catalog changes, not CI-only validation. Locations
refer to the current repository layout; reuse existing helpers and execution
paths rather than adding a parallel pool framework.

| Area / location | Proposed change and execution point |
|---|---|
| Central NVKE catalog: `recipes/overlays/`, `recipes/components/gpu-operator/` | Add pool defaults, native manifest and opt-in wiring. Render pool resources only when `poolDrivers` is supplied; keep ordinary recipes on their existing path. |
| [Bundler](../../pkg/bundler/bundler.go), [component overrides](../../pkg/component/overrides.go) | Add pool preparation/validation after typed CLI overrides and before rendering/deployer construction. Merge independently, set ownership mode and reject invalid/conflicting inputs. This runs in `aicr bundle` through the shared library used by CLI/SDK/API callers. |
| [Recipe component overrides](../../pkg/recipe/metadata.go), saved bundle recipe | Persist effective pool configuration as described above; preserve caller inputs and verify reload/rebundle equivalence. No replacement matcher or aggregate recipe kind. |
| [Collectors](../../pkg/collector/), [measurements](../../pkg/measurement/types.go), [snapshotter](../../pkg/snapshotter/) | Collect per-node pool observations and complete membership using existing measurement containers. Preserve scalar observations and distinguish missing data from zero capacity. |
| [Validator planning](../../pkg/validator/v1/validation_input.go), [execution/results](../../pkg/validator/), [checks](../../validators/) | Derive scoped contexts from the saved recipe; pass expected NVKE hardware data through the caller. Apply pool constraints and worker selection, including NCCL; implement coverage/PASS rules and typed result fields. This runs during cluster validation, not bundling. |
| [Mirroring](../../pkg/mirror/driver.go), [BOM](../../pkg/bom/) | Enumerate pool-specific driver/sidecar images using effective values and OS/architecture targets; close the typed-input gap in mirroring. |
| [Evidence builder](../../pkg/evidence/attestation/), [redaction](../../pkg/evidence/redact/), [verifier](../../pkg/evidence/verifier/) | Carry scoped results through existing evidence artifacts; update contracts, minimization and semantic verification together. Preserve verification of existing evidence under its original rules. |

### Backward compatibility and acceptance

- **Opt-in behavior.** Without `poolDrivers`, preserve legacy values, rendered
  resources, ownership, validation behavior and evidence semantics. An explicitly
  empty or invalid pool list is an error, not a fallback to a global driver.
  Do not migrate existing clusters or resource ownership implicitly.
- **Artifact compatibility.** Keep existing input forms and artifact kinds. Put
  scoped snapshot records inside existing measurement structures and omit new
  result fields on legacy runs. Follow
  [ADR-022](022-artifact-maturity-and-deprecation.md) for any versioned wire changes;
  do not add fields to strict stable artifacts without its reader/producer
  compatibility treatment. New pool artifacts require a matching reader and
  verifier baseline; compatibility does not mean older tools understand the new
  feature. Document and test supported version combinations before updating NVKE.
- **Regression tests in CI.** Test legacy golden outputs across all seven
  deployers (normalizing only established build/catalog identity fields), scalar
  and typed overrides, and old snapshot/result/evidence fixtures.
  For pools, test nested defaults, invalid inputs, save/reload, policy ownership,
  image targets, removal and targeting. Include two same-model nodes where one
  has the wrong driver; sampled, truncated, missing and zero-node coverage; NCCL
  worker scope; redacted identity joins; and tampered/mismatched evidence. Passing
  an incomplete sample must not turn the pool green.
- **Integrated acceptance.** Exercise the selected NVKE path in simulation,
  including install/readiness ordering, updates, concurrency and recovery. Then
  verify intended versus observed software and execute GPU workloads on physical
  pools. Record exact versions, deployed recipe/bundle, checked nodes and limits.
  Validate the required OS, fabric, RDMA, NFD and explicit job-selection behavior.
  AICR operator support remains separate unless that integration is selected.

Extend existing tests and documentation rather than creating another qualification
system. Otherwise valid but untested configurations remain unqualified, not
rejected merely because they are absent from an evidence allowlist. Existing
constraints and known incompatibilities still apply.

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
associations and input digests, preserving `RecipeResult` meanings. It would
require CLI, SDK, API, bundler and validation changes under
[ADR-022](022-artifact-maturity-and-deprecation.md), accommodating
[ADR-018](018-class-partitioned-bundles.md). Retain this option for independently
selected fabric, NodeWright or workload stacks; driver generation does not
require it.

## Planning Decisions

- Which configurations customers need most, and which to support first.
- Whether existing-cluster driver-ownership migration is required initially.
- Who provides hardware, runs qualification and repeats it after changes.

Maintainer review is requested on the configuration model, resource ownership
and required tooling changes.

Created with AI assistance
