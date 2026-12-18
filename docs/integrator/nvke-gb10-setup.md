# NVKE GB10 Setup

The `gb10-nvke-ubuntu-*` recipes target NVKE with DGX Spark nodes: one GB10
GPU per node, on DGX OS (Ubuntu 24.04, arm64) with the NVIDIA driver
pre-installed. Four Preview coordinates:

- `gb10-nvke-ubuntu-training`: two Sparks linked over ConnectX-7. The
  performance phase runs NCCL over that link.
- `gb10-nvke-ubuntu-training-kubeflow`: adds Kubeflow Trainer to the training
  leaf.
- `gb10-nvke-ubuntu-inference`: inference components; the signed validation
  run uses two Sparks.
- `gb10-nvke-ubuntu-inference-dynamo`: adds the Dynamo platform to the
  inference leaf.

## Cluster prerequisites

- Kubernetes 1.34 or newer.
- Sparks that the VXNIP Cluster API provider brings into NVKE carry
  `providerID: vxnip://<machine-uid>`. `aicr snapshot` maps every `vxnip://`
  node to `service: nvke`, as it does NICo's `nico://` on Forge, so a VXNIP
  cluster that does not run NVKE must pass `--service` to `aicr recipe`.
- DGX OS with its NVIDIA driver. GPU Operator's driver is off; the recipes use
  the host driver.
- A CRI-enabled containerd. DGX OS ships a containerd config that disables
  CRI, so replace it with a CRI-enabled one before the Spark joins the cluster.
- Internet access from pods on the Sparks: the NCCL check's workers install
  `openssh-server` when they start. DGX OS ships Docker, which sets the
  iptables `FORWARD` policy to `DROP`. A CNI that routes pod traffic through
  the host, as OVN-Kubernetes does in local gateway mode, then reaches nothing
  off the node. Accept the CNI's host interface in Docker's `DOCKER-USER`
  chain, for example `iptables -I DOCKER-USER -i ovn-k8s-mp0 -j ACCEPT` and the
  same with `-o`, and persist those rules.

## Linking two Sparks

The training leaves deploy `network-operator` with only the RDMA shared device
plugin, and their NCCL check runs RoCE v2 over a direct link between the two
Sparks. NCCL uses the host's RoCE devices and addresses, so pods need no second
network. Prepare both Sparks before deploying:

1. **Cable.** Connect port 1 of each Spark's ConnectX-7 (the `np1` netdevs)
   with one QSFP112 DAC, and leave port 0 uncabled. The DGX Spark user guide
   lists Amphenol NJAAKK-N911 (0.4 m) and NJAAKK0006 (0.5 m), and Luxshare
   LMTQF022-SD-R (0.4 m). Seat each end with the pull tab facing up. A plug
   inserted upside down seats short, and the NIC reports no module: `ethtool`
   shows `Link detected: no (No cable)`.
2. **Keep the ConnectX-7 powered.** DGX OS powers the card off, and removes it
   from the PCI bus, when it finds no cable at boot. Boot with the cable
   attached. To keep the card on without a cable, remove
   `/etc/nvidia/cx7-hotplug-enabled` and reboot.
3. **Addresses.** Port 1 appears as two PCIe functions, each with its own
   netdev and RDMA device: `enp1s0f1np1` and `enP2p1s0f1np1`. Give each
   function an IPv4 address in its own /24, the same /24 for that function on
   both Sparks. RoCE v2 resolves its peer through these addresses.
4. **MTU 9000** on both functions.
5. **ARP.** Both functions share one wire, so a Spark can answer ARP for its
   other function's address, and RoCE v2 then sends to the wrong one. Set
   `arp_ignore=1` and `arp_announce=2` on both functions.
6. **Shared RDMA namespace mode.** Pods reach the host's RoCE devices and GIDs
   only while `rdma system` shows `netns shared`, the Linux default.

With NetworkManager, on the first Spark (use `.12` on the second):

