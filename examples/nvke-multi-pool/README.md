# Generate NVKE configuration for multiple GPU pools

This draft implements the catalog-resolution path proposed in
[ADR-034](https://github.com/NVIDIA/aicr/pull/4133) for the GB200/GB300 example.
Operators supply pool criteria and site inputs in one `AICRConfig`. AICR resolves
each pool through the existing catalog, saves its effective settings and
constraints, and generates shared and pool-specific configuration. No new CLI
flag is needed.

Use a candidate binary built from this branch. Released binaries do not support
`spec.recipe.pools`. This is configuration-generation evidence, not a production
recipe or proof that these components work together on hardware.

## Input, commands and output

The cluster author edits [aicr-config.yaml](aicr-config.yaml). The GB200 pool
inherits the global criteria; the second pool changes only the accelerator to
GB300. Driver versions and the GB200 kernel ConfigMap come from their catalog
selections. PCI addresses, rail addressing and membership labels are examples
that must be replaced for an actual cluster.

From the repository root:

```bash
aicr recipe --config examples/nvke-multi-pool/aicr-config.yaml --output recipe.yaml
aicr bundle --recipe recipe.yaml --deployer helm --output ./bundle
```

The first command creates `recipe.yaml`. The second consumes that saved recipe
and creates the bundle; it does not need the input config again or repeated
`--set-file` arguments. Neither command deploys anything. Do not run generated
deployment scripts as part of this generation exercise.

| File | Role |
|---|---|
| [aicr-config.yaml](aicr-config.yaml) | Author input: global and pool criteria, membership selectors and site-specific IB rails. |
| [Internal composition mappings](../../recipes/pool-mappings/nvke.yaml) | Project-maintained rules for extracting pool fields, composing shared settings and selecting pool-capable templates. |
| `recipe.yaml` | Generated recipe with pool inputs, per-pool catalog settings/constraints and composed component values. |
| `bundle/` | Generated Helm values, wrapper charts and deployment scripts for inspection. |
| [generated/](generated/) | Committed native-resource output checked by the golden test; excludes the full bundle and upstream controller manifests. |

## Reviewable configuration

| Output | What to inspect |
|---|---|
| [GPU policies](generated/gpu-operator.yaml) | Two non-default `NVIDIADriver` resources: catalog-selected GB200 `580.173.02` and GB300 `595.91.07`, independent selectors and the GB200-owned kernel ConfigMap/reference. |
| [NIC policy](generated/network-operator.yaml) | One inbox-driver/IB stack; policy affinity selects the GB200 pool. |
| [NodeWright](generated/rdma-modules.yaml) | Named, GB200-selected RDMA ULP module configuration. |
| [IB networks](generated/sriov-ib-networks.yaml) | Four each of `IPPool`, `SriovNetworkNodePolicy` and `SriovIBNetwork`, with matching selectors, VF resource names and addressing. |

NFD discovery rules are combined only at the explicitly additive catalog path.
Other shared settings, including toolkit, device plugin, DCGM, NVSentinel and
DRA settings, must agree; incompatible requests name both pools and the shared
component/field. Component dependencies are combined and checked for cycles.
A component used by only one pool remains included once.

The mappings extract supported hardware settings before comparing shared
configuration. Unmapped extracted fields and unsupported mapped chart versions
fail rather than silently dropping configuration. Driver overrides reuse the
existing recursive map merge, scalar/list replacement and null deletion rules.
Pool names determine identities; sorting those names makes input order irrelevant.
NVKE provisioning supplies the membership labels and preserves them on replacement;
AICR does not label or repair nodes.

## Generation evidence for design review

The [committed native resources](generated/) let reviewers inspect the proposed
GB200/GB300 output without building AICR. The golden test resolves the real catalog
and renders those files; the CLI integration test then checks that bundling and
Helm preserve their resource identities, specifications and ConfigMap data.
Helm-managed metadata is excluded from that comparison. Results below are from
local runs on 17 December 2026; remote CI status is separate.

| Review concern | Evidence | Result |
|---|---|---|
| Preserve each pool's catalog settings | [`TestPoolCatalogResolutionAndReplay`](../../pkg/recipe/pools_test.go): values, OS/kernel constraints and validation declarations compared with normal single-pool resolution. | Passed |
| Pool ordering and independent edits | [`TestPoolOrderAndIndependentEdits`](../../pkg/recipe/pools_test.go): identical saved recipe after reordering; changing GB300's driver leaves GB200 unchanged. Shared-conflict tests reject incompatible requests. | Passed |
| Saved recipe is sufficient for bundling | [`TestNVKEPoolBundleGeneration`](../../pkg/cli/nvke_pools_integration_test.go): CLI generation, delete input, bundle and render four local wrapper charts. | Passed; all 17 resource specifications/data match committed output |
| Apply configuration to the intended pool | The bundle test checks both driver selectors and GB200-only NIC, NodeWright, SR-IOV and IPPool selectors. | Passed |
| Connect networks and workload inputs correctly | Bundle test checks IPPool/VF references; [`TestNVKEPoolRuntimeMatchesGeneratedNetworks`](../../recipes/nvke_pool_runtime_test.go) checks the GB200 runtime schema, attachment names, requests and selectors against the same committed output. | Passed |
| Generate values accepted by upstream chart templates | `TestNVKEPoolUpstreamCharts` renders pinned NodeWright, NFD, GPU Operator, Network Operator, DRA and NVSentinel charts; also checks one shared ClusterPolicy using driver CRs and no additional default driver. | All six rendered successfully |
| Generated custom-resource schemas | Separate local schema review on 2026-12-17: twelve resources checked against pinned-chart CRDs; four IPPools against upstream IPAM schema. | No schema errors or unknown spec fields; IPAM version caveat below |

Run the automated local checks from the repository root, with Helm installed at
the version in `.settings.yaml`:

```bash
go test -short -count=1 -race ./pkg/recipe ./pkg/cli ./recipes \
  -run '^(TestPool|TestRecipeCmdPoolConfig|TestNVKEPoolBundleGeneration|TestNVKEPoolRuntimeMatchesGeneratedNetworks)'
```

These run in normal short-mode Go qualification; the Helm requirement fails in
CI rather than silently skipping. No cluster, chart downloads or GPU is needed
for this command. To retain the actual saved recipe and rendered wrapper output:

```bash
TEST_RESULTS=/tmp/aicr-pool-evidence go test -short -count=1 ./pkg/cli \
  -run '^TestNVKEPoolBundleGeneration$' -v
```

The files appear under `/tmp/aicr-pool-evidence/nvke-multi-pool/`. CI retains the
same files in the existing `test-shard-<shard>` artifact for the shard containing
`pkg/cli`, under `nvke-multi-pool/`; no separate workflow is needed. Inspect the
check's log for the test result and the uploaded YAML for the actual output.

The upstream-chart test needs network access to download the pinned charts. It
is deliberately skipped in short-mode CI; run it explicitly to reproduce that
part of the experiment and retain the six rendered charts:

```bash
TEST_RESULTS=/tmp/aicr-pool-evidence go test -count=1 -race ./pkg/cli \
  -run '^TestNVKEPoolUpstreamCharts$' -v
```

Regenerate the committed files only when intentionally changing generation:

```bash
AICR_UPDATE_GOLDEN=1 go test ./pkg/recipe -run '^TestPoolGenerationGolden$'
```

The schema review is a recorded manual check, not a new CI schema gate. The
IPPool schema came from [upstream IPAM commit
1e02246](https://github.com/Mellanox/nvidia-k8s-ipam/blob/1e02246b9e42b2891bad56ba7502cd4400cdbe76/deploy/crds/nv-ipam.nvidia.com_ippools.yaml);
it has not been matched to the pinned controller image digest. The generated
ConfigMap is outside that CRD-schema count. Rendering and these structural checks
do not execute API admission, webhooks or controllers. None establish driver,
network or shared-component behaviour on a running cluster.

## Runtime follow-up from review

A hardware run remains separate and needs an agreed purpose, procedure, outcomes,
execution owner and suitable resources before execution. No hardware is requested
or qualified by this example.

- **GB200:** the existing NCCL test uses different attachment names. The supplied
  [validation data](validation/) uses `nccl-benchmark-runtime-ref` to request
  `default/aicr-gb200-rail-0` through `-3` and matching
  `nvidia.com/aicr_gb200_rail_0` through `_3`. It selects the GB200 pool explicitly;
  it does not require a validator code change. The copied overlay/template are
  test inputs, not production recipes. Review actual rail devices, full P_Key
  membership, the required kernel setting and the runtime image before running.
  The inherited NET bandwidth floor is a catalog placeholder, not qualification.
- **GB300:** use the existing hardware recipe with the GB300 node selector. During
  the NVLink test, record the exact ComputeDomain UID, claims, participant labels
  and IMEX daemon nodes. Membership/daemons for that domain must be confined to
  GB300. A shared DRA kubelet plugin may run on both pools. A ComputeDomain is not
  itself scheduled onto a node; this is an observation to verify, not a claimed
  per-domain selector capability.
- **Sharing and changes:** check driver versions, GPU allocations and attributable
  DCGM samples in both pools. Agree reversible driver change/failure and cleanup
  procedures, then verify the other pool continues without a node reboot. No
  upgrade isolation or recovery result is claimed here.

Generate the separate GB200 check recipe without contacting a cluster:

```bash
aicr recipe --data examples/nvke-multi-pool/validation \
  --service nvke --accelerator gb200 --os ubuntu --intent training \
  --output gb200-checks.yaml
aicr recipe --service nvke --accelerator gb300 --os ubuntu --intent training \
  --output gb300-checks.yaml
```

The GB200 recipe must later be read with the same validation data directory,
which supplies its referenced runtime. These commands only prepare inputs; do
not execute validation until the hardware experiment is agreed. The external
GB200 overlay is a copy of the current catalog leaf with the performance phase
restricted to NET and the runtime reference added. Review it when that leaf changes.

## Boundaries and compatibility

The example covers one shared inbox-driver/IB stack plus a GB300 NVLink pool.
IB/RoCE/EFA coexistence and independently versioned NIC-driver stacks need further
mappings and component-owner review. Shared-component boundaries remain provisional.
Workloads explicitly select a GPU type or pool; no automatic placement is added.

The candidate implements the input/criteria flow and the mapped NVKE generation
case. The ADR's illustrative `shared`, `tolerations`, `components` and `objects`
inputs and composition of other typed configurations/profiles are not implemented;
unsupported inputs fail rather than being ignored. Pool-aware image mirroring is
also unfinished and is rejected rather than returning an incomplete inventory. The older `pools.yaml` and
`catalog/` remain only for earlier fixture and compatibility tests; they are not
the primary workflow above.

Saved pool recipes use the strict `aicr.run/v1beta2` schema. Earlier readers reject
the new configuration rather than treating it as an ordinary recipe. Candidate
CLI, SDK, direct-validator and evidence paths reject pool validation before
cluster access or success output, including after reload. Keep that guard until
[AICR-1290](https://linear.app/nvidia/issue/AICR-1290) is implemented and qualified.
Use separate existing hardware recipes for the proposed narrow runtime checks;
this does not certify the shared saved recipe or implement pool-aware evidence.

Created with AI assistance
