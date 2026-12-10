# ADR-034: Generate configuration for multiple GPU pools

## Status

**Proposed** — 2026-12-01. Related to
[#2516](https://github.com/NVIDIA/aicr/issues/2516).
Documentation only. [Draft catalog implementation #4246](https://github.com/NVIDIA/aicr/pull/4246)
provides generation examples, not shipped or mixed-hardware-qualified support.
The proposed input contract and propagation of pool settings beyond the GPU
driver remain under review.
The single-file recipe input remains proposed. Draft #4246 includes an interim
runtime-validation rejection guard, not pool-aware runtime checks.

## Introduction

NVKE needs to support clusters containing multiple GPU node pools, each
with its own hardware and software settings. For example, a cluster might have
H100 nodes for training and L40S nodes for inference, or separate pools using
the same GPU model with different drivers or tuning. Each pool therefore needs
its own identity and configuration, alongside settings shared by the cluster.

This ADR proposes that AICR accept explicit settings for named pools and generate
Helm values and Kubernetes resources for the affected components, including
networking. Generated configuration gives shared controllers one owner. The
catalog experiment in [#4246](https://github.com/NVIDIA/aicr/pull/4246) explores one implementation;
it is not a production recipe or an accepted composition model.

Upstream chart/controller changes, production recipes, compatibility matrices
and final end-to-end validation belong to the
[broader multi-GPU roadmap](https://docs.google.com/document/d/1r87bL6gmDFSfDdMij_bAB7dsczzzbU0DAhpkXYkAXdc/edit).
Pool-aware runtime validation and signed evidence are tracked in
[AICR-1290](https://linear.app/nvidia/issue/AICR-1290). Until supported, runtime
validation must reject pool-configured recipes rather than report a pass.

## Background and Existing Support

AICR combines [overlays](../contributor/recipe.md) selected by criteria into a
recipe. Bundling turns it into deployment artifacts;
[structured overrides](../user/bundling.md#override-values) supply values
without selecting more overlays. The experimental pool fields use a component
convention, not top-level AICRConfig fields. The recipe-owned pool input is
proposed below; its component mappings remain to be implemented.

The existing [driver manifest](../../recipes/components/gpu-operator/manifests/nvidia-driver.yaml)
and [post-manifest mechanism](../user/component-catalog.md#opt-in-nvidiadriver-cr-ownership)
provide the packaging pattern. [Draft #4115](https://github.com/NVIDIA/aicr/pull/4115)
covers limited naming/selection, not complete pool support.

GPU Operator supports multiple
[selector-scoped NVIDIADriver resources](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/26.7/nvidia-driver-configuration.html).
Driver settings vary per resource; toolkit, device-plugin and exporter versions
remain shared through the ClusterPolicy.

## Requirements and Scope

| This ADR and AICR generation work | Separate recipe and integration work |
|---|---|
| Represent named pool inputs and preserve them in the generated recipe. | Choose production hardware, OS/kernel, NIC-driver and workload settings for a customer/provider. |
| Apply supplied configuration and selectors/tolerations to each affected chart or resource; reject known unsupported combinations. | Develop and maintain production hardware/intent recipes and their operational procedures. |
| Generate configuration using the charts' and controllers' existing APIs; identify unsupported capabilities. | Change upstream Helm charts or controllers to add those capabilities. |
| Check supplied configuration against known API constraints and conflicts. | Establish and maintain hardware/software compatibility matrices. |
| Check generated names, references, schemas and independence of pool resources using illustrative fixtures. | Deploy the stack, verify NIC/device advertisement and workloads, and qualify upgrades and recovery. |
| Reject unsupported pool recipes in runtime validation. | Implement pool-aware runtime checks and evidence in AICR-1290. |

- Configure named pools independently, including pools using the same GPU model.
- Generate shared components once and reject known configuration conflicts
  between pools; generation alone cannot establish runtime compatibility.
- Give each pool stable driver resources, explicit node selection, tolerations
  and any required auxiliary configuration.
- Preserve legacy single-pool generation and avoid changing another pool’s
  generated configuration when a pool is edited, reordered or removed.
- Support one pool through the new path as well, so it can eventually become
  the default for new clusters without requiring a second configuration model.
- Reject invalid names, selection, types and references before deployment.
- Keep pool definitions and their effective settings in the recipe input and
  saved recipe, rather than requiring a separate bundle-time source of truth.
- Preserve supplied hardware-specific settings and pool selection in every
  affected component. Driver configuration alone is insufficient.

The initial generation fixtures describe fresh pools with whole GPUs, one GPU
model per node and GPU Operator-managed drivers. Workloads explicitly select a
GPU type or pool:
job templates must carry GPU resource requests and worker selectors or affinity
separately from driver-policy selection. Selecting and targeting intent-specific
services requires the generator to preserve and apply supplied intent settings.
Developing the corresponding production recipes is outside this ADR.

This change does not add pool-aware snapshot collection, runtime validators,
CTRF fields, evidence signing/redaction or verifier behavior. Simulation,
deployment and physical-GPU qualification are follow-on work in the broader
multi-pool effort, not acceptance criteria for this generation change. An
interim runtime-validation guard is required as part of this change: detect pool
configuration in the recipe and return an explicit unsupported/not-validated
error with a nonzero exit status. Do not produce a successful validation claim
or pass attestation. Legacy single-pool validation remains unchanged; static
configuration checks and bundle generation remain available.

Mixed preinstalled/operator-managed ownership, existing-cluster migration,
dynamic scheduling, MIG/sharing and deployment lifecycle guarantees are separate
work. This change must preserve existing generation behavior and fix regressions
it introduces.

## Proposed Decision

Provide a named-pool configuration path alongside the existing scalar path.
Keep one owner for each shared component and generate pool-selected resources
where the component supports them. The current experiment uses the existing
matcher, structured overrides and native manifests; GPU Operator receives one
non-default driver policy per pool, with networking and node-module settings
generated separately from the same input.

The contract below is proposed; complete component mappings and composition
boundaries remain design work. The example demonstrates generation mechanics;
it does not require one blanket recipe or a catalog of qualified hardware
combinations. A narrow deployment experiment
can inform those choices without making production recipe development or
end-to-end qualification prerequisites for agreeing on the generator's scope.

### User workflow

1. Describe the pools in one `pools.yaml` input file, including identity, hardware,
   selection and required software settings. Shared defaults come from the
   NVKE catalog; each pool records its hardware and workload intent.
2. Generate a recipe that retains those inputs and effective settings, then
   generate the bundle from that recipe.
3. Review the generated shared and pool-specific configuration. Deployment
   and runtime qualification follow through the broader NVKE workflow.

Existing single-GPU deployments keep their current workflow. Users opting into
pool configuration do not maintain a separate catalog or edit GPU Operator’s
shared chart values to configure each driver.

Add a small recipe-input extension to the AICR binary, provisionally named
`--pool-config`:

```bash
aicr recipe --service nvke --pool-config pools.yaml --output recipe.yaml
aicr bundle --recipe recipe.yaml --deployer helm --output ./bundle
```

The new input handling reads and checks the file once, supplies its settings to
the consuming components, and saves those settings in the generated recipe's
existing component overrides. Bundling then uses that recipe without rereading
the pool file or repeating component-specific `--set-file` flags. Reuse the
existing structured values, merge and serialization paths; no new matcher or
composition engine is needed just to carry this input. Keep input preparation
in the shared library so CLI and SDK/API paths can use the same behavior.

This is a proposed, bounded binary change, not a flag available today. The core
contract below still needs review and complete component mappings. The
catalog-based experiment below verifies that the existing overrides can carry
and persist the values; it is not the intended cluster-author workflow.
The small-change claim applies to file loading and routing, not to completing
all per-component support, conflict checks or lifecycle integration.

### Pool selection, defaults and ownership

- A pool has a stable name and explicit node selection. Initially, require a
  common membership label with a different value per pool, making selections
  disjoint. Reject empty or ambiguous definitions before generating output.
- Apply common defaults independently to each pool, with explicit pool settings
  taking precedence on supported pool-specific fields. Conflicting requests for
  shared settings are errors, not a reason to silently pick one pool's value.
- The saved recipe is the source of generated settings and resource identities.
  AICR emits shared GPU Operator/NFD configuration once and separate pool
  resources. NVKE's selected deployment executor applies those artifacts; this
  ADR does not add another installer or choose a controller integration.
- Pool driver policies are non-default. A GPU node matching no configured pool
  receives no pool-specific driver policy from this bundle; there is no implicit
  catch-all. Generation cannot discover actual unmatched nodes. Live inventory
  coverage and reconciliation are separate NVKE/validation work.
- Auxiliary objects belong to one pool and must not bypass component input
  checks. ConfigMap references and identities use explicit namespaces; a missing
  namespace must not hide a collision in the release namespace.

### Proposed pool input contract

The following is a proposed contract for `--pool-config`, not the schema
accepted by the catalog experiment. Keep cluster-level service selection on the
recipe request (`--service nvke`); hardware and workload choices belong to each
pool. Reuse AICR's existing criteria names and component names.

| Field | Required/default | Meaning and consumer |
|---|---|---|
| `poolLabelKey` | Required. | Common membership label; each pool's selector must give it a distinct value. All pool-targeted resources use that selection. |
| `shared` | Optional map keyed by catalog component name; catalog defaults otherwise. | Supported shared settings, such as GPU Operator toolkit settings or Network Operator Multus settings. Each field needs a defined mapping and type check; conflicting pool requests are errors. |
| `pools` | Nonempty list. | One or more independently configured pools; list order has no meaning. |
| `pools[].name` | Required, unique DNS label. | Stable identity for generated driver, tuning and network resources; GPU model is not identity. |
| `pools[].criteria` | Concrete `accelerator` and `os`, explicit `intent`; optional `platform` and `nodes` use existing criteria semantics. | Requested hardware/software context for catalog mappings, component selection and image targets. Retain supplied choices in the recipe; reject requests the mappings cannot express. |
| `pools[].nodeSelector` | Required string map containing `poolLabelKey`. | Membership/placement for driver policies, tuning, network policies and supported workload templates. Additional labels narrow selection. |
| `pools[].tolerations` | Optional; mapped catalog defaults otherwise. An explicit empty list stays empty. | Placement for the pool's driver and supported tuning/workload resources. Shared controller placement stays separate. |
| `pools[].driver` | Explicit string `version`; other supported fields use independent catalog defaults. | Public `NVIDIADriver.spec` settings. AICR owns `default: false` and `nodeSelector`; callers cannot override them here. |
| `pools[].rdma` | Optional; no pool-specific RDMA resources when absent. | Supported fabric settings. The experiment accepts `rdma.rails[]` entries with `name`, `rootDevices`, `subnet` and `gateway`; optional rail fields are `numVfs`, `mtu` and `perNodeBlockSize`. `rdma.networkNamespace` selects the attachment namespace. Other network modes require an explicit mapping, not inference from GPU model. |
| `pools[].components` | Optional map keyed by catalog component name; only supported pool-specific fields. | Additional tuning, health, DRA or workload settings with defined mappings and type checks. Do not override shared release settings, generated identity/placement, or fields owned by `driver`/`rdma`. |
| `pools[].objects` | Optional pool-owned auxiliary ConfigMaps. | Supply referenced driver kernel/configuration data with explicit names and namespaces. This is not a general escape hatch for unsupported component settings. |

For example, the proposed input for two pools can identify hardware and intent
without encoding either in their names:

```yaml
poolLabelKey: example.com/gpu-pool
pools:
  - name: training-a
    criteria: {accelerator: gb200, os: ubuntu, intent: training}
    nodeSelector: {example.com/gpu-pool: training-a}
    driver: {version: "580.173.02"}
  - name: training-b
    criteria: {accelerator: gb300, os: ubuntu, intent: training}
    nodeSelector: {example.com/gpu-pool: training-b}
    driver: {version: "595.91.07"}
```

This illustrates the core fields, not a complete hardware configuration; the
fabric and kernel settings in the generation example remain necessary. NVKE
supplies pool identity, expected hardware and requested intent. AICR applies
explicit catalog mappings and checks supplied settings; it does not provision
nodes, install their OS or treat criteria as proof of compatibility.

Apply defaults to each pool separately, then its explicit values. Nested pool
objects/lists replace their default counterparts; do not inherit values from
another pool. Retain explicit false/empty values, require complete structured
manager/upgrade overrides where the template requires them, and reject unknown
or unsupported fields. A pool-level toleration list and `driver.tolerations`
must agree if both are supplied. Conflicting scalar hardware/intent/placement
CLI options are errors in pool mode, rather than hidden defaults for one pool.
Neither component map accepts arbitrary Helm values: reject fields without a
supported mapping, including an unknown component or misplaced shared setting.

The experiment already consumes identity, selectors, driver settings, auxiliary
objects and IB rails. It rejects `criteria`, pool-level `tolerations` and
`components`, and has no `shared` input section. Some network/module settings remain hard-coded or
component-wide. In the experiment, omitted rail values default to 16 VFs, MTU
4000 and an IPAM block size of 10; the network namespace defaults to `default`.
These are this catalog's values, not defaults for every fabric. Implementing
the missing mappings, preserving hardware-leaf settings and selecting/targeting
intent components are still required generation work. Preparation must also
derive component presence from the requested capabilities. For example, omit
this experiment's IB-only resources when no pool requests them, without
disabling a separately requested network stack.
Criteria in the input do not by themselves select and compose a recipe per pool;
that remains a separate alternative below. All requested fields must either be
consumed and saved or rejected, never silently dropped.

### Generation example: drivers and networking

An existing single-GPU deployment selects a hardware-specific recipe:

```bash
aicr recipe --service nvke --accelerator gb200 --os ubuntu --intent training --output recipe.yaml
aicr bundle --recipe recipe.yaml --deployer helm --output ./single-gpu-bundle
```

The experiment in [#4246](https://github.com/NVIDIA/aicr/pull/4246) supplies an
explicit opt-in catalog and one `pools.yaml` file used by the GPU Operator,
Network Operator, RDMA module and SR-IOV/IPAM templates. This excerpt shows the
networking input; the
[complete fixture](https://github.com/marklee77/aicr/blob/feat/nvke-multi-pool-catalog/examples/nvke-multi-pool/pools.yaml)
also contains the GB200 kernel ConfigMap and all four IB rails:

```yaml
poolLabelKey: example.com/gpu-pool
pools:
  - name: aicr-gb200
    nodeSelector:
      example.com/gpu-pool: gb200
    driver:
      version: "580.173.02"
    rdma:
      rails:
        - name: rail-0
          rootDevices: ["0000:03:00.0"]
          subnet: 10.255.0.0/22
          gateway: 10.255.0.1
          numVfs: 16
  - name: aicr-gb300
    nodeSelector:
      example.com/gpu-pool: gb300
    driver:
      version: "595.91.07"
```

The complete fixture generates:

| Output | Pool configuration applied |
|---|---|
| Two `NVIDIADriver` policies and one kernel ConfigMap | Independent driver versions, node selectors and GB200 kernel settings. |
| One shared `NicClusterPolicy` | Node-affinity terms select only pools declaring RDMA rails. Shared inbox-driver, Multus and nvIPAM settings remain common. |
| One `NodeWright` resource | Loads RDMA modules only on the selected GB200 pool. |
| Four each of `SriovNetworkNodePolicy`, `IPPool` and `SriovIBNetwork` | Per-rail PCI devices, VF counts, MTU, addressing, node selection and attachment/resource names. |

The [experiment's README](https://github.com/marklee77/aicr/blob/feat/nvke-multi-pool-catalog/examples/nvke-multi-pool/README.md)
contains runnable commands for a candidate binary with its embedded templates.
That temporary workflow uses `--data` and component-specific `--set-file`
arguments. It does not provide the proposed `--pool-config` flag, choose
production intent recipes or persist those bundle-time inputs automatically.
The fixture values and catalog are generation examples, not qualified recipes;
ordinary scalar requests without that catalog retain their current behavior.

### Required AICR changes

Reuse existing structured values, merge helpers, manifest rendering and
serialization for the input extension. The generation work must address the
areas below; any further resolution/composition changes depend on the agreed
pool-to-component mappings.

| Area / code | Existing support and gap | Required change |
|---|---|---|
| Catalog templates/defaults: `recipes/overlays/`, `recipes/components/` | Driver manifests already exist, but hardware-specific leaves supply one GPU configuration. | Add pool-capable generation templates and common defaults, including non-default driver policies (`spec.default: false`) and the fabric/node-software settings below. Generate shared components once. Production hardware/intent recipes are separate deliverables. |
| Recipe input: [CLI](../../pkg/cli/recipe.go), [configuration](../../pkg/config/config.go), [shared client](../../pkg/client/v1/) | Structured component overrides already survive recipe serialization; no single recipe-time pool-file input exists. | Add the small `--pool-config` input path and shared preparation needed to read/check one file and populate the selected components' overrides. Preserve the existing path when the option is absent. |
| Bundle preparation: [bundler](../../pkg/bundler/bundler.go), [component helpers](../../pkg/component/overrides.go) | Structured overrides and deep merging already work; no integrated preparation/validation of a pool list exists. | Merge defaults independently into each pool. Apply existing input checks to pool entries; add cross-pool name/resource uniqueness, distinct values of one membership label, and auxiliary-reference ownership checks. For pool input, configure operator-managed driver-CR mode without an automatic default policy. |
| Saved configuration: [recipe](../../pkg/recipe/metadata.go) and bundler | Bundle-time values do not automatically become persistent recipe configuration. | Make the recipe input the source of pool definitions and retain effective defaults and ownership settings in the saved recipe. Rebundling must reproduce the configuration without an unsaved pool file. Preserve caller-owned inputs. |
| Component configuration and placement: catalog and [component helpers](../../pkg/component/overrides.go) | Accelerated selectors and tolerations serve several components, not just drivers. The experimental shared recipe omits hardware-specific leaf settings. | Preserve supplied hardware/OS/kernel/fabric settings and component choices, and generate their selectors/tolerations without duplicating shared controllers. Provide the mechanism to apply intent configuration; authoring production intent recipes is separate work. |
| Images: [mirror](../../pkg/mirror/driver.go), [BOM](../../pkg/bom/) | BOM extraction already recognizes driver resources; mirror target derivation is scalar and lacks typed bundle inputs. | Enumerate each pool’s driver/sidecar images with its OS/architecture target and saved effective settings; support those inputs in mirroring. |
| Interim runtime guard: [CLI](../../pkg/cli/validate.go), [shared client](../../pkg/client/v1/aicr.go), [validator](../../pkg/validator/validator.go) | Existing scalar checks can pass without establishing support for all pools. | Reject unsupported pool configuration before snapshot capture, cluster side effects or success output. Enforce the same restriction at shared validation entry points so other callers cannot bypass it. |

Configuration preparation belongs in the shared recipe/bundler libraries used
by the CLI, SDK and API. CI checks generation behavior and the interim rejection
path. This proposal does not extend snapshot capture or execute pool-aware
runtime checks.

### Configuration generation for affected software

Use existing single-pool output as a reference for checking that generation
preserves supplied settings. This is a configuration comparison, not a hardware
qualification matrix. The affected software includes:

| Component | Required generation behavior; not all implemented by #4246 |
|---|---|
| GPU Operator | Named driver policies, module settings and selectors. Represent toolkit, device-plugin and exporter settings as shared values and reject conflicting pool requests for them. |
| Network Operator | Shared networking infrastructure with targeted NIC policies, SR-IOV configuration and IPAM/network attachments. The pinned 26.10 CRD also exposes node-selected `NicNodePolicy` driver/device-plugin settings; the experiment uses inbox drivers and does not exercise that API. |
| NodeWright | Preserve supplied package inputs, interruption settings and pool selectors in named module/tuning resources. Its existing `nodeSelectors` support pool targeting. |
| Node Feature Discovery | Combine supplied discovery rules and topology settings in the shared configuration without dropping a pool's requirements. Capability labels do not replace pool identity. |
| NVSentinel | Preserve supplied monitors, selectors and device-count grouping where the chart supports them. Reject unsupported per-group differences rather than imply that one shared set of thresholds represents both. |
| NVIDIA DRA driver | Preserve supplied driver-root/IMEX settings and ComputeDomain participant selection. Reject conflicting shared settings; live driver/plugin compatibility is separate qualification work. |

The current network experiment is narrower than arbitrary mixed networking:

- It renders different pool selectors, PCI devices and rail addresses under one
  shared inbox-driver/IB stack. There is no pool-specific OFED driver in this case.
- It does not establish IB/RoCE/EFA coexistence, independently versioned NIC
  stacks, or correct live advertisement of Mellanox devices. Those require
  component capability review and separate recipe/integration testing.
- For a required setting the chart/CRD cannot express independently, AICR must
  report a conflict or unsupported configuration rather than silently emit a
  cluster-wide substitute. Record a missing upstream capability as a separate
  dependency; extending that chart or controller is not part of this ADR.

The GB200/GB300 generation comparison preserves the GB200 fabric resources while
restricting them to its fabric group. A separate same-model example keeps two
driver policies with separately specified upgrade settings. Both use the existing catalog
and manifest machinery without runtime Go changes. Generation should remain catalog
driven where possible; the preparation, saved-input and image-tooling gaps above
still need implementation assessment.

Generation must preserve supplied settings for optional workload platforms;
production recipes for those platforms are separate work. For example,
Kubeflow runtimes contain GPU counts and fabric settings; Slurm nodesets contain
typed GPU resources; Kueue and Topograph describe resource admission and topology.
The example uses CLI recipe/bundle generation. Reconciliation and rollout changes
in the [AICR operator](027-aicr-operator.md), or another deployment controller,
belong to separate integration work. Such support is required by the broader
NVKE effort if that is its selected deployment path; it is not optional merely
because it is outside this ADR. Generator version compatibility remains in
scope: the prototype renders on AICR 1.4.0 but fails on 1.2.0 (missing `fail`).

## Consequences

- Generated resource identity and configuration isolation do not guarantee
  upgrade isolation. Pool edits must avoid unrelated output changes; proving
  that applying an upgrade does not restart or repave other pools belongs to
  deployment/lifecycle qualification, including shared-controller effects.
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
- **Artifacts:** preserve existing legacy input forms and artifact kinds, and
  follow [ADR-022](022-artifact-maturity-and-deprecation.md) for saved recipe
  changes. Use a pool-bearing `RecipeResult` schema version accepted only by
  readers supporting the new pool semantics and guard. Stamping the producer
  version or adding an override key is not enough: older binaries may ignore
  those fields. Test rejection by unsupported readers and preserve the legacy
  version when no pool input is supplied.
  Legacy snapshot, result and evidence formats remain unchanged; this ADR adds
  no pool-scoped result schema.
- **Generation acceptance:** compare mixed output with each selected single-pool
  configuration. Cover legacy outputs for seven deployers, scalar/typed
  overrides, independent defaults, invalid inputs, save/reload, resource
  ownership, selectors/tolerations and image targets. Check reordering, edits
  and removal without unintended changes to other pools or shared resources.
  Render affected charts, check available schemas and verify references and
  known constraints. Include same-model pools and intent-specific components
  where supported. Shared sizing follows [ADR-030](030-node-count-sizing.md).
- **Recipe-time pool input:** verify missing/malformed files and conflicting
  settings are rejected, all consuming components receive the intended values,
  and the saved recipe can be bundled without the original input file. Compare
  output with equivalent explicit component overrides and retain legacy behavior
  when no pool file is supplied.
- **Interim validation guard:** the agreed pool configuration must survive
  recipe save/reload and trigger rejection at CLI and shared runtime-validation
  entry points, before cluster access. Phase selection, skipped checks and
  `--no-cluster` must not turn that rejection into a pass. Check that no success
  report or pass attestation is emitted and that ordinary legacy validation is
  unchanged. Detect declared pool configuration, not GPU names or a node-count
  heuristic. Remove this restriction only when the follow-on support is
  implemented and qualified. The guard detects declared pool configuration; it
  does not discover mixed hardware from an ordinary legacy recipe.

### Follow-on runtime qualification

Tracked in [AICR-1290](https://linear.app/nvidia/issue/AICR-1290), under the
[multi-pool tracking issue](https://linear.app/nvidia/issue/AICR-634).
The proposed first deployment experiment can use existing hardware-specific
recipes, invoking `aicr validate --recipe <hardware-recipe> --node-selector <pool-label>=<pool>`
separately for each of two fresh pools, then breaking one pool's driver to test
failure isolation. This is a proposal for the separate POC effort, not a test
run or proof that the current validators are fully isolated.

The broader multi-pool effort must test deployment/readiness, actual driver and
workload placement, pool isolation, updates and recovery in simulation and on
physical GPUs. It must also define pool-aware observations, validator workers
(including [NCCL](https://github.com/NVIDIA/aicr/issues/4063)), result coverage
and signed evidence. A passing check on one pool cannot establish support for
another. These remain necessary for claiming working multi-pool clusters;
they do not gate acceptance of this configuration-generation design.

Generation checks do not qualify a configuration for deployment. Existing
constraints and known incompatibilities still apply.

### Completed local generation checks

The experiments establish generation behavior, not a supported deployment.
Earlier native-manifest tests used released AICR 1.4.0 and source
[`0e1cdf1`](https://github.com/NVIDIA/aicr/tree/0e1cdf152be892d3a1f1aa546bded7d209f13b0e).
The newer catalog experiment in [#4246](https://github.com/NVIDIA/aicr/pull/4246)
builds on
[`500cec4`](https://github.com/NVIDIA/aicr/tree/500cec4553fb4f93eca37aadc4e595db726f0a1d)
and embeds the additional templates. Its Go tests are separate from this
Markdown-only ADR PR.

| Check | Result and limit |
|---|---|
| Driver and fabric output | Mixed output matches both single-pool driver references and 14 fabric/module specifications after intended identity/targeting changes. Shared GPU Operator settings match. |
| Pool isolation | Reorder/removal, driver edits and same-model pools with two explicit driver versions generate independently. The two-RDMA-pool case produces two NodeWright resources and eight rail policies/IPAM pools/attachments under one shared NIC policy. This does not prove restart or host-state isolation. |
| Input checks | Focused tests cover selected invalid inputs, composed rail collisions, ConfigMap namespace/ownership and injected driver-manager settings. Complete pool-schema and cross-component validation remain implementation work. |
| Existing deployment formats | Earlier driver-only experiments produced matching post-manifest resources for all seven formats, including Flux wrapper rendering. No deployment controller applied them. |
| Schema checks | Driver policies passed pinned GPU Operator schemas. Twelve current custom resources passed available pinned-chart schemas; four IPPool schemas were unavailable in those artifacts. Schema checks do not emulate admission/CEL or reconciliation. |
| Recipe persistence | A local catalog fixture supplied the shared pool map once through YAML aliases. Generation saved its component overrides, and bundling the saved recipe without the original catalog/flags produced identical component values. This tests existing storage, not the proposed single-file CLI or the full pool model. |
| Chart coupling and images | Native manifests avoid the upstream chart's private driver-template name; BOM extraction finds both driver versions. Per-pool image-target/mirroring support remains a tooling gap, and an image reference does not prove image availability or compatibility. |
| Runtime validation | #4246 rejects declared pool mode at CLI and shared validation entry points before snapshot capture or validator execution. Save/reload, earlier experimental manifests, offline/phase/skip combinations and no-output behavior are tested. The opt-in overlay still suppresses the obsolete scalar RDMA assertion; no pool-health pass is claimed. Pool-aware checks and version gating of unsupported readers remain work. |

No cluster was accessed, no Mokka integration was qualified and no GPU workload
ran. The experiment does not establish mixed-network coexistence, live NIC
advertisement, controller behavior, migration or upgrade safety. Those results
remain with the broader recipe/integration and qualification effort.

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
CLI, SDK, API, bundler and artifact-reader/guard changes under
[ADR-022](022-artifact-maturity-and-deprecation.md) and
[ADR-018](018-class-partitioned-bundles.md). Retain it for independently selected
fabric, NodeWright or workload stacks if component configuration proves insufficient.

Maintainer review is requested on the configuration model, resource ownership
and required generation changes. Production recipe priorities, migration plans
and qualification resources are decisions for the broader NVKE effort.

Created with AI assistance