```shell
for spec in enp1s0f1np1:10.20.1 enP2p1s0f1np1:10.20.2; do
  dev=${spec%%:*} net=${spec#*:}
  sudo nmcli connection delete "cx7-$dev" >/dev/null 2>&1 || true
  sudo nmcli connection add type ethernet ifname "$dev" con-name "cx7-$dev" \
    ipv4.method manual ipv4.addresses "$net.11/24" ipv4.never-default yes \
    ipv6.method link-local 802-3-ethernet.mtu 9000 connection.autoconnect-priority 50
  sudo nmcli connection up "cx7-$dev"
done
printf 'net.ipv4.conf.%s.arp_ignore = 1\nnet.ipv4.conf.%s.arp_announce = 2\n' \
  enp1s0f1np1 enp1s0f1np1 enP2p1s0f1np1 enP2p1s0f1np1 | sudo tee /etc/sysctl.d/60-cx7-arp.conf
sudo sysctl -p /etc/sysctl.d/60-cx7-arp.conf
```

`ibdev2netdev` should then show `rocep1s0f1` and `roceP2p1s0f1` as `Up`, and a
`ping -M do -s 8972` to the other Spark's address on each function should pass.

## Generating the bundle

For either inference leaf, generate the bundle with a ClusterIP gateway.
NVKE provisions no LoadBalancer:

```shell
aicr bundle -r recipe.yaml -o bundle \
  --set agentgateway:serviceType=ClusterIP
```

