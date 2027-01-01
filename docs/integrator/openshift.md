# OpenShift Deployment

## Overview

The **OpenShift deployment** models each OCP operator as two in-tree local Helm charts, following a two-phase lifecycle per component:

1. **Phase 1 — OLM chart (`*-ocp-olm`):** A local Helm chart whose templates contain the OLM resources (Namespace, OperatorGroup, Subscription). Values control channel, version, approval strategy, and source catalog. A readiness gate ensures the operator CSV reaches `Succeeded` before the next phase deploys.

2. **Phase 2 — CR chart (`*-ocp`):** A local Helm chart whose templates contain the operator's Custom Resource (e.g., `ClusterPolicy`, `NodeFeatureDiscovery`, `NicClusterPolicy`). Values control the CR spec. Applied after Phase 1 completes via `dependencyRefs`.

Every OCP-managed operator follows this same two-phase pattern. As additional operators are added to the OCP overlay, each one is modeled as an `*-ocp-olm` / `*-ocp` pair — no new deployment mechanisms are introduced.

### Kubernetes Version Compatibility

OCP recipes constrain `K8s.server.version` to `>= 1.33`, the catalog-wide floor, which also clears the `nvidia-dra-driver-gpu-ocp` chart's `kubeVersion: '>=1.32.0-0'` requirement. Since OpenShift ships Kubernetes roughly one minor behind upstream per release:

| OCP version | Kubernetes version | Supported |
|---|---|---|
| 4.16 - 4.19 | 1.29 - 1.32 | No |
| 4.20+ | 1.33+ | Yes |

**OCP recipes require OpenShift 4.20 or later.** On an earlier release, `aicr validate` fails the recipe's Kubernetes constraint before any validation phase runs. `aicr bundle` does not check it, so in the workflow below, which generates the recipe from criteria, nothing stops `helm install` on an earlier release: check the cluster version before you deploy. See [issue #1818](https://github.com/NVIDIA/aicr/issues/1818).

### Why Helm?

AICR's entire generation pipeline — recipe resolution, value overrides, bundle rendering, and deployer integration — is built on Helm as its universal packaging format. Rather than introducing a separate OLM-specific code path, the OpenShift support models OLM resources (Subscriptions, OperatorGroups) and operator Custom Resources as standard in-tree Helm chart templates. This means OCP components benefit from the same overlay system, `--set` value overrides, readiness hooks, and deployer support that every other AICR-managed component uses — without any OLM-specific adapter or deployment logic.

Helm is the packaging and rendering layer, not a runtime requirement. OpenShift environments that do not use Helm in their deployment pipelines can run `helm template` on any emitted chart folder to produce plain Kubernetes YAML with all values fully resolved. The resulting manifests are suitable for direct application via `oc apply -f` or ingestion into any manifest-based pipeline. This applies equally to Argo CD deployer output. The generated `Application` CRs can be rendered into static manifests the same way, allowing teams to adopt AICR's validated configurations without changing their existing GitOps tooling. When your own root Application applies the rendered output of an `argocd-helm` bundle, render it with `--set deployer.includeRootApp=false`, so the output holds only the child Applications. If your root already applied the bundled parent, first remove it as [Upgrading an argocd-helm bundle](../user/cli-reference.md#upgrading-an-argocd-helm-bundle) shows.

### Two-Phase Architecture

The Subscription (Phase 1) and the Custom Resource (Phase 2) follow independent lifecycles: the Subscription bootstraps the operator environment while the CR acts as the ongoing trigger for the operator to provision and manage the workload. This separation creates two distinct operational flows — one for the operator installation and one for the workload configuration.

When `--readiness-hooks` is enabled, a readiness gate is inserted between the two phases. Helm waits for the gate's Chainsaw assertions to pass before the CR chart is applied; see [Readiness Gates](#readiness-gates) for what they check:

```text
Phase 1 (OLM)         Readiness Gate              Phase 2 (CR)
┌─────────────────┐    ┌──────────────────────┐    ┌──────────────────┐
│ OperatorGroup   │    │ CSV phase=Succeeded  │    │ Custom Resource  │
│ Subscription    │───▶│                      │───▶│ (operator CR)    │
└─────────────────┘    └──────────────────────┘    └──────────────────┘
     install.sh         install.sh --wait            install.sh
                        --timeout
```

### OLM Architecture

The Operator Lifecycle Manager provides a declarative approach to managing operator lifecycles:

- **CatalogSource**: Defines the operator registry (Red Hat Certified Operators, Community Operators, etc.)
- **Subscription**: Requests installation of an operator from a catalog
- **InstallPlan**: The operator resources (CSV, CRDs, etc.) to install, approved automatically or, under Manual approval, by hand
- **ClusterServiceVersion (CSV)**: Describes the operator and its resource requirements
- **Custom Resources (CRs)**: User-defined configurations that the operator reconciles

**OpenShift-Specific Constraints:**

- **Certified Operators**: OCP components use Red Hat-certified operator catalogs (`certified-operators`, `redhat-operators`) when available
- **Security Context Constraints (SCC)**: Operators may require privileged access for driver installation
- **Entitlement**: RHEL-based driver builds may require Red Hat entitlement ConfigMaps
- **Version Alignment**: Operator channel versions must align with OpenShift Container Platform (OCP) version. The GPU Operator Subscription tracks the certified `v26.7` channel, which is published for OCP 4.18 through 4.22.
- **Pinned operators wait for approval**: the GPU Operator, cert-manager and Network Operator Subscriptions pin an exact CSV with Manual approval, and so does NFD's when the bundle pins it with `openshiftVersion` or `subscription.startingCSV`, so their first install and every later upgrade wait for an approved InstallPlan. See [Operator Version Pinning](#operator-version-pinning).
- **Channel changes upgrade in place**: Subscriptions under Automatic approval (NFD, unless pinned) upgrade the running operator as soon as a redeployed bundle moves their channel.

### Operator Version Pinning

