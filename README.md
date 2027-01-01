# AI Cluster Runtime

[![On Push CI](https://github.com/NVIDIA/aicr/actions/workflows/on-push.yaml/badge.svg)](https://github.com/NVIDIA/aicr/actions/workflows/on-push.yaml)
[![On Tag Release](https://github.com/NVIDIA/aicr/actions/workflows/on-tag.yaml/badge.svg)](https://github.com/NVIDIA/aicr/actions/workflows/on-tag.yaml)
[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](LICENSE)

AI Cluster Runtime (AICR) is an open source project created by NVIDIA. It provides a common workflow for discovering cluster capabilities, selecting a recipe, generating deployment artifacts, and validating AI infrastructure on Kubernetes.

The built-in catalog covers NVIDIA accelerators across several Kubernetes environments. Platform teams and community contributors can bring their own catalogs, add validation checks, and publish signed results from the environments they know. See the [recipe catalog](docs/user/recipe-health.md) and [validation dashboard](https://www.aicr.run/validation/) for coverage and evidence for specific configurations.

> **Full documentation:** [docs.nvidia.com/aicr](https://docs.nvidia.com/aicr)

## The Problem AICR Solves

Running GPU-accelerated Kubernetes clusters reliably is hard. Small differences in kernel versions, drivers, container runtimes, operators, and Kubernetes releases can cause failures that are difficult to diagnose and expensive to reproduce. That knowledge usually lives in private validation pipelines and runbooks, so each team rediscovers it.

AICR captures known-good combinations of drivers, operators, kernels, and system configurations as version-locked **recipes**, then renders each recipe into artifacts for the deployment tool you already use: Helm, Argo CD, Flux, Helmfile, Terraform, or Rancher Fleet.

Every AICR recipe is:

- **Optimized** — Tuned for a specific combination of hardware, cloud, OS, and workload intent.
- **Validated** — Passes automated constraint and compatibility checks before publishing.
- **Reproducible** — Same inputs produce identical deployments every time.

Two kinds of cryptographic proof are available in applicable cases: **catalog provenance** and, **for recipes with published evidence, what their validation recorded**. You can verify the `aicr` binary's SLSA provenance, which covers the embedded catalog because that catalog is compiled into the binary (signed by the AICR release workflow in `NVIDIA/aicr`, verifiable offline); it does not cover any catalog content supplied with `--data`, whether layered onto the embedded catalog or used with `--external-only`. `aicr recipe verify-catalog` checks the recipe-catalog signature of the **embedded** `registry.yaml` and `validators/catalog.yaml` copies only; that signature does not cover mixins, checks, artifacts, or any `--data` files. Overlays, values, and manifests are not included ([#3925](https://github.com/NVIDIA/aicr/issues/3925)). A generated `recipe.yaml` carries no signature of its own and is not bound to the signed catalog ([#1217](https://github.com/NVIDIA/aicr/issues/1217)); it is covered through either a deployment bundle made with `aicr bundle --attest` or the canonical `recipe.yaml` copy inside a signed recipe-evidence bundle (see [recipe evidence](demos/evidence.md)). Validity is a signer-bound, tamper-evident attestation that binds an identity to a recorded `aicr validate` result, published by contributors from the environments they operate. See [Artifact Verification](docs/user/artifact-verification.md), [SECURITY.md](SECURITY.md), and the [bundle attestation](demos/bundle-attestation.md), [recipe evidence](demos/evidence.md), and [build provenance](demos/provenance.md) demos for the full chain.

## Quick Start

```bash
# Install the CLI (Homebrew)
brew tap NVIDIA/aicr
brew install aicr

# Or use the install script
curl -sfL https://get.aicr.run | bash -s --

# Generate a recipe for your environment
aicr recipe --service eks --accelerator h100 --os ubuntu \
  --intent training --platform kubeflow -o recipe.yaml

# Render it into deployment-ready bundles (helm, argocd, argocd-helm, flux, helmfile, terraform, or fleet)
aicr bundle --recipe recipe.yaml --deployer argocd --output ./bundles

# After deploying the bundle, validate the running cluster against the recipe
# the bundle deployed (every bundle records it at its root)
aicr validate --recipe ./bundles/recipe.yaml

# Select hydrated config value (e.g., the resolved GPU driver version)
aicr query --service eks --accelerator h100 --os ubuntu \
  --intent training --platform kubeflow \
  --selector components.gpu-operator.values.driver.version
```

The contents of the `bundles/` directory depend on the chosen `--deployer`: Argo CD `Application` manifests for `argocd`, a Helm chart app-of-apps for `argocd-helm`, `HelmRelease` and `Kustomization` manifests for `flux`, `helmfile.yaml` release graph for `helmfile`, a Terraform module with one call per component for `terraform`, Fleet `fleet.yaml` bundles and a `GitRepo` (or `HelmOp`s) for `fleet`, or simple Helm commands for `helm`.

To use a catalog you own entirely, add `--data ./catalog --external-only` to
the catalog-consuming commands. See [fully external catalogs](docs/integrator/data-extension.md#use-a-fully-external-catalog)
for required files and configuration.

See the [Installation Guide](docs/user/installation.md) for manual installation, building from source, and container images.

## Features

| Feature | Description |
|---------|-------------|
| **`aicr` CLI** | Single binary for the full workflow: snapshot, recipe, bundle, validate, verify, diff, and trust management. |
| **API Server (`aicrd`)** | REST API for recipe generation, queries, and bundling. Run in-cluster for CI/CD integration or air-gapped environments. |
| **Go Library (`aicr.run/pkg/client/v1`)** | Stable Go SDK facade for in-process consumers — same workflow (resolve, bundle, snapshot, validate) callable from any Go program without a subprocess or REST hop. Per-Client isolation supports multi-tenant use. |
| **Snapshot Agent** | Kubernetes Job that captures live cluster state (GPU hardware, drivers, kernel, OS, operators, K8s config) into a ConfigMap for validation against recipes. |
| **Multi-Deployer Bundles** | Render the same recipe into Helm, Argo CD (App of Apps or Helm chart variant), Flux, Helmfile, Terraform, or Rancher Fleet artifacts — pick whichever fits your GitOps pipeline. |
| **Multi-Phase Validation** | Deployment, performance (training and inference), and conformance phases — run all or one at a time. |
| **Drift Detection** | `aicr diff` compares two snapshots to surface configuration drift between clusters or over time; optionally gate on selected fields while keeping the full report. |
| **Supply Chain Security** | SLSA Build Level 3 image provenance, signed image SBOMs, image attestations (Cosign / Sigstore), and `aicr verify` for offline bundle verification. |

## Supported Components

AICR recipes compose components from the following groups:

| Group | Examples |
|-------|----------|
| **GPU stack** | GPU Operator, DRA GPU Driver, Network Operator, NFD, NVSentinel |
| **Cloud integration** | AWS EFA, AWS EBS CSI, GKE NCCL TCPXO |
| **Node tuning** | Nodewright Operator and customizations, cert-manager |
| **Observability** | kube-prometheus-stack, Prometheus Operator CRDs, Prometheus Adapter, ephemeral-storage metrics |
| **Training platforms** | Kubeflow Trainer, Slinky Slurm Operator, KAI Scheduler, Kueue |
| **Inference platforms** | Dynamo, Grove, NIM Operator, Agent Gateway |

See the full [Component Catalog](docs/user/component-catalog.md) for every component, pinned version, and source. Don't see what you need? [Open an issue](https://github.com/NVIDIA/aicr/issues) — feedback helps inform future validation priorities.

## Built-in Recipe Coverage

The table lists the criteria values the built-in catalog recognizes. Not every value or combination has a recipe: [Recipe Health](docs/user/recipe-health.md) lists the exact recipe coordinates, the [validation dashboard](https://www.aicr.run/validation/) shows signed validation evidence where it has been published, and the [maturity policy](ROADMAP.md#maturity) defines what Supported and Preview mean.

| Dimension | Values |
|-----------|--------|
| **Services** | AKS, BCM, CKS (Preview), EKS, generic, GKE, k0s, Kind, LKE, Metal3, Mistral (Preview), MK8s, NKP, NVKE (Preview), OCP, OKE, RKE2 |
| **Accelerators** | A100, A40, B200, B300, GB10 (Preview), GB200, GB300, H100, H200, L4, L40, L40S, RTX PRO 6000, Vera Rubin NVL72 (Preview) |
| **Operating systems** | Amazon Linux, COS, Oracle Linux, RHEL, Rocky Linux, SLES, Talos, Ubuntu |
| **Workload intents** | Inference, Training |
| **Platforms** | Dynamo, Kubeflow, Kueue, NIM, Run:ai, Slurm (Slinky) |

## How It Works

A **recipe** is a version-locked configuration for a specific environment. You describe your target (cloud, GPU, OS, workload intent, optional platform), and the recipe engine matches it against a library of validated **overlays** — layered configurations that compose bottom-up from base defaults through cloud, accelerator, OS, and workload-specific tuning. Composable **mixins** carry shared fragments (OS constraints, platform components) so a leaf overlay only declares what is unique to it.

The **bundler** materializes a recipe into deployment-ready artifacts: one folder per component, each with Helm values, checksums, and a README. The **validator** compares a recipe against a live cluster snapshot — first checking declarative constraints, then optionally running deployment, performance, and conformance phases inside the cluster.

This separation means the same validated configuration works whether you deploy with Helm, Argo CD, Flux, Helmfile, Terraform, Rancher Fleet, or a custom pipeline.

## What AI Cluster Runtime Is Not

- Not a Kubernetes distribution
- Not a cluster provisioner or lifecycle management system
- Not a managed control plane or hosted service
- Not a replacement for your cloud provider or OEM platform
- Not a generic configuration management platform

At its core, AICR is a cluster configuration generator. You bring your GPU-accelerated Kubernetes cluster and your deployment tooling; AICR generates the runtime configuration artifacts your tools deploy to the cluster. AICR can also validate that the configuration was correctly materialized and that it delivers the expected performance characteristics.

## Documentation

Full documentation lives at **[docs.nvidia.com/aicr](https://docs.nvidia.com/aicr)**. Key entry points:

- **[Installation](docs/user/installation.md)** — Install the `aicr` CLI (script, manual, or build from source)
- **[CLI Reference](docs/user/cli-reference.md)** — Every command, flag, and example
- **[API Reference](docs/user/api-reference.md)** — REST API endpoints for `aicrd`
- **[Agent Deployment](docs/user/agent-deployment.md)** — Run the snapshot agent in your cluster
- **[Validation](docs/user/validation.md)** — Deployment, performance, and conformance phases
- **[Component Catalog](docs/user/component-catalog.md)** — Every component that can appear in a recipe
- **[Recipe Development](docs/integrator/recipe-development.md)** — Add or modify recipe metadata
- **[Automation Guide](docs/integrator/automation.md)** — CI/CD integration patterns

For contributors:

- **[Contributing Guide](CONTRIBUTING.md)** — Development setup, testing, and PR process
- **[Code of Conduct](CODE_OF_CONDUCT.md)** — Community standards and enforcement
- **[Development Guide](DEVELOPMENT.md)** — Local development, Make targets, and tooling
- **[Architecture Overview](docs/contributor/index.md)** — System design and packages

## Resources

- **[Roadmap](ROADMAP.md)** — Focus areas, outcomes, and tracking issues
- **[Adopters](ADOPTERS.md)** — Organizations and projects using or building on AICR
- **[Security](SECURITY.md)** — Supply chain security, vulnerability reporting, and verification
- **[Releases](https://github.com/NVIDIA/aicr/releases)** — Binaries, SBOMs, and attestations
- **[Support](SUPPORT.md)** — Where to ask questions, report bugs, and report vulnerabilities
- **[Issues](https://github.com/NVIDIA/aicr/issues)** — Bugs and scoped feature requests
- **Slack** — [#aicr](https://kubernetes.slack.com/messages/aicr) on Kubernetes Slack for questions (visit [slack.k8s.io](https://slack.k8s.io/) for a workspace invitation)

## Contributing

AI Cluster Runtime is under Apache 2.0 [LICENSE](LICENSE). Contributions are welcome: new recipes for environments we haven't covered, additional bundler formats, validation checks, or bug reports. See [CONTRIBUTING.md](CONTRIBUTING.md) for development setup and the PR process.

- **Propose a recipe** for an environment you run: [Contributing a Recipe](docs/integrator/recipe-development.md#quick-start-contributing-a-recipe)
- **Publish validation evidence** from your cluster: [Publishing Recipe Evidence](docs/contributor/evidence-publishing.md)
- **Offer validation capacity** (hardware, clusters, or cloud credits): [Contributing Validation Capacity](docs/integrator/validation-capacity.md)
