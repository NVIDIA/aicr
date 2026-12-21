# Topology-aware scheduling with Topograph and DRANET

An opt-in, external recipe (issue [#4234](https://github.com/NVIDIA/aicr/issues/4234))
that installs [Topograph](../../docs/user/component-catalog.md) and DRANET together.
Topograph labels each node with its NVLink domain (`accelerator.topograph.run/domain`);
DRANET hands each pod its own RDMA NIC through a `ResourceClaim`. Together, a
multi-node job is constrained to one NVLink domain with one NIC per pod; the
Kind test shows that enforcement, and the hardware path alone may not (see
below). The hardware overlay's `dra` provider writes no switch-tier labels, so
it does not show tier-0 placement. It is loaded with `--data` and changes no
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
  the Kind overlay; no pod may be bound to a node, which shows the constraint is enforced.

The Kind overlay is separate; see [Local test on Kind](#local-test-on-kind-no-hardware).

DRANET is inherited from the base leaf. Porting this to another base means
adding `dranet` to that base or overlay first.

## Use

Prerequisites for the hardware path, before applying the workload (the Kind
test gets the same settings from `kind/kind-config.yaml`). A missing
prerequisite breaks the demo, and each gap fails differently (see the list below
the snippet):

- Kubernetes `>= 1.37.0`.
- `GenericWorkload` on `kube-apiserver`, `kube-scheduler` and
  `kube-controller-manager`, `TopologyAwareWorkloadScheduling` on
  `kube-apiserver` and `kube-scheduler`, and `scheduling.k8s.io/v1beta1`
  served. On RKE2, set them in `/etc/rancher/rke2/config.yaml` on each server
  node and restart `rke2-server`:

  ```yaml
  kube-apiserver-arg:
    - feature-gates=GenericWorkload=true,TopologyAwareWorkloadScheduling=true
    - runtime-config=scheduling.k8s.io/v1beta1=true
  kube-scheduler-arg:
    - feature-gates=GenericWorkload=true,TopologyAwareWorkloadScheduling=true
  kube-controller-manager-arg:
    - feature-gates=GenericWorkload=true
  ```

  `kubectl api-versions | grep scheduling.k8s.io/v1beta1` only shows that the
  API is served. It does not show that the gates are on; use the field checks
  after the apply below.

What a missing prerequisite does:

- `scheduling.k8s.io/v1beta1` not served: `kubectl apply` rejects the
  `PodGroup`.
- No `GenericWorkload` on `kube-apiserver`: the `PodGroup` apply fails, but the
  pods are still created, with `spec.schedulingGroup` stripped, and schedule
  one by one with no gang. The demo looks as if it ran.
- No `TopologyAwareWorkloadScheduling` on `kube-apiserver`: the API server drops
  `spec.schedulingConstraints`, so the `PodGroup` applies cleanly but carries no
  constraint.
- No scheduler gate: the pods are accepted and the topology constraint is
  silently ignored.
- No controller-manager gate: the ResourceClaim controller refuses pods that
  carry `schedulingGroup.podGroupName`, so all four pods stay `Pending` and no
  `ResourceClaim` is created from the template.

The API-server cases are silent, so after the apply confirm the objects kept
their fields (commands in "Apply the workload").

```shell
aicr recipe --data examples/tas-dranet \
  --service rke2 --accelerator vera-rubin-nvl72 --os ubuntu \
  --intent training --platform tas-dranet --output recipe.yaml
aicr bundle --data examples/tas-dranet --recipe recipe.yaml --output ./bundles
```

The hardware bundle is the full Vera Rubin NVL72 RKE2 training stack, so follow
its [setup guide](../../docs/integrator/rke2-vera-rubin-nvl72-setup.md) before
installing it. Skipping the cluster prerequisites there has silent costs: the
host `nvidia-imex` service must be masked on every GPU node or the ComputeDomain
daemon never goes `Ready`, and the bundle's node customization reboots GPU
nodes. A cluster already running the embedded Vera Rubin NVL72 RKE2 leaf needs
only the Topograph component from this bundle:

```shell
(cd bundles/*-topograph && ./install.sh)
```

Install the bundle, then check the labels below before applying the workload.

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

# 2. After Topograph has run, the domain label must follow. The overlay makes the
#    node observer regenerate when nvidia.com/gpu.clique changes. If a node still
#    lacks the label, restart the Topograph API pod to regenerate:
#    kubectl -n topograph rollout restart deployment/topograph
kubectl get nodes -L accelerator.topograph.run/domain

# 3. The dra provider needs these annotations (the node data broker sets them).
kubectl get nodes -o custom-columns='NAME:.metadata.name,INSTANCE:.metadata.annotations.topograph\.run/instance,REGION:.metadata.annotations.topograph\.run/region'
```

A node without the label belongs to no placement, so a gang that needs it
stays Pending even when the node is free. Confirm the Vera Rubin NVL72
pre-release driver exposes clique information to GFD; it is unchecked here.

### Apply the workload

Only after the label checks above pass:

```shell
kubectl get deviceclass mlnx-cx9
kubectl apply -f examples/tas-dranet/workload/tas-dranet-demo.yaml
kubectl get pods -l app=train -o wide   # pods on 2+ nodes, one domain (see the note below)
kubectl get podgroup train -o jsonpath='{.status.conditions[0].message}{"\n"}'

# The API server silently drops fields whose gate is off. Both must print a value.
kubectl get podgroup train -o jsonpath='{.spec.schedulingConstraints}{"\n"}'  # the topology key
kubectl get pod train-0 -o jsonpath='{.spec.schedulingGroup}{"\n"}'           # the podGroupName
kubectl get resourceclaim               # one allocated claim per pod
```

This check shows enforcement only if the cluster has two or more
`accelerator.topograph.run/domain` values and the four pods land on more than one
node. On a single-domain NVL72 every node carries the same value, so the gang
passes with or without the constraint, and there is no negative control on
hardware. The Kind test below is the one that shows the constraint is enforced.
To build one on hardware, the cluster needs two or more domains and a gang
sized in free `mlnx-cx9` devices, since each pod claims one: more than the
largest domain holds, and no more than all domains hold together. Raise
`minCount` and add pods in a copy of `workload/tas-dranet-oversize.yaml`; no pod
may then be bound. A gang counted in nodes is wrong on nodes with several NICs,
where N+1 pods can fit in an N-node domain and bind.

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
# Makes the Topograph node observer regenerate topology when a lab worker is
# added or removed (nodeObserver.topograph.trigger.nodeSelector in the overlay).
# Domain labels are still written once at install, because the chart's API-ready
# trigger is on by default; for the topology refresh the label only matters for
# later node changes. The negative test below also selects workers by it, so
# apply it before running that test.
kubectl label nodes -l '!node-role.kubernetes.io/control-plane' tas-lab=worker

aicr recipe --data examples/tas-dranet --service kind \
  --platform tas-dranet-sim --output kind-recipe.yaml
aicr bundle --data examples/tas-dranet --recipe kind-recipe.yaml --output ./kind-bundle

# Install only the two components that matter here. The kind base recipe also
# carries the GPU stack, which this test does not need. The numeric prefixes
# come from the resolved component order and can shift, so the globs below
# match on the directory names topograph and tas-dranet-sim.
ls kind-bundle
(cd kind-bundle/*-topograph && ./install.sh)
(cd kind-bundle/*-tas-dranet-sim && ./install.sh)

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
wait for the scheduler to reject the gang, then confirm no pod has a node.
The block below asserts first that the test can only fail because of the
constraint: all four workers carry a domain label, the four fake slices exist,
no claim is left over in any namespace, and the `mlnx-cx9` DeviceClass exists.
Otherwise a missing label, a deleted slice, a claim held elsewhere or a missing
DeviceClass also leaves the gang unschedulable, and the check would pass
without exercising the constraint. It ends in one `PASS` or `FAIL` line:

```shell
kubectl delete -f examples/tas-dranet/workload/tas-dranet-demo.yaml
kubectl wait --for=delete pod -l app=train --timeout=60s
# The claim controller deletes the generated claims after their pods go; wait for
# that, or the claim count below can still see them. (No claims left is fine.)
kubectl wait --for=delete resourceclaim --all -A --timeout=60s 2>/dev/null || true

# Preconditions, asserted: 4 workers with a non-empty domain, 4 dra.net slices
# (one per worker), no claims in any namespace, and the mlnx-cx9 DeviceClass. The gang is applied only if all hold.
pre=1
[ "$(kubectl get nodes -l tas-lab=worker \
  -o jsonpath='{range .items[*]}{.metadata.labels.accelerator\.topograph\.run/domain}{"\n"}{end}' \
  | grep -c .)" -eq 4 ] || { echo "FAIL: not all 4 workers have a domain label"; pre=; }
[ "$(kubectl get resourceslice \
  -o jsonpath='{range .items[?(@.spec.driver=="dra.net")]}{.spec.nodeName}{"\n"}{end}' \
  | sort -u | grep -c .)" -eq 4 ] || { echo "FAIL: expected a dra.net slice on each of 4 workers (re-apply, see below)"; pre=; }
[ "$(kubectl get resourceclaim -A -o name | grep -c .)" -eq 0 ] || { echo "FAIL: leftover ResourceClaim"; pre=; }
kubectl get deviceclass mlnx-cx9 >/dev/null 2>&1 || { echo "FAIL: DeviceClass mlnx-cx9 missing"; pre=; }
[ -n "$pre" ] && kubectl apply -f examples/tas-dranet/workload/tas-dranet-oversize.yaml

# Wait up to 60s for a FailedScheduling event for one of THIS run's pods. Matching
# on pod UID ignores events left over from an earlier run of the same pod names.
uids=$(kubectl get pods -l app=train-big -o jsonpath='{range .items[*]}{.metadata.uid}{"\n"}{end}')
seen=
for i in $(seq 30); do
  if [ -n "$uids" ] && kubectl get events --field-selector reason=FailedScheduling \
       -o jsonpath='{range .items[*]}{.involvedObject.uid}{"\n"}{end}' | grep -qxFf <(echo "$uids"); then
    seen=1; break
  fi
  sleep 2
done

# Hold for a bounded period, then check that no pod was bound to a node.
sleep 20
kubectl get pods -l app=train-big \
  -o custom-columns=NAME:.metadata.name,NODE:.spec.nodeName,PHASE:.status.phase
pods=$(kubectl get pods -l app=train-big --no-headers | grep -c .)
bound=$(kubectl get pods -l app=train-big -o jsonpath='{.items[*].spec.nodeName}')

# Single verdict; anything missing is a FAIL, never a silent pass.
[ -n "$pre" ] && [ "$pods" -eq 5 ] && [ -n "$seen" ] && [ -z "$bound" ] \
  && echo "PASS: gang rejected, no pod scheduled" \
  || echo "FAIL: pre=$pre pods=$pods rejection_event=${seen:-none} bound='$bound'"

kubectl delete -f examples/tas-dranet/workload/tas-dranet-oversize.yaml --ignore-not-found
```

Last run (2026-12-15, `kindest/node:v1.37.0`, Topograph chart 1.2.0): the four
`train-*` pods landed on `tas-lab-worker` and `tas-lab-worker2` with four
allocated claims, the `PodGroup` and pods carried the constraint and
`schedulingGroup`, and the oversize test printed `PASS: gang rejected, no pod
scheduled` with all preconditions held.

What this does and does not show:
- It shows Topograph writing the labels and the `PodGroup` constraint keeping the
  gang in one NVLink domain, with each pod's claim allocated from the fake slices.
- No `dra.net` kubelet plugin runs, so the pods are scheduled and their claims
  allocated, but they stay `ContainerCreating`. Check placement, not readiness.
- It is not evidence for real fabric accuracy or NIC injection; that needs
  hardware.
- Do not apply the fake slices on a cluster that runs the real DRANET.
- Kubelet deletes every `ResourceSlice` for its node once, when it starts, and
  no `dra.net` driver registers on Kind to publish them again. Restarting a Kind
  node, Docker or the host removes the fake slices while the Helm release still
  shows installed, and the demo gang stays `Pending`. Re-applying the manifest
  restores them (the wipe does not recur until the next kubelet start); then
  rerun the slice precondition:

  ```shell
  kubectl apply -f examples/tas-dranet/components/tas-dranet-sim/manifests/fake-resourceslices.yaml
  kubectl get resourceslice
  ```
- The `test` provider reads a model built into the image; `tas-lab-multitier.yaml`
  is in the Topograph 1.3.0 source tree (`tests/models/`) that AICR pins, and the
  run recorded above used it from the published image. The node names are fixed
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
or Workload Identity); for InfiniBand on Kubernetes, `infiniband-k8s` needs no
credentials but needs a privileged node-data-broker and makes the chart grant
the Topograph API server's ServiceAccount cluster-wide `pods/exec` `create`, so
a compromised Topograph pod could exec into any pod. With
`accelerator.source: nvidia-smi` the chart also grants it to the privileged
node-data-broker's ServiceAccount on every accelerated node, so a compromised GPU
node's token could do the same. `infiniband-bm` is not an
option for this leaf: it runs `pdsh -R ssh ... sudo ibnetdiscover` from the
Topograph pod, so it needs SSH keys with passwordless sudo on every node, and
the stock image has no `pdsh`. Topograph 1.3.0 has no
UFM provider. On EKS/GKE `k8s-node-labels` needs no credentials. Supply
credentials from a Secret or workload identity; never commit them. On rail-optimized fabrics confirm
tier 0 is a leaf group before using it as the topology key.

## Limits

- The `PodGroup`, `schedulingGroup` and `ResourceClaimTemplate` shapes in the
  demo follow the DRANET guide and were applied to a Kubernetes 1.37 Kind cluster
  by the walkthrough above, whose placement and enforcement checks passed. They
  have not been applied on hardware. The image is an unpinned placeholder.
- Not validated on hardware yet; do not promote to the public catalog before
  the issue's success criteria are met.
- Labels are written asynchronously, so the Topograph health check asserts
  Deployments, not labels.
- The overlay requires Kubernetes `>= 1.37.0`. The `PodGroup` topology
  constraint is alpha (KEP-5732) and needs the `GenericWorkload` and
  `TopologyAwareWorkloadScheduling` feature gates and
  `scheduling.k8s.io/v1beta1`; the recipe does not verify the gates. Which
  components need which gate, and what each missing one does, is under
  [Use](#use). A `PodGroup` has one constraint, and it is a requirement, not a
  preference.
- The domain label describes the node's NVLink domain, not its switch position or each NIC's rail.
- `provider: dra` is untested against this base. Whether the pre-release Vera
  Rubin driver exposes `nvidia.com/gpu.clique` to GPU Feature Discovery is
  unchecked; confirm the labels as described above.
