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
`aicr validate --phase scale` runs the scenarios with kube-burner on a
cluster whose GPU nodes are all at one fidelity level: API-only (KWOK),
GPU-simulated (Mokka) or real. Whoever runs it signs the result as a new
evidence kind, `scale-evidence/v1`, which is kept apart from recipe-test
evidence. Any consumer can compute a recipe's claim from its signed runs
at any time: for each level, the largest node count that passed the
checks that level can show. The consumer chooses whose runs count, with
the same flags as `aicr evidence verify` and an allowlist that caps each
signer's level. Simulated counts are part of the claim and are always
labelled, so a recipe can be qualified by simulation alone. A recipe
without the block is unchanged.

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
- The claim states, for each fidelity level, the largest node count
  passed, and the AICR version each count was measured on.
- No reader can mistake a simulated count for a real one.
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
- **Deciding whose runs count, how often runs happen, or how old a count
  may be.** These are the consumer's choices. NVIDIA's are listed under
  NVIDIA's own runs.

## Context

### Fidelity levels

The control plane is real at every level. Only the node is simulated.

| Level | Node | Can show | Cannot show |
|---|---|---|---|
| API-only | KWOK: a Node object and its pods, with no kubelet. Its GPU capacity, labels, ResourceSlices and agent objects (NodeFeature, NicDevice) are written for it | Load on central controllers and the control plane as object count grows. The API load is a lower bound, because no kubelet or agent runs | Per-node agents, pod startup, anything a kubelet does |
| GPU-simulated | Mokka: a real kubelet and real agents on a CPU VM, with a mocked GPU | Per-node agent cost, rollouts, API load from N agents | Real timings: the VMs are overcommitted 4:1, so pod startup and rollout times are upper bounds |
| Real | A GPU node | Driver, fabric and real timings | |

All of a run's GPU nodes are at one level (see Coverage).

