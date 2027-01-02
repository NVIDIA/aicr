# Data Flow Architecture

Data transformations in the four-stage workflow.

## Overview

Data flows through four stages:

```
System Config → Snapshot → Recipe → Validate → Bundle → Deployment
     (Raw)      (Capture)  (Optimize) (Check)  (Package)  (Deploy)
```

Each stage transforms input data into a different format:

- **Snapshot**: Captures raw system state (OS, GPU, Kubernetes, SystemD)
- **Recipe**: Generates configuration recommendations by matching query parameters against overlay rules
- **Validate**: Checks recipe constraints against actual system measurements
- **Bundle**: Produces deployment artifacts (Helm values, manifests, scripts)

## Stage 1: Snapshot (Data Capture)

### Input Sources

**SystemD Services:**
- Source: `systemctl show containerd.service`
- Data: Service configuration, resource limits, cgroup delegates
- Format: Key-value pairs from SystemD properties

**OS Configuration:**
- **grub**: `/proc/cmdline` - Boot parameters
- **kmod**: `/proc/modules` - Loaded kernel modules
- **kmod-param**: `/sys/module/<module>/parameters/<name>` - Allowlisted kernel module parameters, keyed by path; currently `ib_core`'s `netns_mode` (RDMA network namespace mode). A parameter whose module is not loaded is left out.
- **sysctl**: `/proc/sys/**/*` - Kernel runtime parameters, except `/proc/sys/net` and entries whose read does real work in the kernel or takes a lock for a value nobody tunes (for example `vm/stat_refresh` and `kernel/ftrace_enabled`)
- **release**: `/etc/os-release` - OS identification

Each `/proc` read (sysctl, `/proc/cmdline`, `/proc/modules`) is abandoned if it does not return within 1 second, and the agent logs a warning naming the path. The entry is left out of the snapshot. After 3 abandoned sysctl reads the whole `sysctl` subtype is skipped, so a node where every read wedges does not leak one thread per entry.

**Kubernetes Cluster:**
- Source: Kubernetes API via `client-go`
- **server**: Version info from `/version` endpoint
- **image**: Image names and tags of containers and image volumes from Pods
  across namespaces
- **workload-images**: Bounded requested references per container and image
  volume, with Pod and Node context and available container runtime image IDs
- **policy**: GPU Operator ClusterPolicy custom resource
- **slinky-slurm**: Controller presence plus a secret-safe, single-Controller
  projection of associated NodeSet, LoginSet, RestApi, and Accounting CRs
- **mariadb-operator**: Official `k8s.mariadb.com/mariadbs` API conflict
  evidence (not database availability or health)
- **oke-legacy-plugin**: OKE's legacy addon-manager `nvidia-gpu-device-plugin`
  DaemonSet in `kube-system` (device-plugin conflict evidence: `none`,
  `active`, or `unknown`)
- **oke-gpu-plugin**: the device-list strategy of OKE's `NvidiaGpuPlugin`
  add-on DaemonSet in `kube-system` (`volume-mounts`, another strategy,
  `absent`, or `unknown`)
- **default-storage-class**: StorageClasses annotated as the cluster default
  (`present`, `multiple`, `absent`, or `unknown`; no provisioner health)
- **percona-server-mongodb**: Percona Operator for MongoDB conflict evidence
  (`absent`, `api-detected`, `aicr-owned`, `operator-detected`,
  `crs-detected`, or `unknown`; not database availability or health)
- **aks-gpu-pools**: Orchestration-layer projection, not a collector —
  produced from the explicit operator-supplied pool dump passed to
  `aicr snapshot --aks-gpu-pools <file>` (per-pool `gpu-driver` install
  modes). The pool file is parsed and validated up front — before any
  collector runs (local mode, `pkg/snapshotter/snapshot.go`) or before
  the agent Job is deployed (Job mode, `pkg/snapshotter/agent.go`) — so
  a malformed file fails loud. The resulting K8s subtype is then
  attached to the snapshot after the parallel collectors finish (local
  mode) or merged into the snapshot the Job returns after retrieval
  (Job mode)
- **oke-addons**: Orchestration-layer projection, not a collector —
  produced from the explicit operator-supplied add-on dump passed to
  `aicr snapshot --oke-addons <file>` (the control-plane state of the
  `NvidiaGpuPlugin` and `NvidiaNetworkOperator` add-ons). Same up-front
  validation and attach/merge flow as `aks-gpu-pools`
