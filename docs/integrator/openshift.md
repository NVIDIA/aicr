# OpenShift Deployment

## Overview

The **OpenShift deployment** models each OCP operator as two in-tree local Helm charts, following a two-phase lifecycle per component:

1. **Phase 1 — OLM chart (`*-ocp-olm`):** A local Helm chart whose templates contain the OLM resources (Namespace, OperatorGroup, Subscription). Values control channel, version, approval strategy, and source catalog. A readiness gate ensures the operator CSV reaches `Succeeded` before the next phase deploys.

2. **Phase 2 — CR chart (`*-ocp`):** A local Helm chart whose templates contain the operator's Custom Resource (e.g., `ClusterPolicy`, `NodeFeatureDiscovery`, `NicClusterPolicy`). Values control the CR spec. Applied after Phase 1 completes via `dependencyRefs`.

Every OCP-managed operator follows this same two-phase pattern. As additional operators are added to the OCP overlay, each one is modeled as an `*-ocp-olm` / `*-ocp` pair — no new deployment mechanisms are introduced.

### Kubernetes Version Compatibility

OCP recipes constrain `K8s.server.version` to `>= 1.32`, driven by the `nvidia-dra-driver-gpu-ocp` chart's `kubeVersion: '>=1.32.0-0'` requirement. Since OpenShift ships Kubernetes roughly one minor behind upstream per release:

| OCP version | Kubernetes version | Supported |
|---|---|---|
| 4.16 - 4.18 | 1.29 - 1.31 | No |
| 4.19+ | 1.32+ | Yes |

