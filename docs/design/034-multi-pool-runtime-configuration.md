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
- Support one pool through the new path as well, so it can eventually become
  the default for new clusters without requiring a second configuration model.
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

### User workflow

1. Create `pool-drivers.yaml` with each pool’s name, node selector, driver version
   and any pool-specific settings. Shared defaults come from the NVKE catalog.
2. Generate the common NVKE recipe, then generate a bundle using that recipe
   and the pool file.
3. Review and deploy the bundle through the existing NVKE deployment workflow.
4. Validate the deployed pools using the saved bundle recipe. Review results by
   pool, including which nodes were checked and any unverified capacity.

Existing single-GPU deployments keep their current workflow. Users opting into
pool configuration do not maintain a separate catalog or edit GPU Operator’s
shared chart values to configure each driver.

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
separately from the operator chart release. This driver-only example does not
reproduce the GB200 leaf’s network/fabric configuration. The full bundle must
also carry the applicable fabric settings and targeting described below.

### Required AICR changes

The existing matcher, merge helpers, manifest renderer and deployment formats
remain in use. The changes are to catalog configuration and the Go paths that
prepare, validate and report it:

| Area / code | Existing support and gap | Required change |
|---|---|---|
| Central NVKE catalog: `recipes/overlays/`, `recipes/components/` | Driver manifests already exist, but hardware-specific leaves supply one GPU configuration. | Add shared pool defaults and named, non-default driver policies (`spec.default: false`), retaining the applicable fabric, node-software and discovery settings described below. Keep shared components installed once. |
| Bundle preparation: [bundler](../../pkg/bundler/bundler.go), [component helpers](../../pkg/component/overrides.go) | Structured overrides and deep merging already work; no integrated preparation/validation of a pool list exists. | Merge defaults independently into each pool. Apply existing input checks to pool entries; add cross-pool name/resource uniqueness, distinct values of one membership label, and auxiliary-reference ownership checks. For pool input, configure operator-managed driver-CR mode without an automatic default policy. |
| Saved configuration: [recipe](../../pkg/recipe/metadata.go) and bundler | Bundle-time values do not automatically become persistent recipe configuration. | Save effective pool specifications, defaults and ownership settings in component `overrides`, so rebundling, validation and image tooling consume what was rendered. Preserve caller-owned inputs. |
| Hardware and placement: catalog, [collectors](../../pkg/collector/), [snapshotter](../../pkg/snapshotter/), [validators](../../pkg/validator/), [checks](../../validators/) | Topology and node selection exist, but scalar GPU observations and homogeneous-node assumptions do not describe several pools. The common recipe also omits GPU-specific leaf constraints/resources. | Supply expected GPU/OS/architecture from NVKE pool/machine configuration; scope observations, constraints and every validator worker to the intended pool, including [NCCL](https://github.com/NVIDIA/aicr/issues/4063). Preserve shared checks and target required NFD/fabric/RDMA resources separately from driver policies. |
| Images: [mirror](../../pkg/mirror/driver.go), [BOM](../../pkg/bom/) | BOM extraction already recognizes driver resources; mirror target derivation is scalar and lacks typed bundle inputs. | Enumerate each pool’s driver/sidecar images with its OS/architecture target and saved effective settings; support those inputs in mirroring. |
| Results and evidence: [CTRF](../../pkg/validator/ctrf/types.go), [evidence builder](../../pkg/evidence/attestation/), [redaction](../../pkg/evidence/redact/), [verifier](../../pkg/evidence/verifier/) | Reports, coverage counts and signing already exist; pool/configuration associations are missing. | Add the scoped records below and preserve their meaning through reporting, minimization and verification. Reuse existing artifact hashes and signatures. |

Bundle preparation runs in `aicr bundle` through its shared CLI/SDK/API library;
observation and check changes run during snapshot capture and `aicr validate`.
CI tests verify these production changes.

### Validation and evidence additions

Add per-node pool observations using existing structured measurement items
(proposed subtype `GPU.pool-node`), and an optional, versioned `poolScope` in
CTRF results. Together they must identify:

- The configured pool and the intended hardware/software used by the check.
- Pool membership and actual participants, with Node identity, observation
  time/source, outcomes and missing data.
- Whether the check claims the whole pool or only its participants, and its
  actual coverage.

The validation plan determines the required scope. A sampled pass must not become
a pool-wide pass; incomplete required pool coverage remains inconclusive.
Inventory must retain cordoned nodes and nodes with no allocatable GPUs so they
do not disappear from coverage. Scalar-only snapshots and zero-node pools cannot
establish a live pool pass. NVKE retains responsibility for desired capacity.
Existing checks are reused; their coverage becomes explicit for each pool.

Reuse existing evidence binding for the saved recipe, snapshot and reports; add
the deployed bundle identity when available. Keep node identities outside CTRF’s
low-cardinality `extra` map. Extend minimal-evidence redaction to preserve linked
aliases and coverage, and extend verification to reject unsupported pool claims.
Verification must match scoped results to the saved pool configuration; its
existing cluster-wide fingerprint comparison alone is insufficient.

### Compatibility with selected software

Compare a mixed bundle with each hardware-specific single-pool bundle. Preserve
the applicable settings for each pool, with shared controllers installed once:

| Component | Catalog configuration to preserve or extend |
|---|---|
| GPU Operator | Named driver policies, module settings and selectors. Shared toolkit, device-plugin and exporter settings must support every selected pool. |
| Network Operator | Shared networking infrastructure with correctly targeted NIC policies, SR-IOV configuration and IPAM/network attachments. Existing `NicNodePolicy` supports per-group NIC drivers/plugins when needed; the current NVKE GB200 path uses inbox drivers. |
| NodeWright | Named, selected module/tuning resources with the appropriate package inputs and interruption budgets. Its existing `nodeSelectors` support pool targeting. |
| Node Feature Discovery | The union of required hardware discovery rules and topology settings in the shared installation. Capability labels do not replace pool identity. |
| NVSentinel | Applicable health monitors, node selection and expected-device-count grouping. Different settings for separate groups need verification; one monitor instance has one configured set of checks and thresholds. |
| NVIDIA DRA driver | Compatible shared driver-root/IMEX settings, plugin coverage and correctly selected ComputeDomain participants. Different driver versions alone do not establish compatibility. |

The GB200/GB300 generation comparison preserves the GB200 fabric resources while
restricting them to its fabric group. A separate same-model example keeps two
driver policies with independent rollout settings. Both use the existing catalog
and manifest machinery without a binary change. Generation should remain catalog
driven where possible; the preparation, saved-input and image-tooling gaps above
still need implementation assessment.

Optional workload platforms require their own comparison when selected:
Kubeflow runtimes contain GPU counts and fabric settings; Slurm nodesets contain
typed GPU resources; Kueue and Topograph describe resource admission and topology.
For the shared NVKE telemetry and scheduler charts, check collection/query
semantics and explicit workload selection before proposing changes.

The initial proposal uses NVKE’s CLI/bundle deployment path. If NVKE selects the
[AICR operator](027-aicr-operator.md), its homogeneous-group assumptions also need
changes. The prototype renders on AICR 1.4.0 but fails on 1.2.0 (missing `fail`);
the production changes and full NVKE integration still need version testing.

## Consequences

- Pool values become a maintained configuration contract. Alongside catalog
  updates, bundle preparation, live validation, image tooling and evidence
  handling need changes.
- AICR maintains the driver templates and default mappings against the public
  driver CRD. Component upgrades require schema and regression coverage.
- Shared component versions constrain which pools can coexist, even when their
  driver versions differ.

## Compatibility and Verification

### Backward compatibility and acceptance

- **Legacy behavior:** without pool input, preserve values, rendered resources,
  ownership, validation and evidence semantics. Reject invalid/empty pool lists
  rather than falling back to a global policy. A pool must specify its driver
  version even if the catalog has a global pin. No implicit migration.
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
- **Integrated acceptance:** exercise targeting, install/readiness ordering,
  updates, concurrency and recovery in simulation. Then verify software and GPU
  execution on physical pools, recording deployed artifacts, versions, nodes and
  limits. Cover required OS/fabric/RDMA/NFD and explicit job selection on the
  selected NVKE path. Check stable resource identity on edits, replacement on
  rename, pool-local removal, aggregate upgrade limits and unchanged shared
  resources. Shared sizing follows [ADR-030](030-node-count-sizing.md).
  Operator integration remains conditional on the selected path.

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
| Driver-only comparison | Pool driver specs match stock GB200/GB300 driver-CR references except intentional identity/selection differences. Operator Deployment and non-driver ClusterPolicy fields match; this earlier prototype omits fabric resources. |
| Pool independence | Reordering, removing either pool, same-model pools and a three-pool case passed. |
| Overrides/defaults | False/zero, empty tolerations, sidecars, registries and independent upgrades passed. The helper preserves nested manager/upgrade defaults; plain replacement had lost manager image settings. |
| Invalid inputs | Guards rejected missing/duplicate names, absent versions, ambiguous selectors, unsupported fields, owned-reference failures and duplicate resources. Complete Go name/type/reference validation remains unimplemented. |
| Public API shape | Positive policies passed the v26.7.2 and v26.7.3 CRD OpenAPI schemas. These checks do not emulate all admission, CEL or controller behavior. |
| Deployment formats | Seven formats produced matching policies after wrapper rendering, including Flux’s deferred template. No controller applied them. |
| Chart coupling | Renaming the upstream template broke the earlier adapter, not native generation. Native generation did not invoke Helm. |
| Image handling | BOM extraction found both versions. The shared recipe could not determine per-pool image targets; that remains a tooling gap. |

Follow-up comparisons used catalog
[`500cec4`](https://github.com/NVIDIA/aicr/tree/500cec4553fb4f93eca37aadc4e595db726f0a1d)
with local additions and the same released binary. The mixed GB200/GB300 output
preserves both driver specifications and all 15 GB200 network/module resource
specifications after declared naming and selection changes. Shared GPU Operator
configuration matches both baselines; every shared component-values difference
is accounted for. The six runtime charts above render, and selector checks pass
against hypothetical nodes with overlapping NIC capabilities. Thirteen custom
resources pass the available pinned-chart schemas; the four IPPool schemas were
not available in those artifacts. These checks do not emulate admission or
controller behavior.

The follow-up catalog is explicitly selected through `--data`, not ready for
unconditional central-catalog activation. Its generic NVKE overlay also affects
single-GPU requests using that catalog, which fail without pool input. An
integration must preserve the legacy selection path. The existing GB200 NCCL
runtime also names the original rail attachments; pool-aware validation must
use the attachments generated for its selected pool. The full-bundle prototype
supplies fabric selectors separately from the driver list; integrating those
inputs must keep pool and fabric selection consistent. These are follow-up
integration tasks, not demonstrated deployment support.

Deployment, runtime confirmation and questionable controller/software
combinations remain future investigation after agreement on this ADR.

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
