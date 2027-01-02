# Component Catalog

AICR recipes are composed of components — the individual software packages that make up a GPU-accelerated Kubernetes runtime. This page lists every component that can appear in a recipe.

> **Note:** Components are included as appropriate in recipes. Not every component listed here will appear in a recipe.

This page covers AICR's built-in (embedded) catalog. The source of truth is [`recipes/registry.yaml`](https://github.com/NVIDIA/aicr/blob/main/recipes/registry.yaml). Each entry in the registry defines the component's Helm chart (or Kustomize source), default version, namespace, and node scheduling configuration. If a component is not listed there, it cannot appear in a built-in recipe. A catalog supplied with `--data` can add its own components; see [Data Extension](../integrator/data-extension.md).

> **See also:** [Recipe Health](recipe-health.md) reports the structural health of every recipe these components compose into — resolvability and chart-pin hygiene across the whole criteria matrix.

## Components

Every component has a bundle class, `core` or `ops` ([ADR-018](https://github.com/NVIDIA/aicr/blob/main/docs/design/018-class-partitioned-bundles.md)). `core` is platform-independent GPU execution: what a plain GPU pod needs to be scheduled and run correctly, with the accelerator fabric and the install prerequisites those components declare. `ops` is everything the GPU runtime does not need: operational services and workload platforms, GPUs allowed. The classes are ordered `core` < `ops`, and a component depends only on its own class or an earlier one. `recipes/registry.yaml` is authoritative; this table documents it. The class never appears in a recipe or changes an ordinary bundle; `aicr bundle --split` partitions a bundle by it (see [Split a bundle by class](bundling.md#split-a-bundle-by-class)).

| Component | Class | Description | Source |
|-----------|-------|-------------|--------|
| **gpu-operator** | `core` | Manages the GPU driver and runtime lifecycle on Kubernetes nodes. Handles driver installation, container runtime configuration, device plugin, and GPU feature discovery. The DCGM operands are pinned below the v26.7.3 chart defaults; re-rendering an unpinned v26.7.3 bundle drops the per-link NVLink series — see [Upgrade Notes](#gpu-operator-dcgm-operands-pinned-to-the-v2672-pair) below. A bundle whose dcgm-exporter metrics CSV changed needs a DaemonSet restart to take effect — see [Upgrade Notes](#gpu-operator-restart-dcgm-exporter-after-a-metrics-csv-change) below. | [NVIDIA GPU Operator](https://github.com/NVIDIA/gpu-operator) |
| **network-operator** | `core` | Manages high-performance networking for GPU workloads. Configures RDMA, SR-IOV, and host networking for multi-node communication. | [NVIDIA Network Operator](https://github.com/Mellanox/network-operator) |
| **sriov-ib-networks** | `core` | Per-rail SR-IOV networks for the Network Operator's sriov-network-operator subchart: one nv-ipam `IPPool`, one `SriovNetworkNodePolicy` and one network object per ConnectX rail, rendered from an AICR manifest in the shape k8s-launch-kit generates. Separate from `network-operator` because the operator creates the IPPool CRD only while reconciling the `NicClusterPolicy`, after that release is validated. With `--readiness-hooks` the `network-operator` gate holds this release until the policy is `ready` (with Argo CD only under [two conditions](cli-reference.md#sync-waves-and-child-health)), and its health check asserts the CRD is Established. The network object is an InfiniBand `SriovIBNetwork` on GB200 and a RoCE `SriovNetwork` on Vera Rubin NVL72. Ships only in the NVKE GB200 and Vera Rubin NVL72 training overlays and their Kubeflow variants. CLI alias: `sriovibnetworks`. | AICR |
| **nfd** | `core` | Node Feature Discovery. Labels nodes with hardware features (PCI device IDs, kernel modules, CPU capabilities). Both gpu-operator and network-operator consume these labels. Uninstalling nfd leaves its node labels in place because the chart's post-delete prune hook is disabled (`postDeleteCleanup: false`), so the GPU, network and DRA DaemonSets that select on them keep running. To clear them when retiring nfd for good, see [NFD Permanent Removal](#nfd-permanent-removal). On production GPU recipes, the Topology Updater publishes per-node `NodeResourceTopology` CRDs describing NUMA zones and GPU/NIC affinity for downstream NUMA-aware schedulers. | [Node Feature Discovery](https://github.com/kubernetes-sigs/node-feature-discovery) |
| **node-problem-detector** | `ops` | Detects node-level faults the GPU stack does not watch — XFS shutdown, fatal UEFI CPER hardware errors, a read-only root filesystem — and publishes them as Node Conditions for NVSentinel's Object Monitor to consume. Opt-in via the `npd` mixin, and only where the platform does not already run its own. | [node-problem-detector](https://github.com/kubernetes/node-problem-detector) |
| **dranet** | `core` | DRA network driver ([kubernetes-sigs/dranet](https://github.com/kubernetes-sigs/dranet)) for the ConnectX-9 RDMA fabric on Vera Rubin NVL72 RKE2 clusters. Publishes the mlx5 NICs as `ResourceSlice`s (driver `dra.net`) and injects them into pods via NRI under `DeviceClass` `mlnx-cx9`. Manifest-only (vendored `dranet.yaml`), evaluated as a lean alternative to `network-operator`. Ships only in the embedded Vera Rubin NVL72 RKE2 overlays, which pair it with host RDMA "exclusive" netns mode (`ib_core` `netns_mode=0`, applied by `nodewright-customizations` with `rdmaNetnsExclusive: true` and a node reboot) so a pod sees only its DRA-allocated HCA. The external [`examples/tas-dranet`](https://github.com/NVIDIA/aicr/blob/main/examples/tas-dranet/README.md) recipe pairs it with `topograph`; see [Topograph with DRANET](#topograph-with-dranet-external-recipe). | [DraNet](https://github.com/kubernetes-sigs/dranet) |
| **gke-nccl-tcpxo** | `core` | NCCL TCPXO network plugin for GKE. Provides optimized collective communication for multi-node GPU workloads on Google Kubernetes Engine. GKE-specific. | Vendored from [nccl-tcpxo-installer.yaml](https://github.com/GoogleCloudPlatform/container-engine-accelerators/blob/master/gpudirect-tcpxo/nccl-tcpxo-installer.yaml); the NRI device injector is from [GKE's GPUDirect-TCPX guide](https://cloud.google.com/kubernetes-engine/docs/how-to/gpu-bandwidth-gpudirect-tcpx) |
| **gke-gb200-rdma** | `core` | NCCL gIB (GPUDirect-RDMA over RoCE) plugin installer for GB200 (A4X, ARM64) GKE nodes. Installs RDMA binaries and the NCCL library so workloads select `NCCL_NET=gIB` over the cluster's `gvnic-1`/`rdma-0..rdma-3` `Network` objects. GKE-specific — see [GKE GB200 Networking](../integrator/gke-gb200-networking.md). | Vendored from [nccl-rdma-installer-a4x.yaml](https://github.com/GoogleCloudPlatform/container-engine-accelerators/blob/master/gpudirect-rdma/nccl-rdma-installer-a4x.yaml), adapted |
| **gcp-driver-installer** | `core` | Google's cos-gpu-installer DaemonSet as an AICR-managed, values-gated component. Present in every GKE COS recipe; renders only under the `gpuStack=bundle-installer` and `gpuStack=dra` profile values, where it installs the recipe-pinned NVIDIA driver on pools created with `gpu-driver-version=disabled`. GKE-specific. | Vendored from [daemonset-preloaded-latest.yaml](https://github.com/GoogleCloudPlatform/container-engine-accelerators/blob/a1b8720c5e36832e533a2a4f372a74397176014b/nvidia-driver-installer/cos/daemonset-preloaded-latest.yaml), adapted |
| **aws-efa** | `core` | Device plugin for AWS Elastic Fabric Adapter. Enables low-latency networking on EKS clusters with EFA-capable instances. EKS-specific. | [AWS EFA K8s Device Plugin](https://github.com/aws/eks-charts) |
| **cert-manager** | `core` | Automates TLS certificate management. Required by several operators for webhook and API server certificates. | [cert-manager](https://github.com/cert-manager/cert-manager) |
| **gatekeeper** | `ops` | Admission controller for Kubernetes. Enforces policies and governance across the cluster using OPA (Open Policy Agent) ConstraintTemplates and Constraints. | [Open Policy Agent Gatekeeper](https://github.com/open-policy-agent/gatekeeper) |
| **nodewright-operator** | `core` | OS-level node tuning and configuration management. Applies kernel parameters, sysctl settings, and system-level optimizations to nodes. `v0.18.0` renamed the `Skyhook` API to `NodeWright`; crossing that boundary needs operator steps — see [Upgrade Notes](#nodewright-operator-v0180-renames-skyhook-to-nodewright) below. | [Nodewright](https://github.com/NVIDIA/nodewright) |
| **nodewright-customizations** | `core` | Environment-specific node tuning profiles applied via Nodewright. Extends the operator with kernel params, hugepages, and other host-level configurations. | — |
| **rdma-modules** | `core` | Loads the in-tree RDMA ULP kernel modules `rdma_ucm`, `ib_umad` and `ib_ipoib` (the `/dev/infiniband/rdma_cm` and umad providers RDMA device plugins pass through, and the IPoIB netdevs SR-IOV IB VFs operate on) as a NodeWright package rendered from an AICR manifest, for host images that ship the inbox RDMA core but load no ULPs and have no OFED to do it. The package taint-gates GPU nodes until the modules are loaded, so the overlays order it before network-operator and gpu-operator through `dependencyRefs`. Ships in the NVKE GB200 and Vera Rubin NVL72 training overlays and their Kubeflow variants. CLI alias: `rdmamodules`. | AICR |
| **nvsentinel** | `core` | GPU health monitoring. Detects GPU errors and publishes health events; the components that cordon, drain, reboot or terminate a node are off by default — see [NVSentinel Deployment Posture](#nvsentinel-deployment-posture). On platforms where the provider installs the driver but no driver pod is observable by NVSentinel, the recipes set `labeler.assumeDriverInstalled` for you — see [NVSentinel on provider-installed-driver platforms](#nvsentinel-on-provider-installed-driver-platforms). | [NVSentinel](https://github.com/NVIDIA/nvsentinel) |
| **psmdb-operator** | `core` | Percona Operator for MongoDB, reconciling `nvsentinel-mongodb`. Watches only the `nvsentinel` namespace; sole owner of the `psmdb.percona.com` CRDs. Added only by the NVSentinel [remediation step mixins](#graded-remediation). CLI alias: `psmdboperator`. | [Percona Operator for MongoDB](https://github.com/percona/percona-server-mongodb-operator) |
| **nvsentinel-mongodb** | `core` | NVSentinel's health-event datastore: a three-member Percona Server for MongoDB replica set with TLS required and x509 client auth. Added only by the NVSentinel [remediation step mixins](#graded-remediation); requires `--system-node-selector`. CLI alias: `nvsentinelmongodb`. | [Percona Helm charts](https://github.com/percona/percona-helm-charts) |
| **slinky-drainer** | `ops` | NVSentinel's slinky-drainer plugin: drains a quarantined Slurm node through Slurm by reconciling the `DrainRequest`s `node-drainer` creates, instead of evicting the slurmd pod. Added only by the opt-in `nvsentinel-slinky-drainer` mixin; see [Slurm Drain Through Slinky](#slurm-drain-through-slinky). CLI alias: `slinkydrainer`. | [NVSentinel](https://github.com/NVIDIA/NVSentinel/tree/v1.36.0/plugins/slinky-drainer) |
| **slinky-drainer-crds** | `ops` | The `drainrequests.nvsentinel.nvidia.com` CRD that `node-drainer` and the slinky-drainer plugin need at startup, as its own release so deployers wait for it to be Established before either starts. Added only by the opt-in `nvsentinel-slinky-drainer` mixin. CLI alias: `slinkydrainercrds`. | [NVSentinel](https://github.com/NVIDIA/NVSentinel/tree/v1.36.0/plugins/slinky-drainer/config/crd) |
| **nvidia-dra-driver-gpu** | `core` | Dynamic Resource Allocation (DRA) driver. Advertises devices via the Kubernetes `resource.k8s.io` API (`v1` on 1.34+, `v1beta1`/`v1beta2` on 1.32/1.33) — ComputeDomain/IMEX channels for MNNVL platforms, and optionally whole GPUs. Stock recipes disable whole-GPU DRA advertisement (`resources.gpus.enabled: false`) — the device plugin is the production default whole-GPU advertiser, and DRA whole-GPU allocation is an experimental recipe-level opt-in ([#1327](https://github.com/NVIDIA/aicr/issues/1327)). Whole-GPU DRA and the GPU Operator device plugin (`nvidia.com/gpu`) are mutually exclusive per node: recipe-backed validation rejects a configuration that enables both (at policy-resolution time — skipping validation bypasses the check), because the two allocators keep independent ledgers and concurrent advertisement can double-allocate the same physical GPUs (see the guidance in `recipes/components/nvidia-dra-driver-gpu/values.yaml`). See [AKS GPU Setup](../integrator/aks-gpu-setup.md#dynamic-resource-allocation-dra) for details. CLI alias: `dradriver`. | [NVIDIA DRA Driver](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu) |
| **dra-node-labeler** | `core` | Applies the DRA eviction node label (`--dra-eviction-node-label`) to every node GFD reports as `nvidia.com/gpu.present=true`, so the DRA kubelet plugin's node selector and GPU Operator's Driver Manager eviction hook need no node-pool labeling. Write-once: an existing value, including the Driver Manager's `paused-for-driver-upgrade`, is never rewritten. Present in the bundle only when the eviction label is configured. | AICR |
| **prometheus-operator-crds** | `core` | Custom Resource Definitions for the prometheus-operator (`Alertmanager`, `AlertmanagerConfig`, `PodMonitor`, `Probe`, `Prometheus`, `PrometheusRule`, `ServiceMonitor`, `ThanosRuler`). Shipped as a separate release so the CRDs land before any chart that creates monitoring CRs; this breaks the helm-diff self-reference that otherwise blocks `helmfile apply` on a fresh cluster. | [prometheus-operator-crds](https://github.com/prometheus-community/helm-charts/tree/main/charts/prometheus-operator-crds) |
| **kube-prometheus-stack** | `ops` | The prometheus-operator and one Prometheus that serves PromQL to the components that query metrics at runtime, such as prometheus-adapter and the Dynamo planner. It loads monitors only from the namespaces those components name and its own, and keeps only the series they declare ([runtime metrics declarations](../integrator/recipe-development.md#runtime-metrics-declarations)), on an `emptyDir`. It has no Grafana, Alertmanager, node-exporter, kube-state-metrics, or rules; cluster telemetry comes from `nktp`. CRDs are installed by the sibling `prometheus-operator-crds` release (this chart runs with `crds.enabled: false`). Most components whose charts offer a monitor ship it enabled (NVCRE keeps its ServiceMonitor off so its install does not require prometheus-operator CRDs), and each one that renders its monitor at install declares a dependency on `prometheus-operator-crds`. | [kube-prometheus-stack](https://github.com/prometheus-community/helm-charts) |
| **prometheus-adapter** | `ops` | Exposes custom metrics from Prometheus to the Kubernetes metrics API. Enables HPA scaling based on GPU utilization and other custom metrics. | [prometheus-adapter](https://github.com/kubernetes-sigs/prometheus-adapter) |
| **nktp** | `ops` | NKTP, the NVKE Telemetry Pipeline: an OpenTelemetry Operator and a fixed topology of collectors that gather metrics, logs, events, and traces, with bundled `kube-state-metrics` and `node-exporter`. Its default backend, `otel-lgtm`, is for evaluation only. Every stock recipe installs it except `ocp` and `b300-mk8s-ubuntu-inference-dynamo` ([ADR-026](https://github.com/NVIDIA/aicr/blob/main/docs/design/026-nktp-telemetry-collection.md)). See [NKTP Telemetry Pipeline](#nktp-telemetry-pipeline). | [NKTP](https://github.com/dsx-ai-factory/nvke-telemetry-pipeline/tree/main/nktp) |
| **workload-map** | `ops` | Opt-in exporter of workload status (`dsx_workload_status`) and Pod attribution (`dsx_workload_pod_info`) metrics. See [Workload Map](#workload-map). | [Workload Map](https://github.com/dsx-ai-factory/workload-map) |
| **aws-ebs-csi-driver** | `core` | CSI driver for Amazon EBS volumes. Provides persistent storage for workloads on EKS. EKS-specific. **Cluster-wide default StorageClass:** AICR enables `defaultStorageClass.enabled`, so this component provisions a **cluster-default** gp3 StorageClass (`ebs-csi-default-sc`) on **every** EKS cluster that includes it — not just inference recipes; training overlays inherit it too. EKS ships no default SC of its own, so this makes dynamic provisioning (e.g. the inference-perf model cache) work without naming a class. **The driver still needs AWS credentials, which AICR does not configure** — see [EBS CSI Driver Credentials](#ebs-csi-driver-credentials). Two consequences to note: (1) if the cluster already has a default SC, Kubernetes treats multiple defaults as ambiguous — unset the other; (2) a PVC that previously failed-fast on "no default SC" will now silently bind gp3, which can mask a misconfiguration. | [AWS EBS CSI Driver](https://github.com/kubernetes-sigs/aws-ebs-csi-driver) |
| **k8s-ephemeral-storage-metrics** | `ops` | Exports ephemeral storage usage metrics per pod. Useful for monitoring scratch space consumption on GPU nodes. | [k8s-ephemeral-storage-metrics](https://github.com/jmcgrath207/k8s-ephemeral-storage-metrics) |
| **k8s-aibom** | `ops` | Optional runtime AI workload inventory. Produces namespace-scoped CycloneDX 1.6 ML-BOM resources for explicitly opted-in namespaces. Ships by default in three stock recipes, `h100-gke-cos-inference` and its Dynamo and Run:ai descendants `h100-gke-cos-inference-dynamo` and `h100-gke-cos-inference-runai`; available by opt-in on any other GKE recipe with `aicr recipe --runtime-inventory enabled`, including the `b200`, `gb200`, and `gb300` GKE Dynamo recipes. On the three recipes that ship it by default, decline it with `aicr recipe --runtime-inventory disabled`. CLI aliases: `k8saibom`, `aibom`. See [k8s-aibom Runtime Inventory](#k8s-aibom-runtime-inventory). | [k8s-aibom](https://github.com/GoogleCloudPlatform/k8s-aibom) |
| **kai-scheduler** | `ops` | Gang scheduler with hierarchical queues and topology-aware placement; works with device-plugin (`nvidia.com/gpu`) and DRA GPU allocation alike. Ensures distributed training jobs land on nodes with optimal interconnect topology. AICR pins `defaultQueue.createDefaultQueue: true`, so the chart creates the `default-parent-queue`/`default-queue` hierarchy on install. The `gang-scheduling` conformance check submits its synthetic test PodGroup to `default-queue` by name, so that queue is a hard dependency of validation, not an optional extra. Note the chart creates the queues only on first install and annotates them `helm.sh/resource-policy: keep` — a `helm upgrade` will not recreate them if they are deleted, so restore them manually (or reinstall the release) if that happens. Workloads are not restricted to this queue: Dynamo submits to its own `dynamo`/`dynamo-default` hierarchy, which its chart creates via post-install and post-upgrade hooks. On the `*-inference-dynamo` leaves, which ship Grove, AICR sets `scheduler.args.default-staleness-grace-period: "-1s"`: Grove's KAI backend owns PodGroup termination timing, so the Dynamo platform chart README requires KAI's own stale-PodGroup eviction off. Every other leaf keeps KAI's default cleanup. | [KAI Scheduler](https://github.com/kai-scheduler/KAI-Scheduler) |
| **grove** | `ops` | Pod lifecycle management for Dynamo inference platform. Installed as a standalone component. AICR also installs the `grove-operator-finalizers` ClusterRole, in a `grove-post` release: the chart does not grant `update` on the `finalizers` subresource of Grove's own resources, such as `PodCliqueSet`, so an API server that enables `OwnerReferencesPermissionEnforcement`, as NVKE and OpenShift do, rejects every object Grove creates for them and no pods start. Upgrading from `v0.1.0-alpha.8` (or earlier) requires a CRD migration step: see [Upgrade Notes](#grove-v010-alpha8-or-earlier-to-v010-alpha12) below. Upgrading from `v0.1.0-alpha.12` requires a CRD apply: see [Upgrade Notes](#grove-v010-alpha12-to-v010-alpha13) below. Upgrading from `v0.1.0-alpha.13` or `v0.1.0-alpha.14` to `v0.1.0-alpha.17` requires a CRD apply: see [Upgrade Notes](#grove-v010-alpha13-or-v010-alpha14-to-v010-alpha17) below. | [Grove](https://github.com/ai-dynamo/grove) |
| **dynamo-platform** | `ops` | NVIDIA Dynamo inference serving platform with bundled CRDs. Distributed inference with KV-cache-aware routing, Dynamo request-plane traffic, a ZMQ-based KV-cache event plane, and disaggregated prefill/decode. AICR pins the chart's Grove preflight hook image (`dynamo-operator.grovePreflight.image`, `docker.io/library/python:3.12-slim`) by digest, because the chart pulls it from Docker Hub by tag only; on a mirrored registry, point that value at the mirror. The operator chart renders no node selector, so `--system-node-selector` does not pin the Dynamo operator. For hard placement, set its affinity with a complete JSON object, for example `--set-json dynamoplatform:dynamo-operator.controllerManager.affinity='{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[{"matchExpressions":[{"key":"nodeGroup","operator":"In","values":["system"]}]}]}}}'`. | [Dynamo](https://github.com/ai-dynamo/dynamo) |
| **snapshot** | `ops` | Kubernetes-native GPU checkpoint/restore for fast replica startup: an operator plus a privileged node agent on every GPU node. Pinned to the version `dynamo-platform` declares. **Not installed by default:** no stock recipe selects it; see [Enabling Snapshot with Dynamo](#enabling-snapshot-with-dynamo). Installs into `snapshot`. | [Snapshot](https://github.com/ai-dynamo/snapshot) |
| **agentgateway-crds** | `ops` | Custom Resource Definitions for agentgateway (Kubernetes Gateway API implementation for AI/ML inference). | [agentgateway](https://github.com/agentgateway/agentgateway) |
| **gateway-api-crds** | `ops` | Kubernetes Gateway API standard-channel CRDs and the Gateway API Inference Extension CRDs, as a manifest-only component for an inference gateway other than agentgateway to depend on. No shipped recipe enables it: `agentgateway-crds` installs the same CRDs, so the two must not be enabled together. | [Gateway API](https://gateway-api.sigs.k8s.io/), [Inference Extension](https://gateway-api-inference-extension.sigs.k8s.io/) |
| **agentgateway** | `ops` | Kubernetes Gateway API implementation for AI/ML inference. Implements the Gateway API Inference Extension for model-aware ingress routing to InferencePool backends. | [agentgateway](https://github.com/agentgateway/agentgateway) |
| **k8s-nim-operator** | `ops` | NVIDIA NIM Operator for managing NIM (NVIDIA Inference Microservices) deployments on Kubernetes. AICR installs the operator only — it creates no `NIMService` and no credentials; see [NIM workload credentials](#nim-workload-credentials). | [K8s NIM Operator](https://github.com/NVIDIA/k8s-nim-operator) |
| **knative-operator** | `ops` | Knative Operator. Installs nothing user-facing by itself: it reconciles the `KnativeServing` resource that `knative-serving` ships. **Not installed by default:** only the two [Run:ai](#runai-cluster) inference recipes carry it. See [Enabling Knative Serving](#enabling-knative-serving). | [Knative Operator](https://github.com/knative/operator) |
| **knative-serving** | `ops` | Knative Serving with the Kourier ingress and the HPA autoscaler: request-driven HTTP model serving with scale to zero, which Run:ai's standard inference runs on. A single `KnativeServing` resource that `knative-operator` turns into the Serving Deployments, so it depends on that component. **Not installed by default:** only the two [Run:ai](#runai-cluster) inference recipes carry it. Cluster-local URLs only. Installs into `knative-serving`. See [Enabling Knative Serving](#enabling-knative-serving). | [Knative Serving](https://github.com/knative/serving) |
| **kueue** | `ops` | Kubernetes-native job queuing system. Manages quotas and admits jobs for batch and AI workloads. Ships default quota CRs (ResourceFlavor `default-flavor`, ClusterQueue `cluster-queue`, LocalQueue `default` in the `default` namespace) so admission works out of the box — tune the ClusterQueue's nominal quotas to cluster capacity to enact real limits. Managed frameworks are pinned to batch/job, JobSet, and TrainJob. Upgrade note: the quota CRs are helm post-install/post-upgrade hooks with a delete-and-recreate policy — quiesce queues before upgrading the bundle (Kueue's resource-in-use finalizer on an active ClusterQueue/ResourceFlavor blocks the delete and can wedge the upgrade), and re-apply tuned quotas afterwards since upgrades reset them to the shipped defaults. Uninstalling leaves the hook-created CRs behind; delete them manually when removing Kueue. Overlays that override the component's `manifestFiles` (replacing the default quota CRs) must also override its health check — the shipped check asserts the default CR names above. The `platform=kueue` leaves (`h100-kind-training-kueue`, `h100-gke-cos-training-kueue`, `h100-eks-ubuntu-training-kueue`) do exactly that to enable topology-aware scheduling; see [Topology-aware scheduling](#topology-aware-scheduling-with-kueue-and-topograph). Upgrading from a 0.18.x bundle needs two checks first: see [Upgrade Notes](#kueue-018x-to-019x) below. Upgrading from a 0.19.x bundle: see [Upgrade Notes](#kueue-019x-to-020x) below. | [Kueue](https://github.com/kubernetes-sigs/kueue) |
| **kubeflow-trainer** | `ops` | Kubeflow Trainer v2 for distributed training jobs (PyTorch, etc.). Manages multi-node training job lifecycle with JobSet integration. | [Kubeflow Trainer](https://github.com/kubeflow/trainer) |
| **kubeflow-training-operator** | `ops` | Kubeflow Training Operator v1 (`kubeflow.org/v1` PyTorchJob, TFJob, XGBoostJob, PaddleJob and JAXJob), the API Run:ai 3.0 submits distributed training through. MPIJob v1 is left out: Run:ai runs MPI through [MPI Operator v2](https://docs.nvidia.com/run-ai/self-hosted/documentation/installation-and-configuration/install/manual-helm/prerequisites-and-features), which the same leaves install as `mpi-operator`. Not Kubeflow Trainer v2 (`kubeflow-trainer`): different CRD group, and no recipe installs both. Upstream ships v1 only as Kustomize, so the v1.9.4 manifests are vendored, installing into the `kubeflow` namespace as Deployment `training-operator`, the names the Run:ai operator looks up. Added by the `--platform runai` training leaves; see [Run:ai cluster](#runai-cluster). CLI aliases: `kubeflowtrainingoperator`, `trainingoperator`. | [Kubeflow Training Operator](https://github.com/kubeflow/training-operator/tree/v1.9.4) |
| **lws** | `ops` | LeaderWorkerSet: runs a leader pod and its workers as one replicated unit, the workload API for multi-node inference serving. **Not installed by default:** only the two [Run:ai](#runai-cluster) inference recipes carry it. See [Enabling LWS](#enabling-lws). Must stay in `lws-system`, which the `LeaderWorkerSet` CRD's conversion webhook, Run:ai and the health check all expect. CLI alias: `leaderworkerset`. | [LeaderWorkerSet](https://github.com/kubernetes-sigs/lws) |
| **mpi-operator** | `ops` | Kubeflow MPI Operator v2 (`kubeflow.org/v2beta1` MPIJob), the API Run:ai 3.0 runs MPI workloads through and the companion of `kubeflow-training-operator`, whose MPI v1 scheme and CRD are left out. Upstream ships a single manifest and no chart, so the v0.8.2 manifest is vendored (the version Run:ai's installer pins; its support matrix lists 0.6.0 to 0.8.2), installing into the `mpi-operator` namespace as Deployment `mpi-operator`, the names the Run:ai operator reads. Added by the `--platform runai` training leaves; see [Run:ai cluster](#runai-cluster). CLI alias: `mpioperator`. | [Kubeflow MPI Operator](https://github.com/kubeflow/mpi-operator/tree/v0.8.2) |
| **runai-cluster** | `ops` | NVIDIA Run:ai cluster side (3.0, open source): the Run:ai operator, KAI Scheduler 0.18 with KAI Resource Management, Karta, and the agent and controllers that register the cluster with a Run:ai control plane you already run. Selected by `--platform runai`; its leaves turn off AICR's `kai-scheduler` because the chart bundles its own. The control plane URL, cluster UID and cluster FQDN (`cluster.url`) are `--set` at bundle time; the bootstrap token is declared with `--dynamic` and written in at install time. Preview. See [Run:ai cluster](#runai-cluster). | [Run:ai](https://github.com/dsx-ai-factory/run-ai) |
| **nvcre** | `ops` | NVIDIA Cluster Readiness Engine, a GPU cluster burn-in certification controller. Runs training and NCCL workloads, measures goodput and bandwidth. **Not installed by default**: only the `gb300-eks-ubuntu-training-kubeflow`, `h100-eks-ubuntu-training-kubeflow` and `h100-aks-ubuntu-training-kubeflow` recipes carry it. Enabling it elsewhere takes both a `valuesFile` and a Kubeflow Trainer. NVCRE v0.16.0 documents Trainer 2.2.1 only; the GB300 leaf holds that version, while the two H100 leaves stay on the registry's 2.4.0. See [Enabling NVCRE](#enabling-nvcre) for compatibility and a fragment that resolves. With that values file referenced, `metrics.serviceMonitor.enabled` is **false** so install does not require prometheus-operator CRDs. Turn it on with `--set cre:metrics.serviceMonitor.enabled=true` only after those CRDs exist, and add `prometheus-operator-crds` to `dependencyRefs`. The chart has no manager `nodeSelector`. For hard placement, set `manager.affinity` in `recipes/components/nvcre/values.yaml` or a complete JSON object, for example `--set-json cre:manager.affinity='{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":{"nodeSelectorTerms":[{"matchExpressions":[{"key":"nvidia.com/gpu.present","operator":"Exists"}]}]}}}'` (scalar `--set cre:manager.affinity=...` renders an invalid string). CLI aliases: `cre`, `cluster-readiness-engine`. `h100-eks-ubuntu-training-kubeflow` and `h100-aks-ubuntu-training-kubeflow` run the CRE NCCL check in place of the TrainJob one; every other shipped H100 training recipe, including the GKE, BCM and kind kubeflow leaves, keeps the TrainJob check. AICR validators drive CRE with `Certification` (create, wait, delete), not `WorkloadRun`. **Disconnected installs.** The certification workloads pull images the chart does not render, because the workload catalog is compiled into the manager binary. Mirror the set in `recipes/components/nvcre/workload-images.yaml`, regenerated with `make nvcre-closure`. Each image is listed by tag with the digest that tag resolved to when the file was generated, and `sourceCommit` records the upstream commit it was derived from. A `Certification` you submit yourself pulls by tag, so the mirror has to serve each tag, and serving it at the recorded digest keeps the cluster on the bytes the file describes. On the combinations whose qualification entry pins an image (`eks` x `h100`, `eks` x `gb300`, `aks` x `h100`), AICR's `nccl-cre-all-reduce-bw` and `cre-training-goodput` checks pull their workload image by the recorded digest instead, so for them the mirror must serve that digest. The `gke` x `h100` entry pins none, so that run pulls by tag; see the CRE section of [Validation](validation.md). That committed set is scoped, not universal. It resolves the catalog for `platform: aws`, `gpuArchitecture: h100`, and the two certification entries `communication/nccl-all-reduce` and `training/nemotron5-8b`. The NCCL image it names is an EFA build, so another platform or accelerator pulls a different set and mirroring this one leaves those images unmirrored. Use the committed closure for your combination (listed below). For a combination with none, such as `oke` x `h100`, or a narrower entry scope on one that has one, derive the set from the repository root with `go run ./tools/nvcre-closure -platform <platform> -arch <arch> -entries <entries> -out <path>`, where `<platform>` is NVCRE's platform name (for example `aws`, `azure`, `gcp` or `oci`), not the `eks`, `aks`, `gke` or `oke` service name, writing it somewhere other than a committed path. A derived set for a combination with no committed closure is not checked against any AICR recipe or validator pin. A derived file carries the header written for the committed closures, so any claim in it that AICR's checks pin the recorded digests, and its `make nvcre-closure` instruction, do not apply to it: regenerate it with the same `go run` command. The tool requires `-out` for every target except `aws` x `h100`, and for `gcp` x `h100` every entry in scope must reach a TCPXO template field. A combination whose catalog blocks fill an image value from any other template field fails, because the tool knows only the TCPXO profile. The `gb300-eks-ubuntu-training-kubeflow` recipe's NCCL checks pin the image in `recipes/components/nvcre/workload-images-gb300.yaml` instead, so mirror that set for `eks` x `gb300`, and the `h100-aks-ubuntu-training-kubeflow` recipe's checks pin `recipes/components/nvcre/workload-images-azure.yaml`, so mirror that set for `aks` x `h100`. For `gke` x `h100`, `recipes/components/nvcre/workload-images-gcp.yaml` records the images CRE renders for the TCPXO plugin release AICR's `gke-nccl-tcpxo` installer pins (v1.0.15, recorded in the file as `tcpxoPluginVersion`), including the auth-gated `tcpxo-daemon` image at the digest AICR's own manifests pin. Like the other closures it is a union, so it also lists base images the plugin's profile replaces; a cluster running another plugin release pulls a different set. The training path additionally needs Megatron-LM at pod start, and the clone recorded in the closure is its last resort. The init container uses an already-populated workspace if one is mounted, else copies from `/opt/megatron-lm` in the image, and only clones when neither is there. On the combinations whose qualification entry pins an image (`eks` x `h100`, `eks` x `gb300`, `aks` x `h100`), AICR's own `cre-training-goodput` check can use neither route: the `Certification` it generates mounts no workspace and pins an image that does not carry the source, so on a disconnected cluster it fails at the clone, and only a `Certification` you write yourself can supply the source. On `gke` x `h100` the check pins no image, so CRE pulls its training image by tag (`nvcr.io/nvidia/pytorch:25.06-py3` for plugin v1.0.15). A mirror that serves, at that tag, an image built from it with Megatron-LM added at `/opt/megatron-lm` lets the check copy the source instead of cloning it. With plugin v1.0.15 or v1.0.16 the NCCL check on `gke` x `h100` pulls the same tag, so the replacement must keep everything the upstream image carries, and with v1.0.15 its digest differs from the one `workload-images-gcp.yaml` records, which the mirror operator has to accept. The NCCL path needs nothing beyond the mirrored images. | [Cluster Readiness Engine](https://github.com/NVIDIA/cluster-readiness-engine) |
| **mariadb-operator-crds** | `ops` | Official MariaDB Operator CRDs. Declared in every Slurm recipe but installed only for `accounting.mode: aicr-provided`. | [MariaDB Operator](https://github.com/mariadb-operator/mariadb-operator) |
| **mariadb-operator** | `ops` | Official MariaDB Operator controller, webhook, and certificate controller. AICR installs it only for `accounting.mode: aicr-provided`. | [MariaDB Operator](https://github.com/mariadb-operator/mariadb-operator) |
| **slurm-accounting-mariadb** | `ops` | Installation-managed MariaDB instance whose initial database, all-privileges accounting user, and generated Secret reference are configured atomically on the MariaDB resource. Declared in every Slurm recipe and rendered only for `accounting.mode: aicr-provided`. | [MariaDB Cluster chart](https://artifacthub.io/packages/helm/mariadb-operator/mariadb-cluster) |
| **slinky-slurm-operator-crds** | `ops` | Custom Resource Definitions for the SchedMD Slinky Slurm operator. Installs the `slinky.slurm.net` CRDs (Controller, NodeSet, LoginSet, Accounting, RestApi, Token). Installed separately to support CRD lifecycle management. | [Slinky Slurm Operator](https://github.com/SlinkyProject/slurm-operator) |
| **slinky-slurm-operator** | `ops` | SchedMD Slinky Slurm operator and admission webhook. Manages the lifecycle of Slurm clusters declared via Slinky CRs (Controller, NodeSet, LoginSet, Accounting, RestApi, Token). AICR's system node-selector and toleration bundle flags apply to both deployments; affinity remains available through component values or typed overrides. | [Slinky Slurm Operator](https://github.com/SlinkyProject/slurm-operator) |
| **slinky-slurm** | `ops` | Slinky-managed Slurm cluster instance: Controller (slurmctld) + LoginSet (sackd/sshd) + NodeSet (slurmd) + RestApi (slurmrestd), with SlurmDBD derived from the recipe's typed accounting mode. Reconciled by `slinky-slurm-operator`. See [Slurm Accounting](slinky-slurm-accounting.md), [Slurm Enroot Configuration](slinky-slurm-enroot.md), and [Slurm Shared Storage](slinky-slurm-storage.md). | [Slinky Slurm Cluster Chart](https://github.com/SlinkyProject/slurm-operator/tree/main/helm/slurm) |
| **topograph** | `ops` | Kubernetes-scoped Topograph: the `k8s` engine writes network-topology node labels (`fabric.topograph.run/tier-N`, closest switch tier first, and `accelerator.topograph.run/domain`) that topology-aware schedulers such as Kueue TAS read. Separate from `slinky-topograph`, which patches a Slurm `topology.conf` and depends on `slinky-slurm`; shares its chart pin. **Not installed by default**; the `platform=kueue` leaves install it as a `dependencyRef` of `kueue`. Labels are written asynchronously, so its health check asserts the Deployments only, not labels. Provider per leaf: `gcp` (GKE), `aws` (EKS), `dra` reading the `nvidia.com/gpu.clique` node label (Kind). Cloud providers require IAM access — see [Topology-aware scheduling](#topology-aware-scheduling-with-kueue-and-topograph). The external [`examples/tas-dranet`](https://github.com/NVIDIA/aicr/blob/main/examples/tas-dranet/README.md) recipe pairs it with `dranet` — see [Topograph with DRANET](#topograph-with-dranet-external-recipe). | [Topograph](https://github.com/dsx-ai-factory/topograph) |
| **slinky-topograph** | `ops` | Slinky/Slurm-scoped instance of Topograph — derives topology from cloud provider APIs (GCP, AWS, OCI …) or, with the `dra` provider, from Kubernetes node labels, and generates Slurm `topology.conf`, enabling topology-aware placement decisions in the Slinky-managed scheduler. **Not installed by default**; leaf overlays opt in by adding an explicit `componentRef` entry for `slinky-topograph` — the `componentRef` is what schedules the release; `dependencyRefs` alone does not install anything. That `componentRef` declares `slinky-slurm` as a `dependencyRef` to deploy **after** it: `slinky-slurm` renders and owns the `slinky-slurm-config-extra` ConfigMap (from its `configFiles`, mounted into slurmctld via the Controller CR's `configFileRefs`), and Topograph patches only that ConfigMap's `topology.conf` key on each sync, preserving the chart-owned `cgroup.conf`/`gres.conf` keys — Helm has to own the ConfigMap first. `TopologyPlugin` is set per-leaf via `slinky-slurm`'s `controller.extraConfMap` and must match the `plugin` that leaf gives Topograph's engine: leaves run `topology/tree` or `topology/block` depending on the shape their provider yields, and slurmctld refuses to start on a `topology.conf` whose body does not match the configured plugin. Includes the `node-observer` component, which watches the topograph API pod and regenerates topology on restarts or selected node/pod changes. A cloud provider requires IAM access (e.g. GCP `roles/compute.viewer` for Workload Identity); the `dra` provider reads Node labels and needs none. | [Topograph](https://github.com/dsx-ai-factory/topograph) |
| **nfd-ocp-olm** | `core` | OLM installer for Node Feature Discovery on OpenShift. Creates the OperatorGroup and Subscription resources that install NFD via the Operator Lifecycle Manager. Paired with `nfd-ocp`. OCP-specific. | [Node Feature Discovery (Certified)](https://catalog.redhat.com/software/container-stacks/detail/5ec53e8c110f56bd24f5f8db) |
| **nfd-ocp** | `core` | Node Feature Discovery CR for OpenShift. Configures NFD's operand (worker, topology updater) via a NodeFeatureDiscovery custom resource. Deployed after `nfd-ocp-olm`. OCP-specific. | [Node Feature Discovery](https://github.com/kubernetes-sigs/node-feature-discovery) |
| **gpu-operator-ocp-olm** | `core` | OLM installer for the GPU Operator on OpenShift. Creates the OperatorGroup and Subscription resources that install the certified GPU Operator via the Operator Lifecycle Manager. Paired with `gpu-operator-ocp`. OCP-specific. | [NVIDIA GPU Operator (Certified)](https://catalog.redhat.com/software/container-stacks/detail/5e7b210b8a3c1e00013d636d) |
| **gpu-operator-ocp** | `core` | GPU Operator ClusterPolicy CR for OpenShift. Configures the GPU Operator's runtime behavior (driver, toolkit, DCGM, device plugin, MIG manager) via a ClusterPolicy custom resource. Pins the DCGM operands by digest to the images the certified v26.7.1 bundle ships, so the exporter emits no per-link NVLink series (see [DCGM operands pinned](#gpu-operator-dcgm-operands-pinned-to-the-v2672-pair)). Deployed after `gpu-operator-ocp-olm`. OCP-specific. | [NVIDIA GPU Operator](https://github.com/NVIDIA/gpu-operator) |
| **network-operator-ocp-olm** | `core` | OLM installer for the Network Operator on OpenShift. Creates the OperatorGroup and Subscription resources that install the certified Network Operator via the Operator Lifecycle Manager. Paired with `network-operator-ocp`. OCP-specific. | [NVIDIA Network Operator (Certified)](https://catalog.redhat.com/software/container-stacks/detail/60bfbc14e1207e67e9e29585) |
| **network-operator-ocp** | `core` | Network Operator NicClusterPolicy CR for OpenShift. Configures RDMA, MOFED driver, shared device plugin, and NV-IPAM via a NicClusterPolicy custom resource. Deployed after `network-operator-ocp-olm`. OCP-specific. | [NVIDIA Network Operator](https://github.com/Mellanox/network-operator) |
| **cert-manager-ocp-olm** | `core` | OLM installer for cert-manager on OpenShift. Creates the OperatorGroup and Subscription resources that install the certified cert-manager Operator via the Operator Lifecycle Manager. Paired with `cert-manager-ocp`. OCP-specific. | [cert-manager (Certified)](https://catalog.redhat.com/software/container-stacks/detail/5ec3f5a5eebc3d6acb0ee71c) |
| **cert-manager-ocp** | `core` | cert-manager CertManager CR for OpenShift. The operand Deployments (controller, cainjector, webhook) land in a hardcoded `cert-manager` namespace regardless of the operator's own namespace. Deployed after `cert-manager-ocp-olm`. OCP-specific. | [cert-manager](https://github.com/cert-manager/cert-manager) |
| **prometheus-adapter-ocp** | `ops` | Prometheus Adapter for OpenShift. Reuses the same upstream chart as `prometheus-adapter`, pointed at OCP's built-in Thanos Querier instead of kube-prometheus-stack (which stays disabled on OCP). No certified OCP operator exists for this component. OCP-specific. | [prometheus-adapter](https://github.com/kubernetes-sigs/prometheus-adapter) |
| **nvidia-dra-driver-gpu-ocp** | `core` | NVIDIA DRA GPU driver for OpenShift. Reuses the same upstream chart as `nvidia-dra-driver-gpu`, with an added SCC RoleBinding granting the kubelet-plugin DaemonSet the host device access OCP's default restricted-v2 SCC forbids. No certified OCP operator exists for this component. OCP-specific. Known limitation: the driver-version annotation injected onto the DRA pod templates falls back to the `gpu-operator-ocp-olm` Subscription channel, which changes on a channel re-pin but not when OLM upgrades within the channel — an upgrade approved under the stock Manual pin, or an automatic one when the pin is dropped — so the stale-NVML rollout gate (#973) can still miss an in-channel driver bump on OCP; tracked in [#2135](https://github.com/NVIDIA/aicr/issues/2135). | [NVIDIA DRA Driver](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu) |
| **k8s-nim-operator-ocp** | `ops` | NVIDIA NIM Operator for OpenShift. Reuses the same upstream chart as `k8s-nim-operator`, with OCP-specific RBAC. Requires `cert-manager-ocp` for admission-webhook TLS. OCP-specific. | [K8s NIM Operator](https://github.com/NVIDIA/k8s-nim-operator) |

## Vera Rubin NVL72 Preview coverage

> **`service=rke2` and `service=nvke` with `accelerator=vera-rubin-nvl72` are Preview.** They publish an early-adopter recipe path without the full production support and lifecycle qualification required for Supported status. Published validation evidence exists at [www.aicr.run/validation](https://www.aicr.run/validation/) for the four RKE2 coordinates and for the NVKE `training / kubeflow` and `inference / dynamo` coordinates. Freshness against the current recipe is captured in the **Evidence status** note below.

Eight coordinates ship — four on RKE2 and four on NVKE:

| Coordinate | Evidence |
|---|---|
| `rke2 / vera-rubin-nvl72 / ubuntu / training` | [validation dashboard](https://www.aicr.run/validation/#/rke2/vera-rubin-nvl72-ubuntu/training) |
| `rke2 / vera-rubin-nvl72 / ubuntu / training / kubeflow` | [validation dashboard](https://www.aicr.run/validation/#/rke2/vera-rubin-nvl72-ubuntu/training-kubeflow) |
| `rke2 / vera-rubin-nvl72 / ubuntu / inference` | [validation dashboard](https://www.aicr.run/validation/#/rke2/vera-rubin-nvl72-ubuntu/inference) |
| `rke2 / vera-rubin-nvl72 / ubuntu / inference / dynamo` | [validation dashboard](https://www.aicr.run/validation/#/rke2/vera-rubin-nvl72-ubuntu/inference-dynamo) |
| `nvke / vera-rubin-nvl72 / ubuntu / training` | no signed recipe evidence; CNCF conformance evidence in [#3621](https://github.com/NVIDIA/aicr/pull/3621) |
| `nvke / vera-rubin-nvl72 / ubuntu / training / kubeflow` | [validation dashboard](https://www.aicr.run/validation/#/nvke/vera-rubin-nvl72-ubuntu/training-kubeflow) |
| `nvke / vera-rubin-nvl72 / ubuntu / inference` | no signed recipe evidence; CNCF conformance evidence in [#3695](https://github.com/NVIDIA/aicr/pull/3695) |
| `nvke / vera-rubin-nvl72 / ubuntu / inference / dynamo` | [validation dashboard](https://www.aicr.run/validation/#/nvke/vera-rubin-nvl72-ubuntu/inference-dynamo) |

The platform-neutral `inference` coordinate is the base the Dynamo leaf inherits from; it exists so that resolving `rke2/vera-rubin-nvl72/ubuntu/inference` **without** `--platform` resolves to the Vera Rubin NVL72-safe overlay rather than falling through to the generic `rke2-inference` base. It carries the same Vera Rubin NVL72 hardware overrides as its Dynamo child.

> **Evidence status.** The recipes for all four RKE2 coordinates have changed since evidence publication (`aicr evidence digest` reports a mismatch against each pointer's `predicate.recipe.digest`); treat that linked evidence as historical precedent for the recipe content at publication time, not as validating the current recipe. The NVKE evidence ([#3720](https://github.com/NVIDIA/aicr/pull/3720)) was collected on 2026-11-08 and 2026-11-09, and both NVKE recipes have changed since: the NKTP switch ([#3555](https://github.com/NVIDIA/aicr/pull/3555)), the `NicClusterPolicy` and chart-pin updates ([#3700](https://github.com/NVIDIA/aicr/pull/3700), [#3875](https://github.com/NVIDIA/aicr/pull/3875)), and the Dynamo bump ([#3880](https://github.com/NVIDIA/aicr/pull/3880)). Treat it as historical precedent too.

> **The four RKE2 coordinates carry the same node-level prerequisites** — the 64k-page kernel, the Skyhook kernel-cmdline reboots, and the mandatory host `nvidia-imex` masking. The four NVKE coordinates do not: they require the `nvidia-bos-64k` kernel line specifically and ship no Skyhook tuning. The training coordinates are scoped to a single NVLink domain; the inference coordinates make no MNNVL claim and have no external LoadBalancer, so their gateways are reachable only in-cluster or via NodePort. See [NVKE Vera Rubin NVL72 Setup](../integrator/nvke-vera-rubin-nvl72-setup.md). Other requirements differ by intent (the RKE2 inference leaves additionally cap Kubernetes at `< 1.36.0`; the NVKE leaves do not). See [RKE2 Vera Rubin NVL72 Setup](../integrator/rke2-vera-rubin-nvl72-setup.md) before deploying any RKE2 coordinate.

For the definitional Preview-vs-Supported distinction, see [Preview recipes](../integrator/recipe-development.md#preview-recipes). For bare-metal cluster prerequisites, Skyhook reboot behavior, and known gaps on this coordinate, see [RKE2 Vera Rubin NVL72 Setup](../integrator/rke2-vera-rubin-nvl72-setup.md).

## k0s Preview coverage

> **`service=k0s` is Preview.** It publishes an early-adopter recipe path without the full production support and lifecycle qualification required for Supported status. Published validation evidence exists at [www.aicr.run/validation](https://www.aicr.run/validation/).

One coordinate ships today:

| Coordinate | Evidence |
|---|---|
| `k0s / h200 / ubuntu / training` | [www.aicr.run/validation/#/k0s/h200-ubuntu/training](https://www.aicr.run/validation/#/k0s/h200-ubuntu/training) |

> **Node-level prerequisites differ from the Vera Rubin NVL72 coordinates.** This leaf ships no rebooting Skyhook CRs and declares no NCCL performance floor. It does expect the node image to carry the NVIDIA driver: the GPU Operator's driver install is off, and the container toolkit targets k0s's own bundled containerd through its drop-in directory.

For the definitional Preview-vs-Supported distinction, see [Preview recipes](../integrator/recipe-development.md#preview-recipes). For cluster prerequisites, the host-provided driver posture, and known gaps on this coordinate, see [k0s H200 Setup](../integrator/k0s-h200-setup.md).

## How Components Are Selected

Not every component appears in every recipe. The recipe engine selects components based on the overlay chain for your environment:

- **Base components** (cert-manager, kube-prometheus-stack) appear in most recipes.
- **Cloud-specific components** (aws-efa, aws-ebs-csi-driver) are added when the service matches. OCP recipes replace base components (gpu-operator, nfd, network-operator, cert-manager) with OLM+CR pairs where a certified operator exists (e.g., `gpu-operator-ocp-olm` + `gpu-operator-ocp`, `cert-manager-ocp-olm` + `cert-manager-ocp`). Components with no certified OCP operator (for example, prometheus-adapter, nvidia-dra-driver-gpu, k8s-nim-operator) instead reuse the same upstream Helm chart as their base component, with OCP-specific manifests (SCC RoleBindings, RBAC, CA bundle injection) layered on top. `k8s-nim-operator-ocp` is available on OCP via the `ocp-inference-nim` overlay and depends on `cert-manager-ocp` for webhook TLS.
- **Intent-specific components** (agentgateway, agentgateway-crds) are added based on workload intent (e.g., inference recipes include the inference gateway).
- **Platform-specific components** (slinky-slurm-operator, slinky-slurm, kubeflow-trainer, dynamo-platform, runai-cluster, kubeflow-training-operator, mpi-operator, lws, knative-operator, knative-serving) are added when the recipe selects a matching `--platform`. For `--platform slurm`, all three core Slinky pieces (`slinky-slurm-operator-crds`, `slinky-slurm-operator`, `slinky-slurm`) are declared inline per slurm leaf overlay — the same shape `dynamo-platform` uses across `*-inference-dynamo` leaves. IMEX-capable Slurm leaves attach a fixed ComputeDomain through `slinky-slurm.preManifestFiles` so slurmd pods can consume DRA-provisioned IMEX channels. Leaves that want the operator only inline the CRDs + operator and omit the `slinky-slurm` componentRef. For an end-to-end walkthrough (recipe → bundle → install → validate → `srun` smoke job on AKS, EKS, GKE, or Kind), see [`demos/cuj1-slinky-slurm.md`](https://github.com/NVIDIA/aicr/blob/main/demos/cuj1-slinky-slurm.md).
- **Topology-aware optional components** (`topograph`, `slinky-topograph`) are not installed by default. `topograph` comes with the `platform=kueue` leaves (see [Topology-aware scheduling](#topology-aware-scheduling-with-kueue-and-topograph)); for `slinky-topograph`: Opting in requires an explicit `componentRef` entry for `slinky-topograph` in the leaf overlay — the `componentRef` is what installs it; `dependencyRefs` alone does not. That `componentRef` declares `slinky-slurm` as a `dependencyRef`, so Topograph deploys after the Slurm cluster chart, which owns the ConfigMap Topograph patches. See the wiring example in the [Recipe Development Guide](../integrator/recipe-development.md#slinky-slurm-inline-components).
- **Accelerator/OS-specific tuning** (nodewright-customizations, nvidia-dra-driver-gpu) varies by hardware and OS combination.

### NFD Topology Updater

Production GPU leaf recipes (H100, GB200, RTX Pro 6000 on EKS / AKS / GKE / OKE / LKE) enable the NFD Topology Updater. It publishes per-node `NodeResourceTopology` CRDs that describe NUMA zones, GPU-to-NUMA affinity, and NIC-to-NUMA affinity. Runtime consumers (NUMA-aware schedulers, debugging via `kubectl get noderesourcetopologies`) can read these CRDs without further configuration.

The Topology Updater requires the kubelet `podResources` gRPC socket. The `KubeletPodResources` feature gate has been on by default since Kubernetes 1.15 (Beta) and reached GA in Kubernetes 1.28; AICR's recipe constraints require K8s ≥ 1.33, so this is satisfied in practice. Recipes targeting Kubernetes `< 1.15` must enable the feature gate explicitly. Kind / KWOK simulated clusters do not run a real kubelet and therefore leave the Topology Updater disabled — kind-based recipes will not see `NodeResourceTopology` CRDs.

See the upstream [Topology Updater docs](https://kubernetes-sigs.github.io/node-feature-discovery/stable/usage/nfd-topology-updater.html) for runtime consumer examples.

### NFD Feature Publishing

nfd-worker publishes node labels, not raw hardware features. Every recipe that deploys the `nfd` component (all but the OpenShift recipes, which deploy `nfd-ocp`) sets `worker.config.core.noPublishFeatures` (`recipes/components/nfd/values.yaml`), so each node's `NodeFeature` object carries its labels and only the `kernel.loadedmodule` feature. Workers still discover every feature and compute every label, including their own `sources.custom` rules, from the full set: node labels do not change.

nfd-master caches one `NodeFeature` per node. With raw features published, each object was about 334 KB on GB300 nodes, mostly the kernel config, and nfd-master ran out of memory on a 1720-node cluster. On a kind node the published spec drops from 64,709 bytes to 2,979 bytes; `kernel.config` and `kernel.enabledmodule` alone were 82% of it.

The trade-off is that, among the features nfd-worker publishes, cluster-side `NodeFeatureRule` and `NodeFeatureGroup` objects can only match `kernel.loadedmodule`; features that other agents publish in their own `NodeFeature` objects (for example slinky-topograph with `engine.name: nfd`) are unaffected. AICR's own rules run in nfd-worker instead: recipes that ship network-operator add an nfd-worker rule (`components/nfd/values-nvidia-nics.yaml`, or `values-nvidia-nics-aks.yaml` on AKS) that labels NVIDIA networking nodes `feature.node.kubernetes.io/pci-15b3.present=true`. The cluster-side rules that used to produce that label are gone: network-operator's chart rule is off, and AKS no longer ships `nfd-network-rule`. A cluster must already run a release that carries the worker rule and finish that release's nfd-worker rollout, or finish the nfd-worker rollout of this release before network-operator syncs; otherwise nodes whose nfd-worker has not restarted lose the label. `deploy.sh` waits for that Helm rollout by default; `--no-wait` does not. Argo CD can start the next wave before nfd-worker is healthy; see [Sync Waves and Child Health](cli-reference.md#sync-waves-and-child-health).

- **Your own NodeFeatureRules:** publish the features they read again, for example `--set-json 'nfd:worker.config.core.noPublishFeatures=["kernel.config","kernel.enabledmodule"]'` keeps everything except the two largest keys.
- **Your own nfd-worker rules:** `worker.config.sources.custom` is a list, and a list override replaces it. Include the NIC rule from the values file above when you set it on a recipe that ships network-operator.
- **Custom overlays that add network-operator:** select `components/nfd/values-nvidia-nics.yaml` (`values-nvidia-nics-aks.yaml` on AKS) as nfd's `valuesFile` in the same overlay, or include its rule in a `worker.config.sources.custom` override. Publishing `pci.*` again is not enough on its own: network-operator's chart rule is off (`nfd.deployNodeFeatureRules: false`), so that path also needs `nfd.deployNodeFeatureRules: true`. On AKS, use the worker rule instead, because the chart rule also labels the Ethernet VFs. With none of these, nothing labels the NIC nodes once nfd-worker restarts. `aicr bundle` rejects a bundle that ships network-operator with no worker rule when the chart rule cannot produce the label (`nfd.deployNodeFeatureRules` is false, or nfd strips `pci.device`). Chart-rule uncertainty, such as a non-boolean or `--dynamic` `nfd.deployNodeFeatureRules`, downgrades that error only when `pci.device` is published. It only warns when nfd sets a nonempty `worker.extraArgs`, a nonempty `worker.config.sources.pci`, a `labelsTemplate` rule or a `--dynamic` path covering these label inputs, because the check does not evaluate them. It also warns when the chart rule is statically true and a `--dynamic` path covers a label input, and on AKS when there is no worker rule, `pci.*` is published, and the chart rule is on, because that rule labels the Ethernet VFs. If the standalone `nfd` component is absent and the chart rule is off, `aicr bundle` rejects the bundle when network-operator's bundled NFD is enabled, and warns when the cluster supplies its own NFD. On AKS the remedy is the worker rule in that cluster NFD, not the chart rule. A `--bundlers` subset stays silent. The reverse case, the rule without network-operator, is a warning, for example after `--set networkoperator:enabled=false` without `--set-json 'nfd:worker.config.sources.custom=[]'`. See the [upgrade note](#nfd-and-network-operator-custom-overlays-must-select-the-nic-rule).
- **k8s-nim-operator `nfd.nodeFeatureRules.deviceID`:** reads `pci.device`, so it labels nothing unless `pci.*` is published again.
- **Upgrading a running cluster:** take a release that already has the nfd-worker NIC rule, let that release's nfd-worker rollout finish, then take this one. If you skip that overlap release, let the nfd-worker rollout finish before network-operator syncs. `deploy.sh` waits for Helm chart readiness by default; `--no-wait` does not. Argo CD can start the next wave before nfd-worker is healthy; see [Sync Waves and Child Health](cli-reference.md#sync-waves-and-child-health). This release removes the cluster-side rules, so a node whose worker has not restarted and that never received the worker rule loses `pci-15b3.present`. A Flux cluster that skipped the overlap still has the hook-created AKS `NodeFeatureRule/nfd-network-rule`; after the nfd-worker rollout finishes it deletes that leftover as the `network-operator` upgrade note below describes. A cluster that went through v1.1.0 through v1.5.0 adopted that object as a release member, so Helm prunes it in this release. On AKS, `aicr recipe --inherit-from` with the default `--inherit=all` restores the deleted `nfd-network-rule.yaml` path from the prior recipe, and `aicr bundle` then fails with `INVALID_REQUEST` telling you to regenerate the recipe. Use `--inherit=namespace` so the new recipe takes this release's manifest set. A saved pre-upgrade AKS recipe passed straight to the new `aicr bundle` fails the same way, and so does a custom overlay that still lists the deleted manifest.

### NFD Permanent Removal

Uninstalling nfd does not clean up the nodes. The `feature.node.kubernetes.io/*` labels, the labels NodeFeatureRules created, NFD-managed extended resources and taints, and the `nfd.node.kubernetes.io/*` annotations stay on every node indefinitely, because AICR disables the chart's post-delete prune hook.

To retire nfd permanently, first uninstall every component that selects on those labels (gpu-operator, network-operator, nvidia-dra-driver-gpu). Then re-enable the hook for the final uninstall, so its Job runs `nfd-master -prune` against every node. Regenerate the bundle with every flag the original bundle used, adding only `--set nfd:postDeleteCleanup=true`. A dropped flag falls back to its default, so for example a bundle regenerated without its `--system-node-selector` no longer pins nfd-master to the system nodes. If the original bundle used `--config` and no `--set` flag, add `nfd:postDeleteCleanup=true` to the config's `spec.bundle.deployment.set` list instead. A `--set` flag replaces that list rather than adding to it, which drops the config's component overrides, `enabled=false` exclusions and `deployer:` options. If the original passed any `--set` flag, that list was already ignored, so add the new `--set` next to the others. Write the bundle to a local directory even if the original went to an `oci://` reference, because an `oci://` output pushes the whole bundle. nfd's values files do not depend on the output target:

```bash
RECIPE="recipe.yaml"  # replace with the recipe the bundle was generated from
DEPLOYER="helm"       # replace with the deployer the bundle was generated with, e.g. argocd
# Also repeat every other flag the original bundle used, such as --system-node-selector and --set.
# With --config and no other --set, add nfd:postDeleteCleanup=true to the set list in the
# config and drop the --set below.
aicr bundle -r "${RECIPE}" --deployer "${DEPLOYER}" --set nfd:postDeleteCleanup=true -o ./bundles
```

Redeploy only the nfd component from the regenerated bundle, then uninstall it so the hook runs. The regenerated bundle still contains every component the recipe deploys, including the ones you just uninstalled. The steps depend on the deployer.

With `argocd`, `argocd-helm` and `flux`, do not publish the regenerated bundle whole. The parent Application or the Flux root `kustomization.yaml` would redeploy the uninstalled components, and the prune would then strip the labels they select on. Copy only nfd's values files over the source the cluster syncs from, so the new revision changes nothing else:

- `argocd`: `NNN-nfd/values.yaml`
- `argocd-helm`: `NNN-nfd/values.yaml` and `static/nfd.yaml`
- `flux`: `nfd/helmrelease.yaml`

Diff each file against the deployed copy first. The only change should be `postDeleteCleanup: true`. Keep the uninstalled components out of the source from then on, including after auto-sync is turned back on.

With `helm`, run the nfd install script, then uninstall the release:

```bash
./bundles/NNN-nfd/install.sh  # replace NNN with the nfd folder's prefix in the bundle
helm uninstall nfd -n node-feature-discovery
```

With `argocd` or `argocd-helm`, the hook needs Argo CD 3.4.1 or later, because earlier versions never finish deleting an Application whose post-delete hooks include cluster-scoped objects. On an earlier version, do not publish that revision. Run the commands below with the hook still disabled, then run the Helm prune that follows them.

On Argo CD 3.4.1 or later, publish that revision the same way as the original and let the nfd Application sync. With `argocd-helm`, publish the chart under a new version and set the parent's `targetRevision` to it. Argo CD caches a chart by version, so republishing the same version leaves the nfd child on its old values. Before deleting the child, confirm `kubectl get application -n argocd "${CHILD}" -o jsonpath='{.spec.source.helm.values}'` shows `postDeleteCleanup: true`. The parent Application syncs every child with automated prune and self-heal, so it recreates a deleted nfd child. Generated children also carry no `resources-finalizer.argocd.argoproj.io` finalizer unless the bundle was built with `--argocd-cascade-delete`, so a plain delete leaves nfd running. Turn off the parent's auto-sync. A sync of the parent that still runs can also recreate the child, so end it and wait until it has ended. Then delete the child with cascade:

```bash
APP="nvidia-stack"  # replace with the parent Application: --app-name, default nvidia-stack (argocd) or aicr-stack (argocd-helm)
CHILD="nfd"         # prepend the --argocd-name-prefix, if the bundle set one
# With argocd-helm, Helm's --set appName=... or --set deployer.namePrefix=... at install time overrides both names.
argocd app set "${APP}" --sync-policy none
# Ends a sync of the parent that still runs. Ignore the error if it says that no operation is in progress.
argocd app terminate-op "${APP}"
argocd app wait "${APP}" --operation
argocd app delete "${CHILD}" --cascade
```

Remove nfd from the bundle source before turning the parent's auto-sync back on.

A completed deletion does not prove the prune ran. A [race in delete-hook handling](https://github.com/argoproj/argo-cd/issues/29100) can delete the prune Job before it starts and still finish deleting the Application, and the Job deletes itself when it succeeds. Argo CD 3.4.15, 3.5.9, and 3.6.3 fix the race. Check the nodes instead. This prints every node that still carries an NFD label or annotation, and prints nothing once the prune has run:

```bash
kubectl get nodes -o json | jq -r '.items[] | select((.metadata.labels // {}) + (.metadata.annotations // {}) | keys | any(startswith("feature.node.kubernetes.io/") or startswith("nfd.node.kubernetes.io/"))) | .metadata.name'
```

If it prints any node, run the prune through Helm, which waits for the hook Job to finish. Do this before turning the parent's auto-sync back on:

```bash
VALUES="./bundles/NNN-nfd/values.yaml"  # replace NNN with the nfd folder's prefix in the regenerated bundle
VERSION="x.y.z"                         # replace with the nfd chart version the bundle pins
helm install nfd node-feature-discovery --repo https://kubernetes-sigs.github.io/node-feature-discovery/charts \
  --version "${VERSION}" -n node-feature-discovery --create-namespace -f "${VALUES}"
helm uninstall nfd -n node-feature-discovery
```

With `flux`, commit that revision and let Flux upgrade the nfd release. The Flux Kustomization that applies the bundle recreates a HelmRelease deleted from the cluster, so remove the `nfd/` entries from the bundle's root `kustomization.yaml` and commit instead. With `prune: true`, as the bundle README configures, Flux deletes the `nfd` HelmRelease and helm-controller runs `helm uninstall`, which runs the hook.

With `helmfile`, run from the regenerated bundle directory:

```bash
helmfile -f helmfile.yaml -l name=nfd apply
helmfile -f helmfile.yaml -l name=nfd destroy
```

### GPU Operator Driver Auto-Detect

When a recipe is resolved from a snapshot (`aicr recipe --snapshot snap.yaml`, or the `ResolveRecipeFromSnapshot` SDK entry point), AICR reads the sampled GPU node's `driver-loaded` measurement and, when the NVIDIA kernel module is already loaded, injects `components.gpu-operator.overrides.driver.enabled=false` into the resolved recipe. **On recipes whose ADR-015 profile owns `driver.enabled` (the AKS family), the injector is subordinated**: the profile fragment owns the path, the injector skips it without mutating (logging the skip), and the fragment's value is authoritative. Subordination follows path ownership, not mere profile presence — the GKE family is also profiled (`gpuStack` owns `devicePlugin.enabled`, not `driver.enabled`), so the injection/teardown discussion in this section applies to GKE-COS exactly as to unprofiled compositions (OKE, legacy AKS artifacts). The override lands at the top of the merge chain (`base values.yaml → ValuesFile → Overrides`), so the rendered Helm values a deployer installs carry `driver.enabled: false` regardless of what the resolved overlay's values file would default to. This prevents the GPU Operator from installing a second driver on top of one the platform has already provisioned. Explicit `--set` flags at bundle generation (`aicr bundle --set gpuoperator:driver.enabled=true`) retain higher precedence and can supersede the injection **unless the path is profile-owned** — on recipes carrying `metadata.selectedProfile` (the AKS family's `gpuStack`), a `--set` diverging from the selected value on an owned path fails closed at bundle time. `--set` is a bundle-time flag, not an `aicr recipe` flag.

Injection is gated on the resolved overlay already declaring `driver.enabled=false` in its merged base+valuesFile. That marker check inspects `driver.enabled` alone; the shipped preinstalled-driver overlays additionally carry coordinated ownership settings (AKS and OKE set `toolkit.enabled=false`; GKE-COS keeps the toolkit enabled with the COS-specific `toolkit.installDir` under the host-managed driver root) plus `hostPaths.driverInstallDir`, and the bundle-time `CheckDriverOwnershipCoherence` validation enforces full ownership coherence for any recipe. That scopes auto-detect to overlays like AKS, GKE-COS, and OKE where every dependent setting is already aligned. Bare EKS overlays lack the marker; the auto-detect **skips them and logs a warning** (`gpu-operator driver auto-detect: pre-installed driver observed …`) telling the operator to use a preinstalled-profile overlay rather than land a half-configured Operator (driver off, toolkit and gdrcopy still enabled with no operator-managed driver root). The case is still tracked as separate work:

- **EKS** — GPU-optimized AMIs that ship an NVIDIA driver preinstalled on the AMI itself. Bare EKS overlays still warn. The `os=amazonlinux` leaves (`*-eks-amazonlinux-inference` and `h100-eks-amazonlinux-inference-dynamo`) are the preinstalled-driver overlays: they require the NVIDIA AL2023 AMI and set `driver.enabled=false` and `toolkit.enabled=false` themselves.

On preinstalled-driver overlays whose profile does not own `driver.enabled` (GKE-COS) or that carry no profile (OKE, legacy AKS artifacts), the injection is **semantically idempotent** — the rendered `driver.enabled` value is unchanged; the resolved recipe records the override explicitly (visible in `aicr recipe -o recipe.yaml`) so the reason for the value is auditable end-to-end. On profiled AKS there is no injection at all: the `gpuStack` fragment writes the value and the injector skips the owned path (see above). The AKS default is the [AKS azure-managed profile](../integrator/aks-gpu-setup.md#default-use-the-aks-azure-managed-profile) (`driver.enabled=false`, `toolkit.enabled=false`, `operator.runtimeClass=nvidia-container-runtime` — the Azure default, where the node image preinstalls driver and toolkit); a `--gpu-driver none` pool selects the operator-managed profile value at recipe time (`--profile gpuStack=operator-managed`, see the [GPU Operator-managed profile](../integrator/aks-gpu-setup.md#alternative-let-gpu-operator-manage-the-driver)).

The inverse mismatch (no NVIDIA driver loaded on the sampled GPU node while the resolved overlay declares the preinstalled-driver profile) is handled differently depending on whether the family carries an ADR-015 configuration profile:

- **On AKS (profiled), a pool reading that mismatches the SELECTED value fails closed at resolution.** Selection comes from `--profile` (or the `azure-managed` default); the `K8s.aks-gpu-pools.gpu-driver` reading then verifies it before any driver-state post-processing. Pools reading `None` fail the azure-managed default but **qualify `--profile gpuStack=operator-managed` — rerun with that selection against the same snapshot; no pool change or recapture is needed**. `Mixed` and `Managed` reject either selection naming the observed state — fix the pools and recapture; a *missing* reading (snapshot captured without `--aks-gpu-pools`) rejects with "reading unavailable" — recapture with the pool dump (see the [AKS GPU Operator-managed profile](../integrator/aks-gpu-setup.md#alternative-let-gpu-operator-manage-the-driver)).
- **On AKS (profiled), Install-mode pools whose sampled node has no driver loaded still enter the record-and-gate flow.** Pool mode is the ownership contract, not live state: `gpu-driver: Install` satisfies the azure-managed constraint even while a failed AKS driver install or a mid-reimage node samples no loaded driver. Resolution succeeds, records `metadata.gpuDriverState: absent`, and the bundle-time `CheckDriverOwnershipCoherence` gate blocks `aicr bundle` with the AKS remedy (repair the pools and recapture, or switch pools to `--gpu-driver none`, recapture, and regenerate with `--profile gpuStack=operator-managed`). The driver-ownership paths are profile-owned, so the pre-profile per-path `--set` override tuple is rejected at bundle time.
- **On families without a profile (and legacy pre-profile AKS artifacts), every inverse mismatch takes that same warn-record-gate path**: resolution logs a warning, records `metadata.gpuDriverState: absent` in the recipe, and the bundle-time `CheckDriverOwnershipCoherence` validation blocks `aicr bundle` ([#1757](https://github.com/NVIDIA/aicr/issues/1757)) unless the values are flipped to operator-managed mode or the GPU pools are reprovisioned with the platform's default driver install and re-snapshotted. Ownership overrides are bundle-time flags there, so resolution itself cannot fail hard without cutting off the supported override path — bundle generation is the first point where the final effective values are known. They are bundle-time only: an `argocd-helm` bundle rejects install-time values on the ownership paths at Helm render time (see [Override values](bundling.md#override-values)).

One per-OS limitation is intentionally out of the check's scope: the check verifies value *coherence* (driver ownership and driver-root lockstep), not per-OS install capability. On GKE COS node images a deliberate `--set gpuoperator:driver.enabled=true` clears the gate — the values are internally coherent — but the GPU Operator cannot install a driver on COS, so the deployment fails at deploy time, where the `gpu-operator-health` conformance-phase check is the backstop. The check's GKE remedy therefore points COS clusters at the GKE-managed driver install (`gpu-driver-version`) rather than the override tuple.

The policy is **only-false**: the auto-detect never forces `driver.enabled=true`, so recipes resolved without a snapshot (or targeting a node without a loaded driver) fall back to today's static defaults. Two operational consequences:

- Criteria-only resolves (`aicr recipe --service ... --accelerator ...`) and no-cluster mode see zero behavior change — no snapshot, no override.
- A stale snapshot from an older CLI that omits the `driver-loaded` reading is treated as *unknown*, not *absent*, so it cannot flip a hardened overlay.

**Capture the snapshot BEFORE deploying the GPU Operator** (unprofiled compositions; on profiled AKS the pool reading, not `driver-loaded`, gates resolution, and a post-deploy snapshot cannot flip an owned path). The `driver-loaded` reading is installer-agnostic — it reports whether the `nvidia` kernel module is currently loaded, not who loaded it. A snapshot taken after a prior AICR deploy has run the operator's driver container will still report `driver-loaded=true`, and a re-resolve from that post-deploy snapshot would flip a working overlay toward `driver.enabled=false`, tearing the operator-managed driver DaemonSet down and leaving new or rebooted GPU nodes driverless. AICR emits a `gpu-operator driver auto-detect: driver-loaded=true AND a ClusterPolicy is already present…` warning when both signals appear together in the same snapshot, but the guard is observability, not prevention: a pre-deploy snapshot is the intended workflow.

The signal is a single-node sample: the snapshotter Job runs on one `nvidia.com/gpu.present=true` node, so its `driver-loaded` reading is representative only when every GPU pool is in the same driver state. Mixed-pool clusters (some nodes with a preinstalled driver, some without) are out of scope for the auto-detect and tracked in [#464](https://github.com/NVIDIA/aicr/issues/464); AICR emits a `topology reports non-uniform GPU labels…` warning when the snapshot's node-topology labels indicate divergent GPU nodes so the fail-direction (some non-preinstalled pools may come up driverless) is at least observable.

#### Opt-in NVIDIADriver CR ownership

The `gpu-operator-nvidia-driver-cr` mixin adds a post-manifest that renders a
separately managed `NVIDIADriver/default` resource. The mixin itself hard-codes
no driver version or rollout policy. To move driver ownership to the resource,
the consuming overlay must enable `driver.nvidiaDriverCRD.enabled`,
explicitly set `deployDefaultCR: false`, clear
the legacy ClusterPolicy driver identity and `upgradePolicy`, and provide a
complete `nvidiaDriver` value tree. The required keys are `repository`, `image`,
`version`, `manager`, and every `upgradePolicy` member: `autoUpgrade`,
`maxParallelUpgrades`, `maxUnavailable`, `waitForCompletion` (`timeoutSeconds`
and `podSelector`), `gpuPodDeletion` (`force`, `timeoutSeconds`, and
`deleteEmptyDir`), and `drain` (`enable`, `force`, `podSelector`,
`timeoutSeconds`, and `deleteEmptyDir`). `gpuPodDeletion` is intentionally
mapped to `spec.upgradePolicy.podDeletion`. `imagePullPolicy`,
`imagePullSecrets`, `driverType`, `kernelModuleType`, and `usePrecompiled` are
optional. Omitting `deployDefaultCR` does not opt in. The manifest renders only
when the GPU Operator still manages the driver, `deployDefaultCR` is `false`,
and either CR mode is enabled or `nvidiaDriver.create` is `true`.

`nvidiaDriver.create` selects creation of the resource apart from CR mode. Left
unset, it follows `driver.nvidiaDriverCRD.enabled`. Set it to `false` to omit
the resource and manage `NVIDIADriver` resources outside AICR. To stage the
resource while `ClusterPolicy` still owns the drivers, build two bundles:

1. Staging: set `nvidiaDriver.create: true`, keep
   `driver.nvidiaDriverCRD.enabled: false` and `deployDefaultCR: false`, and
   keep the existing `ClusterPolicy` driver fields. The GPU Operator does not
   reconcile `NVIDIADriver` resources while CR mode is off.
2. Activation: set `driver.nvidiaDriverCRD.enabled: true`, clear
   `driver.repository`, `driver.image`, `driver.version` and
   `driver.upgradePolicy`, and keep the same `nvidiaDriver` values. Keep the other
   `driver` settings, such as `rdma`, `licensingConfig`, `kernelModuleConfig`,
   `repoConfig`, `certConfig`, `env`, `args` and `resources`: the resource reads
   them.

**Warning: `create: false` can delete an installed resource and its drivers.** If
an earlier bundle installed `NVIDIADriver/default`, the next bundle no longer
renders it, so the upgrade deletes it. The resource owns the driver DaemonSets, so
Kubernetes deletes them too. To hand it over to external management, annotate the
installed resource before you deploy the `create: false` bundle.

For the `helm`, `helmfile` and `flux` deployers:

```bash
kubectl annotate nvidiadriver default helm.sh/resource-policy=keep
```

For the `argocd` and `argocd-helm` deployers:

```bash
kubectl annotate nvidiadriver default argocd.argoproj.io/sync-options=Prune=false,Delete=false
```

If the resource already has a `sync-options` annotation, `kubectl annotate`
refuses to replace it. Add `Prune=false,Delete=false` to the existing value and
write the combined list with `--overwrite`.

Argo CD then reports the application as out of sync, because it skips the prune.
This procedure does not cover the `fleet` and `terraform` deployers.

The post-manifest resolves in one Helm pass for every deployer. Driver identity,
pull secrets, and rollout policy come from `nvidiaDriver`; the existing `gds`
and `gdrcopy` trees are projected into the CR so enabling CR ownership does not
silently drop those driver sidecars. Their image identities are not pinned in
the shared GPU Operator values; an overlay adopting this mixin must supply each
complete tree it uses (`enabled`, `repository`, `image`, `version`,
`imagePullPolicy`, `imagePullSecrets`, `env`, and `args`). The resource is the
cluster-wide default, so it intentionally omits `nodeSelector`: the upstream
CRD forbids a default `NVIDIADriver` from selecting nodes. Deployments that need
pool-specific driver resources must attach separate non-default manifests
instead of this mixin.

The following replacement for the stock H100/EKS/Ubuntu training leaf is a
complete example. Put it at
`<data-dir>/overlays/h100-eks-ubuntu-training.yaml` and resolve with
`--data <data-dir>` (including that data tree's required `registry.yaml`):

```yaml
kind: RecipeMetadata
apiVersion: aicr.run/v1beta1
metadata:
  name: h100-eks-ubuntu-training
spec:
  base: h100-eks-training
  criteria:
    service: eks
    accelerator: h100
    os: ubuntu
    intent: training
  mixins:
    - os-ubuntu
    - gpu-operator-nvidia-driver-cr
  componentRefs:
    - name: gpu-operator
      overrides:
        driver:
          nvidiaDriverCRD:
            enabled: true
            deployDefaultCR: false
          # Remove the legacy ClusterPolicy-owned driver settings inherited
          # from the base values; the NVIDIADriver tree below owns them.
          repository: null
          image: null
          version: null
          upgradePolicy: null
        nvidiaDriver:
          repository: nvcr.io/nvidia
          image: driver
          version: "580.173.02"
          imagePullPolicy: IfNotPresent
          imagePullSecrets: []
          driverType: gpu
          kernelModuleType: auto
          usePrecompiled: false
          manager:
            repository: nvcr.io/nvidia/cloud-native
            image: k8s-driver-manager
            version: v0.12.1
            imagePullPolicy: IfNotPresent
            env: []
          upgradePolicy:
            autoUpgrade: true
            maxParallelUpgrades: 5
            maxUnavailable: 25%
            waitForCompletion:
              timeoutSeconds: 0
              podSelector: ""
            gpuPodDeletion:
              force: false
              timeoutSeconds: 300
              deleteEmptyDir: false
            drain:
              enable: false
              force: false
              podSelector: ""
              timeoutSeconds: 300
              deleteEmptyDir: false
        gds:
          enabled: false
          repository: nvcr.io/nvidia/cloud-native
          image: nvidia-fs
          version: "2.29.4"
          imagePullPolicy: IfNotPresent
          imagePullSecrets: []
          env: []
          args: []
        gdrcopy:
          enabled: true
          repository: nvcr.io/nvidia/cloud-native
          image: gdrdrv
          version: v2.6
          imagePullPolicy: IfNotPresent
          imagePullSecrets: []
          env: []
          args: []
```

This is an advanced ownership mode, not a stock recipe default. Do not enable
CR mode alongside the chart-generated default CR or leave the legacy
`ClusterPolicy.spec.driver` identity populated; either combination creates two
sources of truth for the same driver rollout.

To see exactly which components appear in a given recipe, generate one:

```bash
aicr recipe --service eks --accelerator h100 --os ubuntu --intent training -o recipe.yaml
```

The output lists every component with its pinned version and configuration values.

## EKS AL2023 Container Toolkit Device Isolation

The `os=amazonlinux` EKS leaves (`h100-`, `gb200-`, `gb300-` and `rtx-pro-6000-eks-amazonlinux-inference`, plus `h100-eks-amazonlinux-inference-dynamo`, which inherits from the h100 leaf) run on the NVIDIA AL2023 AMI (`AL2023_x86_64_NVIDIA` or `AL2023_ARM_64_NVIDIA`). The AMI preinstalls the NVIDIA container toolkit, and the leaves set `toolkit.enabled=false`, so no GPU Operator toolkit DaemonSet writes `/etc/nvidia-container-runtime/config.toml`. AICR also disables `nodewright-customizations` on these leaves, so no NodeWright package sets the toolkit keys either. They are set at node boot, through the AMI's `nodeadm` configuration.

The toolkit's upstream defaults are permissive: `accept-nvidia-visible-devices-envvar-when-unprivileged = true` lets an unprivileged pod whose image sets `NVIDIA_VISIBLE_DEVICES=all` (the default in most CUDA base images) receive every GPU on the host with no Kubernetes allocation, which breaks container-level GPU isolation and fails the `secure-accelerator-access` conformance check. These leaves list that check, so a node that keeps those defaults fails it. Set both keys through the node's `NodeConfig` (EKS AMI [`v20261107`](https://github.com/awslabs/amazon-eks-ami/releases/tag/v20261107) or newer, [amazon-eks-ami#2875](https://github.com/awslabs/amazon-eks-ami/pull/2875)):

```yaml
---
apiVersion: node.eks.aws/v1alpha1
kind: NodeConfig
spec:
  nvidiaContainerRuntime:
    config: |
      accept-nvidia-visible-devices-envvar-when-unprivileged = false
      accept-nvidia-visible-devices-as-volume-mounts = true
```

`nodeadm` merges the inline TOML into `/etc/nvidia-container-runtime/config.toml` when it runs at boot, and ignores it, with a warning, on a node that has no NVIDIA container runtime, so the same `NodeConfig` can be shared with CPU node groups. Supply it in the node's user data alongside the rest of the `NodeConfig` (for a managed node group, the launch template's user data), or as a drop-in file under `/etc/eks/nodeadm.d/`. It applies at boot, so replace running GPU nodes to pick it up. An AMI older than `v20261107` has no `nvidiaContainerRuntime` field; use a newer AMI. See the [nodeadm documentation](https://github.com/awslabs/amazon-eks-ami/blob/main/nodeadm/doc/examples.md#configuring-the-nvidia-container-runtime) for the merge behaviour.

Pods the device plugin allocates should still get their GPUs: the base GPU Operator values list `cdi-cri,cdi-annotations,volume-mounts` as the device-list strategy, none of which relies on the env var that the first key closes.

**Scope of the hardening.** Setting the env-var key to `false` closes the `NVIDIA_VISIBLE_DEVICES` env-var path, which is the path `secure-accelerator-access` exercises. Setting `accept-nvidia-visible-devices-as-volume-mounts = true` keeps the volume-mounts allocation strategy working for legitimately allocated pods, but it leaves the **volume-mounts device-request path open**: a pod that declares a `/dev/null`-backed mount whose destination is under `/var/run/nvidia-container-devices` can still select devices. This is the same posture as the AKS and OKE recipes, and as GPU-Operator-managed mode. Full multi-tenant isolation additionally requires an admission policy that restricts such a mount. A green `secure-accelerator-access` result confirms the env-var path is closed, not that isolation is complete.

AICR cannot read a node's `config.toml` or `NodeConfig`, so `aicr bundle` does not check that the keys are set. Run `aicr validate --recipe recipe.yaml --phase conformance` to confirm. Live validation of this procedure on an AL2023 GPU node is tracked under [#3272](https://github.com/NVIDIA/aicr/issues/3272).

## GKE Device-Plugin Ownership

**Device-plugin ownership is a configuration profile.** The GKE recipes declare an ADR-015 `gpuStack` profile with three qualified values, selected at recipe generation and recorded in `metadata.selectedProfile`:

- **`gke-default` (the default)** — GKE's managed device plugin is the `nvidia.com/gpu` advertiser (recorded as `advertiser: external`), and the recipe disables the GPU Operator's plugin (`devicePlugin.enabled: false`, profile-owned). Its constraint requires that **no** GPU node — identified by its `cloud.google.com/gke-accelerator` label — carries the opt-out label `gke-no-default-nvidia-gpu-device-plugin`. This is the default GKE cluster shape: create GPU node pools normally (with `gpu-driver-version=default` or `latest` for GKE's managed driver install) and **no further cluster setup is required**.
- **`bundle-installer`** (`aicr recipe ... --profile gpuStack=bundle-installer`) — the GPU Operator's device plugin is the sole advertiser (`devicePlugin.enabled: true`, profile-owned), and the constraint inverts: every GPU node must carry `gke-no-default-nvidia-gpu-device-plugin=true` on pools created `gpu-driver-version=disabled`. A second constraint on `K8s.gke-gpu-pools.gpu-driver-installation` (supplied via `--gke-gpu-pools <gcloud node-pools dump>`) corroborates that the pools were actually created that way, since the label alone only proves device-plugin ownership. A snapshot without that reading fails this value closed. The bundle's `gcp-driver-installer` component supplies the driver — the version is pinned in the recipe and upgrades roll with the bundle; nothing is applied by hand.
- **`dra`** (`aicr recipe ... --profile gpuStack=dra`, experimental, [#2517](https://github.com/NVIDIA/aicr/issues/2517)) — the `bundle-installer` pool shape (same opt-out label, pool-creation, and `--gke-gpu-pools` requirements) with the NVIDIA DRA driver as the sole whole-GPU advertiser: both device plugins stay off (`devicePlugin.enabled: false`) and the recipe arms full-GPU DRA (`resources.gpus.enabled: true` with the chart's `gpuResourcesEnabledOverride` waiver — all three paths profile-owned). The resolved allocation policy is `dra-resource-claim`: workloads allocate through DRA ResourceClaims **only**, and plain `nvidia.com/gpu` requests are not served until the KEP-5004 `DRAExtendedResource` mapping (Kubernetes 1.36+, [#3282](https://github.com/NVIDIA/aicr/issues/3282)). The value carries its own `K8s.server.version >= 1.35.0` floor, Google's GKE DRA minimum, which tightens the composed chain floor at generation ([#2643](https://github.com/NVIDIA/aicr/issues/2643)).

For the end-to-end setup flow (snapshot → recipe → validate), the qualification and selection-vs-verification matrices, and troubleshooting, see [GKE GPU Setup](../integrator/gke-gpu-setup.md).

Why exactly one advertiser: two plugins registering `nvidia.com/gpu` on one node is not a benign overlap. Kubelet's device manager keys its endpoint and device inventory by resource name, so competing registrations and `ListAndWatch` updates replace each other. Ownership becomes nondeterministic, and one plugin's device IDs (GKE uses `nvidia0`-style names, NVIDIA uses GPU UUIDs) can reach the other plugin's `Allocate`. Expect intermittent allocation and runtime failures.

**Bundle-installer cluster setup.** The opt-out label forfeits GKE's managed driver install: the managed install (`gpu-driver-version=default`/`latest`) is finalized by an init container of the **same** kube-system DaemonSet the label disables, so a labeled pool paired with `gpu-driver-version=default` comes up **driverless** — never combine the label with the managed driver install. Pools for the `bundle-installer` and `dra` values must be created with `gpu-driver-version=disabled`; the bundle's `gcp-driver-installer` component carries the installer DaemonSet, so there is nothing to apply out-of-band. (AICR's GKE-COS overlays keep `driver.enabled: false` in every mode — the GPU Operator cannot install a driver on COS node images.) A previously hand-applied standalone `nvidia-driver-installer` DaemonSet must be deleted before deploying the bundle: the bundle's DaemonSet shares its name in `kube-system` and Helm will not adopt the pre-existing object. The operational procedures live in [GKE GPU Setup](../integrator/gke-gpu-setup.md#alternative-let-the-bundle-own-the-gpu-stack).

**`aicr validate` enforces the selected value deterministically, before any phase runs.** The selected value's `NodeTopology.gpu-nodes.label` constraint ([#1755](https://github.com/NVIDIA/aicr/issues/1755)) is verified against the snapshot at recipe generation and re-evaluated by the validate readiness pre-flight. The check fails closed: labels contradicting the selected value, mixed labels, an empty GPU-node set, and readings that `--max-nodes-per-entry` actually truncated (a cap larger than the node count truncates nothing and validates normally) all fail with exit 2 and remediation text pointing back at this section, before any check Jobs deploy. See [Validation](validation.md) for the readiness-gate mechanics.

The profile also locks the ownership tuple: `devicePlugin.enabled` is profile-owned, and because every value governs advertisement, the #1327 allocation-policy paths (`devicePlugin.enabled`, DRA `resources.gpus.enabled` / `gpuResourcesEnabledOverride`) are closure-locked — a bundle- or install-time override diverging at any of them is rejected rather than warned. Switching modes is a recipe-generation decision (`--profile`), never a `--set`.

The selected constraint is the only deterministic detection point. `aicr bundle` is offline by design and cannot read node labels. The operator-health deployment check passes under the conflict because it verifies only that GPU Operator controller pods are Running — it never inspects the device plugin. Allocation probes such as `check-nvidia-smi` schedule a pod requesting `nvidia.com/gpu` on each schedulable GPU node, but skip cordoned nodes and nodes with unfinished (Pending or Running) pods that request `nvidia.com/gpu`; when they do run, they may fail nondeterministically without identifying the missing label as the cause.

See GKE's [GPU node-pool guide](https://cloud.google.com/kubernetes-engine/docs/how-to/gpus) for the authoritative pool-creation procedures. The [NVIDIA GPU Operator GKE guide](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/google-gke.html) documents the same `gpu-driver-version=disabled` + installer-DaemonSet combination the `bundle-installer` and `dra` values build on ([#1716](https://github.com/NVIDIA/aicr/issues/1716)) — with AICR, that DaemonSet ships inside the bundle rather than being applied by hand, and the opt-out pool label (positive vs negated) distinguishes those values from `gke-default` at generation time, which resolved ADR-015 Deferred Decision 5 by construction (`bundle-installer` and `dra` share the pool shape and differ by explicit selection).

## OKE Device-Plugin Ownership

**Same profile mechanism as GKE, one control-plane signal.** The OKE recipes declare an ADR-015 `gpuStack` profile with two qualified values; because both ownership axes (driver and device plugin) move together on OKE, a single signal — the `NvidiaGpuPlugin` cluster add-on's control-plane state — qualifies a selection:

- **`oci-managed` (the default)** — Oracle's GPU node image supplies the driver and toolkit, and the `NvidiaGpuPlugin` add-on is the `nvidia.com/gpu` advertiser (recorded as `advertiser: external`); the GPU Operator's driver, toolkit, and plugin are all off (profile-owned). Its constraint requires the add-on **installed and ACTIVE**.
- **`operator-managed`** (`aicr recipe ... --profile gpuStack=operator-managed`) — bring-your-own driverless image with the add-on **removed**: the GPU Operator owns driver, toolkit, and plugin, and the DRA driver root moves to the operator install path in lockstep. Its constraint requires the add-on **absent**.

The signal is supplied as an `oci ce cluster list-addons --cluster-id <cluster-ocid> --all --output json` dump via `--oke-addons` on `aicr snapshot` and `aicr validate` (projected into `K8s.oke-addons.nvidia-gpu-plugin`); it is evaluated at snapshot-based generation and re-evaluated by the validate readiness pre-flight, failing closed on any other add-on lifecycle state or a missing reading. Per-node label disablement (`oci.oraclecloud.com/disable-gpu-device-plugin`) is out of contract — it leaves the add-on installed. The exactly-one-advertiser rationale is the same as [GKE's](#gke-device-plugin-ownership), and the profile closure-locks the ownership tuple the same way — switching modes is a recipe-generation decision, never a `--set`.

**Legacy device-plugin tripwire.** Older OKE clusters ship the plugin through a second, pre-add-on mechanism, a `kube-system/nvidia-gpu-device-plugin` DaemonSet reconciled by the legacy Kubernetes addon-manager, which `list-addons` cannot see. The snapshot observes that DaemonSet directly (`K8s.oke-legacy-plugin.nvidia-gpu-device-plugin`), and `operator-managed` additionally requires it `none` (absent or fully disabled), so a legacy cluster whose add-on reads `absent` still fails closed instead of double-advertising; remediation is the per-pool `oci.oraclecloud.com/disable-gpu-device-plugin=true` label or migration to the managed add-on. A same-named DaemonSet without the addon-manager `Reconcile` label reads `unknown` and also fails closed, and the node label does not change that reading. Resolve the DaemonSet's ownership and remove it if it is the conflicting workload, or migrate to the managed add-on. `oci-managed` is deliberately not gated on it. The installed add-on reconciles the same DaemonSet. For the end-to-end flow and the qualification matrices, see [OKE GPU Setup](../integrator/oke-gpu-setup.md).

## NVSentinel Deployment Posture

AICR ships NVSentinel in the upstream chart's **monitoring-only** configuration: it detects GPU and node faults and publishes health events, but takes no automatic action on a node. AICR does not disable remediation — the upstream chart ships it off, and AICR inherits that default rather than overriding it.

`recipes/components/nvsentinel/values.yaml` enables and disables no NVSentinel *component*. It carries deployment-shaping values: `fullnameOverride`, tolerate-all scheduling so GPU-node DaemonSets land on tainted nodes, `networkPolicy.enabled: false` (the metrics policy otherwise blocks cert-manager webhook traffic in the same namespace), `platformConnector` resources, and `janitor-provider.csp.provider: generic`, which selects the reboot mechanism used *if* remediation is later enabled but does not enable it. The GPU-reset action map and the pinned reboot Job image come with the [remediation steps](#graded-remediation), not this file. It also tunes which *checks* an already-on component runs: `syslog-health-monitor.enabledChecks` adds `SysLogsNICDriverError` to the three GPU checks the chart enables by default — see [NIC and fabric fault detection](#nic-and-fabric-fault-detection). Every component on/off default below is the chart's.

**On by default** — the detection path:

| Component | Role |
|---|---|
| `gpuHealthMonitor` | GPU fault detection on nodes running DCGM 4.x |
| `syslogHealthMonitor` | node syslog fault detection (two DaemonSets) |
| `metadataCollector` | node and GPU inventory (`nvidia-metadata-collector`), and the pod-to-device annotation partial drains read (`pod-device-mapper`) |
| `labeler` | applies `nvsentinel.dgxc.nvidia.com/driver.installed` and `dcgm.version` (`nvidia-labeler`), and `kata.enabled` and the device counts (`labeler`) |
| `platformConnector` | health-event ingest socket |

**Off by default** — the datastore and remediation path:

| Component | What enabling it does |
|---|---|
| `mongodbStore` | deploys the chart's embedded datastore; AICR's remediation steps leave it off and use `nvsentinel-mongodb` instead |
| `faultQuarantine` | cordons a node on a qualifying fault |
| `nodeDrainer` | drains a quarantined node; at the chart default it waits for workloads to finish rather than evicting them |
| `faultRemediation` | decides the remediation action |
| `janitor` / `janitorProvider` | executes it — GPU reset, reboot or terminate |

Also off: `healthEventsAnalyzer`, `lifecycleManager`, `cspHealthMonitor`, `kubernetesObjectMonitor`, `nvcreCertificationMonitor`, `nicHealthMonitor`, `slurmDrainMonitor`, `preflight`, `eventExporter`, `inclusterFileServer`, `k8sdatastoreCrds`, `nvhvHealthMonitor`. Verified against chart `v1.36.0`, the version pinned in `recipes/registry.yaml`.

**Upgrading from v1.34.0:** migrate any nodes still on DCGM 3.x first. NVSentinel v1.36.0 does not monitor GPUs on nodes labeled `nvsentinel.dgxc.nvidia.com/dcgm.version=3.x`. Follow the [upstream migration guide](https://github.com/NVIDIA/NVSentinel/blob/v1.36.0/docs/deprecations/gpu-health-monitor-dcgm-3-support-removal.md) and the NVSentinel steps in the regenerated bundle's `UPGRADING.md`.

Two entries above are turned back on by AICR's shipped recipes: `nicHealthMonitor` on AKS and OKE (see [NIC and fabric fault detection](#nic-and-fabric-fault-detection)), and `slurmDrainMonitor` on every `platform: slurm` recipe (see [Slurm Drain Monitor](#slurm-drain-monitor)). The remediation components are turned on only by the opt-in [remediation steps](#graded-remediation), which bring their own datastore rather than `mongodbStore`, `healthEventsAnalyzer` only by the opt-in [analyzer mixin](#health-events-analyzer), `eventExporter` only by the opt-in [event exporter mixin](#health-event-export), `inclusterFileServer` only by the opt-in [log collector mixin](#diagnostics-capture), `lifecycleManager` only by the opt-in [node validation mixin](#node-validation), and `cspHealthMonitor` only by the opt-in [CSP Health Monitor mixins](#cloud-maintenance-events).

**The practical effect.** A stock AICR bundle surfaces GPU faults; it does not act on them. A node that needs a reboot is reported, not rebooted, and an operator intervenes. That is deliberate: `janitor` can reboot or terminate nodes, and enabling it without the operator having chosen to is not a safe default.

**On `rke2-sles`.** SLES 16 enforces SELinux by default and RKE2 runs with `selinux: true`, so confined (`container_t`) pods cannot use their host paths, such as the `platform-connectors` socket ([NVIDIA/NVSentinel#1953](https://github.com/NVIDIA/NVSentinel/issues/1953)). The `rke2-sles` overlay sets the chart's `global.seLinuxOptions` to `type: spc_t`, which disables SELinux confinement for every non-privileged NVSentinel pod that mounts a host path, also with opt-in components or audit logging on. In a stock `rke2-sles` bundle those are the `platform-connectors`, `gpuHealthMonitor`, `syslogHealthMonitor` and `pod-device-mapper` DaemonSets. Nodes with SELinux disabled ignore the setting.

### Audit Logging and Tracing

Both are off by default and independent of the detection/remediation path above — pure observability, no datastore, no remediation dependency.

**Opt in via the `nvsentinel-observability` mixin** (`recipes/mixins/nvsentinel-observability.yaml`) on your own leaf overlay:

```yaml
# your-leaf-overlay.yaml
spec:
  mixins:
    - nvsentinel-observability
```

**This overlay must be part of the resolved catalog** -- either an embedded overlay in `recipes/overlays/` (a real PR to this repo) or a file under an external `--data <dir>/overlays/` directory (`aicr recipe --data <dir> ...`, `aicr bundle --data <dir> ...`). An external `--data` directory must also carry a `registry.yaml` at its root even when it adds nothing but an overlay; see [the minimal stub](../integrator/data-extension.md#registryyaml-is-required). Passing your leaf overlay file directly to `aicr bundle -r <file>` or `aicr validate -r <file>` does **not** work for this (`aicr recipe` has no equivalent flag -- it only builds a recipe from criteria or an AICRConfig `--config` file, never loads an existing overlay directly): AICR auto-hydrates a directly-passed overlay by re-resolving its `spec.criteria` against the catalog (so a bare `aicr recipe` step isn't required first) -- it does not read `spec.mixins` or any other field from that file. A leaf overlay containing `mixins: [nvsentinel-observability]` that is never registered via `--data` therefore cannot contribute it, and AICR rejects the direct load with `INVALID_REQUEST` naming the dropped mixin rather than shipping a bundle without audit logging and tracing. A mixin that another applied overlay in the chain already supplies is not reported, since its content did reach the recipe.

**Has no effect if `nvsentinel` is disabled by the chain.** The OCP overlay, for example, sets `nvsentinel`'s `overrides.enabled: false`; composing this mixin on top still succeeds (a `slog.Warn` names the mixin and the disabled component, but the recipe/bundle call itself returns success either way) and produces values nothing ever reads. Confirm `nvsentinel` isn't disabled elsewhere in your chain before relying on this mixin.

`nvsentinel` is always in a recipe's inheritance chain (`recipes/overlays/base.yaml`), so this mixin composes onto an already-chained component -- something AICR's mixin-merge guard (`pkg/recipe/metadata_store.go`, ADR-005's "Silent constraint override" mitigation) otherwise hard-errors on. The mixin is allowed through a narrower gate, not a blanket relaxation: `nvsentinel`'s own registry entry (`recipes/registry.yaml`) explicitly allowlists the exact leaf paths (`mixinSafeOverridePaths`) a mixin may set on it -- `global.auditLogging.*` and `global.tracing.enabled`/`.insecure` -- and `mixinOverridesSafeForMerge` rejects, at compose time, both a path outside that allowlist and a path that collides with one your own leaf (or another mixin) already set, rather than silently letting one value overwrite the other. `global.tracing.endpoint` is deliberately excluded from the allowlist: it must always come from you, not the mixin.

The mixin sets:

```yaml
global:
  auditLogging:
    enabled: true
    logRequestBody: false   # request bodies may carry sensitive data
    maxSizeMB: 100           # explicit, not inherited -- matches chart default today
    maxBackups: 7
    maxAgeDays: 30
    compress: true
  tracing:
    enabled: true
    insecure: false          # collector endpoint is expected to use TLS
```

You must still supply the endpoint yourself -- either on your own leaf's `componentRefs` (the mixin's allowlist deliberately excludes it, but your leaf owns its own values) or at bundle time. `aicr bundle` fails closed without it:

```shell
RECIPE="recipe.yaml"  # replace with your recipe file
aicr bundle -r "${RECIPE}" \
  --set nv-sentinel:global.tracing.endpoint=otel-collector.example:4317 \
  -o ./bundles
```

If your leaf needs a different value for something the mixin already sets (a different retention policy, for instance), you cannot set it on your leaf *and* adopt the mixin: the retention paths are allowlisted, but the mixin already owns them, so a leaf setting them too is rejected as a collision rather than silently overwritten. Set them directly on your own leaf's `componentRefs` *instead of* adopting the mixin -- the same pattern `recipes/overlays/vera-rubin-nvl72-rke2-ubuntu-training.yaml` uses for other `nvsentinel` values -- or override at bundle time with `--set`/`--set-json`.

**Audit logging** (`global.auditLogging.enabled`) writes a durable, rotated JSON record of every write NVSentinel makes to the Kubernetes API or a cloud API, to `/var/log/nvsentinel/{POD_NAME}-audit.log` on `platform-connectors` (the root chart's DaemonSet — it renders under that name regardless of `fullnameOverride`), `labeler` and `nvidia-labeler`. Retention is set explicitly (`maxSizeMB: 100`, `maxBackups: 7`, `maxAgeDays: 30`, `compress: true`) rather than inherited from the chart default, so a future upstream default change can't silently alter it. `logRequestBody` stays `false`: request bodies may carry sensitive data. The mount is a hostPath (`DirectoryOrCreate`) — any process with host filesystem access can read the file once it exists, independent of Kubernetes RBAC. AICR ships no log forwarder; collecting the file off the node is the operator's responsibility.

**Disk cost, precisely.** The filename embeds the pod's own name (`{POD_NAME}-audit.log`), and lumberjack's rotation only knows about the *current* process's own filename — it has no way to find or clean up files a previous pod instance left behind. So each live pod costs up to 100 MB (current file) plus 7 compressed backups before rotation catches up, and that's a **per-pod-identity** cost, not a bounded per-node cost: `platform-connectors` is a DaemonSet (one pod per node, so this recurs on every node, but a given node's pod identity is comparatively stable), while `labeler` is a Deployment whose pod gets a new name on every restart or reschedule — each restart starts a fresh rotation set, and the previous pod's files are never rotated away or deleted by NVSentinel itself. Left unmanaged, `/var/log/nvsentinel/` accumulates stale files from every past pod identity. Operators enabling this need their own retention or cleanup policy for the mount path, not just the mixin's built-in rotation numbers.

**Tracing** (`global.tracing.enabled`) emits OpenTelemetry traces to an OTLP collector at `global.tracing.endpoint`. At the pinned chart version, under AICR's current base configuration, the exporter env (`OTEL_EXPORTER_OTLP_ENDPOINT`/`_INSECURE`) renders on the `platform-connectors` DaemonSet only — so enabling tracing does not instrument the other workloads AICR deploys today (including `labeler`, which does receive audit logging). The chart instruments additional workloads (event-exporter, fault-remediation, node-drainer) when those optional subcharts are enabled, which AICR's base values do not do. `TestNVSentinelObservabilityChartRender` asserts that env so a chart bump that drops it is caught. The chart has no `required` guard on that value — `global.tracing.enabled: true` with no endpoint renders and deploys without error, and the exporter fails silently at runtime. AICR closes that gap at bundle time: `CheckNVSentinelTracingEndpointRequired` fails the bundle unless an endpoint is supplied, e.g. `--set nv-sentinel:global.tracing.endpoint=<host:port>`. `insecure` defaults to `false` (the endpoint is expected to use TLS); override with `--set nv-sentinel:global.tracing.insecure=true` for a non-TLS collector.

### Kubernetes Object Monitor

`kubernetesObjectMonitor` is off by default (see the table above). It evaluates CEL predicates against live Kubernetes objects on a resync loop and, when a predicate turns true, emits a health event that the platform connector turns into a node condition — cordon and drain follow only when the quarantine or remediation step is composed (see [Graded remediation](#graded-remediation)). It is the runtime complement to `aicr validate`'s install-time DaemonSet checks: `aicr validate` catches a broken rollout once, at install; the Object Monitor keeps watching afterward, so a driver pod that starts crashlooping weeks later still produces a signal.

**Opt in via the `nvsentinel-object-monitor` mixin** (`recipes/mixins/nvsentinel-object-monitor.yaml`) on your own leaf overlay:

```yaml
# your-leaf-overlay.yaml
spec:
  mixins:
    - nvsentinel-object-monitor
```

**This overlay must be part of the resolved catalog** -- either an embedded overlay in `recipes/overlays/` (a real PR to this repo) or a file under an external `--data <dir>/overlays/` directory (`aicr recipe --data <dir> ...`, `aicr bundle --data <dir> ...`). An external `--data` directory must also carry a `registry.yaml` at its root even when it adds nothing but an overlay; see [the minimal stub](../integrator/data-extension.md#registryyaml-is-required). Passing your leaf overlay file directly to `aicr bundle -r <file>` or `aicr validate -r <file>` does **not** work for this (`aicr recipe` has no equivalent flag): AICR auto-hydrates a directly-passed overlay by re-resolving its `spec.criteria` against the catalog, not by reading `spec.mixins` or any other field from that file. Confirm the mixin actually applied by checking the generated recipe's `nvsentinel` componentRef for `global.kubernetesObjectMonitor.enabled` before bundling.

`nvsentinel` is always in a recipe's inheritance chain (`recipes/overlays/base.yaml`), so this mixin composes onto an already-chained component -- something AICR's mixin-merge guard (`pkg/recipe/metadata_store.go`, ADR-005's "Silent constraint override" mitigation) otherwise hard-errors on. It is allowed through a narrower gate, not a blanket relaxation: `nvsentinel`'s own registry entry (`recipes/registry.yaml`) explicitly allowlists the exact leaf paths (`mixinSafeOverridePaths`) a mixin may set on it -- `global.kubernetesObjectMonitor.enabled` and `kubernetes-object-monitor.policies` -- and `mixinOverridesSafeForMerge` rejects, at compose time, both a path outside that allowlist and a path that collides with one your own leaf (or another mixin) already set.

**Has no effect if `nvsentinel` is disabled by the chain.** `recipes/overlays/ocp.yaml`, for example, sets `nvsentinel`'s `overrides.enabled: false` (no OLM variant exists yet). Composing this mixin on top still succeeds -- a `slog.Warn` names the mixin and the disabled component, but the recipe/bundle call returns success either way -- and produces values nothing ever reads. Set `overrides.enabled: true` on `nvsentinel` in your own leaf before adding this mixin, and confirm nothing later in your chain disables it again.

The mixin carries two policies adopted from NVSentinel's own `docs/monitoring-critical-operators.md`, with two deliberate deviations. First, the namespaces: upstream hardcodes `network-operator`, but this registry deploys that component into `nvidia-network-operator`, and the `os-talos` mixin relocates both operators again into `privileged-`-prefixed namespaces. Each policy therefore matches **both** namespaces its component can land in -- a policy naming only one watches a namespace nothing runs in, and never fires. Second, and following from that, `resource.namespace` is left unset (it accepts a single namespace), so the informer watches Pods cluster-wide exactly as upstream's own policies do.

Both policies fire when a **DaemonSet-owned Pod** in a watched namespace has been scheduled to a node, has been running past a **30-minute grace period**, and is unhealthy -- phase other than `Running`/`Succeeded`, or a container in `CrashLoopBackOff`:

| Policy | Namespaces watched | `errorCode` |
|---|---|---|
| `gpu-operator-pods-health` | `gpu-operator`, `privileged-gpu-operator` | `GPU_OPERATOR_POD_UNHEALTHY` |
| `network-operator-pod-health` | `nvidia-network-operator`, `privileged-network-operator` | `NETWORK_OPERATOR_POD_UNHEALTHY` |

**What these policies do not catch.** The predicate requires a Pod that is scheduled (`spec.nodeName` set) and has a `status.startTime`, because a health event has to be attached to a node. A DaemonSet Pod the scheduler never placed -- Pending because no node can satisfy its requests -- has neither, so it never fires, at any elapsed time. Nor does a Pod whose *phase* is `Running` while a container is wedged in a state other than `CrashLoopBackOff` (`ImagePullBackOff` on a restart, `CreateContainerConfigError`, a permanently failing readiness probe), or a k8s ≥1.29 native sidecar crash-looping at phase `Running`: `initContainerStatuses` is not inspected. An init container that crash-loops *before* the Pod reaches `Running` is caught, via the phase clause.

**Each policy matches only its own operator's operands.** Namespace plus "owned by a DaemonSet" would not be enough: an unrelated DaemonSet an administrator happens to run in `gpu-operator` or `nvidia-network-operator` would, once unhealthy past the grace period, raise a *fatal* event and node condition blaming the operator. Each predicate therefore also requires the label that operator stamps on the DaemonSet pods it owns. The two are not the same label, and neither is a documented API. The GPU Operator label was confirmed on live deployments; the Network Operator label was verified from the pinned release's source and documentation, with the prior release exercised on Kind:

| Operator | Required label | Coverage |
|---|---|---|
| `gpu-operator` (v26.7.3) | `app.kubernetes.io/managed-by: gpu-operator` | Confirmed on a live H100 cluster at v26.7.0 and re-read on a live GB300 cluster at v26.7.1 and v26.7.2, and unchanged in the v26.7.3 source, whose diff touches no operand label: all nine operand DaemonSets (driver, toolkit, device-plugin, DCGM, DCGM exporter, validator, GFD, MIG manager, MPS control), and the running Pods inherit it. The bundled node-feature-discovery subchart does not carry it and is out of scope. |
| `network-operator` (26.7.1) | `ds-owner: NicClusterPolicy` | Verified in the v26.7.0 source and docs, and unchanged in v26.7.1, which touches nothing under `pkg/` or `manifests/`; the earlier 26.4.1 behavior was also exercised on Kind. The label is applied per-operand, not uniformly, so coverage depends on which `NicClusterPolicy` a recipe ships -- see below. |

**Network Operator coverage is partial, and it varies by recipe.** The `ds-owner` label is stamped per operand rather than by a shared helper, so which components a policy watches depends on what that recipe's `NicClusterPolicy` enables:

| `recipes/components/network-operator/manifests/` | Operands enabled | Watched |
|---|---|---|
| `nic-cluster-policy-generic-gb300.yaml` | ofedDriver, rdmaSharedDevicePlugin | both |
| `nic-cluster-policy-oke-gb200.yaml` | rdmaSharedDevicePlugin | yes |
| `nic-cluster-policy-aks.yaml` | ofedDriver, rdmaSharedDevicePlugin, docaTelemetryService | first two; `docaTelemetryService` unverified |
| `nic-cluster-policy-oke-l40s.yaml` | nvIpam, secondaryNetwork, sriovDevicePlugin | **none confirmed** -- `nv-ipam-node` demonstrably omits the label, the other two are unverified |

The RDMA driver and shared device plugin — the components whose failure actually means a node can no longer run RDMA workloads — are covered everywhere they are deployed. The uncovered cases fail by staying silent rather than by raising a wrong event, which is the safe direction, but on OKE L40S the network policy should not be relied on until those operands are checked against a cluster with RDMA NICs.

Because neither label is contractual, an operator release that renames one would turn that policy into a silent no-op — and nothing inside this repo can detect that, since the labels come from the operators' own controllers rather than from any chart AICR renders. Each assumption is therefore bound to the version it was verified against: `TestObjectMonitorOperandIdentityPinnedToVerifiedVersion` fails the moment `gpu-operator` or `network-operator` is bumped in `recipes/registry.yaml`, forcing whoever bumps it to re-read the labels off the new release first. That converts a silent no-op into a required revalidation step; it is not a live check.

**The grace period debounces Pod age, not unhealthiness.** `status.startTime` is when the Pod started, so for a Pod that has been up for weeks -- the case this mixin exists for -- the 30-minute floor is already satisfied and a brief container restart fires immediately. The floor suppresses events during a rollout; it does not require a fault to persist for 30 minutes.

**Event handling is the chart's default, `processingStrategy: EXECUTE_REMEDIATION`.** The mixin does not set it, so events flow through NVSentinel's normal path (a node condition, plus cordon and drain when the quarantine or remediation step is composed; see [Graded remediation](#graded-remediation)). The subchart also offers `STORE_ONLY`, which records events without acting on them; it is not on `nvsentinel`'s `mixinSafeOverridePaths` allowlist, so set it on your own leaf's `componentRefs` if you want it.

**RBAC worth naming:** the subchart's ClusterRole grants `nodes: get/list/watch/patch/update` unconditionally, independent of which policies you configure. That is not read-only -- it is how the node condition gets written.

**Watch load is the chart's defaults, inherited deliberately.** Because each policy must match two namespaces, `resource.namespace` cannot be set, so the monitor keeps a cluster-wide Pod informer -- the same shape as upstream's own policies. The mixin leaves `resyncPeriod` (5m) and `maxConcurrentReconciles` (1) at the subchart defaults; on the clusters AICR targets that is a single informer over Pods, not a per-policy one. Neither is on `nvsentinel`'s `mixinSafeOverridePaths`, so tuning them means setting them on your own leaf's `componentRefs` rather than through a mixin. [#2430](https://github.com/NVIDIA/aicr/issues/2430) owns requalifying those defaults against real cluster sizes.

Both policies set `isFatal: true` and leave `quarantineOverrides`/`drainOverrides` unset -- deliberately, not by omission. No shipped recipe enables a quarantine component, so `isFatal: true` produces only a node condition there. With the quarantine or remediation step composed (see [Graded remediation](#graded-remediation)), the same policies drive an actual cordon/drain when an operator DaemonSet pod stays unhealthy past the grace period -- which is the correct behavior for a fault that means the node can no longer safely run GPU or RDMA workloads, not an accident of inheriting upstream's default.

**`node-not-ready` is deliberately dropped, not inherited.** The `kubernetes-object-monitor` subchart ships a third policy by default, `node-not-ready` (watches `Node` for `Ready=False`); setting `kubernetes-object-monitor.policies` replaces that default list wholesale (Helm values do not merge lists), so this mixin does not carry it forward. It is a general node-readiness signal unrelated to this mixin's scope (operator DaemonSet pod health) and would enable a new class of node-cordon behavior nobody asked for here. Adopt it explicitly, with its own deliberate `isFatal`/quarantine decision, via your own leaf overlay's `componentRefs` if you want it.

### Preflight Checks

Off by default. NVSentinel's preflight is a mutating admission webhook that appends init containers to GPU pods, so the node runs hardware checks *before* your workload's own containers start.

**These checks gate.** A node that fails one leaves the pod in `Init:Error` — the workload's own containers never start — and the failure is recorded on the node: a **fatal** result becomes a NodeCondition named after the check, while an **unhealthy but non-fatal** result becomes a Kubernetes Event instead. (They are alternatives, not both.) That is the point: the job fails in seconds rather than hanging minutes into training. Nothing is cordoned, drained or rebooted unless the quarantine or remediation step is also composed (see [Graded remediation](#graded-remediation)).

**Opt in via the `nvsentinel-preflight` mixin** (`recipes/mixins/nvsentinel-preflight.yaml`) on your own leaf overlay:

```yaml
# your-leaf-overlay.yaml
spec:
  mixins:
    - nvsentinel-preflight
```

On a leaf that declares `runai-cluster` (the `platform=runai` leaves), compose `nvsentinel-preflight-runai` as well. The preflight controller exits until the PodGroup CRD exists, and on those leaves `runai-cluster` installs it; the companion mixin orders `nvsentinel` after `runai-cluster`, and the bundle gate fails without it:

```yaml
# your-runai-leaf-overlay.yaml
spec:
  mixins:
    - nvsentinel-preflight
    - nvsentinel-preflight-runai
```

The catalog-registration rule described under [Audit Logging and Tracing](#audit-logging-and-tracing) applies here too: the overlay must be in the resolved catalog — committed to `recipes/overlays/`, or placed at `<dir>/overlays/` and loaded with `--data <dir>`. Passing the file directly to `aicr bundle -r` or `aicr validate -r` hydrates it from `spec.criteria` alone and never reads `spec.mixins`, so the mixin cannot compose that way; AICR rejects the load with `INVALID_REQUEST`, naming the mixins that were dropped, rather than shipping a bundle without them. The "has no effect if `nvsentinel` is disabled by the chain" caveat applies equally, as does the allowlist mechanism — `nvsentinel`'s `mixinSafeOverridePaths` entry names each `preflight.*` leaf path this mixin may set, and anything outside it fails at compose time.

**Two gates, not one.** Adopting the mixin only deploys the webhook. Nothing is injected until you also label the namespaces whose pods should be checked:

```shell
NAMESPACE="my-namespace"  # replace with a namespace whose GPU pods should be checked
kubectl label namespace "${NAMESPACE}" nvsentinel.nvidia.com/preflight=enabled
```

Within a labeled namespace, only pods that request a GPU resource (`nvidia.com/gpu`) are mutated; everything else passes through untouched.

**Adopting this on a cluster that already runs NVSentinel needs one manual step.** The preflight subchart ships its `PreflightConfig` CRD under `crds/`, and Helm installs a `crds/` directory only on `helm install`, never on `helm upgrade`. A cluster that installed NVSentinel *before* adopting this mixin had the subchart — and therefore its CRD — pruned by the `global.preflight.enabled` condition, so enabling the mixin later cannot backfill it. The controller still admits and injects correctly, but its `preflightconfig` controller never starts and it logs `no matches for kind "PreflightConfig"` every 10 seconds. Apply the CRD once, from the chart:

```shell
CHART="path/to/nvsentinel"  # replace with the path to the unpacked nvsentinel chart
kubectl apply -f "${CHART}/charts/preflight/crds/preflight.nvsentinel.nvidia.com_preflightconfigs.yaml"
```

A fresh bundle install is unaffected, which is also why CI does not catch this — every bundle in CI is a first install.

**What the mixin sets:**

```yaml
global:
  preflight:
    enabled: true
preflight:
  processingStrategy: EXECUTE_REMEDIATION   # chart default; the checks gate
  webhook:
    failurePolicy: Ignore             # chart default is Fail
  gangCoordination:
    enabled: true
  gangDiscovery:
    name: kai
    annotationKeys: [pod-group-name]
    podGroupGVR:
      group: scheduling.run.ai
      version: v2alpha2
      resource: podgroups
    minCountExpr: "podGroup.spec.minMember"
  initContainers:                       # restated from the chart, see below
    - name: preflight-dcgm-diag         #   one DCGM address, not the chart's list
    - name: preflight-nccl-loopback     #   adds SKIP_BANDWIDTH_CHECK
    - name: preflight-nccl-allreduce
      defaultEnabled: false
```

The mixin also restates `preflight.initContainers` in full — all three checks, taken from the chart with three deviations:

- `defaultEnabled: false` on `preflight-nccl-allreduce`. The next section explains why.
- `SKIP_BANDWIDTH_CHECK: "true"` on `preflight-nccl-loopback`.
- A single `DCGM_HOSTENGINE_ADDR` on `preflight-dcgm-diag`: `nvidia-dcgm.gpu-operator.svc:5555`, the GPU Operator's ClusterPolicy-mode hostengine. From v1.25.0 the chart ships a candidate list that also names the GPUCluster-mode `nvidia-dcgm-dra` Service; the bundle gate verifies one address and rejects a list.

Restating means AICR now pins that list's contents (both images, both bandwidth thresholds, and `DCGM_HOSTENGINE_ADDR`), so a chart bump cannot move them silently. `TestNVSentinelPreflightInitContainersMatchChart` renders the mixin's list against the chart's own and fails on any drift beyond those three deviations. That test runs weekly, not on every PR, so a chart bump can merge before it fires.

**`failurePolicy: Ignore` is deliberate.** The webhook sits in the pod-creation path, so the chart's `Fail` would turn a webhook outage into a pod-creation outage for every labeled namespace. `Ignore` trades a missed check for availability — the right default while this is new, and worth revisiting once it has field time. The cost is that a broken webhook is *silent*: pods are admitted unchecked, with no error anywhere. `recipes/checks/nvsentinel-preflight/health-check.yaml` detects exactly that, including the case where cert-manager has not injected the webhook's CA bundle — but **nothing runs it for you**. It is deliberately not registry-linked (the mixin is opt-in, so `make check-health-all` would run it against recipes that never deploy preflight), which is the same treatment `nvsentinel-observability` gets. Run it yourself after adopting the mixin:

```shell
make check-health COMPONENT=nvsentinel-preflight
```

Until you do, a webhook that never came up is indistinguishable from one that is working.

**`processingStrategy: EXECUTE_REMEDIATION` is the chart default, kept deliberately.** It is what makes the init container's exit code gate the pod. The obvious-looking alternative, `STORE_ONLY`, is a trap: each check converts its own failure to exit code 0 (upstream logs `Check failed (STORE_ONLY — not blocking pod)`), *and* `platform-connectors` filters `STORE_ONLY` events out before they become a NodeCondition or a Kubernetes Event. Without a datastore, which AICR deploys only with a [remediation step](#graded-remediation), that combination would ship the cost of the checks with no gate and no record — the only trace of a failure would be an init-container log that disappears with the pod.

**The name is misleading here: nothing is remediated.** The strategy controls whether the event is processable, not whether anything acts on it. All six NVSentinel remediation components (`faultQuarantine`, `nodeDrainer`, `faultRemediation`, `janitor`, `lifecycleManager`, `janitorProvider`) default off and no shipped recipe enables any. `fault-quarantine`, the only consumer that would cordon or drain, acts only when the quarantine or remediation step is composed (see [Graded remediation](#graded-remediation)). Without those steps the complete effect is: the pod is stranded, and the node gets either a NodeCondition (fatal) or a Kubernetes Event (non-fatal).

**What this means operationally:** a bad GPU now blocks the pods scheduled onto it. That is the intended behavior, but it is a real change in failure mode — budget for pods sitting in `Init:Error` rather than running slowly. `failurePolicy: Ignore` limits the blast radius of a *webhook* outage, not of a failing check.

**One asymmetry worth knowing:** the strategy affects *check* failures. A check that cannot load its own configuration exits non-zero regardless.

**Gang discovery points at KAI.** The chart's default (`{}`) relies on native Kubernetes gang-scheduling APIs that exist only on 1.35+/1.36+, while AICR's floor is 1.33 and managed control planes do not expose the alpha gates — so it is pointed at KAI's `PodGroup` CRs instead. `annotationKeys` is load-bearing, not decorative: upstream builds a PodGroup discoverer only when `name`, `annotationKeys` (or `labelKeys`), a full `podGroupGVR` and `minCountExpr` are all present, and anything short of that fails fast at controller startup. Because the controller validates the `PodGroup` CRD at startup and fails closed, the mixin adds `kai-scheduler` as a `dependencyRef` on `nvsentinel` so a DAG-stratified deployer applies the scheduler first. Every shipped recipe already carries `kai-scheduler`, and `TestMixinNVSentinelPreflight_ComposesOntoEveryLeaf` keeps it that way.

Gang coordination also makes the chart generate the `preflight-gang-discovery-builtin` ClusterRole from `podGroupGVR` and aggregate it into the role the controller binds — which is why the mixin ships no RBAC of its own.

**The multi-node check is configured but off by default.** `preflight-nccl-allreduce` needs gang context, and the webhook injects `POD_NAME` into it *only* when the pod already carries a gang annotation at creation time. A plain GPU pod would get the container without that variable, and the check exits on the missing variable — stranding a pod in `Init:Error` on perfectly healthy hardware. So the mixin ships it disabled and you request it per pod, with **both** annotations:

```yaml
metadata:
  annotations:
    pod-group-name: my-gang
    nvsentinel.nvidia.com/preflight-checks: "preflight-dcgm-diag,preflight-nccl-loopback,preflight-nccl-allreduce"
```

The entry stays in the list rather than being removed, because the webhook resolves an annotation-requested name against every configured check — deleting it would turn this opt-in into a pod-creation error. **This path is exercised only at admission time in CI**: the e2e asserts the container and its `POD_NAME` are injected, but nothing in AICR has ever run the check itself.

**The checks cost startup time.** Two init containers run in sequence before your workload's first container starts: a DCGM level-2 diagnostic (~2 min) and an NCCL loopback bandwidth test. Budget for this on every GPU pod in a labeled namespace, including short-lived ones — which is the main reason the namespace label exists rather than the mixin turning injection on cluster-wide.

**The check images are not counted in the BOM table.** The three `preflight-*` check images and the `preflight` controller image come from `ghcr.io/nvidia/nvsentinel/` at the chart's own version; see the opt-in image note in [container images](https://github.com/NVIDIA/aicr/blob/main/docs/user/container-images.md).

**Limitations.**

- **Rejected with `os-talos`, at bundle time.** That mixin relocates `gpu-operator` to `privileged-gpu-operator`, where `nvidia-dcgm.gpu-operator.svc:5555` does not resolve. The mixin pins that address and cannot vary it per composition — a second mixin setting the same allowlisted path collides at compose time. Rather than ship a DCGM check that cannot reach its hostengine, `CheckNVSentinelPreflightDCGMReachable` fails the bundle whenever preflight is enabled and gpu-operator is absent, disabled, relocated, or running with `dcgm.enabled: false`.
- **The multi-node check is unusable on Grove-scheduled recipes.** Grove's gang model is hierarchical while preflight assumes one flat PodGroup per gang ([NVIDIA/NVSentinel#1354](https://github.com/NVIDIA/NVSentinel/issues/1354)), so gang discovery finds nothing there. Because the check is off by default this costs nothing unless you request it — and if you do request it on such a recipe, the pod is stranded rather than merely uncoordinated. The two single-node checks are unaffected. Among shipped recipes, every `*-inference-dynamo` leaf is affected and no other leaf is; `aicr recipe list --platform dynamo` lists them. A custom overlay that schedules with Grove and adds this mixin is affected the same way. `TestGroveLeavesAreExactlyTheDynamoLeaves` pins the correspondence -- a Grove leaf under another name, or a dynamo leaf that moves off Grove, fails there.
- **A provider of the PodGroup CRD must stay enabled, and the bundle now enforces it.** The mixin's dependency edge only orders the install — the bundler prunes an edge to a declared-but-disabled component as satisfied externally, so ordering alone would let a bundle look well-formed while `podgroups.scheduling.run.ai` never exists, crash-looping the controller and leaving `failurePolicy: Ignore` to admit every GPU pod unchecked. `CheckNVSentinelPreflightGangSchedulerRequired` blocks that at bundle time unless `kai-scheduler` is enabled or, on the Run:ai leaves, `runai-cluster` is (its chart bundles KAI and installs the same CRD).
- **The loopback bandwidth threshold is not enforced.** The chart's 150 GB/s is calibrated for NVLink, while its own values note PCIe parts need roughly 15 — so on `l40`, `l40s` and `rtx-pro-6000` a healthy GPU would fail it. Because the checks now gate, that would be a pod-creation outage on those recipes, so the mixin sets `SKIP_BANDWIDTH_CHECK: "true"`. The loopback *connectivity* test still runs and still gates; only its bandwidth assertion is skipped. Revisit if upstream gains per-accelerator thresholds. The all-reduce check keeps its 100 GB/s threshold, but it is off by default.
- **A DCGM outage blocks GPU pods.** `preflight-dcgm-diag` treats an unreachable hostengine as a fatal result, so while DCGM is down every GPU pod in an opted-in namespace strands in `Init:Error`. `CheckNVSentinelPreflightDCGMReachable` catches the *configuration* cases at bundle time — gpu-operator absent, disabled, relocated, or running with `dcgm.enabled: false` (which the shipped Kind overlay does) — but it cannot catch a runtime outage. This is the main operational risk of adopting the mixin.


### Node Problem Detector

NVSentinel watches GPUs, drivers, NVLink and syslog. It does not watch the rest of the node, so a read-only root filesystem or a fatal CPU/memory/PCIe error leaves the node taking jobs that all fail — and the fault looks like a workload problem. [node-problem-detector](https://github.com/kubernetes/node-problem-detector) (NPD) already detects these and publishes them as Node Conditions; the Object Monitor policies above turn three of them into NVSentinel health events.

| Node Condition | Reason | Meaning |
|---|---|---|
| `XfsShutdown` | `XfsHasShutdown` | the XFS filesystem shut itself down |
| `CperHardwareErrorFatal` | `CperHardwareErrorFatal` | firmware reported a fatal UEFI CPER hardware error |
| `ReadonlyFilesystem` | `FilesystemIsReadOnly` | the root filesystem remounted read-only |

**AICR installs NPD nowhere by default.** No shipped recipe enables it; the `npd` mixin is opt-in, and `TestNoShippedRecipeAdoptsNPDMixins` keeps it that way. Platform-default adoption, starting with EKS, is deliberately deferred until the policies have been qualified on real clusters — they are still `STORE_ONLY`, and NPD runs privileged.

**Where it is safe to opt in depends on the platform, because a second copy is harmful.** Two NPD DaemonSets race to own the same Node Conditions and one silently loses its writes — no error, just conditions that flap.

**The mixin is supported only on EKS, Kind and RKE2. Every other platform fails closed.**

| Platform | Provider's own NPD | `npd` mixin |
|---|---|---|
| EKS | none | **supported** |
| Kind | none | **supported** |
| RKE2 | none — not in its packaged components | **supported** |
| GKE | enabled by default (COS and Ubuntu images, and as an addon) | blocked at bundle time |
| AKS | enabled by default via the AKS Linux Extension | blocked at bundle time |
| OKE | ships `oke-node-problem-detector`, disabled behind the `oci.oraclecloud.com/oke-node-problem-detector-enabled=true` node label | blocked — the label is operator-settable and invisible at bundle time, so a second instance cannot be ruled out |
| OCP | — | blocked — needs a SecurityContextConstraints binding AICR does not ship |
| CKS | NPD observed in the reference RTX PRO 6000 cluster; provider-wide ownership is unqualified | blocked — CKS is not on the verified allowlist |
| LKE, BCM, Metal3, k0s, MK8s, NVKE, NKP, Mistral, generic | unverified | blocked until someone confirms they run none |

The gate is an allowlist, not a denylist: a platform is permitted only once someone has checked it runs no NPD of its own. To qualify a new one, verify that, then add it to `npdQualifiedServices` in `pkg/bundler/validations/checks.go`.

`CheckNPDNotDuplicatingProviderNPD` enforces that at bundle time. It permits only the platforms verified to run no NPD of their own — `eks`, `kind`, `rke2` — and rejects everything else with a reason:

| Rejected | Why |
|---|---|
| `gke`, `aks` | the provider already runs its own |
| `oke` | Oracle ships one disabled behind a node label; that label is operator-settable and invisible at bundle time, so a second instance cannot be ruled out |
| `ocp` | the privileged DaemonSet needs a SecurityContextConstraints binding AICR does not ship — it would bundle cleanly, then fail admission |
| `os: talos` | `os-talos` relocates privileged components into `privileged-*` namespaces for Pod Security Admission, but not NPD, so it would land in a restricted namespace |
| `cks` | not allowlisted; the reference RTX PRO 6000 cluster already runs NPD, so a second installation has not been qualified |
| `lke`, `bcm`, `metal3`, `k0s`, `mk8s`, `nkp`, `nvke`, `mistral`, `generic` | unverified — nobody has checked whether they run their own |
| no criteria at all | the platform is unknown, and could be any of the above |

Each rejection names what would resolve it. Disabling the component explicitly (`--set node-problem-detector:enabled=false`) always skips the gate.

**Opt in via the `npd` mixin**, on your own leaf overlay:

```yaml
# your-leaf-overlay.yaml
spec:
  mixins:
    - npd
    - nvsentinel-object-monitor
```

The same catalog-registration rule applies as for the other mixins: the overlay must be committed to `recipes/overlays/` or supplied through `--data <dir>/overlays/`, because `aicr bundle -r` reads only `spec.criteria` from a directly passed file.

**The two mixins are independent, and which you need depends on the platform.** `nvsentinel-object-monitor` carries the policies; `npd` installs the detector that produces the conditions they read. On GKE and AKS the provider's own NPD publishes *some* of them, but not all: measured on live clusters, GKE publishes `XfsShutdown` and `CperHardwareErrorFatal` but names the third `ReadOnlyRootFileSystem`, while AKS publishes only `ReadonlyFilesystem`. Both run customised NPD configs rather than upstream's, so a policy whose condition that provider does not publish simply never fires, and nothing reports that. On OKE it depends on the cluster rather than the recipe: Oracle ships an NPD disabled behind an operator-settable node label, so whether the policies fire at all — and which of the three — is a property of how that cluster was configured, and is not visible at bundle time. Where no provider NPD runs at all (EKS, Kind, RKE2, and the unverified platforms), adopting the policies *without* `npd` gives no coverage whatsoever, for the same silent reason.

**All three NPD policies ship `processingStrategy: STORE_ONLY`**, unlike the operator-health policies alongside them. Upstream recommends `REPLACE_VM` for all three — the most destructive action in the pipeline — and that stays unvalidated until these have run on real clusters. `STORE_ONLY` records the event without acting on it. Two upstream caveats make that caution worth keeping: a `SystemLogMonitor` permanent condition **latches**, staying set after the underlying fault is repaired; and **restarting NPD resets its conditions**, which a consumer can read as recovery and use to cancel an active break-fix pipeline before recovery is confirmed.

**GKE auto-repair already acts on node conditions.** Before enabling anything beyond `STORE_ONLY` on GKE, decide which system owns remediation there — otherwise two systems act on one fault.

NPD runs as a privileged DaemonSet and patches Node status.

The pinned chart (`oci://ghcr.io/deliveryhero/helm-charts/node-problem-detector`) is the one upstream itself documents: the [node-problem-detector installation guide](https://github.com/kubernetes/node-problem-detector#installation) names it as the primary method and gives that exact OCI reference, with hand-applied manifests offered only as the alternative. The project publishes no chart of its own, so this chart comes from a third party, Delivery Hero, which is worth stating plainly for supply-chain review. It is still the upstream-recommended path, not a substitute chosen here. The image it deploys (`registry.k8s.io/node-problem-detector/node-problem-detector`) is upstream Kubernetes' own.

### NIC and Fabric Fault Detection

A degraded InfiniBand or RoCE link is the failure this covers: the port stays UP and keeps passing traffic while the effective bandwidth for every GPU in a collective silently drops, so the job hangs or crashes with no obvious hardware error. NVSentinel splits the detection across three layers, and AICR ships them at two different scopes because they have different hardware requirements.

**Layer 3 — driver faults — is on everywhere.** `syslog-health-monitor` already runs on every GPU node, but AICR inherited the chart's default `enabledChecks`, which lists only the three GPU checks. `recipes/components/nvsentinel/values.yaml` adds `SysLogsNICDriverError` and enables all 11 `nicDriverDetection` patterns, which match `mlx5_core` kernel-log lines: firmware command timeouts, lost health-poll heartbeats, NAPI soft lockups. This adds no image, no component and no RBAC, and the patterns simply never fire on a node with no Mellanox driver loaded — so it is unconditional rather than platform-scoped. Note that `enabledChecks` replaces the chart's list rather than merging with it, so the values file restates all three GPU checks alongside the new one.

**Layers 1 and 2 — link state and link counters — are AKS and OKE only.** These come from the `nic-health-monitor` subchart, which reads sysfs and InfiniBand counters directly. Upstream's support matrix has exactly one row:

> Current scope: Mellanox/NVIDIA InfiniBand and RoCE devices only.

Mapped onto what AICR's overlays actually deploy:

| Platform | Fabric component | `nicHealthMonitor` |
|---|---|---|
| AKS | `network-operator` (ConnectX) | on |
| OKE | `network-operator` (ConnectX) | on |
| EKS | `aws-efa` | off — not Mellanox |
| GKE COS | `gke-nccl-tcpxo` | off — not Mellanox |
| Kind | `network-operator`, simulated | off — no real NICs |

The `nvsentinel-nic-health-monitor` mixin (`recipes/mixins/nvsentinel-nic-health-monitor.yaml`) carries the toggle, and the `aks` and `oke-ol` root overlays reference it. Mixins accumulate down the inheritance chain, so every AKS and OKE leaf gets it without restating it, and a newly added overlay in either family inherits it rather than silently missing it. Compose the mixin on your own leaf overlay to enable it elsewhere:

```yaml
# your-leaf-overlay.yaml
spec:
  mixins:
    - nvsentinel-nic-health-monitor
```

Upstream's validated-platform list covers DGX and OCI hardware and does **not** name Azure. AKS is included here because its GPU pools deploy `network-operator`/ConnectX, which is the actual hardware precondition — not because upstream qualified AKS specifically.

**Both layers ship `processingStrategy: STORE_ONLY`.** This is a deliberate downgrade from the chart's `EXECUTE_REMEDIATION` default, and more conservative than upstream's own example configuration, which reserves `STORE_ONLY` for a single pattern. Several counters — `link_downed` among them — treat any increment as fatal, and the remediation upstream recommends for them is `REPLACE_VM`, the most destructive action in the pipeline. Observation first; revisit once real coverage has been measured.

**`metadataCollector` is a hard dependency.** `nic-health-monitor` reads GPU-to-NIC topology from `/var/lib/nvsentinel/gpu_metadata.json` and has no devices to check without it. Because a missing dependency renders and deploys silently, `CheckNVSentinelNicHealthMonitorRequiresMetadataCollector` blocks the bundle instead: enabling `global.nicHealthMonitor.enabled` with `global.metadataCollector.enabled: false` fails unless `nic-health-monitor.nicInclusionRegexOverride` carries a value the monitor will actually accept. Set is not enough — the gate requires a string with at least one non-empty pattern, and every comma-separated pattern must compile, because the chart writes the value straight into the monitor's config and it refuses to start on one that does not. An override it rejects is not a bypass; it is the same missing inventory in a crash loop. That override is the documented bypass, and it forfeits the automatic management-NIC exclusion along with the dependency, so prefer enabling `metadataCollector`. No shipped overlay disables it.

**Escalation needs the Health Events Analyzer.** The "three events in one hour escalates" behavior lives there, and it needs MongoDB. The [remediation steps](#graded-remediation) deploy MongoDB but no AICR recipe or mixin enables the analyzer, so only fatal events surface.

### Slurm Drain Monitor

When a Slurm health check drains a node, that fact stays inside Slurm: Kubernetes, NVSentinel and AICR's health checks all keep reporting the node as fine. `slurmDrainMonitor` closes that gap on Slinky clusters. The Slinky NodeSet controller mirrors each Slurm node's state onto its worker pod as a `SlurmNodeStateDrain` pod condition, whose message is the Slurm drain reason; the monitor reads it and turns a matching reason into an NVSentinel health event.

**It is on for every `platform: slurm` recipe.** Each `platform: slurm` leaf composes the `nvsentinel-slurm-drain-monitor` mixin (`recipes/mixins/nvsentinel-slurm-drain-monitor.yaml`), and no other leaf does; `TestSlurmDrainMonitorScopedToSlurmLeaves` keeps it that way. A generated Slurm recipe carries `global.slurmDrainMonitor.enabled: true` on its `nvsentinel` componentRef, and lists the monitor's Deployment in that componentRef's `expectedResources` (see below).

**Opting out.** Supply a copy of the Slurm leaf through `--data` with both the `nvsentinel-slurm-drain-monitor` entry removed from `spec.mixins` and the `nvsentinel` `componentRefs` entry removed (it carries only the `expectedResources` line), and use the same `--data` directory for `aicr recipe`, `aicr bundle` and `aicr validate`. A bundle-time `--set nv-sentinel:global.slurmDrainMonitor.enabled=false` on its own is **not** a supported opt-out: it stops the monitor from rendering, but `aicr validate` resolves values from the recipe rather than the bundle, so deployment validation still requires the `slurm-drain-monitor` Deployment and fails. `TestSlurmDrainMonitorOptOutLeaf` covers the supported path.

**It requires `slinky-slurm`.** The monitor watches worker pods in the namespace `slinky-slurm` deploys to (`slurm`), and only `slinky-slurm` creates them. `CheckNVSentinelSlurmDrainMonitorRequiresSlinky` blocks the bundle when the mixin is used on a recipe without `slinky-slurm`, with it disabled, or with the two namespaces out of step, because each of those deploys a monitor that runs and never sees a pod.

**What it reads.** Worker pods are selected with `app.kubernetes.io/name=slurmd,app.kubernetes.io/component=worker`, the labels the Slinky slurm-operator's NodeSet controller sets. Those labels, the condition name, and the `.Message` field were verified against the slurm-operator v1.2.6 source this repo pins (unchanged since v1.2.2). At v1.2.4 and v1.2.5 the operator's default `preStop` also drained a terminating worker with reason `slurm-operator: Pod is terminating`, which the `slurm-operator:` rule below ignores; from v1.2.6 it only marks the node DOWN, so a terminating worker is no longer drained. `TestSlurmDrainMonitorSelectorPinnedToVerifiedSlinkyVersion` fails when `slinky-slurm-operator` is bumped, so the next version is re-checked rather than assumed. A reason that carries several causes (`a; b`) is split on `; `, and each part is matched on its own.

| Drain reason | Result |
|---|---|
| Starts with `[HC]` (a Slurm health check) | Health event `SlurmHealthCheck`, `isFatal: false`, recommended action `CONTACT_SUPPORT` |
| Starts with `slurm-operator:` (Slinky's own drains) | Ignored, so routine operator activity creates no noise |
| Anything else | Ignored |
| The drain clears, or the pod is deleted | Recovery (healthy) event |

**Events are `STORE_ONLY`, and today that means you will not see them in Kubernetes.** NVSentinel's platform connector creates no node condition and no Kubernetes Event for a `STORE_ONLY` event, and no shipped recipe deploys an NVSentinel datastore to keep it (only the opt-in [remediation steps](#graded-remediation) add one). The only trace is a log line from the `platform-connectors` pod on the node the monitor runs on. `platform-connectors` runs one pod per node and `kubectl logs daemonset/...` reads only one of them, so read them all:

```shell
kubectl -n nvsentinel logs -l app.kubernetes.io/name=nvsentinel \
  --all-containers --max-log-requests=50 --tail=-1 | \
  grep '"agent":"slurm-drain-monitor"'
```

The selector can also match NVSentinel's short-lived post-upgrade cleanup Job; the `grep` keeps only the monitor's events.

This is deliberate while pattern coverage is validated: the chart's default, `EXECUTE_REMEDIATION`, would surface each drain as a node Event (the pattern is non-fatal, so not a node condition), and would also hand it to any remediation a recipe enables later. No shipped recipe remediates (remediation is opt-in, see [Graded Remediation](#graded-remediation)), but that coupling is why the step is left to you. To change it, pass `--set nv-sentinel:slurm-drain-monitor.processingStrategy=EXECUTE_REMEDIATION` at bundle time; the mixin owns that path, so setting it in a leaf overlay is rejected as a collision.

**Privileges.** The chart grants a ClusterRole with `pods: get, list, watch` and nothing else; the monitor cannot cordon, evict, label or delete anything. The grant is cluster-wide, but the monitor limits its own watch to the `slurm` namespace. It runs as a single-replica Deployment on a system node and publishes through the platform-connector socket, which exists on every node because `platform-connectors` tolerates every taint.

**Failure behavior.** The monitor keeps no state beyond memory. If it restarts while a node is drained, it publishes the drain again; if a drain clears while it is down, no recovery event is sent. A platform connector that rejects an event (an unauthenticated service account, for example) is logged and not retried.

**Deployment validation checks it.** Each `platform: slurm` leaf lists the `slurm-drain-monitor` Deployment in `nvsentinel`'s `expectedResources`, so `aicr validate --phase deployment` fails when the monitor is missing or not ready, alongside the registry's `nvsentinel` check. A deeper check, which also asserts that the monitor's RBAC is read-only, runs on demand with `make check-health COMPONENT=nvsentinel-slurm-drain-monitor`; it is not registry-linked, because the registry's `nvsentinel` check runs on every recipe and the monitor exists only on Slurm ones.

**Qualification.** `make nvsentinel-slurm-drain-monitor-e2e` bundles the `h100-kind-training-slurm` recipe, installs NVSentinel on Kind, and drives the drain condition on pods carrying Slinky's worker labels: an `[HC]` drain reaches the platform connector as `STORE_ONLY` with no node condition or Event, the undrain publishes the recovery, and `slurm-operator:` and unmatched drains publish nothing. It simulates Slinky's condition write rather than running slurmctld. The real path was also exercised by hand, with `scontrol update NodeName=<node> State=DRAIN Reason="..."` and `State=RESUME` against a full bundle: on Kind with simulated H100s from the `uat-kind-sim` setup, and on EKS with two `p5.48xlarge` nodes, where Slurm reported `gpu:h100:8`. In both, `[HC]` and compound `[HC]` reasons published and recovered, unmatched reasons published nothing, and Slinky itself immediately reverted a `slurm-operator:` drain it had not issued. A drain raised by a Slurm health-check program reacting to a real GPU fault has not been exercised.

### Slurm Drain Through Slinky

On a `platform: slurm` cluster, `node-drainer` cannot drain a Slurm node by itself. Slinky runs a long-lived slurmd pod on each worker node in the `slurm` namespace, which the bundle protects like every namespace the recipe deploys into (see [Drain Scope and Timing](#drain-scope-and-timing)), so `node-drainer` skips it and reports the node drained while its Slurm jobs still run, and repair would then reset or reboot the node under them. Evicting slurmd instead would kill those jobs. The `nvsentinel-slinky-drainer` mixin drains the node through Slurm instead. Compose it with `nvsentinel-quarantine` or `nvsentinel-remediation` (see [Graded Remediation](#graded-remediation)) on a `platform: slurm` leaf; no shipped recipe composes it.

```yaml
# your-leaf-overlay.yaml (a platform: slurm leaf)
spec:
  mixins:
    - nvsentinel-quarantine
    - nvsentinel-slinky-drainer
```

The mixin adds the `slinky-drainer` component, NVSentinel's slinky-drainer plugin at v1.36.0, and turns on `node-drainer.customDrain`. The plugin ships upstream only as Kustomize, so AICR vendors its manifests into the `nvsentinel` namespace: the `slinky-drain-template` ConfigMap `node-drainer` renders each request from and the controller Deployment, pinned by digest. Its `drainrequests.nvsentinel.nvidia.com` CRD is a separate component, `slinky-drainer-crds`, that both `slinky-drainer` and `nvsentinel` depend on, so the deployers install it, and wait for it to be Established, before the plugin or `node-drainer` starts. For each quarantined node:

1. `fault-quarantine` cordons the node, and Slinky's operator marks a cordoned node DRAIN in Slurm, so Slurm starts no new job there.
2. `node-drainer` creates a `DrainRequest` for the node instead of evicting its pods.
3. The plugin annotates the node `nodeset.slinky.slurm.net/node-cordon-reason` with the fault, then waits until every Ready pod in the `slurm` namespace on the node reports Slurm DRAIN and idle: until the node's running jobs finish.
4. It deletes every pod in `slurm` on the node, not-Ready ones without waiting, and marks the request `DrainComplete`. `node-drainer` records the drain as done and deletes the request, and the node moves on, to repair under `nvsentinel-remediation`.

From v1.34.0 `node-drainer` records a completed custom drain as `AlreadyDrained`, which `fault-remediation` reads as drained, and moves the node's `dgxc.nvidia.com/nvsentinel-state` label to `drain-succeeded`, as an eviction drain does; v1.32.0 left it at `draining`.

Slinky's operator drains the Slurm node with the annotation as its reason, so `scontrol show node` shows the fault, for example `Reason=slurm-operator: [T] [NVSentinel] 119 GPU:0,... - <message>`. The `slurm-operator:` prefix keeps the [Slurm Drain Monitor](#slurm-drain-monitor) from reporting the drain back to NVSentinel.

**Every quarantined node goes through the plugin.** AICR sets no label that marks Slurm worker nodes, so `customDrain.nodeSelector` stays empty, and the gate rejects any scope, because a slurmd node outside it would have its jobs evicted. With it empty `node-drainer` refuses to start unless `userNamespaces` and `podDrainPolicies` are empty too. The mixin therefore sets `userNamespaces: []`, and the per-namespace modes under [Drain Scope and Timing](#drain-scope-and-timing) do not apply. Only pods in `slurm` are drained: on a node with no slurmd pod the plugin completes the request at once, and pods in other namespaces keep running into the repair.

**Slurm's control pods must not share slurmd's nodes.** The plugin treats every Ready pod in `slurm` on the drained node as a Slurm worker and waits for it to report DRAIN, which `slurmctld`, `slurmrestd`, the login pod, `slurmdbd` and MariaDB never do, so one of them on a GPU node stalls every drain there. Node labels are not known at bundle time, so the gate accepts only selectors that give one label key different values, such as `--system-node-selector nodeGroup=system --accelerated-node-selector nodeGroup=gpu`; selectors on different keys are rejected, because one node can carry both labels. The cloud Slurm leaves already require both flags. The Kind Slurm leaf leaves slurmd and the control pods unpinned because it is one node, so the gate rejects the mixin there. On a multi-node Kind cluster, label the nodes and pin slurmd and every control pod with `--set-json`, since the leaf's empty selectors also opt them out of `--system-node-selector` and `--accelerated-node-selector`. `--system-node-selector` is still needed for the NVSentinel datastore:

```shell
aicr bundle -r recipe.yaml -o ./bundles \
  --system-node-selector nodeGroup=system \
  --set-json 'slinkyslurm:nodesets.slinky.podSpec.nodeSelector={"nodeGroup":"gpu"}' \
  --set-json 'slinkyslurm:controller.podSpec.nodeSelector={"nodeGroup":"system"}' \
  --set-json 'slinkyslurm:restapi.podSpec.nodeSelector={"nodeGroup":"system"}' \
  --set-json 'slinkyslurm:loginsets.slinky.podSpec.nodeSelector={"nodeGroup":"system"}'
```

**Returning the node to Slurm.** Deleting slurmd runs the Slinky operator's default `preStop`, which marks the Slurm node DOWN and keeps the drain reason it already carries, the `slurm-operator: [T] [NVSentinel] ...` reason above, and the NodeSet recreates slurmd on the node. AICR leaves Slurm's `ReturnToService` at its default, `0`, so the node stays DOWN after it is repaired and uncordoned. Return it with `scontrol update NodeName=<slurm-node> State=RESUME` from the controller pod.

**No time limit.** Neither the plugin nor `node-drainer` enforces one. NVSentinel v1.32.0 removed `customDrain.timeout`, which `node-drainer` never used, so the mixin no longer sets it and a value left in an older bundle is ignored. A job that never ends holds its node in `draining`. End the job, or run `kubectl uncordon` to cancel the workflow as for any quarantined node.

**Not with `nvsentinel-observe`.** `node-drainer` creates `DrainRequest`s even in dry run, so under observe the plugin would wait out the node's jobs and delete its slurmd pods.

**Adding or removing the mixin during a drain.** From NVSentinel v1.32.0, `node-drainer` chooses how to drain a node, through a `DrainRequest` or by pod eviction, once for each health event, records the choice in the event's `drainDecision`, and keeps it. A node already draining by eviction when you add the mixin cannot continue, because the mixin empties `userNamespaces` and `podDrainPolicies`; a node already draining through the plugin when you remove the mixin cannot continue without custom drain. In both cases `node-drainer` waits, logs an error and counts `recorded_builtin_no_pod_policies` or `recorded_custom_drain_unavailable` in `node_drainer_processing_errors_total`. End the quarantine with `kubectl uncordon <node>`; after removing the mixin, also delete the node's request, `drain-<node>-<event ID>`, clearing its finalizer and removing the plugin's cordon reason from the node as in **Uninstalling**. To avoid this, add or remove the mixin while no node is quarantined.

**Privileges.** The plugin's ClusterRole can update and patch every node and delete any pod in the cluster; it uses the pod grant only in `slurm`. From v1.34.0 upstream grants pods through a Role in the Slurm namespace instead; AICR keeps the cluster-wide grant because only `slinky-slurm` creates that namespace, and nothing installs the plugin after it. It runs as non-root with a read-only root filesystem and every capability dropped.

**Bundle-time gate.** `CheckNVSentinelSlurmCustomDrainCoherent` blocks a recipe with `slinky-slurm` and a live `fault-remediation` that does not compose the mixin, so a Slurm recipe that composes `nvsentinel-remediation` without it fails to bundle: the drain would skip slurmd, and the node would be repaired under its running jobs. `nvsentinel-quarantine` alone still bundles on Slurm; it evicts no slurmd and repairs nothing, and the node stays cordoned as the step describes. It also blocks `customDrain` with no live `node-drainer`, in dry run or with a `global.dryRun` that is not a boolean, without `slinky-slurm`, the plugin or its CRD component, with the plugin outside NVSentinel's namespace or watching a namespace other than the one `slinky-slurm` deploys to (with any other the plugin finds no pods and completes every request at once), values that break the plugin's contract (a different kind, resource, completion condition or template, a non-empty `customDrain.nodeSelector`, or a non-empty `userNamespaces` or `podDrainPolicies`), and a Slurm control pod or slurmd whose rendered node selector is empty, or a control pod whose selector gives no label key a different value from slurmd's, so it can land on a slurmd node. It rejects `--dynamic` on the paths it checks.

**Health check.** The `slinky-drainer-crds` check asserts the CRD is Established, and the `slinky-drainer` check asserts that again, the template ConfigMap carries `drain-template.yaml`, and the plugin's Deployment has rolled out.

**Uninstalling.** The `DrainRequest` CRD carries `helm.sh/resource-policy: keep` and the Argo CD `Delete=false,Prune=false` sync options, so uninstalling or pruning `slinky-drainer-crds` leaves the CRD and every request in place. Under the `helm`, `helmfile`, `terraform` and `flux` deployers that holds only once the release itself was installed or upgraded from a bundle that carries `keep`. Helm reads it from the manifest stored in the release record, not from the live CRD, so a release installed from an older bundle still deletes the CRD on uninstall, even if you annotate the live object. Upgrade first, then confirm before you uninstall: `helm get manifest slinky-drainer-crds -n nvsentinel | grep -E '^\s+helm\.sh/resource-policy:'` prints `helm.sh/resource-policy: "keep"`. Under Flux the release is `nvsentinel-slinky-drainer-crds` and helm-controller stores it in the HelmRelease's namespace, which is the bundle's `--flux-namespace`: `helm get manifest nvsentinel-slinky-drainer-crds -n flux-system | grep -E '^\s+helm\.sh/resource-policy:'`. Fleet adds `keep` to every CRD it deploys unless the bundle sets `deleteCRDResources`, which AICR's does not, so an older Fleet bundle loses nothing. Under Argo CD, deleting the Application leaves the CRD, cascading or not, because Argo CD never deletes a CRD when it deletes an Application. A sync that prunes the CRD does delete it, and every request with it, unless the live CRD carries `Prune=false`, which an older bundle does not set. Sync a bundle that carries the options first, then confirm before you remove anything: `kubectl get crd drainrequests.nvsentinel.nvidia.com -o jsonpath='{.metadata.annotations.argocd\.argoproj\.io/sync-options}'` prints `Delete=false,Prune=false`. To remove them, delete the CRD yourself with `kubectl delete crd drainrequests.nvsentinel.nvidia.com`. The plugin puts a finalizer, `nvsentinel.nvidia.com/slinky-drainer`, on each request and removes it only after the node leaves quarantine, so a node still quarantined at uninstall keeps its request, whichever component goes first. Uncordon such nodes first; otherwise a request left behind blocks deleting the CRD until its finalizer is cleared: `kubectl -n nvsentinel patch drainrequest <name> --type=merge -p '{"metadata":{"finalizers":null}}'`. Clearing it by hand skips the plugin's cleanup, which removes the node's `nodeset.slinky.slurm.net/node-cordon-reason` annotation once the node loses its `dgxc.nvidia.com/nvsentinel-state` label. Slinky's operator reuses a reason it finds there the next time the node is cordoned, and the plugin keeps an existing reason rather than writing the new fault, so a later drain would report the old one. Where the annotation starts with `[T] [NVSentinel]`, remove it: `kubectl annotate node <node> nodeset.slinky.slurm.net/node-cordon-reason-`.

**What is qualified.** The render tests pin `node-drainer`'s rendered `[customDrain]` table, mount and RBAC, and the plugin's manifests; a KWOK lane bundles and deploys the mixin with `nvsentinel-quarantine` onto a Slurm leaf; and a Kind e2e (`tests/e2e/nvsentinel-slinky-drainer/`) drives a fatal fault through cordon, `DrainRequest`, the simulated Slurm drain and slurmd pod deletion to `DrainComplete`. The path was also run by hand against slurm-operator 1.2.0 on a two-node Kind cluster with simulated H100s (nvml-mock 0.4.0) and `nvsentinel-remediation`: the cordon drained the Slurm node with the fault as its reason, a running job finished, slurmd was deleted, the request completed, a `GPUReset` was created, and after recovery and `State=RESUME` a new job ran. No CI job runs real Slinky.

### Graded Remediation

Remediation is opt-in, in three steps. Each is a mixin you compose on your own leaf overlay; no shipped recipe composes any of them. Adopt them in order, and stay on a step until its behavior on your cluster is what you expect.

| Mixin | Turns on | Effect |
|---|---|---|
| *(none)* | nothing | monitoring only, as above |
| `nvsentinel-observe` | `faultQuarantine`, `nodeDrainer`, `faultRemediation`, with `global.dryRun: true` | stores fault events and walks them through the pipeline; each stage logs what it would do, and nothing is cordoned, drained or repaired |
| `nvsentinel-quarantine` | `faultQuarantine`, `nodeDrainer` | cordons a node that reports a fatal fault and drains it, force-deleting pods outside the protected namespaces after `deleteAfterTimeoutMinutes`; the node is not repaired |
| `nvsentinel-remediation` | all of the above plus `faultRemediation`, `janitor`, `janitorProvider`, and `fault-quarantine.validation` | cordons, waits for the drain, then repairs the node; a node rebooted for a fatal GPU fault stays cordoned until a DCGM diagnostic passes |

Every step also adds the `psmdb-operator` and `nvsentinel-mongodb` components as NVSentinel's datastore (see **Datastore** below). The remediation step also needs the [`nvsentinel-health-events-analyzer`](#health-events-analyzer) and [`nvsentinel-node-validation`](#node-validation) mixins composed beside it, and the bundle fails without either. To hand nodes to a repair system outside NVSentinel, compose [`nvsentinel-external-remediation`](#external-remediation) beside the remediation or observe step.

```yaml
# your-leaf-overlay.yaml
spec:
  mixins:
    - nvsentinel-observe
```

The steps are mutually exclusive: they set the same toggles, so composing two fails at recipe resolution. To move up a step, replace the mixin name; moving to `nvsentinel-remediation` also requires adding `nvsentinel-health-events-analyzer` and `nvsentinel-node-validation`, or the bundle fails:

```yaml
spec:
  mixins:
    - nvsentinel-remediation
    - nvsentinel-health-events-analyzer
    - nvsentinel-node-validation
```

Moving down from `nvsentinel-remediation`, keep `nvsentinel-node-validation` in the new bundle. The lower step turns `fault-quarantine.validation` off, so no new request is created, but lifecycle-manager must finish the ones already created. Wait until no ValidationRequest labeled `nvsentinel.nvidia.com/created-by=fault-quarantine` is `Pending` or `Running`:

```shell
kubectl get validationrequests -l nvsentinel.nvidia.com/created-by=fault-quarantine \
  -o 'custom-columns=NAME:.metadata.name,PHASE:.status.phase,NODES:.spec.nodes[*].name'
```

lifecycle-manager never deletes a finished request, so then delete the `Succeeded` ones. A `Failed` one keeps its node cordoned, labeled `validation-failed`, and deleting it uncordons that node untested: retest the node, or taint it first, as **Stopping validation** in [Node Validation](#node-validation) describes. Remove `nvsentinel-node-validation` only after that, following the same steps.

A leaf that composed `nvsentinel-remediation` before post-reboot validation fails to bundle until it adds `nvsentinel-node-validation`; on a cluster already running NVSentinel under `helmfile`, `terraform` or `fleet`, apply the ValidationRequest CRD once first (see [Node Validation](#node-validation) prerequisites). That mixin also turns on validation of new GPU nodes: lifecycle-manager runs the diagnostic on any node labeled `nvidia.com/gpu.present=true` that is cordoned while it is less than 30 minutes old, whoever cordoned it. On EKS, `nodewright-customizations` cordons and reboots each new node to install its kernel, so a new GPU node already labeled when that happens is queued for the diagnostic. If the node is uncordoned before the diagnostic finishes, the diagnostic runs beside the node's first workloads, and a failure labels a schedulable node `validation-failed`. See [Node Validation](#node-validation) for the registration barrier that keeps work off a new node until it passes.

On a `platform: slurm` recipe, `nvsentinel-remediation` also needs `nvsentinel-slinky-drainer`; without it the bundle fails, because the drain would skip slurmd and the node would be repaired under its running Slurm jobs. `nvsentinel-quarantine` works without it and leaves a faulty Slurm node cordoned. See [Slurm Drain Through Slinky](#slurm-drain-through-slinky).

**What "repair" means.** A recoverable GPU fault (`COMPONENT_RESET`) resets the faulted GPU in place, scoped to its GPU UUID. `RESTART_VM` and `RESTART_BM` reboot the node. `REPLACE_VM` creates a `TerminateNode`, which janitor fails under the `generic` provider AICR pins, so the node stays cordoned. From v1.32.0, a cluster that overrides `janitor-provider.csp.provider` to `aws` instead terminates the node's EC2 instance, which needs `ec2:TerminateInstances` on the janitor-provider IAM role. Actions with no mapping, such as `CONTACT_SUPPORT`, are cordoned and drained but not repaired, and the node is labeled `remediation-failed`. `fault-remediation` labels a node `remediation-succeeded` when it creates the repair request, not when the repair finishes, so a node whose `TerminateNode` or `GPUReset` failed still reads `remediation-succeeded`; the request object's status carries the outcome. janitor sets a `GPUReset`'s `Complete` condition to `True` whether or not the reset worked. From v1.33.0 it also sets `Succeeded`, `False` for a failed reset, and AICR's action map waits on that (`completeConditionType: Succeeded`), so a fault `fault-remediation` processes after a failed reset gets a new `GPUReset`, up to the repair cap, instead of being marked remediated. Check `kubectl get gpuresets` and its `Failed` phase rather than the node label. After a reboot for a fatal GPU fault (`RESTART_VM` or `RESTART_BM`) that followed a full drain, the node is not returned to service on the healthy event alone: `fault-quarantine` keeps its cordon and creates a ValidationRequest, and lifecycle-manager uncordons the node only when the DCGM diagnostic passes (see [Node Validation](#node-validation)). A GPU reset is not validated: it takes seconds and the diagnostic minutes, a reset that did not fix the GPU reports the fault again, and the analyzer's `MultipleRemediations` rule reports a node repaired again and again. `REPLACE_VM` and actions with no mapping, such as `CONTACT_SUPPORT`, get no validation rule: under the `generic` provider they are not repaired, so the node stays cordoned until an operator acts. From v1.31.0, with an R610 or later driver, an XID 154 recovery action (PF FLR, OS Reboot, Bus Reset or System Reboot) maps to `COMPONENT_RESET` or `RESTART_BM`, so the GPU is reset or the node rebooted; v1.28.0 reported them as `CONTACT_SUPPORT`, cordoned and drained the node and repaired nothing. No setting restores that, because the mapping has no per-XID switch. To stop syslog events from acting at all, set `nv-sentinel:syslog-health-monitor.processingStrategy` to `STORE_ONLY` at bundle time, which also stops their cordon and drain and keeps them from the analyzer's rules, since `STORE_ONLY` events are not analyzer input, and check each NIC pattern's own `processingStrategy`, which replaces the module value. The NVSentinel upgrade record (`aicr upgrade-check`) carries the same steps.

The chart's own default maps `COMPONENT_RESET` to `RebootNode`, which drains and reboots the whole node for a fault that a GPU reset clears. The `nvsentinel-observe` and `nvsentinel-remediation` mixins therefore carry upstream's `GPUReset` mapping from the chart's `values-remediation.yaml`, so recipes without a step are unchanged. Enabling `faultRemediation` any other way, such as with `--set`, gets the chart's `RebootNode` default. `TestMixinNVSentinelRemediation_ComposesOntoEveryLeaf` and `TestNVSentinelRemediationChartRender` fail if the mapping is lost.

**Why quarantine leaves `faultRemediation` off.** Without `janitor`, nothing acts on the repair requests `fault-remediation` creates, and because it labels the node when it creates one, every drained node would read `remediation-succeeded` with nothing repaired. (A Helm bundle applies janitor's CRDs even with janitor off, so creating the requests succeeds.)

**Datastore.** The steps leave the chart's embedded `mongodbStore` off. Instead they add two components and point NVSentinel at them as an external MongoDB (`global.datastore.*`) with x509 client authentication, so AICR, not NVSentinel's chart, pins the Percona version and steps its upgrades.

- `psmdb-operator` is the Percona Operator for MongoDB (chart `psmdb-operator` 1.24.0, operator 1.24.0, a minor release above the 1.23.0 that NVSentinel's own embedded copy runs) in the `nvsentinel` namespace. It watches only that namespace, through a Role rather than a ClusterRole, runs with telemetry disabled, and is the sole owner of the four `psmdb.percona.com` CRDs.
- `nvsentinel-mongodb` (chart `psmdb-db` 1.24.0, MongoDB 8.0.38) is replica set `rs0`: three members, each requesting 1 CPU and 1.5Gi (limits 1.5 CPU and 2Gi) and an 8Gi volume. Hostname anti-affinity is preferred, not required, so members may share a node on a small cluster. TLS is `requireTLS`, and the operator creates NVSentinel's `$external` x509 user with `readWrite` on `HealthEventsDatabase` and the custom role `nvsentinelTTLIndex`, which grants only `collMod` on that database so NVSentinel's setup Job can change an existing TTL index. Sharding, backup, log collection and PMM are off, though their images are still pinned. After the chart it applies NVSentinel's client certificate, `nvsentinel-mongodb-app-client`, issued by the operator-created Issuer `nvsentinel-mongodb-psmdb-issuer`, and `nvsentinel-mongodb-uri`, a Secret whose `MONGODB_URI` carries no credentials.

NVSentinel's setup Job, `<release>-external-mongodb-setup-<ttl>-<hash>`, runs the Percona `mongod` image as NVSentinel's x509 user to create the collections, indexes and TTLs; Kubernetes deletes it 24 hours after it finishes. From v1.26.0 it is an ordinary resource of the release rather than a Helm hook, so it starts alongside the pipeline pods, and on first install a pipeline pod may restart once before the Job has created the `HealthEvents` collection. It fails if MongoDB is not ready within 10 minutes (`activeDeadlineSeconds: 600`); from v1.32.0 `global.datastore.setupJob.activeDeadlineSeconds` on the `nvsentinel` component sets that deadline, and `0` removes it. Re-running a Helm-based deploy does not rerun a failed Job, because its spec is unchanged, so delete it first: `kubectl -n nvsentinel delete job -l app.kubernetes.io/component=mongodb-init`. Under Argo CD the Job is a synced resource that NVSentinel marks `Replace=true`, so a sync recreates a failed Job, and once Kubernetes deletes a finished Job, self-heal recreates it and the setup runs again; it is idempotent. Every Percona image is multi-arch, so the datastore runs on arm64 system nodes too.

Percona Server for MongoDB is licensed under the Server Side Public License (SSPL); the operator is Apache 2.0. Check that SSPL is acceptable for your deployment before you compose a step.

With a step composed, the datastore is in NVSentinel's event path, not only its remediation path. `platform-connectors` does not start until it can reach MongoDB and NVSentinel's setup Job has created the indexes, and an event it cannot store is returned to the reporting monitor as a failure for the monitor to retry. While `nvsentinel-mongodb` is down or not yet ready, expect health events, and the node conditions derived from them, to be delayed or missing. Recipes without a step do not use MongoDB.

**Prerequisites.**

- **A default StorageClass**, or `--storage-class`. Each of the three members claims an 8Gi `ReadWriteOnce` volume. Without a StorageClass the claims stay `Pending` and the pipeline crash-loops waiting for its datastore. AICR provisions no storage. A recipe generated from a snapshot records whether the cluster has a default StorageClass, and `aicr bundle` fails when it has none and no class is named.
- **`--system-node-selector`.** `nvsentinel-mongodb` requires it, so a bundle that composes a step fails without it. Each member's volume binds to the zone of the node the member first lands on, and a member scheduled onto a GPU node would strand its data there.
- **cert-manager.** The datastore's TLS certificates and NVSentinel's client certificate are issued through cert-manager, which every recipe already deploys.
- **metadata-collector.** The GPU reset is scoped to the GPU UUID it supplies. Without it, the GPU and syslog monitors downgrade `COMPONENT_RESET` to `RESTART_VM`, so a recoverable fault reboots the node. Every shipped leaf runs it; a bundle that disables it with `fault-remediation` on fails (see **Bundle-time gates**).
- **No other Percona operator.** A cluster-wide operator would also reconcile AICR's cluster, and `psmdb-operator`'s CRD step force-applies its CRDs over the existing ones. A recipe generated from a snapshot records what the cluster runs, and `aicr bundle` fails when it shows a PerconaServerMongoDB other than AICR's own, a Percona operator AICR did not install, or evidence it could not read. The `psmdb.percona.com` CRDs alone only warn: helm-deployed clusters that ran NVSentinel before these steps already carry them, because NVSentinel's CRD step applied its embedded Percona CRDs until it began excluding them, and `psmdb-operator` replaces them. An operator installed with a renamed `app.kubernetes.io/name` label is not recognized.

**Not supported.**

- Talos: `os-talos` moves `nvsentinel` to the `privileged-nvsentinel` namespace, away from the Percona components, and the bundle gate fails closed on the mismatch.
- Custom cluster domains: the connection URI names `svc.cluster.local`.
- The remediation step on Kind, unless `lifecycle-manager.config.tests.dcgm-diag-test.command` is overridden: Kind runs no standalone DCGM hostengine for the post-reboot diagnostic to call, and the bundle fails (see [Node Validation](#node-validation) prerequisites).
- The remediation step on GKE COS, under every `gpuStack` profile value (`gke-default`, `bundle-installer`, or `dra`). In all of them, the driver comes from outside the GPU Operator and lives in `/home/kubernetes/bin/nvidia`. The GPU reset Job runs `nvidia-smi` by chrooting into the driver root, and that directory holds only driver files, not a complete filesystem; the `gpu-reset` image ships no `nvidia-smi` of its own. The bundle fails. The observe and quarantine steps work there.
- The remediation step on a Run:ai training leaf, as shipped. Those leaves have every cordon also apply Run:ai's `runai/gpu-fault=true:NoSchedule` taint, and the chart's own test Job template cannot carry a listed taint whose value is `true`, so post-reboot validation cannot release it. On the EKS leaf the bundle fails for that reason; the GKE COS leaf is refused by the GKE COS item above first. This holds for the chart's template only: with a `lifecycle-manager.config.templates` override that quotes the value, and both `runai/gpu-fault=true:NoSchedule` and the NVCRE certification taint `nvsentinel.dgxc.nvidia.com/nvcre-cert-failed=true:NoSchedule` listed under `lifecycle-manager.config.schedulingGate.taints` with `remove: true`, the bundle is generated with a warning that the custom template is unverified (see **After a reboot** under [Node Validation](#node-validation)). The NVCRE taint must be listed although its monitor is off, because these leaves restate the whole `fault-quarantine.ruleSets` list and the bundle requires every enabled rule set's `NoSchedule` taint to be released. The observe and quarantine steps work there (see [Run:ai cluster](#runai-cluster)).

**Bundle-time gates.** `CheckNVSentinelPostRemediationValidationCoherent` blocks post-reboot validation that would strand or skip a repaired node (see [Node Validation](#node-validation)). `CheckNVSentinelRemediationPipelineCoherent` blocks a bundle whose pipeline cannot work: quarantine, drain or remediation with the embedded `mongodbStore` on, with no `global.datastore.provider`, or with one other than `mongodb` or `postgresql`; a stage without the one before it (`node-drainer` without `fault-quarantine`, `fault-remediation` without `node-drainer`); a live `fault-remediation` without `janitor`, or without the [health events analyzer](#health-events-analyzer) and its `MultipleRemediations` rule; `janitor` without `janitor-provider`; janitor's GPU reset Job requesting a RuntimeClass other than the GPU Operator's, or any RuntimeClass where the GPU Operator runs CDI with the NRI plugin; the reset Job reading the driver from a path the GPU Operator does not populate (`/run/nvidia/driver`, or its `hostPaths.driverInstallDir`, when it installs the driver; `/` when the node image does), a reset `driverRoot` that is not an absolute, clean path, or is `/`, or the reset on GKE COS under either `gpuStack` profile; a reset service manager that waits for an operand the GPU Operator does not run, in a namespace it does not use, or with a custom spec missing its timeouts; `fault-remediation` without `metadata-collector`. When NVSentinel reads the `nvsentinel-mongodb-uri` Secret, it also requires x509 auth with the `nvsentinel-mongodb-app-client` certificate, and both Percona components deployed, enabled and in NVSentinel's namespace. `CheckNVSentinelMongoDBCoherent` blocks an `nvsentinel-mongodb` with no NVSentinel to use it, TLS below `requireTLS`, no `$external` app user or one without `readWrite` on `HealthEventsDatabase` and the `nvsentinelTTLIndex` role, sharding on, no enabled `psmdb-operator`, a `psmdb-operator` with `watchAllNamespaces` on or `disableTelemetry` off, or a `crVersion` or `initImage` off the operator image's minor. `CheckNVSentinelDatastorePrerequisites` reads the snapshot evidence above: it blocks no default StorageClass (unless one is named), another Percona cluster or operator, or unreadable evidence, and warns when the recipe carries no evidence, as a criteria-only recipe does. `CheckNVSentinelRemediationPipelineCoherent` and `CheckNVSentinelMongoDBCoherent` also reject `--dynamic` on any path they verify, since install-time edits to `cluster-values.yaml` would bypass them. The mixins satisfy those two by construction, so they catch `--set` edits and overlays that disable a dependency; `CheckNVSentinelDatastorePrerequisites` depends on the cluster. On a Slurm recipe `CheckNVSentinelSlurmCustomDrainCoherent` also applies; see [Slurm Drain Through Slinky](#slurm-drain-through-slinky). `CheckNVSentinelDrainScopeCoherent` checks the drain timing and scope; see [Drain Scope and Timing](#drain-scope-and-timing).

**Health checks.** Each step gives `nvsentinel-mongodb` its own check. It asserts that the Percona cluster is `ready`, every `nvsentinel-mongodb-rs0` member is ready, the client certificate is `Ready`, the URI Secret exists, and every Deployment the step enables is available: `fault-quarantine` and `node-drainer`, plus `fault-remediation` in observe, plus `fault-remediation`, `janitor` and `janitor-provider` in remediation. The component exists only when a step is composed, so `aicr validate` fails a step whose pipeline did not come up instead of passing on its absence. `psmdb-operator`'s check asserts the operator Deployment and its CRD.

**Privileges.** `janitor-provider.csp.provider: generic` reboots by running a privileged Job, on the busybox the `nvsentinel-remediation` mixin pins in `janitor-provider.csp.generic.rebootImage`, that executes `chroot /host reboot` on the target node. From v1.31.0 the Job first reads the host boot ID with `cat` and refuses to reboot when it cannot, so a custom `rebootImage` that worked at v1.28.0 must contain `sh` and `cat`; the shipped BusyBox does. The GPU reset runs as a privileged Job that mounts the host's `/dev`, `/sys`, the journal socket and the driver root, sets `NVIDIA_VISIBLE_DEVICES=void` so the container runtime injects nothing, and pulls the `gpu-reset` image on every run. That avoids cloud IAM credentials but is a broad grant.

The reset Job runs `nvidia-smi` by chrooting into the host's driver root, so where it reads the driver from and which RuntimeClass it requests depend on the platform. The overlays set both next to the matching DRA driver root, and `CheckNVSentinelRemediationPipelineCoherent` rejects a mismatch:

| Platform | `resetJob.hostDriverRootPath` | `resetJob.runtimeClassName` | Set by |
|---|---|---|---|
| GPU Operator installs the driver (EKS except os=amazonlinux, BCM, LKE, OCP, k0s, generic) | `/run/nvidia/driver` (chart default) | `nvidia` (chart default) | — |
| AKS `gpuStack=azure-managed` (default) | `/` | `nvidia-container-runtime` | the `gpuStack` profile |
| AKS `gpuStack=operator-managed` | `/run/nvidia/driver` | `nvidia` | the `gpuStack` profile |
| OKE `gpuStack=oci-managed` (default) | `/` | `runc` | the `gpuStack` profile |
| OKE `gpuStack=operator-managed` | `/run/nvidia/driver` | `nvidia` | the `gpuStack` profile |
| EKS `os=amazonlinux` leaves (require the NVIDIA AL2023 AMI) | `/` | `nvidia` (chart default) | the leaf overlay |
| Kind (nvkind), H200 k0s | `/` | `nvidia` (chart default) | the overlay |
| RKE2 (CDI with NRI) | `/` on Vera Rubin NVL72, the chart default elsewhere | none (`""`) | the `rke2` and Vera Rubin NVL72 overlays |
| GKE COS (any `gpuStack` value) | not supported (see **Not supported**) | — | — |

Around each reset janitor stops the GPU Operator's operands on the node and then waits up to 10 minutes for them to come back; it waits for every operand it lists, deployed or not, so the list must match what the GPU Operator runs. Its built-in list is the device plugin, `nvidia-dcgm`, the DCGM exporter and GPU feature discovery. Kind runs no standalone DCGM and OKE's `oci-managed` profile runs no GPU Operator device plugin, so those overlays set `janitor.config.controllers.gpuReset.serviceManager.spec` to the operands they run; a reset with the built-in list there would always end in `RestoreTimeoutExceeded`.

Every value is inert until the remediation step enables janitor.

**Retained data.** Health events persist on the three `nvsentinel-mongodb` volumes. MongoDB expires a health event 30 days after it is created and a maintenance event 30 days after it ends. Both come from `mongodb-store.collectionExpirySeconds` (default `2592000`), which NVSentinel's chart reads even with the embedded store off; set it on the `nvsentinel` component to change both. NVSentinel's setup Job creates the TTL indexes on install and changes them with `collMod` on upgrade, which the `nvsentinelTTLIndex` role permits. The volume claims outlive an uninstall, so delete them by hand to discard the history. Completed `GPUReset` and `RebootNode` objects are removed by janitor after 14 days.

**Datastore CA renewal.** The operator manages the datastore's TLS through cert-manager, the same model as NVSentinel's embedded Percona path. Its CA is valid for 365 days and renews 730 hours before it expires. NVSentinel reads the CA from its client certificate Secret. `certificateRotationEnabled` reloads the client certificate when it renews, but whether NVSentinel reloads a renewed CA is not verified. The CA is the cert-manager Certificate `nvsentinel-mongodb-ca-cert`; `kubectl -n nvsentinel get certificate nvsentinel-mongodb-ca-cert -o jsonpath='{.status.renewalTime}'` shows when it next renews. If a consumer kept the old CA, its logs show TLS verification errors against MongoDB (`certificate signed by unknown authority`) and new health events stop being stored. After the CA renews, restart the datastore consumers so they load it (omit `fault-remediation` on the quarantine step, which does not deploy it):

```bash
kubectl -n nvsentinel rollout restart daemonset/platform-connectors \
  deployment/fault-quarantine deployment/node-drainer deployment/fault-remediation
```

AICR leaves `tls.certManagementPolicy` at Percona's default, `auto`, so the operator owns the CA. Percona 1.23's `userProvidedOnly` would let AICR supply the CA and own its lifetime; AICR does not use it yet.

**Upgrading the datastore.** Percona upgrades the operator one minor at a time, CRDs first. AICR keeps `nvsentinel-mongodb`'s `crVersion` at the operator's minor (`CheckNVSentinelMongoDBCoherent`), so move `psmdb-operator` and `nvsentinel-mongodb` together, one minor per upgrade; the dependency order upgrades the operator first. See [Upgrade records](../contributor/upgrade-records.md) for how AICR records a component's upgrade boundaries.

**Kernels 6.19 and newer.** MongoDB 8.0 refuses to start on kernels 6.19.0 through 7.0.13, which have a known incompatibility. Ubuntu's 7.0 kernels report `7.0.0-*` whatever upstream release they are built on, so versions before 8.0.37 refuse them all; the pinned 8.0.38 reads the upstream release from `/proc/version_signature` and starts on those built on 7.0.14 or later ([SERVER-131779](https://jira.mongodb.org/browse/SERVER-131779)). A datastore already crash-looping on an older pin does not move to the new one on its own: the chart's `SmartUpdate` strategy runs the replica set's StatefulSet as `OnDelete`, and the operator starts an update only when every member is ready. After applying a bundle generated at the new pin, wait until the operator has moved the StatefulSet to the new image (`kubectl -n nvsentinel get statefulset nvsentinel-mongodb-rs0 -o jsonpath='{.spec.template.spec.containers[*].image}'` names `8.0.38-16`); a pod deleted before that comes back on the old image. Then delete each `nvsentinel-mongodb-rs0-*` pod that is not ready (`kubectl -n nvsentinel delete pod <name>`). The StatefulSet recreates it on the new image from its existing volume, and once every member is ready the operator rolls the rest. If NVSentinel's setup Job failed while the datastore was down, delete it and deploy again, as described above for a failed setup Job.

**Uninstalling.** Remove `nvsentinel` first, so nothing is writing to the datastore, then `nvsentinel-mongodb`, then `psmdb-operator`. `nvsentinel-mongodb` drops the chart's `percona.com/delete-psmdb-pods-in-order` finalizer, so deleting it never waits on the operator: Kubernetes garbage-collects the replica set it owns, and the volume claims remain (see **Retained data**).

**Failure behavior and recovery.**

- In the observe step nothing is cordoned or tainted, but the node is not left untouched: `fault-quarantine` writes its quarantine annotations, and `node-drainer` and `fault-remediation` still move the `dgxc.nvidia.com/nvsentinel-state` label through `draining` to `remediation-succeeded`. `node-drainer` still waits for the node's pods outside `systemNamespaces`. Its force-delete after `deleteAfterTimeoutMinutes` is a server-side dry run that deletes nothing, so on a node running any such non-DaemonSet pod the drain finishes only when those pods exit; until then the event never reaches `fault-remediation`.
- Moving from observe to a live step discards the faults observed so far. Each dry-run quarantine carries a `quarantineHealthEventDryRun: "True"` annotation, and when dry run is switched off `fault-quarantine` removes the dry-run annotations and cancels their events at startup, so `node-drainer` does not act on them. The cancel is best-effort and not retried: if it fails, the events stay `Quarantined` and `node-drainer` can still drain and repair the node. After switching dry run off, check `fault_quarantine_processing_errors_total{error_type="mongodb_cancel_quarantine_error"}`; if it moved, set `healtheventstatus.nodequarantined` to `Cancelled` on that node's remaining `Quarantined` events before the live step acts on them. Faults raised after the move are acted on normally. Annotations written by the observe step before v1.27.0 carry no marker, and `fault-quarantine` reads each of them once as a manual uncordon instead, annotating the node `quarantinedNodeUncordonedManually`.
- A quarantined node stays cordoned until NVSentinel receives a healthy event for the fault. `kubectl uncordon` cancels the workflow: NVSentinel removes its quarantine annotations and its own `dgxc.nvidia.com/nvsentinel-state` and cordon labels, and marks the events cancelled. From v1.34.0 janitor also refuses a `RebootNode`, `TerminateNode` or `GPUReset` it has not yet acted on for a node that is no longer cordoned or quarantined, ending it with the reason `NodeInService`. A taint or label that a `fault-quarantine` rule set applied stays on the node. Upstream's page lists taints among what is cleaned up, but `fault-quarantine` v1.34.0 leaves them to the operator who took the node over, and the uncordon deletes `quarantineHealthEventAppliedTaints`, the node's only record of which taints NVSentinel applied. So read that annotation before you uncordon, and afterwards remove only a taint it lists with `"preExisting": false`, by key and effect (`kubectl taint node <node> <key>:<effect>-`). On the Run:ai leaves that taint is `runai/gpu-fault`; follow **Returning a node to service by hand** under [Run:ai cluster](#runai-cluster). To keep NVSentinel off a node entirely, label it `k8saas.nvidia.com/ManagedByNVSentinel=false` or `nvsentinel.dgxc.nvidia.com/managed=false`; every fault-quarantine rule set honors both. Both are upstream's documented procedure ([Cancelling Break-Fix Workflows](https://github.com/NVIDIA/NVSentinel/blob/v1.34.0/docs/cancelling-breakfix.md)). With [External Remediation](#external-remediation), janitor removes `managed=false` from a node when a request for it is set to `True` or deleted, whoever set the label, so use `k8saas.nvidia.com/ManagedByNVSentinel=false` there (see **Interactions** under External Remediation).
- The remediation step caps repairs at three attempts per equivalence group (for example `reset` or `restart`) within one quarantine (`fault-remediation.maxRemediationAttempts: 3`; the chart default `0` retries without limit). At the cap, NVSentinel labels the node `dgxc.nvidia.com/nvsentinel-state=remediation-failed` and leaves it cordoned for an operator; the count resets when the node returns to service. With post-remediation validation the count survives the hand-off from quarantine and resets only when validation releases the node, so a fault found while it holds the node continues the count. Watch for that label, repair the node by hand, then `kubectl uncordon` it. A node repaired again and again across quarantines is reported by the analyzer's `MultipleRemediations` rule, which the remediation step requires (see [Health Events Analyzer](#health-events-analyzer)).
- The GPU reset Job has a 300-second `activeDeadlineSeconds` that includes pulling the `gpu-reset` image, and the Job always re-checks the tag against the registry. A slow or unreachable registry can time the reset out, so mirror the image close to the cluster.
- Only fatal events drive the pipeline. Every step sets `processingStrategy: EXECUTE_REMEDIATION` explicitly on `gpu-health-monitor` and `syslog-health-monitor`, the event sources it acts on, so a chart default change cannot alter that; the syslog NIC patterns, the NIC checks and the NPD object-monitor policies ship `STORE_ONLY` and are not acted on. With [preflight](#preflight-checks) composed as well, a fatal preflight result cordons the node.
- A rebooted node that fails validation stays cordoned, labeled `nvsentinel.nvidia.com/validation-state=validation-failed`; see [Node Validation](#node-validation) for how to retest or release it. A node that was already cordoned when the fault arrived is uncordoned when its validation passes, so keep a node under maintenance out of NVSentinel's hands with `nvsentinel.dgxc.nvidia.com/managed=false` or a `NoSchedule` taint (see **After a reboot** in [Node Validation](#node-validation)). If lifecycle-manager is down when the healthy event arrives, `fault-quarantine` cannot create the request, keeps the node quarantined, and does not retry. A request created by hand at this point stays `Pending`: `fault-quarantine`'s `quarantineHealthEvent` annotation remains on the node, and lifecycle-manager's `not-under-quarantine` readiness criterion waits on it. Once lifecycle-manager runs again, validate the node before it takes work: taint it with a key your workloads do not tolerate (`kubectl taint node <node> validation-hold=true:NoSchedule`), so it takes no new pods while it is uncordoned, except pods that tolerate every taint, which a default bundle gives AICR's system components unless `--system-node-selector` keeps them off GPU nodes; `kubectl uncordon <node>`, which cancels the quarantine; wait until `fault-quarantine` has removed its `quarantineHealthEvent` and `quarantineValidationHealthEvent` annotations (`kubectl get node <node> -o jsonpath='{.metadata.annotations}'` shows neither), because a cordon before then, or a `fault-quarantine` restart in between, can leave the quarantine in place and the request `Pending`; `kubectl cordon <node>`; remove the taint (`kubectl taint node <node> validation-hold:NoSchedule-`); and create a ValidationRequest for it as described in [Node Validation](#node-validation). The pass uncordons it. To release the node untested instead, `kubectl uncordon <node>` alone.
- `fault-quarantine`'s circuit breaker stays at the chart defaults: it trips when 50% of GPU nodes (`nvidia.com/gpu.present=true`) are cordoned within 5 minutes (`maxNodes: 0`, no absolute cap). Tripped, it halts every health event, healthy ones included, so no node is cordoned or uncordoned until an operator resets it; on a small cluster the first cordon can trip it. Dry run feeds no breaker, but before v1.27.0 the observe step did, so a cluster that ran observe on an earlier version can carry a persisted trip into its first live step: check the breaker ConfigMap and reset it before moving. Set `fault-quarantine.circuitBreaker.maxNodes` or `percentage` to bound the blast radius for your fleet, and see upstream's [circuit breaker](https://github.com/NVIDIA/NVSentinel/blob/v1.27.0/docs/circuit-breaker.md) for the reset procedure.

**What is qualified.** The render tests pin the resolved action map, each step's `--dry-run`, the Deployments it renders and the images it pulls, a KWOK lane bundles and deploys each step onto an EKS leaf with the helm deployer, and the remediation step with Argo CD and Flux too, and a Kind e2e (`tests/e2e/nvsentinel-remediation/`) drives synthetic faults through the observe step's dry-run pipeline. `fault-remediation` returns on dry-run before it selects a repair kind, so no log names `GPUReset`; the e2e instead asserts what only the GPU-scoped mapping does, rejecting a `COMPONENT_RESET` event that carries no GPU UUID. Two Kind e2es run the remediation step live on synthetic faults: the [log collector's](#diagnostics-capture) (`tests/e2e/nvsentinel-log-collector/`) cordons and drains the node and creates the GPU reset request, and the post-reboot validation e2e (`tests/e2e/nvsentinel-post-remediation-validation/`) cordons and drains it, waits for `fault-remediation`'s reboot request to complete through NVSentinel's simulated Kind provider, and holds the node for its ValidationRequest. The [Slurm drain e2e](#slurm-drain-through-slinky) runs the quarantine step with the `nvsentinel-slinky-drainer` mixin. No default CI job resets a real GPU or reboots a node; a UAT run dispatched with `nvsentinel_remediation: remediation` runs both steps on real hardware. Treat both steps as qualified up to the decision, not the execution, and trial them on a cluster you can afford to have cordoned and rebooted.

**NVSentinel is included by default, not universally required.** `recipes/overlays/base.yaml` includes it unconditionally, so every recipe carries it unless something later removes it, and ADR-018 classifies it as `core` as a named exception: a GPU pod runs without it, but its remediation cordons, drains, and reboots GPU nodes, which makes it part of keeping the GPU runtime healthy. Two things can still remove it: an overlay that overrides `enabled` (the OCP overlay does), and a bundle-time exclusion on a platform whose presence is not profile-locked (EKS, and GKE-COS, OKE and Mistral, whose profiles reference it as optional). Only the AKS `gpuStack` profile makes its presence mandatory — see [NVSentinel presence on the profiled families](#nvsentinel-on-provider-installed-driver-platforms) below.

**The per-platform values AICR sets are platform-correctness values, not remediation policy.** `labeler.assumeDriverInstalled`, the RuntimeClass names (`metadata-collector.runtimeClassName` and janitor's reset Job) and the reset Job's driver root describe facts about the target cluster that the chart cannot infer — who installs the driver, where it lives, and what the RuntimeClass is named. [NVSentinel on Provider-Installed-Driver Platforms](#nvsentinel-on-provider-installed-driver-platforms) gives the per-platform values, when an explicit value is needed, and what each failure looks like when it is missing. Which components run is a different matter and stays upstream's call.

#### Drain Scope and Timing

`node-drainer` skips every pod in a namespace its `systemNamespaces` pattern matches, and drains every other non-DaemonSet pod on the node that a drain rule matches, in that rule's mode: a `userNamespaces` entry for its namespace, or, when `podDrainPolicies` is set instead, the first policy whose namespace, `podSelector` and `ownerKinds` all match the pod. A policy needs a `podSelector`, `ownerKinds` or both. `ownerKinds` is compared exactly with the kind in the pod's controller owner reference and does not follow owners further, so Deployment pods match `ReplicaSet`, CronJob pods match `Job`, and a pod with no controller never matches a policy that sets `ownerKinds`, however well its namespace and labels fit. A policy with only a `podSelector` still matches such a pod. A pod no rule matches is not drained and does not hold the drain open, so repair can act under it; the `"*"` entry the bundle sets covers every namespace, but a `podDrainPolicies` list covers only the pods its policies match. The chart's defaults protect only six namespaces and wait for a pod with no time limit, so the bundle sets both whenever a step turns `node-drainer` on. On Slurm the `nvsentinel-slinky-drainer` mixin replaces this drain and keeps `userNamespaces` empty (see [Slurm Drain Through Slinky](#slurm-drain-through-slinky)).

**Protected namespaces.** `aicr bundle` generates `systemNamespaces` from the resolved recipe: the chart's own list (`nvsentinel`, `kube-system`, `gpu-operator`, `gmp-system`, `network-operator`, `skyhook`) plus the namespace of every component the recipe declares, as an anchored pattern such as `^(cert-manager|gpu-operator|kube-system|...|nvsentinel)$`. A new component is protected as soon as a recipe deploys it, and the list follows the recipe: the Talos `privileged-*` namespaces, for example, appear only where the recipe uses them. Names match exactly, so `network-operator` does not protect `nvidia-network-operator`; the generated pattern lists each. Protection covers eviction only: a reboot still stops those pods with the node. It also covers every pod in those namespaces, not only AICR's own, so run GPU workloads in namespaces of their own: a training job created in `kubeflow`, or slurmd in `slurm`, is never drained, and the remediation step repairs the node under it. To see the list a bundle uses, read `node-drainer.systemNamespaces` in the `nvsentinel` component's `values.yaml`.

To protect namespaces of your own, pass a pattern for them at bundle time. The bundle keeps it as an alternative to the generated one, so it can add namespaces but never remove one:

```bash
aicr bundle -r recipe.yaml -o ./bundles \
  --set 'nvsentinel:node-drainer.systemNamespaces=^(team-infra|ingress-nginx)$'
```

The pattern must be a valid Go regular expression, which `node-drainer` compiles at startup. It may be neither empty, which `node-drainer` reads as protecting no namespace at all, nor one that matches every namespace, such as `.*`, which leaves nothing to drain; `aicr bundle` fails otherwise, and also fails a pattern too complex for it to check. Anchor it, or it matches substrings of other names.

**Drain mode.** Every other namespace gets `DeleteAfterTimeout`: `node-drainer` waits for the namespace's pods to finish, and force-deletes those still running `deleteAfterTimeoutMinutes` after the health event was created. NVSentinel drains only a node it has already found faulty, so a job that never exits must not hold that node out of repair indefinitely, as the chart's `AllowCompletion` would. The force-delete has a cost: the pod gets no signal before the deadline and is then deleted with no grace period, so a long job must checkpoint periodically, more often than the timeout. A hung job holds the node for the whole timeout, unless it is no longer ready: in a full drain `node-drainer` stops waiting for a pod whose `Ready` condition has been `False` for `notReadyTimeoutMinutes` (the chart default, 5 minutes, which AICR does not change), or that is stuck terminating past its grace period. It does not delete that pod; it leaves it on the node, so the drain can finish and repair can act under it before `deleteAfterTimeoutMinutes`. A partial drain waits for such pods too. To choose the mode per namespace, set `userNamespaces` at bundle time with `--set-json`; the list replaces the default, so restate the `"*"` entry:

```bash
aicr bundle -r recipe.yaml -o ./bundles \
  --set-json 'nvsentinel:node-drainer.userNamespaces=[{"name":"inference","mode":"Immediate"},{"name":"*","mode":"DeleteAfterTimeout"}]'
```

`Immediate` evicts at once and force-deletes after the pod's grace period plus `evictionTimeoutInSeconds`; `AllowCompletion` waits with no limit. Keep a `"*"` entry: `node-drainer` never drains a namespace no entry names, so repair would act under its pods. A namespace several entries match is drained in the strongest of their modes (`Immediate`, then `DeleteAfterTimeout`, then `AllowCompletion`), whatever their order, so the bundle fails on an entry the `"*"` entry would override. To give one namespace a weaker mode than the rest, such as `AllowCompletion` for `training-*` with a time limit everywhere else, use `podDrainPolicies`, where the first matching policy wins. A recipe that sets `userNamespaces` keeps its own; one that sets `podDrainPolicies` gets an empty `userNamespaces`, since the chart refuses both.

**Timing.** All three steps set the same values, so the observe step rehearses what the live ones do:

| Value | Set to | Why |
|---|---|---|
| `deleteAfterTimeoutMinutes` | `300` | Five hours from the fault: time for a training job to checkpoint, and the node still reaches repair the same shift. |
| `evictionTimeoutInSeconds` | `"60"` | The chart default, stated so a chart bump cannot move it. Applies to `Immediate` namespaces. |
| `drainGPUPods` | `false` | A drain empties the whole node, not only its GPU pods. |
| `partialDrainEnabled` | `false` | Same: no drain is scoped to the faulted GPU. |

NVSentinel v1.36.0 also accepts `drainOnlyConfiguredDevicePods` (default `false`). When `drainGPUPods` or `drainOnlyConfiguredDevicePods` is `true`, the drain evicts only pods using devices listed in `global.partialRemediationEntityTypes`. Set both to `false` for a full drain.

**Bundle-time gate.** `CheckNVSentinelDrainScopeCoherent` checks the values the bundle emits: that the generated scope protects every namespace the recipe declares, that the drain entries cover the node and are ones `node-drainer` can load, and that the timing is in range: `deleteAfterTimeoutMinutes` a whole number from 10 to 1440, and `evictionTimeoutInSeconds` whole seconds from 30 to 3600. It also rejects `--dynamic` on the drain paths. The full rule list is in the [validator reference](../contributor/validator.md). Every component the recipe declares must have a namespace, either in the recipe or as its registry `defaultNamespace`; the bundle fails otherwise, since that component could not be protected.

### External Remediation

Some faults are repaired outside NVSentinel: by a provider's repair workflow, a hardware vendor or a person. The opt-in `nvsentinel-external-remediation` mixin hands such a node over. For a health event with `recommendedAction: CUSTOM` and `customRecommendedAction: external-remediation`, `fault-remediation` creates an `ExternalRemediationRequest` (`nvsentinel.dgxc.nvidia.com/v1`, cluster-scoped, short name `extrr`) instead of a reset or reboot, and janitor releases the node to the external system until it reports the outcome. Compose the mixin beside the [remediation step](#graded-remediation) and the [health events analyzer](#health-events-analyzer) and [node validation](#node-validation) mixins that live remediation requires, or beside `nvsentinel-observe` to rehearse: in dry run `fault-remediation` logs `DRY-RUN: Skipping custom resource creation` and creates no request. A fault still declared when you move from the rehearsal to the live step is not reported again (see **Declaring a fault**). No shipped recipe composes it.

```yaml
# your-leaf-overlay.yaml
spec:
  mixins:
    - nvsentinel-remediation
    - nvsentinel-health-events-analyzer
    - nvsentinel-node-validation
    - nvsentinel-external-remediation
```

The mixin carries the action and request template from NVSentinel's [external remediation tutorial](https://github.com/NVIDIA/NVSentinel/blob/v1.28.0/docs/tutorials/integrating-external-remediation.md). Each request is named `extrr-<event ID>` and covers the whole node. `fault-remediation` opens no other request for a node while its request is open or has succeeded; one at `False` does not stop a later event from opening another. The action also grants `fault-remediation` `get`, `list`, `create`, `update` and `patch` on `externalremediationrequests` cluster-wide, which is why the remediation step does not carry it.

**Declaring a fault.** Nothing routes until a source emits that event, and no source NVSentinel ships emits `CUSTOM`. Declare the fault with a kubernetes-object-monitor policy on your leaf, for example on a Node condition that the repair system's controller sets:

```yaml
# your-leaf-overlay.yaml
spec:
  componentRefs:
    - name: nvsentinel
      type: Helm
      overrides:
        global:
          kubernetesObjectMonitor:
            enabled: true
        kubernetes-object-monitor:
          policies:
            - name: vendor-node-repair       # replace; must differ from the condition type
              enabled: true
              resource:
                group: ""
                version: v1
                kind: Node
              predicate:
                expression: |              # replace VendorRepairRequested with your condition type
                  has(resource.status) && has(resource.status.conditions) &&
                  resource.status.conditions.exists(c, c.type == 'VendorRepairRequested' && c.status == 'True')
              nodeAssociation:
                expression: resource.metadata.name
              healthEvent:
                componentClass: Node
                isFatal: true
                message: "vendor repair requested"     # replace
                recommendedAction: CUSTOM
                customRecommendedAction: external-remediation
                errorCode:
                  - VENDOR_REPAIR_REQUESTED          # replace
```

- Keep `isFatal: true`, and leave `processingStrategy` at its default, `EXECUTE_REMEDIATION`. fault-quarantine quarantines only fatal kubernetes-object-monitor events, and `STORE_ONLY` and `STORE_AND_ANALYSE` events are stored without ever reaching it, so either change keeps the event from reaching `fault-remediation`.
- Set `enabled` and `isFatal` to `true` or `false` on every policy. The chart prints both into the monitor's TOML config as they are, so an unset or other value is invalid TOML and the monitor refuses its whole config.
- Name the policy differently from the condition it reads. platform-connectors writes a Node condition named after the policy for each fatal event, so the two would share one condition.
- `nvsentinel-object-monitor` sets `global.kubernetesObjectMonitor.enabled` and the whole `kubernetes-object-monitor.policies` list, so a leaf that composes it cannot set either: the paths collide at recipe resolution. To keep its policies, drop the mixin and restate them from `recipes/mixins/nvsentinel-object-monitor.yaml` beside yours on the leaf, or pass the whole list with `--set-json` at bundle time.
- The monitor publishes on transitions only: one event when the predicate turns true, and one healthy event when it turns false. That decides when the condition may be cleared (see **The cordon after `True`**).
- After an `nvsentinel-observe` rehearsal, a node whose condition stayed `True` through the move to the live step is neither cordoned nor handed over. The move cancels the faults observed in dry run (see **Failure behavior and recovery** under [Graded Remediation](#graded-remediation)), and the monitor keeps its record, in the node's annotations, that it already reported the fault, so it does not report it again. After the move, clear the condition on those nodes and raise it again.
- When the policy first runs, the monitor reports every node its predicate already matches, one unhealthy event each, so adopting it where the condition is already `True` on many nodes cordons and drains them all and hands each to the external system. List those nodes first and clear the condition where you do not want that, or bound how many nodes can be cordoned with `fault-quarantine.circuitBreaker.maxNodes` (see **Failure behavior and recovery** under [Graded Remediation](#graded-remediation)):

```shell
CONDITION="VendorRepairRequested"  # replace with your condition type
kubectl get nodes -o json |
  jq -r --arg c "${CONDITION}" '.items[] | select(any(.status.conditions[]?; .type == $c and .status == "True")) | .metadata.name'
```

**What the external system must do.** It talks to NVSentinel only through the request's status conditions:

1. Watch requests (`kubectl get extrr` lists each one's node and completion time), and start work only when `NVSentinelOwnershipReleased` is `True`. Until then janitor has not released the node.
2. Read the node from `spec.healthEvent.nodeName`.
3. Make each step safe to repeat, keyed on the request name: a restart can run a step again before the result is written.
4. Write only `ExternalRemediationComplete`, through the `status` subresource, and only at the end: `True` when the repair succeeded, `False` when it stops work, with a `reason` and `message`. A status write replaces the whole `conditions` list, so read the request first and keep `NVSentinelOwnershipReleased` in it.
5. Ignore a request with `status.completionTime` set: janitor has already taken the node back.
6. Stop work when `metadata.deletionTimestamp` is set: the deletion returns the node to NVSentinel.
7. If it owns the Node condition the policy reads, clear it only after janitor sets `status.completionTime` on a `True` request.

**RBAC for the external system.** AICR does not install it. Bind this ClusterRole to the system's ServiceAccount:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: externalremediationrequest-responder
rules:
  - apiGroups: ["nvsentinel.dgxc.nvidia.com"]
    resources: ["externalremediationrequests"]
    verbs: ["get", "list", "watch"]
  - apiGroups: ["nvsentinel.dgxc.nvidia.com"]
    resources: ["externalremediationrequests/status"]
    verbs: ["get", "update", "patch"]
```

It grants no `delete`, because deleting a request returns the node to NVSentinel whether or not the repair finished; keep that for operators. A system that also sets and clears the Node condition needs `patch` on `nodes/status`.

**The release.** The declared fault takes the usual path first: fault-quarantine cordons the node, node-drainer drains it, and `fault-remediation` creates the request and labels the node `dgxc.nvidia.com/nvsentinel-state=remediation-succeeded`. That label means the request exists, not that the node is repaired: `fault-remediation` does not wait for the external system. janitor then adds the taint `nvsentinel.dgxc.nvidia.com/external-remediation=<request name>:NoSchedule` and the label `nvsentinel.dgxc.nvidia.com/managed=false`, and sets `NVSentinelOwnershipReleased=True`. While the node is released:

- `nvidia-labeler` removes `dcgm.version` and `driver.installed` from it, and the labeler removes `kata.enabled`, so the DaemonSet monitors that select on them leave the node: gpu-health-monitor, syslog-health-monitor, nvidia-metadata-collector and nic-health-monitor.
- Monitors that run elsewhere, such as kubernetes-object-monitor, csp-health-monitor and slurm-drain-monitor, keep publishing about the node. Their events are stored but not acted on: platform-connectors stores a `managed=false` node's events `STORE_ONLY`, which fault-quarantine ignores, and every fault-quarantine rule set skips such a node. platform-connectors reads the label through a node cache, so it applies within `cacheTTLSeconds` (60 seconds) of the release, or later while platform-connectors cannot read the node.
- The release taint, like the cordon, is `NoSchedule`: it evicts nothing and keeps off only new pods that do not tolerate it. DaemonSet pods and pods in node-drainer's protected namespaces were never drained, and pods that tolerate every taint can still be scheduled onto the node. By default AICR gives the components it places a toleration for every taint, unless `--system-node-toleration` or `--accelerated-node-toleration` names narrower ones; `--system-node-selector` keeps the system components on system nodes.

**When the external system reports.**

| Outcome | What NVSentinel does |
|---|---|
| `ExternalRemediationComplete=True` | janitor removes the taint and the `managed` label, then sets `status.completionTime`. The request stays as a record. The labelers restore their labels, so the DaemonSet monitors return. The node stays cordoned until NVSentinel receives a healthy event for the fault. |
| `ExternalRemediationComplete=False` | Nothing changes. The node stays released and cordoned, and the request keeps janitor's per-node lease, so no `GPUReset`, `RebootNode` or `TerminateNode` runs on the node until the request is set to `True` or deleted. |
| The request is deleted | janitor removes the taint and the `managed` label before it releases its finalizer on the request. The node returns to NVSentinel and stays cordoned while its quarantine lasts. |

**The cordon after `True`.** fault-quarantine uncordons the node only on a healthy event for the fault, and kubernetes-object-monitor sends that event once, when the condition clears. If the condition clears while the node is released, platform-connectors stores the healthy event `STORE_ONLY`, the monitor still counts it as sent, and the node stays cordoned after the release ends. Upstream lists this as a known limitation. Hence step 7 above: clear the condition after `status.completionTime` is set, which janitor does only after removing the taint and label; the healthy event then reaches fault-quarantine, which uncordons the node unless another fault still holds it. While the condition stays `True` the node stays cordoned, because the monitor does not raise a fault it already reported. If the healthy event was lost, confirm the node is repaired and `kubectl uncordon` it, which cancels NVSentinel's quarantine ([Cancelling Break-Fix Workflows](https://github.com/NVIDIA/NVSentinel/blob/v1.34.0/docs/cancelling-breakfix.md)).

**Forcing a release.** For a request at `False`, or one the external system abandoned, first make sure the external system has stopped work on the node, then delete the request. Its name is also the release taint's value:

```shell
EXTRR="extrr-0123456789abcdef01234567"  # replace with the request name
kubectl delete extrr "${EXTRR}"
```

The node returns to NVSentinel still cordoned, and its DaemonSet monitors return with it, so NVSentinel may act on a fault that persists, for example by resetting a GPU or rebooting the node. To repair the node by hand first, label it `k8saas.nvidia.com/ManagedByNVSentinel=false` before the delete, which every fault-quarantine rule set honors, and remove the label after the repair. Then clear the condition, which uncordons the node, or `kubectl uncordon` it if the condition is already clear. `kubectl uncordon` alone does not end a release: only janitor removes the release taint and `managed=false`, when the request is set to `True` or deleted.

**No timeout.** The template sets `nvsentinel.nvidia.com/preserve: "true"`, which exempts each request from janitor's TTL. Without it janitor deletes a request 336 hours (its default TTL) after it first sees it, finished or not, and returns the node mid-repair. A request at `Unknown` or `False` therefore holds its node until someone acts on it. Finished requests stay as records; a request is also deleted with its Node. To prune finished ones:

```shell
kubectl get extrr -o json |
  jq -r '.items[] | select(.status.completionTime != null) | .metadata.name' |
  xargs -r kubectl delete extrr --wait=false
```

**Metric.** janitor exports the gauge `nvsentinel_external_remediation_open{state="awaiting"}`, by `node` and `recommended_action`: requests janitor has released and not yet closed, at `Unknown` and at `False` alike. It is kept in janitor's memory, so a request released before janitor restarted is not counted, and its close drives that series below zero; `kubectl get extrr` is the authoritative list. `nvsentinel_external_remediation_age_seconds` is observed only when a request closes, so it does not show one still open.

**Interactions.**

- `fault-remediation.maxRemediationAttempts: 3` counts each request as an attempt in the `external-remediation` group within one quarantine. At the cap the node is labeled `remediation-failed` and no request is created.
- The analyzer's `MultipleRemediations` rule counts a fault routed to a request, because `fault-remediation` marks the event remediated when it creates the request.
- With [`nvsentinel-log-collector`](#diagnostics-capture) composed, the collector runs before the request is created, so diagnostics are captured before the node is handed over.
- `managed=false` belongs to janitor while a request exists: do not set or remove it by hand on such a node. Setting a request to `True` or deleting one, pruning included, removes the label from the node whoever set it. To keep NVSentinel off a node by hand, use `k8saas.nvidia.com/ManagedByNVSentinel=false`, which every fault-quarantine rule set honors and janitor does not touch.

**Stopping external remediation.** Drop the mixin, or step down from the remediation step, only once no request is open. janitor's finalizer, `nvsentinel.dgxc.nvidia.com/external-remediation-cleanup`, holds each request until janitor has removed the release taint and `managed=false` from its node, and janitor runs only with the remediation step: moving to `nvsentinel-observe` or `nvsentinel-quarantine`, or uninstalling NVSentinel, removes it. While janitor still runs:

1. Stop declaring the fault, so no new request opens: set the policy's `enabled: false`, or have the repair system stop setting the condition. To remove the last policy instead, also set `global.kubernetesObjectMonitor.enabled: false`, because kubernetes-object-monitor refuses a config with no policies. The monitor ignores a disabled or removed policy entirely, so clearing its condition afterwards sends no healthy event.
2. Once the external system has stopped work on a node, set its request's `ExternalRemediationComplete` to `True`, or delete the request.
3. Uncordon each node the fault left cordoned. While the policy is still enabled, clear its condition, but only once the node's request from step 2 has `status.completionTime` set or is gone: until then the healthy event is gated `STORE_ONLY` and lost (see **The cordon after `True`**). If the condition is already clear, or the policy is disabled or removed, `kubectl uncordon` the node instead. This also cancels a session whose drain has not finished, which would otherwise open a request later. Uncordoning returns the node to service, so for a node not yet repaired, first taint it with a key your workloads do not tolerate (`kubectl taint node <node> external-repair-hold=true:NoSchedule`), or remove it from the cluster, and keep the taint until the node is safe to use. The taint does not keep off pods that tolerate every taint, which a default bundle gives AICR's system components unless `--system-node-selector` keeps them off GPU nodes.
4. Delete the completed requests with the prune command under **No timeout**.
5. Confirm that no node's `dgxc.nvidia.com/nvsentinel-state` is `quarantined`, `draining`, `drain-succeeded` or `remediating`, since a session in any of those states can still open a request; that no node the fault cordoned is still cordoned, which the state check misses because such a node reads `remediation-succeeded` (`kubectl get nodes -l dgxc.nvidia.com/nvsentinel-state=remediation-succeeded` shows it as `SchedulingDisabled`); and that `kubectl get extrr` lists none. If any check fails, repeat steps 2 to 4. Only then drop the mixin or step down.

To drop only the mixin and keep the remediation step, follow the same steps. janitor still closes a request left open, but a node whose condition stays `True` stays cordoned with nothing to repair it, and a fault the policy raises later is labeled `remediation-failed` without repair.

To enable a disabled or removed policy again, mind the monitor's record of what it already reported. kubernetes-object-monitor keeps each policy's matches in the node annotation `nvsentinel.nvidia.com/k8s-object-monitor-policy-matches`, reloads them when it starts, and reports a fault only when a node goes from not matched to matched. It never removes the entries of a disabled or removed policy, and it ignores such a policy, so clearing a condition meanwhile changes nothing. A node the policy matched before is therefore not reported again while its condition stays `True`. After enabling the policy, clear the condition on those nodes and raise it again where the fault persists, or give the policy a new name.

Under `argocd` and `argocd-helm`, stepping down also drops janitor's CRDs from the rendered chart, and the Application's `prune: true` deletes them. Deleting the `ExternalRemediationRequest` CRD deletes every request, and a request whose finalizer no janitor can remove holds the CRD in `Terminating`.

**Releasing a request without janitor.** On any deployer, stepping down or uninstalling NVSentinel while a request is open leaves it held by janitor's finalizer with no janitor to remove it. Release each remaining request by hand. janitor's validating webhook, `janitor-validating-webhook`, checks every create, update and delete of a request with `failurePolicy: Fail`, so while it remains without janitor behind it, even deleting a request is refused: delete the webhook configuration first. It also covers janitor's reboot, terminate and GPU reset requests. The deployer recreates it when janitor is next deployed; under Argo CD with self-heal it comes back within seconds, so delete it only once janitor is out of the desired state. Then clean up the node before the request: remove the release taint and the `managed` label, delete the request, and remove the finalizer that holds the deletion.

```shell
EXTRR="extrr-0123456789abcdef01234567"  # replace with the request name
NODE="$(kubectl get extrr "${EXTRR}" -o jsonpath='{.spec.healthEvent.nodeName}')"
kubectl delete validatingwebhookconfiguration janitor-validating-webhook --ignore-not-found
kubectl taint node "${NODE}" nvsentinel.dgxc.nvidia.com/external-remediation-
kubectl label node "${NODE}" nvsentinel.dgxc.nvidia.com/managed-
kubectl delete extrr "${EXTRR}" --wait=false
kubectl patch extrr "${EXTRR}" --type=json \
  -p='[{"op":"remove","path":"/metadata/finalizers"}]'
```

Then uncordon the node as in step 3 of **Stopping external remediation**, tainting it first if it is not repaired.

**The CRD on `helmfile`, `terraform` and `fleet`.** The `ExternalRemediationRequest` CRD ships in janitor's `crds/` directory, beside the `GPUReset`, `RebootNode` and `TerminateNode` CRDs. `nvsentinel` declares `ownsCRDs`, so with the remediation step the `helm`, `flux`, `argocd` and `argocd-helm` deployers apply them for you. `helmfile`, `terraform` and `fleet` install `crds/` only on a release's first install, so a release first installed without janitor, as every recipe without the remediation step is, has none of janitor's CRDs. Before adopting the remediation step there, run the [manual CRD step](#upgrading-components-that-own-crds) with `CHART="oci://ghcr.io/nvidia/nvsentinel"`, the pinned `VERSION`, `EXCLUDE_SUBCHARTS="mongodb-store"`, and `MANAGER` as that section says for your deployer. Under `fleet`, the managed-fields check that section names for `MANAGER` has nothing to read before janitor's CRDs exist: use `MANAGER="helm"`, and reuse it for every later upgrade of these CRDs, which the check then reports.

**Bundle-time gates.** `CheckNVSentinelExternalRemediationCoherent` checks any `fault-remediation.maintenance.actions` entry whose `kind` is `ExternalRemediationRequest`, whatever its key, and the mixin's `external-remediation` key, whatever its `kind`. It blocks a bundle with such an action off upstream's contract, its template included, or without `fault-remediation` enabled; with a kubernetes-object-monitor policy the monitor cannot load; or with `--dynamic` on a path it reads. It warns, without blocking, when no enabled policy routes to such an action, when a policy routing to one has an event that never reaches `fault-remediation`, and when a `CUSTOM` policy names an action `fault-remediation` does not load. With the mixin and no declared fault, the first warning is its only finding. The rules are in the [validator reference](../contributor/validator.md#shipping-functions).

**What is qualified.** The render tests pin the action, the template and `fault-remediation`'s RBAC with the mixin beside the remediation and observe steps, and their absence without it on those steps and the base recipe, and that kubernetes-object-monitor prints a declared policy's `enabled` and `isFatal` into its config as they are; a template test executes the request template as `fault-remediation` does and checks the name is a valid taint value. The KWOK remediation lane deploys the mixin beside the remediation step. A Kind e2e (`tests/e2e/nvsentinel-external-remediation/`) declares one Node-condition fault and acts as the external system: it asserts the request, the release taint and label, that syslog-health-monitor leaves the node, that a fatal GPU XID sent during the release is gated `STORE_ONLY` and not acted on, that `True` returns the node but leaves it cordoned until the condition clears, and that `False` holds the release until `kubectl delete extrr`. It runs on one Kind node with NVSentinel's simulated `kind` provider; no CI job hands a real node to a real repair system.

### Health Events Analyzer

NVSentinel's `health-events-analyzer` looks for patterns across stored health events that no single event shows: an XID repeating on one GPU, XID 13 clustering on one GPC and TPC, an XID 74 whose NVLink registers point to a hardware fault, or a node repaired again and again. When a rule matches, it publishes a derived health event whose `checkName` is the rule name. It is opt-in through the `nvsentinel-health-events-analyzer` mixin (`recipes/mixins/nvsentinel-health-events-analyzer.yaml`), which no shipped recipe composes. It reads NVSentinel's datastore, so compose it with a [remediation step](#graded-remediation), which adds one:

```yaml
# your-leaf-overlay.yaml
spec:
  mixins:
    - nvsentinel-remediation
    - nvsentinel-health-events-analyzer
    - nvsentinel-node-validation  # the remediation step requires it
```

`CheckNVSentinelRemediationPipelineCoherent` fails a bundle that turns on the analyzer without a datastore, with the same datastore rules as the remediation stages. The analyzer also needs MongoDB: NVSentinel's PostgreSQL client cannot run the aggregation stages several of its XID 74 rules use, so a `postgresql` datastore is rejected.

**Required with the remediation step.** `fault-remediation.maxRemediationAttempts` caps repairs within one quarantine, and the count resets when the node returns to service. With post-remediation validation the count survives the hand-off from quarantine and resets only when validation releases the node, so a fault found while it holds the node continues the count. A node that is repaired, returns healthy, and fails again next week is never stopped by that cap. The analyzer's `MultipleRemediations` rule is what reports it, so `CheckNVSentinelRemediationPipelineCoherent` fails a bundle that runs `fault-remediation` live (`global.dryRun: false`) without the analyzer, or with `health-events-analyzer.enableMultipleRemediationsRule` off, or with any `health-events-analyzer.config` override. That override is a Helm template whose rules exist only after rendering, so the gate cannot verify that it still evaluates the rule; choose rules with the chart's `enable<Rule>Rule` toggles instead. The observe step's dry run makes no repairs, so it does not need the analyzer, and the quarantine step does not run `fault-remediation`. With the analyzer composed on the observe step, `MultipleRemediations` still counts its dry-run remediations: in dry run, `fault-remediation` marks each event whose repair it would have created as remediated.

**Rules.** The mixin restates every rule the pinned chart (v1.36.0) ships, all on, so the rule set is chosen in the mixin rather than inherited; none is disabled. `TestNVSentinelHealthEventsAnalyzerChartRender`, in the weekly render check, fails when a chart bump adds a rule the mixin does not name.

| Group | Rules | Recommended action |
|---|---|---|
| Remediation feedback | `MultipleRemediations`: five or more remediated events on a node within 7 days. It counts the repair requests `fault-remediation` created, whether or not the repair then succeeded | `CONTACT_SUPPORT` |
| Repeated and clustered XIDs | `RepeatedXIDErrorOnSameGPU`, `RepeatedXID31OnSameGPU`, `RepeatedXID31OnDifferentGPU`, `RepeatedXID13OnSameGPCAndTPC`, `RepeatedXID13OnDifferentGPCAndTPC`, `XIDErrorSoloNoBurst` | `CONTACT_SUPPORT`, `RUN_DCGMEUD` or `NONE`, per rule |
| XID 74 (NVLink) register decode | `XID74Reg0SoloNVLinkError`, `XID74Reg0ECCParityError`, `RepeatedXID74Reg0HardwareIssue`, `XID74Reg0SignalIntegrityError`, `XID74Reg0Bit27Or29Set`, `RepeatedXID74Reg2HardwareIssue`, `XID74Reg2Bit13Set`, `RepeatedXID74Reg2Bit16Or19Set`, `RepeatedXID74Reg2Bit17Or18Set`, `XID74Reg3UnexpectedError`, `XID74Reg3Bit18Set`, `XID74Reg4HardwareIssue`, `XID74Reg4ECCError` | `CONTACT_SUPPORT`, except `XID74Reg4ECCError` (`NONE`) |
| Repeated NIC errors | `RepeatedNICDriverError`, `RepeatedNICDegradation` | `CONTACT_SUPPORT` |

The analyzer skips source events that are `STORE_ONLY`. Every remediation step sets the GPU and syslog monitors to `EXECUTE_REMEDIATION`, so the XID rules see their events. AICR ships the syslog NIC patterns and the [NIC health monitor](#nic-and-fabric-fault-detection) at `STORE_ONLY`, so the two NIC rules do not fire until those sources are moved to `EXECUTE_REMEDIATION` or `STORE_AND_ANALYSE`. `STORE_AND_ANALYSE` feeds the analyzer while, like `STORE_ONLY`, setting no node condition and no Kubernetes Event for the source event. A derived event with action `NONE` is non-fatal; every other one is fatal.

**Derived events are `STORE_ONLY`.** The mixin sets `health-events-analyzer.processingStrategy: STORE_ONLY`, as a first step to observe what the rules match. Derived events are written to the datastore and counted in the analyzer's `rule_matched_total{rule_name,node_name}` metric, which the chart's PodMonitor scrapes. The platform connector sets no node condition and creates no Kubernetes Event for them. The analyzer cordons nothing at `STORE_ONLY`: `fault-quarantine` acts only on `EXECUTE_REMEDIATION` events. From v1.31.0 the chart's default `Health events analyzer fatal error ruleset` cordons the node for a fatal analyzer event, so moving the strategy to `EXECUTE_REMEDIATION` makes `MultipleRemediations` and the XID 74 events cordon it.

To surface matches on the node, pass `--set nv-sentinel:health-events-analyzer.processingStrategy=EXECUTE_REMEDIATION` at bundle time. The mixin owns that path, so setting it in a leaf overlay is rejected as a collision. A fatal derived event then sets a node condition named after the rule, and a non-fatal one creates a Kubernetes Event. With a quarantine or remediation step composed, which the analyzer needs beside the remediation step, a fatal derived event from v1.31.0 also cordons the node and starts a drain; before v1.31.0 it set the condition only. Before upgrading, check the effective `processingStrategy` in the bundle, at the module level and in each enabled rule of `health-events-analyzer.config`, where a rule's `processing_strategy` replaces the module value: where the `nvsentinel-health-events-analyzer` mixin is not composed, the chart default is `EXECUTE_REMEDIATION`, so it applies without any `--set`, and `UNSPECIFIED` becomes `EXECUTE_REMEDIATION` in platform-connectors. Also check `fault-quarantine.ruleSets`: a list set there replaces the chart's, so the cordon applies only while it still contains `Health events analyzer fatal error ruleset`. To keep the condition-only behavior, set `fault-quarantine.ruleSets` to the chart's v1.31.0 default list without that rule set, carrying every other rule set because the list replaces the default. Setting `STORE_ONLY` instead stops the cordon but also removes the node condition and Kubernetes Event, so alerts that read them stop. Set it at the module level and change or remove every enabled rule's own `processing_strategy: EXECUTE_REMEDIATION`, because a rule that keeps it still cordons and drains.

**Node conditions do not clear themselves.** The analyzer never publishes a healthy event, so a condition it sets, `MultipleRemediations` included, stays on the node until an operator removes it. After the hardware is fixed, remove it:

```shell
NODE="gpu-node-1"            # replace with the node name
RULE="MultipleRemediations"  # replace with the condition to clear
kubectl get node "${NODE}" -o json | \
  jq --arg rule "${RULE}" '.status.conditions |= map(select(.type != $rule))' | \
  kubectl replace -f - --subresource=status
```

Removing the condition does not release the node. Where a fatal derived event cordoned it (v1.31.0 and later, with a quarantine or remediation step composed), the quarantine and the cordon stay until NVSentinel gets a healthy event for the fault, and the analyzer never sends one. Once the node is safe to return, release it with `kubectl uncordon "${NODE}"`, which cancels the quarantine as described under **Failure behavior and recovery** in [Graded Remediation](#graded-remediation). Check the hardware first, because the uncordon puts the node back in service. On the Run:ai leaves the uncordon alone does not, because it leaves the `runai/gpu-fault` taint the rule set applied. Follow **Returning a node to service by hand** under [Run:ai cluster](#runai-cluster) there instead of a bare uncordon: its first step comes before the uncordon.

**Resources and privileges.** One replica on a system node, requesting and limited to 1 CPU and 1Gi. With a MongoDB datastore the chart runs it as root (`runAsUser: 0`), and it has a namespaced Role to read and write its own `resume-control` ConfigMap. It publishes through the platform-connector socket; the chart admits its service account for events about any node. For each unhealthy event the analyzer receives, it runs one datastore query per enabled rule whose `when` condition matches the event. `MultipleRemediations` has no `when`, so it queries on every event, and the datastore load grows with the event rate.

**Deployment validation.** The registry's `nvsentinel` check asserts that the `health-events-analyzer` Deployment is fully rolled out wherever it renders, and passes where it does not.

### Health Event Export

NVSentinel's Event Exporter sends health events off the cluster: it watches the datastore and posts each event to an HTTP endpoint you run as a [CloudEvent](https://cloudevents.io/) (`type: com.nvidia.nvsentinel.health.v1`, `source: nvsentinel://<cluster>/healthevents`), authenticated with an OAuth 2.0 client-credentials token from your identity provider. Use it for a view across clusters, long-term failure-trend storage, or a feed into ticketing. The `nvsentinel-event-exporter` mixin enables it, and no shipped recipe composes it, because the sink, the identity provider and the cluster's identity are yours. It reads the datastore, so compose it with a [remediation step](#graded-remediation):

```yaml
# your-leaf-overlay.yaml
spec:
  mixins:
    - nvsentinel-observe
    - nvsentinel-event-exporter
```

**Per-deployment values come from the bundle command.** `CheckNVSentinelEventExporterCoherent` fails the bundle until each is set. The `.example` hosts below are placeholders, which the gate rejects:

```shell
aicr bundle -r recipe.yaml -o ./bundle \
  --set nv-sentinel:event-exporter.exporter.sink.endpoint=https://events.corp.example/v1/events \
  --set nv-sentinel:event-exporter.exporter.oidc.tokenUrl=https://idp.corp.example/oauth2/token \
  --set nv-sentinel:event-exporter.exporter.oidc.clientId=nvsentinel-exporter \
  --set nv-sentinel:event-exporter.exporter.oidc.scope=events:write \
  --set nv-sentinel:event-exporter.exporter.metadata.cluster=gpu-train-1 \
  --set nv-sentinel:event-exporter.exporter.metadata.environment=production
```

Any other `event-exporter.exporter.metadata.<key>`, such as `region`, is added to every event. A value `--set` would read as a number or boolean, such as an all-digit client ID, goes through `--set-json` as a quoted string instead.

**Create the client secret before deploying.** The chart mounts the OIDC client secret from a Secret it does not create, and the exporter does not start without it:

```shell
kubectl create namespace nvsentinel --dry-run=client -o yaml | kubectl apply -f -
kubectl -n nvsentinel create secret generic event-exporter-oidc-secret \
  --from-literal=oidc-client-secret="${OIDC_CLIENT_SECRET}"
```

The name is `event-exporter.oidcSecretName` (the mixin sets `event-exporter-oidc-secret`) and the key is always `oidc-client-secret`. The exporter sends the client ID and secret to `tokenUrl` with HTTP Basic authentication, requests `grant_type=client_credentials` with the configured scope, and sends the returned token as `Authorization: Bearer` on each event.

**What is exported.** The mixin sets the filter `event.recommendedAction != 'NONE' || event.isHealthy == true`: every event that recommends an action, and every recovery. It drops unhealthy events that recommend no action, which are most of the stream. `TestNVSentinelEventExporterFilter` pins that choice. The expression is CEL over the event's fields (`agent`, `checkName`, `componentClass`, `errorCode` as a list, `isFatal`, `isHealthy`, `recommendedAction`, `nodeName`, `metadata`, `message`); to export everything to a data lake and filter there, pass `--set-json 'nv-sentinel:event-exporter.exporter.filter.expression=""'` at bundle time (`--set` rejects an empty value). A filter that fails to evaluate exports the event and counts `health_events_exporter_filter_errors_total`. The mixin owns the filter path, so setting it in a leaf overlay is rejected as a collision.

**Delivery is at-least-once.** The exporter stores its resume token in the datastore, in `HealthEventsDatabase`'s `ResumeTokens` collection beside the other NVSentinel components' (client name `event-exporter`), and continues from it after a restart, so an event can arrive twice. The CloudEvent `id` is generated per publish, so a redelivery after a restart carries a new one. Deduplicate on a hash of the CloudEvent `source` and the whole `data.healthEvent` object instead, which a redelivery repeats exactly: a subset of its fields is not unique, since a monitor stamps one `generatedTimestamp` on every event of a polling batch, so faults on two GPUs of one node differ only in `entitiesImpacted`, and keying on fewer fields would drop one of them. Whenever it starts without a resume token, as on first start, it backfills up to 30 days of stored events (at most a million, at 1000 a second), so a new sink receives recent history. Ten workers publish in parallel; a failed publish is retried with exponential backoff from one second, which ends once the next delay would exceed the five-minute cap: about nine attempts over roughly nine minutes. (The chart's comment says about 30 minutes; the cap stops it sooner.) If it still fails, the exporter exits and Kubernetes restarts it from its last resume token, so a sink outage stalls export and restarts the pod rather than losing events.

**Events leave the cluster.** They carry node names, error codes and the metadata above. The mixin sets `insecureSkipVerify: false` for the sink and the token endpoint, and the gate rejects turning either check off. Over plain `http` the client secret and the bearer token cross the network unencrypted, so the gate accepts `http` only for a host inside the cluster and requires `https` everywhere else.

**Bundle-time gates.** `CheckNVSentinelEventExporterCoherent` blocks a bundle whose `sink.endpoint` or `oidc.tokenUrl` is not an `http` or `https` URL with a host, names an `example.com`, `.org` or `.net` host as the chart's placeholders do, or a host under the reserved `.example` TLD, or uses plain `http` to a host outside the cluster (anything but a single-label name, `*.svc` or `*.svc.cluster.local`); that does not set `oidc.clientId`, `oidc.scope`, `metadata.cluster` (or leaves it at the chart's `my-cluster`) or `metadata.environment`; with a double quote, backslash or control character other than tab in any of those or another metadata value, or a metadata key that is not a TOML bare key, which the chart writes into its config unescaped; with either `insecureSkipVerify` not `false`; or with an invalid `oidcSecretName`. With the exporter on, it also rejects `--dynamic` on any `event-exporter` value. `CheckNVSentinelRemediationPipelineCoherent` applies the remediation steps' datastore rules. Neither gate can confirm that the Secret exists or that the sink and identity provider accept the credentials: a missing Secret keeps the pod from starting, and a rejected token or sink shows in the exporter's log and its retry metrics.

**Resources and privileges.** One replica on a system node, requesting 500m and 512Mi and limited to 1 CPU and 1Gi. With a MongoDB datastore the chart runs it as root (`runAsUser: 0`). It holds no Kubernetes RBAC of its own; it reads the datastore with the remediation step's x509 client certificate and makes outbound HTTP calls only.

**Deployment validation.** The registry's `nvsentinel` check asserts that the `event-exporter` Deployment is fully rolled out wherever it renders, and passes where it does not. To stop exporting, regenerate the bundle without the mixin and redeploy; events already delivered stay at the sink.

### Diagnostics Capture

When NVSentinel resets a GPU or reboots a node, the evidence of what went wrong goes with it. The opt-in `nvsentinel-log-collector` mixin captures it first: before `fault-remediation` acts on any action other than `NONE`, it runs a Job on the faulty node that collects an `nvidia-bug-report` and uploads it to an in-cluster file server. Compose it beside the [remediation step](#graded-remediation), the [health events analyzer](#health-events-analyzer) and [node validation](#node-validation), which live remediation requires; no shipped recipe composes it.

```yaml
# your-leaf-overlay.yaml
spec:
  mixins:
    - nvsentinel-remediation
    - nvsentinel-health-events-analyzer
    - nvsentinel-node-validation
    - nvsentinel-log-collector
```

The mixin turns on two settings together, because neither is useful alone: `fault-remediation.logCollector.enabled`, the collector, and `global.inclusterFileServer.enabled`, the nginx file server that stores and serves what it collects.

**Order and timing.** `fault-remediation` waits for the collection Job before it creates the repair, so each repair is delayed by the collection, up to the mixin's `logCollector.timeout` of 10 minutes. A Job that fails or times out does not block the repair: `fault-remediation` records the failure and remediates, and a timed-out Job is left running. A Job that cannot be created at all does block it, and `fault-remediation` retries the event. The collector is skipped in dry run, so the `nvsentinel-observe` step collects nothing, and `nvsentinel-quarantine` does not run `fault-remediation` at all. It is also skipped once a node reaches the repair cap (`fault-remediation.maxRemediationAttempts: 3`): `fault-remediation` gives up on the event before collecting, so a fault that keeps firing on a capped node does not start a new collection each time.

**Supported platforms.** The collector runs `nvidia-bug-report.sh` inside the GPU Operator's driver container on the node, which it finds by label in the one namespace `logCollector.gpuOperatorNamespaces` names (`gpu-operator`; despite the name, it takes a single namespace), or, on GKE COS, from the managed driver install at `/home/kubernetes/bin/nvidia`. It therefore works where the GPU Operator installs the driver (EKS except `os=amazonlinux`, BCM, LKE, generic, most RKE2 and k0s leaves, and AKS and OKE with `gpuStack=operator-managed`). The collector can also read GKE COS's managed install, but the remediation step it needs is not supported on GKE COS (see [Graded Remediation](#graded-remediation)), so the mixin cannot be used there today. Where the node image carries the driver and the GPU Operator runs no driver container (AKS and OKE at their default `gpuStack`, Kind, the EKS `os=amazonlinux` leaves, and the Vera Rubin NVL72 RKE2 and H200 k0s leaves), every collection would fail, so the bundle does. Custom cluster domains are not supported: the upload URL names `svc.cluster.local`, as the datastore's does.

**Where bundles land and how to retrieve them.** Each collection is stored on the file server's volume under `/upload/<node>/<timestamp>/`, as `nvidia-bug-report-<node>-<timestamp>.log.gz`. The server lists directories, so browse and download through a port-forward:

```shell
kubectl -n nvsentinel port-forward svc/nvsentinel-incluster-file-server 8081:80
# in another terminal; replace the node and timestamp
curl -s http://localhost:8081/upload/
curl -sO http://localhost:8081/upload/gpu-node-1/20261015-101500/nvidia-bug-report-gpu-node-1-20261015-101500.log.gz
```

**Retention and sizing.** A cleanup container runs `find -type f -mtime +7 -delete` (`incluster-file-server.logCleanup.retentionDays: 7`) at start and then every hour (`sleepInterval: 3600`, where the chart's default is daily), so a report is deleted within an hour of being at least eight full days old: `find` counts whole days, so `retentionDays: N` keeps a report for N+1. Only files are deleted; the emptied `<node>/<timestamp>/` directories stay. Upstream estimates 5–50 MB per collection, so the 50Gi volume (`persistence.size`) holds at least a thousand of the largest within one retention window. The cleanup container exports `fileserver_disk_space_free_bytes` on the file server's `cleanup-metrics` port (9002), refreshed each cycle; alert on it if collections are frequent.

**Storage.** The file server claims one `ReadWriteOnce` volume. Its `storageClassName` is registered in `nvsentinel`'s `storageClassPaths`, so `--storage-class` sets it; without the flag the claim takes the cluster's default StorageClass, and on a cluster with none the claim stays `Pending`, the file server never starts and every upload fails. As for the datastore, `CheckNVSentinelFileServerStorageClass` reads the snapshot's evidence: it fails the bundle when the snapshot found no default StorageClass, or could not tell, and neither `--storage-class` nor `--set nv-sentinel:incluster-file-server.persistence.storageClassName=<class>` names one (naming a class for `nvsentinel-mongodb` alone does not count). Without a named class it also warns when the recipe carries no snapshot evidence or the cluster has more than one default. AICR provisions no storage. The chart does not keep the claim on uninstall, so removing the mixin deletes it, and with a `Delete` reclaim policy the stored reports go with it: copy them off first.

**What is not collected.** GPU Operator must-gather is set explicitly off (`enableGpuOperatorMustGather: false`): it collects from every node in the cluster, not the faulty one, so on a large cluster one fault becomes a cluster-wide collection that also outlasts the timeout. The GCP and AWS SOS reports stay at the chart default, off.

**Privileges and exposure.**

- The collection Job is privileged and mounts the node's root filesystem read-write at `/host`.
- Its service account, `log-collector-job`, is bound to a ClusterRole that can list pods and namespaces and create `pods/exec` in every namespace, which it needs to run the bug report in the driver container. That is a cluster-wide exec grant.
- An `nvidia-bug-report` contains system configuration. The file server speaks plain HTTP inside the cluster and accepts `PUT` and `DELETE` on `/upload/` from any pod that can reach its Service, with no size limit. RBAC does not govern HTTP to a Service, and the chart's own NetworkPolicy excludes the file server, so restricting who can read or delete reports takes a NetworkPolicy you supply.
- The file server image is `docker.io/bitnamilegacy/nginx`, from Bitnami's frozen archive, which receives no patches; it is scanned with the other mixin images (see [Container Images](https://github.com/NVIDIA/aicr/blob/main/docs/user/container-images.md)).

**Bundle-time gates.** `CheckNVSentinelLogCollectorCoherent` blocks a bundle with only one of the two settings on; with the collector on but `fault-remediation` off, in dry run, or with a `dryRun` that is not a boolean; unless `incluster-file-server.fullnameOverride` is the mixin's `nvsentinel-incluster-file-server` (unset, the Service name follows the Helm release name, which Flux sets to `<namespace>-<name>`; renamed, the health check, which asserts the rollout by that name, would pass a failed one), or with an `uploadURL` that is not that Service; and on a platform where the collector cannot reach the driver, as above. An `env.UPLOAD_URL_BASE` or `env.GPU_OPERATOR_NAMESPACE` entry under `logCollector` replaces `uploadURL` or `gpuOperatorNamespaces` in the collector's Job, so the gate checks the entry instead; an empty namespace entry means `gpu-operator`, the collector's own fallback. It also rejects `--dynamic` on any path it verifies. The collector's `MOCK_MODE` (exactly `true`), which uploads a synthetic report without a driver, skips the platform rule; AICR's Kind e2e uses it.

**Health check.** The `nvsentinel` health check fails when the `nvsentinel-incluster-file-server` Deployment renders without a complete rollout, and passes where it is absent. It does not prove a collection succeeds; the Kind e2e (`tests/e2e/nvsentinel-log-collector/`) drives one fault through live remediation and checks the uploaded report and that the repair was requested after it. A collection Job that fails leaves its Failed pods in the `nvsentinel` namespace for an hour (`ttlSecondsAfterFinished: 3600`, up to seven pods at the default retry limit), and the health check's failed-pod rule reports them until then.

### Node Validation

NVSentinel's lifecycle-manager runs a DCGM level-2 diagnostic on a GPU node and keeps the node cordoned until it passes, at two points: when a new GPU node joins, and, with [`nvsentinel-remediation`](#graded-remediation), when a node returns from a reboot. The `nvsentinel-node-validation` mixin turns it on. It needs no datastore, so it composes alone or beside any [remediation step](#graded-remediation), and no shipped recipe composes it.

```yaml
# your-leaf-overlay.yaml
spec:
  mixins:
    - nvsentinel-node-validation
```

**Which nodes are validated.** lifecycle-manager never cordons a node itself. It picks up a node labeled `nvidia.com/gpu.present=true` that is cordoned, is not quarantined by `fault-quarantine` (has no `quarantineHealthEvent` annotation), and was created less than 30 minutes ago. The first node to become eligible opens a 600-second window; every node eligible before it closes joins the same ValidationRequest, and lifecycle-manager checks the criteria again when it creates the request. That can be minutes after the window closes: the request waits for lifecycle-manager's next reconcile, which on an idle cluster can be the next Node status update, up to five minutes later. So make a node eligible, labeled and cordoned, within 10 minutes of its creation: one that first becomes eligible at minute 10 is checked again by about minute 25, which leaves five minutes of margin under the strict 30-minute limit. Cordon a new GPU node as soon as it registers; a node that is 30 minutes old at that check is never validated and stays cordoned until you uncordon it. The cordoned criterion keeps the scheduler from placing new pods on the node while it is tested, except pods that tolerate every taint, which a default bundle gives AICR's system components unless `--system-node-selector` keeps them off GPU nodes; pods already on it keep running, which is why the node needs the barrier below. The not-under-quarantine criterion stops lifecycle-manager selecting a node by `fault-quarantine`'s cordon: its test would wait until `fault-quarantine` released the node and then run beside new work. The mixin pins both criteria, and the gate rejects criteria without either. Each node is tried once: lifecycle-manager sets the node condition `NewNodeValidationRequested` and never clears it.

**A new GPU node needs a scheduling barrier from the moment it registers, which is the operator's to set up.** lifecycle-manager validates only a cordoned node, and the diagnostic must not run beside workloads, so the node must take no pods until it is cordoned. EKS, Karpenter, GKE, AKS and OKE node pools can register a node with a taint but not cordoned, and the kubelet's own `--register-schedulable=false` was deprecated in Kubernetes 1.6 and [removed in 1.34](https://github.com/kubernetes/kubernetes/pull/122384).

| Cluster | Barrier at registration | Then |
|---|---|---|
| Kubernetes 1.33 or earlier, where you set kubelet flags (kubeadm, EKS AL2023 `nodeadm` `spec.kubelet.flags`, OKE `--kubelet-extra-args`) | `--register-schedulable=false` (deprecated) registers the node cordoned | nothing |
| Any other | A `NoSchedule` taint applied at registration: an EKS managed node group taint, Karpenter `startupTaints` (a regular NodePool taint [is restored after removal](https://docs.aws.amazon.com/eks/latest/userguide/node-taints-managed-node-groups.html)), a GKE node pool taint (whether GKE restores one removed through the Kubernetes API is not documented), AKS node initialization taints (`--node-taints` [cannot be removed through the Kubernetes API](https://learn.microsoft.com/en-us/azure/aks/use-node-taints)), or kubelet `registerWithTaints` | Your automation cordons the node, then removes the taint, within 10 minutes of its creation |

Use a taint key your workloads do not tolerate, with effect `NoSchedule`, not `NoExecute`, and cordon before removing it, so no pod lands in between. A default AICR bundle tolerates every taint on the GPU Operator's and NFD's DaemonSets (`--accelerated-node-toleration` unset), and on its system components unless `--system-node-selector` keeps them off GPU nodes, so the GPU stack comes up and labels the node `nvidia.com/gpu.present=true` behind the barrier. If you restrict `--accelerated-node-toleration`, include the barrier taint: otherwise that label, and with it the node's eligibility, waits until the taint is removed, which leaves less of the 10 minutes. Without a barrier, pods can land on the node before it is cordoned and the diagnostic runs beside them; without a cordon, the mixin deploys and validates nothing. AICR ships no cordon automation for this and no taint-based gate; a cordon AICR's components apply for their own reasons, such as `nodewright-customizations` rebooting a new EKS node, still makes the node eligible (see [Graded Remediation](#graded-remediation)).

**After a reboot.** With `nvsentinel-remediation`, a node rebooted for a fatal GPU fault (`RESTART_VM` or `RESTART_BM`) after a full drain is not uncordoned on the healthy event. `fault-quarantine` keeps its cordon and creates a ValidationRequest labeled `nvsentinel.nvidia.com/created-by=fault-quarantine`, and lifecycle-manager uncordons the node when the diagnostic passes. No cordon automation is needed here: `fault-quarantine` holds the cordon itself. It also keeps the taints its rule sets applied, and lifecycle-manager lifts only the taints listed in `lifecycle-manager.config.schedulingGate.taints`. The chart's own rule sets apply one, the NVCRE certification taint `nvsentinel.dgxc.nvidia.com/nvcre-cert-failed=true:NoSchedule`, and only while `global.nvcreCertificationMonitor` runs, which AICR leaves off. At v1.28.0 that taint cannot be listed: the chart's test Job template writes each listed taint's value unquoted into every test Job's tolerations, where `true` is not a string, and the API server rejects every test Job. An override of `lifecycle-manager.config.templates` that writes it as `{{quote .Value}}` lifts this. The bundle does not render a custom template, so when a requested test uses one, `aicr bundle` only warns that its release values are unverified; whether the template writes each value as a string is the template author's to check. A node that was already cordoned when the fault arrived, for example for maintenance, is uncordoned when its validation passes: at v1.28.0 `fault-quarantine` hands that cordon to the request although it did not set it, and lifecycle-manager releases the node whoever cordoned it. Before you cordon a GPU node for maintenance, label it `nvsentinel.dgxc.nvidia.com/managed=false`, so NVSentinel does not act on it, or hold it with a `NoSchedule` taint of your own, which lifecycle-manager does not remove. The [prerequisites](#node-validation) still apply, including the one-time ValidationRequest CRD step under `helmfile`, `terraform` or `fleet`: without the CRD, `fault-quarantine` cannot create the request and every rebooted node stays quarantined; once the CRD is applied, recover each node as **Failure behavior and recovery** in [Graded Remediation](#graded-remediation) describes for a request that could not be created. A GPU reset is not validated, and in the observe step `global.dryRun` stops `fault-quarantine` from creating requests. `CheckNVSentinelPostRemediationValidationCoherent` blocks a bundle with post-reboot validation on and lifecycle-manager or its ValidationRequest controller off, which would leave a repaired node cordoned with nothing to release it; with `node-drainer` off, since only a fully drained node is validated; with `schedulingGate` or `schedulingGate.cordon` set to anything but a map, or `cordon.remove` anything but true; with `readinessCriteria` set without one named `not-under-quarantine` with the chart's expression, without which a node quarantined again while its test runs would pass and be uncordoned; with `fault-quarantine.validation` set to anything but a map; with `ruleSets` null, empty, not a list, or holding an entry that is not a map; with no enabled rule set; with two rule sets, disabled ones included, sharing a name, since `fault-quarantine` looks a matched rule set's tests up by name and the last one wins; with an `enabled` that is not a boolean; with an enabled rule set whose `match` is not a map, has no rule (it matches no event), has an `all` or `any` that is not a list, or has a rule that is not a `HealthEvent` expression; with an enabled rule set naming no test or an undefined one; with `dcgm-diag-test` and no reachable DCGM hostengine; with a cordon label prefix that is null, empty or not a string, or that differs between `fault-quarantine` and lifecycle-manager; with a `schedulingGate.taints` entry whose value is not a string, which stops lifecycle-manager at startup, or, while a requested test renders through the chart's Job template, is a string such as `true`, `yes` or `1` that the template writes as a bool or number, which breaks every test Job; or with a `NoSchedule` or `NoExecute` taint that an enabled `fault-quarantine` rule set applies (with `fault-quarantine.ruleSets` unset, the chart's NVCRE taint while its monitor runs) and `schedulingGate.taints` does not list with `remove: true`, which would leave a node that passes uncordoned but closed to work.

**The diagnostic.** Each test is a Job in NVSentinel's namespace, pinned to the node with `nodeName`, running `nvcr.io/nvidia/cloud-native/dcgm:4.7.0-ubuntu24.04`. It runs `dcgmi diag --run 2` against the GPU Operator's DCGM hostengine at `nvidia-dcgm-dra.gpu-operator.svc:5555` or `nvidia-dcgm.gpu-operator.svc:5555`. That Service routes only to the hostengine on the same node (`internalTrafficPolicy: Local`), so the test diagnoses the node it runs on. The client is DCGM 4.7.0, but while the operand pin for [#4135](https://github.com/NVIDIA/aicr/issues/4135) holds, AICR's hostengine is 4.6.1-1. AICR does not validate that pairing, so treat a diagnostic failure that reproduces only against the pinned hostengine as unconfirmed until you have ruled out the version skew. A test that fails is retried up to five more times, each attempt limited to 30 minutes: three hours of testing for a node that keeps failing, plus any wait for its turn or for its GPUs. Up to three tests run at a time within one ValidationRequest; separate requests, one per batch and any you create, run concurrently, one per node. lifecycle-manager deletes each test's Job when the attempt ends, so the `dcgmi` output survives only in your log pipeline; the ValidationRequest keeps the failure reason.

**`global.dryRun` does not apply.** lifecycle-manager does not read it. Composed with `nvsentinel-observe`, the diagnostics are real and a node that passes is uncordoned; the bundle prints a warning.

**Prerequisites.**

- **The GPU Operator's DCGM hostengine** in the `gpu-operator` namespace (`dcgm.enabled: true`, which AICR's values set). The test names that namespace, so it fails where the GPU Operator is relocated (`os-talos`) or runs without the standalone hostengine (the Kind overlay). The gate rejects both, unless `lifecycle-manager.config.tests.dcgm-diag-test.command` is overridden.
- **GPUs the node advertises.** A request waits, with no time limit, until the node advertises `nvidia.com/gpu` (or a `gpu.nvidia.com` ResourceSlice) and is not quarantined; until then the node stays cordoned, labeled `nvsentinel.nvidia.com/validation-state=validation-pending`.
- **cert-manager** for the admission webhook's certificate, which every recipe deploys. Unless `lifecycle-manager.webhook.certProvider` is `openshift-service-ca`, the chart renders a cert-manager Issuer and Certificate, so if the bundle disables cert-manager the cluster must already run one: without its CRDs the `nvsentinel` install fails, and without its controller lifecycle-manager never starts and every ValidationRequest is rejected. The bundle warns.
- **The ValidationRequest CRD, once, under `helmfile`, `terraform` or `fleet`, when you add the mixin to a cluster that already runs NVSentinel.** lifecycle-manager's subchart ships it under `crds/`, which Helm installs only on `helm install`, never on `helm upgrade`, and these deployers apply no CRDs on upgrade; `helm` bundles (`apply-crds.sh`), Flux (`CreateReplace`) and Argo CD apply it for you. Without it lifecycle-manager cannot create or watch ValidationRequests, so no node is validated and the nodes your automation cordons stay cordoned. Apply it from the chart:

  ```shell
  CHART="path/to/nvsentinel"  # replace with the path to the unpacked nvsentinel chart
  kubectl apply -f "${CHART}/charts/lifecycle-manager/crds/nvsentinel.nvidia.com_validationrequests.yaml"
  ```

  A fresh bundle install is unaffected.

**Bundle-time gates.** `CheckNVSentinelNodeValidationCoherent` blocks a bundle that lifecycle-manager would reject at startup: one whose `newNodeValidation` is neither a map, null nor false; whose `controllers.validationRequest.enabled` is not a boolean; whose `newNodeTests` or `defaultTests` name a test that `lifecycle-manager.config.tests` does not define (the chart defines `dcgm-diag-test` unless it is set to null), or name one twice, or are both empty (a null list counts as empty, since Helm then drops the chart's); whose `lifecycle-manager.config.tests`, or a test in it, is not a map, or leaves no test once null entries are dropped; or that defines a test whose `command`, when set, is not a non-empty list of strings, whose `image` is not a non-empty string, or whose `provider` is not one `lifecycle-manager.config.providers` defines; or a provider, the chart's `k8s-job-provider` merged with your overrides, that is not a map or lacks a non-empty `apiGroup`, `version`, `kind`, `resource`, `templateFile`, `successfulCondition` and `failedCondition` (each with a `type`, and a `status` of `True`, `False` or `Unknown`) or a `timeoutSeconds` above 0, or that sets a negative `retries`. A test you add must set its image and provider; on the chart's `dcgm-diag-test`, an explicit null on `command`, `image` or `provider`, or on the chart's provider, deletes the chart's value, as Helm does, and is rejected. To replace `dcgm-diag-test`, set both `newNodeTests` and `defaultTests`, since `defaultTests` defaults to `[dcgm-diag-test]`. It also blocks new-node criteria that lack one named `cordoned` with the chart's expression or one named `not-under-quarantine` with the mixin's; `dcgm-diag-test` run with the chart's command and no enabled GPU Operator in `gpu-operator` running `dcgm.enabled: true`; and a Deployment renamed with `lifecycle-manager.fullNameOverride`, which the health check asserts by name. It warns, without blocking, when `global.dryRun` is true, and when the bundle deploys no cert-manager and `webhook.certProvider` is not `openshift-service-ca`. It rejects `--dynamic` on `global.lifecycleManager`, on any `lifecycle-manager` value while it is on, and on the GPU Operator's `enabled` and `dcgm.enabled` while the DCGM rule applies.

**Failure behavior and recovery.**

- A node that fails stays cordoned, labeled `nvsentinel.nvidia.com/validation-state=validation-failed`, and is not sent back to remediation. Watch for that label and for `validation-pending`.
- One node failing fails its whole request: tests not yet started never run, and every node in it stays cordoned and labeled `validation-failed`.
- To retest nodes, create a ValidationRequest that names them and the same tests. When it passes, they are uncordoned:

  ```yaml
  apiVersion: nvsentinel.nvidia.com/v1alpha1
  kind: ValidationRequest
  metadata:
    name: retest-<node>
  spec:
    nodes:
      - name: <node>
    tests:
      - dcgm-diag-test
  ```

- To return nodes to service **without** a passing test, delete every failed request that names them; lifecycle-manager then uncordons the nodes those requests name, the failed one included. List requests with the nodes they name: `kubectl get validationrequests -o 'custom-columns=NAME:.metadata.name,PHASE:.status.phase,NODES:.spec.nodes[*].name'`.
- lifecycle-manager uncordons a node once no request remains on it, whether it passed or was deleted, whoever cordoned it, and labels it `k8saas.nvidia.com/uncordon-reason=ValidationSucceeded` either way, so the label does not prove the node passed.
- If lifecycle-manager is down, its webhook rejects every request (`failurePolicy: Fail`), and a deleted request stays `Terminating` on its finalizer. `kubectl uncordon <node>` returns a node to service; lifecycle-manager does not cordon it again, but the node keeps its `validation-failed` label until its failed requests are deleted.
- Delete a node's pending requests before you uncordon it. The cordoned criterion only selects the node: lifecycle-manager does not check it again, so a pending request runs its diagnostic beside the workloads that land once the node is schedulable.

**Resources and privileges.** One `lifecycle-manager` replica on a system node, with no resource requests or limits set. Its ClusterRole, bound cluster-wide, updates and patches Nodes and their status (cordon, labels, annotations and the condition above), manages ValidationRequests and their status, creates and deletes Jobs in any namespace, reads ResourceSlices, and manages Leases for leader election. The test Jobs run with the namespace's default ServiceAccount and no extra privileges, and reach DCGM over the network. The ValidationRequest and MaintenanceRequest CRDs, and the validating and mutating webhooks, are installed with it; the MaintenanceRequest controller stays off, so its webhook rejects every MaintenanceRequest, unless [`nvsentinel-maintenance-request`](#maintenance-requests) turns it on.

**Retained data.** lifecycle-manager does not delete finished ValidationRequests; delete `Succeeded` ones by hand, since deleting a `Failed` one uncordons its nodes. Each validated node keeps the `NewNodeValidationRequested` condition, which stops it being validated again, and the `uncordon-*` labels.

**What is qualified.** The render tests pin both images, the cordoned and not-under-quarantine criteria and the diagnostic's DCGM address against the chart. A KWOK lane bundles and deploys the mixin. The Kind e2e (`tests/e2e/nvsentinel-node-validation/`) runs the new-node path with a stub test in place of the diagnostic, and the failure path with a ValidationRequest it creates itself; `tests/e2e/nvsentinel-post-remediation-validation/` runs the post-reboot path the same way (see [Graded Remediation](#graded-remediation)). No default CI job runs the DCGM diagnostic on a GPU. Only a UAT run dispatched with `nvsentinel_remediation: remediation` does, after a real reboot; without such a run, treat the diagnostic itself as unqualified.

**Deployment validation.** The registry's `nvsentinel` check asserts that the `lifecycle-manager` Deployment is fully rolled out wherever it renders, and passes where it does not. The same check fails on any pending pod in NVSentinel's namespace, so `aicr validate` can fail while a test Job pulls its image.

**Stopping validation.** If `nvsentinel-remediation` is composed, the bundle fails without this mixin, and `fault-quarantine` keeps creating requests for rebooted nodes: move down from it first, as [Graded Remediation](#graded-remediation) describes, and wait for its requests. Then remove the registration barrier: the node pool taint, Karpenter `startupTaints`, kubelet `registerWithTaints` or `--register-schedulable=false`, so new GPU nodes join schedulable. Then stop your cordon automation, which is all that removes that barrier from a node that joins. Then wait about 15 minutes, the 600-second batch and the reconcile after it: a node cordoned just before is still in lifecycle-manager's in-memory batch, and its request can appear after you have deleted the others. Deleting a `Failed` request uncordons its nodes and labels them `k8saas.nvidia.com/uncordon-reason=ValidationSucceeded`, though they failed the diagnostic, so first taint the nodes labeled `nvsentinel.nvidia.com/validation-state=validation-failed` `NoSchedule`, with a key your workloads do not tolerate, or remove them from the cluster. Then, while lifecycle-manager still runs, delete the remaining ValidationRequests, which releases their nodes. Then regenerate the bundle without the mixin and redeploy. Helm leaves the CRDs in place, so a request left behind keeps its finalizer with nothing to remove it, and its nodes stay cordoned until you uncordon them.

### Maintenance Requests

A `MaintenanceRequest` lets an external system, or an operator, tell NVSentinel that a node needs maintenance. NVSentinel cordons and drains the node through its normal pipeline, and deleting the request uncordons it. Every notifier uses the same API: a cloud provider's notice, a planned repair, or an operator with a ticket. The `nvsentinel-maintenance-request` mixin turns on lifecycle-manager's MaintenanceRequest controller. It sets only that toggle, so compose it beside `nvsentinel-node-validation`, which turns lifecycle-manager on, and a [quarantine or remediation step](#graded-remediation), which cordons and drains. No shipped recipe composes it.

```yaml
# your-leaf-overlay.yaml
spec:
  mixins:
    - nvsentinel-remediation             # or nvsentinel-quarantine
    - nvsentinel-health-events-analyzer  # the remediation step requires it
    - nvsentinel-node-validation
    - nvsentinel-maintenance-request
```

`nvsentinel-node-validation` also runs [new-node validation](#node-validation), which needs the GPU Operator's DCGM hostengine. To run maintenance requests without it, turn new-node validation off in your leaf overlay or at bundle time; ValidationRequests the controller is given still run:

```shell
aicr bundle -r recipe.yaml --set-json 'nv-sentinel:lifecycle-manager.config.newNodeValidation=null' ...
```

This is a deliberate change to #3092's original plan, which put the controller in the remediation mixin. lifecycle-manager installs the MaintenanceRequest webhooks whenever it runs, and with the controller off they reject every request, so a separate opt-in keeps remediation adopters from gaining an API that cordons and drains nodes unless they choose it. It also keeps lifecycle-manager under one owner, so it composes beside new-node validation.

**How a request works.** A requester creates a cluster-scoped `MaintenanceRequest` (`nvsentinel.dgxc.nvidia.com/v1`) for one node, carrying an unhealthy health event it writes. lifecycle-manager publishes the event through the platform-connector on its own node, and the chart's `MaintenanceRequest ruleset` in `fault-quarantine` matches it (`event.agent == 'lifecycle-manager'` with a `maintenanceRequestName` metadata key, which lifecycle-manager sets). `fault-quarantine` cordons the node and `node-drainer` drains it. The request's `HealthEventEmitted` condition turns `True` once the event is published.

```yaml
apiVersion: nvsentinel.dgxc.nvidia.com/v1
kind: MaintenanceRequest
metadata:
  name: maintenance-<node>
spec:
  healthEvent:
    version: 1
    agent: my-maintenance-tool  # replaced by lifecycle-manager; kept in metadata.maintenanceRequestRequesterAgent
    componentClass: Node
    checkName: PlannedMaintenance
    nodeName: <node>
    isHealthy: false
    isFatal: false
    recommendedAction: NONE
    message: "Planned hardware maintenance"
```

`recommendedAction` decides what happens after the drain. `NONE` stops at the drain. With the remediation step, built-in actions run as for any fault: `RESTART_VM`, for example, has janitor reboot the node. The quarantine step runs no action, so the node is cordoned and drained and stays so. To hand the node to an outside system, compose [`nvsentinel-external-remediation`](#external-remediation) as well and set `recommendedAction: CUSTOM` with `customRecommendedAction: external-remediation`.

**When the node is ready for work.** `HealthEventEmitted=True` and the cordon both come before the drain finishes, so do not start work on either. Wait until the node's `dgxc.nvidia.com/nvsentinel-state` label reads `drain-succeeded`. With the remediation step the label can move on before you look, to `remediating` and then `remediation-succeeded` or `remediation-failed`, and each of those also means the drain finished. `deleteAfterTimeoutMinutes`, 300 minutes in the quarantine and remediation mixins, is when `node-drainer` starts force-deleting pods still running, not a deadline for the drain to finish (see [Drain Scope and Timing](#drain-scope-and-timing)), so wait for the label rather than a fixed time. On a Slurm cluster drained through the slinky-drainer, the label reads `draining` while the plugin waits for the node's jobs, and `drain-succeeded` once it completes the request. A Slurm drain has no time limit; it waits for the node's jobs to end (see [Slurm Drain Through Slinky](#slurm-drain-through-slinky)).

**Lead time.** NVSentinel acts when the request is created, not at `spec.startTime`, which is informational and only has to be in the future if set. The requester sets the lead time by when it creates the request.

**What the webhook checks.** On create: the controller is on, `spec.healthEvent` and its `nodeName` and `version` are set, `isHealthy` is false, the node exists, `startTime`, if set, is in the future, and no other request is open for the node. It freezes `spec.healthEvent` after creation, so the clearing event always matches the one that opened the fault. Both webhooks use `failurePolicy: Fail`.

**Who may create requests.** Whoever can create one can cordon and drain any node. With the remediation step composed, it also chooses what follows the drain on that node through `recommendedAction`, such as a reboot, or, with `nvsentinel-external-remediation` composed beside the remediation step, a hand-off to an outside system. Grant it narrowly. The chart aggregates the resource into no built-in role, so by default only cluster-admin can. Grant a requester its own ClusterRole, since requests are cluster-scoped:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: maintenancerequest-writer
rules:
  - apiGroups: ["nvsentinel.dgxc.nvidia.com"]
    resources: ["maintenancerequests"]
    verbs: ["create", "get", "list", "watch", "delete"]
```

Bind it to the requester's ServiceAccount with a ClusterRoleBinding.

**Ending maintenance.** Delete the request. lifecycle-manager publishes a matching healthy event, removes the request's finalizer once platform-connector accepts it, and `fault-quarantine` uncordons the node. The node is uncordoned even if the action the request triggered is still running. A node with other active faults stays cordoned until they clear.

**Failure behavior and recovery.**

- **A forgotten request keeps its node cordoned.** Nothing reclaims it, and AICR ships no alert for it: alert routing and paging differ per cluster, so alerting is left to the operator. lifecycle-manager exports no metric for a request's age or `startTime`, so an alert needs your own collection, such as kube-state-metrics custom-resource state on `spec.startTime`. Until then, check for requests left open past their `startTime` yourself, for example with `kubectl get maintenancerequests -o 'custom-columns=NAME:.metadata.name,NODE:.spec.healthEvent.nodeName,CREATED:.metadata.creationTimestamp,START:.spec.startTime'`. Delete a stale request only once its maintenance is done, since deleting it uncordons the node.
- **`HealthEventEmitted=False` with reason `Blocked`:** a janitor operation, such as a reboot, holds the node's lock, or a request for the node is still being deleted. lifecycle-manager retries every 30 seconds. With reason `Rejected`, the node already has an open request; delete this one.
- **A deleted request stays `Terminating`:** lifecycle-manager could not publish the clearing event, usually because no platform-connector runs on its node, or lifecycle-manager is down. Fix that and the finalizer is removed. Only as a last resort remove the finalizer by hand, `kubectl patch maintenancerequest <name> --type=merge -p '{"metadata":{"finalizers":null}}'`; no clearing event is published, so the node stays cordoned until you uncordon it, and an uncordon cancels every other active fault on the node, so check `kubectl get node <node> -o jsonpath='{.metadata.annotations.quarantineHealthEvent}'` first. On the Run:ai leaves the uncordon leaves the `runai/gpu-fault` taint the rule set applied, so follow **Returning a node to service by hand** under [Run:ai cluster](#runai-cluster) instead of a bare uncordon: its first step comes before the uncordon. While lifecycle-manager is down its webhook rejects this patch too.
- **The circuit breaker counts these cordons.** On a small cluster a request can trip it, which halts every cordon and uncordon until an operator resets it (see the [circuit breaker](#graded-remediation) notes).
- **No history is kept.** A deleted request leaves no record. With [audit logging](#audit-logging-and-tracing), the cordon and uncordon are recorded.

**Removing the mixin.** With the controller off, its webhook rejects every update to a request, the finalizer patch included, so a request left behind stays `Terminating` and its node stays cordoned. Remove it in this order, so no request is created after you check:

1. Stop every requester: pause the systems that create requests and delete their ClusterRoleBindings, so only cluster-admin can still create one.
2. Let maintenance in progress finish, then delete each request.
3. Wait until `kubectl get maintenancerequests` returns none and their nodes are uncordoned.
4. Remove the mixin and redeploy.

The CRD is not removed; delete it by hand once no request remains, if you want it gone.

**Prerequisites.**

- `nvsentinel-node-validation`, for lifecycle-manager, and its own prerequisites: cert-manager for the webhook certificate, unless `lifecycle-manager.webhook.certProvider` is `openshift-service-ca` (see [node validation](#node-validation)), and the lifecycle-manager CRDs once under `helmfile`, `terraform` or `fleet` when you add it to a cluster that already runs NVSentinel. The `MaintenanceRequest` CRD ships beside the ValidationRequest CRD; apply both from `charts/lifecycle-manager/crds/`.
- A quarantine or remediation step, for `fault-quarantine`, `node-drainer` and the datastore they read.
- A platform-connector on lifecycle-manager's node, which AICR's tolerate-everything `global.tolerations` provides.

**Bundle-time gates.** `CheckNVSentinelMaintenanceRequestCoherent` blocks a bundle in which a request would be accepted but do nothing: with `lifecycle-manager.controllers.maintenanceRequest.enabled` not a boolean, or, with it true, when lifecycle-manager, `fault-quarantine` or `node-drainer` does not render, when `global.dryRun` is true (the observe step) or not a boolean, or when `fault-quarantine.ruleSets` is set without the chart's `MaintenanceRequest ruleset` as it ships: enabled, with `cordon.shouldCordon: true`, no `match.any`, and a `match.all` holding only the chart's `HealthEvent` rule and, optionally, its `Node` rule. It also blocks a rule set whose `enabled` is not a boolean, since the chart writes it unquoted into fault-quarantine's config. Restate that rule set unchanged if you replace the rule sets. `CheckNVSentinelRemediationPipelineCoherent` requires the datastore. It rejects `--dynamic` on the controller toggle and, while it is on, on `global.lifecycleManager.enabled`, `global.faultQuarantine.enabled`, `global.nodeDrainer.enabled`, `global.dryRun` and `fault-quarantine.ruleSets`.

**What is qualified.** The render test pins the controller, its socket mount, both webhooks and the rule set its events match against the chart. The Kind e2e (`tests/e2e/nvsentinel-maintenance-request/`) creates a request and checks the node is cordoned and drained, deletes it and checks the node is uncordoned, and checks that a request for a missing node or with a past `startTime` is rejected. A KWOK lane bundles and deploys the mixin with the remediation step.

### Cloud Maintenance Events

NVSentinel's CSP Health Monitor reads the cloud provider's scheduled-maintenance notices and publishes a health event for each affected node ahead of the window. AICR runs it `STORE_ONLY`: the events are recorded in the datastore and no node is quarantined for them (see **Why events are only stored**). It polls the AWS Health API on EKS and Compute Engine's upcoming-maintenance audit log entries on GKE; a `maintenance-notifier` sidecar publishes the event `triggerQuarantineWorkflowTimeLimitMinutes` before the window opens. Two mixins enable it, one per cloud, and no shipped recipe composes either, because each needs cloud identity AICR does not create. Both need the datastore, so compose one with a [remediation step](#graded-remediation):

```yaml
# your-leaf-overlay.yaml (an EKS leaf)
spec:
  mixins:
    - nvsentinel-quarantine
    - nvsentinel-csp-health-monitor-aws
```

**Platforms.**

| Platform | Mixin | Status |
|---|---|---|
| EKS | `nvsentinel-csp-health-monitor-aws` | available `STORE_ONLY`; `us-east-1` and `us-east-2` clusters only (see **AWS regions**); the AWS Health API needs a Business, Enterprise On-Ramp or Enterprise support plan |
| GKE | `nvsentinel-csp-health-monitor-gcp` | available `STORE_ONLY` |
| Every other service | — | not supported: the gate accepts `aws` only on `eks` and `gcp` only on `gke` |

**What it sees.** On AWS it polls scheduled EC2 maintenance: network, power and reboot maintenance on instances and dedicated hosts, and UltraServer maintenance. It does not poll instance retirement or scheduled stops. On GKE it reads Compute Engine's `upcomingMaintenance` audit log entries. A notice is published only while its window is still ahead, so one the monitor first sees after the window starts, including one posted while the monitor was down, is never published. Notices posted before the monitor first runs are not read: it starts from the time it starts, keeping its place per `clusterName`, so renaming the cluster starts it over. When you enable it, check the provider's console for maintenance already scheduled.

**AWS regions.** The AWS Health API has endpoints only in `us-east-1` and `us-east-2` (commercial partition), and NVSentinel v1.36.0 uses the one `aws.region` value both to reach the API and to filter events by region, so the gate accepts only those two `aws.region` values. It cannot see the cluster's actual region: a cluster elsewhere that sets one of them reads that region's events and silently gets none of its own. `us-east-1` is AWS's active endpoint; `us-east-2` is passive, and [AWS documents](https://docs.aws.amazon.com/general/latest/gr/awshealth.html) that its data may not be current, so a `us-east-2` cluster can see notices late.

**Per-cluster values come from the bundle command.** The cluster name and cloud identity differ per cluster, so neither mixin sets them and `CheckNVSentinelCSPHealthMonitorCoherent` fails the bundle until they are passed. On EKS:

```shell
aicr bundle -r recipe.yaml -o ./bundle \
  --system-node-selector nodeGroup=system \
  --set nv-sentinel:csp-health-monitor.configToml.clusterName=gpu-train-1 \
  --set-json 'nv-sentinel:csp-health-monitor.configToml.aws.accountId="012345678901"' \
  --set nv-sentinel:csp-health-monitor.configToml.aws.region=us-east-1
```

`--system-node-selector` is required by the remediation step's datastore. Pass `accountId` through `--set-json` as a quoted string: `--set` reads the twelve digits as a number, which drops a leading zero, and the gate rejects it. On GKE:

```shell
aicr bundle -r recipe.yaml -o ./bundle \
  --system-node-selector nodeGroup=system \
  --set nv-sentinel:csp-health-monitor.configToml.clusterName=gpu-train-1 \
  --set nv-sentinel:csp-health-monitor.configToml.gcp.targetProjectId=my-project \
  --set nv-sentinel:csp-health-monitor.configToml.gcp.gcpServiceAccountName=nvsentinel-csp \
  --set 'nv-sentinel:csp-health-monitor.configToml.gcp.logFilter=logName="projects/my-project/logs/cloudaudit.googleapis.com%2Fsystem_event" AND protoPayload.methodName="compute.instances.upcomingMaintenance"'
```

**Cloud identity is the operator's to create.** AICR renders the ServiceAccount annotation that binds the pod to a cloud identity; it creates no IAM role or service account.

- **EKS (IRSA).** An IAM role trusted by the cluster's OIDC provider for the `nvsentinel/csp-health-monitor` ServiceAccount, allowing `health:DescribeEvents`, `health:DescribeAffectedEntities` and `health:DescribeEventDetails`. The annotation names `<clusterName>-nvsentinel-health-monitor-assume-role-policy` unless `csp-health-monitor.configToml.aws.iamRoleName` names another role; pass the role's name, not its ARN; a role created with a path takes the path as a prefix, without its leading `/` (`teams/nvsentinel-csp`), and the path may use any printable ASCII that IAM allows in one. IAM role names are at most 64 characters, so with the default name the cluster name must be 19 characters or fewer; the gate rejects a longer one. Without a qualifying support plan every call returns `SubscriptionRequiredException`. The pod restarts only when its config changes, and `iamRoleName` is not part of it, so after changing `iamRoleName` run `kubectl -n nvsentinel rollout restart deployment/csp-health-monitor`.
- **GKE (Workload Identity).** A Google service account `<gcpServiceAccountName>@<targetProjectId>.iam.gserviceaccount.com` (pass only the part before the `@`) holding `logging.logEntries.list` on the project, with `roles/iam.workloadIdentityUser` granted to `<cluster-project>.svc.id.goog[nvsentinel/csp-health-monitor]`, where `<cluster-project>` is the project that owns the GKE cluster's workload identity pool.

Upstream's [IAM guide](https://github.com/NVIDIA/NVSentinel/blob/v1.36.0/docs/csp-health-monitor-iam.md) has the commands for both; its `AWS_REGION` does not change which `aws.region` the gate accepts (see **AWS regions**).

**Bundle-time gates.** `CheckNVSentinelCSPHealthMonitorCoherent` blocks a bundle whose `cspName` is not `aws` on an `eks` recipe or `gcp` on a `gke` recipe; whose `processingStrategy` is not `STORE_ONLY`, `--set` at bundle time included (see **Why events are only stored**); with a blank `clusterName`, which the monitor refuses at startup when empty; with a timing value that is not a whole number below 1,000,000, or is below the monitor's minimum, which crash-loops it (10 for `maintenanceEventPollIntervalSeconds` and 1 for the three minute values, where 0 takes the default for each of these four; 30 for the active cloud's poll interval, `aws.pollingIntervalSeconds` or `gcp.apiPollingIntervalSeconds`, where 0 is not accepted; the other providers' intervals, `lambda.pollingIntervalSeconds` included, need only be whole numbers); on AWS, without a 12-digit string `accountId`, with an `aws.region` other than `us-east-1` or `us-east-2`, with an IRSA role name that is not a valid IAM role name, or, without `iamRoleName`, with a `/` in `clusterName`; and on GCP, without `targetProjectId`, or without `logFilter`, which the monitor joins into every query, or with a `gcpServiceAccountName` that is not a service account ID. It rejects `--dynamic` on `global.cspHealthMonitor.enabled`, and with the monitor on, also on any `csp-health-monitor` value. `CheckNVSentinelRemediationPipelineCoherent` applies the remediation steps' datastore rules. Neither gate can confirm that the IAM role or service account exists, that the AWS account has a support plan, or that `aws.region` is the cluster's own region (see **AWS regions**); the first two surface on the first poll.

**Why events are only stored.** Both mixins set `csp-health-monitor.processingStrategy: STORE_ONLY`, and the gate rejects any other value. `fault-quarantine` consumes only `EXECUTE_REMEDIATION` events, so these notices never cordon or drain nodes. In NVSentinel v1.36.0, the notifier identifies the instance rather than the individual maintenance notice in the fields `fault-quarantine` uses to match faults and recoveries. The new recovery matching can distinguish device faults with different entities, but two notices for the same instance still share one hold. The first notice to complete can release that hold while another notice still needs it. This can also happen if a notice stored under `STORE_ONLY` completes after a switch to `EXECUTE_REMEDIATION`. The execution scenarios (`CSP_EXECUTION_SCENARIOS=true`) exercise both cases and must pass before the gate can allow `EXECUTE_REMEDIATION`.

**Lead time.** The notifier publishes a maintenance event on its first check (every `maintenanceEventPollIntervalSeconds`, 60) within `triggerQuarantineWorkflowTimeLimitMinutes` of the window's start; the mixins state the chart's 30 minutes. Under `STORE_ONLY` it decides only when the event is recorded. The mixins own every value they set, `global.cspHealthMonitor.enabled`, `cspName`, `processingStrategy` and `triggerQuarantineWorkflowTimeLimitMinutes`, so setting any of them in a leaf overlay is rejected as a collision.

**After the window.** On AWS the maintenance counts as ended when the monitor sees the event closed, up to one `aws.pollingIntervalSeconds` after AWS closes it, and `postMaintenanceHealthyDelayMinutes` (15) later the notifier records a healthy event if the node is Ready. On GKE a notice the provider cancels is recorded as healthy on the notifier's next check once the node is Ready, without the post-maintenance delay. If the node is not Ready, the notifier checks again on each of its checks and gives up `nodeReadinessTimeoutMinutes` (60) after its first not-Ready check, logging an alert and marking the event `NODE_READINESS_TIMEOUT`.

**Stopping.** Regenerate the bundle without the mixin and redeploy: the subchart and its ServiceAccount are removed, and stored events stay in the datastore. Because the gate admits only `STORE_ONLY`, `fault-quarantine` has consumed no event from the monitor, so no node holds a maintenance quarantine and none needs releasing.

**Resources and privileges.** One replica on a system node, with two containers: the monitor (1 CPU and 1Gi limit) and the `maintenance-notifier` sidecar (500m and 512Mi limit). With a MongoDB datastore the chart runs the `maintenance-notifier` as root (`runAsUser: 0`), and the pod mounts the node's `/var/run/nvsentinel` to publish through the platform connector's socket. Its ClusterRole only reads Nodes. Outside the cluster it reads the provider's maintenance API with the identity above, and changes nothing in the cloud account. Adding or removing either mixin restarts the `platform-connectors` DaemonSet's pod on every node, because the monitor's ServiceAccount joins or leaves the identities allowed to report about other nodes; node-local monitors cannot publish while a node's pod restarts.

**What is qualified.** The render tests pin both images, `STORE_ONLY` and each cloud's workload identity annotation against the chart. A KWOK lane bundles and deploys the aws mixin on an EKS leaf and the gcp mixin on a GKE leaf. The Kind e2e (`tests/e2e/nvsentinel-csp-health-monitor/`) checks four of the gate's refusals (missing per-cluster values, a numeric `accountId`, a non-EKS recipe, `EXECUTE_REMEDIATION`) and that the aws mixin deploys `STORE_ONLY` with its IRSA annotation and keeps running without a cloud identity. It then writes maintenance events into the datastore in place of the AWS poller and checks that an event inside the lead time and its completion are published and stored and give the node no `CSPMaintenance` quarantine.

**Deployment validation.** The registry's `nvsentinel` check asserts that the `csp-health-monitor` Deployment is fully rolled out wherever it renders, and passes where it does not. A missing or untrusted cloud identity does not stop the rollout: the monitor logs the failure on each poll, so check `kubectl -n nvsentinel logs deploy/csp-health-monitor -c csp-health-monitor` after enabling it.

## NVSentinel on Provider-Installed-Driver Platforms

The recipes configure NVSentinel for you on every platform that needs it. This section explains what they set and why, so the values are recognizable in a generated bundle and the failure signatures are diagnosable if they ever reappear.

**Symptom.** NVSentinel's `nvidia-metadata-collector` (`metadata-collector` before v1.34.0) and both `syslog-health-monitor` DaemonSets report **0 desired pods** and never schedule, while everything else looks fine ([#2175](https://github.com/NVIDIA/aicr/issues/2175)).

This is easy to miss. A DaemonSet whose node selector matches no node is not unhealthy — it reports no error and emits no event — and `gpu-health-monitor` keeps running normally because it selects on the DCGM label instead. The stack presents as fully rolled out.

**Cause.** Those three DaemonSets select on the node label `nvsentinel.dgxc.nvidia.com/driver.installed`, which the NVSentinel labeler applies by watching for a GPU driver pod. Where the driver ships in the node image and no driver pod exists, the labeler never applies the label — so `labeler.assumeDriverInstalled` must be set to skip driver-pod detection and label GPU nodes unconditionally.

The recipes now carry that value wherever it is needed ([#2181](https://github.com/NVIDIA/aicr/issues/2181)):

| Platform | Driver pod the labeler can observe | `labeler.assumeDriverInstalled` | Supplied by |
|---|---|---|---|
| AKS `gpuStack=azure-managed` (default) | none — driver is in the node image | `true` | the `gpuStack` profile |
| AKS `gpuStack=operator-managed` | the operator's driver pod | `false` | the `gpuStack` profile |
| GKE COS `gpuStack=gke-default` (default) | none the labeler can observe — the driver is finalized by an init container of GKE's kube-system DaemonSet | `true` | the `gpuStack` profile |
| GKE COS `gpuStack=bundle-installer` | the bundle's `gcp-driver-installer` DaemonSet | `false` | the `gpuStack` profile |
| GKE COS `gpuStack=dra` | the bundle's `gcp-driver-installer` DaemonSet | `false` | the `gpuStack` profile |
| OKE `gpuStack=oci-managed` (default) | none — driver is in the node image; OKE's `NvidiaGpuPlugin` add-on advertises | `true` | the `gpuStack` profile |
| OKE `gpuStack=operator-managed` | the operator's driver pod | `false` | the `gpuStack` profile |
| Mistral `gpuStack=mistral-managed` (default) | none the labeler recognizes — the driver pods of Mistral's GPU Operator do not carry the app label it watches | `true` | the `gpuStack` profile |
| Mistral `gpuStack=operator-managed` | the operator's driver pod | `false` | the `gpuStack` profile |
| EKS (except os=amazonlinux) | the operator's driver pod | unset (chart default `false`) | — |
| EKS `os=amazonlinux` leaves (require the NVIDIA AL2023 AMI) | none — driver is in the AMI | `true` | the leaf overlay (these leaves have no profile) |
| Kind (nvkind) | none — driver is host-installed | `true` | the overlay (Kind has no profile) |
| k0s (H200) | none — driver is host-installed | `true` | the leaf overlay (k0s has no profile) |
| RKE2 (Vera Rubin NVL72) | none — driver is host-installed | `true` | the leaf overlays (RKE2 has no profile) |

The explicit `false` on the operator-managed variants is deliberate rather than redundant: it keeps the path profile-owned, so it cannot be flipped into an unsafe hybrid later. Do **not** assume a preinstalled driver where the GPU Operator installs one — skipping detection there would keep the label applied across an unloaded or unhealthy driver.

**NVSentinel presence on the profiled families.** The AKS `gpuStack` profile names nvsentinel, so its presence is profile-owned there: `--set nv-sentinel:enabled=false` and a `bundlers=` list that omits it are both rejected. That is intended — NVSentinel is a required component for AKS deployments.

The GKE-COS, OKE and Mistral `gpuStack` profiles reference nvsentinel as `optional` ([#2978](https://github.com/NVIDIA/aicr/issues/2978)). They own `labeler.assumeDriverInstalled` (and, on OKE, the janitor GPU-reset settings) but not presence, so `--set nv-sentinel:enabled=false` removes the component — for example when NVSentinel is deployed outside AICR. When the bundle does include NVSentinel, the owned values are locked as on AKS. An externally deployed NVSentinel must set `labeler.assumeDriverInstalled` to match the cluster's `gpuStack` value itself; AICR does not verify it. A recipe generated before this change still locks presence, so regenerate it with `aicr recipe` before bundling without NVSentinel. NVSentinel is also optional on platforms with no `gpuStack` profile, such as EKS.

AKS, GKE-COS, OKE and Mistral get the install-time profile lock; Kind, k0s, RKE2, and the EKS `os=amazonlinux` leaves set the value at overlay level, so a bundle-time or declared-dynamic change is still rejected by the gate below, but a manual post-generation edit to the rendered Helm values is not.

If you do need to set it yourself on an unlisted platform, it is an ordinary override:

```shell
aicr bundle -r recipe.yaml \
  --set nv-sentinel:labeler.assumeDriverInstalled=true \
  -o ./bundles
```

The value renders the labeler's `--assume-driver-installed` argument. That is the chart-level automation of the Manual Labeling Procedure documented in NVSentinel design 018. Upstream has settled the design question: it is the recommended, permanent mechanism for host-installed drivers — no automatic detection fallback will be added ([NVIDIA/NVSentinel#1583](https://github.com/NVIDIA/NVSentinel/issues/1583)).

**Do not label the nodes by hand.** `kubectl label node <node> nvsentinel.dgxc.nvidia.com/driver.installed=true` takes effect immediately — the DaemonSets roll out — and then silently reverts. With no driver pod to observe, the labeler computes an empty desired value and removes the label on its next reconcile. Because upstream design 018 documents manual labeling as the procedure for this case, an operator following it will see it work and later find the DaemonSets back at 0 desired.

**`aicr bundle` rejects a configuration that would reintroduce the gap.** A recipe that includes nvsentinel with no observable driver pod and without `labeler.assumeDriverInstalled` fails bundle generation with a blocking error (`CheckNVSentinelDriverLabelDetectable`). On the profiled families the value is also profile-owned, so a `--set` diverging from the selected `gpuStack` value is rejected before the gate even runs.

One exception, for completeness: the gate is silent if you disable *both* label consumers (`--set nv-sentinel:global.metadataCollector.enabled=false` **and** `--set nv-sentinel:global.syslogHealthMonitor.enabled=false`). Nothing then reads the label, so there is no gap to reintroduce. Disabling only one still requires the value, and no recipe disables either — both default to enabled, and the gate fails closed when it cannot prove otherwise. Everything above therefore applies to every shipped configuration.

**A second, distinct failure on AKS `azure-managed`: RuntimeClass mismatch.** The nvidia-metadata-collector DaemonSet (`metadata-collector` before v1.34.0) requests a RuntimeClass by name, and the GPU Operator's ClusterPolicy controller names that object after `operator.runtimeClass`. The AKS `azure-managed` profile retargets it to `nvidia-container-runtime`, so a metadata-collector left on its chart default `nvidia` finds no such RuntimeClass and the API server rejects every pod at admission (`pod rejected: RuntimeClass "nvidia" not found` — [#2176](https://github.com/NVIDIA/aicr/issues/2176)).

The two signatures differ: the label gap above shows **0 DESIRED** pods (never scheduled, no error, no event); the RuntimeClass mismatch shows **N desired / 0 CREATED** with a `FailedCreate` event on the DaemonSet and no pod object to describe.

The AKS `gpuStack` profile now owns these names — `gpu-operator.operator.runtimeClass`, `nvsentinel.metadata-collector.runtimeClassName`, and the GPU reset Job's `nvsentinel.janitor.config.controllers.gpuReset.resetJob.runtimeClassName` (inert until the [remediation step](#graded-remediation) enables janitor) — in the same profile value, so they agree by construction under either value and no override is needed:

| AKS profile value | `operator.runtimeClass` | `metadata-collector.runtimeClassName` | janitor `resetJob.runtimeClassName` |
|---|---|---|---|
| `azure-managed` (default) | `nvidia-container-runtime` | `nvidia-container-runtime` | `nvidia-container-runtime` |
| `operator-managed` | `nvidia` | `nvidia` | `nvidia` |

The OKE `gpuStack` profile owns the same three names. Oracle's GPU node images register no `nvidia` runtime handler; OKE's node bootstrap runs the image's container toolkit for every container through a CRI-O hook on the default `runc` runtime, so `oci-managed` points all three at `runc`:

| OKE profile value | `operator.runtimeClass` | `metadata-collector.runtimeClassName` | janitor `resetJob.runtimeClassName` |
|---|---|---|---|
| `oci-managed` (default) | `runc` | `runc` | `runc` |
| `operator-managed` | `nvidia` | `nvidia` | `nvidia` |

Every other platform leaves `operator.runtimeClass` at the shared chart default `nvidia`, so no side needs a value. The exception is RKE2: its GPU Operator runs CDI with the NRI plugin, which registers no RuntimeClass.

- **Generic RKE2 recipes** set `metadata-collector.nriPlugin.enabled: true`, so the collector requests the GPU Operator's management CDI device instead ([NVIDIA/NVSentinel#1949](https://github.com/NVIDIA/NVSentinel/pull/1949)). This works with a host-installed driver or the operator's driver container. It needs the nvsentinel namespace in the toolkit's `NRI_MANAGEMENT_CDI_DEVICE_NAMESPACES`, which the `rke2` root sets. The two settings are paired: a leaf that sets `cdi.nriPluginEnabled: false` must also set `metadata-collector.nriPlugin.enabled: false`. The allowlist entry lets any pod in the nvsentinel namespace request every GPU on the node, so a bundle that drops NVSentinel (`--set nv-sentinel:enabled=false`) should drop it too, with `--set-json 'gpuoperator:toolkit.env=[]'`. `aicr bundle` warns when the allowlist names a namespace that no component in the bundle deploys into; a subset bundle (the REST `bundlers=` parameter or the SDK's `config.WithBundlers`) stays silent, since the component may be deployed outside it.
- **The Vera Rubin NVL72 overlays** keep their earlier wiring: `nriPlugin` off, `metadata-collector.runtimeClassName` cleared, the host's NVML library mounted directly, and the toolkit allowlist cleared (`toolkit.env: []`), since nothing there needs the management device ([NVIDIA/NVSentinel#1717](https://github.com/NVIDIA/NVSentinel/issues/1717)).

`CheckNVSentinelRuntimeClassCoherence` still compares `operator.runtimeClass` with metadata-collector's name as defense in depth, treating either side unset as `nvidia`.

An AKS bundle therefore needs no NVSentinel overrides at all — only the keyed toleration AKS requires independently of NVSentinel (bundling an AKS accelerator recipe without one is itself a blocking error, `CheckWildcardAcceleratedToleration`):

```shell
aicr bundle -r recipe.yaml \
  --accelerated-node-toleration nvidia.com/gpu:NoSchedule \
  -o ./bundles
```

See [AKS GPU Setup](../integrator/aks-gpu-setup.md#default-use-the-aks-azure-managed-profile) for the per-profile guidance.

## Enabling Snapshot with Dynamo

**snapshot** ([ai-dynamo/snapshot](https://github.com/ai-dynamo/snapshot)) is GPU checkpoint/restore: an operator and a privileged node agent that checkpoint an initialized inference replica and restore it in seconds instead of starting it from scratch. It is unrelated to the `aicr snapshot` command, which captures cluster state.

Dynamo's platform chart lists Snapshot as an optional dependency, off by default. AICR installs it as its own component, and no stock recipe selects it ([ADR-024](https://github.com/NVIDIA/aicr/blob/main/docs/design/024-lws-optional-component.md) draws the same boundary for `lws`).

**Opt in via the `dynamo-snapshot` mixin** on your own overlay that inherits a Dynamo leaf:

```yaml
# <dir>/overlays/h100-eks-ubuntu-inference-dynamo-snapshot.yaml
kind: RecipeMetadata
apiVersion: aicr.run/v1beta1
metadata:
  name: h100-eks-ubuntu-inference-dynamo-snapshot
spec:
  base: h100-eks-ubuntu-inference-dynamo
  criteria:
    service: eks
    accelerator: h100
    os: ubuntu
    intent: inference
    platform: dynamo
  mixins:
    - dynamo-snapshot
```

The mixin needs a recipe that already includes `dynamo-platform`; on any other recipe, resolution fails. The overlay must be in the resolved catalog (see [Audit Logging and Tracing](#audit-logging-and-tracing)): place it at `<dir>/overlays/`, add `<dir>/registry.yaml` with the [minimal stub](../integrator/data-extension.md#registryyaml-is-required) (`apiVersion: aicr.run/v1beta1`, `kind: ComponentRegistry`, `components: []`), and load it with `--data <dir>`. Passing the overlay file to `aicr bundle -r` or `aicr validate -r` never reads `spec.mixins`.

```shell
aicr recipe --service eks --accelerator h100 --os ubuntu --intent inference --platform dynamo \
  --data ./my-data -o recipe.yaml
```

The mixin adds `snapshot` after `gpu-operator` and ahead of `dynamo-platform`, and sets `dynamo-operator.checkpoint.enabled: true`. The version is the registry default, which is the one the pinned `dynamo-platform` declares (`0.2.0` for Dynamo 1.6.2). Snapshot 0.3.0 breaks Dynamo 1.6.2's restore, so bump the two together.

A mixin cannot add validation checks, so to check the cluster against Snapshot's prerequisites, add `snapshot-requirements` to the overlay's `spec.validation.deployment.checks`, where it joins the checks the leaf already runs; see [Checking a cluster for Snapshot](validation.md#checking-a-cluster-for-snapshot). To also check that a checkpoint restores through Dynamo, add `dynamo-snapshot-restore` to the overlay's `spec.validation.conformance.checks`; see [`dynamo-snapshot-restore` fails](validation.md#dynamo-snapshot-restore-fails).

**Storage.** The chart creates a ReadWriteMany claim for checkpoints, sized by `storage.pvc.size` (default `1Ti`), and AICR ships no shared storage. On a block-only default class, such as stock EKS, that claim cannot bind, so pass a class or an existing claim in the `snapshot` namespace. When you pass neither, `aicr bundle` warns but does not fail. It does not warn when `--dynamic` defers `storage.pvc.storageClass`, or a path above it, to install time; deferring only `storage.pvc.create` still warns, since the claim it can create has no class. An existing claim must itself be ReadWriteMany, because a restore can land on another node:

```shell
aicr bundle -r recipe.yaml --data ./my-data --shared-storage-class my-rwx-class -o ./bundles

aicr bundle -r recipe.yaml --data ./my-data \
  --set snapshot:storage.pvc.create=false \
  --set snapshot:storage.pvc.name=my-checkpoint-claim \
  -o ./bundles
```

Only the Snapshot agent and operator may write to the checkpoint store. The agent restores those checkpoints into workloads, so anyone who can write to a shared NFS or EFS export controls what restored replicas run. Upstream requires the store to prevent unauthorized modification through filesystem permissions or the storage server's access controls ([storage.md](https://github.com/ai-dynamo/snapshot/blob/v0.2.0/docs/operations/storage.md)). Limit read access to the agent and operator as well: each checkpoint holds the captured worker's CPU and GPU memory, including model weights and any credentials it held in memory, such as Hugging Face or NGC tokens.

The chart's claim carries `helm.sh/resource-policy: keep`, so uninstalling Snapshot leaves the claim and its checkpoints behind. Keep read and write access limited until you delete it by hand.

**GPU stacks.** The agent runs under the RuntimeClass the GPU Operator creates as `nvidia`. These Dynamo leaves do not provide it by default and are not supported: `h100-aks-ubuntu-inference-dynamo` (the azure-managed GPU stack names it `nvidia-container-runtime`), `gb200-oke-ubuntu-inference-dynamo` (the oci-managed stack runs `runc` on CRI-O), and `vera-rubin-nvl72-rke2-ubuntu-inference-dynamo` and `b300-mk8s-ubuntu-inference-dynamo` (the GPU Operator runs in NRI mode, which creates no RuntimeClass).

**Sizing.** The agent's defaults suit large GPU nodes, and the PageBroker reserves a transfer ring of host memory (4 GiB per visible GPU by default) that a lower `pageBroker.resources` does not shrink. Size it with `pageBroker.transferBufferCount` and `pageBroker.transferChunkBytes`, and override `pageBroker.resources`, `daemonset.resources` and `pageBroker.staging.sizeLimit` to match.

**RKE2.** The `rke2` recipe and every recipe built on it except `rke2-sles`, including the `vera-rubin-nvl72-rke2-*` leaves, run the GPU Operator in NRI mode, which creates no `nvidia` RuntimeClass, so Snapshot is not supported on them. `rke2-sles` turns NRI off and keeps the `nvidia` RuntimeClass. There, and on any RKE2 cluster whose GPU Operator creates that RuntimeClass, also set `snapshot:runtime.socketPath=/run/k3s/containerd/containerd.sock` and `snapshot:runtime.storageDir=/var/lib/rancher/rke2/agent/containerd`.

**Privileged agent.** The `snapshot-agent` DaemonSet runs privileged with `hostPID`, `hostIPC` and `hostNetwork`, so the `snapshot` namespace must allow privileged pods. Where Pod Security Standards are enforced, label it `pod-security.kubernetes.io/enforce=privileged` before the install. The agent also tolerates every taint: the chart puts `operator: Exists` ahead of `daemonset.tolerations` ([daemonset.yaml](https://github.com/ai-dynamo/snapshot/blob/v0.2.0/charts/snapshot/templates/daemonset.yaml#L58-L63)), so `--accelerated-node-toleration` adds nothing, and a taint, such as a quarantine taint or a dedicated pool's, does not keep it off a node. Only its node selector decides where it runs: the chart's `nvidia.com/gpu.present: "true"` merged with any `--accelerated-node-selector`.

**Cluster-wide grants.** The chart binds the agent's and the operator's ClusterRoles with ClusterRoleBindings, so these grants hold in every namespace ([role.yaml](https://github.com/ai-dynamo/snapshot/blob/v0.2.0/charts/snapshot/templates/role.yaml), [rolebinding.yaml](https://github.com/ai-dynamo/snapshot/blob/v0.2.0/charts/snapshot/templates/rolebinding.yaml), [operator-rbac.yaml](https://github.com/ai-dynamo/snapshot/blob/v0.2.0/charts/snapshot/templates/operator-rbac.yaml)):

- The agent can get, list, watch, patch and update pods, patch `pods/status`, get, patch and update Jobs, get, create, update and delete Leases, and create and patch Events. It also reads DRA ResourceClaims and ResourceSlices, PodSnapshots and PodSnapshotContents, and updates PodSnapshotContent status. It runs on every GPU node, so a compromised GPU node can, unless admission control prevents it, replace a running pod's container image, since a pod update may change it ([Kubernetes pod update rules](https://github.com/kubernetes/kubernetes/blob/v1.34.0/pkg/apis/core/validation/validation.go#L5634-L5642)), and so run its own code with that pod's service account and mounts in any namespace. It can also modify Jobs anywhere in the cluster and rewrite or delete any Lease, including leader-election locks and node heartbeats.
- The operator can create, get, list, watch and delete Jobs, read pods, create and patch Events, and manage Snapshot's own resources. While `crdUpgrade.enabled` is on, the default, it can also create, list and watch CustomResourceDefinitions of any name, and get and patch Snapshot's three. Unless admission control prevents it, a Job's pods can run any image as any ServiceAccount in the Job's namespace and mount that namespace's Secrets ([RBAC good practices](https://kubernetes.io/docs/concepts/security/rbac-good-practices/#workload-creation)), so the operator's identity reaches every namespace at least as far as the agent's. Protect the operator's service account token and the node it runs on as you protect the agent's.

**Requirements** (Snapshot's [README](https://github.com/ai-dynamo/snapshot/blob/v0.2.0/README.md) at v0.2.0): Linux kernel 5.13 or newer, containerd or CRI-O, GPU Operator 26.3 or newer with CUDA driver 580 or newer and MIG disabled, and a ReadWriteMany storage class. The chart defaults to containerd; on CRI-O, set `snapshot:runtime.type=crio`.

**Maturity and limitations** (as of v0.2.0). Upstream says Snapshot's APIs may still change, so it is not yet recommended for production-critical workloads. It supports single-node workloads only, on x86_64 or arm64 Linux nodes, not vGPU, and a restore needs a node with matching GPU hardware and driver versions. A workload with a tool that intercepts `libcuda.so` calls, such as Datadog GPU monitoring, may fail or hang after a restore, so turn that interception off for workloads you checkpoint ([Limitations](https://github.com/ai-dynamo/snapshot/blob/v0.2.0/docs/limitations.md)). In a Dynamo deployment, that means workers that run on one node.

**Restore failures.** On some nodes a restore fails inside CRIU unless `config.criu.mntnsCompatMode` is `true` ([ai-dynamo/snapshot#144](https://github.com/ai-dynamo/snapshot/issues/144)). Set it before the checkpoint is taken: checkpoints taken earlier keep failing.

**Upgrades.** `snapshot` does not set `ownsCRDs`: the chart's crd-installer applies its three CRDs on every rollout (`crdUpgrade.enabled`, default `true`), so keep that on.

## Enabling NVCRE

**nvcre** is on three shipped overlays, `gb300-eks-ubuntu-training-kubeflow`, `h100-eks-ubuntu-training-kubeflow` and `h100-aks-ubuntu-training-kubeflow`. The GB300 leaf carries the `componentRefs` in the 2.2.1 fragment below; the two H100 leaves keep `platform-kubeflow` and carry only the `nvcre` ref. On any other overlay, enabling it means writing them yourself. Three requirements are easy to miss, and each one produces a different failure.

`dependencyRefs` only *orders* components that are already in `componentRefs`: it does not add one. Naming a component that is not present fails resolution outright with `component "nvcre" references unknown dependency "kubeflow-trainer"`. NVCRE drives its benchmarks through Kubeflow Trainer (`TrainJob` / `TrainingRuntime`) and the chart does not install Trainer, so Trainer has to come from somewhere else.

NVCRE v0.16.0 documents Kubeflow Trainer **v2.2.1** only: it pins `kubeflowTrainerVersion = "v2.2.1"`, and its `setup status` reports any other Trainer version as unsupported. That leaves two routes, each with a cost:

- **Registry Trainer `2.4.0`, through `platform-kubeflow`.** Keep the mixin and add only the `nvcre` ref, as `h100-eks-ubuntu-training-kubeflow` and `h100-aks-ubuntu-training-kubeflow` do. `setup status` reports this Trainer as unsupported. Both CRE performance checks passed with Trainer `2.4.0` on AKS H100 with CRE v0.12.0 and on [EKS H100 with CRE v0.16.0](https://github.com/NVIDIA/aicr/actions/runs/49556445714).
- **Trainer `2.2.1`, declared by the overlay.** Leave `platform-kubeflow` out and declare its `kubeflow-trainer` ref yourself with `version: 2.2.1`, as in the fragment below and as `gb300-eks-ubuntu-training-kubeflow` does. A Trainer held at 2.2.1 keeps the Argo CD reconcile loop on its webhook certificate Secrets ([#3425](https://github.com/NVIDIA/aicr/issues/3425)); [#3949](https://github.com/NVIDIA/aicr/issues/3949) tracks moving to the registry default once NVCRE supports it.

Either route resolves; pick the 2.4.0 route if you deploy with Argo CD.

When upgrading to v0.16.0, follow the CRD steps from `aicr upgrade-check` or the
bundle's `UPGRADING.md`. A healthy controller does not mean the CRDs were updated.
Remeasure training goodput before comparing v0.16.0 with v0.12.0: upstream fixed
how multi-worker log intervals contribute to the ratio.

Component values are also never auto-discovered from the component name: a ref with no `valuesFile` and no inline overrides resolves to an empty map. Omit it and the chart defaults apply, which means a `ServiceMonitor` you did not ask for (requiring prometheus-operator CRDs) and a release-prefixed Deployment name such as `aicr-stack-nvcre-manager`, which the shipped health check cannot match.

For the 2.2.1 route, add this to an overlay that already inherits a stock AICR base:

```yaml
spec:
  componentRefs:
    - name: nvcre
      type: Helm
      valuesFile: components/nvcre/values.yaml
      dependencyRefs:
        - kubeflow-trainer
    - name: kubeflow-trainer     # platform-kubeflow's ref, held at 2.2.1
      type: Helm
      version: 2.2.1
      valuesFile: components/kubeflow-trainer/values.yaml
      manifestFiles:
        - components/kubeflow-trainer/manifests/torch-distributed-cluster-training-runtime.yaml
      dependencyRefs:
        - cert-manager
        - prometheus-operator-crds
        - gpu-operator
```

For the 2.4.0 route, keep `platform-kubeflow` and add only the `nvcre` ref, without the `kubeflow-trainer` ref above:

```yaml
spec:
  mixins:
    - platform-kubeflow
  componentRefs:
    - name: nvcre
      type: Helm
      valuesFile: components/nvcre/values.yaml
      dependencyRefs:
        - kubeflow-trainer
```

On the 2.2.1 route, leave `platform-kubeflow` out of the overlay's `mixins` and out of its whole `base:` chain. Its `kubeflow-trainer` ref sets `type` and `valuesFile`, which a mixin may not set on a component the overlay already declares, and overlay chains merge before mixins, so the two collide rather than override. Mixins from every overlay in the chain are merged, so basing the overlay on a leaf whose chain includes `platform-kubeflow` fails resolution the same way; base it on the matching training leaf without `platform-kubeflow`, as `gb300-eks-ubuntu-training-kubeflow` does with `gb300-eks-ubuntu-training`.

An overlay written from an earlier version of this fragment, with `mixins: [platform-kubeflow]` and no `kubeflow-trainer` ref of its own, now resolves Trainer to the registry's `2.4.0`, which is the 2.4.0 route above. To stay on 2.2.1, switch it to the 2.2.1 fragment above before regenerating; see [`kubeflow-trainer`: `2.2.x` to `2.4.0`](#kubeflow-trainer-22x-to-240).

Prerequisites: NVIDIA GPU Operator and cert-manager, both inherited from `base.yaml` by every stock recipe, plus Kubeflow Trainer, which is not; see the fragment above.

### Cluster-scoped objects and release ownership

The chart creates cluster-scoped objects with fixed names: four `LogProfile` resources (`megatron-bridge`, `megatron-training`, `nccl-bandwidth`, `nccl-loopback`), 25 `ClusterRole`s, and three `ClusterRoleBinding`s (v0.8.2, rendered and installed on EKS; v0.7.0 had 24 and two, and the third binding is `nvcre-run-rolebinding`). The chart hard-codes all of these names: `fullnameOverride` renames the manager's Deployment, ServiceAccount, and Service (rendering with `fullnameOverride=other` gave `other-manager`) and leaves every `ClusterRole`, `ClusterRoleBinding`, and `LogProfile` name unchanged. Every one carries Helm ownership annotations for the release `nvcre` and none carries `helm.sh/resource-policy`. Because of that, a Helm release owns them for its whole lifetime:

- **Upgrade** kept them in place in the one case tested. On v0.7.0, a revision 1 to revision 2 upgrade left the same four `LogProfile`s, 26 RBAC objects, and seven CRDs; a fresh v0.8.2 install creates the same four `LogProfile`s, 28 RBAC objects, and seven CRDs.
- **A second release** with the shipped values cannot coexist, even in another namespace. A server-side dry run of a second install (`helm install --dry-run=server`) failed, with Helm reporting that the first cluster-scoped object it reaches (`ClusterRole nvcre-bandwidthmeasurement-admin-role`) already belongs to release `nvcre`; a real second install was not run. Setting a different `fullnameOverride` does not avoid this, because it does not rename the RBAC objects: rendering the v0.8.2 chart with `fullnameOverride=other` produced the same 25 `ClusterRole` and three `ClusterRoleBinding` names, and the `LogProfile` names carry no release prefix either. That was checked by rendering, not by a second install.
- **Uninstall** deletes the `LogProfile`s and all RBAC objects, and leaves the seven CRDs behind, as Helm does for anything in a chart's `crds/` directory. The `nccl-bandwidth` `LogProfile` holds CRE's bandwidth parse rules (`bandwidthResult`), so a cluster that has uninstalled the release has the CRDs but no profile.
- **Editing a shipped `LogProfile`** changes what the next upgrade does, and the answer depends on the Helm client and on which field was edited. The `LogProfile` schema defines nine named patterns (`applicationStart`, `bandwidthResult`, `checkpointDone`, `checkpointLoaded`, `checkpointRestore`, `checkpointSave`, `networkTransport`, `trainingStep`, `warmupStep`) plus `containerName`, `logInterval`, `timestamp`, `warmupSteps`, and `workerStrategy`. On `nccl-bandwidth` the chart sets only two patterns, `bandwidthResult` and, since v0.7.0, `networkTransport`. AICR's CRE check asserts the transport from the `Using network <plugin>` line in the launcher log, and depends on `networkTransport` only for its fallback. When that line is missing from the log, or the log cannot be read, the check uses the `status.transport` CRE recorded from the same banner through this pattern. A recorded `Socket` fails the check, and nothing recorded fails it too, so a profile without `networkTransport` disables the fallback and an edited capture changes what it compares with `Socket`. The fallback helps only when kubelet rotation of a long launcher log drops the banner but keeps the results table; when the table is rotated out as well, CRE completes the measurement `NoDataCollected` and the check fails before it reaches the transport assertion.
  - **Helm 3** (3.17.1): an edit to `spec.patterns.bandwidthResult.example` survived a v0.6.0 to v0.7.0 upgrade, and the new pattern was still added.
  - **Helm 4** (4.3.0, server-side apply) without `--force-conflicts`: the same upgrade failed with `UPGRADE FAILED: conflict occurred while applying object /nccl-bandwidth` naming the editing field manager, and the profile was left without `networkTransport`.
  - **Helm 4 with `--force-conflicts`**: the upgrade succeeded, added `networkTransport`, and reverted the edit to the chart's value. The generated `install.sh` passes `--force-conflicts` whenever the client is Helm 4, so an upgrade through an AICR Helm bundle takes this path: it succeeds and silently overwrites an edit to any field the chart sets.
  - **Fields the chart does not set** are not touched. On v0.8.2 with Helm 4.3.1, a `trainingStep` pattern added to `nccl-bandwidth` survived `helm upgrade --force-conflicts`, while an edit to `bandwidthResult.example` made at the same time was reverted. A pattern name outside the schema is rejected at edit time with `unknown field`.
- **Reinstall** after an uninstall works through the bundle's `apply-crds.sh`, which detects the remaining CRDs ("no release but CRDs remain") and updates them before the install. The `LogProfile`s and RBAC objects come back identical to their pre-uninstall state.

The ownership, upgrade, second-release, uninstall, and reinstall observations were made on EKS (Kubernetes v1.35) with the Helm deployer and Helm 4.3.0, on chart v0.7.0. The v0.8.2 object counts above come from a fresh v0.8.2 install on EKS. The `helmfile` CRD behavior was checked separately on a Kind cluster (Kubernetes v1.36, helmfile 1.7.2, Helm 3.17.1). Upgrading the release from v0.6.0 to v0.7.0 with `helmfile sync` succeeded and left the v0.6.0 CRDs in place, so `certifications.nvcre.nvidia.com` still lacked `startupStallTimeoutSeconds`. Running the [CRD-apply command](#upgrading-components-that-own-crds) with `CHART=oci://ghcr.io/nvidia/cluster-readiness-engine`, `VERSION=v0.7.0`, and `MANAGER=helm` added the field, and the controller stayed Running throughout. The `LogProfile` edit tests ran on Kind with the chart installed directly by Helm, not through a generated bundle (v0.6.0 to v0.7.0 on Helm 3 and Helm 4, and v0.8.2 on Helm 4.3.1), and an upgrade across Helm clients (installed with Helm 3, upgraded with Helm 4) was not tried. Not exercised: the `terraform`, `argocd`, `argocd-helm`, `flux`, and `fleet` deployers, and an uninstall while a `Certification` is still running.

## Enabling LWS

**lws** is on two shipped overlays, the [Run:ai](#runai-cluster) inference recipes `h100-eks-ubuntu-inference-runai` and `h100-gke-cos-inference-runai` ([ADR-024](https://github.com/NVIDIA/aicr/blob/main/docs/design/024-lws-optional-component.md)). On any other recipe, enabling it means adding the `componentRef` yourself, in an overlay that inherits a stock AICR base:

```yaml
spec:
  componentRefs:
    - name: lws
      type: Helm
      valuesFile: components/lws/values.yaml
```

Keep the `valuesFile`. Component values are never discovered from the component name, so a ref without it installs the chart defaults. Those do not tolerate tainted system nodes, and they name the chart's objects after the Helm release, which is not `lws` on every deployer: `flux` installs it as `lws-system-lws`, and Argo CD with a name prefix as `<prefix>lws`. The values file sets `fullnameOverride: lws`, so the controller Deployment is `lws-controller-manager` whichever deployer installs it.

The component has no dependencies. The controller manages its own webhook certificate, so it does not need cert-manager. Its chart options stay at upstream defaults, which affects three things:

- **Metrics.** There is no `ServiceMonitor`. Setting `--set lws:enablePrometheus=true` renders one, so install `prometheus-operator-crds` first and add it to `dependencyRefs`.
- **Gang scheduling.** The chart's `gangSchedulingManagement` is unset. That option makes LWS create a scheduler's pod groups itself, and at this pin its only provider is Volcano. KAI Scheduler does not need it: for a `LeaderWorkerSet` created directly, or by Run:ai for a distributed inference workload, whose pods name KAI in `schedulerName`, KAI groups each leader with its workers itself and schedules the group together. A `LeaderWorkerSet` that the NIM operator creates for a multi-node `NIMService` is an exception: under Run:ai 3.0.26 its pods shared one pod group owned by the `NIMService` with `minMember` 1, so they are not placed all-or-nothing (ADR-024, adoption amendment). The `kai-scheduler` component has that grouping at its pinned version, the same KAI 0.18 release Run:ai's cluster chart bundles. A manual run on a GKE cluster at KAI v0.16.9 showed one pod group per leader and its workers, and a group whose workers did not fit kept its leader Pending. That run has not been repeated at the current pin. The standing check ADR-024 asks of an adopting recipe is the Run:ai inference step of the UAT runner, which creates a `LeaderWorkerSet` in a Run:ai Project and asserts one pod group for the whole group; see [Run:ai cluster](#runai-cluster) for what runs it today.
- **Queueing.** Kueue does not queue `LeaderWorkerSet` workloads: the `kueue` component's pinned `integrations.frameworks` leaves `leaderworkerset` out.

**Privileges.** The chart binds its `lws-manager-role` ClusterRole to the `lws-controller-manager` ServiceAccount cluster-wide. Among its grants are get, list, watch and update on Secrets in every namespace, update on every mutating and validating webhook configuration, delete, patch and update on any pod, and patch and update on Nodes. That reaches every Secret in the cluster, Run:ai's included, so treat `lws-system` and that ServiceAccount as highly privileged.

The release must stay in `lws-system`. The chart does not enforce that, because its templates follow the release namespace, so AICR does: recipe resolution rejects an `lws` `componentRef` that sets any other namespace. Three things expect `lws-system`:

- The `LeaderWorkerSet` CRD hard-codes `lws-system` as the namespace of its conversion webhook Service. At this pin the CRD serves and stores only `v1`, so the API server has nothing to convert and never calls that webhook. A release in another namespace would break conversion as soon as a later chart serves a second version.
- Run:ai looks for the `lws-controller-manager` Deployment there, by that exact name.
- This component's health check asserts the Deployment and its pods there.

**Upgrades.** `lws` is not `ownsCRDs`, because the `LeaderWorkerSet` CRD uses webhook conversion. On every deployer except `argocd` and `argocd-helm`, a chart bump leaves the CRDs at their first-install schema. Before upgrading on those deployers, apply the new chart's CRDs with the [CRD-apply command](#upgrading-components-that-own-crds), with `CHART="oci://registry.k8s.io/lws/charts/lws"`. The CRD set also grows across releases: 0.10.0 already ships the two `DisaggregatedSet` CRDs beside `LeaderWorkerSet`.

**Taking over a release installed at 0.7.0 or earlier.** That step is enough only for a release first installed at 0.8.0 or later. An older release is a real case: Run:ai supports LWS 0.7.0 to 0.10.0, and upstream's own instructions install the release as `lws` in `lws-system`. What the first AICR deploy does to that release depends on the deployer:

- `helm`, `helmfile` and `fleet` use that same release name and namespace, so their first deploy upgrades the release in place.
- `terraform` also names the release `lws`, but its `helm_release` creates the release rather than adopting one. Once you import the existing release into Terraform state, the next apply upgrades it in place, as the three deployers above do.
- `flux`, `argocd` and `argocd-helm` do not take it over. Flux names its release `lws-system-lws`: a second release, whose objects have the same names as the ones the `lws` release owns, so Helm refuses to install it. Argo CD runs no Helm upgrade: it renders the chart and applies the objects itself, and leaves the existing release where it is. With those deployers, either leave `lws` out of the overlay and keep managing that release yourself, or move the release as described at the end of this section.

Chart versions up to 0.7.0 render the `LeaderWorkerSet` CRD from `templates/`, which makes it part of the Helm release. From 0.8.0 the CRD ships under `crds/` and is not. The first `helm upgrade` across that boundary therefore sees the CRD as removed from the release and deletes it, and Kubernetes deletes every `LeaderWorkerSet` in the cluster with it. Applying the new CRDs beforehand does not prevent this. `helm uninstall` of such a release deletes the CRD too, because the CRD is one of the release's objects.

Before the first deploy that upgrades such a release in place (`helm`, `helmfile`, `fleet`, or `terraform` after an import), run upstream's one-time step, which tells Helm to keep the CRD when it leaves the release:

```shell
kubectl annotate crd leaderworkersets.leaderworkerset.x-k8s.io \
  helm.sh/resource-policy=keep --overwrite
```

Then apply the new chart's CRDs as above and deploy. Later upgrades do not need the annotation again. Upstream describes the same step under [Upgrading from v0.7.0 or earlier](https://github.com/kubernetes-sigs/lws/blob/main/site/content/en/docs/installation/_index.md#upgrading-from-v070-or-earlier).

The annotation does not protect an uninstall. `helm uninstall` reads the keep policy from the manifest stored in the release, not from the object in the cluster, so uninstalling a release that is still at 0.7.0 or earlier deletes the CRD and every `LeaderWorkerSet` whether or not the annotation is set. To move such a release to `flux` or Argo CD, upgrade it in place first, which takes the CRD out of the release, and uninstall it only then. After the annotation and the CRD apply above:

```shell
VERSION="0.10.0"   # the chart version this component pins
helm upgrade lws oci://registry.k8s.io/lws/charts/lws --version "${VERSION}" --namespace lws-system
helm uninstall lws --namespace lws-system
```

The CRDs, the `LeaderWorkerSet` objects and their pods stay, with no controller until the new release is up. Then deploy `lws` with `flux` or Argo CD.

A release first installed at 0.8.0 or later needs neither the annotation nor the in-place upgrade, but it still needs the CRD apply. Its CRDs ship under `crds/`, so the uninstall leaves them at their old schema, and a new `flux` release does not replace a CRD that already exists. Apply the new chart's CRDs as above, then uninstall.

## NIM Workload Credentials

AICR installs the **k8s-nim-operator** only. It does not create a `NIMService` and does not create credentials — deploying a workload is an operator step, and there are two ways to supply the model.

Whichever path you take, `spec.authSecret` is required by the `NIMService` schema and must name an existing secret in the workload's namespace. `spec.image.pullSecrets` is optional; the image block requires only `repository` and `tag`.

### NGC path

Model artifacts come from NGC, so the secret must carry a valid `NGC_API_KEY`:

```bash
kubectl create secret generic ngc-api-secret \
  --from-literal=NGC_API_KEY="$NGC_API_KEY" -n nim-workload
```

Add a `docker-registry` secret and reference it from `image.pullSecrets` when the image lives in a private or authenticated registry path. See `demos/workloads/inference/nimservice-llama-3-2-1b.yaml` for a complete example.

### Credential-free path (Hugging Face)

Setting `NIM_MODEL_NAME` to an `hf://` URI puts the operator on its Hugging Face path, where it marks `NGC_API_KEY` optional and injects `HF_TOKEN` from the same `authSecret`. With an ungated Hugging Face model and a NIM image that pulls anonymously, no NGC credential is needed anywhere:

```bash
kubectl create secret generic hf-secret --from-literal=HF_TOKEN="" -n nim-workload
```

```yaml
spec:
  authSecret: hf-secret                                  # holds only HF_TOKEN
  image:
    repository: nvcr.io/nim/meta/llama-3.1-8b-instruct   # pulls anonymously; no pullSecrets
    tag: "2.0.10"                                        # pin a version; avoid the mutable latest
  env:
    - name: NIM_MODEL_NAME
      value: hf://Qwen/Qwen3-0.6B                        # ungated model
    - name: NIM_SERVED_MODEL_NAME
      value: Qwen/Qwen3-0.6B                             # the OpenAI-API `model` id
```

The `HF_TOKEN` key must exist in the secret — that reference is not optional — but an empty value is sufficient for an ungated model. A gated Hugging Face repository needs a real token here.

Model-specific NIM repositories (for example `nim/meta/llama-3.1-8b-instruct`) serve anonymous registry tokens; the generic Multi-LLM image `nim/nvidia/llm-nim` does not and requires a pull secret.

Note that pairing a model-specific image with an unrelated `hf://` model is off-label: the container runs its own profile against the downloaded weights. It works, but `nim/nvidia/llm-nim` is the image intended for arbitrary Hugging Face models — and because that repository is gated, choosing it trades the credential-free property for a supported pairing. Pin an image tag rather than `latest` so the pairing you validated is the one you ship.

See `demos/workloads/inference/nimservice-hf-nocred.yaml` for a complete example.

## EBS CSI Driver Credentials

The `aws-ebs-csi-driver` controller calls the Amazon EBS API to create, attach, and delete volumes. AICR installs the driver but does not give it AWS credentials: the stock values leave `ebs-csi-controller-sa` in `kube-system` without an IAM role annotation. The cluster must supply EBS permissions through one of these paths:

- **EKS Pod Identity.** Create a Pod Identity association for `kube-system/ebs-csi-controller-sa`. The association lives in EKS, outside the Helm release, so it needs no bundle override. It delivers credentials only through the [EKS Pod Identity Agent](https://docs.aws.amazon.com/eks/latest/userguide/pod-id-agent-setup.html), which AICR does not install, so install or verify the agent first.
- **IAM roles for service accounts (IRSA).** Annotate the controller ServiceAccount with the role ARN at bundle time. The annotation key contains dots, so pass it as a JSON object:

  ```shell
  aicr bundle -r recipe.yaml \
    --set-json awsebscsidriver:controller.serviceAccount.annotations='{"eks.amazonaws.com/role-arn":"arn:aws:iam::<account>:role/<ebs-csi-role>"}'
  ```

- **Node instance role.** Attach the permissions to the node IAM role. The controller must then reach the instance metadata service for credentials, and because it does not use host networking, IMDSv2 needs a hop limit of at least 2. Upstream does not recommend this path for production, because every pod that can reach IMDS inherits the permissions.

The default EKS node role does not include EBS permissions, so a cluster with none of these paths installs the driver cleanly and then cannot provision any volume. For the required permissions, use the upstream [driver permissions guide](https://github.com/kubernetes-sigs/aws-ebs-csi-driver/blob/v1.59.0/docs/install.md#set-up-driver-permissions) and the AWS [Amazon EBS CSI driver](https://docs.aws.amazon.com/eks/latest/userguide/ebs-csi.html) page rather than a policy name copied from here; AWS maintains more than one managed policy for the driver.

The `aws-ebs-csi-driver` health check verifies only that the controller Deployment has an available replica and that no driver pod is in an unhealthy state such as `Pending` or `CrashLoopBackOff`. It does not exercise the EBS API, so it passes on a cluster with no credential path.

### Troubleshooting provisioning failures

The stock EKS recipe's telemetry creates no PVC: Prometheus stores to an `emptyDir` and NKTP keeps its queues in memory. A missing credential path therefore surfaces at the first claim bound to `ebs-csi-default-sc`, from an opt-in component such as `nvsentinel-mongodb` or from a workload: the claim stays `Pending` and its pod never becomes ready.

A `Pending` PVC alone does not identify the cause. Confirm it from the driver's own diagnostics:

```shell
NAMESPACE="monitoring"  # replace with the namespace of the Pending claim
NAME="my-claim"         # replace with the Pending claim's name

# Provisioning events on the stuck claim
kubectl describe pvc "${NAME}" -n "${NAMESPACE}"

# The sidecar that issues CreateVolume, and the driver that calls the EBS API.
# The controller runs two replicas and only the leader provisions, so read both pods.
kubectl logs -n kube-system deploy/ebs-csi-controller -c csi-provisioner --all-pods=true --prefix --tail=100
kubectl logs -n kube-system deploy/ebs-csi-controller -c ebs-plugin --all-pods=true --prefix --tail=100
```

Credential errors in the `ebs-plugin` log — no credential provider found, an unauthorized operation, or a failed role assumption — confirm a missing or insufficient credential path. Fix the path using one of the options above, then let the provisioner retry; the PVC binds once `CreateVolume` succeeds.

## Enabling Knative Serving

**knative-operator** and **knative-serving** are on two shipped overlays, the [Run:ai](#runai-cluster) inference recipes `h100-eks-ubuntu-inference-runai` and `h100-gke-cos-inference-runai`. On any other recipe, enabling Knative means adding both `componentRef`s yourself, in an overlay that inherits a stock AICR base:

```yaml
spec:
  constraints:
    - name: K8s.server.version
      value: ">= 1.34.0"
  componentRefs:
    - name: knative-operator
      type: Helm
      valuesFile: components/knative-operator/values.yaml
    - name: knative-serving
      type: Helm
      valuesFile: components/knative-serving/values.yaml
      dependencyRefs:
        - knative-operator
```

Keep both `valuesFile`s. Component values are never discovered from the component name. Without its values file, `knative-serving` renders a `KnativeServing` resource with no version and no configuration. Keep the `dependencyRefs` too: the resource's CRD comes from the operator chart, and the dependency is what makes every deployer install the operator first.

Keep the `constraints` entry as well. Serving 1.23 checks the cluster version when it starts and exits on Kubernetes older than 1.34, while the stock H100 inference bases admit 1.33. The entry replaces the inherited floor, so the recipe no longer validates against a cluster Serving cannot run on.

The values file configures Serving the way Run:ai's own installer does:

- **Version.** Serving 1.23.0, the newest release the pinned operator (v1.23.1) carries. `TestKnativeServingVersionMatchesOperator` fails if the operator pin and this version drift apart, so bump them together.
- **Features.** The two flags Run:ai requires before it reports Knative available, `kubernetes.podspec-schedulername` and `kubernetes.podspec-affinity`, plus the seven pod-spec features its installer also enables. One more, [`kubernetes.podspec-nodeselector`](https://knative.dev/docs/serving/configuration/feature-flags/#kubernetes-node-selector), comes from Run:ai's install guide and not its installer: it lets a Knative `Service` set a `nodeSelector`, and while it is off the Run:ai control plane refuses a standard inference workload that sets a node type.
- **Autoscaling.** Scale to zero is on for Knative's default autoscaler (KPA), which scales on request load. The HPA autoscaler extension is installed as well, for a Service that sets `autoscaling.knative.dev/class: hpa.autoscaling.knative.dev` to scale on CPU, memory or a custom metric. A Service on the HPA class [does not scale to zero](https://knative.dev/docs/serving/autoscaling/autoscaler-types/), so an idle GPU workload keeps its GPU. CPU and memory need the resource metrics API (`metrics-server`), and a custom metric needs an adapter that serves it through the custom metrics API, such as `prometheus-adapter`.
- **Networking.** Kourier is the ingress, with a `ClusterIP` Service.

Change any of it with `overrides` on the `knative-serving` `componentRef`. The `config` block is written into the resource as is, one key per Knative ConfigMap without its `config-` prefix, so you can also add ConfigMaps the values file does not mention. `--system-node-selector` and `--system-node-toleration` place every Serving and Kourier Deployment and Serving's two post-install Jobs, as they do other system components. Without the toleration flag, those Deployments tolerate every taint, so the activator and the Kourier gateway, which carry request traffic, can land on GPU nodes; pass `--system-node-selector` to keep them on a system pool.

**Every `config` value must be a string.** The `KnativeServing` CRD types `spec.config` as a map of maps of strings, and the block reaches the resource untouched. A YAML boolean or number there is rejected by the API server, and the `knative-serving` install fails. Most Knative settings are booleans or numbers, so quote them in an overlay:

```yaml
    - name: knative-serving
      type: Helm
      valuesFile: components/knative-serving/values.yaml
      overrides:
        config:
          autoscaler:
            enable-scale-to-zero: "false"
            target-burst-capacity: "200"
```

On the command line, plain `--set` cannot produce a string here: it turns `true`, `false` and bare numbers into typed values. Pass the value as a JSON string with `--set-json`:

```bash
--set-json 'knativeserving:config.autoscaler.enable-scale-to-zero="false"'
```

The release must stay in `knative-serving`. The operator installs Serving into the namespace of the `KnativeServing` resource, and Run:ai looks for the Serving controller and its `config-features` ConfigMap there.

**Operator placement.** The operator chart renders no node selector for its two Deployments, so `--system-node-selector` and `--system-node-toleration` do not reach them. They carry no tolerations, which keeps them off tainted GPU nodes. For a tainted system pool, or to pin them to a pool, set `tolerations` or `affinity` under `knative_operator.knative_operator` and `knative_operator.operator_webhook` with `overrides` on the `knative-operator` `componentRef`.

**Cluster-local only.** No domain is configured, so Knative Services get cluster-local URLs. External URLs need a wildcard domain in `config.domain`, a matching certificate, and a route from the cluster's ingress controller or Gateway to the Kourier Service. None of that is part of these components yet.

**Images the BOM does not list.** The operator chart renders only the operator and its webhook. Every other image is started by the operator at run time, so neither the [container image list](https://github.com/NVIDIA/aicr/blob/main/docs/user/container-images.md) nor `aicr mirror list` includes it ([#3659](https://github.com/NVIDIA/aicr/issues/3659)). For a disconnected install, mirror these nine repositories under `gcr.io/knative-releases/knative.dev`: `serving/cmd/activator`, `serving/cmd/autoscaler`, `serving/cmd/autoscaler-hpa`, `serving/cmd/controller`, `serving/cmd/webhook`, `serving/cmd/queue`, `serving/pkg/cleanup/cmd/cleanup`, `pkg/apiextensions/storageversion/cmd/migrate` and `net-kourier/cmd/kourier`. The operator references each by `@sha256:` digest, not by tag, so copy them by digest. The digests for this pin are in the manifests the operator image embeds, published in the [operator repository at `knative-v1.23.1`](https://github.com/knative/operator/tree/knative-v1.23.1/cmd/operator/kodata): the files under `knative-serving/1.23.0/` for Serving, and `ingress/1.23/kourier/kourier.yaml` for Kourier. The Kourier gateway also runs `docker.io/envoyproxy/envoy:v1.37-latest`, a moving tag, so pin your mirror's copy deliberately. Mirroring is not enough on its own: the operator still references every image by its original host, because the `KnativeServing` resource this component renders sets no `spec.registry` and `overrides` cannot add one. A disconnected cluster therefore also needs its nodes' container runtime to redirect `gcr.io` and `docker.io` to your mirror, for example with a containerd registry mirror per host; [Air-Gapped Image Mirroring](air-gap-mirror.md) describes the same requirement for other images referenced by their original host. A digest reference resolves through such a mirror unchanged.

**Upgrades.** The operator chart ships its CRDs as templates, not under `crds/`, so Helm upgrades them with the chart on every deployer and no manual CRD step is needed. Neither component sets `ownsCRDs`: those CRDs use webhook conversion.

**Uninstall order.** The bundle's README lists one `helm uninstall` per release, in reverse deployment order. Do not run the `knative-operator` one straight after the `knative-serving` one. Uninstalling `knative-serving` deletes the `KnativeServing` resource, and the command can return while the resource still holds the operator's finalizer and the operator is still removing Serving. Uninstalling the operator at that point strands the resource in `Terminating`, with Serving still running and its cluster-scoped roles and webhook configurations left behind. Wait until the resource is gone:

```shell
helm uninstall knative-serving -n knative-serving
kubectl wait --for=delete knativeserving/knative-serving -n knative-serving --timeout=10m
helm uninstall knative-operator -n knative-operator
```

Serving's own CRDs, the `*.knative.dev` ones, stay after this, as CRDs do for other components.

## Inference Gateway Network Exposure

Inference recipes include the **agentgateway** component, which deploys an `inference-gateway` Gateway. The agentgateway controller materializes that Gateway into a `Service` of type `LoadBalancer`, so on every cloud the platform provisions a load balancer for the (plaintext HTTP, unauthenticated) inference endpoint. Left unrestricted that load balancer is internet-facing, so `aicr bundle` scopes it to private networks by default — the opt-in path for public exposure and the validation behavior are described below.

`aicr bundle` is **private by default**: when a bundle includes `agentgateway` and `agentgateway.allowedSourceRanges` is empty or unset, the bundler injects the private RFC1918 ranges (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`) into the generated Service's `spec.loadBalancerSourceRanges`. The deployed gateway is therefore reachable from inside the cluster/VPC (and from privately-routed peers) but **denied to the public internet** — it is never emitted open to `0.0.0.0/0` without an explicit opt-in. (Kubernetes treats an empty `loadBalancerSourceRanges` as allow-all, so a safe default has to be a real list, not an empty one.) A bundle note records when the default was applied.

To restrict it to specific trusted networks instead — for example to allow a corporate VPN, which egresses from a **public** IP and is therefore *not* covered by the RFC1918 default — set `agentgateway.allowedSourceRanges` to a list of CIDR (Classless Inter-Domain Routing) blocks. The values replace the default and are rendered into the generated Service's `spec.loadBalancerSourceRanges`, which the AWS, GCP, Azure, and OCI cloud load balancers all honor — so one setting locks the gateway down on every platform.

Do **not** use plain `--set` for this key. `--set agentgateway:allowedSourceRanges=<cidr>` writes `loadBalancerSourceRanges` as a bare string instead of a list; the bundler rejects that with `ErrCodeInvalidRequest` (a bare scalar would render a type-invalid Service). Use the list-aware [`--set-json` / `--set-file`](cli-reference.md#list-and-object-value-overrides) flags from the CLI:

```shell
aicr bundle -r recipe.yaml \
  --set-json agentgateway:allowedSourceRanges='["216.228.127.128/30"]'
```

or scope the gateway through a recipe overlay or `componentRef` override:

```yaml
componentRefs:
  - name: agentgateway
    type: Helm
    overrides:
      allowedSourceRanges:
        - 216.228.127.128/30   # e.g. corporate egress
```

The default is the generic RFC1918 private set rather than a fixed customer CIDR: a baked-in specific range would firewall every downstream deployment to one network and lock other operators out of their own gateway. RFC1918 is universal — it trusts only privately-routed traffic — so it is a safe default that still denies the public internet. Override it whenever you need to admit a specific public client.

If public exposure is genuinely intended, opt in **explicitly** with an any-source CIDR — bundle generation then succeeds but logs a loud warning that the gateway is open to the entire internet:

```shell
aicr bundle -r recipe.yaml \
  --set-json agentgateway:allowedSourceRanges='["0.0.0.0/0"]'
```

This setting filters by source IP only; it does not add TLS or authentication to the gateway listener.

### Clusters without a LoadBalancer provider

On a cluster that provisions no LoadBalancer (a bare-metal NVKE or RKE2 tenant without MetalLB or kube-vip), set `agentgateway.serviceType` to `ClusterIP` so the controller programs the Gateway onto a ClusterIP Service instead:

```shell
aicr bundle -r recipe.yaml --set agentgateway:serviceType=ClusterIP
```

Accepted values are `LoadBalancer`, `ClusterIP` and `NodePort` (case-sensitive); anything else fails bundle generation. The knob avoids a Service that sits at `EXTERNAL-IP <pending>` forever and a LoadBalancer-only field the cluster cannot honor. It is not needed for the deployment health check, which asserts the recipe's Gateway is `Accepted` and `Programmed` ([#3714](https://github.com/NVIDIA/aicr/issues/3714)): on agentgateway v1.8.1 `Programmed` does not wait for an address, so the check passes either way. With `ClusterIP` or `NodePort` the bundler skips the private-by-default source ranges and the rendered Service carries no `loadBalancerSourceRanges`, because Kubernetes accepts that field only on a LoadBalancer Service; `allowedSourceRanges` passed explicitly is reported as not applying. With `ClusterIP` the gateway is reachable only from inside the cluster. With `NodePort` it is reachable by every client that can reach a node's NodePort, and that is the plaintext, unauthenticated Gateway once a route exists, so restrict access with an upstream firewall or a CNI network policy. In both cases the conformance check records "No LoadBalancer Service" rather than a source-range finding. Leave `serviceType` unset everywhere a load balancer exists.

### Exposure guardrails

AICR enforces and surfaces inference-gateway exposure in two places:

- **Bundle-time private-by-default (LoadBalancer only).** When a bundle includes `agentgateway` with the default `LoadBalancer` `serviceType` and `allowedSourceRanges` is empty/unset, `aicr bundle` injects the RFC1918 private ranges so the deployed gateway denies the public internet, and records a bundle note. With `serviceType` `ClusterIP` or `NodePort` nothing is injected, because `loadBalancerSourceRanges` is a LoadBalancer-only field; a NodePort gateway is reachable by every client that can reach a node, and an `allowedSourceRanges` list set alongside either type is ignored with a bundle warning. See [Clusters without a LoadBalancer provider](#clusters-without-a-loadbalancer-provider). For every `serviceType`, an invalid value (a bare-string `--set`, a non-list, an unparseable CIDR, or a non-canonical CIDR such as `1.2.3.4/24` that Kubernetes' strict validation would reject at apply time) is rejected with `ErrCodeInvalidRequest`. For `LoadBalancer`, a scoped list passes silently; an explicit any-source CIDR (`0.0.0.0/0` or `::/0`) passes with a loud warning as a deliberate opt-in. See [#1373](https://github.com/NVIDIA/aicr/issues/1373).
- **Conformance check.** The `inference-gateway` conformance check (run during `aicr validate --phase conformance` on a live cluster) inspects the gateway's `LoadBalancer` Service and records its exposure as evidence — the source ranges if scoped, or an explicit "open to `0.0.0.0/0`" finding if not. Set `AICR_REQUIRE_SCOPED_INFERENCE_GATEWAY=true` on the validator environment to escalate an open gateway to a check **failure**.

## k8s-aibom Runtime Inventory

AICR qualifies k8s-aibom v1.7.1 as an optional Helm component. It is not in
the base or a mixin. It ships by default in three stock recipes:
`h100-gke-cos-inference`, under [ADR-019](https://github.com/NVIDIA/aicr/blob/main/docs/design/019-k8s-aibom-runtime-inventory.md)'s
stock-adoption amendment, and `h100-gke-cos-inference-dynamo` and
`h100-gke-cos-inference-runai`, which inherit it from that recipe.

**Installing it does not produce AIBOMs.** The controller writes an AIBOM only
for workloads in a namespace that carries the opt-in label, and AICR never
labels a namespace for you. It still reads workload specifications
cluster-wide from the moment it is installed, and each AIBOM, which records the
models, frameworks and images a workload runs, is stored inline in etcd; read
[Security, privacy, and retention](#security-privacy-and-retention) before
choosing namespaces. To opt in a namespace your AI workloads run in, such as
the one a `DynamoGraphDeployment` or `NIMService` is created in:

```shell
NAMESPACE="my-inference"  # replace with a namespace your AI workloads run in
kubectl label namespace "${NAMESPACE}" aibom.k8saibom.dev/enabled=true
kubectl get aiboms.aibom.k8saibom.dev -n "${NAMESPACE}"
```

AIBOMs appear as the controller reconciles the namespace's workloads. A
workload that matches no AI workload signal gets no AIBOM, by design, so an
empty list on its own does not mean the controller is broken. If the namespace is
declared in Git or by an infrastructure-as-code tool, add the label to that
manifest instead, so a re-created namespace keeps it.

`aicr recipe --runtime-inventory <mode>` selects the component at generation
time and records the choice in the emitted recipe as
`configuration.runtimeInventory.mode`:

| Resolved recipe, before the flag | `--runtime-inventory enabled` | `--runtime-inventory disabled` |
|---|---|---|
| Declares the component | Confirms the existing selection | Removes it (`install: false`) |
| Declares it with `install: false` — an explicit decline | **Rejected**, on any service — a decline is not overridable from the CLI | Confirms the existing decline (no-op) |
| Neither declares nor declines it, service `gke` | **Grants** the component ([#2962](https://github.com/NVIDIA/aicr/issues/2962)) | Rejected — nothing to disable |
| Neither declares nor declines it, any other service | Rejected — nothing to enable | Rejected — nothing to disable |

Grant it on any GKE recipe that does not already mention it:

```bash
aicr recipe --service gke --accelerator a100 --os cos --intent training \
  --runtime-inventory enabled -o recipe.yaml
```

The grant adds the same componentRef `h100-gke-cos-inference` declares by
hand — name, type, and `valuesFile: components/k8s-aibom/values.yaml` — with
chart, repository, and version filled in from the registry, so a granted
recipe and a declaring one render the same artifact. The grant is scoped to `gke`
because that is the footprint qualified for the widened adoption; the same
flag against a non-GKE recipe that does not already declare the component is
rejected exactly as it always has been.

The GKE Dynamo recipes carry it as well. `h100-gke-cos-inference-dynamo`
inherits it from `h100-gke-cos-inference`, so it ships there by default;
`b200-gke-cos-inference-dynamo`, `gb200-gke-cos-inference-dynamo`, and
`gb300-gke-cos-inference-dynamo` receive it through the opt-in. The pairing
with `grove` and `dynamo-platform` rests on upstream's v1.6.1 run, with the
topology caveats noted in the evidence below.

On the GKE Dynamo recipes, k8s-aibom v1.7.0 starts watching Dynamo workloads
when their CRDs are installed, even if k8s-aibom starts first. This applies
whether the recipe includes k8s-aibom by default or through the opt-in.
See the [GKE Dynamo late-install test](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/cdf9b8bf8ca7daf1994e022cda27e35547086cc0/docs/evidence/v1.7.0-gke-late-install-dynamo.md).

With k8s-aibom versions before v1.7.0, restart the controller once after
`dynamo-platform` is ready if k8s-aibom started before the Dynamo CRDs were
installed. This can happen on a fresh install or when moving from
`h100-gke-cos-inference` to its Dynamo variant:

```bash
kubectl rollout restart deployment/k8s-aibom -n k8s-aibom-system
```

A recipe that declines the component with `install: false` outranks the
opt-in flag rather than the other way around. No stock recipe declines it,
but a custom overlay can:

```console
$ aicr recipe --service gke --accelerator h100 --os cos --intent inference \
    --data ./my-recipes --runtime-inventory enabled
[INVALID_REQUEST] component "k8s-aibom" is disabled by the recipe and cannot
be re-enabled with --runtime-inventory enabled; remove the override in the
recipe or select a recipe that enables it
```

To add it to a non-GKE recipe, or without depending on
`--runtime-inventory` at all, add this reference to a custom or external
overlay instead and keep that overlay's criteria as narrow as the intended
rollout:

```yaml
spec:
  componentRefs:
    - name: k8s-aibom
      type: Helm
      valuesFile: components/k8s-aibom/values.yaml
```

A broad criteria overlay affects every matching recipe. In particular,
`intent: any` is universal across intents; do not use it unless that injection
is deliberate. The in-tree `recipes/overlays/monitoring-hpa.yaml` overlay shows
that broad reach: its `criteria: intent: any` attaches to every matching intent.
See [Recipe Development](../integrator/recipe-development.md) for external data
and criteria composition.

Decline it at generation time with `aicr recipe --runtime-inventory disabled`,
described below.

The qualified artifacts are source tag `v1.7.1` at commit
`8fae78817160a6cc2538923d2cb77164e093c533`, OCI chart
`oci://ghcr.io/googlecloudplatform/charts/k8s-aibom:1.7.1` at
`sha256:11f1ca3d30546578fc91e2a788733e72e4c523289aa7d0814f314b4ecf6a9987`,
and the controller image pinned by digest in the component values
(`sha256:5abc2136c1084198f2ee16d35c99ac9583e9f6407f81d3ea628c3b5542fc5a57`).
v1.7.1 is a security rebuild of v1.7.0 (Go 1.26.12, `golang.org/x/net`
v0.64.0): its chart differs from v1.7.0's only in its version and the image
digest, so its CRDs, RBAC, values and emitted document are v1.7.0's.
v1.7.0 changes the AIBOM document: on its next reconcile every document is
rewritten with its properties renamed into the `k8s-aibom` namespace of the
CycloneDX property taxonomy (`aibom.workload.kind` becomes
`k8s-aibom:workload:kind`), and gains a `serialNumber`, a `dependencies` array
and `metadata.lifecycles`. The `AIBOM` status summary fields do not change, and
AICR's health check reads no document properties. The controller now starts
watching a workload kind whose CRD is installed after it starts, without a
restart, and records which Gateway API Inference Extension `InferencePool`
selects a workload's pods; its ClusterRole gains read-only access to
`CustomResourceDefinition` and `InferencePool` objects for that.
`AIBOMControllerConfig` gains optional fields, listed in the upgrade record,
and a `NamespacesOptedIn` condition that says whether any namespace has opted
in, without affecting `Ready`. From v1.6 the controller inventories
`DynamoGraphDeployment`, `DynamoComponentDeployment`, `NIMService`,
`LeaderWorkerSet`, `DisaggregatedSet` and `CronJob` workloads, and rolls a
workload owned by another tracked kind into its owner's AIBOM instead of
reporting it separately, with read-only access to those kinds and to the Grove
kinds the Dynamo roll-up walks. A kind whose CRD is absent is skipped, not an
error. The companion `k8s-aibom-crds` chart that releases from v1.6 also
publish is not used: AICR keeps the main chart's `crds/`
directory and its own CRD handling. v1.3.0 remains the
API-graduation release: both `v1alpha1` and `v1beta1` are served and CRD
storage is on `v1beta1`, a configuration unchanged through v1.7.1. What did
change: the chart's own rendered `AIBOMControllerConfig` resource moved from
`v1alpha1` (v1.3.0) to `v1beta1` (v1.5.1 onward); both versions stay served
throughout, so this is a template change, not an API break — see
[Health and readiness](#health-and-readiness) below for what that means for
the health check's own assertion. Upstream states Kubernetes support as a
policy rather than a fixed range: stable APIs only, no known version ceiling,
tested floor 1.27, backed by a weekly CI matrix. The authoritative statement
is
[upstream's compatibility policy](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/main/docs/compatibility.md),
which is linked rather than restated here so it cannot drift out of date on
our side. That link deliberately tracks `main`: the point is the current
policy, not a snapshot of it, which is the opposite of how this page cites
qualified artifacts.

Other distributions that ship k8s-aibom are listed in upstream's
[ADOPTERS.md](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/main/ADOPTERS.md).

AICR observed the dedicated integration test (`make k8s-aibom-test`) passing
against v1.3.0 on its Kind 1.36.1 node image at initial qualification; that is
qualification evidence for the original ADR-019 adoption, not an extension of
upstream's support statement. The v1.3.0 → v1.5.1 transition itself is
verified by CRD schema diff and a clean `aicr bundle` render — an
additive-only CRD change with served/storage configuration unchanged — and
was then executed end to end on a live GKE cluster (`v1.35.6-gke.1250000`):
install v1.3.0, upgrade to v1.5.1, with the shipped health check passing
against the upgraded cluster. See the component's
[upgrade record](https://github.com/NVIDIA/aicr/blob/main/recipes/components/k8s-aibom/upgrades.yaml)
for that evidence and the steps it produced.

Upstream then measured what that run did not, on a regional GKE cluster
(`v1.35.8`) at 1,002 tracked workloads, 1,001 of them Deployments scaled to
zero replicas: API-server cost, rollback, and the resource envelope
([evidence](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/c08e9ac2fda11a339865abdf2a7339a5a34c59e2/docs/evidence/v1.5.1-gke-upgrade-rollback-apiserver.md)).
With that idle inventory the controller made about one API-server request per
minute at steady state, all watch reconnects and no writes, at 48MiB working
set. A cluster with running pods and pod churn was not measured. A `helm rollback`
from v1.5.1 to v1.3.0 reached Ready in 17-19s with the CRDs in either state;
with the v1.5.1 CRDs left in place, every AIBOM kept its input and BOM hashes
across the round trip.

The v1.5.1 → v1.6.1 transition is verified by CRD schema diff and a rendered
chart diff: one additive field nested under the controller config
(`spec.discovery.workloadKinds`), served and storage configuration unchanged,
and only read-only ClusterRole additions. Upstream then ran it on GKE with
AICR's values, at AICR's request
([evidence](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/d2b5b683d58ee9e71cc95bd4d7272676c4b54d11/docs/evidence/v1.6.1-gke-adr019-dynamo.md)):

- **Upgrade and rollback.** `helm upgrade` from v1.5.1 with the v1.5.1 CRDs
  left in place deployed in 24s with the controller Ready and not `Degraded`.
  `helm rollback` to v1.5.1 with the v1.6.1 CRDs left in place reached Ready in
  18s. Each AIBOM regenerates once in each direction.
- **Dynamo.** With dynamo-platform 1.4.2 (the version AICR pinned then, whose
  `DynamoGraphDeployment` storage is still `v1alpha1` behind a conversion
  webhook), one multinode graph produced exactly one AIBOM, owned by the
  graph, with its Grove `PodCliqueSet`, cliques and pods rolled up into it.
  The run used the chart's bundled Grove and etcd on CPU-only nodes, not
  AICR's standalone `grove` component or GPU topology.
- **Dynamo operator down.** With the operator scaled to zero, the API server
  kept serving `DynamoGraphDeployment` lists and watches from its cache, so
  existing AIBOMs stayed correct and new Deployments were still inventoried.
  v1.6.1 reported nothing: no `Degraded` condition and no event. Graph
  writes are refused while the webhook is down, so there is no change to miss.
  v1.6.2's watch probe also reads one object by name, which the API server
  serves through the webhook, so upstream reports the outage now shows as
  `Degraded=True` within one two-minute probe interval. AICR has not
  reproduced that with Dynamo.
- **Cost.** With the Dynamo watches on, two graphs whose pods could not
  schedule, and `metrics.enabled=true` to read the counters: 3.9 API requests
  per minute, 2.2m CPU and 28-34MiB working set.
  11 of the 59 requests in the 15-minute window were status writes, re-enqueued
  by the Dynamo operator updating graph status while the pods stayed Pending.

The upgrade record for this transition makes the CRD step unconditional on
`helmfile`, `terraform` and `fleet`, because the v1.6 controller reports `Degraded=True` with reason
`SchemaPredatesController` against CRDs still left over from v1.3.0. A jump
from v1.3.0 straight to v1.6.x crosses both `manual` records, so `aicr upgrade-check`
tells it to stop at v1.5.1 first.

v1.6.2 ships v1.6.1's CRDs unchanged, and its chart rendered with AICR's
values differs only in version labels and the image digest. No AICR release
pinned v1.6.1, so the record for that boundary reaches v1.6.2: moving from a
release that pinned v1.5.1 is one `manual` step with the same CRD step, not a
stop at v1.6.1. A cluster already on v1.6.1 moves to v1.6.2 under a `safe`
record. AICR ran both on Kind (Kubernetes v1.37.0) with AICR's values:

- **From v1.6.1.** `helm upgrade` took 16s; the controller came back Ready and
  not `Degraded`, the fixture AIBOM kept its input and BOM hashes, and the
  health check passed. `helm rollback` to v1.6.1 took 11s; the controller came
  back Ready and not `Degraded`, and the AIBOM kept its hashes.
- **From v1.5.1, CRDs applied first.** The upgrade took 17s, Ready and not
  `Degraded`. `helm rollback` to v1.5.1 with the v1.6.2 CRDs left in place
  took 13s and regenerated the AIBOM back to its v1.5.1 input hash.
- **From v1.5.1, CRD step skipped.** The upgrade still succeeded, the pod stayed
  Ready and the health check passed, but `AIBOMControllerConfig/default`
  reported `Degraded=True` with reason `SchemaPredatesController` naming
  `discovery.workloadKinds`. Applying the v1.6.2 CRDs and restarting the
  controller cleared it.

The v1.6.2 → v1.7.0 transition is verified by CRD schema diff and a rendered
chart diff: optional fields added to `AIBOMControllerConfig` only, served and
storage configuration unchanged, and two read-only ClusterRole rules. Upstream
installed v1.7.0 cleanly on GKE, with the pinned image digest, in the
final-release addendum to its v1.7.0-rc.1 run
([evidence](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/13d7f759821ab818f4d347f6abb621a8ee646e81/docs/evidence/v1.7.0-rc1-gke-interop-shape.md));
that run did not cover an upgrade from v1.6.x.
AICR ran the upgrade on Kind (Kubernetes v1.37.0) with AICR's values and the
`make k8s-aibom-test` fixture workload:

- **CRDs applied first**, as `helm`, `flux` and Argo CD do. `helm upgrade` took
  24s; the controller came back Ready and not `Degraded`, filled in
  `status.effectiveInferenceRuntimeImagePatterns`, and the health check passed.
  The fixture AIBOM was rewritten once in the v1.7.0 document shape, with a new
  input hash.
- **CRD step skipped.** The upgrade took 17s and the controller stayed Ready
  and not `Degraded`, with the health check passing, but the API server dropped
  `status.effectiveInferenceRuntimeImagePatterns`; only an info-level
  `unknown field` line in the controller log on each configuration reconcile
  showed it. Applying the v1.7.0
  CRDs and restarting the controller filled it in.
- **Rollback.** `helm rollback` to v1.6.2 with the v1.7.0 CRDs left in place
  took 11s in both runs. The controller came back Ready and not `Degraded`, and
  the AIBOM was rewritten in the v1.6.2 shape with its original input hash.

A cluster on v1.6.1, which ships the v1.6.2 CRDs and RBAC, takes the same
record. A cluster still on v1.5.1 stops in the v1.6.1 to v1.6.2 range first:
`aicr upgrade-check` names v1.6.1, and v1.6.2, which every release from v1.2.0
ships, takes the same record.

One thing is deliberately **not** covered. The health check's
`AIBOMControllerConfig` assertion still targets `v1alpha1` rather than the
`v1beta1` the chart now renders (see [Health and readiness](#health-and-readiness)).

### Health and readiness

The deployment-phase check requires the controller Deployment to have at least
one desired replica and all desired replicas available. It also requires the
cluster-scoped `AIBOMControllerConfig/default` to report a current
`Ready=True` condition: both top-level status and the condition must have
observed the object's current generation. Missing or stale resources fail
closed. Zero `AIBOM` objects is healthy before any namespace opts in.

The check also requires both shipped CRDs, `aiboms.aibom.k8saibom.dev` and
`aibomcontrollerconfigs.aibom.k8saibom.dev`, to report the storage version of
the chart version pinned in the registry. It matters because Helm skips a
chart's `crds/` directory on upgrade, so a cluster that missed the CRD step can
run a new controller against the previous schema while the older version stays
served and the controller keeps working.

**That assertion only catches a missed CRD step when the transition actually
moves the storage version.** v1.3.0 through v1.7.1 all store `v1beta1`, so
a cluster stranded on older CRDs after a bump passes the check while missing
the new schema — measured on GKE after a v1.5.1 bump, such a cluster reports
the release deployed, the controller `1/1` Ready on the new image, and
`storedVersions` `v1beta1` on both CRDs. To confirm the CRDs of the pinned
v1.7.1 specifically, look for a field they add rather than the storage version:

```bash
kubectl get crd aibomcontrollerconfigs.aibom.k8saibom.dev \
  -o jsonpath='{.spec.versions[?(@.name=="v1beta1")].schema.openAPIV3Schema.properties.status.properties.effectiveInferenceRuntimeImagePatterns.type}'
# expect: array   (empty means an older schema is still in place)
```

For the v1.6 CRDs, the field to look for is `workloadKinds`:

```bash
kubectl get crd aibomcontrollerconfigs.aibom.k8saibom.dev \
  -o jsonpath='{.spec.versions[?(@.name=="v1beta1")].schema.openAPIV3Schema.properties.spec.properties.discovery.properties.workloadKinds.type}'
# expect: array
```

From v1.6.0 the controller also reports a stale schema itself:
`AIBOMControllerConfig/default` carries `Degraded=True` with reason
`SchemaPredatesController` while a field it knows is missing from the served
schema, and stays Ready. v1.6.0 and v1.6.1 check top-level fields only, so they
catch a missing `spec.verification` (added in v1.5.0) but not the nested
`workloadKinds`. v1.6.2 checks nested fields too and names
`discovery.workloadKinds` on CRDs left over from v1.5.1. v1.7.0 does not
report its own additions: on the v1.6.2 CRDs it stays Ready and not
`Degraded`, and the API server drops the
`status.effectiveInferenceRuntimeImagePatterns` it writes, so only the first
command above shows the stale schema. The commands work on every version.

`k8s-aibom` is marked `ownsCRDs` in the registry, so most deployers update its
CRDs for you. Flux does it through `spec.upgrade.crds: CreateReplace`, `helm`
through the generated `apply-crds.sh`, and Argo CD by applying them as ordinary
manifests each sync. `helmfile`, `terraform` and `fleet` have no equivalent
automation and need [the manual step](#upgrading-components-that-own-crds).
Whether a given bump needs that step is answered per transition by the upgrade
record. A v1.3.0 to v1.5.1 bump on default values upgrades cleanly on
`helmfile`, `terraform` and `fleet` against the old CRDs, but the same bump
setting `config.verification` aborts the release with
`.spec.verification: field not declared in schema` after the Deployment has
already advanced. The v1.5.1 to v1.6.x bump needs the step unconditionally. On
CRDs still from v1.3.0 the new controller reports `Degraded` (on v1.6.2, also
on CRDs from v1.5.1), and setting `config.discovery.workloadKinds` needs the
v1.6 schema. v1.6.1 to v1.6.2 changes no CRD. The v1.6.x to v1.7.x bump needs
the step too: on the v1.6 CRDs the API server drops the fields v1.7.0 adds
while the controller reports nothing. When in doubt, apply the CRDs first. It
is never harmful.

**That automation is tied to the registry-pinned coordinates, not to the
component.** `ownsCRDs` records an audit of one specific chart, so Flux and
`helm` both check that the componentRef still resolves to the registry's
`source`, `chart`, and `version` before acting, and do nothing when either is
overridden. A recipe that overrides the version — including the override
described under [Overriding the chart version](#overriding-the-chart-version-requires-overriding-this-assertion)
below — therefore upgrades the controller with **no** CRD update on those two
deployers, silently. Such a recipe needs its own audit of the chart it points
at and its own CRD step; the fallback command below is the manual form. Argo CD
is unaffected, since it applies whatever CRDs the rendered chart contains
regardless of provenance. `helmfile`, `terraform` and `fleet` are also unaffected
by this particular caveat, in the sense that there is nothing to disable: none
of them acts on `ownsCRDs`, checked or not, so no version override can take
their automation away. Whether a given bump actually needs the manual step is a separate
question, answered per transition by the upgrade record.
The assertion is still worth making on every deployer, because it proves the
deployed CRDs match the pinned chart rather than merely that some deployer was
expected to update them.

Both CRDs are asserted separately, so a failure names which one is stranded and
a partially applied CRD set cannot pass. If this check fails after a chart
bump, run the [CRD-apply command](#upgrading-components-that-own-crds).

The assertion establishes that the storage-version contract matches the pinned
chart. It is not provenance: it reads one field, so it cannot show the CRDs
originated from that chart, and it cannot tell apart chart versions that share
a storage version. Charts 1.0.0, 1.1.0, and 1.2.0 all declare `v1alpha1` as
storage. So the check catches a stranded upgrade that crosses a
storage-version boundary, such as the 1.2.0 to 1.3.0 move — the last one this
pin crossed — and does not catch a stranded upgrade within one, such as 1.0.0
to 1.2.0, or the 1.3.0 to 1.5.1, 1.5.1 to 1.6.1 and 1.6.2 to 1.7.0 moves this
pin later made, which stayed on the `v1beta1` side of that boundary.

**The `AIBOMControllerConfig` assertion is deliberately asymmetric with the
CRD one above.** The controller-configuration check asserts
`apiVersion: aibom.k8saibom.dev/v1alpha1` on `AIBOMControllerConfig/default`,
even though the pinned v1.7.1 chart itself renders that object at `v1beta1`
(v1.3.0 rendered it at `v1alpha1`; see [qualified artifacts](#k8s-aibom-runtime-inventory)
above). That is not stale: `v1alpha1` remains served, so the assertion still
resolves — but now through the API server's conversion path rather than by
matching the object's actual rendered version. Moving the assertion to
`v1beta1` needs live-cluster confirmation that the conversion path behaves
identically to serving the rendered version directly; until that evidence
lands from a GKE UAT lane, the assertion stays at `v1alpha1`.

**Declining the component.** `h100-gke-cos-inference`,
`h100-gke-cos-inference-dynamo` and `h100-gke-cos-inference-runai` install
`k8s-aibom` by default. Decline it at
generation time:

```bash
aicr recipe --service gke --accelerator h100 --os cos --intent inference \
  --runtime-inventory disabled -o recipe.yaml

# The Dynamo recipe, which inherits the component:
aicr recipe --service gke --accelerator h100 --os cos --intent inference \
  --platform dynamo --runtime-inventory disabled -o recipe.yaml
```

The same flag works for a recipe that adds the component through a custom
overlay — the shape shown above. Point `--data` at the directory holding that
overlay:

```bash
aicr recipe --service gke --accelerator h100 --os cos --intent inference \
  --data ./my-recipes --runtime-inventory disabled -o recipe.yaml
```

Passing `--runtime-inventory disabled` against a recipe that does not declare
the component is an error, not a silent no-op. Training recipes do not, so:

```console
$ aicr recipe --service gke --accelerator h100 --os cos --intent training \
    --runtime-inventory disabled
[INVALID_REQUEST] runtime inventory mode "disabled" requires the recipe to
declare component "k8s-aibom"; this recipe does not resolve it
```

The selection is recorded in the emitted recipe as
`configuration.runtimeInventory.mode`, and the component's ref carries
`install: false`, so the component and its health check are both absent from
the bundle and from deployment validation. A bundle-time
`--set k8s-aibom:enabled=false` is **not** equivalent and is not a supported
way to decline the component: it changes neither the recipe nor its health
checks, which is why [ADR-019](https://github.com/NVIDIA/aicr/blob/main/docs/design/019-k8s-aibom-runtime-inventory.md)
rejects it as a selection contract.

A wrong `--service` or a typo therefore surfaces instead of producing a recipe
that claims a decision it never applied.

The same selection is available in an `AICRConfig` document as
`spec.recipe.configuration.runtimeInventory.mode`.

#### Overriding the chart version requires overriding this assertion

Assert content is static YAML with no templating, so the expected storage version is
a literal tied to the registry's pinned chart, currently `v1beta1` for chart
1.7.1. Charts 1.2.0 and earlier declare only `v1alpha1`. A recipe that sets
`version` on the `k8s-aibom` componentRef to a chart with a different storage
version will therefore fail this step even though the cluster is correct. Such
a recipe must supply matching inline `healthCheckAsserts` on the componentRef,
or set `healthCheckSkip: true` to drop the registry check entirely.

`readiness.strictConfig` is enabled, so invalid new configuration cannot
silently replace the controller's last-known-good configuration while the pod
continues to report ready.

### Security, privacy, and retention

Namespace discovery requires the label
`aibom.k8saibom.dev/enabled=true`. AICR does not apply it. No external sink,
endpoint, credential, or Secret access is configured by default. BOMs up to
262144 bytes are stored inline in `AIBOM.status`; larger output is summarized
and marked truncated when no sink is configured. Inline status consumes etcd
storage, so workload count and document size are part of the cluster control
plane footprint. The controller runs non-root with a read-only root filesystem,
RuntimeDefault seccomp, no privilege escalation, and no Linux capabilities.

The namespace label limits which workloads produce AIBOMs, not informer read
scope. The controller still reads workload and pod specifications
cluster-wide, and from v1.6 also `CronJob`, `DynamoGraphDeployment`,
`DynamoComponentDeployment`, `NIMService`, `LeaderWorkerSet`,
`DisaggregatedSet` and Grove objects wherever their CRDs exist—including
image references, arguments, and inline environment
values—into memory. With the default empty sink list that data does not leave
the cluster, but cluster-wide visibility remains part of the privacy boundary.
From v1.7.0 it also reads `CustomResourceDefinition` objects cluster-wide, to
start watching a workload kind whose CRD is installed after the controller,
and Gateway API Inference Extension `InferencePool` objects in every
namespace, opted in or not, to record which pools select a workload's pods. It
never writes either.
The controller is not read-only: its bounded RBAC permits writes to its own
AIBOM API resources and required status subresources, configuration status,
and Kubernetes Events. It has no Secret access while sinks are disabled.

An AIBOM is owned by its top-level workload and is garbage-collected when that
owner is deleted. Helm does not delete CRDs from a chart's `crds/` directory on
uninstall; consequently AIBOM resources for owners that still exist may remain
after controller removal. External sinks, if an operator configures one, have
their own retention policy outside AICR.

### k8s-aibom upgrade, uninstall, and troubleshooting

Upgrade the component by qualifying a new chart and image together, then
regenerate the custom recipe and bundle. Do not change only the controller
image: chart, CRDs, status API, and image are one qualified set. Quiesce
configuration changes during rollback and confirm that
`AIBOMControllerConfig/default` returns to a current `Ready=True` state.

`k8s-aibom` is marked `ownsCRDs`. On `helmfile`, `terraform` and `fleet`, run
the [CRD-apply command](#upgrading-components-that-own-crds) before upgrading.
[Health and readiness](#health-and-readiness) says which transitions need it.

Uninstall in this order. Removing the component from the overlay and applying a
regenerated bundle does **not** remove the installed release under `helm` or
`helmfile`. Both install releases by name and leave alone a release the new
bundle no longer mentions. Under `terraform` and Fleet `gitrepo` mode it does,
because Terraform holds the release in state and Fleet deletes a Bundle its
repository no longer produces. Step 2 relies on that. Skipping the explicit
uninstall leaves the controller reconciling while step 3 deletes the CRs and
CRDs underneath it.

1. Remove the component reference from the custom overlay and regenerate the
   recipe and bundle.
2. Uninstall the release, scoped to this component only:

   ```bash
   # Works for helm and helmfile bundles. Helmfile installs through Helm, so
   # this removes exactly one ordinary Helm release.
   helm uninstall k8s-aibom -n k8s-aibom-system
   ```

   For Flux, push the regenerated bundle from step 1. Deleting the
   `HelmRelease` by hand does not stick, because Flux recreates any
   `HelmRelease` the published bundle still declares. With `prune: true` on
   the entry-point `Kustomization`, as the bundle README sets it, Flux deletes
   the `k8s-aibom` `HelmRelease` and helm-controller uninstalls its release.
   Without `prune`, delete the `HelmRelease` after the push. Confirm
   `flux get helmreleases -A` no longer lists it.

   Under Terraform, `terraform apply` of the regenerated bundle already
   removed it.

   For Argo CD, a plain delete of the child `Application` is not an uninstall.
   AICR sets no `resources-finalizer.argocd.argoproj.io` finalizer by default,
   so the controller keeps running. The parent app-of-apps syncs with
   automated prune and self-heal. It recreates a child it still declares, and
   pruning a child it no longer declares is the same plain delete. Turn off
   the parent's auto-sync. A sync of the parent that still runs can also
   recreate the child, so end it and wait until it has ended. Then delete the
   child with cascade. Argo CD deletes everything the child rendered except
   its CRDs, which a cascading delete never removes.

   If you changed the parent's sync policy yourself, note it first with
   `argocd app get <parent> -o yaml`.

   ```bash
   APP="nvidia-stack"  # the parent Application: --app-name, default nvidia-stack (argocd) or aicr-stack (argocd-helm)
   CHILD="k8s-aibom"   # prepend the deployer namePrefix, if the bundle set one
   # With argocd-helm, Helm's --set appName=... at install time renames APP, and --set deployer.namePrefix=... prefixes CHILD.
   argocd app set "${APP}" --sync-policy none
   # Ends a sync of the parent that still runs. Ignore the error if it says that no operation is in progress.
   argocd app terminate-op "${APP}"
   argocd app wait "${APP}" --operation
   argocd app delete "${CHILD}" --cascade
   ```

   Then publish the regenerated bundle from step 1 and point the parent at
   it while auto-sync is still off. Re-enabling auto-sync before Argo CD
   reads the new revision syncs the cached one, which still declares the
   child and reinstalls it.

   The rest of this step turns auto-sync back on with the default policy. If
   auto-sync was off before, keep it off with these changes:

   - For `argocd` with a branch, do not apply `app-of-apps.yaml`. With a fixed
     tag, remove `automated` from its `syncPolicy` before you apply it.
   - For `argocd-helm`, skip the `argocd app set` command. `helm upgrade`
     changes the child Applications itself, before any sync. To see the new
     ones first, run it with `--dry-run=server`. With Helm 4, add
     `--server-side=false` to both runs. Without it, the upgrade can turn
     auto-sync on, and a sync starts before you can review it. Auto-sync is
     still off if the last command prints nothing or a policy with
     `"enabled":false`.
   - For a bundle built with `--vendor-charts`, remove `automated` from the
     rendered parent before `kubectl replace`.
   - When `Sync Status` names the new revision, check what a sync would change
     with `argocd app diff "${APP}" --refresh`. Then run
     `argocd app sync "${APP}"`. For `argocd-helm`, the diff can list
     the parent itself. The sync does not change the parent.

   If you noted a policy of your own, use it instead of the default one, in
   `app-of-apps.yaml`, in the rendered parent, or in the flags of
   `argocd app set`.

   For `argocd`, when the parent's `targetRevision` is a branch, hard-refresh
   the parent and check that `Sync Status` names the revision you just
   published. Only then, if auto-sync was on before, turn it back on by
   re-applying the parent with `kubectl apply -f app-of-apps.yaml`.

   ```bash
   argocd app get "${APP}" --hard-refresh
   ```

   When it is a fixed tag, such as that of a bundle pushed with
   `--output oci://<registry>/<path>:<tag>`, publishing never moves it. Push
   the regenerated bundle under a new tag and `kubectl apply` its
   `app-of-apps.yaml`. That points the parent at the new tag and, unless you
   removed `automated`, turns auto-sync back on together.

   For `argocd-helm`, the parent reads its chart version from the
   `targetRevision` Helm value, so publishing alone never moves it. Push the
   regenerated chart as a new version, `helm upgrade` the bundle release with
   `targetRevision` set to that version, and check that `Sync Status` names
   it. Then, if auto-sync was on before, turn it back on with
   `argocd app set`. `helm upgrade` may
   not restore it, because Helm 3 patches a custom resource from its old
   manifest to its new one, and both declare `syncPolicy.automated`. For a
   bundle built with `--vendor-charts`, replace the parent Application as
   [Installing a vendored argocd-helm bundle](cli-reference.md#installing-a-vendored-argocd-helm-bundle)
   shows, in place of the `helm upgrade` below.

   ```bash
   VERSION="1.2.3"  # the chart version you just pushed
   # Repeat every other value the release uses, such as appName and deployer.*.
   # List them with: helm get values aicr-bundle -n argocd
   helm upgrade aicr-bundle oci://ghcr.io/myorg/aicr-bundle --version "${VERSION}" -n argocd \
     --set repoURL=oci://ghcr.io/myorg \
     --set targetRevision="${VERSION}"
   argocd app get "${APP}"
   # Skip this command if auto-sync was off before.
   argocd app set "${APP}" --sync-policy automated --auto-prune --self-heal
   # Prints the automated policy. Empty output means auto-sync is still off.
   kubectl get application "${APP}" -n argocd -o jsonpath='{.spec.syncPolicy.automated}'
   ```

   Bundles built with `--set deployer:cascadeDelete=true` already carry the
   finalizer, so they skip the auto-sync steps. For `argocd` with a branch
   `targetRevision`, publishing the regenerated bundle is enough. With a fixed
   tag, push it under a new tag and apply its `app-of-apps.yaml`. For
   `argocd-helm`, publish it and run the `helm upgrade` above, or replace the
   parent Application if the bundle was built with `--vendor-charts`. If
   auto-sync was off before, make the changes above here too. For `argocd`
   and for a bundle built with `--vendor-charts`, sync with
   `argocd app sync "${APP}" --prune`, because the child stays without
   `--prune`. `helm upgrade` removes the child itself.

   For Fleet, do not `helm uninstall` the release. Fleet still declares it and
   reinstalls it on the next reconcile. Remove it from Fleet instead, and leave
   the rest of the bundle in place:

   - `--fleet-mode gitrepo`: push the regenerated bundle from step 1 and apply
     its `gitrepo.yaml`. Fleet deletes the Bundle the repository no longer
     produces (`<app-name>-k8s-aibom`), and the agent uninstalls its release on
     every targeted cluster.
   - `--fleet-mode helmop`: `kubectl apply` never deletes, so apply the
     regenerated `helmops.yaml` first with
     `kubectl apply --server-side -f helmops.yaml` (it re-points the next
     component's `dependsOn`), then delete only the removed HelmOp on the
     management cluster:

     ```bash
     # FLEET_NAMESPACE and APP_NAME are the bundle's --fleet-namespace and --app-name.
     kubectl delete helmops.fleet.cattle.io -n "$FLEET_NAMESPACE" "$APP_NAME-k8s-aibom"
     ```

   Do not delete the `GitRepo` or run `kubectl delete -f helmops.yaml`. Either
   uninstalls every release in the bundle.

   Confirm the controller Deployment is gone before continuing. For Fleet,
   check each downstream cluster the bundle targets.

   **Do not use `helmfile destroy` for this.** It tears down *every* release in
   the bundle, not just this component, and it misses this one, because step 1
   regenerated the bundle without `k8s-aibom`. To use Helmfile, run
   `helmfile destroy --selector name=k8s-aibom` against a bundle that still
   declares the component.
3. Only then delete retained AIBOMs and, last, the CRDs.

Deleting the CRDs cascades to every AIBOM stored cluster-wide, including ones
in namespaces or releases you did not mean to touch. Enumerate before deleting
rather than passing `--all`:

```bash
# Review what exists and who owns it. Delete only what this release owns.
kubectl get aiboms.aibom.k8saibom.dev --all-namespaces \
  -o custom-columns=NS:.metadata.namespace,NAME:.metadata.name,OWNER:.metadata.ownerReferences[0].name

NAMESPACE="my-namespace"  # replace with the namespace from the listing above
NAME="my-aibom"           # replace with the AIBOM to delete
kubectl -n "${NAMESPACE}" delete aiboms.aibom.k8saibom.dev "${NAME}"

# Delete the CRDs last, once no other release uses them. Deletion removes every
# stored custom resource of these kinds cluster-wide.
kubectl delete crd \
  aiboms.aibom.k8saibom.dev \
  aibomcontrollerconfigs.aibom.k8saibom.dev
```

If health validation fails, inspect the Deployment and configuration before
looking for AIBOMs:

```bash
kubectl rollout status deployment/k8s-aibom -n k8s-aibom-system
kubectl get aibomcontrollerconfig default -o yaml
kubectl logs deployment/k8s-aibom -n k8s-aibom-system
```

A current `Ready=False` or stale `observedGeneration` means the active
configuration was not accepted. If the controller is healthy but produces no
inventory, verify the namespace label and the workload kind. A truncated BOM
with no sink is expected once its canonical document exceeds the inline
threshold. Configure retention and credentials explicitly before enabling an
external sink.

## Upgrading components that own CRDs

This applies to components the registry marks `ownsCRDs`, listed at the end of
this section.

**CRDs are applied for you on `helm`, `flux` and Argo CD, and on `helm` and
`flux` only while the recipe keeps the registry-pinned chart.** A chart ships
its CRDs under `crds/`. Helm installs that directory on first install and never
touches it again on upgrade, so a chart bump whose CRDs changed would leave the
previous schema in place and the API server would silently prune the new
controller's writes to added fields.

Each of those deployers closes that by a different route, shown in the deployer
table below. `helm` bundles carry an `apply-crds.sh` in the component's folder,
run automatically before the upgrade. `flux` and Argo CD apply the CRDs through
their own controllers. `helmfile`, `terraform` and `fleet` have no automated
equivalent, so the manual command below is always required for their `ownsCRDs`
components.

`ownsCRDs` records an audit of one chart, so `helm` and `flux` act only while
the componentRef resolves to the registry's `source`, `chart` and `version`. A
recipe that overrides any of them upgrades the controller with no CRD update on
those two deployers. Audit the chart it points at, then run the manual command.
Argo CD applies whatever CRDs the rendered chart contains, so an override does
not change it.

Inventory bindings can clear ownership for the entire catalog. External
catalog authors can set `crdOwnership: retain` on every changed chart binding
to preserve it, including after registry relocation. Vendored Helm and Flux
bundles then check archive CRDs for ownership collisions and webhook conversion,
respecting subchart exclusions. Vendoring remains optional. The recipe records
the outcome in `metadata.artifacts.crdOwnership`; see
[CRD ownership under bindings](artifact-inventory.md#crd-ownership-under-bindings).

When you run the command below depends on your deployer, because only some of
them do it for you:

- **`helmfile`, `terraform` and `fleet`: always, including from a generated bundle.**
  Nothing runs it for you on these deployers, so it is a required step before
  every `ownsCRDs` upgrade, not a fallback. Under `terraform`, run it before
  the `terraform apply` of the regenerated bundle. Under `fleet`, run it
  against every downstream cluster the bundle targets before applying the
  regenerated bundle.
- **`helm`: only** when you are upgrading outside a generated bundle, when the
  bundle's `apply-crds.sh` failed and you are reproducing it by hand, or when
  the recipe overrides the registry-pinned chart.
- **`flux`: only** when the recipe overrides the registry-pinned chart.
- **`argocd`, `argocd-helm`: not needed.** Argo CD applies the CRDs itself.

Set `CHART` and `VERSION` to the component's chart and the version you are
upgrading to. The values shown are k8s-aibom's.

```bash
set -euo pipefail

CHART="oci://ghcr.io/googlecloudplatform/charts/k8s-aibom"
VERSION="1.7.1"   # replace with the version you are upgrading to
# The classic Helm repository the chart is served from. Leave it empty for an
# oci:// CHART. For psmdb-operator:
# REPO="https://percona.github.io/percona-helm-charts/"
REPO=""
# The field manager that installed the CRDs: "helm" under the helm and
# helmfile deployers (both run the helm CLI), and "terraform-provider-helm"
# under terraform, where the provider installs the release. Check with:
#   kubectl get crd <name> --show-managed-fields -o jsonpath='{.metadata.managedFields[*].manager}'
MANAGER="helm"
# The component's ownsCRDsExcludeSubcharts, space-separated. For nvsentinel:
# EXCLUDE_SUBCHARTS="mongodb-store", whose Percona CRDs psmdb-operator owns.
EXCLUDE_SUBCHARTS=""

work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

# Every step below is checked explicitly rather than left to `set -e`. This
# block gets pasted into a shell, often only in part, and a copy that loses
# the `set -e` line would otherwise carry on past a failure in silence.
if ! helm pull "${CHART}" ${REPO:+--repo "${REPO}"} --version "${VERSION}" --destination "${work}"; then
  echo "ERROR: helm pull failed for ${CHART} ${VERSION}" >&2
  exit 1
fi
if ! tar -xzf "${work}"/*.tgz -C "${work}"; then
  echo "ERROR: could not extract the chart archive" >&2
  exit 1
fi

# Collect first, so discovering nothing is an error rather than a loop that
# runs zero times and exits 0.
excluded=()
for sub in ${EXCLUDE_SUBCHARTS}; do
  excluded+=(-not -path "*/charts/${sub}/*")
done
crds=()
while IFS= read -r crd; do
  # Only a chart's own crds/ directory: <chart>/crds/ or
  # <chart>/charts/<subchart>/crds/. A subchart named "crds" would otherwise
  # contribute its Chart.yaml, which carries no kind and which kubectl rejects.
  [[ "${crd#"${work}"/}" =~ ^[^/]+(/charts/[^/]+)*/crds/. ]] || continue
  crds+=("${crd}")
done < <(find "${work}" -type f -path '*/crds/*' ${excluded[@]+"${excluded[@]}"} \( -name '*.yaml' -o -name '*.yml' \) | sort)

if [ ${#crds[@]} -eq 0 ]; then
  echo "ERROR: no CRDs found under crds/ in ${CHART} ${VERSION}" >&2
  exit 1
fi

# One kubectl call per CRD file, server-side applied under the installer's
# field manager. The notes below say which removed fields this prunes.
for crd in "${crds[@]}"; do
  grep -q '[^[:space:]]' "${crd}" || continue
  if ! kubectl apply --server-side --force-conflicts --field-manager="${MANAGER}" -f "${crd}"; then
    echo "ERROR: failed to apply ${crd}." >&2
    echo "       Stopping: the remaining CRDs are unapplied, so do not upgrade" >&2
    echo "       the controller until this is resolved." >&2
    exit 1
  fi
done
```

Four details are load-bearing, and each obvious alternative loses something:

- **Server-side apply under the field manager that installed the CRDs, not
  `kubectl replace` or a `kubectl apply --server-side` under kubectl's own
  default manager.** `kubectl replace` does update an existing CRD, because
  kubectl copies the live `metadata.resourceVersion` into the manifest before
  sending it, but it overwrites the whole object: anything another manager
  set on the CRD after install, such as a GitOps label, is discarded.
  Server-side apply keeps a field another manager set unless the chart's CRD
  sets that same field, in which case `--force-conflicts` takes it over. What
  the apply removes depends on where the new chart dropped something:
  - **Inside `spec.versions`**, which holds every version's schema, a dropped
    version or schema property disappears under any field manager once the
    apply succeeds: the list is atomic, so a forced apply replaces it whole.
    Without `--force-conflicts`, an apply under any manager other than the
    list's owner fails with a conflict on `.spec.versions` and changes
    nothing. The exception is a version still listed in the CRD's
    `status.storedVersions`. The API server rejects that apply and the
    command stops, until a storage migration removes the version from the
    list.
  - **Outside `spec.versions`**, such as `spec.names.shortNames` or an
    annotation, a dropped field disappears only when the applying manager
    owns it through an Apply operation and no other manager owns it too.
    Another owner, even one that set the same value, keeps the field in
    place, and `--force-conflicts` does not change that. Helm 4 installs
    CRDs through Apply, as manager `helm`, so `MANAGER="helm"` removes such a
    field where a forced apply under the default manager would leave it.
    Helm 3 and `terraform-provider-helm` (measured on a kind cluster with
    provider 3.3.0) install with an Update operation, which server-side apply
    tracks as a separate owner even under the same manager name, so after
    either a field the original install set stays behind whatever `MANAGER`
    says. A field that an earlier run of this command added is owned through
    Apply and is removed normally, as long as every run uses the same
    `MANAGER`. If the chart's release notes depend on a removal, check the
    field's owners with `--show-managed-fields` and delete it by hand if it
    remains.

  `--force-conflicts` is required because other managers may hold individual
  fields. On a CRD using `spec.conversion.strategy: Webhook`, a chart that
  sets `caBundle`, even to a placeholder, would overwrite the one injected at
  runtime, and a replace discards it whatever the chart sets. That is why
  `ownsCRDs` requires that no CRD use webhook conversion.
- **Read the CRDs from the chart archive, not from `helm show crds`.** That
  command's output shape differs by major version: Helm 4 prepends `---` before
  every CRD, Helm 3 prepends one only for `show all` and emits nothing between
  documents. Any separator-based filter silently yields nothing on Helm 3.
- **Pull once and work from that archive.** Repository, chart, and version are
  coordinates, not content. Reading CRDs through them and letting the upgrade
  resolve them again is two fetches, and a mutable tag does not promise the same
  bytes.
- **Fail closed.** `set -euo pipefail` plus collecting the file list before the
  loop is what makes a failure stop the upgrade instead of reading as success.
  A `find ... | while read` pipeline reports only the last iteration's status,
  so an earlier failed apply is masked by a later one that succeeds, and a
  chart whose `crds/` is empty or moved runs the loop zero times and exits 0.
  Either way you would proceed to upgrade the controller against a stale or
  partial schema — the exact failure this command exists to prevent, and it
  matters most on `helmfile`, `terraform` and `fleet`, where nothing else covers it.

The generated `apply-crds.sh` does exactly this, with each call bounded; it is
the reference if you need the details.

Which deployers need that step differs, so check yours:

| Deployer | CRD behavior on upgrade | Manual step needed |
|---|---|---|
| `helm` | `helm upgrade` skips `crds/`, so the bundle emits `apply-crds.sh` for components the registry marks `ownsCRDs` and `install.sh` runs it first | Only outside a generated bundle, after a failed `apply-crds.sh`, for components without `ownsCRDs`, or with an overridden chart |
| `helmfile` | Upgrades through Helm, so it skips `crds/` too; no automation exists, because a `presync` hook fires only for releases `helmfile apply` decides to sync, so it would hold on a chart bump and silently not hold on an unchanged rerun | Assume yes — see note below |
| `terraform` | Upgrades through Helm (`helm_release`), so it skips `crds/` too; the bundle emits no CRD step, because the provider has no CRD-upgrade option and a `local-exec` step would run outside the plan; run the manual command with `MANAGER=terraform-provider-helm`, the manager the provider installed the CRDs under | Assume yes — see note below |
| `flux` | The generated `HelmRelease` sets `spec.upgrade.crds: CreateReplace` for components the registry marks `ownsCRDs`, and leaves the helm-controller `Skip` default in place for the rest | Only for components without `ownsCRDs`, or with an overridden chart |
| `argocd`, `argocd-helm` | Argo CD renders the chart with CRDs included and applies them as ordinary manifests each sync | No |
| `fleet` | Fleet's agent upgrades through Helm, so it skips `crds/` too, and a Fleet bundle cannot run `apply-crds.sh`; the bundle README and deployment notes name the `ownsCRDs` components instead; run the manual command with `MANAGER` set to the manager the managed-fields check reports for the installed CRDs | Assume yes — see note below |

**On the `helmfile`, `terraform` and `fleet` "assume yes".** None of these
deployers ever updates CRDs for you, so the deployer itself can never narrow the step — that much is unconditional. Whether
a *particular* version bump actually needs it is a different question, and the
only thing that can answer it is the component's ADR-021 upgrade record for
that transition. Some transitions genuinely do not need it: the k8s-aibom
v1.3.0 to v1.5.1 bump upgrades cleanly on stale CRDs at default values, and
needs the manual apply only when the same upgrade sets `config.verification`.
Absent a record that says so, assume the step is required — applying CRDs that
were already current is harmless, while skipping a needed apply fails the
release partway through, after the workload has already rolled.

Argo CD is the one deployer that upgrades CRDs for *every* component rather
than only the opted-in ones, because including them is how it renders a Helm
source at all. Suppressing that per component is not available: `skipCrds`
would also drop the CRDs on first install.

`ownsCRDs` is opt-in, and narrow on purpose. Most registry components
that ship CRDs under `crds/` share at least one CRD with another
component: `nfd`, `gpu-operator`, and `network-operator` all ship the
NodeFeature CRDs, and `nfd`, `gpu-operator`, and `kai-scheduler` all appear
together in `base.yaml`. If every release replaced CRDs on upgrade, two or
three releases would rewrite the same CRD on every reconcile or redeploy,
each with the schema its own chart pins. Requiring the opt-in is what
prevents that, so it stays opt-in.

A component qualifies only if it solely owns every CRD it ships and ships none
using `spec.conversion.strategy: Webhook`, since forcing or replacing the CRD
can overwrite a `caBundle` injected at runtime. `kubeflow-trainer`,
`knative-operator` and `lws` are excluded for that second reason: their CRDs
use a conversion webhook (`kubeflow-trainer`'s through its `lws` subchart). The
JobSet CRD `kubeflow-trainer` also ships does not, so its upgrade notes apply
that one CRD by hand with `EXCLUDE_SUBCHARTS=lws`.
Currently `gatekeeper`, `k8s-aibom`, `nktp`, `nvcre`, `nvsentinel`, and
`psmdb-operator` qualify; the audited chart version for each is pinned in
`pkg/recipe/ownscrds_audit_test.go`, so bumping a pin without re-auditing fails
CI. `nvsentinel` excludes the Percona CRDs its `mongodb-store` subchart embeds
(`ownsCRDsExcludeSubcharts`), since `psmdb-operator` owns them. `nktp` excludes
its `prometheus-crds` subchart, whose monitoring CRDs `prometheus-operator-crds`
owns, and its `opentelemetry-operator` subchart, whose `conf/crds/` holds Helm
templates rather than manifests.

## NKTP Telemetry Pipeline

`nktp` installs NKTP, the NVKE Telemetry Pipeline, in the `nktp` namespace
([ADR-026](https://github.com/NVIDIA/aicr/blob/main/docs/design/026-nktp-telemetry-collection.md)).
Every stock recipe installs it except `ocp` and
`b300-mk8s-ubuntu-inference-dynamo`.

- Its bundled metrics-server is on only where the platform ships no resource
  metrics API: EKS, OKE, LKE, NVKE, CKS, Kind, generic GB300, and Mistral
  GB300. On LKE, Kind, and Mistral it skips kubelet certificate verification,
  which their kubelet certificates cannot pass. On EKS it runs on the host network, so it can reach
  kubelets when VPC CNI custom networking puts pods in a different security
  group from their nodes.
  Where a cluster already serves the resource metrics API, such as an OKE or
  EKS cluster with the metrics-server add-on, turn the bundled one off with
  `--set nktp:metrics-server.enabled=false`. Both register the same
  `v1beta1.metrics.k8s.io` APIService, and Helm fails the `nktp` release on one
  it does not own.
- On EKS, where node groups sit in separate, allowlisted security groups, open
  NKTP's collector ports between their pod security groups. Blocked traffic
  can interrupt telemetry or prevent collector startup. See
  [NKTP Collector Traffic](../integrator/eks-dynamo-networking.md#nktp-collector-traffic).
- On Kind, each central collector runs one replica.
- On RKE2 and CKS, its `node-exporter` listens on port 9110, since some RKE2
  hosts and CoreWeave's own exporter use 9100.
- Before each install and upgrade, a chart hook Job labels its namespace
  `pod-security.kubernetes.io/enforce=privileged`, which the node collector
  needs. It does not overwrite: if the namespace already has another
  `enforce` label, the Job fails and blocks the install or upgrade, so first
  change the platform policy that sets that label. If the namespace has no
  `enforce` label, the Job adds one, which overrides a cluster-wide Pod
  Security default for that namespace. On Talos, the `os-talos` mixin
  installs it in `privileged-nktp`, which already carries the label.

Its bundled backend, `otel-lgtm`, is for evaluation only: one pod with every
signal on `emptyDir`, anonymous Grafana Admin, and no alerting. NKTP collects
logs from every container, the node journal, and host and API server audit
logs, and masks only the credentials it recognizes, so access control belongs
to the backend. For production, disable `otel-lgtm` and set all five backend
exporter endpoints, plus each exporter's `tls` block, since they default to
plaintext:

```shell
BACKEND="<host:port>"   # your OTLP gRPC endpoint
# Also set each exporter's otlp_grpc.tls block for your backend; they default to plaintext.
aicr bundle -r recipe.yaml \
  --set nktp:otel-lgtm.enabled=false \
  --set "nktp:gateway_metrics.otelcol.config.exporters.otlp_grpc.endpoint=${BACKEND}" \
  --set "nktp:gateway_logs.otelcol.config.exporters.otlp_grpc.endpoint=${BACKEND}" \
  --set "nktp:gateway_traces.otelcol.config.exporters.otlp_grpc.endpoint=${BACKEND}" \
  --set "nktp:watchdog.otelcol.config.exporters.otlp_grpc.endpoint=${BACKEND}" \
  --set "nktp:watchdog.sidecar.otelcol.config.exporters.otlp_grpc.endpoint=${BACKEND}" \
  -o ./bundle
```

The bundle fails if `otel-lgtm` is disabled and any of the five is unset.

The gateways and watchdog keep their sending queues in memory, so telemetry
queued during a backend outage is lost when a collector restarts. NKTP's own
default puts those queues on a `1Gi` volume per replica, but AICR turns that
off: the claims sit in a `volumeClaimTemplates` list that `--storage-class`
cannot reach, so on a cluster with no default StorageClass the collectors would
stay Pending. To turn persistent queues on, restore NKTP's queue settings for
each of `gateway_metrics`, `gateway_logs`, `gateway_traces`, and `watchdog` in
an overlay, with a `storageClassName` in each `volumeClaimTemplates` entry; the
chart's README lists them.

Each NKTP workload runs as its own service account. By default the target
allocators that discover monitors try to watch Secret metadata in the release
namespace, even for monitors without credentials. AICR leaves Secret access
off, so these watches log `secrets is forbidden`. For monitors that reference
credentials, review [NKTP's Secret access guide](https://github.com/dsx-ai-factory/nvke-telemetry-pipeline/blob/216ee7c852dbce2308bd487255688e5db723509a/docs/guides/configure_secret_access.md)
and grant access only in the required namespaces.

| Service account | Scope | Permissions |
|-----------------|-------|-------------|
| `opentelemetry-operator` | Cluster | Creates, changes, and deletes Pods, ServiceAccounts, Services, ConfigMaps, volumes, Deployments, DaemonSets, StatefulSets, HPAs, PodDisruptionBudgets, Ingresses, NetworkPolicies, ServiceMonitors, PodMonitors, and cert-manager Issuers and Certificates in any namespace. Reads Secrets in `nktp`. It can create Pods anywhere, so treat it as highly privileged. |
| `nktp-daemonset-targetallocator`, `nktp-large-target-metrics-targetallocator` | Cluster | Read Pods, Services, Endpoints, EndpointSlices, Namespaces, Nodes, ServiceMonitors, PodMonitors, Probes, and ScrapeConfigs, to find scrape targets. |
| `nktp-nodeless-metrics-targetallocator` | Cluster | Reads the same resources as the node and large-target allocators, plus Ingresses. |
| `nktp-watchdog-targetallocator` | `nktp` | Reads Pods, Services, and EndpointSlices. |
| `nktp-daemonset-collector` | Cluster | Reads kubelet metrics (`nodes/metrics`) and the `/metrics` endpoint. Reads Pods, to add pod metadata to telemetry. |
| `nktp-large-target-metrics-collector`, `nktp-watchdog-collector` | Cluster | Read the `/metrics` endpoint. |
| `nktp-cluster-events-collector` | Cluster | Reads Events. Updates its Lease in `nktp`. |
| `nktp-ksm-*` (seven) | Cluster | List and watch what kube-state-metrics reports on: workloads, Pods, Services, EndpointSlices, Ingresses, NetworkPolicies, ConfigMaps, volumes, StorageClasses, Nodes, Namespaces, quotas, Leases, CertificateSigningRequests, and webhook and admission policy configurations. |
| `nktp-metrics-server`, where enabled | Cluster | Reads kubelet metrics, Pods, Nodes, Namespaces, and ConfigMaps. Delegates authentication and authorization checks to the API server. |
| `nktp-dependency-inventory`, while `otel-lgtm` is enabled | Cluster | Lists Deployments, DaemonSets, ServiceMonitors, PodMonitors, Probes, and ScrapeConfigs, and reads seven named monitoring and OpenTelemetry CRDs and the `v1beta1.metrics.k8s.io` APIService, for the bundled backend's dependency dashboard. |
| `nktp-ns-labels-<hash>` | The `nktp` Namespace | Reads and labels the release namespace before each install and upgrade. A ClusterRole grants this, since Namespaces are cluster-scoped. |
| `delete-resources-sa` | `nktp` | Deletes NKTP's OpenTelemetry resources during uninstall. |
| `nktp-cert-cleanup` | `nktp` | Checks Certificates after uninstall. Can read and delete named certificate Secrets, including `nktp-internal-ca`. |

NKTP owns the `opentelemetry.io` CRDs and replaces them on upgrade (see
[Upgrading components that own CRDs](#upgrading-components-that-own-crds)).
The `monitoring.coreos.com` CRDs its chart bundles belong to
`prometheus-operator-crds`, and no deployer applies them from NKTP. When that
section's manual CRD command is needed, run it with `CHART="nktp"`,
`REPO="https://helm.ngc.nvidia.com/nvidia"`, `VERSION` set to the chart
version, and `EXCLUDE_SUBCHARTS="prometheus-crds opentelemetry-operator"`.

The node collector writes log offsets and journal cursors to the writable
hostPath `/var/lib/nktp/log-checkpoints` on each node. Uninstall leaves the
directory in place. Keep it to resume collection on reinstall, or remove
it from each node after the collector stops if you are retiring NKTP.

Uninstall keeps the CRDs. The pre-delete Job deletes collectors and the
post-delete Job removes certificate Secrets. Neither Job tolerates taints.
For NKTP 0.4.0 and 0.5.0 `helm` and `helmfile` bundles where the Jobs cannot schedule,
use Bash and `yq` v4 to save the release's collector names and the Secret
names from its `nktp-cert-cleanup` Role. The Secret list includes `nktp-internal-ca`,
the client and server TLS Secrets, and the allocator and operator certificates.
The block stops if either list is missing or empty. It deletes only the
release's collectors while the operator still runs, then uninstalls `nktp-post`,
the release that holds the [nodewright monitor](#nodewright-operator-memory), and
`nktp` without hooks. NKTP 0.2.0 has no certificate cleanup Role.

```shell
NAMESPACE="nktp"  # replace with nktp's namespace: privileged-nktp with the os-talos mixin

(
  set -eo pipefail
  helm get manifest nktp -n "${NAMESPACE}" |
    yq -Ner 'select(.kind == "OpenTelemetryCollector") | .metadata.name' > nktp-collectors.txt
  helm get hooks nktp -n "${NAMESPACE}" |
    yq -Ner 'select(.kind == "Role" and .metadata.name == "nktp-cert-cleanup") |
      .rules[] | select(.resources[] == "secrets") | .resourceNames[]' > nktp-cert-secrets.txt

  test -s nktp-collectors.txt
  test -s nktp-cert-secrets.txt
  xargs kubectl delete opentelemetrycollectors.opentelemetry.io -n "${NAMESPACE}" \
    --ignore-not-found --wait --timeout=5m < nktp-collectors.txt
  if helm status nktp-post -n "${NAMESPACE}" > /dev/null 2>&1; then
    helm uninstall nktp-post -n "${NAMESPACE}"
  fi
  helm uninstall nktp -n "${NAMESPACE}" --no-hooks
)
```

After uninstall, wait for the corresponding cert-manager `Certificate`
resources to disappear so cert-manager cannot recreate the Secrets. Confirm
the saved list belongs to the release you just uninstalled. Delete all
listed Secrets as part of uninstall, even if you are retiring NKTP.

```shell
xargs kubectl delete secret -n "${NAMESPACE}" --ignore-not-found < nktp-cert-secrets.txt
```

Other deployers remove `nktp` through their own resource. Follow step 2 of the
[k8s-aibom uninstall](#k8s-aibom-upgrade-uninstall-and-troubleshooting) with
`nktp` in place of `k8s-aibom` in every release, Application, `HelmRelease`,
Bundle, and HelmOp name, and `nktp` in place of the `k8s-aibom-system`
namespace. Skip its step 3. Those AIBOM and CRD deletions belong to
`k8s-aibom`, and NKTP keeps its CRDs on uninstall. Remove `nktp-post` the same
way, before `nktp`. A `--fleet-mode helmop` bundle has no `nktp-post`.

For `argocd` and `argocd-helm`, take only the commands from step 2 and run them in the
order below. Delete `nktp-post` and then `nktp`, both with cascade, before you publish
the replacement bundle or turn auto-sync back on.

Under `argocd` and `argocd-helm` with Argo CD 3.3 or later, deleting the `nktp`
Application runs the same two Jobs, and Argo CD waits for each one. If every node has a
taint, the Application stays in deletion with a Pending pod in `nktp`'s namespace.
Kubernetes allows adding a toleration to a pod that already exists. The block below adds
one to every Job pod in the namespace that has no node yet, so the Jobs delete the
collectors and the certificate Secrets themselves. By default only NKTP's own Jobs run
there.

Argo CD 3.2 and earlier ignore the pre-delete Job and run only the certificate Job. If
that Job finds no node, it fails after five minutes, and those versions then finish the
deletion and leave the Secrets behind. Start the block within five minutes of the
delete. If the Application is already gone, delete the Secrets by hand as described
below. Also delete the failed Job with its ServiceAccount, Role, and RoleBinding. All
four have the label `app.kubernetes.io/name=nktp-cert-cleanup`. If the Job stays, the
next removal does not run a new one.

Build the replacement bundle before you delete the Application, so that a build error
cannot stop you halfway. Use `--set nktp:enabled=false` and the flags the original
bundle used, but leave out every other override on `nktp`, such as
`--set nktp:metrics-server.enabled=false`. The bundler rejects those once `nktp` is
disabled. If the original used `--config`, remove them from the config too. If it used
`--config` and no `--set` flag, add `nktp:enabled=false` to the config's
`spec.bundle.deployment.set` list instead of passing `--set`, because a `--set` flag
replaces that list. Write the bundle to a local directory for now, because an `oci://`
output publishes it.

Turn the parent's auto-sync off and leave it off until you have published the
replacement bundle. If the bundle has `nktp-post`, delete that Application with cascade
before `nktp`.

Run the block after `argocd app delete` for `nktp`, or on an Application that is already
stuck. It ends when the Application is gone. Where the Jobs can schedule, it normally
changes nothing. The toleration also lets a pod land on a node that is cordoned or not
Ready, so check for such nodes first.

```shell
# Prepend the deployer namePrefix, if the bundle set one.
CHILD="nktp"
# Use privileged-nktp with the os-talos mixin.
NAMESPACE="nktp"

# A toleration with operator Exists and no key matches every taint.
[ -n "${CHILD}" ] && [ -n "${NAMESPACE}" ] &&
until LEFT="$(kubectl get applications.argoproj.io "${CHILD}" -n argocd --ignore-not-found -o name)" &&
  [ -z "${LEFT}" ]; do
  kubectl get pods -n "${NAMESPACE}" -o name -l batch.kubernetes.io/job-name \
    --field-selector "status.phase=Pending,spec.nodeName=" |
    xargs -I{} kubectl patch {} -n "${NAMESPACE}" --type json \
      -p '[{"op": "add", "path": "/spec/tolerations/-", "value": {"operator": "Exists"}}]'
  sleep 5
done
kubectl get opentelemetrycollectors,secrets -n "${NAMESPACE}"
```

If the block ends at once, check `CHILD` and `NAMESPACE`. With Argo CD 3.2 and earlier,
the Application can also be gone already. The block was checked with Argo CD v3.6.4 and
needs Argo CD to run in the cluster it deploys to.

A delete without cascade, such as the parent pruning `nktp`, runs the Jobs too but
leaves the rest of the release running, and cert-manager issues the Secrets again. With
Argo CD 3.2 and earlier, it leaves the collectors running too. Turn the parent's
auto-sync on with `nktp` still in the source to deploy it again, and wait until `nktp` is
Synced. Then turn auto-sync off again and delete `nktp` with cascade.

After a delete with cascade, the last command should list none of NKTP's collectors or
certificate Secrets. The names of both start with `nktp-`, and those Secrets end in
`-ca`, `-cert`, or `-tls`. Delete any that match, and nothing else the command lists. A
[race in delete-hook handling](https://github.com/argoproj/argo-cd/issues/29100) can
finish the deletion before a Job has run. Argo CD 3.4.15, 3.5.9, and 3.6.3 fix it. The
3.3 releases have no fix as of 3.3.19.

After the block ends, publish the replacement bundle. For an `oci://` bundle, run the
same build again with an `oci://` output under a new tag. Then turn the parent's
auto-sync back on. Step 2 of the
[k8s-aibom uninstall](#k8s-aibom-upgrade-uninstall-and-troubleshooting) has the commands.
Publishing earlier can make Argo CD skip both Jobs, which leaves the certificate Secrets
behind. Keep this order, with auto-sync off, for a bundle built with
`--argocd-cascade-delete` too. With Helm 4, the `helm upgrade` for `argocd-helm` can
fail with a conflict with `argocd-controller`. Adding `--force-conflicts` gets past it.

Uninstall also leaves the namespace with its `pod-security.kubernetes.io/enforce`
label, the operator's leader election Lease, and, from NKTP 0.5.0, the
namespace-labeling hook's ServiceAccount, ClusterRole, and ClusterRoleBinding, which
Helm keeps between runs and an Argo CD cascade removes. A reinstalled operator can wait
about two minutes for the old Lease to expire before it creates collectors, so delete
the Lease before a reinstall too. When retiring NKTP, delete them after uninstall:

```shell
# Use privileged-nktp with the os-talos mixin.
NAMESPACE="nktp"
# No release-name term. Flux names the release nktp-nktp, the other deployers nktp.
SELECTOR="app.kubernetes.io/name=nktp-namespace-labeling,nktp.nvidia.io/release-namespace=${NAMESPACE}"

kubectl delete clusterrolebinding,clusterrole -l "${SELECTOR}" --ignore-not-found
kubectl delete serviceaccount -n "${NAMESPACE}" -l "${SELECTOR}" --ignore-not-found
kubectl delete lease -n "${NAMESPACE}" 9f7554c3.opentelemetry.io --ignore-not-found
```

### Nodewright operator memory

`nktp` ships a ServiceMonitor for the `nodewright-operator` manager, so NKTP
collects `process_resident_memory_bytes` from each replica. The leader is the
replica whose `leader_election_master_status` is `1` for the
`3c22c1ae.nvidia.com` lease. The monitor keeps only the `process_*`, `go_*`,
and leader-election series.

The endpoint requires a bearer token. NKTP's node collector is already allowed
to read it. For another Prometheus Operator compatible scraper to use the
monitor, configure it to select the `nodewright-operator` ServiceMonitor in
NKTP's namespace (`nktp`, or `privileged-nktp` with the `os-talos` mixin). The
monitor has no `release` label. Then bind the scraper's service account when you
build the bundle:

```shell
SCRAPER_NAMESPACE="monitoring"       # replace with your scraper's namespace
SCRAPER_SERVICE_ACCOUNT="prometheus" # replace with its service account
aicr bundle -r recipe.yaml \
  --set nodewright:metrics.addServiceAccountBinding=true \
  --set "nodewright:metrics.serviceAccountName=${SCRAPER_SERVICE_ACCOUNT}" \
  --set "nodewright:metrics.serviceAccountNamespace=${SCRAPER_NAMESPACE}" \
  -o ./bundle
```

The monitor looks for nodewright only in the namespace the recipe gives
`nodewright-operator`. It is left out when the recipe or the bundle disables
that component, and from `--fleet-mode helmop` bundles, which cannot deploy raw
manifests. To leave it out otherwise, set
`--set nktp:nodewrightServiceMonitor.enabled=false`. Whenever the monitor is left
out, an Argo CD bundle still has an empty `nktp-post` Application, so that Argo CD
removes a monitor it already installed. The removal can wait for Argo CD's next
refresh; see
[Tuning and Setup](../integrator/components/nodewright.md#tuning-and-setup).

`nktp` itself needs the `monitoring.coreos.com` CRDs, with or without this
monitor. Keep `prometheus-operator-crds` enabled, or install those CRDs another
way before `nktp`.

## Workload Map

[Workload Map](https://github.com/dsx-ai-factory/workload-map) exposes normalized
workload status and Pod attribution through `dsx_workload_status` and
`dsx_workload_pod_info`. It is not selected by any stock recipe. Add it to an
overlay's `componentRefs`:

```yaml
- name: workload-map
  type: Helm
  valuesFile: components/workload-map/values.yaml
  dependencyRefs: [prometheus-operator-crds]
```

The referenced values file enables the exporter and ServiceMonitor. NKTP
discovers the monitor where NKTP is installed.

**Privileges.** The chart binds a ClusterRole to the `dsx-workload-exporter`
ServiceAccount in `karta-system`. AICR's values replace the upstream wildcard
grant with cluster-wide list and watch access to Pods, Namespaces, Kartas, and
an explicit list of workload and controller resources. This grant excludes
Secrets. Protect access to the ServiceAccount and its namespace. For custom
workloads, keep the existing `exporter.rbac.workloadRules` entries and add the
API groups and resources for the root kind, child kinds named by the Karta
definition, kinds in `exporter.selection.requiredWatchKinds`, and each
controller owner up to the root. Helm replaces the list when you override it.

Install Workload Map only on clusters where it will be the sole owner of
`kartas.run.ai`. Its install and upgrade hook applies the CRD even if another
release already provides it. AICR rejects recipes that enable both the known
Workload Map and Run:ai charts, including when the bundle selects only one.
Check the target cluster and any custom charts or manifests for other owners
before installing.

## Autoscaling on a workload metric

The runtime Prometheus server keeps only the series AICR's components declare.
An HPA on a workload's own metric, such as an inference server's queue depth,
needs three things:

1. **The series is kept.** Name it when you build the bundle, with
   `--runtime-metrics-series` or `spec.bundle.runtimeMetrics.series`. Each
   value is an RE2 pattern matched against the whole metric name as scraped,
   so a histogram is named by its `_bucket`, `_sum`, or `_count` series.
2. **A monitor is loaded.** The server loads ServiceMonitors and PodMonitors
   only from its own namespace, `monitoring`, and from the namespaces AICR's
   own consumers read, such as `gpu-operator`. A monitor in any other
   namespace, another component's included, is not loaded. Create the monitor
   in `monitoring` with a `namespaceSelector`
   naming the workload's namespace, or add the workload's namespace with
   `--runtime-metrics-namespace` (`spec.bundle.runtimeMetrics.namespaces`) and
   create the monitor beside the workload. The monitor must not set
   `spec.scrapeClass`.
3. **The adapter serves it.** Add a rule for the series to
   `prometheus-adapter`'s `rules.custom`. An override replaces the whole list,
   so restate the stock rules with yours.

```shell
# 1. Write the recipe's current rules to a file.
aicr query -r recipe.yaml \
  --selector components.prometheus-adapter.values.rules.custom > adapter-rules.yaml

# 2. Append a rule for your series. This one serves it per pod under its own name.
cat >> adapter-rules.yaml <<'EOF'
- seriesQuery: 'inference_queue_depth{namespace!="",pod!=""}'
  metricsQuery: 'max(last_over_time(<<.Series>>{<<.LabelMatchers>>}[1m])) by (<<.GroupBy>>)'
  name:
    matches: "^inference_queue_depth$"
    as: "inference_queue_depth"
  resources:
    overrides:
      namespace: {resource: "namespace"}
      pod: {resource: "pod"}
EOF

# 3. Build the bundle with the series, the namespace, and the rule list.
aicr bundle -r recipe.yaml \
  --runtime-metrics-series inference_queue_depth \
  --runtime-metrics-namespace inference \
  --set-file prometheusadapter:rules.custom=adapter-rules.yaml \
  -o ./bundle
```

Another workload that exposes a series the bundle already keeps, and the
adapter already has a rule for, needs no new bundle, only a monitor in a
loaded namespace. A new series, or a new rule, needs a new bundle. The bundle
fails if either flag is set on a recipe with no runtime Prometheus server,
such as `ocp`, or when the `bundlers` filter of `/v1/bundle` leaves that
server out.

The filter matches metric names only. Whoever can create a monitor in a loaded
namespace can supply any kept series, the GPU series included, so treat that
permission as access to every HPA's input.

## Run:ai cluster

`runai-cluster` installs the cluster side of NVIDIA Run:ai 3.0 in the `runai`
namespace, from the open-source chart on NGC
(`https://helm.ngc.nvidia.com/nvidia/runai-oss`, no credentials). It is
selected by `--platform runai`, which today resolves for four coordinates:
`eks / h100 / ubuntu` and `gke / h100 / cos`, each for `training` and for
`inference`, all
[Preview](../integrator/recipe-development.md#preview-recipes). The Run:ai
control plane is not installed: the recipe registers the cluster with one you
already run ([#3302](https://github.com/NVIDIA/aicr/issues/3302) records that
decision).

**Per-cluster inputs.** The recipe is the same for every cluster; the
registration is not. The chart needs the control plane URL, the cluster UID the
control plane assigned when you created the cluster there, the FQDN the control
plane reaches this cluster at (`cluster.url`; the chart adds `https://`), and
the bootstrap token it issued for it. The first three go through `--set`; the
token expires
after two hours and is a credential, so declare it with `--dynamic`, which
moves the path out of `values.yaml` into the component's
`cluster-values.yaml` for you to fill in right before install:

```shell
CONTROL_PLANE_URL="https://tenant.run.ai"   # replace with your control plane URL
CLUSTER_UID="00000000-0000-0000-0000-000000000000"   # replace with the UID the control plane shows
CLUSTER_FQDN="cluster.example.com"   # replace with the FQDN the control plane reaches this cluster at
aicr bundle -r recipe.yaml \
  --set "runai:controlPlane.url=${CONTROL_PLANE_URL}" \
  --set "runai:cluster.uid=${CLUSTER_UID}" \
  --set "runai:cluster.url=${CLUSTER_FQDN}" \
  --dynamic runai:controlPlane.bootstrapToken \
  -o ./bundle
# then, on the machine that runs deploy.sh:
#   edit ./bundle/NNN-runai-cluster/cluster-values.yaml and set
#   controlPlane.bootstrapToken to a token minted minutes earlier
```

Mint a fresh token for every install and upgrade. Once you have written it
into `cluster-values.yaml`, that file holds the token at rest on the install
machine: protect it like a kubeconfig and clear the value after the release is
installed. Clearing the file does not remove the token from the cluster: Helm
stores the values of every revision in the release Secrets
(`sh.helm.release.v1.runai-cluster.v<N>` in the `runai` namespace), so the
token stays readable there to anyone who can read Secrets in that namespace.
Its two-hour expiry bounds the exposure; keep access to those Secrets as tight
as access to the kubeconfig.

The token is also visible in the cluster while the install runs. Each of the
six registration hook Jobs passes it in plain text as a container argument
(`--control-plane-bootstrap-token=...`), so anyone who can read Pods or Jobs
in the `runai` namespace can read it, which is often a wider group than can
read Secrets. The hooks run with `backoffLimit: 0` and are deleted only on
success, so a failed hook leaves its Job, token included, until the next
install or upgrade replaces it. Delete a failed hook Job once you have read
its logs.

The chart does not validate the four inputs: with any of them empty it
still renders every hook Job, with empty arguments, and its hooks handler
skips the control-plane-assisted install unless all four are set. AICR
validates them instead. The registry lists all four as `requiredValues`, so
`aicr bundle` fails naming whichever is missing, and the token is an
`installTimeSecretPaths` entry, so a value supplied with `--set` or in a
values file is rejected; see
[Required and install-time secret inputs](bundling.md#required-and-install-time-secret-inputs).
The component's `install.sh` also refuses to run while the token stub in
`cluster-values.yaml` has no value (`DRY_RUN_FLAG=--dry-run ./deploy.sh` skips that check).

Only the `helm` deployer may carry this component; `aicr bundle` rejects the
others. `helmfile` reads the file at apply time but has no stub check; the
rest would store the filled token at rest, and the GitOps ones would also
re-apply an expired token on every sync:

| Deployer | Where the filled token would end up |
|---|---|
| `flux` | a plaintext ConfigMap manifest |
| `fleet` | `cluster-values.yaml` committed to Git |
| `terraform` | Terraform state |
| `argocd-helm` | the Application's `helm.values` |

(`argocd` rejects `--dynamic` outright.)

**What the leaves change.** The chart bundles KAI Scheduler 0.18 through its
`kai-resource-management` subchart and its operator owns the scheduler's
configuration, so the Run:ai leaves set `overrides.enabled: false` on AICR's
`kai-scheduler` (the two ship the same CRDs and PriorityClasses). On a cluster
that already runs AICR's `kai-scheduler`, uninstall that release before
installing a Run:ai bundle. The `gang-scheduling` conformance check follows
the recipe: on these leaves it exercises Run:ai's scheduler
(`runai-scheduler` in the `runai` namespace) and runs its test pods in a
Run:ai Project namespace you name with `AICR_RUNAI_PROJECT_NAMESPACE` in the
shell running `aicr validate`. Create that Project in the control plane with
an explicit CPU and memory quota first (a Project without one gets zero and
nothing schedules) and no CPU or memory limit (the check's non-fitting group
asks for more CPU than the cluster has, and a limit makes the scheduler refuse
it on quota before gang scheduling applies); the check fails, rather than
skips, when the variable is unset or the namespace is not a Project namespace. The check does not copy
`--image-pull-secret` Secrets into the Project namespace, so a private probe
image needs a Secret of the same name already there; without it the check
fails with "gang test pods did not complete". The `nvsentinel-preflight`
mixin accepts `runai-cluster` as the provider of the PodGroup CRD its bundle
gate requires; compose `nvsentinel-preflight-runai` with it so that
`nvsentinel` installs after `runai-cluster` (see
[Preflight Checks](#preflight-checks)). Run:ai's support matrix covers Kubernetes 1.35 through 1.37,
and the leaves carry that floor.

**Inference leaves.** Run:ai serves models through three workload types, and
each runs on a controller Run:ai expects to find in the cluster. The two
inference leaves install all three; they do not install the training operator.

| Run:ai workload type | What it creates | Component |
|---|---|---|
| Distributed inference | `LeaderWorkerSet` | `lws` |
| Standard inference | Knative `Service` | `knative-operator`, `knative-serving` |
| NIM service | `NIMService` | `k8s-nim-operator` |

The Run:ai operator checks for the first two and publishes the result in its
dependency report, which is the quickest way to see whether Run:ai can use
what the recipe installed:

```shell
kubectl -n runai get configmap runai-public -o jsonpath='{.data.runai-public}' \
  | yq '.dependencies.optional | pick(["lws", "knative"])'
```

It reports `lws` available when the `LeaderWorkerSet` API answers and the
`lws-controller-manager` Deployment in `lws-system` has an available replica.
It reports `knative` available when it finds the Serving controller in
`knative-serving` and `config-features` enables
`kubernetes.podspec-schedulername` and `kubernetes.podspec-affinity`; the HPA
autoscaler and Kourier are listed as `components` below it. It does not look
for the NIM operator. Those names and namespaces are the ones the three
components use ([Enabling LWS](#enabling-lws),
[Enabling Knative Serving](#enabling-knative-serving)). `runai-cluster`
deploys after `lws` and `knative-serving`. For `lws` that means its controller
is up, so the first report shows it. For `knative-serving` it means only that
the `KnativeServing` resource has been applied: the install does not wait for
the Knative operator to roll Serving out, so the first report may still list
`knative` unavailable. Whatever is missing from the first report appears when
the operator next rewrites it, without a restart. `k8s-nim-operator` deploys
after `lws` because it decides when it starts whether to watch
`LeaderWorkerSet` objects.

The GKE leaf inherits `k8s-aibom` from `h100-gke-cos-inference` and can
install it before `lws`. The pinned k8s-aibom v1.7.1, like v1.7.0, starts
watching `LeaderWorkerSet` and `NIMService` when their CRDs are installed
after it starts, without a restart. A cluster moving from `h100-gke-cos-inference`
to the Run:ai leaf, where `lws` installs after the running controller,
therefore needs no restart. See the
[GKE LeaderWorkerSet late-install test](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/64bd720cf8be2a935c48ad3ae736ca076b551004/docs/evidence/v1.7.0-gke-late-install-leaderworkerset.md)
and the [GKE NIMService late-install test](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/cdf9b8bf8ca7daf1994e022cda27e35547086cc0/docs/evidence/v1.7.0-gke-late-install-nimservice.md).
The LeaderWorkerSet test used the then-pinned charts (k8s-aibom 1.7.0 and lws
0.10.0) on GKE without GPUs. Full Run:ai recipe deployment was outside its scope.

With k8s-aibom versions before v1.7.0, restart the controller once after
`k8s-nim-operator` and `lws` are ready if either CRD was installed after
k8s-aibom started. This applies to fresh installs and migrations:

```bash
kubectl rollout restart deployment/k8s-aibom -n k8s-aibom-system
```

Workloads are scheduled by `runai-scheduler`. The control plane writes that
name into the `LeaderWorkerSet`, Knative `Service` and `NIMService` it
creates. For objects created any other way, Run:ai's pod webhook sets it on
every pod in a Project namespace while the Project enforces Run:ai's
scheduler, which Run:ai documents as the default; outside a Project namespace
nothing routes a pod to Run:ai.

The NIM operator's admission webhook is off on these leaves, through an
override on the `k8s-nim-operator` `componentRef`
(`operator.admissionController.enabled: false`). Run:ai 3.0.26 composes every
NIM service with `metrics.enabled: true` and an empty `serviceMonitor`, and the
webhook rejects that object (`serviceMonitor: Required value`). With the
webhook on, Run:ai accepts the request, the `NIMService` is never created, and
Run:ai lists the workload as failed with the webhook's message. The operator's
controller accepts the same object and builds the `ServiceMonitor` itself. The
cost: an invalid `NIMService` or `NIMCache` is not refused when it is applied
and fails later, in the controller. A `NIMService` applied with `kubectl` works
with the webhook on or off. To keep the webhook and create NIM services with
`kubectl` only, set `--set nimoperator:operator.admissionController.enabled=true`
at bundle time.

What the first cut leaves out:

- **External access.** No domain is configured, so Knative Services get
  cluster-local URLs (`http://<name>.<namespace>.svc.cluster.local`), and
  Run:ai's report lists `external-config-domain` below Kourier as unavailable.
  External URLs need an inference domain, its certificate, and a route from an
  ingress controller or Gateway to the Kourier Service.
- **Dynamo.** The leaves install no `dynamo-platform`, so the
  `inference-perf` check, which drives Dynamo, is not declared on them. Nor
  is `robust-controller`, which validates only `kubeflow-trainer` or
  `dynamo-platform` and could only skip here. `robust_controller` is a CNCF
  MUST, so `aicr validate --cncf-submission` refuses these leaves at
  pre-flight; a plain `aicr validate` logs the gap and runs.
- **One optional Knative flag.** Below `knative`, Run:ai's report lists
  `multi-container-probing` as unavailable: the recipe does not enable it in
  `config-features`, and neither Run:ai's installer nor its install guide
  does. Run:ai marks it optional, so `knative` itself stays available. The
  recipe does enable `kubernetes.podspec-nodeselector`, which Run:ai also
  marks optional but needs for a standard inference workload that sets a node
  type. The report lists that flag as available; a workload that sets a node
  type has not been run.
- **A UAT lane.** The UAT runner's step for these leaves, `runai-serve`,
  creates a small `LeaderWorkerSet` and Knative `Service` in a Run:ai Project
  and asserts that `runai-scheduler` bound their pods as one pod group each.
  No UAT lane has a Run:ai control plane, so the step runs by hand against a
  cluster that does; see [UAT](../contributor/uat.md#the-runai-inference-cuj).

What has run, all by hand on GKE under Run:ai 3.0.26:

- **The components, added to a cluster where `runai-cluster` was already
  running.** Run:ai's report then showed `lws` and `knative` available. The
  `runai-serve` step passed. A standard inference workload submitted through
  the control plane became a Knative `Service` that `runai-scheduler`
  scheduled, answered on its cluster-local URL and scaled to zero. A
  distributed inference workload became a `LeaderWorkerSet` whose three pods
  `runai-scheduler` bound as one pod group.
- **The GKE leaf, installed in one pass from its own bundle.** `RunaiConfig`
  reached Available and the deployment checks passed. A `NIMService` applied
  with `kubectl` in a Project namespace was scheduled by `runai-scheduler`,
  listed by Run:ai as running, and answered a request. A multi-node
  `NIMService` applied the same way became a `LeaderWorkerSet` that reached
  Available.
- **A NIM service submitted through Run:ai's API,** once the NIM operator's
  admission webhook was turned off on that cluster, for the reason given
  above. Its pod was bound by `runai-scheduler` and the model answered.
- **The GKE leaf, installed in one pass with the NIM operator's admission
  webhook already off.** `RunaiConfig` reached Available, Run:ai's report
  showed `lws` and `knative` available, the deployment checks passed, the
  conformance checks passed except `robust-controller`, which skips because
  the leaf has neither `kubeflow-trainer` nor `dynamo-platform` (both Run:ai
  inference leaves have since dropped that check), and the `runai-serve` step
  passed. No NIM service was created on that install.

On that GKE cluster every NIM container also needed `/usr/local/nvidia/lib64`
on `LD_LIBRARY_PATH` to find the GPU driver GKE installs, with or without
Run:ai.

Not run: a NIM service on an install with the webhook already off, a
multi-node NIM service created through Run:ai, Run:ai's UI, and anything on
EKS.

The NIM operator installs into `nvidia-nim`, as on every AICR recipe; Run:ai's
own installer uses `nim-operator`. Serving 1.23 refuses to start below
Kubernetes 1.34, which the leaves' 1.35 floor already excludes.

**NVSentinel quarantine.** Run:ai runs two DaemonSets on GPU nodes,
`gpu-fractioning-fractiond` and `gpu-fractioning-mpsd`, and reports the
cluster's GPU stack unavailable while either has a pod that is expected on a
node and not ready; the control plane can then show the whole cluster
**Disconnected**. Cordoning the node does not help, because a DaemonSet pod
tolerates the cordon. Run:ai's
[cluster troubleshooting page](https://docs.nvidia.com/run-ai/self-hosted/documentation/installation-and-configuration/operate/clusters)
documents a taint for this case, `runai/gpu-fault=true:NoSchedule`: the two
DaemonSets tolerate only `nvidia.com/gpu`, so Kubernetes stops expecting them
on a node that carries it. It recomputes that count the next time one of the
DaemonSet's pods changes state: a pod that keeps failing drops out within
about a minute, and a node whose pods are healthy keeps its place until one of
them changes. All four Run:ai leaves, training and inference, have NVSentinel
apply that taint.
Every `fault-quarantine` rule set that cordons a node also taints it, and
`fault-quarantine` removes the taint together with the cordon once every fault
on the node has recovered. Nothing is tainted as shipped: the rule sets take
effect when you compose [`nvsentinel-quarantine`](#graded-remediation).
`nvsentinel-observe` cordons and taints nothing; it writes the quarantine it
would have made to the node's annotations and logs it.

- **What the leaves set.** `fault-quarantine.ruleSets` on `nvsentinel`, which
  is the chart's whole list with the taint added (Helm replaces lists, so
  restate the whole list if you override it); a `runai/gpu-fault` toleration
  on the GPU Operator's `daemonsets.tolerations`, because an operand that does
  not tolerate a `NoSchedule` taint is left misscheduled and the operator then
  stops every driver upgrade; and
  `kai-resource-management.kai-scheduler.gpu-fractioning.daemonTolerations` on
  `runai-cluster`, written out at the chart's default. Do not add a
  tolerate-all entry there: the taint works only while those two DaemonSets do
  not tolerate it.
- **Only where those two DaemonSets run.** They tolerate `nvidia.com/gpu` and
  nothing else, and `--accelerated-node-toleration` does not reach
  `kai-resource-management.kai-scheduler.gpu-fractioning.daemonTolerations`.
  On a fleet whose GPU nodes carry a different taint they have no pod on any
  GPU node (`GpuFractioningConfig` reports `NoTargetNodes`), and the taint is
  applied and lifted with nothing to act on. For them to run there, add that
  fleet's taint to
  `kai-resource-management.kai-scheduler.gpu-fractioning.daemonTolerations`,
  beside the shipped `nvidia.com/gpu` entry: Helm replaces lists, so an
  override that names only the new taint drops the shipped one.
- **Leave the taint to NVSentinel while it holds the node.** Removing it by
  hand, or uncordoning the node, ends the quarantine: `fault-quarantine` stops
  tracking the node and cancels the pending drain, and whichever of the cordon
  and the taint you did not remove stays until you remove it too.
- **Returning a node to service by hand.** A manual uncordon keeps the taint
  and deletes the node's `quarantineHealthEventAppliedTaints` annotation, the
  only record of who applied it. A `runai/gpu-fault` that you or Run:ai's
  manual steps applied marks a fault NVSentinel does not track, and NVSentinel
  records one that was on the node before its own fault as
  `"preExisting": true` and never removes it. Take these steps in order:
  1. Confirm the node is safe to return to service, then save the record:
     `kubectl get node <node> -o jsonpath='{.metadata.annotations.quarantineHealthEventAppliedTaints}'`.
  2. Uncordon the node: `kubectl uncordon <node>`.
  3. Remove the taint with
     `kubectl taint node <node> runai/gpu-fault:NoSchedule-` only if the saved
     record has an entry with `"key": "runai/gpu-fault"`, `"value": "true"`,
     `"effect": "NoSchedule"` and `"preExisting": false`. Naming the effect
     leaves a taint with the same key and another effect alone.

  Keep the taint when the annotation was missing, has no such entry, or marks
  it `"preExisting": true`. Its owner is then someone other than NVSentinel,
  or unknown, and the node stays closed to new work until whoever applied the
  taint has repaired that fault.
- **Pods already on the node stay.** `NoSchedule` evicts nothing, and
  `node-drainer` does not delete DaemonSet pods. A Run:ai pod stuck on the
  node stops counting against the cluster once the count is recomputed, but it
  is still there. Delete it as Run:ai's page describes: a pod that is stuck
  without changing state does not prompt that recomputation, and deleting it
  does.
- **Only faults NVSentinel acts on.** A node stuck in GPU Operator validation
  that raises no fatal health event is not quarantined, so the manual steps on
  Run:ai's page still apply to it.
- **Not with `nvsentinel-remediation` yet.** Its post-reboot validation hands
  the node to `lifecycle-manager`, which lifts only the taints listed under
  `lifecycle-manager.config.schedulingGate.taints`, and the chart's test Job
  template writes a listed value unquoted, so `true` reaches the API server as
  a boolean and the Job is rejected. With that template, `aicr bundle` refuses
  the combination on the EKS leaf, and the error names the taint. A
  `lifecycle-manager.config.templates` override that quotes the value is
  accepted, with a warning that the custom template is unverified, once
  `schedulingGate.taints` lists two taints with `remove: true`:
  `runai/gpu-fault=true:NoSchedule` and the NVCRE certification taint
  `nvsentinel.dgxc.nvidia.com/nvcre-cert-failed=true:NoSchedule`. The leaves
  restate the whole `fault-quarantine.ruleSets` list, so the bundle requires
  the NVCRE taint to be released although its monitor is off (see **After a
  reboot** under [Node Validation](#node-validation)). On the GKE COS leaf an
  earlier check refuses the bundle first, because janitor's GPU reset does not
  support GKE's
  managed driver install, so that error does not name the taint.

**Kubeflow Training Operator.** Run:ai submits distributed training as
`kubeflow.org/v1` jobs (PyTorchJob, TFJob, XGBoostJob, JAXJob), so
both training leaves also install `kubeflow-training-operator`, the Kubeflow Training
Operator v1 at v1.9.4, into the `kubeflow` namespace as Deployment
`training-operator`. Those two names are fixed: the Run:ai operator looks the
Deployment up there to report each framework usable, and it reads the
Deployment's image tag to learn the operator's version through a tag-to-version
map the chart renders as a ConfigMap. Upstream tags the image by commit, and
chart 3.0.26 knows tags only up to 1.9.3, so
`components/runai-cluster/values.yaml` adds the 1.9.4 entries
(`trainingOperatorImageTags`, keyed by the image tag and, because the operator
reads whatever follows the reference's last colon, by the hex of the digest
AICR pins) and keeps `operands.trainingOperator.enabled`
on, which renders that ConfigMap and has the operator create a ServiceMonitor
for the training operator's metrics Service; it installs no operator of its
own. `runai-cluster` depends on the training operator so the first reconcile
finds it. This is the v1 API, not Kubeflow Trainer v2 (`kubeflow-trainer`,
`trainer.kubeflow.org`), which Run:ai does not speak: the two operators
install different CRD groups and differently named objects in the same
namespace, so nothing collides, but no recipe installs both (`--platform`
takes one value) and the combination is not qualified. The operator's
webhook certificate is self-managed, so cert-manager is not a dependency.
Upstream ships v1 only as Kustomize; the manifests are vendored from tag
v1.9.4 with the image pinned by digest. The CRDs are vendored with their
`description` fields removed: they are 60% of the 3.7 MB of CRD YAML, and with
them the component's Helm release record exceeds the apiserver's 1 MiB object
limit, so the install fails (observed on GKE); schema and validation are
unchanged, only `kubectl explain` loses its text. MPIJob v1 is left out, the
way Run:ai's [prerequisites page](https://docs.nvidia.com/run-ai/self-hosted/documentation/installation-and-configuration/install/manual-helm/prerequisites-and-features)
configures the operator: the Deployment passes `--enable-scheme` for TFJob,
PyTorchJob, XGBoostJob, PaddleJob and JAXJob only, and `mpijobs.kubeflow.org`
is not installed, because Run:ai runs MPI through MPI Operator v2
(`kubeflow.org/v2beta1`), whose CRD has the same name. The training leaves
install MPI Operator v2 as its own component; see **MPI Operator** below. The
component's health check
asserts the five `kubeflow.org` CRDs are Established, the Deployment has
rolled out, the webhook serving certificate was written, and the CA is
injected into all five webhooks.

**An image no AICR value relocates.** The operator adds an `init-pytorch`
init container to the workers of every PyTorchJob that has a Master replica.
The reference to its image is compiled into the operator. The component's
`images.yaml` declares it, so `aicr mirror list` reports it, but on a cluster
without access to that image's registry the nodes' container runtime must also
redirect the registry to the mirror. See
[Explicit vs. implicit images](https://github.com/NVIDIA/aicr/blob/main/docs/user/container-images.md#explicit-vs-implicit-images).

**Uninstalling the Training Operator.** The five CRDs carry
`helm.sh/resource-policy: keep` and
`argocd.argoproj.io/sync-options: Delete=false,Prune=false`. Uninstalling the
`kubeflow-training-operator` release, or deleting its Argo CD Application with
cascade as step 2 of the
[k8s-aibom uninstall](#k8s-aibom-upgrade-uninstall-and-troubleshooting) shows,
therefore removes the operator and leaves the CRDs, and with them every
`kubeflow.org/v1` job in the cluster. Nothing reconciles those jobs until an
operator runs again; a reinstall takes the kept CRDs back into the release.
Dropping the component from the recipe and redeploying removes nothing under
`helm` and `helmfile`. The operator and its five webhooks keep running until
`helm uninstall kubeflow-training-operator -n kubeflow`. Under `argocd` and
`argocd-helm` they keep running too, unless the installed bundle was built with
`--argocd-cascade-delete`, so delete the Application as above before you drop the
component. To remove the API for good, delete the CRDs yourself after the
uninstall, which deletes every job of those kinds:
`kubectl delete crd jaxjobs.kubeflow.org paddlejobs.kubeflow.org pytorchjobs.kubeflow.org tfjobs.kubeflow.org xgboostjobs.kubeflow.org`.

**A cluster that already runs Training Operator v1.** An operator installed
the way Run:ai's prerequisites page describes, from the upstream manifests with
`kubectl`, uses the same namespace and the same object names. Helm refuses to
install over objects it does not own, so a Helm-based deployer stops with
`invalid ownership metadata`. Do not clear the way by deleting the upstream
manifests (`kubectl delete -k`): that deletes the CRDs and every training job
with them. Hand the existing objects to the release instead, then deploy the
bundle. Existing jobs are kept, and the operator restarts once with AICR's
settings:

```bash
adopt() {
  kubectl label --overwrite "$@" app.kubernetes.io/managed-by=Helm
  kubectl annotate --overwrite "$@" \
    meta.helm.sh/release-name=kubeflow-training-operator \
    meta.helm.sh/release-namespace=kubeflow
}
adopt crd jaxjobs.kubeflow.org paddlejobs.kubeflow.org pytorchjobs.kubeflow.org \
  tfjobs.kubeflow.org xgboostjobs.kubeflow.org
adopt clusterrole,clusterrolebinding training-operator
adopt validatingwebhookconfiguration validator.training-operator.kubeflow.org
adopt -n kubeflow serviceaccount,service,deployment training-operator
adopt -n kubeflow secret training-operator-webhook-cert
```

An existing `mpijobs.kubeflow.org` CRD is not part of the release and stays
as it is. Two operators define a CRD with that name, so check which one the
cluster has before touching it:

```bash
kubectl get crd mpijobs.kubeflow.org -o jsonpath='{.spec.versions[?(@.served==true)].name}'
```

- `v2beta1`: the CRD is MPI Operator v2's, the one Run:ai runs MPI through.
  Keep it. Deleting it deletes every `v2beta1` MPIJob in the cluster.
- `v1` only: the CRD is Training Operator v1's. With the v1 MPI scheme off
  nothing reconciles its jobs any more. Replacing it is a migration to MPI
  Operator v2, not cleanup: Run:ai's page has you delete this CRD and then
  install MPI Operator v2, and deleting it deletes every existing `v1` MPIJob.
  Do it only once those jobs have finished or are no longer needed. The
  leaves' `mpi-operator` component does not do it for you: Helm refuses to
  install its `v2beta1` CRD over one it does not own, so the bundle stops at
  that component, and its health check fails while the CRD serves `v1` only.

**MPI Operator.** Run:ai runs MPI workloads as `kubeflow.org/v2beta1` MPIJobs,
which need the Kubeflow MPI Operator (MPI v2) next to the Training Operator,
so both training leaves also install `mpi-operator`: MPI Operator v0.8.2, the version
Run:ai 3.0's installer pins inside the 0.6.0 to 0.8.2 its support matrix
lists. Upstream publishes one
manifest and no chart, so `deploy/v2beta1/mpi-operator.yaml` is vendored from
tag v0.8.2: the `mpijobs.kubeflow.org` CRD, the RBAC, and the Deployment
`mpi-operator` in the `mpi-operator` namespace. Those two names are fixed. The
Run:ai operator reports MPI available when a Deployment whose name matches
`mpi.*operator` exists in exactly one namespace and kind `MPIJob` is served at
`kubeflow.org/v2beta1`, and it decides whether MPI workloads can be suspended,
which the control plane requires before it stops one, from the image of the
Deployment `mpi-operator/mpi-operator`. `runai-cluster` depends on the
component so the first reconcile finds it (the operator re-reads all of this
every 30 seconds in any case). Nothing is needed in
`components/runai-cluster/values.yaml`: Run:ai keeps no tag-to-version map for
this operator. It takes the version from the text after
the image reference's last colon and accepts 0.4 or later. AICR pins the image
by digest, so that text is the digest's hex and not `0.8.2`. The pinned digest
reads as a version above 0.4 only because its hex starts with digits followed
by a letter; a digest whose hex starts with a letter, or whose leading digits
are all zeros, would report MPI workloads not suspendable.
`TestMPIOperatorImageReadableByRunai` holds every re-vendor to a digest Run:ai
accepts. Four more differences from upstream:
the image names `docker.io`, which upstream leaves implied; the container
requests CPU and memory; it passes `--monitoring-port=8081`, which
upstream leaves off, because the Run:ai operator always creates a PodMonitor
that scrapes the operator's pods on that port; and the operator's ClusterRole
also grants `update` on `batch` `jobs/status`. Without that last rule a
suspended MPIJob never resumes: from v0.8.0 the controller updates the
launcher Job's status when it resumes one, the ClusterRole upstream ships at
v0.8.0 and v0.8.2 does not allow it, the launcher stays suspended, and under
gang scheduling the workers then wait for it. Run:ai's Stop and Run on an MPI
workload are that suspend and resume. Upstream added the rule on `master`
after v0.8.2. The operator has no admission
webhook and no Service, so cert-manager is not a dependency. The CRD keeps its
descriptions and carries `helm.sh/resource-policy: keep` and
`argocd.argoproj.io/sync-options: Delete=false,Prune=false`: uninstalling the
`mpi-operator` release removes the operator and leaves the CRD and every
MPIJob, and nothing reconciles them until an operator runs again. The health
check asserts that the CRD is Established and serves `v2beta1`, that the
Deployment has rolled out, and that the operator holds its leader-election
Lease. Checked on GKE with Run:ai 3.0.26 on both sides: Run:ai reports MPI
available and suspendable, an MPIJob in a Project namespace gets one PodGroup
for the launcher and workers and is placed by `runai-scheduler`, Stop and Run
on a workload submitted through Run:ai suspend and resume it, and Run:ai's
Prometheus scrapes the operator.

**Open MPI 5 images need the hostfile named.** The operator writes the worker
list to `/etc/mpi/hostfile` and points Open MPI at it through
`OMPI_MCA_orte_default_hostfile`, a variable Open MPI 5 no longer reads. With
an Open MPI 5 image, upstream's own `mpioperator/mpi-pi:openmpi` among them,
`mpirun -n 2 ...` therefore starts every rank in the launcher pod and reports
success. Pass the file, `mpirun --hostfile /etc/mpi/hostfile -n 2 ...`, or
set `PRTE_MCA_prte_default_hostfile=/etc/mpi/hostfile` on the launcher, and
the ranks start on the workers.

**A cluster that already runs MPI Operator v2.** An operator installed the way
Run:ai's prerequisites page describes, from the upstream manifest with
`kubectl`, uses the same namespace and the same object names, at any version
from 0.6.0 on. Helm refuses to install over objects it does not own, so a
Helm-based deployer stops at `mpi-operator` with `invalid ownership metadata`.
Do not clear the way by deleting the upstream manifest (`kubectl delete -f`):
that deletes the CRD and every MPIJob with it. Hand the existing objects to
the release instead, then deploy the bundle. Existing MPIJobs are kept, and
the operator restarts once with AICR's settings:

```bash
adopt() {
  kubectl label --overwrite "$@" app.kubernetes.io/managed-by=Helm
  kubectl annotate --overwrite "$@" \
    meta.helm.sh/release-name=mpi-operator \
    meta.helm.sh/release-namespace=mpi-operator
}
adopt crd mpijobs.kubeflow.org
adopt clusterrole kubeflow-mpijobs-admin kubeflow-mpijobs-edit \
  kubeflow-mpijobs-view mpi-operator
adopt clusterrolebinding mpi-operator
adopt -n mpi-operator serviceaccount,deployment mpi-operator
```

Check the CRD first with the command above: only a CRD that serves `v2beta1`
is this operator's. The Deployment's selector is the same in upstream 0.6.0
and 0.8.2, so the release updates it in place; running MPIJobs and their pods
are not touched.

**Prerequisites the health check expects.** The check asserts the
`RunaiConfig` the install creates from the control plane's configuration
reports `Deployed`, `Available` and `DependenciesFulfilled`, and that the
operator Deployments and the agent and `cluster-sync` operands are available.
`DependenciesFulfilled` is the Run:ai operator's own verdict on its
prerequisites: the GPU Operator, a Prometheus Operator at the version Run:ai
requires (kube-prometheus-stack 88.6.5 or later, which AICR's stack-wide pin
now meets), and an ingress controller or Gateway API implementation
with the two TLS Secrets Run:ai documents in the `runai` namespace. Until the
recipe ships those, the check fails on a bare training base; that is the
intended fail-closed shape, not a flake. Run:ai's pre-install hook labels the
`runai` namespace `pod-security.kubernetes.io/enforce=privileged` itself.

## Adding Components

New components are added declaratively in `recipes/registry.yaml` — no Go code required. See the [Contributing Guide](https://github.com/NVIDIA/aicr/blob/main/CONTRIBUTING.md) and [Components](../contributor/component.md) docs for details.

## Topology-aware scheduling with Kueue and Topograph

Kueue topology-aware scheduling (TAS) is on by default in the shipped Kueue (0.20.11) but only reads node labels; it does not create them. The `platform=kueue` leaves install [Topograph](https://github.com/dsx-ai-factory/topograph) with the `k8s` engine to write the labels, and wire Kueue's `Topology` and `ResourceFlavor` to them. Recipes without `--platform kueue` are unchanged. `platform` takes a single value, so these leaves cannot be combined with `--platform kubeflow`: there is no recipe that installs Kubeflow Trainer together with Kueue TAS. Kueue itself can queue `TrainJob`s (Trainer v2.3 or later, `trainer.kubeflow.org/trainjob` is already enabled in the shipped Kueue config), but topology-aware placement of `TrainJob`s is not covered by Kueue's TrainJob documentation and has not been verified here.

| Leaf | Provider | Topology levels (widest first) |
|------|----------|--------------------------------|
| `h100-kind-training-kueue` | `dra` (reads `nvidia.com/gpu.clique`) | `accelerator.topograph.run/domain`, `kubernetes.io/hostname` |
| `h100-gke-cos-training-kueue` | `gcp` | `tier-2`, `tier-1`, `tier-0`, `kubernetes.io/hostname` |
| `h100-eks-ubuntu-training-kueue` | `aws` | `tier-2`, `tier-1`, `tier-0`, `kubernetes.io/hostname` |

A `Topology` has a fixed level list while Topograph's fabric depth varies per cluster, so each leaf ships the `Topology` (`topology-accelerator.yaml` or `topology-tiers-3.yaml`) matching its provider. A node missing any level label is not usable by TAS. The GKE depth follows the provider docs and has not yet been confirmed against a live cluster.

The leaves ship a `tas-flavor` (`topologyName`, `nvidia.com/gpu.present: "true"` node selector, `nvidia.com/gpu` toleration) and a ClusterQueue backed by it; `default-flavor` stays topology-free. Overriding `manifestFiles` also replaces the health check (inline `healthCheckAsserts`), which asserts the `topologies.kueue.x-k8s.io` CRD, the `Topology` and `tas-flavor`, and an `Active` ClusterQueue — never node labels, because Topograph labels nodes asynchronously after install.

**Kind:** there is no cloud topology API, so the `dra` provider reads each node's existing `nvidia.com/gpu.clique` label and the `k8s` engine publishes it as `accelerator.topograph.run/domain`. The provider also needs the `topograph.run/instance` (the node's own name) and `topograph.run/region` (any consistent value) node annotations: the leaf sets `nodeDataBroker.enabled: false`, so nothing in the recipe writes them, and without them Topograph answers `502 no matching nodes found`, writes no domain labels, and TAS admits nothing while the health checks still pass. The simulated-GPU cluster built by `tests/uat/kind/bootstrap-cluster.sh` (through `setup-gpu-sim.sh`, which holds the labelling code) sets the clique label and both annotations on its four workers (two cliques of two); a stock Kind cluster has none of them. Nodes without the label, such as the control plane, are not TAS-eligible. The chart's `test` provider cannot be used here: it replays only a built-in model by bare file name, not one naming this cluster's real nodes. The external [`kind-tas-dranet`](#topograph-with-dranet-external-recipe) overlay uses it with the built-in `tas-lab-multitier.yaml` model (not `tas-lab.yaml`, which has no NVLink domains) and a matching `tas-lab` cluster instead.

**IAM:** cloud providers call the provider's topology API.

- GKE: grant the Topograph ServiceAccount `roles/compute.viewer` (`compute.instances.list`), for example through Workload Identity (`iam.gke.io/gcp-service-account` annotation on `serviceAccount.annotations`).
- EKS: grant `ec2:DescribeInstanceTopology` through IRSA or EKS Pod Identity.

Without access no labels are written and TAS admits nothing.

Verify the labels, then submit a Job that must land inside one domain. On GKE and EKS every `Topology` level must be present on the GPU nodes (a node missing one is not TAS-eligible); on Kind check `accelerator.topograph.run/domain` instead:

```bash
# GKE / EKS
kubectl get nodes -L fabric.topograph.run/tier-0,fabric.topograph.run/tier-1,fabric.topograph.run/tier-2
# Kind
kubectl get nodes -L accelerator.topograph.run/domain
```

```yaml
apiVersion: batch/v1
kind: Job
metadata:
  generateName: tas-sample-
  namespace: default
  labels:
    kueue.x-k8s.io/queue-name: default
spec:
  parallelism: 2
  completions: 2
  completionMode: Indexed
  suspend: true
  template:
    metadata:
      annotations:
        kueue.x-k8s.io/podset-required-topology: fabric.topograph.run/tier-0
    spec:
      restartPolicy: Never
      containers:
        - name: main
          image: docker.io/library/busybox:1.37
          command: ["sleep", "30"]
          resources:
            requests:
              cpu: "1"
              nvidia.com/gpu: "1"
            limits:
              nvidia.com/gpu: "1"
```

The admitted Workload records the placement in `status.admission.podSetAssignments[].topologyAssignment`.

The annotation value must be one of the leaf's `Topology` levels: use `accelerator.topograph.run/domain` on the Kind leaf, and `fabric.topograph.run/tier-0` (or a wider tier) on GKE and EKS. `Topology.spec.levels` is immutable in Kueue, so changing a leaf's levels on a running cluster needs the old objects removed first: delete the LocalQueue, ClusterQueue, `tas-flavor` and `tas-topology` (uninstalling the release leaves them behind), then reinstall the `kueue-post` release.

`tas-flavor` tolerates only the `nvidia.com/gpu` taint, and Kueue injects flavor tolerations only. If your GPU nodes carry another taint (a managed node group labeled `nodeGroup=gpu:NoSchedule`, for example), the Workload is admitted but its pods stay `Pending`; add a matching toleration to the Job's pod template. Check with `kubectl describe node <gpu-node> | grep Taints`.

**Automated verification (Kind):** `tests/uat/kind/verify-kueue-tas.sh` runs the same check against the `aicr-uat-slurm` cluster. It submits a Job sized so no single node can hold it (forcing a spread across nodes) and asserts every pod landed in one Topograph domain from the pods' own `spec.nodeName` and the nodes' `accelerator.topograph.run/domain` labels — never from Kueue's own `topologyAssignment`, so the check cannot pass merely because Kueue says so. It then submits a Job sized so no single domain can hold it and asserts Kueue's `QuotaReserved` condition stays `False`: without this negative control, a passing positive check could mean TAS is unconstrained rather than working, since an unconstrained Job can also land in one domain by coincidence. `tests/uat/kind/verify-kueue-tas_test.sh` covers the pod-to-domain derivation hermetically, with no cluster, and runs under `make test-shell`.

## Topograph with DRANET (external recipe)

`examples/tas-dranet` is an opt-in `--data` tree (not part of the embedded catalog, so default recipes are unchanged) that combines Topograph's node labels with DRANET's per-pod RDMA NIC allocation. Topograph writes node labels (the hardware overlay's `dra` provider writes only `accelerator.topograph.run/domain`, the NVLink domain, with no `fabric.topograph.run/tier-N` switch tiers); DRANET allocates one NIC per pod through `ResourceClaim`s. A workload joins the two in the scheduler: a `PodGroup` topology constraint (`accelerator.topograph.run/domain`) plus a claim on the `mlnx-cx9` DeviceClass. They do not interact directly. Both overlays use the same demo workload (`workload/tas-dranet-demo.yaml`): a `PodGroup` of four pods, each with its own `mlnx-cx9` claim.

| Overlay | `platform` | Provider | Purpose |
|---------|------------|----------|---------|
| `vera-rubin-nvl72-rke2-ubuntu-training-tas-dranet` | `tas-dranet` | `dra` (reads `nvidia.com/gpu.clique`) | Real hardware; DRANET comes from the Vera Rubin RKE2 base leaf. The `dra` provider yields the NVLink domain label from `nvidia.com/gpu.clique` (set by GPU Feature Discovery on MNNVL nodes), not fabric tiers; check the label before relying on it (`kubectl get nodes -L nvidia.com/gpu.clique,accelerator.topograph.run/domain`). |
| `kind-tas-dranet` | `tas-dranet-sim` | `test` (built-in `tas-lab-multitier.yaml` model) | Local test on a `tas-lab` Kind cluster (four workers; NVLink domains `nvl-a` on workers 1-2, `nvl-b` on worker 3, `nvl-c` on worker 4). DRANET is replaced by one fake `dra.net` ResourceSlice per worker with two devices each, so only `nvl-a` can hold the demo gang. It proves scheduling and the topology constraint, not NIC injection. |

Both overlays require Kubernetes `>= 1.37.0`. The `PodGroup` topology constraint is alpha (KEP-5732) and needs the `GenericWorkload` and `TopologyAwareWorkloadScheduling` feature gates and `scheduling.k8s.io/v1beta1`; the recipe does not verify the gates. The recipe has not been validated on hardware. Credentials for cloud or NetQ providers come from a Secret or workload identity, never the repository. For InfiniBand on Kubernetes, `infiniband-k8s` needs no credentials but needs a privileged node-data-broker and makes the chart grant the Topograph API server's ServiceAccount cluster-wide `pods/exec` `create` (a compromised Topograph pod could exec into any pod); with `accelerator.source: nvidia-smi` the chart also grants it to the node-data-broker's ServiceAccount on every accelerated node. `infiniband-bm` is not an option for this leaf: it needs SSH keys with passwordless sudo on every node plus `pdsh`, which the stock image lacks. Topograph 1.3.0 has no UFM provider. See the [README](https://github.com/NVIDIA/aicr/blob/main/examples/tas-dranet/README.md) for commands.

## Upgrade Notes

Migration steps when upgrading from a prior AICR-generated bundle to a newer one that changes how a component delivers its Kubernetes resources.

A generated recipe is a point-in-time artifact of the AICR binary that produced it: the embedded registry, overlays, manifest paths, and chart pins are part of that binary's surface. When upgrading AICR, regenerate the recipe from scratch with the new binary (`aicr recipe ...`) before re-bundling. `aicr bundle --recipe <old-file>` against a newer binary may fail if the saved recipe references manifest paths the new release has moved or removed (see [Bundle Generation Fails](cli-reference.md#bundle-generation-fails) for the specific error).

**Regenerating also re-derives each component's namespace.** The namespace comes from the registry in the binary doing the regenerating, so if a component's default namespace moved between two AICR releases, the new recipe names the new one. Helm cannot move a release between namespaces, so the resulting bundle installs a second copy of the component beside the one already running. Pass `aicr recipe --inherit-from <prior recipe or bundle directory> --inherit=namespace` to preserve populated namespaces while using the new release's chart, source, kustomize path, manifest files and pre-manifest files. Omitting `--inherit`, or setting it to `all`, also restores those identity fields from the prior artifact. A component whose deployment type changed always keeps only its namespace. Empty prior fields leave the current registry defaults unchanged. `--inherit-from` does not compare the artifact with the live deployment, so supply the recipe or bundle directory that matches the deployed release. Then run [`aicr upgrade-check`](upgrading.md#when-a-component-moves-namespace) to review the remaining changes before deployment.

### Slinky Slurm on Argo CD

Both Argo CD deployers keep server-side apply (`ServerSideApply=true`) but use
client-side comparison (`ServerSideDiff=false`) for the `slinky-slurm` child
Application. Argo CD renders the chart without Helm `lookup`, so it generates
new Slurm and JWT keys on each render. The Application preserves existing
immutable Secret data during comparison and sync.

To recover an existing Application stuck in `ComparisonError` on Argo CD 3.6:

1. Regenerate and publish the fixed bundle. Leave the live Slurm and JWT
   Secrets in place throughout the rollout.
2. If a parent Argo CD Application manages the bundle, update its source
   `targetRevision` in the configuration that owns it to the Git ref, chart
   version, or OCI tag containing the fix. If the root was installed directly
   with Helm, upgrade that release to the fixed bundle chart.
3. After reconciliation, verify that the live `slinky-slurm` child Application
   has `ServerSideDiff=false` in its compare-options annotation,
   `RespectIgnoreDifferences=true` in its sync options, and no
   `ComparisonError` condition.

**Sync changes that only remove fields manually.** Client-side comparison applies
to every resource in the child Application, not just Secrets. On Argo CD 3.6.4,
it falls back to a two-way diff for objects without a last-applied annotation,
as is typical with server-side apply. If a bundle only removes a field (for
example, a `controller.extraConfMap` key), the Application can stay `Synced`
while the live resource still has the old value. Publish the bundle, update
any pinned revision to point at it, then run `argocd app sync <app>` using the
generated child Application name (including any prefix). Check the affected
fields on the live resources: server-side apply may retain fields owned by
another field manager.

### `gpu-operator`: `dcgm-exporter` ConfigMap moved into the main release

Earlier bundles shipped the `dcgm-exporter` ConfigMap as a post-manifest in a separate Helm release named `gpu-operator-post`. The in-cluster ConfigMap therefore carries ownership annotations pointing at that release:

```yaml
meta.helm.sh/release-name: gpu-operator-post
meta.helm.sh/release-namespace: gpu-operator
```

Newer bundles render the ConfigMap directly from the main `gpu-operator` chart's `dcgmExporter.config.data` values. On upgrade, Helm 3 refuses to claim the existing ConfigMap because its annotations point at a different release:

```text
Error: ConfigMap "dcgm-exporter" in namespace "gpu-operator" exists and cannot be
imported into the current release: invalid ownership metadata; annotation
validation error: key "meta.helm.sh/release-name" must equal "gpu-operator":
current value is "gpu-operator-post"
```

Fresh installs are not affected. To migrate an existing cluster, remove the stale `gpu-operator-post` release before applying the new bundle.

**Raw Helm (per-component bundle / `deploy.sh`):**

```bash
helm uninstall gpu-operator-post --namespace gpu-operator
```

`helm uninstall` removes the ConfigMap it owns; the next `gpu-operator` upgrade re-creates it from values.

**Helmfile** — the new bundle no longer references `gpu-operator-post`, so `helmfile apply` will not prune it on its own. Run the `helm uninstall` above first, then `helmfile apply`.

**Argo CD.** If you changed the parent Application's sync policy yourself, note it first with `argocd app get <parent> -o yaml`, and use it in place of the default one when you turn auto-sync back on. If the parent's auto-sync is on, turn it off, because the parent recreates a deleted child Application that its source still declares. A sync of the parent that still runs can do the same, so end it and wait until it has ended. Then delete the stale Application with cascade:

```bash
APP="nvidia-stack"  # replace with the parent Application. Its name is --app-name, by default nvidia-stack (argocd) or aicr-stack (argocd-helm)
CHILD="gpu-operator-post"  # prepend the deployer namePrefix, if the bundle set one
argocd app set "${APP}" --sync-policy none
# Ends a sync of the parent that still runs. Ignore the error if it says that no operation is in progress.
argocd app terminate-op "${APP}"
argocd app wait "${APP}" --operation
argocd app delete "${CHILD}" --cascade
```

Go on only when that Application is gone. Publish the new bundle and turn auto-sync back on, as step 2 of the [k8s-aibom uninstall](#k8s-aibom-upgrade-uninstall-and-troubleshooting) shows. That step skips auto-sync for a bundle built with `--argocd-cascade-delete`, but turn it back on here for such a bundle too. Argo CD then syncs the new bundle. If auto-sync was off before, leave it off and sync the parent by hand, as that step also shows.

If the `gpu-operator` Application does not become `Synced` after that, sync it with `argocd app sync` and its name. Argo CD does not retry a failed sync of the same revision on its own.

**Flux** — delete the stale `HelmRelease` so Flux uninstalls the release and removes the ConfigMap, then reconcile the updated `gpu-operator` HelmRelease. The example below assumes the Flux control plane runs in `flux-system`; substitute the namespace where your Flux installation lives:

```bash
kubectl delete helmrelease gpu-operator-post --namespace flux-system
```

After migration, confirm the ConfigMap is owned by the `gpu-operator` release:

```bash
kubectl get configmap dcgm-exporter -n gpu-operator \
  -o jsonpath='{.metadata.annotations.meta\.helm\.sh/release-name}'
# Expected: gpu-operator
```

### `gpu-operator`: restart `dcgm-exporter` after a metrics-CSV change

The exporter's metric list ships as the `dcgm-metrics.csv` key of a ConfigMap rendered from `dcgmExporter.config.data`. Two things together mean a change to that list does not reach a running cluster on its own:

- The ClusterPolicy carries only `dcgmExporter.config.name`, not the CSV body, so editing the metric list leaves the ClusterPolicy spec byte-identical and the operator never rolls the `nvidia-dcgm-exporter` DaemonSet.
- The DaemonSet mounts the key with `subPath`, and Kubernetes never refreshes a `subPath` ConfigMap mount in a running container.

So an existing install keeps serving the previous metric list until its pods are replaced. A fresh install is unaffected.

**After upgrading to a bundle whose metrics CSV changed, restart the exporter:**

```shell
kubectl rollout restart daemonset/nvidia-dcgm-exporter -n gpu-operator
```

With `os-talos`, substitute `-n privileged-gpu-operator`: that mixin relocates the GPU Operator into a `privileged-`-prefixed namespace for Pod Security Admission, so the command above matches nothing and the exporter keeps serving the old list.

The most recent such change corrected the PCIe TX/RX declarations: `DCGM_FI_PROF_PCIE_TX_BYTES` and `DCGM_FI_PROF_PCIE_RX_BYTES` were each declared twice, once with an NVML HELP string, and are now declared once as `gauge` rather than `counter`. Nothing fails while the restart is outstanding — the exporter tolerates the duplicate rows and takes the first definition, so the scrape succeeds and the series are exported normally. What is wrong is the metadata: `/metrics` keeps reporting both metrics as `counter` with the old NVML HELP text, which can lead a dashboard author to wrap them in `rate()`. These metrics already report bytes per second, so query them directly. Note that the restart fixes the published type, not any query already written against it — PromQL evaluates `rate()` on the samples regardless of the declared type, so an existing `rate()` over these series keeps computing the wrong quantity until the query itself is changed. To confirm the restart took effect, scrape a GPU node and check that both now report `gauge` with HELP text giving bytes per second.

### `gpu-operator`: DCGM operands pinned to the v26.7.2 pair

AICR pins the GPU Operator's DCGM operands to `dcgm 4.6.1-1-ubuntu24.04` and `dcgm-exporter 4.6.1-4.8.4-distroless` for every recipe that uses the `gpu-operator` Helm component, overriding the v26.7.3 chart defaults (`4.7.0` and `4.9.0`). Exporter `4.9.0` treats a refused NVLink field watch as fatal, so wherever DCGM refuses that watch the exporter crashloops and every metric it serves on that node disappears. See [#4135](https://github.com/NVIDIA/aicr/issues/4135); upstream [dcgm-exporter#777](https://github.com/NVIDIA/dcgm-exporter/issues/777) reports the same symptom on hardware with no NVSwitch.

`gpu-operator-ocp` pins its DCGM operands separately. The ClusterPolicy fields override the certified operator's image references, so it pins the `dcgm` and `dcgm-exporter` images that the certified v26.7.1 bundle ships, by digest, instead of the tags above. The digests come from v26.7.1, not the v26.7.3 bundle the Subscription installs, so an air-gapped cluster must mirror them in addition to that bundle, and the pins hold whatever CSV is approved. Remove the Helm-path pin once a gpu-operator release ships an exporter that survives a refused watch, and remove this one once `gpu-operator-ocp-olm` pins a CSV whose exporter does.

**If you already run an unpinned v26.7.3 bundle, re-rendering costs you the per-link NVLink series.** Exporter `4.9.0` builds a separate NVLink collector and emits `DCGM_FI_PROF_NVLINK_TX_BYTES` / `RX_BYTES` per link, labelled `nvlink="N"`. `4.8.4` classifies fields 1011/1012 as GPU fields and watches them per GPU only, so those per-link samples stop. Measured live: 288 samples per exporter pod to 0 on AKS H100, 144 to 0 on EKS GB300. Aggregate per-GPU NVLink TX/RX is unaffected.

Re-point any dashboard, alert or recording rule that breaks out individual links before re-rendering. `aicr upgrade-check` does not flag this: the chart version does not move (v26.7.3 to v26.7.3), so the transition emits no row.

A cluster that supplies its own GPU Operator values instead of a shipped recipe does not get the pin and remains exposed to the crashloop. The pin is removed once a gpu-operator release ships an exporter that degrades instead of exiting on a refused watch.

### `nfd` and `network-operator`: cluster-side NIC rules are removed

This release is the contract phase of [#3038](https://github.com/NVIDIA/aicr/issues/3038). It turns off network-operator's `nvidia-nics-rules` (`nfd.deployNodeFeatureRules: false`) and stops shipping AICR's AKS `nfd-network-rule` manifest. The nfd-worker rule from v1.1.0 is the remaining producer of `feature.node.kubernetes.io/pci-15b3.present`.

**Who is affected:** any cluster that upgrades to this release without first running a release that already carries the worker rule (v1.1.0 and later). If network-operator syncs before nfd-worker has restarted with the new config, a node can lose the label, and the NicClusterPolicy operands (MOFED/DOCA, rdma-shared-dp) and the AKS nvidia-peermem reloader are deleted on that node.

**What to do:** upgrade through a release that still ships the cluster-side rules, let that release's nfd-worker rollout finish, then take this one. Going through the overlap release protects a node only once its nfd-worker has restarted with the new config. If you skip that overlap release, finish the nfd-worker rollout before network-operator syncs. `deploy.sh` waits for Helm chart readiness by default; `--no-wait` does not. Argo CD can start the next wave before nfd-worker is healthy; see [Sync Waves and Child Health](cli-reference.md#sync-waves-and-child-health). Let the nfd-worker DaemonSet finish rolling before taking this release.

On AKS, `aicr recipe --inherit-from` with the default `--inherit=all` restores the deleted `nfd-network-rule.yaml` path from the prior recipe. `aicr bundle` then fails with `INVALID_REQUEST` and tells you to regenerate the recipe. `--inherit-from ... --inherit=namespace` keeps the deployed namespaces and takes this release's manifest set. A saved pre-upgrade AKS recipe passed straight to the new `aicr bundle` fails the same way, and so does a custom overlay that still lists the deleted manifest.

A bundle that ships network-operator without the standalone `nfd` component is checked as well. If network-operator's bundled NFD is enabled and `nfd.deployNodeFeatureRules` is false, `aicr bundle` rejects the bundle: nothing in it produces `pci-15b3.present`. If the cluster supplies its own NFD instead, the bundle warns, because this check cannot inspect that NFD. On AKS the remedy is the worker rule in the cluster's own NFD, not the chart rule, because the chart rule also labels the Ethernet VFs. A `--bundlers` subset stays silent.

On Flux, a cluster that skipped the overlap still has the hook-created AKS `NodeFeatureRule/nfd-network-rule`. After the nfd-worker rollout finishes, delete it as [fabric CRs are no longer Helm hooks](#network-operator-network-operator-ocp-and-nfd-ocp-fabric-crs-are-no-longer-helm-hooks-flux-only) describes. A cluster that went through v1.1.0 through v1.5.0 adopted that object as a normal release member, so Helm prunes it in this release.

The marketplace MK8s B300 leaf is separate: it uses network-operator's bundled NFD, which still publishes `pci.device`, so that chart rule stays on.

### `nfd` and `network-operator`: custom overlays must select the NIC rule

Since v1.1.0, nfd-worker no longer publishes raw `pci.*` features, so network-operator's `NodeFeatureRule` can no longer set `feature.node.kubernetes.io/pci-15b3.present`. An nfd-worker rule sets the label instead. Every upstream overlay that ships network-operator selects it.

**Who is affected:** anyone who maintains their own overlay, or a downstream overlay repository, that adds network-operator. That includes a Talos leaf whose base does not ship network-operator, because the `os-talos` mixin adds it (see [Talos Integration](../integrator/talos-integration.md)). If the overlay does not select the rule, the NIC nodes lose the label once nfd-worker restarts. The NicClusterPolicy operands (DOCA/OFED driver, RDMA and SR-IOV device plugins) are then removed from those nodes.

**What to do when you bump AICR:** in the overlay that adds network-operator, do one of the following:

- Select `components/nfd/values-nvidia-nics.yaml` (`values-nvidia-nics-aks.yaml` on AKS) as nfd's `valuesFile`.
- Include its rule in your own `worker.config.sources.custom` override. A list override replaces the list, so the rule must be in it.
- Publish `pci.*` again through `worker.config.core.noPublishFeatures`, and set network-operator `nfd.deployNodeFeatureRules: true` so the chart rule can read `pci.device`. On AKS, use the worker rule instead, because the chart rule also labels the Ethernet VFs.

v1.1.0 through v1.1.2 only warn when none of these holds; later releases fail `aicr bundle` when there is no worker rule and the chart rule cannot produce the label. Chart-rule uncertainty downgrades that error only when `pci.device` is published. If nfd sets a nonempty `worker.extraArgs`, a nonempty `worker.config.sources.pci`, a `labelsTemplate` rule or a `--dynamic` path covering these label inputs, the bundle only warns, because the check does not evaluate them; confirm by hand that the NIC nodes keep the label. The same warning applies when the chart rule is statically true and a `--dynamic` path covers a label input. On AKS, no worker rule, published `pci.*`, and the chart rule on also warn, because the chart rule labels the Ethernet VFs. If the standalone `nfd` component is absent and the chart rule is off, bundled NFD is an error and a cluster-supplied NFD is a warning; on AKS use the worker rule in that cluster NFD. See [NFD Feature Publishing](#nfd-feature-publishing) for the full background.

### `network-operator`, `network-operator-ocp` and `nfd-ocp`: fabric CRs are no longer Helm hooks (Flux only)

Earlier bundles declared the AKS and OKE `NicClusterPolicy` manifests, the AKS
`NodeFeatureRule` (no longer shipped), and the OpenShift `NicClusterPolicy` and
`NodeFeatureDiscovery` as `helm.sh/hook: post-install,post-upgrade` resources
with `helm.sh/hook-delete-policy: before-hook-creation`. Newer bundles ship them
as ordinary release members that Helm updates in place, because deleting a
`NicClusterPolicy` is how the network-operator tears down its OFED and RDMA
pods, and a hook with that delete policy did exactly that on every upgrade.

Only the `flux` deployer crosses a boundary here. `helm`, `helmfile`, `argocd`
and `argocd-helm` strip hook annotations from every local chart they write
(see [Bundling](bundling.md)), so on those deployers the live objects were
release members all along and nothing changes. The `flux` deployer copies recipe
manifests into its generated charts unchanged, so a Flux cluster deployed from an
earlier bundle runs these CRs as hooks today. The hook-created object is not in
the release manifest, and the first upgrade across this change has to adopt it:

| `HelmRelease` | Live objects to adopt | Recipes |
|---|---|---|
| `network-operator-post` | `NicClusterPolicy/nic-cluster-policy` | AKS, OKE GB200, OKE L40S |
| `network-operator-ocp` | `NicClusterPolicy/nic-cluster-policy` | OpenShift |
| `nfd-ocp` | `NodeFeatureDiscovery/nfd-instance` in `openshift-nfd` | OpenShift |

The AKS `NodeFeatureRule/nfd-network-rule` is not in that table for this
release: this release no longer ships it. v1.1.0 already made that object a
normal release member. A cluster that went through v1.1.0 through v1.5.0
should have adopted it in those earlier releases; Helm then prunes it in
this release, and there is nothing left to delete. Only a Flux cluster that
skipped that overlap still has the hook-created object. Helm does not track
the hook-created object, and `before-hook-creation` deletes the old hook
only before a new hook runs. While nfd-worker strips `pci.device`, the
leftover rule matches nothing. If `pci.*` is published again, it matches
vendor `15b3` with device `101c` or `101e` and sets
`feature.node.kubernetes.io/pci-15b3.present=true`. After the nfd-worker
rollout of this release finishes, a cluster that skipped the overlap
deletes the leftover object:

```bash
kubectl delete --ignore-not-found nodefeaturerule nfd-network-rule
```

The `HelmRelease` objects live in the namespace given by `--flux-namespace`
(`flux-system` by default); substitute it in the commands below. This is not
a component version boundary, so `aicr upgrade-check` does not report it.

Fresh installs apply the new spec directly, and the change does not make the
release wait on a `NicClusterPolicy`. helm-controller waits for release
members to be Ready under `spec.timeout` (5m by default) and remediates a
failed install only by uninstalling, while network-operator v26.7.0 and later
hold `NicClusterPolicy` at `Ready=False` until every component, OFED included,
is up. The `NicClusterPolicy` manifests therefore carry
`aicr/disable-wait: "true"`, and the flux deployer sets `install.disableWait` and
`upgrade.disableWait` on a generated chart that holds such a manifest:
`network-operator-post` and `network-operator-ocp` succeed once the policy is
applied, and `gpu-operator`, which depends on the first, is not held back.
Every other generated chart keeps its wait; `NodeFeatureRule` and the
OpenShift `NodeFeatureDiscovery` report no `Ready` condition, so the wait on
`nfd-ocp` returns at once. Hooks were never waited on, so this matches the
previous behavior; watch the policy itself, not the release, to know when the
fabric is ready:

```bash
kubectl get nicclusterpolicy nic-cluster-policy -o jsonpath='{.status.state}{"\n"}'
```

Whether the adoption applies the new spec depends on how helm-controller
applies the release. `spec.upgrade.serverSideApply` defaults to `auto`, which
reuses the apply method of the previous release:

- A release first installed by helm-controller v1.5.0 or later is server-side
  when its install used server-side apply, which is the default unless
  `spec.install.serverSideApply: false` or `UseHelm3Defaults` is set. Its
  upgrade adopts the object (take-ownership is on unless
  `spec.upgrade.disableTakeOwnership: true`), forces field conflicts, and
  rewrites the live spec from the chart. Nothing to do.
- A release first installed client-side stays client-side under `auto`. For
  custom resources, Helm's client-side upgrade computes a two-way merge patch
  between the recorded release manifest and the new one. The adopted object has
  no recorded manifest to differ from, so the patch is empty: the `HelmRelease`
  reports success while the live `NicClusterPolicy` keeps its old spec,
  including any DOCA/OFED driver version pin, and later upgrades never correct
  it because the object is now in the release manifest and looks current.

For the second case, set `spec.upgrade.serverSideApply: enabled` on each
affected `HelmRelease` before reconciling the first bundle without the hooks.
The field exists from helm-controller v1.5.0, which Flux v2.8.0 ships; Flux
v2.7 ships v1.4.0 and rejects it. A cluster on Flux v2.7 upgrades Flux first,
then reconciles the first bundle without the hooks, with take-ownership left
at its default. AICR does not emit the field, and the bundle's own files are generated
and checksummed, so do not edit them: `aicr verify` fails closed on a modified
bundle, OCI-pushed bundles have no file to edit, and the next bundle regenerates
them anyway. Add the patch to the Flux `Kustomization` you own that applies the
bundle (`aicr-stack` in the bundle's README), which rewrites the `HelmRelease`
as Flux applies it:

```yaml
apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata:
  name: aicr-stack
  namespace: flux-system   # your --flux-namespace
spec:
  # ...
  patches:
    - target:
        kind: HelmRelease
        name: network-operator-post   # or network-operator-ocp, nfd-ocp
      patch: |
        apiVersion: helm.toolkit.fluxcd.io/v2
        kind: HelmRelease
        metadata:
          name: network-operator-post
        spec:
          upgrade:
            serverSideApply: enabled
```

Changing the `HelmRelease` spec alone does not re-run Helm: helm-controller
treats a deployed release as in sync unless its chart, values or
post-renderers change. If the crossing upgrade already ran client-side, force
a one-off upgrade after the patch is in place:

```bash
flux reconcile helmrelease network-operator-post -n flux-system --force
```

The setting is needed once. After an upgrade has applied server-side, `auto`
resolves to server-side apply for that release from then on, so the patch can
be dropped on a later bundle. Confirm the upgrade applied the spec by comparing
a field the template pins against the bundle; a stale value means the upgrade
ran client-side:

| Recipe | Live object | Field | Pinned in |
|---|---|---|---|
| AKS | `NicClusterPolicy/nic-cluster-policy` | `.spec.ofedDriver.version` | `network-operator-post` chart, `nic-cluster-policy-aks.yaml` |
| OKE GB200 | `NicClusterPolicy/nic-cluster-policy` | `.spec.rdmaSharedDevicePlugin.version` | `network-operator-post` chart, `nic-cluster-policy-oke-gb200.yaml` |
| OKE L40S | `NicClusterPolicy/nic-cluster-policy` | `.spec.sriovDevicePlugin.version` | `network-operator-post` chart, `nic-cluster-policy-oke-l40s.yaml` |
| OpenShift | `NicClusterPolicy/nic-cluster-policy` | `.spec.ofedDriver.version` | `network-operator-ocp` `HelmRelease`, `spec.values.network-operator-ocp.ofedDriver.version` |
| OpenShift | `NodeFeatureDiscovery/nfd-instance` (`openshift-nfd`) | `.spec.workerConfig.configData` | `nfd-ocp` `HelmRelease`, `spec.values.nfd-ocp.workerConfig.configData` |

For example, on AKS:

```bash
kubectl get nicclusterpolicy nic-cluster-policy \
  -o jsonpath='{.spec.ofedDriver.version}{"\n"}'
```

### `gpu-operator-ocp-olm` and `cert-manager-ocp-olm`: Subscriptions pinned to a CSV under Manual approval

Earlier bundles subscribed both operators to their channel under Automatic approval. Newer bundles pin an exact CSV (`gpu-operator-certified.v26.7.3`, `cert-manager-operator.v1.20.1`) with Manual approval, and ship the OperatorGroup and Subscription as ordinary release resources instead of Helm hooks. Before upgrading a cluster deployed from an earlier bundle:

- Check the installed CSV and any InstallPlan still running, then approve, re-pin or keep Automatic approval as [Existing installs](../integrator/openshift.md#existing-installs) describes. A cluster already newer than the pin cannot move back to it.
- Under Manual approval, a pinned cluster no longer picks up in-channel upgrades on its own, including ones that carry security fixes for the operator or its operand images, except the DCGM operands, which `gpu-operator-ocp` pins by digest until the pins change. Read each pending InstallPlan against the operator's security advisories before leaving it unapproved, as [Later versions](../integrator/openshift.md#later-versions) describes.
- On Flux, set `spec.upgrade.serverSideApply: enabled` on the `gpu-operator-ocp-olm` and `cert-manager-ocp-olm` `HelmRelease` objects before the first upgrade if Flux first installed them client-side; otherwise the upgrade adopts the Subscription without its new spec and it stays unpinned. The field needs helm-controller v1.5.0, so on Flux older than v2.8.0 upgrade Flux first. Do not roll back past that upgrade: the rollback removes the OperatorGroup and Subscription, and the earlier hooks do not run to re-create them. See [Deployers](../integrator/openshift.md#deployers).

This is not a component version boundary, so `aicr upgrade-check` does not report it.

### `network-operator-ocp-olm`: Subscription pinned to a CSV under Manual approval

Bundles now pin `nvidia-network-operator.v26.7.1` on channel `v26.7` with Manual approval, the same way as the [GPU Operator and cert-manager](#gpu-operator-ocp-olm-and-cert-manager-ocp-olm-subscriptions-pinned-to-a-csv-under-manual-approval), and ship the OperatorGroup and Subscription as ordinary release resources instead of Helm hooks. Released bundles up to v1.4.0 subscribed to package `nvidia-network-operator-certified` on channel `v24.7`, which never installed the operator; only bundles built from `main` since the package fix followed `v26.7` under Automatic approval. Before upgrading:

- From v1.4.0 or earlier, follow [Network Operator Subscription Rename](../integrator/openshift.md#network-operator-subscription-rename). On Flux the old Subscription survives the upgrade and keeps the new one in `ResolutionFailed`, so there is no pinned InstallPlan to approve until it is deleted.
- From a bundle that followed `v26.7`, check the installed CSV and any InstallPlan still running, then approve, re-pin or keep Automatic approval as [Existing installs](../integrator/openshift.md#existing-installs) describes. A cluster already newer than the pin cannot move back to it.
- Under Manual approval, a pinned cluster no longer picks up in-channel upgrades on its own, including ones that carry security fixes for the operator or its operand images. Read each pending InstallPlan against the operator's security advisories before leaving it unapproved, as [Later versions](../integrator/openshift.md#later-versions) describes.
- On Flux, set `spec.upgrade.serverSideApply: enabled` on the `network-operator-ocp-olm` `HelmRelease` before the first upgrade if Flux first installed it client-side; otherwise the upgrade adopts the Subscription and the OperatorGroup without their new spec, so the Subscription stays unpinned and, from v1.4.0, the OperatorGroup keeps targeting all namespaces. The field needs helm-controller v1.5.0, so on Flux older than v2.8.0 upgrade Flux first. Do not roll back past that upgrade, including through rollback remediation you configured on the HelmRelease: the rollback removes the OperatorGroup and Subscription, the earlier hooks do not run to re-create them, and the CSV fails with `NoOperatorGroup`. Remove any upgrade remediation from this HelmRelease until the first upgrade has succeeded. See [Deployers](../integrator/openshift.md#deployers).
- On Argo CD, the Subscription carries `argocd.argoproj.io/ignore-healthcheck: "true"`, so the Subscription no longer holds the Application back: it can report `Healthy` while the install waits for approval, and also when the Subscription is in `ResolutionFailed`, as long as its other resources are healthy. Check the Subscription's conditions and the pinned CSV by name before relying on it, as [Deployers](../integrator/openshift.md#deployers) describes.
- A fresh install now stops at `network-operator-ocp` until the Network Operator's InstallPlan is approved; see [Approving the install](../integrator/openshift.md#approving-the-install).
- Compatibility change with `--readiness-hooks`: the `network-operator-ocp-olm` readiness gate now accepts only the CSV OLM installed for the stock `nvidia-network-operator` package in the `nvidia-network-operator` namespace. A bundle that overrides `subscription.name` passed the earlier gate on any `Succeeded` CSV in that namespace; it now times out unless you supply a gate that matches your package, as `components/network-operator-ocp-olm/readiness.yaml` in the directory you pass to `aicr bundle --data`, which replaces the embedded gate; that directory also needs a [`registry.yaml`](../integrator/data-extension.md#registryyaml-is-required). A `namespace` override already needed a matching gate, because both gates name that namespace.
- Unchanged limitation: the gate does not check the version, so an older CSV of the same package also passes it. Check the pinned CSV by name as [Approving the install](../integrator/openshift.md#approving-the-install) describes.

This is not a component version boundary, so `aicr upgrade-check` does not report it.

### `nfd-ocp-olm`: Subscription pinned per OpenShift release

Bundles now ship the NFD OperatorGroup and Subscription as ordinary release resources instead of Helm hooks, and can pin NFD: `--set nfdocpolm:openshiftVersion=<release>` installs the build pinned for that OpenShift release with Manual approval, as [NFD](../integrator/openshift.md#nfd) describes, and `subscription.startingCSV` now pins a build the same way, where earlier templates ignored it. Without either, NFD keeps following its channel, as before: under Automatic approval by default, or, with `subscription.installPlanApproval` set to `Manual`, waiting for each InstallPlan to be approved. Before upgrading:

- Setting `openshiftVersion` on a cluster deployed from an earlier bundle: check the installed CSV and any InstallPlan still running, then approve, re-pin or keep Automatic approval as [Existing installs](../integrator/openshift.md#existing-installs) describes. A cluster already newer than the pinned build cannot move back to it. A pinned cluster no longer picks up in-channel upgrades on its own, including security fixes; see [Later versions](../integrator/openshift.md#later-versions).
- On Flux, with or without `openshiftVersion`, set `spec.upgrade.serverSideApply: enabled` on the `nfd-ocp-olm` `HelmRelease` before the first upgrade if Flux first installed it client-side; otherwise the upgrade adopts the Subscription without its new spec, so a pin does not apply. The field needs helm-controller v1.5.0, so on Flux older than v2.8.0 upgrade Flux first. Do not roll back past that upgrade, including through rollback remediation you configured on the HelmRelease: the rollback removes the OperatorGroup and Subscription, the earlier hooks do not run to re-create them, and the CSV fails with `NoOperatorGroup`. Remove any upgrade remediation from this HelmRelease until the first upgrade has succeeded. See [Deployers](../integrator/openshift.md#deployers).
- Under Manual approval, the default whenever NFD is pinned, a fresh install stops at `nfd-ocp` until NFD's InstallPlan is approved, and on Argo CD the Subscription carries `argocd.argoproj.io/ignore-healthcheck: "true"`; see [Approving the install](../integrator/openshift.md#approving-the-install) and [Deployers](../integrator/openshift.md#deployers).
- Compatibility change with `--readiness-hooks`: the `nfd-ocp-olm` readiness gate now accepts only the CSV OLM installed for the stock `nfd` package in the `openshift-nfd` namespace, so it no longer passes on cert-manager's copied CSV. A bundle that overrides `subscription.name` passed the earlier gate on any `Succeeded` CSV in that namespace; it now times out unless you supply a matching gate as `components/nfd-ocp-olm/readiness.yaml` in the directory you pass to `aicr bundle --data`; that directory also needs a [`registry.yaml`](../integrator/data-extension.md#registryyaml-is-required).
- Unchanged limitation: the gate does not check the version, so an older CSV of the same package also passes it. Check the pinned CSV by name as [Approving the install](../integrator/openshift.md#approving-the-install) describes.

This is not a component version boundary, so `aicr upgrade-check` does not report it.

### `grove`: `v0.1.0-alpha.8` (or earlier) to `v0.1.0-alpha.12`

alpha.8's `clustertopologies.grove.io` CRD (kind `ClusterTopology`, shortname
`ct`) is dropped by alpha.12 in favor of `clustertopologybindings.grove.io`,
which reuses shortname `ct`. `helm upgrade` never applies changed `crds/` (see
the CRD-upgrade caveat above), so a plain chart bump alone never installs the
new CRD and the operator crash-loops on `no matches for kind
"ClusterTopologyBinding"` regardless of deployer. If the new CRD is applied
before the old one is deleted, the shortname collision blocks it from ever
reaching `Established`.

Fresh installs are unaffected. To migrate an existing cluster:

1. Check for any live `ClusterTopology` resources — if any exist, **stop**
   for an explicit data migration before touching CRDs:
   ```bash
   kubectl get clustertopologies.grove.io -A
   ```
2. If zero exist, delete the obsolete CRD:
   ```bash
   kubectl delete crd clustertopologies.grove.io
   ```
3. Apply the new CRDs directly from the chart — this works from any
   directory, no local checkout needed:
   ```bash
   helm show crds oci://ghcr.io/ai-dynamo/grove/grove-charts --version v0.1.0-alpha.12 \
     | sed -n '/^---$/,$p' \
     | kubectl apply --server-side --force-conflicts -f -
   ```
4. Resume whichever deployer you use (`helm`/`helmfile`: re-run `install.sh`
   or `helmfile apply`; `terraform`: `terraform apply` on a bundle regenerated
   at the new pin; `flux`/`argocd`/`argocd-helm`: reconcile/sync as
   usual). AICR's generated `install.sh` already passes `--force-conflicts`
   on Helm 4.

Verified live end-to-end on a real EKS cluster, 2026-09-02: dynamo-operator,
grove-operator, and kai-scheduler gang-scheduling all confirmed healthy
together post-migration.

### `grove`: `v0.1.0-alpha.12` to `v0.1.0-alpha.13`

alpha.13 fixes DynamoGraphDeployments that stay `SchedulingGated` forever
after scaling up from zero
([ai-dynamo/grove#809](https://github.com/ai-dynamo/grove/issues/809)). The
fix reads a new `status.lastScheduled` field on the `podcliques.grove.io`
CRD. The release also renames the `clustertopologybindings.grove.io` short
name from `ct` to `ctb`.

`helm upgrade` never applies changed `crds/`, and the alpha.12 PodClique
status schema is structural. A plain chart bump therefore keeps the old CRD,
and the API server silently drops `lastScheduled` from every status write.
Apply the new CRDs before upgrading:

1. Apply the alpha.13 CRDs directly from the chart:
   ```bash
   helm show crds oci://ghcr.io/ai-dynamo/grove/grove-charts --version v0.1.0-alpha.13 \
     | sed -n '/^---$/,$p' \
     | kubectl apply --server-side --force-conflicts -f -
   ```
2. Resume whichever deployer you use, as in the section above.

No resource migration is needed, and fresh installs are unaffected.

### `grove`: `v0.1.0-alpha.13` to `v0.1.0-alpha.14`

alpha.14 changes four CRDs. All of them stay at `v1alpha1`.

- **`podgangmaps.grove.io`:** alpha.14 drops `spec.entries[].anchorIndex`,
  along with the alpha.13 CEL rule that every `Anchor` entry carry one
  ([ai-dynamo/grove#831](https://github.com/ai-dynamo/grove/pull/831)).
- **The three PodClique CRDs:** `podcliques.grove.io`,
  `podcliquescalinggroups.grove.io` and `podcliquesets.grove.io` gain new
  status fields for the coherent update strategy, such as
  `lastProgressedAt`.

As with alpha.13, `helm upgrade` never applies changed `crds/`, and a plain
chart bump keeps the alpha.13 CRDs. Two things go wrong:

- **Hard failure:** the old CEL rule rejects every `Anchor` PodGangMap write
  from the alpha.14 operator, so PodCliqueSets stop progressing.
- **Silent loss:** the API server drops the new status fields.

Apply the new CRDs before upgrading:

1. Apply the alpha.14 CRDs directly from the chart:
   ```bash
   helm show crds oci://ghcr.io/ai-dynamo/grove/grove-charts --version v0.1.0-alpha.14 \
     | sed -n '/^---$/,$p' \
     | kubectl apply --server-side --force-conflicts -f -
   ```
2. Resume whichever deployer you use, as in the sections above.

**Order matters for `dynamo-platform` 1.6.** Its chart runs a pre-install and
pre-upgrade check that requires a `grove-operator` image at alpha.14 or later,
fully rolled out. The check runs once, with two retries, and does not wait,
so upgrade grove first and let its rollout finish before upgrading
`dynamo-platform`. This also applies to a fresh install.

- `deploy.sh` (the `helm` deployer) waits for grove's release by default, so
  grove is ready before `dynamo-platform` starts. With `--no-wait` it is not.
  A per-component `install.sh` installs only its own release, so if you run
  them by hand, wait for the `grove-operator` rollout before running
  `dynamo-platform`'s.
- With `argocd` and `argocd-helm`, `dynamo-platform` waits for grove to become
  healthy only under two conditions. See
  [Sync Waves and Child Health](cli-reference.md#sync-waves-and-child-health).
  Argo CD's default of 5
  auto-sync retries at a 5s base backoff ends after about 2.5 minutes, which
  is too short for a slow grove rollout. When the recipe includes grove, the
  bundle therefore gives the `dynamo-platform` Application a longer sync
  retry: 5 retries, 30s apart at first, doubling to at most 3m, about 10
  minutes of waits. A sync retry you set with `--argocd-sync-retry-limit` or
  in a config file replaces it.

If the check already failed, wait for the grove rollout to finish, then re-run
`dynamo-platform`. On Argo CD, if the sync still fails after its automatic
retries, wait for grove to be healthy and re-sync `dynamo-platform` manually.

The same bundles set `scheduler.args.default-staleness-grace-period: "-1s"` on
`kai-scheduler`, so applying the regenerated `kai-scheduler` release hands
PodGroup termination timing to Grove, as the Dynamo chart README requires.

No resource migration is needed.

### `grove`: `v0.1.0-alpha.13` or `v0.1.0-alpha.14` to `v0.1.0-alpha.17`

This section starts from alpha.13 or alpha.14. From alpha.12 or earlier, an
earlier section's CRD apply followed by resuming the deployer at this pin runs
alpha.17 against an older schema. `aicr upgrade-check` reports that jump as
`blocked` and names the stops: alpha.12 and then alpha.13 from alpha.8, or
alpha.13 from alpha.12. Land on each stop with its section above, re-run the
check, then follow this section.

alpha.15 and alpha.16 are fix releases. alpha.17 changes one CRD, which stays
at `v1alpha1`:

- **`podcliquesets.grove.io`:** gains `status.scalingProgress`, where the
  operator records the replica indices a scale-in or scale-out has selected
  ([ai-dynamo/grove#918](https://github.com/ai-dynamo/grove/pull/918)).

`helm upgrade` never applies changed `crds/`, so a plain chart bump keeps the
old schema and the API server drops `status.scalingProgress`. Availability-aware
scale-in then loses its persisted selection and can reuse a replica index before
that replica's resources are gone. From alpha.13 the jump also crosses the
alpha.14 changes in the section above, so until the new CRDs are applied the
alpha.13 CEL rule rejects every `Anchor` PodGangMap write.

Apply the new CRDs before upgrading, where your deployer needs it:

1. Install the alpha.17 CRDs:
   - **helm, helmfile, Flux and Fleet:** apply them directly from the chart:
     ```bash
     helm show crds oci://ghcr.io/ai-dynamo/grove/grove-charts --version v0.1.0-alpha.17 \
       | sed -n '/^---$/,$p' \
       | kubectl apply --server-side --force-conflicts -f -
     ```
   - **terraform:** run the CRD-apply command under
     [Upgrading components that own CRDs](#upgrading-components-that-own-crds)
     with `CHART=oci://ghcr.io/ai-dynamo/grove/grove-charts`,
     `VERSION=v0.1.0-alpha.17` and `MANAGER=terraform-provider-helm`.
   - **argocd and argocd-helm:** skip this step. Argo CD applies the chart's
     CRDs as ordinary manifests on every sync.
2. Resume whichever deployer you use, as in the sections above. The
   `dynamo-platform` ordering in the previous section still applies.

The alpha.17 operator's ClusterRole also gains `get`, `list`, `watch` and
`delete` on `resource.nvidia.com` `computedomains`, which it uses to clean up
the ComputeDomains its PodCliqueSets own. The chart renders this rule
unconditionally and binds it with a ClusterRoleBinding, so the grant is
cluster-wide: the operator can delete any ComputeDomain in any namespace,
including the IMEX and MNNVL domains of other workloads. AICR's
`autoMNNVLEnabled: false` does not remove it, and no chart value does.

alpha.17 is the last alpha: `v0.2.0-beta1` moves CRD storage to
`grove.io/v1beta1`, so the next grove upgrade is a migration.

No resource migration is needed.

### `dynamo-platform`: opting back into bundled NATS on a standing cluster

Dynamo 1.4+ no longer installs bundled NATS by default (the request plane
defaults to TCP and the KV event plane to ZMQ). Re-enabling it needs to be
done by **regenerating the bundle**, not by hand-editing a generated
bundle's `values.yaml` or `cluster-values.yaml` -- both are covered by the
bundle's checksum manifest, and `aicr verify` fails closed on any modified
file:

```bash
aicr verify ./bundle
# ✓ Checksums verified (87 files)
# Bundle verification: PASSED

# Hand-edit 017-dynamo-platform/values.yaml, then:
aicr verify ./bundle
# ✗ Checksum verification failed
# - [INVALID_REQUEST] checksum mismatch for "017-dynamo-platform/values.yaml"
# Bundle verification: FAILED (exit 4)
```

A modified bundle also invalidates the binding of any existing attestation
to the original checksum digest. Regenerate instead, using the same
`aicr bundle` command and flags you used originally, with the NATS
overrides added:

```bash
# Replace with every flag from your original aicr bundle command.
ORIGINAL_FLAGS=(--system-node-selector nodeGroup=system-worker)

aicr bundle --recipe recipe.yaml \
  "${ORIGINAL_FLAGS[@]}" \
  --set dynamoplatform:global.nats.install=true \
  --output ./bundle
```

If your system node group is tainted or the cluster has no default
StorageClass, add the scheduling/storage overrides a re-enabled NATS also
needs -- AICR no longer targets NATS with `--system-node-selector`,
`--system-node-toleration`, or `--storage-class` at bundle-generation time
(those registry paths were removed along with bundled-by-default NATS), so
pass them explicitly or the NATS pod/PVC can stay `Pending`. Use
`--set-json` for `nodeSelector` and `tolerations` -- the scalar `--set`
dot-path parser rejects qualified Kubernetes label keys that contain a `/`
(e.g. `eks.amazonaws.com/nodegroup`), and there is no scalar form for a
tolerations list at all:

```text
  --set-json 'dynamoplatform:nats.podTemplate.merge.spec.nodeSelector={"<key>":"<value>"}' \
  --set-json 'dynamoplatform:nats.podTemplate.merge.spec.tolerations=[{"key":"<key>","operator":"Equal","value":"<value>","effect":"NoSchedule"}]' \
  --set dynamoplatform:nats.config.jetstream.fileStore.pvc.storageClassName=<name>
```

Verified against this exact sequence (generate → `aicr verify` passes →
hand-edit → `aicr verify` fails with exit 4 → regenerate with the overrides
above → rendered `nats.podTemplate.merge.spec` carries both the qualified
nodeSelector and the toleration → `aicr verify` passes again), 2026-09-02.
A scalar `--set …nodeSelector.eks.amazonaws.com/nodegroup=<value>` was
separately confirmed to fail with exit 2 (`INVALID_REQUEST: invalid path
segment "com/nodegroup"`), and `--system-node-toleration` alone was
confirmed to not reach NATS (`nats.podTemplate.merge.spec.tolerations`
rendered empty; only the operator's `controllerManager.tolerations` was
set) -- both are why the overrides above are required rather than optional.

On an in-place `helm upgrade` from the regenerated bundle, disabling NATS
removes its StatefulSet but does not delete its PVC; inspect
`kubectl get pvc -n dynamo-system -l app.kubernetes.io/name=nats` before
deciding whether to retain or delete it.

**Separately, and more importantly than the NATS opt-out above:** bumping
the operator without also bumping any standing `DynamoGraphDeployment`'s
runtime image is its own hazard, independent of NATS. An older runtime
under a newer operator is the same version-skew class that caused the
frontend discovery panic fixed in #1193 -- setting `DYN_EVENT_PLANE=zmq`
on the old workload is defense in depth, not a substitute for bumping its
image to match the operator. AICR's own inference-perf workload tags its
runtime images with the recipe's `dynamo-platform` chart version, so it
moves with the operator.

### `dynamo-platform`: reusing an existing StorageClass for the GB200 model-weights cache

On GB200 (`a4x-highgpu-4g`) GKE leaves, `dynamo-platform` bundles a fixed
`a4x-compatible` StorageClass
(`recipes/components/dynamo-platform/manifests/a4x-storage-class.yaml`) so
the `inference-perf` model-weights cache PVC has somewhere Hyperdisk-backed
to bind, since those nodes can't attach Persistent Disk at all. See
[GKE GB200 networking](../integrator/gke-gb200-networking.md#storage-prerequisites).

Redirecting the cache PVC to a different, already-existing StorageClass,
via the recipe's `inference-model-cache-storage-class` constraint or the
`AICR_INFERENCE_PERF_MODEL_CACHE_STORAGE_CLASS` catalog env (see
[Validation](validation.md)), doesn't stop AICR from also rendering
`a4x-compatible`. If a StorageClass named `a4x-compatible` already exists on the
cluster under someone else's ownership, adopting it into this release's
Helm lifecycle either fails the install or takes over an object this bundle
doesn't need. Opt out of rendering it at bundle time with:

```bash
aicr bundle --recipe recipes/overlays/gb200-gke-cos-inference-dynamo.yaml \
  --set dynamo-platform:a4xStorageClass.create=false \
  --output ./bundle
```

`a4xStorageClass.create` is a bundling-time toggle read by AICR itself, not
an `ai-dynamo` chart value. It never reaches the rendered Helm values.

### `gpu-operator` and `nvidia-dra-driver-gpu`: shared ComputeDomain CRD

`gpu-operator` and `nvidia-dra-driver-gpu` (and `nvidia-dra-driver-gpu-ocp`)
both ship the `computedomains.resource.nvidia.com` CRD. In `gpu-operator`
v26.7.0 the two copies disagreed on schema: the operator's copy required
`spec.numNodes` and carried no default. `gpu-operator` v26.7.1 ships a copy
identical to the DRA driver chart's (0.5.0 and 0.5.1 ship the same CRDs), so
the two charts no longer contend.

**Argo CD.** Bundles built with `gpu-operator` v26.7.0 carried an
`ignoreDifferences` entry and `RespectIgnoreDifferences=true` on the
`gpu-operator` `Application` to stop Argo CD reconciling the CRD back and
forth. AICR no longer emits either. An existing Argo CD deployment converges
once the `gpu-operator` `Application` syncs v26.7.1, because both
`Application`s then apply the same CRD. An external `--data` layer that pins
`gpu-operator` back to v26.7.0 alongside a DRA driver brings the reconcile
loop back on Argo CD; move that pin to v26.7.1.

**Helm and Flux.** AICR's Helm and Flux deployments leave an installed
`computedomains` CRD unchanged on upgrade. `gpu-operator` is not marked
`ownsCRDs`, so its Flux `HelmRelease` keeps helm-controller's default
`spec.upgrade.crds: Skip` and the `helm` deployer generates no CRD step for it;
the chart's own CRD upgrade hook (`operator.upgradeCRD`) does not cover
`computedomains`. A cluster first installed with `gpu-operator` v26.7.0
therefore keeps that release's stricter copy after upgrading. Set `spec.numNodes`
explicitly on every `ComputeDomain`, as AICR's own manifests do; `0` is valid
under both copies.

**OpenShift (OLM).** The `gpu-operator-ocp-olm` Subscription pins
`gpu-operator-certified.v26.7.3` on the certified `v26.7` channel. That
bundle's `computedomains` CRD, read from the certified bundle image, has a
schema identical to the DRA driver chart's (0.5.1), as does the `gpu-operator`
v26.7.3 Helm chart's. Its CSV declares ownership of
`computedomains` and `computedomaincliques`, while `nvidia-dra-driver-gpu-ocp`
also installs `computedomains` from its chart. This pairing has not yet been
verified on a live OpenShift cluster; see
[NVIDIA/aicr#2969](https://github.com/NVIDIA/aicr/issues/2969).

### `gpu-operator` and `nvidia-dra-driver-gpu`: argocd-helm rejects install-time driver-ownership values

An `argocd-helm` bundle that ships `gpu-operator`, `nvidia-dra-driver-gpu` or
their `-ocp` variants now carries `templates/aicr-driver-ownership-lock.yaml`.
The chart fails to render when an install-time value touches `driver.enabled`,
`toolkit.enabled` or `hostPaths.driverInstallDir` under `gpuoperator`
(`gpuoperatorocp`), or `nvidiaDriverRoot` under `dradriver` (`dradriverocp`),
including a parent of one of these keys, a `null`, or a value identical to the
bundled one (see [Override values](bundling.md#override-values)). Earlier
bundles accepted these values. Sibling values such as
`gpuoperator.driver.version` are unaffected.

An existing install can still be carrying such a value without passing it
again:

- `helm upgrade --reuse-values` (or `--reset-then-reuse-values`) reapplies the
  values supplied to the previous release, and so does a plain `helm upgrade`
  that passes no values, so the upgrade fails on a value an earlier install
  set. `helm get values <release>` lists them.
- The bundle's parent Application forwards the values given to `helm install`
  (its `helm.valuesObject`), and a root Application you maintain yourself
  (`deployer.includeRootApp=false`) carries its own `helm` values or
  parameters. Argo CD renders the new chart version with them, and the sync
  fails with the same message.

A failed render applies nothing, so the running release is unchanged. To
upgrade, move each ownership value to bundle time and regenerate:
`aicr bundle --set gpuoperator:driver.enabled=...`, or, when the recipe's
selected profile owns the path (the AKS `gpuStack` profile), regenerate the
recipe with `aicr recipe --profile gpuStack=...`. Then drop the value from the
install: upgrade with `--reset-values`, passing the values you still need
explicitly, and remove it from any Application that sets it.

### `nvidia-dra-driver-gpu`: `0.5.0` to `0.5.1`

Multi-node ComputeDomains need DRA driver 0.5.1 where the API server enables
the `OwnerReferencesPermissionEnforcement` admission plugin. OpenShift enables
that plugin by default, and some other distributions (NVKE among them) do too.
With DRA driver 0.5.0 the compute-domain daemon has no `delete` permission on
`computedomaincliques`, so the second and subsequent daemons joining a
ComputeDomain's existing NVLink clique cannot register: the first daemon creates
the clique, the rest are refused when they add themselves to its
`ownerReferences`. On GB200 and GB300, where the nodes of an NVLink domain share
one clique, the ComputeDomain then never covers more than one of them and NVLS
or MNNVL workloads stay in `PodInitializing`. 0.5.1 grants the verb
([kubernetes-sigs/dra-driver-nvidia-gpu#1527](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/issues/1527));
both `nvidia-dra-driver-gpu` and `nvidia-dra-driver-gpu-ocp` pin it. A cluster
still running 0.5.0 shows the daemon logging `cannot set an ownerRef on a
resource you can't delete`.

0.5.1 is otherwise a patch release: CRDs and workload names are unchanged, and
nothing needs changing on upgrade. One compatibility note: the chart's
ResourceSlice `ValidatingAdmissionPolicy` now matches the kubelet plugin's real
ServiceAccount, so its node restriction applies for the first time. It needs
node-bound ServiceAccount tokens, which Kubernetes 1.32 and later (the chart's
floor) provide.

### `mariadb-operator`: `26.3.0` or `26.6.0` to `26.10.1`

`26.10.0` changes the replication configuration rendered by the MariaDB init
container and the replication liveness probe served by the agent, so the data
plane has to move with the operator, and `26.10.1` keeps that requirement.
`updateStrategy.autoUpdateDataPlane` defaults to `false`, so an operator
upgraded without setting it first runs `26.10.1` against init and agent
containers left at the prior version.

The init container and agent are the HA data plane, so they exist only where
Galera or replication is enabled. AICR's accounting database ships as a single
non-HA instance (`galera.enabled: false`, `replicas: 1`), so steps 1 and 5
below are inert for it: the field is accepted and does nothing. They matter for
any HA `MariaDB` the same operator manages. List what you have with:

```bash
kubectl get mariadb -A -o custom-columns=NS:.metadata.namespace,NAME:.metadata.name,GALERA:.spec.galera.enabled,REPLICATION:.spec.replication.enabled
```

Fresh installs are unaffected, and so is a cluster already on `26.10.0`:
upstream's `26.10.1` guide applies only when coming from before `26.10.x`, and
`26.10.1` adds only optional CRD fields. A cluster on a `25.x` release or
earlier is not covered by the steps below: upstream's `25.10.0` guide runs a
replication migration script, and it and the `25.08.0` guide forbid skipping
intermediate versions, so follow upstream's guides up to `26.3.0` first. To
migrate an existing cluster from `26.3.0` or `26.6.0`, set the flag **before**
the operator moves, then upgrade CRDs first and the operator second:

1. Enable data-plane auto-update on every **HA** MariaDB the operator manages,
   substituting each one's name and namespace. AICR's own accounting database
   (`mariadb` in namespace `slurm`) is not HA, so it needs no patch:
   ```bash
   NAME="my-mariadb"      # replace with the HA MariaDB's name
   NAMESPACE="databases"  # replace with its namespace
   kubectl patch mariadb "${NAME}" -n "${NAMESPACE}" --type merge \
     -p '{"spec":{"updateStrategy":{"autoUpdateDataPlane":true}}}'
   ```
   With Argo CD or Flux, do not patch the live resource. Set
   `spec.updateStrategy.autoUpdateDataPlane: true` in the desired configuration
   the application syncs, commit it, and sync it before step 2, then confirm
   the live value with
   `kubectl get mariadb <name> -n <namespace> -o jsonpath='{.spec.updateStrategy.autoUpdateDataPlane}'`.
   A pruning or self-healing sync restores whatever git says, and if git still
   says `false` when the upgraded operator first reconciles an HA `MariaDB`,
   the operator's Galera and replication defaulting keep the old init and
   agent images: the data-plane upgrade is skipped and the waits in step 4
   time out. Keep `true` in git until step 4 passes.
2. Upgrade `mariadb-operator-crds` to `26.10.1` **in place**. With Helm or
   helmfile, confirm which namespace the existing release is in first, because
   Helm scopes a release by namespace: without `--namespace` the request lands
   in whatever namespace the kubeconfig context points at and `--install` does
   not find the existing release. The install it attempts instead fails Helm's
   ownership check, because the existing CRDs carry the original release's
   `meta.helm.sh/release-namespace` annotation. `mariadb-system` is the
   registry default and no overlay overrides it, but an inherited bundle may
   differ.
   ```bash
   # Helm and helmfile only.
   helm list -A | grep mariadb-operator-crds
   helm upgrade --install mariadb-operator-crds \
     oci://ghcr.io/mariadb-operator/charts/mariadb-operator-crds \
     --version 26.10.1 --namespace mariadb-system
   ```
   With Argo CD or Flux, sync the `mariadb-operator-crds` application or
   HelmRelease to `26.10.1` before the operator instead. With Terraform, steps 2
   and 3 are one `terraform apply` of the regenerated bundle: the chart ships its
   CRDs as templates, so the in-place upgrade applies them, and the module graph
   moves the operator only after this release. Never `helm uninstall`, prune,
   delete or `terraform destroy` the CRD release: that deletes the CRDs and
   cascade-deletes every `MariaDB`, `User`, `Database` and `Grant` with them.
3. Upgrade `mariadb-operator` to `26.10.1` (re-run `install.sh`, `helmfile
   apply`, `terraform apply` on the regenerated bundle, or sync the release).
4. For each HA MariaDB enabled in step 1, wait until the `26.10.1` data plane
   is running before continuing. The `Updated` and `Ready` conditions cannot
   show this: the operator computes both against whatever StatefulSet exists,
   so they are already `True` before `26.10.1` first reconciles the resource,
   and a flag reverted at that point leaves `26.10.1` keeping the old init and
   agent images. The waits below cannot pass on that old state. Set the name,
   namespace and replica count, and list one pod per replica, `${NAME}-0` up to
   `${NAME}-<replicas-1>`:
   ```bash
   NAME="my-mariadb"      # replace with the HA MariaDB's name
   NAMESPACE="databases"  # replace with its namespace
   REPLICAS=3             # replace with its replica count
   IMG="ghcr.io/mariadb-operator/mariadb-operator:26.10.1"
   # The StatefulSet renders the new data plane.
   kubectl wait sts "${NAME}" -n "${NAMESPACE}" --timeout=10m \
     --for=jsonpath='{.spec.template.spec.initContainers[?(@.name=="init")].image}'="${IMG}"
   kubectl wait sts "${NAME}" -n "${NAMESPACE}" --timeout=10m \
     --for=jsonpath='{.spec.template.spec.containers[?(@.name=="agent")].image}'="${IMG}"
   # Every pod runs it. One name per replica.
   kubectl wait pod "${NAME}-0" "${NAME}-1" "${NAME}-2" -n "${NAMESPACE}" --timeout=15m \
     --for=jsonpath='{.status.initContainerStatuses[?(@.name=="init")].image}'="${IMG}"
   kubectl wait pod "${NAME}-0" "${NAME}-1" "${NAME}-2" -n "${NAMESPACE}" --timeout=15m \
     --for=jsonpath='{.status.containerStatuses[?(@.name=="agent")].image}'="${IMG}"
   # The roll has finished.
   kubectl wait sts "${NAME}" -n "${NAMESPACE}" --timeout=15m \
     --for=jsonpath='{.status.updatedReplicas}'="${REPLICAS}"
   kubectl wait sts "${NAME}" -n "${NAMESPACE}" --timeout=15m \
     --for=jsonpath='{.status.readyReplicas}'="${REPLICAS}"
   ```
   The operator writes the new images into the `MariaDB` spec before it
   renders the StatefulSet, so once the template carries them step 5 can no
   longer take them back; the pod and replica waits confirm the roll itself.
   A resource that names its own init or agent image, such as a mirror, keeps
   that repository and takes only the `26.10.1` tag, so set `IMG` to match.
   Name the pods rather than selecting them with `-l`: a label selector
   resolves the pod list once, so a pod being recreated when the command
   starts is never waited on, while a missing named pod fails the command and
   you rerun it. The replica counts mean something only after the image waits,
   because before the new template exists they already equal the replica
   count for the old revision. Skip non-HA instances: they have no init or
   agent container, so these waits run to their timeout.
5. Return the flag to `false` on every instance enabled in step 1, so a later
   operator bump does not update the data plane unattended. With Argo CD or Flux, set it back to `false` in the
   desired configuration, commit it, and sync, only after step 4 passes.

`26.10.0` also changes the operator's default server image to
`mariadb:12.3.3`, and `26.10.1` keeps it. AICR pins `mariadb:11.8.10` by tag
and index digest in `recipes/components/slurm-accounting-mariadb/values.yaml`,
so a cluster bundled from this recipe stays on `11.8.10`; the pin also puts the
server image into the rendered `MariaDB` resource, where the BOM records it.
Where the accounting database already runs, the first bundle that carries the
digest changes that resource's `spec.image` string, so the operator restarts the
database pod once and slurmdbd loses its database for the length of that
restart. Plan the bundle upgrade for a quiet window. The pod then runs the build
the digest names, which can be a later patch release, or a later rebuild of the
same tag, than the one it last pulled. A database first reconciled by operator `26.3.0`, which AICR never
shipped, was given that release's default,
`docker-registry1.mariadb.com/library/mariadb:11.8.5`, so it also moves registry
and patch version.

AICR v1.1.0 through v1.1.2 pinned `mariadb:11.8.8`, and releases before the
`11.8.10` pin carry `11.8.9`. Moving from one of those releases to a bundle that
pins `11.8.10` changes the rendered `spec.image` while
the chart stays at `26.10.1`, so the operator recreates `mariadb-0` and, with one
replica, the accounting database is unavailable until the new pod is Ready.
`aicr upgrade-check` does not report this, because no chart version moves. It
applies only to `aicr-provided` accounting, the one mode that installs this
component. Plan the upgrade for a quiet window, and after the apply run the
`await-accounting-restart` wait from this component's upgrade record
(`recipes/components/slurm-accounting-mariadb/upgrades.yaml`).

Existing `MariaDB` resources keep their image. The operator writes its default
into `spec.image` the first time it reconciles a resource, so every resource it
already manages carries an image, and upgrading the operator does not change
it. Only a `MariaDB` created after the upgrade from a manifest that omits
`spec.image` comes up on `12.3.3`, such as one re-created on a rebuilt cluster.
Live objects cannot show that exposure, so check the manifests they are created
from instead: every `MariaDB` in your Helm values, Kustomize trees and GitOps
repositories should set `spec.image`. For one a Helm release creates, print the
manifest as rendered, before the operator filled anything in:

```bash
RELEASE="my-release"       # replace with the Helm release name
NAMESPACE="my-namespace"   # replace with its namespace
helm get manifest "${RELEASE}" -n "${NAMESPACE}"
```

A `kind: MariaDB` document there with no `image:` under `spec` comes up on
`12.3.3` the next time it is created.

### `agentgateway`: upgrading across breaking releases

AICR pins the `agentgateway` and `agentgateway-crds` charts in the component
registry, and a pin bump can cross upstream releases that document breaking
changes — to JWT claim enforcement, LLM token accounting, policy merging,
cross-namespace route delegation, managed API-key metadata, Istio identity,
Gateway API and `TCPRoute` handling, MCP guardrails, standalone auth, and image
base. Whether any of that reaches you depends entirely on which agentgateway
resources exist in your cluster, and the answer differs sharply between what
AICR generates and what you author yourself.

**AICR-generated bundles are unaffected.** A bundle creates exactly two
agentgateway resources: an `AgentgatewayParameters` that carries deployment and
service shape only, and the `inference-gateway` `Gateway`. It ships no
`AgentgatewayPolicy`, `AgentgatewayBackend`, `AgentgatewayModel`, or
`HTTPRoute` — so the breaking changes land on surface AICR never populates.

**Resources you author yourself are exposed**, and AICR can neither detect nor
migrate them. Before applying a bundle whose agentgateway pin moved, check
whether you have any:

```bash
(
  if ! kinds=$(kubectl api-resources --api-group=agentgateway.dev -o name); then
    echo "discovery incomplete — retry; do not read this as clear" >&2; exit 1
  fi
  if [ -z "$kinds" ]; then
    echo "no agentgateway.dev kinds registered — the chart is not installed" >&2; exit 0
  fi
  for kind in $kinds; do
    kubectl get "$kind" -A || { echo "listing $kind failed — retry" >&2; exit 1; }
  done
)
```

The kinds are discovered rather than named because the API group grows across
chart versions — `AgentgatewayModel` only exists from v1.4.0 — so naming them
would fail with `the server doesn't have a resource type` on exactly the older
pins whose operators most need to run this. The status checks matter for the
same reason: an unhealthy aggregated APIService (a down metrics-server or
custom-metrics adapter, and `prometheus-adapter` is in AICR's own component
set) makes `kubectl api-resources` exit non-zero, the substitution yields an
empty list, and the loop would silently report clean. Empty output *plus* an
error means retry, not clear.

Routes you authored live in the Gateway API group rather than
`agentgateway.dev`, so the sweep above does not see them — and they are exactly
what the cross-namespace route delegation change affects:

```bash
(
  kubectl get httproutes,grpcroutes -A \
    -o custom-columns='NS:.metadata.namespace,NAME:.metadata.name,PKIND:.spec.parentRefs[*].kind,PNS:.spec.parentRefs[*].namespace,PARENTS:.spec.parentRefs[*].name' \
    || { echo "route listing failed — retry" >&2; exit 1; }
)
```

Read the rows by their parent:

- `PKIND: Gateway` naming `inference-gateway` — a route you attached to the
  AICR gateway.
- `PKIND: HTTPRoute` with a `PNS` that differs from `NS` — cross-namespace
  route-to-route delegation. From v1.5.0 this requires a `ReferenceGrant` in
  the child's namespace authorizing the parent's namespace, where previously
  none was needed. Confirm `kubectl get referencegrants -A` covers each one
  before upgrading, or the delegation stops being accepted.
- `PKIND: HTTPRoute` with an empty `PNS` — same-namespace delegation, which the
  change does not affect. `parentRefs[].namespace` is optional and defaults to
  the route's own namespace, so empty is the same-namespace signal.

One caveat on the command: a route with several `parentRefs` where only some
set `namespace` will have its `PNS` column misalign, because JSONPath omits the
missing entries rather than padding them. Describe those routes individually
with `kubectl get <httproute-or-grpcroute> <name> -n <ns> -o yaml` rather than
trusting the columns.

AICR's own `AgentgatewayParameters` named `system-proxy` in
`agentgateway-system` is expected. If nothing else appears here, nothing you
authored in the `agentgateway.dev` group is affected — but that is not the
whole check. A cluster with no custom agentgateway resources and no routes can
still hold an `agentgateway` Gateway outside `agentgateway-system`, which stops
reconciling once the namespace list is scoped. Finish with the Gateway
inventory in
[which namespaces the controller may provision Gateways in](#agentgateway-which-namespaces-the-controller-may-provision-gateways-in)
before concluding the upgrade needs nothing from you. Anything else returned means read the upstream release notes
for every version between the old and new pin and validate off-production
first — a multi-version jump has to absorb every breaking change in between,
not just the newest one. Use the
[component version matrix](https://github.com/NVIDIA/aicr/blob/main/docs/user/component-version-matrix.md) to find which versions
those are.

One limit worth stating plainly: AICR CI exercises **fresh installs** of a
pinned chart, not in-place upgrades from an older pin. A green release
validates that the new version deploys and passes its health checks. It is not
an in-place upgrade certification.

### `agentgateway`: which namespaces the controller may provision Gateways in

From chart v1.5.0 the controller's write permissions are scoped by
`rbac.gatewayNamespaces`, and AICR sets it to `agentgateway-system` — the one
namespace it provisions the `inference-gateway` Gateway in. The chart's own
default is an empty list, which binds the write role (Deployments, DaemonSets,
Secrets, ServiceAccounts, ConfigMaps, Services, HPAs, PDBs) with a
*ClusterRoleBinding*, letting a network-facing controller write those objects
in every namespace on the cluster.

Scoping narrows that **write** reach to the namespaces you name, and nothing
else. Two things it does not contain. The controller's read role is a separate
`ClusterRole` bound cluster-wide regardless of this value, and it carries
`get`/`list`/`watch` on Secrets — so a scoped controller can still read every
Secret in the cluster. And the write role still grants `daemonsets`, so a
DaemonSet created in a permitted namespace still schedules pods onto every
node. Treat the controller as privileged rather than contained; scoping is
worth doing, but it is not the control that keeps it away from your Secrets.

The consequence for you is that **only Gateways in the listed namespaces are
provisioned**. A Gateway elsewhere is accepted by the API server but never gets
an address — the controller cannot create its Deployment or Service there. The
Gateway reports it: v1.8.1 sets `Programmed=False` with reason
`DeploymentFailed` when those writes are denied, so
`kubectl get gateway <name> -n <ns> -o yaml` shows the cause in `status.conditions`,
with matching `forbidden` errors in the controller log. This is
about where the *Gateway* lives; routes are unaffected, and `HTTPRoute`s in any
namespace still attach to the AICR gateway.

Upgrading an existing cluster is where this bites. A Gateway that reconciles
today under the chart's unscoped default stops once the list is scoped without
its namespace, so inventory what you have before upgrading:

```bash
(
  kubectl get gateways.gateway.networking.k8s.io -A \
    -o custom-columns='NS:.metadata.namespace,NAME:.metadata.name,CLASS:.spec.gatewayClassName' \
    || { echo "Gateway listing failed — retry" >&2; exit 1; }
)
```

Every namespace holding a Gateway with `CLASS: agentgateway` belongs in the
list. To add them:

```bash
aicr bundle -r recipe.yaml \
  --set-json agentgateway:rbac.gatewayNamespaces='["agentgateway-system","my-gateways"]'
```

Two constraints on that edit. The namespaces **must already exist** — the chart
creates a `RoleBinding` in each, and naming one that has not been created fails
the install. And the key is a list, so it needs `--set-json`: a plain
`--set agentgateway:rbac.gatewayNamespaces=my-gateways` writes a bare string and
the chart's `range` over it fails at render, the same list-versus-string trap
described for `allowedSourceRanges` above.

### `kueue`: 0.18.x to 0.19.x

Upstream's 0.19 notes ask you to review the `.0` notes for every minor version
you cross. Coming from AICR's previous pin of 0.18.2 that is discharged, so
0.19.0 is the floor here. If you are upgrading from an AICR release older than
the 0.18.2 pin, read the 0.17.0 and 0.18.0 notes as well.

One change alters behavior on a default install. The rest apply only if you
author Kueue objects yourself or have re-enabled an integration AICR trims.

**`WaitForPodsReady` is on by default from 0.19.0.** The v1beta2 configuration
has no enable switch for it: the controller defaults the block
unconditionally, so an existing install that never set `waitForPodsReady`
inherits it on upgrade. The effective values come from the Kueue binary rather
than from the commented example in the chart, and a running 0.19.3 controller
reports them as:

```yaml
waitForPodsReady:
  blockAdmission: false
  recoveryTimeout: 30m0s
  requeuingStrategy:
    backoffBaseSeconds: 60
    backoffMaxSeconds: 3600
    timestamp: Eviction
  timeout: 30m0s
```

What changes for a running cluster: a workload whose pods do not all become
ready inside 30 minutes is evicted and requeued instead of holding its quota,
and a running workload that loses readiness for 30 minutes is evicted the same
way. On 0.18.2 the first case held its GPU quota while never running, so for
most clusters this is the better behavior. `blockAdmission` stays false, so an
evicted workload does not stall the queue behind it.

AICR inherits this rather than pinning it. If 30 minutes is wrong for your
workloads, set a different timeout rather than trying to switch the feature
off: the `DisableWaitForPodsReady` feature gate is already deprecated upstream
and is slated for removal in 0.21. Note that AICR pins
`managerConfig.controllerManagerConfigYaml` as a single string, and Helm does
not merge into a string, so changing one key means supplying the whole block
rather than overriding `waitForPodsReady` on its own.

**Rename any device-class mapping or resource transformation named `pods`.**
Kueue reserves that exact resource name for the request it synthesizes from the
PodSet count, and refuses it in four positions: `resources.transformations[].input`,
that entry's `multiplyBy`, any key of its `outputs`, and
`resources.deviceClassMappings[].name` (the last additionally requires
`KueueDRAIntegration`, which has defaulted on since 0.18). Through 0.19.2 an entry
using it was accepted and then silently discarded, or left the Workload pending
indefinitely. 0.19.3 adds a real
refusal and holds it behind the alpha `ReservedResourceNameValidation` feature
gate, which is off by default in 0.19 so that existing clusters can rename
first.

Upstream's release note says the controller-manager "will fail to start", which
holds only once that gate is on. Checked against 0.19.3 on kind with
`resources.transformations[0].input: pods` in the configuration: at the default
gate setting the controller came up `1/1 Running` with 0 restarts, and adding
`--feature-gates=ReservedResourceNameValidation=true` to the same
configuration crash-looped it at startup with

```text
Unable to validate the configuration
resources.transformations[0].input: Invalid value: "pods": the key is reserved for internal kueue use
```

So a 0.19.3 upgrade does not break on this by itself. Rename anyway, while the
gate is still off. The check applies to the controller Configuration, not to
ClusterQueue `coveredResources`. AICR ships neither block, so a default install
has nothing to rename, but both are reachable through typed overrides on the
`kueue` component:

```bash
kubectl get configmap kueue-manager-config -n kueue-system \
  -o jsonpath='{.data.controller_manager_config\.yaml}' \
  | grep -nE "^[[:space:]]*-?[[:space:]]*(input|multiplyBy|name)[[:space:]]*:[[:space:]]*[\"']?pods[\"']?([[:space:]]+#.*)?[[:space:]]*\$|^[[:space:]]*[\"']?pods[\"']?[[:space:]]*:"
```

Helm renders this ConfigMap through `fromYaml | toYaml`, so a value written as
`input: "pods" # rename me` reaches it normalized to `input: pods`, quotes and
comment dropped. The pattern accepts quotes, a trailing comment and arbitrary
spacing anyway, so it still reports a hit against a ConfigMap that was applied
directly or installed by another tool and never passed through that
normalization.

No output means nothing to do. Rename any hit to a qualified name such as
`example.com/pods`. In the same change, move the ClusterQueue
`coveredResources` and `nominalQuota` meant for the transformed resource to the
new name. A `pods` quota that limits pod count stays as it is.

**Workloads you author yourself are validated more strictly from 0.19.1.**
Topology-aware scheduling is on by default (`TopologyAwareScheduling` since
0.14) and so is the new check (`TASValidateWorkloadSliceSize` at 0.19), so this
needs no change in AICR to take effect. It reaches only `Workload` objects you
create directly or through your own controller, not those Kueue builds from a
Job. After upgrading, a Workload is rejected unless `podSetSliceRequiredTopology`
is paired with a `podSetSliceSize` greater than zero, `podSetSliceSize` is
absent when that topology field is absent, and every
`podsetSliceRequiredTopologyConstraints` entry has a positive size. For a phased
rollout, disable `TASValidateWorkloadSliceSize`, clean up the invalid Workloads,
then re-enable it. While you are in there, fix any negative `subGroupCount` on a
Workload: 0.19 only warns about it, but 0.20 rejects it at the API level.

**If you turned topology-aware scheduling off, the gate the release note names
is not enough.** `TASRecomputeAssignmentWithinSchedulingCycle` is new in 0.19
and defaults on, and the 0.19.1 note tells you to set it false before upgrading
when TAS is disabled. That is necessary and not sufficient. Checked against
0.19.3 on kind: with `TopologyAwareScheduling=false` alone the manager exits at
startup with `conflicting feature gates detected` and eight causes, and the
Deployment crash-loops. Applying the release note's instruction on top of that,
so `TASRecomputeAssignmentWithinSchedulingCycle=false` as well, still
crash-loops. Seven sub-gates default on and each requires TAS
(`TASHandleOverlappingFlavors`, `TASFailedNodeReplacement`,
`TASFailedNodeReplacementFailFast`, `TASReplaceNodeOnPodTermination`,
`TASReplaceNodeOnNodeTaints`, `TASMultiLayerTopology`,
`TASRecomputeAssignmentWithinSchedulingCycle`), and `TASProfileMixed`, on by
default since 0.15, fails on its own with `cannot use a TAS profile with TAS
disabled`. The manager reached `1/1 Running` only with all nine set false
together.

From 0.19.6 there is a tenth: `TASPartialSlices` is new in 0.19.6,
defaults on, and requires TAS, so at 0.19.6 the nine above still fail with
`TASPartialSlices requires TopologyAwareScheduling to be enabled`. Checked
against 0.19.6 by running kueue's own feature-gate validation:
`TopologyAwareScheduling=false` alone fails with nine causes, the nine gates
above fail with that one, and all ten set false together pass. Releases before
0.19.6 do not know the gate and reject it with
`unrecognized feature gate: TASPartialSlices`, so set the tenth in the same
change that moves kueue to 0.19.6, not ahead of it. `TASGroupedPodSetSlicing`
also requires TAS from 0.19.6 but defaults off in 0.19, so there it matters only
if you turned it on. 0.20 turns it on with two more; see
[0.19.x to 0.20.x](#kueue-019x-to-020x). AICR sets no feature gates for kueue, so a default install is
unaffected and stays unaffected. This reaches only a cluster that disabled TAS
through an override on the `kueue` component, in either
`controllerManager.featureGates` or a `featureGates:` block inside
`managerConfig.controllerManagerConfigYaml`; both were checked and fail
identically, and kueue rejects setting the two at once. Given the cost, the
cheaper path is to drop the override and leave TAS on.

**If you re-enabled an integration AICR trims, check these too.** AICR pins
`integrations.frameworks` to `batch/job`, JobSet and TrainJob, so the following
are inert on a default install and matter only if you added the framework back
through an override:

- `ray.io/raycluster`: the autoscaler sidecar is now counted against quota.
  Budget an extra 500m CPU and 512Mi memory per head pod, or whatever
  `spec.autoscalerOptions.resources` sets, or admission starts failing.
- `ray.io/rayjob` with `submissionMode: SidecarMode`: the submitter sidecar is
  now counted against quota. Budget an extra 500m CPU and 200Mi memory per head
  pod.
- `leaderworkerset.x-k8s.io/leaderworkerset`: `spec.leaderWorkerTemplate.size`
  is immutable while Kueue manages the LeaderWorkerSet. Recreate at the new size
  rather than resizing in place. `spec.replicas` stays mutable.

If you add MultiKueue through an override and use `locationType: Path`, the
kubeconfig has to be mounted into the `kueue-controller-manager` pod under
`/etc/multikueue/kubeconfigs`. Moving the file on a node is not enough, because
the path is resolved inside the controller's own filesystem.
`MultiKueueKubeConfigPathValidation` is alpha and off by default in 0.19 and
upstream expects to turn it on later, so prefer `locationType: Secret` or
`ClusterProfile` rather than taking that dependency.

### `kueue`: 0.19.x to 0.20.x

Coming from AICR's previous pin of 0.19.14, the only `.0` notes to read are
0.20.0's. AICR pins 0.20.11 rather than an earlier 0.20 patch: 0.20.0 through
0.20.5 left kube-apiserver unable to initialize its watch cache for five Kueue
CRDs, because the controller stopped serving the conversion webhook those CRDs
still name. 0.21 is not taken yet; it removes `v1beta1` from the CRDs entirely.

A default install needs nothing. AICR's own Kueue objects are `v1beta2`, Kueue
first installed by AICR has only ever stored `v1beta2`, and AICR sets no
feature gates. The rest applies if you author Kueue objects or clients
yourself, or set feature gates or resource mappings through an override on the
`kueue` component.

**`kueue.x-k8s.io/v1beta1` is no longer served.** The CRDs still list it with
`served: false`, so a manifest, script or client that reads or writes it gets
not found. Move them to `v1beta2` first. Then check what the CRDs have stored:

```bash
kubectl get crd -o custom-columns=NAME:.metadata.name,STORED:.status.storedVersions \
  | grep kueue.x-k8s.io
```

If any row lists `v1beta1`, some objects may still be stored in it. Run
upstream's
[`migrate-to-v1beta2.sh`](https://github.com/kubernetes-sigs/kueue/blob/v0.20.11/hack/migrate-to-v1beta2.sh)
while 0.19.x is still running, so it can list them through `v1beta1`. It
rewrites each object so it is stored as `v1beta2`.

**Feature gate overrides can stop the controller from starting.** 0.20 removes
eight gates and refuses to start on a gate it does not know:
`HierarchicalCohorts`, `MultiKueueAllowInsecureKubeconfigs`,
`MultiKueueRedoAdmissionOnEvictionInWorker`,
`MultiKueueWaitForWorkloadAdmitted`, `ObjectRetentionPolicies`,
`PropagateBatchJobLabelsToWorkload`, `SchedulerTimestampPreemptionBuffer` and
`SkipFinalizersForPodsSuspendedByParent`. Remove any your override names.

0.20 also checks every gate dependency at startup and turns on more gates that
depend on others. If your override turns off a gate in the first column, set
every gate beside it to `false` in the same list:

| Gate turned off | Also set to `false` |
|---|---|
| `TopologyAwareScheduling` | `TASHandleOverlappingFlavors`, `TASFailedNodeReplacement`, `TASFailedNodeReplacementFailFast`, `TASReplaceNodeOnPodTermination`, `TASReplaceNodeOnNodeTaints`, `TASMultiLayerTopology`, `TASRecomputeAssignmentWithinSchedulingCycle`, `TASProfileMixed`, `TASPartialSlices`, `TASGroupedPodSetSlicing`, `TASLeaderPodSetFeasibility`, `TASNodeFeasibilityForAllLevels` |
| `AdmissionFairSharing` | `AdmissionFairSharingAnchorAtQuotaReservation` |
| `MultiKueue` | `MultiKueueReuseClientConnectionConfigForWorkers` |
| `FlavorFungibility` | `FlavorFungibilityPreserveScanProgress` |
| `SchedulingEquivalenceHashing` | `SchedulingEquivalenceHashingIgnorePodSetName` |

Checked by running Kueue's own feature-gate validation at 0.19.14 and 0.20.11:
the last four gates pass when turned off alone at 0.19.14 and fail at 0.20.11.
`TASNodeFeasibilityForAllLevels` and
`AdmissionFairSharingAnchorAtQuotaReservation` are new in 0.20 and 0.19.14
rejects them as unrecognized, so make these changes in the same change that
moves Kueue to 0.20.11, not ahead of it.

**A resource named `pods` now stops the controller.** 0.20 turns the
`ReservedResourceNameValidation` gate on by default, so a `pods` entry in
`resources.transformations` or `resources.deviceClassMappings`, which 0.19
accepted with the gate off, stops the controller from starting. Find and rename
it, and move the ClusterQueue quota meant for it to the new name, as
[0.18.x to 0.19.x](#kueue-018x-to-019x) describes. A `pods` quota that limits
pod count stays as it is.

**Defaults that change behavior.** A workload that names no priority class now
gets the WorkloadPriorityClass named `default`, if you created one; AICR ships
none. An unadmitted Workload's `QuotaReserved` condition carries a finer
reason, such as `WaitingForQuota`, so alerts that match on the reason need a
look. A Topology whose lowest level is not `kubernetes.io/hostname` now checks
fit per node, so a workload that fits a domain's total but no single node is no
longer admitted; AICR's Topologies end at the hostname. Log keys and verbosity
levels changed across 0.20.x, which log-based alerts may depend on.

**TrainJob needs Trainer v2.3 or later.** Upstream states that Trainer v2.2 and
v2.3 are not API compatible, and 0.20 supports v2.3. No AICR recipe installs
Kueue beside an older Trainer: the `platform=kueue` leaves include no Trainer,
and `gb300-eks-ubuntu-training-kubeflow`, which holds Trainer `2.2.1`, includes
no Kueue. If you combined them yourself, move Trainer to v2.3 or later as part
of this upgrade; see [`kubeflow-trainer`: 2.2.x to 2.4.0](#kubeflow-trainer-22x-to-240).

If you re-enabled `ray.io/rayservice` through an override, read the 0.20.0
release notes: a Kueue-managed RayService that uses zero-downtime upgrades now
needs the `ElasticJobsViaWorkloadSlices` gate and the `kueue.x-k8s.io/elastic-job`
annotation.

### `kubeflow-trainer`: `2.2.x` to `2.4.0`

`2.4.0` bundles JobSet `0.13.0`, whose webhook certificate Secret no longer declares `data`, which ends the Argo CD reconcile loop on it ([#3425](https://github.com/NVIDIA/aicr/issues/3425)); the trainer's own Secret stopped declaring `data` in `2.3.0`. An existing `2.2.x` install cannot move to it in one step. Upstream requires every `2.0` to `2.2` install to run `2.3.0` first, and `2.3.0` moves the Trainer CRDs out of the chart's `crds/` directory into its templates, so Helm now owns them as release resources.

1. **Helm, Helmfile, Flux, Fleet and Terraform:** mark the three Trainer CRDs as belonging to the release before upgrading, or the upgrade fails with `invalid ownership metadata`. Argo CD needs no preparation.
2. Set the `kubeflow-trainer` componentRef version to `2.3.0` in the recipe file you generated with `aicr recipe`, regenerate the bundle from it (`aicr bundle --recipe`) and deploy it. Under Flux, Fleet and Argo CD, which apply it on their next reconcile, first wait until `kubectl get deployment kubeflow-trainer-controller-manager -n <NAMESPACE> -o jsonpath='{.spec.template.spec.containers[*].image}'` shows `trainer-controller-manager:v2.3.0`. On every deployer, then wait for `kubectl rollout status deployment/kubeflow-trainer-controller-manager -n <NAMESPACE>` to complete. A Deployment reports available while the old controller pod still serves mid-rollout. Use the Trainer release namespace for `<NAMESPACE>`. Edit the generated recipe, not an overlay: an overlay that inherits `platform-kubeflow` cannot set the version, because the mixin's ref for `kubeflow-trainer` collides with one the overlay declares. Under Argo CD with JobSet installed by Trainer, `2.3.0` still bundles JobSet `0.12.0`, so the reconcile loop on `jobset-webhook-server-cert` and its TLS failures persist until step 3 is synced.
3. Before deploying the `2.4.0` bundle, make sure no MPI-based TrainJob is suspended and every `replicatedJob` in a runtime you authored has a name of 20 characters or fewer. The `2.4.0` CRDs enforce the name limit when a runtime is created or changed.

   **JobSet installed by Trainer.** On Helm, Helmfile, Flux, Fleet and Terraform, use the command under [Upgrading components that own CRDs](#upgrading-components-that-own-crds) with `CHART=oci://ghcr.io/kubeflow/charts/kubeflow-trainer`, `VERSION=2.4.0` and `EXCLUDE_SUBCHARTS=lws`. Helm leaves the CRD in `crds/` at its old schema, which prunes fields JobSet `0.13.0` writes. The JobSet CRD has no conversion webhook. The exclusion leaves out the LeaderWorkerSet CRD, which uses one. Argo CD applies the bundled JobSet CRD on sync.

   **Separately managed JobSet (`jobset.install: false`).** On every deployer, bring the standalone JobSet release to at least `0.13.0` before applying the Trainer bundle. Use the standalone release's CRD upgrade workflow. If that workflow leaves CRDs in place, as Helm does, run the same CRD-apply command with `CHART=oci://registry.k8s.io/jobset/charts/jobset`, `VERSION` set to the target JobSet chart version, and `MANAGER` set to the standalone CRD's field manager. Leave `EXCLUDE_SUBCHARTS` unset. Apply the matching CRD before upgrading the standalone controller. If the installed CRD already matches, skip reapplying it.

   Deploy the `2.4.0` bundle once those prerequisites are met.

Do not roll back or uninstall while on `2.3.0`, and leave Terraform's `atomic` off for that step: its CRD templates lack the `helm.sh/resource-policy: keep` annotation `2.4.0` adds, so a rollback to `2.2.x` deletes the CRDs and every TrainJob with them. `aicr upgrade-check` and the bundle's `UPGRADING.md` print the exact commands for each deployer.

`gb300-eks-ubuntu-training-kubeflow` stays on `2.2.1`, the Trainer version NVCRE v0.16.0 documents (see [Enabling NVCRE](#enabling-nvcre)), so its upgrade path is unchanged for now. `h100-eks-ubuntu-training-kubeflow` and `h100-aks-ubuntu-training-kubeflow` follow the registry to `2.4.0` through `platform-kubeflow`, so they take the sequence above like any other kubeflow overlay. An overlay that enabled nvcre with `mixins: [platform-kubeflow]` and no `kubeflow-trainer` ref of its own resolves Trainer to `2.4.0` the same way; `setup status` reports it as unsupported.

### `nodewright-operator`: `v0.18.0` renames `Skyhook` to `NodeWright`

Upstream `v0.18.0` renames the `skyhook.nvidia.com/v1alpha1 Skyhook` API to
`nodewright.nvidia.com/v1alpha1 NodeWright`, moves `DeploymentPolicy` to the
same group, and shifts the on-node annotation, label and finalizer prefix. An
operator-side mirror migrates each existing object for you, but completion
status is then written **only** on the new kind: the attempt to mirror it back
to the legacy object fails in a reconcile conflict loop, so `Skyhook.status`
stays empty on a cluster where tuning has genuinely finished.

The legacy object also becomes **read-only**. The post-rename admission webhook
rejects any spec, `pause` or `disable` change to a `Skyhook`, so the first
attempt to alter tuning after the upgrade fails outright rather than the
cluster merely reporting a stale status. Deletions and identical re-applies are
still accepted, which is why a steady-state sync keeps working and the break
surfaces only on a real edit. Operate the `NodeWright` instead.

AICR resolves the served API group by discovery rather than assuming either
one, so a bundle validates against an operator from either side of the rename.
The runtime-required taint is read from the operator's own Deployment for the
same reason: `v0.18.0` moved its default key from `skyhook.nvidia.com` to
`nodewright.nvidia.com`, and a gate that assumed the old key passed silently
instead of waiting for the taint to clear.

Upstream's own account of the rename is
[`docs/getting-started/migration.md`](https://github.com/NVIDIA/nodewright/blob/main/docs/getting-started/migration.md),
which sets a hard operational prerequisite for the upgrade itself:
[every `Skyhook` must be `complete` with no nodes in progress](https://github.com/NVIDIA/nodewright/blob/main/docs/getting-started/migration.md#prerequisite-all-skyhooks-must-be-complete)
before the operator is upgraded. It is a requirement rather than a
recommendation — the migration relabels the operator's package and per-node
ConfigMaps so the post-rename operator adopts them, and that flow assumes no
in-flight package work to disrupt. `paused` and `disabled` objects are fine to
leave as they are. Check with:

```bash
kubectl get skyhooks.skyhook.nvidia.com \
  -o custom-columns=NAME:.metadata.name,STATUS:.status.status,INPROGRESS:.status.nodesInProgress
```

`aicr upgrade-check` reports every boundary. The transition record at
`recipes/components/nodewright-operator/upgrades.yaml` describes `v0.18.0` (the
rename, the prerequisite above, and per-deployer steps), then `v0.19.0`,
`v0.19.1`, `v0.20.0`, `v0.21.0` and `v0.22.0` separately, each `safe`. Crossing the rename is
`manual` whatever you land on, and you do **not** have to stop at `v0.18.0` to
get past it:

```console
$ aicr upgrade-check --from older.yaml --to new.yaml --deployer helm
COMPONENT            FROM     TO       VERDICT  NOTES
nodewright-operator  v0.16.0  v0.22.0  manual   6 minors, 5 steps

$ aicr upgrade-check --from cur.yaml --to new.yaml --deployer helm
COMPONENT            FROM     TO       VERDICT  NOTES
nodewright-operator  v0.18.0  v0.22.0  safe     4 minors, verified
```

`v0.19.0` also changes drain timing: an interrupt now begins roughly the
longest `terminationGracePeriodSeconds` on the node later than before, and
`spec.drainConfig.timeout` — which has no default — bounds time-to-drain rather
than time-to-accept-evictions. AICR's tuning CRs declare interrupts and set no
timeout, so an undrainable pod holds its node in `in_progress` without bound.
Set a timeout on the CRs you author if you need that wait bounded.

`v0.20.0` refuses to start on a runtime-required taint key with a DNS prefix or
longer than 53 characters, and `aicr bundle` rejects such a `--workload-gate`
key, so a bundle that builds carries a valid one. It also no longer uncordons a
node it did not cordon.

`v0.21.0` drains `kube-system` pods like any other namespace instead of
skipping them, so CoreDNS and similar workloads are evicted before an
interrupt rather than killed by the reboot. Pods that tolerate the
`node.kubernetes.io/unschedulable` taint are still skipped, as in every
namespace. Eviction honors any PodDisruptionBudget that covers a pod; a
workload with no budget can lose every replica on the nodes drained together.
A `kube-system` budget that allows no disruptions holds the drain the same way as
in any other namespace, without bound unless the CR sets
`spec.drainConfig.timeout`. With the default `drainConfig`, an evicted pod's
`emptyDir` data is deleted and a pod with no controller is not recreated.
Before upgrading, check that `kubectl get pdb -n kube-system` shows
`ALLOWED DISRUPTIONS` of at least 1 for workloads on nodes NodeWright
interrupts.

`v0.22.0` rejects a `NodeWright` create or package edit that leaves a
`dependsOn` cycle. AICR's tuning CRs declare acyclic chains; check any
`NodeWright` or `Skyhook` you added yourself before upgrading. An existing
cyclic `NodeWright` schedules no packages, and a cyclic `Skyhook` the mirror
has not converted yet never gets one; repair either by the upstream
[recovery procedure](https://github.com/NVIDIA/nodewright/blob/main/docs/user-guide/custom-resource.md#recovering-an-existing-dependency-cycle).
A package version bump now
admits nodes through `interruptionBudget`, so nodes read `waiting` rather than
`in_progress` right after one. Deleting a runtime-required `NodeWright` now
removes its taint from nodes no other runtime-required `NodeWright` selects,
but taints left by deletions on earlier versions stay; see
[when the taint is removed](https://github.com/NVIDIA/nodewright/blob/main/docs/user-guide/runtime-required.md#when-is-the-runtime-required-taint-removed-from-a-node).
AICR bundles pass the chart's values on every deployer, but a hand-run
`helm upgrade --reuse-values` from `v0.21.0` fails on the chart's new
`packagePolicy` block; pass the values file or `--reset-then-reuse-values`.

The legacy `Skyhook` group, its `runtime-required` taint key and the
`skyhook_*` metrics are served through `v0.22.x` and removed upstream in
`v0.23.0`. A pin at or above that is not reachable until the remaining
`skyhook.nvidia.com` references in the `nodewright-operator` health check and
the `vera-rubin-nvl72-rke2-ubuntu-*` overlays are migrated.

### `kube-prometheus-stack`: `84.5.0` keeps only the runtime Prometheus

From `84.5.0`, AICR runs only the prometheus-operator and one Prometheus, which
serves the components that query metrics at runtime
([ADR-026](https://github.com/NVIDIA/aicr/blob/main/docs/design/026-nktp-telemetry-collection.md)).
`nktp` collects cluster telemetry instead. The upgrade:

- deletes Grafana, Alertmanager, `node-exporter`, `kube-state-metrics`, the
  default rules, and the dashboards;
- stops loading PrometheusRules, Probes, and ScrapeConfigs;
- keeps only the series AICR components declare;
- moves Prometheus from its PVC to an `emptyDir`, so its history is lost.

1. Export any Grafana dashboards, Alertmanager configuration, and
   PrometheusRules you still need.
2. Deploy the new bundle, upgrading `kube-prometheus-stack` before `nktp`:
   `nktp`'s `node-exporter` can't start while the old one holds host port
   9100. The operator recreates Prometheus, so `prometheus-adapter`'s metrics
   are unavailable for about 30 seconds.
3. Delete what the release leaves behind:

   ```bash
   kubectl delete pvc --ignore-not-found -n monitoring prometheus-kube-prometheus-prometheus-db-prometheus-kube-prometheus-prometheus-0
   kubectl delete secret --ignore-not-found -n monitoring kube-prometheus-admission
   kubectl delete service --ignore-not-found -n kube-system kube-prometheus-kubelet
   ```

To roll back, uninstall `nktp` before redeploying the previous bundle.
Both NKTP and `kube-prometheus-stack` run `node-exporter` on host port 9100.
If the cleanup Jobs cannot schedule, follow the
[NKTP cleanup procedure](#nktp-telemetry-pipeline) for `helm` and `helmfile`, or for
`argocd` and `argocd-helm`.

Otherwise, run `helm uninstall nktp-post -n nktp`, if that release exists, and
then `helm uninstall nktp -n nktp` (use `privileged-nktp` with the `os-talos`
mixin), or remove `nktp-post` and `nktp` through your deployer. The uninstall keeps
the namespace, the `opentelemetry.io` CRDs, the operator's leader election Lease, the
`/var/lib/nktp/log-checkpoints` directory on each node, and, except under Argo CD, the
namespace-labeling hook's ServiceAccount and RBAC from NKTP 0.5.0. When retiring
NKTP, remove that directory from each node after its collector stops, and the Lease and
the hook's resources as
[NKTP Telemetry Pipeline](#nktp-telemetry-pipeline) describes.

### `kube-prometheus-stack`: `88.6.5` runs Prometheus from a distroless image

From `88.6.5`, Prometheus runs from its distroless image,
`quay.io/prometheus/prometheus:v3.14.0-distroless` (upstream made it the
chart's default in `85.0.0`). A cluster already on `84.5.0` upgrades in place
with no steps: the operator replaces the Prometheus pod once, and its
`emptyDir` history starts again. Two things change:

- A private registry that mirrors the stack's images needs the `-distroless`
  Prometheus tag before the upgrade, or the new pod can't pull its image.
  [`aicr mirror list`](air-gap-mirror.md) run against the new recipe includes
  it.
- The Prometheus container has no shell, so `kubectl exec` into it no longer
  works.

A cluster below `84.5.0` also follows the steps in the section above.

### `kube-prometheus-stack`: `96.2.1` drops the operator's wildcard RBAC

From `96.2.1`, the stack runs prometheus-operator `v0.95.2` and Prometheus
`v3.17.0`, still distroless, with `prometheus-operator-crds` `33.0.2`. A
cluster on `88.6.5` upgrades in place with no steps, `prometheus-operator-crds`
first, as the bundle's dependency order already does. What changes:

- The `kube-prometheus-operator` ClusterRole names its verbs for each resource
  instead of granting `*` (upstream `91.0.0`), which clears its CIS Kubernetes
  Benchmark 5.1.3 finding. It no longer grants `delete` on pods (upstream
  `93.0.0`). It still reads and writes ConfigMaps and Secrets in every
  namespace, with named verbs.
- The operator and Prometheus carry a `kubernetes.io/os: linux` nodeSelector
  (upstream `92.0.0`), so each restarts once and Prometheus's `emptyDir`
  history starts again. A nodeSelector you set keeps its keys and gains this
  one.
- From upstream `90.0.0` the chart creates a non-expiring service account
  token Secret by default, for its control-plane ServiceMonitors to
  authenticate with. AICR turns those ServiceMonitors off, and its values set
  `prometheus.serviceAccount.createTokenSecret: false`, so no token Secret is
  created. An overlay that turns `kubernetesServiceMonitors` back on should
  also set `prometheus.controlPlaneScrapeClass.enabled: true`. That scrape
  class authenticates them with the Prometheus pod's rotated projected token,
  so no Secret is needed. They use it in place of any default scrape class
  the bundle writes, so the PromQL scrape scope's keep list no longer filters
  them and Prometheus stores every apiserver, kubelet, cAdvisor, etcd and
  other control-plane series they expose. Its resources (1Gi memory) and
  `emptyDir` (2Gi) are sized for the declared series, so on a large cluster
  it can be OOMKilled or evicted, which breaks the metrics prometheus-adapter
  serves to the HPA. The overlay must also give
  `prometheus.controlPlaneScrapeClass` `metricRelabelings` that keep only the
  series it needs, or raise `prometheus.prometheusSpec.resources` and
  `storageSpec`. Without the scrape class, the chart fails to render until
  the overlay sets `createTokenSecret: true` or gives each control-plane
  ServiceMonitor an `authorization` of its own, as the chart's
  [UPGRADE.md](https://github.com/prometheus-community/helm-charts/blob/main/charts/kube-prometheus-stack/UPGRADE.md#from-89x-to-90x)
  describes. An overlay that uses the token Secret should also drop the
  operator's `88.x` `secretFieldSelector` that AICR's values keep, which
  leaves token Secrets out of its watch, so that a change to the token
  triggers a reconcile.
- A private registry that mirrors the stack's images needs the new tags before
  the upgrade. [`aicr mirror list`](air-gap-mirror.md) run against the new
  recipe includes them.
