# Agent Deployment

Deploy AICR as a Kubernetes Job to automatically capture cluster configuration snapshots.

## Overview

The agent is a Kubernetes Job that captures system configuration and writes output to a ConfigMap.

**Deployment:** Use `aicr snapshot` to deploy and manage the Job programmatically.

**What it does:**

- Runs `aicr snapshot --namespace gpu-operator --output cm://gpu-operator/aicr-snapshot` on a GPU node
- Writes snapshot to ConfigMap via Kubernetes API (no PersistentVolume required)
- Exits after snapshot capture

**What it does not do:**

- Recipe generation (use `aicr recipe` CLI or API server)
- Bundle generation (use `aicr bundle` CLI)
- Continuous monitoring (use CronJob for periodic snapshots)

**Use cases:**

- Cluster auditing and compliance
- Multi-cluster configuration management
- Drift detection (compare snapshots over time)
- CI/CD integration (automated configuration validation)

### ConfigMap storage

Agent uses ConfigMap URI scheme (`cm://namespace/name`) to write snapshots:

```bash
aicr snapshot --namespace gpu-operator --output cm://gpu-operator/aicr-snapshot
```

The agent's namespaced Role grants ConfigMap write access only in its
deployment namespace (`--namespace`, default `default`). The `cm://` target
namespace **must match `--namespace`** — otherwise the Job's ServiceAccount has
no permission to create the ConfigMap and the snapshot write fails.

This creates:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: aicr-snapshot
  namespace: gpu-operator
  labels:
    app.kubernetes.io/name: aicr
    app.kubernetes.io/component: Snapshot
    app.kubernetes.io/version: <aicr-version>
data:
  snapshot.yaml: |  # Complete snapshot YAML
    apiVersion: aicr.run/v1
    kind: Snapshot
    measurements: [...]
  format: yaml
  timestamp: "2026-01-03T10:30:00Z"
```

## Prerequisites

- Kubernetes cluster with GPU nodes
- aicr CLI installed
- No GPU Operator required: capture the snapshot that feeds `aicr recipe`
  before deploying the GPU Operator (see
  [GPU Operator Driver Auto-Detect](component-catalog.md#gpu-operator-driver-auto-detect))
- Permission to create and delete the run's Job and RBAC in the target
  namespace, plus the cluster-scoped `ClusterRole`/`ClusterRoleBinding` the
  agent needs. Every run starts by verifying this and stops before touching
  the cluster if anything is missing — see
  [Pre-flight permission gate](#pre-flight-permission-gate). Pointing
  `--service-account-name` at a ServiceAccount you provisioned yourself
  requires **no** RBAC permissions for the agent, and no permission on the
  Namespace object itself: the run leaves it untouched.
  `--bootstrap-nic-daemon` is separate: in either mode it creates and removes
  the daemon's own ServiceAccount, ClusterRole, and ClusterRoleBinding, and
  needs the permissions listed under
  [Bootstrapping the NIC configuration daemon](#bootstrapping-the-nic-configuration-daemon).

## Quick Start

### 1. Deploy Agent with Single Command

```shell
aicr snapshot
```

This single command:
1. Creates RBAC resources (ServiceAccount, Role, RoleBinding, ClusterRole, ClusterRoleBinding)
2. Deploys Job to capture snapshot
3. Waits for Job completion (5m timeout by default)
4. Retrieves snapshot from ConfigMap
5. Writes snapshot to stdout (or specified output)
6. Cleans up Job and RBAC resources (use `--no-cleanup` to keep for debugging)

### 2. View Snapshot Output

Snapshot is written to specified output:

```shell
# Output to stdout (default)
aicr snapshot

# Save to file
aicr snapshot --output snapshot.yaml

# Keep in ConfigMap for later use (deployment namespace must match the cm:// namespace)
aicr snapshot --namespace gpu-operator --output cm://gpu-operator/aicr-snapshot

# Retrieve from ConfigMap later
kubectl get configmap aicr-snapshot -n gpu-operator -o jsonpath='{.data.snapshot\.yaml}'
```

### 3. Customize Deployment

Without `--node-selector`, the agent already targets GPU nodes when the cluster
has them labeled (see [GPU Node Auto-Targeting](#gpu-node-auto-targeting)).
Pass a selector to choose the nodes yourself:

```shell
# Target GPU nodes with a specific label (overrides auto-targeting)
aicr snapshot \
  --node-selector accelerator=nvidia-h100

# Handle tainted nodes (by default all taints are tolerated)
# Only needed if you want to restrict which taints are tolerated
aicr snapshot \
  --toleration nvidia.com/gpu=present:NoSchedule

# Full customization
aicr snapshot \
  --namespace gpu-operator \
  --node-selector accelerator=nvidia-h100 \
  --toleration nvidia.com/gpu:NoSchedule \
  --timeout 10m \
  --output cm://gpu-operator/aicr-snapshot