Mokka's KWOK support
([MEP-0008](https://github.com/NVIDIA/k8s-test-infra/blob/main/enhancements/meps/0008-fgo-integration/README.md))
is merged as a design, and its implementation
([NVIDIA/k8s-test-infra#1244](https://github.com/NVIDIA/k8s-test-infra/issues/1244))
is open. It publishes GPU capacity, GFD and NFD labels and ResourceSlices
for KWOK nodes, but no NodeFeature or NicDevice objects, which are what
the NFD master and the NIC daemon cache.

### The known failures

| Failure | Grows with | Cheapest level expected to reproduce it |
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
      bands: [500, 2500, 8000]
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
- **`bands`** name points defined in the bands file (see Bands).
- **`load`** sets how many pods and NicDevices a scenario creates per
  node, so units other than nodes are exercised at the recipe's density.
- **`workloads`** lists what the pass criteria watch, each in its
  component's namespace. `unit` is one of `gpuNodes`, `totalNodes`, `pods`
  or `nicDevices`. It sets three things:
  - what the scenarios grow;
  - what the run reports beside node counts;
  - which objects must exist at real count and size before a simulated
    level may count the workload.

The loader fails closed with `ErrCodeInvalidRequest` on:

- an unknown unit;
- a workload whose component is not in the recipe;
- a check that is not a `scale` entry;
- a band the bands file does not define.

The block selects nothing and renders nothing, so a bundle changes only in
its `recipe.yaml`. Profile-bearing recipes decode strictly, so a release
that reads the block must ship before one writes it into such a recipe
([ADR-022](022-artifact-maturity-and-deprecation.md) §3).

### Coverage

A result counts at a level only if the level can show it. This is the
first version, to be replaced by the back-test results:

| Criterion | API-only | GPU-simulated | Real |
|---|---|---|---|
| API latency SLOs | Counts, at KWOK's lower-bound load | Counts | Counts |
| Pod startup SLO | Does not count | A pass counts; a miss is inconclusive | Counts |
| No OOMKill or restart of a listed central controller | Counts | Counts | Counts |
| No OOMKill or restart of a listed per-node agent | Does not count | Counts | Counts |
| Convergence budgets | Central controllers only | A pass counts; a miss is inconclusive | Counts |
| `aicr snapshot` completes | Counts | Counts | Counts |

At the simulated levels, a listed workload counts only if the objects its
unit names exist at real count and size. Until real-size NodeFeature and
NicDevice objects can be written for simulated nodes, the NFD master and
the NIC daemon count only at the real level, and the claim lists them as
not covered below it.

**One level per run.** Every GPU node in a run is at the same level.
Nodes without GPUs, such as those that host the central controllers, may
also be present, and count toward the total only. A run whose GPU nodes
span more than one level is rejected before anything is signed. A run
therefore counts only at levels it actually ran at, and a failure caused
by load at one level is never charged to another.

**What each level counts.** The real and GPU-simulated counts are GPU
nodes. The API-only count is every node, because central controllers
cache them all. A node that advertises GPU capacity is a GPU node at
every level, so the KWOK nodes of an API-only run are its GPU nodes for
sizing and for the `gpuNodes` unit.

**Higher levels count toward lower ones.** A run's results count at its
own level and at every lower level, for the criteria each lower level
counts. This holds for failures as well as passes. A real run with 2,000
GPU nodes and 2,100 nodes in all counts 2,000 at the real and
GPU-simulated levels and 2,100 at the API-only level. A per-node agent
failing on that run does not block the API-only count, because API-only
does not count per-node agents.

**Classifying a run.** The check assigns each GPU node a level:

- a node with the `kwok.x-k8s.io/node` annotation is API-only;
- a node Mokka marks as simulated is GPU-simulated. The marker is to be
  agreed with the Mokka maintainers; the UAT lane uses
  `mokka.nvidia.com/type`;
- every other GPU node is real.

The API cannot prove a node is real, so whether to believe a signer's
real level is the consumer's decision (see Trust).

### Bands and pass criteria

Band points are 500, 2,500 and 8,000 nodes, then 25,000 and 50,000. They
live in `recipes/validators/scale/bands.yaml`, a `ScaleBands` file at
`aicr.run/v1beta1`. A run is judged against the smallest band at or above
its total node count. The claim reports the measured count, not the band.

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
  controller to be Ready, and for joined nodes to be labelled and Ready.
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
- The check reads OOMKills and restarts from the API, classifies the
  run's level, and counts its GPU nodes and total nodes.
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
| `scaleLevel` | `api-only`, `gpu-simulated` or `real` |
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

`aicr validate --phase scale --emit-attestation` writes a bundle of
predicate type `https://aicr.run/scale-evidence/v1`. It reuses ADR-007's
layout, signing and verifier steps, and records:

- the run's level, its GPU and total node counts, the totals and the band;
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
attests the rest. Observed counts never enter the three level counts. The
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
- **Capping levels.** The API cannot prove a node is real, so
  `aicr evidence claim` also takes `--allowlist <file>`. The file uses the
  `pkg/evidence/allowlist` schema of `recipes/evidence/allowlist.yaml`,
  with its classes and anti-sybil rules, plus a `maxLevel` field per
  entry: `observed`, `api-only`, `gpu-simulated` or `real`. With the flag
  set:
  - a listed signer's run counts at its recorded level or the entry's
    `maxLevel`, whichever is lower, as if it had run at that level;
  - `maxLevel: observed` admits only the signer's observed readings;
  - an unlisted signer's run is left out of the counts and listed as
    reported, as ADR-007's allowlist does for unlisted signers;
  - an entry without `maxLevel` fails closed with
    `ErrCodeInvalidRequest`. The field is optional in the shared schema,
    and the recipe-test readers ignore it.
- **No allowlist.** Without `--allowlist`, every run that passes
  verification counts at the level it recorded.
- **What stays fixed.** The trust inputs choose which runs count, never
  what a run means. The level a run recorded, the coverage table, each
  level's caveat, and the separation from recipe-test evidence are the
  same for every consumer.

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
  Real GPU nodes          2,000   (measured on vX.Y-1)
  GPU-simulated nodes     2,500   (Mokka; timings are upper bounds)
  API-only nodes         50,000   (KWOK; control plane: <name>)
  Observed                  <n>   (7 days; measured on vX.Y-3)
  Stale: real 4,000 (measured on vX.Y-3; gpu-operator changed)
  Not covered: driver/firmware, NCCL/fabric, image distribution, provider control plane
  Not covered below real: nfd-master, nic-configuration-daemon
  Convergence: not gated at band 8,000 (no baseline)
  Reported, not counted: 2 runs from unlisted signers
```

- **The trust inputs are printed.** The `Signers` line names them:
  `any valid signature`, the pinning flags, or the allowlist's digest. The
  same pointers give different claims under different trust inputs, so a
  claim always says which it used.
- **Runs combine.** A claim combines single-level runs from any number of
  clusters and days, and higher levels count toward lower ones (see
  Coverage). A recipe with a 50,000-node API-only run and a 2,000-node
  real run claims about 50,000 at the API-only level and 2,000 at the real
  and GPU-simulated levels. The levels are never shown in combination: no
  run shows a per-node agent under the control-plane load of the largest
  API-only count.
- **The count per level** is the largest count from a current, counted
  run that passed every criterion the level counts. It stands only if no
  other current, counted run failed at a smaller count of that level.
- **Current and stale.** A run is current for the release when nothing it
  measured has changed since: each listed workload's version, resolved
  values and sizing file, the bands file, and each scenario config it
  used. The predicate's digests make this a direct comparison. Any other
  run is stale.
  - A stale run never sets a level's count.
  - A stale count larger than the current one is printed on its own line,
    with what changed. Whether to act on it is the consumer's choice.
- **No age limit.** AICR sets none. Every count states the AICR version it
  was measured on, and the JSON adds the run's `attestedAt`, so a consumer
  that wants a limit applies its own.
- **A level with no counted run** prints `not measured`. A claim may carry
  simulated levels only. Which recipes keep a real count is up to whoever
  publishes the claim; this ADR names none.
- **Every level carries its fixed caveat**, whatever the trust inputs.

### NVIDIA's own runs

NVIDIA publishes claims for its recipes as one consumer of the mechanism
above. These choices are project practice, not rules of the tool, and
another consumer may make different ones.

- **Signers.** `recipes/scale-evidence/allowlist.yaml` lists the project's
  workflows, each with its `maxLevel`. Workflow names are proposals:

  | Signer | `maxLevel` |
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
| Each value has one source of truth | Workloads, units and scenarios: the recipe. Thresholds and budgets: the bands file. Load shape: the scenario configs. Sized values: the sizing files. Counts: the signed runs. Which runs count: the consumer's trust flags |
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
  and every simulated number carries its level.
- Anyone can produce scale evidence, such as a partner on a bring-up
  cluster, and any consumer can choose to trust it with the flags it
  already uses for `aicr evidence verify`.
- The known failures become regression tests instead of incidents.
- Defaults raised for large clusters are tested before they ship.

**Negative:**

- **A simulated count is only as good as its calibration.** Until the
  back-tests confirm the coverage table, a simulated count can overstate
  what it shows. Labels limit the harm; they do not remove it.
- **The real level rests on trusting the signer**, because the API cannot
  prove a node is real. `--allowlist` is how a consumer limits that trust.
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
- **New upkeep:** a phase, an evidence kind, `maxLevel` in the allowlist
  schema and NVIDIA's scale allowlist, the bands file, scenarios kept in step with kaps-bench, and a kube-burner pin per
  release.

## Adoption plan

1. **This ADR and its first change:**
   - the `validation.scale` schema and loader checks;
   - the `scale` phase name, excluded from `all`;
   - the `ScaleBands` kind and its ADR-022 §2 row;
   - query support.

   No check runs yet.
2. **The check:**
   - kube-burner in the validator image, with the first scenarios exported
     from kaps-bench;
   - the new keys, the scale predicate and its `aicr evidence verify`
     dispatch, `maxLevel` in the allowlist schema, `aicr evidence claim`,
     and NVIDIA's scale allowlist;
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

- **Positive evidence of a real node**, so the real level need not rest
  on the signer alone.
- **Superseding a failed run**, such as an infrastructure flake, so one
  failure does not block a count until the run goes stale.
- **Per-node agents under cluster-sized load**, which single-level runs
  cannot show, if MEP-0008 makes it cheap to test.
- **Per-workload results through redaction** (milestone 2).
- **Budget margins**, once baselines exist.
- **Whether 500 KWOK nodes fit a GitHub-hosted runner.**
- **API latency on managed control planes** without API server metrics:
  accept "not measured", or require the metrics above some band.
- **A scale view on the evidence site.**
- **Memory history for observed readings**, which needs the scrape gaps
  closed ([#3265](https://github.com/NVIDIA/aicr/issues/3265) to
  [#3269](https://github.com/NVIDIA/aicr/issues/3269)).
