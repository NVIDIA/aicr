# NVKE L40S Setup

The `l40s-nvke-ubuntu-training` and `l40s-nvke-ubuntu-inference` recipes target
NVKE (NVIDIA Kubernetes Engine) on x86 L40S hosts: Lenovo ThinkSystem SR675 V3
OVX bare metal with eight L40S GPUs, provisioned by the LaunchLayer Cluster API
provider, running Ubuntu 24.04 with the 6.8 `-nvidia` kernel. Both are Preview
coordinates.

> **Not yet installed on hardware.** The host facts and the rail layout below
> come from an `aicr snapshot --discover-network` of a cluster with nothing
> deployed. Everything the recipes install is carried over from
> [NVKE GB200](nvke-gb200-setup.md) and is unverified here; refer to
> [Known gaps](#known-gaps).

## Cluster prerequisites

- Kubernetes 1.34 or newer.
- Nodes carry `providerID: launchlayer://<vpc-id>/instance/<instance-id>`.
  `aicr snapshot` maps that scheme to `service: nvke`, so
  `aicr recipe --snapshot` selects these recipes without `--service`.
- Nothing GPU- or fabric-related is pre-installed: no GPU driver, no NFD, no
  Network Operator. GPU Operator installs the driver, toolkit and GDRCopy.
- The primary CNI is OVN-Kubernetes on the host's inbox `mlx5_core`, and the
  node image ships containerd 2.3. The [DOCA-OFED](nvke-gb200-setup.md#never-install-doca-ofed-on-these-nodes)
  and [containerd](nvke-gb200-setup.md#containerd-configuration) sections of the
  GB200 page apply unchanged.
- East-west fabric: four single-port ConnectX-7 NDR400 InfiniBand adapters per
  host (`mlx5_1` to `mlx5_4`, PCI `0000:07:00.0`, `0000:08:00.0`,
  `0000:87:00.0`, `0000:88:00.0`), two per NUMA node. `mlx5_ib` and `ib_core`
  are loaded; `rdma_ucm`, `ib_umad` and `ib_ipoib` are not, so there are no
  IPoIB netdevs until the recipe's `rdma-modules` loads them.
- SR-IOV enabled in the adapters' firmware with `NUM_OF_VFS` of at least 16,
  and the InfiniBand link type, are host prerequisites: the recipe makes no
  firmware changes.

## What differs from GB200

Both leaves reuse the GB200 NVKE Network Operator values and `NicClusterPolicy`
and follow [SR-IOV InfiniBand](nvke-gb200-setup.md#sr-iov-infiniband) and
[rdma-modules and node tainting](nvke-gb200-setup.md#rdma-modules-and-node-tainting).
The differences:

- **Rail root devices.** `sriov-ib-networks` uses its own manifest
  (`nvke-l40s.yaml`) with this host's four PCI addresses.
- **No `NVreg_GrdmaPciTopoCheckOverride`.** The GB200 leaf sets it for that
  tray's PCIe topology. Nothing has measured DMA-BUF attach on this host, so
  the L40S leaves leave the driver's default.
- **Control planes on GPU hosts.** An L40S NVKE control plane can run on the
  same SR675 hardware. Those nodes then carry the four rails and the
  `feature.node.kubernetes.io/rdma.available` label, so the SR-IOV node
  policies select them. `rdma-modules` still excludes control-plane nodes.
- **The inference leaf keeps the east-west stack.** The other NVKE inference
  leaves drop the Network Operator, `sriov-ib-networks` and `rdma-modules`;
  `l40s-nvke-ubuntu-inference` ships all three.

## Generate and validate

```bash
GPU_NODE_SELECTOR="kubernetes.io/hostname=gpu-node-1"  # replace with a label on your GPU node
aicr snapshot --node-selector "${GPU_NODE_SELECTOR}" --privileged --output snapshot.yaml
aicr recipe --snapshot snapshot.yaml --intent training --output recipe.yaml
aicr validate --recipe recipe.yaml --snapshot snapshot.yaml --no-cluster  # constraints only, before install
aicr bundle --recipe recipe.yaml --output ./bundle
```

A cluster with nothing installed has no `nvidia.com/gpu.present` label; select
the GPU node by a label it does carry, such as `kubernetes.io/hostname`.

For `--intent inference`, NVKE provisions no LoadBalancer controller. Without a
bare-metal load balancer, build the bundle with
`--set agentgateway:serviceType=ClusterIP`.

## Known gaps

- Neither leaf has been installed on an L40S NVKE cluster. No evidence exists.
- `numVfs: 16` is assumed from GB200. It fails if the adapters' firmware
  `NUM_OF_VFS` is lower.
- No performance floor: nothing has measured NCCL over these rails.
- Whether GPUDirect RDMA attaches over DMA-BUF without the topology override is
  unmeasured.
- The effect of the SR-IOV node policies on control-plane nodes that share the
  GPU hardware is untested.
- The north-south uplink was not characterised: NIC discovery returned only the
  four ConnectX-7 rails.
- No `kubeflow` or `dynamo` platform leaves.
