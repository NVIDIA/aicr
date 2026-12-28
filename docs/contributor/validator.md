# Validator Development Guide

AICR has **four** distinct validation surfaces. Picking the wrong one
is the single most common source of wasted PRs. Read the table first,
then jump to the matching section. The rest of this page is the
contributor view for all four. For where validation fits among the other
parts of an integration, see
[Authoring an integration](../integrator/recipe-development.md#authoring-an-integration).

| Surface | When it runs | Where it lives | Mechanism |
|---------|-------------|----------------|-----------|
| [**Constraint**](#constraints-declarative) (declarative) | `aicr validate` against a snapshot | Recipe overlay top-level `constraints:` or a `validation:` phase block | `pkg/constraints` evaluator (in-process) |
| [**Container-per-validator check**](#container-per-validator-checks) | `aicr validate` against a live cluster | `validators/<phase>/` + `recipes/validators/catalog.yaml` | One K8s Job per check |
| [**Component validation**](#component-validations-bundle-time) (bundle-time) | `aicr bundle` | `pkg/bundler/validations/checks.go` + `registry.yaml` `validations:` | In-process Go `ValidationFunc` |
| [**Chainsaw health check**](#chainsaw-health-checks) | Two surfaces with distinct runtimes: `make check-health` post-deploy locally (shells out to the `chainsaw` CLI installed on the developer's machine), AND `aicr validate --phase deployment` in-cluster (executes the Test format in-process via `pkg/chainsaw/inprocess.go` — no external binary in the deployment validator image) | `recipes/checks/<name>/health-check.yaml` | Chainsaw YAML (Test format on both surfaces; raw K8s YAML asserts use the chainsaw Go library inside `assertRawResources`) |

Rule of thumb: declarative constraint against a snapshot value → surface 1.
Active probe of a live cluster → surface 2 or 4. Pre-deployment sanity
gate on the resolved recipe → surface 3.

## Constraints (declarative)

A **constraint** is a declarative expression — `K8s.server.version >=
1.32.4` — declared in a recipe overlay's top-level `constraints:` or a
`validation:` phase block and
evaluated by `pkg/constraints` against a measurement from a snapshot.
No code change is needed to add a constraint to an existing recipe;
only to add a new **operator**.

**Where they live in YAML:**

```yaml
# recipes/overlays/<name>.yaml
spec:
  constraints:
    - name: K8s.server.version
      value: ">= 1.33"
    - name: OS.release.ID
      value: "ubuntu"
  validation:
    deployment:
      checks: [operator-health, expected-resources]
    performance:
      checks: [nccl-all-reduce-bw]
      constraints:
        - name: nccl-all-reduce-bw
          value: ">= 450"            # GB/s
```

**Declared checks are resolved fail-closed.** Before the cluster is
prepared or any Job runs, `Validator.preflightDeclaredChecks`
(`pkg/validator/validator.go`) rejects the run with `ErrCodeInvalidRequest`
if any declared check name does not resolve to exactly one catalog validator
in its declared phase — a name matching nothing (typo or a check missing from
the loaded, possibly `--data`, catalog), a name that exists only under a
different phase (`nccl-all-reduce-bw` declared under `deployment`), or a name
declared more than once in one phase's `checks` list. All offenders across
every requested phase are aggregated into a single error. This closes the
fail-open path where an all-unmatched phase silently filtered to zero tests →
`skipped` → nonblocking, letting `aicr validate --fail-on-error` exit `0` on a
recipe whose required gate the catalog cannot supply
([#2121](https://github.com/NVIDIA/aicr/issues/2121)). The gate runs in
`--no-cluster` mode too, so typos are caught in offline recipe validation.
There is no opt-out: a declared name that resolves nowhere is always an
authoring error. A check that is *legitimately* not applicable at runtime
reports its own `skip` sentinel from inside the container — it is still
declared and still resolves to a catalog entry.

**A caller may withhold a declared check, and is held to the same discipline.**
`Validator.SkipChecks` (`pkg/validator/skip_checks.go`, reached from
`--skip-check` / `spec.validate.execution.skipChecks`) narrows a run to the
checks the CALLER can satisfy, which is a property of the run rather than of
the recipe: a lane deploying a subset of the recipe, or running against
simulated devices. `selectEntries` withholds each named check from its phase
and records it on the phase's CTRF builder as `skipped`, so a withheld check is
reported rather than dropped and the recipe-evidence bundle still accounts for
it. It records the reason twice on purpose: as prose in `message`, and as the
`SkipCheckReasonCode` (`named-in-skip-checks`) under the allowlisted
`extra.skipReason` key. Only the second survives the default bundle, whose
minimal redaction policy blanks every `message`. A bundle carrying WHICH check
was withheld but not WHY would be the same "reads as complete" defect the flag's
guards exist to prevent. The CNCF evidence renderer reads the same code:
`pkg/evidence/cncf/aggregate.go` (`AggregateReport`) computes every
requirement's status fail-closed from the checks expected to evidence it,
and a skipped check leaves its requirement `NOT TESTED` with the reason code
in the index (`TestRenderSkippedReasonReachesIndex`); a skipped check gets no
page section (`TestRenderSkippedExcluded`). A requirement passes only when
every check on one of its proof paths is present and `passed`
(`alternativeProofs` lists the requirements with more than one path), a failed
check fails it, `other`, `pending` or absent checks leave it not tested, and a
check that `passed` with the `observationOnly` marker leaves it observed,
which does not establish a MUST (`StatusObserved`) unless
`spec.validate.evidence.cncf.documented` attests it. A check the aggregation
knows to be observation-only (`v1.IsObservationOnlyCheck`, today
`cluster-autoscaling`) is observed too when its `passed` result carries no
marker, whatever its `resultSchema` stamp says. No stamp means the image
predates the marker or the kubelet rotated the log past the stamp. A known
version means the marker line was dropped, and an unknown version means this
reader cannot interpret its markers. None of them is a demonstration, and
`CheckResult.Reason` records which. `Aggregate.Passed` is scoped by level. It
requires every applicable MUST to be established (passed, or observed and
documented) and excludes SHOULDs. `NOT APPLICABLE` comes only from
`spec.validate.evidence.cncf.notApplicable` and only for the conditional
MUSTs in `conditionalMusts` (`ValidateNotApplicable`). The requirement set it
aggregates is the upstream checklist for the selected version
(`pkg/evidence/cncf/checklist.go`, embedded verbatim under `schemas/` and
digest-pinned); `requirements.go` maps each conformance check to the
requirement it evidences, and `TestEveryMustHasExpectedChecks` fails when a
supported version carries a MUST no check covers. `validateFlagCombinations`
still refuses `--skip-check` together with `--evidence-dir`, because a run
that withholds a declared check is narrower than the recipe by construction
(ADR-007 amendment, decision 4), and `Client.RenderCNCFEvidence` refuses a
report carrying a `SkipCheckReasonCode` skip for the same reason. `preflightSkipChecks` runs beside `preflightDeclaredChecks`, on the
same fail-closed terms and at the same point: a name matching no catalog
validator is rejected, and so is a list that would remove every declared check
from a requested phase (that phase would report `passed` while running nothing,
since the skipped entries keep `Summary.Tests` above zero). A known name that no
requested phase declares is inert rather than wrong, and warns.

It is a skip list and not an allow list on purpose. The two differ only on a
check nobody has considered yet: under a skip list a newly declared check runs,
and a caller that cannot satisfy it goes red until someone decides; under an
allow list it would be excluded in silence.

Top-level `constraints` — and any declared under
`validation.readiness.constraints` — are evaluated as a **pre-flight
gate** before phase checks run; other phases' `constraints` are
evaluated against each container check's reported metrics. Readiness
placement matters for gates that must not participate in
generation-time overlay filtering. (No shipped overlay currently
declares one: the GKE device-plugin ownership check, issue #1755,
briefly lived here before moving into the GKE `gpuStack` profile's
per-value constraints, which are verified at snapshot-based generation
(criteria-only generation has no snapshot evaluator and defers entirely
to the pre-flight) AND re-evaluated by the same readiness pre-flight.)

**Supported operators** (`pkg/constraints/expr/expr.go`, re-exported
from `pkg/constraints`):

| Operator | Use | Notes |
|----------|-----|-------|
| `>=`, `<=`, `>`, `<` | Version / numeric comparison | Always treated as a version comparison; parsed via `pkg/version` |
| `==`, `!=` | Explicit equality / inequality | Version compare if the expected value looks like a version and both sides parse; otherwise string compare |
| *(none)* | `OperatorExact` | Case-sensitive string equality — `value: "ubuntu"` |

The parser is operator-prefix-longest-first so `>=` wins over `>`.
Anything matching the version heuristic (starts with digit, contains a
dot, optional `v` prefix) is parsed via `pkg/version`. Anything else
falls back to string comparison.

**Evaluation flow:** `ParseConstraintExpression(expr)` →
`ParsedConstraint{Operator, Value, IsVersionComparison}` →
`pc.Evaluate(actual)` returns `(bool, error)`. The evaluator returns
an error (not `false`) when a value claimed to be a version fails to
parse — callers in `pkg/validator/validator.go::checkReadiness` treat
parse errors as `ErrCodeInvalidRequest`, fail-closed.

**One name bypasses the scalar flow entirely:** the node-set form
`NodeTopology.gpu-nodes.label` ([#1755](https://github.com/NVIDIA/aicr/issues/1755))
is dispatched by exact name in `constraints.Evaluate` *before*
`ParseConstraintPath`, takes a Kubernetes label selector as its value
(parsed by `labels.Parse`), and requires every node in the GPU-node set
synthesized from `NodeTopology.label` readings to match it, instead of
comparing a single reading. The label that defines the GPU-node universe is
**service-specific** — GKE's `cloud.google.com/gke-accelerator` today
([#2359](https://github.com/NVIDIA/aicr/issues/2359)) — resolved from
the snapshot's `k8s.node.provider` via `fingerprint.FromMeasurements`.
Adding a new service means adding one entry to
`gpuNodeUniverseLabels` in `pkg/constraints/gpu_nodes.go` and covering
it in `gpu_nodes_test.go`; the label MUST be present on GPU nodes from
pool creation, before the GPU Operator or NFD run, so recipe generation
can evaluate the form.

The readiness pre-flight calls `constraints.EvaluateReadiness`. On a
service with no entry, or none resolvable (bare metal, `--data`
services), it identifies GPU nodes by `nvidia.com/gpu.present=true`,
where generation fails closed. See `pkg/constraints/gpu_nodes.go` for
the fail-closed rules (truncation, empty universe, malformed or
ambiguous encodings, and an unknown or unmapped service at generation).

**Adding a new operator:**

1. Add an `Operator` constant in `pkg/constraints/expr/expr.go`.
2. Insert it in the operator slice in `ParseConstraintExpression` —
   **longest prefix first** (e.g. `~=` before `~`).
3. Add a `case` arm in `(*ParsedConstraint).Evaluate`. Return an
   `errors.WrapWithContext(ErrCodeInvalidRequest, ...)` for malformed
   inputs; never fall back to string compare silently.
4. Extend the `TestParseConstraintExpression` / `TestParsedConstraint_Evaluate` table
   in `pkg/constraints/expr/expr_test.go`. Both happy path and parse-error path.
5. If the operator implies a numeric range or tolerance, the
   *interpretation* lives in the validator phase (e.g.
   `validators/performance` evaluates NCCL bandwidth with a 10%
   tolerance baked into the check, not the operator).

## Container-per-validator checks

A **check** is a Go function that runs inside a Kubernetes Job spawned
by `aicr validate` against a live cluster. One Job per check, isolated
per run. Per-phase containers are built from
`validators/<phase>/main.go`; the catalog in
`recipes/validators/catalog.yaml` is the authoritative list.

**Three phases**, evaluated in this fixed order
(`pkg/validator/phases.go`): **deployment → conformance → performance**.

| Phase | Purpose | Example |
|-------|---------|---------|
| `deployment` | Components installed and healthy | GPU operator pods running |
| `conformance` | Workload-specific requirements | DRA, gang scheduling, autoscaling |
| `performance` | Cluster meets perf thresholds | NCCL bandwidth, AIPerf TTFT p99 |

A fourth phase, `scale`, is explicit-only (ADR-033): `validator.PhaseOrder`
and the default run never include it, `--phase scale` must be the only phase,
and a recipe opts in with `validation.scale.checks`. A scale check resolves to
a `scale:` entry in the catalog, not to a `validators:` entry, and names its
own runner image (`v1.ScaleRunner`); it runs as one validator Job per
scenario, serially, through the same deploy, wait, capture and cleanup
lifecycle every other phase uses. `Validator.PreflightScale` resolves the
contract (opt-in, entry match, entry rules, enabled component references, a
check name a Job can carry, a recorded environment on a live run, a runner
node selector Kubernetes would accept, the absence of the validator node
selector, and `v1.ScaleCheckEnvelope` strictly below
`ValidationOperationTimeout` and `ValidationSweepMinAge`) without evaluating readiness, catalog-derived inputs
or any cluster call. A contract failure returns `ErrCodeInvalidRequest`, not
`ErrCodeUnavailable`: the verdict does not depend on the cluster, so a caller
that retries an unavailable cluster must not retry it. `--no-cluster` reports
the selected scenarios as skipped.

A live run needs `validator.WithScaleEnvironment`, which records verbatim
what the run ran against (ADR-033 does not infer it). The CLI sets it from
`aicr validate --environment` (or `spec.validate.scale.environment`), and the
SDK from `aicr.WithValidationScaleEnvironment` on `Client.ValidateScale`, the
snapshot-free entry point a scale run should go through; without one the preflight
still fails. The Jobs mount no snapshot: a scale scenario declaring a
`snapshot` prerequisite is rejected, so `prepareCluster` writes only the
validation ConfigMap. Each Job carries its scenario in the validation input,
and the runner re-derives the definition digest from what it was sent and
fails closed on a mismatch, so the scenario a pod executes is the one the
report's digest covers. Load the scenario created is reclaimed after that
scenario, before the next one starts, unless cleanup is disabled; the outcome
is recorded on each scale record as a cleanup state
(`clean`, `residue`, `pending` or `unreadable`) and never changes a verdict.

Each disruptive action the pod issues is recorded with what the run observed
of its effect. Before it patches a workload the pod lists that workload's
pods by the controller's own selector, then watches from that list's
resourceVersion, so the baseline is a set the apiserver reported at one
instant and nothing created afterwards is confused with it. When the
scenario's `observationWindow` closes, the action's `replacement` records how
many pods with unseen UIDs appeared that a controller owns, a bounded sample
of those UIDs (`defaults.ScaleMaxReplacementPodUIDs`), when the first
arrived, whether the watch kept continuity, and a `detail` naming what broke
it. An ownerless pod is not counted, because the disrupted controller did
not put it there; neither is a pod seen only going away, which is the
disruption rather than the recovery. The count is
bounded by the window as well as by continuity: a controller still rolling
when the window closes is recorded at the number seen by then. The record is absent,
not zero, for an action whose pods could not be watched at all — the
apiserver refused the patch, it refused the read, or the controller declares
no pod selector, an empty one matching the whole namespace being refused
rather than widened. A patch that failed *without* an answer from the
apiserver — a deadline, a dropped connection, a 5xx — keeps its observation
and marks it incomplete instead, because this process cannot say the change
did not land, and the observation is the only thing that could. A record whose `complete`
is false lost watch history, or had its window cut short by an interrupted
run, so its count is a lower bound. The replacement record is informational:
no pass condition reads it, and `evaluateConditions` sees only the
observers' readings, so a `complete` of false here does not by itself fail
the scenario.

Performance runs **last** on purpose: its inference-perf benchmark saturates
every GPU on the node and tears the DynamoGraphDeployment (and, in DRA
wiring mode, its DRA ResourceClaims) down asynchronously. Running it before
conformance starved conformance's GPU-needing checks (historically
`dra-support`, whose 1-GPU test pod failed to schedule with "cannot allocate
all claims" on single-node clusters; since #1620 that behavioral subtest runs
only where full-GPU DRA is usable — the GPU allocation checks are
capability-driven via the shared `validators/internal/allocmode` probe, with
inference-perf's worker wiring mode-dispatched per chosen node — but the
saturation-ordering rationale stands for every GPU-needing check).

On MNNVL clusters `dra-support` also runs a behavioral IMEX channel subtest
(#1649). The gate is the intersection of Ready, schedulable nodes carrying the
`nvidia.com/gpu.clique` label and nodes with a usable
`compute-domain.nvidia.com` ResourceSlice: no clique-labeled node means the
subtest is not applicable (non-MNNVL nodes such as H100 still publish
compute-domain slices, so slice presence alone cannot gate it); clique-labeled
nodes with no usable compute-domain slice fail the check. The driver serves one
ComputeDomain channel claim per node, so candidate nodes whose channel is
already held by an allocated claim (a standing ComputeDomain such as Slinky
Slurm's, or a running MNNVL workload) are excluded from the probe. When every
candidate is occupied the check does not record not applicable (that would
certify DRA without behavioral evidence on a ComputeDomain-only cluster);
it instead verifies allocation and preparation from the holding claims: a
claim that is allocated, reserved by a pod, and whose pod is Running on that
node proves the driver allocated the channel and the kubelet prepared it. If
no holder verifies, the check fails as inconclusive. When applicable the
check creates a per-run ComputeDomain (`numNodes: 0`, `Single` allocation),
waits for the driver-generated ResourceClaimTemplate, and runs a busybox probe
pinned to the candidate nodes that consumes one channel from it. The verdict is
the pod reaching Succeeded with exactly one channel device visible under
`/dev/nvidia-caps-imex-channels`; the generated ResourceClaim's post-terminal
state is recorded as best-effort evidence only, because the resource-claim
controller releases and garbage-collects a completed pod's template-generated
claim. It shares the per-run namespace, ownership token, and UID-guarded
cleanup of the other GPU allocation probes.

The GPU allocation checks follow an **Inspect / Verify / Select** separation
(#1327): `allocmode.Detect` is the INSPECT step — it probes cluster facts
(usable full-GPU DRA, usable device plugin, per-node device counts) without
policy judgment; `allocmode.Verify` is the VERIFY step — it compares the
recipe-configured `ValidationInput.GPUAllocationPolicy` (resolved from
hydrated recipe values by `pkg/validator/v1.ResolveGPUAllocationPolicy`)
against those facts and fails closed with `ErrCodeInvalidRequest` on
mismatch; SELECT — the capability-preference dispatch inside each check —
applies only when the policy is `unspecified` (standalone runs without recipe
context). A configured policy forces the mechanism at
secure-accelerator-access, dra-support's behavioral subtest, and
inference-perf's worker wiring and node discovery.

`secure-accelerator-access` also routes on the resolved recipe before any
probe: when `slinky-slurm` resolves, it skips with the reason recorded. The
Slinky NodeSet reserves every GPU on a node for its `slurmd` pod and Slurm
GRES/cgroups isolate access, so the check's Kubernetes per-pod probe could
either never schedule or attest the wrong access path (#2724).

`slinky-slurm-gpu-access` verifies that path instead (#2756). From the login pod
it runs an `srun --gpus=1` job, which must list exactly one GPU and open exactly
one GPU minor device, then a job with no GPU request pinned with `--nodelist` to
the same Slurm node, which must open none. The probe shell only reports facts
(`KEY=value` lines: node, `nvidia-smi` UUIDs, the errno of a read-only open of
each `/dev/nvidiaN`); `parseSlurmGPUProbe` and the two evaluate functions decide.
It never lists `/dev/nvidia*` to infer isolation: the cgroup device controller
leaves the nodes visible and refuses `open()` with EPERM.

After its CNCF subtests pass, `secure-accelerator-access` records one AICR
hardening extra (#3428): an unprivileged pod on the NVIDIA RuntimeClass the GPU
Operator installed, with `NVIDIA_VISIBLE_DEVICES=all` and no allocation, pinned
to the GPU node the test pod ran on, honoring the context tolerations.
`resolveNVIDIARuntimeClass` takes the class only from the ClusterPolicy
(`spec.operator.runtimeClass`, or the GPU Operator default `nvidia` when the
field is unset) and only when that RuntimeClass exists; AICR's default AKS
profile names `nvidia-container-runtime`. A class present by name alone is not
probed, because nothing ties it to the NVIDIA toolkit and a same-named class
with another handler would read as hardened. With the toolkit hardening AICR
ships (`ACCEPT_NVIDIA_VISIBLE_DEVICES_ENVVAR_WHEN_UNPRIVILEGED=false`) it sees
no GPU device (`HARDENED`, worded as consistent with that hardening since the
toolkit configuration is not read); without it the envvar exposes every GPU on
the node (`EXPOSED`). The upstream `TestSecureAcceleratorAccess` has no such
probe, so every artifact carries the label "AICR hardening extra (not a CNCF
item)", an `EXPOSED` outcome is warned about but never fails the check, and a
cluster where the class cannot be established from the ClusterPolicy records
`NOT RUN` ("not probed").
Privileged pods are out of scope: they see every GPU by design.

`driver-runtime-management` (#3615, CNCF `driver_runtime_management`: SHOULD at
every carried checklist, MUST at v1.38 per KAR-0001) mirrors the upstream
`TestAcceleratorDriverRuntimeManagement`. It resolves the GPU the same way
`secure-accelerator-access` does (policy verify, then DRA ResourceClaim or
`nvidia.com/gpu: 1` with required node affinity to the device-plugin nodes,
context tolerations) and runs one probe container from a vanilla image,
`docker.io/library/ubuntu:22.04` by default. The image ships no driver or
tools, so an executable `nvidia-smi` inside it can only come from the container
runtime configuration (CDI spec or runtime hook); the probe script prints
`RESULT:` lines for the device count, that injection, a functional NVML query
and the version it returned, and exits 0 so the pod reaches a terminal phase
and the logs are complete. `parseDriverRuntimeProbeLogs` and
`verifyDriverRuntime` decide: exactly one device, tools injected, driver
functional with a numeric version, and that version compatible with the one the
platform advertises for the node the pod landed on. The advertisement is read
by `inspectAdvertisedDriverVersion`: the `gpu.nvidia.com` ResourceSlice
`driverVersion` device attribute (version or string value, v1beta1 `basic`
wrapper unwrapped) whenever the cluster serves the DRA API, else the GFD label
`nvidia.com/cuda.driver-version.full`, else the legacy
`nvidia.com/cuda.driver.major`/`minor`/`rev` triple; none is a recorded warning,
never a failure, so a platform whose GPU stack publishes no GFD label and no
DRA attribute is judged by the probe alone. `versionsCompatible` is the upstream rule: numeric segments
compared as integers over the shared prefix, so `580.65.6` and `580.65` both
match `580.65.06`. Every probe verdict failure is `ErrCodeInternal`; an
incomplete probe output is a failure, not a pass on what was seen. A cluster
with no usable GPU allocation mechanism fails with `ErrCodeUnavailable`, a
check deadline too short for cleanup fails with `ErrCodeTimeout`, and a
cleanup or apiserver read failure carries its own classified code. The probe image is
configurable for mirrors through `AICR_DRIVER_RUNTIME_IMAGE` (forwarded from
the orchestrator's shell to this check only), which replaces the full
reference; `AICR_VALIDATOR_IMAGE_REGISTRY` deliberately does not rewrite it,
as it does not rewrite the busybox probe or the NCCL workload image, because
dev lanes point that variable at a namespace holding only validator images. The check skips with
`slurm-managed-gpus` on Slinky Slurm recipes.

`robust-controller` prefers the Kubeflow Trainer path when the recipe ships
`kubeflow-trainer`, because that path reconciles a custom resource to a
terminal condition: after the deployment, webhook, CRD `Established=True` and
webhook-rejection steps it creates a valid TrainJob on the default
`torch-distributed` `ClusterTrainingRuntime` in a per-run namespace (one node,
no accelerator, `defaults.ProbeImage` with a command that exits 0) and
requires `Complete=True`, failing on `Failed=True`, on the bound, or on a
missing runtime. The `TrainJobReconcileTimeout` of 3 min covers the whole
chain, not only the controller: the JobSet, Job and pod it derives, the pod's
scheduling and the probe-image pull, so a scheduling delay or an unavailable
registry can consume the bound after the controller has already created the
pod. The bound verdict therefore folds in the recorded pod state (phase,
node, `podStuckReason` or waiting status) so the cause is diagnosable from
the CTRF message. The TrainJob's pod is created by the operator from the
runtime, whose scheduling vocabulary the bundler bakes in, so the context
tolerations do not apply to it. The Dynamo path records the existing
`DynamoGraphDeployment` conditions as an observation and creates no CR.

`inference-gateway` reads the recipe's Gateway once (profile from
`pkg/validator/v1.ResolveInputInferenceGatewayProfile`) and hands it to the
data-plane, exposure and traffic steps. The traffic phase
(`validators/conformance/inference_gateway_traffic.go`) mirrors the upstream
`TestGatewayAPIInference` with one difference: the HTTPRoute attaches to the
recipe's Gateway across namespaces instead of a Gateway the test creates, so
the data plane under test is the one AICR deployed. Before creating anything
it resolves the endpoint the probe posts to from the Gateway's first
hostname-free HTTP listener (a hostname-bound or missing HTTP listener fails
with `ErrCodeInvalidRequest`, as the performance validator does; the per-run
`.conformance.invalid` hostname never intersects a listener hostname, so a
hostname-bound listener would never accept the route), and the HTTPRoute's
parentRef names that listener as its `sectionName`, so the `Accepted` wait
judges the listener the probe's requests arrive on and an acceptance through
another listener on the Gateway does not count: the proxy
Service's in-cluster name for a `service-endpoints` data plane, the first
`IPAddress` or `Hostname` status address for `gateway-address`. With a
declared `gateway-address` profile the probe connects to that status address
from inside the cluster, so the address's `loadBalancerSourceRanges` and the
load balancer's hairpin behavior apply to it; no shipped recipe declares that
profile (agentgateway is `service-endpoints`).

For a `service-endpoints` data plane the probe pod is scheduled onto a node
running one of the proxy Service's pods: a required pod affinity on the Service
selector in the Gateway's namespace, with `kubernetes.io/hostname` topology,
plus the tolerations of the youngest live proxy pod, added to the context
tolerations (a tolerate-all set is left as is). With the single proxy replica
AICR ships, the
probe's requests to the gateway then stay on that node, so node-group network
rules such as EKS per-node-group security groups cannot block them. A
NetworkPolicy still applies. If the probe cannot fit on that node, it fails as
Unschedulable, and the error names the affinity. A selector-less Service, or
one with no live pod, leaves the probe's placement unconstrained. A
`gateway-address` data plane has no proxy pod, so its probe is not constrained.

In a per-run namespace
(`gateway-traffic-<token>`, the shared ownership token and UID-guarded
cleanup, labeled `app.kubernetes.io/component=inference-perf` so a listener
whose `allowedRoutes` selector admits the performance validator's namespaces
admits it too, and without `app.kubernetes.io/managed-by` so the performance
validator's stale-namespace prune never selects it) it creates two CPU backends (`model-v1`, `model-v2`: Deployment +
Service each, `defaults.PythonProbeImage`, answering every request with their
own name) and one HTTPRoute with the per-run hostname
`ai-conformance-<token>.conformance.invalid`, which the probe sends as the
`Host` header of every request, and two rules that both match the per-run
path prefix `/ai-conformance-<token>`: the first additionally matches
`OpenAI-Project: ai-conformance-canary` exactly and routes to `model-v2`, the
default rule splits 70/30. The hostname and path are what isolate the test
route from a tenant's route on the same listener: Gateway API ranks routes by
hostname, then longest path, then method, then header matches, and a route
with no hostname matches any `Host`, so rules with neither would lose every
request, header-matched ones included, to a pre-existing `/v1` route; with
the exact per-run hostname a tenant route carrying another hostname does not
match the probe's requests at all, a hostname-less one ranks below it, and a
tenant route can outrank the probe only by matching that exact hostname (and
path). The routes already attached to the Gateway are recorded
(`Gateway traffic: routes already attached`, a WARNING when there are any)
and named in a verdict failure. It waits for the Gateway to report the route
`Accepted` and `ResolvedRefs` (watch, re-Get on a closed channel; the
`Gateway traffic: HTTPRoute status` artifact records what the Gateway did
report, such as `NotAllowedByListeners`), then runs a probe pod that waits
for the route to go live, sends 20 header requests and up to 10 rounds of 500
unmatched requests, printing `HEADER` and `WEIGHTED` count lines the Go side
re-evaluates: all header requests must reach `model-v2`, and one weighted
round must land `model-v1` within `defaults.GatewayTrafficTolerance` of 70%
with `other=0` (a failed request or one answered by a non-test backend). The
`Gateway traffic verdict` artifact carries every round's counts and the step
that decided (`deploy`, `route`, `probe`, `verdict`). Every pod honors the
context tolerations; the HTTPRoute is deleted explicitly before the namespace
so it does not stay attached to the recipe's Gateway while the namespace
drains. The bounds (`defaults.GatewayTraffic*`) sit under the
`inferenceGatewayWorkBudget` the 15m catalog timeout covers; a recipe that
declares no gateway still skips before the phase.

`workload-sandboxing` (#3615, CNCF `workload_sandboxing`: SHOULD at v1.37,
MUST at v1.38 per KAR-0020) mirrors the upstream `TestWorkloadSandboxing`.
`resolveSandboxedRuntimeClass` picks the RuntimeClass under test: the one
`AICR_SANDBOX_RUNTIME_CLASS` names (accepted as given, as upstream accepts its
flag; a name that matches no class is `ErrCodeInvalidRequest`), else the
first by name whose name or handler contains one of the upstream keywords
(`gvisor`, `runsc`, `kata`, `sandboxed`, `quark`, `krun`). None is
`ErrCodeUnavailable` with the message `unmet prerequisite: no sandboxed
RuntimeClass`: a failure, where upstream skips, because the requirement
counts a platform without a sandbox runtime as Not Implemented and never
not-applicable. Both outcomes record every RuntimeClass consulted. The check
then runs the upstream probe script (`sandboxProbeScript`, exiting 0 so the
pod reaches a terminal phase and the logs are complete, where upstream sleeps
and polls) in two CPU-only pods from a vanilla image,
`docker.io/library/ubuntu:22.04` by default: the sandboxed pod on the chosen
RuntimeClass, left to the scheduler so the class's own `scheduling`
constraints apply, with the context tolerations (the package's tolerate-all
default when none are set, which upstream does not grant its sandboxed pod: a
deliberate choice so a sandbox runtime on a tainted GPU pool is reachable, at
the cost that a cordoned or NotReady node inside the class's node set can
absorb the pod until the pod timeout); then an unsandboxed control
pod pinned by `spec.nodeName` to the node the sandboxed pod landed on, with
tolerate-all so a dedicated sandbox pool's taints do not evict it.
`parseSandboxProbeLogs` reads the `SANDBOX_INFO` and `SANDBOX_PROBE` lines and
`verifyWorkloadSandboxing` decides: both scripts printed their completion
marker, the sandboxed pod passed the four probes (no host daemon in `/proc`,
`/dev/mem` and `/dev/kmem` unreadable, no `/etc/kubernetes`,
`/var/lib/kubelet` or `/var/log/pods`, no host bridge, CNI or bond
interface), and `kernelIdentitiesDiffer` finds its `uname -r`,
`/proc/version` or `boot_id` different from the control pod's (a field either
side could not read is not compared). Every failing probe is named in one
`ErrCodeInternal` error, the code the other probe checks use for a failed
subtest; incomplete output is a failure, not a pass on what was seen. A check
deadline too short for cleanup fails with `ErrCodeTimeout` before anything is
created, and a cleanup or apiserver read failure carries its own classified
code. The probe image is configurable for mirrors through
`AICR_SANDBOX_PROBE_IMAGE` (forwarded from the orchestrator's shell to this
check only), which replaces the full reference; `AICR_VALIDATOR_IMAGE_REGISTRY`
deliberately does not rewrite it, for the reason given for the busybox probe
and the NCCL workload image. The check does not skip on Slinky Slurm recipes:
the probe requests no GPU, so the NodeSet holding every GPU is no obstacle.
Which sandbox runtime AICR recipes provide, and on which pool, is the pending
product decision of #3615; until it lands no embedded recipe declares the
check, so the `workload_sandboxing` row renders `NOT TESTED (not run)` at
SHOULD, and an operator whose cluster already has gVisor or Kata can declare
it on a recipe copy today (naming the class with `AICR_SANDBOX_RUNTIME_CLASS`
when detection does not match).

`cluster-autoscaling` drives a scale event only on the Karpenter path and
records that scale-up as an observation (scale-down is not observed). The EKS,
AKS and GKE paths record autoscaler presence, GPU pool membership, the
`cluster-autoscaler-status` ConfigMap and recent autoscaler events as
`OBSERVED`. None of this is behavioral proof, so every passing path ends with
`validators.EmitExtra(validators.ObservationOnlyExtra())`, publishing
`observationOnly: "true"` on the `passed` result; a marker that cannot be
written fails the check rather than letting the pass stand unmarked. The CNCF
aggregation reads the marker (`CheckResult.ObservationOnly`) and renders the
requirement `OBSERVED`, which does not establish a MUST — see
[Requirement status](https://github.com/NVIDIA/aicr/blob/main/docs/conformance/cncf/index.md#requirement-status). The EKS
path fails when nothing confirmed an autoscaler: GPU nodes
with no `eks.amazonaws.com/nodegroup` label, no available in-cluster Cluster
Autoscaler Deployment and no `cluster-autoscaler-status` ConfigMap (and no
Karpenter) fail `NotFound` when every read answered NotFound, or with the
read's classified code when the Deployment was unavailable or a read could not
land; the artifacts still record the unread reads as unread. The remedy for a
platform without workload-driven autoscaling is a
`spec.validate.evidence.cncf.notApplicable` justification; for a platform
whose autoscaler the check observed but did not drive (the OBSERVED pass),
a `spec.validate.evidence.cncf.documented` entry citing the provider's
autoscaler documentation establishes the requirement in the submission. A providerID no
probe recognizes skips as "no autoscaler probe for this provider" (naming the
scheme, or an unschemed providerID such as OKE's bare OCID), a missing probe
rather than product nonapplicability, which only that declaration states.

`gang-scheduling` exercises KAI all-or-nothing scheduling with CPU-only
members, matching the upstream `TestGangScheduling` (#3603). After the KAI
deployment and CRD gates it runs two phases in one per-run namespace. The
positive phase creates a PodGroup with `minMember: 2` and two members
requesting 100m CPU and 128Mi; both must reach `Succeeded`, each with
`spec.nodeName` set, within `defaults.GangPositiveCompletionTimeout` (2 min)
and with `PodScheduled` timestamps inside `defaults.CoScheduleWindow`. The
negative phase sizes a PodGroup that cannot fit: with S Ready, schedulable
nodes it creates `min(S+1, 16)` members each requesting
`floor(allocatableCPU / (members-1)) + 1m`, so the group's demand exceeds the
cluster's summed allocatable CPU whatever frees up. It watches the members for
`defaults.GangNegativeWindow` (30 s) and fails, naming the pod, if any member
gets `spec.nodeName` or reaches `Running`. The phase is credited only when the
PodGroup's `status.schedulingConditions` carries KAI's affirmative refusal
naming the group's `minMember` ("Resources were found for k pods while N are
required for gang scheduling"); members that merely stay unbound under a
stalled or absent scheduler fail as not credited. The refusal condition is the
primary and sufficient oracle: KAI writes it for any number of fitting members,
zero included, and a scheduler without gang semantics never writes it.
Bound-pod detection is a second, fail-fast signal available only where at
least one member fits an eligible node (heterogeneous clusters, where the
per-member request is below the largest node); on homogeneous clusters no
member fits any node, no scheduler binds anything, and the check relies on the
refusal condition alone. Members associate to their
PodGroup through the `pod-group-name` annotation; the
`pod-group.scheduling.run.ai/*` labels alone do not associate (KAI's
pod-grouper ignores them and creates per-pod groups). No GPU is requested in
either phase, and the `Gang scheduling verdict` artifact records which phase
decided the check.

The scheduler under test is resolved from the recipe (`resolveGangTarget`).
A recipe that declares `kai-scheduler`, or neither scheduler, exercises
AICR's KAI: namespace `kai-scheduler` (or the one the recipe's `kai-scheduler`
componentRef names), `schedulerName: kai-scheduler`, the
seven operand Deployments, PodGroups in `default-queue`, and a per-run
`gang-scheduling-test-<suffix>` namespace the check creates and deletes. A
recipe that declares `runai-cluster` (the `platform=runai` leaves, which
disable `kai-scheduler`) exercises the KAI that Run:ai bundles instead:
namespace `runai` (fixed: the `runai-cluster` chart names it in its templates whatever
the release namespace),
`schedulerName: runai-scheduler`, the `runai-operator` and
`kai-operator` Deployments plus the KAI operands `kai-operator` renders
(`admission`, `binder`, `pod-grouper`, `podgroup-controller`,
`queue-controller`), and at least one scheduler shard, discovered as the
`runai-scheduler-*` Deployments because Run:ai renders one per node pool.
Run:ai refuses user-created Queues and resolves each PodGroup's queue from
the Run:ai Project that owns its namespace, so on that target both phases run
in the Project namespace named by `AICR_RUNAI_PROJECT_NAMESPACE` (a Project
with explicit CPU and memory quota, since one without gets zero and the
positive phase cannot schedule, and with no CPU or memory limit, since KAI
checks a queue's limit before node fit and answers the negative group with
`OverLimit` instead of the gang refusal; the check reports that as
`ErrCodeInvalidRequest`), the PodGroups join the queue read from that
namespace's `runai/queue` label, and cleanup deletes the pods and PodGroups
but leaves the namespace, which belongs to the Project. A Run:ai recipe
without that input fails rather than skips, because a Skip there would pass
conformance without exercising the scheduler. The Run:ai path is covered by
unit tests and one manual live run (NVIDIA/aicr#3731); no UAT lane exercises
it until one with a Run:ai control plane exists (NVIDIA/aicr#3302).

Two things differ in a Project namespace because the check does not own it.
`--image-pull-secret` Secrets are not copied there, since the Project's users
could read them: the test pods only reference them by name, so a private
probe image needs a Secret of the same name already in the Project namespace.
And no namespace delete sweeps up after the check, so it confirms its pods
and PodGroups are gone and fails, even when both phases passed, if any remain
that are not already being deleted. A run killed before its cleanup still
leaves its pods and PodGroups behind;
the negative-phase pods stay `Pending` against the Project's quota until
deleted. Every pod and PodGroup the check creates carries two labels:
`aicr.run/gpu-test-run`, set to the run's suffix, which scopes each phase's
observation and the check's own cleanup to that run, so a second validation
of the same Project or an earlier run's leftovers cannot fail a healthy
scheduler; and `gang-scheduling.aicr.nvidia.com/phase`, which every run
shares. `aicr sweep` removes the leftovers of all runs — object-level only;
the Project namespace is never touched — or do it directly with:

```shell
PROJECT_NAMESPACE="runai-team-a"  # replace with your Run:ai Project namespace
kubectl delete pods,podgroups.scheduling.run.ai -n "${PROJECT_NAMESPACE}" \
  -l gang-scheduling.aicr.nvidia.com/phase
```

`PhaseAll` (the string `"all"`) is the CLI / recipe wildcard;
`ParsePhaseSelection` collapses it to nil-meaning-everything. It is
**exclusive** — combining `all` with any other phase is rejected.

By default all phases run and produce results regardless of earlier failures —
a performance threshold miss no longer silences conformance results. Pass
`--fail-fast` (or set `spec.validate.execution.failFast: true` in config) to
restore stop-on-first-failure behavior for cost-sensitive runs.

`readiness` is also a field on `ValidationConfig` (see
`pkg/recipe/validation.go`) and appears in overlay examples, but it
is **not** a container-per-validator phase. Readiness runs as
inline constraint evaluation in
`pkg/validator/validator.go::checkReadiness` before any phase
container is scheduled (every phase except `scale`, which skips it) — see [Constraints](#constraints-declarative)
above for how the evaluator works.

### Quick start

Three steps to add a check to an existing validator container.

**1. Implement** in `validators/<phase>/my_check.go`:

```go
func checkMyComponent(ctx *validators.Context) error {
    slog.Info("checking my-component")
    pods, err := ctx.Clientset.CoreV1().Pods("my-namespace").List(
        ctx.Ctx, metav1.ListOptions{LabelSelector: "app=my-component"})
    if err != nil {
        return errors.Wrap(errors.ErrCodeInternal, "failed to list pods", err)
    }
    if len(pods.Items) == 0 {
        return errors.New(errors.ErrCodeNotFound, "no my-component pods found")
    }
    fmt.Printf("Found %d my-component pod(s)\n", len(pods.Items)) // → CTRF evidence
    return nil
}
```

**2. Register** in `validators/<phase>/main.go`:

```go
validators.Run(map[string]validators.CheckFunc{
    "my-component": checkMyComponent,
})
```

**3. Add a catalog entry** in `recipes/validators/catalog.yaml`:

```yaml
- name: my-component
  phase: deployment
  description: "Verify my-component pods are running"
  image: ghcr.io/nvidia/aicr-validators/deployment:latest
  timeout: 2m
  args: ["my-component"]   # must match the registered dispatch key
```

### Container contract

| Exit code | Meaning | CTRF |
|-----------|---------|------|
| `0` | passed | `passed` |
| `1` | failed | `failed` |
| `2` | skipped | `skipped` — return `validators.Skip(reason)` |
| `3` | interrupted by SIGTERM | `other` — written by `validators.Run` whenever SIGTERM arrived before the check returned, whatever it returned (see [Cancellation and cleanup lifecycle](#cancellation-and-cleanup-lifecycle)) |
| `4` | panicked | `other`. `validators.Run` recovers a panic in the check function and writes `check panicked: <value>`, even when SIGTERM arrived first. At the Job deadline the Job controller deletes the pod, so the result stays `failed` and `check panicked` appears only in its message (see [Cancellation and cleanup lifecycle](#cancellation-and-cleanup-lifecycle)). A panic in a goroutine the check starts is not recovered and exits `2`, which reads as `skipped`; the orchestrator records it as [`crashed` or `unattributed`](#orchestrator-reason-codes). |

Any other exit code also maps to CTRF `other`.

| Channel | Captured as |
|---------|-------------|
| **stdout** | CTRF `stdout` (human-readable evidence) — use `fmt.Printf` |
| **stderr** | Streamed live to the user — use `slog.*` |
| `/dev/termination-log` | Failure reason (≤ 4096 bytes), written on `return error` |
| **stdout sentinel lines** | Structured/side-channel data — see [Stdout sentinels](#stdout-sentinels) |

The orchestrator credits a check only from output it actually read. Every
structured marker rides stdout, so when the pod logs of an exit-`0` result
cannot be read (`pkg/validator/job.ExtractResult` and `HandleTimeout`, after
one retry of the read) the result is reported as `other` with the message
`result output unavailable: ...`, never as `passed`; a `skipped` or `failed`
exit keeps its verdict, since it does not rest on the output. Before #3703 the
pass stood with an empty `extra`, and an observation-only check whose logs
were lost rendered `PASSED`. The read itself (`pkg/k8s/pod.GetPodLogs`) drains
the stream in chunks rather than lines, so one over-long log line no longer
fails the whole read as it did under `bufio.Scanner`. On the check side,
`validators.SkipWithReason` fails the check when its `skipReason` code cannot
be written, as `EmitExtra` does for the `observationOnly` and `resultSchema`
markers; `EmitExtraOrWarn` is for informational extras only.

### Capability applicability contract

A capability-gated conformance/performance check probes a live prerequisite
(a Deployment, CRD, served API group, or non-empty list) before it runs, and
turns that probe outcome into a verdict via `Capability.Require`
(`validators/applicability.go`). A `Skip` (exit 2) is a claim that the
capability is genuinely **inapplicable** — not a way to paper over a missing
prerequisite or an infrastructure error. The dividing line is whether the
resolved recipe *declares* the component that supplies the capability:
`RecipeDeclares(ctx, component)` reports true only when that componentRef is
present **and** enabled in `ctx.ValidationInput`.

A check probes an AICR-installed component in the namespace the resolved recipe
installs it into. `resolveComponentNamespace(ctx, component, default)`
(`validators/conformance/component_namespace.go`) returns the enabled
componentRef's `namespace`, which recipe resolution hydrates from the registry,
overlays and mixins; the `os-talos` mixin, for one, moves `gpu-operator` to
`privileged-gpu-operator`. It falls back to the component's default namespace
when the ref has none, is disabled or missing, or when the run has no recipe.
`gpu-operator-health`, `secure-accelerator-access`, `accelerator-metrics`,
`dra-support`, `robust-controller`, `dynamo-snapshot-restore` (for
`dynamo-platform` and `snapshot`), the KAI target of `gang-scheduling` and the
Slinky Slurm health check resolve their components' namespaces this way. All but
the Slinky check record the namespace they probed and its source as an artifact;
`dra-support` records it as `DRA driver namespace`. The Run:ai target of
`gang-scheduling` stays on `runai`, which the `runai-cluster` chart names in its
templates whatever the release namespace.

`Require(ctx, probeErr, present)` resolves the fate from the probe outcome.
`present` is consulted only on a clean read (`probeErr == nil`) — e.g. a `List`
that returned zero items or a discovery call that did not serve the expected
group. Probe errors are classified by `classifyCapabilityProbeError`:

| Probe outcome | recipe DECLARES | recipe does NOT declare |
|---------------|-----------------|-------------------------|
| clean read, present | `nil` (proceed) | `nil` (proceed) |
| clean read, absent / empty | **FAIL** (`ErrCodeNotFound`) | **Skip** |
| probe err: `NotFound` (incl. group-not-served) | **FAIL** (`ErrCodeNotFound`) | **Skip** |
| probe err: `Forbidden` / `Unauthorized` (401/403) | **FAIL** (`ErrCodeUnauthorized`) — always | **FAIL** (`ErrCodeUnauthorized`) — always |
| probe err: timeout / deadline | **FAIL** (`ErrCodeTimeout`) — always | **FAIL** (`ErrCodeTimeout`) — always |
| probe err: transport (503 / conn reset / refused / HTTP2 lost) | **FAIL** (`ErrCodeUnavailable`) — always | **FAIL** (`ErrCodeUnavailable`) — always |
| probe err: other / aggregated API discovery | **FAIL** (`ErrCodeInternal`) — always | **FAIL** (`ErrCodeInternal`) — always |

**Infrastructure errors never Skip**, even when the recipe does not declare the
component: a missing RBAC grant, an apiserver timeout, a dropped connection, or
an aggregated discovery failure is not evidence that the capability is
inapplicable — it is evidence the validator *could not tell*, which must block
the gate. Only a clean `NotFound` / empty result on a **non-declared**
capability is Skip-eligible. (A `Forbidden` on a declared dependency maps to
`ErrCodeUnauthorized` rather than `ErrCodeInternal` precisely so operators read
"the validator cannot see it — grant it RBAC," not a blanket internal error.)

**Collection/list probes use `RequireList`.** When the probe is a `List` whose
*empty result* (not an error) is what signals inapplicability — e.g.
`detectPlatform` reading `Nodes().List` to classify the cloud — the caller passes
the List error through `Capability.RequireList(err)` instead of `Require`. A List
*error* is never Skip-eligible: even the rare `NotFound` shape on a collection
endpoint is an apiserver/aggregation-layer anomaly, not the clean absence of a
single object, so every List error blocks with a classified code and never a
Skip. The empty-result inapplicability case is handled by the caller
(`len(items) == 0`), keeping `Require`'s Skip path off the error branch entirely.

**#1327 standalone boundary.** A standalone validator run carries no recipe
context, so `RecipeDeclares` returns false (it is nil-safe on a nil `Context`
or nil `ValidationInput`). On that path a clean-absent probe still `Skip`s, which
preserves the capability-driven automatic selection that #1327 introduced.
Fail-closed fires **only once the recipe actually declares** the dependency —
declaration is what converts "inapplicable, so Skip" into "promised but missing,
so fail."

This closes the #2122 false-PASS: before this contract, a recipe that declared a
capability whose prerequisite was absent — or whose probe hit an auth/timeout/
transport/discovery error — reported `passed` (via a Skip that read as
non-blocking), letting a broken or unauthorized cluster clear conformance.

### Stdout sentinels

A check runs inside a pod; the only channels that reach the orchestrator are the
exit code, `/dev/termination-log`, and the captured stdout (pod logs). To move
*more* than a pass/fail verdict across that boundary, checks emit **sentinel
lines**. These are stdout lines with a reserved prefix that a specific parser
recognizes and pulls out. Plain (non-prefixed) stdout flows into the CTRF
`stdout` array through the filter described next. The structured sentinels below
share the `##AICR-` prefix (`ctrf.ReservedLinePrefix`). `validators.Run` passes
what the check writes to `os.Stdout` and `os.Stderr` through a filter that
breaks every occurrence of it, at any offset (`##AICR-` becomes `# #AICR-`), so
output a check relays from another pod stays in `stdout` and is not parsed. The
filter writes whole lines only, adding a newline to a partial line when the
check returns, before a sentinel line, or at
`defaults.ValidatorOutputLineLimit`, so a line from the other stream cannot
complete a prefix between two of its writes. A process that exits before the
check returns, such as on a panic in a goroutine the check started, loses the
output the filter still holds. The `validators.Emit*` functions and the runner's
own stamps write past the filter, and so does `slog`, which is safe because its
text handler quotes any value that contains a newline. Writes that go to file
descriptors 1 and 2 directly, such as `println`, are not filtered.

For structured CTRF metadata, these markers supersede the log-parsing
restriction in ADR-002's
[Result Protocol](https://github.com/NVIDIA/aicr/blob/main/docs/design/002-validatorv2-adr.md#result-protocol).

Six sentinels exist today, with deliberately different lifecycles:

| Prefix | Emitted by | Parsed by | Payload | Kept in CTRF `stdout`? | Survives minimal redaction? |
|--------|-----------|-----------|---------|------------------------|-----------------------------|
| `RESULT:` + one space | any check (`fmt.Printf`) | `extractResultSummaries` (`pkg/validator/validator.go`) | free-form human text (throughput, bandwidth, TTFT…) | **yes** — line stays; trailing text is *also* echoed to the live CLI at INFO | **no** — dies with `stdout` under the default policy |
| `##AICR-EXTRA##` + one space | `validators.EmitExtra` | `parseSentinels` (`pkg/validator/job/result.go`) | one JSON object, decoded into `TestResult.Extra` (counts and enum codes) | **no**, stripped as transport, not evidence | **yes**, allowlisted keys are published (see below) |
| `##AICR-PROVENANCE##` + one space | `validators.EmitRuntimeProvenance` | `parseSentinels` (same pass) | one JSON object, decoded into `TestResult.RuntimeProvenance` (template digests and key paths) | **no**, stripped as transport | **yes**, bounded by `redact.boundRuntimeProvenance` (see [NCCL benchmark runtime provenance](#nccl-benchmark-runtime-provenance)) |
| `##AICR-IMAGE##` + one space | `validators.EmitImage` | `parseSentinels` (same pass) | one `ctrf.PodImage` (image, digest and platform), appended to `TestResult.Images` | **no**, stripped as transport | **yes**, unaliased, up to `defaults.ValidatorMaxImageRecords` valid records |
| `##AICR-PLATFORM##` + one space | `validators.Run`, `aiperf_entrypoint.py` | `parseSentinels` (same pass), `ctrf.ReportedPlatform` | one JSON string, the image's `os/arch`, set on that image's record | **no**, stripped as transport | **yes**, in that record |
| `##AICR-SCALE##` + one space | `validators.EmitScaleResult` | `parseSentinels` → `parseScaleSentinel` (`pkg/validator/job/scale_result.go`) | the Job's result nonce, one space, then one JSON `ctrf.ScaleResult`, set on `TestResult.Scale` | **no**, stripped as transport | **no** — `redact` drops the whole record (PolicyVersion `v18`) |

The orchestrator lists the validator container's own image first in
`TestResult.Images`. Its digest comes from the container status `imageID` when
that names the spec image's repository. Runtimes report either the index or the
platform manifest digest, so a digest identifies an image only together with
its platform. A record has no digest when the runtime reports none for that
repository or the pod could not be read. The platform comes only from the
image's `##AICR-PLATFORM##` lines, and is empty when they were not read, are
missing, or conflict. The inference performance check reports its aiperf-bench
pod's image the same way, with the platform from the first line of that pod's
log, which `aiperf_entrypoint.py` prints before it starts aiperf. Later platform
lines in that log, such as any aiperf relays, are ignored. See
[Recorded validator digests](evidence-publishing.md#recorded-validator-digests).

The runner (`validators.Run`) sets up its output filter, then writes two stamps
before the check starts. One is an `##AICR-EXTRA##` line with
`resultSchema: "2"` (`ctrf.ResultSchemaVersion`), the result-contract version
this image speaks, and `resultNonce`, the random value the orchestrator gave
the Job in `AICR_RESULT_NONCE` (`v1.ResultNonceEnv`). The other is an
`##AICR-PLATFORM##` line with the binary's `GOOS/GOARCH`, which is the image's
platform because the validator Dockerfiles copy the binary built for it. The
runner unsets `AICR_RESULT_NONCE` before the check starts. A result carries both
stamps on a pass, a skip, a failure
or a context-load failure. If the filter cannot be set up, the check exits 1
before either stamp. If a write fails, the check exits 1 without the remaining
stamps. A passed check whose logs the orchestrator could not read carries no
markers and is reported `other`. A `passed` result read from its logs therefore
carries the `resultSchema` stamp unless the image predates it or the kubelet
rotated the log past it. `pkg/evidence/cncf` reads the stamp to word the reason
when a check known to be observation-only passed without its marker. No stamp
means the image predates the marker or the kubelet rotated the log past the
stamp. A known version means the marker line was dropped, and an unknown version
means this reader cannot interpret its markers. In every one of these cases the
pass is read as an observation, never a demonstration (see [Structured evidence
that survives redaction](#structured-evidence-that-survives-redaction)).

Version 2 images neutralize relayed output, so the orchestrator records
`##AICR-IMAGE##` and `##AICR-PLATFORM##` lines only when the first
`##AICR-EXTRA##` line that parses carries the Job's `resultNonce` and is
stamped 2 or later (`ctrf.TrustsReportedImages`). In a validator built on
`validators.Run`, relayed output cannot supply that line, and processes the
check starts do not inherit the nonce.
Otherwise the orchestrator keeps only the validator image and digest it read
from the pod. That covers an image that predates the nonce, a version 1 image
whose relayed output follows its stamp, and a log the kubelet rotated past its
first lines, where a relayed `##AICR-EXTRA##` line might otherwise come first.
The orchestrator strips `resultNonce` from every `##AICR-EXTRA##` line, so it
is never published.

`##AICR-SCALE##` carries the nonce on the line itself rather than relying on
that stamp. A scale check relays the output of the load generator it starts,
so a stamp written once before the check began cannot speak for a line that
appears after it. The nonce is matched **as each line is read**, so a line
without it cannot displace one that has it — otherwise any relayed process
could delete the record by printing a well-formed line of its own, a denial
channel needing no knowledge of the nonce. The last line whose nonce is the
Job's wins. Drops are logged once, with the total counted at the end, because
the number of these lines is the pod's to choose.

What survives parsing is bounded, and what a pod may claim is narrower than
what it may print. `parseScaleSentinel` drops a payload over
`defaults.ScaleResultMaxBytes` (16 KiB), without a nonce field, or that does
not decode as JSON, and
`sanitizeScaleResult` then clears the four fields the orchestrator owns — the
definition digest, the runner identity, the interpretation version and the
execution state — before setting them itself: a pod that could set them could
vouch for its own run. The rest is the pod's own observation, kept but capped
at `ScaleMaxResultEntries` (64) per repeated list, `ScaleMaxResidueEntries`
(32) for `residue`, `ScaleMaxReplacementPodUIDs` (8) per action's observed
replacement, and `ScaleMaxResultFieldBytes` (512) per string, with every rune
a terminal would act on replaced. `cleanup` is read as a closed set, and a
value outside it reads as `unreadable`. The record does not survive minimal
redaction at all: `redact` sets `TestResult.Scale` to nil, which is what
`PolicyVersion` `v19` records — no minimal-evidence policy decides yet what of
a pod's account of a disruptive run may be published, and nothing reaches that
path today because `Emit` still rejects the phase.

All are parsed with `strings.CutPrefix` and the parsers are pure, unit-tested
functions. They are separate channels on purpose: `RESULT:` surfaces live
metrics to a human watching a run, so it carries unbounded free-form text and is
correctly redacted with the rest of `stdout`; `##AICR-EXTRA##` carries structured
data that must *outlive* redaction, so it is low-cardinality, allowlisted, and
stripped from the human evidence; `##AICR-PROVENANCE##` carries the one
structured record that is neither a count nor a code — content digests plus
template key paths — under its own bounding rule rather than the `Extra`
allowlist. Do not route structured outcome data through
`RESULT:` (it would not survive publication) or human prose through
`##AICR-EXTRA##` (it would be dropped by the allowlist or leak identifiers).
`##AICR-IMAGE##` carries image records and `##AICR-PLATFORM##` the platform
set on one, both bounded by `PodImage.Valid` and a record cap.
`##AICR-SCALE##` carries the one record a check may make about a disruptive
run it performed, which is why it alone authenticates per line.

### Validation input version

The validation input the Jobs mount carries `inputVersion`, the
`v1.ValidationInputVersion` of the caller that wrote it (currently `4`).
`validator.EnsureDataConfigMaps` sets it, so a value in a recipe is
overwritten. An input that would not fit the ConfigMap's 1 MiB limit fails
with `INVALID_REQUEST` before either data ConfigMap is written.

The runner's `##AICR-EXTRA##` stamp also carries `inputVersion`: the version
the image reads. The orchestrator records it under the rule that gates image
lines, so only from a stamp with the Job's `resultNonce` and a schema of 2 or
later. It strips the key from every `##AICR-EXTRA##` line, so it is never
published.

The version exists for checks that derive their expectations from the recipe
catalog, such as expected resource names read from a values file. Such a
check must read them from the validation input, which the caller fills from
the catalog the user selected. An older image ignores the new field and reads
the catalog built into the image instead, which a layered or standalone
catalog can differ from.

`v1.CatalogInputVersion` lists each such check with the first input version
that carries its inputs:

- Version 2: `nccl-all-reduce-bw`, `nccl-all-reduce-bw-net` and
  `nccl-all-reduce-bw-nvls` read the selected catalog's `kubeflow-trainer` pin
  (`catalog.kubeflowTrainerVersion`), the last source for the Trainer release
  they self-install.
- Version 2: `expected-resources` reads `catalog.components`: whether a
  value-gated component renders no object, the Nodewright CR names a recipe's
  manifests render, and the extended resources an RDMA fabric advertises.
- Version 3: `secondary-network-attachment` reads `catalog.secondaryNetworks`:
  each NetworkAttachmentDefinition the enabled components render, directly or
  as the NAD the SR-IOV Network Operator renders from a `SriovNetwork` or
  `SriovIBNetwork`, and each nv-ipam IPPool's subnet. An empty value means the
  recipe ships none; a missing one means the caller did not derive it.
- Version 4: `inference-gateway`, and `inference-perf` in `gateway-epp`
  routing mode, read the inference
  gateway declaration on `componentRefs`, which a `--data` registry can give a
  component the embedded registry does not declare. In the other direction, an
  image recognizes agentgateway by its component name, as v1.5 did, when the
  input is older than version 4 or no enabled ref carries an `inferenceGateway`
  field, as with a standalone catalog copied before the declaration existed
  (`v1.ResolveInputInferenceGatewayProfile`, through v1.x). A component declared
  only by the deprecated override is then a second gateway beside it, as in
  v1.5. Under any catalog, an image below version 4 has these two verdicts
  reported `other` when the input declares a gateway that image would resolve
  differently (`v1.OlderImageResolvesAnotherInferenceGateway`), such as a
  Gateway renamed through the typed field. Neither cutoff applies to
  `inference-perf` on the `dynamo-router` path, which reads no gateway
  (`v1.InferencePerfReadsInferenceGateway`).

Version 5 is not in that list: it carries `catalog.scaleScenarios`, which no
`validators:` check reads. The scale runner reads it through
`v1.RequireScaleScenario`, which rejects an input below version 5 rather
than falling back to a scenario built into the image — there is none.

The caller derives these in `pkg/validator/derive`, reading values and
manifests through its own `DataProvider`, and `pkg/validator` writes them
before any validator Job runs. What only `expected-resources` or
`secondary-network-attachment` reads is derived only when that check will
run. A value that cannot be derived, such as a manifest that fails to render,
stops the run before the validator prepares the cluster
or launches a Job. Without `--snapshot`, `aicr validate` has already run its
snapshot agent by then.

A listed check that reads `catalog` fails with `INVALID_REQUEST` when it
needs a derived value and the input predates the version that carries it or
lacks its entry. It never falls back to the catalog built into its image.
`inference-gateway` and `inference-perf` read no `catalog`: given an input
without the registry fill, they recognize agentgateway by name, as the
version 4 entry above describes, and give a verdict rather than fail. An NCCL check needs the
catalog pin only when it has to self-install Trainer and neither the recipe
nor `AICR_NCCL_TRAINER_VERSION` gives a version.

`Validator.ValidatePhases` and `ValidatePhase` derive these themselves. A
controller that calls `validator.EnsureDataConfigMaps` and plans the Jobs
itself must call `validator.DeriveCatalogInputs` first, or the listed checks
that read `catalog` fail. It also completes the inference gateway declarations of the input's
`componentRefs` from the selected registry (`recipe.FillInferenceGateways`),
as `aicr validate` does for a recipe written before they existed. Such a
controller credits a Job's verdict itself: the orchestrator's withholding
does not run on that path. Before it credits an `inference-gateway` or
`inference-perf` verdict from an image that reports a version below 4, it
must check that the image resolved the same gateway
(`v1.OlderImageResolvesAnotherInferenceGateway`); a Job that succeeded does not
say which Gateway it tested. An `inference-perf` verdict needs no check when
`v1.InferencePerfReadsInferenceGateway` reports false for the input. That function derives what `expected-resources` or
`secondary-network-attachment` reads whenever the input declares an entry
that runs the check, whichever Jobs the controller
goes on to plan, so a manifest that fails to render stops such a controller
too. See `pkg/validator/v1/README.md`.

The caller renders manifests with the Helm bundle's context: the effective
chart name and the chart version as deployed (`renderInputFor` in
`pkg/bundler/deployer/localformat`). Other deployers can differ; Flux renders
a manifest-only component in a generated chart stamped with the AICR version.
Flux also renders a component's post-manifests in a separate `-post` chart.
So a manifest should not make the name or presence of an object a check
derives, such as a Nodewright CR, depend on `.Chart.Version` or
`.Chart.Name`. Without the deploying bundle, secondary-network discovery
also renders each network manifest as Flux would, with the Flux chart's name, under two probe chart
versions and, for a component that names no namespace, two probe release
namespaces, since it cannot know the AICR build's version or the Flux
install namespace. It fails with `INVALID_REQUEST` naming the manifest when
any Flux rendering, an empty one included, declares different networks or
IPPool subnets than the Helm bundle's render. A rendering that fails to render
or decode under a probe value is left out of the comparison, since the probe
is a guess; a local render that fails either way is an error. When every
probe rendering of a templated network manifest is left out, the comparison
does not run for it and discovery logs a warning naming the manifest.

That comparison catches common cases, but it is not exhaustive. Validation
derives networks as the local bundle formats render them, so every field the
attachment check reads must follow from the recipe's values: a network's
name, namespace and presence, its kind, the resource it requests, whether it
declares IPAM, and its IPAM ranges or pool subnets. A template that makes
any of them depend on deployment settings is not supported for a checked
object, and without the deploying bundle some such templates go
undetected: for example, one
that strips a release-namespace suffix with `trimSuffix` keeps the name under
both probes but not under a `--flux-namespace` that matches the suffix, and
one that emits a network only on chart major version 1 renders the same
under both probe versions.

Given the bundle that deployed the recipe (`aicr validate --bundle <dir>`,
`WithValidationBundle` in the SDK, `validator.WithBundle`), discovery does not
guess. `derive.ReadDeployment` reads the deployer from `bundle-info.yaml`
and, for a Flux bundle, each local chart's version from its `Chart.yaml` and
its install namespace from its `helmrelease.yaml` (`spec.targetNamespace`, or
the HelmRelease's own namespace when that is empty). Each network manifest is
then rendered once, as that deployer rendered it. For Flux that is the whole
chart the bundle builds, rendered as one template set with
`manifest.RenderChart` (partials included, so a manifest that includes,
templates or overrides a `block` with another file's define gets Helm's
result). Each file is named as Helm names it,
`<chart>/templates/<cleaned path>`, which sets its place in Helm's parse
order and is the name another template calls it by. The chart is rendered
with Helm's `default`, at that version and in that namespace. For every
other deployer it is the local bundle formats' rendering.
No probe comparison runs, with one exception: a chart Flux pulls from an
OCI artifact (its HelmRelease's `chartRef` names an `ExternalArtifact`) gets
the artifact digest as build metadata on its version from helm-controller,
unless chart digest tracking is disabled, and the bundle records neither the
digest nor that setting. That manifest is rendered at the chart's version
and under two stand-in digests that differ in every character. Any of the
three failing to render or decode is an error, and the run fails with
`INVALID_REQUEST` when their networks differ. This catches some
digest-dependent networks, such as one that prints the digest or depends on
whether one is present, but not all: a network that exists only when the
digest ends in `a` is absent under all three versions. The networks must not
depend on the digest.

A component the bundle leaves out, such as `dra-node-labeler` without DRA
eviction, is skipped when its manifests declare no secondary network, as
the local bundle formats render them; the bundle's releases list the
components it deploys. A left-out component whose manifests declare one
fails with `INVALID_REQUEST`, so the check does not skip that network as
absent from the recipe. The SR-IOV resource prefix is resolved from the
components the bundle deploys too, so a `network-operator` the bundle leaves
out does not set it.

An image that derives the networks itself reads the recipe's refs, not the
bundle, so with a bundle the `secondary-network-attachment` verdict needs
validation input version 3 whatever the catalog mode
(`requireCatalogInputVersion`); an older image's verdict is reported `other`.
A Flux bundle that deploys a component but builds no chart from a manifest
that declares a secondary network fails with `INVALID_REQUEST`; the bundler
builds no chart when every manifest of one renders empty, and such a
manifest declares nothing to probe. These checks run where the inputs are
derived, so a `--no-cluster` run makes none of them. A directory that is not
a bundle fails before the `--no-cluster` short-circuit. Nothing else ties
the bundle to the recipe: a bundle of another recipe that builds the same
charts is accepted.

The bundle supplies only the render context. Manifests and values are still
read from the selected catalog and the recipe, so a value set at bundle time
with `--set` is not seen, and a template must use functions the AICR renderer
provides (`pkg/manifest`). A function only Helm has, such as
`semverCompare`, fails validation with or without `--bundle`.

A catalog entry can run a check under another name: its first argument names
the check `validators.Run` dispatches on (`v1.ValidatorEntry.Check`). The
derivation and the input-version guard both key on that check, not on the
entry's name.

For a listed check, when the selected catalog is layered or standalone,
records no identity, or was composed with an artifact inventory:

- a pass, failure or skip whose result reports a version below the one that
  check needs (`v1.CatalogInputVersion`), or none, is reported `other`, with
  a message naming the version the check needs. The cutoff is per check: an
  image at version 2 keeps its NCCL and `expected-resources` verdicts, and
  only its `secondary-network-attachment` verdict is reported `other`. A
  result reports none when the image predates the version, and also when a
  failure's or skip's logs could not be read;
- a result that is not the container's own verdict is reported as before: a
  timeout, a crash, a pass whose logs could not be read, or an outcome the
  orchestrator derived from Job state, such as a Job stopped at its deadline
  whose pod is gone; and
- a check that is not listed is unaffected, including a custom validator that
  reports only through its exit code.

With the embedded catalog and no inventory, no verdict is withheld, except
the `secondary-network-attachment` verdict of a run given the deploying
bundle (see above), and the `inference-gateway` and `inference-perf` verdicts
of an image below version 4 when the input declares a gateway that image
resolves differently (see version 4 above). An image
that reads the version a check needs takes the caller's inputs, which then
come from the embedded catalog; an image that predates it reads the catalog
built into it, as before. A result that reports no version does not say
which: its image may predate the version, or its logs may not have been read. An artifact inventory counts as
external although the recipe records `mode: embedded`, because it rewrites
chart pins and image values the caller reads.

To move a check's catalog read to the caller:

1. Add the derived field to `v1.CatalogInputs` or `v1.ComponentInputs`, and
   fill it in `deriveCatalogInputs` in `pkg/validator`, which reads the
   caller's `DataProvider`. External controllers reach it through
   `validator.DeriveCatalogInputs`.
2. Read the field in the check through `v1.RequireCatalogInputs`, which
   fails closed on an input older than the check needs.
3. Bump `v1.ValidationInputVersion` and describe the new version in its
   comment.
4. List the check in `catalogInputVersions` with that version.
5. Delete the check's read of the embedded catalog.

The CTRF report of each phase that ran its checks names the catalog the
caller selected, in `results.environment.extra.catalog`, with the same `mode`
and `digest` a recipe records as `metadata.catalog`. Every check that derives
its expectations from the recipe catalog is listed in
`v1.CatalogInputVersion`, so a listed check's verdict describes that catalog
unless it is reported `other` as above. The exception is the embedded catalog
with no inventory and no deploying bundle, where no verdict is withheld
except an older image's verdict on an inference gateway it would resolve
differently; with
a bundle, an image below version 3 has its `secondary-network-attachment`
verdict reported `other`. The cutoff is per check: an
image that reports a version below a check's minimum computes that check's
verdict from the catalog built into the image, while checks at or below the
image's version use the caller's inputs. A version-2 image with a version-3
`aicr`, for example, reads the caller's inputs for `expected-resources` and,
without a bundle, its own catalog for `secondary-network-attachment`. Such a verdict matches the
reported digest when the image's built-in catalog has the same contents,
whichever builds the two come from, and not otherwise, as after an image tag
override (`AICR_VALIDATOR_IMAGE_TAG`). It is absent when the
catalog records no identity, in `--no-cluster` mode, and in the report of a
phase skipped because an earlier one failed. A catalog whose identity cannot
be computed is logged as a warning and treated as recording none, so the run
continues.

With an artifact inventory, this is the identity of the catalog before the
bindings are applied (`baseCatalogDigest`), as it is in the recipe. It does
not identify the inventory or the bindings, so the report also records
`results.environment.extra.artifacts`:

- **`inventoryDigest`** and **`bindingsDigest`** are taken from the
  provider's artifact provenance, so they equal the recipe's
  `metadata.artifacts` values for a recipe resolved under the same
  inventory and bindings.
- **Two runs over one base catalog** with different inventories or bindings
  report the same `catalog` and different `artifacts`.
- **Without an active inventory** `artifacts` is absent, so the report is
  unchanged.

Minimal evidence keeps `artifacts` only beside a kept `catalog` and only
when both values are sha256 digests (rule
`ctrf.environment.extra.artifacts.bound`, policy `v16`). For which files the
catalog digest covers, see
[Catalog identity in recipes](../integrator/data-extension.md#catalog-identity-in-recipes).

### Structured evidence that survives redaction

`stdout` and `message` are free-form log text: they can leak node names, IPs,
DNS names, and secret/cert names, so the default **minimal** redaction policy
(`pkg/evidence/redact`) strips them from a published, signed evidence bundle —
only `--full` keeps them. A check that reports on `stdout` alone therefore shows
as `passed` with no detail in the artifact a downstream consumer verifies by
default: a 1-of-2-node pass is indistinguishable from 2-of-2, and a skip loses
its reason.

To carry outcome data that *does* survive minimal redaction, emit it into the
CTRF `extra` map (`ctrf.TestResult.Extra`, mirroring the CTRF spec's `extra`
object) via `validators.EmitExtra`:

```go
// Informational extras (counts, measured values) are warn-only: a failed
// stdout write never flips the check's verdict (validators.EmitExtraOrWarn):
validators.EmitExtraOrWarn(map[string]string{
    validators.ExtraKeyNodesValidated: "1", validators.ExtraKeyNodesTotal: "2",
})
// Skip path: the reason code decides how the aggregation reads the result,
// so it goes through SkipWithReason, which fails the check when the code
// cannot be written instead of skipping it unexplained:
return validators.SkipWithReason(validators.SkipReasonNoGPUNodes, "no GPU nodes found in the cluster")
```

**Transport.** `EmitExtra` writes the map to stdout as one
`##AICR-EXTRA## <json>` line, the only channel out of the pod besides the exit
code and termination log. Provenance travels the same way as
`##AICR-PROVENANCE## <json>`. The orchestrator strips both from the stored
`stdout`.

- `Extra` lines merge key-wise, a later value winning per key, so a check can
  publish its scope before a run and its measurement after. `resultSchema` is
  the exception. It comes from the first `Extra` line that parses, the
  runner's own stamp.
- Provenance is last valid wins.
- A malformed line is logged and skipped. It never discards an earlier
  payload or changes the verdict.

Keep the human-readable stdout lines too, for `--full` and live output.

Keys, skip codes, and value formatters live in `validators/extra_keys.go`. A
test there fails when a key has no redaction allowlist entry. The keys the
evidence readers consume by name (`skipReason`, `observationOnly`,
`resultSchema`) are declared once in `pkg/validator/ctrf/extra_keys.go` and
re-exported by `validators`, so `pkg/evidence/cncf` and the validator images
cannot drift apart; `TestExtraKeysPinned` freezes the strings.

**Low-cardinality + allowlist contract.** `extra` values MUST be low-cardinality
(`"2"`, `"305.4"`, `"true"`, `"v25.10.1"`, `"no-schedulable-gpu-nodes"`), never
node names, IPs, hostnames, or URLs. Redaction enforces this at publication,
since raw stdout can forge a sentinel. It drops an unlisted key, a value that
fails its key's shape (an IP under `nodesTotal`, `305.44` under
`achievedGbps`), and a map left empty.

| Value shape | Keys |
|-------------|------|
| non-negative integer count | `nodesValidated`, `nodesTotal`, `nodesFailed`, `nodesSkipped`, `workerNodes`, `gpusInvolved`, `draReady`, `draDesired`, `nodewrightComplete`, `nodewrightExpected`, `namespacesActive`, `namespacesExpected`, `gpusBenchmarked`, `gpusPerNode` |
| non-negative decimal, at most one fractional digit | `achievedGbps`, `thresholdGbps`, `tolerancePct`, `throughputTokPerSec`, `ttftP99Ms`, `throughputThreshold`, `ttftThresholdMs`, `scaledThreshold` |
| signed decimal (`+1.8`, `-12.3`) | `passMargin` (percent above or below `thresholdGbps`) |
| `true` or `false` | `nodeLocal`, `versionSatisfied`, `observationOnly` |
| `v` plus one to three numeric parts, optional `-alpha`, `-beta`, or `-rc` suffix (`v25.3.0-rc.1`) | `detectedVersion` |
| closed set | `skipReason` (below), `runtimeSource` (`delivered-artifact`, `recipe-supplied-runtime`, `cluster-capability`), `transport` (`default`, `net`, `nvls`), `fabric` (`efa`), `configuredPolicy` (every GPU allocation policy), `resolvedMode` (`device-plugin-extended-resource`, `dra-resource-claim`), `failReason` (`deadline-exceeded`), `resultSchema` (the versions a reader knows, today `1` and `2`) |

Codes are closed sets rather than a shape regex, because a kebab-case regex
would still pass an identifier like `customer-prod-cluster`. The `skipReason`
codes are:

`no-gpu-nodes`, `no-schedulable-gpu-nodes`, `nodes-busy`, `no-constraint`,
`component-not-in-recipe`, `no-validation-input`, `unsupported-target`,
`profile-lacks-variant`, `unsupported-service`, `unrecognized-platform`,
`no-gpu-backed-nodeset`, `no-verifiable-nodes`, `dra-driver-not-installed`,
`slurm-managed-gpus`, `simulated-nodes`, `no-metrics-backend`,
`superseded-by-cre`, `named-in-skip-checks`

`named-in-skip-checks` is the one code minted by a *caller* (`--skip-check`)
rather than a check.

The orchestrator records its own `skipReason` codes, and `failReason`; see
[Orchestrator reason codes](#orchestrator-reason-codes).

A new key (with its value validator) or `skipReason` code goes into the
allowlist, with a `redact.PolicyVersion` bump, in the same change that emits
it. No CTRF schema exists in `api/`, so the `pkg/validator/ctrf` godoc and this
page are the contract.

**What each check discloses.**

| Check | Keys |
|-------|------|
| `nccl-all-reduce-bw*` | `runtimeSource`, `transport`, `workerNodes`, `gpusInvolved`, `fabric`, `achievedGbps`, `thresholdGbps`, `tolerancePct`, `passMargin` |
| `nccl-cre-all-reduce-bw*` | `achievedGbps`, `thresholdGbps`, `tolerancePct`, `passMargin` |
| `gke-gpu-nic-topology` | `nodesValidated`, `nodesTotal` |
| `expected-resources` | `namespacesActive`, `namespacesExpected`, `draReady`, `draDesired`, `nodewrightComplete`, `nodewrightExpected`, and the RDMA gate's `nodesValidated`, `nodesTotal`, `nodesFailed`, `nodesSkipped` |
| `inference-perf` | `throughputTokPerSec`, `ttftP99Ms`, `throughputThreshold`, `scaledThreshold`, `ttftThresholdMs`, `gpusBenchmarked`, `gpusPerNode` |
| `secure-accelerator-access`, `inference-perf` | `configuredPolicy`, `resolvedMode`, `nodeLocal` |
| `dra-support` | `configuredPolicy` |
| `gpu-operator-version` | `detectedVersion`, `versionSatisfied` |
| `check-nvidia-smi` | `nodesValidated`, `nodesTotal`, `nodesFailed`, `nodesSkipped` |
| `secondary-network-attachment` | `nodesValidated`, `nodesTotal`, `nodesFailed`, `nodesSkipped`, counting networks |
| `cluster-autoscaling`, on every passing path | `observationOnly` |
| any check, on an in-pod skip | `skipReason` |
| any check, recorded by the orchestrator | `skipReason`, `failReason` |
| any check, on every result whose stamp write succeeded, whose logs the orchestrator read, and whose log the kubelet did not rotate past the stamp | `resultSchema`, stamped by the runner before the check starts |

- NCCL publishes `transport`, `workerNodes`, and `gpusInvolved` before the
  benchmark runs, so a failed run still records its scope. `fabric` appears
  only on `nccl-all-reduce-bw-net`, when it runs the baked-in EKS template.
  `tolerancePct` is the slack below `thresholdGbps` that still passes.
- `check-nvidia-smi` publishes all four counts on every exit once the GPU
  node list succeeds: no GPU nodes (all `0`), all cordoned, no free node,
  after verification, and when the deadline stops it early. Nodes it never
  reached are in no count, so the counts can sum to less than `nodesTotal`.
- `gke-gpu-nic-topology` publishes `nodesValidated` and `nodesTotal` on every
  exit once the node list succeeds, including an empty list and a
  `no-verifiable-nodes` skip. A failed node list publishes neither.
- `secondary-network-attachment` attaches each secondary network on one node,
  so its counts are counts of networks, not of nodes: `nodesTotal` is the
  number of networks the recipe ships, `nodesValidated` the networks whose
  probe passed, `nodesFailed` the networks that failed (a probe failure, a
  resource no node advertises, or only NotReady candidates), and
  `nodesSkipped` the networks skipped as busy or because every candidate is
  cordoned. It publishes them once every network has an outcome, on a pass, a
  failure, or a `nodes-busy` or `no-schedulable-gpu-nodes` skip. It publishes
  none when the recipe ships no network, the nodes are simulated, or the check
  fails before it has a verdict per network.
- `draReady` and `draDesired` come from the last observed DRA kubelet-plugin
  DaemonSet, and are absent if none was found. `nodewrightComplete` and
  `nodewrightExpected` are `0`/`0` when every Skyhook CR is suppressed.
- `configuredPolicy` is published before the policy is verified, so a mismatch
  still records it. `nodeLocal` is `true` when the mode was chosen for one node
  rather than from cluster-wide capability.

### NCCL benchmark runtime provenance

`nccl-all-reduce-bw*` results carry a `runtimeSource` code saying **which
artifact the bandwidth number describes**. Pass/fail still comes from the
bandwidth floor; provenance is a separate, closed-set label (#2297):

| `runtimeSource` | Meaning |
|---|---|
| `delivered-artifact` | The benchmark runtime was **derived from the `ClusterTrainingRuntime` the recipe ships** (`torch-distributed-tcpxo`, read from the live API). The number attests to the delivered wiring. |
| `recipe-supplied-runtime` | The recipe supplied the runtime itself via `nccl-benchmark-runtime(-ref)` (#1792) and owns its wiring. |
| `cluster-capability` | The validator's embedded fixture: proves the fabric can reach the floor, says nothing about what the recipe ships. |

The class is decided from the **recipe**, never from what happens to be
installed: a leaf is `delivered-artifact` only when its enabled
`kubeflow-trainer` componentRef both lists the `torch-distributed-tcpxo`
runtime manifest and records a `tcpxoInterfaces` override
(`validators/internal/gkenet.FabricRuntimeDelivered` — a mapping without the
artifact describes nothing, and a listed manifest without a recorded mapping,
which generation never produces, fails closed rather than downgrading to the
fixture). Today that is
`h100-gke-cos-training-kubeflow` alone — the other kubeflow leaves declare the
Trainer but ship no fabric runtime, and are `cluster-capability`. A
recipe-supplied runtime or an `nccl-benchmark-profile` combined with a
delivered one is rejected; the benchmark cannot have two owners of its runtime
or of its platform.

For a delivered artifact the performance validator, **before any cluster
mutation**, verifies recipe → deployed → cluster (the recipe's recorded mapping
must equal the deployed runtime's exactly and in order; every selected network
must exist, as a set comparison), then derives the benchmark runtime: the
shipped `node` PodTemplateSpec is copied **wholesale — metadata and spec** —
and only the paths in `benchmarkOwnedNodePaths` (worker `image`, `command`,
`args`, `resources`, `terminationMessagePolicy`, `readinessProbe`) are
re-applied from the MPI skeleton (the skeleton's worker sets no
`terminationMessagePolicy`, so that override clears a shipped value; its
`readinessProbe` on sshd port 22 is what the launcher's `dependsOn` waits on),
with volumes and mounts merged additively.
An override-path guard
fails the run if the derived template differs from the shipped one anywhere
else, and a baseline precondition covers every overridden path — the shipped
worker must set no `command`/`args` (an entrypoint would hide fabric
activation), must declare the NCCL fabric env, must request `nvidia.com/gpu`
— and only that — under both `resources.limits` and `resources.requests`,
with a quantity equal to the target nodes' per-node GPU count (checked at
apply time, where that count is known, so a deployed runtime whose GPU request
was removed or changed is failed rather than silently repaired by the
skeleton's), and must set no `terminationMessagePolicy` or `readinessProbe`; `image` is the one override with no precondition,
since the benchmark binary lives only in the fixture image and the fabric
plugin is mounted from the host.

The measurement runs under the **shipped** environment. The derived worker's
bootstrap exports the container's own `NCCL_*`/`CUDA_*`/`LD_LIBRARY_PATH` to
the ssh sessions mpirun opens instead of re-sourcing the host
`nccl-env-profile.sh` the capability fixture uses, and the launcher's
`-x NCCL_*`/`-x CUDA_*`/`-x LD_LIBRARY_PATH=` tuning exports are stripped
(`NCCL_DEBUG` is kept — log volume, not wiring). The object that is applied is
derived at apply time from the skeleton rendered with the run's real template
data, so placeholder types survive (`containers[].args` stay strings, which
Trainer's structural CRD requires; `numProcPerNode` stays an integer).

**Evidence carrier.** `runtimeSource` rides `Extra` and is emitted the moment
the class is decided — before the delivered path's live verification — so a run
that fails on a missing runtime or a mapping drift still records that it was a
`delivered-artifact` measurement. The audit record — sha256 of the normalized
shipped and applied worker templates, the paths at which they differ
(benchmark overrides plus stamped scheduling), and the inventory of shipped
paths inherited unchanged — is computed against the object as **stored** (read
back after the create, so admission defaulting is part of the digest) and
recorded only once the `TrainingRuntime` create succeeded, so a run that fails
before or at application publishes no record; after that point it is published
whether or not the measurement succeeds, twice: as a human-readable listing on stdout
(`--full` only), and as the bounded `TestResult.RuntimeProvenance` carrier (`##AICR-PROVENANCE## `
sentinel → `pkg/validator/job`), which **survives minimal redaction**. The
redaction policy for that carrier (`redact.boundRuntimeProvenance`, rule
`ctrf.tests.runtimeProvenance.bound`): both digests must be lowercase sha256
hex or the record is dropped; paths are template *keys* only and must match
the dotted key grammar; every **structural** segment must be a JSON field name
reachable from core/v1 `PodTemplateSpec` (`redact.ctrfPodTemplateFields`, an
exact set generated from `k8s.io/api` and pinned by
`TestPodTemplateFieldsMatchAPI`) or the path is dropped, so the carrier can
only describe the Kubernetes schema whether a non-schema key survived CRD
pruning or the sentinel line were forged; every named-list selector (`containers[node]`,
`volumes[x]`, `volumeMounts[x]`, `env[x]`) collapses to `[*]` unless it is an
`env` selector naming a variable in the **exact** fabric set
(`redact.ctrfFabricEnvNames`: the GPUDirect-TCPXO NCCL configuration the
shipped runtime declares, plus `CUDA_VISIBLE_DEVICES` and `LD_LIBRARY_PATH`),
which is kept because it is the evidence; a key under any **user-keyed map**
of the PodTemplateSpec API, wherever it sits (`redact.ctrfFreeKeyMaps`:
`labels`, `annotations`, `nodeSelector`, resource `limits`/`requests`,
`overhead`, `matchLabels`, CSI `volumeAttributes`, flexVolume `options`,
pod-certificate projection `userAnnotations`)
collapses to the map unless the **whole key** is in the exact vendor set
(`redact.ctrfVendorKeys`: `networking.gke.io/interfaces`,
`networking.gke.io/default-interface`, `devices.gke.io/container.tcpxo-daemon`,
`cloud.google.com/gke-accelerator`, `trainer.kubeflow.org/trainjob-ancestor-step`,
`nvidia.com/gpu`, `nvidia.com/gpu.present`, `node.kubernetes.io/instance-type`).
There is no prefix or domain rule anywhere in the policy: `NCCL_CUSTOMER_ACME_PROD`,
`networking.gke.io/customer-prod` and a sidecar's
`resources.limits.acme.internal/project-prod` are operator text and collapse
like any other name. So `metadata.annotations.networking.gke.io/interfaces`,
`spec.containers[*].env[NCCL_FASTRAK_IFNAME].value` and
`spec.containers[*].resources.limits.nvidia.com/gpu` are kept while an
operator's `spec.nodeSelector.my-org/pool` becomes `spec.nodeSelector`,
`spec.initContainers[setup].resources.limits.acme.internal/x` becomes
`spec.initContainers[*].resources.limits`, and
`spec.volumes[customer-cache].secret.secretName` becomes
`spec.volumes[*].secret.secretName`; lists are deduplicated, sorted and capped
at 1024 entries. Adding a variable or key to the shipped runtime that the
inventory should name means adding it to the corresponding set in the same
change. No value — network name, node name, env value — ever appears. Separately, two deployment checks cover GKE GPUDirect-TCPXO networking:
`gke-gpu-nic-networks` runs the census, readiness/binding, and runtime-wiring
arms over the Network CRs; `gke-gpu-nic-topology` is gated only on the recipe
declaring `gke-nccl-tcpxo` and reads node `nic-info` annotations to catch a
gVNIC-displaced GPU NIC. A base `h100-gke-cos-training` recipe (TCPXO, no
runtime) still runs the census + readiness + topology checks.

**Mounted data:** `/data/snapshot/snapshot.yaml`, `/data/validation/validation.yaml`
(override via `AICR_SNAPSHOT_PATH`, `AICR_VALIDATION_PATH`).

**Environment** (set by the Job deployer; the catalog entry's `env` values are
appended after these):

| Variable | Purpose |
|----------|---------|
| `AICR_NAMESPACE` | Validation namespace (fallback) |
| `AICR_CHECK_TIMEOUT` | Go-duration timeout for the check; honored by `ctx.Ctx`. Falls back to `defaults.CheckExecutionTimeout` if unset or malformed (logged WARN). |
| `AICR_VALIDATOR_IMAGE_REGISTRY` | Override the image registry prefix (CLI passes through to inner workloads). |
| `AICR_VALIDATOR_IMAGE_TAG` | Override the resolved tag when the binary's stamped commit has no published image (e.g. `edge` or `sha-<commit>`). See [Validator image tags](#validator-image-tags). Forwarded to inner workloads (including `aiperf-bench`). |
| `AICR_NODE_SELECTOR` | Comma-separated `key=value`; read via `ctx.NodeSelector` |
| `AICR_TOLERATIONS` | Comma-separated `key=value:effect`; read via `ctx.Tolerations` |
| `AICR_RESULT_NONCE` | Random per-Job value `validators.Run` echoes in its result stamp and unsets before the check runs. A catalog entry cannot set it. A validator not built on `validators.Run` must keep it from the processes it starts, or their relayed output can carry a stamp the orchestrator trusts. See [Stdout sentinels](#stdout-sentinels). |

**Forwarded from the orchestrator's shell.** These variables are read from the
environment of the process running `aicr validate` and forwarded only to the
listed checks (`buildEnv` in `pkg/validator/v1/job_plan_internal.go`). A
catalog entry's `env` value for any of these names is dropped, so they cannot
be set from the catalog or a `--data` overlay:

| Variable | Forwarded to | Purpose |
|----------|--------------|---------|
| `HF_TOKEN` | `inference-perf` | Hugging Face token for model downloads; see [`inference-perf`](#inference-perf-model-concurrency-and-weights-cache). |
| `AICR_RUNAI_PROJECT_NAMESPACE` | `gang-scheduling` | The Run:ai Project namespace (`runai-<project>`) the gang test pods run in when the recipe declares `runai-cluster`. Required there: the check fails with `ErrCodeInvalidRequest` when it is unset, when the namespace does not exist, or when it carries no `runai/queue` label (so it is not a Project namespace). Ignored on every other recipe. The constant is `defaults.EnvRunaiProjectNamespace`. |
| `AICR_SERVICE_METRICS_QUERY_URL` | `ai-service-metrics` | Base URL of the Prometheus query API the check reads instead of NKTP's `otel-lgtm` (the upstream `-service-metrics-query-url` flag); the check appends `/api/v1/query`. It applies whatever the recipe, so a recipe without `nktp` runs instead of skipping. A value that is not an `http` or `https` base URL, or that carries credentials, fails the run with `ErrCodeInvalidRequest` before the cluster is prepared when the run would deploy this check (`Validator.preflightForwardedEnv`), and `BuildJobPlan` repeats the check, so it never reaches a Job spec (`ParseServiceMetricsQueryURL` in `pkg/validator/v1`). The constant is `defaults.EnvServiceMetricsQueryURL`. |
| `AICR_SANDBOX_RUNTIME_CLASS` | `workload-sandboxing` | Names the sandboxed `RuntimeClass` to test instead of auto-detecting one by the gVisor/Kata keywords (the upstream `-sandbox-runtime-class` flag); a name the cluster has no class for fails the check with `ErrCodeInvalidRequest`. |
| `AICR_SANDBOX_PROBE_IMAGE` | `workload-sandboxing` | Replaces the vanilla probe image (`docker.io/library/ubuntu:22.04`, not rewritten by `AICR_VALIDATOR_IMAGE_REGISTRY`) with a full reference for mirrors; the image must provide a POSIX `/bin/sh`, `uname`, `cat`, `ls`, `wc`, `head`, `awk` and `tr` for the probe script; the probe pods carry the `--image-pull-secret` Secrets copied into the per-run namespace, as every probe pod in this package does. |
| `AICR_INFERENCE_PERF_NO_CLEANUP` | `inference-perf` | When true (`strconv.ParseBool`), leaves the per-run namespace in place for inspection; forwarded as `1`. |
| `AICR_REQUIRE_SCOPED_INFERENCE_GATEWAY` | `inference-gateway` | When truthy, the check fails if the gateway is open to the internet. What is assessed follows the declared `dataPlane`, not whether the controller runs a Service: with `service-endpoints` (the default), the proxy `LoadBalancer`'s `spec.loadBalancerSourceRanges` is empty or includes an any-source CIDR (`0.0.0.0/0` or `::/0`); with `gateway-address`, Service source ranges are not read at all, and the check fails when a Gateway status address is public, or is a `Hostname` or an unspecified address (`0.0.0.0`, `::`) the check cannot classify (a Gateway with no `status.addresses` at all fails the data-plane step in every mode, before exposure is assessed). Default (unset): the open exposure is recorded and warned but the check still passes. Which gateway is assessed, and how, comes from the recipe's inference gateway profile (`pkg/validator/v1.ResolveInputInferenceGatewayProfile`; see [Declaring the inference gateway](../integrator/data-extension.md#declaring-the-inference-gateway)). |
| `AICR_NCCL_RUNTIME_IMAGE` | `nccl-all-reduce-bw`, `nccl-all-reduce-bw-net`, `nccl-all-reduce-bw-nvls` | Overrides the NCCL launcher/worker image baked into the per-platform TrainingRuntime templates; a malformed reference fails closed in the pod. |
| `AICR_DRIVER_RUNTIME_IMAGE` | `driver-runtime-management` | Replaces the vanilla probe image (`docker.io/library/ubuntu:22.04`, not rewritten by `AICR_VALIDATOR_IMAGE_REGISTRY`) with a full reference for mirrors; the image must ship no accelerator driver or tools (finding them inside is what the check proves) and must provide a POSIX `/bin/sh`, `head` and `tr` for the probe script. |

**RBAC.** The engine creates a per-run ServiceAccount and
ClusterRoleBinding named `aicr-validator-<runID>`. Per-run naming
prevents concurrent runs from clobbering each other's RBAC. External
tooling selects by label `app.kubernetes.io/name=aicr-validator`, not
literal name.

`validator.WithServiceAccountName` (CLI `--validator-service-account-name`,
facade `WithValidatorServiceAccountName`) replaces that with an
administrator-provisioned ServiceAccount. The run then skips
`ensureNamespace`, `EnsureRBAC`, `rollbackRBAC`, and `CleanupRBAC`, and
`prepareCluster` calls `job.VerifyServiceAccount` instead: a Get, then a `SubjectAccessReview`
for verb, group, and resource `*` at cluster scope, which a binding to
`cluster-admin`, or any rule granting `*` for verb, group, and resource,
satisfies. RBAC matches a requested `*` only against a literal `*`, so a role
that lists its verbs fails the review even when it covers everything the
validators use. It fails closed on a missing
ServiceAccount, on one that disables token automount (the validator pod spec
does not override it), on a denied review, and on a caller that may not
create the review. A validator running with less than it needs can read its
own `Forbidden` as the refusal a negative check expects, so an unverified
identity is not run. The Job's `serviceAccountName` comes from
`job.Config.ServiceAccountName`, defaulting to the per-run name. See
[Running under a pre-provisioned ServiceAccount](../user/validation.md#running-under-a-pre-provisioned-serviceaccount)
for the manifests and the caller's permissions.

**Image-pull policy** is computed by `v1.ImagePullPolicy(image,
imageTagOverride)` in `pkg/validator/v1/job_plan.go`:
side-loaded (`ko.local/*`, `kind.local/*`) → `Never`;
digest-pinned (`name@sha256:…`) → `IfNotPresent`;
`AICR_VALIDATOR_IMAGE_TAG` set or `:latest` suffix → `Always`;
otherwise → `IfNotPresent`. Both the outer validator Job and any
inner workload Job share this helper so policy cannot drift.

### Validator image tags

The catalog declares every validator image as `…:latest`;
`catalog.ResolveImage` (`pkg/validator/catalog/catalog.go`) rewrites that
tag at runtime so the validators match the `aicr` binary that launched
them:

1. **Stamped build** — the binary's version + commit resolve the tag.
   `ResolveImage` checks the version first: a **release** build → that
   release's version tag (`:vX.Y.Z`, or `:vX.Y.Z-rc…` for a pre-release);
   otherwise a dev/`main` build →
   `:sha-<commit>`, the immutable per-commit image CI publishes for `main`
   pushes (only — see the caveat below the table).
2. **`AICR_VALIDATOR_IMAGE_TAG` set** — overrides step 1 for *all* catalog
   images uniformly, including the inner `aiperf-bench` runner the
   `performance` validator launches (so both must exist at that tag).
   It does not retag the Dynamo runtime images (`vllm-runtime`,
   `dynamo-frontend`) the inference-perf workload runs, nor the
   `vllm-runtime` image the dynamo-snapshot-restore check runs. Those take the
   recipe's `dynamo-platform` chart version, so they match the deployed
   operator even when an overlay or `--data` overrides the chart pin. When
   the recipe's ref carries no version they fall back to
   `defaults.DynamoRuntimeImageTag`, which `make check-dynamo-runtime-image`
   holds equal to the registry's `dynamo-platform` pin. They resolve through
   `catalog.ApplyRegistryOverride`, so `AICR_VALIDATOR_IMAGE_REGISTRY` still
   redirects them.

What CI publishes:

| Trigger | Tags built (`on-push.yaml` / `on-tag.yaml`) |
|---------|----------------------------------------------|
| Push to `main`, not docs-only | `:sha-<full-commit>` (immutable) **and** `:edge` (moving → latest validator-image build) |
| Stable release `vX.Y.Z` | `:vX.Y.Z` **and** `:latest` |
| Pre-release `vX.Y.Z-rc…` | `:vX.Y.Z-rc…` only — **not** `:latest` |

`on-push.yaml` runs **only on `main`** and is skipped when a push touches
*only* docs (`paths-ignore: **.md`, `docs/**`, `LICENSE`). So no
`:sha-<commit>` is built — and `:edge` is not advanced — for a docs-only
`main` commit, nor for any feature-branch / PR commit (the build job is
gated to `refs/heads/main`). `:edge` therefore tracks the last `main`
commit that ran the image build, *not necessarily* HEAD, and
`sha-$(git rev-parse origin/main)` can 404 right after a docs-only merge.
Confirm the tag exists (see below) and fall back to `:edge` or the last
published SHA.

**`:latest` is the last _stable_ release, never `main`.** The on-tag workflow
first builds every validator architecture under one run-unique candidate tag,
resolves one authoritative digest map, and scans both platforms and attests
those exact digests. Only then may version aliases move; a stable release
verifies all eight version aliases before it starts updating any `:latest`
alias. A pre-release promotes its version alias but never `:latest`, so a
validator change merged to `main` after the last stable release is absent from
`:latest` until the next one. Running
`AICR_VALIDATOR_IMAGE_TAG=latest` against a `main`-tracking recipe can
therefore silently run *older* validator behavior — e.g. a
`performance.constraints` pin such as `inference-model` /
`inference-concurrency-per-gpu` / `nccl-benchmark-profile` is only honored
by a validator new enough to read it; an older `:latest` validator ignores
the pin and runs its compiled default, which can surface as a misleading
result (for `nccl-benchmark-profile`, a silent skip) rather than a clear
version error.

The eight GHCR alias updates cannot be atomic across repositories. Promotion
performs an all-images, read-only preflight before its first write and accepts
each `:latest` only at that image's immediate-prior or current-candidate
digest. It also rejects an out-of-order stable release when the same or a newer
stable version is already public. If a later registry write fails, re-running
the failed workflow jobs with the same candidate converges the remaining
aliases without overwriting a conflicting version. Candidate tags are retained
for that recovery and for audit; cleanup is intentionally deferred to a
separate retention design.

**To run the validator built on `main`** (e.g. testing a recipe whose pins
are not yet in a release), point at `:edge` or a published `main` commit —
*not* `:latest`:

```shell
# Moving tag — latest main validator-image build:
AICR_VALIDATOR_IMAGE_TAG=edge aicr validate -r recipe.yaml -s snapshot.yaml --phase performance

# Immutable pin (reproducible) — use a published main commit, not blindly HEAD
# (a docs-only HEAD has no image; verify with the registry check below):
SHA="0123456789abcdef0123456789abcdef01234567"  # replace with the full SHA of a published main commit
AICR_VALIDATOR_IMAGE_TAG="sha-${SHA}" aicr validate -r recipe.yaml -s snapshot.yaml --phase performance
```

**Not when emitting evidence.** `aicr validate --emit-attestation` fails
closed on a mutable tag for any image it lists without both a recorded
digest and platform, such as the image of a check whose pod could not be
read. So the `:edge` form above
can be rejected there and the `:sha-<commit>` form is accepted. See
[Validator image provenance](evidence-publishing.md#validator-image-provenance).
Drop the override for an evidence run, or pass
`--allow-mutable-validator-tags` if the evidence is disposable.

A bare `go build` stamps `commit: unknown`, so step 1 can't resolve a
`:sha-<commit>` tag and the override is required. `make build` stamps the
commit — but CI publishes `:sha-<commit>` images **only for `main`** (the
build job is gated to `refs/heads/main`), so auto-resolution works only
when you build from a `main` commit whose image exists. Any feature-branch,
fork, or PR build (pushed or not) stamps a SHA with **no** published image
and still needs `AICR_VALIDATOR_IMAGE_TAG=edge` (or a published `main`
SHA) — `:edge` is the closest tag to your branch.

Find or trace the `main` tag against GitHub Container Registry (GHCR) —
public read:

```shell
REPO=nvidia/aicr-validators/performance
SHA=$(git rev-parse origin/main)
TOKEN=$(curl -s "https://ghcr.io/token?scope=repository:${REPO}:pull" | jq -r .token)

# Does the image for this main commit exist? (200 = yes)
curl -s -o /dev/null -w '%{http_code}\n' -H "Authorization: Bearer $TOKEN" \
  -H 'Accept: application/vnd.oci.image.index.v1+json' \
  "https://ghcr.io/v2/${REPO}/manifests/sha-${SHA}"
```

To go the other way — which commit built a given image — read the OCI
labels baked in by CI: `org.opencontainers.image.revision=<commit>` and
`org.opencontainers.image.version=main-<commit>`.

### `validators.Context` API

`LoadContext()` builds it from the container environment and returns
the only struct a `CheckFunc` ever sees:

```go
type Context struct {
    Ctx             context.Context
    Cancel          context.CancelFunc
    Clientset       kubernetes.Interface
    RESTConfig      *rest.Config
    DynamicClient   dynamic.Interface
    Snapshot        *snapshotter.Snapshot
    ValidationInput *v1.ValidationInput
    Namespace       string
    NodeSelector    map[string]string   // nil = use defaults
    Tolerations     []corev1.Toleration // nil = use defaults
}
```

`ctx.Timeout(d)` returns a child context with a shorter deadline.
`validators.Run(map)` is the container entry point; it dispatches by
`os.Args[1]`, maps `Skip` → exit 2, errors → exit 1, nil → exit 0. A check
interrupted by SIGTERM exits 3 instead, regardless of its result, and a
check function that panics exits 4.

**Scheduling overrides.** When creating inner workloads, check
`ctx.NodeSelector` and `ctx.Tolerations` before applying hardcoded
platform selectors. `nodeName` pinning (e.g. nvidia-smi, DRA
isolation) bypasses the scheduler and should not apply
`ctx.NodeSelector`.

### Cancellation and cleanup lifecycle

Checks must honor `ctx.Ctx.Done()` in waits, loops and I/O. `LoadContext` subscribes
to SIGTERM and retains the existing `AICR_CHECK_TIMEOUT` deadline. Always call
`ctx.Cancel()`; it stops signal delivery, cancels the timeout and joins the signal
watcher, including on normal completion. When the SIGTERM cause is observed after
the check returns, the runner writes `terminated by SIGTERM before the check
completed` (with any check error), bounded by `TerminationLogMaxSize`, and exits
`3` (CTRF `other`, indeterminate). A nil or skip result cannot turn that
interruption into a pass. Normal pass/fail/skip exits remain `0`/`1`/`2`.

Deferred cluster cleanup must use a **fresh, timeout-bounded context**, not the
canceled check context, and should leave time to flush the termination message
inside the pod's **60s** termination grace: the 30s cleanup grace
(`ValidatorCleanupGrace`) plus a 30s result flush margin
(`ValidatorResultFlushMargin`). A cleanup wait that may outlive the deadline but
must stop on SIGTERM watches `validators.SignalContext(ctx.Ctx)`, which only
SIGTERM cancels, since after a deadline the check context's error stays
`DeadlineExceeded`. The cleanup audit found the existing cleanup
helpers already detach from the check context. `K8sCleanupTimeout` and
`PreflightCleanupTimeout` each consume at most the 30s cleanup grace, leaving the
flush margin intact. Other paths are not guaranteed to complete within grace:
`cleanupNCCLResources` additionally allows a 5m namespace termination wait,
`deleteTrainer` has per-resource 30s attempts and retries, inference's nested
AIPerf/workload cleanups can consume sequential 30s windows, and CRE's
`teardownCRECertification` allows 10m. These existing paths may be SIGKILLed
before cleanup returns or the termination message is written. Their bounds are
not changed here. SIGKILL, OOM and crashes cannot run defers; the orphaned
per-run resources those paths leave are reclaimed by `aicr sweep` (see
[Sweeping orphaned per-run resources](#sweeping-orphaned-per-run-resources-aicr-sweep)).

A scale scenario adds one step to this path, because it is the one phase that
creates load outside the Job. `Validator.reclaimScaleLoad` runs from the
`afterTermination` hook of the shared per-entry Job loop. That hook is gated
on cleanup being enabled and the context still being live, so on an interrupt
it does not run at all: the `onInterrupt` hook performs the same reclaim
instead when cleanup is enabled. The reclaim takes a **fresh detached
budget** of its own rather than the one the hook was handed, because the wait
for the runner to leave its termination grace may consume that budget
entirely, and a reclaim given a dead context deletes nothing — the one
outcome an interrupted destructive run must not have.
An interrupted destructive run still owes the operator a reading of what it
left. The reading is recorded on the scenario's
`scale.cleanup`, in the states listed earlier on this page, with a bounded
`residue` list. A read that failed is `unreadable`, never `clean`. Scenarios after the interrupt are reported as not
run, and the partial report is persisted on its own context so it survives the
cancellation. The check inside the pod deletes its own load too, bounded by
`defaults.ScaleInPodCleanupTimeout` within the termination grace, but the
orchestrator's inventory is the authoritative one and a SIGKILLed check
deleted nothing.

The Job's `activeDeadlineSeconds` is the catalog timeout plus
`ValidatorJobDeadlineHeadroom` (3m = `ValidatorStartupGrace` 2m +
`ValidatorCleanupGrace` 30s + `ValidatorResultFlushMargin` 30s), and
`AICR_CHECK_TIMEOUT` stays the bare catalog timeout, so the check's own context
expires first and a pod that started as late as the startup grace still runs its
deferred cleanup before the Job deadline. The orchestrator waits
`v1.WaitEnvelopeFor(timeout)` from the Job's start: the Job deadline plus
`ValidatorTerminationGracePeriod` (60s) plus `ValidatorTerminationWaitMargin`
(5s). While it waits, `pod.ObserveJobPods` remembers the last pod whose validator
container terminated, so `ExtractResult` can report the check's own exit code and
termination message after the Job controller deletes the pod at the deadline
(the verdict stays `failed`; the message gains `check reported: …`). The
arithmetic is pinned in `pkg/defaults/timeouts_test.go` and
`pkg/validator/catalog/catalog_test.go`; see ADR 002 for the table. Two
results of that arithmetic are published limits for callers that run
`aicr validate` in a Job: `ValidateJobDeploymentDeadline` (70m, the
`activeDeadlineSeconds` of a caller's Job running `--phase deployment` with
`--snapshot`) and `ValidateJobTerminationGrace` (155s), documented
in [Running `aicr validate` in a Kubernetes Job](../user/validation.md#running-aicr-validate-in-a-kubernetes-job).
Raising either is a deliberate change to that page.

The client facade's `ValidationOperationTimeout` cap (75m) covers a check only
while its catalog timeout `c` satisfies `c + 9m05s < 75m`, that is
`c < 65m55s`: the envelope (`c` + 4m05s) plus the 30s result capture, the 90s
pod termination wait and, when the wait failed or the check's pod was killed,
the 3m workload-namespace cleanup described below. The embedded catalog's longest check (65m) fits. The
75m is a total budget shared with snapshot and setup work and any earlier
checks in the same run, so `c < 65m55s` is a necessary per-check condition, not
a guarantee the check fits in the remaining budget. A `--data` catalog override
above that ceiling, run through the facade without its own deadline, can reach
the facade cap during the workload-namespace cleanup of an abandoned or killed check: the
check's verdict is already recorded, but the cleanup is cut short and the run
ends with a deadline error. With `c` of 68m55s or more, the cap can expire
before the check's verdict is recorded at all.

When the wait for a check's Job fails without cancellation (a timeout, or an
API connection lost mid-run), the orchestrator records what it can read of the
check: `other` with the wait cause, unless the validator container had already
terminated, in which case the check keeps the verdict of that exit code. It then
deletes the Job and waits for the pod to terminate. The check's pod dies with
the Job, so a check that runs its workload in a namespace of its own never gets
to delete it, and the orchestrator does, within
`ValidatorWorkloadNamespaceCleanupTimeout` (3m). It deletes a namespace only
when all of these hold:

- it carries `aicr.run/run-id=<run-id>`;
- it carries the ownership labels `inference-perf` and the
  `nccl-all-reduce-bw*` checks stamp on the namespace they create
  (`app.kubernetes.io/managed-by=aicr-validator` and
  `app.kubernetes.io/component` of `inference-perf` or `nccl-perf`);
- its name is one those checks derive for the run
  (`aicr-inference-perf-<h>` or `aicr-nccl-perf-<variant>-<h>`, where `<h>`
  is the first 4 bytes of the run ID's SHA-256 in hex; see
  `pkg/validator/v1.IsRunWorkloadNamespace`).

A namespace that carries the labels but not such a name is left in place and
named in the check's message. Each delete is pinned to the listed UID, and
transient API failures are retried within the 3m. The step does not run with
`--no-cleanup` or on the interrupted (canceled) paths; the namespaces then stay,
and the check's message says nothing about them.

The same cleanup runs when the wait succeeds but the Job ended `Failed`
because its pod was killed rather than exiting on its own, since the check's
teardown never ran then either. The orchestrator classifies the pod it already
read to record the check's result, with no further API call, and only when the
cleanup could run (no `--no-cleanup`, no cancellation, namespace not retained).
It treats the pod as killed when any of these hold:

- it is confirmed that no terminated validator container is recorded (no pod
  remains, or its node was lost before the kubelet reported an exit);
- the validator container was `OOMKilled` or exited with code 137 (SIGKILL);
- the pod was `Evicted`.

A check that exited non-zero on its own, a SIGTERM included, is left to clean
up after itself, and a `Complete` Job never triggers the step. A
`DisruptionTarget=True` condition is not a kill signal: it can linger on a pod
whose disruption never happened, so the recorded exit decides. When the pod
lookup failed, so the pod's fate is unknown, nothing is deleted: the run logs
a warning naming the check and leaves the namespaces in place. When
`AICR_INFERENCE_PERF_NO_CLEANUP` keeps the `inference-perf` workload for
inspection, its namespace is created without the run-ID label, so no abandoned
or killed check in the same run deletes it.

The outcome is appended to the check's CTRF message, whatever its status, and
never changes the status. A refused List, Delete or Watch appends
`workload namespace cleanup failed: <cause>`, naming the namespaces still
present when they could be listed. Deletions that were accepted but outlast
the 3m append
`workload namespace deletion requested but still terminating after 3m0s: <names>`;
the apiserver finishes them on its own.

The identity running `aicr validate` needs `list`, `watch` and `delete` on
namespaces for this step. A caller holding only the Role documented for
`--validator-service-account-name` does not have them. There the List is
refused first with `Forbidden`, so nothing is deleted and no namespace can be
named: the namespaces stay until someone deletes them, and the abandoned or
killed check's message ends with
`workload namespace cleanup failed: <cause>`. When even the pod lookup fails
after a failed wait, the message says
`validator pod could not be read: <cause>` rather than claiming the pod never
reached running state.

On operator cancellation, the orchestrator uses one fresh 30s deadline for the
in-flight Job's result capture, deletion and partial CTRF persistence, in that
order, followed by the pod-termination wait. It does **not** start a fresh 90s
pod wait. Instead, the wait keeps that shared deadline but always extends to at
least the Job deletion time plus the pod's 60s termination grace
(`ValidatorTerminationGracePeriod`) plus a 5s delivery margin
(`ValidatorTerminationWaitMargin`). This keeps per-run RBAC alive for the pod's
full SIGTERM grace, so a cooperative check can finish its in-grace cleanup. The
wait still ends as soon as the Job's pods are terminal or gone. This applies on
every interrupted path that deletes a Job: the in-flight check, an apply whose
response was lost, and cancellation during the normal post-deletion wait.
Per-run RBAC/data teardown keeps its separate 30s deadline. Total cleanup is
typically about 65s, and about 125s plus normal overhead in the worst case
(capture/deletion/persistence, then the pod's grace, then RBAC/data teardown).
If privileged RBAC
revocation also fails, both `ValidatePhase` and `ValidatePhases` return
`ErrCodeInternal` with joined cancellation and cleanup causes and an explicit
warning that the cluster-admin binding may be orphaned. A timeout
(`ErrCodeTimeout`) with a failed revocation is escalated the same way, since a
possibly orphaned binding outranks why the run stopped. That timeout comes only
from a deadline on the run's context, such as `ValidateState`'s default
75-minute cap; `aicr validate` sets no run deadline, so the CLI never reaches
this case. Ordinary cancellation or timeout with successful privileged cleanup
remains `ErrCodeCanceled` or `ErrCodeTimeout`; other existing error precedence
is unchanged. Resource deletion and ConfigMap persistence
remain best effort; a partial report is still returned when persistence fails.
Unstarted checks in the current phase are `skipped` with
`not run: validation canceled`; a deadline instead says `not run: validation timed out`.
The interrupted phase cannot be passed, and later phases are not started.
The report enforces this as well as `PhaseResult.Status`. When no entry already
blocks it (cancellation between checks, between phases, or during the final
report write), `interruptedPhase` adds a synthetic `validation-interrupted`
entry with status `other`. The persisted, merged and `--output` CTRF summary
therefore never reads as passing. Cancellation observed between phases records
the next phase as interrupted rather than dropping it. Without cancellation,
result capture, Job deletion and the final report write keep the caller's
context (the CLI leaves it uncapped). The detached 30s budget applies only once
cancellation is observed, and timeout/infra capture keeps its own fresh 30s
window.

`Validator.ValidatePhases` and `Client.ValidateState` return **both** partial
results and the interruption or privileged-cleanup error. Consumers must inspect
both. The CLI observes first cancellation at validation entry and records a
125s aggregate deadline (`validationCancellationBudget`), derived from the phase
cleanup window, the pod's grace plus margin, and the per-run cleanup window;
normal validation time does not consume it. Partial CTRF output gets only the
remaining time, capped by its existing 30s I/O allowance, with no renewed
window. An exhausted budget leaves the in-memory results and original error
intact. The budget is checked before the output writer is created, never after,
because creating a file output truncates it. Partial output is written only for
an interruption (`ErrCodeCanceled`, or the combined cancellation-plus-revocation
failure). Any other error that comes with results returns without output, as
before. Context deadlines bound cooperative I/O, not arbitrary blocking
file/stdout writes. Ordinary cancellation before the last phase completed exits `9`;
the combined privileged cleanup failure exits `8`, regardless of
`--fail-on-error`. A signal that arrives after the last phase completed
(including during the final per-run teardown, after which `ValidateState`
succeeds) takes the normal completion path, which can exit `0` or `8`, or fail
in evidence handling. Neither interruption path renders,
signs or pushes evidence. A second SIGINT/SIGTERM force-terminates the CLI and
may cut cleanup or blocked output short. `--no-cleanup` still leaves resources
for inspection.

#### Sweeping orphaned per-run resources (`aicr sweep`)

The cooperative paths above cannot run on SIGKILL, OOM or node loss, and
`--no-cleanup` skips them deliberately. The orphans those paths leave are
reclaimed by `aicr sweep`, the label-based sweeper in `pkg/validator/sweep`
(CLI reference: [`aicr sweep`](../user/cli-reference.md#aicr-sweep)). It
selects, per family, by label AND shape: the `aicr.run/gpu-test-run` test
namespaces (name must reconstruct from the label value's hex token), the
gang-scheduling pods and PodGroups in Run:ai Project namespaces (objects only;
the Project namespace is never touched), the scale load namespaces a scale
scenario's generated load lives in, and the validation namespace's
run-scoped RBAC and ConfigMaps, including the per-run cluster-admin
ClusterRoleBinding. For the run-scoped families the shape half is the exact
name the producer writes for the label's run ID: the data ConfigMaps
(`defaults.SnapshotConfigMapPrefix` / `defaults.ValidationConfigMapPrefix` +
run ID) and the four per-phase CTRF reports (`ctrf.ConfigMapName` over
`v1.ReportingPhases`, which includes `scale` although it is never part of a
default run — a phase left out is a ConfigMap nothing reclaims), the
snapshot agent's namespaced objects (the bare run ID or a name ending in
`-<run-id>` — its prefix is caller-configurable), and its ClusterRole and
ClusterRoleBinding (exactly `defaults.AgentClusterRoleName` + `-` + run ID).
A candidate must be older than the age floor
(`defaults.ValidationSweepMinAge`, 2h — above `ValidationOperationTimeout` and
every embedded catalog wait envelope, pinned in `pkg/defaults/timeouts_test.go`
and `pkg/validator/catalog/catalog_test.go`; a `--data` catalog that raises a
check's `timeout` keeps the default unless `v1.WaitEnvelopeFor` of that
timeout, i.e. the timeout plus 4m5s, exceeds it, and then needs an
`--older-than` above that envelope) and pass a liveness guard: below the
default floor, no non-terminal pods in a test namespace, and no validator Job
carrying the run's
`aicr.run/run-id` label in any namespace for run-scoped objects (a run started
with `-n another-ns` still owns cluster-scoped agent RBAC). The namespace pod
guard applies only below the floor: at or above it an aged namespace cannot
belong to a live check, and the workloads a killed run leaks never go
terminal (a RestartPolicyAlways Deployment's pods keep Running, gang members
the scheduler holds Pending), so the namespace is deleted with its pods. Run:ai
gang residue follows the same rule: below the floor a residue pod or PodGroup
is kept while any gang pod of its run token is non-terminal.

A scale load namespace (`v1.ScaleLoadNamespacePrefix`) is selected more
strictly than the families above and guarded differently. It is a candidate
only when it carries the **complete** scale ownership label set
(`labels.Name=aicr`, `labels.ManagedBy=aicr-validator`,
`labels.Component=scale-load`, `labels.RunID`, a well-shaped
`labels.GPUTestRun` token and `labels.ScaleCheck`) **and** its name
reconstructs from the run ID and the check hash those labels carry
(`v1.IsScaleLoadNamespaceForCheckHash`). A namespace that merely copied the
labels onto a name of another shape, or kept the name while dropping a label,
is kept. The pod guard cannot stand in for the settle observation here,
because a scale load namespace may legitimately hold no pods at all, so it is
also guarded the way a run-scoped object is: kept, alone among namespaces,
while a validator Job carrying its run ID exists — and held through the
settle observation below. Every other check namespace keeps the
age-and-pods guard alone; the deployment probe stamps a run ID on its
namespace too, and a finished Job still inside its TTL would otherwise pin
the residue the sweep exists to reclaim.
With `--older-than` below `defaults.ValidationSweepMinAge` the pod guard
applies to it like any other candidate, so a namespace whose load is live
pods is kept. That load may be generated API objects the guard cannot see,
which is why the settle observation, not the pod guard, is what protects it.

The floor bounds a
test namespace's life, not a whole `aicr validate` — the CLI uncaps the
facade timeout, so an all-phase run can outlive 2h. And Job existence is a
point-in-time signal: with cleanup on, the validator deletes each Job right
after its check — a foreground delete, so the Job stays visible, with a
deletion timestamp, while its pods terminate — and the next check's Job
appears only after the remaining pod-termination wait, the up to 3m
workload-namespace cleanup that follows a check whose wait failed or whose
pod was killed and,
between phases, the result ConfigMap write, the node lookup, the
dependency-affinity scan and the Job apply, so a live run can show no Job at all. `Execute` therefore re-plans
against current cluster state before deleting and, while run-scoped
candidates remain, lists the run-labeled Jobs and watches from the list's
ResourceVersion for the settle window
(`defaults.ValidationSweepSettleWindow`, ~5m30s — a conservative margin over
the usual between-checks gap; that gap has no proven bound, since not all of
the work in it is budgeted) for a Job to appear; a run that reappears keeps
all of its objects, and a run suspended
while idle between checks for longer than the window cannot be told from a
dead one. The observation fails closed: an apiserver watch outlasts the
window by far, so a watch that ends early (a closed channel or an error
event) aborts the apply with `ErrCodeUnavailable` and nothing is deleted.
And because the wait sits between the re-plan's reads and the deletes,
`Execute` re-plans once more after it, re-applying every guard against
current state. Deletes are pinned with
`Preconditions{UID}`; a NotFound means the object was already gone, and a
Conflict — the delete was refused, which does not by itself prove the object
was replaced — leaves it alone with a skipped status, so a re-run is safe.
Terminating namespaces are reported with their
remaining finalizers and never force-stripped. The facade entry points are
`Client.PlanValidationSweep` (read-only) and `Client.ApplyValidationSweep`
(re-plans with the plan's namespace and floor before AND after the settle
observation, then deletes only the intersection — so a stale or tampered
report cannot
widen the deletion set; a report `PlanValidationSweep` did not produce is
rejected outright).

### `PodLifecycle` helper

For checks that deploy a single test pod (training NCCL, conformance
DRA isolation, nvidia-smi probes), use `validators/helper/pod.go`
rather than reimplementing watch/cleanup:

```go
lc := &helper.PodLifecycle{Clientset: ctx.Clientset, Namespace: ctx.Namespace}
pod, err := lc.CreatePodFromTemplate(ctx.Ctx, "testdata/probe.yaml.tmpl", subs)
if err != nil { return errors.Wrap(...) }
defer func() { _ = lc.CleanupPod(context.Background(), pod) }() // deferred cleanup uses fresh ctx

if err := lc.WaitForPodSuccess(ctx.Ctx, pod, defaults.PodWaitTimeout); err != nil {
    logs, _ := lc.GetPodLogs(context.Background(), pod)
    return errors.WrapWithContext(errors.ErrCodeInternal, "probe failed", err,
        map[string]any{"logs": logs})
}
```

`WaitForPodSuccess`/`WaitForPodRunning` use the watch API
(`pkg/k8s/pod`) — no polling, no sleep loops. The cleanup goroutine
must use `context.Background()` because the parent is canceled on
return; this is one of the two CLAUDE.md-sanctioned uses of `Background()`.

### Pre-flight gates are fail-closed

`pkg/validator/validator.go::checkReadiness` evaluates the recipe's
top-level `constraints` plus any `validation.readiness.constraints`
*before* any phase runs (a `--phase scale` run skips it). A parse error or a failing constraint returns
`ErrCodeInvalidRequest` and aborts the entire run. **Do not** `slog.Warn; continue` on an evaluator
error — that masquerades a broken validation YAML as a passing
constraint, which is an explicit anti-pattern in CLAUDE.md.

The `dependencyAffinity` pre-flight (validator catalog entries
declaring a required dependency) follows the same rule.

### Node-scoped checks: cordoned GPU nodes

A cordon (`Node.Spec.Unschedulable`) means "do not schedule new pods,"
not "exclude this node from GPU service" — it is commonly transient
maintenance, not deliberate exclusion. A node-scoped check that
enumerates only the schedulable cohort (e.g. via
`helper.FindSchedulableGpuNodes`) can pass while silently validating
fewer nodes than the cluster has, with nothing in the evidence
indicating reduced coverage. That is the spuriously-passing-check
failure mode CLAUDE.md's anti-pattern table calls out, applied to node
enumeration instead of a single boolean.

Checks that deploy a per-node test pod (`check-nvidia-smi`) must
instead call `helper.FindGpuNodes`, which returns every GPU node
tagged with its cordon state, and:

1. Validate only the schedulable subset. Note this is a **deliberate
   policy choice, not a technical necessity**: `check-nvidia-smi`'s
   probe pod is pinned via `nodeName` and tolerates all taints
   (`testdata/nvidia-smi-verify-pod.yaml`), so it bypasses the
   scheduler and *could* run on a cordoned node — `Unschedulable` is a
   scheduler-side predicate that kubelet admission of a directly-bound
   pod never consults. The check still excludes cordoned nodes because
   a cordon signals operator intent to keep workloads off the node
   during maintenance, even when a specific pod could technically slip
   past it. A future check with a different tradeoff should say so
   explicitly rather than assume cordons are unconditionally
   unschedulable.
2. Report cordoned nodes explicitly in the check's stdout evidence,
   never omit them from the node count. `check-nvidia-smi` prints one
   line per node: `<node>: PASSED`, `<node>: FAILED (<reason>)`, or
   `<node>: SKIPPED (<cause>)`.
3. Print a coverage line (`RESULT: nodesValidated: <validated>/<total>`)
   on every exit path (skip, failure, and success), not only the
   success path, so a pass *or* a failure on reduced scope is visible.
   `check-nvidia-smi` appends the breakdown:
   `(passed <n>, failed <n>, skipped <n>: busy <n>, cordoned <n>)`,
   with `busy-probe error <n>` between `busy` and `cordoned` when the
   busy-probe errored on any node.
   `<validated>` is the count actually confirmed working, not the
   schedulable count: it is `0` on the paths that verify nothing and
   the successful-node count on the failure path (a partial pass is not
   conflated with a full one).
   The `RESULT:` prefix is `pkg/validator/validator.go`'s
   `resultSummaryPrefix` convention: the validator runtime echoes the
   trailing text of any such stdout line into live CLI output via
   `slog.Info`, unconditionally — without it, the line is only visible
   after the run, inside the (possibly redacted) report.
   Caveat: the line still also lands in `TestResult.Stdout`/`.Message`
   in the CTRF report, which the default ("minimal") redaction policy
   (`pkg/evidence/redact`) strips from a signed evidence bundle. The
   `RESULT:` prefix makes the coverage figure visible during a live
   `aicr validate` run regardless of redaction, but it is not
   guaranteed to survive into the artifact a downstream consumer
   verifies by default. That is why the same counts are ALSO emitted
   through `validators.EmitExtra` (#1951) — see **Structured coverage
   survives redaction** below.

`check-nvidia-smi` also skips a schedulable node that is busy, meaning
a pod there that has not finished (Pending or Running) already
requests `nvidia.com/gpu`. The check does not place its own GPU pod
beside an existing workload. A busy node is skipped per node, not for
the whole check (#3361).

- Every free schedulable node is verified.
- Any verified node failing fails the check.
- At least one node passing, with none failing, passes the check, with
  the busy nodes disclosed as skipped.
- When no node is free, the check skips with `nodes-busy`.
- When the busy-probe errored on every schedulable node, the check
  fails closed instead (#2122). A probe error on one node, while
  another is free, skips that node as `busy-probe error`.
- Each node is probed immediately before it is verified. A job that
  claims a node's GPUs while earlier nodes are being verified makes that
  node `SKIPPED (busy)`, not `FAILED`.
- When the check's deadline expires, it stops with a timeout error.
  Nodes it never reached, or was verifying when the deadline hit, are
  not counted as failed.

When the recipe declares `Deployment.gpu-driver.version`, the paths
that verify nothing (no GPU nodes, all cordoned, all busy) fail closed
instead of Skip. A declared host-driver floor that cannot be measured
must not PASS (#1995). Skip remains only when the floor constraint is
absent.

`expected-resources`' RDMA fabric probe follows this pattern too, with
the same output shape as `check-nvidia-smi`. It validates only the
schedulable RDMA-capable nodes, lists each cordoned one as
`<node>: SKIPPED (cordoned)`, and still counts it in `nodesTotal`. Its
RESULT breakdown has `cordoned` as the only skip cause. The probe re-runs
on every poll but prints its enumeration and `RESULT:` line once, at the
settled outcome.

The gate certifies the schedulable cohort as a unit, not node by node.

- When it certifies, every schedulable node counts as passed.
- When it fails closed, every schedulable node counts as failed, and
  `nodesValidated` is `0`. "Could not observe the fabric" therefore
  never reads as a pass.

It emits Extra twice. The first is a floor on the first observation of
an RDMA-capable node, with nothing passed or failed. The second is the
terminal counts, which win because sentinels merge key-wise. The floor
keeps a cordoned node's narrowing in the signed bundle if the pod is
killed before the terminal emit.

Unlike `check-nvidia-smi`, the RDMA gate never *skips* — it either
certifies the cohort or fails closed — so it mints no `skipReason`
enum.

`secondary-network-attachment` places one probe per secondary network
rather than one per node, so it applies the same rules to the node it picks.
For each network it considers the nodes that advertise the network's
resource, and picks the first by name that is Ready, not cordoned, free of
any `NoSchedule` or `NoExecute` taint the run's `--toleration` override does
not cover (with no override the probe tolerates every taint), and has a unit
of the resource that no unfinished pod requests. Units are reserved as
they are assigned, so two networks sharing a resource never count the same
unit. The probe reaches that node through a required node affinity on
`metadata.name`, not a `nodeName` bind, so the scheduler accounts its unit
with every other pod's and a probe can never make a workload lose a VF at
kubelet admission. KWOK nodes (`kwok.x-k8s.io/node`) are never picked, and a
cluster whose GPU and network nodes are all KWOK skips with
`simulated-nodes`.

- A network that no node advertises fails: no pod can request its device.
- A network whose uncordoned advertising nodes are all NotReady fails: a node
  that should serve the fabric and cannot is a fault (#2122), not a reason to
  skip. On OKE GB300, CRI-O waits for Multus, so a Multus that never wrote its
  config shows up here.
- A network whose advertising nodes are all cordoned or excluded by the
  run's tolerations, both an operator's deliberate choice, is
  `SKIPPED (unschedulable)`.
- A network whose Ready nodes have every unit requested by other workloads
  is `SKIPPED (busy)`. A Vera Rubin NVL72 rail has one VF per node, so a training job
  holding the rails must not fail the check. Units held by the check's own
  probes, in the probe namespace or reserved for another network in the same
  plan, are not workloads: a network waiting only on them is deferred and
  planned again once the probes ahead of it finish, within the same probe
  budget, and one still waiting when the budget runs out is reported with
  that cause.
- Two later signals of the same race are busy only with evidence that other
  workloads request at least one unit and every allocatable unit: the
  scheduler leaving the probe `Unschedulable` with `Insufficient <resource>`
  at the end of the probe budget, and the kubelet's device manager rejecting
  it with `UnexpectedAdmissionError` and a message naming
  `requested number of devices unavailable for <resource>`. Without that
  evidence a unit may have turned unhealthy, or allocatable dropped, since
  planning, and the network fails. The scheduler's verdict is read from a
  fresh read of the pod at the deadline, never from the last watch event; a
  wait stopped by an API error, or a fresh read that fails, fails the
  network. Any other `Unschedulable` message fails with the scheduler's text,
  and `OutOf<resource>` fails too: the device manager admits a device-plugin
  resource before the resource predicate runs, so that reason means the
  plugin is not registered on the node.
- Any network failing fails the check. At least one passing, with none
  failing, passes, with the skipped networks disclosed. When every network
  is skipped, the check skips with `nodes-busy` if at least one was busy,
  and with `no-schedulable-gpu-nodes` if every one was skipped because its
  candidates are cordoned or excluded by the run's tolerations.
- Reading a node's pod requests failing is an error, never `busy`.

The probes run in a per-run `aicr-gpu-test-<token>` namespace labeled
`aicr.run/gpu-test-run`, so `aicr sweep` reclaims it after a SIGKILL. A
cleanup that cannot delete the namespace turns a pass or a skip into a
failure, since a leaked probe stuck in sandbox creation holds a VF.

Cluster-aggregate checks that assert on an operator's aggregate status
(`gpu-operator-health`) remain unaffected — DaemonSet operands ignore
cordons.

**Structured coverage survives redaction.** Minimal redaction strips the
`RESULT:` stdout line, so `check-nvidia-smi`, the RDMA gate and
`secondary-network-attachment` also publish coverage in `extra` as
`nodesValidated`, `nodesTotal`, `nodesFailed`, and `nodesSkipped`, and
`check-nvidia-smi` and `secondary-network-attachment` add a `skipReason`
code when they skip. A signed bundle records a pass on a
partly busy or cordoned cluster as partial coverage. Node names appear
only in stdout, never in `extra`.

For *deliberate*, durable exclusion of a node from GPU service (as
opposed to transient cordon-for-maintenance), use the GPU Operator's
`nvidia.com/gpu.deploy.operands=false` node label instead of a cordon.
It removes the node from allocatable `nvidia.com/gpu` entirely, so the
node drops out of both node-scoped checks and ClusterPolicy
aggregation consistently — a cordon does neither reliably.

### Performance benchmark tuning

Performance checks ship validation *methodology* knobs as env vars on
the catalog entry (overridable via `aicr validate ... --data`).
Pass/fail thresholds live in the recipe overlay constraints; methodology
lives with the validator. A value that fails to parse fails the check
with `ErrCodeInvalidRequest` *before* any workload deploys — never
silently fall back.

Full list (defaults, semantics) is in the `validators/performance`
package godoc. NCCL variants exposed today: `nccl-all-reduce-bw`,
`nccl-all-reduce-bw-net`, `nccl-all-reduce-bw-nvls`. Inference:
`inference-perf` (Dynamo + AIPerf). Public CRE
checks: `nccl-cre-all-reduce-bw`, `nccl-cre-all-reduce-bw-net` (the same run with NVLS and
MNNVL disabled, and `NCCL_ALGO=Tree` forced, through the entry's `Env`) and `cre-training-goodput`; the EKS GB300, EKS H100 and AKS H100
kubeflow recipes declare them (see below), and they are opt-in elsewhere. None branches on
service or accelerator — `creQualifiedEntries` in
`validators/performance/cre_qualification.go` records which combinations are
qualified and the catalog entry, node cap and workload image each was measured
with, so a new combination is an entry there plus a measured threshold rather
than a new code path. The image is pinned by digest and submitted as the
category's `options.image`; it must match
`recipes/components/nvcre/workload-images.yaml`, which
`TestCREQualifiedImagesMatchWorkloadClosure` enforces, so a chart bump that
re-derives that file also moves the pins. `nccl-cre-all-reduce-bw` is qualified on `eks` x `h100`, `eks` x `gb300`, `gke` x `h100` and `aks` x `h100` with
`communication/nccl-all-reduce`; the `gke` x `h100` entry sets no image, because CRE derives it from the
cluster's TCPXO plugin release, and `TestCREQualifiedImagesMatchWorkloadClosure` requires it to stay
unpinned. `cre-training-goodput` is qualified on `eks` x `h100`, `eks` x `gb300`, `gke` x `h100` and `aks` x `h100` with
`training/nemotron5-8b`; the `eks` entries pin `pytorch:25.08-py3` by digest from their closures, and the `gke`
entry stays unpinned for the same reason as its NCCL entry. The `aks` entries pin
`pytorch:26.01-py3` (NCCL) and `pytorch:25.08-py3` (goodput) from
`recipes/components/nvcre/workload-images-azure.yaml`, and set `NicResource` so
the Certification carries `spec.nicResourceName: rdma/hca_shared_devices_a`;
CRE does not detect the NIC resource on Azure and would otherwise request
`nvidia.com/mlnxnics`, which AKS nodes do not advertise. Every
entry is capped at two nodes. A
combination with no entry skips. Both create the
CR on an explicitly named set of nodes, wait with a timeout, and tear it down on
success or failure — deleting the CR and then confirming the `TrainJob`s and
workload pods it started are gone, since CRE's controller drops its finalizer
without waiting for them. An unconfirmed teardown fails the check rather than
warning, because surviving work still holds the GPUs. Teardown only runs if the
validator pod lives to run it, so each `Certification` is stamped
`app.kubernetes.io/managed-by=aicr-validator` and the next run reclaims any
older than `CREOrphanReclaimAge` — the sum of every phase a live run is allowed,
which is what keeps the sweep from deleting a concurrent validator's run. The catalog timeout
budgets that whole serial path — Certification wait, measurement finalize, then
teardown — because the Job's `activeDeadlineSeconds` is the catalog timeout plus
only `ValidatorJobDeadlineHeadroom`, and a pod killed partway through teardown
leaves the `TrainJob`s holding GPUs with nothing reporting it.

`make nvcre-closure` writes four closures: `workload-images.yaml` (`aws` x
`h100`), `workload-images-gb300.yaml`, `workload-images-azure.yaml` and
`workload-images-gcp.yaml`. The gcp one records the images CRE renders for the
TCPXO plugin release the `gke-nccl-tcpxo` installer pins (v1.0.15); the tool
takes those images from that release's entry in upstream `pkg/catalog/tcpxo.go`
at the same commit as the catalog. Like every closure it is a union, so it also
keeps the images the entries' base blocks name before the gcp override replaces
them. It takes the auth-gated `tcpxo-daemon` digest from AICR's own runtime
manifest rather than a registry lookup; no qualification entry pins from it.

The catalog scanner reads only the image forms the catalog uses today: a lone
literal reference or a single template field, and fails on any other value
it finds under an image key. An image written in a form it does not recognize
as one at all could still drop out unnoticed, so the tool runs only on an
NVCRE version listed in `supportedVersions` in
`tools/nvcre-closure/supported.go`, at the commit recorded there. After an
NVCRE bump, `make nvcre-closure` stops and prints the line to add. Before
adding it, read the catalog changes since the last supported version
(`git diff <last supported commit> <new commit> -- pkg/catalog` in a full clone
of NVIDIA/cluster-readiness-engine, since the tool's own clone is shallow and
temporary; the tool prints both commits), confirm every
image in a catalog entry is in one of those two forms and that `tcpxo.go`'s
profile for each plugin release AICR ships names the intended images, and
update the tool if not. Also add the new version to `nvcreBaseWorkloadImages`
in `recipes/gke_tcpxo_pairing_test.go` with the images the entries' base
blocks name, and, if the new `tcpxo.go` changes the NCCL or training image of
the installer's plugin release, update that release in
`gkeTCPXOProfileWorkloadImage` there too;
`TestGKETCPXOClosureHoldsProfileImages` holds the gcp closure to both. Then
run `make nvcre-closure` again, which now writes the closures, and
`make bom-docs`, and give every image the regenerated closures record a
`closure: nvcre` leg in `.github/workflows/vuln-scan-images.yaml`, removing
legs whose image no closure records any more. The runtime manifest the daemon
digest comes from is held to a reviewed template shape:
`gatedPinFiles` in `tools/nvcre-closure/tcpxo.go` and `tcpxoRuntimeShape` in
`recipes/gke_tcpxo_pairing_test.go` list its template actions, and no text
inside a template branch and no action may mention an image. Both checks
guard against honest mistakes and upstream drift that reach CODEOWNERS
review; neither tries to catch a template written to evade it, which that
review is for.

A terminal Certification does not mean its measurements are readable. CRE marks
the Job Succeeded before the final log read, and only a measurement with
configured thresholds keeps the Workflow waiting for it — the Certifications
AICR builds set none. Results are provisional until `Complete` is `True` with
reason `JobSucceeded`, and a provisional sweep can stop before the largest
message sizes, where peak bandwidth is printed. Both readers therefore wait for
every measurement the run owns to finalize, bounded by
`CREMeasurementFinalizeTimeout`, and fail closed on expiry. The other
completion reasons are not weaker evidence but no evidence: `LogsUnavailable`
completes while leaving the provisional results in place and `NoDataCollected`
has none, and CRE declines to evaluate a threshold against either.

> **Constraint-name contract.** Each NCCL variant looks up a
> constraint with the *exact* same name as the check. A recipe
> running the `-net` or `-nvls` variant **must** declare a same-named
> constraint; the variant will Skip if only the generic
> `nccl-all-reduce-bw` constraint is present.

#### NCCL: recipe-driven applicability (`nccl-benchmark-profile`)

NCCL applicability defaults to the compiled `supportedNCCLCombinations`
matrix (variant → service → accelerators), keyed to the recipe's
`criteria`. The optional `nccl-benchmark-profile` performance constraint
(bare `{accelerator}/{service}` value, e.g. `gb200/eks`) overrides that
default so external `--data` recipes — new services, or embedded services
extended to new accelerators — can run the embedded benchmarks
([#1703](https://github.com/NVIDIA/aicr/issues/1703)). Resolution is
recipe-only (no env tier), and parsing fails closed: a malformed or
unknown profile aborts the check with `ErrCodeInvalidRequest` instead of
skipping. The profile keys template selection, service-specific fabric
plumbing (EFA / GKE NIC discovery, worker scheduling defaults), and
preflights; node identification (the GFD `gpu.product` filter) stays on
the recipe's own `criteria.accelerator`. Profiles are restricted to pairs
already present in the compiled matrix, so the
`TestSupportedNCCLCombinationsHaveRuntimeTemplates` wiring guard
(advertised tuple ⇒ parseable template) covers every profile a recipe can
name. See `validators/performance/nccl_benchmark_profile.go`.

#### NCCL: recipe-supplied runtime (`nccl-benchmark-runtime-ref`)

A profile still requires an embedded template to borrow, so it cannot cover a
private service+accelerator whose fabric matches none of the shipped templates
([#1792](https://github.com/NVIDIA/aicr/issues/1792)). The optional
`nccl-benchmark-runtime-ref` performance constraint closes that gap: its value is
a bare `{accelerator}/{service}` naming a Kubeflow `TrainingRuntime` the recipe
ships in its `--data` tree at
`validators/performance/testdata/{accelerator}/{service}/runtime.yaml` — the same
layout the embedded templates use, so an external runtime is a drop-in for
upstreaming.

Resolution is split across the two-stage design:

- **Orchestrator** (`pkg/validator/benchmark_runtime_ref.go`,
  `resolveBenchmarkRuntimeRef`, called at the top of `ValidatePhases` /
  `ValidatePhase`): reads the referenced file through the recipe `DataProvider`
  and lowers its content into the `nccl-benchmark-runtime` **carrier** constraint
  before the `/data/validation` ConfigMap is written. Fails closed
  (`ErrCodeInvalidRequest`) on a malformed/traversal ref, a missing/empty file,
  an absent `DataProvider`, or a ref set alongside an inline carrier. The two
  constraint names are defined once in `pkg/validator/v1` (`PerfConstraintNCCLBenchmarkRuntime*`)
  so the write side and the pod read side cannot drift.
- **Pod** (`validators/performance/nccl_benchmark_runtime.go`): reads the
  `nccl-benchmark-runtime` carrier and renders it — via the same `${VAR}`
  substitution as the baked-in templates, through the shared `renderYAMLTemplate`
  core — in place of `testdata/{accelerator}/{service}`.
  `validateNcclAllReduceBw` bypasses the `ncclCombinationSupported` applicability
  gate entirely (applicability is granted by the recipe's explicit opt-in, keyed
  on its own criteria) and `applyNCCLResources` skips every service-specific step
  — EFA/TCPXO/RDMA discovery, the GB200-NVreg / GKE-TCPXO / GB10 shared-RDMA
  preflights, and NVLS/IMEX provisioning — because the supplied runtime owns its
  fabric wiring. Transport verification still runs (the `-net` / `-nvls` markers
  are transport-internal and fabric-agnostic), so a runtime paired with a named
  variant must still prove its transport rather than pass on bandwidth alone; the
  worker cohort is also sized against the runtime's own `nodeSelector` so
  `WorkerCount` matches placement. It fails
  closed on a carrier that is not a `trainer.kubeflow.org/v1alpha1`
  `TrainingRuntime` with a `node` replicatedJob. The runtime is applied only
  through `trainingRuntimeGVR` with a force-set name/namespace, so a recipe can
  supply a `TrainingRuntime` and nothing else — not an arbitrary resource kind.
  It is mutually exclusive with `nccl-benchmark-profile`.

  The one setup step it can opt into is IMEX. The run namespace is per-run
  (`ncclRunNamespace`), so an operator cannot pre-create a ComputeDomain or claim
  for the runtime. `customRuntimeManagesIMEX` inspects the pod-level
  `resourceClaims` when the plan is resolved, before any cluster mutation:

  - A reference to `ncclIMEXClaimTemplateName` (`nccl-all-reduce-imex`) sets
    `benchmarkRuntimePlan.managedIMEX`, and `applyNCCLResources` then provisions
    the ComputeDomain on any variant, as the NVLS path does.
  - Any other template, or any `resourceClaimName`, fails closed with
    `ErrCodeInvalidRequest`, since it could never resolve in the per-run
    namespace (#2569).

#### `inference-perf`: model, concurrency, and weights cache

The `inference-perf` check warms vLLM before measuring, so the one-time
CUDA-graph/JIT compile cost is excluded from the reported throughput and
p99 TTFT. Its knobs are read by the in-cluster validator from the
`inference-perf` catalog entry's `env` (override per run with a catalog
overlay in the `aicr validate --data <dir>` directory). Unlike `HF_TOKEN` and
`AICR_INFERENCE_PERF_NO_CLEANUP`, they are **not** forwarded from the
orchestrator shell, so exporting the knobs below before `aicr validate` has no
effect.

The **model** and **per-GPU concurrency** can also be set per accelerator in
the recipe overlay's `performance.constraints`, symmetric with the
throughput / TTFT thresholds:

```yaml
validation:
  performance:
    constraints:
      - name: inference-model
        value: Qwen/Qwen3-8B          # HF model ID (bare value, no comparator)
      - name: inference-concurrency-per-gpu
        value: "256"                  # positive integer
      - name: inference-gpu-memory-utilization
        value: "0.5"                  # decimal in (0, 1]; recipe only
      - name: inference-throughput
        value: ">= 50000"
      - name: inference-ttft-p99
        value: "<= 2000"
```

Resolution precedence is **recipe constraint > catalog env knob > compiled
default** (`Qwen/Qwen3-8B` at 256/GPU). A non-positive / non-integer
`inference-concurrency-per-gpu` fails closed with `ErrCodeInvalidRequest`. The
model-weights cache's StorageClass resolves with the same precedence via the
`inference-model-cache-storage-class` constraint (see the
`AICR_INFERENCE_PERF_MODEL_CACHE_STORAGE_CLASS` row below).

`inference-gpu-memory-utilization` has no catalog env and no default: when the
recipe sets it, `applyInferenceWorkerScheduling` appends
`--gpu-memory-utilization <value>` to the vLLM worker's `main` container in
both routing modes (needed on unified-memory GPUs such as GB10, where vLLM's
default reservation can OOM-kill the worker); a value outside (0, 1] fails
closed with `ErrCodeInvalidRequest`.

| Variable | Default | Effect |
|----------|---------|--------|
| `AICR_INFERENCE_PERF_CONCURRENCY_PER_GPU` | `256` | Concurrent requests per GPU; total is this × free GPUs on the chosen node. Prefer the per-accelerator `inference-concurrency-per-gpu` recipe constraint over this global knob. |
| `AICR_INFERENCE_PERF_MODEL` | `Qwen/Qwen3-8B` | Hugging Face model ID to benchmark. Override per accelerator via the `inference-model` recipe constraint. |
| `AICR_INFERENCE_PERF_ROUTER_MODE` | `least-loaded` | Dynamo frontend routing strategy (`DYN_ROUTER_MODE`): one of `kv`, `round-robin`, `random`, `power-of-two`, `least-loaded`, `device-aware-weighted` (upstream's `direct` is excluded — it needs per-request worker IDs the benchmark never sends). Lets a characterization run A/B strategies without rebuilding the image. Consumed only when `inference-routing-mode` is `dynamo-router`; in `gateway-epp` mode the EPP selects endpoints and the value is unused. A **set** value is validated in either mode — an unknown value fails closed with `ErrCodeInvalidRequest` rather than being silently ignored (the routing mode is a recipe decision, so a typo must not pass under one recipe and abort under another). |
| `AICR_INFERENCE_PERF_WORKLOAD_READY_TIMEOUT` | `10m` | Wait for the `DynamoGraphDeployment` to become ready (image pull + model load + worker health). Large models load slower — raise this **and** the catalog entry's `timeout` in tandem, or the parent deadline caps it. |
| `AICR_INFERENCE_PERF_HEALTH_TIMEOUT` | `5m` | Wait for the endpoint to serve a real chat-completion *after* the workload reports Ready. Concurrent first-load from one RWO cache PVC can push first-serve past 5m; raise it (bounded by the catalog `timeout`). |
| `AICR_INFERENCE_PERF_MODEL_CACHE_SIZE` | `100Gi` (on) | The PVC-backed model-weights cache is **on by default**. Set a different K8s quantity to resize, or a disable sentinel (`off`/`0`/`none`/`disabled`) to turn it off and download from HF directly. |
| `AICR_INFERENCE_PERF_MODEL_CACHE_STORAGE_CLASS` | cluster default | StorageClass for the cache PVC. On a cluster with **no default SC and no value here**, the check **fails fast** with guidance rather than leaving the PVC `Pending` until timeout. AICR-deployed EKS gets a default `gp3` SC from `aws-ebs-csi-driver`, and GKE Standard typically ships with `standard-rwo`, but neither default is guaranteed to attach for every node machine family (A4X/GB200 nodes reject `pd-balanced` disks and need a Hyperdisk-backed class, see [GKE GB200 Storage Prerequisites](../integrator/gke-gb200-networking.md#storage-prerequisites)). Prefer the per-accelerator `inference-model-cache-storage-class` recipe constraint over this global knob. |
| `AICR_INFERENCE_PERF_MODEL_CACHE_EXTRA_COMPATIBLE_TYPES` | unset | Comma-separated `parameters.type` values to add to the compiled machine-family/StorageClass compatibility allowlist (`storageCompatibilityRules` in `validators/performance/model_cache.go`), for example a new Hyperdisk type a cloud provider ships before AICR's allowlist is updated to include it. Without a matching entry here, the selected StorageClass (the `inference-model-cache-storage-class` constraint, `AICR_INFERENCE_PERF_MODEL_CACHE_STORAGE_CLASS`, or the cluster default when neither is set) fails closed with `ErrCodeInvalidRequest` if its type isn't allowlisted for the node's machine family, rather than binding a PVC that fails to attach at Job-run time. |
| `AICR_INFERENCE_PERF_MODEL_CACHE_POPULATE_TIMEOUT` | `13m` | Wait for the one-time model-cache populate Job (cold image pull + first-ever Hugging Face download into the PVC). Separate from — and larger than — `AICR_INFERENCE_PERF_WORKLOAD_READY_TIMEOUT` because the populate Job pays a cold pull *and* a multi-GB download; provide the optional HF-token secret to remove anonymous-download throttling. Raise it (and the catalog `timeout`) for very large models. **Migration:** the cache-populate wait no longer honors `AICR_INFERENCE_PERF_WORKLOAD_READY_TIMEOUT` (which now bounds only the DynamoGraphDeployment readiness wait) — set this knob instead to widen the populate budget. |

For gated models, or to lift Hugging Face rate limits on large downloads,
set `HF_TOKEN` in the orchestrator environment: it is forwarded only to the
`inference-perf` validator, which provisions an optional `aicr-hf-token`
Secret the benchmark workers reference via `secretKeyRef`. A token raises
*per-account* limits but does not bypass Hugging Face *per-IP* throttling —
large models pulled by many workers benefit most from the shared cache.

**Model-weights cache (PVC).** Many workers re-downloading a large model (and
re-downloading on every crash-restart) repeatedly trips Hugging Face's
**per-IP** throttle, so the cache is **on by default**:

1. The validator creates an `aicr-model-cache` **PVC** (ReadWriteOnce) in the
   per-run namespace.
2. A one-time **populate Job** — pinned to the same node the workers use (so
   the `WaitForFirstConsumer` RWO volume binds there) — downloads
   `config.model` into the PVC via `huggingface_hub` (using `HF_TOKEN` if
   present). The validator blocks on it before deploying. The populate
   container carries CPU/memory **requests** but no memory **limit** — a limit
   OOMKills large-model downloads via page cache on cgroup v2.
3. Workers mount the PVC **read-only** at `HF_HOME` with `HF_HUB_OFFLINE=1`,
   loading weights locally and never reaching HF (failing closed if the cache
   is incomplete).

The PVC lives in the per-run namespace and is torn down on cleanup, so the
cache is **intra-run** (one download shared by the run's N workers), not
persisted across runs. Because it is RWO, all workers co-locate on one node —
which the validator already enforces for a stable per-node baseline. Multi-node
would require RWX storage (e.g. EFS); for at-scale serving, Dynamo's
ModelExpress server is the alternative (see #1116).

> **Throughput-gate scaling.** `buildInferenceConfig` sizes the workload to the
> **free** GPUs on the chosen node, which on a shared node is fewer than the
> full allocatable count. The `inference-throughput` gate is therefore scaled
> by `freeGPUs / nodeGPUs` (throughput is ~linear in GPU count at fixed
> per-GPU concurrency) so a healthy per-GPU result on a partially occupied node
> is not failed against a full-node number. TTFT is a per-request latency and
> is **not** scaled.

#### Methodology: a baseline gate, and reading run-to-run fluctuation

`inference-perf` is a **conformance baseline**, not a tuned peak-throughput
benchmark — pass/fail answers *"is this deployment serving acceptably,"* not
*"what is the maximum."* Read the numbers as a health floor, not a leaderboard.
Design choices follow from that, and from what we measured debugging
run-to-run TTFT fluctuation (see NVIDIA/aicr#1192):

- **Throughput is the stable, discriminating signal; TTFT p99 is noisy at high
  concurrency.** Near the saturation knee the p99 curve is steep, so batching /
  scheduling timing produces large run-to-run swings on an otherwise healthy
  deployment. That is why the `inference-ttft-p99` constraint is a **generous
  ceiling** (catches gross stalls — real ones ran 9–45 s — while tolerating
  normal knee jitter), not a tight target.
- **The verdict should reflect the deployment, not RNG.** The AIPerf workload is
  pinned for reproducibility — fixed random seed, fixed input/output token
  counts (stddev 0), a pinned prompt pool, and greedy decoding
  (`temperature: 0`). Input determinism stabilizes *throughput*; it does not
  remove system-side p99 jitter at the knee.
- **Routing matters.** The inference-perf workload defaults to Dynamo's
  load-aware least-loaded router (`DYN_ROUTER_MODE=least-loaded`; override via
  the `AICR_INFERENCE_PERF_ROUTER_MODE` knob above), which balances by each
  worker's active in-flight load so a transiently-slow worker stops receiving
  its full share — mitigating the stochastic EKS H100 worker-stall / throughput
  degradation at the saturation knee (issue #1197). Frontend-to-worker
  requests use Dynamo's request plane (Dynamo 1.4+ defaults to TCP; AICR does
  not set `DYN_REQUEST_PLANE=nats`). Workers publish KV-cache events directly
  over ZMQ; the KV router consumes them end-to-end with no NATS relay.
  Least-loaded routing does not consume those events.
  The `inference-routing-mode` recipe input defaults to `dynamo-router`; set
  `gateway-epp` to validate the GAIE/EPP path through the recipe's inference gateway (agentgateway in the shipped recipes) with worker
  frontend sidecars in direct mode. The direct-mode sidecars honor EPP routing
  headers; they do not relay KV events.
- **The AIPerf load generator co-locates with the GPU workers, but that is not
  resource contention.** It is CPU-only and the GPU node has ample CPU headroom
  (measured node CPU pressure ≈ 0 across runs); co-location does not starve the
  workers. Do not add worker CPU/memory requests to "fix" contention that the
  data does not show.
- **Triaging an anomalous run:** the severe stalls we saw were **stochastic and
  often not reproducible** — re-run before concluding. Verify GPU health
  (clocks, ECC, throttle reasons, XID) to rule out hardware. And note
  `nvidia-smi` *utilization* is a duty-cycle metric (kernel-present time), **not**
  compute saturation — a worker can read 100% util while under-fed; cross-check
  **power draw and achieved throughput**, not utilization alone.
- **A GPU driver restart needs a DRA plugin restart.** If you restart the GPU
  driver pod (`nvidia-driver-daemonset-*`) on a node — e.g. to clear suspected
  driver state between runs — also restart the NVIDIA DRA kubelet-plugin
  (`nvidia-dra-driver-gpu-kubelet-plugin-*`) on that node. Otherwise it serves
  stale CDI specs and every worker `ResourceClaim` fails with
  `FailedPrepareDynamicResources: … empty device edits`, leaving the decode
  workers stuck in `ContainerCreating` until the phase times out.
- **The serve-readiness probe tolerates cold-start first-token latency.** A fresh
  worker's first inference captures CUDA graphs / JIT-warms kernels — measured at
  ~42 s on RTX PRO 6000. The readiness probe (`waitForEndpointReady`) therefore
  uses a generous **120 s** per-request timeout (`InferenceEndpointProbeTimeout`),
  not the generic 30 s `HTTPClientTimeout`; the latter cancelled the legitimate
  first request mid-warmup and failed healthy deployments with
  `timed out waiting for inference endpoint to serve requests` — the *same* outer
  symptom as the (fixed) #1192 discovery panic but a different root cause. AIPerf's
  own warmup absorbs steady-state once the probe passes.
- **Inspecting a failed run.** `AICR_INFERENCE_PERF_NO_CLEANUP=1`, exported in
  the shell that runs `aicr validate` (it is forwarded to the pod, not read from
  the catalog), leaves the namespace, DGD, workers, frontend, and AIPerf Job in
  place after the run so a
  serve-wait / generate hang can be examined live (`kubectl logs` the frontend,
  ping `/v1/models` and `/v1/chat/completions`). Debug-only — delete the namespace
  manually afterward.

### Code walkthrough

```go
// validators/deployment/operator_health.go
func checkOperatorHealth(ctx *validators.Context) error {
    slog.Info("listing pods", "namespace", gpuOperatorNamespace)            // → stderr
    pods, err := ctx.Clientset.CoreV1().Pods(gpuOperatorNamespace).List(
        ctx.Ctx, metav1.ListOptions{LabelSelector: gpuOperatorLabel})
    if err != nil {
        return errors.Wrap(errors.ErrCodeInternal, "failed to list pods", err)
    }
    fmt.Printf("Found %d gpu-operator pod(s):\n", len(pods.Items))          // → CTRF evidence
    for _, p := range pods.Items {
        fmt.Printf("  %s: %s\n", p.Name, p.Status.Phase)
    }
    if runningCount == 0 {
        return errors.New(errors.ErrCodeInternal, "no pods in Running state")
    }
    return nil
}
```

`slog.*` → stderr → streamed live. `fmt.Printf` → stdout → captured
as CTRF evidence. `return nil` → 0, `return error` → 1,
`return validators.Skip(reason)` → 2.

### Directory layout

```text
validators/
├── context.go                # LoadContext, Context type
├── runner.go                 # Run() entry, exit-code mapping
├── helper/pod.go             # PodLifecycle (watch, logs, cleanup)
├── deployment/               # phase image: deployment
├── performance/              # phase image: performance (+ aiperf-bench.Dockerfile)
└── conformance/              # phase image: conformance
```

Each phase directory compiles to one container image; multiple checks
share the binary, selected by `os.Args[1]`.

## Component validations (bundle-time)

A **component validation** is an in-process Go function that runs
during `aicr bundle` to catch component misconfigurations the recipe
parser and Helm chart won't catch on their own — required flags
unset, incompatible host-resource requests, missing dependency
components.

Runs **in-process**, no network, no Kubernetes. Anything requiring a
real cluster belongs in a container-per-validator check or chainsaw
health check, not here.

### Declaring a validation

Add a `validations:` block to the component entry in
`recipes/registry.yaml`:

```yaml
components:
  - name: nodewright-customizations
    validations:
      - function: CheckWorkloadSelectorMissing
        severity: warning              # warning (non-blocking) | error (blocking)
        conditions:
          intent: [training]           # AND across keys, OR within a key
        message: "May cause nodewright to evict running training jobs."
```

| Field | Required | Notes |
|-------|----------|-------|
| `function` | yes | Must match a name registered in `pkg/bundler/validations/checks.go::init()` |
| `severity` | no | `error` stops the bundle; `warning` (the default for an empty or unrecognized value) appends to the deployment notes and records a coded `bundle-info.yaml` warning; `info` logs only |
| `conditions` | no | Keys are criteria fields from `pkg/recipe/criteria.go`. Empty = always runs |
| `message` | no | Actionable detail appended to function output |

Conditions are evaluated via `checkConditions(recipeResult, conditions)`.
Keys = AND across, values within a key = OR. When a new accelerator,
service, OS, intent, or platform is added to `pkg/recipe/criteria.go`,
audit existing condition blocks per CLAUDE.md's enum-expansion rule.

`RunValidations` (`pkg/bundler/validations/registry.go`) dispatches on the
lowercased severity, and all three arms consume both return values of the
check — a returned `error` is never silently dropped:

| Severity | Warnings become | Errors become |
|----------|-----------------|---------------|
| `error` | blocking errors | blocking errors |
| `warning` | deployment notes and coded `bundle-info.yaml` warnings | blocking errors |
| `info` | `slog.Info` only | `slog.Info` only |

`info` is for an advisory that is true of a valid configuration — something the
operator should weigh, not something they must fix — so it stays out of the
deployment notes and surfaces only under `--debug`. Note the asymmetry: under
`info` a returned error is logged rather than raised, so do not use `info` for
a gate whose failure must be acted on. `warning` is the fallback for any
unrecognized value, which keeps a typo'd severity non-silent.

### Shipping functions

| Function | Checks |
|----------|--------|
| `CheckWorkloadSelectorMissing` | nodewright `--workload-selector` set when conditions match; skipped when every manifest the component wires is on the `nodewrightNoInterruptManifests` allowlist (today `toolkit-hardening-aks.yaml` and `toolkit-hardening-oke.yaml`) |
| `CheckAcceleratedSelectorMissing` | nodewright `--accelerated-node-selector` set; skipped when every manifest the component wires is on the `nodewrightNoInterruptManifests` allowlist (today `toolkit-hardening-aks.yaml` and `toolkit-hardening-oke.yaml`, which select nodes by a fixed label); wired at `severity: error` for `service: oke` + `accelerator: gb300`, whose tuning CR reboots every node it matches and makes CRI-O wait for Multus, and for `service: mistral` + `accelerator: gb300`, whose tuning CR tolerates every taint and reboots every node it matches; skipped when the component is disabled |
| `CheckHostMofedWithoutNetworkOperator` | Host-mode MOFED component paired with `network-operator` |
| `CheckWildcardAcceleratedToleration` | Accelerated-node tolerations carry no wildcard (keyless) entry — on AKS a wildcard deadlocks nodewright interrupt packages ([nodewright#296](https://github.com/NVIDIA/nodewright/issues/296)); wired at `severity: error`; skipped when every manifest the component wires is on the `nodewrightNoInterruptManifests` allowlist (today `toolkit-hardening-aks.yaml` and `toolkit-hardening-oke.yaml`) or the component is disabled via `--set` |
| `CheckNodewrightRuntimeRequiredTaintKey` | The nodewright runtime-required taint key, from `--workload-gate` or the final effective values, has no DNS prefix and is at most 53 characters. The operator writes the key into the `nodewright.nvidia.com/autoTaint_<key>` annotation, and from v0.20.0 refuses to start on one that cannot form it. A `--dynamic` declaration on the path is rejected, since its install-time value is never checked. Blocking |
| `CheckGB300HostKernelGranule` | GB300 without `nvidia-setup` to pin a kernel (`service: generic`, `mistral` or `oke`, `accelerator: gb300`) applies a tuned profile that sizes hugepages for a 64k-granule ARM64 host kernel. A 4k-granule host still boots — Linux rejects the `hugepagesz=512M` clause and drops its paired `hugepages=` count — so the node just runs without that pool. Advisory only (`severity: info`); skipped when the component is disabled or `tuningEnabled` resolves to false on the final effective values (recipe merge plus scalar `--set` and typed `--set-json`/`--set-file`, under the canonical name and its registry aliases). |
| `CheckDriverOwnershipCoherence` | GPU driver-ownership coherence on the final effective values (recipe merge + `--set`/`--set-json`/`--set-file` under canonical names and registry aliases): a recipe whose snapshot observed no NVIDIA driver (`metadata.gpuDriverState: absent`) must not bundle with the preinstalled-driver assumption. When GPU Operator manages the driver, `nvidia-dra-driver-gpu.nvidiaDriverRoot` must equal `gpu-operator hostPaths.driverInstallDir`; with a preinstalled driver, the DRA root must avoid the unpopulated operator container root and may intentionally differ from `hostPaths.driverInstallDir` ([#1087](https://github.com/NVIDIA/aicr/issues/1087), [#1757](https://github.com/NVIDIA/aicr/issues/1757)). Wired at `severity: error`. The paths it verifies (`config.DriverOwnershipFamilies`) are also rejected at install time by the `argocd-helm` deployer's `aicr-driver-ownership-lock` template. |
| `CheckMariaDBOperatorOwnershipCoherence` | MariaDB Operator installation safety for AICR-provided Slurm accounting: `metadata.mariaDBOperatorState` values `crs-detected` and `unknown` block bundling, `api-detected` or omitted evidence warns, and `absent` proceeds silently. Wired at `severity: warning` so warning results remain non-blocking while returned errors still fail the bundle. |
| `CheckNetworkOperatorEnabled` | A component that needs network-operator is in the bundle without it: network-operator absent from the recipe, disabled there, or disabled with `--set` under any registered key. Registered on `nodewright-customizations` for OKE GB300 at `severity: error`, because the GB300 tuning CR sets CRI-O's default network to Multus, which network-operator installs, and the tuned nodes would otherwise stay NotReady. |
| `CheckRDMANamespaceModeCoherent` | The RDMA attachment matches the nodes' RDMA network namespace mode, from snapshot evidence (`metadata.rdmaNamespaceMode`). Applies to OKE GB300 when network-operator's effective values carry `rdmaCni`. Warns when the mode is `shared` and `rdmaCni.enabled` is `true` (the `rdma` CNI refuses shared mode), and when it is `exclusive` and `rdmaCni.enabled` is not `true` (`host-device` alone leaves the RDMA device in the host namespace). Wired at `severity: warning`, so a mismatch never blocks; a failure to resolve the component's effective values returns an error, which does. |
| `CheckRDMANamespaceModeEvidence` | The same scope as `CheckRDMANamespaceModeCoherent`. Notes when the recipe carries no `metadata.rdmaNamespaceMode` evidence (built without a snapshot, or from one taken before the reading existed) or an unrecognized value, naming the mode the attachment needs. Wired at `severity: info`, so it never blocks: an effective-values resolution failure it returns is only logged, and blocks through `CheckRDMANamespaceModeCoherent`, which resolves the same values. |
| `CheckNVSentinelDatastorePrerequisites` | Cluster prerequisites of `nvsentinel-mongodb` from snapshot evidence. `metadata.defaultStorageClassState`: `absent` and `unknown` block and `multiple` or no evidence warns, unless `replsets.rs0.volumeSpec.pvc.storageClassName` or `--storage-class` names a class; `present` proceeds. `metadata.perconaOperatorState`: `crs-detected`, `operator-detected`, and `unknown` block, `api-detected` warns that psmdb-operator replaces the existing CRDs, `absent` and `aicr-owned` proceed; omitted `perconaOperatorState` evidence warns. |
| `CheckNVSentinelRemediationPipelineCoherent` | NVSentinel's fault pipeline can work as configured: no quarantine, drain or remediation stage, `health-events-analyzer`, `event-exporter` or `csp-health-monitor` with the embedded `mongodbStore` or without a supported `global.datastore.provider`; each stage has the one before it (`node-drainer` needs `fault-quarantine`, `fault-remediation` needs `node-drainer`), `global.dryRun` is a boolean when `fault-remediation` is on, a live `fault-remediation` has `janitor`, `janitor` has `janitor-provider`, and `fault-remediation` has `metadata-collector`; janitor's GPU reset Job reads the driver from the root the GPU Operator populates, with a clean `driverRoot`, a RuntimeClass coherent with the enabled GPU Operator variant (none under CDI with NRI), and a service manager that waits only for operands the GPU Operator runs, in its namespace, with a custom spec's timeouts set; the GPU reset is rejected on GKE COS. With the `nvsentinel-mongodb-uri` datastore it also requires x509 auth with the `nvsentinel-mongodb-app-client` certificate and both Percona components deployed, enabled and in NVSentinel's namespace. Rejects `--dynamic` on any path it verifies. Wired at `severity: error`. |
| `CheckNVSentinelMongoDBCoherent` | `nvsentinel-mongodb` is usable by NVSentinel: NVSentinel is deployed, TLS is `requireTLS`, sharding is off, the `$external` x509 app user has `readWrite` on `HealthEventsDatabase` and the `nvsentinelTTLIndex` role, `psmdb-operator` is deployed with `watchAllNamespaces: false` and `disableTelemetry: true`, and `crVersion` and `initImage` are at the operator image's minor. Dependencies are read from the declared component set, so a `bundlers=` subset still sees them. Rejects `--dynamic` on any path it verifies. Wired at `severity: error`. |
| `CheckNVSentinelSlurmDrainMonitorRequiresSlinky` | NVSentinel's `slurm-drain-monitor` is not enabled without `slinky-slurm` (absent or disabled), or watching a blank namespace or one `slinky-slurm` does not deploy to: the monitor reads the `SlurmNodeStateDrain` condition off Slinky worker pods, which only `slinky-slurm`'s NodeSets create, so it would run and never see a pod. Rejects `--dynamic` on the monitor's toggle and namespace and on `slinky-slurm`'s `enabled`, even with the monitor off. Wired at `severity: error`. |
| `CheckNVSentinelSlurmCustomDrainCoherent` | NVSentinel drains Slurm nodes through the slinky-drainer plugin: a recipe with `slinky-slurm` and a live (not dry-run) `fault-remediation` has `node-drainer.customDrain` on, while quarantine alone passes; `customDrain` is only on with a live `node-drainer`, a boolean `global.dryRun` that is false, `slinky-slurm`, the `slinky-drainer-crds` component, and the `slinky-drainer` component in NVSentinel's namespace watching the namespace `slinky-slurm` deploys to; and its values match the plugin's contract (DrainRequest kind, resource and `DrainComplete` condition, the `slinky-drain-template` template, NVSentinel's namespace, and empty `userNamespaces` and `podDrainPolicies` with an empty `nodeSelector`, since a scope could leave slurmd nodes on pod eviction); and the slurmd NodeSet and every Slurm control pod in the Slurm namespace (slinky-slurm's controller, REST API, login and enabled accounting, and `slurm-accounting-mariadb` there) render non-empty node selectors (modelled on the bundler's order: `--set`, then node-selector injection unless the overlay opts out with an empty or null value, then `--set-json`), each control pod's giving some label key a different value from slurmd's, since the plugin waits for every Ready pod in that namespace on a drained node to report Slurm DRAIN. Rejects `--dynamic` on any path a rule that can still fire reads, so a monitoring-only Slurm recipe keeps its `--dynamic` paths. Wired at `severity: error`. |
| `CheckNVSentinelEventExporterCoherent` | NVSentinel's Event Exporter can deliver: `sink.endpoint` and `oidc.tokenUrl` are `http` or `https` URLs with a host that is not an `example.com`, `.org` or `.net` placeholder; `oidc.clientId`, `oidc.scope`, `metadata.cluster` (not the chart's `my-cluster`) and `metadata.environment` are set by AICR's values as strings; no metadata value holds a double quote, backslash or control character other than tab, and every metadata key is a TOML bare key, since the chart writes them into its config unescaped; both `insecureSkipVerify` settings are `false`; and `oidcSecretName` is a valid Secret name. A no-op unless `global.eventExporter.enabled`; then rejects `--dynamic` on any `event-exporter` value. Wired at `severity: error`. |
| `CheckNVSentinelLogCollectorCoherent` | NVSentinel's log collector can capture and upload a node's diagnostics: `fault-remediation.logCollector.enabled` and `global.inclusterFileServer.enabled` are on together, `fault-remediation` runs live (not dry run, with a boolean `global.dryRun` and `logCollector.enabled`), the file server keeps the mixin's `fullnameOverride` and the upload URL names its Service, and the collector can reach `nvidia-bug-report` (the GPU Operator installs the driver in the namespace `logCollector.gpuOperatorNamespaces` names, or GKE's managed install; not AKS or OKE at their default `gpuStack`, Kind, EKS on Amazon Linux, or the Vera Rubin NVL72 RKE2 and H200 k0s leaves). An `env` entry that replaces the upload URL or namespace is read in its place; `MOCK_MODE=true` skips the driver rule. A no-op unless either setting is on; rejects `--dynamic` on the paths it verifies. Wired at `severity: error`. |
| `CheckNVSentinelExternalRemediationCoherent` | NVSentinel routes health events to an `ExternalRemediationRequest` only as upstream's contract allows. A request action is any `fault-remediation.maintenance.actions` entry whose `kind` is `ExternalRemediationRequest`, whatever its key, and the mixin's key `external-remediation`, whatever its `kind`. Errors: a request action while `global.faultRemediation.enabled` does not render `fault-remediation` (dry run passes); a request action whose `kind` is not `ExternalRemediationRequest`, `apiGroup` not `nvsentinel.dgxc.nvidia.com`, `version` not `v1`, `scope` not `Cluster` (unset renders as `Cluster`), `completeConditionType` not `ExternalRemediationComplete` (unset renders as `NodeReady`) or `equivalenceGroup` not `external-remediation`, that sets a non-empty `namespace` (upstream's contract says not to) or `impactedEntityScope`, or whose `templateFileName` names no non-null `fault-remediation.maintenance.templates` entry in AICR's values, or one with no line declaring `kind: ExternalRemediationRequest`, since `fault-remediation` creates the kind its template renders; with kubernetes-object-monitor enabled, any policy, enabled or not, with `recommendedAction: CUSTOM` and no `customRecommendedAction`, or whose `enabled` or `healthEvent.isFatal` does not render as `true` or `false` (unset included), either of which makes the monitor refuse its whole config; and, with a request action, or a `CUSTOM` policy under an enabled kubernetes-object-monitor, present, `--dynamic` on, under or above `fault-remediation.maintenance`, `global.faultRemediation.enabled`, `global.kubernetesObjectMonitor.enabled`, `kubernetes-object-monitor.policies` or `kubernetes-object-monitor.processingStrategy`, which is then the only finding. Warnings, with `fault-remediation` enabled (live or dry run): a request action while kubernetes-object-monitor is not enabled, or that no enabled `CUSTOM` policy names, unless its key is a built-in `recommendedAction` other than `CUSTOM` and `NONE`, since `fault-remediation` routes an event with that `recommendedAction` straight to the action of that name, with no policy naming it; an enabled policy routing to a request action (by `customRecommendedAction` for `CUSTOM`, else by its `recommendedAction` name) whose `isFatal` is `false` without `healthEvent.quarantineOverrides.force: true`, or whose effective `processingStrategy` (policy, else monitor, else `EXECUTE_REMEDIATION`; `UNSPECIFIED` counts as `EXECUTE_REMEDIATION`) is not `EXECUTE_REMEDIATION`; an enabled `CUSTOM` policy whose `customRecommendedAction` is not a non-null key of AICR's actions or one of the chart's `COMPONENT_RESET`, `RESTART_VM`, `RESTART_BM` and `REPLACE_VM` not set to null, which `fault-remediation` labels `remediation-failed` without repair. A policy is enabled only when `enabled` renders as `true`. A no-op unless a request action is present, or kubernetes-object-monitor is enabled with a `CUSTOM` policy. Wired at `severity: warning`, so its warnings stay non-blocking while its errors still block. |
| `CheckNVSentinelFileServerStorageClass` | The in-cluster file server's report volume can bind, from snapshot evidence, by the rule `CheckNVSentinelDatastorePrerequisites` applies to the datastore: `metadata.defaultStorageClassState` `absent` and `unknown` block and `multiple` or no evidence warns, unless `--storage-class` or `incluster-file-server.persistence.storageClassName` names a class; an unrecognized state blocks either way. A no-op unless the file server renders with persistence on. Registered apart from `CheckNVSentinelLogCollectorCoherent`, at `severity: warning`, so its warnings stay non-blocking while its errors still block. |
| `CheckNVSentinelDrainScopeCoherent` | NVSentinel's node-drainer drains with a validated scope and timing. It reads the values the bundle emits, which `aicr bundle` and `Client.BundleComponents` produce through `pkg/bundler/drainscope`: `systemNamespaces` generated from every namespace the recipe declares, and the mode defaulted to `DeleteAfterTimeout`. The scope and the drain entries are checked as emitted; the other values with bundle-time `--set`/`--set-json` applied again on top. With `global.nodeDrainer.enabled` on: the emitted `systemNamespaces` protects every declared namespace and the chart's own list and, with the operator's pattern merged in, does not match every namespace, and an operator-set pattern is a non-empty pattern that compiles and provably does not match every namespace (one too complex to check is rejected); the node has some `userNamespaces` entry, `podDrainPolicies` entry or custom drain owning every node, since with none `node-drainer` marks it drained at once (a `podDrainPolicies` list drains only the pods its selectors and owner kinds match, which the gate does not check), `userNamespaces` is not left to the chart's `AllowCompletion`, and a `userNamespaces` list has a `"*"` entry, without which `node-drainer` never drains an unlisted namespace, and no entry with a weaker mode than it, which it would override; every entry has a name and a mode node-drainer knows, every `userNamespaces` name is a valid namespace glob, and `podDrainPolicies` names are unique with a valid `namespace` glob and a `podSelector`, `ownerKinds` or both (every owner kind non-empty, with no surrounding whitespace, and none a `Deployment` or `CronJob`, which own pods only through a `ReplicaSet` or `Job`: use those), and the two lists are not both set; `deleteAfterTimeoutMinutes` is a whole number from 10 to 1440 and `evictionTimeoutInSeconds` whole seconds from 30 to 3600; `drainGPUPods` and `partialDrainEnabled` are explicit booleans, `drainOnlyConfiguredDevicePods` must be a boolean when set, `global.partialDrainEnabled` (which overrides `partialDrainEnabled` in the rendered config) agrees, and partial drain is on only with fault-quarantine's copy on. Rejects `--dynamic` on the drain paths, including the `customDrain` toggle and selector, while node-drainer is on; `CheckNVSentinelRemediationPipelineCoherent` guards `global.nodeDrainer.enabled` itself. Bundling fails when a declared component has no namespace in the recipe or registry. Wired at `severity: error`. |
| `CheckNVSentinelNodeValidationCoherent` | NVSentinel's new-node validation can run. With lifecycle-manager on: `fullNameOverride` leaves the Deployment named `lifecycle-manager`, as the health check expects; `controllers.validationRequest.enabled` is a boolean; with that controller on, `lifecycle-manager.config.tests` and each test in it are maps and at least one test remains once null entries are dropped, a test's `command`, when set, is a non-empty list of strings, its `image` a non-empty string, and its `provider` one the config defines, where each provider, the chart's `k8s-job-provider` merged with AICR's overrides, is a map with the fields lifecycle-manager requires at startup and condition statuses of `True`, `False` or `Unknown` (image and provider required on a test AICR adds; on the chart's `dcgm-diag-test` an explicit null deletes the chart's value and is rejected), `newNodeTests` and `defaultTests` name only defined tests, each once, and are not both empty (a null list counts as empty), and `newNodeValidation` is a map, null or false, since lifecycle-manager exits at startup on any of these; when new-node validation runs (`newNodeValidation` a map), its criteria keep one named `cordoned` with the chart's expression and one named `not-under-quarantine` with the mixin's; and when the new-node tests include `dcgm-diag-test` with the chart's command, an enabled GPU Operator runs in `gpu-operator` with `dcgm.enabled: true`. Warns when `global.dryRun` is true and new-node validation runs, since lifecycle-manager ignores dry run, and when the bundle deploys no cert-manager and `webhook.certProvider` is not `openshift-service-ca`. Rejects `--dynamic` on `global.lifecycleManager`, on any `lifecycle-manager` value while it is on, and on the GPU Operator's `enabled` and `dcgm.enabled` while the DCGM rule applies. Wired at `severity: warning`; its blocking findings are errors. |
| `CheckNVSentinelPostRemediationValidationCoherent` | NVSentinel's post-reboot validation can release a repaired node. `fault-quarantine.validation` is a map when set and its `enabled` a boolean. When it is on with `fault-quarantine` rendering: lifecycle-manager and its ValidationRequest controller run; `node-drainer` runs, since `fault-quarantine` validates only a fully drained node; `schedulingGate` and `schedulingGate.cordon` are maps when set and `cordon.remove` is true or unset; `readinessCriteria`, when set, is a list that keeps one named `not-under-quarantine` with the chart's expression; `ruleSets` is a non-empty list of maps with at least one enabled rule set and no two rule sets, disabled ones included, sharing a name; a rule set's `enabled` is a boolean when set (the chart defaults it to true); each enabled rule set has at least one `match.all` or `match.any` rule (a null list is skipped, as the chart does), each a `HealthEvent` rule with an expression, and names tests lifecycle-manager's config defines; `dcgm-diag-test` with the chart's command has an enabled GPU Operator in `gpu-operator` with `dcgm.enabled: true`; `fault-quarantine` and lifecycle-manager share a cordon label prefix, each a non-empty string when set; every `lifecycle-manager.config.schedulingGate.taints` entry's value is a string, since lifecycle-manager decodes it as one and exits at startup otherwise, and, while a requested test renders through the chart's Job template (NVSentinel v1.36.0), which writes it unquoted, is not a string such as `true`, `yes` or `1` that turns into a bool or number there and breaks every test Job; and every `NoSchedule` or `NoExecute` taint an enabled `fault-quarantine` rule set applies has such an entry with the same key, value and effect and `remove: true`, since `fault-quarantine` keeps its taints on the hand-over (with `fault-quarantine.ruleSets` unset, the chart's NVCRE certification taint counts while `global.nvcreCertificationMonitor` is on, and cannot be released with the default Job template at v1.36.0). Rejects `--dynamic` on `fault-quarantine.validation.enabled`, on `fault-quarantine.validation`, `fault-quarantine.labelPrefix` and `fault-quarantine.ruleSets` while validation is on, on `global.nvcreCertificationMonitor.enabled` while validation is on and `fault-quarantine.ruleSets` is unset, and on the GPU Operator's `enabled` and `dcgm.enabled` while the DCGM rule applies. Warns, without blocking, that the release values in a test Job are unverified when a requested test renders through a `lifecycle-manager.config.templates` override, which the bundle does not render; an override no requested test uses changes nothing. Wired at `severity: warning` to carry that note; every other finding is returned as an error and blocks. |
| `CheckNVSentinelMaintenanceRequestCoherent` | A MaintenanceRequest would cordon and drain its node. `lifecycle-manager.controllers.maintenanceRequest.enabled` is a boolean; when it is true, lifecycle-manager (`global.lifecycleManager.enabled`), `fault-quarantine` and `node-drainer` render, `global.dryRun` is a boolean and not true, and `fault-quarantine.ruleSets`, when set, keeps the chart's `MaintenanceRequest ruleset` shape: enabled, `cordon.shouldCordon: true`, no `match.any`, and a `match.all` holding only the chart's `HealthEvent` rule and, optionally, its `Node` rule, compared with whitespace collapsed rather than evaluated; and every rule set's `enabled`, when set, is a boolean. The datastore is `CheckNVSentinelRemediationPipelineCoherent`'s. Rejects `--dynamic` on the controller toggle and, while it is on, on `global.lifecycleManager.enabled`, `global.faultQuarantine.enabled`, `global.nodeDrainer.enabled`, `global.dryRun` and `fault-quarantine.ruleSets`. Wired at `severity: error`. |
| `CheckNVSentinelCSPHealthMonitorCoherent` | NVSentinel's CSP Health Monitor can poll its cloud's maintenance API: `cspName` is `aws` on an `eks` recipe or `gcp` on a `gke` recipe; `processingStrategy` is `STORE_ONLY`, `--set` included, since the v1.36.0 notifier identifies the instance rather than the notice in the fields `fault-quarantine` matches, so one notice's completion can release a hold another notice still needs; `configToml.clusterName` is a string that is not blank; every timing value present is a whole number below 1,000,000 (Helm prints larger ones in exponent form), and the shared ones and the active provider's poll interval are at or above the monitor's startup minimum (10 for `maintenanceEventPollIntervalSeconds` and 1 for the three minute values, where 0 takes the default for each of these four; 30 for the active provider's `aws.pollingIntervalSeconds` or `gcp.apiPollingIntervalSeconds`); on aws, `accountId` is a 12-digit string, `region` is `us-east-1` or `us-east-2` (the only AWS Health API endpoints, and NVSentinel filters events by the same value), and the IRSA role name (`iamRoleName`, else `<clusterName>-nvsentinel-health-monitor-assume-role-policy`) is a valid IAM role name behind an optional IAM path, checked apart (the path printable ASCII with no leading `/`), and, without `iamRoleName`, `clusterName` has no `/`; on gcp, `targetProjectId` and `logFilter` are non-empty strings and `gcpServiceAccountName` is a service account ID. Rejects `--dynamic` on `global.cspHealthMonitor.enabled`; otherwise a no-op unless the monitor is on, then also rejects `--dynamic` on any `csp-health-monitor` value. It cannot confirm the cloud identity exists. Wired at `severity: error`. |
| `CheckNPDNotDuplicatingProviderNPD` | `node-problem-detector` is bundled only on an allowlist of verified platforms — never where the provider already runs its own NPD (GKE, AKS), on OpenShift (no privileged SCC binding), or on Talos (restricted namespace) |
| `CheckGKETCPXOInterfacesCoherence` | The final resolved kubeflow-trainer `tcpxoInterfaces` value matches the mapping the recipe records in `configuration.gke.tcpxoInterfaces` |
| `CheckNVSentinelDriverLabelDetectable` | Where the GPU Operator does not own the driver and no driver pod exists (driver ships in the node image), NVSentinel sets `labeler.assumeDriverInstalled`, so its driver-label-gated DaemonSets do not come up half-rolled-out |
| `CheckNVSentinelRuntimeClassCoherence` | NVSentinel metadata-collector `runtimeClassName` matches the RuntimeClass the GPU Operator creates from `operator.runtimeClass`, so its pods are not rejected at admission |
| `CheckNVSentinelTracingEndpointRequired` | NVSentinel distributed tracing is not enabled without an OTLP collector endpoint |
| `CheckNKTPExportersHaveBackend` | With NKTP's bundled `otel-lgtm` disabled, each of its five backend exporter endpoints (`gateway_metrics`, `gateway_logs`, `gateway_traces`, `watchdog`, and `watchdog.sidecar`, each at `otelcol.config.exporters.otlp_grpc.endpoint`) is set explicitly, since the chart default targets `otel-lgtm`; a null or blank value counts as unset. A `--dynamic` `otel-lgtm.enabled` counts as disabled; a `--dynamic` endpoint counts as set. Wired at `severity: error`. |
| `CheckWorkloadMapKartaOwnership` | Rejects `workload-map` with `runai-cluster` because both known charts manage `kartas.run.ai`. Checks the full recipe even for subset bundles. Matches chart names across repositories and treats an applied inventory chart binding for either component as a potential owner even when the binding renames the chart. Wired at `severity: error`. Skips the check if either component is absent, disabled, manifest-only, or uses a different chart without an applied inventory chart binding. |
| `CheckSnapshotSharedStorageClass` | Snapshot's ReadWriteMany checkpoint claim names a StorageClass in the values the bundle emits (`storage.pvc.storageClass`, which `--shared-storage-class` also sets), unless `storage.pvc.create` is false there (an existing claim); a blank value counts as unset, a `--dynamic` path on or above `storage.pvc.storageClass` counts as set, and a `--dynamic` `storage.pvc.create` counts as true. With none, the claim binds only on a cluster whose default class supports ReadWriteMany. Wired at `severity: warning`. |
| `CheckNVSentinelNicHealthMonitorRequiresMetadataCollector` | `nic-health-monitor` is not enabled without `metadata-collector` (or a `nicInclusionRegexOverride`), which would otherwise discover zero devices |
| `CheckNVSentinelPreflightDCGMReachable` | The preflight DCGM check's hostengine address resolves to a served Service (gpu-operator present, not relocated, and `dcgm.enabled`) |
| `CheckNVSentinelPreflightGangSchedulerRequired` | Preflight gang coordination against KAI PodGroups is not enabled unless a component that installs the PodGroup CRD is enabled: `kai-scheduler`, or `runai-cluster`, whose chart bundles KAI |

Registered in `pkg/bundler/validations/checks.go::init()`.

### ValidationFunc signature

Fixed (`pkg/bundler/validations/interface.go`):

```go
type ValidationFunc func(
    ctx context.Context,
    componentName string,
    recipeResult *recipe.RecipeResult,
    bundlerConfig *config.Config,
    conditions map[string][]string,
) (warnings []string, errors []error)
```

- `componentName` is the registry name; resolve component refs via `recipeResult.ComponentRefs`.
- `bundlerConfig` exposes CLI flags and merged values.
- `conditions` is the YAML block, not the resolved criteria — use `checkConditions(recipeResult, conditions)` to gate.

### Adding a new function

1. Implement in `pkg/bundler/validations/checks.go` matching `ValidationFunc`.
2. Register: `registerCheck("CheckMyCondition", CheckMyCondition)` in `init()`.
3. Wire into a component's `validations:` block in `registry.yaml`.
   A check wired at `warning` severity, or with an empty or unrecognized
   one, also needs its own code: add the
   constant and its `warningCatalog` description and map the function in
   `builtInValidationCodes` (all in `pkg/bundler/warnings.go`), list the code
   in `wantWarningCodes` and the function and code in the `builtIns` table of
   `TestRecordValidationFindings` (both in `pkg/bundler/warnings_test.go`),
   and add a row to
   [Bundle warning codes](../user/bundling.md#bundle-warning-codes).
   `TestStockWarningValidationsHaveCodes`, `TestWarningCatalog`,
   `TestRecordValidationFindings` and `TestBundleWarningCodesDocumented` each
   fail until their own part is done.
4. Add a table-driven test in `checks_test.go` exercising every condition branch with synthetic `RecipeResult` and `bundlerConfig`. No cluster, no network.

### Common pitfalls

- **Function name typo in YAML.** Fails closed — `RunValidations` raises
  `ErrCodeInvalidRequest` ("unknown validation function") rather than
  skipping the check. Add a test that calls `Get("...")` for every
  shipping check.
- **Returning an error when you mean a warning.** Errors stop the
  bundle. If the user can ship through it, return a warning.
- **Network or K8s calls.** Bundle must work offline. Push cluster
  probes to surface 2 or 4.

## Chainsaw health checks

A **chainsaw health check** is a YAML test in
`recipes/checks/<component>/health-check.yaml` that asserts a
deployed component's state. Runs against a real cluster (typically a
Kind cluster after `aicr bundle` + `helm install`) via the
[Chainsaw](https://kyverno.github.io/chainsaw/) test runner.

The same assertion file now powers TWO surfaces:

1. **`make check-health` / `make check-health-all`** — local Kind-cluster
   sanity invoked manually by chart authors. `check-health-all` sweeps
   only registry-linked components (`registry.yaml`'s
   `healthCheck.assertFile` entries); an opt-in-only check like
   `nvsentinel-observability` or `nvsentinel-preflight` runs via
   `check-health COMPONENT=<name>`.
2. **`aicr validate --phase deployment`** — registry-declared content is
   loaded into `ComponentRef.HealthCheckAsserts` during recipe
   resolution (PR #1219) and executed by the deployment validator's
   chainsaw runner (PR #1220). Since #1236 the runner is **pure Go**:
   `pkg/chainsaw/inprocess.go` unmarshals the
   `chainsaw.kyverno.io/v1alpha1` Test, walks `spec.steps[].try[]`, and
   dispatches `assert` / `error` to kyverno-json's `checks.Check` engine
   against live cluster state. No external binary is shipped in the
   deployment validator image. CLI output is source-tagged `[chainsaw]`
   vs `[expectedResources]` so operators can disambiguate when both
   paths report on the same component.

Only surface 1 still needs the `chainsaw` binary, and only on the
developer's machine — that is why `.settings.yaml` keeps the
`testing_tools.chainsaw` pin and `tools/update-chainsaw-checksums`.

The **readiness gate** (`cmd/gate`, image `ghcr.io/nvidia/aicr-gate`,
emitted by `aicr bundle --readiness-hooks`) is a third consumer of the
same executor. It shelled out to an embedded `chainsaw` binary until
PR #2038 removed it; that binary was the gate image's only source of
HIGH CVEs and upstream ships no release that fixes them. It calls `chainsaw.Run`
against a dynamic client built from the Job's read-only ServiceAccount,
so `pkg/chainsaw` is the single assertion engine for validator and gate
alike. The gate's `--namespace` flag survives as the default namespace
for resource blocks that omit one (`defaultNamespaceFetcher` in
`pkg/chainsawgate/runner`), preserving what `chainsaw --namespace` did.

A Test that declares no `assert`/`error` operation is rejected rather
than passing vacuously (#2040); a check that is intentionally a no-op —
today the four `*-ocp-olm` components, whose readiness is enforced by
the bundler's `--readiness-hooks` gate instead — must say so with the
`aicr/no-op-check: "true"` annotation on the Test.

Three sibling shapes are rejected for the same reason — each one would
otherwise report a component healthy without having evaluated what it
claims to (#2051):

- **Empty content.** A blank, whitespace-only, or comments-and-`---`-only
  entry has no Test to carry the no-op annotation, and used to reach
  `assertRawResources` and pass on zero documents.
- **A mixed stream.** Once any document is a chainsaw Test the whole
  stream routes to the in-process executor, and nothing else reads it, so
  a non-Test document alongside it was evaluated by no path at all. Only
  Test documents may share a stream; a trailing `---`, a comment-only
  document, and an explicit `null` are punctuation, not content.
- **Both `assert` and `error` on one operation.** Chainsaw evaluates one
  action per operation and the executor reaches `assert` first, so the
  negative check silently never ran. Split them into separate `try`
  entries.

**Indeterminate is not a verdict.** The gate reports `Unknown`, not
`Fail`, when a component's state was never established — a discovery
outage, an apiserver 5xx, a forbidden read. Those surface as
`ErrCodeUnavailable`, which `pkg/chainsaw` never treats as terminal, so
it retries for the whole budget and can only surface it once the budget
runs out. Exit codes are unchanged (`Fail` and `Unknown` gate
identically), but the distinction points the operator at a broken
cluster instead of a broken component.

A no-match from the RESTMapper is held to the same standard: it resolves
to `ErrCodeNotFound` — the immediate-pass path for a negative `error:`
assertion — only when the retry ran against discovery performed after the
lookup began *and* the kind's own API group was fully enumerated.
client-go drops `ErrGroupDiscoveryFailed` whenever partial results exist,
so a kind in an unreachable group arrives as a bare `NoKindMatchError`;
`resolveMapping` consults the same cached discovery client the mapper
resolves through to tell the two apart. The scope is deliberately one
group: real clusters routinely carry a broken aggregated APIService, and
treating any partial failure as global would strand every negative
assertion.

**Registration.** A component opts in by declaring
`healthCheck.assertFile` in `recipes/registry.yaml`:

```yaml
components:
  - name: nfd
    healthCheck:
      assertFile: checks/nfd/health-check.yaml
```

The path is relative to `recipes/`. `make check-health COMPONENT=<name>`
invokes Chainsaw against
`recipes/checks/<name>/health-check.yaml` (no-cluster flag has no
effect here — chainsaw always needs a real cluster).

**Assertion file** is plain Chainsaw:

```yaml
apiVersion: chainsaw.kyverno.io/v1alpha1
kind: Test
metadata:
  name: gpu-operator-health-check
spec:
  timeouts: { assert: 5m }
  steps:
    - name: validate-deployment-exists
      try:
        - assert:
            resource:
              apiVersion: apps/v1
              kind: Deployment
              metadata: { name: gpu-operator, namespace: gpu-operator }
              status: { (availableReplicas > `0`): true }
```

Use Chainsaw's `assert` (expected match) and `error` (unexpected match
must not exist). Always include an existence guard before phase
assertions so an empty namespace can't yield a vacuous pass. See the
[Chainsaw assert reference](https://kyverno.github.io/chainsaw/latest/operations/assert/)
for the full operator list.

**Read-only allowlist.** Registry-declared assert files MUST use only
`assert` and `error` operations. The deployment validator Job runs
under a ServiceAccount bound to cluster-admin, so registry content is
restricted at runtime to read-only Chainsaw operations
(`pkg/chainsaw/allowlist.go`). Any other operation (`script`,
`apply`, `create`, `delete`, `patch`, `update`, `wait`, `command`,
`sleep`, `podLogs`, `events`, `describe`, `get`) is rejected with
`ErrCodeInvalidRequest`, as is an operation that sets both `assert` and
`error`. PR-time enforcement shipped in #1223:
`pkg/chainsaw.TestValidateTestReadOnly_RegistryContent` walks every
registry-declared assert file against this allowlist under `make qualify`,
so violations are caught before they ever reach the validator.

**CRD assertions.** Every CRD a health check asserts must be backed by an
in-tree record of what AICR installs, so a chart bump that renames or drops a
CRD fails at PR time, before any cluster runs the check.
`TestHealthCheckCRDAssertionsAnchored` in `tools/crd-inventory` enforces this
offline under `make test`. It checks each registry health check at the
registry pin, and each health check a leaf recipe deploys at that leaf's pin,
including an overlay's inline `healthCheckAsserts`:

- A Helm component's generated `recipes/components/<name>/crds.yaml` has one
  entry per pinned chart, keyed by repository, chart and `sourceVersion`. Each
  CRD asserted against a pin must appear in the list that pin's entry gives the
  asserting recipe, or in the component's vendored `manifests/`.
- A component with no chart, such as an OLM or manifest-only wrapper, may
  assert only CRDs that some in-tree inventory or vendored manifest defines.
- A `crds.yaml` may hold only entries for pins some CRD assertion is checked
  against.

`make crd-inventory` renders each such chart with `--include-crds` once for
each set of values a recipe asserting against it deploys. The registry pin
uses the component's `values.yaml`. A leaf uses its merged `valuesFile` and
inline `overrides`, as the bundler does. At the registry pin, an entry's
`crds` lists the CRDs the chart installs with `values.yaml`. Its `variants`
list the leaves whose values install a different list, and that list. A leaf
not named in `variants` gets `crds`. The tool rewrites the inventories and
deletes any inventory no CRD assertion needs. Run it after bumping a pin, in
the registry, an
overlay, or a mixin, of a component whose check asserts a CRD, after changing
that component's values, and after adding or removing a CRD assertion. It
reports every asserted CRD missing from the render with the asserting
recipe's values, such as a CRD from a subchart a leaf's values turn off. When
that leaf should not have the CRD, give it its own check, as described in
[Replace a component's health check in an overlay](../integrator/recipe-development.md#replace-a-components-health-check-in-an-overlay).
Some operators apply CRDs from their
own image at runtime, so their chart does not render them. `dynamo-platform`
applies all of its CRDs from a `crd-apply` init container, and
`network-operator` applies the nv-ipam CRDs when a NicClusterPolicy enables
nvIpam. Such components are listed in `imageCRDSources`, and the tool also
reads the CRDs from the image of the named container in the rendered chart.
`make crd-inventory-check` re-renders every chart and fails on a stale
inventory. It needs helm and network access, so `make qualify` does not run
it. The merge gate runs it on pull requests that change its inputs, and on
every push to `main`.

**Value-gate awareness (#1844).** A registry assert file is static — it
cannot see the component's effective Helm values. That is a problem for a
manifest whose whole resource is gated behind a value: e.g.
`--set nodewrightcustomizations:tuningEnabled=false` on a single-package
tuning manifest (`tuning-gke.yaml` / `tuning-generic.yaml`) suppresses the
entire `tuning` Nodewright CR, so an unconditional
`assert status.status: complete` would fail on a deliberately-untuned
cluster. The caller resolves this by rendering the component's manifests
with the effective values, from the selected recipe catalog
(`derive.NodewrightCRNames` in `pkg/validator/derive`), and the check skips
the assert when the render yields no matching CR — see
`gatedHealthCheckSuppressed` in
`validators/deployment/expected_resources.go`. The skip is **fail-closed**:
whenever the values keep the CR, the render still lists it and the assert
runs, so only an intentionally-absent CR is tolerated (a CR that *should*
deploy but is missing on the cluster still fails). The same render drives
the Go readiness check `verifyNodewrightReady`, so both surfaces agree on
which CRs to expect. After the readiness probes finish, the
`nodewright-customizations` assert is also skipped on a cluster whose operator
predates the `NodeWright` kind the assert names. The signal is the recipe's own
`nodewright-operator` pin (`resolveNodewrightGVR`). A pin below v0.18.0 (or no
usable pin) with only `skyhook.nvidia.com` served takes the legacy path, where
`verifyNodewrightReady` verifies each `Skyhook` by name, so a healthy legacy
cluster passes without a static assert that can never match. A v0.18.0+ pin
on a cluster that does not serve `nodewright.nvidia.com` fails closed — that
is a broken operator install, and a stale legacy `Skyhook` must not stand in
for the missing `NodeWright`. A discovery error also fails closed rather than
skipping. Discovery counts a group as served only once it lists the `nodewrights`
(or `skyhooks`) resource itself, and `verifyNodewrightReady` re-resolves that
on every poll. A recipe that renders Nodewright CRs polls through CRD
establishment and fails on timeout if neither group ever serves them. This
discovery-based skip is scoped to `nodewright-customizations`. Other
components' asserts are subject only to their own render-based suppression.

The suppression must be expressed **in the recipe** — an overlay-declared
component `overrides:` (how `tuningEnabled: false` ships as the AKS default)
or an inline `overrides:` in the recipe file — because that is what the
render sees. `aicr validate` renders the recipe's manifests from the
selected catalog, embedded or `--data`, before the validator Jobs run, and
passes the result in the validation input (`catalog.components`). Two
boundaries follow:

- **A bundle-time-only `--set` is not honored.** `aicr bundle --set
  nodewrightcustomizations:tuningEnabled=false` is applied in the bundler and
  never persisted to the recipe; `aicr validate` has no `--set` flag and
  reads the recipe as-is, so it renders *with* the CR and still expects it.
  To suppress the assert on a deliberately-untuned cluster, the value must
  live in the recipe (overlay default or inline `overrides:`), not a
  transient bundle flag. (`aicr recipe` likewise has no value `--set`, so the
  overlay/inline override is the only channel.) `Overrides` resolved from a
  `--data` overlay *are* honored, because recipe resolution runs CLI-side and
  bakes them into the serialized recipe before the Job receives it. The one
  bundle-time flag that *is* persisted is `--dra-eviction-node-label`: the
  bundler writes `enabled: true` onto the `dra-node-labeler` ref in the
  `recipe.yaml` at the bundle root, which is why post-deployment validation
  (the UAT readiness gate and conformance run, and the documented user
  workflows) reads that file rather than the original recipe (#2848).
- **`--workload-gate` is the exception, honored via the cluster.** The bundler
  writes the taint into the nodewright-operator values
  (`controllerManager.manager.env.runtimeRequiredTaint`), which the chart
  renders as the `RUNTIME_REQUIRED_TAINT` env on the controller-manager
  Deployment. The Go readiness check finds that Deployment by its
  `app.kubernetes.io/component=manager,control-plane=controller-manager`
  labels, so neither `fullnameOverride` nor `nameOverride` matters, reads the
  env from it
  (`runtimeRequiredTaints`), and gates
  on exactly that taint plus the legacy `skyhook.nvidia.com=runtime-required:NoSchedule`
  the operator still removes during its deprecation window, so an arbitrary
  key, value, or effect passed at bundle time is what the validator waits to
  see cleared. When the Deployment or env is absent it falls back to the two
  chart defaults. A list error or more than one matching Deployment fails
  closed, and the same cardinality check fails the operator's health check.

A component whose `manifestFiles` or `valuesFile` exist only in a `--data`
directory is rendered from that directory, because the render reads the
selected catalog. A file the catalog cannot serve, or a manifest that does
not render, stops the run before any Job launches: an error, never a false
pass.

**Chart-shape constants are pinned to the charts (#2629).** The Go readiness
checks hardcode facts that upstream charts define, not AICR:
- the `NodeWright` CR's group, version, and resource;
- the chart's default runtime-required taint;
- the operator controller-manager Deployment's selector labels;
- the DRA driver's `-kubelet-plugin` DaemonSet suffix.

`validators/deployment/testdata/chart_contracts.yaml` records what the pinned
charts actually render. Under `make test`, `TestChartContractsMatchRenderInputs`
fails when a pin in `recipes/registry.yaml`, or the values the base overlay
resolves for one of those charts, changes without the file being re-rendered
(leaf-overlay value overrides are not covered), and
`TestValidatorConstantsMatchChartContracts` fails when a constant disagrees
with the file. After such a change, regenerate it (needs helm and network):

```bash
AICR_UPDATE_GOLDEN=1 go test ./validators/deployment/ -run '^TestChartContractsMatchPinnedCharts$' -count=1
```

Then update any constant the second test reports. Without `AICR_UPDATE_GOLDEN`,
the same test checks the committed file against the live charts; like the
nvsentinel render tests, it is skipped under `-short`. Operator behavior the
chart does not render, such as which of two served kinds carries status, is
outside this check.

**Running:**

```bash
make check-health COMPONENT=gpu-operator   # one component
make check-health-all                      # every registry-linked component
make validate-local RECIPE=recipe.yaml     # full pipeline in Kind
```

### Timeout budgeting

During `aicr validate --phase deployment`, registry health checks in
`recipes/checks/<component>/health-check.yaml` run in-process inside
the `expected-resources` check (`pkg/chainsaw/inprocess.go`).

A Test's `spec.timeouts.assert` is the **whole-Test budget** — one
deadline shared across every step and retry. Slurm's
[`health-check.yaml`](https://github.com/NVIDIA/aicr/blob/main/recipes/checks/slinky-slurm/health-check.yaml)
uses `assert: 7m` so workload-readiness steps can converge before the
pod-phase guard runs.

The authored value can only **shorten** the caller's budget, never
extend it: the effective deadline is `min(spec.timeouts.assert,
caller budget)`. The caller budget is `defaults.ChainsawAssertTimeout`
for the deployment validator and the gate's `--timeout`
(`defaults.ReadinessGateExecTimeout`, 2m) for a readiness Job. This
restores what the removed chainsaw-exec path enforced by wrapping the
subprocess in an independent outer `context.WithTimeout`; running
in-process, the authored value had been substituting for the caller
budget outright, letting registry- or integrator-authored content
overrun `--timeout` by any factor it chose. No in-tree check changes
behavior — every authored value is at or below its caller's budget —
but a readiness test copied from a validator check (`assert: 5m`) is
now capped at the gate's 2m per evaluation rather than overrunning it.

The `expected-resources` catalog timeout (8m in
`recipes/validators/catalog.yaml`) is the **outer** envelope for the
check's own budget (`AICR_CHECK_TIMEOUT`). It must exceed the longest
in-tree `assert` value plus headroom for pre-chainsaw work, chainsaw
teardown, and log flush (`defaults.JobEnvelopeMargin`). If assert runs
too close to that catalog deadline, the check's own context can expire
before chainsaw reports the failing step — operators see truncated
output instead of a useful failure. The Job's `activeDeadlineSeconds`
(this catalog timeout plus `defaults.ValidatorJobDeadlineHeadroom`) is
a separate, later backstop and no longer the deadline this margin
protects against. Raise the catalog `timeout` in tandem when you need
a longer assert budget (`TestExpectedResourcesCatalogEnvelope` guards
this).

## Constraint evaluation algorithm

`pkg/constraints` is shared by surface 1, surface 2's recipe
constraints, and the readiness pre-flight gate. The evaluation flow:

0. **Name dispatch.** `constraints.Evaluate` first matches the
   constraint name against the node-set form
   `NodeTopology.gpu-nodes.label`
   ([#1755](https://github.com/NVIDIA/aicr/issues/1755)), which has its
   own value grammar and evaluator and never reaches the steps below.
   Every other name proceeds through the scalar flow.
1. **Parse.** `ParseConstraintExpression(expr)` strips whitespace,
   finds the **longest** matching operator prefix (so `>=` wins over
   `>`), splits into `{Operator, Value}`. Empty value → `ErrCodeInvalidRequest`.
2. **Classify.** Operators other than `Exact`/`EQ`/`NE` are always
   version comparisons. `EQ`/`NE` are version comparisons iff the
   value passes `looksLikeVersion` (starts with digit, has a dot,
   optional `v` prefix). Everything else is string.
3. **Evaluate** against the snapshot measurement. Version compares
   route through `version.Version.Compare` (semver-aware). String
   compares are case-sensitive equality.
4. **Errors propagate, not bools.** A value declared as `>= 1.32.4`
   that fails to parse as a version returns
   `errors.WrapWithContext(ErrCodeInvalidRequest, "cannot parse
   actual version", err, ...)` — not `false`. The caller (validator
   pre-flight gate) must surface this as a failed constraint, not a
   passing one. This is the fail-closed invariant.

Tolerance and range semantics (e.g. NCCL's 10% slack) live in the
**check** that produces the measurement, not in the operator. The
operator vocabulary stays minimal on purpose.

## Result classification

`pkg/validator/outcome` is the one classifier of
[ADR-034](https://github.com/NVIDIA/aicr/blob/main/docs/design/034-validation-results-and-evidence-trust.md).
It gives every declared check one result word, every requested phase a state,
and the run a verdict. It reads only what minimal redaction keeps: the test
name, its status, and the `observationOnly`, `skipReason` and `failReason`
extras. So every consumer computes the same outcome from the same report, and
none keeps its own copy of the rules. Classification never changes a CTRF status
or an exit code; only [strict results](#strict-results) turns it into a failure.

A list of requested phases is deduped by `validator.UniquePhases`, keeping the
first occurrence, before it is run or classified.

The classifier is called from:

- `Client.CombinedReport`, which writes the `--output` report;
- the evidence emitter, after redaction, which stamps the full run outcome on
  each bundled `ctrf/<phase>.json` before it is digested;
- CNCF aggregation and the corroboration dashboard, which read "observed" from
  it;
- the SDK facade's CNCF rendering, which refuses a report with a `withheld`
  check.

The outcome is the `ctrf.Outcome` type at
`results.environment.extra.outcome`. `outcome.ResultVocabulary` (`1`) versions
the observation-only list and the mapping from reason codes to result words;
changing either bumps it.

### Result words

| Result | CTRF result it comes from |
|--------|---------------------------|
| `demonstrated` | `passed` |
| `observed` | `passed` with `observationOnly: "true"`, or any pass of a listed observation-only check (today `cluster-autoscaling`) |
| `failed` | `failed` |
| `indeterminate` | `other`, `pending` or an unknown status; `failed` with `failReason: deadline-exceeded`; `skipped` with `crashed` |
| `withheld` | `skipped` with `named-in-skip-checks` |
| `not-run` | `skipped` with `fail-fast`, `canceled`, `timed-out` or `no-cluster`; or the phase has no report |
| `not-applicable` | `skipped` with `not-applicable` |
| `unsupported` | `skipped` with `unsupported` |
| `skipped` | `skipped` with any other code, including `unattributed`, or none |
| `missing` | a declared check with no result in its phase's report |
| `unexpected` | a result for a check the phase does not declare |

A check entry carries the `reason` code that decided its word, when there is
one. A check with more than one result keeps the first word in this order:
`failed`; `indeterminate`; `unsupported`, `withheld` or `not-run`; `observed`;
`demonstrated`; `skipped` or `not-applicable`. So one observation keeps a
check from being `demonstrated`.

A phase takes the first state that applies, and the verdict is the first of
these among the requested phases:

| State | Applies when |
|-------|--------------|
| `failed` | a check is `failed` |
| `indeterminate` | a check is `indeterminate` or `missing`, or the phase was interrupted |
| `incomplete` | a check is `unsupported`, `withheld` or `not-run` |
| `demonstrated` | a check is `demonstrated` |
| `observed` | a check is `observed` |
| `skipped` | none of the above, including a phase that declares no checks |

The synthetic `validation-interrupted` entry is not a check. It sets the
phase's `interrupted` field. The orchestrator records it only when no check
result already blocks the interrupted phase, so an interrupted phase can read
`indeterminate` without the field.

### Strict results

`outcome.StrictFindings` is the one copy of the ADR-034 strict rule. It reads
only the `ctrf.Outcome`, never test statuses or the recipe, and returns a
finding for each requested phase that fails, or one `run` finding when no phase
was requested. A phase passes when it is
`demonstrated`, `observed`, or `skipped` with no check that applies (a result
other than `unexpected` or `not-applicable`), and has no `unexpected` check.
Every other state fails, including an empty or unknown one. A nil outcome
returns `ok == false`, which callers must not read as a pass.

The evidence verifier calls it on the outcome it recomputes, for
`aicr evidence verify --strict-results`.

`aicr.StrictResultsError` wraps it for the SDK. The CLI calls that function for
both the `--strict-results` exit and the notice printed when the mode is unset,
so the three cannot disagree. See
[Exit modes](../user/validation.md#exit-modes) for the user-facing behavior.

### Orchestrator reason codes

The orchestrator records why a check has no verdict of its own as a code, never
as free text. The codes are constants in `pkg/validator/ctrf/extra_keys.go`.

| Key and code | Recorded when |
|--------------|---------------|
| `skipReason: named-in-skip-checks` | The caller withheld the check with `--skip-check`. It keeps this code under `--fail-fast` and `--no-cluster`. |
| `skipReason: fail-fast` | An earlier phase failed under `--fail-fast`. |
| `skipReason: canceled` | The run was canceled before the check started, in the phase it was interrupted in; checks in phases never reached are `not-run` with no `reason`. |
| `skipReason: timed-out` | The run's deadline passed before the check started, in the phase it was interrupted in; checks in phases never reached are `not-run` with no `reason`. |
| `skipReason: no-cluster` | The run used `--no-cluster`. |
| `skipReason: crashed` | Exit `2` with an empty termination message, from a result carrying the trusted `resultSchema` stamp and the Job's nonce. `validators.Run` writes a message on every deliberate skip, so this is a crash. |
| `skipReason: unattributed` | Exit `2` with an empty termination message and no such stamp: a crash and a skip look the same. |
| `failReason: deadline-exceeded` | The check's Job outlived its deadline. The status stays `failed`. |

`crashed` and `unattributed` replace any `skipReason` the check printed, and
leave the status `skipped`. `not-applicable` and `unsupported` are defined and
publishable, but nothing records them yet.

A phase the run never started under `--fail-fast` or `--no-cluster` lists only
the checks the recipe declares for it.

## Validation baseline

The validation baseline pins what today's code reports for a fixed set of runs, so that every change to validation results or evidence shows up as a reviewed diff in committed golden files. It is step 2 of the [ADR-034](https://github.com/NVIDIA/aicr/blob/main/docs/design/034-validation-results-and-evidence-trust.md) adoption plan ([#3923](https://github.com/NVIDIA/aicr/issues/3923)). Nothing in it touches a cluster, the network or a GPU, and `make test` runs all of it.

**What is pinned, and where.**

| Golden | Location | Built from |
|---|---|---|
| Every stock leaf recipe's declared checks per phase | `pkg/validator/v1/testdata/baseline/declared-checks.yaml` | The embedded catalog, resolved live |
| Phase results: per-check CTRF results, extras, skip codes, phase status, and the run's error | `pkg/validator/testdata/baseline/<scenario>/phases.json` | The scenario, run through the real orchestration against a fake cluster |
| Exit code, and the combined report `--output` writes | `pkg/cli/testdata/baseline/<scenario>/{exit,report}.json` | `phases.json` |
| The default (minimal) evidence predicate and the redacted reports the bundle carries | `pkg/evidence/attestation/testdata/baseline/<scenario>/` | `phases.json` |
| `aicr evidence verify` output for that unsigned bundle | `pkg/evidence/verifier/testdata/baseline/<scenario>/verify.json` | `phases.json` |
| CNCF requirement outcomes for the run's combined report, on the checklist the snapshot's Kubernetes minor selects | `pkg/evidence/cncf/testdata/baseline/<scenario>/requirements.json` | `phases.json` |

The scenarios, defined in `pkg/validator/testdata/baseline/scenarios.yaml`, run on one representative recipe, `h100-eks-ubuntu-training-kubeflow`. Its resolved form is frozen in `pkg/validator/testdata/baseline/recipe.yaml`, because the live recipe changes with every chart bump. A test fails if the frozen copy's declared checks drift from the live leaf's. Stage 1 also writes `snapshot.yaml` beside it, the snapshot the runs were checked against, which the evidence goldens build from. The shared helpers (loading a scenario, comparing a golden, normalizing a report) live in `pkg/validator/baselinetest`. Each scenario's fake validator checks print what an image built on `validators.Run` prints: the result stamp with the Job's nonce, and a termination message on a deliberate skip. The scenarios are:

- `all-pass`, `check-fails` and `fail-fast`: the normal paths, and a deployment failure with and without fail-fast.
- `self-skip-reason`: a check that skips itself with a reason code.
- `all-skipped-live-phase`: every performance check skips itself ([#4621](https://github.com/NVIDIA/aicr/issues/4621)).
- `goroutine-panic-stamped` and `exit-2-unstamped`: exit 2 after the stamp with no termination message, and exit 2 with no stamp ([#4622](https://github.com/NVIDIA/aicr/issues/4622)).
- `recovered-panic`: a check panics and `validators.Run` exits 4.
- `timeout`: a check outlives its Job deadline, and the Job fails with `DeadlineExceeded` after its pod is gone. The SIGTERM variant, where the check reports exit 3 before its pod goes, and the orchestrator's own wait expiring are not pinned.
- `no-cluster` and `skip-check`: `--no-cluster` ([#4623](https://github.com/NVIDIA/aicr/issues/4623)) and a check withheld with `--skip-check`.
- `observation-only`: an observation-only check passes without its `observationOnly` marker.
- `interrupted`: the run is canceled once a conformance check's Job is created, before its pod starts.

**Tokens.** Values that move between runs or with the frozen recipe's canonical form are replaced: report timestamps by `2026-01-01T00:00:00Z` and durations by 0, and the catalog digest, the recipe and manifest digests, the bundle's temporary directory and the attestation time by `<catalog-digest>`, `<recipe-digest>`, `<manifest-digest>`, `<bundle>` and `<attested-at>`. CTRF and BOM digests are kept: their inputs are fixed.

**Regenerating.** A golden that differs fails its test. When the change is intended, regenerate in this order, read the diff, and add a line under [Deltas](#deltas):

```shell
AICR_UPDATE_GOLDEN=1 go test -count=1 ./pkg/validator/ ./pkg/validator/v1/ -run Baseline
AICR_UPDATE_GOLDEN=1 go test -count=1 ./pkg/cli/ ./pkg/evidence/... -run Baseline
```

Downstream goldens are built from the committed `phases.json`, so the first command must run before the second. To refresh the frozen recipe after its declared checks change, run `AICR_REFREEZE_BASELINE_RECIPE=1 go test -count=1 ./pkg/validator/v1/ -run TestBaselineFrozenRecipeMatchesLiveLeaf`, then regenerate.

### Deltas

Each pull request that changes a baseline golden on purpose adds one line here: the pull request, the scenarios it changes, and why.

- #4694, ADR-034 step 3: reason codes and the outcome field. `fail-fast` and `no-cluster` list only declared checks, with those codes; `goroutine-panic-stamped` records `crashed` (outcome `indeterminate`), `exit-2-unstamped` `unattributed` (`skipped`), `interrupted` `canceled`, and `timeout` `failReason: deadline-exceeded` (`indeterminate`); `all-skipped-live-phase` performance reads `skipped`. Every `report.json` and bundled CTRF report carries the outcome, predicates record redaction `v18` with new CTRF digests, and CNCF requirement reasons change with the codes. No exit code changes.
- #4472, ADR-033 phase two: the minimal-evidence policy omits the per-test scale record. Every `verify.json` and `predicate.json` records redaction `v19` and lists `ctrf.tests.omit:scale` among the applied rules, and the CNCF submission READMEs name `minimal` `v19`. No scenario's verdict, outcome or exit code changes.

## Testing checklist

Patterns common to all four surfaces.

- **`--no-cluster` is mandatory** for any test that touches
  `pkg/validator` or `aicr validate` outside an explicit live-cluster
  fixture. `validator.New(validator.WithNoCluster(true))` for unit
  tests; the `--no-cluster` CLI flag for e2e and chainsaw. When
  `NoCluster` is true, RBAC and Jobs are skipped, all checks report
  `skipped - no-cluster mode`, but constraints still evaluate.
- **Table-driven tests.** Required for multi-case logic per CLAUDE.md.
  See `pkg/constraints/evaluate_test.go` and
  `pkg/bundler/validations/checks_test.go` for the canonical shapes.
- **Synthetic inputs.** Component validations take a hand-built
  `RecipeResult` and `bundlerConfig`. Container checks take a
  `validators.Context` with `fake.NewClientset(...)`.
- **Chainsaw against Kind.** `make check-health COMPONENT=<name>`
  runs against the local Kind cluster set up by `make dev-env`. KWOK
  cannot host chainsaw checks that need real workloads — see
  [tests.md](tests.md#kwok-matrix-testing) for what KWOK does and doesn't
  cover.
- **CTRF output.** Container checks emit JSON via the runner. Assert
  on status/message in integration tests, not raw stdout.

## Common pitfalls

- **`slog.Warn; continue` on a constraint or `ValidationFunc` parse
  error.** Masquerades broken YAML as passing. Fail closed — return
  `ErrCodeInvalidRequest`. (CLAUDE.md anti-pattern.)
- **Function-name typo in `registry.yaml` `validations:` block.**
  Fails closed — `RunValidations` raises `ErrCodeInvalidRequest`
  ("unknown validation function"). Add a registry-lookup test for every
  shipping function.
- **`yaml.Marshal` on `map[string]any` for output that feeds CTRF or
  a digest.** `yaml.v3` walks randomized Go map order. Use
  `serializer.MarshalYAMLDeterministic`.
- **Container check that requires a real GPU node profile.** KWOK
  fakes labels and topology but not GPU runtime. Gate such checks
  behind a `nvidia.com/gpu` resource check that lets KWOK runs Skip
  cleanly.
- **Network calls in a component validation.** Bundle must work
  offline. Push to a container check or chainsaw check instead.
- **Re-pushing the same image tag during dev (`:dev`).** K8s default
  `IfNotPresent` keeps the stale image on previously-pulled nodes.
  Suffix per iteration (`:dev-v1`, `:dev-$(git rev-parse --short HEAD)`).

## See Also

- [recipe.md](recipe.md) — recipe overlays and the `validation:` block
- [tests.md](tests.md#kwok-matrix-testing) — recipe matrix tests without GPU hardware
- [Validator Extension Guide](../integrator/validator-extension.md) — external validators via `--data`
- [CLAUDE.md](https://github.com/NVIDIA/aicr/blob/main/.claude/CLAUDE.md) — anti-patterns: fail-closed gates, `slog.Warn; continue`, watch-over-poll, `--no-cluster`
- [Validator V2 ADR](https://github.com/NVIDIA/aicr/blob/main/docs/design/002-validatorv2-adr.md) — container-per-validator architecture decision
- [Validator Catalog](https://github.com/NVIDIA/aicr/tree/main/recipes/validators) — authoritative `catalog.yaml`
