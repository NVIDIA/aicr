# Topology-aware scheduling with Topograph and DRANET

An opt-in, external recipe (issue [#4234](https://github.com/NVIDIA/aicr/issues/4234))
that installs [Topograph](../../docs/user/component-catalog.md) and DRANET together.
Topograph labels each node with its NVLink domain (`accelerator.topograph.run/domain`);
DRANET hands each pod its own RDMA NIC through a `ResourceClaim`. Together, a
multi-node job lands in one NVLink domain with one NIC per pod. The hardware
overlay's `dra` provider writes no switch-tier labels, so it does not show
tier-0 placement. It is loaded with `--data` and changes no
embedded recipe.

## Contents

- `registry.yaml` — declares only `tas-dranet-sim` (the Kind-only fake-device
  component); `topograph` and `dranet` come from the embedded catalog.
- `overlays/vera-rubin-nvl72-rke2-ubuntu-training-tas-dranet.yaml` — leaf that
  registers `platform=tas-dranet`, extends the Vera Rubin NVL72 RKE2 training
  leaf (which already ships DRANET) and adds `topograph` (provider `dra`).
- `workload/tas-dranet-demo.yaml` — a `PodGroup` (gang of 4) whose
  `schedulingConstraints.topology` key is `accelerator.topograph.run/domain`
  (one NVLink domain), plus 4 Pods that each reference a
  `ResourceClaimTemplate` on the `mlnx-cx9` DeviceClass. Used by both overlays.
- `workload/tas-dranet-oversize.yaml` — a gang of 5 that fits no single domain on
  the Kind overlay; it must stay `Pending`, which shows the constraint is enforced.

The Kind overlay is separate; see [Local test on Kind](#local-test-on-kind-no-hardware).

DRANET is inherited from the base leaf. Porting this to another base means
adding `dranet` to that base or overlay first.

## Use

```shell
aicr recipe --data examples/tas-dranet \
  --service rke2 --accelerator vera-rubin-nvl72 --os ubuntu \
  --intent training --platform tas-dranet --output recipe.yaml
aicr bundle --data examples/tas-dranet --recipe recipe.yaml --output ./bundles

# After install
kubectl get deviceclass mlnx-cx9
kubectl apply -f examples/tas-dranet/workload/tas-dranet-demo.yaml
kubectl get pods -l app=train -o wide   # all on nodes with one domain value
kubectl get podgroup train -o jsonpath='{.status.conditions[0].message}{"\n"}'
kubectl get resourceclaim               # one allocated claim per pod
```

### Check the labels first

The demo keys on `accelerator.topograph.run/domain`, which Topograph's `dra`
provider derives from the `nvidia.com/gpu.clique` node label. GPU Feature
Discovery (enabled in the recipe's `gpu-operator`) sets that label on
multi-node NVLink nodes; nothing in this recipe sets it. Before applying the
workload:

```shell
# 1. The source label must exist on every GPU node. Empty means no NVLink
#    domain is exposed, and there is nothing to key on.
kubectl get nodes -L nvidia.com/gpu.clique

# 2. After Topograph has run, the domain label must follow.
kubectl get nodes -L accelerator.topograph.run/domain

# 3. The dra provider needs these annotations (the node data broker sets them).
kubectl get nodes -o custom-columns='NAME:.metadata.name,INSTANCE:.metadata.annotations.topograph\.run/instance,REGION:.metadata.annotations.topograph\.run/region'
```

A node without the label belongs to no placement, so a gang that needs it
stays Pending even when the node is free. Confirm the Vera Rubin NVL72
pre-release driver exposes clique information to GFD; it is unchecked here.

## Local test on Kind (no hardware)

The `kind-tas-dranet` overlay runs the same scheduling path on the upstream
Topograph [TAS lab](https://github.com/dsx-ai-factory/topograph/blob/main/docs/demos/tas-lab.md)
cluster. It uses Topograph's `test` provider with the built-in
`tas-lab-multitier.yaml` model (four leaves under two spines, and three NVLink
domains: `nvl-a` on workers 1-2, `nvl-b` on worker 3, `nvl-c` on worker 4), so it needs no cloud
account, credentials or RDMA NICs.

- `overlays/kind-tas-dranet.yaml` — Topograph with provider `test`, plus the
  `tas-dranet-sim` component. Registers `platform=tas-dranet-sim`.
- `components/tas-dranet-sim/manifests/fake-resourceslices.yaml` — a `mlnx-cx9`
  DeviceClass and two fake `dra.net` devices per worker, standing in for DRANET.
- `kind/kind-config.yaml` — cluster `tas-lab`, four workers, alpha gates on.

```shell
kind create cluster --config examples/tas-dranet/kind/kind-config.yaml \
  --image kindest/node:v1.37.0
# Required: the Topograph node observer only reacts to nodes carrying this label
# (nodeObserver.topograph.trigger.nodeSelector in the overlay). Without it, node
# events never trigger a topology refresh and no domain labels are written.
kubectl label nodes -l '!node-role.kubernetes.io/control-plane' tas-lab=worker

aicr recipe --data examples/tas-dranet --service kind \
  --platform tas-dranet-sim --output kind-recipe.yaml
aicr bundle --data examples/tas-dranet --recipe kind-recipe.yaml --output ./kind-bundle

# Install only the two components that matter here. The kind base recipe also
# carries the GPU stack, which this test does not need. The numeric prefixes
# come from the resolved component order and can shift if the kind base
# changes; list the bundle and use the directories named topograph and
# tas-dranet-sim.
ls kind-bundle
(cd kind-bundle/015-topograph && ./install.sh)
(cd kind-bundle/014-tas-dranet-sim && ./install.sh)

kubectl get nodes -L accelerator.topograph.run/domain,fabric.topograph.run/tier-0
kubectl apply -f examples/tas-dranet/workload/tas-dranet-demo.yaml
kubectl get pods -l app=train -o wide
kubectl get resourceclaim
```

Expect all four `train-*` pods on `tas-lab-worker` and `tas-lab-worker2`
(domain `nvl-a`). It is the only domain with room: each worker has two fake
devices, so `nvl-a` holds four claims, while `nvl-b` and `nvl-c` hold two.

Then check that the constraint, not chance, keeps the gang together. Delete the
demo and apply a five-pod gang. `nvl-a` holds only four claims, but the cluster
holds eight in total, so without the topology constraint the scheduler could
place all five. With it, none may be scheduled. `Pending` alone is not proof
(a pod can be scheduled and still be `Pending` while its containers start), so
wait for the scheduler to reject the gang, then confirm no pod has a node:

```shell
kubectl delete -f examples/tas-dranet/workload/tas-dranet-demo.yaml
kubectl wait --for=delete pod -l app=train --timeout=60s
kubectl apply -f examples/tas-dranet/workload/tas-dranet-oversize.yaml

# Wait up to 60s for a scheduling rejection that names the gang.
for i in $(seq 30); do
  kubectl get events --field-selector reason=FailedScheduling | grep -q train-big && break
  sleep 2
done
kubectl get events --field-selector reason=FailedScheduling | grep train-big

# Hold for a bounded period, then check that no pod was bound to a node.
sleep 20
kubectl get pods -l app=train-big \
  -o custom-columns=NAME:.metadata.name,NODE:.spec.nodeName,PHASE:.status.phase
# Pass: NODE is <none> for all five pods.

kubectl delete -f examples/tas-dranet/workload/tas-dranet-oversize.yaml
```

What this does and does not show:
- It shows Topograph writing the labels and the `PodGroup` constraint keeping the
  gang in one NVLink domain, with each pod's claim allocated from the fake slices.
- No `dra.net` kubelet plugin runs, so the pods are scheduled and their claims
  allocated, but they stay `ContainerCreating`. Check placement, not readiness.
- It is not evidence for real fabric accuracy or NIC injection; that needs
  hardware.
- Do not apply the fake slices on a cluster that runs the real DRANET.
- The `test` provider reads a model built into the image; `tas-lab-multitier.yaml`
  is in the Topograph 1.2.0 source tree (`tests/models/`) that AICR pins, though
  it has not been checked against the published image. The node names are fixed
  by that model.

## Provider and credentials

The hardware overlay sets Topograph `provider.name: dra`, which reads the
`nvidia.com/gpu.clique` node label and needs no credentials. It yields the
NVLink domain (`accelerator.topograph.run/domain`), not fabric tiers; it does not
discover the backend switch fabric between NVLink partitions. Inside one NVL72
domain, GPU traffic rides MNNVL rather than the NICs DRANET allocates, so this
leaf demonstrates domain-scoped placement, not tier-0 placement. For
`fabric.topograph.run/tier-N` use another provider and key the `PodGroup` on
`fabric.topograph.run/tier-0`: `netq` writes both the switch tiers and the NVLink
domain and needs a credentials Secret; `aws`/`gcp` need IAM (IRSA, Pod Identity
or Workload Identity), InfiniBand/UFM needs its own credentials, and on EKS/GKE
`k8s-node-labels` needs none. Supply credentials from a Secret
or workload identity; never commit them. On rail-optimized fabrics confirm
tier 0 is a leaf group before using it as the topology key.

## Limits

- The `PodGroup`, `schedulingGroup` and `ResourceClaimTemplate` shapes in the
  demo follow the DRANET guide and have not been applied to a Kubernetes 1.37
  API server here. The image is an unpinned placeholder.
- Not validated on hardware yet; do not promote to the public catalog before
  the issue's success criteria are met.
- Labels are written asynchronously, so the Topograph health check asserts
  Deployments, not labels.
- The overlay requires Kubernetes `>= 1.37.0`. The `PodGroup` topology
  constraint is alpha (KEP-5732) and needs the `GenericWorkload` and
  `TopologyAwareWorkloadScheduling` feature gates and
  `scheduling.k8s.io/v1beta1`; the recipe does not verify the gates. A
  `PodGroup` has one constraint, and it is a requirement, not a preference.
- The labels describe the node's fabric position, not each NIC's rail.
- `provider: dra` is untested against this base. Whether the pre-release Vera
  Rubin driver exposes `nvidia.com/gpu.clique` to GPU Feature Discovery is
  unchecked; confirm the labels as described above.
