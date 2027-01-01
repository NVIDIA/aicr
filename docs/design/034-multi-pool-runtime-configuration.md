# ADR-034: Generate configuration for multiple GPU pools

## Status

**Proposed** — 2026-12-01. Related to
[#2516](https://github.com/NVIDIA/aicr/issues/2516).

## Introduction

NVKE needs to support clusters containing multiple GPU node pools, each with
its own hardware and software configuration. For example, one cluster may
contain GB200 and GB300 pools, or separate pools of the same GPU model with
different drivers or tuning. AICR currently accepts one set of recipe-selection
criteria; this proposal allows criteria to be specified for each pool and uses
them to generate the required shared and pool-specific configuration.

This ADR extends the existing `AICRConfig` with per-pool inputs under
`spec.recipe.pools`. AICR uses them to generate Helm values and Kubernetes
resources, including networking, using component-specific catalog mappings to
produce shared and pool-targeted configuration.
Deployment and qualification belong to the
[broader multi-GPU roadmap](https://docs.google.com/document/d/1r87bL6gmDFSfDdMij_bAB7dsczzzbU0DAhpkXYkAXdc/edit).

Intent may be one of a pool's selection criteria. This ADR does not define
cluster-wide intent or establish support for combining workload platforms.

## Background and Existing Support

The proposal builds on existing [`AICRConfig`](../user/cli-config.md),
[catalog selection](../contributor/recipe.md),
[structured overrides](../user/bundling.md#override-values) and
[native manifests](../user/component-catalog.md#opt-in-nvidiadriver-cr-ownership).

For example, GPU Operator supports multiple
[selector-scoped NVIDIADriver resources](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/26.7/nvidia-driver-configuration.html).
Driver settings vary per resource; toolkit, device-plugin and exporter versions
remain shared through the ClusterPolicy.

## Requirements and Scope

This ADR covers per-pool inputs and generation of configuration for upstream
Helm charts and associated Kubernetes resources. Agreement on the interface and
implementation of generation do not depend on completing deployment integration
or runtime qualification; those follow-on activities consume generated artifacts.

### Goals

AICR should:

- Allow cluster operators to specify criteria independently for each node pool,
  with pool identity independent of GPU model and list order, and use those
  criteria to select configuration from the AICR catalog.
- Generate Helm values and Kubernetes resources from those selections that
  apply each pool's configuration to the intended nodes and avoid duplicate
  ownership of resources that must be shared.
- Generate deterministic, predictable configuration: the same inputs and catalog
  version should produce the same output, regardless of pool list order. Editing
  or removing a pool should preserve unrelated pools' generated resources,
  except where shared configuration must change.
- Preserve existing behavior when no pool input is supplied, while supporting a
  single pool through the new interface without implicitly migrating existing
  clusters.
- Report invalid, conflicting or unsupported configuration clearly, rather than
  silently discarding a pool setting or substituting a cluster-wide value.

### Non-goals

- Implement upstream chart or controller changes needed to make particular
  pool combinations work.
- Demonstrate successful deployment, GPU operation, networking or workload
  execution on real clusters, or qualify recipe combinations, upgrades and
  recovery.
- Author production hardware/intent recipes, select customer/provider settings,
  or establish hardware/software compatibility matrices.
- Provision nodes or their operating systems, or integrate a deployment
  controller.
- Support mixed preinstalled/operator-managed drivers, existing-cluster
  migration, dynamic scheduling or MIG/sharing.
- Implement pool-aware snapshots, runtime checks, result formats or signed
  evidence; these belong to [AICR-1290](https://linear.app/nvidia/issue/AICR-1290).

Until pool-aware runtime checks are supported, `aicr validate` and shared
runtime-validation entry points must reject recipes containing pool
configuration with a nonzero exit status and no pass report or attestation.
This interim guard is in scope; configuration checks and recipe/bundle
generation remain available.

## Proposed Decision

Add named pools under `spec.recipe.pools` in the existing `AICRConfig`, supplied
through `aicr recipe --config`. AICR selects catalog configuration for each
pool, combines the results into one recipe, and generates the corresponding
shared and pool-targeted resources. Hardware-specific driver, kernel,
fabric and tuning defaults come from the catalog; the input supplies pool
identity, placement, site-specific settings and supported overrides.

This decision defines the pool-input and configuration-generation contract.
Component-specific catalog mappings determine which resources are shared or
pool-specific, within upstream API constraints. Review those mappings with the
implementation and qualify runtime compatibility through the broader roadmap;
accepting this ADR does not qualify a particular deployment arrangement.

Resolve global criteria using AICR's existing configuration/CLI precedence,
then apply each pool's explicit criteria over those defaults. Reuse existing
catalog selection and overlay resolution independently for each pool, with
service kept at request level. Retain each pool's effective settings and
constraints under its identity. Catalog mappings distinguish pool-specific
resources from shared components and translate their configuration into chart
values and Kubernetes resources.

Pool-specific differences remain separate. Include each shared component once:
reuse identical settings, combine explicitly supported additive configuration,
and reject incompatible versions, settings or dependencies. Pool order never
determines which settings win. This requires new composition code alongside
per-pool resolution; it does not replace the existing matcher or redefine OS
selection.

For example, the GB200 and GB300 selections can supply different
`gpu-operator` driver versions: map those to separate `NVIDIADriver.spec.version`
values. Different versions of the shared operator chart are a conflict, not a
reason to overwrite one pool's selection. Catalog mappings must declare the
pool-specific fields and supported shared aggregation; fields without a defined
mapping cannot be silently merged.

Intent selects node software and fabric configuration per pool. If the
criteria also select training/Kubeflow and inference/Dynamo platforms, generation
requests both catalog-defined stacks, with each shared controller included once.
It proceeds only where the mappings can reconcile their configuration. For
example, conflicting KAI scheduler arguments must produce an error naming the
pools and shared field; generation must not select one pool's value. This does
not establish runtime platform coexistence or assign workloads to pools.
Changes needed for coexistence remain a separate effort.

### Pool selection, defaults and ownership

- Require stable pool names and a common membership label with a distinct value
  per pool, making selectors disjoint. Additional selector labels narrow
  placement; empty or ambiguous definitions are errors. NVKE provisioning must
  apply the pool membership label at node creation and preserve the same pool
  identity on replacement nodes. AICR consumes these labels; it does not assign
  or repair them.
- NVKE's deployment executor applies generated artifacts; AICR generation does
  not choose or add another installer.
- In the GPU Operator example, generate non-default `NVIDIADriver` resources and
  disable the chart-created default resource. A GPU node matching no pool
  receives no driver resource from this bundle. Live inventory coverage is
  separate validation work.
- Pool-owned ConfigMaps have explicit ownership. Their names and namespaces
  must match the consuming component's references; driver ConfigMaps must be
  in the GPU Operator namespace.

### Proposed pool input contract

Service remains global (`spec.recipe.criteria.service` or `--service`).

The proposed interface uses named pools, inherited criteria, explicit membership
and shared-component handling. The `shared`, `driver`, `rdma`, `components` and
`objects` layouts below are illustrative, pending generation checks and component review;
this ADR does not freeze their chart-specific field layout.

The following fields are under `spec.recipe`. Without `pools`, existing behavior
is unchanged; an explicitly empty pool list is an error.

| Field | Requirement and meaning |
|---|---|
| `poolLabelKey` | Required in pool mode. Common membership label. Each pool's selector gives it a distinct value. |
| `shared` | Optional map keyed by catalog component name. Supported shared settings, such as toolkit or Multus settings, otherwise use catalog defaults. |
| `pools` | Optional extension containing a nonempty list of independently configured pools; order has no meaning. |
| `pools[].name` | Required, unique DNS label. Stable identity for generated driver, tuning and network resources. |
| `pools[].criteria` | Optional overrides of request-level `accelerator`, `os`, `intent` and `platform`. Omitted fields inherit global criteria; fields still unspecified use existing AICR matching behavior. Effective criteria select each pool’s catalog configuration. Platform selections participate in shared-component conflict checks. |
| `pools[].nodeSelector` | Required string map containing `poolLabelKey`. Placement for driver resources, tuning, network policies and supported workload templates. |
| `pools[].tolerations` | Optional; use mapped catalog defaults when absent and preserve an explicit empty list. Shared controller placement remains separate. |
| `pools[].driver` | Optional supported overrides of catalog-derived driver settings; the effective configuration must include a driver version. AICR owns `default: false` and `nodeSelector`. |
| `pools[].rdma` | Cluster-specific fabric inputs and supported overrides of catalog-derived fabric settings. Omission does not disable a catalog-selected fabric; missing required site inputs are errors. IB rails use `name`, `rootDevices`, `subnet` and `gateway`, with optional `numVfs`, `mtu` and `perNodeBlockSize`. `networkNamespace` selects the attachment namespace. Other fabric modes need explicit mappings. |
| `pools[].components` | Optional map keyed by catalog component name for additional pool-specific tuning, health, DRA or workload settings. Only fields with defined mappings and type checks are accepted. |
| `pools[].objects` | Optional additional pool-owned ConfigMaps with explicit names and namespaces. Reusable kernel/configuration data comes from the selected catalog configuration. |

The initial generation examples assume fresh pools, whole GPUs, one GPU model
per node and GPU Operator-managed drivers.

For example, pool identity need not encode the GPU model. This proposed input
illustrates two catalog selections and site inputs for one IB rail; it is a
fragment, not a complete deployment configuration:

```yaml
kind: AICRConfig
apiVersion: aicr.run/v1beta1
metadata:
  name: mixed-gpu
spec:
  recipe:
    criteria:
      service: nvke
      accelerator: gb200
      os: ubuntu
      intent: training
    poolLabelKey: example.com/gpu-pool
    pools:
      - name: training-a
        nodeSelector: {example.com/gpu-pool: training-a}
        rdma:
          rails:
            - name: rail-0
              rootDevices: ["0000:03:00.0"]
              subnet: 10.255.0.0/22
              gateway: 10.255.0.1
              numVfs: 16
      - name: training-b
        criteria: {accelerator: gb300}
        nodeSelector: {example.com/gpu-pool: training-b}
```

The candidate binary in draft #4246 supports this example. Save it as
`aicr-config.yaml` and use the existing command:

```bash
aicr recipe --config aicr-config.yaml --output recipe.yaml
```

The saved recipe retains pool definitions and effective settings, so bundling
does not require the original configuration file.

Pool `training-a` inherits the global criteria; `training-b` overrides only
the accelerator. Complete the site-specific devices and addressing required by
the selected catalog configurations.

Expected output for the example, once required site inputs are complete:

| Configuration | Expected generated result |
|---|---|
| GB200 training pool | Catalog-derived driver, kernel and fabric settings, with pool-targeted resources and supplied site-specific network inputs. |
| GB300 training pool | Its own catalog-derived driver and software settings, with independently targeted resources. |
| Shared components | One installation configuration for each component shared in this example, with supported aggregation and conflict checks. |
| OS/kernel constraints | Retained against their respective pools, rather than flattened into one cluster-wide requirement. Executing pool-aware checks remains follow-on work. |
| Workload placement | Explicitly supplied by workload authors; no automatic pool assignment. |

Input processing follows these rules:

- Apply supported component overrides using existing
  [AICR structured override semantics](../user/bundling.md#override-values).
- Keep pool identity and membership selectors explicit, separate from shared
  controller placement. No pool inherits another pool's settings.
- Require pool-level `tolerations` and `driver.tolerations` to agree when both
  are supplied.
- Give every accepted field a defined mapping and type check. Neither component
  map accepts arbitrary Helm values; pool settings cannot override shared
  release settings, generated identity/placement, or fields owned by `driver`
  and `rdma`.
- Apply override precedence within each pool; do not use it to reconcile
  differences between pools. If their supplied or catalog-derived configuration
  requests incompatible values for a shared field, reject the request. These
  are configuration/API checks, not hardware compatibility qualification.
  Unknown or misplaced fields are errors, not silently promoted to shared
  settings.

### Generation evidence

[Draft implementation #4246](https://github.com/NVIDIA/aicr/pull/4246) demonstrates
per-pool criteria, catalog resolution, saved effective settings and shared
conflict checks for the NVKE GB200/GB300 example. Its
[README](https://github.com/marklee77/aicr/blob/3ecf959ce666d24987ef7fcfd6fb5629524099bf/examples/nvke-multi-pool/README.md)
and [generated resources](https://github.com/marklee77/aicr/tree/3ecf959ce666d24987ef7fcfd6fb5629524099bf/examples/nvke-multi-pool/generated)
provide reproducible commands, reviewable output and generation checks. The
[review evidence table](https://github.com/marklee77/aicr/blob/3ecf959ce666d24987ef7fcfd6fb5629524099bf/examples/nvke-multi-pool/README.md#generation-evidence-for-design-review)
maps reviewer concerns to tests, recorded results and remaining limitations.
Other illustrative input fields and complete component mappings remain proposed;
this evidence does not qualify runtime sharing or change this ADR's status.

Before merging the generation implementation, compare each pool's effective
settings and generated resources with normal single-pool catalog outputs.
Cover independent driver versions, kernel references and constraints, shared
component conflicts, and reorder/edit independence. Record unsupported mappings
explicitly. These checks assess configuration generation without requiring a
cluster deployment.

### Required AICR changes

Reuse existing component overrides, manifest rendering and recipe serialization.
Per-pool catalog resolution, composition and field mappings must cover the
following areas:

| Area / code | Required change |
|---|---|
| Catalog: `recipes/overlays/`, `recipes/components/` | Add pool-capable templates/defaults for driver, network and node-software resources. Generate shared components once; include components according to requested capabilities. |
| Recipe input: [CLI](../../pkg/cli/recipe.go), [configuration](../../pkg/config/config.go), [shared client](../../pkg/client/v1/) | Extend `AICRConfig` and its existing loader/validation with pool fields, then invoke shared per-pool resolution/composition. Retain inputs and effective settings in the recipe; do not add a separate pool-file loader. |
| Resolution and composition: [recipe engine](../../pkg/recipe/), [shared client](../../pkg/client/v1/) | Derive each pool’s criteria from global defaults and explicit pool overrides, then select catalog configuration with existing resolution. Preserve pool-specific settings, constraints and dependencies; combine shared components once and reject conflicts. |
| Preparation: [bundler](../../pkg/bundler/bundler.go), [component helpers](../../pkg/component/overrides.go) | Reuse existing structured component override merging. Check names/resource identities, selectors, types, auxiliary-reference ownership and known API constraints. For the GPU Operator example, configure driver-CR mode without a default resource. |
| Saved configuration: [recipe](../../pkg/recipe/metadata.go) and bundler | Preserve caller-owned inputs and effective settings. Rebundling must reproduce configuration without the original configuration file; enforce the reader compatibility requirements below. |
| Placement: catalog and [component helpers](../../pkg/component/overrides.go) | Extend generation beyond the cluster-wide `acceleratedNodeSelector` and tolerations. Retain supplied or resolved hardware/software settings and target the appropriate pool without duplicating shared controllers. |
| Images: [mirror](../../pkg/mirror/driver.go), [BOM](../../pkg/bom/) | Retain each pool's effective OS/architecture targets, enumerate its driver/sidecar images and support those inputs in mirroring. Current target derivation is cluster-wide. |
| Runtime guard: [CLI](../../pkg/cli/validate.go), [shared client](../../pkg/client/v1/aicr.go), [validator](../../pkg/validator/validator.go) | Detect the agreed saved pool representation at runtime-validation entry points and reject it before cluster access or success output. |

### Illustrative component mappings

The following mappings illustrate how the catalog can use existing component
APIs; this ADR does not prescribe these deployment arrangements. Review mappings
during implementation and qualify their runtime compatibility through the
broader roadmap. Compare generated output with single-configuration references
to check that each mapping preserves the selected settings. Reject requests
that lack a supported mapping rather than flattening pool differences.

| Component | Example mapping and API considerations |
|---|---|
| GPU Operator | Named `NVIDIADriver` resources, module settings and selectors. In this example, toolkit, device-plugin and exporter settings use the shared ClusterPolicy. |
| Network Operator | The example uses shared infrastructure with targeted NIC policies, SR-IOV configuration and IPAM/network attachments. The pinned 26.10 CRD also exposes node-selected `NicNodePolicy` driver/device-plugin settings; the experiment uses inbox drivers and does not exercise that API. |
| NodeWright | Preserve package inputs, interruption settings and pool selectors in named module/tuning resources using its existing `nodeSelectors`. |
| Node Feature Discovery | Combine supplied discovery rules and topology settings in shared configuration. Capability labels do not replace pool identity. |
| NVSentinel | Preserve supplied monitors, selectors and device-count grouping where the chart supports them; reject unsupported per-group differences. |
| NVIDIA DRA driver | Preserve supplied driver-root/IMEX settings and ComputeDomain participant selection; reject conflicting shared settings. |

Network Operator mappings require component-owner review during implementation;
that review assesses API expressiveness separately from deployment qualification.
The network example uses one shared inbox-driver/IB stack. It does not establish
IB/RoCE/EFA coexistence or independently versioned NIC stacks. If existing APIs
cannot express a requested difference, report it as unsupported and record any
needed upstream capability separately. A missing upstream capability blocks
that configuration, not generation work for configurations the APIs can express.

Workload authors explicitly select the intended GPU type or pool during this
phase; workload placement is distinct from driver-resource selection. AICR must
generate the pool configuration needed to support that placement, but this
proposal does not automatically assign workloads to pools or generate a
workload runtime for every pool. Any included workload templates
must preserve explicit GPU requests, selectors, tolerations and network
attachments.

## Consequences

- Stable pool resource identities do not guarantee upgrade isolation. Shared
  controllers can still affect multiple pools; rollout and recovery behavior
  require separate qualification.
- Pool input becomes a maintained contract across catalog templates,
  preparation, saved recipes and image tooling.
- AICR maintains its templates/default mappings against public component APIs.
  Component upgrades need schema and regression coverage.
- Where upstream APIs require a component to be shared, its version and settings
  constrain which pools can coexist, even when their driver versions differ.

## Compatibility and Verification

### Backward compatibility and acceptance

Generation checks cover inputs, preservation of catalog settings, pool selectors
and resource references, known conflicts, chart rendering and available schemas.
They do not establish successful operator reconciliation or workload execution.

| Area | Required checks |
|---|---|
| Legacy behavior | Without pool input, preserve values/resources, ownership, validation and evidence semantics across existing overrides and all seven deployment formats. No implicit migration or fallback from invalid pool input. Existing optional cluster-level sizing under [ADR-030](030-node-count-sizing.md) remains unchanged. No fixed node count is required; this proposal adds no per-pool node-count input. |
| Saved artifacts | Follow [ADR-022](022-artifact-maturity-and-deprecation.md). Recipes containing pool settings need a schema version accepted only by readers that understand the pool model and enforce the runtime guard; a producer version or extra override key is insufficient. Test rejection by unsupported readers. Retain the legacy version without pool input. Snapshot, runtime-validation result and evidence formats do not change here. |
| Input and replay | Reject missing/malformed files, unsupported fields and incompatible shared settings. Test inherited criteria, explicit pool overrides and existing map/list/null semantics. Check each consumer's effective settings against the selected catalog configuration, retain pool-specific constraints, and reproduce output after save/reload without the source file. Compare with equivalent explicit overrides. |
| Pool independence | Compare mixed output with single-configuration references. Cover same-model pools, inherited defaults, independent pool overrides, reorder/edit/removal, namespaces/references, selectors, tolerations and image targets. Keep unrelated pool output stable while permitting intended shared membership, capability or explicit cluster-sizing changes. |
| Generated configuration | Render affected charts and check available schemas and known API constraints, including shared ownership and intent-specific settings. Record missing schemas and unsupported capabilities explicitly. |
| Runtime guard | Reject declared pool configuration at CLI and shared entry points before cluster access, including after reload and with phase/skip/offline options. Emit no pass report or attestation. Ordinary legacy validation stays unchanged; the guard does not discover mixed hardware in legacy recipes. |

### Follow-on runtime qualification

The GB200/GB300 experiment in the broader roadmap tests whether the proposed
component-sharing arrangements work in practice, including networking and
one-pool change/failure isolation. Its findings can change catalog mappings or
identify upstream work without reopening this ADR, unless they require changes
to the pool-input or generation contract.

Pool-aware runtime checks, coverage reporting and signed evidence are tracked in
[AICR-1290](https://linear.app/nvidia/issue/AICR-1290), linked to
[AICR-634](https://linear.app/nvidia/issue/AICR-634). Remove the interim validation
guard only when that support is implemented and qualified.

## Alternatives Considered

| Strategy | Assessment |
|---|---|
| Separate pool file and `--pool-config` flag | Adds another input format and loader when `AICRConfig` already carries recipe criteria. Extend the existing configuration instead. |
| GPU Operator `extraObjects` with an internal template include | Demonstrated generation, but couples maintained configuration to a private chart template and defers checks to Helm. |
| Treat criteria as metadata and hand-write pool settings | Avoids per-pool selection but duplicates catalog-owned hardware/software configuration in each cluster input. Criteria must instead select the catalog configuration. |
| Independent complete bundles per pool | Duplicates ownership of shared operators and other cluster-wide resources. |
| Pool-aware replacement matcher | Changes matching and overlay behavior without a demonstrated need. |

Created with AI assistance
