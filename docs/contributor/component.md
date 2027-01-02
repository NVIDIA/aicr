# Components

A **component** in AICR is a registry entry pointing to a Helm chart or
Kustomize source that recipes can pull. The catalog lives in
[`recipes/registry.yaml`](https://github.com/NVIDIA/aicr/blob/main/recipes/registry.yaml);
per-component default values live under
[`recipes/components/<name>/`](https://github.com/NVIDIA/aicr/tree/main/recipes/components).
Overlays bind a component to a cluster shape; bundlers turn that
binding into a deployer-specific artifact.

Most components need **no Go code**. The declarative path is one
registry entry plus a `values.yaml`. The legacy
[`pkg/component/generic.go::ComponentConfig`](https://github.com/NVIDIA/aicr/blob/main/pkg/component/generic.go)
is marked `Deprecated` — it is unused in production. The live schema
is [`pkg/recipe/components.go::ComponentConfig`](https://github.com/NVIDIA/aicr/blob/main/pkg/recipe/components.go).

For the recipe data model — overlays, mixins, criteria, merge order
— see [recipe.md](recipe.md). This page is the contributor view for
adding or changing components.

## Where Does My Change Go?

| I want to... | Edit | Guide |
|---|---|---|
| Make an existing chart or kustomization available to recipes | `recipes/registry.yaml` entry | this page |
| Set default values for the chart | `recipes/components/<name>/values.yaml` | this page |
| Pin a chart version | `registry.yaml` `helm.defaultVersion`; an overlay pin only as a declared divergence in `versionPinExemptions` | [recipe.md](recipe.md#version-pinning-is-single-source) |
| Add a bundle-time validation warning | `registry.yaml` `validations:` block | [validator.md](validator.md#component-validations-bundle-time) |
| Add a chainsaw health check | `registry.yaml` `healthCheck.assertFile` + `recipes/checks/<name>/health-check.yaml` | [validator.md](validator.md) |
| Adjust where node selectors land in chart values | `registry.yaml` `nodeScheduling` paths | this page |
| List images an operator launches at run time, for the BOM and `aicr mirror list`, and the values paths that pin those images and the images a chart renders | `recipes/components/<name>/images.yaml` | [Declared Images](#declared-images) |

## Helm vs Kustomize

A component declares **either** `helm:` **or** `kustomize:` — never
both. `ComponentRegistry.Validate` rejects the mixed shape at load.

| Use `helm:` when | Use `kustomize:` when |
|---|---|
| Upstream ships a published Helm chart | Upstream ships only a Git source with `kustomization.yaml` |
| You need `--set` value overrides | You can accept no `--set` support |
| You want `nodeScheduling` injection | You will configure scheduling out-of-band (Kustomize ignores Helm value paths) |

Kustomize limitations to know up front:

- `--set <key>:<path>=<value>` flows through Helm value rendering only; Kustomize components silently ignore overrides.
- `nodeScheduling.system` / `accelerated` paths target Helm values; they do not apply to Kustomize sources.
- The bundler runs `kustomize build` at bundle time and wraps the output as `templates/manifest.yaml` inside the standard local-format folder (see [Local Format and Bundle Classification](#local-format-and-bundle-classification) for the classification rule).

## Adding a Helm Component

**1. Add the registry entry** to `recipes/registry.yaml`:

```yaml
- name: my-operator
  displayName: My Operator
  class: ops  # core or ops (ADR-018); required for every embedded entry
  valueOverrideKeys:
    - myoperator
  helm:
    defaultRepository: https://charts.example.com
    defaultChart: example/my-operator
    defaultVersion: v1.0.0
    defaultNamespace: my-operator
  nodeScheduling:
    system:
      nodeSelectorPaths: [operator.nodeSelector]
      tolerationPaths:   [operator.tolerations]
```

**2. Add the component's row** to the Components table in
[`docs/user/component-catalog.md`](../user/component-catalog.md#components),
with its `class` in the Class column. `TestComponentCatalogClassColumnMatchesRegistry`
fails `make qualify` when a registry entry has no row or the two disagree,
and `TestEmbeddedRegistryDeclaresClass` fails when an embedded entry omits
`class`. Pick the class by the rule in
[recipe.md](recipe.md#registry-recipesregistryyaml): `core` is what a plain GPU pod
needs to run, with its fabric and install prerequisites; `ops` is
everything else, workload platforms included.

**3. Create `recipes/components/my-operator/values.yaml`** with the
chart defaults you want every recipe to start from. Keep this file
minimal and widely applicable — cluster-specific tweaks belong in
`values-<context>.yaml` siblings referenced from an overlay.

```yaml
# fullnameOverride avoids the aicr-stack- prefix on resource names.
fullnameOverride: my-operator

operator:
  replicas: 1
```

**4. Declare the images the operator launches.** If the chart's operator
starts or injects images that the BOM does not find in the render, either in
an `image:` field or as a container argument or environment value, list them
in `recipes/components/my-operator/images.yaml` so the BOM and
`aicr mirror list` include them. See
[Declared Images](#declared-images).

**5. Optional blocks** on the registry entry:

- `validations:` — bundle-time misconfiguration warnings ([validator.md](validator.md#component-validations-bundle-time))
- `healthCheck.assertFile:` — chainsaw conformance assertions ([validator.md](validator.md))
- `upgrades.file:` — path to a `ComponentUpgrades` transition record ([recipe.md](recipe.md#transition-records))
- `sizing.file:` — path to a `ComponentSizing` file of node-count memory tiers ([component-sizing.md](component-sizing.md))
- `manifestFiles:` — manifest YAMLs (paths relative to the recipes data
  root) bundled with the component whenever a recipe references it and the
  componentRef declares none; shipped in the injected `-post` local chart
  after the main release. Ref-declared lists take precedence.
- `storageClassPaths:` — where `--storage-class` is injected
- `sharedStorageClassPaths:` — where `--shared-storage-class` is injected
- `podScheduling.workload.workloadSelectorPaths` — for workload-pod placement
- `gkeCriticalPriority`, `hasSelfRefCRDs`, `manifestsUseChartCRDs`, `diffAPIVersions` — narrow service-specific quirks (see godoc on `ComponentConfig` for when these apply)

**6. Run `make bom-docs`** and commit the regenerated
`docs/user/container-images.md` in the same PR. CLAUDE.md treats this
as a hard rule whenever you change `registry.yaml`, a component's
`values.yaml` or `images.yaml`, or any chart version pin. See [BOM regeneration](#bom-regeneration).

**7. Run `make qualify`.** It covers tests, lint, and the recipe-resolution
suite that parses every registry entry.

## Adding a Kustomize Component

```yaml
- name: my-kustomize-app
  displayName: My Kustomize App
  class: ops  # core or ops (ADR-018); required for every embedded entry
  valueOverrideKeys:
    - mykustomize
  kustomize:
    defaultSource: https://github.com/example/my-app
    defaultPath: deploy/production
    defaultTag: v1.0.0
```

The catalog row (step 2 above) is required here too. No
`recipes/components/<name>/values.yaml` is required — Kustomize
reads its inputs from the upstream source. Reminder: no `--set`
overrides, and `nodeScheduling` paths do not apply.

## Schema Reference

Authoritative definitions live in
[`pkg/recipe/components.go`](https://github.com/NVIDIA/aicr/blob/main/pkg/recipe/components.go).
One-liner per field:

| Field | Purpose |
|---|---|
| `name` | Component identifier; must match `componentRefs[].name` in overlays |
| `displayName` | Human-readable label used in CLI output and bundle templates |
| `class` | Bundle class, `core` or `ops` ([ADR-018](https://github.com/NVIDIA/aicr/blob/main/docs/design/018-class-partitioned-bundles.md)); required on every embedded entry, defaults to `core` in an external `--data` registry. Must match the component's row in `docs/user/component-catalog.md` |
| `valueOverrideKeys` | Alt prefixes for `--set <key>:path=value` matching |
| `helm.defaultRepository` | Helm repo URL injected when an overlay leaves it empty |
| `helm.defaultChart` | Chart name (e.g. `nvidia/gpu-operator`) |
| `helm.defaultVersion` | Default chart version |
| `helm.defaultDigest` | Optional `sha256:<hex>` of the pinned chart archive (the `.tgz`, for OCI charts too). `--vendor-charts` refuses a pulled chart whose bytes differ, for refs that keep the registry's source, chart and version. An overlay or mixin that pins another chart source, name or version leaves that component unchecked in every recipe that inherits the pin, since the entry holds no digest for it. Overlays and mixins cannot set a digest of their own: `componentRefs[].archiveDigest` is rejected there, and a recipe whose `archiveDigest` differs from this digest for the same pin is rejected with `CONFLICT` |
| `helm.defaultNamespace` | Install namespace |
| `helm.namespaceFixed` | Make `helm.defaultNamespace` the only namespace a recipe may set; resolution rejects any other with `ErrCodeInvalidRequest`. For charts whose objects hard-code their namespace (`lws`) |
| `kustomize.defaultSource` | Git repository URL |
| `kustomize.defaultPath` | Subpath within the source |
| `kustomize.defaultTag` | Git tag, branch or commit ID |
| `nodeScheduling.system` | Helm value paths that receive the **control-plane** node selector / tolerations / taints |
| `nodeScheduling.accelerated` | Helm value paths that receive the **GPU node** selector / tolerations / taints |
| `nodeScheduling.system.requireNodeSelector`, `nodeScheduling.accelerated.requireNodeSelector` | Fail the bundle instead of silently skipping injection when the corresponding `--system-node-selector`/`--accelerated-node-selector` flag is omitted and no overlay opts the paths out (see [below](#nodeschedulingsystem-vs-accelerated)) |
| `nodeScheduling.system.requireNodeSelectorIfStorageClassSet`, `nodeScheduling.accelerated.requireNodeSelectorIfStorageClassSet` | Conditional counterpart to `requireNodeSelector`: same enforcement, but only once a `storageClassPaths`/`sharedStorageClassPaths` path resolves to a non-empty value (see [below](#nodeschedulingsystem-vs-accelerated)) |
| `requiredValues` | Value paths a bundle must supply: non-empty once every override is applied, or declared with `--dynamic`. `aicr bundle` fails otherwise, naming the paths ([ADR-029](https://github.com/NVIDIA/aicr/blob/main/docs/design/029-bundle-required-and-secret-inputs.md); see [below](#requiredvalues-and-installtimesecretpaths)) |
| `installTimeSecretPaths` | Value paths that carry a credential. A non-empty value from any source is rejected; `--dynamic` is the only way to supply one, and only the `helm` deployer may ([ADR-029](https://github.com/NVIDIA/aicr/blob/main/docs/design/029-bundle-required-and-secret-inputs.md)) |
| `nodeScheduling.nodeCountPaths` | Where `--nodes` is written |
| `podScheduling.workload.workloadSelectorPaths` | Workload-pod placement |
| `storageClassPaths` | Where `--storage-class` is written |
| `sharedStorageClassPaths` | Where `--shared-storage-class` is written for shared filesystem PVCs |
| `validations` | Bundle-time component check list ([validator.md](validator.md#component-validations-bundle-time)) |
| `healthCheck.assertFile` | Chainsaw assert YAML path (relative to data dir) |
| `upgrades.file` | Path to a `ComponentUpgrades` transition record (relative to data dir); empty means no transition records ([recipe.md](recipe.md#transition-records)) |
| `sizing.file` | Path to a `ComponentSizing` file of node-count memory tiers (relative to data dir); empty means the component is never sized ([component-sizing.md](component-sizing.md)) |
| `ownsCRDs` | Audited assertion that the component solely owns every CRD its chart ships and none uses webhook conversion, so deployers may replace its CRDs on upgrade instead of leaving them at their first-install schema. Audited chart versions are pinned in `pkg/recipe/ownscrds_audit_test.go`. Per-deployer behavior is in the [component catalog](../user/component-catalog.md#upgrading-components-that-own-crds) |
| `ownsCRDsExcludeSubcharts` | Bare subchart names whose CRDs an `ownsCRDs` component does not own. The bundle's `apply-crds.sh` otherwise collects every `crds/` directory in the chart, disabled subcharts included, and would re-apply a CRD another component owns at this chart's schema. `nvsentinel` lists `mongodb-store`, whose Percona CRDs belong to `psmdb-operator`; `nktp` lists `prometheus-crds`, whose CRDs belong to `prometheus-operator-crds`, and `opentelemetry-operator`, whose `conf/crds/` holds Helm templates the collection would otherwise pick up. `TestCRDExclusionsMatchChart` checks each entry against the pinned chart. Valid only with `ownsCRDs` |
| `manifestFiles` | Default manifest YAML paths bundled when the componentRef declares none (ref-declared lists take precedence). No opt-out: an empty ref-declared list is indistinguishable from absent (len == 0 → defaults filled) — to suppress the defaults, declare a replacement list. Helm components only; the loader rejects the combination with `kustomize:` |
| `mixinSafeOverridePaths` | Exact dotted value paths (e.g. `global.tracing.enabled`) a `RecipeMixin` may set on this component via `Overrides`. Empty (the default) means the component hasn't opted into mixin overrides — a mixin introducing it fresh still has unrestricted `valuesFile`/`overrides`, but once the component is already in the chain (or has a non-empty allowlist), every mixin Overrides path is validated against this list ([recipe.md](recipe.md#mixin-composition)). A mixin introducing `dynamo-platform` fresh with other values only warns until v2.0.0 ([Deprecations](../user/deprecations.md#mixins-that-introduce-dynamo-platform-with-a-values-file-or-other-overrides)) |
| `inferenceGateway` | Declares the component as the recipe's inference gateway: `gatewayClass` (required), `gateway` and `dataPlane`. Recipe resolution copies it onto the componentRef, filling each field the ref leaves empty. See [Declaring the inference gateway](../integrator/data-extension.md#declaring-the-inference-gateway) |
| `telemetry.promql` | `monitorsFrom` (components whose monitors expose the data) and `series` (RE2 patterns on the scraped metric name) a component queries from the runtime Prometheus server ([recipe-development.md](../integrator/recipe-development.md#runtime-metrics-declarations)) |
| `telemetry.promqlServer` | `namespaceSelectorPaths`, `monitorSelectorPaths`, `scrapeClassesPath`: value paths the bundler owns on the runtime Prometheus server and fills from the enabled consumers' declarations |
| `argocd.syncRetry` | Default `spec.syncPolicy.retry` (`limit`, `backoff.duration`, `backoff.factor`, `backoff.maxDuration`) for the component's primary Argo CD Application, applied only when the recipe includes every component in `whenComponents`. A bundle-wide sync retry replaces it. `dynamo-platform` uses it to wait out its Grove preflight hook |
| `deploy.wait`, `deploy.timeout`, `deploy.maxRetries` | Install behavior where the component differs from the deployers' defaults. `wait: false` installs without blocking on the workloads, for a component whose custom-resource readiness outlasts a helm `--wait`. `timeout` replaces the helm timeout, as a Go duration in whole seconds (`20m`). `maxRetries` replaces `deploy.sh`'s install attempts and applies only to the helm deployer. The helm, helmfile and terraform deployers apply `wait` and `timeout` to the component's own release. Helmfile and terraform also apply them to its `-pre` and `-post` releases, while the helm deployer's `deploy.sh` matches the component's folder by name only. A `-readiness` gate always keeps its own wait and timeout. An unset `wait` keeps each deployer's setting, terraform's `var.wait` included. `kai-scheduler` sets all three |
| `deploy.crdGroups` | API groups of the CRDs the component's release installs that `deploy.sh`'s orphaned-CRD scan and a bundle set's shared-CRD list cover. Each matches exactly, not as a suffix. Groups that a chart installs only when a value enables a subchart (NFD, the maintenance operator) are attributed in Go, by those values |
| `deploy.readinessReads` | `{group, resources}` entries the component's `readiness.yaml` reads beyond the gate's base rules. Each becomes a `get`/`list`/`watch` rule on that gate's ClusterRole. The group must be a non-core DNS subdomain and each resource a plural name, with no wildcard or subresource. The bundle fails when the Test reads a group nothing covers ([Adding a Component Readiness Gate](../integrator/recipe-development.md#adding-a-component-readiness-gate)) |
| `gkeCriticalPriority`, `hasSelfRefCRDs`, `manifestsUseChartCRDs`, `diffAPIVersions` | Narrow service-specific flags (see godoc) |

## `nodeScheduling.system` vs `accelerated`

This is the field most contributors get wrong on first PR.

- `system` — paths into chart values for workloads that must land on
  **management / control-plane nodes** (e.g., operators, controllers,
  webhooks). The bundler writes the `--system-node-selector` and
  `--system-node-toleration` values here.
- `accelerated` — paths into chart values for workloads that must
  land on **GPU nodes** (e.g., device-plugin DaemonSets,
  driver-validation, DCGM exporters). The bundler writes the
  `--accelerated-node-selector` and `--accelerated-node-toleration`
  values here.

Concrete example from `nvidia-dra-driver-gpu`, which routes both sides:

```yaml
nodeScheduling:
  system:
    nodeSelectorPaths:
      - controller.nodeSelector
    tolerationPaths:
      - controller.tolerations
  accelerated:
    nodeSelectorPaths:
      - kubeletPlugin.nodeSelector
    tolerationPaths:
      - kubeletPlugin.tolerations
```

The controller (a Deployment) lands on management nodes; the kubelet-plugin
DaemonSet lands on GPU nodes — each routed by its own selector/toleration
pair.

A `tolerationPaths` entry may appear under **both** tiers for a DaemonSet that
must run on every node (`nfd` `worker.tolerations` and
`topologyUpdater.tolerations`, `aws-ebs-csi-driver` `node.tolerations`). The
bundler writes such a path once, with the keyed `--system-node-toleration`
entries followed by the `--accelerated-node-toleration` entries, deduplicated;
keyless system entries (the tolerate-all default) are left out so they never
widen a restricted accelerated list. With no accelerated entries at all, the
path receives the system list as given. The usual opt-out (`[]`) and append-mode (non-empty overlay list) rules still
apply. `nodeSelectorPaths` must not be shared: a selector cannot mean "both
node classes".

`gpu-operator` is the exception worth knowing: its `accelerated` block is
tolerations-only. Its operand DaemonSets have no chart/CRD nodeSelector
field — the operator self-places via its GFD/NFD deploy labels — so only
`tolerationPaths: [daemonsets.tolerations]` is routable there (#2474).

Wrong column = workloads land on the wrong node class. A DaemonSet
placed under `system` will miss GPU nodes; an operator under
`accelerated` will refuse to schedule on a cluster with tainted GPU
nodes only.

**`requireNodeSelector`.** By default, a component with `nodeSelectorPaths`
declared silently skips injection when its CLI flag is omitted — many valid
clusters have no distinct node pools, so an unset selector is often
intentional. Set `nodeScheduling.system.requireNodeSelector: true` (or the
`accelerated` counterpart) only when landing on the wrong node class silently
breaks the component, e.g. a StatefulSet whose PVC pins it to a node's zone
and strands it there on a later reschedule (see `slinky-slurm` and
`slurm-accounting-mariadb` in `registry.yaml`). An overlay can still opt a
component's paths out of the requirement with an explicit empty
`nodeSelector: {}` override, same as it opts out of toleration injection.
`--dynamic` is not an equivalent escape hatch: it is rejected on a path that
equals, contains, or is contained by a required path, since deferring any of
those to install time is the same unpinned state the requirement exists to
reject.

**`requireNodeSelectorIfStorageClassSet`.** `requireNodeSelector`'s
conditional counterpart, for a chart whose zone-pinning PVC only exists once
a storage class is configured, not by default. Set
`nodeScheduling.system.requireNodeSelectorIfStorageClassSet: true` (or the
`accelerated` counterpart) when the component's chart defaults to ephemeral
storage (e.g. `emptyDir`), but a non-empty value at one of its
`storageClassPaths` or `sharedStorageClassPaths` paths can switch it to a PVC
at bundle time; a bare bundle of such a component with no storage class
configured stays unaffected, and `--system-node-selector`/
`--accelerated-node-selector` is required only once that PVC is actually in
play. The two flags are mutually exclusive on the same scheduling group, and
`requireNodeSelectorIfStorageClassSet` requires at least one
`storageClassPaths` or `sharedStorageClassPaths` entry to condition on;
`ComponentRegistry.Validate` rejects a registry entry that violates either
rule. `--dynamic` is rejected the same way as for `requireNodeSelector`,
regardless of whether a storage class is configured yet, since one could be
added later without rebuilding the bundle.

### requiredValues and installTimeSecretPaths

Some charts cannot do anything useful without a per-cluster input the recipe
cannot know: a control plane URL, a cluster identifier, a registration token.
Shipping them empty renders a bundle that installs and then fails at the
first hook. `requiredValues` moves that failure to bundle time. Each listed
path must hold a non-empty value once every override (`valuesFile`, overlay,
`--set`, `--set-json`, `--set-file`, scheduling injection) has been applied,
or be declared with `--dynamic`, which defers it to `cluster-values.yaml` at
install. The check runs in `extractComponentValues`, right after
`validateRequiredNodeSelectors`, and fails with `INVALID_REQUEST` naming
every missing path and the flag that supplies it. A dynamic declaration on an
ancestor or descendant of a required path counts as supplying it, the same
intersection rule `requireNodeSelector` uses to reject one. Empty means nil,
a blank string, or an empty map or list; `false` and `0` are settings.

`installTimeSecretPaths` is the companion for credentials. A non-empty value
at one of these paths is rejected whatever wrote it, so no generated bundle,
golden or evidence can carry the secret; `--dynamic` is the only way to
supply it. Because the other deployers persist the filled value (a Flux
ConfigMap, a Fleet values file in Git, Terraform state, an Argo CD
Application spec), a component whose secret path is required or declared
dynamic is rejected on every deployer but `helm`, before values are
extracted, so the operator hears about the deployer before being told to
declare the secret (`helmfile` is rejected too: it reads the file at apply
time but has no stub check). For the `helm` deployer, a required path that
was declared dynamic also gets a guard in the component's `install.sh`: it
resolves the full dotted path in `cluster-values.yaml` and refuses to run
while it is missing or empty, except under `DRY_RUN_FLAG=--dry-run`; a
declaration on an ancestor map is judged on the required leaves written
beneath it. `runai-cluster` is the example in `registry.yaml`;
the operator-facing side is in
[Required and install-time secret inputs](../user/bundling.md#required-and-install-time-secret-inputs).

## `valueOverrideKeys`

`--set <key>:<path>=<value>` matches via `GetByOverrideKey`:

1. The component `name` is checked first.
2. Each entry in `valueOverrideKeys` is then checked.

For `gpu-operator` with `valueOverrideKeys: [gpuoperator]`, both
`--set gpu-operator:driver.version=...` and
`--set gpuoperator:driver.version=...` resolve to the same component.
Pick a key that is easier to type (no hyphens) and document it in the
displayName-adjacent comments if non-obvious. Override keys are
globally unique — `ComponentRegistry.Validate` rejects duplicates.

## Exposing Scheduling Knobs Without New Flags

A recurring first-PR instinct is to add a new CLI flag for every
placement knob a chart exposes — one flag for the controller, one for
the workers, one for a sidecar, and so on. Don't. AICR already models
node placement as **value paths**, not flags, so the existing
primitives cover arbitrary chart depth without growing the CLI surface.

Two separate mechanisms are at work — keep them distinct:

**Path routing.** `nodeScheduling` is registry metadata that maps chart
value paths onto the `system` / `accelerated` node classes (see
[the section above](#nodeschedulingsystem-vs-accelerated)). It selects
*which* chart paths receive a node selector / toleration; it does not
participate in value precedence. The bundler fans `--system-node-selector`
/ `--accelerated-node-selector` (and the matching `*-toleration` flags)
out to **every** declared path, so one flag covers N workloads.

**Value precedence.** Once a path is targeted, its value is resolved
across layers, lowest precedence first:

1. **Component value defaults** — ship sane defaults in
   `recipes/components/<name>/values.yaml`, or per-recipe in an overlay
   `componentRefs[].valuesFile` / inline `overrides`. This is where the
   common case (e.g. a managed cluster's standard node labels) works
   out of the box with no flags at all.
2. **Deploy-time overrides** — `--set <key>:<path>=<value>` reaches any
   value path for last-mile deviations; `--dynamic <key>:<path>` defers
   a path to install time (it is stripped from `values.yaml` into
   `cluster-values.yaml` for the operator to fill in).

Merge order is base → `valuesFile` → overlay `overrides` →
`--set` / `--dynamic`, so a bundle-time override always wins over a
recipe default. The node-class flags (`--system-node-selector` et al.)
write into their routed paths at bundle time, alongside `--set`.

The narrow exception is a **bundler-owned derived integration value**:
when AICR renders both sides of a cross-chart contract and allowing either
side to drift would produce an invalid bundle, the bundler may enforce that
contract after ordinary overrides. The DRA/GPU Operator integration is the
worked example: when opted in, AICR merges the configured DRA eviction label into
`kubeletPlugin.nodeSelector` and writes the same label key to GPU Operator's
`NODE_LABEL_FOR_GPU_POD_EVICTION`. This exception must remain gated on both
components being enabled, must reject dynamic declarations that could move
either managed path to install-time configuration, and must be covered across
every deployer. Ordinary workload placement still uses registry paths and must
not grow a special flag.

**A bundler-owned contract that imposes cluster state must be opt-in.** The DRA
eviction contract also illustrates the limit of the exception. Its selector is
an exact-match `nodeSelector`, so rendering it unconditionally made a node label
a precondition for the kubelet plugin to run at all — and an unlabeled node is
then silently excluded, with `DESIRED=0` only when no node carries the label,
and a successful `helm upgrade` either way. AICR does not
own node labels, cannot verify them at bundle time, and generation is offline,
so it cannot even warn accurately about what a given cluster carries.

The rule that follows: a derived integration value may enforce consistency
between two charts AICR renders, but when it also requires state outside those
charts, the enforcement is opt-in. Absent the opt-in, AICR writes neither side
and owns neither path — no injection, no override protection, no dynamic-path
rejection. The single configuration surface that carries the state (here
`--dra-eviction-node-label` and its config/API/Go equivalents) doubles as the
opt-in, so there is no second boolean and no ambiguous combination. See
[DRA Driver Upgrade Eviction](../user/cli-reference.md#dra-driver-upgrade-eviction)
for the user-facing contract and issue #2469 for the reasoning.

**Deciding where a knob belongs:**

| Situation | Where it goes | Why |
|---|---|---|
| Workload must run on management / control-plane nodes | Path under `nodeScheduling.system` | Inherits `--system-node-selector` automatically |
| Workload must run on GPU nodes | Path under `nodeScheduling.accelerated` | Inherits `--accelerated-node-selector` automatically |
| A pool that is neither (e.g. a dedicated CPU-worker pool) | Leave it out of `nodeScheduling`; target via `--set <key>:that.path.nodeSelector.<label>=<value>` | The two-class model intentionally covers only system vs GPU; everything else is reachable by path |
| Value is cluster-specific and unknown at bundle time | `--dynamic <key>:<path>` | Lands in `cluster-values.yaml` for install-time entry |

"When omitted, inherit from the node class" needs no special logic — a
path listed under `system` / `accelerated` **is** the inheritance.

**Caveat: the chart must actually render the path.** A `nodeSelector`
path only takes effect if the upstream chart template renders it. Some
charts honor only `affinity` / `tolerations` and silently drop
`nodeSelector`, so a declared path becomes a no-op. Verify against the
chart's templates before adding a path. If the chart does not support
it, either pin placement through the `affinity` path the chart *does*
render (as a `values.yaml` default) or omit the path and document the
limitation in a registry comment. The `slinky-slurm-operator` entry in
[`registry.yaml`](https://github.com/NVIDIA/aicr/blob/main/recipes/registry.yaml)
is a worked example of the latter.

## `deploymentOrder`

`RecipeResult.DeploymentOrder` is **derived**, not authored.
`TopologicalSort` in `pkg/recipe/metadata.go` orders components
by `componentRefs[].dependencyRefs` declared in the overlay. Components
with no dependency between them are emitted in alphabetical order
(Kahn's algorithm over a sorted queue), not in the order they are
listed in `componentRefs`. Express
ordering by declaring `dependencyRefs` on the dependent component, not
by writing a separate `deploymentOrder` block.

## Local Format and Bundle Classification

The bundler emits a uniform `NNN-<component>/` layout via
[`pkg/bundler/deployer/localformat`](https://github.com/NVIDIA/aicr/tree/main/pkg/bundler/deployer/localformat).
Classification (single source of truth in `localformat.classify`):

| Recipe shape | Folder kind |
|---|---|
| `helm.defaultRepository` set, no `manifestFiles` | `KindUpstreamHelm` |
| `helm.defaultRepository` set + `manifestFiles` | `KindUpstreamHelm` + `KindLocalHelm` (`-post` injected) |
| `helm.defaultRepository == ""` + `manifestFiles` | `KindLocalHelm` |
| `kustomize.*Tag` or `*Path` set | `KindLocalHelm` (`kustomize build` → `templates/manifest.yaml`) |

If both `helm` and `kustomize` fields are populated, `Validate`
rejects the registry entry — there is no precedence rule because the
shape is invalid. `manifestFiles` are added post-chart; `preManifestFiles`
ship at sync-wave N-1 (e.g., a Namespace with PSS labels the chart
pods depend on).

## Deployers

AICR ships seven output adapters in
[`pkg/bundler/deployer/`](https://github.com/NVIDIA/aicr/tree/main/pkg/bundler/deployer):
`helm`, `helmfile`, `argocd`, `argocd-helm`, `flux`, `terraform`, `fleet`. Each calls
`localformat.Write()` and then layers its own orchestration files
(`deploy.sh`, `helmfile.yaml`, Argo `Application` CRs, Flux
`HelmRelease`s, Terraform module calls, Fleet `fleet.yaml` files with a `GitRepo` or `HelmOp`s). **Components do not need to be deployer-aware** —
the bundler renders per-deployer from one component definition.

### Deployment ordering

**One model, three projections.** Every deployer derives ordering from
the same source: each component's declared `dependencyRefs`. What
differs is how faithfully a deployer's native mechanism can express
that dependency graph. For the concurrent deployers, components with no
path between them are independent and roll out **concurrently**, while a
real dependency **gates** (the dependent waits for its dependency to be
healthy, on Argo CD only under [two
conditions](../user/cli-reference.md#sync-waves-and-child-health)). The `NNN-<name>/` folder numbers reflect `DeploymentOrder`
(a topological serialization) for readability, and drive the two
deliberately linear paths, the helm `deploy.sh` and `--serial` mode,
which install strictly in that order regardless of tiers.

`pkg/recipe` exposes the graph two ways, and deployers pick whichever
fits their mechanism:

- `TopologicalSort` → a flat `DeploymentOrder` (one valid serialization).
- `ComponentRefsTopologicalLevels` → dependency-depth **tiers**, where a
  tier holds exactly the components whose dependencies are all satisfied
  by earlier tiers (so a tier's members are mutually independent).

**flux — the exact DAG.** Flux's `dependsOn` is a native dependency
graph, so the flux deployer projects each component's declared
`dependencyRefs` directly onto it: a `HelmRelease`'s `dependsOn` names
exactly its dependencies' terminal releases, nothing more. This is the
most faithful and most parallel rendering — a component waits only for
what it actually needs — and it reads naturally to flux users because
`dependsOn` mirrors `dependencyRefs` one-for-one. See `declaredDependsOn`.

**terraform — the exact DAG, on the module call.** Terraform's
`depends_on` is a native dependency graph, so the terraform deployer
projects the declared edges onto it the same way flux does, and the two
deployers emit the same edge set for the same recipe. It differs in
where the edge is attached: each component is **one module call**, and
the edge sits on the call, so it orders everything the module contains
rather than one resource inside it. A component's `-pre`, `-post` and
`-readiness` folders become slots on that same module and chain inside
it, so `depends_on = [module.gpu_operator]` covers the component's gate
without naming it — the claim the module boundary is there to make. The
slots are assigned by the same `-pre`/`-post`/`-readiness` suffix test
argocd's `waveForFolder` uses. See `buildComponents` and `phaseOf`.

The readiness slot hardcodes `wait` rather than reading the bundle-wide
variable: an async component (registry `deploy.wait: false`) may
skip waiting on its own workloads, never on the gate that asserts it came
up. The gate Job is a helm hook, so the release blocks on it without
`wait_for_jobs`, and its `timeout` is the gate's own deadline plus the
buffer `deploy.sh` adds, not `var.timeout`.

**argocd / argocd-helm, tiers as sync-wave bands.** Argo CD's
`sync-wave` is a single integer per Application. Applications sharing a
wave sync together, in ordered *bands*, a partial order rather than a
total one. By default a child Application counts as done once it exists.
Argo CD waits for the current wave to be healthy only with a health check
for `Application` objects. `helm install` of an `argocd-helm` bundle creates
every child at once, so the bands order nothing there. See [Sync Waves and
Child Health](../user/cli-reference.md#sync-waves-and-child-health). Because a
component gets one integer, it cannot express "wait for A but not B"
when A and B sit at the same depth, so the DAG is **approximated** by
tiers: `wave = tier*4 + phase`, where the per-component phase orders
`-pre`, primary, `-post`, then `-readiness`. The stride-4 band width keeps
consecutive tiers disjoint, so when Argo CD waits, a tier's readiness gate
blocks the next tier. The cost of the coarser banding is mild
over-constraint (a component waits for its whole prior tier, not just
its own dependencies). See `waveForFolder`.

**helmfile — tiers as sequential sub-helmfiles.** Emits one
`level-N.yaml` sub-helmfile per tier, processed in sequence so each
tier's CRDs land in the cluster's REST mapper before the next tier's
plan is rendered (issue #914). Within a sub-helmfile, `needs:` edges
chain only a component's own `-pre` → primary → `-post` releases;
independent components in the tier carry no edge, so helmfile applies
them concurrently. Cross-tier ordering is the sub-helmfile sequence, not
per-release `needs:` — the same tier approximation as argocd. See
`buildHelmfile`.

**helm — deliberately serial.** The `deploy.sh` installs one component
at a time in `DeploymentOrder`, trading parallelism for the simplest
possible shell. The readiness gates already sequence it correctly.

#### Disabling parallelism (`--serial`)

`aicr bundle --serial` forces every deployer to install components
strictly one at a time in `DeploymentOrder`, an escape hatch for
reproducing the pre-parallelism ordering or bisecting a misbehaving
rollout. It affects the five concurrent deployers: argocd and
argocd-helm fall back to a linear sync-wave per folder (Argo CD waits
for each one only under the same two conditions), flux chains each
`HelmRelease` `dependsOn` to the previous component instead of
projecting the DAG, helmfile chains every release to its predecessor
via `needs:` (one linear apply chain) instead of only within a
component, and terraform chains every module call via `depends_on`. The
helm `deploy.sh` is already serial, so the flag is a no-op for it. Off
by default.

See [index.md](index.md#community-standard-deployment-targets) for
the deployer matrix.

## BOM Regeneration

`docs/user/container-images.md` is rendered fresh from each Helm
chart's actual templates by `make bom-docs`, plus the images each
component declares in its `images.yaml` (see
[Declared Images](#declared-images)). Run it and commit the
regenerated file in the **same PR** whenever you:

- Add or remove a component
- Bump a chart version (in `registry.yaml`, an overlay, or a mixin)
- Change a `values.yaml` in a way that affects which images render
  (image-repo override, subchart enable/disable, etc.)
- Change a component's `images.yaml`
- Change `MirrorExtraAPIVersions` in `pkg/defaults`, the API versions every
  chart is rendered with on top of Helm's own

The BOM's version column and component set are gated at PR time
(`TestCommittedBOMVersionsMatchRegistry` plus the `bom-freshness`
merge-gate job), so a missed regen after a version or component-set
change fails CI. Not gated at PR time is *rendered-image drift* — a
chart pulling a new image with no pin change on our side; `make
bom-check` (a full re-render comparison) is its **opt-in** blocking
check, and the weekly BOM-refresh workflow auto-detects it and opens a
PR. Still run `make bom-docs` locally on any chart-touching change.

### Checking a cluster's running images

Apart from the driver images whose tags it completes from the recipe and the
images a component declares in its `images.yaml`, `aicr mirror list` finds
the images a rendered chart or manifest names. In a
mapping with a nonempty scalar `image:` field, set directly or through a YAML
merge key, it also checks each whole `args`, `command` and `env` value and
the part after the first `=` in an `args` or `command` element that starts
with `-`. It lists such a value when it is a tagged or digested reference
whose registry host contains a `.` or is `localhost`, optionally with a port,
and whose tag is not a Kubernetes taint effect. It skips an `env` value that a
later entry of the same name always replaces. The check applies to any such
mapping, including a custom resource's component spec, such as a
NicClusterPolicy `ofedDriver` with `image:` and `env`. A mapping without such
an `image:` field is not checked this way. `aicr mirror list` misses other
images an operator launches or injects at run time, such as one whose tag the
operator appends itself, one named without such a registry host
(`nvidia/cuda:12.8.0`), one inside a shell command, or one tagged with a
Kubernetes taint effect such as `NoSchedule`.

`aicr mirror check` prints each image a cluster's pods request that the
list does not name in the requested form. It compares the image of every
regular, init and ephemeral container in the pod specs, injected ones such as
`grove-initc` included. Pods absent at export time are not compared, such as
those of a Deployment or GPU node pool scaled to zero, or a Helm hook Job
deleted after it succeeds.

A declared image with no `template`, or whose template does not resolve, is
listed at the reference its `images.yaml` names (see
[Declared Images](#declared-images)). When a `--set` override changes the
registry or tag the operator reads for such an image, the cluster pulls a
reference the list does not name, so the command prints it as missing.

#### Running the comparison

Generate the mirror list to match the deployed bundle:

- Use the aicr release that built the bundle, since `mirror list` reads the
  recipe's values files, manifests and `images.yaml` files from its own
  embedded data.
- Pass the bundle's `--data` directory.
- Pass each image-affecting override with the flag the bundle used, `--set`,
  `--set-json` or `--set-file`. Also pass each entry of a config file's
  `spec.bundle.deployment.set`, which `mirror list` does not read, and each
  install-time value for a `--dynamic` path.

Then compare it with an export of the cluster's pods:

```shell
OUT="$(mktemp -d)"
aicr mirror list --recipe recipe.yaml --format json > "$OUT/mirror.json"
kubectl get pods -A -o json > "$OUT/pods.json"
aicr mirror check --mirror-list "$OUT/mirror.json" --pods "$OUT/pods.json"
```

The export needs `list` on pods, which the built-in `view` ClusterRole grants
when bound cluster-wide. The export holds pod specs, including inline
environment values, so keep it out of the repository and remove `$OUT`
afterward. To compare several exports, such as one per namespace, pass each
with its own `--pods`. An input with no container, such as the export of a
mistyped namespace, is logged with "adds nothing to the comparison".

The command fails when an image is missing or a mismatch. See
[`aicr mirror check`](../user/cli-reference.md#aicr-mirror-check) for its flags
and exit codes.

#### How images match

Both sides are normalized, so `nats:2.10` matches
`docker.io/library/nats:2.10`, and a reference with neither a tag nor a
digest gets the `latest` tag. Each image a pod requests is then:

- **covered** when the list names it in the requested form. A pull by digest
  needs a listed image with its repository and digest. A pull by tag needs
  its tag listed without a digest.
- a **mismatch** when the list names it only in a form a mirror may not
  serve as requested:
  - a pull by digest whose tag is listed without a digest, since the mirror
    holds whatever digest that tag had at mirror time
  - a pull by digest whose digest is listed only under another repository,
    since a registry serves a manifest only under its own repository
  - a pull by tag whose tag is listed with a digest, since whether the mirror
    serves the tag depends on the mirror tool. Zarf, and Hauler before
    v2.1.0, publish an image listed with both a tag and a digest under its
    digest only, and Hauler v2.1.0 and later also publish the tag.
- **missing** otherwise.

Pods must name the upstream references. If an admission webhook such as
Zarf's agent rewrites them, every pull by tag prints as missing. A pull by
digest prints as a mismatch when the list names its digest, and as missing
otherwise. Compare a cluster that pulls through a registry mirror configured
in the nodes' container runtime instead.

#### Reading the output

The command prints one tab-separated line per image that is not covered, sorted.
A line is `missing<TAB>reference` or `mismatch<TAB>reference<TAB>reason`. Each image
prints once, by its normalized reference. Mirror a missing image by hand by
that reference. Resolve a mismatch by mirroring the image in the requested
form, or by confirming the mirror tool serves it that way. Then pass
`--fail-on-mismatch=false` so that a mismatch does not fail the run.

The output also lists images no component deploys, such as a model server,
the CNI, kube-proxy and a managed provider's add-ons. Images mounted as pod
volumes are not compared, and neither is the container runtime's sandbox
(pause) image, which no pod spec names. The command logs each `mirror list`
discovery warning, since that component may be missing images.

## Declared Images

Rendering a chart finds only the images its templates name. An operator
often launches more at run time, such as the operands it starts, the init
containers it injects, or a proxy for each resource it manages. Some of
those names are compiled into the operator, so no render can find them.
The BOM and `aicr mirror list` also read
`recipes/components/<name>/images.yaml`, which lists them by hand. An image
the chart passes to its operator as a container argument or environment value
is found from the render only under the rules in
[Checking a cluster's running images](#checking-a-clusters-running-images).
Declare any other such image, such as `nvidia/cuda:12.8.0` or one inside a
shell command.

```yaml
component: example-operator
charts:
  - repository: oci://registry.example.com/charts
    chart: example-operator
    sourceVersion: v1.2.0
    launched:
      - image: registry.example.com/example/init:v1.2.0
        source: Init container the operator injects into the pods it manages.
```

- A `charts` entry is the unit the file is keyed on. It names a chart by
  repository, chart and version, like `crds.yaml`, so a pin bump has no
  entry until someone adds one for the new version.
- `launched` lists the images the chart's operator launches at run time.
  Each image is the reference at the component's default values, with a
  tag or digest. Its `source` says where the reference comes from, such
  as the env var or flag the operator reads or a default compiled into it.
  Read it from the chart and operator source at that version, and check
  that it pulls, for example with `crane digest`.

  A `launched` item can also record how its image is pinned by digest,
  with `pins` or `blockedBy` in the forms a `rendered` item uses, described
  below. List in `pins` each chart value the operator reads that pins this
  image alone, such as a tag the chart passes it in an env var. Give
  `blockedBy`, the https URL of the upstream issue, when no chart value
  can, such as for a reference the operator compiles in or a value that
  sets several images. An item takes at most one of them, and an image
  declared by digest takes neither. With a `template`, `pins` still name
  chart values, and `image` gives the repository and tag their forms write.

  ```yaml
  launched:
    - image: registry.example.com/example/init:v1.2.0
      template: '{{env "INIT_REGISTRY"}}/example/init:{{env "INIT_TAG"}}'
      source: INIT_REGISTRY and INIT_TAG env, set from init.registry and init.tag.
      pins:
        - tag: init.tag  # the value holds <tag>@sha256:<digest>
    - image: registry.example.com/example/proxy:v1.2.0
      source: Default compiled into the operator.
      blockedBy: https://github.com/example/example/issues/2
  ```

  No pin path of an entry, launched or rendered, may equal or lie under
  another, since a value holds one pin. The one exception is an image that
  several items write the same way, in one list or in both. Those items may
  share a pin identical in form, path and `clearTag`. A launched item of a
  `manifests` entry takes `blockedBy` but not `pins`. Set its reference by
  digest in the vendored manifest instead, or give `blockedBy` when that
  cannot be done. Both keys are optional until every launched image records
  one. Only the parser reads them today. Probing and writing launched pins
  follow in [#3662](https://github.com/NVIDIA/aicr/issues/3662).
- `template` rebuilds the reference from the rendered containers. Add one
  whenever the reference comes from the chart render, such as an env var
  or flag on the operator container. An image whose reference only a
  component manifest sets takes no template, and a template reads no env
  var, flag or container name that a component manifest also sets.
  `image` stays the reference at the base `values.yaml`. The template is a
  Go `text/template` with these
  functions. Each fails when the render sets more than one distinct
  value, and each but `envOr` fails when it sets none:
  - `env NAME`, the value of env var `NAME` on any container
  - `envOr NAME FALLBACK`, the same as `env`, except that it is
    `FALLBACK` when no container sets `NAME`. With no container setting
    `NAME`, it fails when a container takes env vars from `envFrom`,
    which can set `NAME`.
  - `containerEnv CONTAINER NAME`, the same as `env` on containers named
    `CONTAINER`, for a name several containers set differently
  - `arg FLAG`, the value of `FLAG`, written with its dashes, as
    `FLAG=value` or `FLAG value` in a container's command or args
  - `imageTag CONTAINER`, the tag of that container's image

  Use `imageTag` only when the operator reads the tag from its own image.
  A tag it compiles in, such as its build version, goes in the template
  as a literal when no chart value changes it. Use `envOr` when the chart
  renders the env var only under an override and the operator uses a
  compiled-in value otherwise, with that value as `FALLBACK`.

  A template that yields a reference with neither a tag nor a digest
  resolves to it tagged `latest`, the image a node pulls, so `image`
  ends in `:latest` too.

  ```yaml
  - image: registry.example.com/example/init:v1.2.0
    template: '{{env "INIT_REPOSITORY"}}:{{imageTag "manager"}}'
    source: INIT_REPOSITORY env of the operator, tagged with its own tag.
  ```

  `make bom-docs` fails unless the template resolves to `image` in the
  render of each chart version it surveys, the registry pin and every
  overlay or mixin variant, with the base `values.yaml`. The component's
  manifests are rendered too, with that `values.yaml` the way every
  deployer but Flux renders them, and one that does not render fails the
  check. Flux ships manifests unrendered in a generated `<name>-pre` or
  `<name>-post` chart and renders them with that chart name and the AICR
  version, so a manifest that reads `.Chart.Name` or `.Chart.Version`
  renders differently there. The check needs a chart render, so
  `-skip-helm` and a chart that fails to render skip it, and
  `make bom-docs` fails on a failed render anyway. `aicr mirror list` also
  resolves the template, against the chart render only and not the
  component's manifests. So `make bom-docs` also fails when a template reads
  a value from one of the component's manifests, such as an env var, a flag
  or an image tag, even when the template resolves to `image`. A reference
  the operator compiles in, which no value changes, needs no template.
- `rendered` lists the images the chart renders by tag at the component's
  values, or with the value its `enabledBy` names on, each with how to pin
  it by digest. An entry needs `launched` or
  `operators`, or a `rendered` list, or both. With no `operators`, a chart
  version whose operator launches no image and whose chart renders none by
  tag has no valid entry, so a file cannot
  record a `rendered` list for another version the BOM surveys. Each
  item's `image` is the reference the chart renders, with its tag, and the
  item has exactly one of a non-empty `pins` and `blockedBy`. The `pins`
  of an image's items together list every values path that renders the
  image. `blockedBy` is the https URL of the upstream issue, for an image
  no chart value can pin. It also covers an image whose pin the
  check below cannot verify, and its URL is then the upstream issue asking
  for the chart change that would let it. Each pin names one value that
  pins the image, as a dot-separated path of map keys into the chart's
  values, in exactly one form. A path cannot index a list or escape a dot,
  so `workers[0].image` and `a\.b` are rejected. The example below shows
  each form.

  ```yaml
  rendered:
    - image: registry.example.com/example/operator:v1.2.0
      pins:
        - reference: operator.image  # the value holds <repository>@sha256:<digest>
    - image: registry.example.com/example/webhook:v1.2.0
      pins:
        - digest: webhook.image.digest  # the value holds sha256:<digest>
          clearTag: webhook.image.tag   # optional, set to ""
    - image: registry.example.com/example/sidecar:v1.2.0
      pins:  # two values render this image
        - tag: controller.sidecar.image.tag  # the value holds <tag>@sha256:<digest>
        - tag: worker.sidecar.image.tag
    - image: registry.example.com/example/helper:v1.2.0
      blockedBy: https://github.com/example/example/issues/1
  ```

  Read each path from the chart's templates at that version, not from the
  value's name. An entry with no `rendered` list, or an empty one, has not
  recorded its rendered images. A non-empty list must name every image the
  chart renders that is not already pinned by digest, and no other, apart
  from the images the check below does not cover.

  `make bom-docs` checks the list of each chart version it surveys, the
  registry pin and each overlay or mixin variant. It renders the chart with
  the component's `values.yaml`, and fails when the chart renders an image
  by tag that the list does not name, or the list names an image the chart
  does not render. `enabledBy` below says how an item with that key is
  checked. `make bom-docs` then renders the chart once more, with each pin's
  own probe digest, derived from its image and its place among that
  image's pins, written to its paths in its form, and compares the two
  renders value by value. Each value that carries a probe digest must
  have held that pin's image in the first render and show it with the
  tag the pin's form gives, each value that held a pinned image must
  carry the digest of one of that image's pins, unless another item
  checked against the same render gives the image a `blockedBy`, and every
  other value must render the same image, in any spelling. So a path that
  sets an image value of another image fails, even when that image still
  renders elsewhere. The
  pins are written together, so the check shows what writing every pin
  does to each value, not what one pin does without the others, such as
  set a value another image reads only when its own pin is absent. The
  check needs every part of a site to stay the same from one render to
  the other. That covers each object's apiVersion, kind, namespace and
  name, each list element's name, each env or flag name, and each map
  key on the path. A chart that derives any of them from the image
  reference, or renders one that differs each time, such as a random
  object name, fails it. An image a container passes as `--flag=image`
  or `-flag=image` in `args` or `command` is found by its flag. One
  passed there any other way, such as after a separate `--flag` element,
  is found by its position, so it must keep its position when a pin is
  written. Two or more pinned images found by position in one list fail
  the check, whatever their repositories, since it cannot tell their
  pins apart if the chart reorders the list. Position covers an element
  found by its index, and images found at one site, which only their
  order tells apart, such as images in list elements with one name or
  passed under one repeated flag or env name. Pin one, and give the
  others a `blockedBy` URL for the upstream issue asking the chart to
  name those entries. A list with pins fails when one YAML document of a
  render has both an image key, `image` or `scalingPodImage`, and a YAML
  alias, a merge key or a mapping key that is not a scalar, since image
  sites are not read from one. The image key can also be in YAML embedded
  in a string of that document. Embedded YAML that itself has one of the
  three fails the list when it has an image. A document with no image key
  can have any of the three. When the chart renders one that fails, or a
  site that differs between the two renders, no pin in its list can be
  checked, so give every item a `blockedBy` URL for the upstream issue
  asking the chart to change that. The `reference` form and the `digest`
  form with `clearTag` give no tag, the `tag` form keeps the image's
  tag, and the `digest` form alone may do either. A `blockedBy` item is
  not probed, so a list of only `blockedBy` items makes no probe render.
  The failure names the component and chart version, then lists one
  problem per line. A problem is an image the list names that the chart
  does not render or the reverse, a rendered reference that does not
  parse, a probe render that fails or warns, a render whose image sites
  cannot be read, a value the probe render gets wrong, a pin whose
  digest lands on no value, a group of pinned images placed by position,
  an image with `enabledBy` that the chart also renders with that value
  off, or a chart that does not render with that value turned on or off. A
  problem one pin causes names that pin's image and path.
  When a value changes that no single pin explains, one line at the end
  names every pin written. Each probe render lists its first 20 problems
  and counts the rest.
  `make bom-pinning-check` runs the BOM with `-skip-helm`, so it does not
  run this check, and neither does `make test`. The check covers the
  images the BOM lists. A reference with no tag, no digest and no registry
  host, such as `busybox`, is in the BOM only as a container's image, and
  its item names it as `busybox:latest`. Elsewhere an item for it fails as
  listed but not rendered. The check does not cover a driver descriptor,
  such as a ClusterPolicy `spec.driver`. Its operator completes the tag
  with the node OS, so no values path pins one image, and the list does not
  name it. The check never resolves a `launched` template with the pins
  written, so a pin that changes what one resolves to is not caught.

  Nothing writes these pins yet. Pinning chart-default images when a
  bundle is built follows in
  [#3662](https://github.com/NVIDIA/aicr/issues/3662).
- `enabledBy` marks an image the chart deploys only when one of its values
  is on, such as a subchart's `enabled` flag that the component's
  `values.yaml` leaves off. It goes on a `launched` or `rendered` item of a
  `charts` entry, not on an item of a `manifests` entry. Its value names
  that chart value as a dot-separated path of map keys into the chart's
  values, with the same rules as a pin path. That chart value must be a
  bool. It is on at `true` and off at `false`. Set it in the component's
  `values.yaml`, also when the chart defaults it to `false`, since
  `aicr mirror list` lists the image when the recipe leaves it unset. The
  item's `image`, `template` and `pins` describe the chart rendered at the
  component's values with that value on. An item without the key, or with
  `enabledBy:` and no value, describes the chart rendered at the
  component's values. The path cannot equal, contain or lie under a path
  that a pin of the entry's `launched` or `rendered` list writes, since
  the pin would overwrite the value. Several items can name the same
  value, but the values that items of one entry name cannot contain or
  lie under one another, since the values that turn the items on set each
  of them to true, and a value set to true cannot hold another. An item
  names one value. When several values each turn on the same image, give
  the image one item for each value, with the pins for what that value
  turns on. An image can also have an item without the key beside those,
  and the other items need not repeat its pins. A list cannot hold two
  items with the same image and the same `enabledBy`, or two with the same
  image and no `enabledBy`. `launched` compares images as written, and
  `rendered` in fully qualified form.

  ```yaml
  launched:
    - image: registry.example.com/example/agent:v1.2.0
      enabledBy: agent.enabled
      template: '{{env "AGENT_IMAGE"}}'
      source: AGENT_IMAGE env of the bundled agent operator.
  rendered:
    - image: registry.example.com/example/cache:7.2
      enabledBy: cache.enabled
      pins:
        - digest: cache.image.digest
    - image: registry.example.com/example/cache:7.2
      enabledBy: queue.enabled  # another subchart that runs the image
      pins:
        - digest: queue.cache.image.digest
  ```

  `make bom-docs` lists a `launched` image with `enabledBy` like any other
  launched image of the chart version, since it runs whenever a deployment
  turns the value on. It resolves the image's template against the chart
  and the component's manifests rendered with the component's `values.yaml`
  and that value set to `true`, one render for each value, and fails when
  the chart does not render that way, or when `values.yaml` sets the value
  to anything but a bool or sets a value on its path that is not a map.

  For each value that `rendered` items name, `make bom-docs` renders the
  chart with that value the other way than `values.yaml` has it, and fails
  for the same reasons. Each item's image must render with its value on. It
  must not render with the value off, unless the list also names the image in
  an item without the key, or in one whose value `values.yaml` turns on.

  When `values.yaml` turns the value on, the item and its pins are checked
  against the render with `values.yaml` alone, like an item without the key.
  An image that only the render with the value off shows is neither checked
  nor listed in the BOM.

  When `values.yaml` leaves the value off, each image that turning it on adds
  by tag needs an item that names that value. Once the render with
  `values.yaml` alone passes, the pins of those items are probed against the
  render with the value on, together with the pins of every item that
  `values.yaml` alone renders. Each value is turned on alone, so a clash
  between the pins of two values that `values.yaml` leaves off is not caught,
  and an image that needs both values fails as listed but not rendered.

  The BOM lists every image the chart renders with a value that `rendered`
  items name on, those already pinned by digest included, other than driver
  descriptors. When only a `launched` item names the value, the render just
  resolves templates, and an image that only it runs, such as the workload of
  a subchart that `values.yaml` turns off, is not added to the BOM.

  `aicr mirror list` reads the key of a `launched` item from the values it
  renders the chart with, overrides included. It leaves the image out only
  when they set the value to `false`. When they do not set it, the chart's
  own default may be on, so the image is listed, with a warning when its
  `template` does not resolve. A value that is not a bool, or one on its
  path that is not a map, lists the image with a warning.
- `operators` lists the same images under the operator that launches them,
  one operator block for each container and build of it. A `charts` entry
  can use it in place of `launched`, and counts as listing launched images
  when it does. The `rendered` list stays on the entry.

  ```yaml
  charts:
    - repository: oci://registry.example.com/charts
      chart: example-operator
      sourceVersion: v1.2.0
      operators:
        - container: manager
          image: registry.example.com/example/operator:v1.2.0
          launched:
            - image: registry.example.com/example/init:v1.2.0
              source: Init container the operator injects into the pods it manages.
        - container: webhook
          image: registry.example.com/example/webhook:v1.2.0
          launched: []  # launches nothing
  ```

  `container` is the name of the operator's container, and `image` the
  reference it runs in the build the list was read for, with a tag or
  digest. A `launched` item takes the same keys as in a flat list, and the
  rules on pin paths and `enabledBy` hold across all operators of the entry.
  Two operators can launch the same image. The parser rejects a file that
  has both forms, `operators: []`, an operator with no value for
  `container`, `image` or `launched`, a `container` that is not a valid
  container name, an `image` that is not a valid reference with a tag or
  digest, and two operators of one entry with the same `container` and the
  same build. `operators:` with no value counts as absent. Two images count
  as the same build when their digests are equal, or, when either has no
  digest, when their name and tag are equal at any registry and path. A
  digest on each tells two builds with one name and tag apart.

  No command reads the form yet. For a component in the registry,
  `make bom-docs` and `make lint` (through `bom-pinning-check`) fail on a
  file that has it. `aicr mirror list` and `aicr assess` fail on it for any
  component. `TestDeclaredImagesAnchored` looks up its entries as it does
  those with a flat list, and does not report the form. Support follows in
  [#3659](https://github.com/NVIDIA/aicr/issues/3659).
- A component that deploys vendored manifests and neither a Helm chart nor
  a Kustomize source keys its entries on its operator image instead, in a
  top-level `manifests` list. Each entry names `operatorImage`, the
  operator's image reference exactly as the vendored manifests name it,
  with its tag or digest, and lists `launched` images with the same rules
  as a `charts` entry, except that an item takes neither `enabledBy` nor
  `pins`. A `manifests` entry has no `rendered` list, so it needs at least
  one launched image. A component that deploys an external Helm chart uses
  `charts` only, a component with neither a chart nor a Kustomize source
  uses `manifests` or `values`, and the parser rejects a file that has more
  than one of these lists. `make bom-docs`, `TestDeclaredImagesAnchored` and
  `aicr mirror list` reject `manifests` entries on a component that
  deploys a chart, naming the chart.

  ```yaml
  manifests:
    - operatorImage: registry.example.com/example/operator:v1.2.0@sha256:<digest>
      launched:
        - image: docker.io/library/alpine:3.10
          source: Default of the operator's --init-image flag, which the vendored Deployment does not set.
  ```

  `make bom-docs` and `TestDeclaredImagesAnchored` look the entries up by
  the container images the vendored manifests run, as described below. A new
  tag or digest of a declared operator fails until the file has an entry for
  it, and so does an operator from another repository when no other entry
  matches. Beside another declared operator, an operator from another
  repository passes, and the old operator's entry fails as stale once no
  deployment runs the old operator. A declared operator moved to another
  registry under the same repository path fails too, as described below.
  Add the replacement's entry before deleting the stale one. A manifest
  component's manifests must be `.yaml` or `.yml` files under
  `recipes/components/<name>/manifests/`, the files `make bom-docs`
  surveys, and the component needs a registry entry, since `make bom-docs`
  surveys only registry components. A template resolves only against a chart
  render, so neither checks one on a `manifests` entry, and both reject one.
  `aicr mirror list` chooses the entries the same way for the deployment a
  recipe gives, as described below. Under the `flux` deployer,
  `aicr bundle` rejects `--dynamic` on a component whose file has
  `manifests` entries, because Flux fills the value in on the cluster, where
  it could change the operator image that chooses the entries. To decide, it
  reads the file of every manifest-only component with a `--dynamic` path,
  so an invalid file fails that bundle with `ErrCodeInvalidRequest`, and an
  unreadable one with the read error.
- A component can also deploy a resource that another component's operator
  turns into workloads, with the images coming from inside that operator's
  own image. It keys its entries on the value that picks them and on the
  operator's version, in a top-level `values` list. The file belongs to the
  component that holds the value, not to the operator's component.

  ```yaml
  component: example-serving
  values:
    - path: version
      value: "1.23.0"
      operatorComponent: example-operator
      sourceVersion: v1.23.1
      operators:
        - container: example-operator
          image: registry.example.com/example/operator:v1.23.1
          launched:
            - image: registry.example.com/example/activator@sha256:<digest>
              source: serving/1.23.0/core.yaml in the operator image.
  ```

  `path` is the dot-separated path of a value of this component, with the
  same rules as a pin path, and `value` is the text that value prints as.
  Quote both, since an unquoted `1.20` in `values.yaml` prints as `1.2`.
  `operatorComponent` names the component whose Helm chart deploys the
  operator, and `sourceVersion` that chart's version, where a leading `v`
  does not count. An entry applies only when both the value and the
  operator's version match, since an operator release can change what it
  launches for the same value. All entries of a file name the same `path`
  and `operatorComponent`. A file with `values` entries has no `charts` or
  `manifests`. Only a component with neither a Helm chart nor a Kustomize
  source uses them, which the lookup enforces and not the parser. Each entry
  lists its images under `operators`, as described above, and takes no flat
  `launched` list. Such an image can take `blockedBy`, but not `pins`,
  `template` or `enabledBy`. To pin one, set its reference by digest in the
  resource the operator reads.

  `TestDeclaredImagesAnchored` checks `values` entries, as described below.
  For a component in the registry, `make bom-docs` and `make lint` (through
  `bom-pinning-check`) fail on a file that has them, and
  `aicr mirror list` fails on it for any component. Support there follows in
  [#3659](https://github.com/NVIDIA/aicr/issues/3659).
- The file is parsed fail-closed. An unknown key, a second YAML document,
  a `component` other than the directory name, more than one of `charts`,
  `manifests` and `values`, a duplicate entry, two items of one list with
  the same image and `enabledBy`, a `values` entry with a missing key, a
  malformed `path`, the component itself as
  `operatorComponent`, or a `path` or `operatorComponent` other than the
  first entry's, a `values` entry with no `operators` or with `pins`,
  `template` or `enabledBy` on a launched image,
  a `charts` entry with no launched or rendered image and no `operators`,
  a `manifests` entry
  with no launched image, no `operatorImage`, or an `operatorImage` with no
  tag or digest, a launched image with no tag or digest, a launched image
  with no `source`, and a template that does not parse are all errors. So
  is a
  rendered item whose image has no tag or has a digest, that has both or
  neither of `pins` and `blockedBy`, whose `pins` is empty, that has a pin
  with no form or several or that sets `clearTag` without `digest`, that
  has a path that is empty or malformed or that overlaps another path of
  any pin of the same or another item, apart from an identical pin of
  another item that writes the same image the same way, or whose
  `blockedBy` is not an https URL with a hostname and no credentials. So
  is a launched item that has
  both `pins` and `blockedBy`, either one on an image with a digest, or
  `pins` on a `manifests` entry, or whose `pins` or `blockedBy` breaks a
  rule above for a rendered item, apart from having neither. So is an
  `enabledBy` that is an empty string, that is not a
  well-formed dotted path, that equals, contains or lies under a path a
  pin of the same entry writes, or that contains or lies under another
  `enabledBy` of the same entry, and an `enabledBy` with a value on an
  image of a `manifests` entry.
- `launchingComponents` in `pkg/bom/declared.go` names the components
  whose every entry must list `launched` images. An entry of one that lists
  only `rendered` images makes the file invalid. The parser enforces this,
  so every reader fails on it: `make bom-docs`, `make lint` (through
  `bom-pinning-check`), `TestDeclaredImagesAnchored`, `aicr mirror list`,
  and `aicr bundle` under `flux` with a `--dynamic` path on a manifest-only
  component. Add a component there only if every entry must list launched
  images.

**Lookup.** The BOM lists each entry's `launched` images under the chart
version it surveys, both the registry pin and every overlay or mixin
variant. An entry matches by chart name and version, and an entry from
the registry repository wins. When the registry repository has no entry
for the chart at any version, the single entry from another repository
applies.

Versions compare in the form a deployer installs them, each read by its
own repository's rules. Over HTTP or HTTPS a leading `v` does not count,
so `v3.0.26` matches `3.0.26`. For an `oci://` repository the tag is
literal except that `_` and `+` are the same, so `v1.7.0` does not match
`1.7.0` there. Between an OCI and a non-OCI repository a leading `v` does
not count either. Two entries that name the same chart version in one
repository are duplicates.

For a component with no Helm chart or Kustomize source, the BOM lists the
`launched` images of every `manifests` entry whose `operatorImage` is among
the images of the containers and init containers its embedded manifests run
in the pod spec of a Pod, Deployment, StatefulSet, DaemonSet, ReplicaSet,
ReplicationController, Job or CronJob of its own API group, alone or as an
item of a list. The BOM reads each manifest as the local-format deployers
apply it, re-encoded through yaml.v3 and read as `manifest.ReadObjects`
reads it, with the YAML decoder and unstructured scheme Helm and kubectl
apply it with. A merge key, a repeated
key or a scalar such as a date therefore means what it means to the
cluster, and a list is any object whose `items` is set, whatever its kind or
API group. An item of a typed list such as `DeploymentList` that names
neither kind nor apiVersion takes the list's kind, less its `List` suffix,
and its apiVersion, as Helm gives them.
The manifests are rendered first with the component's
`values.yaml`, as the local-format deployers render them, so an image in a
branch those values turn off does not count and one a value supplies does.
The BOM lists those rendered images too, so an operator whose image only a
value supplies is in it. Only a component with an `images.yaml` needs its
manifests to render. A render may not still hold a template directive, which
the local-format deployers render a second time at install, even one a YAML
escape such as `\u007b` spells, since they re-encode the render first. The
render may not mention `helm.sh/hook` either, as the local-format deployers
write it or as Flux renders it, since Helm runs a hook only at its event and
discards one whose event it does not know. The check reads the re-encoded
text, so it also refuses the name in a comment or a value.

The manifests of such a component may not use, in a template action, what
Flux can render differently than the local-format deployers. That is a call
or definition of a named template, through `include`, `template`, `define` or
`block`, a call of `printf`, a field named for a method of Helm's `Values`
type (`AsMap`, `Encode`, `PathValue`, `Table` or `YAML`), a read of `.Chart`
other than `.Chart.Name` or of `.Release` other than `.Release.Namespace` and
`.Release.Service`, and the root data used whole, as a bare `.` or `$`, as
`toYaml .` or `index $ "Chart"` use it. Flux gives `.Values` Helm's `Values`
type, whose Go type `printf` can print and whose methods those fields call,
where the local-format deployers give a plain map. Flux also sets the rest of
`.Chart` to the AICR release, and no check renders the rest of `.Release`.
The rule reads each action's text, less its comments and the contents of its
string literals, not what the action means, so it also refuses a `.` that a
`with` or `range` body rebinds to a value, and a values key named for one of
those methods. A field of `.Values`, a variable such as `$vals` and the other
functions the render provides stay allowed. A manifest that needs a refused
form needs the rule extended first.

Every manifest must still parse as YAML with its Helm directives replaced by
a placeholder, since the BOM's image scan reads it that way and strict
`make bom-docs` fails when it does not, so a directive that splits a value,
such as one right after a quoted image, fails even when the manifest
renders. A reference anywhere else in the manifests, such as one a ConfigMap
or an env value holds, or a container list in a custom resource or a
CustomResourceDefinition's schema, does not count, since it is no evidence
the operator runs. References compare as written, so `operatorImage` must be
spelled as the container's `image` spells it. No entry matching is an error,
and so is a container that runs another tag or digest of a repository an
entry's `operatorImage` names. So is a declared operator moved to another
registry, which is a container that runs a declared repository's path at
another registry when it has the tag and digest of a declared operator that
does not run, or when no container runs from a declared repository with that
path. So are manifests that run no container at all, which no entry can
match, and a container with no image, such as one whose image a value leaves
unset, which Kubernetes rejects.

`make bom-docs`, `make lint` (through `bom-pinning-check`) and so
`make qualify` fail when a surveyed version has no entry, when several
entries from other repositories match, when the embedded manifests of a
manifest component run no declared operator image as a container, or
run another tag or digest of one, or a declared operator moved to another
registry, when a manifest of such a component does not render, uses what
that rule refuses, or renders a template directive,
`helm.sh/hook` or YAML that Kubernetes does not decode, such as a workload whose containers are not a valid pod spec or a
container with no image, when the file is invalid, when a `manifests` entry has a
template, when a `charts` entry has `operators`, when an item of a
surveyed `charts` entry has an `enabledBy` that the component's
`values.yaml` does not parse, sets to a value that is not a bool, or sets a
value on the path to that is not a map, when a Kustomize
component has the file, or when a component in
`launchingComponents` in `pkg/bom/declared.go` has no file. A Helm
component with only `manifests` entries fails with an error that names its
chart, and a manifest component with only `charts` entries fails with an
error that says to replace them with `manifests` entries.
An entry of a component in `launchingComponents` that lists no `launched`
images makes the file invalid. `make bom-docs` also fails when a template
does not resolve to its `image`, or reads a value from one of the
component's manifests, and when the chart does not render with the
`enabledBy` of a templated `launched` item set to `true`, when a
`rendered` list does not match the chart, or when the chart does not render
with the `enabledBy` of a `rendered` item turned on or off.

`TestDeclaredImagesAnchored` in `tools/bom` fails `make test` when the file
no longer matches the chart pins and manifests AICR ships. It looks up each
chart pin the registry or a leaf recipe deploys, and each version the BOM
surveys, the way the BOM does. For a component with no chart or Kustomize
source, it extracts the rendered container images of the `manifestFiles` and
`preManifestFiles` that the registry and each leaf recipe deploy, and of the
embedded manifests the BOM surveys, and looks each set up the same way. A
deployment whose files run no container launches nothing, so it needs no
entry. The component's `values.yaml` is read only once a deployment of its
manifests renders. The registry's deployment renders with the component's
`values.yaml`, as the BOM's does, and a leaf's with the values the bundler
resolves for it, so none when it names no `valuesFile` or overrides, each in
its own namespace.
A leaf that declares or inherits a profile is also rendered under each value
of that profile other than its default, since a value can change those
values. Each deployment's files must also render the same container images
as Flux renders them, since otherwise Flux could run another operator. Flux
packages the pre-manifests and the other files each in one chart,
`<name>-pre` and `<name>`, renders each chart's files as one template set,
with Helm's `default`, which replaces an explicit false or zero with its
fallback, Sprig's `nindent`, which indents an empty line too, and Helm's
`toYaml`, which marshals through JSON, deploys no partial, a file named with
a leading underscore, and installs the
release in the deployment's namespace. helm-controller passes each object
of a render but its hooks through its post-renderer, which reads it into a
kustomize resource map and writes it back, so the check passes the whole
render through it, and a hook kustomize does not read fails the check though
Flux would install it. That inlines the items of an object
whose kind ends in `List`, at any depth, and rejects an object that names no
kind or no `metadata.name`. A deployment with no values gets a
`HelmRelease` that sets the component key to an empty map, as the check
renders it. helm-controller reads the values as
JSON, so the check renders with each number as a float64, which prints a
large whole number in exponent form, except through `toYaml`, and does not
equal an int in `eq`. The check also reads a missing key as
Helm does, so a field read through it, such as `.Values.op.image` with no
`op` key, fails the check as it fails the release. A deployment must name
its namespace, through the registry entry's `defaultNamespace` or the leaf
recipe's `namespace`, since Flux installs one that names none in the
namespace of its `HelmRelease`, which `aicr bundle --flux-namespace` sets,
so a template could pick its image by a namespace no check knows. The test
fails when a chart pin or a deployment's image set resolves to no entry,
when an entry matches none of them or only the BOM survey, which also reads
files no deployment selects, when an entry a deployment matches is one the
BOM survey does not, such as one only a leaf recipe's namespace selects, so
`make bom-docs` would omit its launched images, when a deployment's files
render other container images as Flux renders them, or fail to render,
post-render or decode that way, when a rendered manifest does not read as
`manifest.ReadObjects` reads it, such as a list item that is itself a list
or names no kind, which Helm rejects, or a line that starts with `---` and
goes on with anything but blanks or a comment, which kubectl's decoder
rejects though Helm splits there,
when the file is invalid, when a manifest component deploys a
manifest that is not a `.yaml` or `.yml` file in its own `manifests`
directory, when a deployment of one
names no namespace, or when a component in `launchingComponents` has no
file. A pin bump, or a new tag or digest of a declared operator, therefore
cannot merge until it adds an entry for the new pin or image. An operator
from another repository fails only when no other entry matches, or, once no
deployment runs the old operator, through the old operator's stale entry,
whose message asks for the replacement's entry first. The test checks only
that the entry exists and parses, not that what it lists matches.
`make bom-docs` checks which images a `rendered` list names and, for each
image value it extracts from the render, that writing every rendered pin
together sets that value only to its own image's digest, for each version
it surveys. A value may keep its tag when an item checked against the same
render gives its image a `blockedBy`. `make bom-docs` does not check a
`launched` item's `pins`, compare driver descriptors, resolve a `launched`
template with the pins written, write one pin without the others, or turn on
two `enabledBy` values that `values.yaml` leaves off at once. These are
manual checks:

- Re-read the images the operator launches and the values paths their
  `pins` name.
- Check that no pin changes a driver descriptor or what a `launched`
  template resolves to.
- Check that no pin sets a value another image reads only when its own pin
  is absent.
- Check that no pin of an item with `enabledBy` sets a value that an image
  of another `enabledBy` reads, when `values.yaml` leaves both off.
- When an image has both an item with `pins` and one with `blockedBy`, check
  that the pins name every values path that renders it, since the check
  passes a value that keeps the tag.
- Check that no pin sets a label, which cannot hold a digest, unless the
  chart turns the value into a valid label. To tell, render the chart with
  a digest written through the pin and read the label.
- Check the `rendered` list of an entry for a repository other than the
  registry's, since `make bom-docs` renders every version it surveys from
  the registry's repository.

For a file with `values` entries, the test looks up each deployment of the
component by its value at `path` and the chart version of the
`operatorComponent` deployed with it. It does not read the images its
manifests run, so the namespace, file location and Flux render checks above
do not apply. The registry's deployment has the component's `values.yaml` and
the registry's chart versions, and a leaf's has the values and chart versions
the recipe resolves to. The test fails when a deployment resolves to no
entry, when no deployment selects an entry, when only a leaf's deployment
selects one, since `make bom-docs` surveys only the registry's deployment and
would omit its launched images, when a leaf deploys the component from a
Kustomize source, when `operatorComponent` is not a Helm component of the
registry, and when the component has no registry entry. A change of the value
or a bump of the operator's chart therefore cannot merge until the file has an
entry for the new pair. Re-read what the operator launches for that pair
first.

The entry for the old pin, image or pair goes in the same change
once nothing deploys it. The test reads the recipes and the registry only.
In CI it runs in the `Race + coverage` job of the merge gate's `tests` job,
which runs for every change outside `docs/`, Markdown and `LICENSE`, so a
pin bump that touches only `recipes/` runs it.

**`aicr mirror list`.** For each component a recipe deploys, `mirror list`
adds the `launched` images of the entry for the chart repository, chart
and version the recipe deploys, matched the same way as for the BOM, less
those whose `enabledBy` value is `false`, as described above. It reads the
file through the recipe's data, so `components/<name>/images.yaml`
in a `--data` directory replaces the embedded one. An image with a
`template` is listed at the reference the template resolves to in the chart
render, which uses the recipe's values and any value override, so it
follows an override of the registry or tag the operator reads. The
component's manifests are not read for it. An image with no template is
listed at the reference the file names. A template that does not resolve
lists its image at the reference the file names, with a warning that names
the image and gives the reason. When the chart does not render, or its
render does not parse, every templated image is listed that way, with one
warning for the component. Where the BOM fails, `mirror list`
warns on the component and omits its declared images, still listing its
other images, when:

- the deployed chart version has no entry, or several entries from other
  repositories match. The warning names the version. A file in which no
  entry lists `launched` images omits no declared image here, so it adds no
  warning.
- the file has `charts` entries and the component deploys no external
  Helm chart.
- the file cannot be read.

For a component with no Helm chart or Kustomize source, `mirror list` adds
the `launched` images of each `manifests` entry whose `operatorImage` is the
image of a container its manifests run. It renders the `manifestFiles` and
`preManifestFiles` the recipe deploys with the recipe's values for the
component and any value override, through the `pkg/componentfiles` code
`make bom-docs` and `TestDeclaredImagesAnchored` call, so an override that
changes the operator's image changes the entries it lists. It lists the
rendered container images too. Manifests that run no container run no
operator, so they add no `launched` image. An operator image no entry names
is not an error here, unlike in `make bom-docs` and
`TestDeclaredImagesAnchored`. Those two hold the embedded manifests to the
embedded `images.yaml`, so in `mirror list` such an image is one the user put
in place of a declared one, through a value override, `--data` or an edited
recipe. It is listed without the `launched` images of the entry for the image it
replaces, which were recorded for that image. The images it launches itself
are unknown, so the component gets a warning, and `aicr assess` counts it as
incomplete. As a known limit, there is no warning when the replacement comes
from another repository path and another declared operator still runs. An entry
whose operator the manifests still run adds its images as usual. For any
component, the command fails when its values do not load, when a value override
does not apply to them, and when one of its manifests does not render. For a
component with `manifests` entries it also fails, naming the component, when a
container image is not a valid reference, when a manifest cannot be read or
does not decode, when a manifest uses a form the template rule above refuses,
renders a template directive or mentions `helm.sh/hook`, when the deployment
names no namespace, and when Flux would render other container images.

A file that is invalid, as described above, a `manifests` entry with a
`template`, a file with `manifests` entries on a component that deploys a
Helm chart or Kustomize source, and a read that times out or is canceled
fail the command. A component with no `images.yaml` adds nothing.

## Boundary: Components Are Metadata

A component entry describes *what* to deploy and where its values
land. Components do **not** carry apply, wait, uninstall, rollback,
or readiness-polling logic — those concerns belong to the deployer
that consumes the bundle. An entry may declare data a deployer acts
on, such as `deploy.wait` and `deploy.timeout`; the code that acts on
it stays in the deployer. If you find yourself writing custom apply
code inside the bundler or under `pkg/component/`, you are on the
wrong side of the boundary — see
[index.md "What AICR Is Not"](index.md#what-aicr-is-not).

## See Also

- [recipe.md](recipe.md) — overlays, mixins, criteria, the recipe data model
- [validator.md](validator.md#component-validations-bundle-time) — bundle-time component validation checks
- [validator.md](validator.md) — chainsaw health checks and validator runner
- [index.md](index.md) — contributor index and architectural boundary
- [integrator/recipe-development.md](../integrator/recipe-development.md) — end-user recipe authoring
- [user/component-catalog.md](../user/component-catalog.md) — end-user component catalog
- [`pkg/recipe/components.go`](https://github.com/NVIDIA/aicr/blob/main/pkg/recipe/components.go) — `ComponentConfig` source of truth
- [`recipes/registry.yaml`](https://github.com/NVIDIA/aicr/blob/main/recipes/registry.yaml) — live component catalog
