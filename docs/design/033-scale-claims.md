# ADR-033: Signed Scale Claims for Recipes

## Status

**Proposed** — 2026-11-25. Answers
[#2429](https://github.com/NVIDIA/aicr/issues/2429) under the scalability
epic [#2427](https://github.com/NVIDIA/aicr/issues/2427). Adds an evidence
kind beside [ADR-007](007-recipe-evidence.md)'s and builds on
[ADR-030](030-node-count-sizing.md)'s sizing. The check is built
under [#2432](https://github.com/NVIDIA/aicr/issues/2432) and the
component requalification under
[#2430](https://github.com/NVIDIA/aicr/issues/2430).

## Decision Summary

A recipe opts in with a `validation.scale` contract that names the
workloads whose cost grows with cluster size, the units each grows with,
and the scenarios to run. The contract changes no deployed value.
`aicr validate --phase scale` runs the scenarios with kube-burner against
an environment that whoever runs it provides and declares. Environments
are defined as data, in AICR's shipped file or the tester's own, and each
lists the criteria it can validate, such as API latency or controller
stability. AICR builds no environment and depends on no simulator. The
signer signs the result as a new evidence kind, `scale-evidence/v1`,
which is kept apart from recipe-test evidence. Any consumer can compute a
recipe's claim from its signed runs at any time: for each environment,
the node counts and load densities that passed every criterion that
environment validates, together in one run. The consumer chooses whose
runs are admitted, with the same flags as `aicr evidence verify` and an
allowlist that caps the environment each signer may declare.
Each count carries the signer-declared environment, subject to any
admission cap. A recipe can carry a labelled simulated scale claim
without a real-node run. A recipe without the contract is unchanged.

## Problem

AICR cannot say that a recipe works at a given number of nodes.

- **No definition and no test.** `--nodes` is advisory. ADR-030 lowers
  controller memory from a stated count, based on production readings,
  but nothing tests a recipe at any size.
- **Every number so far comes from a production failure.** On GB300
  clusters of 1,700 to 2,700 nodes, these were OOM-killed:
  - the NFD master ([#3038](https://github.com/NVIDIA/aicr/issues/3038));
  - four controllers ([#3148](https://github.com/NVIDIA/aicr/issues/3148));
  - the nic-configuration-daemon
    ([#3149](https://github.com/NVIDIA/aicr/issues/3149),
    [#3698](https://github.com/NVIDIA/aicr/issues/3698)).

  These three have workarounds
  ([#3127](https://github.com/NVIDIA/aicr/pull/3127),
  [#3212](https://github.com/NVIDIA/aicr/pull/3212) and the #3698 fix).
  Separately, `aicr snapshot` overflows its 1 MiB ConfigMap at about 500
  to 700 nodes ([#3253](https://github.com/NVIDIA/aicr/issues/3253)), and
  that issue is open.
- **Cost grows with different units.**
  - gpu-operator grows with GPU nodes, and not with them alone.
  - Nodewright, and network-operator before v26.10.0, grow with pods.
    Nodewright was OOM-killed at 436 nodes and 18k pods.
  - The NIC daemon grows with the NicDevices in the whole cluster.
  - The NFD master grows with NodeFeature count times size.
- **Simulation is excluded from evidence.** Real GPU capacity at these
  sizes is rare, so most sizes can only be tested in simulation, yet AICR
  keeps simulated lanes out of the evidence it ingests
  ([UAT](../contributor/uat.md#the-simulated-gpu-slurm-lane)).

## Goals

- Any recipe opts in with data alone. A second recipe needs no code
  change.
- The claim states, for each environment, the node counts and densities
  that passed together, and the AICR version each was measured on. A
  consumer can tell from the claim alone whether it covers their
  cluster's size and density.
- Every count in a claim carries the environment its signer declared and
  what that environment validates.
- AICR builds no environment and knows no simulator. Anyone can define a
  new kind of environment as data.
- Every run is signed by whoever ran it and is verifiable offline. Each
  consumer chooses which signers to trust, as with `aicr evidence verify`;
  AICR holds no trust opinion of its own.
- The claim is deterministic: the same signed runs, resolved recipe, binary,
  trust inputs and environments file give the same claim, byte for byte. Two runs of
  the same scenario will differ; the claim reports each run's own
  numbers.
- Recipes, queries and bundles that do not opt in stay unchanged.

## Non-Goals

- **Provider control planes, etcd, DNS and CNI**, the non-goals of #2427.
  Every run names its control plane but does not qualify it.
- **Driver and firmware, NCCL and fabric, and image distribution.** Every
  claim lists them as not covered.
- **Partner acceptance** on partner clusters.
- **A claim for every recipe**, or a real-node count in every claim.
- **Changing deployed values.** Sizing stays as ADR-030 defines it.
- **Building environments.** Real GPU capacity, simulated nodes and the
  tools that make them are provided by whoever runs the check. NVIDIA's
  are in Appendix A.
- **Deciding whose runs are admitted, how often runs happen, or how old a
  point may be.** These are the consumer's choices. NVIDIA's are in
  Appendix A.

## Context

### Environments available today

The control plane is real in each of them. Only the node is simulated.

| Environment | Node | Can show | Cannot show |
|---|---|---|---|
| API-only | KWOK: a Node object and its pods, with no kubelet. Its GPU capacity, labels, ResourceSlices and agent objects (NodeFeature, NicDevice) are written for it | Load on central controllers and the control plane as object count grows. The API load is a lower bound, because no kubelet or agent runs | Per-node agents, pod startup, anything a kubelet does |
| GPU-simulated | Mokka: a real kubelet and real agents on a CPU node, with a mocked GPU. The node is an Incus container or a VM | Per-node agent cost, rollouts, API load from N agents | Anything that needs a real GPU, such as the GPU driver, DCGM or GPU workloads. On Incus containers, which are overcommitted 4:1, also real timings: pod startup and rollout times are upper bounds |
| Real | A GPU node | Driver, fabric and real timings | |

These are the tools NVIDIA uses today. They inform the first three
environment definitions (see Environments), but AICR depends on none of
them.

Mokka's KWOK support
([MEP-0008](https://github.com/NVIDIA/k8s-test-infra/blob/main/enhancements/meps/0008-fgo-integration/README.md))
is merged as a design, and its implementation
([NVIDIA/k8s-test-infra#1244](https://github.com/NVIDIA/k8s-test-infra/issues/1244))
is open. It publishes GPU capacity, GFD and NFD labels and ResourceSlices
for KWOK nodes, but no NodeFeature or NicDevice objects, which are what
the NFD master and the NIC daemon cache. Once it lands, a cluster that
combines the two needs a new environment definition, not a change to
AICR.

### The known failures

| Failure | Grows with | Cheapest environment expected to reproduce it |
|---|---|---|
| NFD master OOM (#3038) | NodeFeature count × size | API-only, with real-size NodeFeature objects |
| Controller OOM (#3148) | GPU nodes, or pods | API-only, with pods at a production density |
| NIC daemon OOM (#3149, #3698) | NicDevices in the cluster | GPU-simulated, with real-size NicDevices written for the simulated nodes |
| Snapshot overflow (#3253) | Distinct label values | API-only, with realistic per-node labels |

The right-hand column is an expectation. Back-testing each failure at the
version pin where it occurred will confirm or replace it, and the
environment definitions below will follow the results.

### What AICR already has

- **Validation.** Three phases: `deployment`, `conformance` and
  `performance`.
  - Checks publish results through `EmitExtra`.
  - Minimal redaction keeps only allowlisted keys and value shapes, and
    counts are limited to five digits.
  - Validators recognize KWOK nodes by the `kwok.x-k8s.io/node`
    annotation, and skip them with the reason `simulated-nodes`.
- **Recipe-test evidence.** ADR-007's predicate is `recipe-evidence/v3`,
  signed by whoever runs `aicr validate --emit-attestation`.
  - `aicr evidence verify` accepts any valid keyless signature unless the
    caller pins a signer with `--expected-identity-regexp` or a related
    flag. A key-signed bundle verifies only with `--key`, and an unsigned
    one is reported as pending.
  - The corroboration site classifies signers against
    `recipes/evidence/allowlist.yaml`, and admits unlisted signers as
    reported only.
  - Its ingest verifier rejects any predicate type or phase it does not
    know.
- **Simulated lanes.**
  - KWOK lanes ([ADR-003](003-scaling-recipe-tests.md),
    [-008](008-kwok-deployer-matrix.md),
    [-010](010-kwok-git-source-lanes.md)) test scheduling on a few
    simulated nodes.
  - A GPU-free Mokka lane deploys gpu-operator
    (`gpu-operator-mokka-test.yaml`).
- **Sizing.** ADR-030 is Proposed. Its implementation,
  [#3712](https://github.com/NVIDIA/aicr/pull/3712), is open and covers
  gpu-operator only.
- **Upstream SLOs.** The
  [Kubernetes SLOs](https://github.com/kubernetes/community/blob/master/sig-scalability/slos/slos.md)
  are:
  - mutating API calls: p99 ≤ 1s;
  - read-only calls: p99 ≤ 1s for one object, and ≤ 30s for a namespace
    or the cluster;
  - stateless pod startup, excluding image pull: p99 ≤ 5s.

  They hold up to 5,000 nodes
  ([thresholds](https://github.com/kubernetes/community/blob/master/sig-scalability/configs-and-limits/thresholds.md)).
  None covers DRA, such as how long a ResourceClaim takes to be allocated.

## Options

**A. Counts in the recipe**, such as `maxNodes: 2500`. Rejected: results
would change the digest the evidence signs, and the number would have two
sources.

**B. A scale criteria axis, or an overlay per band.** Rejected for the
reasons ADR-030 rejected its option B: it multiplies the recipe matrix and
selects a configuration by size.

**C. Scale results in recipe-test evidence**, with the simulated lanes
added to the allowlist's first-party entries. Rejected: simulated runs
would count toward the hardware corroboration the evidence site shows, and
a reader could not tell which results were simulated.

**D. The contract in the recipe, the counts in their own evidence kind.**
Chosen.

For the check, two alternatives were rejected:

- **A check family in the performance phase** would put hour-long
  control-plane runs among minutes-long data-plane benchmarks.
- **Driving kube-burner through kaps-bench**, the NVKE scale team's
  runner, would put a second orchestrator inside `aicr validate`.

AICR starts with kube-burner, run directly in a phase of its own, from
scenarios that kaps-bench exports as plain kube-burner configs. The runner
is not fixed: ClusterLoader2 support in kaps-shims is under
consideration. The criteria and the claim do not depend on the runner;
only the scenario configs and the runner pin are kube-burner's, so a
second runner would add a scenario format, not change the model.

## Decision

Adopt option D, as described below.

## Proposal

### Terms

- **Scenario:** a runner config, kube-burner for now, that creates load
  or restarts a controller. A recipe lists its scenarios under `checks`.
- **Run:** one `aicr validate --phase scale` against one cluster, signed
  as one bundle.
- **Environment:** a definition, declared by the signer, of what kind of
  nodes the cluster has and which criteria it can validate.
- **Criterion:** one pass/fail condition of a run, such as API read
  latency. It is unrelated to a recipe's `criteria`, the service and
  accelerator a recipe is selected by.
- **Admitted:** accepted by the claim's trust inputs.
- **Current:** the recorded inputs match the recipe this binary resolves
  and the validation inputs it ships (see Current and stale).
- **Point:** a passing run's node counts and densities, as a claim lists
  them.

### The contract

An overlay opts in with `validation.scale`. It is ordinary recipe data:

- it inherits and merges like the other phases;
- it flows into the resolved recipe and the bundle's `recipe.yaml`;
- the recipe digest covers it;
- `aicr query --selector validation.scale` returns it.

Names and numbers in this example are illustrative:

```yaml
spec:
  validation:
    scale:
      timeout: 8h
      checks: [scale-control-plane, scale-controller-restart]
      workloads:
        - {component: nfd, kind: Deployment, name: nfd-master, units: [nodeFeatures]}
        - {component: gpu-operator, kind: Deployment, name: gpu-operator, units: [gpuNodes]}
        - {component: network-operator, kind: DaemonSet, name: nic-configuration-daemon, units: [nicDevices]}
        - {component: nodewright-operator, kind: Deployment, name: nodewright-manager, units: [pods]}
```

- **`checks`** lists scenarios: catalog entries of phase `scale`, each a
  kube-burner config under `recipes/validators/scale/<scenario>/`, so a
  new scenario is a data change. `timeout` works as in the other phases.
- **`workloads`** lists what the `workload-stability` criteria watch,
  each in its component's namespace. A Deployment is a central
  controller and a DaemonSet a per-node agent. `units` lists what its
  cost grows with, one or more of `gpuNodes`, `totalNodes`, `pods`,
  `nicDevices` and `nodeFeatures`. Each sets which density the claim
  reports beside node counts: pods per node, NicDevices per GPU node or
  NodeFeatures per node, each as found at the run's peak. `gpuNodes` and
  `totalNodes` add none. When recipes inherit, `workloads` entries merge
  by component and name.
- **Which workloads to list.** List only workloads that every
  environment the recipe is validated in can run. A listed workload with
  no Ready pod stops the run (see Criteria), so a DaemonSet that needs a
  real GPU, such as the driver, stops every run on simulated GPU nodes.

The contract sets no load. How many pods each node carries, and how many
agent objects each node has, depend on how a cluster is used, not on the
recipe. The tester chooses them, the run records them, and the claim
reports them beside every node count (see The claim). An environment
that provides none of a unit's objects shows a density of 0, so its rows
cover no cluster that has them.

The loader fails closed with `ErrCodeInvalidRequest` on:

- empty `checks` or `workloads` after inheritance and merging;
- an unknown unit, or a workload with no unit;
- a workload `kind` other than `Deployment` or `DaemonSet`;
- a workload whose component is not in the resolved recipe;
- a check that is not a `scale` entry.

The contract selects nothing and renders nothing, so a bundle changes
only in its `recipe.yaml`. Profile-bearing recipes decode strictly, so a
release that reads the contract must ship before one writes it into such
a recipe
([ADR-022](022-artifact-maturity-and-deprecation.md) §3).

### Criteria

A criterion is one pass/fail condition that the check evaluates once per
run and records by name in the predicate. AICR defines the kinds of
criterion and how each is measured, so a new kind is a code change. The
bands file sets each kind's threshold, and each environment lists the
kinds it can validate (see Environments).

| Kind | One per | Passes when |
|---|---|---|
| `api-mutating-latency` | run | p99 of mutating API calls is within the band's threshold |
| `api-read-object-latency` | run | p99 of single-object reads is within the threshold |
| `api-read-list-latency` | run | p99 of namespace and cluster lists is within the threshold |
| `pod-startup-latency` | run | p99 startup of the timed pods, whose image is already on the nodes, is within the threshold |
| `workload-stability/central` | listed Deployment | the workload has no OOMKill and no restart during the run |
| `workload-stability/agent` | listed DaemonSet | the workload has no OOMKill and no restart during the run |
| `snapshot` | run | `aicr snapshot` completes at peak size |

Convergence times, such as how long a restarted controller takes to be
Ready, are measured and recorded but are not criteria in this iteration.

- **Which criteria a run has.** The recipe and the declared environment
  decide, and nothing else. A run has one instance of each per-run kind
  and one `workload-stability` instance per listed workload, limited to
  the kinds its environment lists. A kind the environment does not list
  is not evaluated.
- **Across scenarios.** Each scenario runs as its own Job, but a criterion
  is judged once per run. It passes only if it passes in every scenario.
  Latencies take the worst p99 of any scenario, and node counts and
  densities take their peak across scenarios.
- **Results.** Each criterion records `pass`, `fail` or `not measured`.
  `not measured` means the data was not available, such as API latency
  without API server metrics. A criterion the run did not evaluate also
  counts as `not measured`.
- **Watching workloads.** The check watches the listed workloads' pods for
  the whole run, so an OOMKill on a pod that is later deleted still
  counts. A restart that the run's own restart scenario causes does not.
  A listed workload of a kind the declared environment lists, with no
  Ready pod when the run starts, stops the check with `ErrCodeNotFound`
  before anything is signed. Ready status alone does not prove execution.
  A pass requires runtime evidence (such as kubelet container metrics by
  pod UID) covering every watched pod, including replacements, for its
  observed lifetime. Without that coverage, record `not measured`.
  An instance is named
  `workload-stability/<component>/<name>`.
- **A run's result per environment.** A run is judged in its own
  environment and in each environment of lower fidelity, every time on
  the criteria that environment lists, using the results the run
  recorded; nothing is measured again (see Environments). In each, it
  passes if all applicable instances are `pass`, and fails if any is
  `fail`. Otherwise it is ignored there, because only an explicit pass
  counts. A pass makes a point in that environment. A failure is listed
  in the claim and never removes a point (see The claim).

### Environments

AICR builds no environment. Whoever runs the check provides the cluster:
real GPU nodes, simulated nodes, or Node objects alone, built with any
tool. The check runs against what it finds, and reads no simulator's
annotation or marker.

An environment is defined as data, in a `ScaleEnvironments` file at
`aicr.run/v1beta1`. AICR ships one,
`recipes/validators/scale/environments.yaml`, and anyone can bring their
own (see Bringing your own). Each definition has:

- a `name`;
- a `description` of what is simulated;
- a `fidelity` rank;
- `criteria`: the criterion kinds it can validate;
- an optional `caveat` the claim prints when present.

The shipped file starts with three definitions:

```yaml
apiVersion: aicr.run/v1beta1
kind: ScaleEnvironments
environments:
  - name: api-only
    description: Node objects with no kubelet; the objects their agents would write are written for them.
    fidelity: 1
    criteria: [workload-stability/central, snapshot]
    caveat: No kubelet or agent ran on simulated nodes
  - name: gpu-simulated
    description: Real kubelets and agents, without real GPUs.
    fidelity: 2
    criteria: [api-mutating-latency, api-read-object-latency, api-read-list-latency,
      workload-stability/central, workload-stability/agent, snapshot]
    caveat: No real GPUs; timings not validated
  - name: real
    description: Real GPU nodes.
    fidelity: 3
    criteria: [api-mutating-latency, api-read-object-latency, api-read-list-latency,
      pod-startup-latency, workload-stability/central, workload-stability/agent, snapshot]
```

- `api-only` leaves out API latency, because without kubelets and agents
  the API load is lower than real, so a pass would prove less than it
  says. It leaves out pod startup, because simulated pods are Ready at
  once, and per-node agents, because none run.
- `gpu-simulated` leaves out pod startup, because simulated nodes are
  often overcommitted, which makes timings slower than real. Simulated
  nodes on dedicated VMs can be an environment of their own that lists
  pod startup.

These lists are the first version. Back-testing the known failures
confirms or replaces them. Revising a list strands every earlier run of
that environment: the runs no longer match it (see Bringing your own),
because they did not validate the revised list. Lists compare as sets,
so their order does not matter.

Both this loader and the `ScaleBands` loader validate raw `kind` and
`apiVersion` before hydration and reject invalid values with
`ErrCodeInvalidRequest` (ADR-022 §8). The environments loader also
rejects the following with the same code:

- an unknown criterion kind;
- two definitions with the same name;
- a definition that leaves out a kind that a lower-fidelity definition
  in the same file lists, so higher fidelity can always count toward
  lower.

Two definitions may share a fidelity rank. Neither then counts toward the
other.

**One environment per run.** The signer declares it with
`aicr validate --phase scale --environment <name>`, and an unknown name
fails closed with `ErrCodeInvalidRequest`. The declaration covers the
whole cluster. AICR cannot check it, so it rests on the signer (see
Trust). A cluster that combines kinds of node, such as simulated GPU
nodes beside API-only ones, needs a definition of its own, with its own
criteria.

**Node counts.** Every run records both its total node count and its GPU
node count, at the run's peak. A GPU node is a node labelled
`nvidia.com/gpu.present=true`, as ADR-030 counts them, in any
environment. Simulated GPU nodes that carry the label count for the
`gpuNodes` unit.

**Higher fidelity counts toward lower.** A run is judged in its own
environment and in every environment of lower fidelity, each time on the
criteria that environment lists, from its recorded results (see
Criteria). A passing `real` run with
2,100 nodes, 2,000 of them GPU nodes, makes the same point in `real`,
`gpu-simulated` and `api-only`. If a per-node agent fails on that run,
the run fails in `real` and `gpu-simulated` but still passes in
`api-only`, because `api-only` does not list per-node agents.

**Bringing your own.** Both ends take an environments file, by default
the shipped one:

- `aicr validate --phase scale --environments <file>` reads the declared
  definition from that file. The predicate embeds the definition,
  serialized deterministically, with its digest, so a run carries exactly
  what it was declared as.
- `aicr evidence claim --environments <file>` uses that file as the
  consumer's view. It decides which environment blocks the claim shows,
  how fidelity orders them, and which names `maxEnvironment` may use. A
  run matches a block when its embedded definition has the same name and
  the same set of criteria. Fidelity, description and caveat come from the
  claim's file, so reordering or rewording a file does not strand old
  runs. The claim prints the file's digest.

### Bands and thresholds

Band points are 500, 2,500 and 8,000 nodes, then 25,000 and 50,000. They
live in `recipes/validators/scale/bands.yaml`, a `ScaleBands` file at
`aicr.run/v1beta1`. A run is judged against the largest band at or below
its total node count at peak, so it is never held to a threshold set for
a larger cluster. A run smaller than the smallest band is judged against
the smallest. The claim reports the measured count, not the band.

Each band sets the thresholds the criteria are judged against:

- **Latency kinds** use the upstream SLO thresholds above up to the
  2,500 band. From the 8,000 band on, the thresholds are AICR's targets,
  since upstream promises nothing above 5,000 nodes.
  - Pod startup is measured from the API.
  - API latency borrows only the numeric thresholds: one p99 per call
    class per scenario does not establish upstream SLO compliance.
    API latency needs the API server's metrics in a Prometheus the check
    can query. Without them the API latency criteria are not measured, and
    the run is ignored in every environment that lists them.
- **`workload-stability` and `snapshot`** have no threshold.

Thresholds are the same in every environment, so a lower environment
reuses a run's recorded results as they are.

Every run records its control plane: distribution, Kubernetes version,
and API server and etcd layout. In a claim, “same control plane” means
all these fields match.

### The scale check

**Phase.** `scale` joins the three existing phases. It runs only when
named with `--phase scale`, never under `all`. An attested run that
includes `scale` may include no other phase.

**Readiness.** `--phase scale` skips the readiness constraints that
other phases check first. A simulated cluster need not meet the recipe's
GPU or OS constraints, and a scale run does not claim it does.

**Execution.** Each scenario is one validator Job.

- The Job image, `ghcr.io/nvidia/aicr-validators/scale`, embeds
  kube-burner. Its build verifies the per-architecture SHA-256 against
  the checksum pinned with the version in `.settings.yaml`.
- For `pod-startup-latency`, compare kube-burner's Ready latencies with
  the band's threshold, counting every timed pod still unready at the
  measurement deadline as over threshold in the p99 population. Use this
  threshold-specific result, not the Job exit code; unrelated measurement
  errors yield `not measured`. The check supplies the band threshold to
  kube-burner; scenario configs carry none.
- kube-burner's metrics profiles read API latency and memory from Prometheus.
  Restarts and OOMKills come from the pod watch (see Criteria).
- The scenarios top pods up to the density the tester sets with
  `--pods-per-node`, counting pods that already exist. They always also
  create a batch of pods to time, set in the scenario config, from an
  image the scenario has already pulled onto the nodes. The timing
  therefore excludes image pull, and pod startup is measured even on a
  cluster already at density. They restart
  the recipe's controllers and record how long each takes to be Ready.
  They create no node and no object that stands in for a node's agent;
  those come from the environment.
- The check watches the listed workloads' pods for OOMKills and restarts
  (see Criteria), counts GPU nodes and total nodes, and records the
  density of every unit the recipe's workloads use.
- The run takes an `aicr snapshot` at peak size, so #3253 must be fixed
  first. For both pre-run live capture (when used) and peak capture, the
  tester supplies a snapshot-only node selector matching real-kubelet
  nodes where the agent can run. It does not constrain scenario pods.

**Default sizing.** A scale run uses the recipe's default sizing, so a
claim covers default-sized deployments (see Sizing). ADR-030 stamps
`aicr.run/sizing-tier` on an `argocd-helm` child Application whose values
a tier changed. If the check sees that stamp on a deployment Application,
it stops with `ErrCodeInvalidRequest` before running. When Applications
live on a separate management cluster, default sizing rests on the
signer's word unless the check inspects that cluster too. Sizing applied
at bundle generation and `--set` overrides of a listed workload leave no
such mark, so their absence rests on the signer's word.

**Output.** One CTRF test per scenario. These new `EmitExtra` keys are
allowlisted in `pkg/evidence/redact`, with a `PolicyVersion` bump:

| Key | Shape |
|---|---|
| `scaleBand` | Count: the band point |
| `scaleEnvironment` | Digest of the declared definition, since environment names are free text |
| `gpuNodes`, `totalNodes` | Count, as defined above |
| `podsTotal`, `nicDevicesTotal`, `nodeFeaturesTotal` | Count: totals reached |
| `controlPlane` | Closed set of distribution codes |
| `apiMutatingP99Ms`, `apiReadObjectP99Ms`, `apiReadListP99Ms`, `podStartupP99Ms`, `convergenceSeconds` | Decimal; absent when not measured |
| `oomKills`, `restarts` | Count, summed over the listed workloads |

Two things need more than today's rules allow:

- pod and NicDevice totals above 99,999 need a count shape wider than
  five digits;
- per-workload criterion results cannot travel in `Extra`, whose values
  may not name a workload. The predicate records every criterion's
  result, so adoption step 2 must design their transport.

### Scale evidence and signing

`aicr validate --phase scale --environment <name> --emit-attestation`
writes a bundle of predicate type `https://aicr.run/scale-evidence/v1`.
It reuses ADR-007's bundle layout and signing, and records:

- the declared environment's full definition and its digest;
- the GPU and total node counts, the pod density the tester set, the
  densities found, the mean size of the NodeFeature and NicDevice objects,
  the totals and the band;
- the result of every criterion, by instance name, such as
  `workload-stability/nfd/nfd-master`, and the convergence times
  measured;
- the control plane;
- for each listed workload, its version and the digests of its resolved
  values and sizing file;
- the digest of the recipe's `validation.scale` contract, the band entry
  it was judged against and its digest (band point and thresholds), the
  runner and its version, and the digest of each scenario config.

A scale bundle carries the signed statement, the resolved `recipe.yaml`,
one CTRF report per scenario, and the manifest that hashes them.

**Verifier.** A scale bundle goes through the checks
`aicr evidence verify` implements today: materialize the bundle, verify
the signature, parse the predicate, check the manifest hashes, and render
the summary. The recipe identity binds to the bundle's own `recipe.yaml`;
whether the run is still current for the recipe a binary resolves is
the claim's question (see The claim). ADR-007's other proposed steps,
such as fingerprint matching and constraint replay, do not apply: a
simulated cluster need not match the recipe's criteria or constraints,
and scale evidence does not claim it does.

**Kept out of recipe-test evidence.** Scale bundles must never reach
recipe-test ingest or the corroboration site. Today that holds because
the recipe-test pointer verifier accepts only `recipe-evidence` predicate
types and `attestation.AllPhases` has no `scale` phase. Adoption step 2
extends the same verifier, so it adds a test that recipe-test ingest
rejects `scale-evidence/v1` and the `scale` phase.

**Signing.** Whoever runs the check signs the bundle, in the same ways as
recipe-test evidence: keyless through Sigstore, with `--signing-key`, or
through a private Sigstore. AICR does not decide whose runs are
admitted. The consumer decides when it verifies runs or computes a claim
(see Trust).

### Trust

AICR follows ADR-007's trust model. A signature binds a run to its
signer's identity, and the reader decides which signers to believe. The
tool holds no list of its own.

- **Verifying a run.** `aicr evidence verify` gains a dispatch for
  `scale-evidence/v1` bundles, with its existing flags. With no pinning
  flag it accepts any valid keyless signature. A key-signed bundle needs
  `--key`, and an unsigned one is reported as pending.
  - `--expected-issuer` and `--expected-identity-regexp` pin a keyless
    signer.
  - `--key` pins a KMS or PEM key.
  - `--trust-root` adds a private root alongside the public roots. Trust
    a matching identity only if you trust every accepted root to attest it.
- **Verification and admission in a claim.** `aicr evidence claim`
  verifies every pointer before applying signer policy (step 1 of
  [The claim](#the-claim)). A verification error fails the claim; a run
  excluded by signer policy is listed as `Not admitted`. An unsigned run is
  never admitted, and a key-signed run only through `--key`. A claim uses
  one way of admitting, and combining two fails closed with
  `ErrCodeInvalidRequest`:
  - no pin: every keyless run whose signature verifies, in the
    environment it declared;
  - `--expected-issuer` and `--expected-identity-regexp`: the keyless
    runs whose signer matches;
  - `--key`: the runs whose key signature verifies against that key,
    signed through `--signing-key` or KMS. A run signed with another key
    is not admitted;
  - `--allowlist`: the runs of the keyless signers it lists, each capped
    at an environment (next bullet).
- **Capping environments.** AICR cannot check a declared environment, so
  `--allowlist <file>` caps each signer. The file uses the
  `pkg/evidence/allowlist` schema of `recipes/evidence/allowlist.yaml`,
  with its anti-sybil rules, plus a `maxEnvironment` field per entry: an
  environment name from the environments file the claim uses. The
  entry's class (`firstParty`, `community`, `partner`) plays no part in a
  claim.
  - A listed signer's run declared in its `maxEnvironment`, or in an
    environment of strictly lower fidelity, is admitted where it was
    declared.
  - One declared strictly above the cap is admitted in the
    `maxEnvironment`, and judged on that environment's criteria from its
    recorded results.
  - One declared at the cap's fidelity under another name is not
    admitted.
  - An unlisted signer's run is not admitted, as ADR-007's allowlist
    reports unlisted signers.
  - An entry without `maxEnvironment`, or with one the claim's
    environments file does not define, fails closed with
    `ErrCodeInvalidRequest`.

  The field bumps the allowlist schema to 1.1.0. The shared loader
  accepts 1.0.x and 1.1.x, and the recipe-test readers ignore the field.
  Allowlist entries are keyless OIDC identities, so key-signed runs can
  only be admitted through `--key`, which cannot cap them.
- **What stays fixed.** The trust inputs choose which runs are admitted,
  and the environments file chooses how they are grouped and ordered. Neither
  changes what a run recorded. The criterion kinds and how each is
  measured, the separation from recipe-test evidence, and the rule that a
  claim prints every input it used are the same for every consumer.

### The claim

`aicr evidence claim <recipe> --pointers <dir>` verifies the recipe's
scale pointers under `<dir>`, laid out as ADR-007's
(`<dir>/<recipe>/<source>/*.yaml`). It resolves the recipe as `aicr validate` does:
the embedded catalog by default, `--data` for an external overlay, or
`--data` with `--external-only` for no embedded fallback. Text and JSON
identify the resolved recipe by digest. The command takes the trust flags
above and `--environments <file>`, by default AICR's shipped file. A claim can be
computed at any time; how often runs happen is the consumer's choice.
A pointer that fails verification is not skipped (step 1 below);
dropping a dead bundle means removing its pointer. All values below are
illustrative:

```text
Scale validation: gb300-generic-ubuntu-training, sha256:<recipe digest>, AICR vX.Y
  Signers: allowlist sha256:<digest>
  Environments: AICR vX.Y shipped file, sha256:<digest>

  real
    validates: all criterion kinds
     nodes   GPU nodes   pods/node   NicDevices/GPU node   NodeFeatures/node   control plane (distro, Kubernetes, API/etcd layout)   measured on
     2,100       2,000        38.0                   2.0                 1.0   eks, 1.34.2, provider-managed                         vX.Y-1
  gpu-simulated   (No real GPUs; timings not validated)
    validates: API latency, central controllers, per-node agents, snapshot
     nodes   GPU nodes   pods/node   NicDevices/GPU node   NodeFeatures/node   control plane (distro, Kubernetes, API/etcd layout)   measured on
     2,600       2,500        40.0                   0.0                 0.0   kubeadm, 1.34.2, 3 API / 3 stacked etcd               vX.Y
     2,100       2,000        38.0                   2.0                 1.0   eks, 1.34.2, provider-managed                         vX.Y-1 (real)
  api-only   (No kubelet or agent ran on simulated nodes)
    validates: central controllers, snapshot
     nodes   GPU nodes   pods/node   NicDevices/GPU node   NodeFeatures/node   control plane (distro, Kubernetes, API/etcd layout)   measured on
    50,000      48,000         3.0                   0.0                 0.0   kubeadm, 1.34.2, 3 API / 3 stacked etcd               vX.Y
    20,000      19,000        10.0                   0.0                 0.0   kubeadm, 1.34.2, 3 API / 3 stacked etcd               vX.Y   (1 failure below)
    10,000       9,600        40.0                   2.0                 1.0   kubeadm, 1.34.2, 3 API / 3 stacked etcd               vX.Y
     2,100       2,000        38.0                   2.0                 1.0   eks, 1.34.2, provider-managed                         vX.Y-1 (real)

  Stale: real 4,200 nodes, 4,000 GPU nodes, 40.0 pods/node, 2.0 NicDevices/GPU node,
         1.0 NodeFeatures/node, eks, 1.34.2, provider-managed (measured on vX.Y-3; gpu-operator changed)
  Not covered: driver/firmware, NCCL/fabric, image distribution, provider control plane,
               sizing tiers below the defaults
  Failed: api-only run at 15,000 nodes, 14,400 GPU nodes, 8.0 pods/node, 0.0 NicDevices/GPU node,
          0.0 NodeFeatures/node, kubeadm, 1.34.2, 3 API / 3 stacked etcd (vX.Y)
  Ignored: 3 current runs ignored in their own environment
  Not matched: 1 run matching no environment in the file
  Not admitted: 2 runs from unlisted signers
```

**How a claim is computed.** The steps apply in this order. The sections
above and the bullets below define them.

1. **Verify** every pointer. Its bundle must be fetchable and must be
   scale evidence for this recipe, and a keyless signature must verify
   against the trust roots; anything else fails the claim. Key-signed and
   unsigned runs go on to admission. Runs are deduplicated by bundle
   digest.
2. **Admit** the runs the trust inputs accept (see Trust). The others go
   on the `Not admitted` line.
3. **Match** each run to the environment block with the same name and
   set of criteria (see Bringing your own). The others go on the
   `Not matched` line.
4. **Cap** each run at its signer's `maxEnvironment`, if any (see Trust).
   A run the cap does not admit goes on the `Not admitted` line.
5. **Judge** each run in its environment and in each lower-fidelity one,
   from its recorded results: it passes, fails, or is ignored there (see
   Criteria).
6. **Split** current runs from stale ones (see Current and stale below).
7. **List** each environment's current passing points that no other
   point dominates, each with its `(N failures below)` count. Then print
   the `Stale`, `Failed` and `Ignored` lines.

- **The inputs are printed.** The `Signers` line names the trust inputs:
  `any valid keyless signature`, the pinning flags, the key, or the
  allowlist's digest. With `--trust-root`, text and JSON also print the
  SHA-256 digest of the added root's contents. The `Environments` line
  names the environments file. The same pointers give different claims
  under different inputs, so a claim always says which it used.
- **Each block says what it validates.** It prints the definition's
  caveat if present and its criterion kinds, listing a workload kind as
  validated only if the passing run evaluated an instance of that kind.
- **Points, not maximums.** A run that passes in an environment is a
  point there: its total and GPU node counts, and its density for each
  unit the recipe's workloads use. A point has the same numbers in every
  environment it is listed in. The numbers in a row always come from one
  run, so a consumer reads off whether some row covers their own cluster's
  size and density. A row shown in a lower environment than the one its
  run was admitted in names that environment.
- **Text and JSON.** The text shows only the rows no other point
  dominates. Each row prints the full recorded control plane. JSON lists
  every admitted run, passing and failing, with its numbers and control plane.
- **Dominance.** One point dominates another when both ran on the same
  control plane, and the first is at least as large in every
  number and larger in at least one. Densities are printed and compared
  at one decimal place. Two points with the same numbers on the same
  control plane are one point, shown with the newest run, by `attestedAt`
  and then by bundle digest.
- **Runs combine.** A claim combines runs from any number of
  environments, clusters and days, and higher fidelity counts toward lower
  (see Environments). A 50,000-node `api-only` run and a 2,100-node `real`
  run give a 50,000-node point in `api-only`, and a 2,100-node point in
  `real`, `gpu-simulated` and `api-only`, where a larger row on the same
  control plane may hide it.
  Environments are never shown in combination unless a definition combines
  them: no run here shows a per-node agent under the control-plane load of
  the largest `api-only` point.
- **Failures are listed, never subtracted.** A failure removes no point.
  The claim lists every admitted, current run that fails in an
  environment, with its numbers. Each row also shows how many runs fail
  when judged in that row's environment, on the same control plane and at
  or below the row in every number, as `(N failures below)`. A reader
  sees which rows have a failure underneath and decides what it means
  for them. A failure in a lower environment never marks a higher row; it
  appears only on the `Failed` line.
- **Counting runs.** The `Failed` line lists each failing run once, under
  the highest environment it fails in. The `Ignored` line counts current
  runs ignored in their own environment. The `Not matched` and
  `Not admitted` lines count runs. Each run is counted once.
- **Matching environments.** A run matches a block when its embedded
  definition has the block's name and set of criteria (see Bringing your
  own). Any other run is not matched, and the claim says how many it
  skipped.
- **Current and stale.** Compare the signed inputs with the recipe this
  binary resolves (`validation.scale` and each listed workload's version,
  resolved values and sizing file) and the validation inputs it ships
  (runner version, scenario configs used and band entry). Select the band
  anew for the recorded peak total node count: its digest must match the
  signed band-entry digest. A run is current only if all these comparisons
  match; the whole-recipe digest identifies the input but does not decide currency. Adding an unlisted controller or changing an unselected band
  does not by itself make a run stale.
  - A stale run never sets a point.
  - A stale run that passed is printed on the `Stale` line, with what
    changed, if no listed point in the highest environment it passed in
    dominates or equals it. Whether to act on it is the consumer's
    choice.
- **No age limit.** AICR sets none. Every point states the AICR version it
  was measured on, and the JSON adds the run's `attestedAt`, so a consumer
  that wants a limit applies its own.
- **An environment with no point** prints `not measured`. A claim may
  carry simulated environments only. Which recipes keep a real point is up
  to whoever publishes the claim; this ADR names none.

### Sizing

Sizing stays as ADR-030 defines it:

- a tier only lowers a value;
- only a stated GPU node count selects a tier;
- a tier never touches an override;
- every value rests on a measurement near its tier's bound.

Today's values stay the top tier, the defaults, and no criteria axis is
added. Scale runs use default sizing (see The scale check), so a claim
covers default-sized deployments only, and says so. Lower tiers rest on
ADR-030's readings near their bounds. Extending sizing files to CPU and
to integer values such as replicas or client QPS is left to #2430.

## Consequences

**Positive:**

- A recipe gains a scale claim through data alone, at the cost it
  warrants: simulated counts for most recipes, real counts where
  maintainers keep them.
- Simulated runs become evidence without weakening recipe-test evidence,
  and every count carries its signer-declared environment, subject to any
  admission cap. The cap does not verify the declaration.
- A new kind of environment, such as a simulator AICR has never heard of,
  is a data change.
- Anyone can produce scale evidence, such as a partner on a bring-up
  cluster, and any consumer can choose to trust it with the flags it
  already uses for `aicr evidence verify`.
- The known failures become regression tests instead of incidents.
- Defaults raised for large clusters can be tested before they ship.

**Negative:**

- **A simulated count is only as good as its calibration.** Until the
  back-tests confirm the environment definitions, a simulated count can
  overstate what it shows. Labels limit the harm; they do not remove it.
- **Every environment rests on trusting the signer**, because AICR does
  not inspect the environment a run declares. `--allowlist` is how a
  consumer limits that trust.
- **An environment name means only what its file says.** Anyone can
  define an environment called `real` on simulated nodes. A claim names
  the environments file it used, and NVIDIA's claims use the shipped one,
  but a reader of someone else's claim must check that file.
- **Lower environments validate less for now.** `api-only` makes no
  claim about API latency or pod startup, and `gpu-simulated` none about
  pod startup. No environment judges convergence times yet. Each
  environment can only list or leave out a criterion; finer distinctions
  can come later as an additive change.
- **Only fully passing runs make points.** A run on a control plane
  without API server metrics counts for nothing in an environment that
  lists API latency.
- **Claims differ by consumer.** The same pointers give different claims
  under different trust inputs, so a claim means something only together
  with the inputs it prints.
- **Failures do not remove points.** A row can stand above a failed run.
  The claim marks the row and lists the failure, and the reader decides
  what it means.
- **A claim sees only the runs it is given.** Whoever assembles the
  pointers can leave failed runs out. NVIDIA commits every run of its own
  workflows; other publishers must say what they do.
- **Opting in, and every later edit to the contract, changes the
  recipe's digest.** That includes an edit to a base that carries the
  contract, and each one means regenerating the recipe-test evidence of
  every recipe that inherits it.
- **A listed workload must run everywhere the recipe is validated.** A
  DaemonSet that needs a real GPU stops every run on simulated GPU nodes,
  so such a workload can only be listed by a recipe validated on real
  nodes alone.
- **Above 5,000 nodes a result holds only for the control plane it ran
  on.**
- **New upkeep:** a phase, an evidence kind, allowlist schema 1.1.0 and
  NVIDIA's scale allowlist, a scale tree check, the bands and
  environments files, scenarios kept in step with kaps-bench, and a
  kube-burner pin per release.

## Adoption plan

1. **This ADR and its first change:**
   - the `validation.scale` schema and loader checks;
   - the `scale` phase name, excluded from `all`;
   - the `ScaleBands` and `ScaleEnvironments` kinds, with the first three
     environment definitions, an ADR-022 §2 row and a read-gate entry
     for each kind in the same change (§7);
   - query support.

   No check runs yet.
2. **The check:**
   - the scale Job image with pinned kube-burner (see Execution) and the
     first scenarios from kaps-bench; add `scale` to `VALIDATOR_PHASES`
     and the phase matrices in `on-push.yaml`, `on-tag.yaml` and
     `vuln-scan-images.yaml`;
   - the new keys, and `--environment`, `--environments` and
     `--pods-per-node` on `aicr validate`;
   - the transport for per-workload criterion results;
   - the scale predicate and its `aicr evidence verify` dispatch, with
     the test that keeps it out of recipe-test ingest;
   - allowlist schema 1.1.0 with `maxEnvironment`, `aicr evidence claim`,
     NVIDIA's scale allowlist, and the scale tree check;
   - the API-only workflow and the nightly lane;
   - the #3253 fix.
3. **The reference recipe**, proposed as `gb300-generic-ubuntu-training`:
   its components requalified (#2430) and sized, the GPU-simulated
   workflow, and its claim shipped in a release. A second recipe then opts
   in with data alone.
4. **API-only runs at 25,000 and then 50,000 nodes**, on a control plane
   that can hold them.
5. **The real-node workflow.**

Each step updates the pages it affects:

- `docs/user/cli-reference.md`;
- `docs/user/validation.md`;
- `docs/user/artifact-verification.md` (verification and CTRF redaction);
- the recipe-development pages;
- `docs/contributor/validator.md`;
- `docs/contributor/uat.md`;
- `docs/contributor/component-sizing.md` (added by #3712, once merged).

## Open questions

- **Positive evidence of an environment**, such as proof that a node is
  real, so a declaration need not rest on the signer alone.
- **Key entries in the allowlist**, so key-signed runs can be capped like
  keyless ones.
- **Weighing failures**, such as letting a failure withdraw the points
  above it until a later passing run supersedes it, if listing failures
  beside points proves too weak.
- **Per-node agents under cluster-sized load**, which no environment
  defined today shows. A definition that combines simulated GPU nodes with
  API-only ones could.
- **Finer environment coverage**, such as a criterion whose pass counts
  in an environment but whose miss does not, if the criteria the lower
  environments leave out turn out to be needed.
- **Convergence budgets**, so convergence times can be judged and not
  only recorded. A budget would need to be keyed at least by band point,
  environment and workload to give consistent verdicts.
- **Workloads an environment cannot run**, such as a GPU driver on
  simulated GPU nodes, if listing only workloads every environment can
  run proves too limiting. An environment definition could exclude them.
- **A DRA criterion**, such as how long a ResourceClaim takes to be
  allocated, with AICR-defined thresholds, since no upstream SLO covers
  DRA.
- **A second runner**, such as ClusterLoader2 through kaps-shims.
- **Whether 500 KWOK nodes fit a GitHub-hosted runner.**
- **Reference sizes for NodeFeature and NicDevice objects**, so the sizes
  a run records can be judged real or not.
- **A scale view on the evidence site.**
- **Drift over weeks at a constant node count**, such as
  maintenance-operator's growth (ADR-030), which a run of hours cannot
  show. Readings from production clusters could, once memory history has
  no scrape gaps ([#3265](https://github.com/NVIDIA/aicr/issues/3265) to
  [#3269](https://github.com/NVIDIA/aicr/issues/3269)).

## Appendix A: NVIDIA's own runs

NVIDIA publishes claims for its recipes as one consumer of the mechanism
above. These choices are project practice, not rules of the tool, and
another consumer may make different ones.

- **Environments.** The project builds its own with its own tools: KWOK
  clusters for `api-only`, Mokka fleets for `gpu-simulated`, and reserved
  GPU capacity for `real`. Its workflows provision them; `aicr validate`
  only runs against them.
- **Signers.** `recipes/scale-evidence/allowlist.yaml` lists the project's
  workflows, each with its `maxEnvironment`. Workflow names are proposals:

  | Signer | `maxEnvironment` |
  |---|---|
  | `scale-api-only.yaml` in NVIDIA/aicr | `api-only` |
  | `scale-gpu-simulated.yaml` in NVIDIA/aicr | `gpu-simulated` |
  | `scale-real.yaml` in NVIDIA/aicr | `real` |

  Partners and contributors join it as they join the recipe-test
  allowlist: a pull request adding an entry, with maintainer review as the
  trust gate.
- **Workflow refs.** Each workflow signs from `main` only, and its
  allowlist entry's identity pattern pins `refs/heads/main`. A release
  candidate is tested by passing the released binary's version as a
  workflow input, as UAT's `aicr_version` does. Tags are not trusted,
  because anyone who can create one could sign an unreviewed workflow
  change. The recipe-test first-party patterns accept any branch, which
  here would let any pushed branch sign as `real`.
- **Runners and clusters.** Clusters outside GitHub-hosted runners, such
  as large simulated fleets and reserved GPU hardware, are reached through
  self-hosted runners registered to NVIDIA/aicr.
  - The scale workflows run only on `workflow_dispatch` and schedules
    from `main`, never on pull requests. Guard dispatched signing jobs
    with `github.ref == 'refs/heads/main'`.
  - `scale-real` provisions its cluster on GPU capacity reserved in
    `infra/uat/reservations.yaml`, never at a cluster address passed as
    input. Set `nightly-intents: []` on a scale-only GPU reservation. The
    simulated workflows build their own clusters.
  - Restrict the self-hosted runner group to the three workflow paths
    above under `NVIDIA/aicr/.github/workflows/`, each at `refs/heads/main`.
    Provision a fresh host for each job and discard it afterward; no
    mirrored PR push or other workflow may schedule on these runners.
- **Pointers.** Each run of these workflows, passing or failing, is
  committed as an ADR-007 pointer under
  `recipes/scale-evidence/<recipe>/<source>/` through a bot pull request.
  The pointers used for publication are therefore reviewed and kept in git
  history. The scale tree has its own tree check. It accepts pointers from
  first-party signers, which the recipe-test tree rejects because
  first-party recipe-test evidence is ingested directly, while a claim
  reads only pointers. Its other rules are the recipe-test tree's.
- **Cadence.**
  - API-only: every release, on its release candidate, for every recipe
    with a contract, at each band point the available control plane can
    hold.
  - GPU-simulated and real: whenever capacity allows.
  - Nightly: the 500-node band also runs nightly on KWOK in CI, as an
    unsigned regression signal.
- **Raising a default.** A change that raises a default is backed by a
  scale run at the largest band point the project can run before it
  merges.
- **Releases.** A scale failure does not block a release. It is listed in
  the published claim and filed as an issue. A regression gate, such as
  failing a release at a band the previous one passed, can be added later
  as project practice, with no change to the tool.
- **The published claim.** Resolve the recipe with the GA release binary.
  From a separate checkout at an immutable `main` commit containing the
  merged RC pointers and allowlist, run that binary's
  `aicr evidence claim <recipe> --pointers recipes/scale-evidence --allowlist recipes/scale-evidence/allowlist.yaml`.
  Publish the claim as a GA release asset with the binary's digest and
  the full evidence checkout SHA; the GA source tag need not contain
  those pointers.

## Appendix B: The #2429 requirements

| Requirement | How it is met |
|---|---|
| Selecting the contract requires explicit intent | The recipe opts in through data, the run through `--phase scale`, and sized values through a stated count (ADR-030). The contract changes no deployed value |
| Node count alone never silently specializes a recipe | The check reads node counts only to report them. No count from a snapshot or from `criteria.nodes` selects anything |
| Identical inputs give byte-stable output | Opted-in deployment bundles change only in their `recipe.yaml`. The contract is digest-covered recipe data and the claim depends only on its pointers, the resolved recipe, the binary, the trust flags and the environments file |
| Each value has one source of truth | Workloads, units and scenarios: the recipe. Load density: the run that reached it. Criterion kinds: AICR. Thresholds: the bands file. What each environment validates: its definition, embedded in every run that declares it. Sized values: the sizing files. Points: the signed runs. Which runs are admitted: the consumer's trust flags |
| Overrides compose or fail clearly | `--set*` and `--dynamic` compose as ADR-030 and #3712 define. A claim covers the recipe's own values; a bundle that overrides a listed workload's resources is outside it. The scale check cannot see such overrides, so their absence rests on the signer's word (see Default sizing) |
| Unsupported deployer and `--dynamic` combinations fail before bundle output | The contract renders nothing into a bundle, so it adds no combination. ADR-030's rules stand |
| Existing queries and bundles are unchanged without opt-in | A recipe without `validation.scale` resolves and bundles byte-identically, and `--phase all` runs what it runs today |
| Actual size differs from the declared size | Scale runs use default sizing. The check refuses a deployment if it sees `aicr.run/sizing-tier` on one of its Argo CD Applications; other sizing rests on the signer's word. The claim reports measured counts |