**OCP recipes require OpenShift 4.19 or later.** Earlier versions fail recipe constraint validation before `helm install` is attempted. See [issue #1818](https://github.com/NVIDIA/aicr/issues/1818).

### Why Helm?

AICR's entire generation pipeline — recipe resolution, value overrides, bundle rendering, and deployer integration — is built on Helm as its universal packaging format. Rather than introducing a separate OLM-specific code path, the OpenShift support models OLM resources (Subscriptions, OperatorGroups) and operator Custom Resources as standard in-tree Helm chart templates. This means OCP components benefit from the same overlay system, `--set` value overrides, readiness hooks, and deployer support that every other AICR-managed component uses — without any OLM-specific adapter or deployment logic.

Helm is the packaging and rendering layer, not a runtime requirement. OpenShift environments that do not use Helm in their deployment pipelines can run `helm template` on any emitted chart folder to produce plain Kubernetes YAML with all values fully resolved. The resulting manifests are suitable for direct application via `oc apply -f` or ingestion into any manifest-based pipeline. This applies equally to Argo CD deployer output — the generated `Application` CRs can be rendered into static manifests the same way, allowing teams to adopt AICR's validated configurations without changing their existing GitOps tooling.

### Two-Phase Architecture

The Subscription (Phase 1) and the Custom Resource (Phase 2) follow independent lifecycles: the Subscription bootstraps the operator environment while the CR acts as the ongoing trigger for the operator to provision and manage the workload. This separation creates two distinct operational flows — one for the operator installation and one for the workload configuration.

When `--readiness-hooks` is enabled, a readiness gate is inserted between the two phases. This gate uses a Chainsaw assertion to verify that the operator's ClusterServiceVersion (CSV) has reached `Succeeded` phase before the CR chart is applied:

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
- **InstallPlan**: Automatic approval/installation of operator resources (CSV, CRDs, etc.)
- **ClusterServiceVersion (CSV)**: Describes the operator and its resource requirements
- **Custom Resources (CRs)**: User-defined configurations that the operator reconciles

**OpenShift-Specific Constraints:**

- **Certified Operators**: OCP components use Red Hat-certified operator catalogs (`certified-operators`, `redhat-operators`) when available
- **Security Context Constraints (SCC)**: Operators may require privileged access for driver installation
- **Entitlement**: RHEL-based driver builds may require Red Hat entitlement ConfigMaps
- **Version Alignment**: Operator channel versions must align with OpenShift Container Platform (OCP) version. The GPU Operator Subscription tracks the certified `v26.7` channel, which is published for OCP 4.18 through 4.22.
- **Channel changes upgrade in place**: every AICR Subscription uses `installPlanApproval: Automatic`, so redeploying a bundle whose channel moved upgrades the running operator immediately. Moving the GPU Operator from `v25.10` to `v26.7` goes straight to v26.7.1 in one step.

### Readiness Gates

Each OLM component carries a `readiness.yaml` using a Chainsaw assertion that
checks one condition:

1. **CSV Succeeded** — the ClusterServiceVersion has reached `phase: Succeeded`

OLM advances the CSV to `Succeeded` only once the operator's install strategy
(its Deployment) reports available, so the CSV phase is the single signal the
gate waits on before CRs are applied.

When `--readiness-hooks` is enabled, the bundler emits a `-readiness` folder between the OLM and CR folders for each operator. The readiness Job runs with `helm install --wait --timeout`, blocking the deployment pipeline until the operator is fully ready.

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
  --os rhel \
  --intent training \
  --output recipe.yaml
```

**Expected Output:**

```text
[cli] building recipe from criteria: criteria=criteria(service=ocp, accelerator=h100, intent=training, os=rhel)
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

The deployment proceeds through the three-folder cycle per operator: OLM install → readiness gate → CR apply.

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
<operator-name>.v26.7.1               <Display>      26.7.1               Succeeded
```

**Check operator Deployment:**

```bash
NAMESPACE="gpu-operator"  # replace with the operator's namespace
oc get deployment -n "${NAMESPACE}"
```

The readiness gate asserts only the first of these, the CSV phase — OLM advances a CSV to `Succeeded` only once the operator's Deployment reports available, so that one signal covers both. If you used `--readiness-hooks`, the bundle already waited on it before applying CRs.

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

**OLM phase overrides** control operator installation parameters — subscription channel, catalog source, and approval strategy:

```bash
--set gpuoperatorocpolm:subscription.channel=v25.6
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
aicr recipe --service ocp --accelerator h100 --intent training --os rhel
aicr recipe --service ocp --accelerator h100 --intent inference --os rhel
```

`recipes/overlays/ocp-training.yaml` declares no `componentRefs` of its own today — both training and inference resolve to the base OCP CR values.

The available intents and platforms follow the same overlay inheritance pattern used by other services. Refer to `recipes/overlays/ocp-*.yaml` for the current set of supported combinations.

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

Argo CD bundles emit `Application` CRs with sync-wave annotations that enforce the OLM → readiness → CR ordering within Argo CD's sync mechanism.

**Without readiness hooks:**

```bash
aicr bundle -r recipe.yaml -o ./ocp-bundle
```

Without `--readiness-hooks`, OLM and CR charts still deploy but there is no gate between them. The CR may be applied before the operator is ready, which can cause transient errors until the operator catches up.

### Network Operator Subscription Rename

Bundles from earlier releases subscribed `network-operator-ocp-olm` to package `nvidia-network-operator-certified` on channel `v24.7`, which the certified-operators catalog does not offer, so OLM never installed the Network Operator. The component now subscribes to package `nvidia-network-operator` on channel `v26.7`, and its OperatorGroup targets the component's namespace unless `operatorGroup.targetNamespaces` lists others, since the operator supports only the OwnNamespace and SingleNamespace install modes. The package name is also the Subscription's name, so upgrading replaces one Subscription with another.

Every deployer except Flux manages the Subscription as a release resource and removes the old one on upgrade. Flux manages it as a Helm hook, so the upgrade creates the new Subscription and leaves the old one in place. OLM resolves the Subscriptions in a namespace together, so the old, unresolvable one keeps the new one in `ResolutionFailed`. After the first Flux upgrade, remove it and wait for the operator:

```bash
NAMESPACE="nvidia-network-operator"   # replace with the component's namespace
oc get subscription -n "${NAMESPACE}" -o custom-columns=NAME:.metadata.name,PACKAGE:.spec.name,CHANNEL:.spec.channel
oc delete subscription nvidia-network-operator-certified -n "${NAMESPACE}" --ignore-not-found
oc wait subscription nvidia-network-operator -n "${NAMESPACE}" \
  --for=jsonpath='{.status.state}'=AtLatestKnown --timeout=15m
CSV="$(oc get subscription nvidia-network-operator -n "${NAMESPACE}" -o jsonpath='{.status.installedCSV}')"
oc wait csv "${CSV}" -n "${NAMESPACE}" --for=jsonpath='{.status.phase}'=Succeeded --timeout=10m
```

OLM retries resolution after a back-off, so the install can take a few minutes to start. Once the CSV has `Succeeded`, reconcile the `network-operator-ocp` HelmRelease so its `NicClusterPolicy` applies. `--reset` clears the retries it used up while the CRD was missing:

```bash
FLUX_NS="flux-system"   # replace with the bundle's --flux-namespace, if set
flux reconcile helmrelease network-operator-ocp -n "${FLUX_NS}" --reset
```

**Rolling back.** Bundles from earlier releases bring back the all-namespaces OperatorGroup, which the operator does not support: the installed CSV moves to `Failed` with `UnsupportedOperatorGroup`. Under Flux they also re-create the old `nvidia-network-operator-certified` Subscription next to the corrected one, which leaves both unresolved again. When rolling back other changes, keep this component's package, channel and OperatorGroup scope from this release. If a rollback already restored them, deploy this layout again. Under Flux, then delete only the old Subscription; do not wait for the operator yet, because the CSV recovery below may be needed first:

```bash
NAMESPACE="nvidia-network-operator"   # replace with the component's namespace
oc delete subscription nvidia-network-operator-certified -n "${NAMESPACE}" --ignore-not-found
```

The redeploy leaves the CSV installed but the corrected Subscription re-created: every deployer except Flux deletes it on rollback, and Flux deletes and re-creates it as a hook. The new Subscription then stays in `ResolutionFailed`, because the CSV `exists and is not referenced by a subscription`. Check the condition message:

```bash
NAMESPACE="nvidia-network-operator"   # replace with the component's namespace
oc get subscription nvidia-network-operator -n "${NAMESPACE}" \
  -o jsonpath='{.status.conditions[?(@.type=="ResolutionFailed")].message}{"\n"}'
```

If the message names an unreferenced Network Operator CSV, set `CSV` to that exact name and run the block. The operator restarts, and its CRDs and the `NicClusterPolicy` stay in place.

```bash
CSV="<csv-name>"   # replace with the CSV named in the message
if [ -n "${CSV}" ]; then
  oc delete csv "${CSV}" -n "${NAMESPACE}" &&
    oc wait subscription nvidia-network-operator -n "${NAMESPACE}" \
      --for=jsonpath='{.status.state}'=AtLatestKnown --timeout=15m
fi
```

**Uninstalling under Flux.** The Flux Kustomization that applies the bundle re-creates a HelmRelease deleted only from the cluster, so remove the releases from the bundle's root `kustomization.yaml` and commit instead. With `prune: true`, as the bundle README configures, Flux then deletes each HelmRelease and helm-controller runs `helm uninstall`. That leaves this component's Subscription and OperatorGroup in place, because Flux manages them as Helm hooks, and under Automatic approval the Subscription keeps managing the operator. Other releases can depend on these two: in the stock bundle, `gpu-operator-ocp` lists `network-operator-ocp` under `dependsOn`, and Flux stops reconciling a release whose dependency is gone. Dropping the `dependsOn` entry does not remove the need: the stock GPU Operator enables RDMA (`driver.rdma.enabled`) without a host MOFED, so it relies on the networking driver the Network Operator deploys. Uninstall the Network Operator only once no release depends on it: remove the dependents first, or move them to a configuration that does not use this networking, such as RDMA turned off, drop the `dependsOn` entry, and let them reconcile. To list them, first confirm `FLUX_NS` holds the bundle's releases. The block prints that release's name first. If either command prints an error, stop; otherwise, no further output means no release depends on the Network Operator:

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

2. Remove the `network-operator-ocp-olm/helmrelease.yaml` entry from the root `kustomization.yaml` and commit. Once Flux has removed that release, delete the Subscriptions it leaves, so OLM stops managing the operator. The current Subscription is named by the component's `subscription.name` value, `nvidia-network-operator` unless overridden. After an interrupted upgrade, the old `nvidia-network-operator-certified` Subscription can remain beside it, so the block handles both names. It deletes them only after the release is gone, the namespace is confirmed to exist, and the lookup succeeds; a name that does not exist is skipped, and a Subscription is deleted even when the operator never installed and it records no CSV, so OLM cannot install it later. Note the CSVs it prints, because step 3 needs them:

   ```bash
   NAMESPACE="nvidia-network-operator"      # replace with the component's namespace
   FLUX_NS="flux-system"                    # replace with the bundle's --flux-namespace, if set
   SUBSCRIPTION="nvidia-network-operator"   # replace with the component's subscription.name, if set
   oc wait helmrelease network-operator-ocp-olm -n "${FLUX_NS}" --for=delete --timeout=10m &&
     oc get namespace "${NAMESPACE}" -o name &&
     SUBS="$(oc get subscription "${SUBSCRIPTION}" nvidia-network-operator-certified \
       -n "${NAMESPACE}" --ignore-not-found \
       -o jsonpath='{range .items[*]}{.metadata.name}{" CSV: "}{.status.installedCSV}{"\n"}{end}')" &&
     echo "${SUBS:-No Subscriptions remain}" &&
     oc delete subscription "${SUBSCRIPTION}" nvidia-network-operator-certified \
       -n "${NAMESPACE}" --ignore-not-found
   ```

3. Optionally, to remove the operator too, delete its CSV and then the OperatorGroup. Keep the OperatorGroup while the CSV stays: without one, OLM marks the CSV `Failed` with `NoOperatorGroup`. Set `CSV` to a name step 2 printed, or to the Network Operator CSV the listing shows; leave it empty when step 2 printed no CSV and the listing shows no Network Operator CSV. The block deletes the OperatorGroup only when no CSV of the namespace's own remains, so it can be rerun if it stopped after the CSV was deleted; it prints the remaining CSVs instead when one, such as an unedited or wrong `CSV`, is still installed:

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
     REMAINING="$(oc get csv -n "${NAMESPACE}" -l '!olm.copiedFrom' -o name)" &&
     if [ -z "${REMAINING}" ]; then
       oc delete operatorgroup "${OPERATOR_GROUP}" -n "${NAMESPACE}" --ignore-not-found
     else
       echo "Keeping the OperatorGroup; CSVs remain: ${REMAINING}"
     fi
   ```

## Values Structure

All OCP components follow a consistent values structure. Understanding this pattern makes it straightforward to customize any operator, whether currently supported or added in the future.

### OLM Values (Phase 1)

Every `*-ocp-olm` component uses the same values shape to control the OLM Subscription:

```yaml
namespace: <operator-namespace>
subscription:
  name: <subscription-name>
  channel: <olm-channel>
  source: <catalog-source>                 # e.g., certified-operators, redhat-operators
  sourceNamespace: openshift-marketplace
  installPlanApproval: Automatic           # or Manual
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
