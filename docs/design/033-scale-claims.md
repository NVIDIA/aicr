# ADR-033: Signed Scale Claims for Recipes

## Status

**Proposed** — 2026-11-25. Answers
[#2429](https://github.com/NVIDIA/aicr/issues/2429) under the scalability
epic [#2427](https://github.com/NVIDIA/aicr/issues/2427). Adds an evidence
kind beside [ADR-007](007-recipe-evidence.md)'s and extends
[ADR-030](030-node-count-sizing.md)'s sizing files. The check is built
under [#2432](https://github.com/NVIDIA/aicr/issues/2432) and the
component requalification under
[#2430](https://github.com/NVIDIA/aicr/issues/2430).

## Decision Summary

A recipe opts in with a `validation.scale` block that names the workloads
whose cost grows with cluster size, the unit each grows with, and the
scenarios to run. The block changes no deployed value.
`aicr validate --phase scale` runs the scenarios with kube-burner against
an environment that whoever runs it provides and declares: one of the
environments AICR defines as data, such as API-only, GPU-simulated or
real. AICR builds no environment and depends on no simulator. The signer
signs the result as a new evidence kind, `scale-evidence/v1`, which is
kept apart from recipe-test evidence. Any consumer can compute a recipe's
claim from its signed runs at any time: for each environment, the largest
node count that passed the checks that environment can show. The consumer
chooses whose runs count, with the same flags as `aicr evidence verify`
and an allowlist that caps the environment each signer may declare.
Simulated counts are part of the claim and are always labelled, so a
recipe can be qualified by simulation alone. A recipe without the block
is unchanged.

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
  - gpu-operator grows with GPU nodes.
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
- The claim states, for each environment, the largest node count passed,
  and the AICR version each count was measured on.
- No reader can mistake a simulated count for a real one.
- AICR builds no environment and knows no simulator. A new kind of
  environment is a data change.
- Every run is signed by whoever ran it and is verifiable offline. Each
  consumer chooses which signers to trust, as with `aicr evidence verify`;
  AICR holds no trust opinion of its own.
- Identical inputs give identical output.
- Recipes, queries and bundles that do not opt in stay unchanged.

## Non-Goals

- **Provider control planes, etcd, DNS and CNI**, the non-goals of #2427.
  A run above 5,000 nodes names its control plane but does not qualify
  it.
- **Driver and firmware, NCCL and fabric, and image distribution.** Every
  claim lists them as not covered.
- **Partner acceptance** on partner clusters.
- **A claim for every recipe**, or a real-node count in every claim.
- **Changing deployed values.** Sizing stays as ADR-030 defines it.
- **Building environments.** Real GPU capacity, simulated nodes and the
  tools that make them are provided by whoever runs the check. NVIDIA's
  are listed under NVIDIA's own runs.
- **Deciding whose runs count, how often runs happen, or how old a count
  may be.** These are the consumer's choices. NVIDIA's are listed under
  NVIDIA's own runs.

## Context

### Environments available today

The control plane is real in each of them. Only the node is simulated.

| Environment | Node | Can show | Cannot show |
|---|---|---|---|
| API-only | KWOK: a Node object and its pods, with no kubelet. Its GPU capacity, labels, ResourceSlices and agent objects (NodeFeature, NicDevice) are written for it | Load on central controllers and the control plane as object count grows. The API load is a lower bound, because no kubelet or agent runs | Per-node agents, pod startup, anything a kubelet does |
| GPU-simulated | Mokka: a real kubelet and real agents on a CPU VM, with a mocked GPU | Per-node agent cost, rollouts, API load from N agents | Real timings: the VMs are overcommitted 4:1, so pod startup and rollout times are upper bounds |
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
| Controller OOM (#3148) | GPU nodes, or pods | API-only, with pods at the recipe's density |
| NIC daemon OOM (#3149, #3698) | NicDevices in the cluster | GPU-simulated, with real-size NicDevices written for the simulated nodes |
| Snapshot overflow (#3253) | Distinct label values | API-only, with realistic per-node labels |

The right-hand column is an expectation. Back-testing each failure at the
version pin where it occurred will confirm or replace it, and the coverage
table below will follow the results.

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
  - `aicr evidence verify` accepts any valid signature unless the caller
    pins a signer with `--expected-identity-regexp`, `--key` or the
    related flags.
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
- **A different runner.** Driving kube-burner through kaps-bench, the NVKE
  scale team's runner, would put a second orchestrator inside
  `aicr validate`. Adding ClusterLoader2 would mean writing every scenario
  twice.

AICR runs kube-burner directly, in a phase of its own, from scenarios that
kaps-bench exports as plain kube-burner configs.

## Decision

Adopt option D, as described below.

## Proposal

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
      checks: [scale-control-plane, scale-controller-restart, scale-node-join]
      load:
        podsPerNode: 40           # 18k pods on 436 nodes (ADR-030)
        nicDevicesPerGPUNode: 2   # 4,965 NicDevices on ~2,500 GPU nodes (#3149)
      workloads:
        - {component: nfd, kind: Deployment, name: nfd-master, unit: totalNodes}
        - {component: gpu-operator, kind: Deployment, name: gpu-operator, unit: gpuNodes}
        - {component: network-operator, kind: DaemonSet, name: nic-configuration-daemon, unit: nicDevices}
        - {component: nodewright-operator, kind: Deployment, name: nodewright-manager, unit: pods}
```

- **`checks`** are catalog entries of phase `scale`. Each entry's
  kube-burner config lives under `recipes/validators/scale/<scenario>/`,
  so a new scenario is a data change. `timeout` works as in the other
  phases.
- **`load`** gives the recipe's densities, so units other than nodes are
  exercised as the recipe expects. The scenarios create `podsPerNode` pods
  on each node. Every other density, such as `nicDevicesPerGPUNode`,
  describes objects the environment must provide; the check verifies them
  and records what it found.
- **`workloads`** lists what the pass criteria watch, each in its
  component's namespace. `unit` is one of `gpuNodes`, `totalNodes`, `pods`
  or `nicDevices`. It sets two things:
  - what the run reports beside node counts;
  - which objects must exist at the recipe's density and real size before
    an environment that simulates nodes may count the workload.

The loader fails closed with `ErrCodeInvalidRequest` on:

- an unknown unit;
- a workload whose component is not in the recipe;
- a check that is not a `scale` entry.

The block selects nothing and renders nothing, so a bundle changes only in
its `recipe.yaml`. Profile-bearing recipes decode strictly, so a release
that reads the block must ship before one writes it into such a recipe
([ADR-022](022-artifact-maturity-and-deprecation.md) §3).

### Environments

AICR builds no environment. Whoever runs the check provides the cluster:
real GPU nodes, simulated nodes, or Node objects alone, built with any
tool. The check runs against what it finds, and reads no simulator's
annotation or marker.

The environments a run can declare are defined in
`recipes/validators/scale/environments.yaml`, a `ScaleEnvironments` file
at `aicr.run/v1beta1`. Each definition has:

- a `name`, which the signer declares with
  `aicr validate --phase scale --environment <name>`;
- a `description` of what is simulated;
- a `fidelity` rank;
- `counts`: whether its count is GPU nodes or all nodes;
- its row of the coverage table below;
- the `caveat` the claim prints beside its count.

The first three definitions follow the environments available today:

| Name | Fidelity | Counts | Describes | Caveat |
|---|---|---|---|---|
| `api-only` | 1 | All nodes | Node objects with no kubelet, with the objects their agents would write written for them | API load is a lower bound; no per-node agent ran |
| `gpu-simulated` | 2 | GPU nodes | Real kubelets and agents, without real GPUs | Timings are upper bounds |
| `real` | 3 | GPU nodes | Real GPU nodes | None |

A new kind of environment is a new definition: a reviewed data change
with no code change. The predicate records the digest of the declared
definition, and the claim prints the caveat from it.

**One environment per run.** An unknown name fails closed with
`ErrCodeInvalidRequest`. The declaration covers the whole cluster. AICR
cannot check it, so it rests on the signer (see Trust). A cluster that
combines kinds of node, such as simulated GPU nodes beside API-only ones,
needs a definition of its own, with its own coverage row. A failure is
therefore never charged to an environment that did not cause it.

**GPU nodes.** A GPU node is a node that advertises GPU capacity, in any
environment, so the simulated GPU nodes of an `api-only` run are its GPU
nodes for sizing and for the `gpuNodes` unit. `api-only` counts all
nodes, because central controllers cache them all.

**Higher fidelity counts toward lower.** A run's results count in its own
environment and in every environment of lower fidelity, for the criteria
each of those counts. This holds for failures as well as passes. A `real`
run with 2,000 GPU nodes and 2,100 nodes in all counts 2,000 in `real`
and `gpu-simulated`, and 2,100 in `api-only`. A per-node agent failing on
that run does not block the `api-only` count, because `api-only` does not
count per-node agents.

### Coverage

A result counts in an environment only if the environment can show it.
Each definition carries its row of this table. This is the first version,
to be replaced by the back-test results:

| Criterion | `api-only` | `gpu-simulated` | `real` |
|---|---|---|---|
| API latency SLOs | Counts, at a lower-bound load | Counts | Counts |
| Pod startup SLO | Does not count | A pass counts; a miss is inconclusive | Counts |
| No OOMKill or restart of a listed central controller | Counts | Counts | Counts |
| No OOMKill or restart of a listed per-node agent | Does not count | Counts | Counts |
| Convergence budgets | Central controllers only | A pass counts; a miss is inconclusive | Counts |
| `aicr snapshot` completes | Counts | Counts | Counts |

In an environment that simulates nodes, a listed workload counts only if
the objects its unit names exist at the recipe's density and real size.
The check verifies the count and records the sizes it found. Until an
environment provides real-size NodeFeature and NicDevice objects, the NFD
master and the NIC daemon count only in `real`, and the claim lists them
as not covered below it.

### Bands and pass criteria

Band points are 500, 2,500 and 8,000 nodes, then 25,000 and 50,000. They
live in `recipes/validators/scale/bands.yaml`, a `ScaleBands` file at
`aicr.run/v1beta1`. A run is judged against the largest band at or below
its total node count, so it is never held to a budget set for a larger
cluster. A run smaller than the smallest band is judged against the
smallest. The claim reports the measured count, not the band.

Every band requires:

- **Upstream SLOs** at the thresholds above, where AICR can measure them.
  - Pod startup is measured from the API.
  - API latency needs the API server's metrics in a Prometheus the check
    can query. Without them it is recorded as not measured, never as
    passed, and the claim says so.
  - Above 5,000 nodes the thresholds are AICR's targets, since upstream
    promises nothing there.
- **No OOMKill and no restart** of a listed workload during the run.
- **Convergence budgets** per scenario: the time for a restarted
  controller to be Ready, and for nodes the environment adds during the
  run to be labelled and Ready.
  - When no nodes are added, node-join convergence is recorded as not
    measured.
  - A band's budget is its first baseline plus a margin, recorded in the
    bands file with the run that set it.
  - Until a band has a baseline, convergence is reported but not gated,
    and the claim says so.

A run above 5,000 total nodes records its control plane: distribution,
Kubernetes version, and API server and etcd layout. The claim prints it.

### The scale check

**Phase.** `scale` joins the three existing phases. It runs only when
named with `--phase scale`, never under `all`. An attested run that
includes `scale` may include no other phase.

**Execution.** Each scenario is one validator Job.

- The Job runs kube-burner, which is embedded in the validator image and
  pinned per AICR release.
- kube-burner's pod latency measurement and its threshold exit code
  decide the pod startup criterion.
- Its metrics profiles read API latency, memory and restarts from
  Prometheus.
- The scenarios create the recipe's pods and restart its controllers.
  They create no node and no object that stands in for a node's agent;
  those come from the environment. `scale-node-join` measures nodes the
  environment adds during the run.
- The check reads OOMKills and restarts from the API, counts GPU nodes
  and total nodes, and verifies the densities `load` requires of the
  environment.
- The run takes an `aicr snapshot` at peak size, so #3253 must be fixed
  first.

**Size mismatch.** The run reports the counts it finds. If the bundle was
generated with a stated GPU node count, and the cluster has more GPU nodes
than the bound of the ADR-030 tier that count selects, the check fails:
its controllers are sized for a smaller cluster.

The check learns the stated count in one of two ways:

- from the `aicr.run/sizing-node-count` annotation on an `argocd-helm`
  bundle;
- from a new `aicr validate --nodes` flag, with `aicr bundle --nodes`
  semantics.

With no stated count, the cluster runs today's defaults, and size never
fails the check.

**Output.** One CTRF test per scenario. These new `EmitExtra` keys are
allowlisted in `pkg/evidence/redact`, with a `PolicyVersion` bump:

| Key | Shape |
|---|---|
| `scaleBand` | Count: the band point |
| `scaleEnvironment` | Closed set: the names the release's environments file defines |
| `gpuNodes`, `totalNodes` | Count, as defined above |
| `podsTotal`, `nicDevicesTotal` | Count: totals reached |
| `evidenceKind` | `qualified` or `observed` |
| `controlPlane` | Closed set of distribution codes |
| `apiMutatingP99Ms`, `apiReadP99Ms`, `podStartupP99Ms`, `convergenceSeconds` | Decimal; absent when not measured |
| `oomKills`, `restarts` | Count, summed over the listed workloads |

Two of these keys need something today's rules lack:

- pod totals above 99,999 need a count shape wider than five digits;
- per-workload readings cannot travel in `Extra`, whose values may not
  name a workload, so milestone 2 designs their transport.

### Scale evidence and signing

`aicr validate --phase scale --environment <name> --emit-attestation`
writes a bundle of predicate type `https://aicr.run/scale-evidence/v1`.
It reuses ADR-007's layout, signing and verifier steps, and records:

- the declared environment and the digest of its definition;
- the GPU and total node counts, the densities found, the totals and the
  band;
- the stated GPU node count and the control plane;
- for each listed workload, its version and the digests of its resolved
  values and sizing file;
- the digests of the bands file and of each scenario config;
- `evidenceKind`.

The recipe-test verifier rejects unknown predicate types. Scale bundles
therefore cannot enter its ingest path or the corroboration site, and
recipe-test evidence keeps its rule that simulated runs never reach it.

**Signing.** Whoever runs the check signs the bundle, in the same ways as
recipe-test evidence: keyless through Sigstore, with `--signing-key`, or
through a private Sigstore. AICR does not decide whose runs count. The
consumer decides when it verifies runs or computes a claim (see Trust).

**Observed readings.** A production cluster running the recipe can add an
`observed` reading from the `observe` scenario, which adds no load. It
requires all of the following:

- the cluster runs the recipe's exact digest;
- no listed workload's values are overridden;
- every listed workload ran for at least 7 days without an OOMKill or
  restart.

The check verifies pod age, restart history and versions; the signer
attests the rest. Observed counts never enter an environment's count. The
claim shows them on their own line, and they are the only signal for
drift over weeks, such as maintenance-operator's growth at a constant node
count (ADR-030).

### Trust

AICR follows ADR-007's trust model. A signature binds a run to its
signer's identity, and the reader decides which signers to believe. The
tool holds no list of its own.

- **Verifying a run.** `aicr evidence verify` dispatches
  `scale-evidence/v1` bundles like the other kinds, with the same flags.
  With no pinning flag it accepts any valid signature.
  - `--expected-issuer` and `--expected-identity-regexp` pin a keyless
    signer.
  - `--key` pins a KMS or PEM key.
  - `--trust-root` adds a private Sigstore.
- **Capping environments.** AICR cannot check a declared environment, so
  `aicr evidence claim` also takes `--allowlist <file>`. The file uses the
  `pkg/evidence/allowlist` schema of `recipes/evidence/allowlist.yaml`,
  with its classes and anti-sybil rules, plus a `maxEnvironment` field per
  entry: `observed` or an environment name. With the flag set:
  - a listed signer's run counts in its declared environment or the
    entry's `maxEnvironment`, whichever has the lower fidelity, as if it
    had run there;
  - `maxEnvironment: observed` admits only the signer's observed readings;
  - an unlisted signer's run is left out of the counts and listed as
    reported, as ADR-007's allowlist does for unlisted signers;
  - an entry without `maxEnvironment` fails closed with
    `ErrCodeInvalidRequest`. The field is optional in the shared schema,
    and the recipe-test readers ignore it.
- **No allowlist.** Without `--allowlist`, every run that passes
  verification counts in the environment it declared.
- **What stays fixed.** The trust inputs choose which runs count, never
  what a run means. The environment definitions, with their coverage rows
  and caveats, and the separation from recipe-test evidence are the same
  for every consumer.

### The claim

`aicr evidence claim <recipe> --pointers <dir>` verifies the recipe's
scale pointers under `<dir>`, laid out as ADR-007's
(`<dir>/<recipe>/<source>/*.yaml`). It prints the recipe's claim for an
AICR release, by default the running binary's, and takes the trust flags
above. A claim can be computed at any time; how often runs happen is the
consumer's choice. The same pointers, release and flags give the same
bytes, as text or JSON. All values below are illustrative:

```text
Scale validation: gb300-generic-ubuntu-training @ <digest>, AICR vX.Y
  Signers: allowlist sha256:<digest>
  real             2,000 GPU nodes   (measured on vX.Y-1)
  gpu-simulated    2,500 GPU nodes   (timings are upper bounds)
  api-only        50,000 nodes       (API load is a lower bound; control plane: <name>)
  Observed           <n> GPU nodes   (7 days; measured on vX.Y-3)
  Stale: real 4,000 GPU nodes (measured on vX.Y-3; gpu-operator changed)
  Not covered: driver/firmware, NCCL/fabric, image distribution, provider control plane
  Not covered below real: nfd-master, nic-configuration-daemon
  Convergence: not gated at band 8,000 (no baseline)
  Reported, not counted: 2 runs from unlisted signers
```

- **The trust inputs are printed.** The `Signers` line names them:
  `any valid signature`, the pinning flags, or the allowlist's digest. The
  same pointers give different claims under different trust inputs, so a
  claim always says which it used.
- **Runs combine.** A claim combines runs from any number of
  environments, clusters and days, and higher fidelity counts toward lower
  (see Environments). A recipe with a 50,000-node `api-only` run and a
  2,000-node `real` run claims about 50,000 in `api-only` and 2,000 in
  `real` and `gpu-simulated`. Environments are never shown in combination
  unless a definition combines them: no run here shows a per-node agent
  under the control-plane load of the largest `api-only` count.
- **The count per environment** is the largest count from a current,
  counted run that passed every criterion the environment counts. It
  stands only if no other current, counted run failed at a smaller count
  in that environment.
- **Current and stale.** A run is current for the release when nothing it
  measured has changed since: each listed workload's version, resolved
  values and sizing file, the bands file, the definition of its
  environment, and each scenario config it used. The predicate's digests
  make this a direct comparison. Any other run is stale.
  - A stale run never sets an environment's count.
  - A stale count larger than the current one is printed on its own line,
    with what changed. Whether to act on it is the consumer's choice.
- **No age limit.** AICR sets none. Every count states the AICR version it
  was measured on, and the JSON adds the run's `attestedAt`, so a consumer
  that wants a limit applies its own.
- **An environment with no counted run** prints `not measured`. A claim
  may carry simulated environments only. Which recipes keep a real count
  is up to whoever publishes the claim; this ADR names none.
- **Every environment carries the caveat its definition gives**, whatever
  the trust inputs.

### NVIDIA's own runs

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
- **Workflow refs.** Each workflow signs from the default branch or a
  release tag.
- **Runners.** Clusters outside GitHub-hosted runners, such as large
  simulated fleets and reserved GPU hardware, are reached through
  self-hosted runners registered to NVIDIA/aicr.
- **Pointers.** Each run of these workflows, passing or failing, is
  committed as an ADR-007 pointer under
  `recipes/scale-evidence/<recipe>/<source>/` through a bot pull request.
  The claim NVIDIA publishes is therefore reviewed and kept in git
  history.
- **Cadence.**
  - API-only: every release, on its release candidate, for every recipe
    with a contract, at each band point the available control plane can
    hold.
  - GPU-simulated and real: whenever capacity allows.
  - Nightly: the 500-node band also runs nightly on KWOK in CI, as an
    unsigned regression signal.
- **The published claim** is
  `aicr evidence claim <recipe> --pointers recipes/scale-evidence --allowlist recipes/scale-evidence/allowlist.yaml`.

### Sizing

ADR-030's sizing files extend to the other values #2430 names, under
ADR-030's rules:

- a tier only lowers a value;
- only a stated GPU node count selects a tier;
- a tier never touches an override;
- every value rests on a measurement near its tier's bound.

The extensions:

- **CPU.** `requests` and `limits` gain `cpu` beside `memory`, measured as
  p90 and max in cores.
- **Integer values.** An entry may name an integer path, such as replicas,
  workers, or client QPS and burst. QPS is measured as the client's
  request rate and throttling.

Today's values stay the top tier, sized for the largest qualified band.
Raising a default is an ordinary default change, backed by a scale run at
the top band before it merges. No criteria axis is added.

A scale run bundles with `--nodes` set to its own GPU node count, so each
band exercises the tier a user stating that count gets. Tiers below the
smallest band rest on ADR-030's readings alone.

### The #2429 requirements

| Requirement | How it is met |
|---|---|
| Selecting the contract requires explicit intent | The recipe opts in through data, the run through `--phase scale`, and sized values through a stated count (ADR-030). The contract changes no deployed value |
| Node count alone never silently specializes a recipe | The check reads node counts only to report them. No count from a snapshot or from `criteria.nodes` selects anything |
| Identical inputs give byte-stable output | The contract is digest-covered recipe data, bundles do not change, and the claim depends only on its pointers, the release and the trust flags |
| Each value has one source of truth | Workloads, units, scenarios and densities: the recipe. Thresholds and budgets: the bands file. What each environment can show: the environments file. Sized values: the sizing files. Counts: the signed runs. Which runs count: the consumer's trust flags |
| Overrides compose or fail clearly | `--set*` and `--dynamic` compose as ADR-030 and #3712 define. A claim covers the recipe's own values; a bundle that overrides a listed workload's resources is outside it, and `aicr bundle` warns |
| Unsupported deployer and `--dynamic` combinations fail before bundle output | The contract renders nothing into a bundle, so it adds no combination. ADR-030's rules stand |
| Existing queries and bundles are unchanged without opt-in | A recipe without `validation.scale` resolves and bundles byte-identically, and `--phase all` runs what it runs today |
| Actual size differs from the declared size | The claim reports measured counts. The check fails when the cluster has more GPU nodes than the tier its stated count selects |

## Consequences

**Positive:**

- A recipe gains a scale claim through data alone, at the cost it
  warrants: simulated counts for most recipes, real counts where
  maintainers keep them.
- Simulated runs become evidence without weakening recipe-test evidence,
  and every simulated number carries its environment.
- A new kind of environment, such as a simulator AICR has never heard of,
  is a data change.
- Anyone can produce scale evidence, such as a partner on a bring-up
  cluster, and any consumer can choose to trust it with the flags it
  already uses for `aicr evidence verify`.
- The known failures become regression tests instead of incidents.
- Defaults raised for large clusters are tested before they ship.

**Negative:**

- **A simulated count is only as good as its calibration.** Until the
  back-tests confirm the coverage table, a simulated count can overstate
  what it shows. Labels limit the harm; they do not remove it.
- **Every environment rests on trusting the signer**, because AICR does
  not inspect the environment a run declares. `--allowlist` is how a
  consumer limits that trust.
- **Claims differ by consumer.** The same pointers give different claims
  under different trust inputs, so a claim means something only together
  with the inputs it prints.
- **A claim sees only the runs it is given.** Whoever assembles the
  pointers can leave failed runs out. NVIDIA commits every run of its own
  workflows; other publishers must say what they do.
- **Opting in changes the recipe's digest once**, so its recipe-test
  evidence must be regenerated.
- **Above 5,000 nodes a result holds only for the control plane it ran
  on.**
- **New upkeep:** a phase, an evidence kind, `maxEnvironment` in the
  allowlist schema and NVIDIA's scale allowlist, the bands and
  environments files, scenarios kept in step with kaps-bench, and a
  kube-burner pin per release.

## Adoption plan

1. **This ADR and its first change:**
   - the `validation.scale` schema and loader checks;
   - the `scale` phase name, excluded from `all`;
   - the `ScaleBands` and `ScaleEnvironments` kinds, with the first three
     environment definitions, and their ADR-022 §2 rows;
   - query support.

   No check runs yet.
2. **The check:**
   - kube-burner in the validator image, with the first scenarios exported
     from kaps-bench;
   - the new keys and the `--environment` flag;
   - the scale predicate and its `aicr evidence verify` dispatch,
     `maxEnvironment` in the allowlist schema, `aicr evidence claim`, and
     NVIDIA's scale allowlist;
   - the API-only workflow and the nightly lane;
   - the #3253 fix.
3. **The reference recipe**, proposed as `gb300-generic-ubuntu-training`:
   its components requalified (#2430) and sized, the GPU-simulated
   workflow, and its claim shipped in a release. A second recipe then opts
   in with data alone.
4. **API-only runs at 25,000 and then 50,000 nodes**, on a control plane
   that can hold them.
5. **The real-node workflow and observed readings.**

Each step updates the pages it affects:

- `docs/user/cli-reference.md`;
- `docs/user/validation.md`;
- the recipe-development pages;
- `docs/contributor/validator.md`;
- `docs/contributor/uat.md`;
- `docs/contributor/component-sizing.md`.

## Open questions

- **Positive evidence of an environment**, such as proof that a node is
  real, so a declaration need not rest on the signer alone.
- **Superseding a failed run**, such as an infrastructure flake, so one
  failure does not block a count until the run goes stale.
- **Per-node agents under cluster-sized load**, which no environment
  defined today shows. A definition that combines simulated GPU nodes with
  API-only ones could.
- **Per-workload results through redaction** (milestone 2).
- **Budget margins**, once baselines exist.
- **Whether 500 KWOK nodes fit a GitHub-hosted runner.**
- **API latency on managed control planes** without API server metrics:
  accept "not measured", or require the metrics above some band.
- **A scale view on the evidence site.**
- **Memory history for observed readings**, which needs the scrape gaps
  closed ([#3265](https://github.com/NVIDIA/aicr/issues/3265) to
  [#3269](https://github.com/NVIDIA/aicr/issues/3269)).
