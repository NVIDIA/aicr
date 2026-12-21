# Validator Catalog

The validator catalog (`catalog.yaml`) defines which validation checks are available, what phase they belong to, and how they run as Kubernetes Jobs.

## Catalog Structure

```yaml
apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
metadata:
  name: aicr-validators
  version: "1.0.0"
validators:
  - name: operator-health           # Unique identifier, used in Job names
    phase: deployment               # deployment | performance | conformance
    description: "Human-readable"   # Shown in CTRF report
    image: ghcr.io/.../img:latest   # OCI image reference
    timeout: 2m                     # Check's own budget (AICR_CHECK_TIMEOUT); activeDeadlineSeconds adds 3m headroom
    args: ["operator-health"]       # Container arguments
    env: []                         # Optional environment variables
    resources:                      # Optional (omit for defaults)
      cpu: "100m"
      memory: "128Mi"
```

## Scale Scenarios

An optional top-level `scale:` list defines scale scenarios (ADR-033). A recipe
opts into one by listing its name in `validation.scale.checks`. A name resolves
to exactly one entry across `scale` and `validators`, and `phase: scale` is not
a valid `validators[]` phase. The list decodes strictly, so a misspelled field
is rejected. `--data` entries merge by name like `validators`; catalogs composed with `--with` union their entries, and a name two catalogs define is rejected. The catalog
ships no scale entry yet.

Every field is a closed vocabulary. A prerequisite, observation, condition,
measurement or disruptive operation AICR has no code for is rejected when the
catalog is read, rather than carried to a runner that would ignore it. The
three free-form maps — `runner.config`, `workload.config` and `load` — are the
runner's and the workload's own surface; they are still covered by the
definition digest below.

```yaml
scale:
  - name: example-scenario          # Unique across scale and validators
    description: "Human-readable"
    timeout: 30m                    # Required; below 65m55s (envelope = timeout + 9m05s, strictly below 75m)
    runner:
      type: kube-burner             # Required; must be a runner this build ships
      config: {}                    # Inline runner config, or configRef — never both.
                                    # Shown empty for shape only: the runner
                                    # rejects a scenario carrying neither,
                                    # in-cluster (see below), not at load.
      # configRef: scale/runner.yaml  # Clean relative path, read from --data or the embedded data; its content is digested
    workload:
      components: [node-feature-discovery]   # Recipe components that must be present and enabled
      # config: {}                  # Workload's own surface; free-form
    observationWindow: 2m           # Required with disruptiveActions, rejected without them; < timeout
    disruptiveActions:              # Required; write `disruptiveActions: []` to declare none
      - operation: restart          # One of: restart
        target: component:node-feature-discovery/Deployment/nfd-master
    prerequisites:
      - kind: componentReady        # One of: apiGroupServed, componentReady (snapshot parses but is always rejected — see below)
        componentRef: node-feature-discovery
      # - kind: apiGroupServed
      #   apiGroup: nfd.k8s-sigs.io   # The core group is written as ""
    load: {}                        # Runner-specific
    measurements:
      - name: nodes
        unit: count
        source: observation         # One of: observation, runner
    observations:
      - name: nfd-pods
        kind: podLifecycle          # One of: podLifecycle, readyTransition, runnerMeasurement
        componentRef: node-feature-discovery
        podSelector: {app: nfd-master}
      # - name: churn-latency
      #   kind: runnerMeasurement
      #   measurement: podLatencyQuantiles   # The runner's own vocabulary
    passConditions:
      - observation: nfd-pods       # Must name a declared observation
        field: oomKills             # Must be a field that observation's kind reports
        value: "== 0"               # pkg/constraints comparison syntax
```

A condition's `field` is closed per observation kind, because missing data
never satisfies a condition: a field the observation does not report would
make the scenario permanently unpassable rather than rejected.

| Observation kind | Fields a condition may read |
|------------------|-----------------------------|
| `podLifecycle` | `restarts`, `oomKills`, `evictions`, `failures` |
| `readyTransition` | `readySeconds`, `unreadySeconds`, `transitions` |
| `runnerMeasurement` | `value` |

These field names are provisional: the runner produces them, but what a
condition on each one means is still being reconciled between the two sides.
`readySeconds` and
`unreadySeconds` are measured from when the observer started, which is before
the load is applied, so today they are run-elapsed times and not the recovery
time after a disruptive action. A condition on them is a condition on the
whole run.

