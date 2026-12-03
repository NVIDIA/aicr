# Mistral GB300 Setup

The `gb300-mistral-ubuntu-training` recipe targets GB300 NVL72 on Mistral
Compute with Ubuntu. It carries the generic GB300 recipe's GPU Operator,
node tuning, DRA driver and NVLS benchmark settings, without the Network
Operator and NFD. This is a Preview recipe; signed validation evidence is
pending.

## Provider-owned components

Mistral installs NVIDIA add-ons as cluster-creation options. The recipe
assumes the Network Operator option is always set: Mistral's Network Operator
and its NFD install drive the fabric and the storage clients, which select
nodes by the Network Operator's MOFED readiness label. The recipe therefore
never installs the Network Operator or NFD.

The GPU Operator option is the `gpuStack` profile:

| Value | Cluster created with | Recipe installs the GPU Operator |
|---|---|---|
| `mistral-managed` (default) | the GPU Operator option | no |
| `operator-managed` | no GPU Operator option | yes, with the generic GB300 values |

Under `mistral-managed` the recipe records an external `nvidia.com/gpu`
advertiser and also leaves out Prometheus Adapter, pending a qualified scrape
of Mistral's DCGM exporter. Snapshot-based generation requires
`GPU.hardware.driver-loaded` and `K8s.policy.devicePlugin.enabled` to be
`true`, so a cluster created without Mistral's GPU Operator fails closed
instead of resolving to a bundle with no GPU stack.

Mistral's GPU Operator installs as Helm release `gpu-operator` in namespace
`gpu-operator`, the coordinates the recipe also uses. To tell the two apart,
the recipe labels the `ClusterPolicy` it installs `aicr.run/installed-by: aicr`,
and the snapshot's `K8s.policy.installedBy` reading reports:

| Reading | Cluster | `mistral-managed` | `operator-managed` |
|---|---|---|---|
| `none` | no `ClusterPolicy` yet | fails | passes |
| `aicr` | GPU Operator installed by AICR | fails | passes |
| `foreign` | `ClusterPolicy` without the label (Mistral's) | passes | fails |
| `unknown` | API discovery failed before the `ClusterPolicy` API was found, or that API exists but could not be listed | fails | fails |

A snapshot with no `installedBy` reading, taken by an earlier AICR release or
when policy collection failed, fails both values. Capture it again.

A cluster where AICR installed the GPU Operator before this label existed
reads `foreign`, so a snapshot resolves it as `mistral-managed` and leaves the
GPU Operator out of the bundle. To label it, generate the recipe from criteria
with `--profile gpuStack=operator-managed` (see
[Generate and inspect](#generate-and-inspect)), then bundle and install. The
next snapshot reads `aicr`.

## Cluster prerequisites

- Kubernetes 1.35.0 or newer.
- A Mistral cluster created with the Network Operator option (assumed in
  both `gpuStack` values).
- For `mistral-managed`, the default: created with the GPU Operator option
  as well. For `operator-managed`: created without it.
- GB300 nodes on Ubuntu, in a node pool of their own.

## Generate and inspect

Mistral nodes are provisioned by Metal3. A snapshot resolves
`service=mistral` when its nodes also carry a non-empty
`mistralcompute.ai/node-pool` label; without one it reports `metal3`.

Earlier AICR releases resolved these clusters as `service: metal3`. A
`--data` overlay keyed on `service: metal3` for a Mistral cluster no longer
matches a snapshot of it: rekey that overlay to `service: mistral`.

```bash
GPU_NODES="feature.node.kubernetes.io/pci-10de.present=true"
aicr snapshot --node-selector "${GPU_NODES}" --output snapshot.yaml
aicr recipe --snapshot snapshot.yaml --intent training --output recipe.yaml
aicr bundle --recipe recipe.yaml --deployer argocd \
  --accelerated-node-selector "${GPU_NODES}" \
  --output ./bundle
```

`--accelerated-node-selector` is required. Without it the GB300 node tuning
selects every node and tolerates every taint, and its bootloader profile
reboots the nodes it tunes, so any non-GB300 node in the cluster would be
retuned and rebooted.

Two labels select the GB300 nodes before any GPU Operator runs:

| Selector | Set by | Selects |
|---|---|---|
| `feature.node.kubernetes.io/pci-10de.present=true` | the NFD of Mistral's Network Operator | every node with an NVIDIA GPU |
| `mistralcompute.ai/node-pool=<pool>` | Mistral, when it provisions the node | one named node pool |

The pool name is specific to your cluster; list the pools with
`kubectl get nodes -L mistralcompute.ai/node-pool`.

Do not select on `nvidia.com/gpu.present`: under `operator-managed` only the
recipe's own GPU Operator sets it, after the node tuning is installed, so the
tuning would match no node at first and then reboot each node with the driver
already running.

For a cluster created without Mistral's GPU Operator, select the opt-in
value when generating the recipe:

```bash
aicr recipe --snapshot snapshot.yaml --intent training \
  --profile gpuStack=operator-managed --output recipe.yaml
```

Criteria-only generation records the provider checks without observing a
cluster:

```bash
aicr recipe --service mistral --accelerator gb300 --os ubuntu \
  --intent training --output recipe.yaml
```

## Qualification scope

This page covers `mistral / gb300 / ubuntu / training`. Deployment and
conformance validation are inherited from the GB300 recipes and run against
whichever GPU Operator is installed; Mistral's installation uses the
`gpu-operator` namespace those checks read. The NVLS benchmark uses the
`gb300/mistral` runtime, which starts from `gb300/generic` and has the same
823 GB/s threshold. The validator applies a 10% tolerance, so a run passes at
740.7 GB/s or more. No driver version is pinned under
`mistral-managed`: Mistral owns that lifecycle.
