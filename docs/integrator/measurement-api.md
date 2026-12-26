# Measurement Schema

The `Measurement` type in `aicr.run/pkg/measurement` is the
on-wire shape used throughout aicr's Snapshot -> Recipe -> Validate -> Bundle
pipeline. Snapshots serialize a `[]*Measurement` to YAML/JSON; recipes and
validators consume the same shape. This page is the schema contract — any
external producer (cross-repo Go library, CI tool, custom collector) emitting
Measurements should follow it exactly.

The Go types are documented in `pkg/measurement/types.go`. This page documents
the conventions on top of the types (which Type appears how often, which
Subtype names mean what, which fields live in `Context` vs `Data`). For where
Measurements fit in an integration, see [Authoring an integration](recipe-development.md#authoring-an-integration).

## Top-level structure

```yaml
measurements:
  - type: K8s
    subtypes: [...]
  - type: GPU
    subtypes: [...]
  - type: OS
    subtypes: [...]
  - type: SystemD
    subtypes: [...]
  - type: NodeTopology
    subtypes: [...]
  - type: NetworkTopology     # 0 or 1 today; future: 0..N (one per group)
    subtypes: [...]
```

### Type cardinality

| Type | Cardinality today | Notes |
|------|-------------------|-------|
| `K8s` | 0 or 1 | Cluster-scoped Kubernetes state. |
| `GPU` | 0 or 1 | GPU inventory + driver state. |
| `OS` | 0 or 1 | Host OS metadata. |
| `SystemD` | 0 or 1 | systemd unit states. |
| `NodeTopology` | 0 or 1 | Cluster-wide node taints + labels (aggregate). |
| `NetworkTopology` | 0 or 1 | Per-hardware-group network topology. **Planned multi-instance**: future versions will emit one per discovered group. |

Find-first-by-Type consumers (constraint extractor, recipe validation, diff
indexing) are sound today because every Type appears at most once. When
`NetworkTopology` becomes multi-instance, the relevant consumer rewrites are
tracked alongside the multi-group enablement work.

## Subtype

A `Subtype` has a name plus up to three payload fields:

| Field | Type | Purpose |
|-------|------|---------|
| `data` | `map[string]Reading` (scalar values) | Numeric / boolean / string measurements addressable by key. |
| `context` | `map[string]string` | Descriptive metadata (provenance, identity, free-form labels). |
| `items` | `[]ItemEntry` | Ordered list of structured records. Used when the payload is naturally an array. |

A subtype must carry at least one entry in `data` or `items`. `data` and
`items` are independent and may both be populated.

### ItemEntry

```yaml
- context:
    pciAddress: "0000:03:00.0"
    deviceID: "1023"
  data:
    rail: 0
    numaNode: 0
    traffic: east-west
```

Each `ItemEntry` mirrors a Subtype's scalar contract: `data` holds `Reading`
scalars; `context` holds string-typed descriptive fields. `ItemEntry` does
NOT support nested `items` — the scalar Reading model is preserved.

## K8s node Topology Manager keys

`K8s.node` describes the node the snapshot agent runs on. Four of its keys
record the kubelet Topology Manager policy and scope, which decide whether the
kubelet aligns a pod's GPUs and NICs on one NUMA node. They come from the
node's `NodeResourceTopology` (`topology.node.k8s.io/v1alpha2`), which the NFD
topology-updater publishes. By default the updater reads the running kubelet's
configuration from its `/configz` endpoint, command line flags included. Set to
read the kubelet's configuration file instead (`-kubelet-config-uri=file://...`),
it publishes that file's values, which a command line flag may override. AICR
records the attributes the object carries and reads nothing else.

```yaml
- subtype: node
  data:
    topology-manager-policy: single-numa-node
    topology-manager-scope: container
    topology-manager-source: noderesourcetopology
```

When nothing answers, the policy and scope are absent and the snapshot says
why:

```yaml
- subtype: node
  data:
    topology-manager-source: unavailable
    topology-manager-unavailable: api-not-installed
```

The fields are:

- `topology-manager-policy`: the kubelet's `topologyManagerPolicy` (`none`,
  `best-effort`, `restricted` or `single-numa-node`). Absent when unknown.
- `topology-manager-scope`: the kubelet's `topologyManagerScope` (`container`
  or `pod`). Absent when unknown.
- `topology-manager-source`: `noderesourcetopology` when the values came from
  the node's NodeResourceTopology, otherwise `unavailable`. All four keys are
  absent, with the rest of `K8s.node`, when the agent does not know its node
  name (none of `NODE_NAME`, `KUBERNETES_NODE_NAME` and `HOSTNAME` is set) or
  the collector could not create its Kubernetes client.
- `topology-manager-unavailable`: why, when the source is `unavailable`.
  `api-not-installed` means the cluster does not serve NodeResourceTopology
  v1alpha2, usually because the NFD topology-updater is not deployed.
  `not-found` means no NodeResourceTopology exists for this node.
  `attributes-missing` means the object carries neither value. `forbidden`
  means the agent may not read it, and `error` covers any other API failure,
  which the agent logs.

The policy and scope are absent rather than set to a placeholder, so a
constraint such as `K8s.node.topology-manager-policy: "!= single-numa-node"`
evaluates as NotFound on a snapshot without the value instead of passing. Read
`topology-manager-source` to tell a missing value from a recorded one.

All four keys remain in raw snapshots and `--full` evidence, and constraint
evaluation reads them from the raw snapshot. The default minimal evidence
policy drops them, because its `K8s.node` allowlist does not include them.

## Talos Node Context

Talos OS and service subtypes derive their readings from the same Kubernetes
Node. Each subtype's `context` includes `kubernetes-node-name` and includes
`kubernetes-node-uid` when the API supplies a UID. The values identify the
Node independently of how the collector connects to the API. Both keys remain
in raw snapshots and `--full` evidence. The default minimal evidence policy
drops the Talos subtype context.

## K8s workload-images shape

`K8s.workload-images` records requested images from regular, init, and
ephemeral containers and the corresponding kubelet image IDs when reported.
Older snapshots may lack this subtype.

```yaml
type: K8s
subtypes:
  - subtype: workload-images
    data:
      coverage: complete
    items:
      - context:
          namespace: example
          pod: worker-0
          pod-uid: 7a2b4080-8596-42fc-9172-7c6500030abe
          container-type: regular
          container: worker
          node: node-a
          node-uid: cbb0b822-9c2c-4111-83c7-620cb9d2cdf2
          node-os: linux
          node-architecture: arm64
        data:
          requested-image: registry.invalid/team/worker:stable
          runtime-image-id: registry.invalid/team/worker@sha256:ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb
          runtime-digest: sha256:ca978112ca1bbdcafac231b39a23dc4da786eff8147c4e72b9807785afee48bb
          status: observed
```