```

**Available flags:**
- `--kubeconfig`: Custom kubeconfig path (default: `~/.kube/config` or `$KUBECONFIG`). In local agent mode (`AICR_AGENT_MODE=true`), the explicit path selects the cluster for Kubernetes-backed collectors. Host-backed measurements describe the command-running host. Talos OS and service subtypes derive their readings from the selected API and record the Node name and UID (when available) in their context. When collecting Talos measurements locally, verify that the kubeconfig targets the cluster the command-running host belongs to and that `NODE_NAME` identifies that host's Node. The collector uses the first non-empty value from `NODE_NAME`, `KUBERNETES_NODE_NAME`, and `HOSTNAME`, in that order. Talos readings are absent if all three are unset or the selected name does not match a Node.
- `--namespace`: Deployment namespace (default: `default`)
- `--image`: Container image (default: `ghcr.io/nvidia/aicr` tagged with the CLI's own version; dev and snapshot builds use `:latest`)
- `--image-pull-secret`: Secret name for pulling the agent image from a private registry (repeatable)
- `--job-name`: Job name prefix (default: `aicr`); the run ID is always appended (`<prefix>-<run-id>`)
- `--service-account-name`: ServiceAccount the agent pod runs as. **Exact-if-exists** — an existing ServiceAccount of exactly this name in `--namespace` is used verbatim and the run creates no RBAC for the agent (`--bootstrap-nic-daemon` still creates and removes the daemon's own; see [Bootstrapping the NIC configuration daemon](#bootstrapping-the-nic-configuration-daemon)); otherwise it is a name prefix (default: `aicr`) and the run ID is appended (`<prefix>-<run-id>`). See [Using an existing ServiceAccount](#using-an-existing-serviceaccount-irsa-and-workload-identity)
- `--add-roles-to-service-account`: **Writes manifests and applies nothing.** Renders the RBAC that grants the agent's permissions to the named ServiceAccount into `./snapshot-rbac-<run-id>/` and exits **without taking a snapshot**. No cluster is contacted. You review the files, then apply and later delete them yourself. See [Using an existing ServiceAccount](#using-an-existing-serviceaccount-irsa-and-workload-identity)
- `--node-selector`: Node selector (format: `key=value`, repeatable)
- `--toleration`: Toleration (format: `key=value:effect`, repeatable). **Default: all taints are tolerated** (uses `operator: Exists` without key). Only specify this flag if you want to restrict which taints the Job can tolerate.
- `--timeout`: Wait timeout (default: `5m`)
- `--no-cleanup`: Skip removal of Job and RBAC resources on completion. **Warning:** leaves the run-scoped `aicr-node-reader-<run-id>` ClusterRole and ClusterRoleBinding active. By default these grant only read access to nodes, pods, DaemonSets, ClusterPolicy CRDs, Slinky Controller/NodeSet/LoginSet/RestApi/Accounting CRs, official MariaDB CRs, StorageClasses, PerconaServerMongoDB CRs, and NodeResourceTopologies (not cluster-admin); with `--discover-network` the retained ClusterRole additionally reads `configuration.net.nvidia.com` NicDevices (see [Security Considerations](#security-considerations)) and stays read-only. With `--bootstrap-nic-daemon` it also leaves the bootstrapped daemon, a privileged DaemonSet, with its ClusterRole and binding; see [Bootstrapping the NIC configuration daemon](#bootstrapping-the-nic-configuration-daemon).
- `--privileged`: Run agent in privileged mode (default: enabled; required for GPU/SystemD collectors). Set to `false` for PSS-restricted namespaces.
- `--require-gpu`: In privileged mode (the default), requests an `nvidia.com/gpu` resource for the agent pod (required in CDI environments). With `--privileged=false` it adds no GPU request, and the agent still [auto-targets GPU nodes](#gpu-node-auto-targeting).
- `--runtime-class`: Set `runtimeClassName` on the agent pod (for example `nvidia`) and `NVIDIA_VISIBLE_DEVICES=all` on the agent container. It does not itself request a GPU allocation (an explicit `--limits nvidia.com/gpu=N` still does). Setting it disables [GPU node auto-targeting](#gpu-node-auto-targeting), so pass `--node-selector` to place the agent on GPU nodes. Mutually exclusive with `--require-gpu`.
- `--os`: Node OS family (`ubuntu`, `rhel`, `cos`, `amazonlinux`, `ol`, `talos`, `sles`, `rocky`). Selects the per-OS pod configuration and service collector backend.
- `--requests` / `--limits`: Override agent container resource requests/limits (comma-separated `name=quantity` pairs).
- `--cluster-config`: Path to a pre-existing k8s-launch-kit cluster-config.yaml to ingest network topology (local agent mode only). A file that cannot be read or parsed skips the measurement with a warning; that is [deprecated](deprecations.md#snapshots-written-without-networktopology-when-network-discovery-fails) and fails the snapshot from v2.0.0.
- `--oke-addons`: Path to an `oci ce cluster list-addons --cluster-id <cluster-ocid> --all --output json` dump, projected into the `K8s.oke-addons.nvidia-gpu-plugin` and `K8s.oke-addons.nvidia-network-operator` readings. It runs controller-side, so it works in agent Job mode too. The file never enters the pod, and the CLI merges the projection into the returned snapshot.
- `--aks-gpu-pools`: Path to an `az aks nodepool list -o json` dump, projected into the `K8s.aks-gpu-pools.gpu-driver` reading. Controller-side: works in agent Job mode too — the file never enters the pod; the CLI merges the projection into the returned snapshot.
- `--gke-gpu-pools`: Path to a `gcloud container node-pools list --cluster <cluster> --format=json` dump, projected into the `K8s.gke-gpu-pools.gpu-driver-installation` reading (required only to resolve the GKE `bundle-installer` and `dra` gpuStack values from a snapshot). Controller-side: works in agent Job mode too. The file never enters the pod. The CLI merges the projection into the returned snapshot.
- `--discover-network`: Enable read-only live l8k discovery to populate the NetworkTopology measurement. Reads the NicDevices an already-running Network Operator `nic-configuration-daemon` publishes; no writes, no pod exec. When no daemon is running or discovery fails, the measurement is skipped with a warning; that is [deprecated](deprecations.md#snapshots-written-without-networktopology-when-network-discovery-fails) and fails the snapshot from v2.0.0. On a cluster without the Network Operator add `--bootstrap-nic-daemon`; with it, a failed discovery fails the snapshot now. If any daemon pod is not Ready, discovery waits up to 5 minutes before proceeding with the Ready nodes, which exceeds the default `--timeout` of `5m`; set `--timeout` to at least `8m` on such clusters.
- `--bootstrap-nic-daemon`: **Writes to the cluster.** With `--discover-network` on a cluster that has no `nic-configuration-daemon`, install k8s-launch-kit's discovery daemon before the agent Job and remove it afterwards. Use it on an empty cluster with no Network Operator when you want a full snapshot including the fabric. Runs with your credentials, not the agent's; installs nothing when a daemon already exists. See [Bootstrapping the NIC configuration daemon](#bootstrapping-the-nic-configuration-daemon).

### 4. Check Agent Logs (Debugging)

If something goes wrong, check Job logs:

```shell
# Get Job status
kubectl get jobs -n gpu-operator -l app.kubernetes.io/name=aicr,app.kubernetes.io/component=snapshot-agent

# View logs
kubectl logs -n gpu-operator -l app.kubernetes.io/name=aicr,app.kubernetes.io/component=snapshot-agent

# Describe Job for events
kubectl describe job -n gpu-operator -l app.kubernetes.io/name=aicr,app.kubernetes.io/component=snapshot-agent
```

### When the agent pod cannot exit

On an unhealthy node a kernel read can block in uninterruptible sleep. The agent stops waiting on that read after 1 second, leaves the entry out of the snapshot, and logs a warning naming the path. The stuck kernel thread still keeps the pod from being reaped, so its Job never completes.

`aicr snapshot` detects this. Once the agent has written its snapshot, the CLI gives the Job 30 seconds to complete. If the Job has not completed by then, or the Job wait reaches `--timeout`, the CLI returns the snapshot with a warning that names the pod and node, and exits 0 instead of failing with a timeout. Scripts that treat a snapshot timeout as a signal to retry should also watch for that warning.

The 30-second path needs `list` and `watch` on the output ConfigMap.

The agent records the run ID on the ConfigMap as the `aicr.run/run-id` annotation, and the CLI rejects a snapshot stamped with any other run's ID. A `cm://` destination you name must hold a snapshot stamped with the current run's ID, so a snapshot an earlier run left there is never returned in its place. An agent image older than the CLI does not stamp the snapshot. The CLI accepts an unstamped snapshot only from its default internal ConfigMap, so recovery with an older agent does not work with a `cm://` destination you name.

The pod stays `Running`, or `Terminating` after cleanup deletes its Job, until the node recovers or is rebooted. Investigate the node named in the warning.

## GPU Node Auto-Targeting

The agent Job tolerates all taints, so without a selector it can land on a
non-GPU node and return a snapshot with no GPU data. `aicr snapshot` guards
against that in two ways:

