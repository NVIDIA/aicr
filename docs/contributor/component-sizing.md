# Component Memory Sizing

A sizing file lowers a controller's memory request and limit for clusters
smaller than the ones its values files are sized for, keyed on the GPU node
count a user states with `aicr bundle --nodes --size-memory` or, on an
`argocd-helm` bundle, `deployer.sizing.nodeCount`. This page is how you write or refine one.

The design is [ADR-030](https://github.com/NVIDIA/aicr/blob/main/docs/design/030-node-count-sizing.md).
The schema and loader live in the `pkg/recipe/sizing` package. `pkg/bundler/sizing.go`
holds the generation-time pass and builds the install-time rows;
`pkg/bundler/deployer/argocdhelm/sizing.go` validates and writes those rows
and holds the template. The ADR holds the derivation
rules below, and its amendment records that sizing is opt-in
(`--size-memory`), that a `--dynamic` path is left unsized, and the
`deployer.sizing.nodeCount` key. The tier values and their readings live only in the sizing files, so tuning
a value is a data change.

## How sizing applies

- The values files are the top tier. No count, or a count above the highest
  `maxNodes`, changes nothing.
- A count selects the lowest tier whose `maxNodes` is at or above it. Each
  memory request and limit the tier sets becomes the smaller of the resolved
  value and the tier's, compared as Kubernetes quantities. Sizing never
  raises a value.
- A path the values files do not set is skipped. So are paths set by the
  recipe's inline `overrides`, an ADR-015 profile lock set, a `--dynamic`
  path, or a `--set`, `--set-json` or `--set-file` override.
- After every override, a memory request above its limit at the selected tier
  fails the bundle with `ErrCodeInvalidRequest`. On `argocd-helm` only the row
  the bundle's own count selects is checked; every other row leaves out a limit that is
  below the static request, so a bundle with no count always builds.
- On `argocd-helm`, an upstream chart that is not vendored is sized at install
  time: the bundler writes `sizing/<name>.yaml` with one row per tier
  bound, and the child Application template merges the row
  `deployer.sizing.nodeCount` selects between the static values and the component's
  root-chart values. Vendored and local charts are sized at generation time.
  The template does not compare quantities, so a request set at install time
  above the selected limit is rejected by the API server at sync.
- A `--dynamic` path wins over sizing: a request or limit it reaches is left
  out of every row, because its root-chart value is merged after the row.
- A sizing file must not name a path that a bundle-rendered manifest reads:
  that manifest is rendered at generation time and cannot see install-time
  values. Nothing enforces this; it is checked in review.

## The file

`recipes/components/<name>/sizing.yaml`, referenced from the registry entry:

```yaml
- name: gpu-operator
  sizing:
    file: components/gpu-operator/sizing.yaml
```

```yaml
apiVersion: aicr.run/v1beta1
kind: ComponentSizing
basis: gpuNodes
resources:
  - path: operator.resources          # a resources block, as --set writes it
    tiers:
      - maxNodes: 250
        requests: {memory: 256Mi}     # leave a field out to keep the values file's
        limits: {memory: 768Mi}
        measurements:
          - sets: [requests, limits]  # which fields this reading set; [] if it only constrained
            kind: windowed            # or instantaneous
            window: 24h               # windowed only
            gpuNodes: 244
            nodes: 249                # total nodes; required on a windowed reading that sets limits
            pods: 11029               # optional
            p90: 250Mi                # optional
            max: 365Mi
            # truncatedAt: 512Mi      # only on a reading taken while OOM-killed: the limit then in force
            date: 2026-10-14
            version: v26.3.0          # optional: the component's chart version on that cluster
            ref: https://github.com/NVIDIA/aicr/issues/3214   # optional link to the raw data
      - maxNodes: 2000                # a bound with no values changes nothing
```

The block shows the fields. Its values are not a derived tier, and a real
file declares every shared bound.

The loader fails closed on: an `apiVersion` or `kind` other than
`aicr.run/v1beta1` and `ComponentSizing`; an unknown field; more than one YAML
document; no `resources`, or a resource with no `tiers`; a malformed `path`,
or one that overlaps another resource's; a `basis` other than `gpuNodes`;
`maxNodes` values that are not positive or do not strictly ascend; an
unparseable, zero or negative quantity; a limit below its request; a tier value above the same
field in the next higher tier; a request or limit set in a tier above one
that leaves it out; a limit at or below a `truncatedAt` recorded
in the same tier; a tier that sets `requests` or `limits` with no measurement
whose `sets` names it; a `sets` entry other than `requests` or `limits`, or
one naming a field the tier does not set; and a measurement missing `kind`, `gpuNodes`, `max` or
`date`, a windowed one missing `window`, or a windowed one that sets `limits`
missing `nodes`. Any one failure rejects the whole file.

An instantaneous reading that sets a limit without `nodes` covers clusters
only up to its `gpuNodes` in total.

`TestRegistrySizingPathsAreSet` fails when a request or limit a tier sets is
set in none of the component's `values*.yaml` files, so a key renamed by a
chart bump or a dropped default cannot turn sizing into a silent no-op. No unit test asserts a real tier's
values; they are validated against measurements, not pinned in the suite. The
stock render golden does hash the values the lowest tier produces, so it
changes with that tier.

Every component's file declares the same `maxNodes` bounds, so one count
selects the same row everywhere; `TestRegistrySizingFilesShareBounds` fails
otherwise. Do not name a path that one of the component's bundle-rendered
manifests reads: those are rendered at generation time and cannot follow
`deployer.sizing.nodeCount`.

## Deriving a tier

- **Covering reading.** Size a tier from a reading within 10% of its bound,
  above or below. Prefer windowed readings with a p90, then windowed with a
  max only, then instantaneous. With none that close, the nearest reading
  above the bound covers the tier.
- **Request:** the highest p90 among the covering reading and every reading
  inside the tier. Use a reading's max where p90 was not kept, and a
  truncated reading's value as it stands.
- **Limit:** the highest peak among the covering reading and every reading
  inside the tier, × 1.3.
- **Truncated readings.** A reading taken while the container was being
  OOM-killed is not a limit candidate. If the tier holds one, add the nearest
  reading above the bound whose peak exceeds the limit that killed it; the
  limit is still the highest peak among all candidates. With no such reading
  above the bound, leave the limit out of the tier and of every tier above
  it.
- **Instantaneous readings** stand in for p90 as they are, and × 1.7 for the
  peak.
- **DaemonSets:** the request uses the median across pods of each pod's p90;
  the limit uses the largest single-pod peak.
- **Drift.** For a controller whose peak grows at a constant node count, use
  the drifted peak.
- **Rounding:** up to a multiple of 256Mi below 2Gi, of 512Mi from 2Gi.
- **Ordering:** derive tiers from the lowest up. A tier's request and limit
  are each at least the tier below's; a tier may equal the tier above. A
  request or limit one tier leaves out is left out of every tier above it.
- **The values files are the ceiling:** leave out a request or limit whose
  requirement, after rounding, is at or above the values file's, in that tier and every tier
  above it. Where values files differ for a path, use the highest. A values
  file whose limit is below a peak measured on its own platform is undersized:
  fix that file.

Record every reading the derivation used in `measurements`, with `sets`
naming the fields it decided. A reading that only constrained the result,
such as a covering reading a higher one outweighed, gets `sets: []`.

## Taking readings

Windowed readings come from cadvisor's `container_memory_working_set_bytes`.
Read p90 and max over 24 hours, or 7 days where the Prometheus keeps it:

```promql
max by (pod) (quantile_over_time(0.9, container_memory_working_set_bytes{namespace="gpu-operator", container="gpu-operator"}[24h]))
max by (pod) (max_over_time(container_memory_working_set_bytes{namespace="gpu-operator", container="gpu-operator"}[24h]))
```

For a DaemonSet, take the median across pods of each pod's p90:

```promql
quantile(0.5, max by (pod) (quantile_over_time(0.9, container_memory_working_set_bytes{namespace="<namespace>", container="<container>"}[24h])))
```

Run them against the fleet Prometheus where the cluster ships cadvisor, or
through the in-cluster Prometheus with the Kubernetes API service proxy:

```bash
kubectl get --raw "/api/v1/namespaces/<namespace>/services/<prometheus-service>:9090/proxy/api/v1/query?query=<url-encoded query>"
```

Count GPU nodes with `kubectl get nodes -l nvidia.com/gpu.present=true`, and
record total nodes and running pods at the same time. An instantaneous
reading is one `kubectl top pod` sample; it is a floor, not a peak.

## Refining a tier

1. Take the readings above on a cluster near the tier's bound.
2. Apply the derivation to the new readings together with the ones the file
   already records, and replace the tier's values.
3. Update `measurements`: add the new readings, set `sets` on the ones that
   now decide each field, and drop readings nothing uses any more.
4. Run `go test ./pkg/recipe/sizing/` and bundle the recipe at a count
   inside the tier to see the new values. A change to the lowest tier also
   moves the stock render golden, whose `h100-eks-ubuntu-training-kubeflow+size-memory`
   entry bundles that one leaf at `--nodes 3 --size-memory`: regenerate it with
   `AICR_UPDATE_GOLDEN=1 go test ./pkg/bundler/ -run TestStockRenderParityGolden`.

Before each release that changes a sized component's pin or values, re-read
the readings of every tier of that component from the longest window kept,
and re-derive the tiers they move. A comment at the pin in
`recipes/registry.yaml` or at the top of the sizing file says when that is
already known to be owed.
