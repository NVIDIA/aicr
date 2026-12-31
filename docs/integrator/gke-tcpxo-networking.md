# GKE TCPXO Networking Prerequisites

For the **H100 GKE COS training** recipes (`h100-gke-cos-training*`, on `a3-megagpu-8g` nodes), GPUDirect TCPXO enables high-speed inter-node GPU communication on GKE. Without it, the NVIDIA Collective Communications Library (NCCL) falls back to TCP (~4 GB/s vs ~340 GB/s with TCPXO).

> **A100 (a2) exception:** the `a100-gke-cos-training*` recipes intentionally omit the `gke-nccl-tcpxo` component — GPUDirect TCPXO targets H100 `a3-megagpu-8g` nodes, not the A100 `a2-highgpu`/`a2-ultragpu` machine family. The prerequisites below do **not** apply to A100 GKE recipes, and the generated A100 bundle does not install the TCPXO DaemonSets.

## Infrastructure Prerequisites

GKE clusters must have multi-NIC networking configured before deploying AICR bundles:

- Multi-NIC networking enabled (8 GPU NICs per a3-megagpu-8g node)
- `Network` + `GKENetworkParamSet` CRs configured for GPU NICs (cluster-specific, not managed by AICR)
- `nccl-tcpxo-installer` DaemonSet on GPU nodes (included in AICR bundle)
- `nri-device-injector` DaemonSet on GPU nodes (included in AICR bundle)

The last two ship in the AICR bundle. The first two are **cluster provisioning**
— AICR detects them but does not create them.

### Provisioning multi-NIC networking

These four steps are ordered. Step 2 is the one that cannot be undone later;
steps 3 and 4 must both complete before any TCPXO workload — or `aicr validate` —
will work.

1. **Create the VPCs and subnets** — one dedicated VPC + subnet per GPU NIC,
   eight in total, in the cluster's region.
2. **Create the cluster** with `--enable-multi-networking`, plus its two
   prerequisites `--enable-dataplane-v2` and `--enable-ip-alias`.
3. **Create the GPU node pool** on an `a3-megagpu-8g` machine type with
   `--enable-gvnic`, attaching the eight VPC/subnet pairs as repeated
   `--additional-node-network` entries, one per pair, each in the form
   `network=NETWORK,subnetwork=SUBNET`.
4. **Apply the `Network` and `GKENetworkParamSet` CRs** — one pair per GPU NIC,
   binding each additional node network into the cluster so pods can reference
   it by name. **Each `Network` name must contain `gpu-nic`** — for example
   `gpu-nic-0` through `gpu-nic-7`, optionally with a cluster prefix such as
   `aicr-demo2-gpu-nic-0`. The paired `GKENetworkParamSet` is referenced by the
   `Network` through `spec.parametersRef`, so its own name is unconstrained.

> **The `gpu-nic` naming is a requirement, not a convention.** AICR discovers
> these networks by matching `gpu-nic` in the `Network` object's
> `metadata.name` — both the `gke-gpu-nic-networks` deployment check and the
> NCCL benchmark's own interface mapping. Google's sample manifests name the
> Device networks `vpc1`–`vpc8`; applied verbatim those are invisible to AICR,
> and the deployment check reports 0 of 8 on a cluster that is otherwise
> correctly provisioned. Rename them when following that procedure.
>
> Beyond containing `gpu-nic`, the exact names are yours to choose — but the
> workload annotation below must reference the names your cluster actually has.
> The example there uses `gpu-nic0`–`gpu-nic7`; if you provisioned
> `gpu-nic-0`–`gpu-nic-7`, use those instead.

> **Multi-networking cannot be enabled after cluster creation.** `--enable-multi-networking`
> is a create-time flag; there is no `gcloud container clusters update` equivalent,
> so a cluster created without it must be **recreated**. Steps 3 and 4, by
> contrast, can be done on an existing multi-networking cluster — a node pool can
> be added later, and the CRs can be applied at any point.