- **gke-gpu-pools**: Orchestration-layer projection, not a collector.
  Produced from the explicit operator-supplied pool dump passed to
  `aicr snapshot --gke-gpu-pools <file>` (per-pool
  `gpuDriverInstallationConfig.gpuDriverVersion` install modes). Same
  up-front validation and attach/merge flow as `aks-gpu-pools`

**GPU Hardware:**
- Source: NFD/PCI enumeration via sysfs (driver-free; no `nvidia-smi`)
- Data: GPU presence, count, kernel-module state, the accelerator SKU resolved
  from the PCI device ID, and — when the module is loaded — the running driver
  version, read from `/sys/module/nvidia/version` and falling back to the NVRM
  banner in `/proc/driver/nvidia/version`. The version is omitted when the
  module is not loaded or neither file yields one

### Snapshot Data Structure

```
┌─────────────────────────────────────────────────────────┐
│ Snapshot (aicr.run/v1)                                  │
├─────────────────────────────────────────────────────────┤
│ metadata:                                               │
│   timestamp: RFC3339 string                             │
│   version: CLI version that captured the snapshot       │
│   source-node: node name the snapshot was taken on      │
│                                                         │
│ measurements: []Measurement                             │
│   ├─ SystemD                                            │
│   │   └─ subtypes: [containerd.service, ...]            │
│   │       └─ data: map[string]Reading                   │
│   │                                                     │
│   ├─ OS                                                 │
│   │   └─ subtypes: [grub, kmod, kmod-param, sysctl,     │
│   │                 release]                          │
│   │       └─ data: map[string]Reading                   │
│   │                                                     │
│   ├─ K8s                                                │
│   │   └─ subtypes: [server, image, workload-images,     │
│   │                 policy, node, slinky-slurm,         │
│   │                 mariadb-operator,                   │
│   │                 oke-legacy-plugin,                  │
│   │                 default-storage-class,              │
│   │                 percona-server-mongodb,             │
│   │                 aks-gpu-pools (--aks-gpu-pools),    │
│   │                 oke-addons (--oke-addons),          │
│   │                 gke-gpu-pools (--gke-gpu-pools)]    │
│   │       ├─ data: map[string]Reading                   │
│   │       ├─ workload-images.items: []ItemEntry         │
│   │       └─ slinky-slurm.items: []ItemEntry            │
│   │             (allowlisted resource context + data)   │
│   │                                                     │
│   ├─ GPU                                                │
│   │   └─ subtypes: [hardware]                           │
│   │       └─ data: map[string]Reading                   │
│   │                                                     │
│   ├─ NodeTopology                                       │
│   │   └─ subtypes: [summary, taint, label]              │
│   │       ├─ data: map[string]Reading                   │
│   │       └─ taint/label.items: []ItemEntry             │
│   │             (context: key/value, taint adds effect; │
│   │              data: node-count, node-list, truncated)│
│   │                                                     │
│   └─ NetworkTopology (only with --cluster-config /      │
│       │                --discover-network)              │
│       └─ subtypes: [identity, capabilities, pfs,        │
│           │          kernel-modules]                    │
│           ├─ identity/capabilities/kernel-modules:      │
│           │     data: map[string]Reading                │
│           └─ pfs: items: []ItemEntry                    │
│                 (per item: context + data)              │
└─────────────────────────────────────────────────────────┘
```

**Output Destinations:**
- **File**: `aicr snapshot --output system.yaml`
- **Stdout**: `aicr snapshot` (default, pipe to other commands)
- **ConfigMap**: `aicr snapshot --output cm://namespace/name` (Kubernetes-native)

**ConfigMap Storage Pattern:**
```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: aicr-snapshot
  namespace: gpu-operator
data:
  snapshot.yaml: |
    # Complete snapshot YAML stored as ConfigMap data
    apiVersion: aicr.run/v1
    kind: Snapshot
    measurements: [...]
```

**Agent Deployment:**  
Kubernetes Job writes snapshots directly to ConfigMap without volumes:
```bash
aicr snapshot --namespace gpu-operator --output cm://gpu-operator/aicr-snapshot
```

**Reading Interface:**
```go
type Reading interface {
    Any() interface{}      // Type-safe value extraction
    String() string        // String representation
    // Supports: int, string, bool, float64
}
```

### Collection Process

#### Parallel Collection

