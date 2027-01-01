<!--
Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
-->

# Container Image Inventory

This page lists every container image AICR can deploy across all registered components. It is the canonical reference for security review, air-gap planning, and any workflow that needs to know "what does AICR pull onto my cluster."

The image set below is regenerated from the live Helm chart catalog, the embedded manifests under `recipes/components/*/manifests/`, and the images an operator launches at run time that a component declares in `recipes/components/<name>/images.yaml`. The auto-generated section is refreshed weekly by the [`bom-refresh`](https://github.com/NVIDIA/aicr/actions/workflows/bom-refresh.yaml) GitHub Action, which opens a chore PR whenever upstream chart rerenders cause drift. Contributors changing recipes are expected to regenerate locally with `make bom-docs` and commit the result alongside their change.

In the charts and manifests, each container's `image:` field is read, and so is any of its `args`, `command` or `env` values that is a whole image reference with a tag or digest and a registry host that contains a `.` or is `localhost`, optionally with a port. In `args` and `command`, the value after the first `=` in an element that starts with `-` is also checked, and an `env` value is checked only as a whole and skipped when a later entry of the same name always replaces it. That is how a chart passes an operator the images it launches, such as kube-prometheus-stack's `--prometheus-config-reloader=<image>`. A value tagged with a Kubernetes taint effect, such as `nvidia.com/gpu:NoSchedule`, is not listed.

A machine-readable **CycloneDX 1.6 JSON** companion to this page is produced by `make bom` and published as a release asset. Tooling that consumes SBOMs (Trivy, Grype, Cosign attestation, in-toto) should prefer the JSON; this Markdown is the human-readable view.

## Driver images

The GPU Operator and Network Operator build their driver image tags on each node, so the version in a recipe is not itself a published tag. The GPU driver tag is `<version>-<os><os-version>` (for example `580.173.02-ubuntu24.04`); for `rhel` the GPU Operator uses only the major version (for example `580.173.02-rhel9`). The DOCA driver tag is `<version>-<os><os-version>-<arch>` (for example `doca3.4.0-26.04-0.8.6.0-0-ubuntu24.04-arm64`). The GPU Operator completes the GDRCopy (`gdrdrv`), GDS (`nvidia-fs`) and vGPU Manager (`vgpuManager`) tags the same way as the GPU driver, for example `gdrdrv:v2.6-ubuntu24.04`. No shipped recipe enables vGPU Manager, so the catalog lists none.

This list names the tags for the OS version (and, for DOCA, the architecture) that the recipes deploying that driver pin. Tags that also name each node's kernel (a GPU driver with `usePrecompiled: true`, such as the SUSE driver in `rke2-sles`, or a DOCA driver with `forcePrecompiled: true`) are not listed. A DOCA driver with `forcePrecompiled: false` uses a kernel-specific precompiled tag when the registry has one and otherwise builds from the listed standard tag on the node. The standard tag is therefore enough for a mirror, but the precompiled images it may pull from nvcr.io are not listed. A driver pinned by digest needs no extra tag. GDRCopy and GDS are containers of the operator-managed driver pod, so they are listed only for recipes that enable them and deploy that driver.

The catalog lists the driver version that the default chart render carries. Versions that a leaf recipe pins (such as `595.91.07` and `620.70.10`) are not listed; `aicr mirror list` gives the tags for one recipe.

<!-- BEGIN AICR-BOM -->
## Summary

- Components: **66**
- Unique images: **210**
- Distinct registries: **13**

Registries: `602401143452.dkr.ecr.us-west-2.amazonaws.com`, `cr.agentgateway.dev`, `cr.eu-north1.nebius.cloud`, `docker.io`, `gcr.io`, `ghcr.io`, `gke.gcr.io`, `nvcr.io`, `public.ecr.aws`, `quay.io`, `registry.access.redhat.com`, `registry.k8s.io`, `us-docker.pkg.dev`

_Rendering fidelity:_ `catalog-parity: charts are rendered with the shared recipes/components/<name>/values.yaml; per-recipe overlay overrides are not applied`

## Components

| Component | Type | Chart | Pinned Version | Images |
|-----------|------|-------|----------------|--------|
| agentgateway | helm | agentgateway | v1.8.1 | 2 |
| agentgateway-crds | helm | agentgateway-crds | v1.8.1 | 0 |
| aws-ebs-csi-driver | helm | aws-ebs-csi-driver/aws-ebs-csi-driver | 2.70.0 | 7 |
| aws-efa | helm | aws-efa-k8s-device-plugin | v0.5.29 | 1 |
| cert-manager | helm | jetstack/cert-manager | v1.21.4 | 5 |
| cert-manager-ocp | manifest | — | — | 0 |
| cert-manager-ocp-olm | manifest | — | — | 0 |
| dra-node-labeler | manifest | — | — | 1 |
| dranet | manifest | — | — | 1 |
| dynamo-platform | helm | dynamo-platform | 1.6.2 | 2 |
| gatekeeper | helm | gatekeeper/gatekeeper | 3.23.1 | 3 |
| gateway-api-crds | manifest | — | — | 0 |
| gcp-driver-installer | manifest | — | — | 3 |
| gke-gb200-rdma | manifest | — | — | 2 |
| gke-nccl-tcpxo | manifest | — | — | 4 |
| gpu-operator | helm | nvidia/gpu-operator | v26.7.3 | 15 |
| gpu-operator-ocp | manifest | — | — | 0 |
| gpu-operator-ocp-olm | manifest | — | — | 0 |
| grove | helm | grove-charts | v0.1.0-alpha.17 | 2 |
| k8s-aibom | helm | k8s-aibom | 1.7.1 | 1 |
| k8s-ephemeral-storage-metrics | helm | k8s-ephemeral-storage-metrics/k8s-ephemeral-storage-metrics | 1.22.1 | 1 |
| k8s-nim-operator | helm | k8s-nim-operator | 3.1.4 | 1 |
| k8s-nim-operator-ocp | helm | k8s-nim-operator | 3.1.4 | 1 |
| kai-scheduler | helm | kai-scheduler | v0.18.11 | 12 |
| knative-operator | helm | knative-operator | v1.23.1 | 2 |
| knative-serving | manifest | — | — | 0 |
| kube-prometheus-stack | helm | prometheus-community/kube-prometheus-stack | 96.9.1 | 5 |
| kubeflow-trainer | helm | kubeflow-trainer | 2.4.0 | 4 |
| kubeflow-training-operator | manifest | — | — | 2 |
| kueue | helm | kueue | 0.20.11 | 1 |
| lws | helm | lws | 0.10.0 | 1 |
| mariadb-operator | helm | mariadb-operator | 26.10.2 | 1 |
| mariadb-operator-crds | helm | mariadb-operator-crds | 26.10.2 | 0 |
| mpi-operator | manifest | — | — | 1 |
| network-operator | helm | nvidia/network-operator | 26.7.1 | 22 |
| network-operator-ocp | manifest | — | — | 0 |
| network-operator-ocp-olm | manifest | — | — | 0 |
| nfd | helm | node-feature-discovery | 0.20.1 | 1 |
| nfd-ocp | manifest | — | — | 0 |
| nfd-ocp-olm | manifest | — | — | 0 |
| nktp | helm | nktp | 0.5.0 | 9 |
| node-problem-detector | helm | node-problem-detector | 2.4.3 | 1 |
| nodewright-customizations | manifest | — | — | 8 |
| nodewright-operator | helm | nodewright | v0.22.0 | 3 |
| nvcre | helm | cluster-readiness-engine | v0.16.0 | 7 |
| nvidia-dra-driver-gpu | helm | dra-driver-nvidia-gpu | 0.5.1 | 1 |
| nvidia-dra-driver-gpu-ocp | helm | dra-driver-nvidia-gpu | 0.5.1 | 1 |
| nvsentinel | helm | nvsentinel | v1.36.0 | 7 |
| nvsentinel-mongodb | helm | psmdb-db | 1.24.0 | 5 |
| prometheus-adapter | helm | prometheus-community/prometheus-adapter | 5.5.0 | 1 |
| prometheus-adapter-ocp | helm | prometheus-community/prometheus-adapter | 5.5.0 | 1 |
| prometheus-operator-crds | helm | prometheus-community/prometheus-operator-crds | 34.0.0 | 0 |
| psmdb-operator | helm | psmdb-operator | 1.24.0 | 1 |
| rdma-modules | manifest | — | — | 1 |
| runai-cluster | helm | runai-cluster | 3.0.26 | 46 |
| slinky-drainer | manifest | — | — | 1 |
| slinky-drainer-crds | manifest | — | — | 0 |
| slinky-slurm | helm | slurm | 1.2.6 | 5 |
| slinky-slurm-operator | helm | slurm-operator | 1.2.6 | 2 |
| slinky-slurm-operator-crds | helm | slurm-operator-crds | 1.2.6 | 0 |
| slinky-topograph | helm | topograph/topograph | 1.3.0 | 1 |
| slurm-accounting-mariadb | helm | mariadb-cluster | 26.10.2 | 1 |
| snapshot | helm | snapshot | 0.2.0 | 4 |
| sriov-ib-networks | manifest | — | — | 0 |
| topograph | helm | topograph/topograph | 1.3.0 | 1 |
| workload-map | helm | karta | 0.4.1 | 2 |

## Version variants

These versions are explicitly pinned by the listed sources and differ
from the component's registry default above.

| Component | Variant Version | Declared By | Images |
|-----------|-----------------|-------------|--------|
| kubeflow-trainer | 2.2.1 | gb300-eks-ubuntu-training-kubeflow | 4 |
| network-operator | 25.7.0 | b300-mk8s-ubuntu-inference-dynamo | 22 |
| network-operator | 26.10.0 | gb200-nvke-ubuntu-training, l40s-nvke-ubuntu-inference, l40s-nvke-ubuntu-training, vera-rubin-nvl72-nvke-ubuntu-training | 22 |

## Images by component

### agentgateway

- `cr.agentgateway.dev/agentgateway:v1.8.1`
- `cr.agentgateway.dev/controller:v1.8.1`

### agentgateway-crds

_No images extracted._

### aws-ebs-csi-driver

- `public.ecr.aws/csi-components/csi-attacher:v4.13.1-eksbuild.1`
- `public.ecr.aws/csi-components/csi-node-driver-registrar:v2.18.1-eksbuild.1`
- `public.ecr.aws/csi-components/csi-provisioner:v6.4.1-eksbuild.1`
- `public.ecr.aws/csi-components/csi-resizer:v2.3.1-eksbuild.1`
- `public.ecr.aws/csi-components/csi-snapshotter:v8.7.1-eksbuild.1`
- `public.ecr.aws/csi-components/livenessprobe:v2.20.1-eksbuild.1`
- `public.ecr.aws/ebs-csi-driver/aws-ebs-csi-driver:v1.70.0`

### aws-efa

- `602401143452.dkr.ecr.us-west-2.amazonaws.com/eks/aws-efa-k8s-device-plugin:v0.5.20`

### cert-manager

- `quay.io/jetstack/cert-manager-acmesolver:v1.21.4`
- `quay.io/jetstack/cert-manager-cainjector:v1.21.4`
- `quay.io/jetstack/cert-manager-controller:v1.21.4`
- `quay.io/jetstack/cert-manager-startupapicheck:v1.21.4`
- `quay.io/jetstack/cert-manager-webhook:v1.21.4`

### cert-manager-ocp

_No images extracted._

### cert-manager-ocp-olm

_No images extracted._

### dra-node-labeler

- `docker.io/alpine/kubectl:1.38.0@sha256:3aadfa9152cc8d7aa76b75aa6104f4ee182b07013209d04a1b292aac83b65a5b`

### dranet

- `registry.k8s.io/networking/dranet:stable@sha256:3248d8a520584100a5e87a2b92039591ea3b83a5492cc3e2d881b20d3b18ada6`

### dynamo-platform

- `docker.io/library/python:3.12-slim@sha256:df5f432ededef71dda688441d1e57f631b2427541ac6cce5cf65da41745d3f76`
- `nvcr.io/nvidia/ai-dynamo/kubernetes-operator:1.6.2`

### gatekeeper

- `curlimages/curl:8.20.0`
- `openpolicyagent/gatekeeper-crds:v3.23.1`
- `openpolicyagent/gatekeeper:v3.23.1`

### gateway-api-crds

_No images extracted._

### gcp-driver-installer

- `cos-nvidia-installer:fixed`
- `gcr.io/gke-release/nvidia-partition-gpu@sha256:e226275da6c45816959fe43cde907ee9a85c6a2aa8a429418a4cadef8ecdb86a`
- `gke.gcr.io/pause:3.8@sha256:880e63f94b145e46f1b1082bb71b85e21f16b99b180b9996407d61240ceb9830`

### gke-gb200-rdma

- `gke.gcr.io/pause:3.8@sha256:880e63f94b145e46f1b1082bb71b85e21f16b99b180b9996407d61240ceb9830`
- `us-docker.pkg.dev/gce-ai-infra/gpudirect-gib/nccl-plugin-gib-arm64:v1.1.2@sha256:6b7950cac6e6833661d4206920f5633b6e361b18bfd5315b63f9bf4a4b84a80e`

### gke-nccl-tcpxo

- `gcr.io/gke-release/nri-device-injector:1.0.25-gke.6@sha256:7704e2bd74b8edbb76b6913c7904cc2362f1fa887c4d4aba7b19778ea353537c`
- `gke.gcr.io/pause:3.8@sha256:880e63f94b145e46f1b1082bb71b85e21f16b99b180b9996407d61240ceb9830`
- `ubuntu:26.04@sha256:a8417def3fc37c2d8cf513fe69ef871d415a45a27847779fae461c5047710edd`
- `us-docker.pkg.dev/gce-ai-infra/gpudirect-tcpxo/nccl-plugin-gpudirecttcpx-dev:v1.0.15@sha256:4c9f0de3f39455a2ea35e844e0fc92564ca5629f6b03250fde40e8160719dae4`

### gpu-operator

- `nvcr.io/nvidia/cloud-native/dcgm:4.6.1-1-ubuntu24.04`
- `nvcr.io/nvidia/cloud-native/gdrdrv:v2.6-ubuntu24.04`
- `nvcr.io/nvidia/cloud-native/gdrdrv:v2.6-ubuntu26.04`
- `nvcr.io/nvidia/cloud-native/k8s-cc-manager:v0.4.5`
- `nvcr.io/nvidia/cloud-native/k8s-driver-manager:v0.12.1`
- `nvcr.io/nvidia/cloud-native/k8s-mig-manager:v0.15.2`
- `nvcr.io/nvidia/cloud-native/nvidia-fs:2.29.4-ubuntu24.04`
- `nvcr.io/nvidia/cloud-native/nvidia-sandbox-device-plugin:v0.0.7`
- `nvcr.io/nvidia/cloud-native/vgpu-device-manager:v0.5.2`
- `nvcr.io/nvidia/driver:580.173.02-ubuntu24.04`
- `nvcr.io/nvidia/gpu-operator:v26.7.3`
- `nvcr.io/nvidia/k8s-device-plugin:v0.20.2`
- `nvcr.io/nvidia/k8s/container-toolkit:v1.20.2`
- `nvcr.io/nvidia/k8s/dcgm-exporter:4.6.1-4.8.4-distroless`
- `nvcr.io/nvidia/kubevirt-gpu-device-plugin:v1.6.1`

### gpu-operator-ocp

_No images extracted._

### gpu-operator-ocp-olm

_No images extracted._

### grove

- `ghcr.io/ai-dynamo/grove/grove-initc:v0.1.0-alpha.17`
- `ghcr.io/ai-dynamo/grove/grove-operator:v0.1.0-alpha.17`

### k8s-aibom

- `ghcr.io/googlecloudplatform/k8s-aibom@sha256:5abc2136c1084198f2ee16d35c99ac9583e9f6407f81d3ea628c3b5542fc5a57`

### k8s-ephemeral-storage-metrics

- `ghcr.io/jmcgrath207/k8s-ephemeral-storage-metrics:1.22.1`

### k8s-nim-operator

- `nvcr.io/nvidia/cloud-native/k8s-nim-operator:v3.1.4`

### k8s-nim-operator-ocp

- `nvcr.io/nvidia/cloud-native/k8s-nim-operator:v3.1.4`

### kai-scheduler

- `ghcr.io/kai-scheduler/kai-scheduler/admission:v0.18.11`
- `ghcr.io/kai-scheduler/kai-scheduler/binder:v0.18.11`
- `ghcr.io/kai-scheduler/kai-scheduler/helm-hooks:v0.18.11`
- `ghcr.io/kai-scheduler/kai-scheduler/nodescaleadjuster:v0.18.11`
- `ghcr.io/kai-scheduler/kai-scheduler/numa-placement-exporter:v0.18.11`
- `ghcr.io/kai-scheduler/kai-scheduler/operator:v0.18.11`
- `ghcr.io/kai-scheduler/kai-scheduler/podgroupcontroller:v0.18.11`
- `ghcr.io/kai-scheduler/kai-scheduler/podgrouper:v0.18.11`
- `ghcr.io/kai-scheduler/kai-scheduler/queuecontroller:v0.18.11`
- `ghcr.io/kai-scheduler/kai-scheduler/resourcereservation:v0.18.11`
- `ghcr.io/kai-scheduler/kai-scheduler/scalingpod:v0.18.11`
- `ghcr.io/kai-scheduler/kai-scheduler/scheduler:v0.18.11`

### knative-operator

- `gcr.io/knative-releases/knative.dev/operator/cmd/operator:v1.23.1`
- `gcr.io/knative-releases/knative.dev/operator/cmd/webhook:v1.23.1`

### knative-serving

_No images extracted._

### kube-prometheus-stack

- `quay.io/prometheus-operator/prometheus-config-reloader:v0.96.0`
- `quay.io/prometheus-operator/prometheus-operator:v0.96.0`
- `quay.io/prometheus/prometheus:v3.17.0`
- `quay.io/prometheus/prometheus:v3.17.0-distroless`
- `quay.io/thanos/thanos:v0.42.5`

### kubeflow-trainer

- `ghcr.io/kubeflow/trainer/trainer-controller-manager:v2.4.0`
- `pytorch/pytorch:2.11.0-cuda12.8-cudnn9-runtime@sha256:eee11b3b3872a8c838e35ef48f08b2d5def2080902c7f666831310ca1a0ef2be`
- `registry.k8s.io/jobset/jobset:v0.13.0`
- `us-docker.pkg.dev/gce-ai-infra/gpudirect-tcpxo/tcpgpudmarxd-dev:v1.0.21@sha256:8d9e10fd589a34ab8a0aa64f7e70ad075c8f1c69bea176350f8d211367697e3d`

### kubeflow-training-operator

- `docker.io/library/alpine:3.10`
- `ghcr.io/kubeflow/training-v1/training-operator:v1-93c5489@sha256:45aa299d92c21a1abc0e9731694f01be637ab5c6c9681a687aedf142b0468d45`

### kueue

- `registry.k8s.io/kueue/kueue:v0.20.11`

### lws

- `registry.k8s.io/lws/lws:v0.10.0`

### mariadb-operator

- `ghcr.io/mariadb-operator/mariadb-operator:26.10.2`

### mariadb-operator-crds

_No images extracted._

### mpi-operator

- `docker.io/mpioperator/mpi-operator:0.8.2@sha256:2740913e1802cbd24c9b16e143fbbfa99f0049e6d2946c8015bfd87c45ba6caa`

### network-operator

- `cr.eu-north1.nebius.cloud/marketplace/nebius/nvidia-network-operator/image/doca-driver:doca3.1.0-25.07-0.9.7.0-0-ubuntu24.04-amd64`
- `docker.io/library/busybox:1.38.0@sha256:850f8d5ddea5167d5818f023fbbf809d9dcffc9d3c844e597e26b27b401ab7d5`
- `ghcr.io/k8snetworkplumbingwg/multus-cni@sha256:6bebbda31416810875367484b8125026b2816885b79c89c2df863a6ed77dd4a6`
- `ghcr.io/k8snetworkplumbingwg/plugins@sha256:fd99966bdb5e7e7dc674aba612cecd224fffb8a4b37c0c384b7a60cb804023f4`
- `ghcr.io/k8snetworkplumbingwg/sriov-network-device-plugin@sha256:cabce074d10a0f1d62135e2cc5442d65b49094b95b8297fdd024a1a5f461319f`
- `ghcr.io/mellanox/k8s-rdma-shared-dev-plugin@sha256:9f468fdc4449e65e4772575f83aa85840a00f97165f9a00ba34695c91d610fbd`
- `ghcr.io/mellanox/nic-configuration-operator-daemon@sha256:35e38f05004116ee3c0489c9da9dc0639d69e0a75e9a5b90a5a44be2cdee72bd`
- `ghcr.io/mellanox/nic-configuration-operator@sha256:8e2247c3832bdbd8f046731a2be1cfbf446e2ff8eb1b173b7dea8965ed470796`
- `ghcr.io/mellanox/nvidia-k8s-ipam@sha256:47e1bb84ac97f9af49f97b49c2de44b4ba82b890b487880edc5c9adf86a176f7`
- `nvcr.io/nvidia/cloud-native/network-operator:v26.7.1`
- `nvcr.io/nvidia/doca/doca_telemetry@sha256:f0d3c4a00616343e74e465e259a7475d69920a8dbff530117253cb1939e366f6`
- `nvcr.io/nvidia/mellanox/doca-driver:doca3.2.0-25.10-1.2.8.0-2-ubuntu24.04-amd64`
- `nvcr.io/nvidia/mellanox/doca-driver:doca3.4.0-26.04-0.8.6.0-0-ubuntu24.04-arm64`
- `nvcr.io/nvidia/mellanox/k8s-rdma-shared-dev-plugin@sha256:840decfffc9948c5ee2c8596fde23a1f241eb7e679a9cc9ded97fc81165d614b`
- `nvcr.io/nvidia/mellanox/k8s-rdma-shared-dev-plugin@sha256:842b3816c66623cef061daf9d904c411085c525898e8b95777e531d77b3a7b4e`
- `nvcr.io/nvidia/mellanox/multus-cni@sha256:f4539e04013284b4c37021766852a8702190ac4b7d4e100dd15a5da883a43ec8`
- `nvcr.io/nvidia/mellanox/network-operator-init-container:network-operator-v26.7.1`
- `nvcr.io/nvidia/mellanox/nic-configuration-operator-daemon@sha256:77437fd7b9b6737b811d639266d77e46b50527fda192c6dd0d639fe0cb0468a4`
- `nvcr.io/nvidia/mellanox/nic-configuration-operator@sha256:50e3114bc7ead03c62ba8924fc274592243bb7fd6c994406db5a53c07fdbb13d`
- `nvcr.io/nvidia/mellanox/nvidia-k8s-ipam@sha256:f2f35a3576a03ef1f05a589185f8150f49ca0d60019917ad8a2a8749688c1b32`
- `nvcr.io/nvidia/mellanox/plugins@sha256:75408477333bb2aed761dafb521f34c91f734f969384882bb385ab1c892ccbdf`
- `nvcr.io/nvidia/mellanox/rdma-cni:network-operator-v26.7.1@sha256:7e5935818437bdeb3461f1c8a7107e2725dcba30a62e14bffcdaa4ea703d70f3`

### network-operator-ocp

_No images extracted._

### network-operator-ocp-olm

_No images extracted._

### nfd

- `registry.k8s.io/nfd/node-feature-discovery:v0.20.1`

### nfd-ocp

_No images extracted._

### nfd-ocp-olm

_No images extracted._

### nktp

- `busybox:latest`
- `docker.io/grafana/otel-lgtm:0.42.0`
- `ghcr.io/open-telemetry/opentelemetry-collector-releases/opentelemetry-collector-k8s:0.166.0`
- `ghcr.io/open-telemetry/opentelemetry-operator/opentelemetry-operator:0.162.0`
- `ghcr.io/open-telemetry/opentelemetry-operator/target-allocator:0.162.0`
- `quay.io/prometheus/node-exporter:v1.13.1`
- `registry.k8s.io/kube-state-metrics/kube-state-metrics:v2.21.0`
- `registry.k8s.io/kubectl:v1.35.11`
- `registry.k8s.io/kubectl:v1.35.12`

### node-problem-detector

- `registry.k8s.io/node-problem-detector/node-problem-detector:v1.35.1`

### nodewright-customizations

- `ghcr.io/nvidia/nodewright-packages/nvidia-setup:0.10.0@sha256:090b17713059b9d2a96a6eecb7540c98ec7f4603eaa9f9f3d5514b87b7c13e0d`
- `ghcr.io/nvidia/nodewright-packages/nvidia-setup:0.11.0@sha256:9fa79659a5301614201d92061a76914cb0b1cb64106fa7edc5665f5aa63097fe`
- `ghcr.io/nvidia/nodewright-packages/nvidia-setup:0.3.0@sha256:f17c951d60b519d097c20a3d9f49668f043a996adb31b9bb4db24a112a8f60a2`
- `ghcr.io/nvidia/nodewright-packages/nvidia-tuned:0.11.0@sha256:38e56b645a6e3234904e813c81b80dd79db3ba87721609eb6b6f452672b8a40a`
- `ghcr.io/nvidia/nodewright-packages/nvidia-tuned:0.11.1@sha256:d70ce00c80181d8fdeab29941a8370aced758aa6a9db9afdc5c095b6a142032a`
- `ghcr.io/nvidia/nodewright-packages/nvidia-tuned:0.11.2@sha256:7f4e0fa73dd935f391d404b6cdb48fec50c21853a5c2bb09fe89fc8e55f89083`
- `ghcr.io/nvidia/nodewright-packages/nvidia-tuning-gke:0.1.2@sha256:6671d49f006afdbeefd8858f1fa1216f7748205bc42edab3340210a2cc459a81`
- `ghcr.io/nvidia/skyhook-packages/shellscript:1.1.1@sha256:5414b06e52c090d0842704f2580798064362d771f12421ccc8888186b5f5a3cf`

### nodewright-operator

- `docker.io/alpine/kubectl:1.36.2@sha256:01d138ce994b684abc62d9cfdff44de42a4c8996dcc12626dd0193afc3fb5a95`
- `ghcr.io/nvidia/nodewright/agent:v7.0.0@sha256:7cf394273374142370473cd3df191b9a40d2d1a7f0ac119b922e5c90c88a592b`
- `ghcr.io/nvidia/nodewright/operator:v0.22.0@sha256:cd2a5f4c4240b81de9bf150c643696af8e03bea2eab416c7839ef2c8751d1e66`

### nvcre

- `ghcr.io/nvidia/cluster-readiness-engine/manager:v0.16.0@sha256:a4c7661e3f72c319e661d139bf3b6495376f5cf3af627450923df352765aa97e`
- `nvcr.io/nvidia/pytorch:25.06-py3@sha256:025d9b102b5436d4af8af58f12c6a46b7e5d16f19543b1d2cc4446bf2650b4f1`
- `nvcr.io/nvidia/pytorch:25.08-py3@sha256:ace9a848c0ae543317e3c4763b6b4248961c47902625abfe3c77a0fb931c50fb`
- `nvcr.io/nvidia/pytorch:26.01-py3@sha256:38ed2ecb2c16d10677006d73fb0a150855d6ec81db8fc66e800b5ae92741007e`
- `public.ecr.aws/hpc-cloud/nccl-tests:cuda12.8.1-efa1.43.2-ofiv1.16.3-ncclv2.27.7-1-testsv2.16.9@sha256:6cabd2c0c37bfa09921912919b747d3b804298966e28e301dbfefc5c7dd3bfe2`
- `public.ecr.aws/hpc-cloud/nccl-tests:cuda13.1.2-efa1.50.0-ofiv1.21.1-ncclv2.31.2-1-testsv2.20.0@sha256:d6e0dfcb291f8c931a7c38420a13667ae0d9b83a32e667a91ec768e96dc4a4bb`
- `us-docker.pkg.dev/gce-ai-infra/gpudirect-tcpxo/tcpgpudmarxd-dev:v1.0.21@sha256:8d9e10fd589a34ab8a0aa64f7e70ad075c8f1c69bea176350f8d211367697e3d`

### nvidia-dra-driver-gpu

- `registry.k8s.io/dra-driver-nvidia/dra-driver-nvidia-gpu:v0.5.1`

### nvidia-dra-driver-gpu-ocp

- `registry.k8s.io/dra-driver-nvidia/dra-driver-nvidia-gpu:v0.5.1`

### nvsentinel

- `ghcr.io/nvidia/nvsentinel/gpu-health-monitor:v1.36.0-dcgm-4.x`
- `ghcr.io/nvidia/nvsentinel/labeler:v1.36.0`
- `ghcr.io/nvidia/nvsentinel/metadata-collector:v1.36.0`
- `ghcr.io/nvidia/nvsentinel/nvidia-labeler:v1.36.0`
- `ghcr.io/nvidia/nvsentinel/platform-connectors:v1.36.0`
- `ghcr.io/nvidia/nvsentinel/pod-device-mapper:v1.36.0`
- `ghcr.io/nvidia/nvsentinel/syslog-health-monitor:v1.36.0`

### nvsentinel-mongodb

- `docker.io/percona/fluentbit:5.2.2-1@sha256:f0a87f7ed5d86ebad076b703f9ed406f3c3dee77b2f4180e624a08ef91beeb36`
- `docker.io/percona/mongodb_exporter:0.56.0@sha256:2c74ea4e64550c152146f5c8abee2abe911ad4321b65a921e423c6716371675a`
- `docker.io/percona/percona-backup-mongodb:2.18.0@sha256:35832f004f7945bd8eb6b7896347ea446a75c6d82afc0a7615eb7071eb750fb1`
- `docker.io/percona/percona-server-mongodb:8.0.38-16@sha256:60ec65283ad2108622762910fc964ed4a2617efd05301c691dcb203a04566d97`
- `docker.io/percona/pmm-client:3.12.0@sha256:b52450bf0f729d9732bbfdaaa6ff9258a7c5725c5aacbe632d2a72324f6464eb`

### prometheus-adapter

- `registry.k8s.io/prometheus-adapter/prometheus-adapter:v0.12.0`

### prometheus-adapter-ocp

- `registry.k8s.io/prometheus-adapter/prometheus-adapter:v0.12.0`

### prometheus-operator-crds

_No images extracted._

### psmdb-operator

- `docker.io/percona/percona-server-mongodb-operator:1.24.0@sha256:3175d33bdf68922a694947cf200180fe99b329361255a7553c78ede9c9654af3`

### rdma-modules

- `ghcr.io/nvidia/skyhook-packages/shellscript:1.1.1@sha256:5414b06e52c090d0842704f2580798064362d771f12421ccc8888186b5f5a3cf`

### runai-cluster

- `docker.io/valkey/valkey:9.0.4`
- `ghcr.io/dsx-ai-factory/workload-map/karta-operator:0.2.6`
- `ghcr.io/kai-scheduler/gpu-fractioning/fractiond:v0.1.9`
- `ghcr.io/kai-scheduler/gpu-fractioning/metricsd:v0.1.9`
- `ghcr.io/kai-scheduler/gpu-fractioning/mpsd:v0.1.9`
- `ghcr.io/kai-scheduler/gpu-fractioning/operator:v0.1.9`
- `ghcr.io/kai-scheduler/kai-resource-management/helm-hooks:v0.18.8`
- `ghcr.io/kai-scheduler/kai-resource-management/krm-operator:v0.18.8`
- `ghcr.io/kai-scheduler/kai-resource-management/nodepool-controller:v0.18.8`
- `ghcr.io/kai-scheduler/kai-resource-management/pod-group-assigner:v0.18.8`
- `ghcr.io/kai-scheduler/kai-resource-management/project-controller:v0.18.8`
- `ghcr.io/kai-scheduler/kai-scheduler/admission:v0.18.8`
- `ghcr.io/kai-scheduler/kai-scheduler/binder:v0.18.8`
- `ghcr.io/kai-scheduler/kai-scheduler/helm-hooks:v0.18.8`
- `ghcr.io/kai-scheduler/kai-scheduler/nodescaleadjuster:v0.18.8`
- `ghcr.io/kai-scheduler/kai-scheduler/numa-placement-exporter:v0.18.8`
- `ghcr.io/kai-scheduler/kai-scheduler/operator:v0.18.8`
- `ghcr.io/kai-scheduler/kai-scheduler/podgroupcontroller:v0.18.8`
- `ghcr.io/kai-scheduler/kai-scheduler/podgrouper:v0.18.8`
- `ghcr.io/kai-scheduler/kai-scheduler/queuecontroller:v0.18.8`
- `ghcr.io/kai-scheduler/kai-scheduler/resourcereservation:v0.18.8`
- `ghcr.io/kai-scheduler/kai-scheduler/scalingpod:v0.18.8`
- `ghcr.io/kai-scheduler/kai-scheduler/scheduler:v0.18.8`
- `nvcr.io/nvidia/runai-oss/accessrule-controller:3.0.26`
- `nvcr.io/nvidia/runai-oss/admission-controller:3.0.26`
- `nvcr.io/nvidia/runai-oss/advice-restart-controller:3.0.26`
- `nvcr.io/nvidia/runai-oss/agent:3.0.26`
- `nvcr.io/nvidia/runai-oss/anyworkload-controller:3.0.26`
- `nvcr.io/nvidia/runai-oss/application-controller:3.0.26`
- `nvcr.io/nvidia/runai-oss/cluster-api:3.0.26`
- `nvcr.io/nvidia/runai-oss/cluster-sync:3.0.26`
- `nvcr.io/nvidia/runai-oss/external-workload-integrator:3.0.26`
- `nvcr.io/nvidia/runai-oss/go-operator:3.0.26`
- `nvcr.io/nvidia/runai-oss/goofys:3.0.26`
- `nvcr.io/nvidia/runai-oss/helm-hooks-handler:3.0.26`
- `nvcr.io/nvidia/runai-oss/init-ca-base:3.0.26`
- `nvcr.io/nvidia/runai-oss/karta-migrate:3.0.26`
- `nvcr.io/nvidia/runai-oss/metrics-exporter:3.0.26`
- `nvcr.io/nvidia/runai-oss/runai-crd-upgrader:3.0.26`
- `nvcr.io/nvidia/runai-oss/runtime-rules:3.0.26`
- `nvcr.io/nvidia/runai-oss/shared-objects-controller:3.0.26`
- `nvcr.io/nvidia/runai-oss/status-updater:3.0.26`
- `nvcr.io/nvidia/runai-oss/workload-exporter:3.0.26`
- `quay.io/oauth2-proxy/oauth2-proxy:v7.15.4`
- `registry.access.redhat.com/ubi9/ubi-minimal:9.8`
- `registry.k8s.io/git-sync/git-sync:v4.7.0`

### slinky-drainer

- `ghcr.io/nvidia/nvsentinel/slinky-drainer:v1.36.0@sha256:031693746b62a558a6bf9ef9695ca333ffde74ed7d1e08bb02dfb2b1421e10b9`

### slinky-drainer-crds

_No images extracted._

### slinky-slurm

- `docker.io/library/alpine:3.23.3`
- `ghcr.io/slinkyproject/login-pyxis@sha256:9e782d1a645aff1dedc498d7a3256733cde55a152659f44716e8a5f0dca02028`
- `ghcr.io/slinkyproject/slurmctld:26.05-ubuntu26.04`
- `ghcr.io/slinkyproject/slurmd-pyxis@sha256:0c03f87d5b5725df2d11392702fb647922b3060c076e9ce4b4f13c9a67c904b3`
- `ghcr.io/slinkyproject/slurmrestd:26.05-ubuntu26.04`

### slinky-slurm-operator

- `ghcr.io/slinkyproject/slurm-operator-webhook:1.2.6`
- `ghcr.io/slinkyproject/slurm-operator:1.2.6`

### slinky-slurm-operator-crds

_No images extracted._

### slinky-topograph

- `nvcr.io/nvidia/topograph/topograph:v1.3.0`

### slurm-accounting-mariadb

- `mariadb:11.8.10@sha256:2b25eed044d8a905fc485627cd479a424b44561ae5f5a39b63cc3e89edbb20d8`

### snapshot

- `busybox:1.37.0@sha256:9db7b59979c38555a39def84a31fb98b5296952f9e3afd4f6f11f05b07adfab0`
- `ghcr.io/ai-dynamo/snapshot/agent:v0.2.0`
- `ghcr.io/ai-dynamo/snapshot/operator:v0.2.0`
- `ghcr.io/ai-dynamo/snapshot/pagebroker:v0.2.0`

### sriov-ib-networks

_No images extracted._

### topograph

- `nvcr.io/nvidia/topograph/topograph:v1.3.0`

### workload-map

- `ghcr.io/dsx-ai-factory/workload-map/dsx-workload-exporter:0.4.1`
- `registry.k8s.io/kubectl:v1.34.0`

### kubeflow-trainer@2.2.1 (variant)

- `ghcr.io/kubeflow/trainer/trainer-controller-manager:v2.2.1`
- `pytorch/pytorch:2.11.0-cuda12.8-cudnn9-runtime@sha256:eee11b3b3872a8c838e35ef48f08b2d5def2080902c7f666831310ca1a0ef2be`
- `registry.k8s.io/jobset/jobset:v0.11.0`
- `us-docker.pkg.dev/gce-ai-infra/gpudirect-tcpxo/tcpgpudmarxd-dev:v1.0.21@sha256:8d9e10fd589a34ab8a0aa64f7e70ad075c8f1c69bea176350f8d211367697e3d`

### network-operator@25.7.0 (variant)

- `cr.eu-north1.nebius.cloud/marketplace/nebius/nvidia-network-operator/image/doca-driver:doca3.1.0-25.07-0.9.7.0-0-ubuntu24.04-amd64`
- `docker.io/library/busybox:1.38.0@sha256:850f8d5ddea5167d5818f023fbbf809d9dcffc9d3c844e597e26b27b401ab7d5`
- `ghcr.io/k8snetworkplumbingwg/multus-cni@sha256:6bebbda31416810875367484b8125026b2816885b79c89c2df863a6ed77dd4a6`
- `ghcr.io/k8snetworkplumbingwg/plugins@sha256:fd99966bdb5e7e7dc674aba612cecd224fffb8a4b37c0c384b7a60cb804023f4`
- `ghcr.io/k8snetworkplumbingwg/sriov-network-device-plugin@sha256:cabce074d10a0f1d62135e2cc5442d65b49094b95b8297fdd024a1a5f461319f`
- `ghcr.io/mellanox/k8s-rdma-shared-dev-plugin@sha256:9f468fdc4449e65e4772575f83aa85840a00f97165f9a00ba34695c91d610fbd`
- `ghcr.io/mellanox/nic-configuration-operator-daemon@sha256:35e38f05004116ee3c0489c9da9dc0639d69e0a75e9a5b90a5a44be2cdee72bd`
- `ghcr.io/mellanox/nic-configuration-operator@sha256:8e2247c3832bdbd8f046731a2be1cfbf446e2ff8eb1b173b7dea8965ed470796`
- `ghcr.io/mellanox/nvidia-k8s-ipam@sha256:47e1bb84ac97f9af49f97b49c2de44b4ba82b890b487880edc5c9adf86a176f7`
- `nvcr.io/nvidia/cloud-native/network-operator:v25.7.0`
- `nvcr.io/nvidia/doca/doca_telemetry@sha256:f0d3c4a00616343e74e465e259a7475d69920a8dbff530117253cb1939e366f6`
- `nvcr.io/nvidia/mellanox/doca-driver:doca3.2.0-25.10-1.2.8.0-2-ubuntu24.04-amd64`
- `nvcr.io/nvidia/mellanox/doca-driver:doca3.4.0-26.04-0.8.6.0-0-ubuntu24.04-arm64`
- `nvcr.io/nvidia/mellanox/k8s-rdma-shared-dev-plugin@sha256:840decfffc9948c5ee2c8596fde23a1f241eb7e679a9cc9ded97fc81165d614b`
- `nvcr.io/nvidia/mellanox/k8s-rdma-shared-dev-plugin@sha256:842b3816c66623cef061daf9d904c411085c525898e8b95777e531d77b3a7b4e`
- `nvcr.io/nvidia/mellanox/multus-cni@sha256:f4539e04013284b4c37021766852a8702190ac4b7d4e100dd15a5da883a43ec8`
- `nvcr.io/nvidia/mellanox/network-operator-init-container:network-operator-v25.7.0`
- `nvcr.io/nvidia/mellanox/nic-configuration-operator-daemon@sha256:77437fd7b9b6737b811d639266d77e46b50527fda192c6dd0d639fe0cb0468a4`
- `nvcr.io/nvidia/mellanox/nic-configuration-operator@sha256:50e3114bc7ead03c62ba8924fc274592243bb7fd6c994406db5a53c07fdbb13d`
- `nvcr.io/nvidia/mellanox/nvidia-k8s-ipam@sha256:f2f35a3576a03ef1f05a589185f8150f49ca0d60019917ad8a2a8749688c1b32`
- `nvcr.io/nvidia/mellanox/plugins@sha256:75408477333bb2aed761dafb521f34c91f734f969384882bb385ab1c892ccbdf`
- `nvcr.io/nvidia/mellanox/rdma-cni:network-operator-v26.7.1@sha256:7e5935818437bdeb3461f1c8a7107e2725dcba30a62e14bffcdaa4ea703d70f3`

### network-operator@26.10.0 (variant)

- `cr.eu-north1.nebius.cloud/marketplace/nebius/nvidia-network-operator/image/doca-driver:doca3.1.0-25.07-0.9.7.0-0-ubuntu24.04-amd64`
- `docker.io/library/busybox:1.38.0@sha256:850f8d5ddea5167d5818f023fbbf809d9dcffc9d3c844e597e26b27b401ab7d5`
- `ghcr.io/k8snetworkplumbingwg/multus-cni@sha256:6bebbda31416810875367484b8125026b2816885b79c89c2df863a6ed77dd4a6`
- `ghcr.io/k8snetworkplumbingwg/plugins@sha256:fd99966bdb5e7e7dc674aba612cecd224fffb8a4b37c0c384b7a60cb804023f4`
- `ghcr.io/k8snetworkplumbingwg/sriov-network-device-plugin@sha256:cabce074d10a0f1d62135e2cc5442d65b49094b95b8297fdd024a1a5f461319f`
- `ghcr.io/mellanox/k8s-rdma-shared-dev-plugin@sha256:9f468fdc4449e65e4772575f83aa85840a00f97165f9a00ba34695c91d610fbd`
- `ghcr.io/mellanox/nic-configuration-operator-daemon@sha256:35e38f05004116ee3c0489c9da9dc0639d69e0a75e9a5b90a5a44be2cdee72bd`
- `ghcr.io/mellanox/nic-configuration-operator@sha256:8e2247c3832bdbd8f046731a2be1cfbf446e2ff8eb1b173b7dea8965ed470796`
- `ghcr.io/mellanox/nvidia-k8s-ipam@sha256:47e1bb84ac97f9af49f97b49c2de44b4ba82b890b487880edc5c9adf86a176f7`
- `nvcr.io/nvidia/cloud-native/network-operator:v26.10.0`
- `nvcr.io/nvidia/doca/doca_telemetry@sha256:f0d3c4a00616343e74e465e259a7475d69920a8dbff530117253cb1939e366f6`
- `nvcr.io/nvidia/mellanox/doca-driver:doca3.2.0-25.10-1.2.8.0-2-ubuntu24.04-amd64`
- `nvcr.io/nvidia/mellanox/doca-driver:doca3.4.0-26.04-0.8.6.0-0-ubuntu24.04-arm64`
- `nvcr.io/nvidia/mellanox/k8s-rdma-shared-dev-plugin@sha256:840decfffc9948c5ee2c8596fde23a1f241eb7e679a9cc9ded97fc81165d614b`
- `nvcr.io/nvidia/mellanox/k8s-rdma-shared-dev-plugin@sha256:842b3816c66623cef061daf9d904c411085c525898e8b95777e531d77b3a7b4e`
- `nvcr.io/nvidia/mellanox/multus-cni@sha256:f4539e04013284b4c37021766852a8702190ac4b7d4e100dd15a5da883a43ec8`
- `nvcr.io/nvidia/mellanox/network-operator-init-container:network-operator-v26.10.0`
- `nvcr.io/nvidia/mellanox/nic-configuration-operator-daemon@sha256:77437fd7b9b6737b811d639266d77e46b50527fda192c6dd0d639fe0cb0468a4`
- `nvcr.io/nvidia/mellanox/nic-configuration-operator@sha256:50e3114bc7ead03c62ba8924fc274592243bb7fd6c994406db5a53c07fdbb13d`
- `nvcr.io/nvidia/mellanox/nvidia-k8s-ipam@sha256:f2f35a3576a03ef1f05a589185f8150f49ca0d60019917ad8a2a8749688c1b32`
- `nvcr.io/nvidia/mellanox/plugins@sha256:75408477333bb2aed761dafb521f34c91f734f969384882bb385ab1c892ccbdf`
- `nvcr.io/nvidia/mellanox/rdma-cni:network-operator-v26.7.1@sha256:7e5935818437bdeb3461f1c8a7107e2725dcba30a62e14bffcdaa4ea703d70f3`

<!-- END AICR-BOM -->

## How to read this list

### Explicit vs. implicit images

AICR pins some images directly in this repository, in `recipes/components/<name>/values.yaml` or in embedded Kubernetes manifests under `recipes/components/<name>/manifests/`. Those are the **explicit** images. Everything else comes from upstream Helm charts that AICR consumes without overriding their image references. Those are the **implicit** images. The per-component image counts in the table above reflect the union of both, plus the images a component declares in its `images.yaml` because its operator launches them at run time.

**OLM-managed components are a third, uninventoried category.** `cert-manager-ocp`, `cert-manager-ocp-olm`, `gpu-operator-ocp`, `gpu-operator-ocp-olm`, `network-operator-ocp`, `network-operator-ocp-olm`, `nfd-ocp`, and `nfd-ocp-olm` install their operator, and the operand images its CSV selects, by resolving a ClusterServiceVersion (CSV) through the Red Hat OperatorHub catalog at install time — not from a local `values.yaml` or vendored manifest. This BOM cannot enumerate the images a CSV selects: they aren't declared anywhere in this repository, and their digests are set by the CSV the cluster installs. There are two exceptions, and this BOM lists neither: the Network Operator's `NicClusterPolicy`, which selects some operand images itself in `network-operator-ocp`'s values, as the mirroring note below describes, and the `gpu-operator-ocp` ClusterPolicy, which pins its DCGM operands by digest instead of taking them from the CSV, as the note after it describes. `gpu-operator-ocp-olm`, `cert-manager-ocp-olm` and `network-operator-ocp-olm` pin that CSV (`gpu-operator-certified.v26.7.3`, `cert-manager-operator.v1.20.1` and `nvidia-network-operator.v26.7.1`; see [Operator Version Pinning](../integrator/openshift.md#operator-version-pinning)); `nfd-ocp-olm` pins the CSV only when the bundle sets `openshiftVersion` or `subscription.startingCSV`, and otherwise installs whichever CSV OLM resolves from the subscribed channel. The `0`-image rows for these components in the table above reflect that gap, not an empty deployment.

Air-gapped OpenShift deployments must separately mirror the relevant Red Hat operator catalogs (`certified-operators` and `redhat-operators`) alongside the images this BOM does track. The mirror must carry the three pinned CSVs in their channels, and the NFD build a bundle pins with `openshiftVersion` or `subscription.startingCSV`. A mirror that carries only the channel head cannot resolve an older pinned build. The Network Operator's CSV does not name every image it deploys. The `NicClusterPolicy` that `network-operator-ocp` applies chooses the DOCA driver, RDMA shared device plugin and NV-IPAM images by repository, name and tag (`ofedDriver`, `rdmaSharedDevicePlugin` and `nvIpam` in `recipes/components/network-operator-ocp/values.yaml`), so mirror those images as well. The CSV pin does not fix them. A node does not pull the DOCA driver at the tag in `ofedDriver.version`. The operator adds a per-node `-<os><os-version>-<arch>` suffix, such as `-rhel9.6-amd64`, so mirror the tags for your nodes' OS and architecture, as [Driver images](#driver-images) explains. [Mirroring the DOCA Driver Image](../integrator/openshift.md#mirroring-the-doca-driver-image) shows how to have `aicr mirror list` name them. Only with `forcePrecompiled: true` does each node also need the kernel-specific precompiled tag. With the default `false`, the standard tag is enough. [DOCA-OFED Driver Container Images](https://docs.nvidia.com/networking/display/kubernetes2671/advanced/images-sha256.html#doca-ofed-driver-container-images) lists the published tags. Pointing `subscription.source` at a mirrored catalog drops the GPU Operator, cert-manager and Network Operator pins unless `subscription.startingCSV` is also set. NFD's `openshiftVersion` pin applies from any catalog. See the [OpenShift documentation on mirroring Operator catalogs](https://docs.openshift.com/container-platform/latest/operators/admin/olm-restricted-networks.html) for the OLM-specific mirroring workflow, and this repo's [air-gap mirroring guide](air-gap-mirror.md) for the images this BOM tracks.

The `gpu-operator-ocp` ClusterPolicy pins its DCGM operands by digest, overriding the CSV's image references, so an air-gapped OpenShift cluster must also mirror these two images in addition to the pinned CSV: they are the certified v26.7.1 bundle's own, not the v26.7.3 bundle the Subscription installs. They stay on these digests whatever CSV is approved, until the pins change. This BOM does not list them. `aicr mirror list` does, since it renders the ClusterPolicy with the recipe's values:

- `nvcr.io/nvidia/cloud-native/dcgm@sha256:e27d66b5b7a7a56a95fc7fe8538fadd73122aa22cbec02ab1543f1d5d01b48a1`
- `nvcr.io/nvidia/k8s/dcgm-exporter@sha256:148b0c025e5f2850256816fa33754fbf4733b7a086697a95613fc0ba3db5b003`

The trade-off is intentional. Pinning an image gives reproducibility; deferring to the upstream chart lets security patches flow without an AICR release. The split is policy, not oversight — see the [supply chain epic](https://github.com/NVIDIA/aicr/issues/739) for how each component's policy is being made explicit.

**Opt-in values enabled by a leaf override or mixin are a fourth gap.** A handful of images only appear once a component's *values*, not just its enablement, are overridden outside the shared `recipes/components/<name>/values.yaml` this BOM renders (`tools/bom/main.go`'s `renderHelmComponent` resolves each component against only its base values file, so it cannot see leaf or mixin overrides). Thirteen known cases. Eleven are NVSentinel's, none counted in the `nvsentinel` row's image count above, the twelfth is the AKS device plugin, and the thirteenth is Slurm accounting. Nine set a `global.*` toggle:

- The [`nvsentinel-observability` mixin](component-catalog.md#audit-logging-and-tracing) sets `global.auditLogging.enabled: true`, which conditionally adds a `fix-audit-log-permissions` init container (`docker.io/library/busybox:1.38.0@sha256:850f8d5ddea5167d5818f023fbbf809d9dcffc9d3c844e597e26b27b401ab7d5`) to the `platform-connectors` DaemonSet and the `labeler` and `nvidia-labeler` Deployments. The chart's own default for this init container was `docker.io/bitnamilegacy/os-shell:12-debian-12-r30`, Bitnami's frozen archive, through v1.33.0, and is `public.ecr.aws/docker/library/alpine:3.24.4` from v1.34.0; AICR overrides `global.initContainerImage` in `recipes/components/nvsentinel/values.yaml` to the same digest-pinned busybox it already ships in the `network-operator` manifests.
- The [`nvsentinel-object-monitor` mixin](component-catalog.md#kubernetes-object-monitor) sets `global.kubernetesObjectMonitor.enabled`, turning on the chart's `kubernetes-object-monitor` subchart and pulling in `ghcr.io/nvidia/nvsentinel/kubernetes-object-monitor:v1.36.0`. That image is in AICR's weekly image scan despite not being built here, since nothing else would surface a CVE in it.
- The [`nvsentinel-nic-health-monitor` mixin](component-catalog.md#nic-and-fabric-fault-detection) sets `global.nicHealthMonitor.enabled`, turning on the chart's `nic-health-monitor` subchart and pulling in `ghcr.io/nvidia/nvsentinel/nic-health-monitor:v1.36.0`. Its `chown` init container reuses `docker.io/library/busybox:1.38.0@sha256:850f8d5ddea5167d5818f023fbbf809d9dcffc9d3c844e597e26b27b401ab7d5` — the same overridden `global.initContainerImage` the observability mixin above already pulls in, not a second one. Unlike the observability and object-monitor mixins, this one is referenced by the shipped `aks` and `oke-ol` overlays, so every AKS and OKE recipe deploys these images; the other families do not. The `nvsentinel-slurm-drain-monitor` mixin below is the only other one here that shipped recipes compose.
- The [`nvsentinel-slurm-drain-monitor` mixin](component-catalog.md#slurm-drain-monitor) sets `global.slurmDrainMonitor.enabled`, turning on the chart's `slurm-drain-monitor` subchart and pulling in `ghcr.io/nvidia/nvsentinel/slurm-drain-monitor:v1.36.0`. Every `platform: slurm` recipe composes it, so those recipes deploy this image and the others do not; it is in AICR's weekly image scan for the same reason as the object monitor's.
- The [`nvsentinel-health-events-analyzer` mixin](component-catalog.md#health-events-analyzer) sets `global.healthEventsAnalyzer.enabled`, turning on the chart's `health-events-analyzer` subchart and pulling in `ghcr.io/nvidia/nvsentinel/health-events-analyzer:v1.36.0`, with no init container on the MongoDB datastore AICR bundles. No shipped recipe composes it; it is required beside the `nvsentinel-remediation` step. It is in the weekly image scan and the mirror lane, and `TestNVSentinelHealthEventsAnalyzerChartRender` pins it against the rendered chart.
- The [`nvsentinel-event-exporter` mixin](component-catalog.md#health-event-export) sets `global.eventExporter.enabled`, turning on the chart's `event-exporter` subchart and pulling in `ghcr.io/nvidia/nvsentinel/event-exporter:v1.36.0`, with no init container on the MongoDB datastore AICR bundles. No shipped recipe composes it; it is in the weekly image scan and the mirror lane, and `TestNVSentinelEventExporterChartRender` pins it against the rendered chart.
- The [`nvsentinel-log-collector` mixin](component-catalog.md#diagnostics-capture) sets `global.inclusterFileServer.enabled` and `fault-remediation.logCollector.enabled`, adding five images: the collection Job's `ghcr.io/nvidia/nvsentinel/log-collector:v1.36.0`, which is named only inside `fault-remediation`'s ConfigMap, and the file server's `ghcr.io/nvidia/nvsentinel/file-server-cleanup:v1.36.0`, `docker.io/bitnamilegacy/nginx:1.27.2-debian-12-r2`, `docker.io/library/busybox:1.38.0@sha256:850f8d5ddea5167d5818f023fbbf809d9dcffc9d3c844e597e26b27b401ab7d5` (its init container) and `quay.io/martinhelmich/prometheus-nginxlog-exporter:v1.10.0`. The nginx and exporter tags are the chart's own pins, not AICR's; `bitnamilegacy` is Bitnami's frozen archive and is never patched. The busybox is AICR's: the mixin sets `incluster-file-server.initImage` to the one `nvsentinel-remediation` pins, replacing the chart's `public.ecr.aws/docker/library/busybox:1.37.0`, whose registry caps anonymous pulls by data per IP. No shipped recipe composes it; all five are in the weekly image scan and the mirror lane, and `TestNVSentinelLogCollectorChartRender` pins them against the rendered chart.
- The [`nvsentinel-node-validation` mixin](component-catalog.md#node-validation) sets `global.lifecycleManager.enabled`, turning on the chart's `lifecycle-manager` subchart and pulling in `ghcr.io/nvidia/nvsentinel/lifecycle-manager:v1.36.0`. Its DCGM diagnostic, `nvcr.io/nvidia/cloud-native/dcgm:4.7.0-ubuntu24.04`, is in no pod spec: lifecycle-manager reads it from its ConfigMap and runs it as a Job on the node under test, so it is pulled only when a node is validated. No shipped recipe composes the mixin. Both images are in the mirror lane; the lifecycle-manager image is in the weekly image scan, and the DCGM image, an `nvcr.io` image like the GPU Operator's own, is not.
- The [`nvsentinel-csp-health-monitor-aws` and `-gcp` mixins](component-catalog.md#cloud-maintenance-events) set `global.cspHealthMonitor.enabled`, turning on the chart's `csp-health-monitor` subchart and pulling in `ghcr.io/nvidia/nvsentinel/csp-health-monitor:v1.36.0` and its `maintenance-notifier` sidecar, `ghcr.io/nvidia/nvsentinel/maintenance-notifier:v1.36.0`, with no init container on the MongoDB datastore AICR bundles. No shipped recipe composes them; both images are in AICR's weekly image scan and the mirror lane, and `TestNVSentinelCSPHealthMonitorChartRender` pins them against the rendered chart.

A recipe composing any of these mixins **with `nvsentinel` still enabled** adds that mixin's images to what it deploys and mirrors; `aicr bundle`/`aicr mirror` on such a recipe surfaces them even though this static BOM cannot. A chain that disables `nvsentinel` (the OCP overlay, for example) can compose a mixin and ship none of them.

The `nvsentinel-preflight` mixin (see [Preflight Checks](component-catalog.md#preflight-checks)) is the tenth case. Setting `global.preflight.enabled: true` on `nvsentinel` adds four images, all from `ghcr.io/nvidia/nvsentinel/` at the chart's own version and therefore already covered by the NVIDIA mirroring path — but none of them appear in the `nvsentinel` row above:

| Image | Role |
|---|---|
| `ghcr.io/nvidia/nvsentinel/preflight` | the admission webhook controller |
| `ghcr.io/nvidia/nvsentinel/preflight-dcgm-diag` | injected init container: DCGM level-2 diagnostic |
| `ghcr.io/nvidia/nvsentinel/preflight-nccl-loopback` | injected init container: NCCL loopback bandwidth test |
| `ghcr.io/nvidia/nvsentinel/preflight-nccl-allreduce` | injected init container: NCCL all-reduce bandwidth test |

`TestNVSentinelPreflightChartRender` pins all four against the rendered chart, so a bump that changes a repository fails there rather than silently diverging from this table.

The three remediation mixins (see [Graded Remediation](component-catalog.md#graded-remediation)) are the eleventh case. They turn on NVSentinel's remediation subcharts, so they add images rather than values. `nvsentinel-remediation`, the widest step, pulls all seven below; `nvsentinel-observe` pulls all but `janitor`, `janitor-provider`, `gpu-reset` and the reboot Job's busybox, and `nvsentinel-quarantine` additionally drops `fault-remediation`.

| Image | Role |
|---|---|
| `ghcr.io/nvidia/nvsentinel/fault-quarantine:v1.36.0` | cordons a node on a fatal fault |
| `ghcr.io/nvidia/nvsentinel/node-drainer:v1.36.0` | drains a quarantined node |
| `ghcr.io/nvidia/nvsentinel/fault-remediation:v1.36.0` | maps the fault to a repair action |
| `ghcr.io/nvidia/nvsentinel/janitor:v1.36.0` | carries out the repair |
| `ghcr.io/nvidia/nvsentinel/janitor-provider:v1.36.0` | creates the `generic` provider's reboot Job |
| `ghcr.io/nvidia/nvsentinel/gpu-reset:v1.36.0` | GPU reset Job, named in janitor's ConfigMap rather than a pod spec |
| `docker.io/library/busybox:1.38.0@sha256:850f8d5ddea5167d5818f023fbbf809d9dcffc9d3c844e597e26b27b401ab7d5` | the `generic` provider's reboot Job, passed to janitor-provider as an environment variable |

Every step also adds the `psmdb-operator` and `nvsentinel-mongodb` components, NVSentinel's datastore. Their six Percona images are pinned in those components' values files, so the BOM above lists them; NVSentinel's datastore setup Job reuses `docker.io/percona/percona-server-mongodb` from that list. The six NVIDIA images and the six Percona images are in the weekly image scan and the mirror lane. `TestNVSentinelRemediationChartRender` pins each step's images against the rendered chart, and `TestNVSentinelMongoDBChartRender` pins the two Percona components to exactly their listed images.

The `nvsentinel-remediation` mixin pins the reboot Job image through `janitor-provider.csp.generic.rebootImage`, replacing the chart's `public.ecr.aws/docker/library/busybox:1.37.0` with the busybox already in the scan. janitor-provider receives it as the `GENERIC_REBOOT_IMAGE` environment variable, and `aicr mirror` lists it.

The opt-in `nvsentinel-slinky-drainer` mixin (see [Slurm Drain Through Slinky](component-catalog.md#slurm-drain-through-slinky)) adds the image-less `slinky-drainer-crds` component and the `slinky-drainer` component, whose one image, `ghcr.io/nvidia/nvsentinel/slinky-drainer:v1.36.0`, is digest-pinned in its vendored manifest, so the BOM above lists it. Only recipes that compose the mixin deploy it. It is in the weekly image scan and the mirror lane, and `TestSlinkyDrainerImagePinnedEverywhere` keeps its tag at `nvsentinel`'s chart version.

The AKS `gpuStack` profile is the twelfth case. Its default value, `azure-managed`, holds the GPU Operator device plugin at `nvcr.io/nvidia/k8s-device-plugin:v0.20.1` instead of the chart's v0.20.2 ([#4096](https://github.com/NVIDIA/aicr/issues/4096)), so every default AKS recipe deploys v0.20.1, which the `gpu-operator` row above does not list. GPU Feature Discovery in those recipes still runs the chart's `k8s-device-plugin:v0.20.2`, so mirror both tags. AKS `operator-managed` recipes and the other families deploy only v0.20.2.

Slurm accounting is the thirteenth case. Its mode is chosen when the recipe is generated, not by an overlay or mixin (see [Slurm Accounting](slinky-slurm-accounting.md)). The `customer-managed` and `aicr-provided` modes set `accounting.enabled: true` on `slinky-slurm`, which adds `ghcr.io/slinkyproject/slurmdbd:26.05-ubuntu26.04`. The `slinky-slurm` row above does not list that image. `aicr mirror list` includes it for a recipe generated in either mode. The default mode, `disabled`, does not deploy it.

**An image an operator injects at run time is listed, but no AICR value relocates it.** The Kubeflow Training Operator adds an `init-pytorch` init container to the worker pods of every PyTorchJob that has a Master replica. The reference to its image is a default compiled into the operator (its `--pytorch-init-container-image` flag, which the vendored Deployment does not set), not an `image:` field or a container argument in any manifest. The component declares the image in a `manifests` entry of `recipes/components/kubeflow-training-operator/images.yaml`, so the [`kubeflow-training-operator`](#kubeflow-training-operator) section above and `aicr mirror list` list it. On a cluster that cannot reach the image's registry the operator installs and passes its health check, and PyTorch workers then wait in `Init:ImagePullBackOff` unless the image is mirrored and the pull reaches the mirror. AICR has no value that rewrites the reference, so the nodes' container runtime must redirect that registry to yours, for example with a containerd registry mirror for that host. Keep the repository path and tag in the mirror. The tag is upstream's default, not an AICR pin. Only the Run:ai training leaves deploy this component.

**`kube-prometheus-stack` lists two Prometheus images.** The stack's own Prometheus runs the `-distroless` one. The other is the default that the Prometheus operator starts for a Prometheus resource that names no image, such as the one Run:ai creates. The [air-gap mirroring guide](air-gap-mirror.md) says how to pull it from a mirror.

### Registries spanned

AICR pulls from a deliberately diverse set of registries:

- **`nvcr.io`** — NVIDIA's primary container registry; GPU Operator, Network Operator, NIM Operator, Dynamo Platform.
- **`ghcr.io`** — GitHub Container Registry; nvsentinel, nodewright, kai-scheduler, grove, kubeflow-trainer, k8s-ephemeral-storage-metrics.
- **`quay.io`** — cert-manager and Prometheus components.
- **`registry.k8s.io`** — Kubernetes SIG components (DRA driver, NFD, prometheus-adapter, kueue, csi-sidecars).
- **`public.ecr.aws`** — AWS public artifacts (aws-ebs-csi-driver).
- **Regional ECR** (`<account>.dkr.ecr.<region>.amazonaws.com`) — EKS-internal add-ons. The `aws-efa` entry above shows `us-west-2` because that is the in-tree default; deployments in other regions override `awsefa:image.repository` at bundle or install time. See [Regional registry overrides](../integrator/recipe-development.md#regional-registry-overrides) for the pattern.
- **`gcr.io`, `gke.gcr.io`, `us-docker.pkg.dev`** — GCP/GKE add-ons (gke-nccl-tcpxo).
- **`cr.agentgateway.dev`** — agentgateway (AI inference gateway).
- **`docker.io`** — assorted upstream images (`busybox`, `pytorch`, the Percona MongoDB images, etc.).
- **`registry.access.redhat.com`** serves the Red Hat UBI `ubi-minimal` image that the Run:ai operator launches.

Customers running in air-gapped or private-registry environments need to mirror every registry above. See the [air-gap mirroring guide](air-gap-mirror.md).

### Reproducibility

Two recipes rendered at the same chart version against the same registry should produce the same image set. Where charts are not yet pinned to a specific version, the upstream default determines the deployed images and the set can drift between renders — that's the drift the weekly refresh action surfaces. Tracking fully-deterministic deployments (chart-version pins, then digest pins for explicit refs) is the second stage of the [supply chain epic](https://github.com/NVIDIA/aicr/issues/739); progress is tracked under issues [#740](https://github.com/NVIDIA/aicr/issues/740), [#748](https://github.com/NVIDIA/aicr/issues/748), and [#749](https://github.com/NVIDIA/aicr/issues/749).

For chart-default sub-images that AICR cannot pin in-tree (e.g., the GPU Operator's ~15 sub-images, where the chart does not expose digest fields), the right answer is admission-time digest verification rather than per-image overrides — see [#745](https://github.com/NVIDIA/aicr/issues/745).

## Verifying supply-chain provenance

> **Presence is not trust.** The commands below check whether *any*
> signature, SBOM, or in-toto attestation is *attached* to an image in its
> registry. They do **not** verify that the artifact was produced by the
> claimed publisher; that requires the publisher's public key or Sigstore
> certificate identity, which differs per upstream and is out of scope
> here. Treat a `Y` as "something is attached" — the strongest signal
> attainable without per-publisher trust roots.

The three checks are independent: an image may be signed without an SBOM,
or carry an SBOM without an attestation, in any combination. Each
subsection below shows the raw `cosign` invocation and how to interpret
its output. The [`tools/s3c`](#automated-check) helper runs all three
across every image in a component and prints a summary report.

### Is it signed?

```bash
IMAGE="nvcr.io/nvidia/gpu-operator:v26.7.3"  # replace with an image from the inventory above
cosign tree "${IMAGE}"
```

A `Signatures for an image tag:` line in the output indicates a cosign
signature is attached. Empty output (or no such line) means none is
attached — the image is unsigned.

### Does it have an SBOM?

```bash
IMAGE="nvcr.io/nvidia/gpu-operator:v26.7.3"  # replace with an image from the inventory above
cosign tree "${IMAGE}"
```

The same `cosign tree` output also reports SBOMs. An `SBOMs for an image
tag:` line means an SBOM artifact is attached at the registry. Many
publishers attach SBOMs as registry referrers rather than the legacy
`.sbom` tag, but `cosign tree` surfaces both.

### Does it have build provenance?

```bash
IMAGE="nvcr.io/nvidia/gpu-operator:v26.7.3"  # replace with an image from the inventory above
cosign download attestation "${IMAGE}" \
  | jq -r 'select(.payload != null) | .payload' \
  | base64 -d \
  | jq -r '.predicateType'
```

Any output line containing `slsa` or `provenance` (e.g.,
`https://slsa.dev/provenance/v0.2`) indicates an in-toto SLSA-style build
provenance attestation is attached. A non-zero exit from the first
`cosign download attestation` call means no attestation is attached.

### Automated check

[`tools/s3c`](https://github.com/NVIDIA/aicr/blob/main/tools/s3c) wraps
the three commands above and emits a per-component report:

```bash
tools/s3c nvidia-dra-driver-gpu
```

Example output:

```text
Component: nvidia-dra-driver-gpu (1 images)

Presence-only check: does NOT verify publisher trust/identity.
Y = artifact attached, - = artifact absent, ? = could not probe.

  Image                                                           Sig  SBOM  Prov  Notes
  --------------------------------------------------------------  ---  ----  ----  -----
  registry.k8s.io/dra-driver-nvidia/dra-driver-nvidia-gpu:v0.5.1  Y    -     -

Summary: 1/1 signed · 0/1 SBOM · 0/1 provenance
```

The script reads the per-component image list from this page, so the BOM
inventory above is the source of truth — keep it in sync with `make
bom-docs` before running. Requires `cosign`, `jq`, and `awk` on `PATH`.

#### Authentication and rate limits

`cosign` performs unauthenticated registry pulls by default. Both
`nvcr.io` and `ghcr.io` rate-limit anonymous traffic and may return 429
when many images are probed in quick succession. cosign authenticates
through the Docker credential chain (`~/.docker/config.json`), so a
single `docker login` per registry raises the limits for every
subsequent run:

```bash
# nvcr.io — use an NGC API key as the password.
echo "$NGC_API_KEY" | docker login nvcr.io -u '$oauthtoken' --password-stdin

# ghcr.io — use a personal access token with `read:packages` scope.
echo "$GH_TOKEN" | docker login ghcr.io -u "$GITHUB_USER" --password-stdin
```

#### Unreachable registries

Some registries cannot be probed from arbitrary networks; the script
reports those images as `?` and labels the reason in the **Notes**
column rather than reporting them as absent. The most common cases:

- **Regional ECR** (e.g.,
  `<account>.dkr.ecr.<region>.amazonaws.com`) requires AWS credentials
  for that account/region. Reported as `auth required`. The `aws-efa`
  entry above is the canonical example; deployments override the
  registry per region at install time.
- **Authenticated mirrors** (private mirrors fronting a public
  registry) require credentials that the local environment may not
  carry. Reported as `auth required`.
- **Transient network errors** (DNS, TLS, timeouts) are reported as
  `network unreachable` and are typically resolved by re-running.

Distinguishing `?` (could not probe) from `-` (probed and absent) keeps
the report honest: an image that we could not reach is not the same as
an image we know to be unsigned.

## Regenerating locally

```bash
# Full BOM (CycloneDX JSON + Markdown) into dist/bom/
make bom

# Just regenerate this doc page from the live registry
make bom-docs

# Verify the committed page is in sync with the live registry
make bom-check
```

All three targets shell out to `helm template` for every chart, so an internet connection is required.

## Related

- [Component Catalog](component-catalog.md) — what each component does and its scheduling characteristics.
- [`tools/s3c`](https://github.com/NVIDIA/aicr/blob/main/tools/s3c) — on-demand cosign presence check for a component's images.
- [Supply chain epic](https://github.com/NVIDIA/aicr/issues/739) — visibility, reproducibility, and provenance roadmap.
- [Air-gap mirroring guide](air-gap-mirror.md) — discover and mirror a recipe's images and charts.
