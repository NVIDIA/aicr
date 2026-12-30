# UAT Day/Night Cycle and Reservation Broker

**AICR's real-hardware UAT runs on a small set of reserved GPU pools that must be time-shared.** The day/night broker (issue #1274) arbitrates that scarce capacity so contending runs *queue* instead of racing the hardware, driven entirely by a checked-in registry. This page explains the operating model, how to request a run, how queuing behaves, and how to add a reservation.

## The day/night cycle

Each reserved GPU pool follows a daily cycle, with every phase acquiring the *same* per-reservation lease so CI and human use never overlap on one reservation (the `azure-h100` [standing cluster](#capacity-assertions-and-the-gcp-posture) is the exception: no lease covers human use of it):

- **Night — the nightly batch.** On a cron, `uat-nightly-batch.yaml` runs the [version matrix](#the-version-matrix) per reservation — `main` plus the previous N stable releases — each cell a full provision → CUJ → evidence → publish → teardown (for `intent=inference` the CUJ serve step runs only on GCP (#1644); it stays commented out in `uat-aws.yaml` and `uat-azure.yaml`, so those cells run provision → install → validate/conformance → verify → teardown). This is the `lifecycle=nightly` mode: provision-and-destroy under a run-scoped cluster name, except `azure-h100`, which resets and reuses the [standing cluster](#capacity-assertions-and-the-gcp-posture) instead.
- **On demand — handoff.** The [daytime human-access deployment](#daytime-human-access-deployment) is stood up with `lifecycle=daytime-up`: provision, deploy the stack, and **hold on success** (tearing down on failure or cancellation) under an ephemeral, `(slug, slot)`-scoped cluster name (`aicr-uat-day-<slug>-<slot>-<run-id>`, [ADR-017](https://github.com/NVIDIA/aicr/blob/main/docs/design/017-uat-cluster-name-convention.md)) — unique per provision, so a re-provision never reuses the name the previous teardown just deleted (which collides with cloud deletion tombstones and stale terraform-state locks). This is **on demand — there is no morning cron**: an operator dispatches it when they want a cluster (see [Requesting a daytime cluster](#requesting-a-daytime-cluster)). DC2 owns the provision-and-hold mechanic; DC8 (`uat-daytime.yaml`) owns *which* flavor lands on *which* cloud and how access is shared.
- **Day — human use.** The daytime cluster is used outside CI — humans reach it [out-of-band](#daytime-human-access-deployment), never through the CI path.
- **Evening — teardown.** `uat-daytime.yaml` fires `lifecycle=daytime-down` on an evening cron — the **only** scheduled daytime edge — against **every non-kind reservation in the registry**, to tear down any daytime cluster and release the reservation **before** the next night batch. It covers every reservation, not just the ones carrying a `daytime-intent`, because `daytime-up` can be dispatched against any of them. It is an unconditional safety net: it runs whether or not anyone stood a cluster up, so a manually-provisioned daytime cluster left running is reclaimed without anyone remembering to ask. It is a teardown *attempt*, not a guarantee — if the destroy itself fails, the [pre-batch guard](#pre-batch-guard) blocks the nightly batch rather than letting it race the still-held cluster.

The phases are independently scheduled (cron edges), not chained: the per-reservation lease — plus a [pre-batch guard](#pre-batch-guard) — keeps them from overlapping, so a crashed or overrunning phase never orphans the reservation. A hosted GitHub Actions job is capped at the runner's timeout (hours, not a whole working day), so a single lease-holding run cannot span the day; the lease only needs to cover the brief transition windows, and the steady-state daytime cluster's existence is tracked by its `(slug, slot)`-scoped name **prefix** (`aicr-uat-day-<slug>-<slot>-*`, discovered by a list-and-match scan) rather than a continuously held run.

> What ships today is the **night side** (the nightly batch), the **lease + dispatch surface** every phase builds on, DC2's **per-intent selection**, **daytime provision-and-hold / teardown mechanics**, and **pre-batch guard**, DC8's **day side** — the `uat-daytime.yaml` scheduler that stands up one human-facing deployment per cloud **on demand** and tears it down on an evening safety-net cron, and DC3's **served-inference CUJ** — the `phase_serve` step of an `intent=inference` run (deploy a `DynamoGraphDeployment`, hit its OpenAI-compatible endpoint, assert a completion); the `phase_serve` runner source ships and is selected by intent and platform, but the workflow step runs on one of the three cloud pipelines: it is live in `uat-gcp.yaml` (#1644) and stays commented out in `uat-aws.yaml` and `uat-azure.yaml`, so AWS and Azure runs validate the inference platform without executing the serving CUJ.

## Requesting a UAT run

All UAT runs go through one entry point, `uat-run.yaml` — the shared dispatch surface that owns the reservation lease. To request a run, dispatch it with a reservation name from the registry:

```bash
gh workflow run uat-run.yaml --repo NVIDIA/aicr --ref main -f reservation=aws-h100
```

`uat-run.yaml` resolves the reservation row, then invokes the cloud-appropriate reusable pipeline (`uat-aws.yaml`, `uat-gcp.yaml`, `uat-azure.yaml`, or — for the `service: kind` real-silicon lane — `uat-kind.yaml`). A typo'd reservation name fails fast in the resolve step (the `uat-broker` helper exits *not found*). For manual debugging, `skip_tests` and `skip_delete` inputs are available. `skip_delete` takes effect only on the kind lane: a `nightly` run on a cloud reservation refuses it and the daytime lifecycles ignore it, so hold a cloud cluster with `lifecycle=daytime-up` (see **Debugging holds** under [the orphan janitor](#the-orphan-janitor-backstop-teardown)).

The **nvkind lane** (`cloud: kind`, DC5 #1278) is a full sibling of the cloud lanes — same `uat-run` dispatch, same reservation lease, same nightly batch, same phase-by-phase runner (`tests/uat/kind/run`, sharing `tests/uat/lib/collect-debug.sh`), and the same signed-evidence emit → verify → ingest. It differs only in provisioning: instead of a `github.com/mchmarny/cluster` actuator it stands up a **single-node, single-GPU nvkind cluster on a self-hosted GPU runner** (`.github/actions/gpu-cluster-setup`) and tears it down with `.github/actions/gpu-test-cleanup` — no cloud credentials, no capacity reservation (the runner *is* the lease). Validator/agent images resolve to the runner-local `ko.local` registry for `main` cells; release cells install the released `aicr` and pull released images. Scope is honestly H100 ×1, single-GPU.

Two further inputs shape the run (both default to the nightly-batch behavior, so the cron needs neither):

```bash
# Inference intent, nightly provision→validate→teardown (serve CUJ wired, commented out on AWS; live only on GCP, #1644)
gh workflow run uat-run.yaml --repo NVIDIA/aicr --ref main \
  -f reservation=aws-h100 -f intent=inference

# On demand: stand up the daytime cluster and hold it (single reservation)
gh workflow run uat-run.yaml --repo NVIDIA/aicr --ref main \
  -f reservation=aws-h100-dev-1 -f lifecycle=daytime-up

# Evening teardown of the held daytime cluster
gh workflow run uat-run.yaml --repo NVIDIA/aicr --ref main \
  -f reservation=aws-h100-dev-1 -f lifecycle=daytime-down
```

The nightly batch and the daytime handoff/teardown call this *same* surface, so every run for a reservation contends on one lease.

**Per-step results.** Besides the signed evidence pointer, each cloud pipeline uploads `uat-<cloud>-snapshot-result-<run_id>-<attempt>` on every outcome (the nvkind lane names it `uat-kind-<intent>-snapshot-result-…`). It holds `snapshot-result.json`, a [CTRF](https://ctrf.io) report written by `phase_prep` through the shared `tools/ctrf` emitter, recording the live-cluster `aicr snapshot` step as `passed` or `failed` with its duration, or as `other` when the runner is interrupted while the agent runs. A report-write problem is logged as a workflow warning and never changes the phase's verdict. The file is written before the snapshot-failure debug dump, so it is present in the failure-debug bundle as well. The other phases already produce structured results of their own: `aicr validate --output` writes CTRF (`dry-run.json`, `report.json`) and `aicr evidence verify -t json` writes `evidence-result.json`.

**What the failure-debug bundle can and cannot show.** `collect_cluster_debug` (`tests/uat/lib/collect-debug.sh`) runs after a phase has failed, so it sees only what the failed check left on the cluster. It dumps the operator CRs and the platform workload CRs whose CRDs exist, plus every JobSet (`cr-jobsets.txt`): a JobSet sits between a `TrainJob` and its Jobs, so a `TrainJob` stuck in deletion is hard to explain without it. The bundle is a public artifact, so each CR is reduced to its metadata, status and an allowlist of spec fields (`CLUSTER_DEBUG_CR_FILTER`). Annotations, `env`, `command`, `args` and free-form config are left out of these dumps; read those from the manifests. Nothing else in the artifact is filtered: `describe pods` output for the operator namespaces, pod logs and `serve-logs/` can contain literal `env` values, so never pass a credential to a UAT workload as one. State a check deletes during its own cleanup is not in the bundle. For two such waits, the check itself reports that state in `report.json`: see [Evidence kept when a wait expires](validator.md#evidence-kept-when-a-wait-expires).

## Install and readiness phases

Deploying the stack and certifying that it converged are two separate runner phases, and two separate workflow steps, so a failed run says which half broke ([#2630](https://github.com/NVIDIA/aicr/issues/2630)):

| Workflow step (`id`) | Runner phase | What it does | A failure means |
|---|---|---|---|
| `UAT - install (helmfile apply)` (`install`); `UAT - install (helmfile apply or argocd sync)` on AWS | `install` | Applies the bundle (helmfile, or the Argo CD app-of-apps), then dumps the post-install cluster state | The apply or sync itself failed: chart fetch, Helm error, Argo CD sync. Often infra; investigate if it recurs |
| `UAT - readiness gate (validate --phase deployment)` (`readiness`) | `readiness` | Runs `aicr validate --recipe bundle/recipe.yaml --phase deployment` (the recipe the bundle deployed, see #2848) until it passes the required number of consecutive attempts, or times out | A deployment-phase validator never converged. Product signal: the component behind the failing validator did not become ready |

Both phases are invoked as `./tests/uat/<cloud>/run <phase> "${TEST_CONFIG}"`; `run all` runs prep, install, readiness, conformance, the CUJ, and verify in that order. On a gate failure the readiness phase emits an `::error title=UAT readiness gate failed::` annotation whose message lists the failing validators and a short reason, so the run summary names the owner without opening the logs.

**Where validator output lands.** The gate appends every attempt to `cluster-debug/readiness-gate.log` in the failure-debug bundle, headed `===== attempt N @ <time> result=<pass|fail|census-regress> streak=<n>/<required> =====` and followed by that attempt's validate output. For an attempt whose validate run failed, a `--- failed validator output (attempt N) ---` block follows, extracted from the attempt's CTRF report: each non-passed test's name, message, and stdout, including the `Failed resources:` list from the `expected-resources` check. The last such block is the one the gate gave up on. Runs before this split have no block and no readiness step; their install step covered both the apply and the gate, so a failure there is ambiguous until you read `readiness-gate.log`. The `aicr-uat-report` agent skill (`.agents/skills/aicr-uat-report/`) classifies install and readiness failures this way and echoes the last block when it downloads a bundle.

## Selecting the intent

The `intent` input (`training` — the default — or `inference`) selects both the recipe criteria and the per-intent test config the pipeline consumes: `tests/uat/<cloud>/tests/h100-<intent>-config.yaml`. The two configs are siblings with the same `AICRConfig` shape; they differ only in `spec.recipe.criteria.intent`/`platform` (`training`/`kubeflow` vs `inference`/`dynamo`) and the stable evidence push prefix. Both intents provision from the *same* `cluster-config.yaml` — the GPU pool count comes from the reservation row and the system/CPU pools stay per-run dynamic (GCP autoscales; AWS is fixed at `desired: 3`), so nothing about the cluster shape is hardcoded per intent. Nightly `azure-h100` is the exception: both intents run on the [standing cluster](#capacity-assertions-and-the-gcp-posture), whose pools were built once and are not drawn from the cluster-config per run.

The CUJ phase is selected by intent *and* platform: `run all` picks `phase_train`, `phase_serve`, `phase_runai_serve`, or none, through `cuj_phase_for` in `tests/uat/lib/cuj-dispatch.sh`. Platform decides whether a Kubernetes-native CUJ exists at all (a `slurm` leaf has none, because a `TrainJob` would bypass slurmd) and whether it is the platform's own (a `runai` inference leaf installs no Dynamo, so it gets [the Run:ai inference CUJ](#the-runai-inference-cuj)), and intent decides which one. The resolved recipe's components can still veto `phase_serve`: an inference recipe that ships no `dynamo-platform`, such as `l4-eks-ubuntu-inference` on the aws-l4 lane, gets no CUJ, because the `DynamoGraphDeployment` it applies has no CRD to land on. Every cell the nightly batch dispatches, except the `aws-l4` inference cell (no `dynamo-platform`, so no CUJ), declares `kubeflow` or `dynamo`, so exactly one of `phase_train` / `phase_serve` is chosen there (`phase_serve`'s workflow step is live in `uat-gcp.yaml` and commented out in `uat-aws.yaml` and `uat-azure.yaml`, so on those two selection is wired and execution is not). The one committed `slurm` config, `tests/uat/kind/tests/h100-training-slurm-config.yaml`, selects neither, and no lane dispatched through `uat-run.yaml` will run it: the reservation registry carries no platform axis, and the kind lane rejects a non-empty `platform` outright (see [Selecting the platform](#selecting-the-platform)). It runs on [the simulated-GPU Slurm lane](#the-simulated-gpu-slurm-lane).

- **`intent=training` → `phase_train`.** Submits a Kubeflow `TrainJob`, waits for completion, captures logs (`demos/cuj1-training.md`).
- **`intent=inference` → `phase_serve`** (DC3, #1276), when the recipe ships `dynamo-platform`. Deploys a Dynamo `DynamoGraphDeployment` (KAI queue + Frontend/decode-Worker graph — the worker requests its GPU as a scalar `nvidia.com/gpu` limit, matching the device-plugin production default from the #1327 flip; the runner source is converted and ready, and the workflow step is live in `uat-gcp.yaml` (#1644) but still commented out in `uat-aws.yaml` and `uat-azure.yaml`, so only GCP's nightly inference cells exercise it) onto the already-validated inference stack, waits for the pods to become ready, port-forwards the frontend, issues a sample OpenAI-compatible `/v1/chat/completions` request, and asserts a non-empty completion — the inference counterpart of `phase_train`, at CUJ1 parity (`demos/cuj2-inference.md`). It **fails closed** (non-zero exit, captured pod logs/events under `serve-logs/`) on a non-ready deployment or an invalid completion, mirroring `phase_train`'s `Failed=True` handling. The served workload's node scheduling and model are overridable via `SERVE_*` env vars; the defaults track `demos/workloads/inference/vllm-agg.yaml`.

  The stock GCP H100 inference workflow sets `SERVE_REQUIRE_AIBOM=true`. The flag defaults to `false`. To reproduce the check locally, set it to `true` when running `./tests/uat/gcp/run serve <test-config.yaml>`. With the flag enabled, the serve phase labels the workload namespace `aibom.k8saibom.dev/enabled=true`. After a successful completion, it waits up to 120 seconds for a Ready AIBOM owned by the current graph UID. An unreadable or empty UID fails the check immediately. A timeout records the namespace's AIBOMs and recent k8s-aibom controller logs under `serve-logs/`.

In both cases the signed evidence bundle is emitted by the earlier conformance step (which validates the full deployed stack); for training the CUJ step then exercises the deployment, while for inference the serve CUJ runs on GCP and is wired but not executed on AWS and Azure (evidence still covers the deployed stack). `phase_conformance` also cross-checks that the recipe's declared `platform` matches the deployed component set — the platform operator's workload CRD (the current map: `dynamographdeployments.nvidia.com` for `dynamo`, `trainjobs.trainer.kubeflow.org` for `kubeflow`, `nodesets.slinky.slurm.net` for `slurm`, defined in `tests/uat/lib/platform-crd-map.sh`) must be installed — because the emitted bundle's TestGrid tab coordinate is derived from the author-declared platform and is otherwise cluster-unverifiable (the fingerprint does not capture the platform dimension).

An unrecognized `intent` (or a missing sibling config) fails closed in the pipeline's `Validate inputs` step before any provisioning.

### The Run:ai inference CUJ

`phase_runai_serve` (`tests/uat/lib/runai-serve.sh`) is the CUJ of a `platform=runai` inference recipe. Those recipes install `lws`, Knative Serving and the NIM operator beside `runai-cluster`, and no Dynamo, so `phase_serve` has nothing to run on. The phase proves the two things the recipes exist for, with a small image and no model:

1. **Run:ai can use what the recipe installed.** It reads Run:ai's dependency report (the `runai-public` ConfigMap in the `runai` namespace) and requires `lws`, `knative`, and Knative's HPA autoscaler and Kourier to be reported available. It polls, because the Run:ai operator rewrites the report on its own reconcile.
2. **Run:ai schedules the workloads.** It creates a `LeaderWorkerSet` of three pods and a Knative `Service`, both naming `runai-scheduler` as the Run:ai control plane does in the objects it creates. For each it requires every pod to be bound, and all of them to share one `PodGroup` in the Project's queue: `minMember` 3 owned by the `LeaderWorkerSet`, and `minMember` 1 owned by the `Revision`. It then requests the Knative Service on its cluster-local URL from a pod inside the cluster, and waits for the revision to scale to zero: its Deployment asks for 0 replicas and no pod of the revision is left, running or terminating. A pod list it cannot read fails the check.

The `LeaderWorkerSet` half is ADR-024 Gate 6 for `lws`.

The phase runs in a Run:ai Project namespace, named by `AICR_RUNAI_PROJECT_NAMESPACE`, the input the `gang-scheduling` conformance check already takes on these recipes. Run:ai resolves a pod's queue from the Project that owns its namespace, so the phase cannot create a namespace of its own. The Project needs CPU and memory quota; the pods request no GPU. With the variable unset, or naming a namespace without the `runai/queue` label, the phase fails instead of skipping, because a skip would report the cell green without Run:ai having scheduled anything. It deletes what it created and leaves the namespace, which belongs to the Project. Each of its three objects is made with `kubectl create`, never `apply`, so a run fails when one of the names is already taken in the namespace, and it never deletes an object it did not create. A client pod left behind by an interrupted run therefore has to be removed by hand before the next run; it cannot be mistaken for that run's result. Every `kubectl` call runs under `timeout`, bounded inside a polling loop by what is left of the loop's budget.

**No lane runs it today.** A Project needs a Run:ai control plane, and no UAT lane installs or reaches one; the cloud lanes also refuse a non-empty `platform` (see [Selecting the platform](#selecting-the-platform)). Until a lane exists, run the phase by hand against a cluster that has the recipe deployed and is registered with a control plane:

```bash
PROJECT_NAMESPACE="runai-team-a"   # replace with your Run:ai Project namespace
AICR_RUNAI_PROJECT_NAMESPACE="${PROJECT_NAMESPACE}" AICR_BIN="$(command -v aicr)" RUN_ID="local-$(date +%s)" \
  ./tests/uat/gcp/run runai-serve tests/uat/gcp/tests/h100-inference-config.yaml
```

The config file is only checked for existence by this phase. Run that way, it passed once on a GKE cluster under Run:ai 3.0.26. What a lane still needs: a control plane to register with, a cluster record and a bootstrap token minted per run, a Project with quota, and a `platform` input on the cloud workflow that also selects the CUJ step. The cloud workflows pick that step from `inputs.intent` alone, so an inference cell would run Dynamo's `serve`, not `runai-serve`. Training on Run:ai has no CUJ of its own yet: `cuj_phase_for training runai` still returns `train`, which submits a Kubeflow Trainer `TrainJob` that a Run:ai recipe has no CRD for.

### Nightly intent cadence (both intents, all three clouds)

The single nightly cron (`uat-nightly-batch.yaml`, `0 4 * * *`) runs **each nightly-enrolled reservation's `nightly-intents`**, so training *and* inference are exercised nightly on AWS, GCP, and Azure (see the table below; `aws-l4` runs inference only); on `azure-h100` both run on the [standing cluster](#capacity-assertions-and-the-gcp-posture) rather than on a cluster each. (Note: the `phase_serve` serving-CUJ step is live in `uat-gcp.yaml` (#1644) and still commented out in `uat-aws.yaml` and `uat-azure.yaml`, so an AWS or Azure inference cell provisions and validates the inference platform without executing the serving request path.) The set of intents per reservation is data — the `nightly-intents` list in `infra/uat/reservations.yaml` (absent defaults to `[training]`; an explicit empty list `[]` opts the reservation out of the nightly batch entirely — bring-up mode; the evening `daytime-down` still covers every non-kind row):

| Reservation | Cloud | `nightly-intents` | Nightly CUJs |
|-------------|-------|-------------------|--------------|
| `aws-h100` | AWS | `[training, inference]` | `phase_train` + `phase_serve` (serve step commented out); inference release cells gated to `>= v1.5.0` by the [harness-compat floor](#release-cells-and-the-harness-compat-floor) |
| `aws-l4` | AWS | `[inference]` | none: `l4-eks-ubuntu-inference` ships no `dynamo-platform`; inference release cells gated to `>= v1.5.0` by the [harness-compat floor](#release-cells-and-the-harness-compat-floor), which applies to every AWS reservation |
| `gcp-h100` | GCP | `[training, inference]` | `phase_train` + `phase_serve` (serve step live, #1644). [Harness-compat floors](#release-cells-and-the-harness-compat-floor) are `v0.22.0` for training and `v1.2.0` for inference. |
| `azure-h100` | Azure | `[training, inference]` | `phase_train` + `phase_serve` (serve step commented out); release cells gated to `>= v0.18.0` by the [harness-compat floor](#release-cells-and-the-harness-compat-floor) |
| `kind-h100` | kind (nvkind) | `[training, inference]` | training → `phase_train`; inference runs **no `phase_serve`** — its evidence comes from the `--phase all` conformance step (the kind lane runs no serve CUJ; among the cloud lanes only GCP does, #1644). Single-GPU; release cells gated to `>= v0.18.0` by the [harness-compat floor](#release-cells-and-the-harness-compat-floor) (the lane + os-agnostic coordinate fix #1851 postdate v0.17.0) |

**How it stays contention-free — serialize, don't add a second cron.** The intents are folded into the existing [version matrix](#the-version-matrix) as extra cells rather than a second scheduled job. The controller's drive loop is **version outer / intent inner**: for each version it dispatches one intent's full provision→CUJ→teardown cell (an AWS or Azure inference cell currently runs provision→validate→teardown; its serve CUJ stays commented out; an `azure-h100` cell runs reset→CUJ on the [standing cluster](#capacity-assertions-and-the-gcp-posture) and provisions nothing), waits for it (`gh run watch`), then dispatches the next — all through the *same* per-reservation lease. So the intents serialize naturally, and because `main` runs every intent before any release cell, a time-box drop only ever sheds the oldest *release* cells (never `main`'s inference). This is the deliberate DC3 cadence decision: **never schedule two daily crons against one reservation** — the lease is a single-slot queue (one in-progress + one pending), so a second cron plus an occasional human dispatch on the same reservation is a routine three-contender case whose loser is silently [superseded](#how-queuing-works-the-reservation-lease). One cron dispatching serialized cells sidesteps that entirely.

**Cost / tuning.** Listing both intents roughly **doubles a reservation's nightly cell count** (each version now runs two full cluster lifecycles, or two resets of the standing cluster on `azure-h100`). If the batch [time-box](#the-version-matrix) is exceeded the oldest cells are dropped first, so `main` always lands and the freshest releases land when time remains after it (and after any retry of a failed `main` cell); tune `previous_n` (fewer release versions) or `deadline_offset_hours` to fit the window. A released version that predates a platform (e.g. `dynamo`) fails its inference cell's recipe resolution as a genuine regression signal — drop `previous_n` if that coverage is premature. Changing which intents a reservation runs is a registry edit — no workflow change; the `uatbroker` committed-registry test pins the launch set.

**Gating an intent to a minimum release.** A release that cannot pass `main`'s fixtures or harness for an intent is gated by a floor in `tests/uat/compat.yaml`, not by the registry; see [Release cells and the harness-compat floor](#release-cells-and-the-harness-compat-floor).

## Selecting the deployer

The `deployer` input picks which deployer variant of the intent's test config the pipeline consumes. Set to `helmfile` (the default), the pipeline resolves `tests/uat/<cloud>/tests/<accelerator>-<intent>-config.yaml` — the config every existing cell has always run against. Any other value (currently only `argocd`) resolves `<accelerator>-<intent>-<deployer>-config.yaml` — for example `deployer=argocd` on `aws-h100` training loads `tests/uat/aws/tests/h100-training-argocd-config.yaml`.

```bash
# Argo CD variant of the AWS H100 training cell (issue #2194)
gh workflow run uat-run.yaml --repo NVIDIA/aicr --ref main \
  -f reservation=aws-h100 -f intent=training -f deployer=argocd
```

The AICRConfig field `spec.bundle.deployment.deployer` is the source of truth `phase_prep`/`phase_install` read; the workflow input is only how the correct config file is *selected*. `phases.sh:phase_install` dispatches to `install_helmfile` (helmfile lane, unchanged) or `install_argocd` (Argo CD install + repo-creds Secret from `GITHUB_TOKEN` + `kubectl apply` of the `nvidia-stack` app-of-apps + terminal-pass wait on every `Application`). The [readiness phase](#install-and-readiness-phases) that follows install is deployer-agnostic — it validates deployed cluster state (`aicr validate --phase deployment`), not the deployment mechanism — so a green Argo CD cell means the GitOps deploy path converges on the same operator-managed stack the helmfile lane validates.

**How the bundle reaches Argo CD.** `phase_prep` calls `aicr bundle --output oci://ghcr.io/nvidia/aicr-bundle-scratch/<config-metadata-name>:run-<id> --repo oci://ghcr.io/nvidia/aicr-bundle-scratch/<config-metadata-name>` — the path segment is the AICRConfig's `metadata.name` (yq-read from the test-config in `phase_prep`), not the recipe coordinate. The `--output` flag pushes the rendered bundle to GHCR (the job already has `packages: write`), and `--repo` sets the `source.repoURL` baked into every generated `Application`. `install_argocd` provisions a prefix-matched `argocd.argoproj.io/secret-type: repo-creds` Secret from `GITHUB_TOKEN` so Argo CD's repo-server can pull the pushed artifact. Concurrent runs on the same recipe are isolated by the `:run-<id>` tag.

**Coverage today (issue #2194).** Only AWS H100 training carries a `-argocd` config file (`tests/uat/aws/tests/h100-training-argocd-config.yaml`, shared by every `cloud: aws` reservation). Dispatching `deployer=argocd` against a non-AWS reservation (`gcp-h100`, `azure-h100`, `kind-h100`) fails closed at the top level: `uat-run.yaml`'s `unsupported-deployer-for-cloud` guard job emits a red workflow, and the per-cloud `run-<cloud>.if:` skips the reusable pipeline so no cluster is provisioned for a request that couldn't have been served. Only `run-aws` forwards the `deployer` input to its reusable pipeline; the other reusable workflows declare no such input. Nightly enrollment is deliberately deferred until a manual dispatch is green on hardware — mirroring the `azure-h100` (#1722) and `kind-h100` (#1843) onboarding pattern. The `argocd-helm` variant, and extension to gcp/azure/kind, are separate follow-ups.

## Selecting the platform

The `platform` input appends an optional `-<platform>` segment to the test-config filename, so one reservation can carry more than one recipe per intent: empty (the default) resolves the filename every existing cell has always used, and a non-empty value would resolve `h100-<intent>-<platform>-config.yaml`.

**No lane reachable through `uat-run.yaml` admits a non-empty value today.** The mechanism is wired end to end, and the only platform in the tree, `slurm`, needs a cluster none of these lanes has: four schedulable nodes. It runs on [the simulated-GPU Slurm lane](#the-simulated-gpu-slurm-lane) instead, dispatched directly. The two gates below therefore reject every non-empty dispatch, at different levels and for different reasons, and both fail closed *before* anything is provisioned.

**Only the kind lane wires it.** `uat-aws.yaml`, `uat-gcp.yaml` and `uat-azure.yaml` declare no `platform` input and build `TEST_CONFIG` from the intent alone, so a non-empty value dispatched at a cloud reservation would be dropped at the job boundary and that cell would run its default per-intent config to completion and report success for a recipe nobody asked for. Nothing on that path fails on its own, because the default config exists. `uat-run.yaml`'s `resolve` job therefore rejects the combination before any lane starts, naming the platform and the resolved lane; because the reservation row is published only after that check passes, a rejected dispatch leaves `needs.resolve.outputs.cloud` unset and every `run-<cloud>` job's `if` fails to match. The arms of that check are an allowlist of *lanes*, so a platform added later is refused everywhere except the lanes listed.

**And the kind lane admits no value.** `uat-kind.yaml`'s `Validate inputs` accepts the empty platform and nothing else. Its cluster is single-node nvkind, so a `platform=slurm` dispatch could only provision on the leased H100 runner, run one slurmd pod, leave three `Pending` and fail, having spent a slot on scarce contended hardware to do it. The rejection names the offending value and points at the lane that does serve the cell. The `platform` input and the filename segment stay, because they are the shape a platform this lane *could* serve would use; what is bounded is which values it admits.

The two gates are deliberately separate: `uat-run.yaml`'s answers "can this lane serve a platform at all" and is an allowlist of *lanes*, `uat-kind.yaml`'s answers "is this a value this lane admits" and is an allowlist of *values*. Both are covered by `tests/uat/lib/platform-gate_test.sh`, which extracts each step from its workflow with `yq` and runs it verbatim, so the test cannot drift from the gate it protects. The comparison stays verbatim rather than normalizing: `tests/uat/lib/cuj-dispatch.sh` lowercases instead, because it reads a resolved `recipe.yaml` where `ParsePlatform` has already done so.

## Proving NVSentinel remediation

The `faultinject` step runs after `verify` on every cloud lane. It writes a synthetic XID 79 to a GPU node's `/dev/kmsg` and asserts what NVSentinel does about it, in up to three stages ([#2625](https://github.com/NVIDIA/aicr/issues/2625)):

| Stage | Asserts | Runs when the deployed recipe composes |
|---|---|---|
| 1. Detection | `SysLogsXIDError=True` appears on the node | always |
| 2. Quarantine | the node is cordoned | `nvsentinel-quarantine` or `nvsentinel-remediation` |
| 3. Recovery | the node's boot ID changes, then the node is uncordoned by a passing post-reboot DCGM diagnostic (`k8saas.nvidia.com/uncordon-reason=ValidationSucceeded` and a `Succeeded` ValidationRequest that `fault-quarantine` created) | `nvsentinel-remediation` |

A stage that does not apply is recorded as `skipped` in `faultinject-result.json`, not failed. The gates are read from `bundle/recipe.yaml`, the recipe the bundle deployed. No shipped recipe composes either mixin, so nightly cells run Stage 1 only.

**Running Stages 2 and 3.** Dispatch with `nvsentinel_remediation=quarantine` or `remediation`. `phase_prep` then composes the matching mixin onto the cell's leaf overlay through a `--data` overlay of the same name, and fails if the re-resolved recipe does not deploy that step. `remediation` also composes `nvsentinel-health-events-analyzer` and `nvsentinel-node-validation`, which `aicr bundle` requires beside live remediation:

```bash
# Stages 1-3 on AWS H100 training: cordon, janitor reboot, DCGM diagnostic, uncordon
gh workflow run uat-run.yaml --repo NVIDIA/aicr --ref main \
  -f reservation=aws-h100 -f intent=training -f nvsentinel_remediation=remediation
```

**Where it is accepted.** `uat-run.yaml`'s `resolve` job refuses the input before anything is provisioned unless every bound below holds. `tests/uat/lib/platform-gate_test.sh` covers each one.

- **`intent=training`.** The `faultinject` step grows to 15 minutes with quarantine and 55 with remediation, which waits for the post-reboot diagnostic. Remediation sets this bound: once the serve step is live, it takes AWS inference past the job cap. A serving workload left on the node would also hold `node-drainer` for up to its `deleteAfterTimeoutMinutes` (set by the remediation step mixins), so janitor would not reboot it in time. Quarantine does not reboot and would fit the budget, but is held to the same bound.
- **`lifecycle=nightly`.** Quarantine leaves the node cordoned with the fault set, because a syslog fault clears only on a reboot. A held daytime cluster would keep that node out of service.
- **`deployer=helmfile`.** Remediation takes Argo CD training past the job cap too. Quarantine would fit, but is held to the same bound.
- **Built from source (`aicr_version` empty).** The leaf overlay is read from the checkout, so it must match the binary.
- **AWS or Azure for either step, GCP for quarantine only.** Janitor's GPU reset cannot run on GKE's managed driver install, so `aicr bundle` refuses `nvsentinel-remediation` there.

**Evidence is not ingested.** A run with a mixin validated a recipe no catalog leaf ships. Its `ingest-evidence` job is skipped, so the evidence is not recorded against the shipped recipe. Conformance and `verify` still run.

## The simulated-GPU Slurm lane

`platform=slurm` needs **four schedulable nodes**, and the reservation-bound kind lane has one. A Slurm topology block groups *slurmd pods*, the Slinky operator attaches a hard per-hostname `podAntiAffinity` to every NodeSet pod, so four replicas need four nodes; on single-node nvkind one pod would run and three would stay `Pending`. That is why the leased lane refuses the dispatch outright rather than accepting one it could only fail.

`.github/workflows/uat-kind-sim.yaml` is that lane. Four real kind workers whose GPU capacity is **simulated** (a mocked NVML driver tree, a device plugin pointed at it, and a real DCGM host engine reading it), on `ubuntu-24.04`:

```bash
# Simulated four-worker Slurm lane (issue #2358): no hardware, no lease
gh workflow run uat-kind-sim.yaml --repo NVIDIA/aicr --ref main
```

It is dispatched directly, **not** through `uat-run.yaml`: it holds no lease and consumes no GPU capacity, because simulated devices need no hardware. It stands its cluster up through `tests/uat/kind/bootstrap-cluster.sh`, the same committed script a local reproduction calls, so the CI cluster and the local one cannot drift apart; `tests/uat/kind/bootstrap-cluster_test.sh` fails if a workflow or a script under `tests/uat/` runs a `kind create cluster` whose `--name` or `--config` names the Slurm cluster (`aicr-uat-slurm`) or its `slurm-cluster-config.yaml`, directly or through a variable or `${{ env.VAR }}` the same file assigns; a workflow expression there that the file cannot resolve counts as the Slurm cluster, and so does a variable assigned one. Lanes that create a cluster of their own topology and name, such as the GPU-free gpu-operator lane in `.github/workflows/gpu-operator-mokka-test.yaml`, are not copies of this one and are not flagged. The phases come from the shared `tests/uat/lib/phases.sh` through the `tests/uat/kind/run-sim` shim, which differs from `tests/uat/kind/run` only in what the cluster is: the GPU-node census is enforced (four labelled workers) instead of skipped. No CUJ phase runs, because a Slurm recipe has none.

**It gates NVSentinel's GPU health monitors.** The host engine is what the simulated devices add for NVSentinel: its `nvidia-labeler` stamps `dcgm.version` only on nodes with a Ready DCGM pod, and the GPU health monitor DaemonSets select on that label. The lane's `gpu_health` step runs `tests/uat/kind/verify-gpu-health-monitors.sh` after the topology check, and fails unless the monitor is Ready on all four workers and has connected to the host engine; conformance runs only when it passes. It is a lane step rather than a recipe health check because `recipes/checks/nvsentinel` omits the monitor DaemonSets, which legitimately sit at zero pods on any lane with no host engine. Both images are large, and `bootstrap-cluster.sh` pulls both in a local run as in CI. The host engine is a 2.7GB pull from nvcr.io, with up to 1200s (`DCGM_ROLLOUT_TIMEOUT` in `tests/uat/kind/setup-gpu-sim.sh`) to roll out. The monitor image adds another 2.5GB, pre-pulled on every worker under `MONITOR_PREPULL_TIMEOUT` (1200s). Bootstrap pulls the monitor image because `nvidia-labeler` stamps the label as soon as it starts, so otherwise the pull would land inside nvsentinel's 600s `helm --wait` during install.

**Its evidence is not corroboration evidence.** The run signs a bundle with its own workflow identity and verifies against it, but that identity is absent from `recipes/evidence/allowlist.yaml` and from `evidence-ingest.yaml`'s `FIRST_PARTY_IDENTITY` (both pin `uat-(aws|gcp|azure|kind).yaml`), so a bundle attesting to simulated devices cannot reach the evidence dashboard even by accident.

**Manual dispatch only, main tip, one cell.** Whether the whole bundle fits a GitHub-hosted runner is an open question: `kind` gives every node its own containerd store, so images are unshared across five nodes. The lane records disk and memory at each stage into the job summary, and enrolment in the nightly batch waits on a green dispatch and those numbers.

## Cluster lifecycles

The `lifecycle` input selects one of three cluster lifecycles, all sharing the reservation lease:

| Lifecycle | Cluster name | Provisions | Deploys | CUJ | Teardown at job end |
|-----------|--------------|-----------|---------|-----|---------------------|
| `nightly` (default) | `aicr-uat-<run_id>` — run-scoped; `aicr-h100-standing` for `azure-h100` (see [standing cluster](#capacity-assertions-and-the-gcp-posture)) | yes, except on the standing cluster | yes | yes (prep→install→validate→train\|serve→verify; the serve step runs only on GCP (#1644), commented out on AWS and Azure) | yes, except on the standing cluster (`skip_delete` is refused on cloud reservations; on kind it keeps the cluster) |
| `daytime-up` | `aicr-uat-day-<slug>-<slot>-<run_id>` — **ephemeral** | yes | yes (prep→install) | no | **holds on success; tears down on failure/cancellation** |
| `daytime-down` | *discovered* by the `aicr-uat-day-<slug>-<slot>-` prefix | no | no | no | yes (tears down the discovered cluster) |

Names use the **same `aicr-uat-` scheme on all three platforms** (matching the committed `id: aicr-uat` in each `cluster-config.yaml`), so a name is platform-independent. The nightly per-run name isolates concurrent history (OCI tags, Terraform state) per run; `azure-h100` is the exception, running nightly on the fixed `aicr-h100-standing` cluster. The daytime name is **ephemeral** — a stable, `(slug, slot)`-scoped prefix with the up-run's id appended ([ADR-017](https://github.com/NVIDIA/aicr/blob/main/docs/design/017-uat-cluster-name-convention.md)) — so a re-provision never reuses the name the previous teardown just deleted (cloud deletion tombstones and stale terraform-state locks make same-name reuse flaky). The `slug` is a short 2–4 char registry field (account-stable and unique across reservations, where the reservation name is only cloud-unique), and `slot` is a runtime input (default `0`, slot-ready for a future multi-cluster-per-day end state); together they keep the daytime name inside GKE's 40-char cap. Because the name is no longer reconstructable from the reservation/slug alone, the evening `daytime-down` and the pre-batch guard find the held cluster by **scanning the prefix** (`list-clusters`/`az aks list`/`clusters list` + match) — a name-free, list-and-match discovery. (The nightly per-run name needs no discovery: it is derived deterministically from the run id and torn down by the same run.) During the rename the scans carry a second, **legacy** leg matching the old `aicr-uat-day-<reservation>-` prefix so an in-flight old-named daytime cluster is still discovered and torn down; it is a transitional shim removed once none remain. The actuator derives the cluster name, resource group, and terraform-state key all from `.deployment.id`, so recovering the name recovers everything teardown needs. `uat-run.yaml` refuses `skip_delete=true` on a `nightly` run against an aws, gcp or azure reservation, so a debugging hold uses `daytime-up` instead; the daytime lifecycles ignore the flag (see **Debugging holds** under the orphan janitor below).

## Daytime human-access deployment

The **day side** of the cycle (issue #1281, DC8) stands up **one long-lived, human-facing deployment per cloud** for the working day — a place to submit jobs, hit a served endpoint, and demo, **outside CI**. It is *not* a UAT cell: it emits **no evidence bundle** and produces **no TestGrid column**, and access is distributed [out-of-band](#reaching-the-daytime-cluster). The scarce reservation time is split between this human use and the nightly [version matrix](#the-version-matrix); the two never overlap on one reservation because both route through the same lease.

### The cloud→flavor split

Which cloud hosts which flavor is **data, not code**: the `daytime-intent` column of each row in `infra/uat/reservations.yaml`. A row with `daytime-intent: training` or `daytime-intent: inference` joins the daytime rotation; an empty/absent value keeps the reservation out of the scheduler's `up` rotation. Every non-kind reservation is still torn down each evening, with or without a `daytime-intent`, since a direct `daytime-up` dispatch can hold a cluster on any of them. The launch default splits the two flavors across the two clouds:

| Reservation | Cloud | `daytime-intent` | Daytime deployment |
|-------------|-------|------------------|--------------------|
| `aws-h100-dev-1` | AWS | `training` | training stack (Kubeflow `TrainJob`s) |
| `gcp-h100` | GCP | `inference` | inference stack (Dynamo, OpenAI-compatible endpoint) |

Re-splitting (or adding a daytime reservation) is a registry edit — no workflow change. Only **one** reservation per cloud may carry a `daytime-intent` today: a single reservation cannot host both a held daytime cluster and the nightly batch at once, so *both* flavors on one cloud during the day is out of scope until more capacity lands. The `uatbroker` committed-registry test enforces the one-per-cloud invariant and the launch split.

### The scheduler (`uat-daytime.yaml`)

`uat-daytime.yaml` is a thin scheduler over the `daytime-up` / `daytime-down` mechanics — it owns no lifecycle logic. It enumerates a JSON `{reservation, intent}` matrix from the registry through `uat-broker` and, once per reservation, dispatches the shared `uat-run.yaml` with the reservation's intent and the edge's lifecycle, then watches the dispatched run to completion so a failed handoff/teardown surfaces on the scheduler run. The two edges enumerate different sets:

- `up` stands up the **rotation**: `uat-broker reservations --daytime`, the rows carrying a `daytime-intent`.
- `down` tears down **every non-kind reservation**: `uat-broker reservations --daytime-down`, each row with its `daytime-intent`, or `training` when it has none. `daytime-up` can be dispatched against any reservation, so a teardown limited to the rotation would leave such a cluster held. A reservation with no held cluster finds nothing to destroy, and its run is a no-op.

Because it goes through `uat-run.yaml`, each daytime run takes the **same per-reservation lease** as the nightly batch.

`daytime-up` is **manual only** — there is no morning cron. Only the evening teardown is scheduled, as an unconditional safety net. So there is **one** scheduled edge, plus a manual `workflow_dispatch` with an `action: up | down` input:

| Edge | Trigger | Action | Lifecycle dispatched |
|------|---------|--------|----------------------|
| Handoff (stand up) | **manual dispatch** (`action=up`) | `up` | `daytime-up` (provision + deploy; holds on success, tears down on failure/cancellation) |
| Evening teardown | cron `0 2 * * *` (UTC) **or** manual (`action=down`) | `down` | `daytime-down` (tear down + release) |

The evening teardown runs ~2h before the nightly batch opens (`0 4 * * *`), leaving margin for a ~10–15 min destroy, and fires **whether or not** a cluster was stood up — so a manually-held cluster is reclaimed without anyone remembering to ask. If the destroy fails, the [pre-batch guard](#pre-batch-guard) blocks the batch.

The reclaim reaches only the accounts the registry's rows point at. The AWS H100 rows moved from the CT account (`036338176747`) to the dev account (`615299774277`), so the evening teardown, the janitor's AWS legs and the pre-batch guard no longer cover CT. A daytime or nightly cluster left in the CT account (for example one held under the retired `aws-h100-ct-1`) is not reclaimed on a schedule and must be deleted by hand. On 2026-12-09 no `aicr-uat*` cluster existed there.

#### Requesting a daytime cluster

Stand up the **whole daytime rotation** (every reservation carrying a `daytime-intent`), or tear down **every non-kind reservation**, by dispatching the scheduler:

```bash
gh workflow run uat-daytime.yaml --repo NVIDIA/aicr --ref main -f action=up    # stand up + hold
gh workflow run uat-daytime.yaml --repo NVIDIA/aicr --ref main -f action=down  # tear down + release
```

To bring up a cluster on a **single shared reservation**, use [Actions → UAT Run](https://github.com/NVIDIA/aicr/actions/workflows/uat-run.yaml). Select **Run workflow** on `main`, set `reservation` and `intent` as shown below, and set `lifecycle` to `daytime-up`. Leave `aicr_version` blank and `slot` at its default (`0`). You need permission to dispatch the workflow and cloud IAM access to connect to the cluster.

For `azure-h100`, use the [standing cluster](#capacity-assertions-and-the-gcp-posture) under the **Human use** limits instead: fresh H100 provisioning is capacity-blocked. The nvkind lane supports only `nightly`.

```bash
# EKS H100 (Kubeflow training)
gh workflow run uat-run.yaml --repo NVIDIA/aicr --ref main \
  -f reservation=aws-h100-dev-1 -f intent=training -f lifecycle=daytime-up

# GKE H100 (Dynamo inference)
gh workflow run uat-run.yaml --repo NVIDIA/aicr --ref main \
  -f reservation=gcp-h100 -f intent=inference -f lifecycle=daytime-up
```

For a manual inference bring-up, set `intent=inference`: the workflow defaults to `training`, and only the scheduler reads `daytime-intent` from the registry. The provider workflows (`uat-aws.yaml`, `uat-gcp.yaml` and `uat-azure.yaml`) are called by `uat-run.yaml` and cannot be dispatched directly.

Once the run succeeds, follow [Reaching the daytime cluster](#reaching-the-daytime-cluster) to find it and get credentials. The GKE example deploys Dynamo, not Run:ai. If you're setting up a GKE cluster in your own project, see [GKE GPU Setup](../integrator/gke-gpu-setup.md).

When you're done, dispatch `uat-run.yaml` with the same reservation and slot and `lifecycle=daytime-down`. The `02:00` UTC sweep reclaims clusters already up at that point. If you start a `gcp-h100` hold after the sweep, tear it down before `04:00` UTC so it doesn't block the nightly cells on that reservation. A dispatch queues if another workflow already holds the same reservation's lease.

### If the evening teardown is missed

The teardown is not the only safety net. If a `daytime-down` is skipped or fails and the daytime cluster is still up when the nightly batch opens, DC2's [pre-batch guard](#pre-batch-guard) **blocks** the batch (fail-closed) rather than racing the held deployment. Recover by tearing the daytime cluster down — `gh workflow run uat-daytime.yaml -f action=down`, or a single `uat-run.yaml … -f lifecycle=daytime-down` for one reservation — then re-run the batch.

### The orphan janitor (backstop teardown)

`uat-janitor.yaml` (hourly, all three clouds) is the last-resort backstop for whatever the in-run teardown misses — a runner hard-killed mid-cancel, a daytime hold whose evening `daytime-down` never fired, or a Bringup false-failure that stranded a healthy cluster. It reconciles every `aicr-uat-<run_id>` / `aicr-uat-day-<reservation>-<run_id>` deployment against its owning GitHub run and reaps only the ones whose run is finished and past an age floor, via the same actuator `destroy` the in-run teardown uses. On GCP it nominates candidates from Terraform state as well as from live clusters and VPCs, because a deployment can outlive every resource that carries its name: node-pool service accounts and their project IAM bindings survive a manual cluster/VPC sweep, and the actuator derives those account names from a hash of the deployment id once it passes GCP's 30-char cap, so the account itself no longer identifies a run. On AWS there is one janitor leg per account and region the registry provisions into: an `aws-targets` job reads the `cloud: aws` rows through `uat-broker` and emits one leg per distinct `.deployment.tenancy` / `.deployment.location` of their cluster-configs (`uat-broker reservations --janitor-aws`), the same fields `uat-aws.yaml` takes the account and region from. Each leg destroys with its pair's cluster-config. The GB300 leg (us-east-2, state bucket in us-east-1) fills that config's placeholder instance type from the `AWS_GB300_INSTANCE_TYPE` secret before the destroy, as the lane does. Every AWS destroy is staged with no `adminRoles`, so the actuator's pre-destroy refresh looks up no admin role by name: `github-actions-role-aicr` may read only a few role paths with `iam:GetRole`, and Terraform still destroys the access entries recorded in state. On AWS, a destroy that fails is retried once after the janitor sweeps the deployment's leaked load-balancer resources and deletes any node group still attached to its cluster (`uat-aws-cleanup-nodegroups.sh`), because a node group Terraform never recorded fails every destroy at `DeleteCluster` ("Cluster has nodegroups attached"). The in-run teardown runs the same sweep between its attempts. On Azure, a destroy that fails is retried once after the janitor deletes the deployment's own AKS cluster (`<id>` in `<id>-rg`) if it still exists, because a cluster Terraform never recorded keeps the resource group and its subnet in use.

**Scheduled runs enforce**: they reap every candidate that passes the safety model. A completed nightly deployment becomes eligible for deletion 2 hours after its owning run's latest `updated_at`, which can move after the run completes; a daytime deployment after 24 hours. The next hourly pass attempts the destroy, one candidate at a time, and a destroy that fails leaves the deployment for a later pass. So an orphan whose run ended after about 01:00 UTC, or one followed within that window by another run on the same reservation, can still hold the reservation's GPUs when the next run provisions. Confirm the teardown completed before counting on the GPUs, and destroy a late orphan by hand. A `workflow_dispatch` only reports unless `enforce=true`. Every candidate is attempted, and any failed reap is logged as an error and fails the run. A discovery listing that fails is only a warning, so a green run does not prove every orphan is gone. The daytime liveness probe defers a daytime reap while any `uat-run.yaml` run is in flight, but a `daytime-down` that starts between that probe and the reap can still race it. Enforcement accepts that window, backstopped by the 24-hour daytime age floor; a shared cross-workflow lease (#2132) is the path to a hard guarantee. See `.github/scripts/uat-janitor.sh` for the full safety model.

**Debugging holds.** `uat-run.yaml` refuses `skip_delete=true` on a `nightly` run against an aws, gcp or azure reservation, before the reservation row is published, so no cloud work starts. Such a run would release its lease with its cluster still up: the next run on the reservation could add nodes beside it, and the janitor treats it as an orphan once its run is 2 hours old (#3670). On `azure-h100`, do not: `daytime-up` there holds the lease through a Bringup that fails on capacity. Debug on the [standing cluster](#capacity-assertions-and-the-gcp-posture) instead, which keeps a failed nightly's stack until the next `azure-h100` cell resets it; see **Human use** there for when that is safe. Elsewhere, hold a cluster with `daytime-up` instead (`gh workflow run uat-run.yaml -f reservation=<reservation> -f intent=<intent> -f lifecycle=daytime-up`, with the intent of the run you are debugging; `intent` defaults to `training`): the [pre-batch guard](#pre-batch-guard) refuses the next provisioning run on that reservation while the cluster is up, and `lifecycle=daytime-down` or the 02:00 UTC evening teardown removes it. On the kind lane `skip_delete` still skips teardown: the `uat-kind-<intent>` cluster stays on its runner until the next kind run of the same intent deletes it at setup.

### Reaching the daytime cluster

Access is **out-of-band by design**: nothing here routes a kubeconfig or endpoint URL through the CI path, the evidence bundle, or the dashboard. Access is gated by **cloud IAM** on the daytime cluster — so an authorized operator mints their own kubeconfig directly and no credential ever transits CI. Because the daytime cluster is now ephemerally named, first **discover** it by its `(slug, slot)`-scoped prefix (with the legacy `aicr-uat-day-<reservation>-` prefix as a fallback during the ADR-017 migration window, matching the dual-prefix scan the workflows carry), then bind to the discovered name:

The AWS commands below must run with credentials for the dev account (`615299774277`), where the AWS H100 rows now provision. Credentials for the former CT account (`036338176747`) list no matching cluster, which reads as "none held" even when a dev cluster is up. Check with `aws sts get-caller-identity --query Account --output text` first.

```bash
# Expect exactly one match — zero means no cluster is held (nothing to reach),
# and more than one means a leak the pre-batch guard should have caught.
one() { [ "$(printf '%s' "$1" | grep -c .)" -eq 1 ] || { echo "expected exactly one daytime cluster, got: ${1:-<none>}" >&2; return 1; }; }

# AWS — training cluster: new (slug, slot) prefix aicr-uat-day-dh1-0-, plus the
# legacy aicr-uat-day-aws-h100-dev-1- for the life of the ADR-017 migration shim
# (drop the legacy alternative once no old-named daytime clusters remain). The
# run-ID suffix is numeric, so aws-h100 nightly clusters do not match.
name=$(aws eks list-clusters --region us-east-1 --query "clusters[]" --output text \
  | tr '\t' '\n' | grep -E '^aicr-uat-day-(dh1-0|aws-h100-dev-1)-[0-9]+$')
one "$name" && aws eks update-kubeconfig --region us-east-1 --name "$name"

# GCP — inference cluster: new prefix aicr-uat-day-gh1-0-, plus legacy
# aicr-uat-day-gcp-h100- during the migration shim.
name=$(gcloud container clusters list --project eidosx --format='value(name)' \
  | grep -E '^aicr-uat-day-(gh1-0|gcp-h100)-')
one "$name" && gcloud container clusters get-credentials "$name" --region us-central1 --project eidosx
```

**Training (AWS).** Submit Kubeflow `TrainJob`s against the held cluster — the same CUJ the nightly `intent=training` run exercises (see `demos/cuj1-training.md`).

**Inference (GCP).** The `daytime-up` run deploys the Dynamo inference *platform* (dynamo-platform + KAI scheduler + DRA driver). Apply a `DynamoGraphDeployment` served workload — reuse an existing serve asset such as `demos/workloads/inference/vllm-agg.yaml`; DC8 does **not** invent a serving stack — then reach its OpenAI-compatible endpoint by port-forwarding the frontend:

```bash
kubectl port-forward -n dynamo-system svc/vllm-agg-frontend 8000:8000 &
curl http://localhost:8000/v1/models
curl http://localhost:8000/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"<model>","messages":[{"role":"user","content":"hello"}]}'
```

On the held daytime cluster this served workload is a one-command manual apply (above): `daytime-up` deploys the inference *platform* and holds, so a human drives the serve step by hand. The automated `phase_serve` (DC3) belongs to the **nightly** `intent=inference` CUJ, not `daytime-up`, which by design stops after install to hand the cluster off. That workflow step is live here on GCP (#1644); it stays commented out in `uat-aws.yaml` and `uat-azure.yaml`, so only those two clouds' inference cells validate the platform without executing the serve step.

## Pre-batch guard

A missed evening teardown must surface as a **blocked run, never as silent contention** with the still-running daytime deployment. Before it provisions, every `nightly` **and** `daytime-up` run asserts that no daytime cluster is still up on the target reservation — `daytime-up` guards too, because with ephemeral names a leaked prior cluster would otherwise let a second daytime cluster stack on a reservation that can host only one. The guard checks the target row's own prefix, not every row that shares the physical reservation: a held `aws-h100-dev-1` daytime cluster does not block an `aws-h100` nightly, because the two are meant to run side by side on the reservation's 4 usable instances. Detection is a **prefix scan** (`aicr-uat-day-<slug>-<slot>-*`, the same scheme on every platform, plus a transitional legacy `aicr-uat-day-<reservation>-*` leg during the ADR-017 rename): the held cluster's exact name is no longer reconstructable, so the guard lists clusters and matches the `(slug, slot)`-scoped prefix. The check runs *after* the run has acquired the reservation lease and authenticated to the cloud, and *before* Bringup — so it fails fast rather than racing. It fails **closed**: a `list-clusters` throttle or auth error blocks the run rather than being read as "no daytime cluster, clear to proceed." If it trips, the error names the held cluster(s) and the exact `lifecycle=daytime-down` reclaim command.

If the guard trips, tear the daytime cluster down with `lifecycle=daytime-down` (which releases the reservation), then re-run the batch.

## Capacity assertions and the GCP posture

**AWS — post-lease assertion.** `uat-aws.yaml` asserts the EC2 capacity reservation is provisioned large enough for the GPU pool's desired count. Because the reservation lease is now the contention gate, this is **not** a race-and-fail pre-flight: it checks the reservation's `TotalInstanceCount` (its fixed provisioned size), not the momentary `AvailableInstanceCount`. A genuinely undersized/exhausted reservation still fails; transient contention (another run's not-yet-released nodes) no longer does, because the lease already guaranteed we are the only run consuming the reservation.

**GCP — actuator-time failure (decided posture).** `uat-gcp.yaml` has **no** pre-flight capacity/quota assertion, and DC2 deliberately did **not** add one. GCP relies on the GKE actuator failing at provision time if the reservation is exhausted. With the reservation lease serializing contending runs, a provision-time failure means a genuinely undersized/exhausted reservation, not a race — so a symmetric gcloud reservation check would add a second cloud API surface without changing the outcome. This is a recorded decision, not an oversight; there is intentionally no capacity step in the GCP pipeline.

**Azure — quota-backed, GCP posture.** Azure capacity is **subscription quota** (westus `NDSH100v5`), not a reservation object — the registry row carries no `reservation-id` — and `uat-azure.yaml` follows the GCP posture: no pre-flight capacity assertion; the AKS actuator fails loudly at provision time if the quota is exhausted (with the lease serializing contenders, that failure means genuinely exhausted quota, not a race). For `azure-h100` the quota is not the limit: a provision failure means westus has no `ND96isr_H100_v5` capacity, which is why that lane uses the standing cluster below. Auth differs in mechanism, not model: `azure/login` exchanges the GitHub OIDC token against an Entra federated credential and writes the az CLI context to `~/.azure`, which is mounted into the AKS actuator container; because a federated az session cannot self-refresh, each long phase re-runs `azure/login` so no phase runs on an expired token.

**Azure H100 — standing cluster.** westus has no on-demand `ND96isr_H100_v5` capacity, so a per-run provision cannot get GPU nodes, and every torn-down cluster returns its nodes to a pool that may not give them back. Nightly `azure-h100` runs therefore target the standing cluster `aicr-h100-standing` (`STANDING_CLUSTER` in `uat-azure.yaml`) instead of `aicr-uat-<run_id>`:

- **Never provisioned or destroyed by CI.** Bringup and both teardown steps are skipped, Destroy refuses any id outside the `aicr-uat-<run_id>` / `aicr-uat-day-…` shapes, and the [orphan janitor](#the-orphan-janitor-backstop-teardown) does not match the name. A cluster that is not `Succeeded`/`Running` fails the run. While an AKS operation is in progress (`Updating` or `Upgrading`) the error says so; rerun once it finishes. If it ends `Failed`, or the cluster is in any other state, fix it by hand or rebuild it as below.
- **Only `main` is routed to it.** The redirect requires `github.ref == 'refs/heads/main'`, the rule the janitor applies to its delete authority, so an `azure-h100` nightly dispatched from any other ref provisions per run, and fails on capacity. This is a workflow convention, not an access boundary: the check lives in the workflow it restrains, and the Azure identity is also federated for `refs/heads/test/uat` with Contributor and the persisted cluster-admin assignment, so a `test/uat` branch that edits these steps can reset or delete the cluster. Review `test/uat` pushes that touch the standing-cluster steps accordingly.
- **API access.** The runner's egress IP is added to the API server's authorized IP ranges at attach and removed in an always()-run step. The removal refuses to leave the list empty, since an empty list leaves the API server unrestricted. A run that dies before the removal step (lost runner, killed job) leaves its `/32` behind; attach does not prune it, because it cannot tell a stale runner `/32` from an operator's range. The dead run's Attach step logs `authorized runner <cidr>`, which is the record of the `/32` it added. List the ranges with `az aks show -g aicr-h100-standing-rg -n aicr-h100-standing --query apiServerAccessProfile.authorizedIpRanges` and drop stale runner `/32`s with `az aks update -g aicr-h100-standing-rg -n aicr-h100-standing --api-server-authorized-ip-ranges <remaining ranges, comma-separated>`. The list must not be empty: an empty value removes the restriction and leaves the API server reachable from anywhere.
- **Data-plane access persists.** The run-scoped Azure Kubernetes Service RBAC Cluster Admin assignment on `aicr-h100-standing-rg` is not deleted at the end of a run, because the resource group is not; later runs find it present. Include it in access reviews.
- **Clean start.** `tests/uat/azure/reset-standing` removes every Helm release (in any state), CRD, webhook, namespace, and node taint that a fresh AKS cluster does not have, AICR's cluster-scoped RBAC (the `aicr-validator-<runID>` cluster-admin bindings a killed validate run leaves behind, and the snapshot agent's), every workload and Service in `default`, and every node label and annotation under the prefixes the stack writes (`feature.node.kubernetes.io`, `nfd.node.kubernetes.io`, and `nvidia.com` and its subdomains), and fails the run if anything survives. The NicClusterPolicy and GPU operator place themselves on NFD labels, so a stale label would otherwise hide an NFD regression. It refuses to run unless the current kubectl context is `STANDING_CLUSTER`. A GPU node the fault-injection phase left with `SysLogsXIDError=True` is rebooted through its scale-set instance, which clears the syslog fault, and the stale condition is removed from the Node. The cluster is dedicated to UAT: anything installed on it by hand is removed by the next run.
- **Human use.** No reservation lease covers a human session, and every nightly `azure-h100` cell, release cells included, resets the cluster first, so a session can overlap a running cell and lose its state to the next one. Use it by hand only while no `azure-h100` run is in progress or queued (`gh run list --workflow uat-run.yaml --status in_progress` and `--status queued`) and finish before the 04:00 UTC nightly batch. A failed cell's stack survives only until the next `azure-h100` cell, so debug it before then. Your address must be in the operator ranges of the API server allowlist.
- **Host state is not reset.** What node customization writes to the host, such as nodewright's hardened runtime configuration, stays until the node is reimaged. So `azure-h100` nightly does not prove fresh-node host configuration: a regression where hardening stops applying passes here on the previous run's state. AKS host configuration, such as `toolkit-hardening-aks.yaml` from the AKS overlay, has no fresh-node UAT coverage while `azure-h100` uses the standing cluster, because it is the only Azure lane. Kubernetes version upgrades are off (`upgradeChannel: none`). The node OS upgrade channel must be `None` (`az aks update -g aicr-h100-standing-rg -n aicr-h100-standing --node-os-upgrade-channel None`). Under `NodeImage`, AKS replaces node images on its own, and the `aksManagedNodeOSUpgradeSchedule` maintenance configuration does not prevent it, since AKS ignores a window before its start date and may upgrade outside one. A node-image upgrade surges an extra `ND96isr_H100_v5` node by default, the capacity westus lacks, so it can stall or leave the GPU pool `Failed`. Apply node-image updates by hand, between nightly batches.

Only `lifecycle=nightly` on `main` is redirected; `daytime-up` still provisions a fresh `aicr-uat-day-…` cluster and is expected to fail on capacity.

**Building or rebuilding the standing cluster.** The workflow and the reset assume three things: the resource group is `aicr-h100-standing-rg` (`${STANDING_CLUSTER}-rg`), the API server has a non-empty authorized IP range list, and the cluster was built from `tests/uat/azure/cluster-config.yaml` with nothing else installed. The reset's keep-lists are the inventory of exactly that build, so a rebuild with other add-ons has them deleted by the next run. To rebuild, run the AKS actuator by hand with `tests/uat/azure/cluster-config.yaml`, `deployment.id: aicr-h100-standing` and the resource group above. Then set `--api-server-authorized-ip-ranges` to the operator ranges and `--node-os-upgrade-channel None`, and run `reset-standing` once to confirm the cluster matches the baseline. If a new AKS version adds CRDs, webhooks or namespaces, add them to the keep-lists in the same change.

**Returning the lane to per-run provisioning.** Touch every site in one change:

- `uat-azure.yaml`: clear `STANDING_CLUSTER`, drop the `aicr-h100-standing` branch of `DEPLOYMENT_ID`, and remove the Attach, reset and allowlist-cleanup steps and the `steps.standing.outcome` disjuncts.
- `tests/uat/standing_cluster_workflow_test.go` and `tests/uat/standing_cluster_allowlist_test.go`: delete them; they fail without those steps.
- `tools/coverage/render.go`: drop the standing-cluster sentence, then run `make coverage-docs` and commit `docs/user/coverage-matrix.md`.
- This page, `uat-run.yaml`, `uat-nightly-batch.yaml`, `infra/uat/reservations.yaml`, `tools/coverage/wiring.go` and `infra/uat-azure-account/README.md`: drop the `azure-h100` exceptions.
- `tests/uat/azure/reset-standing` and its test: delete them.
- `aicr-h100-standing` itself: the janitor never reaps it, so decide its fate deliberately. Either delete it with `az group delete -n aicr-h100-standing-rg`, which returns its ND H100 v5 nodes to the quota the per-run lane needs and removes the persisted cluster-admin assignment, or keep it and record why, and remove the cluster-admin assignment by hand.

## How queuing works (the reservation lease)

The lease is a GitHub Actions concurrency group keyed by reservation name — `uat-<reservation>` (for example `uat-aws-h100`) — declared on `uat-run.yaml` with `cancel-in-progress: false`. Two runs that target the *same* reservation serialize: the second waits until the first (including its teardown) finishes. Two runs that target *different* reservations share no group and run in parallel, because they are independent hardware.

Two rows that share one physical reservation (`aws-h100` and `aws-h100-dev-1` both draw on `cr-0e16ad417f9a5bf69`) are separate leases, so a run on each can proceed at once. That is the supported maximum: every run takes 2 of the reservation's usable instances. A held cluster on either row consumes two of the reservation's usable instances after its lease is released, so a later run on the other row can find fewer than the 2 it needs. The capacity assertion in `uat-aws.yaml` reads live availability, so it fails that run, but it is a point-in-time check: a launch that starts afterward can still take the capacity. A third contender for one row's lease supersedes the older pending run (see below) rather than queueing, and a `nightly` or `daytime-up` dispatch to `aws-h100-dev-1` while its daytime cluster is held is refused by the [pre-batch guard](#pre-batch-guard).

**The one-in-progress-plus-one-pending limit.** GitHub concurrency holds at most one in-progress run plus one pending run per group. If a *third* run is queued for a reservation that already has one in-progress and one pending, GitHub cancels the older pending run and the newest takes its place. This is acceptable: each reservation is contended by at most the nightly batch and the evening teardown, which takes every non-kind reservation's lease two hours before the batch, plus an occasional ad-hoc dispatch. A run cancelled this way is *superseded*, not failed. So that a dropped request is never silent, the `uat-superseded-notice.yaml` observer watches for it: triggered on `workflow_run: completed` for `UAT Run`, it classifies a cancelled run that never started a job as a supersede (versus a genuine mid-run cancel) and emits a job-summary entry plus a `::warning`. (The nightly controller reconciles the same signal synchronously for the cells it dispatches; a DC6 regression guard, #1279, will exercise the observer.) If deeper queuing is ever needed (many requesters per reservation), the escalation path is the *Deferred* standing broker service — a pull-based queue rather than GitHub concurrency — recorded in the epic (#1264).

## Verifying lane evidence

The `uat-aws`, `uat-gcp`, `uat-azure` and `uat-kind` pipelines set
`EVIDENCE_SIGNER_WORKFLOW` to their own workflow name, and `phase_verify`
(`tests/uat/lib/phases.sh`) accepts only that signer. It checks
`aicr evidence verify --help` for `--policy`:

- When present, it writes a one-rule first-party
  [EvidenceTrustPolicy](../user/artifact-verification.md#evidence-trust-policy)
  (`branches: ["*"]`, `transparencyLog: required`, `legacyEvidence: reject`) and
  passes it with `--policy`.
- When absent, which is a release cell on a binary before v1.6.0, it passes
  `--expected-issuer` and `--expected-identity-regexp` with the same issuer and
  identity. These flags cannot pin the source repository the first-party rule
  also requires. They are acceptable here because a release cell only verifies
  the bundle its own run produced. Delete this fallback once no scheduled
  release cell runs below v1.6.0.

An invalid workflow name is an error, as is setting `EVIDENCE_SIGNER_WORKFLOW`
together with `EXPECTED_ISSUER` or `EXPECTED_IDENTITY_REGEXP`.
`uat-kind-sim` keeps its `EXPECTED_*` pins: its evidence is deliberately not
first-party.

## The version matrix

The nightly batch runs a **cross-version regression** per reservation: `main` (built from source at tip) plus the previous **N** stable releases, so an older stable `aicr` is re-checked against today's cluster. `uat-broker schedule` orders the cells `main`-first, then releases in descending semver order; the controller runs them **sequentially** on the reservation (each cell dispatched through `uat-run.yaml`, so they share the lease) and **time-boxes** the batch — once the deadline passes it stops dispatching, so the in-flight cell finishes and the remaining (oldest) releases are dropped. `main` always lands first; the freshest releases run only if time remains after it, including after a retry of a failed `main` cell.

**One retry for a failed `main` cell.** A `main` cell that fails is retried once, right after main's other intents and before any release cell, so a single transient failure such as a registry blip or a validator timeout does not turn the night red on one sample (#4552):

- **Scope:** only `main` cells. Release cells keep single-shot behavior, and a superseded cell is not retried.
- **Time box:** the retry needs the same dispatch cutoff as any cell, so it always has a full cell budget. With no room left, the failure stands and the leg fails.
- **Ordering:** the retry runs before the release cells because a leg's dispatch window is about 190 minutes, and the H100 cloud legs fill it with release cells; queued behind them, a retry would never fit. When time is short, the oldest release cells drop instead, as before.
- **Title:** the retry's dispatch key is the original one with `retry-` before the cell index (`<run-id>-<attempt>-<reservation>-retry-<cell>`), so it still reads as that lane's nightly cell.
- **Only confirmed failures:** a cell is retried only when GitHub reports `failure`, `timed_out` or `startup_failure`, or `cancelled` after a job started. An unreadable conclusion fails the leg without a retry.
- **Reporting:** a retry that passes keeps the leg green but emits a `UAT passed on retry` warning and a step-summary entry naming both runs and the first run's failing step, and the [status dashboard](#nightly-status-dashboard) marks the lane "passed on retry". Both runs build the moving `main` branch, so when their commits differ the warning says the first failure is not shown to be a flake. A retry that fails too fails the leg, with both runs linked.

Release cells run against `main`'s fixtures and harness, so a release that predates a breaking `tests/uat/**` change is skipped by the [harness-compat floor](#release-cells-and-the-harness-compat-floor).

**Release cells install released artifacts, not source.** A `main` cell builds the `aicr` binary + validator/agent images from the checked-out tree. A release cell (`aicr_version=vX.Y.Z`) instead downloads the released `aicr` binary at that tag; the released binary self-resolves its own version's validator images (`…/aicr-validators/<phase>:vX.Y.Z`) and snapshot agent (`ghcr.io/nvidia/aicr:vX.Y.Z`), so no images are built for release cells. Each run's summary records its `aicr_version` (`main` or the tag).

**Release cells verify what they install.** The `install-aicr-release` composite action does two checks before a downloaded binary is used, and **fails closed** on either: (1) *integrity* — the archive matches its `aicr_checksums.txt` entry; and (2) *provenance* — `cosign verify-blob-attestation` validates the SLSA Build Provenance v1 attestation goreleaser ships inside the archive (`aicr-attestation.sigstore.json`). The verifier does not trust *every* AICR release attestation: it derives the certificate-identity regexp from the requested `aicr_version`, so **only the attestation for that exact release tag** is accepted (`on-tag.yaml@refs/tags/<that-version>`, issuer `token.actions.githubusercontent.com`) — an attestation for a different tag is rejected. The attestation's subject is the binary's own digest, so this also binds authenticity to the exact bytes that run — not to the same-release checksums manifest. A release whose binary is unattested, or whose attestation does not verify, aborts the cell rather than running an unverified `aicr`.

**Tunables** — workflow inputs on `uat-nightly-batch.yaml` (these are the scheduled-run defaults):

- `previous_n` — stable releases below `main` to run per reservation (default `1`; `0` = `main` only).
- `deadline_offset_hours` — hours after batch start to stop dispatching new cells (default `5`). This is a **secondary** cap: the controller also enforces a **budget-aware** cutoff derived from the drive job's own `timeout-minutes`, stopping dispatch once fewer than `max_cell_minutes` remain so the last cell always finishes before GitHub kills the job. The effective cutoff is the earlier of the two, so `deadline_offset_hours` no longer needs hand-tuning against the job timeout to keep the graceful drop-oldest reachable.
- `max_cell_minutes` — wall-clock a single dispatched cell may need to complete (default `150`). Sets the drive job's dispatch reserve: a new cell is dispatched only if at least this many minutes remain before the job's `timeout-minutes` (a small setup slack is also held back), so an overrun sheds the oldest remaining cell gracefully instead of hard-failing the leg mid-cell. Keep it at or above the realistic worst-case cell duration.

To test a single released version by hand: `gh workflow run uat-run.yaml --repo NVIDIA/aicr --ref main -f reservation=aws-h100 -f aicr_version=v1.2.3`. (`--ref main` dispatches the nightly-path revision of the workflow, not your feature branch's.)

## Release cells and the harness-compat floor

**The contract.** A release cell runs a **released** `aicr` binary against **`main`'s** `tests/uat/**` fixtures and harness, driven by `main`'s `.github/**` workflows. Fixture and harness move together, and neither is pinned to the release tag. The alternatives were rejected: checking out `tests/uat/**` at the tag would run against old workflows and composites it was never paired with; pinning only fixtures would split the fixture from the harness that reads it; and dropping release cells would lose the cross-version signal. The cost of this contract is that a `tests/uat/**` change can require a newer binary or a component that an older release's recipe does not install. When that happens, the release is skipped by a **floor**, so its cell is not reported red on a break it cannot satisfy.

**When you must add a floor.** Add or raise a floor for any `tests/uat/**` change that a released binary or its recipe cannot satisfy: a new recipe-config field in a lane fixture (a released binary's strict decode rejects it, as in #2705), a new training runtime, a phase that calls a new CLI flag, or a check requiring a component that older recipes do not install. Put the floor in `tests/uat/compat.yaml` **in the same commit** as the change, set to the **first stable release that satisfies the requirement**. For a binary change, that is the first release containing it. For a recipe-content requirement, use the first release whose recipe installs the required component, even if that release predates the harness change. If that release has not shipped, use the next release (`vX.Y.Z+1`, `vX.Y+1.0`, or `vX+1.0.0`). An unreleased floor is self-resolving: until that release ships, the lane and intent run on `main` only, and the release enrolls automatically once it exists. Most `tests/uat/**` edits are compatible and need no floor. No PR check nudges you when the harness changes, so the author and reviewer own this decision.

**Schema.** Floors are keyed by **lane**, the reservation's `cloud`, because the fixture and harness boundary is the per-cloud `tests/uat/<lane>/` directory, which every reservation on that cloud shares:

```yaml
floors:
  - lane: gcp                 # == reservation `cloud` == tests/uat/<lane>/
    intents: [training]       # non-empty subset of {training, inference}
    min-release: v0.22.0      # stable semver tag, `v` prefix required
    reason: >-                # required; names the mechanism, printed in the notice
      #2705: spec.recipe.configuration.gke.tcpxoInterfaces (unknown field pre-v0.22.0)
```

The file is decoded strictly, so an unknown key fails. `lane` must be a `cloud` in `infra/uat/reservations.yaml` and have a `tests/uat/<lane>/` directory. `intents` must be non-empty, valid, and free of duplicates, and each (lane, intent) pair may appear in **at most one** row, so raising a floor means editing that row. `min-release` must be a stable semver tag with no pre-release segment and a `v` prefix, and `reason` must be non-empty. A shared `tests/uat/lib/**` break is expressed by listing each affected lane; there is no wildcard. The registry field `nightly-intent-min-versions` that used to carry these floors has been removed, and a registry that still sets it fails to parse.

**What you'll see.** `main` is never gated, because it is built from source and always runs every listed intent. A release cell below a floor is gated differently depending on how it was started:

- **Nightly batch.** `uat-broker schedule --compat tests/uat/compat.yaml` drops the gated (version × intent) pairs and reports each one in its JSON. The controller prints one notice per skipped pair, even when every intent of a version is skipped, and appends a *Release cells skipped by harness-compat floor* table to the step summary:

  ```text
  ::notice title=UAT release cell skipped (compat floor)::gcp-h100 training @ v0.21.1 skipped: tests/uat/compat.yaml requires >= v0.22.0 for lane gcp (#2705: ...). main still runs this intent.
  ```

  The schedule is computed once from the batch's own checkout, but each cell's `uat-run.yaml` dispatch runs at `main`'s tip. If a floor raise merges while a batch is running, `uat-run.yaml` refuses an already-scheduled cell below the new floor and the leg goes red instead of skipping it. That cell would have run red against the new fixtures anyway; the refusal is just faster and names the floor ([#3059](https://github.com/NVIDIA/aicr/issues/3059) tracks keeping both on one revision).

- **`uat-run.yaml` dispatch.** A below-floor `aicr_version` is **refused** with an `::error` naming the floor, because the run is guaranteed red and would hold the reservation for hours. To reproduce the incompatibility deliberately, set `allow_below_compat_floor=true`. The refusal then becomes a `::warning` and the run proceeds. Release candidates need the same override: a floor names the next release while it is unreleased, and `v0.24.0-rc.1` sorts below a `v0.24.0` floor, so hand-validating an RC of the floor release requires `allow_below_compat_floor=true`:

  ```shell
  gh workflow run uat-run.yaml --repo NVIDIA/aicr --ref main \
    -f reservation=gcp-h100 -f aicr_version=v0.21.1 -f allow_below_compat_floor=true
  ```

The per-cloud pipelines (`uat-{aws,gcp,azure,kind}.yaml`) are `workflow_call`-only, so every run reaches them through `uat-run.yaml` and its gate; they carry no gate of their own.

**Floor correctness.** A floor that is too **high** silently skips a good release, which is the dangerous direction, so it is checked. `uat-broker compat check` receives git facts computed by the workflow: `git blame` finds the commit that last edited each row's `min-release` line, and `git tag --contains` lists the tags that carry that commit. A floor is rejected when a stable tag below it already contains the commit (the error names the lowest such tag as the correct floor), or when no tag contains the commit and the floor is neither an existing tag nor the next patch, minor, or major release after the latest tag. This proves only a binary floor, which lands in the same commit as the change it guards. A recipe-content floor lands after its component first shipped, so the check bounds it only by the first tag containing the floor's own commit and passes a floor set above the first release whose recipe installs the component. Name that release in the row's `reason`, and the reviewer verifies it against the recipe. Because the check blames the line, any edit to a `min-release` line, even reformatting, moves blame to the newer commit and loses the proof for that row; do not touch a `min-release` line you are not changing. The check runs in two places:

- **At PR time,** by the `UAT Compat Floor Check` workflow (`compat-floor-check.yaml`) on any PR touching `tests/uat/compat.yaml`, `infra/uat/reservations.yaml`, or the broker. It fails the PR's check before merge; it is not part of the required merge gate.
- **In the nightly batch.** A rejected row, or an inconclusive check (for example, no stable tags visible), is **not honored**. The cell runs and shows its real color, the planner prints an `::error title=UAT compat floor rejected` naming the expected floor, and the leg ends red.

A floor that is too **low** is left alone: it shows up as a red release cell, which is the safe direction, and the fix is to raise the floor. A row whose floor is at or below the oldest scheduled release skips nothing, and the planner reports it with an `::notice title=UAT compat floor inert`. Delete an inert row once no `previous_n` window can reach below its floor.

## Nightly status dashboard

Every nightly cell reports pass or fail in the Actions tab. What nothing reported was a lane that stopped dispatching at all: #4137 is the shape — `azure-h100` produced no CI signal from 2026-11-22 and the silence had to be noticed by a person rather than surfaced by anything.

The `UAT Status Dashboard` workflow (`uat-dashboard.yaml`) closes that. It renders one row per nightly lane on `main`, publishes the page to a branch, and posts a digest to Slack.

**The registry is the spine, not the run list.** `tools/uat-dashboard` starts from every lane `infra/uat/reservations.yaml` enrolls — one row per reservation x nightly intent — and marks the ones with no run in the window `no-run`. A lane cannot fall off the page by failing to run, which is the whole point.

Statuses are deliberately few:

| Status | Meaning |
|---|---|
| `pass` / `fail` | The lane's most recent result on `main`, which must come from the most recent nightly batch that was due. The window column keeps the whole lookback's pass count, so a flapping lane is distinguishable from a steadily green one. |
| `no-run` | Enrolled, but nothing established a result for the most recent batch — either nothing completed in the window at all, or the newest result predates that batch. The status worth acting on first. |
| `in-progress` | Runs exist, none has completed. |
| `opted-out` | An explicit empty `nightly-intents`. The registry records *that* a reservation is out of the batch, never why — the reasons differ (bring-up, capacity, a daytime slot), so the page stays neutral and a real reason belongs in `lane-notes.yaml`. Not a failure, and not hidden — an opt-out that outlives its bring-up is itself worth seeing. It borrows no other run's outcome: the nightly teardown sweep would otherwise let a lane in bring-up advertise a success it never earned. |

**Only a qualifying run establishes health.** Absent or pending evidence never implies success, so each rule below drops a run rather than letting it stand in for one. Five rules do the work, and none is optional:

- **It must be a nightly-batch cell.** The `uat-run.yaml` run-name does *not* carry the lifecycle, so a daytime provision-and-hold or an evening teardown is titled identically to a nightly CUJ run. A teardown succeeds for every non-kind reservation every working day without running prep or validate — so if one counted, a lane whose nightly dispatch had stopped would read green indefinitely, a false all-clear refreshed daily. The nightly batch's dispatch key ends in a numeric cell index (`<run-id>-<attempt>-<reservation>-<cell>`) while the daytime scheduler's ends in `up` or `down`; that suffix is the only available discriminator.
- **It must have been dispatched from `main`.** The `@ main` token in the title is the `aicr_version` input, not the source ref — a run off `test/uat` or `pull-request/NNNN` is titled `@ main` too. Without this filter a branch experiment overwrites an enrolled lane's real status.
- **It must have been started by `workflow_dispatch`.** `headBranch` alone is not provenance: a `pull_request` run from a fork whose own default branch is called `main` reports `headBranch: main`. Without the event check, an approved fork PR that produces a nightly-shaped run-name could set a lane's status and put its step names onto the page and the pinned issue.
- **It must have produced a result.** `success`, `failure`, `timed_out` and `startup_failure` always do. `cancelled` is the one that depends on the run's jobs: a cancel that landed before any job started is a supersede and says nothing (the batch and the reservation lease both drop queued contenders routinely), but a job that exceeds its `timeout-minutes` *also* concludes `cancelled`, and the batch scores that cell as failed. The dashboard draws the line where `uat-superseded-notice.yaml` draws it — any job with a `startedAt` makes the cancel a failure. A lane whose runs all ended as supersedes is `no-run`, not `in-progress`.

  That line can only be drawn when the jobs were **collected**. Detail collection is best-effort and warns rather than failing when the API refuses a run, so an absent detail file means "nobody looked", not "no job started". A canceled run with no collected detail is *indeterminate*: it blocks the lane rather than letting an older success stand. This matters most when both runs are from the same night, where the freshness rule below cannot help — the older success is current too.
- **It must be recent enough to describe tonight.** A result from before the most recent batch that was due (04:00 UTC) does not make a lane green. Without this rule the newest run *anywhere in the window* set the status, so a lane whose dispatch silently stopped kept yesterday's success under today's date — and the digest said "all N lanes green" on exactly the night the 11:00 backstop exists to report.

  The same cutoff governs **active** runs. A run in flight for the current night reports `in-progress` and outranks a stale result, so a lane that is running right now is never reported as having stopped dispatching. A run that started before the last batch was due and has still not finished is a stuck run, not a working lane, and reports `no-run`.

The page reports every exclusion count under **Runs not counted**, so a filter is visible rather than silent. On a representative three-day window, 34 of 74 matching runs were non-nightly and 3 were off-branch — roughly half the population, which is why none of these filters is optional.

**Failure detail** comes from the failing run's jobs. A readiness-gate failure carries the validators the gate annotated, which names the component that did not converge; anything else carries the failing step. Each failure is tagged `product`, `infra`, or `ambiguous` from the step name. Treat the tag as a hint, not a verdict — it fails toward `ambiguous` on purpose, because a wrong `infra` hides a regression and a wrong `product` sends someone chasing a runner flake. The `aicr-uat-report` skill pulls the debug bundle when a failure needs more than a step name.

### Where the page lives

Three surfaces, each answering a different question:

| Surface | Answers |
|---|---|
| [Pinned issue #4161](https://github.com/NVIDIA/aicr/issues/4161) | "How are the lanes right now?" — one click from the Issues tab |
| [`ci/uat-status` branch](https://github.com/NVIDIA/aicr/tree/ci/uat-status) | "When did this lane start failing?" — day-over-day history, plus `uat-status.json` for tooling |
| Slack digest | Push: it reaches people who are not looking |

The pinned issue's body is overwritten on every run, so a comment is the way to say something on it; anything written into the body is lost. It must stay **open** — closing it unpins it and the workflow fails loudly rather than leaving a pinned dashboard frozen on a stale day. An unchanged body is not rewritten, because every edit notifies subscribers and a daily ping that says nothing new is how people learn to mute a dashboard.

The page is **not** published to `main`. Two repository rules decide that, and both are worth knowing before changing this:

- The `main` ruleset requires a pull request with one approving review and has **no bypass actors**, so nothing can commit there unattended. A daily status refresh on `main` would mean a daily PR for someone to approve, which is worse than no dashboard.
- The repo-wide `all` ruleset requires **signed commits on every branch**, with no bypass actors. So the workflow commits through the Contents API, whose commits GitHub signs with its own key, rather than `git push` from the runner, which would be unsigned and rejected. The branch name carries a `ci/` prefix because that same ruleset enforces a branch-naming regex.

`uat-status.json` is published beside the page on the branch, carrying the same data under a stable schema for tooling that should not scrape a table.

### Annotating a lane

`infra/uat/lane-notes.yaml` is the only hand-written input. Everything else on the page is derived and the file is overwritten wholesale on every run, so edits go there, never to the page.

```yaml
notes:
  - lane: azure-h100/inference      # "<reservation>/<intent>"; bare name for an opted-out lane
    note: "known AKS device-plugin CDI void, #4096"   # QUOTE any note containing '#'

```

Quote any note containing `#`. In YAML a `#` after whitespace starts a comment, so an unquoted `note: tracked in #4096` parses as `tracked in` and drops the issue reference, with nothing downstream able to detect the loss.

A note whose lane does not exist in the reservation registry is a **hard error**. That is what keeps the file from rotting: renaming or retiring a reservation without updating its note fails the dashboard build, where a lenient match would leave a note quietly annotating nothing. Notes are one line with no `|`, since they render inside a table cell — link the issue rather than retelling it, and delete the note once the cause is fixed.

### Cadence and triggers

The workflow runs when **UAT Nightly Batch** completes, which is when the night's cells are genuinely done — preferred over a clock offset that would have to guess at the batch's time-box. An 11:00 UTC cron backs it up for the night the batch never starts, the case that emits no completion event at all and is the most worth reporting. `workflow_dispatch` takes `days`, and publishes or posts to Slack only when asked, so a change can be validated silently.

The digest posts on green days too. One that appears only on failure trains the channel to read silence as "all clear", which is indistinguishable from the dashboard itself having broken — the same blindness this replaces.

**On an all-green night the digest is one line**: the date, the lane count, and a link to the page. A table every quiet night, over weekends and holidays, only stacks up as noise.

**On any other night it adds the lane table.** That is a night with a lane failing, not reporting, or still running, the night someone acts on. The table carries the page's first three columns — lane, service / GPU, status — for every lane up to a cap of 24 rows, in the page's own order, as a fenced fixed-width table. Each cell is bounded at 48 runes, because column width is the widest cell and one long `accelerator` label would otherwise pad every row to its width and push the post past Slack's message limit. Past the row cap the digest elides healthy and opted-out rows first and names what it cut (`…and 3 more (2 pass, 1 opted-out)`), because the page groups healthy lanes ahead of broken ones and a tail cut would drop exactly the rows the digest exists to carry. Slack has no table markup, so a code fence is the only element it renders monospaced, and the status glyph sits last on each line because an emoji is not one cell wide. The window, the run link, the failure detail and the lane note stay on the page: reproducing them turned the post into a screenful, and a daily post that long is one people mute.

## Adding a reservation

Reservations are data, not code. To onboard a new reserved pool, add a row to `infra/uat/reservations.yaml`:

```yaml
- name: aws-b200          # the lease key; becomes concurrency group uat-aws-b200
  slug: ab2               # 2-4 char (^[a-z][a-z0-9]{1,3}$), UNIQUE across rows — the daytime cluster name's discovery key (ADR-017)
  cloud: aws              # aws | gcp | azure — selects which pipeline (EKS / GKE / AKS) provisions
  reservation-id: cr-...  # the cloud capacity-reservation id (GCP uses the full path); OMIT for quota-backed capacity (azure)
  accelerator: b200
  gpu-count: 8
  cluster-config-path: tests/uat/aws/cluster-config-b200.yaml
  test-config-dir: tests/uat/aws/tests
```

The row's `reservation-id` must equal every reservation its `cluster-config-path` targets, meaning each worker's `capacity.reservation.target` on AWS and each `nodeConfig.capacityReservations` entry on GCP. A row without a `reservation-id` must point at a cluster-config that targets none. The lease is keyed on the row's `name`, and provisioning and the AWS capacity check read the reservation from the cluster-config, so nothing at run time reads `reservation-id`. Swapping a reservation means editing both files. `TestCommittedClusterConfigsMatchRegistry` in `pkg/uatbroker` fails the PR when they disagree.

No broker, workflow, or Go change is needed — the nightly batch enumerates rows from the registry, and `uat-run.yaml` resolves them. Teardown coverage follows the row too: the evening `daytime-down` covers every non-kind row, and the [orphan janitor](#the-orphan-janitor-backstop-teardown) adds an AWS leg for any new `.deployment.tenancy` / `.deployment.location` pair. Two AWS constraints come with that:

- A new AWS tenancy needs `infra/uat-aws-account/` applied in that account (GitHub OIDC provider and `github-actions-role-aicr`), or its janitor leg fails at authentication.
- Cluster-configs that share a tenancy and region must also share `.deployment.state` and `.deployment.stateLocation` (an omitted `stateLocation` is the config's `location`). One janitor leg destroys every orphan in that account and region with one config, so `uat-broker reservations --janitor-aws` rejects configs whose state backend settings differ.

The unit of sequencing is the *reservation*, so a new GPU type in an existing cloud simply runs in parallel with the others on its own lease. (Provisioning is per *cloud*: the same `uat-aws.yaml` pipeline provisions any AWS accelerator from the row's `cluster-config-path`; you do not add a per-accelerator workflow.)

Onboarding a new *cloud* (rather than a new pool in an existing cloud) is a code change on top of the row: a `run-<cloud>` job in `uat-run.yaml`, a `uat-<cloud>.yaml` pipeline, and account federation under `infra/uat-<cloud>-account/`. During bring-up, set `nightly-intents: []` (explicit empty list — absent defaults to `[training]`) so the reservation is manually dispatchable via `uat-run.yaml` but skipped by the nightly batch; flip it once the pipeline has green runs.

Capacity offered by an outside provider follows [Contributing Validation Capacity](../integrator/validation-capacity.md). Its row starts out of the nightly batch (`nightly-intents: []`) during integration, acceptance runs are dispatched through `uat-run.yaml` with it, and the agreed cadence is enabled only after the guide's acceptance checks pass. Like every non-kind row, it still gets the 02:00 UTC evening `daytime-down`, which assumes into the account and takes the `uat-<row>` lease even when no daytime cluster is held. An AWS row's account also gets an hourly [orphan janitor](#the-orphan-janitor-backstop-teardown) leg, so the provider's trust must admit `uat-janitor.yaml` too.

The values in this file are identifiers, **not secrets** — a reservation-id grants no access on its own; access to the reserved capacity is governed by cloud IAM/ACLs bound to the CI federation identity (see `infra/uat-aws-account/`, `infra/uat-gcp-account/`, and `infra/uat-azure-account/`). They are safe to commit.

## Roadmap

What ships now is the lease, the data-driven dispatch surface, the time-boxed nightly version matrix (`main` + previous-N stable releases, release cells installing released artifacts), superseded-run surfacing (the controller flags a dropped cell inline; the `uat-superseded-notice.yaml` observer catches ad-hoc dropped runs), per-intent selection, the DC3 [served-inference CUJ](#selecting-the-intent) runner (`phase_serve` — deploys a `DynamoGraphDeployment` and asserts a served completion; each enrolled reservation runs its `nightly-intents` nightly (`aws-l4`: inference only), serialized as extra version-matrix cells under the one cron, with the serve step live on GCP (#1644) and commented out on AWS and Azure), the daytime provision-and-hold / teardown / pre-batch-guard mechanics, and the DC8 [daytime human-access scheduler](#daytime-human-access-deployment) (`uat-daytime.yaml`) — one held deployment per cloud each working day, torn down before the batch, with out-of-band access. Still to come:

- **Both flavors per cloud during the day.** Blocked on capacity — one reservation cannot hold both a daytime cluster and the nightly batch at once. Pulls once more infra lands.