```
┌──────────────┐
│ Snapshotter  │
└──────┬───────┘
       │ errgroup.WithContext()
       ├────────────┬─────────────┬─────────────┐
       │            │             │             │
  ┌────▼────┐   ┌───▼───┐     ┌───▼───┐     ┌───▼───┐
  │ SystemD │   │  OS   │     │  K8s  │     │  GPU  │
  │Collector│   │Collect│     │Collect│     │Collect│
  └────┬────┘   └───┬───┘     └───┬───┘     └───┬───┘
       │            │             │             │
       └────────────┴─────────────┴─────────────┘
                    │
              ┌─────▼──────┐
              │  Snapshot  │
              │   (YAML)   │
              └────────────┘
```

**Context Propagation:**
- All collectors respect context cancellation
- Collectors degrade gracefully: a collector that errors is logged and
  skipped, and its measurement is omitted — a partial snapshot is the
  intended outcome, not a hard failure of the whole snapshot. (The
  orchestrator runs under `errgroup.WithContext` so a future
  cancel-on-error collector is supported, but today per-collector errors
  are swallowed.)
- Provider projections follow the opposite failure policy: the
  `aks-gpu-pools`, `oke-addons`, and `gke-gpu-pools` projections are
  explicit operator input, so a malformed pool or add-on file ABORTS
  the snapshot before any collector runs
  (`pkg/snapshotter/snapshot.go`) — it must never ride the
  degrade-to-warning path and masquerade as a snapshot whose reading is
  merely unavailable.
- Each collector sets its own timeout rather than sharing a universal
  one — e.g. 10s (OS, systemd), 60s (Kubernetes), 90s (node topology),
  5s (NFD GPU detection), up to 7m (network discovery)

## Stage 2: Recipe (Data Optimization)

### Recipe Input Options

**Query Mode** - Direct generation from parameters:
```bash
aicr recipe --os ubuntu --accelerator h100 --service eks --intent training --platform kubeflow
```

**Snapshot Mode (File)** - Analyze captured snapshot:
```bash
aicr snapshot --output system.yaml
aicr recipe --snapshot system.yaml --intent training --platform kubeflow

# Slinky Slurm remains an explicit platform choice
aicr recipe --snapshot system.yaml --intent training --platform slurm
```

**Snapshot Mode (ConfigMap)** - Read from Kubernetes:
```bash
# Agent or CLI writes snapshot to ConfigMap
aicr snapshot --namespace gpu-operator --output cm://gpu-operator/aicr-snapshot

# CLI reads from ConfigMap to generate recipe
# (the cm:// URI carries the namespace; `aicr recipe` has no --namespace flag)
aicr recipe --snapshot cm://gpu-operator/aicr-snapshot --intent training --platform kubeflow

# Recipe can also be written to ConfigMap
aicr recipe --snapshot cm://gpu-operator/aicr-snapshot \
            --intent training \
            --platform kubeflow \
            --output cm://gpu-operator/aicr-recipe
```

### Query Extraction (Snapshot Mode)

When a snapshot is provided, the recipe builder extracts query parameters:

```
Snapshot → Query Extractor → Recipe Query
```

#### Extraction mapping

```
K8s/node/provider     → service     (provider ID → eks/gke/aks/…)
topology gpu.product  → accelerator (label primary; PCI id fallback)
OS/release/ID         → os          (family)
topology node count   → nodes       (count)
```

`Fingerprint.ToCriteria` projects only **service, accelerator, os, and node
count**. Intent and platform are recipe-author choices the cluster cannot
reveal, so they always resolve to `any` and must be supplied via CLI flags.
Other snapshot fields (K8s server version, OS version, kernel) are captured as
measurements and become constraint *targets*, not recipe criteria.

`K8s.slinky-slurm` records whether a Slinky Controller declaration was
observed, but does not infer `platform: slurm`. Slinky can coexist with other
training or inference stacks, and its resource projection does not reconstruct
Helm values. `K8s.mariadb-operator` likewise records only official API/CR
conflict evidence and never infers accounting intent or database source.
Hybrid resolution therefore combines snapshot-derived infrastructure criteria
with explicit intent and platform, as in the Slurm command above. Older
snapshots without either subtype remain valid inputs.

### Recipe Generation

#### Inheritance and Overlay Merging

When a query matches a leaf recipe with a `spec.base` reference, the builder:

