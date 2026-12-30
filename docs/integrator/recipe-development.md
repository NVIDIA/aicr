# Recipe Development Guide

This guide covers how to create, modify, and validate recipe metadata.

## Quick Start: Contributing a Recipe

New to recipe development? Follow these minimal steps to contribute:

**1. Copy an existing overlay** ([details](#working-with-recipes))
```bash
cp recipes/overlays/h100-eks-ubuntu-training.yaml recipes/overlays/h200-eks-ubuntu-training.yaml
```

**2. Edit name, criteria, and components** ([criteria](#recipe-structure), [components](#component-configuration))
```yaml
# recipes/overlays/h200-eks-ubuntu-training.yaml
metadata:
  name: h200-eks-ubuntu-training  # Must be unique; overlays are keyed by name
spec:
  base: h200-eks-training  # Inherit from intermediate recipe
  criteria:
    service: eks
    accelerator: h200  # Changed from h100
    os: ubuntu
    intent: training
  mixins:
    - os-ubuntu  # Shared Ubuntu constraints
  componentRefs:
    - name: gpu-operator
      valuesFile: components/gpu-operator/values-eks-training.yaml
      overrides:
        driver:
          version: "580.82.07"  # Hardware-specific override
```

**3. Run tests** ([details](#testing-and-validation))
```bash
make test  # Validates schema, criteria, references, constraints
make qualify  # Includes end-to-end tests before submitting
```

**4. Open PR** ([best practices](#best-practices))
- Include test output showing recipe generation works
- Explain why the recipe is needed (new hardware, workload, platform)

---

## Overview

Recipe metadata files define component configurations for GPU-accelerated Kubernetes deployments using a **base-plus-overlay architecture** with three composition mechanisms — single-parent inheritance, explicit mixin composition, and criteria-wildcard matching:

- **Base values** (`overlays/base.yaml`) - universal defaults
- **Intermediate recipes** (`eks.yaml`, `eks-training.yaml`) - shared configurations for categories
- **Leaf recipes** (`gb200-eks-ubuntu-training.yaml`) - hardware/workload-specific overrides
- **Mixins** (`mixins/*.yaml`) - composable fragments (OS constraints, platform components) that leaf overlays reference via `spec.mixins` instead of duplicating content
- **Criteria-wildcard overlays** (`gb200-any.yaml`) - cross-cutting overlays picked up automatically by the resolver when their wildcard criteria match the query, without being referenced via `spec.base` or `spec.mixins`
- **Inline overrides** - per-recipe customization without new files

Recipe files in `recipes/` are embedded at compile time. Integrators can extend or override using the `--data` flag (see [Advanced Topics](#advanced-topics)).

For query matching and overlay merging internals, see [Data Architecture](../contributor/recipe.md).

### Recipe stewardship and composition

A resolved recipe is not a standalone, independently owned configuration file.
It is materialized from a directed acyclic graph of registry defaults, overlays,
mixins, [configuration profiles](#configuration-profiles), and any external
configuration supplied via `--data`. AICR deliberately attaches no NCP, ISV, or
NVIDIA owner to that output: AICR maintainers are accountable for the catalog
accepted into the project, and the AICR community collectively owns and evolves
it. See
[Areas of Ownership](https://github.com/NVIDIA/aicr/blob/main/GOVERNANCE.md#areas-of-ownership).

`metadata.appliedOverlays` records the order in which overlays were merged into a
result. It is deliberately not an attribution ledger: once configuration is
loaded into the graph, resolution materializes the effective configuration rather
than preserving authorship for every contributing value. Repository history
identifies who contributed a given source file — an overlay, a mixin, a values
file — but that describes the layer, not the resolved recipe. See
[Observable RecipeResult Surfaces](../contributor/recipe.md#observable-reciperesult-surfaces).

### Authoring an integration

An integration for a new environment can touch four mechanisms today. Each
has its own guide:

| Mechanism | What you add | Guide |
|-----------|--------------|-------|
| Recipe data | Overlays, mixins, component values, and registry entries | This guide; [Recipes](../contributor/recipe.md) for resolution internals |
| Discovery | A collector that emits Measurements, needed when snapshots should detect the new hardware or platform automatically | [Collectors](../contributor/collector.md), [Measurement Schema](measurement-api.md) |
| Validation | Declarative constraints, or validator checks that probe a live cluster | [Validators](../contributor/validator.md), [Validator Extension](validator-extension.md) |
| Evidence | A signed record of a validation run on real hardware | [Publishing Recipe Evidence](../contributor/evidence-publishing.md) |

When users state the criteria with query flags, recipe data is the core of the
work; a `--data` catalog can register new criteria values through its overlays
(see [Data Extension](data-extension.md)). Snapshot auto-detection reads NVIDIA GPU
signals today, so detecting other hardware automatically also needs collector
code.

Hardware-specific components, such as the GPU Operator, Network Operator, or a
DRA driver, come from their upstream projects. AICR pins the upstream Helm
chart, or vendors the upstream install manifests as a manifest-only component
when there is no chart (DraNet, for example). It supplies values and install
order and can add a health check; it does not fork the component. The
[Component Catalog](../user/component-catalog.md) names the upstream source
where there is one.

[ADR-032](https://github.com/NVIDIA/aicr/blob/main/docs/design/032-portable-integrations.md)
(Proposed) and epic [#3920](https://github.com/NVIDIA/aicr/issues/3920) track
common contracts for catalogs, discovery, and validation, so platform teams and
community contributors can maintain integrations for the environments they
know.

## Recipe Structure

### Multi-Level Inheritance

Recipes use `spec.base` to inherit configurations. Chains progress from general (base) to specific (leaf):

```
base.yaml → eks.yaml → eks-training.yaml → gb200-eks-training.yaml → gb200-eks-ubuntu-training.yaml
```

**Intermediate recipes** (partial criteria) capture shared configs:
```yaml
# eks-training.yaml
spec:
  base: eks
  criteria:
    service: eks
    intent: training  # Partial - no accelerator/OS
  componentRefs:
    - name: gpu-operator
      valuesFile: components/gpu-operator/values-eks-training.yaml
```

**Leaf recipes** (complete criteria) match user queries:
```yaml
# gb200-eks-ubuntu-training.yaml
spec:
  base: gb200-eks-training  # Inherits from intermediate
  criteria:
    service: eks
    accelerator: gb200
    os: ubuntu
    intent: training  # Complete
  mixins:
    - os-ubuntu
  constraints:
    - name: K8s.server.version
      value: ">= 1.34"
  componentRefs: []  # Components come from the inheritance chain
```

**Leaf recipes with mixins** compose shared fragments:
```yaml
# h100-eks-ubuntu-training-kubeflow.yaml
spec:
  base: h100-eks-ubuntu-training
  mixins:
    - os-ubuntu          # Shared Ubuntu constraints (from recipes/mixins/)
    - platform-kubeflow  # Kubeflow trainer component (from recipes/mixins/)
  criteria:
    service: eks
    accelerator: h100
    os: ubuntu
    intent: training
    platform: kubeflow
```

Mixins use `kind: RecipeMixin` and carry only `constraints`, `componentRefs` and `requiredComponents`, the components the recipe must already include, from its inheritance chain or an earlier mixin, for the mixin to apply. They live in `recipes/mixins/`, one YAML document per file, and are applied after inheritance chain merging. AICR rejects a second document, and a final `---` line with nothing after it counts as one. See [Data Architecture](../contributor/recipe.md#mixin-composition) for details.

**A mixin only composes when its overlay is part of the resolved catalog.** Passing a leaf overlay file directly — `aicr bundle -r <file>`, `aicr validate -r <file>` — hydrates it by re-resolving `spec.criteria` against the catalog. Only `spec.criteria` is read from the file; `spec.mixins` is not.

An overlay that is neither embedded in `recipes/overlays/` nor supplied in the `overlays/` directory of an external data tree therefore contributes no mixin content during criteria-only hydration. AICR rejects the direct load rather than proceeding, naming the file and the mixins that were dropped. Place the overlay at `<dir>/overlays/` and pass `--data <dir>` so its own declaration composes.

If the overlay references a mixin you wrote yourself, place that too, at `<dir>/mixins/<name>.yaml`. The catalog scan only registers `kind: RecipeMixin` documents found under `mixins/`, so a custom mixin left anywhere else fails with `mixin ... not found in recipes/mixins/` even once the overlay resolves. Mixins that ship with AICR need not be copied — referencing them by name is enough.

The case to watch for is copying an embedded overlay and adding a mixin to your copy. The copy keeps the original `metadata.name` and `spec.criteria`, so the catalog's overlay of that name still resolves — which is why matching on name alone would not notice that the mixin you added never composed.

A mixin that some other applied overlay in the chain already contributes is not reported, since its content did reach the recipe.

Some platforms declare their full component stack inline per leaf overlay rather than via a platform mixin. This is the case for `--platform slurm` and `--platform dynamo`, where each leaf carries hardware-specific tuning (GPU GRES strings, accelerator resource limits) that the mixin merge path cannot represent cleanly, and for `--platform runai`, whose leaves must also turn off the base chain's `kai-scheduler` (`overrides.enabled: false`), which a mixin may not do because it only adds to a component that is already present (those leaves also declare `runai-cluster` inline, with `kubeflow-training-operator` and `mpi-operator` on the training leaves and `lws`, `knative-operator`, `knative-serving` and `k8s-nim-operator` on the inference leaves; `runai-cluster` is ordered after `kubeflow-training-operator` and `mpi-operator` on the training leaves, and after `lws` and `knative-serving` on the inference leaves). Other shapes like `--platform kubeflow` and `--intent inference` still use the `platform-kubeflow` / `platform-inference` mixins shown above, since their leaf-specific tuning is minimal.

For example, `--platform slurm` leaves inline three `componentRefs`:

- `slinky-slurm-operator-crds` — SchedMD Slinky CRDs
- `slinky-slurm-operator` — the operator and admission webhook
- `slinky-slurm` — the Slinky-managed Slurm cluster instance (Controller / LoginSet / NodeSet / RestApi), with leaf-specific `overrides` (e.g. GPU GRES wiring on `nodesets.slinky` and `controller.extraConfMap`)

This is the same shape `dynamo-platform` uses across the `*-inference-dynamo` leaves. See `recipes/overlays/h100-eks-ubuntu-training-slurm.yaml` for the full example.

When authoring a recipe targeting Amazon Linux 2023 (`criteria.os: amazonlinux`), append the `os-amazonlinux` mixin to your overlay's `spec.mixins` list. It supplies the `OS.release.ID` / `OS.release.VERSION_ID` constraints and the 6.1 kernel floor; see the `*-eks-amazonlinux-inference` overlays for the full example. It is mutually exclusive with the other OS-scoped mixins.

When authoring a recipe targeting SUSE Linux Enterprise Server (`criteria.os: sles`), append the `os-sles` mixin to your overlay's `spec.mixins` list. It supplies the `OS.release.ID: sles` and `OS.release.VERSION_ID >= 15.7` constraints; see `recipes/overlays/rke2-sles.yaml` for the full example. It is mutually exclusive with the other OS-scoped mixins.

When authoring a recipe targeting Talos (`criteria.os: talos`), append the `os-talos` mixin to your overlay's `spec.mixins` list (e.g. `spec.mixins: [os-talos]`, or `[platform-kubeflow, os-talos]` if you already mix in a non-OS fragment). OS-scoped mixins (`os-ubuntu`, `os-talos`, `os-amazonlinux`, `os-sles`) are mutually exclusive — combining any two in one overlay is a recipe authoring error, not a supported composition. The mixin overrides namespaces for affected components and supplies PSA-privileged Namespace manifests via `componentRefs[].preManifestFiles`, which are applied before each chart — see [Talos integration](talos-integration.md) for the component list and labels.

**`nvsentinel-observability`** turns on NVSentinel's audit logging and distributed tracing for a leaf that opts in (`spec.mixins: [nvsentinel-observability]`). `nvsentinel` is always base-chained, so this mixin sets `Overrides` on an already-present component — normally rejected outright (see [Mixin composition](../contributor/recipe.md#mixin-composition)) — but the specific `global.auditLogging.*`/`global.tracing.enabled`/`.insecure` paths it needs are explicitly allowlisted on `nvsentinel`'s own registry entry (`mixinSafeOverridePaths`, `recipes/registry.yaml`), and any path outside that allowlist, or one colliding with a value your leaf already set, fails the compose step rather than silently applying. See [component catalog](../user/component-catalog.md#audit-logging-and-tracing) for the values it sets and the bundle-time endpoint requirement.

**`nvsentinel-object-monitor`** turns on NVSentinel's Kubernetes Object Monitor for a leaf that opts in (`spec.mixins: [nvsentinel-object-monitor]`), carrying policies that watch GPU Operator and Network Operator DaemonSet pod health. It uses the same allowlist mechanism, via the `global.kubernetesObjectMonitor.enabled`/`kubernetes-object-monitor.policies` entries on `nvsentinel`'s registry entry. See [component catalog](../user/component-catalog.md#kubernetes-object-monitor) for the policies it sets and the deliberate `isFatal`/quarantine/`node-not-ready` decisions.

**`nvsentinel-preflight`** turns on NVSentinel's preflight admission webhook for a leaf that opts in (`spec.mixins: [nvsentinel-preflight]`), so GPU pods in an opted-in namespace run node checks before the workload starts. It reaches `nvsentinel` through the same `mixinSafeOverridePaths` allowlist as `nvsentinel-observability`, with its own `preflight.*` paths. It also adds a `dependencyRefs` entry to an already-chained component (`kai-scheduler`, which must be applied before the preflight controller starts), as the `nvsentinel-observe`, `nvsentinel-quarantine` and `nvsentinel-remediation` mixins do (`nvsentinel-mongodb`, which must be deployed before NVSentinel, which connects to it at startup): `dependencyRefs` merges as a deduplicated union rather than a replacement, which is why it is in `mixinComponentRefSafeForMerge`'s safe set while `valuesFile`, `patches` and `version` are not. See [component catalog](../user/component-catalog.md#preflight-checks) for the values it sets, the namespace label that actually enables injection, and its limitations.

**`nvsentinel-preflight-runai`** is the companion a leaf that declares `runai-cluster` composes with `nvsentinel-preflight` (`spec.mixins: [nvsentinel-preflight, nvsentinel-preflight-runai]`). It adds only a `dependencyRefs` entry ordering `nvsentinel` after `runai-cluster`, which installs the PodGroup CRD on those leaves; `CheckNVSentinelPreflightGangSchedulerRequired` fails a Run:ai bundle that enables preflight without it. It is separate because the resolver rejects a dependency on a component the recipe does not declare, so the edge cannot ride in `nvsentinel-preflight`.

**`nvsentinel-slurm-drain-monitor`** turns on NVSentinel's Slurm drain monitor; every `platform: slurm` leaf composes it (`spec.mixins: [nvsentinel-slurm-drain-monitor]`), turning Slurm drain reasons on Slinky worker pods into `STORE_ONLY` health events. It uses the same allowlist mechanism, via `global.slurmDrainMonitor.enabled` and `slurm-drain-monitor.*` entries on `nvsentinel`'s registry entry, and `CheckNVSentinelSlurmDrainMonitorRequiresSlinky` fails the bundle on a recipe without `slinky-slurm`. See [component catalog](../user/component-catalog.md#slurm-drain-monitor) for what it reads, where its events are visible, and its limitations.

**`npd`** installs the upstream `node-problem-detector` DaemonSet, whose Node Conditions the `nvsentinel-object-monitor` policies read. Unlike the NVSentinel mixins above it contributes a brand-new component name rather than composing overrides onto `nvsentinel`, so it needs no `mixinSafeOverridePaths` entry — a mixin may carry a full `componentRefs` entry for a component no overlay in the chain declares, as long as that component declares no `mixinSafeOverridePaths` allowlist (`npd` declares none; see [recipe.md](../contributor/recipe.md#mixin-composition)). It is supported only on EKS, Kind and RKE2 — the platforms verified to run no NPD of their own. `CheckNPDNotDuplicatingProviderNPD` fails the bundle on every other platform, including GKE and AKS (which run their own), OKE, OpenShift, Talos and anything unverified. See [component catalog](../user/component-catalog.md#node-problem-detector) for which platforms need it and why the policies ship `STORE_ONLY`.

**`nvsentinel-observe`, `nvsentinel-quarantine` and `nvsentinel-remediation`** are the three steps of NVSentinel remediation, adopted one at a time (`spec.mixins: [nvsentinel-observe]`, then swap the name). They set `global.*` toggles and pin `processingStrategy: EXECUTE_REMEDIATION` on the GPU and syslog monitors; observe and remediation also carry the `COMPONENT_RESET` → `GPUReset` action map, and remediation adds the pinned reboot Job image, a three-attempt repair cap and the post-reboot validation rule set (`fault-quarantine.validation.*`), all through the same `mixinSafeOverridePaths` allowlist; every pair sets a shared path, so composing two is a collision error, which is what makes them mutually exclusive. Mixin override keys may not contain a dot, so the GPU-reset template key is `gpureset` rather than upstream's `gpureset-template.yaml`. Each step also sets the same `node-drainer` timing (`deleteAfterTimeoutMinutes`, `evictionTimeoutInSeconds`, `drainGPUPods`, `partialDrainEnabled`). It cannot set the drain mode or the protected namespaces: `userNamespaces` would collide with `nvsentinel-slinky-drainer`, and the namespaces depend on the recipe. So whenever `node-drainer` renders, `aicr bundle` (and `Client.BundleComponents`) generates `systemNamespaces` from the namespaces of every component the recipe declares, and defaults `userNamespaces` to `DeleteAfterTimeout` unless the recipe sets it, sets `podDrainPolicies` (then it is emptied, as the chart requires), or a custom drain owns every node (`pkg/bundler/drainscope`). Like `npd`, each step also carries full `componentRefs` for two components no overlay declares, `psmdb-operator` and `nvsentinel-mongodb`, and wires NVSentinel's `global.datastore.*` to them in place of the chart's embedded `mongodbStore`. A bundle composing a step therefore needs `--system-node-selector`, which `nvsentinel-mongodb` requires. The GPU reset Job's driver root and RuntimeClass are platform facts, set by the platform overlays rather than the mixin. See [component catalog](../user/component-catalog.md#graded-remediation) for what each step does and its prerequisites, and [Drain Scope and Timing](../user/component-catalog.md#drain-scope-and-timing) for the protected namespaces and how to choose a drain mode.

**`nvsentinel-slinky-drainer`** drains quarantined Slurm nodes through Slurm. It composes on a `platform: slurm` leaf alongside `nvsentinel-quarantine` or `nvsentinel-remediation` (`spec.mixins: [nvsentinel-quarantine, nvsentinel-slinky-drainer]`), never with `nvsentinel-observe`. It turns on `node-drainer.customDrain` and empties `node-drainer.userNamespaces` through `nvsentinel`'s `mixinSafeOverridePaths`, adds `dependencyRefs` entries so the plugin's CRD and template exist before NVSentinel starts, and carries full `componentRefs` entries for `slinky-drainer-crds` and `slinky-drainer` (which depends on the CRD component), manifest-only components no overlay declares. `CheckNVSentinelSlurmCustomDrainCoherent` fails the bundle on any other combination, including a Slurm leaf with `nvsentinel-remediation` but without this mixin. See [component catalog](../user/component-catalog.md#slurm-drain-through-slinky).

**`nvsentinel-health-events-analyzer`** turns on NVSentinel's health events analyzer. It reads the datastore a remediation step adds, so it is composed beside one: `spec.mixins: [nvsentinel-remediation, nvsentinel-health-events-analyzer, nvsentinel-node-validation]`, where the remediation step also requires `nvsentinel-node-validation`. It sets `global.healthEventsAnalyzer.enabled`, `processingStrategy: STORE_ONLY` and every rule toggle the chart ships through the same `mixinSafeOverridePaths` allowlist, and sets no path a step sets, so it composes with any of them. `CheckNVSentinelRemediationPipelineCoherent` fails the bundle when the analyzer has no datastore, and when `fault-remediation` runs live without it or with its `MultipleRemediations` rule off. See [component catalog](../user/component-catalog.md#health-events-analyzer) for the rules, where derived events are visible, and why its node conditions need clearing by hand.

**`nvsentinel-event-exporter`** turns on NVSentinel's Event Exporter, composed beside a remediation step because it reads the datastore the step adds. It sets `global.eventExporter.enabled`, the OIDC Secret name, certificate checks and the export filter through the same `mixinSafeOverridePaths` allowlist, and no overlay composes it: the sink endpoint, the OIDC client and the cluster's metadata are per deployment, so they come from `--set` on the bundle command. `CheckNVSentinelEventExporterCoherent` fails the bundle while any of them is missing or still the chart's placeholder. See [component catalog](../user/component-catalog.md#health-event-export) for the Secret to create before deploying and the delivery guarantees.

**`nvsentinel-datastore-eks`** declares the storage edge of NVSentinel's datastore on EKS. An EKS leaf that composes a remediation step lists it after the step (`spec.mixins: [nvsentinel-observe, nvsentinel-datastore-eks]`); it adds `aws-ebs-csi-driver` to `nvsentinel-mongodb`'s `dependencyRefs`, so the driver that provisions the datastore's volumes deploys first. It contributes only `dependencyRefs` to an already-chained component, which `mixinComponentRefSafeForMerge` allows; listed before the step it would introduce `nvsentinel-mongodb` itself, and the step's `type` for that component then fails resolution as an identity conflict. On a cluster that uses the EKS-managed EBS addon, `aws-ebs-csi-driver` stays declared with `enabled: false` and the edge counts as satisfied outside the recipe. See [component catalog](../user/component-catalog.md#graded-remediation).

**`nvsentinel-log-collector`** captures a faulty node's diagnostics before NVSentinel repairs it, composed beside the remediation step and the health events analyzer and node validation that live remediation requires (`spec.mixins: [nvsentinel-remediation, nvsentinel-health-events-analyzer, nvsentinel-node-validation, nvsentinel-log-collector]`), because only live `fault-remediation` runs the collector. It turns on `fault-remediation.logCollector` and `global.inclusterFileServer` together, pins the file server's name and the upload URL that names it, sets must-gather explicitly off and the volume size and cleanup cycle deliberately, all through `nvsentinel`'s `mixinSafeOverridePaths`; it sets no path a step sets. The file server's claim is in `nvsentinel`'s `storageClassPaths`, so `--storage-class` reaches it. `CheckNVSentinelLogCollectorCoherent` fails the bundle without live remediation, with only one of the two settings on, and on a platform where the collector cannot reach the driver (AKS and OKE at their default `gpuStack`, Kind, the EKS `os=amazonlinux` leaves, and the Vera Rubin NVL72 RKE2 and H200 k0s leaves). See [component catalog](../user/component-catalog.md#diagnostics-capture) for where bundles land, how to retrieve them, and the privileges involved.

**`nvsentinel-node-validation`** turns on NVSentinel's lifecycle-manager, which runs a DCGM diagnostic on a new GPU node that is cordoned within 10 minutes of its creation, behind a scheduling barrier from registration, and keeps it cordoned until the test passes. It sets `global.lifecycleManager.enabled` and the `lifecycle-manager.*` paths it owns through the same `mixinSafeOverridePaths` allowlist, sets no path a remediation step sets, and needs no datastore, so it composes alone or beside any step. `nvsentinel-remediation` turns on only fault-quarantine's side of post-reboot validation (`fault-quarantine.validation.*`), so a rebooted node is validated through the lifecycle-manager this mixin runs, and `CheckNVSentinelPostRemediationValidationCoherent` fails a remediation bundle without it. `CheckNVSentinelNodeValidationCoherent` fails the bundle when, among other rules, the new-node criteria lose the cordoned criterion, a test is undefined, or the diagnostic's DCGM hostengine is not deployed where the test looks for it. See [component catalog](../user/component-catalog.md#node-validation) for how new GPU nodes must be cordoned and how to retry or release a node that fails.

**`nvsentinel-external-remediation`** hands a faulty node to a repair system outside NVSentinel, composed beside the remediation step, the health events analyzer and node validation (`spec.mixins: [nvsentinel-remediation, nvsentinel-health-events-analyzer, nvsentinel-node-validation, nvsentinel-external-remediation]`), or beside `nvsentinel-observe` to rehearse in dry run, where no request is created. It adds upstream's `external-remediation` action, which routes a `CUSTOM` health event with that `customRecommendedAction` to an `ExternalRemediationRequest`, and its request template, through `nvsentinel`'s `mixinSafeOverridePaths`; it sets no path a step sets. The template key is `external-remediation`, without upstream's `.yaml` suffix, because mixin override keys may not contain a dot. Nothing routes until the leaf declares a fault, such as a kubernetes-object-monitor policy that emits that event, since no shipped source emits `CUSTOM`. `CheckNVSentinelExternalRemediationCoherent` blocks a bundle with a request action off upstream's contract (its template included) or without `fault-remediation` enabled, with a kubernetes-object-monitor policy that has `recommendedAction: CUSTOM` and no `customRecommendedAction` or an `enabled` or `healthEvent.isFatal` that does not render as `true` or `false`, or with `--dynamic` on a path it reads; it warns when nothing routes to the action. Its rules are in the [validator reference](../contributor/validator.md#shipping-functions). See [component catalog](../user/component-catalog.md#external-remediation) for how to declare a fault, the contract the external system must honor, how to force a release, and how to stop.

**`nvsentinel-maintenance-request`** turns on lifecycle-manager's MaintenanceRequest controller, so an external system or an operator can put a node into maintenance by creating a `MaintenanceRequest`: NVSentinel cordons and drains the node, and deleting the request uncordons it. It sets only `lifecycle-manager.controllers.maintenanceRequest.enabled`, so compose it beside `nvsentinel-node-validation`, which owns `global.lifecycleManager.enabled`, and a quarantine or remediation step. `CheckNVSentinelMaintenanceRequestCoherent` fails the bundle when lifecycle-manager, `fault-quarantine` or `node-drainer` does not render, under `global.dryRun`, or when `fault-quarantine.ruleSets` drops the rule set that matches request events. See [component catalog](../user/component-catalog.md#maintenance-requests) for the request lifecycle, RBAC and recovery.

**`nvsentinel-csp-health-monitor-aws`** and **`nvsentinel-csp-health-monitor-gcp`** turn on NVSentinel's CSP Health Monitor for EKS and GKE, composed beside a remediation step because it stores maintenance events in the datastore the step adds. Each sets `global.cspHealthMonitor.enabled`, its `cspName`, `processingStrategy: STORE_ONLY` and the lead time through `nvsentinel`'s `mixinSafeOverridePaths` allowlist, and no overlay composes them: the cluster name and cloud identity differ per cluster, so they come from `--set` and `--set-json` on the bundle command. `CheckNVSentinelCSPHealthMonitorCoherent` fails the bundle when the mixin's cloud does not match the recipe's service, a per-cluster value is missing or malformed, a timing value is out of range, `processingStrategy` is not `STORE_ONLY`, which keeps NVSentinel from acting on maintenance events at v1.28.0, or (on AWS) `aws.region` is not `us-east-1` or `us-east-2`. See [component catalog](../user/component-catalog.md#cloud-maintenance-events) for the cloud identity each needs.

**Cross-cutting overlays with wildcard criteria** apply across one criteria dimension without being referenced via `spec.base` or listed in `spec.mixins`. The resolver can return multiple independent maximal-leaf overlays for a single query, so a `service: any` overlay is picked up alongside the service-specific maximal leaf and its inheritance chain:

```yaml
# gb200-any.yaml — applies to every GB200 query (any service, any intent)
spec:
  base: base
  criteria:
    service: any         # Wildcard — matches eks, oke, gke, etc.
    accelerator: gb200
  validation:
    deployment:
      checks:
        - operator-health
        - expected-resources
        - gpu-operator-version
        - check-nvidia-smi
      constraints:
        - name: Deployment.gpu-operator.version
          value: ">= v25.10.0"
```

Only use this pattern when the content is truly uniform across the wildcard dimension — if values diverge per service, keep them inline in each service-specific overlay. NCCL performance thresholds, for example, are explicitly **not** a good fit for this pattern: each service has a different network fabric (EFA, TCPXO, RoCE, etc.) and the same bandwidth number is rarely correct across two fabrics. The intent-scoped `gb200-any-training.yaml` and `b200-any-training.yaml` shapes that previously carried cross-service NCCL thresholds were retired (`gb200-any-training` in #1052, `b200-any-training` in #1053) in favor of per-leaf performance blocks. See [Data Architecture](../contributor/recipe.md#criteria-wildcard-overlays) for when to use wildcard overlays vs mixins.

**Merge order:** `base.yaml` (lowest) → intermediate → leaf → mixins (highest)

**Merge rules:**
- Constraints: same-named overridden, new added
- ComponentRefs: same-named merged field-by-field, new added
- `validation.<phase>` blocks merge per-field: `checks` and `constraints` union and deduplicate when non-empty (`constraints` by name, overlay wins on same-name); an explicit empty list (`checks: []` / `constraints: []`) **clears** the inherited list, while an omitted/null field **inherits** it; `nodeSelection` replaced wholesale when set; `timeout`/`infrastructure` overlay-wins-if-non-empty
- `validation.scale` takes only `checks`, with the same inherit/clear/union rule; any other key is rejected. A leaf opts out of an inherited scale opt-in with `checks: []`
- Criteria: not inherited (each recipe defines its own)
- Mixin constraints/components must not conflict with the inheritance chain or other mixins

### Slinky Slurm Inline Components

Leaves that need topology-aware scheduling can optionally add `slinky-topograph` as a fourth `componentRef`. Its `dependencyRefs` include `slinky-slurm`, so it deploys **after** the Slurm cluster chart: `slinky-slurm` renders and owns the `slinky-slurm-config-extra` ConfigMap (from its `configFiles`, mounted into slurmctld via the Controller CR's `configFileRefs`), and Topograph patches only that ConfigMap's `topology.conf` key on each sync, preserving the chart-owned `cgroup.conf`/`gres.conf` keys — Helm has to own the ConfigMap first, or a later `helm upgrade` on `slinky-slurm` would fight Topograph for ownership. The `overrides` block supplies the provider and engine that are specific to each leaf:

```yaml
- name: slinky-topograph
  type: Helm
  valuesFile: components/slinky-topograph/values.yaml
  dependencyRefs:
    - slinky-slurm-operator
    - slinky-slurm-operator-crds
    - slinky-slurm   # deploy after Slurm so Helm already owns config-extra
  overrides:
    provider:
      name: gcp      # cloud provider: gcp | aws | oci | nebius | …
    engine:
      name: slinky   # scheduler consumer: slinky | slurm | k8s | graph

- name: slinky-slurm
  type: Helm
  valuesFile: components/slinky-slurm/values.yaml
  dependencyRefs:
    - slinky-slurm-operator
    - slinky-slurm-operator-crds
  overrides:
    configFiles:
      # Seed so topology.conf exists in slinky-slurm-config-extra from first
      # boot; Topograph overwrites this key after each successful sync.
      # NOTE: helm upgrade resets the key to this seed until the next
      # Topograph sync.
      topology.conf: |
        # Managed by NVIDIA Topograph (engine: slinky). Pre-sync placeholder.
        SwitchName=aicr-preseed Nodes=aicr-preseed-node
    controller:
      extraConfMap:
        TopologyPlugin: "topology/tree"
      # Reload path: the reconfigure sidecar loads Topograph's topology.conf
      # updates into the running slurmctld (rollout hash excludes configFileRefs).
      inplaceReconfigure: true
    # ... GPU GRES and other leaf-specific tuning ...
```

For cloud providers (gcp, aws, oci, nebius, …), `slinky-topograph` requires IAM access to call the cloud's topology API. For GKE, bind a GCP service account that has `roles/compute.viewer` on the project via Workload Identity:

```yaml
overrides:
  provider:
    name: gcp
  serviceAccount:
    annotations:
      iam.gke.io/gcp-service-account: <sa-name>@<project-id>.iam.gserviceaccount.com
```

If you prefer not to bake the GCP service account into the recipe, supply it at bundle time instead:

```bash
aicr bundle --recipe recipe.yaml \
  --set-json 'slinkytopograph:serviceAccount.annotations={"iam.gke.io/gcp-service-account":"<sa-name>@<project-id>.iam.gserviceaccount.com"}' \
  -o ./bundle
```

For `provider.name: dra` (Kubernetes Dynamic Resource Allocation, GA in K8s 1.34), topology is sourced from the DRA API, and no cloud provider IAM or ServiceAccount annotations are needed. Use `dra` for clusters actually running DRA drivers with GPU resource claims. The accelerator domain can come from a node label instead: this repo's `h100-kind-training-slurm` overlay sets `params.accelerator.source: kubernetes-label` with key `nvidia.com/gpu.clique`, and the slinky engine drops nodes without that label from the block domains. A stock Kind cluster carries no such label, so that overlay needs the simulated-GPU cluster its UAT lane builds; the [Slinky Slurm walkthrough](https://github.com/NVIDIA/aicr/blob/main/demos/cuj1-slinky-slurm.md#kind-simulated-gpus) shows how.

### Inference performance constraints

The `inference-perf` performance check reads named entries from
`validation.performance.constraints`. Two are pass/fail **thresholds**
(comparator values, 10% tolerance applied by the evaluator) and the rest are
optional **inputs** that tune the benchmark per accelerator (bare values, no
comparator):

```yaml
validation:
  performance:
    checks: [inference-perf]
    constraints:
      - name: inference-throughput          # >= only; output tokens/sec
        value: ">= 50000"
      - name: inference-ttft-p99            # <= only; TTFT p99 in ms
        value: "<= 2000"
      - name: inference-model               # optional; HF model ID
        value: Qwen/Qwen3-8B
      - name: inference-concurrency-per-gpu # optional; positive integer
        value: "256"
      - name: inference-routing-mode        # optional; dynamo-router or gateway-epp
        value: dynamo-router
      - name: inference-model-cache-storage-class # optional, StorageClass name (EKS example, GKE default is standard-rwo)
        value: gp3
      - name: inference-gpu-memory-utilization # optional; decimal in (0, 1]
        value: "0.5"
```

`inference-model` and `inference-concurrency-per-gpu` resolve with precedence
**recipe constraint > `AICR_INFERENCE_PERF_*` catalog env > compiled default**
(Qwen/Qwen3-8B at 256/GPU). Set them per overlay, exactly as the
throughput/TTFT thresholds already vary per overlay, to pick the right model
and load for each accelerator. The compiled defaults cover overlays that omit
them. Because the thresholds are only meaningful at a specific model and
concurrency, pin the model and concurrency together in an overlay rather than
relying on the global defaults for the inputs.

`inference-model-cache-storage-class` has no compiled default. It resolves
from the recipe constraint, then the
`AICR_INFERENCE_PERF_MODEL_CACHE_STORAGE_CLASS` catalog env, then the
cluster's own default StorageClass. Set it whenever the cluster's default
StorageClass can't attach to the target node's machine family, or the
cluster has no default StorageClass at all, since enabling the cache
without either a configured StorageClass or a cluster default fails
validation.
`inference-routing-mode` resolves from the recipe only, defaulting to
`dynamo-router`; set `gateway-epp` to validate the GAIE/EPP path through the
recipe's inference gateway (agentgateway in the shipped recipes; see
[Declaring the inference gateway](data-extension.md#declaring-the-inference-gateway)). A recipe whose
components include no inference gateway fails a `gateway-epp` run at once
rather than benchmarking a Gateway it does not ship.

`inference-gpu-memory-utilization` resolves from the recipe only and sets
vLLM's `--gpu-memory-utilization` on each worker; unset keeps vLLM's default.
Set it for unified-memory GPUs such as GB10 (DGX Spark), where the default
reservation can exhaust system memory and get the worker OOM-killed.

### NCCL benchmark profile constraint

The NCCL checks (`nccl-all-reduce-bw`, `-net`, `-nvls`) decide applicability
from the recipe's `criteria` against a service + accelerator matrix compiled
into the validator, so a recipe for a service registered only through
external `--data` (or an embedded service on a new accelerator) skips them by
default. The optional `nccl-benchmark-profile` entry in
`validation.performance.constraints` (a bare `{accelerator}/{service}` value,
no comparator) opts such a recipe into one of the embedded benchmarks:

```yaml
validation:
  performance:
    checks: [nccl-all-reduce-bw-net, nccl-all-reduce-bw-nvls]
    constraints:
      - name: nccl-benchmark-profile     # optional; embedded profile to run as
        value: gb200/eks
      - name: nccl-all-reduce-bw-net     # thresholds stay same-named as the checks
        value: ">= 40"
      - name: nccl-all-reduce-bw-nvls
        value: ">= 500"
```

The profile resolves from the recipe only (no env tier) and fails closed on a
malformed or unknown value. Pick the pair whose fabric matches the target
hardware — the profile drives the benchmark's transport template, fabric
discovery, and preflights. See
[Opting external recipes into a benchmark profile](../user/validation.md#opting-external-recipes-into-a-benchmark-profile)
for the valid pairs and skip/fail semantics.

When no embedded pair matches — a genuinely private service+accelerator with a
fabric none of the shipped templates cover — supply the benchmark yourself:
ship a Kubeflow `TrainingRuntime` in your `--data` tree at
`validators/performance/testdata/{accelerator}/{service}/runtime.yaml` and
reference it with the `nccl-benchmark-runtime-ref` constraint (a bare
`{accelerator}/{service}` value). Run `aicr validate --data <dir> ...` so the
referenced file is resolvable; it is read and rendered in place of a baked-in
template, keyed on the recipe's own criteria with no compiled applicability
entry. The runtime owns its fabric wiring (the validator skips service-specific
fabric setup — discovery, preflights, and NVLS/IMEX provisioning — but still
asserts transport for the `-net`/`-nvls` variants), must
declare a `node` replicatedJob, and is mutually exclusive with
`nccl-benchmark-profile`. Laying the file at the embedded testdata path makes it
a drop-in for upstreaming. See
[Supplying a benchmark runtime for a private service](../user/validation.md#supplying-a-benchmark-runtime-for-a-private-service).

### Component Types

**Helm components** (most common):
```yaml
componentRefs:
  - name: gpu-operator
    type: Helm
    valuesFile: components/gpu-operator/values.yaml
    overrides:
      driver:
        version: "580.82.07"
```

The chart version comes from the registry default — see
[Chart Version Pinning](#chart-version-pinning).

#### Kustomize components

```yaml
componentRefs:
  - name: my-app
    type: Kustomize
    source: https://github.com/example/my-app
    tag: v1.0.0
    path: deploy/production
```

The three fields are joined into one Kustomize build target
(`SOURCE//PATH?ref=TAG`), so each is checked when the recipe is resolved
and again when the bundle is built. A value that breaks a rule is rejected
with `INVALID_REQUEST` before the build starts. The one check that waits for
the bundle is whether a `path` without a `source` is an existing directory.

| Field | Rule |
|---|---|
| `source` | A git repository URL in a form Kustomize clones: an `https`, `http`, `ssh` or `file` URL, `user@host:org/repo.git`, or `github.com/org/repo`, each naming the repository after the host. It cannot begin with `-`, or contain whitespace, a control character, `?`, or `//` after the scheme; set the git ref in `tag`. It cannot hold an `@`, which can carry a credential, except to end a plain ssh login such as `git@host:org/repo` or `ssh://git@host/org/repo`. Clone a private repository over ssh with a key, or give git the credential through a credential helper. Drop the user name from a copied HTTPS clone URL such as `https://user@bitbucket.org/team/repo.git`. In an Azure DevOps URL, nothing follows the repository name after `_git/`. A local directory is not a `source`: put it in `path` and leave `source` out. |
| `path` | With a `source`, a path inside the repository: no `..` that leaves the repository, no `?`, and no `_git/` unless the `source` has one. Without a `source`, an existing local directory, resolved against the working directory. A control character is not accepted in either case. A Kustomize URL or a `?ref=` query in `path` is not accepted; split it into `source`, `path` and `tag`. |
| `tag` | A git tag, branch or commit ID. It reaches git exactly as written, so a tag such as `v1.0.0+build.5` or `release/1.4` works. It must be a valid git ref name (see `git check-ref-format`): for example, it cannot contain whitespace, a control character, `..`, `@{` or any of `~ ^ : ? * [ \`, or end with `.lock`. It also cannot begin with `-` or `+`. When omitted, the repository's default branch is built. |

A component must have either `helm` OR `kustomize` configuration, not both.

> **`patches` is not supported.** The `componentRefs[].patches` field is not
> applied by any deployer. An enabled ref that sets `patches` is rejected at
> recipe resolution (rather than silently producing an unpatched bundle), so do
> not use it. See [#1588](https://github.com/NVIDIA/aicr/issues/1588).

#### Component classes

Every embedded registry entry declares a `class`, `core` or `ops`
([ADR-018](https://github.com/NVIDIA/aicr/blob/main/docs/design/018-class-partitioned-bundles.md)).
An entry in an external `--data` registry may omit it and is `core`.

- The classes are ordered `core` < `ops`. `core` is what a plain GPU pod
  needs to run correctly, with its fabric and install prerequisites; `ops` is
  everything else, workload platforms included.
- A component's `dependencyRefs` may name only components of its own class
  or an earlier one. A catalog test resolves every leaf and fails on an edge
  to a later class.
- Monitoring CRD dependencies go to `prometheus-operator-crds` (`core`), not
  to `kube-prometheus-stack` (`ops`).

The class is not part of a recipe and never appears in `recipe.yaml`.
Ordinary bundling ignores it; `aicr bundle --split` partitions the bundle
by it, one directory per class under a set root, as described in
[Split a bundle by class](../user/bundling.md#split-a-bundle-by-class).
The full assignment is in the
[component catalog](../user/component-catalog.md#components).

### Kueue topology-aware scheduling

The `platform=kueue` leaves (`h100-kind-training-kueue`, `h100-gke-cos-training-kueue`, `h100-eks-ubuntu-training-kueue`) show the pattern for an opt-in that differs per provider. Each leaf declares `topograph` (the Kubernetes-scoped component, `k8s` engine, labels nodes) and `kueue` with `topograph` in its `dependencyRefs`, and sets only what is provider-specific:

- `topograph` `overrides.provider.name`: `gcp`, `aws`, or `dra` (Kind, reading the existing `nvidia.com/gpu.clique` node label).
- `kueue` `manifestFiles`: the `Topology` whose levels match the depth that provider produces (`topology-accelerator.yaml` or `topology-tiers-3.yaml`, widest level first, ending in `kubernetes.io/hostname`), then `tas-flavor.yaml`, `cluster-queue-tas.yaml`, and `local-queue.yaml`. Hook weights order them Topology (0), flavor (1), ClusterQueue (5), LocalQueue (10).
- `kueue` `healthCheckAsserts`: required whenever `manifestFiles` is overridden, since the registry check pins `default-flavor`. Assert existence and ClusterQueue `Active`, never node labels; Topograph labels nodes after install.

`default-flavor` stays topology-free, so recipes that do not select `platform: kueue` render as before. See [Topology-aware scheduling](../user/component-catalog.md#topology-aware-scheduling-with-kueue-and-topograph) for IAM requirements and a sample Job.

### External topology-aware scheduling recipe

`examples/tas-dranet` shows how to ship an opt-in recipe as an external `--data` tree layered on the embedded catalog, with no change to default recipes. Its `registry.yaml` declares only what the embedded registry lacks (the Kind-only `tas-dranet-sim` manifest component); `topograph` and `dranet` are reused. Its overlays register a new `platform` value (`tas-dranet`, `tas-dranet-sim`) through `spec.criteria`, so no Go change is needed. A single demo workload (a `PodGroup` constrained on `accelerator.topograph.run/domain`, with per-pod `ResourceClaimTemplate` claims) serves both the hardware overlay and the Kind overlay; the Kind overlay selects Topograph's built-in `tas-lab-multitier.yaml` model so that label exists without hardware.

Two points to note:

- The hardware overlay declares `topograph` and inherits `dranet` from its base leaf (Vera Rubin NVL72 RKE2); another base needs `dranet` added first.
- A leaf for `service: kind` inherits the `kind` base overlay and its GPU stack; to drop components from the bundle use `--set <component>:enabled=false` (only ones nothing else in the recipe depends on), or install only the per-component bundle directories you need.

Native `PodGroup` topology constraints are alpha (Kubernetes 1.37 gates), so the overlays carry `K8s.server.version >= 1.37.0`. See [Topograph with DRANET](../user/component-catalog.md#topograph-with-dranet-external-recipe) and the [example README](https://github.com/NVIDIA/aicr/blob/main/examples/tas-dranet/README.md).

## Preview recipes

Recipe coordinates in AICR carry a maturity classification. The definitions
are governed by [ROADMAP.md](https://github.com/NVIDIA/aicr/blob/main/ROADMAP.md#maturity):

- **Supported** — the upstream recipe resolves and bundles, deploys on real
  hardware, passes its declared validation phases, and has published,
  verifiable evidence.
- **Preview** — the recipe path and evidence are useful for early adoption,
  but AICR does not yet make the complete production support and lifecycle
  commitment required for Supported status.

A Preview coordinate promises that:

- The recipe resolves for the exact coordinate declared as Preview.
- `aicr bundle` generates deployable artifacts for it.
- It passes the repository's static and render gates. KWOK coverage runs on
  every merge to `main` as advisory validation, not a gate.
- Evidence has been published at [www.aicr.run/validation](https://www.aicr.run/validation/), or the coordinate's row in the table below marks it pending and says where it will land. Freshness may lag recipe iteration, so consult the row for its evidence status.

A Preview coordinate deliberately does **not** promise broader coverage.
Per the [Vera Rubin NVL72 Preview epic (#2326)](https://github.com/NVIDIA/aicr/issues/2326),
Preview status carries no commitment to full multi-cloud, DPF / BlueField,
observability, upgrade, or operational-lifecycle support. Any of those may
land later; none is implied by Preview alone.

### Current Preview coordinates

| Coordinate | Setup guide | Evidence |
|---|---|---|
| `cks / h100 / ubuntu / training` | [CoreWeave H100 Setup](cks-h100-setup.md) | pending: live cluster qualification and signed publication to [www.aicr.run/validation](https://www.aicr.run/validation/) tracked in [#2342](https://github.com/NVIDIA/aicr/issues/2342) |
| `cks / rtx-pro-6000 / ubuntu / training` | [CoreWeave RTX PRO 6000 Setup](cks-rtx-pro-6000-setup.md) | pending: live cluster qualification and signed publication to [www.aicr.run/validation](https://www.aicr.run/validation/) tracked in [#2342](https://github.com/NVIDIA/aicr/issues/2342) |
| `rke2 / vera-rubin-nvl72 / ubuntu / training` | [RKE2 Vera Rubin NVL72 Setup](rke2-vera-rubin-nvl72-setup.md) | [validation dashboard](https://www.aicr.run/validation/#/rke2/vera-rubin-nvl72-ubuntu/training) |
| `rke2 / vera-rubin-nvl72 / ubuntu / training / kubeflow` | [RKE2 Vera Rubin NVL72 Setup](rke2-vera-rubin-nvl72-setup.md) | [validation dashboard](https://www.aicr.run/validation/#/rke2/vera-rubin-nvl72-ubuntu/training-kubeflow) |
| `rke2 / vera-rubin-nvl72 / ubuntu / inference` | [RKE2 Vera Rubin NVL72 Setup](rke2-vera-rubin-nvl72-setup.md) | [validation dashboard](https://www.aicr.run/validation/#/rke2/vera-rubin-nvl72-ubuntu/inference) |
| `rke2 / vera-rubin-nvl72 / ubuntu / inference / dynamo` | [RKE2 Vera Rubin NVL72 Setup](rke2-vera-rubin-nvl72-setup.md) | [validation dashboard](https://www.aicr.run/validation/#/rke2/vera-rubin-nvl72-ubuntu/inference-dynamo) |
| `k0s / h200 / ubuntu / training` | [k0s H200 Setup](k0s-h200-setup.md) | [www.aicr.run/validation/#/k0s/h200-ubuntu/training](https://www.aicr.run/validation/#/k0s/h200-ubuntu/training) |
| `nvke / gb200 / ubuntu / training` | [NVKE GB200 Setup](nvke-gb200-setup.md) | pending: published after merge from the `main` validator images ([#3295](https://github.com/NVIDIA/aicr/pull/3295)) |
| `nvke / gb200 / ubuntu / training / kubeflow` | [NVKE GB200 Setup](nvke-gb200-setup.md) | pending: published after merge from the `main` validator images ([#3295](https://github.com/NVIDIA/aicr/pull/3295)) |
| `nvke / gb200 / ubuntu / inference` | [NVKE GB200 Setup](nvke-gb200-setup.md) | pending: the Dynamo leaf's run covers its components; no external LoadBalancer, so the gateway is in-cluster only |
| `nvke / gb200 / ubuntu / inference / dynamo` | [NVKE GB200 Setup](nvke-gb200-setup.md) | pending: validated on hardware; no evidence collected yet |
| `nvke / vera-rubin-nvl72 / ubuntu / training` | [NVKE Vera Rubin NVL72 Setup](nvke-vera-rubin-nvl72-setup.md) | pending: MNNVL measured within one NVLink domain; NIC RDMA east-west unqualified |
| `nvke / vera-rubin-nvl72 / ubuntu / training / kubeflow` | [NVKE Vera Rubin NVL72 Setup](nvke-vera-rubin-nvl72-setup.md) | [validation dashboard](https://www.aicr.run/validation/#/nvke/vera-rubin-nvl72-ubuntu/training-kubeflow) (historical: the recipe has changed since publication) |
| `nvke / vera-rubin-nvl72 / ubuntu / inference` | [NVKE Vera Rubin NVL72 Setup](nvke-vera-rubin-nvl72-setup.md) | pending: the Dynamo leaf's run covers its components; CNCF conformance evidence in [#3695](https://github.com/NVIDIA/aicr/pull/3695); no external LoadBalancer, so the gateway is reachable only in-cluster or through its NodePort |
| `nvke / vera-rubin-nvl72 / ubuntu / inference / dynamo` | [NVKE Vera Rubin NVL72 Setup](nvke-vera-rubin-nvl72-setup.md) | [validation dashboard](https://www.aicr.run/validation/#/nvke/vera-rubin-nvl72-ubuntu/inference-dynamo) (historical: the recipe has changed since publication) |
| `nvke / gb300 / ubuntu / training` | [NVKE GB300 Setup](nvke-gb300-setup.md) | pending: MNNVL measured across two trays with this pairing's runtime; no east-west NIC path |
| `nvke / gb300 / ubuntu / training / kubeflow` | [NVKE GB300 Setup](nvke-gb300-setup.md) | pending: adds Kubeflow Trainer to the training leaf; no evidence collected yet |
| `nvke / gb300 / ubuntu / inference` | [NVKE GB300 Setup](nvke-gb300-setup.md) | pending: the Dynamo leaf's run covers its components; no external LoadBalancer, so the gateway is in-cluster only |
| `nvke / gb300 / ubuntu / inference / dynamo` | [NVKE GB300 Setup](nvke-gb300-setup.md) | pending: validated on hardware from this leaf's own bundle; signed evidence to follow |
| `nvke / gb10 / ubuntu / training` | [NVKE GB10 Setup](nvke-gb10-setup.md) | [www.aicr.run/validation/#/nvke/gb10-ubuntu/training](https://www.aicr.run/validation/#/nvke/gb10-ubuntu/training). Published from two Sparks linked by ConnectX-7. A single-Spark cluster needs its ConnectX-7 kept powered to pass `expected-resources` (see the setup guide) |
| `nvke / gb10 / ubuntu / training / kubeflow` | [NVKE GB10 Setup](nvke-gb10-setup.md) | [www.aicr.run/validation/#/nvke/gb10-ubuntu/training-kubeflow](https://www.aicr.run/validation/#/nvke/gb10-ubuntu/training-kubeflow). Adds Kubeflow Trainer to the training leaf. The default `torch-distributed` runtime image is amd64-only, so set `spec.trainer.image` to an arm64 image such as NGC PyTorch 25.11 |
| `nvke / gb10 / ubuntu / inference` | [NVKE GB10 Setup](nvke-gb10-setup.md) | [www.aicr.run/validation/#/nvke/gb10-ubuntu/inference](https://www.aicr.run/validation/#/nvke/gb10-ubuntu/inference). [Signed evidence](https://github.com/NVIDIA/aicr/blob/main/recipes/evidence/gb10-nvke-ubuntu-inference/40e71d0acb503921edf04eb40233699c/sha256-6e8d7e449d85b321bd898d94c14a78b694ba4665d2173f18d574be7b732a0e74.yaml): deployment 4/4 and conformance 7/7 on two DGX Sparks. The gateway uses ClusterIP and is tested from inside the cluster; the recipe declares no performance checks |
| `nvke / gb10 / ubuntu / inference / dynamo` | [NVKE GB10 Setup](nvke-gb10-setup.md#inference-validation-environment) | [www.aicr.run/validation/#/nvke/gb10-ubuntu/inference-dynamo](https://www.aicr.run/validation/#/nvke/gb10-ubuntu/inference-dynamo). [Signed evidence](https://github.com/NVIDIA/aicr/blob/main/recipes/evidence/gb10-nvke-ubuntu-inference-dynamo/40e71d0acb503921edf04eb40233699c/sha256-00bbc64bd9cd149c165b86b5f613a9f327da364dd8c4af0161585be117e03097.yaml): deployment 4/4 and conformance 8/8 from this leaf's own bundle on two DGX Sparks (historical: the recipe has changed since publication; it predates the performance phase) |
| `mistral / gb300 / ubuntu / training` | [Mistral GB300 Setup](mistral-gb300-setup.md) | pending: dashboard publication to [www.aicr.run/validation](https://www.aicr.run/validation/). [Signed evidence](https://github.com/NVIDIA/aicr/blob/main/recipes/evidence/gb300-mistral-ubuntu-training-gpustack-mistral-managed/728b071aed7124418b1fa9c7f0521e24/sha256-780748f17b682b897ffa836960940ac0a89f3ba7aee0d1601cebca0d2dcefeac.yaml) for `gpuStack=mistral-managed`: deployment 4/4, conformance 5/5 and performance 1/1 (`nccl-all-reduce-bw-nvls` 842 GB/s on two GB300 nodes in one rack) from this leaf's own bundle, generated with AICR v1.5.0, on a cluster created with the provider's GPU Operator. No `operator-managed` run yet, tracked in [#4288](https://github.com/NVIDIA/aicr/issues/4288) |
| `eks / h100 / ubuntu / training / runai` | [Run:ai cluster](../user/component-catalog.md#runai-cluster) | pending: live qualification against a Run:ai control plane tracked in [#3302](https://github.com/NVIDIA/aicr/issues/3302) |
| `gke / h100 / cos / training / runai` | [Run:ai cluster](../user/component-catalog.md#runai-cluster) | pending: dashboard publication to [www.aicr.run/validation](https://www.aicr.run/validation/). [Signed evidence](https://github.com/NVIDIA/aicr/blob/main/recipes/evidence/h100-gke-cos-training-runai-gpustack-gke-default/dbb56e2a4e1e31849b47b0b98968fae7/sha256-8b8186dbe375aae1354fae62397da317ff73733a8bc73bd991e3de9c15b2d2db.yaml) for `gpuStack=gke-default`: deployment 6/6, conformance 10/10 and performance 1/1 (`nccl-all-reduce-bw` 337.6 GB/s on two `a3-megagpu-8g` nodes) from this leaf's own bundle, run by hand under a Run:ai 3.0.26 control plane on the same cluster. No UAT lane yet, tracked in [#3302](https://github.com/NVIDIA/aicr/issues/3302) |
| `eks / h100 / ubuntu / inference / runai` | [Run:ai cluster](../user/component-catalog.md#runai-cluster) | pending: no cluster run yet; live qualification against a Run:ai control plane tracked in [#3302](https://github.com/NVIDIA/aicr/issues/3302) |
| `gke / h100 / cos / inference / runai` | [Run:ai cluster](../user/component-catalog.md#runai-cluster) | pending: dashboard publication to [www.aicr.run/validation](https://www.aicr.run/validation/). [Signed evidence](https://github.com/NVIDIA/aicr/blob/main/recipes/evidence/h100-gke-cos-inference-runai-gpustack-gke-default/dbb56e2a4e1e31849b47b0b98968fae7/sha256-33013a99750408ad27b719f5575ec24c59f2de5aaf27504dad11f48f1fdb5d02.yaml) for `gpuStack=gke-default`: deployment 4/4 and conformance 11 passed, 1 skipped (`robust-controller`, which needs `kubeflow-trainer` or `dynamo-platform` and the leaf has neither, so the leaf has since dropped it) from this leaf's own bundle, run by hand under a Run:ai 3.0.26 control plane on the same cluster; the `runai-serve` step passed on that cluster. No UAT lane yet, tracked in [#3302](https://github.com/NVIDIA/aicr/issues/3302) (historical: the recipe has changed since publication) |

Each platform-neutral `inference` row is the base its Dynamo leaf inherits from; they exist so that resolving `rke2/vera-rubin-nvl72/ubuntu/inference` or `nvke/vera-rubin-nvl72/ubuntu/inference` **without** `--platform` resolves to the Vera Rubin NVL72-safe overlay rather than falling through to the generic `rke2-inference` base.

> **Evidence status (evidence-linked Vera Rubin NVL72 rows).** The recipes have changed since evidence publication (`aicr evidence digest` reports a mismatch against each pointer's `predicate.recipe.digest`); treat the linked evidence as historical precedent for the recipe content at publication time, not as validating the current recipe. The RKE2 Vera Rubin NVL72 rows share the same node-level prerequisites, including the mandatory host `nvidia-imex` masking described in [RKE2 Vera Rubin NVL72 Setup](rke2-vera-rubin-nvl72-setup.md); requirements that follow from the inference chain are inference-only. The NVKE Vera Rubin NVL72 rows do not share them; see [NVKE Vera Rubin NVL72 Setup](nvke-vera-rubin-nvl72-setup.md).

Promotion from Preview to Supported is tracked as its own separately-scoped
work with fresh evidence; a Preview coordinate does not auto-promote by
accumulating passing runs.

## Component Configuration

### Chart Version Pinning

Do not set `version:` (Helm) or `tag:` (Kustomize) on a `componentRef` that
installs the component's registry default. Resolution falls back to the
registry entry's `helm.defaultVersion` / `kustomize.defaultTag` in
`recipes/registry.yaml`, which is the single source of truth for component
versions — bumping a component means bumping the registry default, in one
place. A `Deployment.<component>.version` constraint the new pin no longer
satisfies must move with it
([details](../contributor/recipe.md#version-pinning-is-single-source)).

Pin a version only when the overlay must intentionally diverge from the
registry default. For recipes contributed to this repo (the embedded
catalog), additionally declare that divergence in `versionPinExemptions`
(`pkg/recipe/version_pin_guard_test.go`) with a justification. CI rejects a
non-exempted embedded pin whenever the component has a matching registry
default: a pin that differs from it is undeclared drift, and a pin that
merely repeats it is redundant — it doubles bump churn and shields the
overlay from external registry overrides. Only Helm `version` divergences
can be exempted today: a Kustomize `tag` exemption is rejected because the
BOM variants pipeline cannot yet represent it (extend `tools/bom/variants.go`
first).

External `--data` overlays are not scanned by this guard: at resolution an
explicit pin always wins over the registry default, so external trees may
pin without declaring anything or rebuilding AICR — see
[data extension](data-extension.md#registryyaml-is-required).

This split keeps external data trees composable: an external `--data`
registry that overrides a component's registry default (`defaultVersion` /
`defaultTag`) takes effect for every overlay that does not pin, while an
explicit pin still wins. See
issue [#1616](https://github.com/NVIDIA/aicr/issues/1616).

A Helm pin that changes a component's chart source, name or version also
turns off the chart digest check for a component whose registry entry sets
`helm.defaultDigest`. That digest names the registry's own source, chart and
version, so `aicr bundle --vendor-charts` vendors the pinned chart unchecked
in every recipe that inherits the pin. An overlay cannot supply a digest of
its own: a `componentRef` that sets `archiveDigest` is rejected. To keep the
check on a version you choose, override the registry entry with that version
and its digest instead of pinning in an overlay. See
[Vendoring Charts for Air-Gap](../user/cli-reference.md#vendoring-charts-for-air-gap).

A pin of a component with a `recipes/components/<name>/images.yaml` also
needs an entry in that file for the pinned version, in the repository or in
the `--data` tree's copy. Without one, `aicr mirror list` omits the images
that component's operator launches, with a warning. See
[Declared Images](../contributor/component.md#declared-images).

### Configuration Patterns

**Pattern 1: ValuesFile only** (large, reusable configs)
```yaml
componentRefs:
  - name: cert-manager
    valuesFile: components/cert-manager/eks-values.yaml
```

**Pattern 2: Overrides only** (small, recipe-specific configs)
```yaml
componentRefs:
  - name: nvsentinel
    overrides:
      namespace: nvsentinel
      sentinel:
        enabled: true
```

**Pattern 3: Hybrid** (shared base + recipe tweaks)
```yaml
componentRefs:
  - name: gpu-operator
    valuesFile: components/gpu-operator/values-eks-training.yaml
    overrides:
      driver:
        version: "580.82.07"  # Override just this field
```

A values file is one YAML document whose top level is a mapping. An empty file sets no values, and neither does one that holds only comments, `null` or a lone `---`. Overrides, `--set` and node scheduling flags apply to such a component as to any other. Through v1.x a file with a second document after `---`, even an empty one after a final `---`, loads its first document only and logs a warning that names the file. From v2.0.0 such a file is refused, as [Values files with more than one YAML document](../user/deprecations.md#values-files-with-more-than-one-yaml-document) describes.

### Value Merge Precedence

Values merge from lowest to highest precedence:

```
Base → ValuesFile → Overrides → CLI --set flags
```

**Deep merge:** only specified fields replaced, unspecified preserved. Arrays replaced entirely (not element-by-element).

**Example:**
```yaml
# Base: driver.version="550.54.15", driver.repository="nvcr.io/nvidia"
# ValuesFile: driver.version="570.86.16"
# Override: driver.version="580.13.01"
# Result: driver.version="580.13.01", driver.repository="nvcr.io/nvidia" (preserved)
```

### Runtime Metrics Declarations

A component that queries the runtime Prometheus server declares what it reads in its registry entry ([ADR-026](https://github.com/NVIDIA/aicr/blob/main/docs/design/026-nktp-telemetry-collection.md)); overlays carry none.

```yaml
- name: my-autoscaler
  telemetry:
    promql:
      monitorsFrom: [gpu-operator]   # components whose ServiceMonitors/PodMonitors expose the data
      series: [DCGM_FI_DEV_GPU_UTIL] # RE2, matched against the whole scraped metric name
- name: my-prometheus
  telemetry:
    promqlServer:                    # value paths the bundler owns
      namespaceSelectorPaths:        # one path per monitor kind
        - prometheus.prometheusSpec.serviceMonitorNamespaceSelector
        - prometheus.prometheusSpec.podMonitorNamespaceSelector
      monitorSelectorPaths:
        - prometheus.prometheusSpec.serviceMonitorSelector
        - prometheus.prometheusSpec.podMonitorSelector
      scrapeClassesPath: prometheus.prometheusSpec.scrapeClasses
```

On every bundle path (CLI, `aicrd`, and the SDK's `Client.MakeBundle` and `Client.BundleComponents`), the bundler writes the union of the enabled consumers' declarations into the enabled server's values: namespace selectors naming exactly the `monitorsFrom` namespaces and the server's own (a monitor there may select targets in any namespace), monitor selectors matching every monitor (`matchExpressions: []`, since the chart treats an empty map as unset), and one default scrape class that keeps only the declared series. Prometheus still stores its own per-target series, such as `up`.

A bundle can add to that union without a registry change: `runtimeMetrics.series` and `runtimeMetrics.namespaces` (`--runtime-metrics-series` and `--runtime-metrics-namespace`, `spec.bundle.runtimeMetrics` in a config file, the `runtime-metrics-*` query parameters, and `BundleOptions.RuntimeMetrics`) are merged with the declarations. `Client.BundleComponents` takes no bundle inputs, so it writes the declarations alone. See [Autoscaling on a workload metric](../user/component-catalog.md#autoscaling-on-a-workload-metric).

The bundle fails with `INVALID_REQUEST` when a `monitorsFrom` component is absent or disabled, more than one server is enabled, the server's values already set an owned path, `--set`, `--set-json`, `--set-file` or `--dynamic` targets one, or `runtimeMetrics` is set and no server is enabled or the bundle leaves the server out. A pattern that does not compile fails the registry load. With no server enabled, nothing is injected and `monitorsFrom` is not checked, but the registry declarations are still validated.

**Monitors must use the default scrape class.** A declared source's ServiceMonitors and PodMonitors must not name another class in `spec.scrapeClass`: the series filter is the server's default scrape class, the server defines no other, and the operator rejects a monitor that names a class it doesn't know. The bundler cannot check this, because operators create some monitors at run time.

### Configuration Profiles

A service or OS overlay may declare one configuration profile when the same
criteria combination has multiple qualified ownership modes. The first
embedded adopter is the AKS family: `recipes/overlays/aks.yaml` declares
`gpuStack` (`azure-managed` default, `operator-managed` alternative) over the GPU
driver/toolkit ownership paths.

A declaring overlay uses recipe apiVersion `aicr.run/v1beta2`:

```yaml
kind: RecipeMetadata
apiVersion: aicr.run/v1beta2
metadata:
  name: example-service
spec:
  criteria:
    service: example
  profile:
    name: gpuStack
    description: Who installs the GPU driver.
    default: driver-installed
    values:
      # SHAPE ONLY — not a shippable declaration. Neither value carries
      # the distinguishing constraint ADR-015 requires (see below).
      driver-installed:
        componentRefs:
          - name: gpu-operator
            overrides:
              driver:
                enabled: false
      operator-managed:
        componentRefs:
          - name: gpu-operator
            overrides:
              driver:
                enabled: true
```

**Every value must carry a distinguishing constraint.** ADR-015 requires each
value to declare a validation signal that distinguishes its configuration from
every sibling value's. A value with no constraints at all — or with constraints
identical to a sibling's — does not support the "validated against deployed
config" claim and must not be declared. The snippet above shows the declaration
shape only; it is not a declaration you should copy into an overlay.

**When the distinguishing signal only exists after deployment**, declare it
under the value's `readinessConstraints` instead of `constraints`. Both lists
get the same catalog-load validation (names deduplicate per list; the same
measurement path may appear in both, carrying a pre-condition at generation
and a post-deployment state at readiness), but
`readinessConstraints` are never evaluated at generation time — they route
into `spec.validation.readiness.constraints` and are evaluated fail-closed by
the `aicr validate` readiness pre-flight. Two kinds of state belong here:
externally-grounded cluster state evaluated post-deployment (provider
properties, node labels set at provisioning), and **deployment-outcome
checks** — properties the value's own workload creates (the post-deployment
form of a self-falsified pre-condition, or a node label its DaemonSet applies
after a successful install), which a fresh deployment cannot find in the
pre-deployment snapshot that generation-time constraints are checked against.
Only the externally-grounded kind can **qualify** the value — establish that
the cluster's pre-existing mode matches the selection. An outcome check
observes post-deployment state without establishing which deployment
produced it: the readiness gate compares only the snapshot value, with no
deployment identity, owner, or timestamp binding, so a marker left by an
earlier deployment satisfies a later check. Declare a workload-written
marker only when its producer owns the marker's full lifecycle — clearing
or versioning it when the outcome no longer holds. And because every
value's own success satisfies its own markers, an outcome check can never
distinguish one value from another (ADR-015, "Self-rendered readings do
not qualify").

**Constraint names must be measurement paths a supported snapshot producer
actually emits** — a collector, or a provider projection attached at the
snapshot orchestration layer (e.g. `K8s.aks-gpu-pools.gpu-driver` from
`aicr snapshot --aks-gpu-pools`, or `K8s.oke-addons.nvidia-gpu-plugin` from
`aicr snapshot --oke-addons`) — in
`{Type}.{Subtype}.{Key}` form. The type must be one the snapshot carries —
`K8s`, `GPU`, `OS`, `SystemD`, `NodeTopology`, or `NetworkTopology`.

**Paths are validated when recipe data is loaded, not when a snapshot is
evaluated.** Every constraint name in `spec.constraints`,
`spec.validation.readiness.constraints`, `spec.profile.values.*.constraints`,
and `spec.profile.values.*.readinessConstraints`
is checked against the measurement catalog (`pkg/measurement/catalog.go`) as the
overlay, mixin, or base file is read. A path the catalog cannot address fails
the load with the file, the field, and — where there is a near match — a
suggestion:

```text
[INVALID_REQUEST] overlays/h100-eks-ubuntu-training.yaml: spec.constraints[0]:
[INVALID_REQUEST] unknown key "verison" in subtype "server" of measurement
type "K8s"; did you mean "version"?
```

This closes a false-PASS. Before, a typo'd-but-grammatical path evaluated as
"reading absent from this snapshot", which the resolver treats as a signal to
exclude the overlay gracefully — so the recipe resolved successfully with the
constraint never evaluated. See
[#1783](https://github.com/NVIDIA/aicr/issues/1783).

Three rules follow from how the extractor addresses values, and each is
enforced at load:

- **Subtype-level `context` is not addressable.** `NetworkTopology.identity`
  emits `identifier`, `machineType`, `gpuType`, `linkType`, and `nodeSelector`
  to `context`, which extraction never reads. Only its `data` keys
  (`pf-count`, `rail-count`) can be constrained.
- **Item subtypes require a selector.** `NetworkTopology.pfs` carries only
  `items`, so `NetworkTopology.pfs.rail` is rejected; write
  `NetworkTopology.pfs[0].rail` or `NetworkTopology.pfs[rail=3].pciAddress`.
- **Scalar subtypes reject a selector.** `NetworkTopology.capabilities` has no
  `items`, so the `[0]` / `[key=value]` forms are invalid there and
  `NetworkTopology.capabilities[0].sriov` is rejected. Write
  `NetworkTopology.capabilities.sriov`.

A predicate selector's key is validated too, so
`NetworkTopology.pfs[raill=3].pciAddress` fails at load rather than silently
matching nothing later. Index *values* are not checked — bounds depend on the
snapshot, and an out-of-range index remains a runtime "not found".

Where a producer's key space is genuinely open — `/etc/os-release` fields,
sysctl paths, container image names, node label and taint keys, systemd unit
names and their D-Bus properties — the catalog accepts any key, so those paths
are still only as correct as the author makes them.

**`SystemD` splits at the last dot, every other type at the first.** A SystemD
subtype *is* a unit name that carries a dot (`containerd.service`) while its
D-Bus property keys do not, so `SystemD.containerd.service.ActiveState` names
subtype `containerd.service` and key `ActiveState`. Every other type has
dot-free subtypes and possibly dotted keys, which is what makes
`OS.sysctl./proc/sys/kernel/osrelease` and
`NodeTopology.label.nvidia.com/gpu.present` resolve.

Constraints are then evaluated against the snapshot when one is supplied. A
path that is addressable but absent from a particular snapshot is still the
designed graceful-exclusion signal: the catalog describes what a producer *can*
emit, not what any one cluster does.

Do not borrow paths from `validation.deployment.constraints`, such as
`Deployment.gpu-operator.version`. Those are deployment-phase validator keys
evaluated against a live cluster, not snapshot readings, and `Deployment` is
not a measurement type.

**One name is a node-set form, not a reading path:**
`NodeTopology.gpu-nodes.label`
([#1755](https://github.com/NVIDIA/aicr/issues/1755)). No snapshot producer
emits a `gpu-nodes` subtype; the evaluator synthesizes the GPU-node set from
the snapshot's `NodeTopology.label` readings and quantifies a label predicate
over it. On GKE, GPU nodes carry `cloud.google.com/gke-accelerator` from pool
creation, so the form works at recipe generation and readiness. Elsewhere,
including bare metal and `--data` services, it fails closed at generation and
works only in `validation.readiness.constraints`, where GPU nodes are those
the GPU Operator labels `nvidia.com/gpu.present=true`. Capture the readiness
snapshot after the GPU Operator is running, because GPU nodes it has not
labeled are not checked.
Its value is not the operator grammar but a Kubernetes label selector, the
syntax of `kubectl get nodes -l`, and every GPU node must match it.
`<label-key>=<value>` asserts every GPU node carries the label with exactly
that value, `!<label-key>` asserts no GPU node carries the key, and forms such
as `key!=value`, `key in (a,b)`, a bare `key`, and comma-joined requirements
work the same way. Evaluation fails closed on a truncated node list (a snapshot captured with
`--max-nodes-per-entry` whose cap actually truncated a participating
reading), on an empty GPU-node universe, and on malformed or ambiguous
label readings (an encoding collision between a disambiguated entry and a
distinct dotted label name — see #2003). It is consumed by the GKE
`gpuStack` profile values (the positive form qualifies `bundle-installer`, the
negated form `gke-default`), where each selected value's constraint is
verified at generation when generating from a snapshot (criteria-only
generation has no snapshot evaluator and defers entirely to the
pre-flight) and re-evaluated by the validate readiness pre-flight. Outside a profile declaration, declare it under
`validation.readiness.constraints`, not `spec.constraints` — as a top-level
constraint it would exclude the overlay during snapshot-based generation on
the very cluster the diagnostic exists to fix.

**Which signal qualifies a driver-ownership profile depends on the service.**
The example above names none, which is why it is shape only. `GPU.hardware`
readings do not settle it: `driver-loaded` proves a driver is *present*, not
which mode installed it.

**AKS** projects each GPU agent pool's durable `gpuProfile.driver` property
into a snapshot reading (`K8s.aks-gpu-pools.gpu-driver`). The reading
**qualifies** a selection, it does not make one: the selected value comes
from `--profile` (or the declaration's default), and its recorded constraint
is then checked against the reading — `azure-managed` requires `Install`,
`operator-managed` requires `None`. A `None`-pool snapshot resolved without
`--profile gpuStack=operator-managed` therefore fails closed on the azure-managed
default rather than silently switching values. Unavailable, unknown, or
mixed pool values fail closed against either selection. ADR-015 resolves
this signal. The AKS family above was the first embedded adopter; the GKE
family's `gpuStack` (device-plugin ownership over the #1755 node-set form,
with `advertiser: external` on `gke-default`) is the second.

**OKE** projects the `NvidiaGpuPlugin` cluster add-on's control-plane state
into a snapshot reading (`K8s.oke-addons.nvidia-gpu-plugin`, from the
`--oke-addons` dump). The same qualification rules apply: `oci-managed`
requires `installed`, `operator-managed` requires `absent`, and any other
add-on lifecycle state — or a snapshot captured without the dump — fails
closed against either selection.

**GKE's `bundle-installer` value additionally** projects each GPU pool's
`gpuDriverInstallationConfig.gpuDriverVersion` into a snapshot reading
(`K8s.gke-gpu-pools.gpu-driver-installation`, from the `--gke-gpu-pools`
dump), corroborating the `NodeTopology.gpu-nodes.label` form above. The
label alone proves only that GKE's device plugin has been evicted, not that
the pool was actually created with the managed driver install disabled.
`bundle-installer` requires `Disabled`. Mixed, unrecognized, or unavailable
readings fail closed. `gke-default` declares no constraint on this
reading. It remains the zero-setup default.

**CKS** declares only `gpuStack=coreweave`, with an external GPU advertiser.
Its constraints require `GPU.hardware.driver-loaded` and
`K8s.policy.devicePlugin.enabled` to be `true`; missing or false readings
fail closed. These are prerequisites for the one provider-managed stack,
not a control-plane signal distinguishing driver-installation modes or
proof of the provider stack's health. See
[CoreWeave H100 Setup](cks-h100-setup.md) and
[CoreWeave RTX PRO 6000 Setup](cks-rtx-pro-6000-setup.md).

**Mistral** declares `gpuStack` over who installs the GPU Operator, through the
root `install` key: `mistral-managed` (default, `advertiser: external`) gates
`gpu-operator` off, and `operator-managed` installs it. The values are told
apart by `K8s.policy.installedBy`, the installer of the NVIDIA `ClusterPolicy`:
`mistral-managed` requires `foreign` beside a loaded driver and an enabled
device plugin, and `operator-managed` requires `none || aicr`. An `unknown`
reading fails both. See [Mistral GB300 Setup](mistral-gb300-setup.md).

For other services, introduce selectable driver-ownership modes only once
a signal distinguishing those modes exists, and give both values symmetric
constraints over it. Do not substitute a signal
that reports something adjacent: GKE's
`gke-no-default-nvidia-gpu-device-plugin` label, for instance, governs
device-plugin advertisement rather than driver provisioning
([#1755](https://github.com/NVIDIA/aicr/issues/1755) keeps the two
deliberately separate), so selecting driver modes with it can pick the wrong
configuration on a supported cluster.

Nothing in core admission blocks a constraint-free declaration — the
distinguishability rule is enforced during catalog review. A value without
constraints still resolves, still returns `metadata.selectedProfile`, and still
locks its `ownedPaths`, so shipping one produces a recipe that attests an
unqualified configuration.

Profile declarations are intentionally narrow:

- One declaration may influence a resolved composition. Put it on a shared
  overlay ancestor; mixins cannot declare profiles.
- `default` is required. Profile and value identifiers use
  `[A-Za-z0-9._-]+`, and value names must additionally be unique
  **case-insensitively** (rejected at catalog load): evidence and
  corroboration derive lowercase path segments from the selected value,
  so `Operator-Managed` and `operator-managed` would collapse onto one evidence
  directory.
- A value permits only `constraints` and
  `componentRefs{name,optional,overrides}` in the core mechanism. `valuesFile`,
  component identity/deployment fields, literal dotted keys, nested empty
  maps, and root `overrides.enabled` are rejected. Root `overrides.install`
  is accepted as a bool on a non-optional reference; `install: false` on
  `gpu-operator` or `gpu-operator-ocp` requires `advertiser: external`.
- Override leaves must be JSON/YAML scalar values. Finite numbers and YAML
  timestamps are supported; non-finite `.nan`/`.inf` values are rejected
  because every resolved recipe must remain JSON-serializable. Integers must
  remain within the JSON round-trip-safe range, from -9007199254740991 through
  9007199254740991.
- Every value must assign the same flattened override paths. A profile may
  configure only components already enabled in the surviving composition.
- Profile values may assign overrides only to Helm components. Kustomize
  components do not consume values overrides, so they may be referenced only
  without overrides for presence locking.
- Profile constraints must distinguish sibling modes. They are evaluated
  fail closed during snapshot resolution and remain in the hydrated recipe
  for later validation. This qualification rule is enforced during catalog
  review; core admission does not infer whether arbitrary readings
  semantically distinguish two modes.
- A profile constraint may reuse a constraint name the composition already
  carries **only to tighten it**. Both expressions must be version ranges
  written as a single clause of `>=`, `>`, `<=`, `<` terms; the composition
  then takes their intersection, so a chain floor of `>= 1.32` under a value
  declaring `>= 1.35` resolves to `>= 1.35`, and `>= 1.34.1 < 1.36.0` under
  `>= 1.35` resolves to `>= 1.35 < 1.36.0`. Use this when a value is gated on
  a feature with its own floor (DRA on GKE) that the other values do not
  need. Three cases keep failing closed: a candidate that adds no restriction
  is ignored, an empty intersection is rejected, and any pair that does
  not order — an exact match, `!=`, a node-set label predicate, or an
  expression with `||` alternatives — is rejected as a collision. Two
  same-direction bounds written at different precisions (`>= 1.34` against
  `>= 1.34.1`) are rejected too, with their own message: versions compare at
  the lower precision, so those two read as equal and neither can be called
  stricter. Restate one at the other's precision when you mean to tighten.
- A profile value may declare `advertiser: external` (the GKE `gke-default`
  shape) to record a provider-managed plugin outside the recipe as THE
  `nvidia.com/gpu` advertiser; the vocabulary is closed (empty or
  `external`), and the declaration extends the #1327 dual-advertisement
  gates and closure-locks the allocation-policy selector paths.

Select with `aicr recipe --profile name=value`; omission uses the declared
default. A profiled result uses `aicr.run/v1beta2` and records
`metadata.selectedProfile`, including declaration-wide `ownedPaths`. The
lock on owned paths is enforced per surface:

- **`aicr bundle` static overrides** (any static source — `--set`,
  `--set-json`, `--set-file`, config-file): identical values are
  accepted, divergent values fail closed. Typed sources are always
  rejected for the `enabled` presence key, even when identical.
- **`aicr mirror list` overrides** (`--set`, `--set-json`,
  `--set-file`): the same rules. `mirror list` does not apply a config
  file's `spec.bundle.deployment.set` overrides.
- **`--dynamic` exports**: fail closed on intersection with an owned
  path, regardless of value.
- **argocd-helm install-time values**: any owned-key presence fails
  closed at Helm render time, even when the value is identical.
- **Component presence** (the synthetic `enabled` owned path): removal of
  an owned component fails closed, and profile fragments cannot assign
  `enabled` — so reselecting a profile never adds a component. Presence
  changes are catalog/composition changes.
- **Install gate** (the root `install` owned path): a value may set
  `install: false` to keep a composed component out of the deployment.
  The reference stays in the recipe and in the bundle's emitted
  `recipe.yaml` with `install: false`; a bundle that ships it, or a
  bundle-time `install` override that differs from the selected value,
  fails closed.
- **Optional references**: a `componentRefs` entry with `optional: true`
  owns its override paths but not presence. The bundle may omit the
  component (`--set <component>:enabled=false` or a `bundlers=` list);
  when it ships, its owned paths are locked as above. Recipe resolution
  still requires the component to be enabled. Every value must agree on
  `optional` for a component, an optional reference must assign at least
  one override, and GPU allocation-policy components (`gpu-operator`,
  `nvidia-dra-driver-gpu` and their OCP variants) cannot be optional.
  The GKE-COS, OKE and Mistral `gpuStack` profiles reference `nvsentinel`
  this way.

**Snapshot-driven override — `gpu-operator.driver.enabled`.** When a recipe is
resolved from a snapshot (via `aicr recipe --snapshot` or
`ResolveRecipeFromSnapshot`), AICR reads the sampled GPU node's `driver-loaded`
measurement. When the NVIDIA kernel module is already loaded, AICR injects
`gpu-operator.overrides.driver.enabled=false` as an Overrides entry, so it wins
over base and provider values files.

Explicit `--set` flags at bundle generation, such as
`aicr bundle --set gpuoperator:driver.enabled=true`, retain higher precedence
and can supersede the injection unless the path is profile-owned. Divergent
overrides of profile-owned paths fail closed. `--set` is a bundle-time flag,
not an `aicr recipe` flag.

**Profile ownership.** When a selected profile owns
`gpu-operator.driver.enabled`, auto-detection does not mutate that path. The
selected profile remains authoritative.

**Static activation gate.** Otherwise, injection fires only when the resolved
component values already set `gpu-operator.driver.enabled=false` and carry the
coordinated preinstalled-driver configuration. This prerequisite is independent
of whether the recipe declares an ADR-015 profile. It scopes auto-detection to
statically prepared overlays such as AKS, GKE-COS, and OKE. Bare EKS is skipped
with a warning instead of leaving the Operator half-configured. The EKS
`os=amazonlinux` leaves carry the preinstalled-driver values statically but
declare no profile, so they are not auto-detected either. The policy is
only-false and never forces `true`, so recipes resolved without a snapshot use
their static defaults.

**Snapshot timing.** Capture the snapshot **before** deploying the GPU
Operator. A snapshot taken after an earlier AICR-managed driver install still
reports `driver-loaded=true` and could flip a re-deployment toward driverless
nodes. AICR warns when both `driver-loaded=true` and a gpu-operator
ClusterPolicy are present in the snapshot. See
[Component Catalog › GPU Operator Driver Auto-Detect](../user/component-catalog.md#gpu-operator-driver-auto-detect).

### Typed Slurm accounting configuration

Slurm accounting ownership is resolved after catalog matching; it is not a
criteria dimension and overlays must not author
`configuration.slurm.accounting`. Every Slurm leaf declares stable refs for
`mariadb-operator-crds`, `mariadb-operator`, and
`slurm-accounting-mariadb`. The resolver derives their root `install` gates and
`slinky-slurm.accounting.enabled` from one typed mode:

| Mode | Slinky accounting | MariaDB components |
| --- | --- | --- |
| `disabled` | false | install false |
| `customer-managed` | true | install false |
| `aicr-provided` | true | install true |

The AICR install gate is consumed by `ComponentRef.IsEnabled` before deployer,
mirror, BOM, and health paths. It is not an upstream chart value. Mode-owned
paths are immutable at bundle time. See
[ADR-016](https://github.com/NVIDIA/aicr/blob/main/docs/design/016-slurm-accounting-enablement.md) and the
[Slurm Accounting guide](../user/slinky-slurm-accounting.md).

## Disable a Component in an Overlay

Set `overrides.enabled: false` on a `componentRef` to drop a component a base
recipe would otherwise install. Use this when the target platform already
provides that component — for example a CSP-managed cert-manager on OKE, where
installing a second copy would conflict.

```yaml
# Leaf overlay: the platform supplies cert-manager, so don't install ours.
componentRefs:
  - name: cert-manager
    overrides:
      enabled: false
```

A disabled component is excluded from the recipe's `deploymentOrder` and from
the generated bundle. A dependency edge pointing at it is treated as **already
satisfied** (the component is assumed provided externally), so components that
declare it in `dependencyRefs` — such as `gpu-operator` — still resolve and
order correctly instead of failing with a circular-dependency error. A
`dependencyRefs` entry that names a component which does not exist in the recipe
at all is still an error.

The disabled `componentRef` remains in the resolved recipe's `componentRefs`
(with `overrides.enabled: false`) for transparency, but it cannot be re-enabled at
bundle time — `--set <component>:enabled=true` on a recipe-disabled component
is rejected, because re-enabling a platform-provided component would install a
conflicting second copy. Disabling is therefore an authoring decision: to ship
the component, remove the `enabled: false` override from the recipe/overlay.
See [Enable or disable components](../user/bundling.md#enable-or-disable-components).

## Replace a Component's Health Check in an Overlay

A component's registry health check (`healthCheck.assertFile` in
`recipes/registry.yaml`) can assert a resource that a leaf's values remove.
For example, a leaf might turn off the subchart that installs an asserted CRD.
The check would then fail on every cluster that leaf deploys. When the leaf
should not have the resource, set inline `healthCheckAsserts` on that
component's `componentRef` in the leaf overlay:

```yaml
# Leaf overlay: these values turn off the widgets subchart, so this leaf
# does not assert its CRD.
componentRefs:
  - name: my-operator
    valuesFile: components/my-operator/values-no-widgets.yaml
    # Copy of recipes/checks/my-operator/health-check.yaml without the
    # widgets.example.com assert.
    healthCheckAsserts: |
      apiVersion: chainsaw.kyverno.io/v1alpha1
      kind: Test
      metadata:
        name: my-operator-health-check
      spec:
        steps:
          - name: validate-crds-established
            try:
              - assert:
                  resource:
                    apiVersion: apiextensions.k8s.io/v1
                    kind: CustomResourceDefinition
                    metadata:
                      name: gadgets.example.com
                    status:
                      (conditions[?type == 'Established']):
                        - status: "True"
```

- The inline check replaces the registry check for this leaf and every
  overlay that inherits from it. Nothing is merged, so start from a copy of
  the registry file and remove only the asserts this leaf's values remove.
- Later edits to the registry file do not reach the copy. Update both.
- Set it in an overlay. A mixin that sets `healthCheckAsserts` on a component
  already in the chain is rejected.
- Do not use `healthCheckSkip` for this. It drops the whole check, and is
  meant for rolling back a regressing upstream check.
- For an in-tree leaf, run `make crd-inventory`. It checks the inline asserts
  against the chart rendered with the leaf's values, and reports each asserted
  CRD that render does not install. See "CRD assertions" in the
  [validator guide](../contributor/validator.md).

## File Naming Conventions

File names are for human readability—matching uses `spec.criteria`, not file names.

**Overlay naming:** `{accelerator}-{service}-{os}-{intent}-{platform}.yaml` (platform always last)

| File Type | Pattern | Example |
|-----------|---------|---------|
| Service | `{service}.yaml` | `eks.yaml` |
| Service + intent | `{service}-{intent}.yaml` | `eks-training.yaml` |
| Full criteria | `{accel}-{service}-{os}-{intent}.yaml` | `gb200-eks-ubuntu-training.yaml` |
| + platform | `{accel}-{service}-{os}-{intent}-{platform}.yaml` | `gb200-eks-ubuntu-training-kubeflow.yaml` |
| Mixin (OS) | `os-{os}.yaml` | `os-ubuntu.yaml` |
| Mixin (platform) | `platform-{platform}.yaml` | `platform-kubeflow.yaml` |
| Component values | `values-{service}-{intent}.yaml` | `values-eks-training.yaml` |

## Constraints and Validation

### Constraints

Constraints validate deployment requirements against cluster snapshots:

```yaml
constraints:
  - name: K8s.server.version
    value: ">= 1.33"
  - name: OS.release.ID
    value: ubuntu
  - name: OS.release.VERSION_ID
    value: "24.04"
```

#### Common measurement paths

| Path | Example |
|------|---------|
| `K8s.server.version` | `1.32.4` |
| `OS.release.ID` | `ubuntu`, `rhel` |
| `OS.release.VERSION_ID` | `24.04` |
| `GPU.hardware.model` | `h100`, `l40s` |

**Operators:** `>=`, `<=`, `>`, `<`, `==`, `!=`, or exact match (no operator)

**Add constraints when:** recipe needs specific K8s features, driver versions, OS capabilities, or hardware. Skip when universal or redundant with component self-checks.

### Validation Phases

Optional multi-phase validation beyond basic constraints:

```yaml
# expectedResources are declared on componentRefs, not under validation
componentRefs:
  - name: gpu-operator
    type: Helm
    expectedResources:
      - kind: Deployment
        name: gpu-operator
        namespace: gpu-operator
      - kind: DaemonSet
        name: nvidia-driver-daemonset
        namespace: gpu-operator

validation:
  # Readiness phase has no checks — constraints are evaluated inline from snapshot.
  deployment:
    checks: [expected-resources]
  performance:
    checks: [nccl-all-reduce-bw]
```

**Phases:** `deployment`, `performance`, `conformance` (readiness constraints are evaluated implicitly), and the explicit-only `scale`, which carries `checks` only and never runs as part of the default validation.

An older `aicr` rejects `validation.scale` with an unknown-field error wherever it decodes strictly: in profile-bearing recipes (`aicr.run/v1beta2`), and in every overlay under `aicr recipe validate`. Only when resolving or validating a default-track recipe (`aicr recipe`, `aicr validate`) does it ignore the field. Add `validation.scale` to a profile-bearing overlay only after a release that reads it has shipped, and to a default-track overlay only after that or where only such a release runs `aicr recipe validate`.

### Testing

```bash
# Validate constraints
aicr validate --recipe recipe.yaml --snapshot snapshot.yaml

# Phase-specific
aicr validate --recipe recipe.yaml --snapshot snapshot.yaml --phase deployment

# Run the recipe test suite
go test -v ./pkg/recipe/...
```

## Working with Recipes

### Adding a New Recipe

**When:** new platform, hardware, workload type, or combined criteria

**Steps:**
1. Create overlay in `recipes/overlays/` with criteria and componentRefs
2. If the recipe shares OS constraints or platform components with other overlays, reference existing mixins via `spec.mixins` instead of duplicating (or create new mixins in `recipes/mixins/`)
3. Create component values files if using `valuesFile`
4. Run tests: `make test`
5. Test generation: `aicr recipe --service eks --accelerator gb200 --format yaml`

**Example:**
```yaml
# recipes/overlays/gb200-eks-ubuntu-training.yaml
apiVersion: aicr.run/v1beta1
kind: RecipeMetadata
metadata:
  name: gb200-eks-ubuntu-training
spec:
  base: gb200-eks-training
  criteria:
    service: eks
    accelerator: gb200
    os: ubuntu
    intent: training
  mixins:
    - os-ubuntu
  constraints:
    - name: K8s.server.version
      value: ">= 1.34"
  componentRefs: []
```

#### HGX B200 and B300 with containerized DOCA-OFED

Read this before adding a B200 or B300 recipe that deploys `network-operator`
with `ofedDriver` in its `NicClusterPolicy` and lets `gpu-operator` install the
GPU driver.

The GPU Operator team lists a
[known issue](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/release-notes.html#v26-7-2-known-issues)
for GPU nodes with NVLink 5 or later, "such as NVIDIA HGX B200 and HGX B300
systems". There the GPU driver container starts the NVLink Subnet Manager
(`nvlsm`) beside Fabric Manager. `nvlsm` holds the `ib_umad` kernel module, so
the DOCA-OFED container cannot install, and a DOCA-OFED upgrade can stall with
the node cordoned.

Choose one, in the order NVIDIA recommends:

1. Install DOCA-OFED on the host, and leave `ofedDriver` out of the policy.
2. Use the operating system's inbox drivers, and leave `ofedDriver` out of the
   policy.
3. Keep both drivers in containers and carry the workaround in the recipe. It
   needs GPU Operator v26.7.2 or later and the DMA-BUF prerequisites:
   - Set `driver.nvidiaDriverCRD.enabled: true`,
     `driver.nvidiaDriverCRD.deployDefaultCR: false` and
     `driver.rdma.enabled: false` in the `gpu-operator` values.
   - Ship an `NVIDIADriver` with `spec.default: false` and
     `network.nvidia.com/operator.mofed.wait: "false"` in its `nodeSelector`.
     No other `NVIDIADriver` may be the default: it would keep the GPU driver
     pod running during the DOCA-OFED update.

   No AICR recipe carries this workaround yet.

GB300 NVL72 also uses NVLink 5, but its NVSwitches are in separate switch trays.
The driver container starts `nvlsm` only when an InfiniBand device on the node
has `SW_MNG` in its PCI vital product data, and GB300 NVL72 compute nodes have
none. To check other hardware, run this on a GPU node; any output means the node
is affected:

```bash
sudo grep -l SW_MNG /sys/class/infiniband/*/device/vpd
```

### Updating Recipes

**Updating versions:** bump the component's registry default in
`recipes/registry.yaml`. Overlays inherit it, so no overlay pin needs editing
(see [Chart Version Pinning](#chart-version-pinning)):
```yaml
# recipes/registry.yaml
- name: gpu-operator
  helm:
    defaultVersion: v26.7.3  # Changed from v26.7.2
```

Then update any `Deployment.<component>.version` constraint the new pin no
longer satisfies, such as an exact-match constraint on the old version.

**Adding components:**
```yaml
componentRefs:
  - name: new-component
    valuesFile: components/new-component/values.yaml
    dependencyRefs: [existing-component]  # Optional
```

**Test changes:** `aicr recipe --service eks --accelerator gb200 --format yaml`

### Adding a Component Readiness Gate

A component can declare a **readiness gate** so that, when a bundle is built with `aicr bundle --readiness-hooks`, the deploy blocks until a component-specific signal is actually healthy — not just until the chart's own resources report Ready. This matters for operators whose true readiness lives in a custom resource the deployer can't assess natively (e.g. `gpu-operator`'s `ClusterPolicy` reaching `status.state: ready`).

**Convention:** drop a [Chainsaw](https://kyverno.github.io/chainsaw/) `Test` at `recipes/components/<name>/readiness.yaml`. The bundler discovers the file by path. Components without one are simply not gated. A Test that reads an API group outside the gate's base rules also needs a `deploy.readinessReads` entry in the component's registry entry; see [API groups the gate reads](#api-groups-the-gate-reads).

```yaml
# recipes/components/gpu-operator/readiness.yaml
apiVersion: chainsaw.kyverno.io/v1alpha1
kind: Test
metadata:
  name: gpu-operator-readiness
spec:
  # The gate CLI owns the outer retry/poll loop, so a single assert only needs
  # a short window to confirm the current state.
  timeouts:
    assert: 30s
  steps:
    - name: clusterpolicy-ready
      try:
        - assert:
            resource:
              apiVersion: nvidia.com/v1
              kind: ClusterPolicy
              status:
                state: ready
```

When `--readiness-hooks` is set, the bundler wraps this test into a `NNN-<name>-readiness/` folder containing a `Job` that runs the `gate` CLI (`ghcr.io/nvidia/aicr-gate`). The deploy blocks on that Job — via `helm --wait` for the helm deployer (the gate Job is a `post-install,post-upgrade` hook, and `--wait` blocks on hook completion regardless of `--wait-for-jobs`), or via Argo CD's built-in `batch/Job` health on the next sync-wave for the `argocd`/`argocd-helm` deployers, or by the readiness `helm_release` that ends the component's module call for `terraform` (the same hook, so that release blocks on it). Keep `spec.timeouts.assert` shorter than the gate's per-test timeout so a single poll can't outlast one gate iteration. This is now enforced rather than advisory: the effective budget is the **smaller** of the authored `spec.timeouts.assert` and the caller's per-component budget, so an authored value larger than the caller allows is capped rather than honored. A shorter authored value still shortens the budget as before. That caller budget is the gate's `--timeout` (`defaults.ReadinessGateExecTimeout`, 2m) for a readiness Job, and `defaults.ChainsawAssertTimeout` for `aicr validate --phase deployment` — not the `expected-resources` catalog timeout, which is the outer Job envelope rather than a per-component assertion budget. See [Readiness Gates](../user/cli-reference.md#readiness-gates) for the deploy-time behavior.

**Supported operations.** The gate evaluates the Test in-process against its own read-only ServiceAccount — it ships no Chainsaw binary and shells out to nothing. Only `assert` and `error` are honored; every other operation (`apply`, `create`, `delete`, `patch`, `update`, `script`, `command`, `wait`, `sleep`, `get`, `describe`, `events`, `podLogs`, `proxy`) is rejected before evaluation, as are `catch`, `finally`, and `cleanup` blocks. A readiness test that declares one fails the gate with an invalid-request error naming the offending step.

One action per operation: a `try` entry that sets **both** `assert` and `error` is rejected. Chainsaw evaluates a single action per operation and the executor reaches `assert` first, so the `error` half — the one that forbids a shape — would never run. Split them into separate `try` entries.

A Test declaring no `assert`/`error` operation at all is rejected rather than passing vacuously — a check that evaluates nothing must never report healthy. If the no-op is deliberate, because readiness for that component is enforced some other way, declare it with an annotation on the Test:

```yaml
metadata:
  name: my-component-readiness
  annotations:
    aicr/no-op-check: "true"
```

The rule applies per document, so in a multi-document (`---`) stream each Test that carries no operations needs its own annotation.

An **empty** readiness file — blank, whitespace-only, or nothing but comments and `---` separators — is rejected outright. There is no Test to carry the annotation, so the only honest verdict is a failure; a check whose content was lost to a truncated ConfigMap value or a bad template render must not report healthy.

A multi-document stream may hold **only** Test documents. Once any document in the file is a chainsaw Test, the whole stream is evaluated by the in-process executor, and nothing else reads it — so a raw Kubernetes manifest sitting alongside a Test would be silently ignored while the component still reported ready. Such a stream is rejected by naming the offending document's kind. Ordinary punctuation (a trailing `---`, a comment-only or `null` document) is not content and is skipped.

Resource blocks that omit `metadata.namespace` are scoped to the release namespace (the Job passes it via `--namespace`); cluster-scoped kinds, like the `ClusterPolicy` above, ignore it.

#### API Groups the Gate Reads

Every gate's ServiceAccount can get, list and watch Pods, Nodes, Namespaces, Services, ConfigMaps and Events; Deployments, DaemonSets, StatefulSets and ReplicaSets; Jobs and CronJobs; every `nvidia.com` resource; OLM ClusterServiceVersions; and CustomResourceDefinitions. A Test that reads another API group declares it in the component's registry entry under `deploy.readinessReads`, by group and plural resource name. Each entry adds one read-only rule to that component's gate only:

```yaml
# recipes/registry.yaml
  - name: network-operator
    deploy:
      readinessReads:
        - group: mellanox.com
          resources: [nicclusterpolicies]
```

The bundle fails when a Test's `assert` or `error` reads a group that neither the base rules nor the declaration cover, instead of the gate retrying a forbidden read until its deadline. The check compares groups, not resources: a resource the rules leave out of a covered group is still denied when the gate runs. A declaration cannot name the core group, which holds Secrets, a wildcard or a subresource.

## Best Practices

**Do:**
- Use minimum criteria fields needed for matching
- Keep base recipe universal and conservative
- Use mixins for shared OS constraints or platform components instead of duplicating across leaf overlays
- Always explain why settings exist (1-2 sentences)
- Follow naming conventions (`{accel}-{service}-{os}-{intent}-{platform}`)
- Run `make test` before committing
- Test recipe generation after changes

**Don't:**
- Add environment-specific settings to base
- Over-specify criteria (too narrow = fewer matches)
- Create duplicate criteria combinations
- Duplicate OS or platform content across leaf overlays (use mixins instead)
- Skip validation tests
- Forget to update context when values change

## Testing and Validation

### Automated Tests

Tests in [`pkg/recipe/yaml_test.go`](https://github.com/NVIDIA/aicr/blob/main/pkg/recipe/yaml_test.go) validate:
- Schema conformance (YAML structure)
- Criteria enum values (service, accelerator, intent, OS, platform)
- File references (valuesFile, dependencyRefs)
- Constraint syntax (measurement paths, operators)
- No duplicate criteria
- Merge consistency
- No dependency cycles

### Running Tests

```bash
make test  # All tests
go test -v ./pkg/recipe/...  # Recipe tests only
go test -v ./pkg/recipe/... -run TestNoDuplicateCriteriaAcrossOverlays  # Specific test
```

### Test Workflow

1. Create recipe file in `recipes/`
2. Run `make test` to validate
3. Test generation: `aicr recipe --service eks --accelerator gb200 --format yaml`
4. Inspect bundle: `aicr bundle -r recipe.yaml -o ./test-bundles`

Tests run automatically on PRs, main pushes, and release builds.

## Advanced Topics

### External Data Sources

Integrators can extend or override embedded recipe data using the `--data` flag without modifying the OSS codebase. This enables:
- Custom recipes for proprietary hardware
- Private component values with organization-specific settings
- Extended registries with internal Helm charts
- Rapid iteration without rebuilding binaries
- New criteria values (service / accelerator / OS / intent / platform) admitted at runtime via the catalog-driven [criteria registry](data-extension.md#adding-a-criteria-value) — no rebuild required

See [Data Extension](data-extension.md) for the full walkthrough (folder layout, registry rules, strict mode, debugging). The summary below is for quick reference.

#### Directory structure

```
./my-data/
├── registry.yaml              # Extends/overrides component registry
├── overlays/
│   └── custom-recipe.yaml     # New or override existing recipe
├── mixins/
│   └── os-custom.yaml         # Custom mixin fragments
└── components/
    └── my-operator/
        └── values.yaml        # Component values
```

**Usage:**
```bash
# Recipe generation
aicr recipe --service eks --accelerator gb200 --data ./my-data --output recipe.yaml

# Bundle generation
aicr bundle --recipe recipe.yaml --data ./my-data --deployer argocd --output ./bundle

# Debug loading
aicr --debug recipe --service eks --data ./my-data
```

**Precedence:** Embedded data (lowest) → External data (highest)

**Behavior:**
- Overlays: Same `metadata.name` replaces embedded
- A file at an embedded overlay's path that carries only `spec.profile` adds values to that overlay's profile
- Registry: Merged; same-named components replaced
- Values: External valuesFile references take precedence
- Criteria values: External overlays' `spec.criteria` values become valid CLI / API inputs at runtime via the criteria registry; `--criteria-strict` (or `AICR_CRITERIA_STRICT=1`) rejects external-only values for OSS CI gates

**Validation:**
```bash
aicr --debug recipe --service eks --data ./my-data --output /dev/stdout
aicr recipe --service eks --data ./my-data --format json | jq '.metadata.appliedOverlays'
```

### Regional registry overrides

A handful of components ship images from regional, account-scoped container registries rather than a single public URI. The clearest example today is the AWS EFA device plugin, whose canonical home is `<account>.dkr.ecr.<region>.amazonaws.com/eks/aws-efa-k8s-device-plugin` — a per-region private ECR that every EKS node is auto-authorized to pull from. AWS publishes these add-ons regionally for three reasons: pulls go over the AWS internal backbone (no NAT egress), no Docker Hub / public-registry rate limits, and the image stays available even when the public internet or another region is degraded.

AICR ships a sensible default for each such image (e.g., us-west-2 for `aws-efa`), but customers deploying in a different region need to override the registry's region segment. Two override paths cover the common cases:

**Bundle-time override (single region per bundle).** Use `--set` to bake a specific region into the bundle:

```bash
aicr bundle --recipe recipe.yaml \
  --set awsefa:image.repository=602401143452.dkr.ecr.us-east-1.amazonaws.com/eks/aws-efa-k8s-device-plugin \
  -o ./bundle
```

**Install-time override (one bundle, many regions).** Use `--dynamic` to declare the path as install-time-fillable, then provide the value via `helm install --set` (or your GitOps tool):

```bash
aicr bundle --recipe recipe.yaml \
  --dynamic awsefa:image.repository \
  --deployer helm \
  -o ./bundle

# Per-cluster install
helm install ... --set image.repository=602401143452.dkr.ecr.eu-west-1.amazonaws.com/eks/aws-efa-k8s-device-plugin
```

`--dynamic` is supported with `helm`, `helmfile`, `argocd-helm`, `flux`, `terraform`, and `fleet` deployers; `argocd` does not support it (use `argocd-helm` instead). See [Dynamic Install-Time Values](../user/cli-reference.md#dynamic-install-time-values) for the broader pattern.

**Partition-aware variants.** Standard AWS uses account ID `602401143452`. GovCloud and China use different accounts and URI suffixes:

| Partition | Account ID | URI shape |
|-----------|------------|-----------|
| `aws` (standard) | `602401143452` | `<account>.dkr.ecr.<region>.amazonaws.com` |
| `aws-us-gov` (GovCloud) | `013241004608` | `<account>.dkr.ecr.<region>.amazonaws.com` |
| `aws-cn` (China) | `961992271922` | `<account>.dkr.ecr.<region>.amazonaws.com.cn` |

Substitute the appropriate account and suffix in the `--set` / install-time value.

## Troubleshooting

**Debug overlay matching:**
```bash
aicr recipe --service eks --accelerator gb200 --format json | jq '.metadata.appliedOverlays'
aicr recipe --service eks --accelerator gb200 --format json | jq '.componentRefs[].version'
```

**Common issues:**
| Issue | Solution |
|-------|----------|
| Test: "duplicate criteria" | Combine overlays or differentiate criteria |
| Test: "valuesFile not found" | Create file or fix path in recipe |
| Test: "unknown component" | Use registered bundler name |
| Recipe returns empty | Check criteria fields match query |
| Wrong values in bundle | Verify merge precedence (base → valuesFile → overrides) |

**Validation:**
```bash
make qualify  # Full qualification
make test     # All tests
aicr recipe --service eks --accelerator gb200 --format yaml  # Test generation
```

## Submitting Your Recipe

Recipes that target hardware AICR maintainers cannot independently
re-run require an **evidence bundle** so a reviewer can verify the
recipe without owning the hardware. The bundle is a signed,
OCI-distributed artifact that captures the resolved recipe, the
cluster snapshot, the validator phase results, a CycloneDX BOM, and
a manifest of per-file hashes. It is produced by adding two flags to
the same `aicr validate` invocation you already use to check the
recipe — no separate build step.

### When You Need Evidence

You need an evidence bundle when your PR adds or changes a recipe
whose `criteria` reach hardware or a service that AICR maintainers
cannot independently re-run — most non-H100 GPUs, non-EKS services,
and specialty fabrics fall into this bucket. The recipe-evidence CI
gate posts a sticky Markdown comment on every PR touching
`recipes/**` and flags (warning-only — it does not block merge) any
touched recipe that has no matching per-source pointer under
`recipes/evidence/<recipe>/<src>/`.

The proposed material-slice canonicalization aims to let non-material
edits (comments, formatting, `displayName`, `description`, key-order)
reuse an existing pointer without a fresh bundle. That semantic slice
is **not yet implemented** — today's verifier hashes the normalized
full recipe, so the collapse-to-same-digest behavior is target state,
not current. See
[ADR-007 § Material-slice canonicalization](https://github.com/NVIDIA/aicr/blob/main/docs/design/007-recipe-evidence.md#material-slice-canonicalization-proposed)
for the proposed slice definition.

### Producing the Bundle

Run `aicr validate` against the cluster that exercises your recipe
and add `--emit-attestation` (writes the bundle to disk) and
`--push` (signs and uploads the OCI artifact):

```bash
OWNER="my-github-org"  # replace with your GHCR owner (or replace the whole --push ref below)

# 1. Capture snapshot and resolve the recipe you're contributing.
aicr snapshot --output snapshot.yaml
aicr recipe --service eks --accelerator gb200 --os ubuntu \
            --intent training --output recipe.yaml

# 2. Validate with attestation emission. Replace the OCI ref with a
#    registry you control (GHCR, GitLab Container Registry, Harbor,
#    AWS ECR, Google Artifact Registry, Azure Container Registry,
#    or JFrog Artifactory — any OCI 1.1 registry with Referrers API
#    support).
aicr validate \
  --recipe recipe.yaml \
  --snapshot snapshot.yaml \
  --emit-attestation ./out \
  --push "ghcr.io/${OWNER}/aicr-evidence"

# 3. Commit the SIGNED pointer. The bundle bytes live in OCI; the repo
#    only stores the locator. The blocking Evidence Pointer Contract gate
#    requires a signed pointer committed under the per-source tree
#    recipes/evidence/<recipe>/<src>/<digest>.yaml — NOT a flat
#    recipes/evidence/<recipe>.yaml. <src> is the signer slug
#    (SourceSlug = first 32 hex of sha256(issuer\nidentity)); <digest> is
#    the bundle digest with ':' rewritten to '-'. Don't construct it by
#    hand: step 2 already logged the exact destination as the `copyTo`
#    field of its "evidence pointer written" line, e.g.
#      copyTo=recipes/evidence/<recipe>/<src>/sha256-<digest>.yaml
DEST="recipes/evidence/gb200-eks-ubuntu-training/0123456789abcdef0123456789abcdef/sha256-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef.yaml"  # replace with the copyTo path step 2 logged
mkdir -p "$(dirname "${DEST}")"
cp ./out/pointer.yaml "${DEST}"
git add "${DEST}"
```

> **The signer must be allowlisted.** The blocking *Evidence Pointer Contract*
> gate rejects a committed pointer whose signer is not listed in
> `recipes/evidence/allowlist.yaml` ("signer … is not in the allowlist; add a
> community/partner entry"). Add your verified signer (keyed by its one-way
> `source` slug, or an anchored `identityPattern` for CI) as a
> `community`/`partner` entry in the same PR; maintainer review of that entry is
> the trust gate, and the pointer cannot merge until it exists. See
> [Add your signer to the allowlist](../contributor/evidence-publishing.md#4-add-your-signer-to-the-allowlist).

`--push` signs the bundle (cosign keyless via Sigstore) and attaches it to the
OCI artifact as a Sigstore Bundle referrer. The tag is just a label — the
bundle is pinned by its `sha256:` digest — so omitting it lets aicr derive a
unique per-recipe tag (`<recipe-slug>-<short-fingerprint>`, e.g.
`gb200-eks-ubuntu-training-3f9a1c2b4d5e`).

For the full bundle layout, flag reference, tag derivation, OIDC token
precedence, and registry compatibility notes, see
[Emitting recipe evidence](../user/validation.md#emitting-recipe-evidence).
For the end-to-end producer-and-consumer walkthrough, see the
[Recipe Evidence Demo](https://github.com/NVIDIA/aicr/blob/main/demos/evidence.md).

### Self-Verifying Before You Open the PR

Run the verifier locally — it is the same code the warning-only
recipe-evidence verify gate runs against the committed pointer. (A
second, **blocking** *Evidence Pointer Contract* gate also checks that
the committed pointer is signed and correctly placed under
`recipes/evidence/<recipe>/<src>/<digest>.yaml`; signing locally and
committing the nested pointer, as above, satisfies it.) A clean local
run keeps the sticky comment green:

```bash
RECIPE="gb200-eks-ubuntu-training"                                                # replace with the pointer's recipe segment
SRC="0123456789abcdef0123456789abcdef"                                            # replace with the pointer's signer segment
DIGEST="sha256-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"  # replace with the pointer's file name, without .yaml
# Verify the emitted pointer before committing it...
aicr evidence verify ./out/pointer.yaml
# ...or the committed nested pointer after copying it into place:
aicr evidence verify "recipes/evidence/${RECIPE}/${SRC}/${DIGEST}.yaml"
```

Exit 0 means the signature verified, the predicate parsed, every
manifest/file hash matched, and the per-phase CTRF report digests
matched the predicate. The fingerprint and BOM are only *surfaced*
in the report (signer identity, fingerprint dimensions, phase counts,
BOM info) — they are not cross-checked against the recipe criteria or
registry. A non-zero exit writes a structured
Markdown report describing the specific check that failed. See
[`aicr evidence verify`](../user/cli-reference.md#aicr-evidence-verify)
for the full check list and exit-code semantics.

### What to Include in the PR

The recipe-evidence CI gate posts a Markdown summary as a sticky
comment, so you do not need to inline the verifier output. The
[PR template](https://github.com/NVIDIA/aicr/blob/main/.github/PULL_REQUEST_TEMPLATE.md)
has no dedicated evidence section, so add the following three pieces of
context the verifier cannot infer to the PR description (the Summary or
Implementation Notes section is fine):

- **The OCI ref** of the pushed bundle, digest-pinned, so a
  maintainer can audit it directly:
  `ghcr.io/<owner>/aicr-evidence@sha256:<digest>`.
- **The cluster you attested from** — cloud, accelerator SKU, OS,
  Kubernetes version, node count. The fingerprint dimensions are in
  the predicate, but the human description is what the maintainer
  reads first.
- **Evidence disposition.** If `aicr evidence verify` reported a
  non-zero exit with a `1` in the JSON output's `exit` field
  (signature valid, recorded phase results show failures), include a
  short justification in the PR description. The maintainer either applies the `evidence/known-failure`
  label (not yet created — future state) and merges, or requests changes. See
  [Exit-1 Review Process](../contributor/maintaining.md#exit-1-review-process)
  for what counts as an acceptable reason — broadly: optional check
  not applicable to your hardware, performance ceiling limited by
  your test bed, or a validator under known active rework.

### If You Cannot Push to a Registry

You can still produce a bundle locally without `--push`. The
resulting `./out/summary-bundle/` directory is unsigned but
otherwise complete:

```bash
aicr validate --recipe recipe.yaml --snapshot snapshot.yaml \
  --emit-attestation ./out
aicr evidence verify ./out/summary-bundle
```

The verifier records the signature step as "skipped (unsigned)" and
the manifest-hash chain becomes self-consistency only — useful for
catching accidental corruption during development, but **not
acceptable for the CI gate**, which requires a signed bundle bound
to a committed pointer.

- For mechanical changes that touch `recipes/**` but carry no
  recipe semantics (file renames, comment-only changes, license
  header sweeps, self-bootstrapping evidence-pipeline changes), ask
  a maintainer to apply `evidence/exempt` (not yet created — future state) per the
  [bypass policy](../contributor/maintaining.md#evidenceexempt-bypass-policy).
  Self-applying that label is not appropriate.

"I don't have the hardware right now, please merge" is **not** a
valid exempt path — see the bypass policy's "Inappropriate uses."

### Reference

- [Emitting recipe evidence](../user/validation.md#emitting-recipe-evidence) — user-facing flag reference and bundle layout
- [Recipe Evidence Demo](https://github.com/NVIDIA/aicr/blob/main/demos/evidence.md) — full producer-and-consumer walkthrough
- [Maintaining Recipe Contributions](../contributor/maintaining.md) — maintainer-side review checklist
- [ADR-007](https://github.com/NVIDIA/aicr/blob/main/docs/design/007-recipe-evidence.md) — bundle format and verifier semantics

---

## See Also

- [Data Architecture](../contributor/recipe.md) - Recipe generation process, overlay system, query matching algorithm
- [Components](../contributor/component.md) - Creating new bundlers
- [Maintaining Recipe Contributions](../contributor/maintaining.md) - Maintainer runbook for evidence-backed recipe PRs
- [CLI Reference](../user/cli-reference.md) - CLI commands for recipe and bundle generation
- [API Reference](../user/api-reference.md) - Programmatic recipe access