AICR installs the TCPXO DaemonSets and detects the CRs; it does not provision any
of this networking. These steps are a summary of the prerequisite AICR depends
on, not a complete provisioning runbook — for the full procedure, including the
per-VPC firewall rules and the supported GKE version floors, follow Google's
[GPUDirect and multi-networking guide](https://cloud.google.com/kubernetes-engine/docs/how-to/gpu-bandwidth-gpudirect-tcpx).

Completing steps 1–3 without step 4 is the failure mode worth knowing: the VMs
come up with all nine NICs attached (the node's primary interface plus the eight
GPU NICs) and the AICR TCPXO DaemonSets roll out cleanly, but with no `Network`
objects bound into the cluster no pod can reference a GPU NIC and TCPXO cannot
function.

### Verifying

```shell
kubectl get network.networking.gke.io
```

Expect eight GPU NIC entries (plus the `default` network). Match on the
`gpu-nic` substring rather than an exact name: the rest of each name is chosen
at provisioning time and may carry a local prefix, such as
`aicr-demo2-gpu-nic-0`.

Fewer than eight means the prerequisite is incomplete. AICR's
`gke-gpu-nic-networks` deployment check asserts this same count, so
`aicr validate --phase deployment` reports the shortfall by name rather than
letting it surface later as a performance-phase abort with no bandwidth number.

**Important:** The GPU node pool must be provisioned with only the 8 GPU NIC
networks (`gpu-nic-0` through `gpu-nic-7`). Do **not** include a gVNIC additional
network — it takes one of the GPU NIC PCI slots, leaving only 7/8 GPUs
available for TCPXO. This is distinct from the `--enable-gvnic` node-pool flag,
which selects the gVNIC driver and **is** required: pass the flag, but do not add
a ninth `--additional-node-network` entry for it.

### What the deployment checks verify

Beyond the name count above, two deployment-phase checks gate on the fabric
actually being usable, not just nameable:

- **`gke-gpu-nic-networks`** verifies each `gpu-nic*` Network reports
  `Ready=True` and `ParamsReady=True` (an intact `GKENetworkParamSet` binding),
  and requires **at least eight** to be healthy and bound. A leftover Network
  beyond the ready eight (for example from a deleted pool) does not fail the
  cluster. Verify a Network's state with:

  ```shell
  NETWORK="gpu-nic-0"  # replace with the gpu-nic Network to inspect
  kubectl get network.networking.gke.io "${NETWORK}" -o jsonpath='{.status.conditions}'
  ```

- **`gke-gpu-nic-topology`** (sibling) reads each a3 GPU node's
  `networking.gke.io/nic-info` annotation and fails on gVNIC displacement,
  detected three ways: an interface beyond `eth0`–`eth8`, fewer than 8 of
  `eth1`–`eth8` mapped, or — via a join with `networking.gke.io/north-interfaces`
  — a GPU NIC interface that maps to a non-GPU-NIC Network (the uniform case:
  one gVNIC plus seven GPU NICs present `eth0`–`eth8` on every node, invisible
  to name/PCI alone). A node with no annotation counts as unverified; a node
  with a present-but-unparseable annotation fails the check. When no node can
  be verified, the check Skips and records coverage counts (nodes validated /
  total). Verify a node's mapping with:

  ```shell
  NODE="gke-my-cluster-a3-mega-pool-1a2b3c4d-x7k2"  # replace with the GPU node name
  kubectl get node "${NODE}" -o jsonpath='{.metadata.annotations.networking\.gke\.io/nic-info}'
  ```

## The shipped `torch-distributed-tcpxo` runtime

On the `h100-gke-cos-training-kubeflow` recipe, AICR ships a pre-wired
`ClusterTrainingRuntime` named `torch-distributed-tcpxo` (a sibling of
`torch-distributed`, which stays as it is). It carries the annotations,
native sidecar, volumes, `IPC_LOCK`, and the complete versioned NCCL
configuration set — the entire wiring described in the next section — so a
TrainJob references it by name and supplies no fabric configuration at all:

```yaml
spec:
  runtimeRef:
    name: torch-distributed-tcpxo
    apiGroup: trainer.kubeflow.org
    kind: ClusterTrainingRuntime
```

**The network names are a required recipe-generation input.** The eight names
are cluster-specific and AICR has no cluster access at generation time, so
they are recorded in the recipe (`configuration.gke.tcpxoInterfaces`),
auditable and provenance-visible. Generation fails closed without them:

```shell
aicr recipe --service gke --accelerator h100 --os cos --intent training --platform kubeflow \
  --gke-tcpxo-interfaces eth1=aicr-demo2-gpu-nic-0,eth2=aicr-demo2-gpu-nic-1,eth3=aicr-demo2-gpu-nic-2,eth4=aicr-demo2-gpu-nic-3,eth5=aicr-demo2-gpu-nic-4,eth6=aicr-demo2-gpu-nic-5,eth7=aicr-demo2-gpu-nic-6,eth8=aicr-demo2-gpu-nic-7
```

or in an AICRConfig:

```yaml
spec:
  recipe:
    configuration:
      gke:
        tcpxoInterfaces:
          - {interfaceName: eth1, network: aicr-demo2-gpu-nic-0}
          # ... eth2..eth8
```

The mapping is an ordered list of explicit `interfaceName` → Network pairs —
the interface key, not the list position, binds a network to `ethN`. Take the
mapping from whoever provisioned the cluster (its `GKENetworkParamSet` /
provisioning configuration); enumerating Network names shows what exists but
not which one binds each interface. The value is validated as eight unique
interfaces mapped to eight unique networks. It cannot be changed at bundle
time: `--set`/`--set-json`/`--set-file`/`--dynamic`
paths intersecting `kubeflow-trainer:tcpxoInterfaces` are rejected, and the
bundle fails if the final resolved value disagrees with what the recipe
records. (This is ownership enforcement, not the profile lock — the lock is
unavailable to this value, see issue #2296.) One gap remains open by design:
editing the generated artifact *after* AICR produced it is not yet detected
at validation time — that recipe-versus-deployed comparison is #2297's
work, tracked separately.

**Re-bundling a pre-existing recipe:** the obligation follows the
declaration. Recipes generated before this runtime existed do not declare
its manifest, so they bundle exactly as before — no runtime, no required
input. Only a recipe whose kubeflow-trainer component attaches the
`torch-distributed-tcpxo` manifest must record the mapping: generation fails
closed without it, and a hand-edited recipe that adds the manifest without
the configuration is rejected at bundle time. (Recipe *loading* does not
fail closed on this shape — the metadata store's coherence check also serves
catalog introspection paths that never deploy, so the enforcement lives at
generation and bundling, where artifacts are produced.)

**Residual limitation, stated plainly:** the runtime is an opt-in sibling —
workloads that keep referencing `torch-distributed` get TCP as before, and
nothing points them at the fabric runtime. Discoverability is a doc concern,
not a behavioral one.

## Workload Pod Configuration (NRI Profile)

The NRI profile mounts the host's `/sys` and `/proc/sys` into the TCPXO daemon
container, giving it PCI sysfs visibility without `hostNetwork`. This preserves
pod networking (DNS, network policies, service mesh compatibility).

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: my-workload
  annotations:
    # NRI device injection for tcpxo-daemon GPU access
    devices.gke.io/container.tcpxo-daemon: |
      - path: /dev/nvidia0
      - path: /dev/nvidia1
      - path: /dev/nvidia2
      - path: /dev/nvidia3
      - path: /dev/nvidia4
      - path: /dev/nvidia5
      - path: /dev/nvidia6
      - path: /dev/nvidia7
      - path: /dev/nvidiactl
      - path: /dev/nvidia-uvm
      - path: /dev/dmabuf_import_helper
    # Multi-NIC mapping (network names are cluster-specific)
    networking.gke.io/default-interface: eth0
    networking.gke.io/interfaces: |
      [{"interfaceName":"eth0","network":"default"},
       {"interfaceName":"eth1","network":"gpu-nic0"},
       {"interfaceName":"eth2","network":"gpu-nic1"},
       {"interfaceName":"eth3","network":"gpu-nic2"},
       {"interfaceName":"eth4","network":"gpu-nic3"},
       {"interfaceName":"eth5","network":"gpu-nic4"},
       {"interfaceName":"eth6","network":"gpu-nic5"},
       {"interfaceName":"eth7","network":"gpu-nic6"},
       {"interfaceName":"eth8","network":"gpu-nic7"}]
spec:
  hostNetwork: false
  containers:
    - name: tcpxo-daemon
      image: us-docker.pkg.dev/gce-ai-infra/gpudirect-tcpxo/tcpgpudmarxd-dev:v1.0.21
      securityContext:
        capabilities:
          add: [NET_ADMIN, NET_BIND_SERVICE]
      volumeMounts:
        - name: nvtcpxo-libraries
          mountPath: /usr/local/nvidia
          readOnly: true
        - name: nvtcpxo-sys
          mountPath: /hostsysfs
        - name: nvtcpxo-proc-sys
          mountPath: /hostprocsysfs
      env:
        - name: LD_LIBRARY_PATH
          value: /usr/local/nvidia/lib64
    - name: workload
      # ... your training container
      volumeMounts:
        - name: nvtcpxo-aperture-devices
          mountPath: /dev/aperture_devices
  volumes:
    - name: nvtcpxo-libraries
      hostPath:
        path: /home/kubernetes/bin/nvidia
    - name: nvtcpxo-sys
      hostPath:
        path: /sys
    - name: nvtcpxo-proc-sys
      hostPath:
        path: /proc/sys
    - name: nvtcpxo-aperture-devices
      hostPath:
        path: /dev/aperture_devices
```

Key properties:
- `hostNetwork: false` — workloads get proper pod networking
- `privileged: false` — tcpxo-daemon uses only `NET_ADMIN` and `NET_BIND_SERVICE`
- `/sys` mounted as `/hostsysfs` — provides PCI sysfs visibility for GPU enumeration
- `/proc/sys` mounted as `/hostprocsysfs` — allows kernel network tuning
- NRI annotations inject GPU devices and multi-NIC interfaces
- Requires NRI device injector DaemonSet deployed on GPU nodes

Running a **Kubeflow TrainJob** rather than a bare Pod? A TrainJob cannot add
the `tcpxo-daemon` sidecar, so the wiring must live in a runtime. On an
AICR-generated bundle for this recipe family you do not author one: reference
the shipped `torch-distributed-tcpxo` `ClusterTrainingRuntime` (see above).
To hand-author a `TrainingRuntime` — a bundle you did not generate, or a
shape the shipped runtime does not cover — see
[Attaching a Training Workload to the Cluster Fabric](../user/fabric-attached-training.md).

See [`demos/workloads/training/gke-nccl-test-tcpxo.yaml`](https://github.com/NVIDIA/aicr/blob/main/demos/workloads/training/gke-nccl-test-tcpxo.yaml) for a complete 2-node NCCL benchmark example (pinned to the same coupled pair the recipe ships, plugin `v1.0.15` with daemon `v1.0.21`).

## NCCL Plugin Version Matching

Google publishes the plugin installer and the `tcpxo-daemon` sidecar as a
**coupled release pair**. Running a mismatched pair is unsupported. The pair
AICR currently ships is:

| Component | Image | Version |
|---|---|---|
| Plugin installer (DaemonSet, cluster-side) | `nccl-plugin-gpudirecttcpx-dev` | `v1.0.15` |
| Sidecar (workload-side) | `tcpgpudmarxd-dev` | `v1.0.21` |

Check what your cluster actually runs:

```shell
kubectl get ds nccl-tcpxo-installer -n kube-system \
  -o jsonpath='{.spec.template.spec.initContainers[?(@.name=="nccl-tcpxo-installer")].image}'
```

Then set your workload's `tcpxo-daemon` image to the daemon version paired with
it, per [Google's release notes][tcpxo-releases].

**Upgrade in order:** upgrade the plugin installer first, then the workload's
daemon. Google also advises that workloads should not be running while the
installer is upgraded. This is a sequence, not a statement that a mismatched
pair is supported to run.

**Bumping the pair in AICR:** NVCRE's `pkg/catalog/tcpxo.go` at the NVCRE
version AICR pins must already map the new plugin release exactly; if it does
not, bump NVCRE first, because the closure tool has no fallback. Then:

1. Move the installer image and every daemon pin. Pin the installer and the
   daemon each by the new tag and the digest that tag resolves to on Google's
   registry, checked independently: the tests compare tags and check both
   digests for consistency across AICR's files, but none resolves a tag. The
   daemon in the kubeflow-trainer `torch-distributed-tcpxo` runtime manifest
   must stay pinned by digest (`tcpgpudmarxd-dev:<tag>@sha256:<digest>`),
   because the closure takes the daemon's digest from it. If you change that
   manifest's template actions, check the change cannot alter which image a
   container runs, then update its shape in `gatedPinFiles`
   (`tools/nvcre-closure/tcpxo.go`) and `tcpxoRuntimeShape`
   (`recipes/gke_tcpxo_pairing_test.go`). In the same manifest, bring the
   GPUDirect-TCPXO NCCL variables in the `env` block to the set Google's
   release notes give for the new pair, keeping the two AICR additions
   (`LD_LIBRARY_PATH` and `NCCL_FASTRAK_LLCM_DEVICE_DIRECTORY`) and
   `NCCL_DEBUG=WARN` unless you revalidate them, and update every comment in
   the manifest that names the pair. Update the release the comment on
   `ctrfFabricEnvNames` in `pkg/evidence/redact/redact.go` names, and if a
   variable name is added or removed, make the same change to that list. If the
   release renames or drops `NCCL_FASTRAK_IFNAME` or `NCCL_SOCKET_IFNAME`, also
   update `checkShippedWorkerBaseline` in
   `validators/performance/nccl_derived_runtime.go`, which rejects a runtime
   without them, and its tests, `TestCTRFBoundsRuntimeProvenance` in
   `pkg/evidence/redact/redact_test.go`,
   `TestTCPXORuntimeRendersRecordedMapping` in
   `recipes/gke_tcpxo_pairing_test.go`, and the redaction example in
   `docs/contributor/validator.md` that names `NCCL_FASTRAK_IFNAME`.
2. In `recipes/gke_tcpxo_pairing_test.go`, add the new pair to
   `gkeTCXOPluginToDaemonPair` and the release's NCCL and training images to
   `gkeTCPXOProfileWorkloadImage`, and update the daemon tag
   `TestTCPXORuntimeRendersRecordedMapping` expects. Update the real-manifest
   rows of `TestPinnedTCPXOPlugin` and `TestGatedPins` in
   `tools/nvcre-closure/tcpxo_test.go`, and move the plugin and daemon in
   `demos/workloads/training/gke-nccl-test-tcpxo.yaml`.
3. Run `make nvcre-closure`, `make bom-docs` and `make update-goldens` (the
   stock-render golden records both manifests' digests); review the golden's
   diff before committing it.
4. In `.github/workflows/vuln-scan-images.yaml`, give every image the
   regenerated `workload-images-gcp.yaml` records a `closure: nvcre` leg with
   the settings the comment above those legs lists, and remove legs whose image
   no closure records any more. Move the NCCL plugin installer's leg to the new
   installer pin, keeping its `large` and `timeout_minutes` and adding no
   `closure`. Each leg's `name` carries its tag, so change both together. The
   daemon and installer legs belong in the `scan-google` job, the only one that
   logs in to Google's registry.
5. Update every mention of the pair on this page (the NRI Pod example, the
   demo sentence, the pair table above and the benchmark note) and the docs
   that name the release the gcp closure covers: `docs/user/air-gap-mirror.md`,
   `docs/user/validation.md`, `docs/user/component-catalog.md` and
   `docs/contributor/validator.md`.
6. Commit the regenerated `recipes/components/nvcre/workload-images-gcp.yaml`
   and `docs/user/container-images.md` with the rest.

`make test` catches a missed installer or daemon tag in step 1, and a missed
step 2, 3 (the closure) or 4, but not whether the installer and daemon digests
belong to the new tags, the NCCL `env` block or `ctrfFabricEnvNames` in step 1,
or step 5:
`TestGKETCPXODaemonPluginPairing`, `TestGKETCPXOClosureMatchesInstaller` and
`TestGKETCPXOClosureHoldsProfileImages` compare the closure with the pins and
tables, the `tcpxo_test.go` rows read the real manifests, and
`TestWeeklyScanCoversWorkloadClosures` compares the scan legs with every
closure and with the installer pin. Nothing at PR time checks that
`make bom-docs` ran, that the two digests, the `env` block and
`ctrfFabricEnvNames` match the new release, or that the docs in step 5 moved.

[tcpxo-releases]: https://github.com/GoogleCloudPlatform/container-engine-accelerators/blob/master/gpudirect-tcpxo/README.md

## Running the NCCL Benchmark

### Automated (recommended): `aicr validate`

The GKE H100 training recipe (`h100-gke-cos-training`) already selects the
automated `nccl-all-reduce-bw` performance check (floor `>= 300` GB/s), so the
benchmark is fully driven for you:

```shell
aicr validate --recipe recipes/overlays/h100-gke-cos-training.yaml \
  --phase performance
```

That base recipe ships TCPXO but no runtime, so it measures the validator's
own fixture and labels the result `runtimeSource: cluster-capability`.

On a recipe that ships the `torch-distributed-tcpxo` runtime
(`h100-gke-cos-training-kubeflow`), the performance validator does not measure
a fixture of its own. Before creating anything it verifies **recipe → deployed →
cluster**: the recipe's recorded `configuration.gke.tcpxoInterfaces` must equal
the mapping on the deployed `ClusterTrainingRuntime` exactly and in order, and
every network that mapping selects must exist on the cluster. It then derives
the benchmark runtime from the deployed one — copying the worker pod template
wholesale (metadata and spec), re-applying only the benchmark's own worker
`image`, `command`, `args`, `resources`, `terminationMessagePolicy`, and
`readinessProbe`, and
merging volumes and mounts additively, so the workers run under the shipped
NCCL environment rather than the fixture's — and labels the result
`runtimeSource: delivered-artifact`. A mismatch in either comparison fails the
run rather than being recorded; a divergent deployed artifact is a finding,
never something validation repairs.

```shell
aicr validate --recipe recipes/overlays/h100-gke-cos-training-kubeflow.yaml \
  --phase performance
```

The validator runs the all-reduce sweep over the validator-fixed `1K`–`16G`
message-size range and asserts the busBW floor. It deploys the
`TrainingRuntime` (`validators/performance/testdata/h100/gke/runtime.yaml`)
**plus** the shared `TrainJob` (`validators/performance/testdata/trainjob.yaml`)
that actually launches the worker Pods. The runtime template carries the GKE
multi-NIC and NRI device annotation keys (`networking.gke.io/interfaces` and
`devices.gke.io/container.tcpxo-daemon`) as `${...}` placeholders, and the
validator **discovers and substitutes their concrete values dynamically** at
apply time — the interface list from the cluster's discovered GPU NIC networks
and the NRI device annotation sized to the per-node GPU count. Because those
values are resolved at runtime, the framework manifest cannot be reproduced by a
plain `kubectl apply` / `envsubst` of `runtime.yaml` alone, so running the
framework path by hand is not supported. Use `aicr validate` for the
framework-equivalent benchmark.

**Prerequisites:** the automated check needs at least **2 schedulable GPU nodes**
with allocatable GPUs — the all-reduce measures East-West fabric between nodes.
The validator counts *discovered* schedulable GPU nodes: with fewer than 2 it
returns a successful *skipped* result without measuring bandwidth. The selected
nodes also need **free** GPU capacity (the TrainJob places a full GPU node per
worker); if the GPUs are already occupied the workers stay Pending and the check
times out — it does not skip. If Kubeflow Trainer is not already installed, the validator
downloads and installs it from GitHub, then removes it afterward, so the
validator environment needs GitHub egress. See
[Validation](../user/validation.md) for choosing the installed release.

### Manual standalone benchmark

To exercise the GPUDirect TCPXO data path directly with raw Pods and a TCPXO
daemon sidecar (independent of the validator framework — useful for debugging),
use the standalone demo manifest. Each pod runs a `tcpxo-daemon` sidecar
(manages the GPUDirect TCPXO data path) plus the `nccl-test` container.

NRI profile (recommended, no `hostNetwork`):

```shell
kubectl create ns nccl-test
# Note: this manifest is pinned to the v1.0.15 / v1.0.21 pair, matching the
# installer the recipe deploys. If your cluster runs a different installer
# version, update both images to that cluster's pair before applying.
kubectl apply -f demos/workloads/training/gke-nccl-test-tcpxo.yaml -n nccl-test

# Wait for pods to be 2/2 Running
kubectl get pods -n nccl-test -o wide -w

# Trigger the AllReduce benchmark from host-1
kubectl exec nccl-test-host-1 -n nccl-test -c nccl-test -- bash -c '
  /scripts/init_ssh.sh nccl-host-1 nccl-host-2 &&
  pushd /scripts && /scripts/gen_hostfiles.sh nccl-host-1 nccl-host-2 && popd &&
  DATA_MIN=1K DATA_MAX=16G BENCHMARK=all_reduce_perf NHOSTS=2 \
    NCCL_LIB_DIR="/usr/local/nvidia/lib64" LD_LIBRARY_PATH="/usr/local/nvidia/lib64" \
    /scripts/demo-run-nccl-test-tcpxo-via-mpi.sh'

# Expected: ~340 GB/s busBW at 16 GB (AllReduce), ~100 GB/s avg
# Clean up
kubectl delete ns nccl-test
```

### Interpreting results

| Metric | Without TCPXO | With TCPXO |
|--------|--------------|------------|
| AllReduce busBW (16 GB) | ~4 GB/s | ~340 GB/s |
| AllReduce avg busBW | ~4 GB/s | ~100 GB/s |

## Troubleshooting

### RxDM detects 7/8 GPUs

If RxDM reports `Number of GPUs detected 7 is not equal to the actual number of GPUs 8`, check the GPU node pool's additional network configuration:

```shell
POOL="a3-mega-pool"       # replace with the GPU node pool name
CLUSTER="my-cluster"      # replace with your GKE cluster name
REGION="us-central1"      # replace with the cluster region
PROJECT="my-gcp-project"  # replace with your GCP project ID

gcloud container node-pools describe "${POOL}" \
  --cluster "${CLUSTER}" --region "${REGION}" --project "${PROJECT}" \
  --format="yaml(networkConfig.additionalNodeNetworkConfigs)"
```

If a **gVNIC network** appears in the list, it is taking a GPU NIC PCI slot. Remove the gVNIC from the node pool and reprovision the GPU nodes.

You can also verify the node NIC mapping:

```shell
NODE="gke-my-cluster-a3-mega-pool-1a2b3c4d-x7k2"  # replace with the GPU node name
kubectl get node "${NODE}" \
  -o jsonpath='{.metadata.annotations.networking\.gke\.io/nic-info}'
```

All 8 GPU NIC PCI addresses should be mapped to `eth1`–`eth8`. A gVNIC additional network takes one of these GPU NIC slots, so a displaced node shows an extra interface beyond `eth0`–`eth8` or fewer than 8 of `eth1`–`eth8`. The uniform case — one gVNIC plus seven GPU NICs, so all of `eth0`–`eth8` are present — is caught by the `gke-gpu-nic-topology` check's `north-interfaces` join: the displaced interface's underlay IP maps to the gVNIC Network, not a GPU NIC Network. Verify a node's interface→Network mapping with `kubectl get node <gpu-node> -o jsonpath='{.metadata.annotations.networking\.gke\.io/north-interfaces}'`.

### RxDM detects 0/8 GPUs

If RxDM reports `Number of GPUs detected in the PCI tree 0`, the pod is missing the `/sys` hostPath mount. Ensure `/sys` is mounted as `/hostsysfs` in the tcpxo-daemon container. Without it, the container network namespace hides the host PCI sysfs tree entirely.

## Performance Reference

Validated on GKE 1.35 / a3-megagpu-8g (2 nodes, 16 GPUs):

| Profile | hostNetwork | busBW @ 16 GB | Avg busBW |
|---------|-------------|---------------|-----------|
| NRI (recommended) | false | ~340 GB/s | ~100 GB/s |
| Without TCPXO | N/A | ~4 GB/s | ~4 GB/s |