The two also carry the **same** quantity once a pod has become ready: the
seconds that passed before the first Ready transition. `readySeconds` is
therefore not the time anything spent ready, and `readySeconds >= 30` asserts
that the workload took at least thirty seconds to come up, not that it stayed
up for thirty. Before any Ready transition the two diverge: `unreadySeconds`
is the elapsed run so far, and `readySeconds` is absent, which no condition
satisfies. An observation that matched no pod at all reports neither, nor
any other field: a complete reading of zero is what a cluster that held
looks like, and a selector that matched nothing must not say that. Prefer `transitions` where what you mean is that readiness was
observed at all.

### Runners

The runner type is not catalog data: a scenario is executable only if this
build ships code that can interpret the runner's results, so the type is
looked up in a Go dispatch table (`pkg/validator/v1/scale_runners.go`), which
also fixes the validator image and the result-interpretation version recorded
with every result. A type outside the table fails the scale preflight with
`INVALID_REQUEST`, offline, before any Job exists.

The image is shown as the table records it, before image tag resolution
rewrites `:latest` (see [Image Tag Resolution](#image-tag-resolution)).

| Type | Image | Interpretation version |
|------|-------|------------------------|
| `kube-burner` | `ghcr.io/nvidia/aicr-validators/scale:latest` | 1 |

### What a runner configuration may declare

`runner.config` (or the content of `runner.configRef`) is read by the runner
itself, and only a narrow subset of the load generator's own surface reaches
it. AICR renders the generator's whole configuration; the scenario declares
`jobs`, each with a `name`, optional `iterations`, `qps` and `burst`, and a
list of `objects`, each with an inline `template`, optional `replicas` and
optional `inputVars`. The runner decodes the block strictly, so an unknown key
fails the scenario rather than being silently dropped — a key the renderer
ignores would describe load the run does not apply, while the definition
digest would still vouch for it. Unlike the entry's own fields, that decode
happens **in-cluster, when the runner starts**: `ScaleEntry.Validate` never
inspects `runner.config`, so a typo here survives catalog load and preflight
and fails only once the namespace, RBAC, ConfigMap and Job exist.

```yaml
runner:
  type: kube-burner
  config:
    jobs:
      - name: churn
        iterations: 50
        objects:
          - replicas: 2
            template: |
              apiVersion: v1
              kind: ConfigMap
              metadata:
                name: scale-load-{{.Iteration}}-{{.Replica}}
              data: {}
```

Everything the run's safety rests on is written by AICR, not taken from the
scenario: the job type is always `create`, the namespace is the one the run
owns, the ownership labels are injected, the generator's own garbage
collection is off (it must not delete anything, or "confirmed clean" would
mean "nothing looked"), and the indexer is local with no external endpoint,
so the run sends no telemetry outside the cluster. A template is inline only —
there is no path or URL form — which keeps the applied bytes inside what the
definition digest covers.

The runner rejects, before it creates anything:

- an object template that is empty, or that is not a single YAML document
  whose `apiVersion`, `kind` and `metadata` are literal — a multi-document
  template would carry an unchecked second object past every gate below;
- a template naming a cluster-scoped kind, asked of the cluster's own
  discovery rather than a built-in list, so deleting the run's namespace
  reclaims everything the scenario made;
- a template naming a namespace other than the one the run owns;
- a kind the cluster does not serve;
- an `inputVars` value containing a line break, or of a type the runner
  cannot inspect — a newline could close the scalar it lands in and add keys
  the checks above never saw;
- a scenario with no runner configuration, a configuration declaring no job,
  or a job declaring no object — nothing to create is a scenario that cannot
  support the claim it makes;
- a job name that is not a DNS-1123 label, or two jobs sharing a name;
- a template whose `apiVersion` or `kind` is empty;
- a `load` block carrying an unknown key, or a value whose shape the runner
  cannot read;
- counts above their bounds: `ScaleRunnerMaxJobs` (8) jobs,
  `ScaleRunnerMaxObjects` (8) templates per job, `ScaleRunnerMaxIterations`
  (100000) iterations, `ScaleRunnerMaxReplicas` (1000) replicas per template,
  and `ScaleRunnerMaxTotalObjects` (1000000) objects across the whole
  scenario, since the per-field caps multiply.

A `load` block may set `qps`, `burst` and `iterations`, and those three are
the whole legal set, since it decodes strictly too. A job's own value wins
over the `load` default, which wins over the built-in: rates fall back to
`defaults.ScaleRunnerQPS` and `ScaleRunnerBurst` (20 each), and iterations to
**1** — so an object template with no `iterations` anywhere is applied once.

> **Preview, and subject to change.** This create-only, namespaced-only
> restriction is stricter than ADR-033 requires. It is what the runner
> enforces today, because a runner that can delete, patch or create
> cluster-scoped objects can leave residue no inventory reconstructs; whether
> it becomes a frozen contract rule is still open.

### Disruptive action targets

A target is written `component:<componentRef>/<Kind>/<name>`, with `Kind` one
of `Deployment`, `StatefulSet` or `DaemonSet`. The namespace is never written
in the target: it is resolved from the recipe's `componentRefs`, so a scenario
cannot name a namespace the recipe does not deploy into. The preflight
resolves every target offline and rejects a component that is missing,
disabled, or has no resolved namespace. A `componentReady` prerequisite and a
`podLifecycle` or `readyTransition` observation resolve by the same rule, for
the same reason: readiness is read from the component's workload, and a
component the recipe never gave a namespace is one nothing can look for. The
runner checks the same thing again before it patches anything, against the
target's own component rather than against the set of namespaces the recipe
uses, because this is the only path that touches an object the run did not
create.

A scenario that declares a disruptive action must also declare an
`observationWindow`, and one that declares no action may not. The patch
returns when the apiserver accepts it, not when the controller has acted on
it: the pod going away, its replacement arriving, that replacement becoming
Ready all happen afterwards. The window is how long the run keeps watching
after it has issued its actions, so the conditions are read over a period
that contains the effect they are about. Without it a scenario would report
a verdict on a disruption it could not have seen.

The window must be shorter than the scenario's own `timeout`, which it is
spent inside: a window given the whole timeout cannot run its course, because
applying the load and issuing the actions come first. A run whose window is
cut short by its timeout fails rather than reporting the conditions, since
the observers would otherwise report a complete observation of a period that
ended before the effect arrived.

The window is also what the action's own record is measured over. Each entry
in the result's `actions` carries the operation, the resolved target and,
when the apiserver accepted the patch, the instant it did, and then a
`replacement` saying what the run
observed of the pods that workload replaced: a count, a bounded sample of
their UIDs, when the first appeared, whether the watch kept continuity, and a
`detail` explaining an incomplete observation.
Identity is by UID, so a StatefulSet replacing a pod under the same name
still reads as a replacement. An action with no `replacement` was never
watched — it failed to issue, or its target declares no pod selector to tell
its pods from the namespace's — which is deliberately distinct from a
`replacement` of count 0, an observation that nothing rolled.

When every selected scenario passes, the run logs one block per scenario
before any Job exists: the scenario name, its definition digest, the runner and
interpretation version, and each operation with the namespace, kind and name it
resolved to. A scenario that declares none says so rather than printing
nothing. If any scenario is rejected, no block is printed for any of them — the
preflight aggregates every problem and returns before it logs.

### Definition digest

Each scenario has an effective-definition digest, `sha256:<hex>` over a
versioned deterministic serialization of the catalog entry, the content of
`runner.configRef` (the bytes, not only the path), and the resolved targets. The
version stamp is hashed with them, so a later change to what a definition
contains cannot produce the old digest for new content. It
is stable across runs and processes, and it changes whenever any of those
change — an edited threshold, operation or target included. `--no-cluster`
reports it with each skipped scenario.

### Prerequisites

`snapshot` is declarable but satisfied by no release: capture at scale is
blocked on [#3253](https://github.com/NVIDIA/aicr/issues/3253), so a scenario
declaring it is rejected rather than run without the snapshot it asked for.
Scale scenarios are snapshot-free.

### Size

A scenario's effective definition, and the selected scenarios in total, must
fit the 1 MiB ConfigMap a run transports them in. An oversized `--data` entry
or referenced runner config is rejected before any Job exists.

## Image Tag Resolution

Applied by `catalog.Load` (`pkg/validator/catalog/catalog.go`) in order:

1. `:latest` is replaced with the CLI version (e.g., `:v0.9.5`) for release builds — locks validators to the CLI version. Dev builds with a known commit get `:sha-<commit>` instead (matching the `on-push.yaml` image tags).
2. Explicit version tags (e.g., `:v1.2.3`) are never modified — use these to pin a validator independently.
3. `AICR_VALIDATOR_IMAGE_REGISTRY` overrides the registry prefix (e.g., `localhost:5001` replaces `ghcr.io/nvidia`).

## Validators

### Deployment Phase

| Name | Description | Timeout |
|------|-------------|---------|
| `operator-health` | Verify GPU operator pods are running and healthy | 2m |
| `expected-resources` | Verify expected Kubernetes resources exist and are healthy (runs ExpectedResources + Chainsaw assert paths side-by-side) | 8m |
| `secondary-network-attachment` | Attach every secondary network the recipe ships (each `NetworkAttachmentDefinition`, including those rendered from a `SriovNetwork` or `SriovIBNetwork`) to a short-lived probe pod, and verify from Multus `network-status` that the interface exists in the pod, each address is configured on it, inside the network's declared range and outside the pod network, and an SR-IOV VF carries a PCI address. A network is skipped when every unit of its resource is requested (busy) or every node advertising it is cordoned or excluded by the run's tolerations (unschedulable); with nothing passed or failed, the check skips with `nodes-busy` when any network was busy and `no-schedulable-gpu-nodes` when all were unschedulable, and with `component-not-in-recipe` when the recipe ships no network | 1m45s |
| `gpu-operator-version` | Validate GPU Operator version against recipe constraints | 2m |
| `check-nvidia-smi` | Verify nvidia-smi works on every schedulable GPU node that is not busy (busy and cordoned nodes are reported as skipped, per node) | 10m |
| `gke-gpu-nic-networks` | Verify the GKE cluster has the GPU NIC networks GPUDirect TCPXO requires, and that each is Ready with an intact GKENetworkParamSet binding (skipped unless the recipe declares `gke-nccl-tcpxo`) | 2m |
| `gke-gpu-nic-topology` | Verify each a3 GPU node maps all 8 GPU NIC PCI slots to eth1..eth8 with no gVNIC displacement (skipped unless the recipe declares `gke-nccl-tcpxo`) | 2m |
| `snapshot-requirements` | Verify the cluster meets Snapshot's prerequisites: kernel, runtime, GPU Operator, driver, MIG, checkpoint store, privileged namespace (skipped unless the recipe declares `snapshot`) | 1m |

### Performance Phase

| Name | Description | Timeout |
|------|-------------|---------|
| `nccl-all-reduce-bw` | Verify NCCL All Reduce Bus Bandwidth meets threshold (TrainJob path) | 30m |
| `nccl-all-reduce-bw-net` | Verify NCCL All Reduce Bus Bandwidth on the NET transport (EFA on EKS) | 30m |
| `nccl-all-reduce-bw-nvls` | Verify NCCL All Reduce Bus Bandwidth on the NVLS transport (MNNVL across an NVL72 IMEX domain) | 30m |
| `inference-perf` | Verify inference throughput and TTFT p99 meet thresholds using AIPerf | 65m |
| `nccl-cre-all-reduce-bw` | NCCL bus bandwidth via a CRE `Certification` (declared by `gb300-eks-ubuntu-training-kubeflow`, `h100-eks-ubuntu-training-kubeflow` and `h100-aks-ubuntu-training-kubeflow`, opt-in elsewhere). Qualified on EKS H100 — live UAT 2026-12-02 on CRE v0.12.0, 2× p5.48xlarge on a NodeWright-tuned cluster: 490.00 GB/s vs `>= 300` (passes at 90%, like `nccl-all-reduce-bw`; 489.70 GB/s on v0.8.2 on 2026-10-23); and on EKS GB300 — 2026-11-18 on CRE v0.12.0 with `spec.fabric: efa`, 2× p6e-gb300.36xlarge: 840.83 GB/s vs `>= 700`, where it supersedes `nccl-all-reduce-bw-nvls`; and on GKE H100 — 2026-11-19 on CRE v0.12.0, 2× a3-megagpu-8g, three runs of 337.06, 338.02 and 338.09 GB/s against 336.98 GB/s from the TrainJob check on the same nodes, and 337.90 GB/s through the check itself on a fresh cluster on 2026-11-20, opt-in there with a `>= 300` floor; and on AKS H100 — 2026-12-02 on CRE v0.12.0, 2× Standard_ND96isr_H100_v5 with `tuningEnabled: false`, 461.86 GB/s and, from a fresh install of the shipped recipe on 2026-12-04, 457.68 GB/s over `IBext_v11` (the entry sets `spec.nicResourceName: rdma/hca_shared_devices_a`). | 50m |
| `nccl-cre-all-reduce-bw-net` | The same run with NVLS and MNNVL disabled through `spec.env`, so the peak is the EFA/NET path; supersedes `nccl-all-reduce-bw-net` where declared (`gb300-eks-ubuntu-training-kubeflow`). Qualified on EKS GB300 only: about 31 GB/s on CRE v0.12.0 (2026-11-18, 2× p6e-gb300.36xlarge) with NCCL's default algorithm, and about 46 GB/s with `NCCL_ALGO=Tree` in the #3911 diagnostic run and 46.90 GB/s through this check on 2026-12-01 (2× p6e-gb300r.36xlarge), which the entry sets until NVIDIA/nccl#2630 is fixed, against a recipe floor of `>= 40`. | 50m |
| `cre-training-goodput` | Training goodput via a CRE `Certification` (declared by `h100-eks-ubuntu-training-kubeflow` and `h100-aks-ubuntu-training-kubeflow` with `>= 0.4`, opt-in elsewhere). Qualified on EKS H100 — live UAT 2026-12-02 on CRE v0.12.0 and a NodeWright-tuned cluster, 2× p5.48xlarge: goodput 0.5761 and 0.5807, 458.90 and 468.90 TFLOPS per GPU (0.5723 and 462.05 TFLOPS per GPU on v0.8.2 on 2026-10-23). Also qualified on EKS GB300 (CRE v0.12.0, 2026-12-01, 2× p6e-gb300r.36xlarge: goodput 0.3736 and 0.3733, 792.05 and 777.60 TFLOPS per GPU) and GKE H100 (CRE v0.12.0, 2026-12-01, 2× a3-megagpu-8g: goodput 0.7111 and 0.7029, 411.45 and 410.15 TFLOPS per GPU) and AKS H100 (CRE v0.12.0, 2026-12-02, 2× Standard_ND96isr_H100_v5: goodput 0.6272, 427.20 TFLOPS per GPU, and 0.6106, 435.40 TFLOPS per GPU from a fresh install of the shipped recipe on 2026-12-04). | 50m |

The TrainJob-path NCCL checks (`nccl-all-reduce-bw`, `-net`, `-nvls`) derive
applicability from the recipe's `criteria` by default;
a recipe outside the embedded service + accelerator matrix (e.g. registered
via `--data`) opts in with the `nccl-benchmark-profile` performance constraint
(borrow an embedded template — see
[Opting external recipes into a benchmark profile](../../docs/user/validation.md#opting-external-recipes-into-a-benchmark-profile))
or, when its fabric matches no embedded template, with the
`nccl-benchmark-runtime-ref` constraint (ship a Kubeflow `TrainingRuntime` as a
`--data` file and reference it — see
[Supplying a benchmark runtime for a private service](../../docs/user/validation.md#supplying-a-benchmark-runtime-for-a-private-service)).
Neither constraint applies to `nccl-cre-all-reduce-bw`,
`nccl-cre-all-reduce-bw-net` or `cre-training-goodput`, which build a CRE `Certification` instead of a
`TrainJob` and are gated only by `creQualifiedEntries`.

### Conformance Phase

| Name | Description | Timeout |
|------|-------------|---------|
| `dra-support` | Verify Dynamic Resource Allocation support | 5m |
| `gang-scheduling` | Verify gang scheduling with KAI scheduler using CPU-only workers | 10m |
| `accelerator-metrics` | Verify accelerator metrics from DCGM exporter | 5m |
| `ai-service-metrics` | Verify AI service metrics via Prometheus | 10m |
| `inference-gateway` | Verify the recipe's inference gateway (Gateway API + Inference Extension) is operational, then drive header-routed and weighted traffic through it from a probe pod | 15m |
| `pod-autoscaling` | Verify HPA-driven pod autoscaling of accelerator-requesting pods on a per-pod custom metric served by prometheus-adapter (needs two allocatable accelerators) | 15m |
| `cluster-autoscaling` | Verify cluster autoscaling with Karpenter | 10m |
| `robust-controller` | Verify AI operator controller, webhooks and CR reconciliation (Kubeflow Trainer reconciles a TrainJob to Complete; Dynamo records observations) | 8m |
| `secure-accelerator-access` | Verify secure GPU access via DRA or device plugin (no host device mounts); skips on Slinky Slurm recipes, where on GPU-backed leaves slinky-slurm-gpu-access verifies the Slurm path | 10m |
| `driver-runtime-management` | Verify the accelerator driver and container runtime configuration from a vanilla-image (`ubuntu:22.04`) pod granted one GPU: injected `nvidia-smi`, a functional driver, and a reported version matching the one the platform advertises (DRA `driverVersion` attribute, else the GFD `nvidia.com/cuda.driver-version.full` label; none advertised is a recorded warning); skips on Slinky Slurm recipes | 10m |
| `slinky-slurm-health` | Verify Slinky Slurm controller, node inventory, job submission, GPU execution, and enabled accounting health | 8m |
| `slinky-slurm-imex-channel` | Verify fixed IMEX resources and distinct channels for concurrent Slinky Slurm jobs | 5m |
| `slinky-slurm-gpu-access` | Verify a Slinky Slurm job allocated one GPU can use exactly that GPU, and a job with no GPU allocation on the same node cannot open any GPU device | 5m |
| `workload-sandboxing` | Verify a sandboxed `RuntimeClass` (gVisor, Kata; or the one `AICR_SANDBOX_RUNTIME_CLASS` names) isolates a CPU-only `ubuntu:22.04` probe pod from the host: no host daemon in `/proc`, no readable `/dev/mem` or `/dev/kmem`, no `/etc/kubernetes`, `/var/lib/kubelet` or `/var/log/pods`, no host bridge interface, and a kernel identity distinct from an unsandboxed control pod on the same node; fails with `unmet prerequisite: no sandboxed RuntimeClass` when none exists (never skips) | 10m |
| `gpu-operator-health` | Verify GPU operator health (conformance diagnostic) | 2m |
| `platform-health` | Verify platform component health (conformance diagnostic) | 5m |
| `dynamo-snapshot-restore` | Verify Snapshot through Dynamo: a `DynamoGraphDeployment` with checkpointing has its vLLM worker captured, the worker restores from the checkpoint, and the frontend answers a chat completion (skipped unless the recipe declares `snapshot` and `dynamo-platform`) | 35m |

 `slinky-slurm-health` expects a GPU-requesting NodeSet and fails
if none is present; for `kind` or CPU-only recipes it runs CPU-only checks and
skips the GPU container check.

When accounting is enabled, `slinky-slurm-health` also submits a bounded batch
job and polls `sacct` until the completed `0:0` allocation record appears.
Recipes with disabled or legacy unspecified accounting retain the original
health commands without this probe.

On GPU-backed NodeSets, `slinky-slurm-health` launches
`docker.io/library/alpine:3.23.3` through Pyxis. The check rewrites only the
registry prefix when `AICR_VALIDATOR_IMAGE_REGISTRY` is set, preserving the
explicit Alpine tag. This is the same Alpine tag the slinky-slurm chart's
initconf/logfile sidecars pin, so it is already covered by `aicr mirror list`
via chart rendering. Mirroring alone does not redirect the dynamic `srun` pull,
though — set `AICR_VALIDATOR_IMAGE_REGISTRY` so the runtime pull resolves from
your mirror in air-gapped validation.

`slinky-slurm-gpu-access` runs two bounded `srun` jobs from the login pod: one
with `--gpus=1`, which must list exactly one GPU through `nvidia-smi` and open
exactly one `/dev/nvidiaN`, and one with no GPU request pinned to the same Slurm
node, which must open none. Slurm's cgroup device controller leaves every GPU
node listed and refuses the open with EPERM, so the check classifies the errno of
a read-only open; any other errno fails as inconclusive. It runs no container
image, so it needs no mirror entry. It needs `perl` in the slurmd image (the
pinned `slurmd-pyxis` image ships it) and fails with
`PROBE_ERROR=perl not found`, never passes, on an image without it. It skips on
`kind` recipes, which run without `task/cgroup`.

## Extending the Catalog

Use the `--data` flag to add custom validators or override embedded ones. See the [Validator Extension Guide](../../docs/integrator/validator-extension.md).
