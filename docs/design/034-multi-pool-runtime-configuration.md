# ADR-034: Configure multiple GPU pools in one cluster

## Status

**Proposed** — 2026-12-01. Related to
[#2516](https://github.com/NVIDIA/aicr/issues/2516).
This ADR proposes the first approach to try. Local artifact generation has been
tested; the design has not been accepted or qualified on mixed GPU hardware.

## Introduction

AICR’s cluster configuration needs to support multiple GPU node pools, each
with its own hardware and software settings. For example, a cluster might have
H100 nodes for training and L40S nodes for inference, or separate pools using
the same GPU model with different drivers or tuning. Each pool therefore needs
its own identity and configuration, alongside settings shared by the cluster.

Start with one recipe for the shared runtime and supply pool-specific driver
settings through AICR’s existing structured bundle overrides. A small template
can turn those settings into several named `NVIDIADriver` resources managed by
one GPU Operator. This approach reuses the existing single-GPU configuration
and does not initially require a new AICRConfig schema or result type.

The first implementation should establish how far this approach meets the
requirements below and add focused checks where needed. Resolving a recipe for
each pool and combining the results remains an alternative if independently
selected software stacks prove necessary.

## Background and Existing Support

- **Criteria** select matching catalog overlays. AICR combines those overlays,
  their inherited configuration and mixins into one resolved recipe. See
  [Recipes, Overlays, and Mixins](../contributor/recipe.md).
- **Bundling** turns that recipe into deployment artifacts. Component values
  can be overridden before those artifacts are written. `--set-json` accepts
  objects and arrays; `--set-file` reads a JSON or YAML value from a file.
  Objects deep-merge and arrays replace existing arrays. See
  [Generating Bundles](../user/bundling.md#override-values).

| Existing mechanism | What it provides | Limit |
|---|---|---|
| Structured bundle overrides | Objects and arrays can reach chart values through `--set-json` or `--set-file`. | `AICRConfig.spec.bundle.deployment.set` itself remains a list of scalar override strings. |
| GPU Operator [`extraObjects`](https://github.com/NVIDIA/gpu-operator/blob/v26.7.3/deployments/gpu-operator/templates/extra-objects.yaml) | Additional Kubernetes objects, including templated strings, in the same Helm release. | It does not validate pool membership or conflicts between driver policies. |
| GPU Operator [driver template](https://github.com/NVIDIA/gpu-operator/blob/v26.7.3/deployments/gpu-operator/templates/nvidiadriver.yaml) | Populates driver images, manager settings, probes, tolerations, upgrade policy and related settings. | Reusing its internal template name requires a pinned chart and regression checks. |
| AICR [driver manifest](../../recipes/components/gpu-operator/manifests/nvidia-driver.yaml) | An existing catalog path for one driver policy. [Draft #4115](https://github.com/NVIDIA/aicr/pull/4115) adds naming and node selection. | Neither the manifest nor that draft is a complete pool-list implementation; neither was required by the structured-override experiment. |
| [RecipeResult](../../pkg/recipe/metadata.go), snapshot and validation | One recipe, its criteria and validation configuration. | Driver-state metadata is scalar; adding driver resources does not make observations or checks pool-aware. |

GPU Operator already supports several
[selector-scoped NVIDIADriver resources](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/26.7/nvidia-driver-configuration.html)
under one operator. Driver versions, kernel parameters and upgrade policies
can vary by resource. Toolkit, device-plugin and exporter image versions remain
shared through the ClusterPolicy.

## Requirements and Scope

- Configure named pools independently, including pools using the same GPU model.
- Install shared components once and check that their settings suit every pool.
- Give each pool stable driver resources, explicit node selection and the
  required tolerations and auxiliary configuration.
- Preserve existing single-pool behavior and limit pool changes to the intended
  resources.
- Reject invalid names, ambiguous selection and missing references before
  deployment. Identify the configuration and nodes covered by validation.

The initial scope covers newly configured pools using whole GPUs, with one GPU
model per node. Workloads explicitly select a GPU type or pool. Dynamic
scheduling, MIG and GPU sharing, new monitoring systems, comprehensive per-node
compliance, and stronger infrastructure drain or replacement guarantees are
separate work. Existing guarantees and regressions caused by multi-pool support
remain in scope. Migrating existing driver ownership is follow-on work unless
the first required configuration depends on it.

## Proposed Decision

### Configuration flow

Keep the existing criteria and resolved-recipe format. Use criteria to select
a common baseline recipe without a GPU-specific leaf, then supply a pool list through
structured bundle overrides. This list is component configuration, not a new
criteria dimension or a built-in AICR pool API.

Each entry supplies a stable driver resource name, a node selector and any
supported driver settings and auxiliary objects. Each pool must specify its
driver version; hardware-specific settings do not belong in the common baseline.
The integrating system provides the pool labels;
AICR does not create infrastructure pools. NVKE already supports node labels
and taints and checks their propagation.

Start with the existing CLI and Helm bundle path. Keep the pool list and
rendered deployment bundle together as the configuration record: the resolved
recipe alone does not describe the bundle-time pool overrides. The existing
`RecipeResult` type remains unchanged. Validation results must identify the
actual bundle, pool inputs and nodes checked.

### Worked example

An existing single-GPU deployment selects a hardware-specific recipe:

```bash
aicr recipe --service nvke --accelerator gb200 --os ubuntu --intent training --output recipe.yaml
aicr bundle --recipe recipe.yaml --deployer helm --output ./single-gpu-bundle
```

The `gb200-nvke-ubuntu-training` overlay inherits from `nvke`, which inherits
from `base`. Other matching overlays also contribute settings. The resulting
recipe combines shared runtime configuration with the GB200 driver, kernel,
fabric and OS requirements. GPU Operator receives one driver configuration.

For multiple pools, start from the common `nvke` overlay instead. Select no
GPU-specific leaf, and supply each pool’s hardware settings separately:

| | Existing single-GPU path | Proposed multi-pool path |
|---|---|---|
| Criteria | NVKE, GB200, Ubuntu, training | NVKE only; pool checks must cover hardware and OS |
| Catalog selection | Common configuration plus a GPU-specific leaf | Common configuration plus a reusable pool-rendering overlay |
| Driver settings | One set from the resolved recipe | Common defaults plus explicit settings for every pool |
| Auxiliary objects | Declared by the hardware-specific recipe | Declared alongside the pool that uses them |
| Result | One driver configuration | One shared operator and independently named driver policies |

The following files show the proposed configuration convention. They are
prototype catalog content and values, not a new AICRConfig schema. The example
covers driver configuration; it does not reproduce the complete GB200 fabric
stack or establish hardware compatibility.

Create a small external catalog. Its `pool-catalog/registry.yaml` adds no new
components:

```yaml
kind: ComponentRegistry
apiVersion: aicr.run/v1beta1
components: []
```

`pool-catalog/overlays/nvke-gpu-pools.yaml` inherits the common NVKE runtime.
It carries the toolkit and device-plugin settings shared by the existing GB200
and GB300 leaves, rather than inheriting either leaf’s hardware configuration:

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
      overrides:
        driver:
          nvidiaDriverCRD:
            enabled: true
            deployDefaultCR: false
        toolkit:
          env:
            - name: RUNTIME_CONFIG_SOURCE
              value: file
            - name: ACCEPT_NVIDIA_VISIBLE_DEVICES_ENVVAR_WHEN_UNPRIVILEGED
              value: "false"
        devicePlugin:
          env:
            - name: DP_DISABLE_HEALTHCHECKS
              value: "109"
            - name: DEVICE_LIST_STRATEGY
              value: cdi-cri,cdi-annotations,volume-mounts
            - name: MOFED_ENABLED
              value: "false"
        extraObjects: []
    - name: nfd
      overrides:
        topologyUpdater:
          enable: true
```

`pool-drivers.yaml` declares both driver versions explicitly. Only the GB200
pool declares a kernel configuration and its ConfigMap; the GB300 pool has
nothing to clear:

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

Each pool starts from the same common defaults. Neither uses another pool’s
settings. Names need not contain GPU models: two same-model pools can use
different names and selectors. The label key is provided by the integration.
The component defaults still contain a driver-version pin, but each pool must
supply its own version; changing the common pin does not change either policy.
Versions here describe the render experiment, not a qualified combination.

The adapter in `pool-driver-template.yaml` copies the common values for each
pool and reuses the upstream single-driver template. It retains manager images,
probes, tolerations, sidecars and upgrade defaults while applying that pool’s
explicit settings and rendering its auxiliary objects:

```yaml
- |
  {{- if (get (default (dict) .Values.driver.kernelModuleConfig) "name") }}
  {{- fail "shared driver configuration contains kernelModuleConfig; move it to pool.driver" }}
  {{- end }}
  {{- range $pool := .Values.poolDrivers }}
  {{- $driver := default (dict) $pool.driver }}
  {{- $_ := required (printf "pool %s requires an explicit driver.version" $pool.name) $driver.version }}
  {{- $values := deepCopy $.Values }}
  {{- $_ := set $values "driver" (mergeOverwrite $values.driver $driver) }}
  {{- $_ := set $values.driver.nvidiaDriverCRD "deployDefaultCR" true }}
  {{- $object := include "gpu-operator/templates/nvidiadriver.yaml" (dict "Values" $values) | fromYaml }}
  {{- $_ := set $object.metadata "name" $pool.name }}
  {{- $_ := set $object.spec "default" false }}
  {{- $_ := set $object.spec "nodeSelector" $pool.nodeSelector }}
  {{- range $auxiliary := default (list) $pool.objects }}
  ---
  {{ toYaml $auxiliary }}
  {{- end }}
  ---
  {{ toYaml $object }}
  {{- end }}
```

The adapter rejects a missing pool version and an inherited shared kernel
reference at Helm rendering. Other input and reference checks are still needed.
The global `deployDefaultCR=false` suppresses the automatic default policy. The
adapter enables it only inside each copied context to obtain the upstream
policy fields, then supplies that pool’s name and selector and disables fallback
coverage. Package the reviewed adapter with the catalog for reuse; the separate
file here makes the template and its inputs visible for review.

Generate the common recipe and the multi-pool bundle:

```bash
aicr recipe --service nvke --data ./pool-catalog --output recipe.yaml
aicr bundle --recipe recipe.yaml --data ./pool-catalog --deployer helm --output ./bundle \
  --set-file gpuoperator:poolDrivers=pool-drivers.yaml \
  --set-file gpuoperator:extraObjects=pool-driver-template.yaml
```

The selected overlays are `base`, `monitoring-hpa`, `nvke` and `nvke-gpu-pools`.
The baseline has no accelerator or OS-specific criteria or constraints. Those
requirements still need pool-scoped validation; omitting a GPU-specific leaf
does not make every hardware combination supported. These commands generate
files without deploying them.

| Generated resource | Purpose |
|---|---|
| One GPU Operator release and ClusterPolicy | Shared operator and operand configuration. |
| `NVIDIADriver/aicr-gb200` | Explicit GB200 pool selection, version and kernel reference. |
| `NVIDIADriver/aicr-gb300` | Explicit GB300 pool selection and version, with no kernel reference. |
| `ConfigMap/aicr-gb200-kernel-params` | Kernel configuration owned by the GB200 pool in the same Helm release. |

### Shared and pool-specific settings

| Settings | Initial treatment |
|---|---|
| GPU Operator, NFD and other shared releases | Select and install once through the baseline recipe. |
| Toolkit, device-plugin and exporter versions | Keep shared. Review compatibility with every selected pool; this approach does not select independent versions per pool. |
| Driver version, module configuration and upgrade policy | Require an explicit version per pool and inherit only common defaults. Apply pool-specific module configuration and supported driver overrides. The prototype currently accepts overrides under `driver`; extending other per-driver fields requires explicit template support. |
| Driver names, selectors and tolerations | Use stable names and disjoint selectors. The prototype inherits common tolerations; add explicit per-pool toleration support before using pools that require different tolerations. |
| Auxiliary objects | Declare them with the owning pool. Keep names and references consistent and verify installation dependencies. |
| Fabric, RDMA, NFD rules and NodeWright settings | Review and target each resource using existing component values and manifest configuration. Driver selectors do not scope these resources. |

The existing GB200 leaf includes a fabric stack and NFD rules that the GB300
recipe omits. It also requires Ubuntu 24.04, while the GB300 recipe requires
Ubuntu 26.04. The common baseline deliberately inherits neither leaf. Add the
required fabric resources with explicit pool targeting and validate each pool’s
OS and runtime requirements. Removing hardware-specific constraints from the
baseline does not replace those checks.

### Membership, observations and updates

Require nonempty, unambiguous pool selectors. A common integration-provided
label key with a distinct value per pool provides disjoint membership even
before nodes exist. Keep names stable when settings change; treat renames as
resource replacements and removal as deletion of only that pool’s managed
objects. Shared resources remain installed. Review these transitions through
the existing upgrade approval process.

Offline generation may include an empty pool. Live validation must report it
as not exercised or unavailable rather than passing GPU validation. NVKE’s
pool definitions provide the desired counts; this proposal does not introduce
a separate AICR `desiredNodes` field. Unmatched GPU nodes remain outside the
generated driver-policy coverage when the default policy is disabled. Report
that limit explicitly rather than claiming whole-cluster qualification.

The existing recipe criteria and scalar driver-state metadata remain unchanged.
They must not be interpreted as observations of every pool. Snapshot-agent
placement also does not limit inventory collection, which lists cluster Nodes.
Checks must select the relevant nodes, record which were checked and surface
pool-specific configuration, installation or validation failures. Coordinate
these changes with [#3922](https://github.com/NVIDIA/aicr/issues/3922) and
[#3923](https://github.com/NVIDIA/aicr/issues/3923).

Use aggregate node counts for shared sizing under
[ADR-030](030-node-count-sizing.md), while checking each pool against its own
expected count. Review upgrade concurrency across driver policies: preserving
a per-policy limit can increase the number of simultaneous upgrades overall.

### Deployment path

Extend the existing NVKE
[tenant-runtime path](https://github.com/dsx-ai-factory/nvke/blob/4eb5a32cec8c5431fc23a160db0cfebfcfee7d32/controller/test/e2e/tenant_gpu_runtime_test.go#L124):
CLI generation, bundled `deploy.sh`, then validation against the resulting
configuration. The CLI generates files; deployment tools apply them.

The experiment covered Helm bundle generation and offline chart rendering.
Other deployment formats need their own checks before claiming support. The
[AICR operator](027-aicr-operator.md) is a separate integration: its current
homogeneous-group assumptions are not changed or qualified by this CLI path.

## Consequences

The first implementation can focus on catalog configuration, a small template
and specific validation gaps. It preserves the current matcher, input schema
and result format. Its scope is narrower than general per-pool recipe selection.

The adapter depends on a template inside the pinned GPU Operator chart. Tests
must detect upstream changes. Raw structured overrides also bypass pool-level
checks today: local negative cases successfully bundled and rendered duplicate
driver names, overlapping selectors and a missing ConfigMap reference. Successful
bundling therefore does not establish that the configuration is safe to deploy.

If required differences cannot be expressed through existing component settings,
record the specific missing capability and evaluate a targeted change. Revisit
per-pool recipe composition if those requirements justify its broader model.

## Validation and Implementation Planning

Offline checks used unmodified AICR source at
[`0e1cdf1`](https://github.com/NVIDIA/aicr/tree/0e1cdf152be892d3a1f1aa546bded7d209f13b0e)
with GPU Operator v26.7.3, and the NVKE integration’s pinned AICR 1.2.0 release
with GPU Operator v26.7.2. Both generated a bundle that rendered one operator,
one ClusterPolicy and two selector-scoped driver resources. A subsequent check
used the common NVKE baseline and explicit pool versions: reversing the pool
list preserved the resource inventory, removing either pool left the other
unchanged, and changing the common driver pin did not change the pool policies.
Two same-model pools also rendered independently. Missing pool versions failed
at Helm rendering. No cluster was accessed and no GPU workload was run.

The remaining work is:

1. **Preserve existing configuration.** Turn the single-GPU comparisons into
   regression tests covering sidecars, probes, tolerations, kernel references
   and upgrade policy. Check shared resources are installed once and legacy
   single-pool behavior remains intact.
2. **Reject invalid pool inputs.** Add checks for invalid or duplicate names,
   empty or overlapping selectors, missing references and unsupported overrides.
   Run them before deployment and test the same-model, different-settings case.
3. **Scope the remaining runtime configuration.** Adapt the selected NVKE
   fabric, RDMA and NFD resources and account for OS differences. Confirm shared
   component settings suit both pools. Do not silently ignore configuration
   fields the template does not consume.
4. **Validate each pool.** Bind results to the actual bundle and pool inputs,
   check the intended nodes and software, and report empty or unmatched pools
   accurately. Establish which changes belong in catalog checks and which need
   shared AICR code from these concrete cases.
5. **Exercise deployment and updates.** Use simulation for resource targeting,
   identity and lifecycle checks. On selected physical pools, compare intended
   and observed software and run GPU workloads. Record exact versions, nodes
   checked and limitations; rendering alone does not qualify hardware support.

Extend existing AICR component tests and NVKE’s simulated baseline rather than
creating a second full qualification suite. Record tested configurations as
results become available. Otherwise valid inputs remain unqualified if untested;
the test record is not an allowlist. Existing constraints and known
incompatibilities still apply.

## Alternatives Considered

| Strategy | Assessment |
|---|---|
| Resolve each pool, then combine the results | Supports independently selected pool recipes, but introduces shared-setting comparison, resource association and result-format work. Retain if the simpler approach cannot express required combinations. |
| Deploy independent complete bundles per pool | Duplicates ownership of shared operators and other cluster-wide resources. |
| Replace the matcher with a pool-aware engine | Changes matching and overlay behavior without a demonstrated need. |

### Per-pool resolution and composition

This alternative would extend `AICRConfig.spec.recipe` with named pools,
each containing criteria, placement and software settings, alongside explicit
shared configuration. The existing scalar matcher would resolve each pool
separately against the same catalog and AICR version.

A new composition step would then:

1. Separate pool-specific settings and resources from shared components.
2. Require normalized shared settings to agree, without selecting values by
   version order or pool order.
3. Combine dependencies, preserve manifest ordering, give pool resources stable
   names and update their references. Reject conflicts and unsupported
   cross-pool references.
4. Save the pool results, shared configuration, resource associations and input
   digests in a proposed `ClusterRecipeResult`, preserving existing
   `RecipeResult` meanings. A new kind would follow
   [ADR-022](022-artifact-maturity-and-deprecation.md).

This would require changes across the CLI, SDK, REST API, bundlers and
validation. It would also need to accommodate the existing partitioning of one
recipe under [ADR-018](018-class-partitioned-bundles.md). The AICR operator would
need separate integration and qualification if used.

This remains a possible solution for independently selected fabric, NodeWright
or workload stacks. However, emitting several driver policies does not itself
require that architecture. First establish which required differences cannot
be represented through existing component configuration.

## Decisions Requiring External Agreement

- Which configurations customers need most, and which to support first.
- Whether the first release must migrate driver ownership in existing clusters.
- Who provides hardware, runs qualification and repeats it when configurations
  change.

Maintainer review should establish whether this configuration-based first step
is suitable for the initial POC, including where to maintain the adapter and its
checks. Broader input and result-model changes should follow demonstrated gaps.

Created with AI assistance
