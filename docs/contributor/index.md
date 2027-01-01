# AICR Contributor Guide

You've landed in the contributor entry point. Its job is to give you,
in five minutes, a clear answer to four questions:

1. What is AICR, and what shape does it have?
2. Is the change I want to make in or out of scope?
3. Which file or package do I touch?
4. Where do I go next?

For dev-environment setup, run `make tools-setup` and read
[DEVELOPMENT.md](https://github.com/NVIDIA/aicr/blob/main/DEVELOPMENT.md).
For an optional preconfigured cloud or local container environment, follow
[GitHub Codespaces and Dev Containers](https://github.com/NVIDIA/aicr/blob/main/DEVELOPMENT.md#github-codespaces-and-dev-containers).
For contribution mechanics (DCO, CI, signing), see
[CONTRIBUTING.md](https://github.com/NVIDIA/aicr/blob/main/CONTRIBUTING.md); for
the path from proposing an integration to publishing signed evidence, see
[Contributing an Integration](https://github.com/NVIDIA/aicr/blob/main/CONTRIBUTING.md#contributing-an-integration).
For the coding rules every PR is graded against, see
[CLAUDE.md](https://github.com/NVIDIA/aicr/blob/main/.claude/CLAUDE.md).

## What AICR Is

AICR is a **design-time tool**. Given a description of a target
environment — cluster, accelerator, intent, OS, platform — it
generates validated GPU-cluster configuration artifacts that an
established deployment tool (Helm, Argo CD, Flux, Helmfile, Terraform) consumes.

| Artifact | Role | Produced by |
|----------|------|-------------|
| **Snapshot** | Normalized state of an existing cluster (input) | `aicr snapshot` or the in-cluster Job |
| **Recipe** | Declarative spec resolved from registry, criteria, overlays, and mixins | `aicr recipe` |
| **Validation report** | Recipe constraints evaluated against a snapshot or live cluster | `aicr validate` |
| **Bundle** | Per-component deployment artifact in a tool-specific format | `aicr bundle` |
| **Evidence** | Signed conformance attestation for a validated recipe | `aicr evidence` |

Each stage produces a serializable artifact (file, stdout, or
ConfigMap) and is independently invocable. Reproducibility — same
inputs, same outputs — is non-negotiable.

```text
┌──────────┐    ┌────────┐    ┌──────────┐    ┌────────┐
│ Snapshot │───▶│ Recipe │───▶│ Validate │───▶│ Bundle │
└──────────┘    └────────┘    └──────────┘    └────────┘
   capture       generate       check          emit
   cluster       optimized      constraints    deployment
   state         config         vs. actual     artifacts
```

Stages can be invoked individually or chained. Inputs and outputs
flow through files, stdout, or Kubernetes ConfigMaps
(`cm://namespace/name`), which lets the snapshot agent hand off to a
CLI or API server running outside the cluster.

## What AICR Is Not

AICR is not a deployment engine. The boundary matters: half of all
"can AICR do X?" questions resolve against this list.

| AICR does | AICR does **not** |
|-----------|------------------|
| Generate `values.yaml`, `Application`, `HelmRelease`, etc. | Run `kubectl apply` or `helm install` |
| Validate constraints against a snapshot | Wait for resources to become ready |
| Sign and verify evidence bundles | Implement uninstall, rollback, or upgrade |
| Capture cluster state via a one-shot Job | Reconcile drift or run as a controller |
| Emit per-component artifacts in known formats | Orchestrate cross-component dependencies at runtime |

The deployment tool that consumes AICR's output (Helm, Argo CD, Flux,
Helmfile, Terraform) owns release reconciliation and lifecycle.

This boundary holds for the CLI, API server, SDK and bundler.

**On terminology.** Code under `pkg/bundler/deployer` includes things
we call *deployers*. They are **output adapters** that serialize a
bundle in a tool-specific format. They do not perform deployment.

The only in-cluster component is the **snapshot agent** — a one-shot
Kubernetes Job that captures state into a ConfigMap and exits. It is an input collector, not a runtime component, and
is not part of the deployed system.

## Is My Change In Scope?

The single most useful question to answer before writing code. If you
land in the right-hand column, file an issue or ADR first — the
review will not get past `make qualify` regardless of code quality.

| In scope (artifact generation) | Out of scope (deployment-time) |
|--------------------------------|--------------------------------|
| New recipe overlay or mixin | Apply / wait / uninstall logic embedded in AICR |
| New registry entry for an upstream chart | Drift detection or reconciliation loops |
| New snapshot collector dimension | In-cluster controllers or operators owned by AICR |
| New constraint operator | Custom deployment mechanisms (e.g., a "direct" deployer that calls `kubectl apply`) |
| New bundle output for a community-standard tool | Custom or proprietary delivery pipelines |
| Supply-chain provenance (SBOM, attestation, signing) | Anything that keeps AICR running past artifact generation |

A rule of thumb: if a feature requires AICR to keep running after
artifact generation, or to drive `kubectl` and direct API calls to
deploy what it produces, it belongs in a deployment tool — not AICR.

## Where Does My Change Go?

The contributor decision matrix. Find the row that matches your
intent; the linked page has the walkthrough.

| I want to... | Touch | Guide |
|--------------|-------|-------|
| Make an existing Helm or Kustomize chart available to recipes | `recipes/registry.yaml` entry | [component.md](component.md) |
| Bump a pinned chart version, and record whether the upgrade is safe | `recipes/components/<name>/upgrades.yaml` | [upgrade-records.md](upgrade-records.md) |
| Lower a controller's memory for smaller clusters, or refine a tier from new readings | `recipes/components/<name>/sizing.yaml` | [component-sizing.md](component-sizing.md) |
| Pin a chart version | `helm.defaultVersion` (or `kustomize.defaultTag`) in `recipes/registry.yaml`; an overlay pin only as a declared Helm `version` divergence in `versionPinExemptions` (Kustomize `tag` exemptions are rejected today) | [recipe.md](recipe.md#version-pinning-is-single-source) |
| Set values or define scheduling for a specific cluster shape | Recipe overlay in `recipes/overlays/` | [recipe.md](recipe.md) |
| Share OS or platform fragments across overlays | Recipe mixin in `recipes/mixins/` | [recipe.md](recipe.md#mixin-composition) |
| Capture a new dimension of cluster / OS / GPU state | New collector in `pkg/collector/<kind>/` | [collector.md](collector.md) |
| Add a new declarative constraint operator (`>=`, tolerance, etc.) | `pkg/constraints` | [validator.md](validator.md) |
| Add a container-per-validator check (NCCL variant, perf benchmark) | `validators/<phase>/` + `recipes/validators/catalog.yaml` | [validator.md](validator.md) |
| Warn or block on a component misconfiguration at bundle time | `pkg/bundler/validations/checks.go` + `registry.yaml` | [validator.md](validator.md#component-validations-bundle-time) |
| Verify a deployed component is healthy via chainsaw | `recipes/checks/<name>/health-check.yaml` | [validator.md](validator.md) |
| Add or change a CLI flag or subcommand | `pkg/cli/<name>.go` + register in `pkg/cli/root.go` | [cli.md](cli.md) |
| Add an HTTP endpoint | `pkg/server/<name>_handler.go` + `api/aicr/v1/server.yaml` | [api-server.md](api-server.md) |
| Add a new community-standard bundle output format | `pkg/bundler/deployer/<name>/` | Open an issue first — discuss before coding |
| Cut a release | `tools/bump` (pushes the tag, triggering `on-tag.yaml`) | [maintaining.md](maintaining.md) |
| Run unit / chainsaw / KWOK / e2e tests | `make qualify` and friends | [tests.md](tests.md) |

## Your First Contribution

A typical first PR path:

1. Read [CONTRIBUTING.md](https://github.com/NVIDIA/aicr/blob/main/CONTRIBUTING.md)
   and [CLAUDE.md](https://github.com/NVIDIA/aicr/blob/main/.claude/CLAUDE.md).
2. Run `make tools-setup` then `make qualify`. If qualify is green on
   `main`, your environment works.
3. Find your change in the [decision matrix](#where-does-my-change-go).
   Open the linked guide and follow its walkthrough.
4. Write the change. Run `make qualify` (or the package-scoped
   subset) until it passes. Lint and test failures must be fixed
   locally — do not rely on CI.
5. If you changed `registry.yaml`, a component values file or
   `images.yaml`, or a chart pin, run `make bom-docs` and commit the
   regenerated `docs/user/container-images.md`. CLAUDE.md treats this
   as a hard rule.
6. Sign the commit (`git commit -s -S` — DCO sign-off **and** cryptographic
   signature, both required), open a PR, and let CI run.

Use the PR template in `.github/PULL_REQUEST_TEMPLATE.md` as-is — do
not inline a modified copy. Reviewers grade against
[CLAUDE.md](https://github.com/NVIDIA/aicr/blob/main/.claude/CLAUDE.md);
familiarity with the anti-patterns table is the difference between
"shipped" and "round trip."

## Codebase Shape

Three layers. The separation is the single most enforced rule in
review.

```text
   ┌─────────────────────┐     ┌─────────────────────┐
   │   pkg/cli           │     │   pkg/server        │   user interaction
   │   (CLI commands)    │     │   (HTTP handlers)   │   — no business logic
   └──────────┬──────────┘     └──────────┬──────────┘
              │                            │
              ▼                            ▼
              ┌──────────────────────────────┐
              │      pkg/client/v1           │           shared facade
              │      (aicr.Client)           │
              └────────────────┬─────────────┘
                               │
                               ▼
   ┌───────────────────────────────────────────────────┐
   │  pkg/recipe   pkg/collector   pkg/validator       │   functional packages
   │  pkg/bundler  pkg/snapshotter pkg/evidence        │   — business logic lives here
   │  pkg/constraints  pkg/serializer  pkg/manifest    │
   └───────────────────────────────────────────────────┘
```

`pkg/cli` and `pkg/server` parse input, validate it, and format
output. **They contain no business logic.** All business logic lives
in functional packages, composed by the `pkg/client/v1` facade so
both entry points share it. Adding business logic to `pkg/cli` or
`pkg/server` handlers is a boundary violation and will be rejected.
This boundary is enforced mechanically by a CI gate — see
[architecture-gate.md](architecture-gate.md).

## Packages

| Package | Responsibility |
|---------|----------------|
| **User interaction** | |
| `pkg/cli` | CLI flags, output formatting, exit-code mapping. [cli.md](cli.md) |
| `pkg/server` | HTTP server: middleware chain + REST handlers (thin adapters). [api-server.md](api-server.md) |
| `pkg/client/v1` | `aicr.Client` facade — shared SDK used by CLI, server, and external Go callers |
| **Recipe and data** | |
| `pkg/recipe` | Recipe resolution, overlay/mixin composition, registry. [recipe.md](recipe.md) |
| `pkg/recipe/oskind` | Single source of truth for OS criterion string values (`ubuntu`, `rhel`, `cos`, `amazonlinux`, `ol`, `talos`, `sles`, `rocky`). Imported by `pkg/recipe`, `pkg/collector`, `pkg/snapshotter`, and the CLI. |
| `pkg/constraints` | Declarative constraint operators (`>=`, `<=`, tolerance) and evaluation |
| `pkg/measurement` | Schema for collector output and validator input |
| `pkg/serializer` | Deterministic YAML/JSON for evidence and bundles |
| `pkg/config` | Schema and loader for the CLI `--config` file (snapshot, recipe, bundle, validate, verify) |
| `pkg/upgrade` | ADR-021 component upgrade transition records: schema, fail-closed loader, well-formedness rules. [upgrade-records.md](upgrade-records.md) |
| `pkg/allocpolicy` | GPU allocation-policy descriptor (#1327) with its shared advertiser vocabulary and tuple-coherence rules (ADR-015) |
| `pkg/health` | Per-recipe structural health across the criteria matrix (ADR-009) |
| `pkg/tuning` | Nodewright tuning-status matrix per (service, accelerator); rendered by `make tuning-docs` |
| `pkg/schema` | JSON Schema documents derived from the Go types of published artifacts |
| `pkg/artifact` | Release artifact inventory and catalog bindings (`ArtifactInventory`, `ArtifactBindings`): types, parsing, and provenance. See [Artifact Inventories](../user/artifact-inventory.md) |
| **Collection and validation** | |
| `pkg/collector` | Parallel system state collection. [collector.md](collector.md) |
| `pkg/snapshotter` | Orchestrates collectors, aggregates measurements |
| `pkg/validator` | Constraint evaluation; container-per-validator runner. [validator.md](validator.md) |
| `pkg/fingerprint` | Cluster shape fingerprint for caching and provenance |
| `pkg/chainsaw` | In-process Chainsaw Test executor (assert/error only) and read-only allowlist; no external chainsaw binary |
| `pkg/chainsawgate/runner` | Chainsaw bundle evaluation and stability-window state machine for the `gate` command (`cmd/gate`) behind bundle readiness gates |
| `pkg/inventory` | Installed component inventory from a live cluster (Helm release records, Argo CD Applications) and the advisory at-risk scan, for `aicr upgrade-check --from cluster` |
| **Bundle generation** | |
| `pkg/bundler` | Per-component bundle generation entry point. [component.md](component.md) |
| `pkg/bundler/deployer` | Output adapters: `helm`, `helmfile`, `argocd`, `argocd-helm`, `flux`, `terraform`, `fleet` |
| `pkg/bundler/validations` | Bundle-time component validation checks. [validator.md](validator.md#component-validations-bundle-time) |
| `pkg/component` | Bundler utilities and test helpers |
| `pkg/manifest`, `pkg/helm`, `pkg/bom` | Manifest rendering, reading and template structure, chart inspection, BOM extraction |
| `pkg/componentfiles` | Render of a component's manifests as the local-format deployers make it, and the container images they run, the key a `manifests` entry of its `images.yaml` is chosen by |
| **Supply chain** | |
| `pkg/evidence` | Conformance evidence capture, signing, verification |
| `pkg/oci` | OCI artifact push/pull for evidence and bundles, and image tag to digest lookup |
| `pkg/mirror` | Air-gap mirror for charts and images |
| `pkg/trust` | Sigstore trust root management |
| `pkg/corroborate` | Recipe corroboration consensus over distinct verified signers; emits the interim evidence dashboard |
| `pkg/testgrid` | Maps a recipe's canonical coordinate to the evidence dashboard (`www.aicr.run/validation`) |
| **Cross-cutting** | |
| `pkg/k8s/client` | Singleton Kubernetes clientset (in-cluster + kubeconfig) |
| `pkg/k8s/pod` | Shared K8s Job/Pod helpers (wait, logs, ConfigMap URI parsing) |
| `pkg/errors` | Structured errors with codes; exit-code mapping (HTTP status mapping lives in `pkg/server`) |
| `pkg/defaults` | Centralized timeouts, limits, configuration constants |
| `pkg/logging` | Structured slog setup with TTY / `NO_COLOR` detection |
| `pkg/header`, `pkg/version`, `pkg/diff` | Document header (`kind`, `apiVersion`, `metadata`) and apiVersion support gates for AICR artifacts, build version, snapshot/recipe diff |
| `pkg/deprecation` | Runtime deprecation warnings (CLI/loader `slog` warnings, REST `Deprecation`/`Sunset` headers); policy in [RELEASE.md](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md) |
| `pkg/runid` | Run identifiers shared by the validator and the snapshot agent |
| `pkg/netutil` | Small dependency-free networking helpers (CIDR checks) |
| `pkg/valuepath` | Dependency-free lookup of a value at a dotted path in a Helm values map |
| `pkg/digestform` | Dependency-free form check of a content digest string, against one table of the digest algorithms AICR accepts |
| `pkg/fileformat` | Dependency-free YAML and JSON checks by file name extension, and the decode of a stream that must hold one document |
| `pkg/uatbroker` | UAT reservation registry resolution and nightly version-matrix schedule. [uat.md](uat.md) |
| `pkg/yamlalias` | Guard for a recursive walk of a YAML node tree that follows aliases, which refuses an alias cycle and bounds the walk, and `Text`, which reads a scalar and treats a null as not set |
| `pkg/lexpath` | Dependency-free check of whether a path is a given directory or lies below it, from the text of the paths alone |

## Community-Standard Deployment Targets

AICR emits artifacts in formats consumed by community-standard
deployment tools:

| Deployer | Output | Use case |
|----------|--------|----------|
| `helm` | Per-component `values.yaml` + install script | Direct Helm install |
| `helmfile` | `helmfile.yaml` declarative release manifest | GitOps with Helmfile |
| `argocd` | Argo CD `Application` manifests with sync-waves | Argo CD GitOps |
| `argocd-helm` | Argo CD `Application` referencing per-component Helm charts | Argo CD + upstream Helm |
| `flux` | Flux `HelmRelease` + `Kustomization` manifests | Flux GitOps |
| `terraform` | Terraform module: one `module` call per component, `depends_on` from the recipe graph (root or child module) | Terraform / OpenTofu |
| `fleet` | Fleet `fleet.yaml` per component + `GitRepo`, or `HelmOp`s (`--fleet-mode helmop`) | Rancher Fleet GitOps |

We are open to adding additional community-standard targets when
there is demonstrated demand. We do **not** add custom or
proprietary deployment mechanisms: they pull deployment-time
orchestration into AICR — the boundary we are explicitly maintaining.

## Deployment Topologies

AICR can be invoked in three shapes. None are runtime components in
the deployed cluster — all are design-time tooling.

- **CLI.** Single binary. Local development, CI pipelines,
  troubleshooting.
- **API server.** Stateless HTTP service for programmatic recipe and
  bundle generation. Scales horizontally behind a load balancer.
  Returns artifacts; does not deploy them. See
  [api-server.md](api-server.md).
- **Snapshot agent (one-shot Job).** A Kubernetes Job that runs
  once, captures state into a ConfigMap, and exits. The CLI or API
  server reads the ConfigMap as input. No reconcile loop, no
  controller.

```mermaid
flowchart LR
    subgraph K8S["Target Kubernetes cluster"]
        AGENT["Snapshot Job<br/>(one-shot)"] -->|writes| CM["ConfigMap<br/>aicr-snapshot"]
    end
    CLI["aicr CLI / API server<br/>(external)"] -->|reads cm://ns/name| CM
```

## Architectural Principles

Coding rules and anti-patterns live in
[CLAUDE.md](https://github.com/NVIDIA/aicr/blob/main/.claude/CLAUDE.md).
The four principles that shape the architecture itself:

- **Metadata is separate from how it is consumed.** Validated
  configuration exists independent of how it is rendered, packaged,
  or deployed. A recipe is a value, not a procedure.
- **Correctness must be reproducible.** Same inputs → same outputs.
  This rules out hidden state, implicit defaults, and
  non-deterministic serialization. `serializer.MarshalYAMLDeterministic`
  is required wherever output feeds a digest, signature, or
  fingerprint.
- **Recipe specialization requires explicit intent.** Generic intent
  must never silently resolve to a specialized configuration. If two
  recipes both match, the user explicitly chooses; AICR does not
  guess.
- **Trust requires verifiable provenance.** Every released artifact
  carries verifiable, non-falsifiable proof of where it came from.
  See [SECURITY.md](https://github.com/NVIDIA/aicr/blob/main/SECURITY.md).

## Key Engineering Decisions

These five decisions shape how the codebase is laid out. Code that
fights them tends to read as a re-architecture.

- **Concurrent collection with `errgroup`.** Collectors run in
  parallel under an `errgroup`. Snapshot collection is best-effort:
  `collectSafe` logs an individual collector's failure and returns
  `nil`, so one collector erroring degrades the snapshot gracefully
  rather than aborting the whole capture. The network collector's error
  fails the snapshot only on a run with `--bootstrap-nic-daemon`, whether or
  not that run installed the daemon.
- **Pluggable collectors via factory.** Collectors implement a
  common interface and are constructed by `pkg/collector.Factory`,
  then wired into the snapshot run by `pkg/snapshotter`. Adding a
  state source means a new `Factory` method and one `g.Go(...)`
  line in the snapshotter — no edits to existing collectors. See
  [collector.md](collector.md).
- **Immutable recipe store.** Read-only after init. Mutations on
  per-request clones. No locks; API server is safe for concurrent
  reads.
- **Singleton Kubernetes client.** `pkg/k8s/client` caches a single
  clientset to avoid connection exhaustion. Both in-cluster and
  out-of-cluster auth are supported transparently.
- **Watch over poll.** Long-running K8s operations use the watch API
  rather than polling loops. See `pkg/k8s/pod`.

## Where to Next

By contributor task:

- **Adding recipes, overlays, mixins, components** → [recipe.md](recipe.md)
- **Adding a registry entry (Helm or Kustomize chart)** → [component.md](component.md)
- **Bumping a pinned version (and writing its transition record)** → [upgrade-records.md](upgrade-records.md)
- **Sizing controller memory by GPU node count** → [component-sizing.md](component-sizing.md)
- **Adding a CLI command** → [cli.md](cli.md)
- **Adding an HTTP endpoint** → [api-server.md](api-server.md)
- **Adding a snapshot collector** → [collector.md](collector.md)
- **Adding a validator check** → [validator.md](validator.md)
- **Understanding or fixing a facade boundary gate failure** → [architecture-gate.md](architecture-gate.md)
- **Adding a bundle-time component validation** → [validator.md](validator.md#component-validations-bundle-time)
- **Producing and signing recipe evidence** → [evidence-publishing.md](evidence-publishing.md)
- **Ingesting published evidence into the source-keyed tree (GP2)** → [evidence-ingest.md](evidence-ingest.md)
- **Publishing the evidence dashboard to GitHub Pages (GP5)** → [evidence-dashboard-publish.md](evidence-dashboard-publish.md)
- **Maintaining recipes and cutting releases** → [maintaining.md](maintaining.md)
- **Writing or running tests (unit, chainsaw, KWOK, e2e)** → [tests.md](tests.md)
- **Requesting a real-hardware UAT run or adding a reservation** → [uat.md](uat.md)
- **Signing with Rekor v2** → [rekor-v2-signing.md](rekor-v2-signing.md)
- **Allowlisting registry egress for CI and air-gapped builds** → [registry-egress.md](registry-egress.md)
- **Investigating inference-perf run-to-run fluctuation** → [inference-perf-fluctuation.md](inference-perf-fluctuation.md)
- **Using the project's Claude skills (snapshot analysis, docs audit, demos, decks, OpenVEX, release notes)** → [skills.md](skills.md)

By reference:

- [CONTRIBUTING.md](https://github.com/NVIDIA/aicr/blob/main/CONTRIBUTING.md) — contribution process, DCO, CI/CD, E2E testing
- [DEVELOPMENT.md](https://github.com/NVIDIA/aicr/blob/main/DEVELOPMENT.md) — dev environment setup and Make targets
- [RELEASE.md](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md) — release process for maintainers
- [SECURITY.md](https://github.com/NVIDIA/aicr/blob/main/SECURITY.md) — supply-chain security, attestation verification
- [CLAUDE.md](https://github.com/NVIDIA/aicr/blob/main/.claude/CLAUDE.md) — coding rules, error wrapping, context, HTTP, logging, K8s patterns
- [docs/design/](https://github.com/NVIDIA/aicr/tree/main/docs/design) — architecture decision records (ADRs), accepted and proposed; each ADR's Status section says which state it is in
- [docs/integrator/](https://github.com/NVIDIA/aicr/tree/main/docs/integrator) — embedding AICR in your platform
- [docs/user/](https://github.com/NVIDIA/aicr/tree/main/docs/user) — end-user reference (CLI flags, API endpoints, component catalog)