1. **Matches overlays by criteria.** An overlay matches when every field it
   specifies equals the query; omitted fields act as wildcards (e.g. an overlay
   that omits `os` matches any OS). A recipe value of `any` behaves like an
   omitted field and matches every query. The reverse does not hold: a query
   of `any` (or an omitted query field) matches only overlays that also leave
   that field `any` or omit it.
2. **Resolves the inheritance chain** for each match by following `spec.base`
   to the implicit `base`, producing a root-to-leaf ordering such as
   `base → eks → eks-training → gb200-eks-training → gb200-eks-ubuntu-training`.
3. **Merges in order**, later overlays overriding earlier ones.
4. **Applies mixins** (`spec.mixins`): appends their constraints and
   `componentRefs`, evaluating mixin constraints when a snapshot is provided.
5. **Applies the selected profile** after overlay and mixin composition. An
   explicit `name=value` selection wins; otherwise the declaration's default
   is used. Its overrides merge before finalization and registry defaults.
6. **Strips context** maps from subtypes unless context output is requested.

For the resolver internals (specificity scoring, deep-merge semantics) see
[Recipe architecture](../contributor/recipe.md).

### Recipe Data Structure

Unprofiled recipe results carry `aicr.run/v1`. Selecting a configuration
profile produces `aicr.run/v1beta2` and records the selected profile and its
owned value paths in result metadata.

```text
┌─────────────────────────────────────────────────────────┐
│ RecipeResult                                            │
├─────────────────────────────────────────────────────────┤
│ metadata:                                               │
│   version: CLI version that generated the recipe        │
│   appliedOverlays: inheritance chain (root to leaf)     │
│   excludedOverlays: matched-but-excluded overlays       │
│   selectedProfile: name, value, and ownedPaths          │
│                    (v1beta2 only)                       │
│                                                         │
│ criteria: Criteria (6 dimensions — see mapping above)   │
│                                                         │
│ constraints: []Constraint                               │
│   ├─ name: constraint identifier (e.g. K8s.server.ver…) │
│   ├─ value: expression (e.g. ">= 1.32.4")               │
│   └─ severity: error | warning                          │
│                                                         │
│ componentRefs: []ComponentRef                           │
│   ├─ name: component name                               │
│   ├─ chart: Helm chart name                             │
│   ├─ source: repository URL or OCI reference            │
│   ├─ version: chart/component version                   │
│   └─ namespace: deploy namespace                        │
│                                                         │
│ deploymentOrder: []string                               │
│   └─ topologically sorted component names               │
└─────────────────────────────────────────────────────────┘
```

**Applied Overlays Example (with inheritance):**
```yaml
metadata:
  appliedOverlays:
    - base
    - eks
    - eks-training
    - gb200-eks-training
    - gb200-eks-ubuntu-training
```

## Stage 3: Validate (Constraint Checking)

### Validation Process

The validate stage compares recipe constraints against actual measurements from a cluster snapshot.

```
┌────────────────────────────────────────────────────────┐
│ Validator                                              │
├────────────────────────────────────────────────────────┤
│                                                        │
│  Recipe Constraints + Snapshot → Validation Results    │
│                                                        │
│  ┌─────────────────┐    ┌─────────────────┐            │
│  │ Recipe          │    │ Snapshot        │            │
│  │ constraints:    │    │ measurements:   │            │
│  │   - K8s.version │    │   - K8s/server  │            │
│  │   - OS.release  │    │   - OS/release  │            │
│  └────────┬────────┘    └────────┬────────┘            │
│           │                      │                     │
│           └───────────┬──────────┘                     │
│                       │                                │
│              ┌────────▼────────┐                       │
│              │ Constraint      │                       │
│              │ Evaluation      │                       │
│              │ ├─ Version cmp  │                       │
│              │ ├─ Equality     │                       │
│              │ └─ Exact match  │                       │
│              └────────┬────────┘                       │
│                       │                                │
│              ┌────────▼────────┐                       │
│              │ Results         │                       │
│              │ ├─ Passed       │                       │
│              │ ├─ Failed       │                       │
│              │ └─ Skipped      │                       │
│              └─────────────────┘                       │
│                                                        │
└────────────────────────────────────────────────────────┘
```

### Constraint Path Format

