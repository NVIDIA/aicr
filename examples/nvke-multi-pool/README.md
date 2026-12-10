# Generate NVKE software configuration for multiple GPU pools

This opt-in catalog generates pool-specific GPU driver, InfiniBand and RDMA
module resources using AICR's existing catalog and native-manifest support.
It is a generation experiment for
[ADR-034](https://github.com/NVIDIA/aicr/pull/4133), not a production NVKE recipe
or a decision on the final pool-input model. Production recipe development,
deployment and mixed-hardware qualification are separate work.

Use a candidate AICR binary containing these catalog additions. A released binary
without the new embedded manifests cannot use this example unchanged.

## Inputs and generated files

Run the commands from the repository root. The project maintains `catalog/` and
the embedded templates; the cluster author edits only
[`pools.yaml`](pools.yaml).

| File | Role |
|---|---|
| `examples/nvke-multi-pool/pools.yaml` | Cluster input: pool names, membership selectors, driver settings and optional IB rails. |
| `examples/nvke-multi-pool/catalog/` | Project-maintained opt-in selection of the embedded templates. |
| `recipe.yaml` | Generated recipe, read by the bundle command. |
| `bundle/` | Generated Helm values, native wrapper charts and deployment scripts for review. |

The reference input describes GB200 and GB300 pools. The GB200 pool includes
four IB rails; GB300 uses its existing NVLink-only configuration. Replace the
selectors, PCI addresses, subnets, gateways and VF counts with the intended
cluster configuration. These reference values are not portable hardware
defaults. Rail address ranges must not overlap, and VF counts must be supported
by the NIC firmware.

## Generate the configuration

```bash
aicr recipe --data examples/nvke-multi-pool/catalog --service nvke --output recipe.yaml
```

Pass the same pool input to each component that consumes it:

```bash
aicr bundle --data examples/nvke-multi-pool/catalog --recipe recipe.yaml \
  --deployer helm \
  --set-file gpuoperator:poolConfiguration=examples/nvke-multi-pool/pools.yaml \
  --set-file networkoperator:poolConfiguration=examples/nvke-multi-pool/pools.yaml \
  --set-file rdmamodules:poolConfiguration=examples/nvke-multi-pool/pools.yaml \
  --set-file sriovibnetworks:poolConfiguration=examples/nvke-multi-pool/pools.yaml \
  --output ./bundle
```

These commands generate files; they do not deploy them. Do not run the generated
deployment scripts as part of this generation exercise.

Selecting `--data` is the opt-in. Ordinary hardware-specific recipe requests
without this directory retain their existing catalog selection and behavior.
Within this opt-in catalog, the pool file supplies hardware-specific settings;
do not also use a scalar `--accelerator` to describe the whole cluster.

If no pool needs this IB stack, omit its input overrides and disable its
components using the existing component-presence controls:

```bash
aicr bundle --data examples/nvke-multi-pool/catalog --recipe recipe.yaml \
  --deployer helm \
  --set-file gpuoperator:poolConfiguration=examples/nvke-multi-pool/pools.yaml \
  --set networkoperator:enabled=false \
  --set rdmamodules:enabled=false \
  --set sriovibnetworks:enabled=false \
  --output ./gpu-only-bundle
```

Use this form only with an input file whose pools omit `rdma`. An absent
network policy is not an installed or ready IB stack.

## Resource ownership and targeting

The shared controllers are installed once. For the reference input, the bundle
generates:

- Two non-default `NVIDIADriver` resources and the GB200 kernel ConfigMap.
- One `NicClusterPolicy` whose node affinity selects pools declaring RDMA rails.
- One pool-selected `NodeWright` resource loading the existing RDMA ULP package.
- Four each of `IPPool`, `SriovNetworkNodePolicy` and `SriovIBNetwork`.

The networking input is real configuration, not just a driver selector:

| Input | Generated configuration |
|---|---|
| Pool `nodeSelector` | Targets its RDMA modules, SR-IOV node policies and IPAM allocations; pools with `rdma` form the shared NIC policy's node-affinity terms. |
| Rail `rootDevices`, `numVfs`, `mtu` | PCI devices, VF count and MTU in that pool's `SriovNetworkNodePolicy`. |
| Rail `subnet`, `gateway`, `perNodeBlockSize` | The rail's `IPPool`; its `SriovIBNetwork` references that pool by name. |
| Pool/rail names | Stable Kubernetes object names, attachment names and advertised SR-IOV resources. Combined identity collisions are rejected across pools. |

This example covers a shared inbox-driver/InfiniBand stack with different
per-pool selectors, NIC devices and rail addressing. It does not demonstrate
IB/RoCE/EFA coexistence or independently versioned NIC-driver stacks. The
operator/schema capability to represent another combination needs review;
choosing its production settings and testing it belong to the separate recipe
and integration work.

Every pool must select a different value of `poolLabelKey`. Other selector labels
are additional requirements. Set module placement in the pool file; this mode
rejects a global `--accelerated-node-selector` for the module component rather
than ignoring it. Pool names determine stable resource names; avoid
renaming a pool to edit its configuration. Pool and rail names must be valid
Kubernetes DNS labels and short enough for the generated combined names.

Rail object names and attachment names are `<pool-name>-<rail-name>`.
Advertised SR-IOV resource names use the same name with hyphens replaced by
underscores. For example, `aicr-gb200-rail-0` creates an attachment with that name
and advertises `nvidia.com/aicr_gb200_rail_0`. A workload using that rail must
select the GB200 pool, reference the attachment, and request that resource as
well as its GPUs. This example does not change workload submission APIs or the
existing NCCL validator's attachment selection.

The SR-IOV configuration daemon is shared and selected by RDMA capability. Its
node policies determine which pool's NICs are configured; a daemon running on
another RDMA-capable node does not give that node a GB200 rail policy.

## Shared settings and current limits

This catalog pins GPU Operator v26.7.3 and Network Operator 26.10.0. It uses
the NVKE inbox NIC driver, thick Multus, nvIPAM and the existing
SR-IOV/maintenance integration. It does not introduce per-pool OFED drivers
or independently versioned networking controllers.

NFD retains the Mellanox discovery rules and topology updater. NVSentinel and
the NVIDIA DRA driver retain the common NVKE settings. The pools must be
compatible with the shared toolkit, device plugin, exporter, DRA driver root and
health-monitor configuration. Different driver versions alone do not prove
that compatibility.

Driver fields use the public `NVIDIADriver.spec` names. Each pool requires an
explicit version. Common defaults are applied independently; lists and nested
objects supplied by a pool replace the corresponding default. Manager and
upgrade-policy overrides must include their complete defaulted objects to
avoid silently losing required settings. Pool-owned ConfigMap references must
resolve to the objects supplied by that pool.
Auxiliary ConfigMaps require an explicit `metadata.namespace` so an omitted
namespace cannot hide a collision in the Helm release's namespace.

Driver rollout limits are per policy. This example does not enforce an
aggregate GPU-driver upgrade budget across pools.

Bundler-injected driver-manager environment settings, including the DRA eviction
label, are carried into every pool policy. A conflicting pool environment entry
is rejected rather than silently overriding that setting.

The opt-in overlay disables the inherited `rdma-modules` health assertion: it
names the scalar `rdma-modules` object, which this example replaces with named
pool objects. It is not replaced with a passing pool-health claim. Pool-aware
runtime validation is tracked in [AICR-1290](https://linear.app/nvidia/issue/AICR-1290).
The candidate binary rejects runtime validation of these recipes with
`multi-pool validation is not yet supported`, before snapshot capture or
validator execution. This includes `--no-cluster`, phase selection and skipped
checks; recipe and bundle generation remain available. The pool-mode marker
survives recipe save/reload, and the guard also recognizes earlier experimental
pool manifests. Older binaries do not enforce this guard: use the candidate
binary, and do not treat the draft as a deployed or validated configuration.

The tests cover generation, identity, targeting and selected invalid inputs.
The generated common recipe is not a pool-aware hardware validator. Cluster
provisioning, NVKE API integration, deployment lifecycle, physical GPU/NIC
execution and end-to-end qualification remain future work.

Created with AI assistance