`data.coverage` is `complete` when all requested container rows fit
and no Node fact already read was dropped for size, `limited` when a row
or an already observed Node fact exceeds a budget, `partial` when
a Pod list fails after an earlier page, or `unavailable` when no Pod page was
read. Partial results may also include budget omissions. Node facts are
optional, and an unscheduled Pod has an empty `context.node`. Each item
keeps the requested image verbatim. Its `status` is `observed`,
`status-missing`, `status-ambiguous`, or `image-id-missing`. A parsed digest
is present only for a recognized runtime ID form that holds a sha256 or sha512
digest.

Recipe constraints can address `K8s.workload-images.coverage` and individual
items. An item predicate resolves only when it matches exactly one row. For
example, `K8s.workload-images[container-type=init].runtime-digest` returns a
conflict when more than one init container matches. Item constraints are
reliable only when `K8s.workload-images.coverage` is `complete`. When a row is
omitted (for `limited`, `partial`, or `unavailable` coverage), the predicate
matches nothing and the lookup returns not found. Overlay resolution treats
that as an absent reading, excludes the overlay, and fails readiness, which is
indistinguishable from the container not running. Raw
and full-evidence snapshots retain Pod and Node identities and private image
references. The minimal evidence policy drops the subtype. See the
[Go library guide](go-library.md#workload-image-observations) for collection
limits and runtime digest interpretation.

## K8s slinky-slurm shape

When a `K8s` measurement is emitted, it includes a `slinky-slurm` subtype that
summarizes whether a Slinky `Controller` custom resource was observed. The
summary detects declared installation presence, not operator, webhook, pod, or
Slurm control-plane health. When exactly one Controller is conclusively
observed, the collector also projects a small, secret-safe resource topology.

```yaml
type: K8s
subtypes:
  - subtype: slinky-slurm
    data:
      api-available: true
      detected: true
      collection-state: detected
      api-version: v1beta1
      controller-count: 1
      nodeset-count: 1
      loginset-count: 1
      restapi-count: 1
      accounting-count: 1
    items:
      - context:
          id: controller/slurm/slinky-slurm
          kind: Controller
          namespace: slurm
          name: slinky-slurm
          api-version: v1beta1
        data:
          cluster-name: slinky
          external: false
          accounting-ref-present: true
      - context:
          id: nodeset/slurm/slinky-slurm-worker-slinky
          kind: NodeSet
          namespace: slurm
          name: slinky-slurm-worker-slinky
          api-version: v1beta1
          controller-id: controller/slurm/slinky-slurm
        data:
          partition-enabled: true
      - context:
          id: loginset/slurm/slinky-slurm-login-slinky
          kind: LoginSet
          namespace: slurm
          name: slinky-slurm-login-slinky
          api-version: v1beta1
          controller-id: controller/slurm/slinky-slurm
      - context:
          id: restapi/slurm/slinky-slurm
          kind: RestApi
          namespace: slurm
          name: slinky-slurm
          api-version: v1beta1
          controller-id: controller/slurm/slinky-slurm
      - context:
          id: accounting/slurm/slinky-slurm-accounting
          kind: Accounting
          namespace: slurm
          name: slinky-slurm-accounting
          api-version: v1beta1
          controller-id: controller/slurm/slinky-slurm
        data:
          external: false
```

The summary fields are:

- `api-available` (`bool`) — whether discovery conclusively found the exact
  `slinky.slurm.net` `controllers` API. Omitted when discovery could not
  determine availability.
- `detected` (`bool`) — whether at least one `Controller` was observed.
  Emitted only after presence or absence was conclusively determined.
- `collection-state` (`string`) — always one of `absent`, `detected`,
  `unsupported-multicluster`, or `unknown`.
- `api-version` (`string`) — the actual served API version selected by
  discovery. Emitted after the Controller API is found.
- `controller-count` (`int`) — emitted only after a successful cluster-wide
  List.
- `nodeset-count`, `loginset-count`, `restapi-count`, and `accounting-count`
  (`int`) — counts derived from projected items. They are emitted only when
  every child API and reference needed for the projection was collected
  conclusively; otherwise all child counts are omitted.

State interpretation is fail-closed:

- `absent` means successful discovery found no Controller API, or a successful
  List returned zero Controllers.
- `detected` means exactly one Controller was listed.
- `unsupported-multicluster` means more than one Controller was listed. The
  snapshot retains the count instead of silently selecting one.
- `unknown` means authorization, timeout, network, malformed-discovery, or
  other ambiguous failure prevented a conclusive result. Failed Lists never
  masquerade as a zero count.

Every item uses context keys `id`, `kind`, `namespace`, `name`, and
`api-version`; associated children also carry `controller-id`. The canonical
ID is `<kind-lower>/<namespace>/<name>`. Slinky v1.2.0 `v1beta1` references are
same-namespace `LocalObjectReference`s; compatible served versions are handled
dynamically. If a child API or reference is missing or inconclusive, the
collector retains only the Controller item and omits child items and counts.

The data allowlist is intentionally narrow: Controller projects
`cluster-name`, `external`, and `accounting-ref-present`; NodeSet projects
`partition-enabled`; Accounting projects `external`; LoginSet and RestApi
project identity and association only. The collector never serializes
`extraConf`, replicas, images, pod templates, status, storage connection
fields, Secret/ConfigMap references or contents, JWT/Slurm keys, SSH keys, or
arbitrary container and volume configuration.

Summary fields use ordinary non-item constraint paths, for example
`K8s.slinky-slurm.detected` and
`K8s.slinky-slurm.collection-state`.

Item constraints use the canonical ID, for example:

```text
K8s.slinky-slurm[id=nodeset/slurm/slinky-slurm-worker-slinky].partition-enabled
```

## K8s mariadb-operator shape

`K8s.mariadb-operator` records conflict evidence for the official MariaDB
Operator API only: API group `k8s.mariadb.com`, resource `mariadbs`, Kind
`MariaDB`. It does not inspect Deployments, pods, Services, Secrets,
StatefulSets, or external databases such as RDS.

```yaml
- subtype: mariadb-operator
  data:
    collection-state: crs-detected
    api-available: true
    api-version: v1alpha1
```

The fields are:

- `collection-state` — one of `absent`, `api-detected`, `crs-detected`, or
  `unknown`.
- `api-available` — whether discovery conclusively found the exact
  `k8s.mariadb.com` `mariadbs` API. Omitted when discovery could not
  determine availability.
- `api-version` — the dynamically discovered served version, emitted when the
  exact API is available.

`absent` means the official API group was conclusively not found.
`api-detected` has two disambiguated cases: the official group was discovered
but the exact `k8s.mariadb.com/mariadbs` resource was not served
(`api-available: false`), or that exact resource was served and a successful
List returned zero MariaDB CRs (`api-available: true`).
`crs-detected` means a successful List returned one or more MariaDB CRs;
multiple CRs are valid and use the same state. `unknown` means discovery or
List was inconclusive. No state proves that an operator is running or a
database is healthy, reachable, or customer-provided.

This subtype never selects `accounting.databaseSource`. Snapshot-driven
resolution records the state as recipe metadata for AICR-provided accounting.
Bundle generation blocks `crs-detected` and `unknown`, warns and allows
`api-detected`, and silently allows `absent`; the state is conflict evidence,
not installation intent.

Both `slinky-slurm` and `mariadb-operator` remain in raw snapshots and
`--full` evidence. The default minimal evidence policy drops both subtypes,
including all Slinky items. Constraint evaluation consumes the raw snapshot
before evidence packaging.

## K8s default-storage-class shape

`K8s.default-storage-class` records which StorageClasses carry
`storageclass.kubernetes.io/is-default-class: "true"` (or the beta
`storageclass.beta.kubernetes.io/is-default-class` annotation, which
Kubernetes still honors). It does not inspect provisioners, capacity, or
existing PVCs.

```yaml
- subtype: default-storage-class
  data:
    collection-state: present
    default-count: 1
    default-classes: gp3
```

The fields are:

- `collection-state` — `present` (exactly one default), `multiple` (more than
  one; Kubernetes binds class-less PVCs to the newest), `absent` (none), or
  `unknown` (the StorageClass List failed).
- `default-count` — the number of default StorageClasses. Omitted when
  `unknown`.
- `default-classes` — the default StorageClass names, sorted and
  comma-joined. Omitted when there are none.

## K8s percona-server-mongodb shape

`K8s.percona-server-mongodb` records conflict evidence for the Percona
Operator for MongoDB: API group `psmdb.percona.com`, resource
`perconaservermongodbs`, Kind `PerconaServerMongoDB`, plus operator pods
labeled `app.kubernetes.io/name` `psmdb-operator` or
`percona-server-mongodb-operator`. AICR's own `nvsentinel-mongodb` CR and
AICR's own operator pods (namespace `nvsentinel`, `app.kubernetes.io/instance`
ending in `psmdb-operator`: bare under helm, helmfile and terraform,
`<namePrefix>psmdb-operator` under Argo CD, `nvsentinel-psmdb-operator` under
Flux) are not counted as conflicts. A foreign operator installed in
`nvsentinel` under such a release name is read as AICR's own.