- **Auto-targeting.** When `--node-selector`, `--runtime-class`, and
  privileged-mode `--require-gpu` (and their `--config` equivalents) are all
  unset, and the cluster has a node labeled `nvidia.com/gpu.present=true`, the
  CLI injects that selector and logs `auto-targeting GPU nodes`. The node lookup is
  presence-only, bounded by a 5-second timeout, and fails open. An API error
  logs a warning and the Job runs without a selector. If the wait for the Job
  then times out, the error names the injected selector.
- **Placement-mismatch warning.** If the snapshot has no GPU data but its node
  topology shows `nvidia.com/gpu.*` labels, the CLI warns `snapshot has no GPU
  data but cluster topology shows GPU-capable nodes` and lists the fixes:
  `--node-selector`, `--require-gpu` (needs the device plugin), or
  `--runtime-class nvidia` together with `--node-selector`.

Both rely on Node Feature Discovery / GPU Feature Discovery labels, which the
GPU Operator installs. Before it is deployed, GPU nodes usually carry no such
label, so pass `--node-selector` with a node pool or provider label (see
[Node Selection](#node-selection)) or `kubernetes.io/hostname` of a GPU node.

## Customization

### Node Selection

Target specific GPU nodes using `--node-selector`:

```shell
aicr snapshot --node-selector nvidia.com/gpu.present=true
```

**Common node selectors:**

| Selector | Purpose |
|----------|---------|
| `nvidia.com/gpu.present=true` | Any node with GPU |
| `nodeGroup=gpu-nodes` | Specific node pool (EKS/GKE) |
| `node.kubernetes.io/instance-type=p4d.24xlarge` | AWS instance type |
| `cloud.google.com/gke-accelerator=nvidia-tesla-h100` | GKE GPU type |

### Tolerations

By default, the agent Job tolerates **all taints** using the universal toleration (`operator: Exists` without a key). Only specify `--toleration` flags to **restrict** which taints are tolerated.

**Common tolerations:**

| Taint Key | Effect | Purpose |
|-----------|--------|---------|
| `nvidia.com/gpu` | NoSchedule | GPU Operator default |
| `dedicated` | NoSchedule | Dedicated GPU nodes |
| `workload` | NoSchedule | Workload-specific nodes |

### Image Version

The default image already matches the CLI version. To pin it explicitly, for
example when mirroring images, set the tag to the CLI's own release:

```shell
AICR_VERSION=vX.Y.Z  # release tag; `aicr --version` prints it without the leading v
aicr snapshot --image "ghcr.io/nvidia/aicr:${AICR_VERSION}"
```

Keep the agent image at the CLI's version: an agent from an older release can
write a snapshot `apiVersion` that the current CLI no longer accepts.

**Finding versions:**
- [GitHub Releases](https://github.com/NVIDIA/aicr/releases)
- Container registry: [ghcr.io/nvidia/aicr](https://github.com/NVIDIA/aicr/pkgs/container/aicr)

## Using an existing ServiceAccount (IRSA and Workload Identity)

By default the agent creates its own ServiceAccount for each run and deletes it
at cleanup, so no two runs share an identity. That does not work when the
ServiceAccount must carry cloud IAM credentials: **EKS IRSA**
(`eks.amazonaws.com/role-arn`) and **GKE Workload Identity**
(`iam.gke.io/gcp-service-account`) both pin trust to the ServiceAccount *name*.
IRSA's role trust policy conditions on
`system:serviceaccount:<namespace>:<name>`, and a GKE IAM binding names the KSA
as `PROJECT.svc.id.goog[<namespace>/<name>]` and accepts no wildcard. A
per-run name can never be trusted by either, and copying the annotations onto a
run-scoped ServiceAccount does not help.

`--service-account-name` therefore behaves as **exact-if-exists**:

| Does a ServiceAccount of exactly that name exist in `--namespace`? | Behavior |
|---|---|
| Yes | Used verbatim. aicr creates **no** ServiceAccount, Role, RoleBinding, ClusterRole, or ClusterRoleBinding for the agent, binds nothing to it, and deletes none at cleanup. `--bootstrap-nic-daemon` still creates and removes the daemon's own; see [Bootstrapping the NIC configuration daemon](#bootstrapping-the-nic-configuration-daemon). The namespace is left untouched: it is not created, and its labels are not changed. |
| No | The value is a name prefix. The run creates `<prefix>-<run-id>` plus the full run-scoped RBAC set, and deletes them at cleanup — the pre-existing behavior. It also creates the namespace if absent and labels it `app.kubernetes.io/managed-by=aicr`, replacing any other value of that label. |

An unset `--service-account-name` is never probed for existence, so a stray
ServiceAccount named `aicr` cannot silently capture a run.

### Migrating a pre-created ServiceAccount

**What changed.** Before run isolation, passing `--service-account-name` at a
ServiceAccount you had created out of band got that ServiceAccount adopted, and
aicr attached its Role and RoleBinding to it. Run isolation made every
run-owned object run-scoped, which turned the flag into a prefix — so a
pre-created ServiceAccount stopped being used at all, and an agent pod that
had been running with IRSA or Workload Identity credentials silently started
running without them. Exact-if-exists restores the pre-created ServiceAccount
as the one the pod runs as; what does **not** come back is aicr managing its
permissions.

**Supported flow.** Generate the RBAC manifests, read them, apply them, then
take snapshots normally:

```shell
# 1. Your ServiceAccount, created and annotated by you (or by eksctl / Terraform).
kubectl create serviceaccount irsa-snapshotter -n gpu-operator
kubectl annotate serviceaccount irsa-snapshotter -n gpu-operator \
  eks.amazonaws.com/role-arn=arn:aws:iam::123456789012:role/aicr-snapshot

# 2. Write the RBAC manifests. Applies NOTHING, contacts no cluster, takes no
#    snapshot. Prints the directory it wrote and the commands below.
aicr snapshot --namespace gpu-operator --add-roles-to-service-account irsa-snapshotter
RUN_ID="20260821-142233-9f3a1c0b7e2d4a55"  # replace with the run ID in the directory name printed above

# 3. Read what you are about to grant. Each file explains its rules.
less "snapshot-rbac-${RUN_ID}"/*.yaml

# 4. Grant it, once you are satisfied.
kubectl apply -f "snapshot-rbac-${RUN_ID}/"

# 5. Capture snapshots as that ServiceAccount, as often as you like.
aicr snapshot \
  --namespace gpu-operator \
  --service-account-name irsa-snapshotter \
  --output cm://gpu-operator/aicr-snapshot

# 6. Revoke the grant when the ServiceAccount no longer needs it.
kubectl delete -f "snapshot-rbac-${RUN_ID}/"
```

Step 2 does **not** check that the ServiceAccount exists — it contacts no
cluster at all, so it cannot. A mistyped name yields manifests naming a subject
that does not resolve; Kubernetes accepts such a binding and it simply grants
nothing. The generated `02-rolebinding.yaml` tells you how to verify the name,
and `aicr` never creates a ServiceAccount for you.

### What the manifests contain

`aicr snapshot --add-roles-to-service-account <sa>` writes a new directory in
your current working directory, one object per file:

```text
snapshot-rbac-<run-id>/
├── 01-role.yaml                 Role/aicr-agent-<sa>-rbac                       (namespaced)
├── 02-rolebinding.yaml          RoleBinding/aicr-agent-<sa>-rbac                (namespaced)
├── 03-clusterrole.yaml          ClusterRole/aicr-agent-<ns>.<sa>-rbac           (cluster)
└── 04-clusterrolebinding.yaml   ClusterRoleBinding/aicr-agent-<ns>.<sa>-rbac    (cluster)
```

Every file opens with a YAML comment header naming what the object grants and
why the agent needs each rule, so you can decide rule by rule whether to apply
it. The numeric prefixes exist because `kubectl apply -f <dir>/` visits a
directory in lexical order — they keep each Role ahead of the binding that
references it. You can also apply or read the files individually.

The rules are the same ones a run-scoped grant carries, so a shared
ServiceAccount is never less capable than a run-owned one. The names end in
`-rbac`, which no run-scoped name can (a run-scoped name always ends in a run
ID whose last segment is hexadecimal), so the two name spaces cannot collide.

**Nothing is applied for you, and nothing is removed for you.** The objects you
apply carry no `aicr.run/run-id` label, no run enters them into its cleanup
list, and no `aicr snapshot` or `aicr validate` invocation deletes them.
Teardown is one command, which is why keeping the directory is worth it:

```shell
RUN_ID="20260821-142233-9f3a1c0b7e2d4a55"  # replace with the run ID in your snapshot-rbac directory name
kubectl delete -f "snapshot-rbac-${RUN_ID}/"
```

If you no longer have the directory, delete the objects by name instead:

```shell
kubectl delete role,rolebinding aicr-agent-irsa-snapshotter-rbac -n gpu-operator
kubectl delete clusterrole,clusterrolebinding aicr-agent-gpu-operator.irsa-snapshotter-rbac
```

The directory name carries a fresh run ID on every invocation, so generating
twice never overwrites a set you are still reviewing; a directory that already
exists fails the command with `CONFLICT`. After an aicr upgrade, re-generate
and `kubectl apply -f` the new directory to refresh the rules in place.

The cluster-scoped pair is named `aicr-agent-<namespace>.<service-account>-rbac`.
The two segments join on `.`, which a namespace can never contain, so no other
namespace and ServiceAccount combination can produce the same name — applying
one grant cannot retarget another's.

### Trade-off: per-run permission isolation is waived

Using an existing ServiceAccount is an opt-in exchange, and it is worth
understanding before you choose it:

- **Concurrent runs share one identity.** Two `aicr snapshot` invocations using
  the same ServiceAccount hold exactly the same grants. Run isolation's
  guarantee that one run's permissions cannot reach another run's does not
  apply to them.
- **`--discover-network` adds one read-only rule.** Rendered with
  `aicr snapshot --add-roles-to-service-account <sa> --discover-network`, the
  ClusterRole additionally grants `configuration.net.nvidia.com` nicdevices
  `get`/`list` (see [Security Considerations](#security-considerations)).
  Like the rest of the grant it is permanent on an adopted ServiceAccount,
  and like the rest it is read-only; `03-clusterrole.yaml` explains it in
  its header.

## Post-Deployment

### Retrieve Snapshot

```shell
# View snapshot from ConfigMap
kubectl get configmap aicr-snapshot -n gpu-operator -o jsonpath='{.data.snapshot\.yaml}'

# Save to file
kubectl get configmap aicr-snapshot -n gpu-operator -o jsonpath='{.data.snapshot\.yaml}' > snapshot-$(date +%Y%m%d).yaml
```

### Generate Recipe from Snapshot

```shell
# Use ConfigMap directly (no file needed)
aicr recipe --snapshot cm://gpu-operator/aicr-snapshot --intent training --platform kubeflow --output recipe.yaml

# Generate bundle
aicr bundle --recipe recipe.yaml --output ./bundles
```

## Complete Workflow

```shell
# Step 1: Capture snapshot to ConfigMap before deploying the GPU Operator.
# Uses the default namespace; the cm:// namespace must match --namespace.
# GPU Feature Discovery labels don't exist yet, so pin the agent to the GPU
# node pool yourself (replace nodeGroup=gpu-worker with your pool's label).
aicr snapshot --node-selector nodeGroup=gpu-worker --output cm://default/aicr-snapshot

# Step 2: Generate recipe from ConfigMap
aicr recipe \
  --snapshot cm://default/aicr-snapshot \
  --intent training \
  --platform kubeflow \
  --output recipe.yaml

# Step 3: Create deployment bundle
aicr bundle \
  --recipe recipe.yaml \
  --output ./bundles

# Step 4: Deploy to cluster
cd bundles && chmod +x deploy.sh && ./deploy.sh

# Step 5: Verify deployment
kubectl get pods -n gpu-operator
kubectl logs -n gpu-operator -l app=nvidia-operator-validator
```

## Integration Patterns

### CI/CD Pipeline

```yaml
# GitHub Actions example
- name: Capture snapshot using agent
  run: |
    aicr snapshot \
      --namespace gpu-operator \
      --output cm://gpu-operator/aicr-snapshot \
      --timeout 10m

- name: Generate recipe from ConfigMap
  run: |
    aicr recipe \
      --snapshot cm://gpu-operator/aicr-snapshot \
      --intent training \
      --output recipe.yaml

- name: Generate bundle
  run: |
    aicr bundle -r recipe.yaml -o ./bundles

- name: Upload artifacts
  uses: actions/upload-artifact@v4
  with:
    name: cluster-config
    path: |
      recipe.yaml
      bundles/
```

### Multi-Cluster Auditing

```shell
#!/bin/bash
# Capture snapshots from multiple clusters

clusters=("prod-us-east" "prod-eu-west" "staging")

for cluster in "${clusters[@]}"; do
  echo "Capturing snapshot from $cluster..."

  # Switch context
  kubectl config use-context $cluster

  # Deploy agent and capture snapshot
  aicr snapshot \
    --namespace gpu-operator \
    --output snapshot-${cluster}.yaml \
    --timeout 10m
done
```

### Drift Detection

```shell
#!/bin/bash
# Compare current snapshot with baseline

# Baseline (first snapshot)
aicr snapshot --output baseline.yaml

# Current (later snapshot)
aicr snapshot --output current.yaml

# Compare (semantic snapshot diff; --fail-on-drift exits non-zero on drift)
aicr diff --baseline baseline.yaml --target current.yaml --fail-on-drift \
  || { echo "Configuration drift detected!"; exit 1; }
```

## Troubleshooting

### Job Fails to Start

Check RBAC permissions. The ServiceAccount name is run-scoped (`aicr-<run-id>`), so look it up first.

Select it by run ID, not by position: with concurrent snapshot runs the namespace
holds one ServiceAccount per run, and `.items[0]` would pick an arbitrary one — so
the checks below could report on a healthy run while you are debugging a failed one.
The CLI logs the run ID when it starts (`snapshot agent run: runID=...`), and the
Job, its pods, and its RBAC resources all carry it as the `aicr.run/run-id`
label. (The staging ConfigMap is the exception — it is written from inside the
pod and carries only `app.kubernetes.io/name`, `app.kubernetes.io/component` and
`app.kubernetes.io/version`; find it by its run-scoped name instead, see
[Job Completes but No Output](#job-completes-but-no-output).)

```shell
# From the failing Job (or set RUN_ID to the runID the CLI logged at start).
JOB_NAME="aicr-20260821-142233-9f3a1c0b7e2d4a55"  # replace with the failing Job's name
RUN_ID="$(kubectl get job -n gpu-operator "${JOB_NAME}" -o jsonpath='{.metadata.labels.aicr\.run/run-id}')"

SA="$(kubectl get sa -n gpu-operator -l "app.kubernetes.io/name=aicr,aicr.run/run-id=${RUN_ID}" -o jsonpath='{.items[0].metadata.name}')"
kubectl auth can-i get nodes --as="system:serviceaccount:gpu-operator:${SA}"
kubectl auth can-i get pods --as="system:serviceaccount:gpu-operator:${SA}"
kubectl auth can-i list controllers.slinky.slurm.net --all-namespaces \
  --as="system:serviceaccount:gpu-operator:${SA}"
kubectl auth can-i list nodesets.slinky.slurm.net --all-namespaces \
  --as="system:serviceaccount:gpu-operator:${SA}"
kubectl auth can-i list loginsets.slinky.slurm.net --all-namespaces \
  --as="system:serviceaccount:gpu-operator:${SA}"
kubectl auth can-i list restapis.slinky.slurm.net --all-namespaces \
  --as="system:serviceaccount:gpu-operator:${SA}"
kubectl auth can-i list accountings.slinky.slurm.net --all-namespaces \
  --as="system:serviceaccount:gpu-operator:${SA}"
kubectl auth can-i list mariadbs.k8s.mariadb.com --all-namespaces \
  --as="system:serviceaccount:gpu-operator:${SA}"
kubectl auth can-i list storageclasses.storage.k8s.io \
  --as="system:serviceaccount:gpu-operator:${SA}"
kubectl auth can-i list perconaservermongodbs.psmdb.percona.com --all-namespaces \
  --as="system:serviceaccount:gpu-operator:${SA}"
kubectl auth can-i get noderesourcetopologies.topology.node.k8s.io \
  --as="system:serviceaccount:gpu-operator:${SA}"
```

### Job Pending

Check node selectors and tolerations:

```shell
# View pod events
kubectl describe pod -n gpu-operator -l app.kubernetes.io/name=aicr,app.kubernetes.io/component=snapshot-agent

# Check node labels
kubectl get nodes --show-labels

# Check node taints
kubectl get nodes -o custom-columns=NAME:.metadata.name,TAINTS:.spec.taints
```

### Job Completes but No Output

Check ConfigMap and container logs:

```shell
# Every name below is run-scoped, so start from the run ID. The CLI logs it
# when it starts ("snapshot agent run: runID=..."); this reads it back off the
# Job instead. Set JOB_NAME to your own Job (or set RUN_ID to the logged run ID).
JOB_NAME="aicr-20260821-142233-9f3a1c0b7e2d4a55"  # replace with your snapshot Job's name
RUN_ID="$(kubectl get job -n gpu-operator "${JOB_NAME}" -o jsonpath='{.metadata.labels.aicr\.run/run-id}')"

# Check if the staging ConfigMap was created. Without an explicit
# "-o cm://<namespace>/<name>", the agent stages its result in a run-scoped
# ConfigMap named "aicr-agent-snapshot-<run-id>" that cleanup deletes when
# the run ends — pass --no-cleanup to keep it around for inspection.
#
# This object is written by the in-pod agent, not by the CLI, so it does NOT
# carry the aicr.run/run-id label the Job and RBAC resources do. Address it by
# name: with concurrent runs, the label selector below matches every run's
# staging ConfigMap plus any delivered cm:// artifact in the namespace.
kubectl get configmap -n gpu-operator "aicr-agent-snapshot-${RUN_ID}"

# View ConfigMap contents
kubectl get configmap -n gpu-operator "aicr-agent-snapshot-${RUN_ID}" -o yaml

# Or list every aicr-written ConfigMap in the namespace (all runs)
kubectl get configmap -n gpu-operator -l app.kubernetes.io/name=aicr

# View pod logs for errors
kubectl logs -n gpu-operator -l app.kubernetes.io/name=aicr,app.kubernetes.io/component=snapshot-agent
```

### Permission Denied

A run that stops with `missing required permissions` never reached the cluster
— read the list it printed, which names every missing verb, its scope, and
whether you or the agent ServiceAccount lacked it. See
[Pre-flight permission gate](#pre-flight-permission-gate) for the full matrix
and for why exact-ServiceAccount mode needs fewer of them.

If the run got past the gate, verify the RBAC it deployed:

```shell
# Verify ClusterRole (run-scoped: "aicr-node-reader-<run-id>")
kubectl get clusterrole -l app.kubernetes.io/name=aicr,app.kubernetes.io/component=snapshot-agent

# Verify ClusterRoleBinding
kubectl get clusterrolebinding -l app.kubernetes.io/name=aicr,app.kubernetes.io/component=snapshot-agent

# Verify Role and RoleBinding (run-scoped: "aicr-<run-id>")
kubectl get role -n gpu-operator -l app.kubernetes.io/name=aicr,app.kubernetes.io/component=snapshot-agent
kubectl get rolebinding -n gpu-operator -l app.kubernetes.io/name=aicr,app.kubernetes.io/component=snapshot-agent

# Verify ServiceAccount (run-scoped: "aicr-<run-id>")
kubectl get serviceaccount -n gpu-operator -l app.kubernetes.io/name=aicr,app.kubernetes.io/component=snapshot-agent
```

### Cleanup Left a Resource Behind

Cleanup removes only the objects the run itself created, and pins every delete
to the UID the apiserver returned when it created them. If a create's response
is lost in flight, the run knows the name it used but never learned the
object's identity — so cleanup re-reads the object and deletes it only when it
still carries that invocation's own labels. The daemon `--bootstrap-nic-daemon`
installs is the exception: its namespace, ClusterRole, and ClusterRoleBinding
have fixed names and are deleted by name (see
[Bootstrapping the NIC configuration daemon](#bootstrapping-the-nic-configuration-daemon)).
When something else has taken an agent object's name over, cleanup keeps the
object and says so:

```text
WARN cleanup left behind an object it cannot prove this run created; if it is a
stale orphan of this run, remove it by hand kind=Role name=aicr-<run-id>
runID=<run-id> objectRunID=<other-run-id>
objectInvocationID=<other-invocation-id>
```

The deciding label there is `aicr.run/invocation-id`, not `aicr.run/run-id`.
Every object a run creates carries both, but the run ID is yours to set — `aicr
validate` gives one ID to its snapshot agent and its validation Jobs, and
pinned CI runs reuse one on purpose — so two commands can legitimately stamp
the same one. The invocation ID is generated inside the process for each
`Deployer` and is not configurable, so it is what separates "the object I
created" from "an object another invocation created at the same name". Do not
select on it: its value changes every invocation.

Inspect the named object and delete it yourself if it is a stale leftover:

```shell
RUN_ID="20260821-142233-9f3a1c0b7e2d4a55"  # replace with the run ID from the warning
kubectl get role -n gpu-operator "aicr-${RUN_ID}" -o yaml
```

The staging ConfigMap is warned about the same way, but proved differently. It
is written by the in-pod agent rather than by the CLI, so it carries neither of
those labels (see [Job Completes but No Output](#job-completes-but-no-output))
and the agent image may be a different aicr version than the CLI. Cleanup
therefore takes its evidence from the Job whose pod wrote it: it sweeps the
ConfigMap only when this run created that Job successfully AND that same Job —
matched by UID, not by name — is still the one standing in the cluster, and
only when the object looks like an aicr artifact
(`app.kubernetes.io/name=aicr`). If the Job was deleted or replaced first, the
ConfigMap is kept:

```text
WARN cleanup left behind the ConfigMap at this run's staging name: this run no
longer holds the Job whose agent would have written it
name=aicr-agent-snapshot-<run-id> jobName=aicr-<run-id> jobUID=<uid>
liveJobUID=<other-uid>
```

Delete it by hand once you have confirmed it is not a live run's:

```shell
RUN_ID="20260821-142233-9f3a1c0b7e2d4a55"  # replace with the run ID from the warning
kubectl get cm -n gpu-operator "aicr-agent-snapshot-${RUN_ID}" -o yaml
```

## Security Considerations

### RBAC Permissions

The agent requires these permissions (created automatically by the CLI):
- **ClusterRole** (`aicr-node-reader-<run-id>`, run-scoped): Read access to nodes and pods; `get`/`list` access to ClusterPolicy CRDs (`nvidia.com`); cluster-wide `list` access to Slinky Controller, NodeSet, LoginSet, RestApi, and Accounting CRs (`slinky.slurm.net`); cluster-wide `list` access to official MariaDB CRs (`k8s.mariadb.com`); `get`/`list` access to DaemonSets (`apps`, for OKE legacy device-plugin detection); `list` access to StorageClasses (`storage.k8s.io`, for default StorageClass detection); cluster-wide `list` access to PerconaServerMongoDB CRs (`psmdb.percona.com`); and `get` access to NodeResourceTopologies (`topology.node.k8s.io`, for the kubelet Topology Manager policy and scope of the agent's node)
- **Role** (`aicr-<run-id>`, run-scoped): Create/update ConfigMaps and list pods in the deployment namespace

Retained agent snapshots include workload image observations, with Pod
namespaces, names and UIDs, Node identity, and full image references that
may include private registry paths. The agent uses its existing Pod and
Node permissions to collect these observations.

The baseline ClusterRole above is read-only (`get`/`list` only). Slinky
detection projects only allowlisted identity, association, and boolean fields;
it omits free-form configuration, status, pod templates, and Secret/ConfigMap
references or contents. MariaDB detection records only official API-group and
CR presence; it does not inspect database configuration, Services, operator
Deployments, pods, or external databases. Percona detection records API-group
and PerconaServerMongoDB CR presence and whether a Percona operator pod that
AICR did not install runs; StorageClass detection records only which
classes are annotated as the default. Topology Manager detection gets only the
agent node's NodeResourceTopology and records its `topologyManagerPolicy` and
`topologyManagerScope` attributes.

**Additional read with `--discover-network`.** When `--discover-network` is
set, the ClusterRole gains one rule: `configuration.net.nvidia.com`
nicdevices: `get`, `list`. k8s-launch-kit's read-only discovery lists nodes
and pods (already granted) and the `NicDevice` objects an existing
`nic-configuration-daemon` publishes; it never creates, patches, deletes, or
execs. A daemon node without a `NicDevice` fails the collector rather than
being probed. A failed discovery, including one on a cluster that has no
`nic-configuration-daemon`, and a discovery that finds no east-west NIC group
on the selected nodes skip the `NetworkTopology` measurement with a warning
and the snapshot is still written. That result is
[deprecated](deprecations.md#snapshots-written-without-networktopology-when-network-discovery-fails)
and fails the snapshot from v2.0.0. With `--bootstrap-nic-daemon` a failed
discovery fails the snapshot now, as does one that finds no east-west NIC
group on the selected nodes, and nothing is written. An agent `--image`
older than the flag skips the measurement instead, and the CLI fails the run
when the snapshot it returns has no `NetworkTopology`. Nothing is written to a
file or stdout output then either, but with a `cm://` output the agent has
already written the ConfigMap by the time the run fails: it holds a snapshot
without `NetworkTopology`, in place of any earlier one.

### Bootstrapping the NIC configuration daemon

`--discover-network` needs a running `nic-configuration-daemon`. On an empty
cluster, one with no Network Operator, `--bootstrap-nic-daemon` installs
k8s-launch-kit's discovery daemon for the duration of the snapshot so the
fabric is captured too:

```shell
aicr snapshot --discover-network --bootstrap-nic-daemon \
  --node-selector nodeGroup=gpu-worker --output snapshot.yaml
```

Replace `nodeGroup=gpu-worker` with a label your GPU nodes carry. The daemon
is installed only on the Ready, schedulable nodes that `--node-selector`
matches, which should be the GPU nodes: the fabric of interest is theirs, and
a node without an NVIDIA NIC would fail discovery. When `--node-selector` is
unset, the daemon goes to the Ready, schedulable nodes labeled
`nvidia.com/gpu.present=true`. On a cluster with no such node, which is the
usual state before the GPU Operator is installed, `--node-selector` is
required and the snapshot fails before writing anything without it.

The bootstrap runs from the CLI with **your** credentials, after the agent's
[pre-flight permission gate](#pre-flight-permission-gate) passes and before
the agent Job is deployed. The agent's ServiceAccount is unchanged and stays
read-only. It is refused under `AICR_AGENT_MODE=true`, where no CLI deploys a
Job, on OpenShift, and when `--namespace` or a `cm://` output names
`nvidia-k8s-launch-kit`, the namespace the bootstrap creates and removes.

k8s-launch-kit supports Kubernetes and OpenShift, not Talos. The bootstrap
labels its namespace `pod-security.kubernetes.io/enforce: privileged` so the
daemon's pods are admitted on a cluster whose Pod Security default is
`baseline` or `restricted`, Talos included, but the daemon itself is untested
on Talos.

The daemon's pods run at `system-node-critical` priority. GKE admits that
class outside `kube-system` only in a namespace with a ResourceQuota scoped
to it, so the bootstrap creates one, `aicr-nic-daemon-critical-pods`, in its
namespace on every cluster. It caps the namespace at two critical-priority
pods per selected node and is removed with the namespace. The quota is
covered by unit tests only: the bootstrap has not been run on GKE, and
whether the daemon works on GKE's node images is not known.

Your identity needs:

- `get`, `create` and `delete` on namespaces, CustomResourceDefinitions,
  ClusterRoles and ClusterRoleBindings, and `patch` on namespaces;
- `get` and `create` on ServiceAccounts and ConfigMaps, `create` on
  ResourceQuotas, and `get`, `create`, `list` and `watch` on DaemonSets, in
  `nvidia-k8s-launch-kit`;
- `get` on DaemonSets in `nvidia-network-operator` and `network-operator`,
  to look for an existing daemon;
- `list` and `patch` on nodes, `list` on every `configuration.net.nvidia.com`
  kind and `watch` on `nicdevices.configuration.net.nvidia.com`, in every
  namespace.

`list` on events in `nvidia-k8s-launch-kit` is optional: with it, a daemon
that does not start is reported with the reason.

These are checked before anything is written. The `delete` verbs above and
`patch` on nodes are required with `--no-cleanup` too, because a failed install is always
rolled back. One requirement cannot be checked in advance: the API server lets
you create the ClusterRole and its ClusterRoleBinding only if you already hold
every permission the role grants, or hold both `escalate` and `bind` on
ClusterRoles (`cluster-admin` does). If either create is refused, the snapshot
fails and removes what it had written.

What it creates, and removes when the snapshot ends:

- the `nvidia-k8s-launch-kit` namespace, labeled for privileged pods, with a
  ServiceAccount, a ConfigMap, a ResourceQuota and the
  `nic-configuration-daemon` DaemonSet, whose image is pulled from
  `nvcr.io/nvidia/mellanox` by digest;
- the `k8s-launch-kit-nic-config-daemon` ClusterRole and ClusterRoleBinding;
- the `configuration.net.nvidia.com` CRDs that were not already installed. A
  CRD that predates the bootstrap, was replaced during it, or still has
  objects of its kind when the snapshot ends is left in place;
- the node label `network.nvidia.com/operator.nic-configuration.wait`, which
  the daemon sets to `true` on its node when it starts. Each selected node
  gets back the value it carried before the bootstrap, and loses the label
  if it carried none.

The daemon image cannot be redirected: `--image` and `--image-pull-secret`
apply to the agent Job only. On a cluster that pulls from a mirror alone, see
[AICR agent and validator images](air-gap-mirror.md#aicr-agent-and-validator-images).

What the daemon is allowed to do while it runs:

- Its pods are privileged, use `hostPID`, mount host `/sys` read-write and
  host `/etc` read-only, and run at `system-node-critical` priority, so on a
  full node they can preempt other pods.
- It tolerates every taint and is pinned to the selected nodes that are
  Ready and schedulable when the bootstrap starts.
- Its ClusterRole grants full access to the `configuration.net.nvidia.com`
  kinds, read, `patch` and `update` on nodes, read on ConfigMaps in every
  namespace, read on `nodemaintenances.maintenance.nvidia.com`, and event
  creation and patching.

On a cluster with no `NicDevice` objects and no Network Operator, the daemon
inventories NICs, publishes `NicDevice` objects and sets the node label
above, nothing else. It does act on
`NicDevice` objects that already exist: it applies the configuration in their
spec and deletes the ones it does not observe on its node. A
nic-configuration-operator in turn writes its templates into every `NicDevice`
they select, the bootstrap's included. The bootstrap therefore refuses to
install when an object of any `configuration.net.nvidia.com` kind the daemon
uses exists: a `NicDevice`, a `NicConfigurationTemplate`, a
`NicFirmwareTemplate`, a `NicFirmwareSource` or a `NicInterfaceNameTemplate`.

The bootstrap waits up to 5 minutes for the daemon to be Ready on every
selected node, then up to 3 minutes in total for every node to publish and for
no `NicDevice` to appear or go for 5 seconds, because the daemon publishes a
node's devices one at a time and does not report when it is done. If a
daemon pod is not Ready in time, the snapshot fails with `TIMEOUT`, reports
the DaemonSet's pod counts and latest warning events, and removes what it
installed. If the 3 minutes end first, a warning names the nodes that have not
published, or says the devices had not settled, and the agent runs anyway.

A node that publishes no `NicDevice`, because it has no NVIDIA NIC or only a
host-restricted BlueField, fails the read-only discovery and so the snapshot.
Keep such nodes out of `--node-selector`.

When the bootstrap does not install:

- A `nic-configuration-daemon` DaemonSet already exists in
  `nvidia-network-operator`, `network-operator` or `nvidia-k8s-launch-kit`.
  Nothing is installed or removed and discovery uses the existing daemon. A
  daemon found in `nvidia-k8s-launch-kit` was left by an earlier
  `--no-cleanup` run or by one whose process was killed; it runs only on the
  nodes that were Ready then, and a warning says so.
- The `nvidia-k8s-launch-kit` namespace or the
  `k8s-launch-kit-nic-config-daemon` ClusterRole or ClusterRoleBinding exists
  without the DaemonSet. The snapshot fails with `CONFLICT` and changes
  nothing, because the bootstrap would overwrite and then delete objects it
  did not create.
- A `NicDevice`, or an object of another `configuration.net.nvidia.com` kind
  the daemon uses, exists in any namespace although no daemon was found. It
  belongs to a Network Operator installed in another namespace, or was left
  by one that was removed. The snapshot fails with `CONFLICT` and
  changes nothing. Remove the objects, or run the daemon that owns them.

`--no-cleanup` leaves a working bootstrapped daemon in place along with the
agent resources, and the node label with it. Remove that daemon, with the
steps below, before you install the Network Operator: the operator installs
its own daemon in its own namespace, a later bootstrap then no longer reports
the leftover one, and the two act on the same nodes. A bootstrap that fails
or is interrupted once (Ctrl-C or SIGTERM) is rolled back regardless. The
removal can take a few minutes, most of it waiting for the namespace to
finish deleting. A second interrupt, or killing the process, ends it at once
and leaves the privileged daemon in the cluster. The removal also puts the
node label back to the value each node carried before the run. If the removal
itself fails, a warning names what may remain, including every node whose
label could not be restored; remove it with the
steps below. Do not run two bootstrapping snapshots
against one cluster at the same time: the second uses the first's daemon and
fails when the first removes it. Do not install the Network Operator while
one runs either. The checks above are made before the install, not together
with it, so same-named objects created in between are overwritten by the
install and removed with it.

To remove a daemon left behind by `--no-cleanup` or a killed process:

```shell
kubectl delete namespace nvidia-k8s-launch-kit
kubectl delete clusterrolebinding k8s-launch-kit-nic-config-daemon
kubectl delete clusterrole k8s-launch-kit-nic-config-daemon
kubectl label nodes --all network.nvidia.com/operator.nic-configuration.wait-
```

Skip the last command when the Network Operator is installed: its daemon owns
that label.

The `configuration.net.nvidia.com` CRDs stay. Delete them only if nothing
else on the cluster uses them; deleting a CRD deletes every object of its
kind.

### Pre-flight permission gate

Every run begins by verifying the permissions it will actually use and stops
before writing anything if any are missing. The gate is read-only: an access
review is an authorization query that persists nothing, and the one object it
reads — the ServiceAccount named by `--service-account-name` — is read with
`get`. A failed gate therefore leaves the cluster exactly as it found it.

All failures are reported together, so one run tells you everything to fix.
A `--bootstrap-nic-daemon` run is the exception: the bootstrap's own
permissions are checked after this gate has passed and
[reported separately](#bootstrapping-the-nic-configuration-daemon). Each line
names the verb, the resource, the scope, and which of the two
identities lacked it:

```text
missing required permissions:
  - the caller (your kubeconfig identity) cannot "delete" clusterroles.rbac.authorization.k8s.io (cluster-scoped)
  - agent ServiceAccount "system:serviceaccount:gpu-operator:irsa-snapshotter" cannot "list" nodes (cluster-scoped)
```

#### What the caller must be able to do

Checked with `SelfSubjectAccessReview` against your kubeconfig identity. The
first group is required in both ServiceAccount modes:

| Resource | Verbs | Scope | Used by |
|---|---|---|---|
| `serviceaccounts` | `get` | namespace | Deciding whether `--service-account-name` names an existing ServiceAccount or is a prefix |
| `jobs.batch` | `create`, `get`, `list`, `watch`, `delete` | namespace | Creating the agent Job, waiting on it, cleaning it up |
| `pods` | `get`, `list`, `watch` | namespace | Finding the agent pod and waiting for it to be ready |
| `pods/log` | `get` | namespace | Streaming the agent's output back to your terminal |
| `configmaps` | `get`, `list` | namespace | Reading the snapshot the agent staged |
| `configmaps` | `delete` | namespace | Only when aicr owns the output ConfigMap (i.e. you did not pass your own `cm://` URI) |
| `configmaps` | `list`, `watch` | output ConfigMap's namespace | Not checked by the gate. Recovering the snapshot when the agent pod cannot exit (see [When the agent pod cannot exit](#when-the-agent-pod-cannot-exit)) |

`serviceaccounts: get` is not optional. Without it the run cannot tell whether
`--service-account-name` names an existing ServiceAccount or is a prefix, and
guessing "prefix" would run the agent under a generated ServiceAccount carrying
none of the named account's IRSA or Workload Identity annotations. The run
stops instead of guessing.

The second group is required **only in prefix mode** — when the run creates
its own run-scoped ServiceAccount:

| Resource | Verbs | Scope |
|---|---|---|
| `serviceaccounts` | `create`, `delete` | namespace |
| `roles.rbac.authorization.k8s.io` | `create`, `delete` | namespace |
| `rolebindings.rbac.authorization.k8s.io` | `create`, `delete` | namespace |
| `clusterroles.rbac.authorization.k8s.io` | `create`, `delete` | cluster |
| `clusterrolebindings.rbac.authorization.k8s.io` | `create`, `delete` | cluster |

`delete` is required alongside `create` because cleanup always runs, including
on the failure path. An identity that can create but not delete would leave a
ServiceAccount, Role, RoleBinding, ClusterRole and ClusterRoleBinding behind on
every single run.

**Exact-ServiceAccount mode requires fewer caller permissions.** When
`--service-account-name` names a ServiceAccount that already exists, the run
creates and deletes no RBAC for the agent, so this gate demands none of the
five kinds above of you. `--bootstrap-nic-daemon` has its own requirements,
listed under
[Bootstrapping the NIC configuration daemon](#bootstrapping-the-nic-configuration-daemon). What it requires instead is that the ServiceAccount was
actually provisioned — see below.

**Namespace permissions are not part of the gate.** In exact-ServiceAccount
mode the run does not touch the Namespace object, so it needs no permission
on it. In prefix mode the run reads the namespace before creating it. An
existing namespace needs `namespaces: get`, plus `patch` when it lacks the
`app.kubernetes.io/managed-by=aicr` label. A missing namespace needs
`namespaces: create`. When one of those requests is refused, the run fails
with a permission error naming the verb to grant, before it creates any
RBAC.

#### What the agent ServiceAccount must be able to do

The agent pod runs as a ServiceAccount, not as you, so its permissions are
checked separately with `SubjectAccessReview` naming
`system:serviceaccount:<namespace>:<name>` as the subject. The questions are
derived from the same rule set the run-scoped `Role` and `ClusterRole` grant
(and that `--add-roles-to-service-account` renders), so the gate cannot fall
behind what the agent needs: namespaced `configmaps` and `pods` access, plus
cluster-scoped `nodes`, `pods`, `apps` DaemonSets, `nvidia.com` ClusterPolicies,
the Slinky CRs, the MariaDB CRs, StorageClasses, the PerconaServerMongoDB CRs,
and NodeResourceTopologies — plus `configuration.net.nvidia.com` NicDevices when
`--discover-network` is passed.

This check runs **in exact-ServiceAccount mode only**. In prefix mode the
ServiceAccount does not exist yet and the run is about to grant it exactly
those rules, so there is nothing to verify. In exact mode aicr grants nothing,
and the most common failure is that the manifests from
`--add-roles-to-service-account` were rendered but never applied. The gate
catches that up front and tells you how to fix it, rather than letting a Job
start and fail inside the pod minutes later.

**When the ServiceAccount's permissions cannot be verified.** Creating a
`SubjectAccessReview` is itself a privilege. If you do not hold it, the run
does **not** silently skip the check — it says so and continues, because the
agent will still fail visibly in-pod if a rule is missing:

```text
WARN could not verify the agent ServiceAccount's own permissions; continuing,
but a missing rule will surface as an in-pod failure minutes from now instead
of here serviceAccount=irsa-snapshotter namespace=gpu-operator
uncheckedRules=20 remedy="grant the caller 'create
subjectaccessreviews.authorization.k8s.io', or verify by hand with: kubectl
auth can-i --list --as system:serviceaccount:gpu-operator:irsa-snapshotter"
```

### Pod Security Context

The agent requires elevated privileges to collect system configuration from the host:
- `hostPID`, `hostNetwork`, `hostIPC`: Required to read host system configuration
- `privileged` + `SYS_ADMIN`: Required to access GPU configuration and kernel parameters
- `/run/systemd` mount: Required to query systemd service states

## See Also

- [CLI Reference](cli-reference.md) - aicr CLI commands
- [Installation Guide](installation.md) - Install CLI locally
- [API Reference](api-reference.md) - REST API usage
- [Kubernetes Deployment](../integrator/kubernetes-deployment.md) - API server deployment
