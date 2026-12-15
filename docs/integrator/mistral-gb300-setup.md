# Mistral GB300 Setup

The `gb300-mistral-ubuntu-training` recipe targets GB300 NVL72 on Mistral
Compute with Ubuntu. It carries the generic GB300 recipe's GPU Operator,
node tuning, DRA driver and NVLS benchmark settings, without the Network
Operator and NFD. This is a Preview recipe. Signed validation evidence covers
`gpuStack=mistral-managed`; `operator-managed` has not been validated yet (see
the recipe's row in
[Current Preview coordinates](recipe-development.md#current-preview-coordinates)).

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
of Mistral's DCGM exporter. The bundle still installs `kube-prometheus-stack`,
but with the GPU Operator and the adapter left out no enabled component
declares a metric to keep, so that Prometheus keeps no series and the bundle
logs a warning. It stays empty until the qualified DCGM scrape lands, or until
you name the series to keep with `--runtime-metrics-series`. That flag keeps
series only for a consumer you deploy yourself: nothing in this bundle reads
them, because Prometheus Adapter is left out.
Snapshot-based generation requires
`GPU.hardware.driver-loaded` and `K8s.policy.devicePlugin.enabled` to be
`true`, so a cluster created without Mistral's GPU Operator fails closed
instead of resolving to a bundle with no GPU stack.

The `mistral-managed` bundle still installs the NVIDIA DRA driver, so the
pre-flight of a `--deployer helm` bundle's `deploy.sh` notes the CRDs already
present in `resource.nvidia.com`. Mistral's GPU Operator installs
`computedomains` and `computedomaincliques` in that group from v26.7.0: do not
delete them.

Mistral's GPU Operator installs as Helm release `gpu-operator` in namespace
`gpu-operator`, the coordinates the recipe also uses. To tell the two apart,
the recipe labels the `ClusterPolicy` it installs `aicr.run/installed-by: aicr`,
and the snapshot's `K8s.policy.installedBy` reading reports:

| Reading | Cluster | `mistral-managed` | `operator-managed` |
|---|---|---|---|
| `none` | no `ClusterPolicy` yet | fails | passes |
| `aicr` | GPU Operator installed by AICR | fails | passes |
| `foreign` | `ClusterPolicy` without the label (Mistral's, or any other install that does not set it) | passes | fails |
| `unknown` | API discovery failed before the `ClusterPolicy` API was found, or that API exists but could not be listed | fails | fails |

A snapshot with no `installedBy` reading, taken by an earlier AICR release or
when policy collection failed, fails both values. Capture it again.

### GPU Operator installs that read foreign

Only this recipe sets the label. `foreign` therefore covers every GPU Operator
that is not this recipe's `operator-managed` install: Mistral's, one an earlier
AICR release installed, one another AICR recipe installed (for example
`--service generic`), and one installed by hand. A snapshot of any of them
resolves as `mistral-managed`, and that bundle contains no GPU Operator.

Do not apply a `mistral-managed` bundle over a GPU Operator that AICR
installed, with any deployer whose apply removes a release the new bundle no
longer contains. An Argo CD or Flux sync that prunes removes it, and the
Terraform upgrade flow destroys the `gpu-operator` module. The cluster is left
without a GPU stack.

To keep an AICR-installed GPU Operator and label it, first confirm the release
is AICR's and not Mistral's. Both use Helm release `gpu-operator` in namespace
`gpu-operator`, so AICR cannot check this for you. The release is AICR's only
if both hold:

- the cluster was created without Mistral's GPU Operator option, and
- you installed the release from an AICR bundle, generated with any
  `--deployer`.

Then generate the recipe from criteria with
`--profile gpuStack=operator-managed` (see
[Generate and inspect](#generate-and-inspect)), bundle and install. The next
snapshot reads `aicr`.

Do not use this procedure if you cannot confirm the release is AICR's. The
install upgrades whatever release is named `gpu-operator` in the
`gpu-operator` namespace, Mistral's included: it would replace Mistral's GPU
Operator configuration with the recipe's and label it as AICR's. On a cluster
created with Mistral's GPU Operator option, use `mistral-managed`.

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

Earlier AICR releases read these clusters as `service: metal3`. A `--data`
overlay keyed on `service: metal3` for a Mistral cluster no longer matches a
snapshot of it: rekey that overlay to `service: mistral`.

AICR ships no `metal3` recipe, so this is the first recipe for Mistral
clusters and no existing plan upgrades to it. An AICR Operator
`ClusterRuntime` on a Mistral cluster resolved no plan before the `mistral`
service, because its recipe stage requests the snapshot's service and no
recipe provides `metal3`; it now resolves `mistral`.

```bash
GB300_NODES="mistralcompute.ai/node-pool=<gb300-pool>"
aicr snapshot --node-selector "${GB300_NODES}" --output snapshot.yaml
aicr recipe --snapshot snapshot.yaml --intent training --output recipe.yaml
aicr bundle --recipe recipe.yaml --deployer argocd \
  --accelerated-node-selector "${GB300_NODES}" \
  --output ./bundle
```

`--accelerated-node-selector` is required: `aicr bundle` fails without it,
under either `gpuStack` value. Without it the GB300 node tuning would select
every node and tolerate every taint, and its bootloader profile reboots the
nodes it tunes, so any non-GB300 node in the cluster would be retuned and
rebooted.

Two labels select the GB300 nodes before any GPU Operator runs:

| Selector | Set by | Selects |
|---|---|---|
| `feature.node.kubernetes.io/pci-10de.present=true` | the NFD of Mistral's Network Operator | every node with an NVIDIA GPU |
| `mistralcompute.ai/node-pool=<pool>` | Mistral, when it provisions the node | one named node pool |

The pool name is specific to your cluster; list the pools with
`kubectl get nodes -L mistralcompute.ai/node-pool`. Use the PCI label only
when every NVIDIA GPU node in the cluster is GB300: with another GPU pool it
selects that pool too, and the GB300 tuning would retune and reboot it.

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

Add the profile to opt in from criteria, which is the form the
[`foreign` workaround](#gpu-operator-installs-that-read-foreign) needs,
because a snapshot of such a cluster fails closed:

```bash
aicr recipe --service mistral --accelerator gb300 --os ubuntu \
  --intent training --profile gpuStack=operator-managed --output recipe.yaml
```

## Metrics server and kubelet certificates

Mistral ships no resource metrics API, so the recipe enables metrics-server
in `nktp`. It starts metrics-server with `--kubelet-insecure-tls`, which the
generic GB300 recipe does not: Mistral's kubelet serving certificates do not
cover the node IP, so verification fails on every scrape. With the flag,
metrics-server does not verify the kubelet's serving certificate and sends its
ServiceAccount token to whatever answers on the kubelet port of each node
address.

Once the kubelet serving certificates cover the addresses metrics-server
uses, replace the argument list to restore verification. `--set-json`
replaces the whole list, so pass every argument you want to keep:

```bash
aicr bundle --recipe recipe.yaml --deployer argocd \
  --accelerated-node-selector "${GB300_NODES}" \
  --set-json 'nktp:metrics-server.args=[]' \
  --output ./bundle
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