If the control plane sees a GPU, first label it as described in
[A control plane that sees a GPU](#a-control-plane-that-sees-a-gpu) and add the
worker selectors. With an amd64 control plane and arm64 Spark workers, use:

```shell
aicr bundle -r recipe.yaml -o bundle \
  --set agentgateway:serviceType=ClusterIP \
  --accelerated-node-selector kubernetes.io/arch=arm64 \
  --set-json 'nvsentinel:global.nodeSelector={"kubernetes.io/arch":"arm64"}'
```

For an arm64 control plane, use the worker labels from that section instead
of the architecture selector. See
[External address for the gateway](nvke-vera-rubin-nvl72-setup.md#external-address-for-the-gateway)
for gateway access options.

## Validating

On two Sparks, the training leaves' performance phase runs
`nccl-all-reduce-bw-net`: two
workers, one GB10 each, each requesting `rdma/hca_shared_devices_a`. Before it
creates the TrainJob, a preflight fails when that resource is not allocatable,
in the same positive count, on both Sparks. In each rank, a precheck pins NCCL
to the ACTIVE RoCE devices and their RoCE v2 IPv4 GID, and fails with the cause
when either is missing, or when only one RoCE device is ACTIVE, as when one of
the linked port's two PCIe functions is down. It uses every ACTIVE RoCE device,
so a second cabled port needs addresses in subnets the peer shares, or must stay
down.

The `>= 20` GB/s floor comes from a run on two Sparks with NGC PyTorch 25.11:
24.11 GB/s busbw at 16 GiB, with NCCL using both PCIe functions.

On one Spark, the training leaves cannot run the performance phase: the NCCL
check needs two GPU nodes. Validate with `--phase deployment --phase
conformance`, with the ConnectX-7 kept powered as in step 2 under
[Linking two Sparks](#linking-two-sparks). The RDMA shared device plugin
advertises `rdma/hca_shared_devices_a` without a cable, so `expected-resources`
finds the RDMA fabric. To confirm, check that `kubectl describe node` shows
`rdma/hca_shared_devices_a` under `Allocatable` with a non-zero count. If DGX OS
has removed the ConnectX-7, no node carries the ConnectX-7 label, so the
NicClusterPolicy never reports ready and `expected-resources` fails on the
missing RDMA fabric. In that case, build the bundle without `--readiness-hooks`,
and validate with `--skip-check expected-resources`.

## A control plane that sees a GPU

A control plane on a machine with its own NVIDIA GPU, or in a VM with a GPU
passed through, can see that GPU on its PCI bus. NFD then reports it, and GPU
Operator labels the control-plane node `nvidia.com/gpu.present=true`. Keep the
GPU components off that node. With an amd64 control plane, select the Sparks by
architecture:

```shell
CP_NODE="my-control-plane-node"  # replace with the control plane's node name
kubectl label node "${CP_NODE}" nvidia.com/gpu.deploy.operands=false
aicr bundle -r recipe.yaml -o bundle \
  --accelerated-node-selector kubernetes.io/arch=arm64 \
  --set-json 'nvsentinel:global.nodeSelector={"kubernetes.io/arch":"arm64"}'
```

With an arm64 control plane, label the Sparks instead and pass that label to
both selectors. NVSentinel's node agents follow `global.nodeSelector`, not
`--accelerated-node-selector`, and tolerate every taint, so they need their own
selector. The validators count only nodes with allocatable `nvidia.com/gpu`, so
such a control plane does not enter the NCCL check.

## Inference validation environment

Signed evidence for both inference leaves was collected on NVKE Kubernetes
v1.36.3 with two DGX Spark workers and an amd64 control plane. The plain
inference leaf passed 4 deployment and 7 conformance checks; the Dynamo leaf
passed 4 deployment and 8 conformance checks. That evidence predates the
Dynamo leaf's performance phase, and the plain inference leaf declares none.
The gateway was configured as described in
[Generating the bundle](#generating-the-bundle) and tested from inside the
cluster.

The Dynamo leaf's performance phase runs `inference-perf`: Dynamo serves
Qwen/Qwen3-8B from one vLLM worker, and AIPerf sends it 256 concurrent
requests. The check pins its workers to one node, so it measures one Spark's
GPU. The `>= 1600` tokens/s and `<= 2000` ms TTFT p99 gates come from a run on
two Sparks that measured 2,212 tokens/s and 1,146 ms.

GB10's GPU memory is the Spark's unified system memory. At vLLM's default
memory share the worker reserves most of it for KV cache and is OOM-killed, so
the recipe sets `inference-gpu-memory-utilization` to `"0.5"`.

By default the check caches the model on a 100Gi PersistentVolumeClaim, which
needs a StorageClass: the default, or one named by
`inference-model-cache-storage-class`. On a Spark cluster with no StorageClass,
turn the cache off. Each worker then downloads the model, about 16 GB, within
the workload-ready window, which defaults to 10 minutes. On a first run that
window also covers pulling the vLLM runtime image, about 11 GB:
`nvcr.io/nvidia/ai-dynamo/vllm-runtime` at the recipe's `dynamo-platform`
version. The check holds one watch for the whole window, and the API server can
close a watch after 30 minutes, so keep the window at 30 minutes or less. On a
slow link, pull the runtime image onto each Spark first; 30 minutes then covers
the model download over a link of about 15 MB/s. Keep the entry's `timeout`
about 45 minutes above the window, for the phases that follow it. Both are set
by an entry that replaces the embedded one, as described in
[Overriding Embedded Validators](validator-extension.md#overriding-embedded-validators).
The directory also needs a `registry.yaml`; see
[the minimal stub](data-extension.md#registryyaml-is-required).

```yaml
# my-data/validators/catalog.yaml
apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
metadata:
  name: aicr-validators
  version: "1.0.0"
validators:
  - name: inference-perf
    phase: performance
    description: "Verify inference throughput and TTFT p99 meet thresholds using AIPerf"
    image: ghcr.io/nvidia/aicr-validators/performance:latest
    timeout: 75m
    args: ["inference-perf"]
    env:
      - name: AICR_INFERENCE_PERF_MODEL_CACHE_SIZE
        value: "off"
      - name: AICR_INFERENCE_PERF_WORKLOAD_READY_TIMEOUT
        value: "30m"
```

This entry keeps `image` at `:latest`, the exception to the explicit-tag rule in
[Image Requirements](validator-extension.md#image-requirements). A release build
of aicr rewrites `:latest` to its own `vX.Y.Z` image, and a build with a valid
commit rewrites it to `sha-<commit>`; both images support
`inference-gpu-memory-utilization`. A development build without a valid commit
keeps `:latest`, and `AICR_VALIDATOR_IMAGE_TAG` replaces any tag: there, use a
published image that includes the setting. An older image ignores it, and the
worker is OOM-killed again.

Pass the directory with `--data my-data` to `aicr recipe`, `aicr bundle` and
`aicr validate`.

## Known gaps

- DGX Spark has no GPUDirect RDMA or GDRCopy, so NCCL stages RoCE traffic
  through host memory.
- One Spark cannot run the training leaves' performance phase.