Constraints use fully qualified paths (`{Type}.{Subtype}.{Key}`) and a set of
comparison operators. The full path and operator reference — including the
per-validator operator narrowings and the `inference-perf` input entries
(model, concurrency, routing mode) — lives in the CLI reference; see
[Constraint paths and operators](../user/cli-reference.md#constraint-paths-and-operators).

### Input Sources

**File-based:**
```bash
aicr validate --recipe recipe.yaml --snapshot snapshot.yaml
```

**ConfigMap-based:**
```bash
aicr validate \
    --namespace gpu-operator \
    --recipe recipe.yaml \
    --snapshot cm://gpu-operator/aicr-snapshot
```

**HTTP/HTTPS:**
```bash
aicr validate \
    --recipe https://example.com/recipe.yaml \
    --snapshot https://example.com/snapshot.yaml
```

### Validation Output

Results are emitted in [CTRF](https://ctrf.io/) (Common Test Report Format)
JSON: a top-level `summary` (test counts and start/stop timestamps) plus a
`tests` array where each entry carries a `name`, `status`
(passed/failed/skipped/other), `suite` (the phase — deployment, performance,
conformance), and `stdout` lines with the per-check evidence. For a worked
example of the full report and how performance checks such as `inference-perf`
surface their measured values, see
[Emitting recipe evidence for a PR](../user/validation.md#emitting-recipe-evidence).

The readiness pre-flight is not a CTRF suite. It runs before any phase or report
is constructed (except a `--phase scale` run, which skips it), so a readiness failure exits 2 (see below) and produces **no
CTRF output**. Once phases run, the report carries an entry for every requested
phase — including phases reported `skipped` (for example, all of them under
`--no-cluster`, or phases after the first failure under `--fail-fast`).

### CI/CD Integration

By default, the command exits with non-zero status on validation failures (ideal for CI/CD):

```bash
aicr validate \
    --namespace gpu-operator \
    --recipe recipe.yaml \
    --snapshot cm://gpu-operator/aicr-snapshot

# Exit code: 0 = all phases passed or were skipped; 8 (ExitInternal, from
#   ErrCodeInternal) when one or more phases reported failed or other;
#   2 (ExitInvalidInput) when a readiness pre-flight constraint is not met
#   (always fails closed, see below)
# Use --fail-on-error=false for informational mode without failing on phase
#   checks. The readiness pre-flight still exits 2 regardless of the flag.
```

## Stage 4: Bundle (Data Packaging)

### Bundler Framework

```
RecipeResult
  -> DefaultBundler (one invocation): for each component,
       GetComponentRef (name, version) + GetValuesForComponent (values map)
  -> selected deployer writes its own layout (Helm deployer shown below;
       argocd/argocd-helm/flux/helmfile/terraform differ):
         - static values       -> <NNN-component>/values.yaml
         - dynamic/per-cluster -> <NNN-component>/cluster-values.yaml
         - component manifests -> (NNN+1)-<component>-post/ (a local chart
                                   deployed after the upstream chart), or
                                   <NNN-component>/ for a manifest-only
                                   component
         - go:embed templates  -> per-component install.sh, and the root
                                   README.md + deploy.sh
  -> write canonical recipe.yaml (every deployer)
  -> finalize root checksums.txt over every regular payload file
```

`pkg/bundler/registry` exists but is **not** used by the production path: the
default flow constructs a single `DefaultBundler`, extracts values for every
component in one `DefaultBundler` invocation, builds one deployer
(helm/argocd/argocd-helm/flux/helmfile/terraform/fleet), and invokes it once. Static values land in `values.yaml`; dynamic, per-cluster values land in
`cluster-values.yaml`. Every component is handled in that single invocation, not by separate
per-component bundlers. The per-component file layout above is the **Helm**
deployer's; argocd/argocd-helm/flux/helmfile/terraform/fleet emit their own layouts.
Finalization treats each deployer output as a closed-world inventory:
`checksums.txt` lists every regular payload file, including `recipe.yaml` when
present, and verification rejects additional files, directories, symlinks, or
other non-regular objects outside the exact allowed metadata paths.

### Configuration Extraction

#### RecipeResult Pattern

Bundlers receive `RecipeResult` with component references and values maps:

```go
// Get component reference and values from RecipeResult
component := input.GetComponentRef("gpu-operator")
values, err := input.GetValuesForComponent("gpu-operator")
if err != nil {
    return err // gpu-operator is not in the recipe
}

// Values map contains nested configuration
// {
//   "driver": {"enabled": true, "version": "580.82.07"},
//   "mig": {"strategy": "single"},
//   "gds": {"enabled": false}
// }
```

**Template usage:** per-component `values.yaml` is the component's values map
marshaled to YAML directly (not a Go-templated file). `README.md` and
`deploy.sh` are rendered from `readmeTemplateData` / `deployTemplateData`,
which expose fields like `RecipeVersion`, `Components`, and `Constraints`:

```gotemplate
# README.md (readmeTemplateData)
Recipe version: {{ .RecipeVersion }}
{{- range .Components }}
- {{ .Name }} {{ .Version }}
{{- end }}
```

#### Template data

Scripts and READMEs are rendered from embedded templates using per-output
structs defined in `pkg/bundler/deployer/helm/helm.go` — `readmeTemplateData`
(recipe/bundler version, components, constraints) for `README.md`, and
`deployTemplateData` (bundler version, components, readiness timeout) for
`deploy.sh`. There is no `ScriptData` type.

### Bundle Structure

The deployer generates the final output structure. See [Deployer-Specific Output](#deployer-specific-output) for details per deployer type.

## Stage 5: Deployment (GitOps Integration)

### Deployer Framework

After bundlers generate artifacts, the deployer framework transforms them into deployment-specific formats based on the `--deployer` flag.

```
Bundle artifacts + recipe (deploymentOrder, componentRefs)
  → deployer selected by --deployer:
      helm (default) — per-component Helm charts + root deploy.sh/README
      argocd         — Argo CD App-of-Apps + sync-waves
      argocd-helm    — Helm-chart app-of-apps (values overridable at install)
      flux           — Flux HelmRelease manifests
      helmfile       — helmfile.yaml release graph
      terraform      — Terraform module calls, one per component
  → closed-world root checksums.txt
  → layout:
      helm / argocd / argocd-helm / helmfile / terraform — numbered NNN-<component>/
        (via pkg/bundler/deployer/localformat)
      flux — unnumbered <component>/ dirs with HelmRelease CRs (no NNN- prefix)
```

Component file contents are deployer-specific. In the Helm upstream-chart
layout, each component folder holds `install.sh`, `values.yaml`, and
`cluster-values.yaml` (there is no `scripts/` subdirectory). Argo CD folders
instead carry `application.yaml` (and typically `values.yaml`); see the
deployer sections below.

### Deployment Order Flow

Ordering follows each component's declared `dependencyRefs`, not its linear position. The flat `deploymentOrder` (one topological serialization) numbers the `NNN-<name>/` folders and drives the serial helm `deploy.sh`. The concurrent deployers derive ordering from the dependency graph so independent components roll out together, but differ in how faithfully: **argocd**, **argocd-helm**, and **helmfile** approximate it as depth **tiers** (a component waits for its whole prior tier), while **flux** and **terraform** project the exact `dependencyRefs` DAG onto `dependsOn` / `depends_on` (a component waits for only its actual dependencies). On Argo CD a tier waits for the health of the prior tier only under [two conditions](../user/cli-reference.md#sync-waves-and-child-health). Each deployer expresses this differently:

```
┌─────────────────────────────────────────────────────────┐
│ Deployment Order Processing                             │
├─────────────────────────────────────────────────────────┤
│                                                         │
│  Recipe deploymentOrder:                                │
│    1. cert-manager                                      │
│    2. gpu-operator                                      │
│    3. network-operator                                  │
│                                                         │
│         │                                               │
│         ▼                                               │
│  ┌──────────────────────────────────────────────────┐   │
│  │ SortComponentRefsByDeploymentOrder()             │   │
│  │   (pkg/bundler/deployer/helpers.go)              │   │
│  │   Sorts ComponentRefs by recipe deploymentOrder  │   │
│  └───────────────────────┬──────────────────────────┘   │
│                          │                              │
│         ┌────────────────┴────────────────┐             │
│         ▼                                 ▼             │
│  ┌────────────┐                    ┌────────────┐       │
│  │    Helm    │                    │  Argo CD   │       │
│  │  Deployer  │                    │  Deployer  │       │
│  │ (default)  │                    │            │       │
│  └──────┬─────┘                    └──────┬─────┘       │
│         │                                 │             │
│         ▼                                 ▼             │
│  Per-component dirs                sync-wave (by level):│
│  + deploy.sh script                - cert-manager:1     │
│                                    - gpu-operator:5     │
│                                    - network-op:9       │
│                                                         │
└─────────────────────────────────────────────────────────┘
```

`SortComponentRefsByDeploymentOrder()` produces the flat order used for `NNN-<name>/` folder numbering (helm / argocd / argocd-helm / helmfile / terraform via localformat) and the helm `deploy.sh`. The Argo CD sync-waves are **not** taken from that linear order: they are assigned by dependency tier (`wave = tier*4 + phase`), so components that share a tier share a wave and sync together. The `1, 5, 9` values above reflect the specific `cert-manager → gpu-operator → network-operator` dependency chain (one component per tier); a recipe with independent components would place them at the same wave. See [Deployment ordering](../contributor/component.md#deployment-ordering) for the full model.

### Deployer-Specific Output

**Helm Deployer** (default):
```
bundle-output/
├── README.md                    # Root deployment guide with ordered steps
├── deploy.sh                    # Automation script (0755)
├── recipe.yaml                  # Canonical post-resolution recipe
├── checksums.txt                # SHA256 of every regular payload file
├── 001-cert-manager/
│   ├── install.sh               # Per-folder install script (0755)
│   ├── values.yaml              # Static Helm values
│   ├── cluster-values.yaml      # Per-cluster dynamic values
│   └── upstream.env             # CHART/REPO/VERSION (upstream-helm folder)
├── 002-gpu-operator/
│   ├── install.sh
│   ├── values.yaml
│   ├── cluster-values.yaml
│   └── upstream.env
└── 003-network-operator/
    ├── install.sh
    ├── values.yaml
    ├── cluster-values.yaml
    └── upstream.env
```

Folder names carry the `NNN-<component>/` prefix (the number encodes
deployment order). Local-chart components instead ship `Chart.yaml` +
`templates/` in place of `upstream.env`.

**Argo CD Deployer**:
```
bundle-output/
├── app-of-apps.yaml          # Parent Application (bundle root)
├── checksums.txt              # SHA256 of every regular payload file
├── 001-cert-manager/
│   ├── values.yaml
│   └── application.yaml      # With sync-wave annotation
├── 002-gpu-operator/
│   ├── values.yaml
│   └── application.yaml      # With sync-wave annotation
├── 003-network-operator/
│   ├── values.yaml
│   └── application.yaml      # With sync-wave annotation
└── README.md
```

Component folders use the same numbered `NNN-<name>/` prefix as the Helm
deployer (the number encodes deployment order), and each folder holds its
`application.yaml` directly — there is no nested `argocd/` subdirectory.

Argo CD Application with multi-source:
```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: gpu-operator
  annotations:
    argocd.argoproj.io/sync-wave: "5"  # tier 1 (depends on cert-manager in tier 0)
spec:
  sources:
    # Helm chart from upstream
    - repoURL: https://helm.ngc.nvidia.com/nvidia
      targetRevision: v26.7.3
      chart: gpu-operator
      helm:
        valueFiles:
          - $values/002-gpu-operator/values.yaml
    # Values from GitOps repo
    - repoURL: <YOUR_GIT_REPO>
      targetRevision: main
      ref: values
  # Raw manifests are not a source here: they ship as a separate
  # NNN-<component>-post/ Application ordered after this one.
```

### Deployer Data Flow

```
┌──────────────────────────────────────────────────────────────┐
│ Complete Bundle + Deploy Flow                                │
├──────────────────────────────────────────────────────────────┤
│                                                              │
│  aicr bundle -r recipe.yaml --deployer argocd \              │
│    --repo https://github.com/my-org/my-repo.git -o ./out     │
│                                                              │
│  1. Parse recipe                                             │
│     └─ Extract componentRefs + deploymentOrder               │
│                                                              │
│  2. Order components                                         │
│     └─ SortComponentRefsByDeploymentOrder()                  │
│                                                              │
│  3. Bundle (single DefaultBundler, all components)           │
│     ├─ cert-manager   → values.yaml, manifests/              │
│     ├─ gpu-operator   → values.yaml, manifests/              │
│     └─ network-operator → values.yaml, manifests/            │
│                                                              │
│  4. Run deployer (argocd) → numbered NNN-<name>/ folders     │
│     (argocd shares localformat with helm; flux does not)     │
│     ├─ 001-cert-manager/application.yaml (wave: 1)           │
│     ├─ 002-gpu-operator/application.yaml (wave: 5)           │
│     ├─ 003-network-operator/application.yaml (wave: 9)       │
│     └─ app-of-apps.yaml (bundle root, uses --repo URL)       │
│                                                              │
│  5. Finalize closed-world inventory                          │
│     └─ checksums.txt (root; every regular payload file)      │
│                                                              │
└──────────────────────────────────────────────────────────────┘
```

## Data Serialization

### Formats Supported

**JSON:**
```json
{
  "apiVersion": "aicr.run/v1",
  "kind": "Snapshot",
  "measurements": [...]
}
```

**YAML:**
```yaml
apiVersion: aicr.run/v1
kind: Snapshot
measurements:
  - type: K8s
    subtypes: [...]
```

**Table (Human-readable):** the typed snapshot flattened into `FIELD` /
`VALUE` rows, with each subtype's readings as one compact JSON value
(abridged):
```
FIELD                                  VALUE
-----                                  -----
Header.APIVersion                      aicr.run/v1
Header.Kind                            Snapshot
Measurements.[1].Subtypes.[0].Data     {"gpu-count":8,"gpu-present":true,"model":"h100"}
Measurements.[1].Subtypes.[0].Name     hardware
Measurements.[1].Type                  GPU
```

### Serialization Pipeline

```
Go Struct → Interface → Marshaler → Output Format

Measurement{
  Type: "K8s"
  Subtypes: []Subtype{...}
}
    │
    ▼
json.Marshal() / yaml.Marshal()
    │
    ▼
{"type":"K8s","subtypes":[...]}
```

## API Server Data Flow

### Request Processing

```
HTTP Request → Middleware Chain → Handler → Response

1. Metrics Middleware (record request)
2. Version Middleware (check API version)
3. Deprecation Middleware (Deprecation/Sunset/Link headers)
4. RequestID Middleware (add/echo request ID)
5. Timeout (90s request context)
6. Logging (structured logs)
7. Panic Recovery (catch panics)
8. Rate Limit (100 req/s)
9. Body Limit (8 MiB)
10. Handler:
   ├─ Recipe/query routes
   │  ├─ Parse query parameters
   │  ├─ Build Query
   │  ├─ recipe.Builder.Build(ctx, query)
   │  ├─ Serialize response
   │  └─ Return JSON
   └─ POST /v1/bundle
      ├─ Decode a fully hydrated RecipeResult
      ├─ Generate and finalize the bundle inventory
      ├─ Stage one private revalidated inventory snapshot
      ├─ Stream only its required directories and regular files to ZIP
      └─ Derive X-Bundle-Files and X-Bundle-Size from that inventory
```

The bundle response includes `recipe.yaml` when the deployer emits it and
excludes every unverified entry. `X-Bundle-Files` is the number of verified
regular files, and `X-Bundle-Size` is their aggregate uncompressed byte size.
The server rejects an additional file or directory, symlink, or other
non-regular object before the ZIP response is published.

### Response Headers

```
HTTP/1.1 200 OK
Content-Type: application/json
X-Request-Id: 550e8400-e29b-41d4-a716-446655440000
Cache-Control: public, max-age=600
X-RateLimit-Limit: 100
X-RateLimit-Remaining: 95
X-RateLimit-Reset: 1735650000

{recipe JSON}
```

## Data Storage

### Embedded Data

**Recipe Data:**
- Location: `recipes/overlays/*.yaml` (including `base.yaml`), `recipes/mixins/*.yaml`
- Embedded at compile time via `//go:embed` directives
- Loaded once per process, cached in memory
- The per-`Client` metadata-store and component-registry caches persist for
  the lifetime of the `Client` (keyed on `DataProvider` identity) and are
  released only by `Client.Close()` — they do not expire on a timer
- The HTTP recipe/query response `Cache-Control: max-age` is `600` seconds
  (`defaults.RecipeCacheTTL`, 10 minutes) — a downstream/browser caching hint,
  distinct from the in-process caches above

**Bundle Templates:**
- Location: `pkg/bundler/deployer/*/templates/*.tmpl`
- Embedded at compile time: `//go:embed templates/*.tmpl`
- Parsed once per bundler initialization

**No External Dependencies:**
- No database
- No configuration files
- No network calls (except Kubernetes API for snapshots)
- Fully self-contained binaries

## See Also

- [Data Architecture](../contributor/recipe.md) - Recipe data architecture
- [API Reference](../user/api-reference.md) - API endpoint details
- [Automation](automation.md) - CI/CD integration patterns
- [CONTRIBUTING.md](https://github.com/NVIDIA/aicr/blob/main/CONTRIBUTING.md) - Developer guide