Three OLM Subscriptions install an exact operator version (CSV) instead of whichever version heads their channel, so a fresh install approved as this guide describes gets the same operator, and the operand images its CSV lists (except the DCGM operands, which `gpu-operator-ocp` pins by digest whatever CSV is approved), on every cluster (#3660). NFD's does too when the bundle names the cluster's OpenShift release; see [NFD](#nfd). No AICR check verifies the installed CSV's version: the GPU Operator and cert-manager readiness gates accept any `Succeeded` CSV in their namespace, the Network Operator's and NFD's accept any `Succeeded` CSV of their own package, and a cluster already on another version, for example after an earlier Automatic install, keeps it while every deployer reports success. Confirm the installed CSV as [Existing installs](#existing-installs) describes.

| Component | Pinned CSV | Channel |
|---|---|---|
| `gpu-operator-ocp-olm` | `gpu-operator-certified.v26.7.3` | `v26.7` |
| `cert-manager-ocp-olm` | `cert-manager-operator.v1.20.1` | `stable-v1` |
| `network-operator-ocp-olm` | `nvidia-network-operator.v26.7.1` | `v26.7` |

The catalogs of every supported OpenShift release (4.20 to 4.22) carry all three CSVs in those channels. The values record the pin with the package, channel and catalog it was chosen for (`subscription.pin`). While `subscription.name`, `subscription.channel`, `subscription.source` and `subscription.sourceNamespace` match those, the Subscription sets `startingCSV` to the pin, or to `subscription.startingCSV` when that is set, and `installPlanApproval` defaults to `Manual`. `startingCSV` alone does not hold the version: under Automatic approval OLM installs it and then upgrades to the head of the channel. Manual approval stops that, and it also holds the first install until someone approves it.

The Network Operator pin fixes the operator and the images its CSV lists, but not the DOCA driver, RDMA shared device plugin and NV-IPAM images. The `NicClusterPolicy` from `network-operator-ocp` chooses those by tag in its values. A node pulls the DOCA driver at that tag plus a per-node `-<os><os-version>-<arch>` suffix, such as `-rhel9.6-amd64`. Only with `forcePrecompiled: true` does it need a kernel-specific precompiled tag instead. See [Mirroring the DOCA Driver Image](#mirroring-the-doca-driver-image) for how to have `aicr mirror list` name that tag, [Driver images](https://github.com/NVIDIA/aicr/blob/main/docs/user/container-images.md#driver-images) and [DOCA-OFED Driver Container Images](https://docs.nvidia.com/networking/display/kubernetes2671/advanced/images-sha256.html#doca-ofed-driver-container-images).

#### NFD

Red Hat builds NFD separately for each OpenShift release (`nfd.4.19…`, `nfd.4.22…`) and publishes a new build in each release's `stable` channel every one to three weeks, so no single CSV resolves on every supported release. `nfd-ocp-olm` therefore pins NFD only when the bundle names the cluster's OpenShift minor release:

```bash
aicr bundle -r recipe.yaml -o ./bundles --set nfdocpolm:openshiftVersion=4.20
```

The values carry one reviewed build per release (`subscription.pins`), each the head of that release's `stable` channel when it was chosen:

| `openshiftVersion` | Pinned CSV |
|---|---|
| `4.19` | `nfd.4.19.0-202611210346` |
| `4.20` | `nfd.4.20.0-202611210552` |
| `4.21` | `nfd.4.21.0-202611202020` |
| `4.22` | `nfd.4.22.0-202611210521` |

With `openshiftVersion` set, the Subscription sets `startingCSV` to that release's build, or to `subscription.startingCSV` when that is set, and `installPlanApproval` defaults to `Manual`, as for the other pinned operators. The pin applies to package `nfd` on channel `stable` from any catalog, including a mirrored one in `subscription.source`. While `subscription.startingCSV` is unset, `aicr bundle` fails instead of leaving NFD unpinned when `openshiftVersion` names a release with no pinned build, or when `subscription.name` or `subscription.channel` is overridden alongside it; set `subscription.startingCSV` to pin another build or package, and `openshiftVersion` is then not checked. The Flux deployer skips that bundle-time check for a component with a value passed to `--dynamic`; there, helm-controller fails the `nfd-ocp-olm` release when it renders it. A value that is not a release, such as `false` or `4.219`, fails the same way. `--set` reads `4.2` and `4.20` as the same number, so both select the 4.20 build; to match the release exactly as a string, pass it with `--set-json nfdocpolm:openshiftVersion='"4.20"'`. Name the release the cluster's catalog serves, as major.minor, and read it from that catalog rather than from the cluster version: during an OpenShift upgrade the cluster version already shows the target release while the catalog may still serve the previous release's builds. A build pinned for a release the catalog does not serve does not exist there, and the Subscription reports `ResolutionFailed`. The NFD channel head in the catalog the Subscription uses names the release:

```bash
CATALOG="redhat-operators"                # replace with subscription.source, if set
CATALOG_NAMESPACE="openshift-marketplace" # replace with subscription.sourceNamespace, if set
oc get packagemanifests -n "${CATALOG_NAMESPACE}" \
  -l catalog="${CATALOG}",catalog-namespace="${CATALOG_NAMESPACE}" --field-selector metadata.name=nfd \
  -o jsonpath='{.items[0].status.channels[?(@.name=="stable")].currentCSV}' | cut -d. -f2,3
```

Without `openshiftVersion` or `subscription.startingCSV`, NFD keeps following its channel, as in earlier releases: under Automatic approval by default, or, with `subscription.installPlanApproval` set to `Manual`, waiting for each InstallPlan, the first included, to be approved. A disconnected cluster's mirrored catalog must carry the pinned build itself, whether `openshiftVersion` or `subscription.startingCSV` chose it, not only the channel head.

#### Approving the install

OLM creates an InstallPlan for the pinned CSV and waits. Nothing that needs the operator's CRDs can succeed until the plan is approved and the CSV is installed, so deploy in stages:

1. Deploy the bundle. With `deploy.sh`, the first component whose resources need a pinned operator's CRDs fails, and the script stops there. With NFD pinned, that is `nfd-ocp`, before any other pinned Subscription exists: approve NFD with the steps below and run `deploy.sh` again. In the stock bundle, and in the next run, it is `cert-manager-ocp`: approve cert-manager and run `deploy.sh` again. That run creates the GPU Operator's and the Network Operator's Subscriptions and stops at `network-operator-ocp`, which deploys before `gpu-operator-ocp`; approve both operators and run it once more. `./deploy.sh --best-effort` instead continues past those failures, so one run creates every pinned Subscription; approve them all, then run `deploy.sh` again. With `--readiness-hooks`, each readiness gate waits for a `Succeeded` CSV, so approve the plan before the gate times out. The GPU Operator's gate can pass before approval: it accepts any `Succeeded` CSV in `gpu-operator`, and cert-manager installs for all namespaces, so unless CSV copying is disabled, OLM's copy of the cert-manager CSV there satisfies the gate, and `gpu-operator-ocp` fails on its missing CRD until you approve the GPU Operator plan. The Network Operator's and NFD's gates accept only the CSV OLM installed for their own package, so they wait for that operator's own plan.
2. Inspect the InstallPlan the Subscription references. Approve it only if it installs the pinned CSV, plus any dependency you expect:

   ```bash
   NAMESPACE="gpu-operator"              # or cert-manager-operator, nvidia-network-operator, openshift-nfd
   SUBSCRIPTION="gpu-operator-certified" # or openshift-cert-manager-operator, nvidia-network-operator, nfd
   PLAN="$(oc get subscription "${SUBSCRIPTION}" -n "${NAMESPACE}" -o jsonpath='{.status.installPlanRef.name}')"
   oc get installplan "${PLAN}" -n "${NAMESPACE}" -o jsonpath='{.spec.clusterServiceVersionNames}{"\n"}'
   ```

3. Approve it, then wait until the pinned CSV itself has `Succeeded`:

   ```bash
   PIN="gpu-operator-certified.v26.7.3"   # or cert-manager-operator.v1.20.1, nvidia-network-operator.v26.7.1, NFD's build
   oc patch installplan "${PLAN}" -n "${NAMESPACE}" --type merge -p '{"spec":{"approved":true}}'
   oc wait csv "${PIN}" -n "${NAMESPACE}" --for=create --timeout=5m
   oc wait csv "${PIN}" -n "${NAMESPACE}" --for=jsonpath='{.status.phase}'=Succeeded --timeout=10m
   ```

   Wait for the pinned CSV by name: no readiness gate checks the version, so a gate can pass on an older version of the operator, and the GPU Operator's gate, which accepts any `Succeeded` CSV in `gpu-operator`, can pass on cert-manager's copied CSV.

4. Continue the deployment: run `deploy.sh` again, or sync the failed Argo CD Applications as [Deployers](#deployers) describes. On Flux, `cert-manager-ocp`, `network-operator-ocp` and `gpu-operator-ocp`, and `nfd-ocp` when NFD is pinned, fail their first install until the plan is approved, and helm-controller retries a failed install only by uninstalling it, so they can stay failed after approval. Once the pinned CSV has `Succeeded`, run each failed `HelmRelease` again, for example `flux reconcile helmrelease gpu-operator-ocp -n flux-system --force` (substitute the bundle's `--flux-namespace`). Reconcile `nfd-ocp` first and `network-operator-ocp` before `gpu-operator-ocp`: the later releases depend on them, and `--force` does not bypass that dependency.

#### Later versions

Once the pin is installed, OLM holds the next version as another InstallPlan awaiting approval if the channel offers an eligible upgrade; `oc get installplan -n "${NAMESPACE}"` lists it with `APPROVED` `false`. When the pin is the channel head, no such plan appears until the catalog publishes a newer version. Leave any such plan unapproved to stay on the pin, but read it first: an in-channel upgrade can carry a security fix for the operator or for the operand images its CSV lists, except the DCGM operands: `gpu-operator-ocp` pins `dcgm` and `dcgm-exporter` by digest, so approving a plan does not move them until the pins change. Under Automatic approval a cluster picked that fix up on its own; a pinned cluster gets it only when someone approves the plan, and the deployers and readiness gates still report success meanwhile. Moving the pin alone leaves the plan pending: to take the fix and keep the bundle matching the installed version, update the pin and approve the matching plan. Check a pending plan against the operator's security advisories rather than leaving it unread.

To move to a new version, set the pin to the CSV that pending plan installs (`--set gpuoperatorocpolm:subscription.startingCSV=<CSV>`, or the `certmanagerocpolm`, `networkoperatorocpolm` or `nfdocpolm` key), redeploy, and approve the plan as above. OLM upgrades one step at a time along the operator's upgrade graph and never downgrades, so a new pin takes effect only when it is OLM's next step. If OLM offers a different version than the one you want, either pin and approve that version, or reinstall at the pin you want: stop the deployer from reconciling, delete the Subscription and its CSV, redeploy, approve, and resume reconciliation.

#### Changing the channel or turning the pin off

The pin belongs to its package, channel and catalog. Overriding any of them, for example with `--set gpuoperatorocpolm:subscription.channel=v25.10` or a mirrored catalog in `subscription.source`, drops the stock pin: the Subscription gets no `startingCSV` and, unless `installPlanApproval` is set, Automatic approval, so it follows the chosen channel as in earlier releases. To pin a version in the new channel, set `subscription.startingCSV` with it; approval then defaults to Manual. NFD's pins are chosen by `openshiftVersion` instead and keep applying to a mirrored catalog; [NFD](#nfd) describes the overrides that fail the bundle.

To follow the stock channel instead, set `installPlanApproval` to `Automatic`, for example `--set gpuoperatorocpolm:subscription.installPlanApproval=Automatic`. `startingCSV` then picks only the first version installed. OLM does not approve a plan created under Manual approval, so after switching, approve any plan still pending by hand, or delete it so OLM creates a new one.

#### Existing installs

Clusters installed with an earlier AICR release follow the channel under Automatic approval, so they may run a newer version than the pin, or be upgrading to one. Switching the Subscription to Manual does not withdraw an approval OLM already gave, so before deploying, check that no approved InstallPlan is still running, and the installed version:

```bash
NAMESPACE="gpu-operator"              # or cert-manager-operator, nvidia-network-operator, openshift-nfd
SUBSCRIPTION="gpu-operator-certified" # or openshift-cert-manager-operator, nvidia-network-operator, nfd
oc get installplan -n "${NAMESPACE}" \
  -o custom-columns=NAME:.metadata.name,CSV:.spec.clusterServiceVersionNames,APPROVED:.spec.approved,PHASE:.status.phase
oc get subscription "${SUBSCRIPTION}" -n "${NAMESPACE}" -o jsonpath='{.status.installedCSV}{"\n"}'
```

If a plan shows `APPROVED` `true` with a `PHASE` other than `Complete` or `Failed`, OLM is still installing it: wait for it to finish, then check the installed version again, since it installs a newer version than the pin. A `Failed` plan does not finish, but it may already have created some of its resources, including a newer CSV that the Subscription then reports as installed. Before deploying, check the installed CSV's phase (`oc get csv <installed CSV> -n "${NAMESPACE}"`) and the failed plan's conditions (`oc describe installplan <name> -n "${NAMESPACE}"`); continue only once the installed CSV is the one you mean to pin and has `Succeeded`.

The check above and the switch to Manual approval are not atomic: OLM can still approve and install a successor in between. After deploying, confirm that the pin holds before relying on it: the Subscription reports `installPlanApproval` `Manual`, the plan it references (`{.status.installPlanRef.name}`) installs the pinned CSV or is an unapproved successor, and `{.status.installedCSV}` is the pinned CSV with phase `Succeeded`.

- If it is the pinned CSV, deploying switches the Subscription to Manual approval and nothing needs approving.
- If it is older, OLM offers its next version; continue as in [Later versions](#later-versions).
- If it is newer, OLM cannot move back to the pin. Pin the installed version instead (`--set gpuoperatorocpolm:subscription.startingCSV=<installed CSV>`, or the `certmanagerocpolm`, `networkoperatorocpolm` or `nfdocpolm` key), keep Automatic approval, or reinstall at the pin.

#### Deployers

- **Flux:** earlier releases made the OperatorGroup and the Subscription Helm hooks, which Flux deleted and re-created on every upgrade; OLM fails to resolve a re-created Subscription whose installed CSV is behind the channel head (`ResolutionFailed`). For the three pinned components and `nfd-ocp-olm`, pinned or not, they are now ordinary release resources, and the first upgrade to this layout adopts the existing objects. A release that Flux first installed client-side (helm-controller older than v1.5.0, or `install.serverSideApply: false`) adopts them without applying the new spec; set `spec.upgrade.serverSideApply: enabled` on those HelmReleases first, as described for the Network Operator in [fabric CRs are no longer Helm hooks](../user/component-catalog.md#network-operator-network-operator-ocp-and-nfd-ocp-fabric-crs-are-no-longer-helm-hooks-flux-only). The field exists from helm-controller v1.5.0: on Flux older than v2.8.0, which rejects it, upgrade Flux to v2.8.0 or later before applying the patch. Do not roll a release back past that upgrade: the rollback removes both objects, because they are release resources in the current revision, and the earlier revision's `post-install,post-upgrade` hooks do not run on rollback to re-create them, so rolling back again does not restore them either, and the installed CSV fails with `NoOperatorGroup`. That includes a rollback Flux performs itself after a failed upgrade: AICR's HelmReleases configure no upgrade remediation, and Flux's default does not roll back, but any `spec.upgrade.remediation` you add can: a positive `retries`, `retries: -1` (retry indefinitely), or `remediateLastFailure: true` even with `retries: 0`. Remove `spec.upgrade.remediation` from these HelmReleases entirely until the first upgrade to this layout has succeeded. If that already happened, deploy the current bundle again so the release re-creates both, then check the installed CSV as in [Existing installs](#existing-installs); a CSV left without its Subscription may need to be deleted and installed again.
- **Argo CD:** a Subscription under Manual approval carries `argocd.argoproj.io/ignore-healthcheck: "true"`, because the upgrade it holds keeps it `Progressing` for as long as it waits. The Application therefore reports `Healthy` before the install is approved, and later sync waves apply resources that need the operator's CRDs and fail until it is installed. If their sync retries run out first, Argo CD does not sync the same revision again by itself: once the pinned CSV has `Succeeded`, sync the failed Applications again, for example with `argocd app sync <application>`. The annotation also hides failures: a Subscription that reports `ResolutionFailed`, for example because the catalog does not offer the pin, still leaves the Application `Healthy`. Check the Subscription's conditions and the pinned CSV's phase directly before treating the operator as installed.
- **Uninstall:** removing a component's release removes its OperatorGroup and Subscription. The installed CSV stays, and without an OperatorGroup OLM marks it `Failed` with `NoOperatorGroup`. The same happens to any other operator's CSV in the same namespace. The stock layout gives each operator its own namespace, but a shared-namespace deployment must keep or restore the OperatorGroup for the operators that remain. With Argo CD, if you changed the parent Application's sync policy yourself, note it first with `argocd app get <parent> -o yaml`, and use it in place of the default one when you turn auto-sync back on. Turn off the parent's auto-sync, if it is on, with `argocd app set <parent> --sync-policy none`, because the parent recreates a deleted Application that its source still declares. A sync of the parent that still runs can do the same, so end it with `argocd app terminate-op <parent>`, and wait until it has ended with `argocd app wait <parent> --operation`. Then delete the Application with cascading deletion (the default for `argocd app delete`). A non-cascading delete leaves the Subscription and OperatorGroup in place, and you then delete them yourself. Take the component out of the bundle source and then turn auto-sync back on, as step 2 of the [k8s-aibom uninstall](../user/component-catalog.md#k8s-aibom-upgrade-uninstall-and-troubleshooting) shows. That step skips auto-sync for a bundle built with `--argocd-cascade-delete`, but turn it back on here for such a bundle too. If auto-sync was off before, leave it off. Point the parent at the new bundle without `syncPolicy.automated`, and check what a sync would change with `argocd app diff <parent> --refresh`. Then sync it with `argocd app sync <parent>`. To remove the operator too, note its CSV first (`{.status.installedCSV}` above), check that the Subscription is gone (`oc get subscription -n <namespace>`), then delete the CSV.

### Readiness Gates

Each OLM component carries a `readiness.yaml` with Chainsaw assertions:

1. **CSV Succeeded** — a ClusterServiceVersion in the operator's namespace has reached `phase: Succeeded`. Every gate checks this; the Network Operator's and NFD's gates count only the CSV OLM installed for their package (`nvidia-network-operator`, `nfd`), which OLM labels `operators.coreos.com/<package>.<namespace>`. Their namespace and package are fixed in the gate. A bundle that overrides `subscription.name` times out at such a gate unless you supply a matching one as `components/<component>/readiness.yaml` in the directory you pass to `aicr bundle --data` (with the [`registry.yaml`](data-extension.md#registryyaml-is-required) that directory needs), which replaces the embedded gate, where earlier releases' gate passed on any `Succeeded` CSV in the namespace; a `namespace` override needed a matching gate before as well.
2. **Subscription installed** — the Subscription's `status.installedCSV` is not empty. Only the cert-manager gate checks this.

OLM advances the CSV to `Succeeded` only once the operator's install strategy
(its Deployment) reports available. The GPU Operator and cert-manager CSV
checks match any `Succeeded` CSV in the namespace, not the operator's own: in
`gpu-operator`, OLM's copy of the cert-manager CSV (cert-manager installs for
all namespaces) can satisfy it unless CSV copying is disabled. cert-manager's
gate also checks that its Subscription reports an `installedCSV`. The Network
Operator's and NFD's checks match only their own package's CSV. No gate checks the pinned
version, so an older CSV of the operator's own package still passes.
To confirm the operator itself installed, check its CSV by name as
[Approving the install](#approving-the-install) describes.

When `--readiness-hooks` is enabled, the bundler emits a `-readiness` folder between the OLM and CR folders for each operator. The readiness Job runs with `helm install --wait --timeout`, blocking that deployment step until the gate's assertions pass or the wait times out. A passing gate does not prove the pinned CSV installed; check it by name as [Approving the install](#approving-the-install) describes.

### Naming Convention

OCP components use dedicated names following the pattern `<operator>-ocp-olm` and `<operator>-ocp` rather than reusing the base component names. The base OCP overlay disables the upstream Helm-based components (e.g., `gpu-operator`, `nfd`) that are replaced by their OLM equivalents, and also disables components that are not applicable to the OCP platform (e.g., components managed natively by OpenShift or not yet supported).

The list of supported components and their OLM/CR pairs grows over time. Refer to the base OCP overlay (`recipes/overlays/ocp.yaml`) and the component registry (`recipes/registry.yaml`) for the current set of supported operators.

## Complete Deployment Workflow

This section demonstrates the end-to-end deployment process on OpenShift with commands and expected outputs.

### 1. Generate Recipe

Generate a recipe by specifying OpenShift as the service:

```bash
aicr recipe \
  --service ocp \
  --accelerator h100 \
  --intent training \
  --output recipe.yaml
```

**Expected Output:**

```text
[cli] building recipe from criteria: criteria=criteria(service=ocp, accelerator=h100, intent=training)
[cli] recipe generation completed: output=recipe.yaml
```

**Verify Recipe Contents:**

```bash
cat recipe.yaml
```

The recipe includes OpenShift-specific component references with two-phase OLM deployment. Each operator appears as a pair — an OLM component with `manifestFiles` and a CR component with `dependencyRefs` back to the OLM component. For example, the GPU Operator entry looks like:

```yaml
# Earlier recipe fields omitted.
componentRefs:
  - name: gpu-operator-ocp-olm
    type: Helm
    valuesFile: components/gpu-operator-ocp-olm/values.yaml
    manifestFiles:
      - components/gpu-operator-ocp-olm/manifests/operatorgroup.yaml
      - components/gpu-operator-ocp-olm/manifests/subscription.yaml
    dependencyRefs:
      - nfd-ocp        # waits for NFD CR to be applied

  - name: gpu-operator-ocp
    type: Helm
    valuesFile: components/gpu-operator-ocp/values.yaml
    manifestFiles:
      - components/gpu-operator-ocp/manifests/dcgm-exporter-configmap.yaml
      - components/gpu-operator-ocp/manifests/clusterpolicy.yaml
    dependencyRefs:
      - gpu-operator-ocp-olm  # waits for OLM phase to complete
      - network-operator-ocp  # NicClusterPolicy before the GPU driver stack
# Remaining recipe fields omitted.
```

The `dependencyRefs` create a deployment ordering chain across all operators. Each CR component depends on its OLM counterpart, and operators that require prerequisites (e.g., GPU Operator depends on NFD labels) declare cross-operator dependencies.

### 2. Generate Bundle

Create a deployment bundle from the recipe. Use `--readiness-hooks` to insert readiness gates between OLM and CR phases:

```bash
aicr bundle \
  --recipe recipe.yaml \
  --readiness-hooks \
  --output ./ocp-bundle
```

**Bundle Directory Structure:**

The bundler emits three numbered folders per operator — OLM, readiness gate, and CR — following the standard local Helm chart layout:

```text
ocp-bundle/
├── deploy.sh                               # Deploys all components in order
├── README.md                               # Bundle documentation
├── recipe.yaml                             # Recipe used to generate bundle
├── checksums.txt                           # SHA256 of every regular payload file, including recipe.yaml
│
│   # ── Per-operator three-folder cycle ──
│
├── 0XX-<operator>-ocp-olm/                 # Phase 1: OLM Subscription
│   ├── Chart.yaml
│   ├── templates/
│   │   ├── operatorgroup.yaml
│   │   └── subscription.yaml
│   ├── values.yaml
│   └── install.sh
├── 0XX-<operator>-ocp-olm-readiness/       # Readiness gate (--readiness-hooks)
│   ├── Chart.yaml
│   ├── templates/
│   │   └── readiness.yaml                  # chainsaw Test → gate Job
│   └── install.sh                          # runs with --wait --timeout
├── 0XX-<operator>-ocp/                     # Phase 2: Operator CR
│   ├── Chart.yaml
│   ├── templates/
│   │   └── <custom-resource>.yaml
│   ├── values.yaml
│   └── install.sh
│
│   # ... repeated for each operator in the recipe
```

This tree is a closed-world inventory. Run `aicr verify .` from
`ocp-bundle/` before deployment: every regular payload file must have a
matching entry in `checksums.txt`, and verification rejects any additional
file or directory, symlink, or other non-regular object outside the exact
allowed inventory metadata paths. An incomplete legacy manifest reports
`unknown` trust and the bundle must be regenerated.

Each numbered folder is a standard local Helm chart. The `deploy.sh` script installs them sequentially. Readiness folders (`*-readiness`) use `helm install --wait --timeout` to block until the gate passes.

### 3. Deploy Components

The `deploy.sh` script installs all components in dependency order. Each folder is a self-contained Helm chart:

```bash
cd ocp-bundle
./deploy.sh
```

The deployment proceeds through the three-folder cycle per operator: OLM install → readiness gate → CR apply. The GPU Operator, cert-manager and the Network Operator wait for a manual InstallPlan approval. With `--readiness-hooks`, as built above, the first run waits in the `cert-manager-ocp-olm` readiness gate, for up to 90 minutes, until that plan is approved, so approve it while the run waits; without readiness hooks, the run stops at the first CR that needs an unapproved operator. See [Approving the install](#approving-the-install).

**Manual step-by-step deployment** is also supported. Each folder can be installed independently using standard Helm:

```bash
FOLDER="001-my-component"   # replace with a numbered folder in ocp-bundle/
RELEASE="my-component"      # replace with the folder name minus its numeric prefix
NAMESPACE="my-namespace"    # replace with the component's namespace
helm upgrade --install "${RELEASE}" "./${FOLDER}" --create-namespace -n "${NAMESPACE}"
```

For readiness gate folders, add the wait flags:

```bash
FOLDER="002-my-component-readiness"  # replace with a readiness folder in ocp-bundle/
RELEASE="my-component-readiness"     # replace with the folder name minus its numeric prefix
NAMESPACE="my-namespace"             # replace with the component's namespace
helm upgrade --install "${RELEASE}" "./${FOLDER}" -n "${NAMESPACE}" --wait --timeout 10m
```

### 4. Monitor Operator Readiness

After OLM subscriptions are installed, verify operator readiness by checking CSV status and Deployment availability in the operator's namespace:

**Check CSV phase:**

```bash
NAMESPACE="gpu-operator"  # replace with the operator's namespace
oc get csv -n "${NAMESPACE}"
```

**Expected Output:**

```text
NAME                                  DISPLAY        VERSION   REPLACES   PHASE
<operator-name>.v26.7.3               <Display>      26.7.3               Succeeded
```

**Check operator Deployment:**

```bash
NAMESPACE="gpu-operator"  # replace with the operator's namespace
oc get deployment -n "${NAMESPACE}"
```

The readiness gate asserts only the first of these, the CSV phase — OLM advances a CSV to `Succeeded` only once the operator's Deployment reports available, so that one signal covers both. If you used `--readiness-hooks`, Helm waited for the gate's assertions to pass before applying CRs, but no gate checks the version, and the GPU Operator and cert-manager gates accept any `Succeeded` CSV in the namespace (see [Readiness Gates](#readiness-gates)), so check the operator's CSV by name as [Approving the install](#approving-the-install) describes.

### 5. Monitor Component Rollout

After CRs are applied, monitor the operator workloads in the respective namespace:

```bash
NAMESPACE="gpu-operator"  # replace with the operator's namespace
watch oc get pods -n "${NAMESPACE}"
```

Pods should reach Running or Completed status. The specific set of pods depends on the operator and the CR configuration (e.g., the GPU Operator creates DaemonSets for driver, toolkit, device plugin, DCGM, and related components).

### 6. Capture Snapshot

After deployment, capture a snapshot of the cluster state for validation or record-keeping:

```bash
aicr snapshot --output snapshot.yaml
```

**Expected Output:**

```text
[cli] deploying agent: namespace=default
[cli] agent deployed successfully
[cli] waiting for Job completion: job=aicr timeout=5m0s
[cli] job completed successfully
[cli] snapshot saved to file: path=snapshot.yaml
```

### 7. Validate Deployment

Validate the deployed components against the bundle's recipe (the component
set it deployed) and the snapshot. The shell is still inside `ocp-bundle/`
from step 3, so `recipe.yaml` here is the bundle's recipe and `snapshot.yaml`
is the file step 6 wrote there:

```bash
aicr validate \
  --recipe recipe.yaml \
  --snapshot snapshot.yaml
```

The OCP overlay defines validation checks for both deployment and conformance phases. These checks verify operator health, expected CRDs and resources, and GPU driver functionality. The set of checks is defined in the overlay's `validation` section and grows as new components are added.

## Customization

### Value Overrides

OCP component values can be customized at bundle time using `--set` with the component's override key. Each component in the registry declares a `valueOverrideKeys` entry that determines the `--set` prefix. The general pattern is:

```text
aicr bundle -r recipe.yaml \
  --set <override-key>:<value-path>=<value> \
  --readiness-hooks \
  -o ./ocp-bundle
```

**OLM phase overrides** control operator installation parameters — subscription channel, pinned version, catalog source, and approval strategy. A channel override alone follows that channel under Automatic approval, as in earlier releases; set `startingCSV` with it to pin a version in that channel, under Manual approval (see [Operator Version Pinning](#operator-version-pinning)):

Follow a channel, unpinned:

```bash
--set gpuoperatorocpolm:subscription.channel=v25.10
```

Pin a version in that channel:

```bash
--set gpuoperatorocpolm:subscription.channel=v25.10 \
  --set gpuoperatorocpolm:subscription.startingCSV=gpu-operator-certified.v25.10.1
```

**CR phase overrides** control operator behavior — the Custom Resource spec fields that the operator reconciles:

```bash
--set gpuoperatorocp:driver.rdma.enabled=false
```

CR values keys are **flat** (`driver.rdma.enabled`, not `spec.driver.rdma.enabled`) — the template maps them into the ClusterPolicy CR `spec` itself, so an override must not include a `spec.` prefix.

> **Note:** The GPU driver version is **not** overridable on OCP. Unlike the Helm-based GPU Operator, the OCP operator manages the driver via the certified driver container, so `driver.version` is intentionally absent from `gpu-operator-ocp/values.yaml` and a `--set gpuoperatorocp:driver.version=...` override is silently ignored.

Override keys for each component are listed in `recipes/registry.yaml` under `valueOverrideKeys`. CR values keys mirror the upstream Helm chart values for consistency across services — the same knobs appear in OCP CR values as in EKS/AKS/GKE Helm values, even though the underlying mechanism differs (ClusterPolicy CR fields vs. Helm chart values).

### Intent-Specific Overlays

The OCP overlay supports multiple intents (e.g., `training`, `inference`). Intent-specific overlays inherit from the base OCP overlay and apply additional values overrides or components relevant to the workload:

```bash
aicr recipe --service ocp --accelerator h100 --intent training
aicr recipe --service ocp --accelerator h100 --intent inference
```

`recipes/overlays/ocp-training.yaml` declares no `componentRefs` of its own today — both training and inference resolve to the base OCP CR values.

The available intents and platforms follow the same overlay inheritance pattern used by other services. Refer to `recipes/overlays/ocp-*.yaml` for the current set of supported combinations.

### Mirroring the DOCA Driver Image

The Network Operator completes the DOCA driver tag with the node's OS and architecture. The OS comes from two labels that NFD puts on each node, `feature.node.kubernetes.io/system-os_release.ID` and `feature.node.kubernetes.io/system-os_release.VERSION_ID`. The OpenShift recipes do not know these values, so `aicr mirror list` leaves the image out with a warning, and `aicr assess` reports `network-operator-ocp` as incomplete, until you state them.

List them for every node, and use the values of the nodes that have an NVIDIA NIC:

```bash
oc get nodes \
  -L feature.node.kubernetes.io/system-os_release.ID \
  -L feature.node.kubernetes.io/system-os_release.VERSION_ID
```

NFD copies the labels from `ID` and `VERSION_ID` in each node's `/etc/os-release`. Read that file instead when NFD is not installed yet:

```bash
NODE="my-node"  # replace with a node that has an NVIDIA NIC
oc debug node/"${NODE}" -- chroot /host cat /etc/os-release
```

If `ID` is not `rhel`, the list cannot name the tag, so mirror it yourself.

State the values in an overlay in a [`--data` directory](data-extension.md). This one applies to every OpenShift recipe, whatever its intent and platform:

```bash
mkdir -p ocp-data/overlays
cat > ocp-data/registry.yaml <<'EOF'
apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components: []
EOF
cat > ocp-data/overlays/ocp-rhel.yaml <<'EOF'
kind: RecipeMetadata
apiVersion: aicr.run/v1beta1
metadata:
  name: ocp-rhel
spec:
  base: ocp
  criteria:
    service: ocp
    os: rhel
  constraints:
    - name: OS.release.ID
      value: rhel
    - name: OS.release.VERSION_ID
      value: "9.6"  # your nodes' VERSION_ID
EOF
```

Add `--os rhel` when you generate the recipe, and pass the same `--data` directory to every command that reads it. Name an accelerator too, because the architecture in the tag follows from it:

```bash
aicr recipe --data ./ocp-data --service ocp --accelerator h100 --intent training --os rhel --output recipe.yaml
aicr mirror list --data ./ocp-data --recipe recipe.yaml
```

The list then names the driver image with the `-rhel9.6-amd64` suffix.

As an aid when you plan a mirror before the cluster exists, these are the values to expect:

| OpenShift release | `ID` | `VERSION_ID` |
|---|---|---|
| 4.20, 4.21 | `rhel` | `9.6` |
| 4.22 | `rhel` | `9.8` |

The table combines [Red Hat's list of RHEL versions by OpenShift release](https://access.redhat.com/articles/6907891) with the [OpenShift change that made nodes report RHEL's own `ID` and `VERSION_ID`](https://github.com/openshift/enhancements/blob/e91105bda6aa67fd821f7c749696ba911672e213/enhancements/rhcos/split-rhcos-into-layers.md#etcos-release) from 4.19 on. It has not been checked on a cluster, so go by the node labels where they differ.

- **Cluster upgrades can change the value.** Before you upgrade, mirror the driver tag for the new version. After it, update the overlay and generate the recipe again. `aicr validate` compares both constraints with the snapshot and exits 2 when they differ.
- **Nodes on two OS versions need two tags.** The operator runs a separate driver DaemonSet for each version. A recipe states one version. Generate a recipe and a list, change `VERSION_ID` in the overlay, generate both again, and mirror the images on both lists. Do not add a second overlay with the same criteria, because only one of the two values reaches the recipe.
- **A complete list still leaves out what OLM installs.** `aicr mirror list` and `aicr assess` neither name nor warn about the operator images and the images each operator takes from its CSV, the GPU driver included. Mirror the Red Hat operator catalogs too, as [Explicit vs. implicit images](https://github.com/NVIDIA/aicr/blob/main/docs/user/container-images.md#explicit-vs-implicit-images) describes.

### Raw Manifest Output

Users who prefer plain Kubernetes manifests over Helm-based deployment can run `helm template` on any emitted folder to produce static YAML with all values resolved:

```bash
FOLDER="006-gpu-operator-ocp"  # replace with a numbered folder in ocp-bundle/
RELEASE="gpu-operator-ocp"     # replace with the folder name minus its numeric prefix
NAMESPACE="gpu-operator"       # replace with the component's namespace
helm template "${RELEASE}" "./${FOLDER}" -n "${NAMESPACE}" > manifests.yaml
```

This works outside of AICR with a standard Helm installation and produces manifests suitable for `oc apply -f`.

## Deployer Support

Both phases emit `KindLocalHelm` folders, which all existing deployers handle:

| Deployer | Phase 1 (OLM) | Readiness Gate | Phase 2 (CR) |
|----------|---------------|----------------|--------------|
| Helm | `helm upgrade --install` via `install.sh` | `--wait --timeout` (readiness Job) | `helm upgrade --install` |
| Argo CD | `Application` CR, sync-wave N | `Application` CR, sync-wave N+1 | `Application` CR, sync-wave N+2 |

**Argo CD example:**

```bash
aicr bundle -r recipe.yaml --deployer argocd --readiness-hooks -o ./ocp-bundle
```

Argo CD bundles emit `Application` CRs with sync-wave annotations that put them in order, OLM first, then readiness, then the CR. Each step waits for the one before it only under the conditions in [Sync Waves and Child Health](../user/cli-reference.md#sync-waves-and-child-health).

**Without readiness hooks:**

```bash
aicr bundle -r recipe.yaml -o ./ocp-bundle
```

Without `--readiness-hooks`, OLM and CR charts still deploy but there is no gate between them. The CR may be applied before the operator is ready, which can cause transient errors until the operator catches up. Either way, the pinned GPU Operator, cert-manager and Network Operator install only after their InstallPlans are approved, so neither form deploys unattended; see [Approving the install](#approving-the-install).

### Network Operator Subscription Rename

Bundles from earlier releases subscribed `network-operator-ocp-olm` to package `nvidia-network-operator-certified` on channel `v24.7`, which the certified-operators catalog does not offer, so OLM never installed the Network Operator. The component now subscribes to package `nvidia-network-operator` on channel `v26.7`, and its OperatorGroup targets the component's namespace unless `operatorGroup.targetNamespaces` lists others, since the operator supports only the OwnNamespace and SingleNamespace install modes. The package name is also the Subscription's name, so upgrading replaces one Subscription with another.

Every deployer except Flux applied the old Subscription as a release resource and removes it on upgrade. Under Flux, those bundles made it a Helm hook, which no release owns, so the upgrade creates the new Subscription and leaves the old one in place. OLM resolves the Subscriptions in a namespace together, so the old, unresolvable one keeps the new one in `ResolutionFailed`. Those bundles also made the all-namespaces OperatorGroup a hook. If Flux first installed the release client-side (helm-controller older than v1.5.0, or `install.serverSideApply: false`), set `spec.upgrade.serverSideApply: enabled` on the `network-operator-ocp-olm` HelmRelease before upgrading, as [Deployers](#deployers) describes: otherwise the upgrade adopts that OperatorGroup without its new target namespace, and the approved CSV fails with `UnsupportedOperatorGroup`. After the first Flux upgrade, remove the old Subscription:

```bash
NAMESPACE="nvidia-network-operator"   # replace with the component's namespace
oc get subscription -n "${NAMESPACE}" -o custom-columns=NAME:.metadata.name,PACKAGE:.spec.name,CHANNEL:.spec.channel
oc delete subscription nvidia-network-operator-certified -n "${NAMESPACE}" --ignore-not-found
```

OLM retries resolution after a back-off, so the InstallPlan for the pinned CSV can take a few minutes to appear. Approve it and wait for the pinned CSV as [Approving the install](#approving-the-install) describes. Once the CSV has `Succeeded`, reconcile the `network-operator-ocp` HelmRelease so its `NicClusterPolicy` applies. `--reset` clears the retries it used up while the CRD was missing:

```bash
FLUX_NS="flux-system"   # replace with the bundle's --flux-namespace, if set
flux reconcile helmrelease network-operator-ocp -n "${FLUX_NS}" --reset
```

**Rolling back.** Deploying a bundle from an earlier release is an upgrade to the older chart, and it brings back the all-namespaces OperatorGroup, which the operator does not support: the installed CSV moves to `Failed` with `UnsupportedOperatorGroup`. It also replaces the corrected Subscription with the old `nvidia-network-operator-certified` one, which does not resolve. When rolling back other changes, keep this component's package, channel and OperatorGroup scope from this release. A native rollback (`helm rollback`, or a Flux rollback remediation) differs: it does not run the earlier chart's hooks, so under Flux it removes the current OperatorGroup and Subscription without re-creating the old ones, as [Deployers](#deployers) describes, and the CSV fails with `NoOperatorGroup` instead. Either way, deploy this layout again. If an earlier bundle already restored the old objects, under Flux, the old Subscription is a Helm hook that the redeploy leaves in place, so then delete it; do not approve anything yet, because the CSV recovery below may be needed first:

```bash
NAMESPACE="nvidia-network-operator"   # replace with the component's namespace
oc delete subscription nvidia-network-operator-certified -n "${NAMESPACE}" --ignore-not-found
```

The redeploy leaves the CSV installed but the corrected Subscription re-created, because the rollback deleted it. The new Subscription then stays in `ResolutionFailed`, because the CSV `exists and is not referenced by a subscription`. Check the condition message:

```bash
NAMESPACE="nvidia-network-operator"   # replace with the component's namespace
oc get subscription nvidia-network-operator -n "${NAMESPACE}" \
  -o jsonpath='{.status.conditions[?(@.type=="ResolutionFailed")].message}{"\n"}'
```

If the message names an unreferenced Network Operator CSV, compare it with the pin first. If it is newer, approving the pinned plan would move the operator back under the CRDs the newer version installed: pin that version instead (`--set networkoperatorocpolm:subscription.startingCSV=<CSV>`) and redeploy before going on. Then set `CSV` to that exact name and run the block. OLM then creates an InstallPlan for the pinned CSV: approve it as [Approving the install](#approving-the-install) describes. The operator is stopped from the delete until that plan installs it again; its CRDs and the `NicClusterPolicy` stay in place.

```bash
CSV="<csv-name>"   # replace with the CSV named in the message
if [ -n "${CSV}" ]; then
  oc delete csv "${CSV}" -n "${NAMESPACE}"
fi
```

**Uninstalling under Flux.** The Flux Kustomization that applies the bundle re-creates a HelmRelease deleted only from the cluster, so remove the releases from the bundle's root `kustomization.yaml` and commit instead. With `prune: true`, as the bundle README configures, Flux then deletes each HelmRelease and helm-controller runs `helm uninstall`. That removes this component's Subscription and OperatorGroup, which are release resources, but not the operator: its CSV stays, and without an OperatorGroup OLM marks it `Failed` with `NoOperatorGroup`. Other releases can depend on these two: in the stock bundle, `gpu-operator-ocp` lists `network-operator-ocp` under `dependsOn`, and Flux stops reconciling a release whose dependency is gone. Dropping the `dependsOn` entry does not remove the need: the stock GPU Operator enables RDMA (`driver.rdma.enabled`) without a host MOFED, so it relies on the networking driver the Network Operator deploys. Uninstall the Network Operator only once no release depends on it: remove the dependents first, or move them to a configuration that does not use this networking, such as RDMA turned off, drop the `dependsOn` entry, and let them reconcile. To list them, first confirm `FLUX_NS` holds the bundle's releases. The block prints that release's name first. If either command prints an error, stop; otherwise, no further output means no release depends on the Network Operator:

```bash
FLUX_NS="flux-system"   # replace with the bundle's --flux-namespace, if set
oc get helmrelease network-operator-ocp -n "${FLUX_NS}" -o name &&
  oc get helmrelease -n "${FLUX_NS}" -o jsonpath='{range .items[*]}{.metadata.name}{": "}{.spec.dependsOn[*].name}{"\n"}{end}' \
  | grep -v '^network-operator-ocp' | grep network-operator-ocp
```

Then uninstall in stages:

1. Remove the `network-operator-ocp/helmrelease.yaml` entry from the root `kustomization.yaml` and commit. Wait for Flux to prune the policy while the operator still runs and can clean up what it deployed. A missing policy alone does not show that: a release that never created it looks the same. The block first waits for the `network-operator-ocp` HelmRelease to be gone, then for the policy, then confirms that no `NicClusterPolicy` remains under any name. If the operator never installed, its CRD does not exist and there is no policy to wait for; the block skips the policy checks only when the CRD lookup succeeds and finds nothing. Continue to step 2 only when it prints that the policy is removed or was never created:

   ```bash
   FLUX_NS="flux-system"          # replace with the bundle's --flux-namespace, if set
   POLICY="nic-cluster-policy"    # replace with the component's name value, if set
   oc wait helmrelease network-operator-ocp -n "${FLUX_NS}" --for=delete --timeout=10m &&
     CRD="$(oc get crd nicclusterpolicies.mellanox.com --ignore-not-found -o name)" &&
     if [ -z "${CRD}" ]; then
       echo "NicClusterPolicy CRD absent; no policy was created; continue with step 2"
     else
       oc wait nicclusterpolicy "${POLICY}" --for=delete --timeout=15m &&
         REMAINING="$(oc get nicclusterpolicy -o name)" &&
         if [ -z "${REMAINING}" ]; then
           echo "Policy removed; continue with step 2"
         else
           echo "Do not continue; NicClusterPolicy remains: ${REMAINING}"
           false
         fi
     fi
   ```

2. First check that no other operator uses the namespace. Removing the release deletes the OperatorGroup, and without one OLM marks every CSV in the namespace `Failed` with `NoOperatorGroup`, not only the Network Operator's, and cannot install a Subscription still waiting there. The block identifies the Network Operator's CSVs by the package label OLM sets on its Subscription, `operators.coreos.com/<package>.<namespace>` (OLM shortens a long one to 63 characters, so the block reads it rather than building it), and stops if the Subscription is missing or carries no such label. It stops on any CSV of the namespace's own without that label, and on any Subscription other than the two Network Operator ones, including one that has no CSV yet. Those two are matched by name and package together: the current Subscription, whose name is also its package, and the `nvidia-network-operator-certified` Subscription of earlier bundles, which subscribed to the package of the same name. It cannot see one created after it runs, so keep other installations out of the namespace until step 3 is done. The stock layout gives the Network Operator its own namespace. If the block lists another operator, do not remove this release while that operator uses the namespace: re-creating the OperatorGroup afterwards leaves a window in which OLM fails its CSV, and creating a second one beforehand fails every CSV there. Move the other operator to a namespace of its own, or remove it, first:

   ```bash
   NAMESPACE="nvidia-network-operator"      # replace with the component's namespace
   SUBSCRIPTION="nvidia-network-operator"   # replace with the component's subscription.name, if set
   oc get namespace "${NAMESPACE}" -o name &&
     PACKAGE_LABEL="$(oc get subscription "${SUBSCRIPTION}" -n "${NAMESPACE}" \
       -o go-template='{{range $k, $v := .metadata.labels}}{{$k}}{{"\n"}}{{end}}' |
       grep '^operators\.coreos\.com/')" &&
     [ "$(printf '%s\n' "${PACKAGE_LABEL}" | wc -l)" -eq 1 ] || {
       echo "Stop: cannot read one OLM package label from Subscription ${SUBSCRIPTION} in ${NAMESPACE}"
       false
     } &&
     SELECTOR='!olm.copiedFrom,!'"${PACKAGE_LABEL}" &&
     CSVS="$(oc get csv -n "${NAMESPACE}" -l "${SELECTOR}" -o name)" &&
     SUBS="$(oc get subscription -n "${NAMESPACE}" \
       -o jsonpath='{range .items[*]}{"subscription/"}{.metadata.name}{" package: "}{.spec.name}{"\n"}{end}')" &&
     OTHERS="$( { printf '%s\n' "${CSVS}" | grep -v -e '^$'
       printf '%s\n' "${SUBS}" |
         grep -v -x -F -e '' -e "subscription/${SUBSCRIPTION} package: ${SUBSCRIPTION}" \
           -e 'subscription/nvidia-network-operator-certified package: nvidia-network-operator-certified'
     } || true)" &&
     if [ -z "${OTHERS}" ]; then
       echo "No other operator in ${NAMESPACE}; remove the release"
     else
       echo "Do not remove the release; these need the OperatorGroup: ${OTHERS}"
       false
     fi
   ```

   Then remove the `network-operator-ocp-olm/helmrelease.yaml` entry from the root `kustomization.yaml` and commit. Removing that release removes the current Subscription, named by the component's `subscription.name` value (`nvidia-network-operator` unless overridden), and the OperatorGroup. After an interrupted upgrade from an earlier bundle, the old `nvidia-network-operator-certified` Subscription, a Helm hook that no release owns, can remain, so the block deletes any Subscription left under either name, so OLM cannot install the operator again. It deletes them only after the release is gone, the namespace is confirmed to exist, the lookup succeeds, and each Subscription it found still subscribes to the package of its own name, as both Network Operator Subscriptions do; if either name now belongs to a Subscription for another package, it deletes nothing and lists it. It deletes only the Subscriptions that lookup found and checked: a name that does not exist is skipped, even if it is created after the lookup, and a Subscription is deleted even when the operator never installed and it records no CSV. The release normally deletes the current Subscription before this block runs, so it usually prints that none remain; step 3 lists the namespace's CSVs instead:

   ```bash
   NAMESPACE="nvidia-network-operator"      # replace with the component's namespace
   FLUX_NS="flux-system"                    # replace with the bundle's --flux-namespace, if set
   SUBSCRIPTION="nvidia-network-operator"   # replace with the component's subscription.name, if set
   oc wait helmrelease network-operator-ocp-olm -n "${FLUX_NS}" --for=delete --timeout=10m &&
     oc get namespace "${NAMESPACE}" -o name &&
     SUBS="$(oc get subscription "${SUBSCRIPTION}" nvidia-network-operator-certified \
       -n "${NAMESPACE}" --ignore-not-found \
       -o jsonpath='{range .items[*]}{.metadata.name}{" package: "}{.spec.name}{" CSV: "}{.status.installedCSV}{"\n"}{end}')" &&
     echo "${SUBS:-No Subscriptions remain}" &&
     OTHER_PACKAGE="$(printf '%s\n' "${SUBS}" | awk 'NF && $1 != $3')" &&
     if [ -n "${OTHER_PACKAGE}" ]; then
       echo "Do not delete; these Subscriptions are for another package: ${OTHER_PACKAGE}"
       false
     fi &&
     FOUND="$(printf '%s\n' "${SUBS}" | awk 'NF {print $1}')" &&
     if [ -n "${FOUND}" ]; then
       printf '%s\n' "${FOUND}" | xargs oc delete subscription -n "${NAMESPACE}" --ignore-not-found
     fi
   ```

3. Delete the operator's CSV to remove the operator. Step 2 removed the OperatorGroup, so OLM shows the CSV as `Failed` with `NoOperatorGroup` until then. Set `CSV` to a name step 2 printed, or to the Network Operator CSV the listing shows; leave it empty when step 2 printed no CSV and the listing shows no Network Operator CSV. The block then deletes an OperatorGroup an earlier bundle left as a Helm hook, but only when no CSV of the namespace's own remains, so it can be rerun if it stopped after the CSV was deleted; it prints the remaining CSVs instead when one, such as an unedited or wrong `CSV`, is still installed:

   ```bash
   NAMESPACE="nvidia-network-operator"        # replace with the component's namespace
   OPERATOR_GROUP="network-operator-group"    # replace with the component's operatorGroup.name
   oc get csv -n "${NAMESPACE}"
   CSV="<csv-name>"                           # replace with the Network Operator CSV, or leave empty if none
   oc get namespace "${NAMESPACE}" -o name &&
     if [ -n "${CSV}" ]; then
       oc delete csv "${CSV}" -n "${NAMESPACE}" --ignore-not-found &&
         oc wait csv "${CSV}" -n "${NAMESPACE}" --for=delete --timeout=5m
     fi &&
     SELECTOR='!olm.copiedFrom' &&
     REMAINING="$(oc get csv -n "${NAMESPACE}" -l "${SELECTOR}" -o name)" &&
     if [ -z "${REMAINING}" ]; then
       oc delete operatorgroup "${OPERATOR_GROUP}" -n "${NAMESPACE}" --ignore-not-found
     else
       echo "Keeping the OperatorGroup; CSVs remain: ${REMAINING}"
     fi
   ```

## Values Structure

All OCP components follow a consistent values structure. Understanding this pattern makes it straightforward to customize any operator, whether currently supported or added in the future.

### OLM Values (Phase 1)

Every `*-ocp-olm` component uses this values shape to control the OLM Subscription. `gpu-operator-ocp-olm`, `cert-manager-ocp-olm` and `network-operator-ocp-olm` choose their pin with `pin`; `nfd-ocp-olm` chooses it with `openshiftVersion` and `pins` instead. All four support `startingCSV` and the approval default:

```yaml
namespace: <operator-namespace>
openshiftVersion: "4.20"                   # nfd-ocp-olm only: selects pins.<release>; empty = unpinned
subscription:
  name: <subscription-name>
  channel: <olm-channel>
  pin:                                     # gpu, cert-manager and network operator: the version to install
    package: <subscription-name>           # applies only while all four match
    channel: <olm-channel>
    source: <catalog-source>
    sourceNamespace: openshift-marketplace
    csv: <csv-name>
  pins:                                    # nfd-ocp-olm only: the build for each OpenShift release
    "4.20": <csv-name>
  startingCSV: <csv-name>                  # pins this version instead
  source: <catalog-source>                 # e.g., certified-operators, redhat-operators
  sourceNamespace: openshift-marketplace
  installPlanApproval: Manual              # defaults to Manual with a pin, Automatic without
operatorGroup:
  name: <operator-group-name>
  targetNamespaces:                        # empty list = AllNamespaces install mode
    - <operator-namespace>
```

`network-operator-ocp-olm` is the exception: the Network Operator does not support the AllNamespaces install mode, so an empty `targetNamespaces` targets the component's own `namespace`. An explicit override can name only one namespace, since the operator supports the OwnNamespace and SingleNamespace modes but not MultiNamespace.

### CR Values (Phase 2)

Every `*-ocp` component carries values that define the operator's Custom Resource spec. The structure varies per operator but mirrors the upstream Helm chart values for cross-service consistency:

```yaml
name: <cr-instance-name>
# Operator-specific configuration — flat keys (no `spec.` prefix); the
# template maps them into the CR `spec`. Keys match the upstream Helm chart
# values where applicable, e.g. an override is `--set gpuoperatorocp:driver.rdma.enabled=false`.
driver:
  rdma:
    enabled: true
```

The actual values files live in `recipes/components/<component>/values.yaml`, with optional service/intent-specific overrides named `values-<service>[-<intent>].yaml` (e.g., `values-eks-training.yaml`). Overlays reference these via `valuesFile` in `componentRefs`. The `gpu-operator-ocp` component currently ships only a base `values.yaml`; the `ocp-training` overlay carries no component value overrides.

## Overlay Structure

OCP overlays follow the standard base-plus-overlay inheritance pattern used by all AICR services:

```text
base.yaml → ocp.yaml → ocp-<intent>.yaml → ocp-<intent>-<platform>.yaml
```

The **base OCP overlay** (`ocp.yaml`) declares the OLM/CR component pairs for all operators supported on the platform and disables base components that are either replaced by OLM equivalents or not applicable to OpenShift (e.g., components managed natively by OCP or not yet supported).

**Intent overlays** (e.g., `ocp-training.yaml`) inherit from the base and can apply workload-specific values overrides to operator CRs.



This hierarchy mirrors the overlay structure of other services (EKS, GKE, AKS) and supports the same composition mechanisms — base inheritance, intent specialization, and platform extensions.
