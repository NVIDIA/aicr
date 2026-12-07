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

AICR combines [overlays](../contributor/recipe.md) selected by criteria into a
recipe. Bundling turns it into deployment artifacts;
[structured overrides](../user/bundling.md#override-values) supply values
without selecting more overlays. The proposed pool fields are a new component
convention, not top-level AICRConfig fields.

The existing [driver manifest](../../recipes/components/gpu-operator/manifests/nvidia-driver.yaml)
and [post-manifest mechanism](../user/component-catalog.md#opt-in-nvidiadriver-cr-ownership)
provide the packaging pattern. [Draft #4115](https://github.com/NVIDIA/aicr/pull/4115)
covers limited naming/selection, not complete pool support.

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
selecting that pool’s nodes. One GPU Operator manages all pools; AICR packages
policies and supporting configuration through its existing post-manifest
mechanism. This needs preparation and validation changes while retaining the
existing recipe model.

### Configuration flow

1. Select the common runtime recipe, without a GPU-specific leaf.
2. Supply named pools with explicit driver versions, nonempty selectors and
   any hardware-specific settings.
3. Merge each pool from a fresh copy of common defaults using existing
   [typed overrides](../../pkg/component/overrides.go). Objects deep-merge,
   arrays replace, and explicit false/zero values remain meaningful.
4. Normalize and validate the complete pool set in Go, then render native
   manifests.
5. Package policies and auxiliary objects for application after the shared
   operator is installed.

Supplying `poolDrivers` enables driver-CR mode, disables automatic default-policy
creation and clears conflicting legacy chart fields. A pool must specify its
version even when the catalog pins a single-driver version. Set
`spec.default: false` so policies cover only selected nodes; inherited field
defaults do not imply fallback node coverage. Absence of `poolDrivers` preserves
the legacy path; an explicitly empty list is invalid.

Maintain defaults with catalog version pins and reuse
`component.ApplyTypedOverrides` in the preparation helper. Persist the normalized
pool specifications, defaults and ownership settings in the GPU Operator
component’s `overrides` in the bundle’s [RecipeResult](../../pkg/recipe/metadata.go).
Rebundling, validation and image inventory must recover the values actually
rendered. Preserve caller-owned maps and test save/reload equivalence.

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

Only GB200 declares a kernel ConfigMap; GB300 has nothing to clear. Pool names
need not contain GPU models, and order does not determine defaults. The NVKE
integration supplies pool labels. These versions are experimental, not qualified.

After the catalog and preparation changes are integrated, the CLI will be:

```bash
aicr recipe --service nvke --output multi-pool-recipe.yaml
aicr bundle --recipe multi-pool-recipe.yaml \
  --deployer helm --set-file gpuoperator:poolDrivers=pool-drivers.yaml \
  --output ./multi-pool-bundle
```

Recipe generation creates `multi-pool-recipe.yaml`; bundling reads it and
`pool-drivers.yaml` to create `multi-pool-bundle/`. No custom catalog directory or
cluster-wide `--accelerator` is needed. This workflow is proposed, not supported
by the current stock catalog.

The output contains one shared operator, two non-default driver policies and a
GB200 ConfigMap. AICR’s post-manifest component owns the policies and ConfigMap
separately from the operator chart release. This does not reproduce the GB200
leaf’s network/fabric configuration, which needs separate targeting below.

### Input validation, placement and ownership

Require stable names and one permitted membership label key with distinct values
per pool, so selectors cannot overlap. Validate names, labels, types, reserved
fields, supported overrides and resource identities. Restrict auxiliary objects
to supported kinds and scopes. Check ConfigMap and Secret ownership/references,
including explicitly allowed existing or shared objects.

Driver selection does not scope shared node services, NFD, RDMA, fabric resources
or workloads; their selectors and tolerations need separate treatment. The GB200
leaf includes fabric/NFD configuration and Ubuntu 24.04 constraints; GB300 omits
that fabric stack and requires Ubuntu 26.04. The common recipe inherits neither:
supply required resources with explicit targeting and retain each pool’s hardware,
OS, kernel and software checks.

Edits retain resource identity; renames replace resources. Remove only the pool’s
managed objects and retain shared resources. Follow upgrade approval and check
installation/readiness/removal ordering. Per-policy upgrade limits can permit
more simultaneous upgrades across pools; assess the aggregate. Shared sizing
uses aggregate counts under [ADR-030](030-node-count-sizing.md).

### Pool-scoped validation and evidence

Use the saved bundle recipe for pool names, selectors and intended driver
settings. The NVKE integration must also provide expected GPU, OS and architecture
from its pool and machine configuration. This mapping is implementation work; neither
a pool name nor a driver version supplies those expectations. Missing inputs leave
the corresponding compatibility checks unavailable.

**Observations and targeting.** Add a `GPU.pool-node` subtype using existing
[measurement items](../../pkg/measurement/types.go). Each record identifies its
pool and Node name/UID, time, source and available hardware/driver readings.
Enumerate complete pool membership, including cordoned nodes and nodes with no
allocatable GPUs. Probe selected participants and record missing or sampled data;
confirm membership again when the run finishes. UIDs distinguish replacements
that reuse a name.

Forward pool context when validation captures a snapshot. Preserve legacy scalar
readings, but do not interpret one sampled node as every pool’s state. An older
scalar-only snapshot cannot prove pool coverage. Coordinate with
[#3922](https://github.com/NVIDIA/aicr/issues/3922) and
[#3923](https://github.com/NVIDIA/aicr/issues/3923).

Run pool-specific constraints and validator workers against that pool’s members,
including every NCCL worker ([#4063](https://github.com/NVIDIA/aicr/issues/4063)).
Retain shared cluster checks. Driver labels report software state; they do not
prove GPU execution. General all-node compliance redesign remains outside scope.

**Results and coverage.** Add a versioned, optional `poolScope` extension to
[CTRF results](../../pkg/validator/ctrf/types.go), outside its low-cardinality
`extra` map. The contract must record:

| Content | Required meaning |
|---|---|
| `version`, `poolName`, `expectedHardware` | Contract version, configured pool name and expected hardware used by the check. Driver settings come from the saved effective recipe. |
| `members`, `nodeResults` | Complete observed Node membership, actual participants, per-node outcomes, observation times/sources and reasons for missing data. |
| `claim`, `coverage` | Claim is `pool` or `participants`; actual coverage is `all`, `sampled` or `none`. Counts must agree with the recorded nodes. |

Identify results by pool and check name; shared checks run once without
`poolScope`. Required claims come from the validation plan, not result-supplied
labels. Reuse CTRF statuses: a mismatch is `failed`; an incomplete required
pool-wide check is `other`, blocking acceptance. Missing or truncated observations
or detected membership changes cannot produce a pool-wide pass. A sampled check
can pass for its participants without qualifying omitted nodes. Inapplicable
checks remain `skipped`. A zero-node pool has no live GPU pass; NVKE separately
checks desired capacity. This adds no AICR `desiredNodes` field.

**Signed evidence.** Reuse the
[existing evidence pipeline](../user/validation.md#emitting-recipe-evidence).
Use its manifest to bind the saved effective recipe, snapshot and CTRF reports,
without repeating those digests in every test result. Include the deployed bundle’s
build/checksum identity when supplied; otherwise do not claim which bundle was
deployed. The verifier must check pool and configuration references, membership and
coverage, rather than treating a global fingerprint or scalar pass as pool proof.

Full/local results retain Node identities. Minimal evidence must keep joinable
run-local aliases and coverage while keeping the identity mapping private.
Update result/redaction contracts and verification together, hashing the payloads
actually published. Reject a pool-support claim if minimization loses its scope.
Preserve legacy evidence semantics.

### Images and deployment

BOM extraction recognizes `NVIDIADriver`, but exact image tags also depend on
the node operating system, its version and sometimes architecture. [DriverTargetForRecipe](../../pkg/mirror/driver.go)
currently derives one target from scalar recipe criteria and constraints. Mirroring
needs per-pool targets and effective values; `mirror list` does not accept the
bundle command’s typed `--set-json`/`--set-file` inputs. Close that input gap
before claiming mirroring or air-gap support; retain image-pin and BOM conventions.

Start with NVKE’s CLI/bundle/`deploy.sh` path. Install operator APIs before pool
resources and avoid readiness gates waiting for resources not yet applied.
The [AICR operator](027-aicr-operator.md) remains a separate integration unless
selected; its homogeneous-group assumptions require review.

The guarded prototype fails on AICR 1.2.0 (missing `fail`) and renders on released
1.4.0. Verify the complete integration before changing NVKE’s pin. Rendering on
1.4.0 does not establish the oldest compatible version or complete pool support.

## Consequences

- Pool values become a maintained configuration contract. Catalog work alone is
  insufficient: preparation, validation, image/evidence consumers and regression
  coverage need changes.
- AICR owns driver manifests/default mappings. Depend on the public driver CRD,
  supported ownership settings and version pins, with schema/regression checks
  on upgrades.
- Post-manifest ownership differs from the earlier `extraObjects` prototype;
  do not switch existing releases implicitly. Reuse typed merging and Go
  validation rather than growing an inheritance/validation engine in templates.

## Implementation and Acceptance

### Implementation changes

These changes run in AICR, not only in CI. Reuse the shared library paths used
by the CLI, SDK and API.

| Location | Implementation change |
|---|---|
| NVKE catalog: `recipes/overlays/`, `recipes/components/gpu-operator/` | Add opt-in pool defaults, manifest and ownership wiring. |
| [Bundler](../../pkg/bundler/bundler.go), [component helpers](../../pkg/component/overrides.go), [recipe](../../pkg/recipe/metadata.go) | After typed overrides, prepare/validate pools before rendering; persist effective component overrides for reload/rebundle. This runs during `aicr bundle`. |
| [Collectors](../../pkg/collector/), [snapshotter](../../pkg/snapshotter/), [validator](../../pkg/validator/), [checks](../../validators/) | Add per-node observations, NVKE expected-hardware input, pool-targeted constraints/workers and the typed result/coverage contract. This runs during snapshot/cluster validation. |
| [Mirroring](../../pkg/mirror/driver.go), [BOM](../../pkg/bom/) | Consume effective pool values and OS/architecture targets for driver/sidecar images. |
| [Evidence builder](../../pkg/evidence/attestation/), [redaction](../../pkg/evidence/redact/), [verifier](../../pkg/evidence/verifier/) | Bind scoped results and optional deployment identity through existing artifacts; preserve scope across minimization and semantic verification. |

### Backward compatibility and acceptance

- **Legacy behavior:** without pool input, preserve values, rendered resources,
  ownership, validation and evidence semantics. Reject invalid/empty pool lists
  rather than falling back to a global policy. No implicit migration.
- **Artifacts:** retain input forms and kinds; use existing measurement containers
  and omit scoped fields on legacy results. Follow
  [ADR-022](022-artifact-maturity-and-deprecation.md) for wire changes and strict
  readers. New pool artifacts need compatible readers/verifiers; document and
  test supported versions. Keep old evidence verifiable under its original rules.
- **CI regression coverage:** legacy outputs for seven deployers, old snapshot/
  result/evidence fixtures and scalar/typed overrides; pool merging, invalid
  inputs, save/reload, ownership, image targets and removal. Include a same-model
  pair with one wrong driver, missing/zero-node/truncated/sampled coverage, NCCL
  worker selection, redacted identity joins and tampered/mismatched evidence.
  Normalize only established build/catalog identity fields in golden tests.
- **Integrated acceptance:** exercise targeting, install/readiness ordering,
  updates, concurrency and recovery in simulation. Then verify software and GPU
  execution on physical pools, recording deployed artifacts, versions, nodes and
  limits. Cover required OS/fabric/RDMA/NFD and explicit job selection on the
  selected NVKE path. Operator integration remains conditional on that choice.

Extend existing tests and documentation. Valid but untested configurations remain
unqualified, not rejected merely for being absent from an evidence allowlist;
existing constraints and known incompatibilities still apply.

### Completed local checks

Tests used unmodified AICR source at
[`0e1cdf1`](https://github.com/NVIDIA/aicr/tree/0e1cdf152be892d3a1f1aa546bded7d209f13b0e),
a released 1.4.0 binary and pinned GPU Operator schemas. Tests loaded the proposed
catalog additions through a local `--data` directory. The prototype catalog,
preparation helper and test harness are local exploration artifacts, not tests
wired into this PR’s CI.

| Check | Result and limit |
|---|---|
| Single-GPU comparison | Pool driver specs match stock GB200/GB300 driver-CR references except intentional identity/selection differences. Operator Deployment and non-driver ClusterPolicy fields match; full hardware-specific bundles differ. |
| Pool independence | Reordering, removing either pool, same-model pools and a three-pool case passed. |
| Overrides/defaults | False/zero, empty tolerations, sidecars, registries and independent upgrades passed. The helper preserves nested manager/upgrade defaults; plain replacement had lost manager image settings. |
| Invalid inputs | Guards rejected missing/duplicate names, absent versions, ambiguous selectors, unsupported fields, owned-reference failures and duplicate resources. Complete Go name/type/reference validation remains unimplemented. |
| Public API shape | Positive policies passed the v26.7.2 and v26.7.3 CRD OpenAPI schemas. These checks do not emulate all admission, CEL or controller behavior. |
| Deployment formats | Seven formats produced matching policies after wrapper rendering, including Flux’s deferred template. No controller applied them. |
| Chart coupling | Renaming the upstream template broke the earlier adapter, not native generation. Native generation did not invoke Helm. |
| Image handling | BOM extraction found both versions. The shared recipe could not determine per-pool image targets; that remains a tooling gap. |

The Go suite passed with the race detector: 13 test functions and 11 table
subcases. No cluster was accessed, no Mokka integration was qualified and no GPU
workload ran. Image-name formatting is not proof that a particular image exists
or works on the intended hardware.

## Alternatives Considered

| Strategy | Assessment |
|---|---|
| GPU Operator `extraObjects` with an internal template include | Demonstrated generation using existing overrides, including AICR 1.2.0. Rejected as maintained packaging because it depends on an internal template name and defers checks to Helm. |
| Resolve each pool and compose the results | Supports independently selected recipes, but introduces shared-setting comparison, resource associations and result-format work. Retain if required combinations exceed component configuration. |
| Independent complete bundles per pool | Duplicates ownership of shared operators and other cluster-wide resources. |
| Pool-aware replacement matcher | Changes matching and overlay behavior without a demonstrated need. |

### Per-pool recipe composition

The alternative adds named pools with criteria to `AICRConfig.spec.recipe` and
resolves each against the same catalog/version. Composition would reconcile shared
settings and dependencies, preserve pool resource names/references and reject
conflicts. A new `ClusterRecipeResult` would record the combined result, requiring
CLI, SDK, API, bundler and validation changes under
[ADR-022](022-artifact-maturity-and-deprecation.md) and
[ADR-018](018-class-partitioned-bundles.md). Retain it for independently selected
fabric, NodeWright or workload stacks if component configuration proves insufficient.

## Planning Decisions

- Which configurations customers need most, and which to support first.
- Whether existing-cluster driver-ownership migration is required initially.
- Who provides hardware, runs qualification and repeats it after changes.

Maintainer review is requested on the configuration model, resource ownership
and required tooling changes.

Created with AI assistance
