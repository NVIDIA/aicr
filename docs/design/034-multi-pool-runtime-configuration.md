# ADR-034: Configure multiple GPU pools in one cluster

## Status

**Proposed** — 2026-12-01. Related to
[#2516](https://github.com/NVIDIA/aicr/issues/2516).
Documentation only. [Draft catalog implementation #4246](https://github.com/NVIDIA/aicr/pull/4246)
provides generation examples, not shipped or mixed-hardware-qualified support.
The design remains under review, including the pool input model and propagation
of pool settings beyond the GPU driver.

## Introduction

NVKE needs to support clusters containing multiple GPU node pools, each
with its own hardware and software settings. For example, a cluster might have
H100 nodes for training and L40S nodes for inference, or separate pools using
the same GPU model with different drivers or tuning. Each pool therefore needs
its own identity and configuration, alongside settings shared by the cluster.

This proposal uses one shared runtime recipe and explicit settings for each
pool, managed by one GPU Operator. This ADR covers generating Helm values and
Kubernetes resources for those pools, including checks on the configuration
being generated. Runtime validation, pool-scoped results and signed evidence
are tracked separately in
[AICR-1290](https://linear.app/nvidia/issue/AICR-1290). Until that support exists,
runtime validation must reject pool-configured recipes rather than report a pass.

## Background and Existing Support

AICR combines [overlays](../contributor/recipe.md) selected by criteria into a
recipe. Bundling turns it into deployment artifacts;
[structured overrides](../user/bundling.md#override-values) supply values
without selecting more overlays. The prototype driver fields use a component
convention, not top-level AICRConfig fields. The recipe-owned pool input still
needs design work.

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
- Install shared components once and reject known configuration conflicts
  between pools; generation alone cannot establish runtime compatibility.
- Give each pool stable driver resources, explicit node selection, tolerations
  and any required auxiliary configuration.
- Preserve legacy single-pool behavior and avoid changing another pool’s
  configuration when a pool is edited, reordered or removed.
- Support one pool through the new path as well, so it can eventually become
  the default for new clusters without requiring a second configuration model.
- Reject invalid names, selection, types and references before deployment.
- Keep pool definitions and their effective settings in the recipe input and
  saved recipe, rather than requiring a separate bundle-time source of truth.
- Account for hardware-specific catalog settings and pool selection in every
  affected component. Driver configuration alone is insufficient.

The initial scope is fresh pools with whole GPUs, one GPU model per node, and
GPU Operator-managed drivers. Workloads explicitly select a GPU type or pool:
job templates must carry GPU resource requests and worker selectors or affinity
separately from driver-policy selection. Selecting and targeting intent-specific
services needs an explicit design; the driver list below does not provide it.

This change does not add pool-aware snapshot collection, runtime validators,
CTRF fields, evidence signing/redaction or verifier behavior. Simulation,
deployment and physical-GPU qualification are follow-on work in the broader
multi-pool effort, not acceptance criteria for this generation change. An
interim runtime-validation guard is required as part of this change: detect pool
configuration in the recipe and return an explicit unsupported/not-validated
error with a nonzero exit status. Do not produce a successful validation claim
or pass attestation. Legacy single-pool validation remains unchanged; static
configuration checks and bundle generation remain available.

Mixed preinstalled/operator-managed ownership, existing-cluster ownership
migration, dynamic scheduling, MIG/sharing and broader lifecycle guarantees are
follow-on work unless an initial case requires them. Preserve existing guarantees
and fix regressions introduced by this change.

## Proposed Decision

Use one shared runtime recipe with named GPU pools. AICR merges common defaults
with each pool’s explicit driver settings, checks the configuration, and
generates a `NVIDIADriver` resource selecting that pool’s nodes. One GPU Operator
manages all pools; AICR packages
policies and supporting configuration through its existing post-manifest
mechanism. This needs catalog and configuration-preparation changes while
retaining the existing matcher. The driver example demonstrates that packaging
mechanism; the complete recipe input and component selection still need the
generation gaps below addressed before this design can be accepted.

### User workflow

1. Describe the pools in the recipe input, including identity, hardware,
   selection and required software settings. Shared defaults come from the
   NVKE catalog; the input model must also account for workload intent.
2. Generate a recipe that retains those inputs and effective settings, then
   generate the bundle from that recipe.
3. Review the generated shared and pool-specific configuration. Deployment
   and runtime qualification follow through the broader NVKE workflow.

Existing single-GPU deployments keep their current workflow. Users opting into
pool configuration do not maintain a separate catalog or edit GPU Operator’s
shared chart values to configure each driver.

### Worked driver example

This example isolates driver generation. Its bundle-time `pool-drivers.yaml`
demonstrates structured input, not the final recipe-owned pool model. It does
not select per-pool workload services or replace the hardware-specific leaves.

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
| Configuration checks | Constraints on one resolved recipe | Check pool inputs, references and known configuration conflicts; runtime hardware checks are follow-on work |
| Resource ownership | Operator chart and existing auxiliary manifests | Shared operator chart and pool resources in AICR’s post-manifest component |

The catalog supplies shared driver defaults, ownership settings and the native
manifest. Users supply cluster-specific settings; the production workflow must
retain them in the recipe rather than rely on this separate driver-only file.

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

The driver-only generation path being explored is:

```bash
aicr recipe --service nvke --output multi-pool-recipe.yaml
aicr bundle --recipe multi-pool-recipe.yaml \
  --deployer helm --set-file gpuoperator:poolDrivers=pool-drivers.yaml \
  --output ./multi-pool-bundle
```

Recipe generation creates `multi-pool-recipe.yaml`; bundling reads it and
`pool-drivers.yaml` to create `multi-pool-bundle/`. These commands describe the
proposed central-catalog driver example, not a supported stock-catalog workflow
or the final pool-input CLI. The draft implementation still requires an explicit
`--data` catalog; its README gives runnable commands.

The output contains one shared operator, two non-default driver policies and a
GB200 ConfigMap. AICR’s post-manifest component owns the policies and ConfigMap
separately from the operator chart release. This driver-only example does not
reproduce the GB200 leaf’s network/fabric configuration. The full bundle must
also carry the applicable fabric settings and targeting described below.

### Required AICR changes

The existing matcher, merge helpers, manifest renderer and deployment formats
remain in use. The changes are to catalog configuration and the Go paths that
prepare and check the generated configuration:

| Area / code | Existing support and gap | Required change |
|---|---|---|
| Central NVKE catalog: `recipes/overlays/`, `recipes/components/` | Driver manifests already exist, but hardware-specific leaves supply one GPU configuration. | Add shared pool defaults and named, non-default driver policies (`spec.default: false`), retaining the applicable fabric, node-software and discovery settings described below. Keep shared components installed once. |
| Bundle preparation: [bundler](../../pkg/bundler/bundler.go), [component helpers](../../pkg/component/overrides.go) | Structured overrides and deep merging already work; no integrated preparation/validation of a pool list exists. | Merge defaults independently into each pool. Apply existing input checks to pool entries; add cross-pool name/resource uniqueness, distinct values of one membership label, and auxiliary-reference ownership checks. For pool input, configure operator-managed driver-CR mode without an automatic default policy. |
| Saved configuration: [recipe](../../pkg/recipe/metadata.go) and bundler | Bundle-time values do not automatically become persistent recipe configuration. | Make the recipe input the source of pool definitions and retain effective defaults and ownership settings in the saved recipe. Rebundling must reproduce the configuration without an unsaved pool file. Preserve caller-owned inputs. |
| Component selection and placement: catalog and [component helpers](../../pkg/component/overrides.go) | The common recipe omits hardware-specific leaf settings. Accelerated selectors and tolerations currently serve several components, not just drivers. | Preserve applicable hardware/OS/kernel/fabric settings and generate the intended selectors/tolerations for each affected component. Define how pool intent selects and targets optional services without duplicating shared controllers. |
| Images: [mirror](../../pkg/mirror/driver.go), [BOM](../../pkg/bom/) | BOM extraction already recognizes driver resources; mirror target derivation is scalar and lacks typed bundle inputs. | Enumerate each pool’s driver/sidecar images with its OS/architecture target and saved effective settings; support those inputs in mirroring. |
| Interim runtime guard: [CLI](../../pkg/cli/validate.go), [shared client](../../pkg/client/v1/aicr.go), [validator](../../pkg/validator/validator.go) | Existing scalar checks can pass without establishing support for all pools. | Reject unsupported pool configuration before snapshot capture, cluster side effects or success output. Enforce the same restriction at shared validation entry points so other callers cannot bypass it. |

Configuration preparation belongs in the shared recipe/bundler libraries used
by the CLI, SDK and API. CI checks generation behavior and the interim rejection
path. This proposal does not extend snapshot capture or execute pool-aware
runtime checks.

### Generation gaps under review

Review feedback identifies three gaps in the driver-only input. They are part
of configuration generation, not reasons to bring runtime qualification into
this ADR:

- Define a recipe-owned pool model covering hardware, intent, selectors,
  tolerations and component settings. A GPU Operator override list is only one
  generated view of that model.
- Map accelerated selectors and tolerations to every affected component,
  including optional intent services. Do not use unchecked free-form objects
  as a substitute for supported component configuration.
- Preserve the applicable hardware-specific leaf settings when selecting the
  shared runtime. Omitting `--accelerator` and `--intent` must not silently drop
  required kernel, OS, fabric or workload configuration.

The draft catalog demonstrates parts of this generation path; it does not close
these design gaps. No new input schema is ratified by the worked driver example.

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

- Pool values become a maintained configuration contract. Catalog updates,
  recipe-input handling, configuration preparation and image tooling need
  changes, including the interim validation guard. Pool-aware runtime checks
  and evidence extensions are separate work.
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
- **Artifacts:** retain existing input forms and artifact kinds. Follow
  [ADR-022](022-artifact-maturity-and-deprecation.md) for wire changes and strict
  readers for saved recipe changes. Preserve legacy snapshot, result and
  evidence formats; this ADR introduces no pool-scoped result schema.
- **Generation acceptance:** compare mixed output with each selected single-pool
  configuration. Cover legacy outputs for seven deployers, scalar/typed
  overrides, independent defaults, invalid inputs, save/reload, resource
  ownership, selectors/tolerations and image targets. Check reordering, edits
  and removal without unintended changes to other pools or shared resources.
  Render affected charts, check available schemas and verify references and
  known constraints. Include same-model pools and intent-specific components
  where supported. Shared sizing follows [ADR-030](030-node-count-sizing.md).
- **Interim validation guard:** the agreed pool configuration must survive
  recipe save/reload and trigger rejection at CLI and shared runtime-validation
  entry points, before cluster access. Phase selection, skipped checks and
  `--no-cluster` must not turn that rejection into a pass. Check that no success
  report or pass attestation is emitted and that ordinary legacy validation is
  unchanged. Detect declared pool configuration, not GPU names or a node-count
  heuristic. Remove this restriction only when the follow-on support is
  implemented and qualified.

### Follow-on runtime qualification

Tracked in [AICR-1290](https://linear.app/nvidia/issue/AICR-1290), under the
[multi-pool tracking issue](https://linear.app/nvidia/issue/AICR-634).
The broader multi-pool effort must test deployment/readiness, actual driver and
workload placement, pool isolation, updates and recovery in simulation and on
physical GPUs. It must also define pool-aware observations, validator workers
(including [NCCL](https://github.com/NVIDIA/aicr/issues/4063)), result coverage
and signed evidence. A passing check on one pool cannot establish support for
another. These remain necessary for claiming working multi-pool clusters;
they do not gate acceptance of this configuration-generation design.

Generation checks do not qualify a configuration for deployment. Existing
constraints and known incompatibilities still apply.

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