```yaml
- subtype: percona-server-mongodb
  data:
    collection-state: aicr-owned
    api-available: true
    api-version: v1
```

`collection-state` is one of:

- `absent` — the API group was conclusively not found.
- `api-detected` — the group is served but no PerconaServerMongoDB CRs exist
  and no Percona operator pod AICR did not install runs.
- `aicr-owned` — the only PerconaServerMongoDB is `nvsentinel/nvsentinel-mongodb`.
- `operator-detected` — no foreign CR exists, but a Percona operator pod AICR
  did not install runs, in any namespace.
- `crs-detected` — a PerconaServerMongoDB other than AICR's own exists.
- `unknown` — discovery, the CR List, or the operator pod List was
  inconclusive.

`api-available` and `api-version` follow the
[mariadb-operator](#k8s-mariadb-operator-shape) semantics.

Snapshot-driven resolution of a recipe containing `nvsentinel-mongodb` records
both states as recipe metadata (`defaultStorageClassState`,
`perconaOperatorState`). Neither subtype is kept in minimal evidence.

## K8s aks-gpu-pools shape

`K8s.aks-gpu-pools` projects AKS GPU agent-pool driver ownership for ADR-015
profile qualification. It is not produced by a cluster collector: the
projection is attached at the snapshot orchestration layer from the
operator-supplied `az aks nodepool list -o json` dump passed to
`aicr snapshot --aks-gpu-pools` (merged controller-side in both agent Job mode
and local mode). A missing, truncated, or malformed dump fails the command —
a file error is never degraded into a "reading unavailable" measurement.

```yaml
type: K8s
subtypes:
  - subtype: aks-gpu-pools
    data:
      gpu-driver: Install
      gpu-pool-count: 2
      gpu-pools: gpupool1=Install,gpupool2=Install
```

The fields are:

- `gpu-driver` (`string`) — the aggregated driver-ownership mode across all
  NVIDIA GPU pools. When every pool agrees, the shared mode is emitted:
  `Install` (AKS "Driver only" preinstall; also the projection for a pool
  whose `gpuProfile` is absent or `null`, the documented Azure default),
  `None` (pool created with `--gpu-driver none`), `Managed` (fully
  AKS-managed pool: `gpuProfile.nvidia` present with `managementMode`
  `Managed`, unknown, or empty — `Unmanaged` instead follows the `driver`
  field), or an unrecognized `gpuProfile.driver` string preserved verbatim.
  Disagreeing pools aggregate to `Mixed`. The key is **omitted entirely**
  when the dump contains no NVIDIA GPU pools.
- `gpu-pool-count` (`int`) — the number of NVIDIA GPU agent pools. Always
  emitted, including `0`.
- `gpu-pools` (`string`) — a sorted, comma-joined `name=mode` roster of the
  NVIDIA GPU pools (e.g. `gpupool1=Install,gpupool2=None`). Emitted only when
  at least one NVIDIA GPU pool exists.

NVIDIA GPU pools are identified by VM size family: the `Standard_NC`,
`Standard_ND`, and `Standard_NV` prefixes (case-insensitive). The AMD-GPU
`NG` family is excluded by prefix, and AMD accelerators living inside the
NVIDIA-dominated families are excluded by size marker: `_mi300x`, `_mi325x`
(ND sizes), `_v620`, `_v710` (NV sizes). Without the marker exclusion, an AMD
pool — which AKS requires creating with `--gpu-driver none` — beside an
NVIDIA `Install` pool would falsely aggregate to `Mixed`.

Interpretation is fail-closed: `Install` and `None` are the only values a
declared `gpuStack` profile constraint accepts. `Managed`, `Mixed`, and
verbatim-unknown values match no constraint, so profile-qualified resolution
fails closed with the observed value as the actual. **Snapshot-qualified AKS
profile resolution requires this reading**: when the subtype or the
`gpu-driver` key is absent (no `--aks-gpu-pools` dump, or a dump with no
NVIDIA GPU pools), constraint evaluation reports the reading unavailable and
fails closed rather than guessing a mode.

The constraint path is `K8s.aks-gpu-pools.gpu-driver` in profile value
constraints; `K8s.aks-gpu-pools.gpu-pool-count` and
`K8s.aks-gpu-pools.gpu-pools` use the same non-item path form.

## K8s oke-addons shape

`K8s.oke-addons` projects the OKE `NvidiaGpuPlugin` cluster add-on's
control-plane state for `gpuStack` profile qualification on the OKE family,
and the `NvidiaNetworkOperator` add-on's state for the OKE recipes that
deploy `network-operator`.
Like `aks-gpu-pools`, it is not produced by a cluster collector: the
projection is attached at the snapshot orchestration layer from the
operator-supplied dump
(`oci ce cluster list-addons --cluster-id <cluster-ocid> --all --output json`)
passed to `aicr snapshot --oke-addons` (merged
controller-side in both agent Job mode and local mode). A missing, truncated,
or malformed dump fails the command — a file error is never degraded into a
"reading unavailable" measurement. A dump capturing a partial page, with
`opc-next-page` set, fails the same way. Capturing with `--page` is not
supported, because a final page alone looks like a complete list.

```yaml
type: K8s
subtypes:
  - subtype: oke-addons
    data:
      addon-count: 3
      nvidia-gpu-plugin: installed
      nvidia-network-operator: absent
```

The fields are:

- `nvidia-gpu-plugin` (`string`) — the add-on's normalized control-plane
  state: `installed` (present with lifecycle state `ACTIVE`), `absent`
  (missing from the dump — the shape produced when the add-on is removed),
  or, for any other lifecycle state, the state preserved verbatim, lowercased
  with an `addon-` prefix (e.g. `addon-deleting`, `addon-needs_attention`).
  Always emitted.
- `nvidia-network-operator` (`string`) is the `NvidiaNetworkOperator`
  add-on's state, normalized the same way as `nvidia-gpu-plugin`. Always
  emitted.
- `addon-count` (`int`) — the number of add-ons in the dump. Always emitted,
  including `0`.

Interpretation is fail-closed: `installed` and `absent` are the only values a
declared `gpuStack` profile constraint accepts (`installed` qualifies
`oci-managed`, `absent` qualifies `operator-managed`). The `addon-*` markers
match no constraint, so profile-qualified resolution fails closed with the
observed lifecycle state as the actual. When the subtype is absent (no
`--oke-addons` dump), constraint evaluation reports the reading unavailable
and fails closed rather than guessing an ownership mode.

The OKE recipes that deploy `network-operator` (`gb200-oke-training`,
`l40s-oke-training`, their descendants, and `gb300-oke-ubuntu-training`)
declare `K8s.oke-addons.nvidia-network-operator: absent`. Any other reading,
including a missing one, fails snapshot-based recipe generation and the
`aicr validate` pre-flight, because the add-on and AICR's `network-operator`
would both reconcile the same `NicClusterPolicy`. Criteria-only generation
evaluates no reading and only records the constraint in the recipe.

The constraint paths are `K8s.oke-addons.nvidia-gpu-plugin` in profile value
constraints and `K8s.oke-addons.nvidia-network-operator` in recipe
constraints. `K8s.oke-addons.addon-count` uses the same non-item path form.

## K8s gke-gpu-pools shape

`K8s.gke-gpu-pools` projects each GKE GPU node pool's driver-installation
mode for `gpuStack` profile qualification on the GKE family. Like
`aks-gpu-pools` and `oke-addons`, it is not produced by a cluster collector:
the projection is attached at the snapshot orchestration layer from the
operator-supplied dump
(`gcloud container node-pools list --cluster <cluster> --format=json`) passed
to `aicr snapshot --gke-gpu-pools` (merged controller-side in both agent Job
mode and local mode). A missing, truncated, or malformed dump fails the
command. A file error is never degraded into a "reading unavailable"
measurement.

```yaml
type: K8s
subtypes:
  - subtype: gke-gpu-pools
    data:
      gpu-driver-installation: Disabled
      gpu-pool-count: 2
      gpu-pools: gpupool1=Disabled,gpupool2=Disabled
```

The fields are:

- `gpu-driver-installation` (`string`): the aggregated driver-installation
  mode across all GPU pools (a pool with at least one entry under
  `config.accelerators`). When every pool agrees, the shared mode is
  emitted: `Disabled` (`gpuDriverInstallationConfig.gpuDriverVersion` is
  `INSTALLATION_DISABLED`) or `Installed` (`DEFAULT` or `LATEST`). An
  absent, empty, or `GPU_DRIVER_VERSION_UNSPECIFIED` value resolves against
  the pool's own `version` and auto-provisioning flag, per GKE's
  documented version-gated default for an omitted value, and is likewise
  emitted as `Disabled` or `Installed` depending on which side of that
  default the pool falls on. `NotConfigured` (config absent) or
  `NotInstalled` (empty or unspecified) is emitted instead only when the
  pool's `version` can't be parsed, so that resolution can't run. An
  unrecognized `gpuDriverVersion` string is emitted as `Unknown(value)`,
  namespaced so it can never collide with a normalized state.
  Disagreeing accelerators within a pool, or disagreeing pools, aggregate
  to `Mixed`. The key is **omitted entirely** when the dump contains no GPU
  pools.
- `gpu-pool-count` (`int`): the number of GPU pools. Always emitted,
  including `0`.
- `gpu-pools` (`string`): a sorted, comma-joined `name=mode` roster of the
  GPU pools. Emitted only when at least one GPU pool exists.

Interpretation is fail-closed: `Disabled` is the only value a declared
`gpuStack` profile constraint accepts. `Installed`, `NotConfigured`,
`NotInstalled`, `Mixed`, and `Unknown(value)` all match no constraint, so
profile-qualified resolution fails closed with the observed value as the
actual. Only the `bundle-installer` and `dra` values declare a
constraint on this reading. The default `gke-default` value resolves from
the `NodeTopology.gpu-nodes.label` opt-out label alone and never requires
this projection. When `bundle-installer` or `dra` is selected and the subtype or the
`gpu-driver-installation` key is absent (no `--gke-gpu-pools` dump, or a
dump with no GPU pools), constraint evaluation reports the reading
unavailable and fails closed rather than guessing a mode.

The constraint path is `K8s.gke-gpu-pools.gpu-driver-installation` in
profile value constraints. `K8s.gke-gpu-pools.gpu-pool-count` and
`K8s.gke-gpu-pools.gpu-pools` use the same non-item path form.

## K8s oke-legacy-plugin shape

`K8s.oke-legacy-plugin` records in-cluster conflict evidence for OKE's
legacy (pre-add-on) NVIDIA device plugin: the `nvidia-gpu-device-plugin`
DaemonSet the OKE control plane ships into `kube-system` via the legacy
Kubernetes addon-manager. Unlike `oke-addons`, this IS a cluster collector
reading — the legacy DaemonSet is invisible to `oci ce cluster list-addons`,
so the only way to observe it is the Kubernetes API (a read-only
`apps/daemonsets` get in the agent's default ClusterRole).

```yaml
type: K8s
subtypes:
  - subtype: oke-legacy-plugin
    data:
      nvidia-gpu-device-plugin: none
      daemonset: absent
```

The fields are:

- `nvidia-gpu-device-plugin` (`string`) — the collapsed constraint reading:
  `none` (the DaemonSet is absent, or carries the
  `addonmanager.kubernetes.io/mode: Reconcile` label with
  `desiredNumberScheduled: 0`), `active` (the labeled DaemonSet targets at
  least one node), or `unknown` (the API could not be consulted, including
  a snapshot taken without cluster access, or the DaemonSet is present
  without the `Reconcile` label). Always emitted.
- `daemonset` (`string`) — the uncollapsed detail: `absent`, `unlabeled`,
  `disabled`, `active`, or `unknown`. Always emitted.

Interpretation is fail-closed: `none` is the only value the `gpuStack`
`operator-managed` constraint accepts — `active` means Oracle's legacy
plugin would double-advertise `nvidia.com/gpu` alongside the GPU Operator's,
and `unknown` means the reading cannot be trusted, which must never read as
"not present". That covers both "could not look" (API failure or a snapshot
taken without cluster access) and a same-named DaemonSet without the
`Reconcile` label, whose owner cannot be established. The `oci-managed`
value deliberately carries no constraint on this reading: when the managed
add-on is installed it reconciles the same DaemonSet name. When the subtype
is absent entirely (a snapshot from an older aicr), constraint evaluation
reports the reading unavailable and fails closed.

The constraint path is `K8s.oke-legacy-plugin.nvidia-gpu-device-plugin`.

## K8s oke-gpu-plugin shape

`K8s.oke-gpu-plugin` records how OKE's `NvidiaGpuPlugin` add-on hands
allocated GPUs to containers: the device-list strategy of the
`nvidia-gpu-device-plugin` DaemonSet the add-on renders into `kube-system`.
The add-on's configuration is not in `oci ce cluster list-addons` (the source
of `oke-addons`), so this is a cluster collector reading from the same
read-only `apps/daemonsets` get as `oke-legacy-plugin`.

```yaml
type: K8s
subtypes:
  - subtype: oke-gpu-plugin
    data:
      device-list-strategy: volume-mounts
```

`device-list-strategy` (`string`) is the strategy the device plugin container
runs with: the `--device-list-strategy` flag on its command or args, else its
`DEVICE_LIST_STRATEGY` env var, else `envvar` (the plugin default). It reads
`absent` when the DaemonSet does not exist and `unknown` when the API could
not be consulted, including a snapshot taken without cluster access. Always
emitted.

The `gpuStack` `oci-managed` value requires `volume-mounts`: AICR hardens the
node image's container toolkit so unprivileged containers cannot claim GPUs
through `NVIDIA_VISIBLE_DEVICES`, which is how the add-on's default `envvar`
strategy hands allocated GPUs to pods. Every other reading, `absent` and
`unknown` included, fails the constraint closed. When the subtype is absent
entirely (a snapshot from an older aicr), constraint evaluation reports the
reading unavailable and fails closed.

The constraint path is `K8s.oke-gpu-plugin.device-list-strategy`.

## K8s policy installedBy reading

`K8s.policy.installedBy` reports who installed the NVIDIA GPU Operator's
`ClusterPolicy`, for `gpuStack` profile qualification on Mistral, where the
provider's GPU Operator and the one AICR installs use the same Helm release
name and namespace. The cluster collector reads the `aicr.run/installed-by`
label on the `ClusterPolicy` object.

```yaml
type: K8s
subtypes:
  - subtype: policy
    data:
      installedBy: foreign
```

`installedBy` (`string`) is one of:

- `none`: the cluster has no NVIDIA `ClusterPolicy`.
- `aicr`: the `ClusterPolicy` carries `aicr.run/installed-by: aicr`, which
  the recipe sets on the one it installs.
- `foreign`: the `ClusterPolicy` has no such label, or another value. This is
  the provider's GPU Operator, or any other install that does not set it.
- `unknown`: API discovery failed before the `ClusterPolicy` API was found, or
  that API exists but could not be listed.

The reading is emitted whenever policy collection succeeds. With no `ClusterPolicy` the `policy` subtype
holds only `installedBy: none`, so a producer that omits the subtype in that
case leaves the reading unavailable.

Interpretation is fail-closed. On Mistral, `foreign` qualifies
`gpuStack=mistral-managed`, and `none` or `aicr` qualifies
`operator-managed`. `unknown` matches no constraint. A snapshot without the
reading reports it unavailable and fails both values: one from an earlier AICR
release, one from an external producer that does not emit it, or one whose
policy collection failed and was skipped.

The constraint path is `K8s.policy.installedBy`.

## OS kmod-param shape

`OS.kmod-param` holds allowlisted kernel module parameters, read from
`/sys/module`, which a container sees for the host kernel without a host mount.
Keys are the parameter's path and values its trimmed contents. A parameter
whose module is not loaded is left out, so a constraint on it reads as
unavailable.

| Key | Values |
|---|---|
| `/sys/module/ib_core/parameters/netns_mode` | `N` (exclusive RDMA network namespace mode) or `Y` (shared) |

Snapshot-driven recipe resolution records the `netns_mode` reading as
`metadata.rdmaNamespaceMode` (`exclusive`, `shared`, or `unknown`), which
`aicr bundle` compares with the recipe's RDMA attachment. The subtype is not
kept in minimal evidence.

## NodeTopology shape

`TypeNodeTopology` is a cluster-wide aggregate: one reading per distinct taint
and per distinct label across all nodes, plus a `summary` of the counts. The
`taint` and `label` subtypes carry every reading twice — as `items` (identity-preserving;
high-cardinality keys keep only a collapsed summary) and as the legacy folded `data` map.

```yaml
type: NodeTopology
subtypes:
  - subtype: summary
    data: {node-count: 8, taint-count: 0, label-count: 4, group-count: 3}
  - subtype: label
    items:
      # The folded key is this reading's alone, so the names are not repeated.
      - context:
          key: nvidia.com/gpu.product
          value: NVIDIA-H100-80GB-HBM3
        data:
          node-count: 8
          node-list-ref: nvidia.com/gpu.product
          truncated: true
          groups: g-096b9c12ad03,g-0f5af43e8e89,g-466f5d8712f7
      - context: {key: zone, value: us-east}
        data: {node-count: 3, node-list-ref: zone.us-east, truncated: false, groups: g-0f5af43e8e89}
      # Two readings fold onto "zone.us-west" — the label "zone" with value
      # "us-west", and a label literally named "zone.us-west" — so neither can
      # reference it and both carry their own names.
      - context: {key: zone, value: us-west}
        data: {node-count: 4, node-list: "gpu-node-01,gpu-node-02,gpu-node-03,gpu-node-04", truncated: false, groups: g-096b9c12ad03}
      - context: {key: zone.us-west, value: "true"}
        data: {node-count: 1, node-list: gpu-node-05, truncated: false, groups: g-466f5d8712f7}
    data:
      nvidia.com/gpu.product: NVIDIA-H100-80GB-HBM3|gpu-node-01,gpu-node-02,gpu-node-03,gpu-node-04,gpu-node-05 (+3 more)
      zone.us-east: us-east|gpu-node-06,gpu-node-07,gpu-node-08
      zone.us-west: us-west|gpu-node-01,gpu-node-02,gpu-node-03,gpu-node-04
  - subtype: group
    data:
      nodes: "gpu-node-01,gpu-node-02,gpu-node-03,gpu-node-04,gpu-node-05,gpu-node-06,gpu-node-07,gpu-node-08"
    items:
      - context: {id: g-096b9c12ad03}
        data: {node-count: 4, sample-nodes: "gpu-node-01,gpu-node-02,gpu-node-03,gpu-node-04"}
      - context: {id: g-0f5af43e8e89}
        data: {node-count: 3, sample-nodes: "gpu-node-06,gpu-node-07,gpu-node-08"}
      - context: {id: g-466f5d8712f7}
        data: {node-count: 1, sample-nodes: gpu-node-05}
```

| Field | Where | Required | Meaning |
|---|---|---|---|
| `key` | context | yes | taint or label key, verbatim |
| `value` | context | no | taint or label value; may be empty |
| `effect` | context | taints only | `NoSchedule`, `PreferNoSchedule`, `NoExecute` |
| `node-count` | data | yes | nodes carrying the reading, counted **before** truncation |
| `node-list` | data | one of these | node names, sorted and comma-joined, capped by `--max-nodes-per-entry` |
| `node-list-ref` | data | one of these | the `data` key holding this reading's names |
| `truncated` | data | yes | whether the cap dropped names from the node list |
| `collapsed` | data | collapsed items only | `true` on the single summary item for a high-cardinality label key (see below) |
| `groups` | data | non-collapsed items | comma-separated IDs of the node groups carrying the reading |
| `id` | group item context | yes | deterministic group ID (`g-<12hex>`, or `g-<64hex>` on a prefix collision) |
| `nodes` | `group` subtype data | yes | every cluster node name, sorted and comma-joined, once per snapshot |
| `sample-nodes` | group item data | yes | up to 5 sample node names from the group; non-empty when `node-count` > 0, and at most `node-count` names |
| `node-count` | group item data | yes | total nodes in the group |
| `group-count` | `summary` data | yes | number of node groups |

An item that omits a required field is rejected.

**Membership has exactly one source (non-collapsed items).** A non-collapsed
item carries `node-list` or `node-list-ref`, never both and never neither —
collapsed summary items (`collapsed: true`, described below) omit both fields
because per-value membership is not recorded. Node lists dominate snapshot
size, so a reading whose folded key describes it alone points at that entry
rather than repeating the names. A reference is honored only when it names the
key this reading folds onto *and* no other reading folds onto that key;
anything else would resolve to a different reading's nodes. Where two readings
collide on one key, both carry their own names, because the shared entry can
describe only one of them and which one is not predictable.

The count and the list must agree:

- `truncated` is `true` exactly when the node list ends with `(+N more)`
- `node-count` equals the names in the list plus `N` (with `N` zero when complete)

A count that disagrees is rejected in both directions: too low understates the
cluster, too high lets a consumer read a partial list as a complete one. A
marker whose `N` is unusable is rejected rather than read as absent.

`effect` is not checked against the three values listed above, so a snapshot
from a newer Kubernetes stays readable.

Consumers do not implement any of this: `topology.LabelReadings` and
`TaintReadings` resolve references and validate them, and return readings whose
`Nodes` are populated either way.

`key`, `effect`, and `value` identify a reading, so they live in `context`;
node membership is counted, so it lives in `data`. Items are sorted by
(`key`, `value`) for labels and (`key`, `effect`, `value`) for taints, because
`pkg/diff` compares items positionally. `summary.taint-count` and
`summary.label-count` count items, not `data` keys.

`data` keeps its folded encoding for non-collapsed readings and stays lossy: a
label key carrying multiple values is folded to `<key>.<value>`, which collides
with a label literally named that and drops one reading. Consumers read `items`
and fall back to `data` only for older snapshots — `topology.LabelReadings` /
`TaintReadings` do exactly that, and `HasLosslessReadings` reports which form a
subtype carries. Adding `items` beside `data` was originally additive-only under
[ADR-011](https://github.com/NVIDIA/aicr/blob/main/docs/design/011-artifact-apiversion-policy.md)
§2, so `data` and `node-list-ref` remain present in `aicr.run/v1` (removing
`data` entirely would require a new snapshot `apiVersion`).

However, two bounding changes within `aicr.run/v1` depart from the earlier
"byte-identical complete `data`" contract: collapsed high-cardinality label keys
are omitted from `label.data`, and `--max-nodes-per-entry=0` now defaults to 5
sample node names per entry instead of unlimited lists. Readers must not rely on
complete node lists in `data` or assume every label key appears in `label.data`.

### High-cardinality label collapse and node groups

To keep `NodeTopology` under Kubernetes' 1 MiB ConfigMap ceiling on typical
pooled fleets (where distinct node groups stay small relative to node count),
the collector applies two mechanisms within `aicr.run/v1`. The node range is
bounded by node-name length, because `group.data.nodes` still grows by about
one node name plus a separator per node: with long node names (roughly 40
characters, as on EKS) that one reading uses about 840 KB at 20,000 nodes and
passes 1 MiB at about 25,000 nodes, even with a single group.
(note: clusters with many distinct label combinations across many labels per
node still scale with `groups × labels per node` because each label item lists
every group that carries it):

1. **High-cardinality label collapse.** Any label key carrying more than
   `defaults.TopologyMaxDistinctValues` (64) distinct values across the cluster
   (such as hostnames, CSI node IDs, timestamps, or NVLink cliques) is emitted
   as a single collapsed summary item in `label.items` instead of per-value
   entries in `label.items` and `label.data`:

   | Field | Where | Required | Meaning |
   |---|---|---|---|
   | `key` | context | yes | collapsed label key, verbatim |
   | `collapsed` | data | yes | `true` |
   | `node-count` | data | yes | total nodes carrying the key |
   | `distinct-values` | data | yes | count of distinct values observed |
   | `min-nodes-per-value` | data | yes | smallest node count for any single value |
   | `max-nodes-per-value` | data | yes | largest node count for any single value |

   Consumers fail closed on collapsed keys: `NodeTopology.gpu-nodes.label`
   rejects both positive and negated (`!key`) selectors targeting a collapsed
   key, generic constraint evaluation of a scalar path on a collapsed label
   key fails with `INVALID_REQUEST` instead of treating the key as absent
   (which would exclude the constraint gracefully), and `pkg/fingerprint`
   treats a collapsed key as unknown.

2. **Stable node groups.** Nodes sharing identical non-collapsed labels and
   taints are partitioned into groups identified by a deterministic SHA-256
   hash (`g-<12hex>`, expanding to the full 64-character SHA-256 hex `g-<64hex>`
   on a 12-hex prefix collision). Each non-collapsed `label` and `taint` item
   carries a comma-separated `groups` field naming its groups, and a `group`
   subtype records each group's total `node-count` and capped `sample-nodes`,
   plus a once-per-snapshot `data.nodes` entry listing all sorted cluster node
   names for CNCF evidence redaction aliasing:

   ```yaml
   - subtype: group
     data:
       nodes: "gpu-0001,gpu-0002,..."
     items:
       - context: {id: g-3a7f9c12e4b0}
         data: {node-count: 2499, sample-nodes: "gpu-0001,gpu-0002,gpu-0003,gpu-0004,gpu-0005"}
   ```

   `summary.group-count` records the number of groups. Legacy `data` node lists
   are capped at `defaults.TopologyDefaultSampleNodes` (5) when
   `--max-nodes-per-entry` is unset. **Older-reader compatibility:** on a
   snapshot that contains a collapsed label item, older binaries do not reject
   the snapshot itself: it still loads, but a collapsed item carries neither
   `node-list` nor `node-list-ref`, which the older `LabelReadings` decoder
   rejects for the whole `label` subtype. Only `NodeTopology.gpu-nodes.label`
   fails closed on that error; fingerprinting logs the error at debug level
   and continues with no label values, so `aicr recipe --snapshot` can exit 0
   with different criteria than current binaries derive. Older `aicr validate
   --cncf-submission` collects node names to alias only from `label` and
   `taint` `data`, so node names past the 5-name `data` lists or under a
   collapsed `kubernetes.io/hostname` are never aliased and stay unredacted in
   the submission; older binaries must not build CNCF submissions from these
   snapshots. Any cluster
   with more than 64 nodes collapses `kubernetes.io/hostname`, so upgrade
   every reader before capturing snapshots with this build. On
   snapshots with no collapsed keys, older binaries see `truncated: true` on
   capped lists (>5 nodes) and fail closed, while current binaries decide
   `NodeTopology.gpu-nodes.label` exactly from groups at any cluster size.

Minimal evidence keeps `NodeTopology.summary` (including `group-count`) and
drops `taint`, `label`, and `group` (which carries `data.nodes` and sample node
names); redaction never carries `items` across the publication boundary.

## NetworkTopology shape

`TypeNetworkTopology` describes one hardware group's network layout (PFs,
rails, RDMA capabilities, kernel modules, identity). When emitted, the
Measurement MUST follow this layout:

```yaml
type: NetworkTopology
subtypes:
  - subtype: identity
    context:
      identifier:   <stable group identifier, lowercase, RFC-1123>
      machineType:  <e.g. GB300-NVL>
      gpuType:      <e.g. NVIDIA-GB300>
      linkType:     <Ethernet | InfiniBand | "">    # empty if unknown
      nodeSelector: <label=value selector that targets the group's nodes>
    data:
      pf-count:   <int>
      rail-count: <int>
  - subtype: capabilities
    data:
      sriov: <bool>
      rdma:  <bool>
      ib:    <bool>
  - subtype: pfs
    items:
      - context:
          pciAddress:       <e.g. 0000:03:00.0>
          deviceID:         <hex PCI device ID, e.g. 1023>
          psid:             <PSID string>
          partNumber:       <NVIDIA SKU / part number>
          rdmaDevice:       <e.g. mlx5_0>
          networkInterface: <e.g. enp3s0f0np0>
          model:            <human-readable NIC model from VPD, when set>
          connectedGPU:     <GPU identifier from preset topology, e.g. GPU0>
          gpuProximity:     <PCIe-topology class to connectedGPU, e.g. PIX>
        data:
          rail:     <int>
          numaNode: <int>
          traffic:  <east-west | north-south>
      - context: {...}
        data:    {...}
  - subtype: kernel-modules
    data:
      storage.0:    <module name>
      storage.1:    <module name>
      thirdParty.0: <module name>
      thirdParty.1: <module name>
```

### Subtypes

- **`identity`** — group identity and high-level facts. Strings (machineType,
  gpuType, linkType, identifier, nodeSelector) live in `context`. Numeric
  facts (pf-count, rail-count) live in `data`. When the source carries no
  `identifier` (l8k's read-only discovery never assigns one), the collector
  derives the same value l8k's mutating path would have — from machineType
  and gpuType — so the key is stable across both paths; it is omitted only
  when either input is also empty.
- **`capabilities`** — boolean cluster capabilities (sriov, rdma, ib) as
  scalar `Reading` values in `data`.
- **`pfs`** — per-PF records as `items`. Per-PF descriptive identifiers
  (PCI address, device ID, PSID, part number, RDMA device name, netdev
  name, VPD model string, connectedGPU + gpuProximity from preset
  topology) live in `context`; per-PF scalar facts (rail index, NUMA
  node, traffic class) live in `data`. Optional fields (`model`,
  `connectedGPU`, `gpuProximity`) are omitted when unset by l8k.
- **`kernel-modules`** — flat ordered lists of storage and third-party RDMA
  modules. Keys are dotted with a numeric suffix (`storage.0`, `storage.1`,
  `thirdParty.0`, ...) to preserve order and stay within the scalar
  `Reading` model. (This is a deliberate exception to the array-via-items
  pattern: the lists are short, lookup is rare, and the dotted-key form
  is cheap.)

### Field-placement convention

- `context` — values that *describe* or *identify* a record: textual,
  cardinality-low, used for grouping or display. Not constrained to be
  scalar `Reading`s.
- `data` — values that are *measured* or *counted*: int / float / bool /
  short string, addressable by key, comparable in validator constraints.

## Constraint paths

The constraints package addresses a single value within a Measurement using:

```text
{Type}.{Subtype}.{Key}                                # legacy form, looks in Subtype.Data
{Type}.{Subtype}[<selector>].{Key}                    # item form, looks in ItemEntry
```

Selector forms:

| Form | Example | Meaning |
|------|---------|---------|
| Index | `NetworkTopology.pfs[0].rail` | Items entry at index 0. |
| Predicate | `NetworkTopology.pfs[rail=3].pciAddress` | The unique Items entry whose `data["rail"].String() == "3"` (or `context["rail"] == "3"` if not in data). |

Predicate behavior — deterministic single-match resolution:

- LHS is looked up in `ItemEntry.Data` first (stringified via
  `Reading.String()`); falls back to `ItemEntry.Context` if not found in
  Data.
- Exactly one matching entry is required.
- Zero matches returns `ErrCodeNotFound`.
- Two or more matches returns `ErrCodeConflict`. Predicates that can match
  more than one entry are a recipe authoring error; pick a more specific
  field to disambiguate.

Key resolution inside the chosen `ItemEntry`:

- `Data` is consulted first (returns `Reading.String()`).
- `Context` is consulted next (returns the string directly).
- Missing key returns `ErrCodeNotFound`.

### Addressable paths and the catalog

`pkg/measurement/catalog.go` is the authority for which constraint paths are
*addressable* — which `{Type, Subtype, Key}` triples a supported producer can
emit and a path form can name — and `measurement.ValidatePath` is the check.
Recipe loading applies it to every constraint name, so a path no producer could
ever satisfy fails at load rather than degrading to `ErrCodeNotFound` at
evaluation time ([#1783](https://github.com/NVIDIA/aicr/issues/1783)).

Addressability is a static contract, not a claim about any snapshot. A path
`ValidatePath` accepts can still return `ErrCodeNotFound` from extraction when
the reading is genuinely absent — a cluster with no GPU pools emits no
`K8s.aks-gpu-pools.gpu-driver` — and that remains the designed
graceful-exclusion signal.

The catalog models two independent address spaces per subtype, because
extraction reads them from different places:

| Space | Path form | Source |
|-------|-----------|--------|
| Scalar | `{Type}.{Subtype}.{Key}` | `Subtype.Data` |
| Item | `{Type}.{Subtype}[<selector>].{Key}` | `ItemEntry.Data`, then `ItemEntry.Context` |

**Where the subtype ends is Type-dependent.** `{Type}.{Subtype}.{Key}` is
ambiguous when both parts may contain dots, so the catalog resolves it:

| Type | Split | Rationale |
|------|-------|-----------|
| `SystemD` | last dot | the subtype IS a unit name (`containerd.service`); D-Bus property keys carry no dot |
| everything else | first dot | subtype names carry no dot, so dotted *keys* resolve — `OS.sysctl./proc/sys/kernel/osrelease`, `NodeTopology.label.nvidia.com/gpu.present` |

The bracket form needs no rule: `[` delimits the subtype explicitly.

Consequences worth stating explicitly:

- **`Subtype.Context` is never addressable.** It is emitted and it appears in
  the snapshot, but no path form reads it, so the catalog deliberately omits
  those keys. `NetworkTopology.identity.linkType` is rejected.
- A subtype with an empty scalar space (e.g. `pfs`) rejects selector-free
  paths; a subtype with no items rejects selector paths.
- A predicate key is validated against the same item space as the result key,
  since `itemMatchesPredicate` and the key lookup read the same fields.
- Each space is either a closed key set or open (producer-defined). Open spaces
  cover `/etc/os-release` fields, sysctl paths, image names, node label/taint
  keys, and systemd unit names.

**What a producer change requires here depends on the space it touches:**

| Producer change | Catalog change |
|-----------------|----------------|
| New subtype | Required — an unlisted subtype fails at load unless its Type is open-subtype |
| New key in a **closed** space | Required — an unlisted key fails at load |
| New key in an **open** space | None — open spaces already accept producer-defined keys |
| Space becomes addressable a new way (items added to a scalar-only subtype, subtype names start carrying dots) | Required — the addressing rules change |

Omitting a required entry does not weaken a check; it makes a legitimate
constraint path fail at load for whoever first writes it. When a key space is
not provably fixed, declare it open rather than guessing a closed set.

## Stability contract

`pkg/measurement` is part of aicr's public API surface (see
[public-api.md](public-api.md)). The Go types AND the schema conventions
documented above are part of the contract. Field-level changes (renames,
type changes, semantic shifts in which fields go in `data` vs `context`)
are breaking and require a pseudo-version bump that downstream consumers
(`k8s-launch-kit`, external CI tools) pin against.

## See also

- `pkg/measurement/types.go` — the Go types
- [`docs/integrator/public-api.md`](public-api.md) — package stability tiers
- [`docs/integrator/recipe-development.md`](recipe-development.md) — how recipes consume Measurement values via constraint paths
