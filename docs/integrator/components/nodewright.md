# Nodewright

Nodewright and nodewright-customizations are two halves of the integration. [Nodewright](https://github.com/NVIDIA/nodewright) is a Kubernetes Operator that applies [nodewright packages](https://github.com/NVIDIA/nodewright-packages) with consistent, repeatable, and tested lifecycles within a cluster. Nodewright-customizations are instances of the [NodeWright Custom Resource](https://github.com/NVIDIA/nodewright/blob/main/chart/templates/nodewright-crd.yaml) (`nodewright.nvidia.com/v1alpha1`) that define one or more nodewright packages to deploy. Operator v0.18.0 renamed the kind from `Skyhook`, and AICR's manifests now declare `NodeWright`; the registry pins v0.22.0. On a cluster that predates the rename the operator mirrors each legacy Skyhook into a NodeWright of the same name and writes status only on the NodeWright, so applying these manifests adopts the mirrored object rather than creating a second one. The legacy kind is read-only from v0.18.0 on: its admission webhook rejects any spec, `pause` or `disable` change, which is why the manifests moved. See the [upstream migration guide](https://github.com/NVIDIA/nodewright/blob/main/docs/getting-started/migration.md).

The registry default namespace is `nodewright`. A deployment made before that moved still runs in `skyhook`, and Helm cannot relocate a release, so pass `aicr recipe --inherit-from <prior recipe or bundle> --inherit=namespace` to keep it where it is while using the new release's chart, source, manifests and object names; the health-check assertions follow the inherited namespace. These packages were selected to provide two main functions:
1. Optimize a node for inference or training workloads via grub, sysctl and systemd service settings.
2. Be able to install all of the necessary software to bring a vanilla Kubernetes node to the AICR spec.

On CoreWeave Kubernetes Service (CKS), a worker with a RAM-backed root can lose installed packages and host configuration on reboot. The CKS recipes enable `controllerManager.manager.env.reapplyOnReboot` so NodeWright reapplies the packages that select the rebooted worker.

## References

1. [Nodewright documentation](https://github.com/NVIDIA/nodewright/blob/main/docs)

## Optimizer

Uses tuned to apply a sequence of profiles to optimize primarily grub and sysctl settings. Your mileage may vary depending on the particulars of the virtualization if not running baremetal.

Package: [nvidia-tuned](https://github.com/NVIDIA/nodewright-packages/tree/main/nvidia-tuned)

Configuration [documentation](https://github.com/NVIDIA/nodewright-packages/tree/main/nvidia-tuned#usage):

A full configuration supplies: `intent`, `accelerator`, `service`. A minimal configuration is just `accelerator`
```
configMap:
    intent: inference
    accelerator: h100
    service: eks
```

Supported accelerators: see the generated table below.

Integration notes:
  * If you provide a service it MUST exist in the [profiles service directory](https://github.com/NVIDIA/nodewright-packages/tree/main/nvidia-tuned/profiles/service)
  * If you are integrating a new service beware that even tested paths may not fully work due to limitations in that service. For example you will notice that `eks` has overrides to remove setting `kernel.sched_latency_ns` and `kernel.sched_min_granularity_ns` as these are not available on AWS kernels. They cannot fail silently as the package will test to make sure the changes asked for actually happens and error if it does not.

### Secondary optimizer

A second, more stripped down, optimizer is available for operating systems that are mostly read only such as GKE's ContainerOptimizedOS. In this case the [nvidia-tuning-gke](https://github.com/NVIDIA/nodewright-packages/tree/main/nvidia-tuning-gke) is available to directly perform sysctl writes. Also note the change in Nodewright configuration to write to a different directory tree in order to have a writable FS and to re-apply changes every boot: [recipes/overlays/gke-cos.yaml](https://github.com/NVIDIA/aicr/blob/main/recipes/overlays/gke-cos.yaml#L274)
```
    - name: nodewright-operator
      type: Helm
      overrides:
        controllerManager:
          manager:
            env:
              # GKE COS has a read-only rootfs, so we need to use a different directory
              # /etc is stateless so better represents the flag and history on reboot
              copyDirRoot: /etc/nodewright
              # Because what nodewright does is generally on /etc we need to reapply on reboot
              reapplyOnReboot: "true"
```

### Versioning and extension notes

Both of these packages (nvidia-tuned and nvidia-tuning-gke) extend other nodewright packages (tuned and tuning) and as such could directly use those and provide the configuration via configmaps. The choice was made to go with specific versioned packages in order to provide a more clear path for upgrades and understanding differences. However, the base packages are still useful to quickly iterate on configurations without requiring new versions of the extended packages used in AICR.

## Setup

Uses a set of bash scripts to do the necessary actions to bring an ubuntu worker to the desired AICR spec.

Package: [nvidia-setup](https://github.com/NVIDIA/nodewright-packages/blob/main/nvidia-setup)

See the [Tuning status](#tuning-and-setup) table below for the current service + accelerator coverage. Each service must be added explicitly; the documentation for how to make this update is in the [nvidia-setup README](https://github.com/NVIDIA/nodewright-packages/tree/main/nvidia-setup).

The [version overview](https://github.com/NVIDIA/nodewright-packages/blob/main/nvidia-setup/VERSION_OVERVIEW.md) has all of the information about what each version for a service + accelerator pair will install or configure.

## Manifests

### Tuning and Setup

Tuning are typically alterations to sysctl, kernel boot parameters and service drop ins to make the system better optimized for AI workloads.

Setup generally is any configuration needed to make AI workloads work in that service that is not already provided by that service. In EKS for example this is kernel and EFA installation. For BCM it is symlinks to support gpu operator.

Every AKS recipe also carries a second NodeWright CR, `toolkit-hardening` (`toolkit-hardening-aks.yaml`), which runs `nvidia-setup` as `aks-any` to set the NVIDIA container toolkit device-isolation keys on every GPU node. It declares no interrupt. The `aks *` row below is that CR; the AKS accelerator rows describe the `tuning` CR beside it. See [AKS GPU setup](../aks-gpu-setup.md#gpu-driver-setup).

Every OKE recipe carries the same `toolkit-hardening` CR from `toolkit-hardening-oke.yaml`, running `nvidia-setup` as `oci-any` on every node OKE labels `nvidia.com/gpu=true`. The OKE rows below without a tuning package are that CR; the `oke gb300` row describes the GB300 `tuning` CR beside it. See [OKE GPU setup](../oke-gpu-setup.md).

The table below is generated from the recipes by `make tuning-docs` — **do not edit it by hand**. **Setup** and **Tuning** are the pinned nodewright package versions applied for each service + accelerator. **Profile** is the tuning profile accelerator when it differs from the selected accelerator (for example, `h200` and `a100` nodes use the `h100` profile), and `-` when identical. The `rke2` / `vera-rubin-nvl72` row is the one exception to "identical": the recipe selects that accelerator's own profile, which the tuning package publishes under an earlier Vera Rubin identifier. In the **Setup** and **Tuning** columns, `-` means no such package is applied for that service + accelerator. `*` means the recipe pins no value for that dimension.

{/* BEGIN AICR-TUNING */}

| Service | Accelerator      | Profile | Setup               | Tuning                  |
|---------|------------------|---------|---------------------|-------------------------|
| aks     | *                | -       | nvidia-setup 0.10.0 | -                       |
| aks     | a100             | h100    | nvidia-setup 0.11.0 | nvidia-tuned 0.11.1     |
| aks     | h100             | -       | nvidia-setup 0.11.0 | nvidia-tuned 0.11.1     |
| bcm     | *                | h100    | nvidia-setup 0.3.0  | -                       |
| bcm     | h100             | -       | nvidia-setup 0.3.0  | -                       |
| eks     | a100             | h100    | nvidia-setup 0.11.0 | nvidia-tuned 0.11.1     |
| eks     | gb200            | -       | nvidia-setup 0.11.0 | nvidia-tuned 0.11.1     |
| eks     | gb300            | -       | nvidia-setup 0.11.0 | nvidia-tuned 0.11.1     |
| eks     | h100             | -       | nvidia-setup 0.11.0 | nvidia-tuned 0.11.1     |
| eks     | h200             | h100    | nvidia-setup 0.11.0 | nvidia-tuned 0.11.1     |
| eks     | rtx-pro-6000     | generic | -                   | nvidia-tuned 0.11.0     |
| generic | gb300            | -       | -                   | nvidia-tuned 0.11.0     |
| gke     | a100             | h100    | -                   | nvidia-tuning-gke 0.1.2 |
| gke     | b200             | -       | -                   | nvidia-tuning-gke 0.1.2 |
| gke     | gb200            | -       | -                   | nvidia-tuning-gke 0.1.2 |
| gke     | gb300            | gb200   | -                   | nvidia-tuning-gke 0.1.2 |
| gke     | h100             | -       | -                   | nvidia-tuning-gke 0.1.2 |
| mistral | gb300            | -       | -                   | nvidia-tuned 0.11.0     |
| oke     | a100             | -       | nvidia-setup 0.10.0 | -                       |
| oke     | gb200            | -       | nvidia-setup 0.10.0 | -                       |
| oke     | gb300            | -       | -                   | nvidia-tuned 0.11.2     |
| oke     | l40s             | -       | nvidia-setup 0.10.0 | -                       |
| rke2    | *                | generic | -                   | nvidia-tuned 0.11.0     |
| rke2    | vera-rubin-nvl72 | -       | -                   | nvidia-tuned 0.11.0     |

{/* END AICR-TUNING */}

Note: the generated table lists the packages *pinned in the manifests* and
cannot see per-recipe value gates. The `aks` rows list `nvidia-tuned`,
but AKS recipes disable it by default via `nodewright-customizations`
`tuningEnabled: false` under the Azure-managed driver profile; see
[AKS GPU setup](../aks-gpu-setup.md#infiniband-rdma-host-setup-nodewright)
for the rationale and re-enable path.

On EKS, `nvidia-setup` supports Ubuntu 24.04 only; on any other OS or release,
setup fails on the node. A recipe generated without `--os` does not record that
requirement, so `aicr recipe` and `aicr validate` accept other nodes. `aicr bundle`
then warns with code `NODEWRIGHT_SETUP_OS_UNPINNED`:

- If the GPU nodes run Ubuntu 24.04, generate the recipe with `--os ubuntu`. The
  recipe then requires that release, and the warning goes away. If you generate
  with `--snapshot` and the snapshot has no OS data, that command fails, because
  the requirement cannot be checked. Take a new snapshot on a GPU node, or
  generate without `--snapshot`.
- Otherwise, disable the component with
  `--set nodewright-customizations:enabled=false` and set up the hosts another
  way.

The `eks` rows likewise do not apply to the `os=amazonlinux` leaves
(`*-eks-amazonlinux-inference` and `h100-eks-amazonlinux-inference-dynamo`).
Those leaves disable `nodewright-customizations` entirely (`enabled: false`),
so no setup or tuning package is rendered and host setup and tuning must come
from the AMI. That includes the container toolkit's device-isolation keys: set
them through the node's `NodeConfig` (`spec.nvidiaContainerRuntime.config`), as
described in [EKS AL2023 Container Toolkit Device
Isolation](../../user/component-catalog.md#eks-al2023-container-toolkit-device-isolation).

The `tuningEnabled` gate (default `true`; only an explicit `false` disables)
applies uniformly across the tuning manifests: on the shared `tuning.yaml` it
omits the `nvidia-tuned` package while `nvidia-setup` keeps running, and on the
single-package manifests (`tuning-gke.yaml`, `tuning-generic.yaml`,
`tuning-gb300.yaml`) it suppresses the whole tuning CR, since the tuning
package is that CR's only content. On `tuning-rke2.yaml` it does the same
unless the RDMA package below is enabled. On `tuning-oke-gb300.yaml` it drops
`nvidia-tuned` and keeps the CR with the CRI-O package described below. That
also drops the RDMA VF gate, and nothing else on OKE GB300 holds kubelet for
the VFs: with tuning off, the host image must provide that hold, or the SR-IOV
device plugin can scan before the VFs settle and advertise fewer
`nvidia.com/mlnxnics` than the node has. No recipe sets it outside AKS today,
so default renderings are unchanged elsewhere.

On SUSE nodes, the `nvidia-tuned` bootloader step that `tuning-rke2.yaml`
enables runs only on SLES or openSUSE Leap whose `/etc/sysconfig/bootloader`
sets `LOADER_TYPE` to `grub2` or `grub2-efi`. It fails on other SUSE variants
such as SLE Micro, on a node with no `LOADER_TYPE`, and on `grub2-bls` or
`systemd-boot`, because those loaders build the kernel command line from boot
entries that tuned does not write. Upstream verifies the step on SLES 15 SP7
and 16.0. Check a node with `grep LOADER_TYPE /etc/sysconfig/bootloader`.

No AICR value reaches the `nvidia-tuned` package env: `tuning-rke2.yaml` sets
it in the manifest, on the one `tuning` CR that selects every accelerated
node, and an edit to the live CR is reverted on the next upgrade or sync. To
turn the step off, put a same-path copy of
`components/nodewright-customizations/manifests/tuning-rke2.yaml` with
`CONFIGURE_BOOTLOADER=false` added to that env in a `--data` directory (see
[Precedence rules](../data-extension.md#precedence-rules)), which also needs
the [minimal `registry.yaml`](../data-extension.md#registryyaml-is-required).
Pass that `--data` to `aicr recipe` and to every command that reads the
recipe it writes (`aicr validate` and `aicr bundle`, and `aicr query` or
`aicr mirror list` if you use them): each reads manifests from the catalog it
is given, not from the recipe. Set the kernel
arguments by another route. The setting applies to every node the CR selects,
so it also turns the step off on nodes that meet the conditions above. The copy replaces
the whole manifest, including the `nvidia-tuned` version and digest, so later
AICR changes to it do not reach your bundles: copy it again from each AICR
release you upgrade to and re-add the setting. A bundle built with `--data`
verifies at most at `attested`, so `aicr verify --min-trust-level verified`
rejects it (see [Trust Levels](../../user/artifact-verification.md#trust-levels)).
Otherwise, use an image that meets the conditions. See the [nvidia-tuned 0.11.0
README](https://github.com/NVIDIA/nodewright-packages/blob/cdd6977221e4196d77ebaa8b71429994c7986acb/nvidia-tuned/README.md).

`tuning-rke2.yaml` also carries an optional `rdma-netns-exclusive` package,
gated by `rdmaNetnsExclusive` (default `false`; only an explicit `true`
enables). It persists the host RDMA exclusive network-namespace mode
(`ib_core netns_mode=0`) that `dranet` relies on, and the Vera Rubin NVL72 RKE2 recipes
enable it. It lives in the tuning CR rather than its own CR so that one
`interruptionBudget` bounds every reboot, and nodewright coalesces the two
packages' reboots into one per node
([#2572](https://github.com/NVIDIA/aicr/issues/2572)). The two gates are
independent: `tuningEnabled=false` on a Vera Rubin NVL72 recipe drops `nvidia-tuned` but
keeps the CR with the RDMA package, and the CR is suppressed only when both
packages are off. `--set nodewrightcustomizations:rdmaNetnsExclusive=false`
drops the RDMA package from the CR but does not restore shared mode on nodes
that already have it: the package has no uninstall step, so that takes
removing `/etc/modprobe.d/dranet-rdma-netns-exclusive.conf` and a reboot.

`tuning-oke-gb300.yaml` (OKE GB300) carries a `crio-multus-default-network`
package ahead of `nvidia-tuned`. It writes
`/etc/crio/crio.conf.d/99-cni-default-network.conf`, which sets
`cni_default_network = "multus-cni-network"` so CRI-O waits for Multus before
starting pods, and restarts CRI-O. `nvidia-tuned` runs there with
`service: oci`, which takes the OCI GB300 profile and a reboot; its RDMA VF
gate holds kubelet until the VFs have their driver bound and have stopped
changing, so the SR-IOV device plugin's one-time scan sees all of them. Its
DOCA Spectrum-X congestion control is set off with `spcx_cc: "off"`, because
Oracle Cloud Agent 1.64 runs congestion control on the rails itself. With
`--set nodewrightcustomizations:spcxCC=on`, `nvidia-tuned` (0.11.0 or later)
defers to OCA's units when they are running, and otherwise runs congestion
control itself, which fails on NICs whose firmware lacks
`USER_PROGRAMMABLE_CC`. The CRI-O package has no uninstall step. Before
removing `network-operator` or disabling this component, delete the CRI-O
drop-in and restart CRI-O on each node, or CRI-O keeps waiting for a Multus
network that no longer exists and the node stays not ready.

Nodes tuned by a bundle that predates `nvidia-tuned` 0.11.2 also carry an
`rdma-vfs-settled` unit, which Nodewright does not remove on upgrade. It holds
kubelet for about 15 seconds on every boot after `nvidia-tuned`'s gate has
already released. Once `nvidia-tuned` 0.11.2 has completed on a node, remove
it there:

```shell
systemctl disable rdma-vfs-settled.service
rm /etc/systemd/system/rdma-vfs-settled.service /usr/local/sbin/wait-rdma-vfs-settled.sh
systemctl daemon-reload
```

The tuning CR is a normal release-managed resource (no Helm hooks), so once
its gates leave no package to render (`tuningEnabled=false`, plus
`rdmaNetnsExclusive` off on `tuning-rke2.yaml`) it is retracted on all
deployers — under Helm/Argo (which already stripped the hooks at bundle time) and under
Flux (where a hook resource would otherwise have been orphaned on the flip,
since `before-hook-creation` never fires when the CR leaves the render).
Ordering after the Skyhook CRD install is handled by component dependency
ordering (`nodewright-customizations` depends on `nodewright-operator`), not an
intra-release hook.

With `argocd` and `argocd-helm`, set the gates when you build the bundle and
publish the new bundle. The `nodewright-customizations` Application stays, with
an empty chart and `allowEmpty: true`, which lets Argo CD prune the CR. Until
the parent Application has synced that setting, the child can report
`auto-sync will wipe out all resources`. Argo CD tries again at its next refresh
of the child, within about three minutes by default. If periodic reconciliation
is turned off (`timeout.reconciliation: 0`), refresh the parent yourself and,
once it has synced, the child.

`enabled: false`, the only gate that suppresses the CR on
`tuning-oke-gb300.yaml`, instead drops the whole component from the bundle. That
does not retract the CR on every deployer. With `helm` and `helmfile` it stays
until you uninstall the `nodewright-customizations` release. With Argo CD it
stays unless the installed bundle was built with `--argocd-cascade-delete`.

One-time Flux migration: a cluster that was **already** running a pre-hook-removal
bundle created the `tuning` Skyhook as a Helm hook (outside the release
lifecycle). The first upgrade to a bundle carrying this change must keep
`tuningEnabled=true` so Helm adopts the now-managed CR into the release; only
then does a later upgrade with `tuningEnabled=false` prune it. If the first
upgrade *both* removes the hooks *and* sets `tuningEnabled=false`, nothing
renders for Helm to adopt and the legacy hook-created Skyhook is left behind —
delete it explicitly in that case (`kubectl delete skyhook tuning -n skyhook`).
Helm/Argo clusters are unaffected (they never created it as a hook).

Readiness: the deployment validator's Go check requires every CR the recipe
renders to be complete by name, reading `NodeWright` and falling back to the
legacy `Skyhook` on operators older than v0.18.0, and requires every node to
have shed the operator's runtime-required taint. The taint is read from the
operator Deployment's `RUNTIME_REQUIRED_TAINT` env, so a `--workload-gate`
value passed at bundle time is what the gate waits on, together with the legacy
`skyhook.nvidia.com=runtime-required:NoSchedule` the operator still removes
during its deprecation window. That check derives its expected names from the
effective values, rendered by `aicr validate` from the selected catalog, so a
CR the values suppress is never waited on.

Failed package pods: from v0.18.0, nodewright runs each package stage as a Job
and keeps the stage's first and latest failed attempts for their logs, even after
a retry succeeds. They go when the Job's TTL expires, by default one hour after the
stage succeeds, so `Failed` package pods in the operator's namespace are expected
after a retry. The operator health check ignores them, identifying them by the
`nodewright.nvidia.com/package` label. A stage that never succeeds keeps its CR
from completing, which fails the readiness checks for the CRs a recipe ships. A
CR you apply yourself is not covered, so check its status directly.

Value-gated readiness: the chainsaw health check asserts a `NodeWright` CR
reaches `status.status: complete` and cannot read effective values itself.
`aicr validate` renders the recipe's manifests with those values from the
selected catalog before the validator Jobs run, and the deployment validator
suppresses the assert only when they produce no CR at all — `tuningEnabled: false` on a
`tuning-gke.yaml`/`tuning-generic.yaml`/`tuning-gb300.yaml` recipe (or on a
`tuning-rke2.yaml` recipe without `rdmaNetnsExclusive`), or `enabled: false`
anywhere, including `tuning-oke-gb300.yaml`, whose CR otherwise always renders
— so a deliberately untuned cluster passes
rather than failing on an intentionally absent CR
([#1844](https://github.com/NVIDIA/aicr/issues/1844)). When a CR does render,
completion is still required. The suppression is fail-closed: a render, read or
discovery error propagates instead of being read as "nothing to assert". (AKS
is unaffected by `tuningEnabled: false`: its `tuning` CR still renders with the
`nvidia-setup` packages.)

Workload-gate taint key: operator v0.18.0 changed the chart default
`runtimeRequiredTaint` from `skyhook.nvidia.com=runtime-required:NoSchedule`
to `nodewright.nvidia.com=runtime-required:NoSchedule`. The operator recognizes
both through v0.22.x (tolerates, removes on completion, never double-taints)
and drops the legacy key in v0.23.0, but auto-taints newly joined nodes with
the configured key only. The key must have no DNS prefix and be at most 53
characters, since it names the `nodewright.nvidia.com/autoTaint_<key>` node
annotation; `aicr bundle` rejects any other key, which operator v0.20.0 refuses
to start on. Node pools that
pre-taint with the legacy key should pass
`--workload-gate skyhook.nvidia.com=runtime-required:NoSchedule` to
`aicr bundle` so the cluster carries a single key.

See [recipes/components/nodewright-customizations/manifests](https://github.com/NVIDIA/aicr/blob/main/recipes/components/nodewright-customizations/manifests) for the specifics on packages and their configuration.

### Rollout pacing

Every reboot-carrying tuning manifest (`tuning.yaml`, `tuning-gb300.yaml`,
`tuning-generic.yaml`, `tuning-rke2.yaml`, `tuning-oke-gb300.yaml`) pins
`spec.interruptionBudget.count: 1`, so nodewright reboots one matched node at a
time.

The budget is load-bearing, not a style preference. An omitted
`interruptionBudget` is not "unset": the operator's
`createLegacyDefaultCompartment` substitutes `percent: 100`, so the whole
matched GPU fleet reboots together. Nothing confines a generated bundle to
build time — it can be applied to a cluster already running work — so the safe
value has to be the default.

`count: 1` costs N x (reboot time) to converge, and `runtimeRequired: true`
keeps workloads gated on the last node for the whole rollout. On an **initial
cluster build**, before any workload has landed, that serialization buys
nothing. Two equivalent ways to opt out of it for bringup:

- Delete the `interruptionBudget` block from the rendered CR, or
- set `percent: 100`, which reproduces the pre-budget behavior exactly (`count`
  and `percent` are mutually exclusive — set one or the other, never both).

Restore the budget before the cluster starts taking work.

### GB300 host kernel granule

`nvidia-gb300-performance` sizes its hugepage pools for a 64k-page ARM64 kernel
(2M + 512M, and no 1G — a 64k granule has no PUD level). On EKS,
`nvidia-setup-kernel` installs the pinned 64k kernel, so profile and host agree
by construction.

On `--service generic` and `--service mistral` there is no `nvidia-setup` to pin
one: it dispatches on `<service>-<accelerator>` and ships no `generic-*` or
`mistral-*` config, so a bare-metal GB300 node takes its kernel from the host
image. A **64k-granule host kernel is the
recommended image** there.

A 4k-granule kernel is not fatal. Linux rejects the invalid `hugepagesz=512M`
clause and silently drops the `hugepages=` count paired with it, so the node
boots and runs — it just comes up without the pool the profile intended, at
reduced performance. `aicr bundle` emits `CheckGB300HostKernelGranule` at
`severity: info` for that combination, so the tradeoff is visible at generation
time rather than only in a manifest comment.

### Tuning-gke

A GKE + Container Optimized OS (COS) specific tuning that only sets some of the sysctl settings and does NOT require any interrupts due to being able to configure seamlessly while workloads are running.

See [recipes/components/nodewright-customizations/manifests/tuning-gke.yaml](https://github.com/NVIDIA/aicr/blob/main/recipes/components/nodewright-customizations/manifests/tuning-gke.yaml)

### No-op

A no-op package may be used as a place holder until a full package suite can be tested. See [recipes/components/nodewright-customizations/manifests/no-op.yaml](https://github.com/NVIDIA/aicr/blob/main/recipes/components/nodewright-customizations/manifests/no-op.yaml)
