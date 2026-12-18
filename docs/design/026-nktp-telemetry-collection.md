# ADR-026: Adopt NKTP as the stock cluster telemetry pipeline in AICR

## Status

**Accepted** — proposed 2026-10-23. The stock recipes adopted NKTP on
2026-11-13 in [#3555](https://github.com/NVIDIA/aicr/pull/3555).

### Amendments

- **2026-11-12** ([#3791](https://github.com/NVIDIA/aicr/pull/3791)) —
  Added workload series and monitor namespaces to the runtime metrics
  contract so conformance checks can measure their own probe workloads.
- **2026-11-13** ([#3555](https://github.com/NVIDIA/aicr/pull/3555)) —
  Clarified that by default, runtime Prometheus loads no rules, probes,
  or scrape configurations and stores only declared and bundle-supplied
  series.
- **2026-11-16** ([#3850](https://github.com/NVIDIA/aicr/pull/3850)) —
  Lowered CPU requests to fit small system pools and adjusted HPA targets
  to preserve collector scale-out thresholds.
- **2026-11-20** ([#3851](https://github.com/NVIDIA/aicr/pull/3851)) —
  Clarified that CPU overrides also cover Target Allocators and
  kube-state-metrics and that the existing queue overrides still apply.
- **2026-12-16** ([#4456](https://github.com/NVIDIA/aicr/pull/4456)) —
  Added `nodeless_metrics` and its Target Allocator to scrape targets
  without a node. Extended system node placement and rollout checks to
  both workloads, bringing the totals to eight collectors and four allocators.
  Documented the post-delete hook that removes certificate Secrets and
  the manual cleanup procedure for clusters where the hooks cannot run.
  Clarified that when `otel-lgtm` is disabled, the backend check requires
  exporter endpoints or `--dynamic` overrides without verifying destinations.

## Decision Summary

AICR adopts NKTP, the NVKE Telemetry Pipeline (`nktp`), as the telemetry
pipeline of every stock recipe except `ocp` and
`b300-mk8s-ubuntu-inference-dynamo`. NKTP collects, processes, and exports
metrics, logs, and traces to a backend. Its bundled `otel-lgtm` is the
default backend. It is for evaluation only, and the cluster owner replaces it
for production use.

`kube-prometheus-stack` stays in `base`, reduced to the prometheus-operator and
one Prometheus server. It is no longer a monitoring stack or a backend. It is a
runtime dependency that supplies the few metrics AICR components query, such as
the GPU metrics behind `prometheus-adapter`. Each such component declares what
it reads in the registry, and the bundler scopes that Prometheus server to
exactly that. Consumers keep today's endpoint.

## Context and Decision Drivers

### AICR's telemetry today

Every stock recipe except `ocp` and `b300-mk8s-ubuntu-inference-dynamo`
installs `prometheus-operator-crds` and `kube-prometheus-stack` in the
`monitoring` namespace. `kube-prometheus-stack` runs a Prometheus server,
Grafana, Alertmanager, `kube-state-metrics`, and `node-exporter`, and collects
metrics only. Its defaults are for evaluation: the Prometheus server on
`emptyDir`, Grafana with the password `admin`, and Alertmanager with no
receiver. Five platform overlays give the Prometheus server a 50Gi volume.

Its Prometheus server serves two roles, which this decision separates:

- **Cluster observability:** dashboards, node and Kubernetes metrics, and
  alert rules. No AICR component reads these.
- **Runtime metrics for components:** `prometheus-adapter` turns series into
  the custom and external metrics APIs, which HPAs and the `pod-autoscaling`
  and `cluster-autoscaling` conformance checks use. The Dynamo planner, in
  its SLA mode, queries frontend and router traffic series.

### NKTP

NKTP, the NVKE Telemetry Pipeline, is a scalable OpenTelemetry pipeline for
collecting, processing, and exporting Kubernetes metrics, logs, and traces,
with sensible defaults and flexible, shareable configuration. It ships as one
Helm chart:
[`nktp`](https://github.com/dsx-ai-factory/nvke-telemetry-pipeline/tree/main/nktp).
The chart installs the OpenTelemetry (OTel) Operator and a fixed topology of
collectors, each an `OpenTelemetryCollector` resource.

| Workload | Role |
|---|---|
| `gateway_metrics`, `gateway_logs`, `gateway_traces` | Per-signal export to the backend. Autoscaled. |
| `daemonset` | One per node: container and host logs, host metrics, node-local scraping, OTLP ingest. |
| `large_target_metrics` | Scrapes targets whose monitors carry the `nktp.nvidia.io/large-target: "true"` label, such as the `kube-state-metrics` Deployments. |
| `nodeless_metrics` | Scrapes targets without a Kubernetes node, such as external URLs and static targets. |
| `cluster_events` | Kubernetes events, once per cluster. |
| `watchdog` | Receives the collectors' own telemetry on a separate path. |

Four Target Allocators assign scrape targets. The node, large-target and
nodeless allocators discover targets from `ServiceMonitor`, `PodMonitor`,
`Probe` and `ScrapeConfig` resources. The fourth serves the watchdog's
own targets. NKTP bundles `kube-state-metrics`,
`node-exporter`, `metrics-server` (off by default), and `otel-lgtm`, and it
requires cert-manager.

### Decision drivers

1. **Logs and traces.** A stock cluster collects metrics only. Logs go
   nowhere unless the owner brings an agent, and instrumented workloads have
   no endpoint to send traces to.
2. **GPU-node host metrics.** `kube-prometheus-stack`'s `node-exporter` follows
   the system node selector, so with one set, GPU nodes report no host metrics.
3. **Scale.** One Prometheus server scrapes every target, and the recipe offers
   no sharding.
4. **Runtime consumers keep working.** The adapter's APIs and the Dynamo
   planner must work without changes on their side, and an owner must still
   be able to autoscale on a workload's own metrics.
5. **Class boundaries.** Under ADR-018, observability
   is `ops`, and a `core` component depends only on `core` components. The
   `core` components that render monitors therefore depend on the monitoring
   CRDs, never on a collector or a backend.

## Decision

### 1. Adoption Scope

`nktp` is a stock component in `base`, class `ops`. Cluster observability moves
to it: dashboards, node and Kubernetes metrics, logs, events, and the traces of
instrumented workloads. `ocp` keeps OpenShift's own monitoring.
`b300-mk8s-ubuntu-inference-dynamo` disables the monitoring set.

### 2. Observability Backend and Runtime Metrics Dependency

**Observability backend.** NKTP exports to `otel-lgtm` by default. This is
the one place its limits are stated. `otel-lgtm` is upstream's image for
development, demos, and testing. It runs as one pod with all data on
`emptyDir`, lost on every restart, including any NKTP upgrade that changes a
dashboard. Its Grafana grants anonymous Admin, it runs as root, and it has no
rule evaluation or Alertmanager. It is an evaluation backend and inherently
insecure in production: anyone who can reach it inside the cluster reads every
collected log as Grafana Admin. AICR does not harden it. For production the
owner disables it and points NKTP's exporters at their own backend, which owns
persistence, access control, alerting, and retention.

**Runtime metrics dependency.** `kube-prometheus-stack` stays in `base` as a
runtime dependency of the components that query metrics. It keeps its release,
namespace, and Service (`kube-prometheus-prometheus.monitoring:9090`), so the
adapter and the Dynamo planner are unchanged. It runs only the
prometheus-operator and one Prometheus server. There is no Grafana,
Alertmanager, `node-exporter`, `kube-state-metrics`, rule, or default
ServiceMonitor. It stores hours of data, capped by time and size, on a
size-limited `emptyDir`, with no persistent volume, because its consumers rely
on recent data. It stays in production; an owner may replace it under the
contract in Decision 3.

**Why the two roles are separate.** Pointing the consumers at `otel-lgtm` ties
HPAs to an evaluation backend and to NKTP's pipeline, and forces
owners to re-point every consumer when they move to production. Feeding a
separate Prometheus server from NKTP's pipeline keeps that coupling since a
Prometheus server outage can cause backpressure on NKTP's main pipeline.
Scraping the declared targets directly keeps the runtime path independent of
NKTP, at the cost of scraping those few targets twice.

### 3. Runtime Metrics Contract

A component that queries the runtime Prometheus server declares
`telemetry.promql` in its registry entry:

- `monitorsFrom` names the components whose ServiceMonitors and PodMonitors
  expose the data. Each resolves to its namespace in the resolved recipe.
- `series` lists RE2 patterns, matched against the metric name as scraped.

`prometheus-adapter` declares `gpu-operator`, the three DCGM gauges it maps,
and the gauge the `pod-autoscaling` check scales on. `dynamo-platform` declares
itself and the planner's SLA-mode traffic series.

At bundle time, on every path (CLI, API server, and SDK), AICR takes the union
of the enabled consumers' declarations and writes it at value paths that
`kube-prometheus-stack`'s registry entry declares. The Prometheus server then
selects every monitor in exactly those namespaces and in its own, whatever
their labels, and keeps only the declared series. By default it loads no rules,
probes, or scrape configurations; the paths the bundler writes cannot be
overridden. A declared source that is absent or disabled fails the bundle, as
does a pattern that does not compile. With `kube-prometheus-stack` disabled
nothing is injected or checked, and consumers use the platform's Prometheus, as
`prometheus-adapter-ocp` does with OpenShift's Thanos Querier. Adding an AICR
consumer is a registry change only; overlays carry no telemetry configuration.

**Workload metrics.** A cluster owner can add a workload's series, for example
to autoscale an inference server on its queue depth:

- At bundle time, `runtimeMetrics.series` adds patterns to the kept series, and
  `runtimeMetrics.namespaces` adds namespaces whose monitors are loaded. The
  bundler merges both with the registry's declarations.
- A monitor created in the Prometheus server's own namespace may select targets
  in any namespace, so a workload whose series are already kept needs no new
  bundle.
- The adapter serves a series only through a rule in its values.

The series filter matches names only. Whoever can create a monitor in a
selected namespace can supply any kept series, the GPU series included, so that
permission is access to the HPAs' inputs.

**Conformance.** `pod-autoscaling` takes the workload path: it creates its
PodMonitor in the Prometheus server's namespace. `ai-service-metrics` shows that
the monitoring system discovers and collects a workload's metrics, so it queries
the backend NKTP exports to: `otel-lgtm` on a stock bundle, or a Prometheus
query URL the owner supplies. Without either, the check is skipped and the
CNCF requirement is reported as not tested. Each target's `up` series is the
evidence of discovery. `otel-lgtm`'s evaluation
posture does not affect the evidence, which shows that metrics are discovered
and collected, not that the backend is fit for production. No runtime consumer
reads that backend.

**Replacing the runtime Prometheus server.** An owner who points consumers at
their own backend must provide:

- the Prometheus query API, at a URL and path prefix;
- authentication and CA trust that each consumer can carry: the adapter's
  authentication configuration, as on OpenShift, and the planner's token and
  CA. The planner sends no custom headers today;
- a selector that scopes queries to this cluster, if the backend is shared.
  Without one, external metrics average every cluster's GPUs;
- network reachability from every consumer.

The Prometheus CRD marks scrape classes, which carry the series filter, as
experimental. Their behavior is pinned by the operator in
`kube-prometheus-stack` and by `prometheus-operator-crds`, qualified together.

### 4. Upstream Ownership Boundary

NKTP owns its topology, every collector configuration, target discovery,
the RBAC and versions of its bundled dependencies, the collector image,
scale validation, and its release process.

AICR owns release selection, the values files, node placement paths,
dependency edges, health and conformance assertions, rendering across
deployers, mirror and BOM coverage, transition records, catalog
documentation, the runtime Prometheus server's values, and the runtime metrics
contract.

AICR consumes NKTP's public, versioned releases as it consumes
`kube-prometheus-stack`'s, with no fork or patch, and adapts them through
values.

### 5. Compatibility Contracts

Each contract states the requirement; the implementation sets the values
that meet it.

**Dependencies and readiness.**

- `nktp` depends on cert-manager, for its operator's webhooks, and on
  `prometheus-operator-crds`, for its monitors. Both are `core`.
- `nktp` also depends on `kube-prometheus-stack`, so that on an existing cluster
  `kube-prometheus-stack`'s `node-exporter` is gone before NKTP's binds the same
  host port.
- A component that renders monitors depends only on
  `prometheus-operator-crds`.
- NKTP's autoscalers need the resource metrics API. Each platform overlay
  enables NKTP's bundled metrics-server where the platform ships no such API.
- The node collector needs the `privileged` Pod Security level, which its
  namespace carries.
- Nothing inside the release is sequenced. The collector resources are created
  at the same time as the operator; its webhooks fail open and admit them even
  before the operator is running, and the operator builds the collectors once it
  starts. A deployer can report the release ready before any collector exists,
  as `helm install --wait` does, so AICR's health check, not the deployer,
  confirms the pipeline is up.

**CRDs.**

- NKTP is the sole owner of the `opentelemetry.io` CRDs. AICR replaces them
  on upgrade wherever the deployer supports a CRD step, and neither the step
  nor the release applies the monitoring CRDs bundled inside NKTP's chart,
  which belong to `prometheus-operator-crds`.
- Uninstall keeps the CRDs. On deployers that run Helm hooks, the
  `pre-delete` Job deletes NKTP's collectors and the `post-delete` Job
  removes their certificate Secrets. Neither Job tolerates taints. If the
  Jobs cannot schedule, follow the [manual cleanup procedure](../user/component-catalog.md#nktp-telemetry-pipeline)
  before uninstalling.

**Scheduling and resources.**

- NKTP's central workloads, `otel-lgtm`, and the runtime Prometheus server and
  its operator are system-class.
- The node collector, `node-exporter`, and the `kube-state-metrics`
  DaemonSet reach every node.
- Collectors keep NKTP's priority class, with AICR setting its
  `preemptionPolicy` to `Never`, so adopting NKTP never evicts a running
  workload.
- Each stock platform's system pool must fit NKTP's central workloads, and
  qualification shows that it does.
- AICR overrides CPU requests and HPA CPU targets (#3849): the collectors'
  CPU requests, the target allocators' CPU requests, and kube-state-metrics'
  CPU requests, both its per-node DaemonSet and its shard Deployments. NKTP's
  defaults reserved more CPU than a small system pool has. Each autoscaled
  collector's `targetCPUUtilization` keeps NKTP's absolute scale-out
  threshold, counting the native `otc-sidecar` request, so these values must
  be re-derived from the chart's default requests, targets, and sidecar
  requests on every NKTP chart bump. Memory requests, limits, and the memory limiter stay NKTP's.
  AICR's existing queue overrides, which disable persistent sending queues and
  set the watchdog's in-memory queue to 8 MiB, are unchanged.

**Security and data.**

- **Privilege.** The OTel Operator holds cluster-wide RBAC over workloads and
  its CRDs. Target Allocators and collectors read monitors, pods, nodes, and
  events cluster-wide. The node collector is privileged and mounts host log
  and metric paths. `otel-lgtm` runs as root. NKTP's other workloads run
  non-root, read-only, with capabilities dropped. `kube-state-metrics` Secret
  metrics stay off.
- **Data.** Logs are collected from every container in every namespace, from
  the node journal, from host auth and audit logs, and from the API server
  audit log where present. NKTP's default pipelines mask recognized
  credentials in log bodies and attributes before export. Unknown credential
  names and encoded secrets pass through, and the source files keep the
  originals.
- **Trust model.** Access control belongs to the backend. With `otel-lgtm`,
  in-cluster access means access to every collected log (Decision 2).
  Excluding namespaces or sources means editing NKTP's collector
  configuration.

**Health and validation.**

- NKTP's health check is read-only and fails closed. It requires:
  - the `OpenTelemetryCollector` CRD to be `Established`;
  - the operator, all eight collector workloads, all four Target
    Allocators, and the bundled exporters to be rolled out;
  - no release pod to be failed, pending, or crash-looping.
- `kube-prometheus-stack`'s health check covers only the operator and the
  runtime Prometheus server.
- The adapter's health check requires its metrics APIs to be `Available`.
- When `otel-lgtm` is disabled, the bundle requires endpoints for the three
  gateways, the watchdog and its sidecar. Operators can supply them at install
  time with `--dynamic`. The check does not verify the destinations.

**Migration and rollback.**

On an existing cluster the change is an in-place upgrade of
`kube-prometheus-stack` plus a new `nktp` release.

- **What the upgrade removes.** It removes Grafana, Alertmanager,
  `node-exporter`, `kube-state-metrics`, and every rule and default monitor.
  Dashboards and rules authored on `kube-prometheus-stack` go with it unless
  exported first.
- **Interruption.** The operator recreates the Prometheus server on `emptyDir`,
  so the adapter's metrics are unavailable for about half a minute, and the
  runtime Prometheus server starts empty.
- **Left behind.** Three objects remain: the Prometheus server's old volume, the
  admission webhook Secret, and the operator's kubelet Service in
  `kube-system`.
- **Where the steps ship.** They ship as an ADR-021 `manual` record on
  `kube-prometheus-stack`, with steps for all seven deployers, and the
  upgrade guide (`docs/user/upgrading.md`) carries them.
- **Rollback.** Rollback restores the previous release's values. NKTP must be
  removed first, because the restored stack's `node-exporter` binds the same
  host port as NKTP's.

## Consequences

**Positive.**

- Every recipe with NKTP collects logs, events, and OTLP traces as well as
  metrics, through one pinned, mirrored, health-checked pipeline.
- Host metrics reach GPU nodes.
- Collection scales per node by construction, and through the autoscalers on
  every platform with a resource metrics API.
- The runtime consumers are unchanged.

**Negative.**

- The observability backend has the limits in Decision 2 on every platform:
  - no persistence, including on the five platforms with a volume today;
  - no alert evaluation.
- `--storage-class` no longer reaches telemetry. It still applies to
  `nvsentinel-mongodb` and `slurm-accounting-mariadb`.
- Every recipe with NKTP collects every container's logs, the node journal, and
  host auth and audit logs, with no namespace filter.
- NKTP requests several times the resources of today's stack, including a
  share on every GPU node.
- Upgrading interrupts the adapter for about half a minute and leaves three
  objects to clean up.

**Neutral.**

- AICR consumes NKTP releases as it consumes `kube-prometheus-stack`'s.
- Production backends are the owner's choice.
- `kube-prometheus-stack` keeps its name but is no longer a monitoring stack.

## Alternatives Considered

**Replace `kube-prometheus-stack` entirely, with consumers reading
`otel-lgtm`.** Rejected: it ties HPAs to an evaluation backend
and to NKTP's pipeline, and owners must re-point every consumer to reach
production.

**NKTP feeds a new Prometheus server with only the declared series.** Rejected:

- A Prometheus server outage adds backpressure on NKTP's main pipeline.
- An unauthenticated write endpoint lets any pod feed HPAs false metrics.
- It adds a component and changes every consumer's endpoint.

**Keep the full stack, with NKTP for logs and traces only.** Rejected: NKTP
has no per-signal switch. The two `node-exporter`s collide on a host port,
and each stack scrapes the other's targets unless AICR overrides NKTP's
collection configuration.

**A standalone prometheus-operator and Prometheus server.** Rejected: there is
no maintained standalone operator chart, so AICR would maintain manifests or
adopt a third-party chart, and every consumer would be re-pointed. It reaches
the same result as the reduced stack with more AICR-owned surface.

**Harden `otel-lgtm` into a supported backend.** Rejected: upstream positions
the image for development, demos, and testing, and says a persistent volume
does not change that.

**NKTP only, with no in-cluster Prometheus server.** Rejected for now:

- No OpenTelemetry component serves the custom or external metrics APIs.
- The KEDA route for OTLP is a 0.x add-on from one vendor that serves
  external metrics only.
- An NVIDIA-owned adapter would be a new project.
- Any route through NKTP's node collector couples the HPA path to the
  pipeline.

**Do not integrate NKTP.** Rejected: logs, GPU-node host metrics, and
scale stay unaddressed.

## Acceptance Criteria

**Release and supply chain.**

- Every image the chart deploys, all of them third-party, can be pinned by
  digest through the chart's values, per ADR-006.
- The chart host is on the registry allowlist, and `aicr mirror list` finds
  every image.
- The chart is signed, with provenance, by NKTP's release workflow.

**Rendering and lifecycle.**

- Bundles render deterministically on all seven deployers, with BOM and
  mirror coverage.
- The `opentelemetry.io` CRDs upgrade across a chart bump on every deployer
  with a CRD step.
- Dependency order is exercised on the KWOK deployer matrix and on UAT.
- Uninstall and rollback are exercised on every deployer, including
  uninstall without hooks on a fully tainted cluster.
- Upgrading from an earlier NKTP release to the candidate keeps telemetry
  flowing.

**Runtime metrics.**

- Every stock recipe that enables `kube-prometheus-stack` injects exactly the
  declared and bundle-supplied namespaces and series, plus the server's own
  namespace, identically through the CLI, the API server, and the SDK. The
  others inject nothing.
- By default, the runtime Prometheus server stores only declared and
  bundle-supplied series, within its time and size caps.
- The adapter serves both metrics APIs, and `pod-autoscaling` and
  `cluster-autoscaling` pass.
- An HPA scales on a workload series added through `runtimeMetrics`, with its
  monitor in the server's namespace.
- Each PodMonitor that `pod-autoscaling` creates in the server's namespace is
  named for its run and is removed even after an interrupted run.
- The Dynamo planner's SLA queries return data on an inference-dynamo
  recipe.

**Conformance.**

- `accelerator-metrics` passes unchanged. `ai-service-metrics` passes against
  the backend NKTP exports to.
- The CNCF submission rendered from a stock bundle's conformance run reports
  `ai_service_metrics` and `pod_autoscaling` as passed.
- The Chainsaw monitoring assertions match the reduced stack and NKTP, and pass
  in the GPU CI lanes.

**Operational safety.**

- With the system node selector set, every central workload schedules on
  each UAT platform's system pool.
- The node agents run on every node, GPU nodes included.
- NKTP's autoscalers report utilization wherever a resource metrics API
  exists.
- Resource use is measured, and NKTP's published scale benchmark covers the
  largest stock target.
- Exporters use bounded queues, and their drops are visible on the watchdog
  path.
- The release sends cumulative counters.

**Security.**

- RBAC is documented per principal.
- Data handling and the evaluation posture of `otel-lgtm` are documented.

**Migration.**

- On each UAT platform, upgrading from the previous AICR release by the upgrade
  guide slims `kube-prometheus-stack`, cleans up the three leftover objects, and
  installs NKTP. Both the `helm` path and a GitOps prune path are exercised.
- NKTP discovers every existing monitor, and the adapter serves GPU metrics
  afterward.
- The upgrade check reports the `manual` record.

## References

- [NKTP Helm chart](https://github.com/dsx-ai-factory/nvke-telemetry-pipeline/tree/main/nktp):
  the NVKE Telemetry Pipeline. The qualified release is recorded on the
  implementation pull request.
- [OpenTelemetry Operator](https://github.com/open-telemetry/opentelemetry-operator)
- [grafana/otel-lgtm](https://github.com/grafana/docker-otel-lgtm)
- [kube-prometheus-stack](https://github.com/prometheus-community/helm-charts/tree/main/charts/kube-prometheus-stack)
- [prometheus-operator-crds](https://github.com/prometheus-community/helm-charts/tree/main/charts/prometheus-operator-crds)
- [prometheus-adapter](https://github.com/kubernetes-sigs/prometheus-adapter)
- [Component contributor guide](../contributor/component.md)
- [ADR-006: Container Image Pinning Policy](006-image-pinning-policy.md)
- [ADR-007: Recipe Evidence](007-recipe-evidence.md)
- [ADR-018: Class-Partitioned Bundles](018-class-partitioned-bundles.md),
  as amended by #3341
- [ADR-019: k8s-aibom Runtime AI Inventory Component](019-k8s-aibom-runtime-inventory.md)
- [ADR-021: Component Upgrade Safety](021-component-upgrade-safety.md)
- [ADR-025: NVIDIA Cluster Readiness Engine Component](025-nvcre-cluster-certification.md)
- NVIDIA/aicr#3341 (class definitions) and #3350 (class field and
  dependency boundaries)
