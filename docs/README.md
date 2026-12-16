# AI Cluster Runtime (AICR)

AI Cluster Runtime (AICR) is an open source project created by NVIDIA.
It provides a common workflow for discovering cluster capabilities,
selecting a recipe, generating deployment artifacts, and validating AI
infrastructure on Kubernetes.

The built-in catalog covers NVIDIA accelerators across several
Kubernetes environments. Platform teams and community contributors can
bring their own catalogs, add validation checks, and publish signed
results from the environments they know. See the
[recipe catalog](user/recipe-health.md) and
[validation dashboard](https://www.aicr.run/validation/) for coverage and
evidence for specific configurations.

Given a description of your environment — cloud, accelerator, OS,
intent — AICR emits the Helm, Argo CD, Flux, Helmfile, Terraform, or Fleet artifacts
your deployment tool consumes. The output is hardware-aware,
version-locked, and backed by SLSA Build Level 3 image provenance.

For built-in recipe coverage and a feature overview, see the
[repository README](https://github.com/NVIDIA/aicr).

## Find Your Path

| If you are a... | Start here |
|-----------------|-----------|
| **User** — operator deploying AICR to provision or validate a cluster | [User Guide](https://github.com/NVIDIA/aicr/blob/main/docs/user/index.md) |
| **Integrator** — engineer embedding AICR in a CI/CD pipeline, GitOps flow, or larger platform | [Integrator Guide](https://github.com/NVIDIA/aicr/blob/main/docs/integrator/index.md) |
| **Contributor** — developer extending AICR or shipping recipes | [Contributor Guide](contributor/index.md) |

### User Guide

For operators running `aicr` against real clusters.

| Topic | Doc |
|-------|-----|
| Install the CLI | [Installation](user/installation.md) |
| Full workflow, start to finish | [End-to-End Tutorial](user/tutorial.md) |
| Every command and flag | [CLI Reference](user/cli-reference.md) |
| Render a recipe into deployment artifacts | [Generating Bundles](user/bundling.md) |
| REST API for `aicrd` | [API Reference](user/api-reference.md) |
| Run the snapshot agent in-cluster | [Agent Deployment](user/agent-deployment.md) |
| Validate a recipe against a live cluster | [Validation](user/validation.md) |
| Components that can appear in a recipe | [Component Catalog](user/component-catalog.md) |
| Air-gapped mirroring | [Air-Gap Mirror](user/air-gap-mirror.md) |

### Integrator Guide

For pipelines and platforms that call AICR programmatically or host
`aicrd`.

| Topic | Doc |
|-------|-----|
| CI/CD integration patterns | [Automation](integrator/automation.md) |
| Self-host `aicrd` on Kubernetes | [Kubernetes Deployment](integrator/kubernetes-deployment.md) |
| Add or modify recipe metadata | [Recipe Development](integrator/recipe-development.md) |
| Verify artifacts (SLSA, SBOM, attestations) | [Supply Chain Verification](integrator/supply-chain-verification.md) |
| Contribute GPU capacity for real-hardware validation | [Contributing Validation Capacity](integrator/validation-capacity.md) |
| Ship custom validators via `--data` | [Validator Extension](integrator/validator-extension.md) |
| Platform-specific GPU setup | [AKS](integrator/aks-gpu-setup.md), [GKE](integrator/gke-gpu-setup.md), [OKE](integrator/oke-gpu-setup.md), [CoreWeave H100](integrator/cks-h100-setup.md), [CoreWeave RTX PRO 6000](integrator/cks-rtx-pro-6000-setup.md), [Nebius B300](integrator/nebius-b300.md), [EKS networking](integrator/eks-dynamo-networking.md), [GKE TCPXO networking](integrator/gke-tcpxo-networking.md), [GKE GB200 networking](integrator/gke-gb200-networking.md), [GKE A4X Max networking](integrator/gke-a4x-max-networking.md), [Talos](integrator/talos-integration.md), [OpenShift](integrator/openshift.md), [RKE2 Vera Rubin NVL72](integrator/rke2-vera-rubin-nvl72-setup.md), [k0s H200](integrator/k0s-h200-setup.md), [NVKE GB200](integrator/nvke-gb200-setup.md), [NVKE GB300](integrator/nvke-gb300-setup.md), [NVKE Vera Rubin NVL72](integrator/nvke-vera-rubin-nvl72-setup.md), [NVKE GB10](integrator/nvke-gb10-setup.md), [Mistral GB300](integrator/mistral-gb300-setup.md) |

### Contributor Guide

For developers working on AICR itself.

| Topic | Doc |
|-------|-----|
| Architecture, boundaries, package map | [Architecture Overview](contributor/index.md) |
| Recipes, overlays, mixins | [Recipes](contributor/recipe.md) |
| Adding a component | [Components](contributor/component.md) |
| Adding a snapshot collector | [Collectors](contributor/collector.md) |
| All four validation surfaces | [Validators](contributor/validator.md) |
| CLI internals | [CLI](contributor/cli.md) |
| API server internals | [API Server](contributor/api-server.md) |
| Testing surfaces and the `make qualify` gate | [Testing](contributor/tests.md) |
| Release runbook | [Maintaining AICR](contributor/maintaining.md) |

## The Four-Stage Workflow

```text
┌──────────┐    ┌────────┐    ┌──────────┐    ┌────────┐
│ Snapshot │───▶│ Recipe │───▶│ Validate │───▶│ Bundle │
└──────────┘    └────────┘    └──────────┘    └────────┘
   capture       generate       check          emit
   cluster       optimized      constraints    deployment
   state         config         vs. actual     artifacts
```

Each stage produces a serializable artifact and is independently
invocable. Stages can be chained or run standalone, and inputs and
outputs flow through files, stdout, or Kubernetes ConfigMaps
(`cm://namespace/name`). For the CLI walkthrough see
[CLI Reference](user/cli-reference.md); for the architecture see
[contributor/index.md](contributor/index.md).

## Glossary

Reference for the terms used across the docs site.

| Term | Definition |
|------|------------|
| **Snapshot** | Captured state of a target system (OS, kernel, Kubernetes, GPU, SystemD). Produced by `aicr snapshot` or the in-cluster snapshot Job. |
| **Recipe** | Resolved configuration spec — component refs, constraints, deployment order — produced by `aicr recipe` from criteria or from a snapshot. |
| **Criteria** | Query parameters that select a recipe: `service`, `accelerator`, `intent`, `os`, `platform`. `nodes` is carried as advisory metadata and does not filter overlays. |
| **Overlay** | A recipe metadata file (`kind: RecipeMetadata`) under `recipes/overlays/` matched by criteria. Composes via single-parent inheritance (`spec.base`). |
| **Mixin** | A composable fragment (`kind: RecipeMixin`) under `recipes/mixins/` carrying only `constraints`, `componentRefs` and `requiredComponents`, referenced via `spec.mixins`. |
| **Bundle** | Deployment artifacts emitted by `aicr bundle`: Helm values, manifests, install scripts, checksums. |
| **Bundle set** | The output of `aicr bundle --split`: one helm bundle directory per registry class (`core`, then `ops`) under a root that holds the full `recipe.yaml`, `split.yaml`, `bundle-info.yaml`, `checksums.txt` and, with `--attest`, the attestation for the whole set (ADR-018). |
| **Bundler** | The single, registry-driven generator (`pkg/bundler`) that turns each recipe component into bundle inputs (values, manifests) from its `recipes/registry.yaml` entry. There is no per-component bundler code. |
| **Deployer** | An output adapter that serializes a bundle in a tool-specific format: `helm`, `helmfile`, `argocd`, `argocd-helm`, `flux`, `terraform`, `fleet`. |
| **Component** | A deployable software package (e.g., GPU Operator, Network Operator). Lives in `recipes/registry.yaml`. |
| **ComponentRef** | A reference to a component inside a recipe — version, source, values file, dependencies. |
| **Constraint** | A declarative validation rule on a recipe (e.g., `K8s.server.version >= 1.32.4`). |
| **Validation Phase** | A stage of `aicr validate`, run in order: readiness (implicit before every phase except `scale`), deployment, conformance, performance. The `scale` phase is explicit-only, never part of the default run, and skips readiness. |
| **Scale scenario** | A named, deliberately disruptive run declared in the validator catalog's `scale:` list and opted into with `validation.scale.checks` (ADR-033). One scenario is one validator Job: it generates load into run-owned namespaces, issues the disruptive actions it declared, and reports one CTRF test. Preview. See [Scale checks](user/validation.md#scale-checks-preview). |
| **Measurement** | A snapshot data point keyed by type (K8s, OS, GPU, SystemD, NodeTopology, NetworkTopology), subtype, and reading. |
| **Specificity** | A score counting non-`any` criteria fields. More-specific overlays merge later. |
| **Asymmetric matching** | Criteria-matching rule: recipe `any` is a wildcard; query `any` does not match a specific recipe. |
| **ConfigMap URI** | `cm://namespace/name` — read or write snapshots and recipes directly to Kubernetes ConfigMaps. |
| **Supported** | The upstream recipe resolves and bundles, deploys on real hardware, passes its declared validation phases, and has published, verifiable evidence. See [ROADMAP](https://github.com/NVIDIA/aicr/blob/main/ROADMAP.md#maturity). |
| **Preview** | The recipe path and evidence are useful for early adoption, but AICR does not yet make the complete production support and lifecycle commitment required for Supported status. See [Preview recipes](integrator/recipe-development.md#preview-recipes). |
| **SLSA / SBOM** | Supply-chain Levels for Software Artifacts (release images reach Build Level 3) and Software Bill of Materials shipped with binaries and images. |

## Links

- [GitHub](https://github.com/NVIDIA/aicr) · [Releases](https://github.com/NVIDIA/aicr/releases) · [Issues](https://github.com/NVIDIA/aicr/issues)
- [Contributing](https://github.com/NVIDIA/aicr/blob/main/CONTRIBUTING.md) · [Security](https://github.com/NVIDIA/aicr/blob/main/SECURITY.md) · [Roadmap](https://github.com/NVIDIA/aicr/blob/main/ROADMAP.md)
- [Support](https://github.com/NVIDIA/aicr/blob/main/SUPPORT.md) · Slack: [#aicr](https://kubernetes.slack.com/messages/aicr) on Kubernetes Slack (visit [slack.k8s.io](https://slack.k8s.io/) for a workspace invitation)
