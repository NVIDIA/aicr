// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package k8s collects Kubernetes cluster configuration data.
//
// This collector gathers comprehensive cluster information including node
// details, server version, deployed container images, GPU Operator
// ClusterPolicy configuration, Slinky Slurm declarations, official
// MariaDB Operator API conflict evidence, OKE legacy device-plugin conflict
// evidence, default StorageClass evidence, and Percona Operator for MongoDB
// API conflict evidence.
//
// # Collected Data
//
// The collector returns a measurement with the following subtypes:
//
// 1. node - Node information:
//   - provider: Cloud provider (EKS, GKE, AKS, etc.) detected from node labels
//   - kernelVersion: Linux kernel version
//   - osImage: Operating system description
//   - containerRuntime: Runtime and version (containerd, cri-o, docker)
//   - architecture: CPU architecture (amd64, arm64)
//   - hostname: Node name
//   - topology-manager-policy, topology-manager-scope: the kubelet Topology
//     Manager settings from the node's NodeResourceTopology, with
//     topology-manager-source and, when no source answers,
//     topology-manager-unavailable
//
// 2. server - Kubernetes server information:
//   - version: Kubernetes version with vendor suffix (e.g., v1.33.5-eks-3025e55)
//   - goVersion: Go version used to build Kubernetes
//   - platform: OS/Architecture (linux/amd64)
//
// 3. image - Deployed container images:
//   - Kubernetes core images (kube-apiserver, kube-controller-manager, etc.)
//   - GPU Operator images (nvidia-driver, device-plugin, dcgm-exporter, etc.)
//   - Network Operator images (ofed-driver, rdma-cni, etc.)
//   - Application images from running pods
//
// 4. workload-images - Bounded requested images and runtime IDs for regular,
// init, and ephemeral containers, with available Pod and Node context.
//
// 5. policy - GPU Operator ClusterPolicy:
//   - Complete ClusterPolicy spec if GPU Operator is installed
//   - Driver configuration (version, repository, image pull policy)
//   - Toolkit configuration (version, repository)
//   - Device plugin settings (arguments, resources)
//   - DCGM exporter configuration
//   - MIG manager settings (mode, strategy)
//   - Node feature discovery configuration
//   - installedBy: who installed the NVIDIA ClusterPolicy (none, aicr,
//     foreign, unknown), from its aicr.run/installed-by label
//
// 6. slinky-slurm - Slinky Slurm declared topology:
//   - Fail-closed Controller presence state
//   - Secret-safe, single-Controller projection of associated resources
//   - No runtime health, free-form configuration, or Secret references
//
// 7. mariadb-operator - Official MariaDB Operator conflict evidence:
//   - API-group and exact-resource availability
//   - Presence of one or more official MariaDB custom resources
//   - No database availability, operator health, or external database inference
//
// 8. oke-legacy-plugin - OKE legacy NVIDIA device-plugin conflict evidence
//
// 9. oke-gpu-plugin - device-list strategy of OKE's NvidiaGpuPlugin add-on DaemonSet
//
// 10. default-storage-class - StorageClasses annotated as the cluster default:
//   - collection-state: present, multiple, absent, or unknown
//   - default-count and the sorted, comma-joined default-classes names
//   - No provisioner health or capacity inference
//
// 11. percona-server-mongodb - Percona Operator for MongoDB conflict evidence:
//   - psmdb.percona.com API-group and exact-resource availability
//   - Presence of PerconaServerMongoDB custom resources other than AICR's own
//     nvsentinel/nvsentinel-mongodb
//   - Percona operator pods AICR did not install: outside the nvsentinel
//     namespace, or inside it under another Helm release
//   - No database availability or operator health inference
//
// # Usage
//
// Construct via the package factory and call Collect:
//
//	factory := collector.NewDefaultFactory()
//	c := factory.CreateKubernetesCollector()
//	m, err := c.Collect(ctx)
//	if err != nil {
//	    log.Fatal(err)
//	}
//
//	for _, subtype := range m.Subtypes {
//	    fmt.Printf("%s: %d items\n", subtype.Name, len(subtype.Data))
//	}
//
// # Kubernetes Client
//
// The collector uses the centralized Kubernetes client from pkg/k8s/client:
//
//	import "aicr.run/pkg/k8s/client"
//
//	// Automatically uses in-cluster config when running as pod, or kubeconfig
//	clientset, config, err := client.GetKubeClient()
//
// The client is cached using sync.Once for efficient reuse across multiple
// collector calls. The k8s/client package handles both in-cluster (service account)
// and out-of-cluster (kubeconfig) authentication automatically.
//
// # Provider Detection
//
// Cloud provider is detected from node labels:
//   - EKS: eks.amazonaws.com/nodegroup
//   - GKE: cloud.google.com/gke-nodepool
//   - AKS: kubernetes.azure.com/cluster
//   - OKE: node.info.ds.oke
//   - LKE: lke.linode.com/pool-id
//   - Self-managed: No provider-specific labels
//
// # Context Support
//
// The collector respects context cancellation and timeouts:
//
//	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
//	defer cancel()
//
//	measurements, err := collector.Collect(ctx)
//
// # Error Handling
//
// The collector continues on non-critical errors:
//   - No ClusterPolicy found: Emits a policy subtype holding only
//     installedBy=none, or installedBy=unknown when API discovery was
//     incomplete and found no NVIDIA API
//   - No nodes found: Returns error
//   - API server unavailable during initialization: Returns an empty K8s
//     measurement with custom-resource detection marked unknown
//   - Slinky, MariaDB, StorageClass, or Percona discovery/List failure:
//     Preserves other subtypes and reports unknown or partial state
//   - NodeResourceTopology discovery or Get failure: Keeps the rest of the
//     node subtype and records topology-manager-source unavailable, with the
//     reason in topology-manager-unavailable; only a canceled or expired
//     context stops the collection
//   - No node name in the environment: Leaves the node subtype empty, the
//     topology-manager keys included
//
// Partial data is returned when possible.
//
// # In-Cluster vs Out-of-Cluster
//
// The collector works in both modes:
//
// In-cluster (running as Kubernetes Job/Pod):
//   - Uses service account credentials
//   - Reads from /var/run/secrets/kubernetes.io/serviceaccount
//   - Requires appropriate RBAC permissions
//
// Out-of-cluster (running on workstation):
//   - Uses kubeconfig from ~/.kube/config or KUBECONFIG env var
//   - Requires cluster access and proper authentication
//
// # RBAC Requirements
//
// The collector requires these permissions:
//
//	apiVersion: rbac.authorization.k8s.io/v1
//	kind: ClusterRole
//	metadata:
//	  name: aicr-collector
//	rules:
//	- apiGroups: [""]
//	  resources: ["nodes", "pods"]
//	  verbs: ["get", "list"]
//	- apiGroups: ["nvidia.com"]
//	  resources: ["clusterpolicies"]
//	  verbs: ["get", "list"]
//	- apiGroups: ["slinky.slurm.net"]
//	  resources: ["controllers", "nodesets", "loginsets", "restapis", "accountings"]
//	  verbs: ["list"]
//	- apiGroups: ["k8s.mariadb.com"]
//	  resources: ["mariadbs"]
//	  verbs: ["list"]
//	- apiGroups: ["apps"]
//	  resources: ["daemonsets"]
//	  verbs: ["get", "list"]
//	- apiGroups: ["storage.k8s.io"]
//	  resources: ["storageclasses"]
//	  verbs: ["list"]
//	- apiGroups: ["psmdb.percona.com"]
//	  resources: ["perconaservermongodbs"]
//	  verbs: ["list"]
//	- apiGroups: ["topology.node.k8s.io"]
//	  resources: ["noderesourcetopologies"]
//	  verbs: ["get"]
//
// # Use in Recipes
//
// Recipe generation uses Kubernetes data for:
//   - Provider-specific optimizations (EKS, GKE, AKS)
//   - Kubernetes version compatibility checks
//   - GPU Operator configuration recommendations
//   - Container image version management
//   - Runtime-specific tuning (containerd vs cri-o)
package k8s
