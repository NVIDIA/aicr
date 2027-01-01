# Development Guide

Project setup, architecture, development workflows, and tooling for AI Cluster Runtime (AICR) contributors.

## Quick Start

Set environment variable `AUTO_MODE=true` to avoid having to approve each tool install.

```bash
# Handy alias for installing/upgrading aicr to ~/.local/bin
alias aicrup='curl -sfL https://get.aicr.run | bash -s -- -d ~/.local/bin'
```

```bash
# 1. Clone and setup
#    Without write access to NVIDIA/aicr, fork it on GitHub, clone your fork
#    instead, then: git remote add upstream https://github.com/NVIDIA/aicr.git
git clone https://github.com/NVIDIA/aicr.git && cd aicr
make tools-setup    # Install all required tools (first-time)
make tools-update   # Upgrade existing tools to the pinned versions
make tools-check    # Verify versions match .go-version, go.mod and .settings.yaml

# 2. Develop
make test           # Run tests with race detector
make lint           # Run linters
make build          # Build binaries

# 3. Before submitting PR
make qualify        # Full check: test-coverage + lint + tuning-check + coverage-check + e2e + scan + license-check + api-diff + openapi-diff
```

## GitHub Codespaces and Dev Containers

The optional [Dev Container](.devcontainer/devcontainer.json) provides a Linux
development environment without changing your local tool installations.
No NVIDIA GPU or cloud-cluster credentials are required to build, test, or
generate deployment artifacts.

1. Open the repository (or your fork) on GitHub, select **Code > Codespaces >
  Create codespace on main**, and wait for the post-create setup to finish.
  Your GitHub account or organization must allow Codespaces and have available quota.
2. Select at least 4 CPUs, 16 GB RAM, and 32 GB storage, as requested by the
  container configuration. For the full race-enabled test suite or Kind/Tilt,
  prefer 8 CPUs, 32 GB RAM, and 128 GB storage where available.
3. Run the normal development commands in the Codespace terminal:

```bash
make tools-check
unset GITLAB_TOKEN
make build
make test
make lint
```

The Dev Container includes an SSH server for GitHub CLI access to a Codespace.
After creation, `gh codespace ssh`, `gh codespace cp`, and `gh codespace logs`
can connect to it, and SSH sessions get the same Go toolchain and tools on
`PATH` as the Codespace terminal. Run these commands in your local terminal,
replacing `<name>` with your Codespace name and `<local-file>` with a file on
your machine:

```bash
gh codespace ssh -c <name> -- echo ok
gh codespace cp -c <name> <local-file> remote:/tmp/
gh codespace logs -c <name>
```

This SSH server is needed for those CLI commands, not for connecting through VS
Code desktop, VS Code for the Web, or a local Dev Container.

For a local equivalent, install Docker and the VS Code Dev Containers extension,
open the checkout, and select **Dev Containers: Reopen in Container**.
Docker-in-Docker requires privileged-container support; restrictive hosts may not
permit it. Use only a trusted checkout: setup executes repository scripts and the
development container has passwordless sudo and a privileged Docker daemon.
This is not a production container.

### How Container Setup Works

The container wraps the existing local workflow rather than maintaining a
second installer. The [Dockerfile](.devcontainer/Dockerfile) supplies Ubuntu
bootstrap packages, including the C compiler required by Go's race detector,
Python virtual environments for yamllint, and `bc` for the coverage gate.
These system packages follow Ubuntu security updates instead of exact package
pins; the Dockerfile's scoped Hadolint exception applies only to that install.

Dev Container features provide bootstrap Go, Node.js for the documentation
checks, and Docker-in-Docker. The Go feature's `latest` setting is only a
bootstrap: [post-create.sh](.devcontainer/post-create.sh) selects the exact
toolchain from `.go-version` before installing AICR tools and persists that
selection for terminal commands. It then runs `AUTO_MODE=true make tools-setup`
and `make tools-check`. AICR tool versions still come from `.settings.yaml` and
`go.mod`; update those existing sources rather than adding container-only pins.

Docker-in-Docker avoids mounting a host Docker socket and keeps the optional
Kind cluster and local registry inside the development environment. The daemon
still needs elevated privileges. Cluster creation is deliberately opt-in so
contributors exploring recipes do not pay the startup and resource cost of
running Kubernetes.

Initial creation needs internet access to container registries, Go module
proxies, GitHub releases, and upstream tool download sites. Installing the full
toolset and compiling module-built tools can take several minutes. Go caches
are reused when stopping and restarting the Codespace, but may be lost when
rebuilding the container. Docker images, module caches, and race builds can
consume tens of gigabytes; stop unused Codespaces and delete them when finished
to avoid compute and storage charges.

After pulling tool-pin changes, run `make tools-update` and `make tools-check`.
If `.go-version` or the Dev Container files changed, rebuild the container to
repeat setup. If setup failed because a download was unavailable, retry
`bash .devcontainer/post-create.sh` after resolving the network failure; do not
treat an incomplete setup as ready.

### Generate Artifacts Without GPUs

Run from the repository root. These commands generate configuration for a
target GPU cluster, but do not access or deploy to one:

```bash
go run ./cmd/aicr recipe \
  --service eks --accelerator h100 --os ubuntu \
  --intent training --platform kubeflow \
  --output /tmp/aicr-recipe.yaml

go run ./cmd/aicr bundle \
  --recipe /tmp/aicr-recipe.yaml \
  --output /tmp/aicr-bundle \
  --system-node-selector nodeGroup=system-pool \
  --accelerated-node-selector nodeGroup=customer-gpu \
  --accelerated-node-toleration nvidia.com/gpu=present:NoSchedule
```

Inspect the generated values, manifests, and deployment scripts under
`/tmp/aicr-bundle`; do not run its deployment script without an intended target
cluster. Chart rendering may require access to upstream Helm repositories or OCI
registries, but not GPU hardware. When validating against a saved snapshot, use
`--no-cluster` to avoid deploying validation jobs. Hardware probes, NCCL, and
real GPU conformance checks still require an appropriately provisioned cluster.

### Kind and Tilt in Codespaces

Docker-in-Docker gives Kind its own daemon inside the development container.
This keeps the Kubernetes API endpoint, the registry at `localhost:5001`, and
Tilt's port forwards reachable from the same container, rather than from a
separate host Docker network. The existing two-node Kind configuration is
unchanged. A cluster is not started automatically.

```bash
docker info
make dev-env
# After stopping Tilt with Ctrl-C:
make dev-env-clean
```

The layout is intended to support Kind/Tilt, but a successful run depends on
the Codespaces host's nested-container, cgroup, networking, and resource support;
it is not a GPU environment. If Kind cannot start or builds are killed, inspect
Docker/Kind logs and increase the machine size, or use the cluster-free workflow
above. CPU-only Kind cannot validate a real NVIDIA driver or GPU workload.

Open the **Ports** tab for the forwarded Tilt UI (10350) and AICR API (8080).
Keep both ports at **Private** visibility; this is their only access protection.
Do not set ports 10350 or 8080 to **Public** or **Organization**. Do not forward
the Docker socket, Kubernetes API, or local registry publicly. Codespace
suspension interrupts running processes, so check `docker info` and restart
`make dev-env` after resuming as needed.

An external Kubernetes cluster is also optional: authenticate using your
provider's CLI and an untracked kubeconfig, verify the current context before
deploying, and keep credentials out of the repository and public forwarded
ports. Cloud-provider authentication is not performed during container setup.

### Qualification Requirements

Run `unset GITLAB_TOKEN` then `make qualify` as usual; there is no reduced
Codespaces qualification target. It runs race-enabled coverage, lint and docs
checks, CLI e2e builds, vulnerability scanning, license checks, and compatibility
checks. The standard CLI e2e tests use `--no-cluster`; GPU/UAT lanes are separate.
Qualification needs sufficient RAM/disk, upstream downloads and vulnerability
database access, and Git release tags for the SDK compatibility baseline
(`git fetch --tags` if missing). Use a larger machine if necessary. Codespaces
does not supply GPU capacity, private-registry credentials, or remote-cluster
access, and a passing local qualification does not replace those CI/UAT lanes.

## Prerequisites

### Required Tools

| Tool | Purpose | Installation |
|------|---------|--------------|
| **Go**, the exact version in `.go-version` | Language runtime. `make tools-check` warns on any other version | [golang.org/dl](https://golang.org/dl/). `make tools-setup` installs the pinned version when another Go, 1.21 or newer, is installed |
| **make** | Build automation | Pre-installed on macOS; `apt install make` on Ubuntu/Debian |
| **git** | Version control | Pre-installed on most systems |
| **Docker** | Container builds | [docs.docker.com/get-docker](https://docs.docker.com/get-docker/) |
| **yq** | YAML processing | Installed by `make tools-setup`: the pinned version on Linux, via Homebrew on macOS. `make tools-check` needs it |

### Development Tools (installed by `make tools-setup`)

| Tool | Purpose |
|------|---------|
| golangci-lint | Go linting |
| oasdiff | REST contract breaking-change detection (`make openapi-diff`) |
| yamllint | YAML linting (requires Python/pip) |
| addlicense | License header management |
| grype | Vulnerability scanning |
| ko | Container image building |
| goreleaser | Release automation |
| helm | Kubernetes package manager |
| kind | Local Kubernetes clusters |
| ctlptl | Local cluster + registry management (for Tilt) |
| tilt | Local Kubernetes dev environment with hot reload |
| kubectl | Kubernetes CLI |
| chainsaw | Declarative Kubernetes e2e testing |
| cosign | Artifact signing and attestation |
| helmfile | Declarative Helm release management |

This table is a summary — run `make tools-check` for the full pinned set.

### Linux-Specific Setup

On Ubuntu 24.04+ and other systems using PEP 668, system-wide pip installs are blocked. Use `pipx` for yamllint:

```bash
# Ubuntu/Debian prerequisites
sudo apt-get install -y make git curl pipx gawk
pipx ensurepath
pipx install yamllint
```

The docs checks (`make lint`, `make test`) need gawk: mawk, the default `awk` on Debian and Ubuntu, cannot compile a regex the MDX checker uses. Installing gawk makes `awk` resolve to it, and `make tools-setup` installs it on Debian and Ubuntu.

`make tools-setup` installs yq itself, at the version pinned in `.settings.yaml`, checksum-verified. It keeps a yq that is already on `PATH`, so run `make tools-update` to replace a hand-installed one.

## Development Setup

### Automated Setup (Recommended)

The project pins the Go toolchain in `.go-version`, apidiff and go-licenses in `go.mod`, and every other tool in `.settings.yaml`. Local development and CI read the same pins, which keeps them consistent.

```bash
# Install all required tools (first-time, interactive mode)
make tools-setup

# Or skip prompts for CI/scripts
AUTO_MODE=true make tools-setup

# Upgrade existing tools to the pinned versions
# (run periodically — see "Keeping the toolchain in sync" below)
make tools-update

# Verify installation
make tools-check
```

#### Keeping the toolchain in sync

CI uses the versions pinned in `.settings.yaml`. When Renovate bumps a pinned version (e.g. `golangci-lint`), your local install drifts behind CI until you run `make tools-update`. The most painful symptom is **silent false-negative lint runs locally**: a newer `golangci-lint` may default-enable a check (e.g. tighter `goconst` thresholds) that your older local version doesn't flag, so `make qualify` passes locally and fails in CI on the same code.

Run `make tools-update` after a `git pull` that touches `.settings.yaml` or `.go-version`, or whenever `make tools-check` shows a `⚠` for a lint-sensitive tool.

Example `make tools-check` output:

```
=== Tool Version Check ===

Tool                 Expected        Installed       Status
----                 --------        ---------       ------
go                   <pinned>        <installed>     ✓
golangci-lint        <pinned>        <installed>     ✓
grype                <pinned>        <installed>     ✓
ko                   <pinned>        <installed>     ✓
...

(The go row's expected version comes from `.go-version`, the apidiff and go-licenses rows' from `go.mod`, and every other row's from `.settings.yaml`.)

Legend: ✓ = installed, ⚠ = version mismatch or warning, ✗ = missing
        <os>-binary = built for another OS. Reinstall with 'make tools-update'.
        If it remains, an earlier copy on PATH still runs. Remove that copy.
```

### Version Management

The Go toolchain version is pinned in `.go-version`. The apidiff and go-licenses versions are pinned in `go.mod`, because both are built from this module. Every other tool version is managed in `.settings.yaml`. Together these files are the single source of truth used by:
- `make tools-setup` - Local development setup (first-time install)
- `make tools-update` - Upgrade existing tools to the pinned versions
- `make tools-check` - Version verification
- GitHub Actions CI - Ensures CI uses identical versions

Edit `.go-version` to update Go, run `go get -tool <package>@<version>` to update apidiff or go-licenses, or edit `.settings.yaml` to update any other tool. Changes propagate everywhere automatically.

### Finalize Setup

After installing tools:

```bash
# Format code and tidy dependencies
make tidy

# Run full qualification to ensure setup is correct
make qualify
```

## Project Architecture

### Directory Structure

```
aicr/
├── api/                # OpenAPI spec and artifact schemas
├── cmd/
│   ├── aicr/           # CLI binary
│   ├── aicrd/          # API server binary
│   └── gate/           # Readiness-gate Chainsaw runner
├── demos/              # Guided demos and runbooks (GitHub-only)
├── docs/
│   ├── contributor/    # System design docs (architecture)
│   ├── integrator/     # CI/CD and API integration docs
│   └── user/           # User documentation (CLI)
├── examples/           # Example recipes and templates
├── fern/               # Docs site configuration
├── infra/              # UAT and shared cloud infrastructure
├── kwok/               # KWOK simulated-cluster tests
├── licenses/           # License-text overrides for third-party notices
├── pkg/
│   ├── bundler/        # Bundle generation framework
│   ├── cli/            # CLI commands and flags
│   ├── client/v1/      # aicr.Client SDK facade
│   ├── collector/      # System state collectors
│   ├── component/      # Bundler utilities
│   ├── errors/         # Structured error handling
│   ├── k8s/            # Kubernetes client
│   ├── recipe/         # Recipe resolution engine
│   ├── server/         # HTTP server (aicrd) + REST handlers
│   ├── snapshotter/    # Snapshot orchestration
│   └── validator/      # Constraint evaluation
├── recipes/            # Recipe data: registry, overlays, mixins, components
├── tests/              # E2E and Chainsaw tests
├── tilt/               # Local dev environment
├── tools/              # Development scripts
└── validators/         # Validator checks (built into per-phase container images)
```

Binaries live in `cmd/` (the `aicr` CLI, the `aicrd` API server, and the
readiness-gate runner); business logic and the
collectors, recipe engine, snapshotter, bundler framework, and validator live in
the `pkg/` subdirectories shown above. For per-package responsibilities, the data
flow between them, and component-level design, see the architecture documentation
linked below rather than restating it here.

### Architecture Principle

Business logic lives in `pkg/*` packages. The `pkg/cli` and `pkg/server` packages handle user interaction only — both delegate to the `pkg/client/v1` facade (and the functional packages it composes) so CLI and HTTP surfaces share the same logic.

For detailed architecture documentation, see [docs/contributor/index.md](docs/contributor/index.md).

## Development Workflow

### 1. Create a Branch

```bash
# For new features
git checkout -b feat/add-gpu-collector

# For bug fixes
git checkout -b fix/snapshot-crash-on-empty-gpu

# For documentation
git checkout -b docs/update-contributing-guide
```

### 2. Make Changes

- **Small, focused commits**: Each commit should address one logical change
- **Clear commit messages**: Use imperative mood ("Add feature" not "Added feature")
- **Test as you go**: Write tests alongside your code

### 3. Run Tests

`make test` runs the envtest suites, which start a real kube-apiserver and etcd, and fails when it cannot get them. Install `setup-envtest` at the version `.settings.yaml` pins under `testing_tools.setup_envtest`, and fetch the binaries once:

```bash
go install sigs.k8s.io/controller-runtime/tools/setup-envtest@<version>
setup-envtest use -p path
```

A plain `go test` of a package with envtest suites skips them when `KUBEBUILDER_ASSETS` is not set.

```bash
# Run unit tests with race detector
make test

# Run with coverage threshold enforcement
make test-coverage
```

### 4. Lint Your Code

```bash
# Run all linters (Go, YAML, license headers, agents sync, docs gates, chart-version pins,
# upgrade records, Dynamo runtime image tag)
make lint

# Or run individually for a faster loop (all of these already run as part of `make lint`)
make lint-go      # Go linting only
make lint-yaml    # YAML linting only
make license      # Add/verify license headers (may modify files)

# Docs published to Fern are parsed as MDX; both checks gate the merge
make check-docs-mdx        # fast pattern approximation (no dependencies)
make check-docs-mdx-parse  # real MDX parser, authoritative (needs Node 20+)

# YAML-labelled code blocks throughout docs/ must contain parseable YAML
make check-docs-yaml       # syntax only; partial YAML fragments are valid

# Shell code blocks in docs/ must not use <placeholder>s that bash reads as redirection
make check-docs-shell
```

`check-docs-mdx-parse` warns and skips when Node is unavailable locally, but
hard-fails in CI. See
[Docs MDX Gate](docs/contributor/tests.md#docs-mdx-gate).

`check-docs-yaml` and `check-docs-shell` have the same local-warning and
CI-hard-fail behavior for a missing Node runtime. See
[Docs YAML Fence Gate](docs/contributor/tests.md#docs-yaml-fence-gate) and
[Docs Shell Placeholder Gate](docs/contributor/tests.md#docs-shell-placeholder-gate).

### 5. Run E2E Tests

```bash
# CLI end-to-end tests
make e2e

# With local Kubernetes cluster (requires make dev-env first)
make e2e-tilt

# KWOK simulated cluster tests (no GPU hardware required)
make kwok-test-all                    # All recipes
make kwok-e2e RECIPE=eks-training     # Single recipe
```

### 6. Security Scan

```bash
make scan
```

### 7. Full Qualification

Before submitting a PR, run everything:

```bash
make qualify
```

This runs: `test-coverage` → `lint` → `tuning-check` → `coverage-check` → `e2e` → `scan` → `license-check` → `api-diff` → `openapi-diff`

## Local Kubernetes Development

AICR includes a full local development environment using Kind and Tilt for rapid iteration with hot reload.

### Prerequisites

Ensure these tools are installed (included in `make tools-setup`):

- **kind** - Local Kubernetes clusters
- **ctlptl** - Cluster + registry management for Tilt
- **tilt** - Local dev environment with hot reload
- **ko** - Fast Go container builds

### Quick Start

```bash
# Create cluster and start Tilt (opens browser UI at http://localhost:10350)
make dev-env

# Stop Tilt and delete cluster
make dev-env-clean
```

### Step-by-Step Tilt Workflow

#### 1. Create the Local Cluster

```bash
# Create Kind cluster with local registry
make cluster-create

# Verify cluster is running
make cluster-status
kubectl get nodes
```

This creates:
- A Kind cluster named `kind-aicr`
- A local container registry at `localhost:5001`

#### 2. Start Tilt

```bash
# Start Tilt (opens browser UI automatically)
make tilt-up
```

The Tilt UI at http://localhost:10350 shows:
- Build status for `aicrd`
- Pod logs and status
- Port forward (API and metrics: 8080)

#### 3. Develop with Hot Reload

Tilt watches for changes in `cmd/aicrd/` and `pkg/`. When you save a file:
1. Tilt rebuilds the container using `ko` (fast Go builds)
2. Pushes to the local registry
3. Kubernetes rolls out the new pod
4. Port forwards reconnect automatically

#### 4. Test the API

```bash
# Health check
curl http://localhost:8080/health

# Readiness check
curl http://localhost:8080/ready

# Generate a recipe
curl "http://localhost:8080/v1/recipe?os=ubuntu&service=eks&accelerator=h100&intent=training"

# View metrics
curl http://localhost:8080/metrics
```

#### 5. View Logs

```bash
# Stream logs from Tilt UI, or use kubectl
kubectl logs -f -n aicr deployment/aicrd

# Or view in Tilt UI at http://localhost:10350
```

#### 6. Clean Up

```bash
# Stop Tilt but keep cluster (for quick restart)
make tilt-down

# Full cleanup (removes cluster and registry)
make dev-env-clean
```

### Individual Commands

```bash
# Cluster management
make cluster-create   # Create Kind cluster with registry
make cluster-delete   # Delete cluster and registry
make cluster-status   # Show cluster info

# Tilt management
make tilt-up          # Start Tilt
make tilt-down        # Stop Tilt
make tilt-ci          # Run Tilt in CI mode (no UI)

# Combined targets
make dev-restart      # Restart Tilt without recreating cluster
make dev-reset        # Full reset (tear down and recreate)
```

### Running E2E Tests with Tilt

```bash
# Start the dev environment
make dev-env

# In another terminal, run E2E tests against the Tilt cluster
make e2e-tilt
```

### Testing the API Server Locally (without Kubernetes)

For quick iteration without Kubernetes:

```bash
# Start API server in debug mode
make server

# In another terminal, test endpoints
curl http://localhost:8080/health
curl http://localhost:8080/ready
curl "http://localhost:8080/v1/recipe?os=ubuntu&service=eks&accelerator=h100&intent=training"
```

### Tilt Architecture

```
┌─────────────────────────────────────────────────────────┐
│                    Developer Machine                    │
├─────────────────────────────────────────────────────────┤
│  ┌─────────┐    ┌──────────┐    ┌───────────────────┐   │
│  │  Tilt   │───▶│    ko    │───▶│ localhost:5001    │   │
│  │ (watch) │    │ (build)  │    │ (local registry)  │   │
│  └─────────┘    └──────────┘    └─────────┬─────────┘   │
│       │                                   │             │
│       │         ┌─────────────────────────┘             │
│       ▼         ▼                                       │
│  ┌─────────────────────────────────────────────────┐    │
│  │              Kind Cluster (kind-aicr)           │    │
│  │  ┌─────────────────────────────────────────┐    │    │
│  │  │           Namespace: aicr               │    │    │
│  │  │  ┌─────────────┐  ┌─────────────────┐   │    │    │
│  │  │  │   aicrd     │  │    Service      │   │    │    │
│  │  │  │ Deployment  │◀─│  (ClusterIP)    │   │    │    │
│  │  │  └─────────────┘  └─────────────────┘   │    │    │
│  │  └─────────────────────────────────────────┘    │    │
│  └─────────────────────────────────────────────────┘    │
│       │                                                 │
│       │ Port Forwards                                   │
│       ▼                                                 │
│  localhost:8080 (API and /metrics)                      │
└─────────────────────────────────────────────────────────┘
```

## KWOK Simulated Cluster Testing

KWOK (Kubernetes WithOut Kubelet) tests recipe configurations and bundle scheduling without GPU hardware.

```bash
make kwok-test-all                      # Test all recipes (serial, shared cluster)
make kwok-e2e RECIPE=gb200-eks-training # Test single recipe
```

Recipes with `spec.criteria.service` defined are auto-discovered. KWOK validates scheduling (node selectors, tolerations, resource requests) but not runtime behavior (no container execution or GPU functionality).

For the deployer matrix (Argo CD and Flux, OCI and Git source lanes), see [Deployer Coverage Matrix](docs/contributor/tests.md#deployer-coverage-matrix).

| Command | Description |
|---------|-------------|
| `make kwok-test-all` | Test all recipes in shared cluster (serial) |
| `make kwok-e2e RECIPE=<name>` | Full e2e: cluster, nodes, validate |
| `make kwok-test-deployer RECIPE=<name> DEPLOYER=<name>` | Validate single recipe under a specific deployer (`helm`, `argocd-oci`, `argocd-helm-oci`, `argocd-git`, `flux-oci`, `flux-git`) |
| `make kwok-test RECIPE=<name>` | Validate bundle scheduling on an existing KWOK cluster |
| `make kwok-cluster` | Create Kind cluster with KWOK |
| `make kwok-nodes RECIPE=<name>` | Create KWOK nodes from a recipe overlay |
| `make kwok-nodes-delete` | Delete all KWOK-simulated nodes |
| `make kwok-status` | Show cluster and node status |
| `make kwok-cluster-delete` | Delete cluster |

See [kwok/README.md](kwok/README.md) for adding recipes, profiles, and troubleshooting.

## Make Targets Reference

### Quality & Testing

| Target | Description |
|--------|-------------|
| `make qualify` | Full qualification (test-coverage, lint, tuning-check, coverage-check, e2e, scan, license-check, api-diff, openapi-diff) |
| `make test` | Unit tests with race detector and coverage |
| `make test-coverage` | Tests with coverage threshold (from `.settings.yaml` `quality.coverage_threshold`) |
| `make lint` | Lint Go and YAML; verify license headers, agents sync, docs gates, chart-version pins, upgrade records, runner labels (no floating `ubuntu-latest`), and the Dynamo runtime image tag |
| `make lint-go` | Go linting only |
| `make lint-yaml` | YAML linting only |
| `make e2e` | CLI end-to-end tests |
| `make e2e-tilt` | E2E tests with Tilt cluster |
| `make scan` | Vulnerability scan with grype |
| `make bench` | Run benchmarks |
| `make kwok-test-all` | Test all recipes with KWOK (serial, shared cluster) |
| `make kwok-e2e RECIPE=<name>` | Test single recipe with KWOK (e.g., gb200-eks-training) |
| `make check-health COMPONENT=<name>` | Run chainsaw health check directly against Kind cluster |
| `make check-health-all` | Run chainsaw health checks for every registry-linked component against Kind cluster (opt-in-only checks like `nvsentinel-observability` run via `check-health COMPONENT=<name>`) |
| `make validate-local RECIPE=<path>` | Build validator image, load into Kind, run deployment validation |

### Build & Release

| Target | Description |
|--------|-------------|
| `make build` | Build binaries for current OS/arch |
| `make image` | Build and push aicr container image (Ko) |
| `make image-validators` | Build and push per-phase validator images (Docker) |
| `make release` | Full release with goreleaser (CLI binaries plus the `aicr` and `aicrd` images; validator and `aicr-gate` images are built by `.github/workflows/on-tag.yaml`) |
| `make bump-major` | Bump major version (1.2.3 → 2.0.0) |
| `make bump-minor` | Bump minor version (1.2.3 → 1.3.0) |
| `make bump-patch` | Bump patch version (1.2.3 → 1.2.4) |
| `make bump-rc` | Tag RC pre-release (v1.2.3 → v1.3.0-rc1 → v1.3.0-rc2) |
| `make bump-promote TAG=<rc-tag>` | Promote a pre-release to stable on the same SHA |

### Binary Attestation

Release binaries are attested with SLSA Build Provenance v1 via a GoReleaser build
hook that calls `cosign attest-blob`. The hook is guarded by the `$SLSA_PREDICATE`
environment variable — it only runs when a workflow explicitly generates the predicate.
Local `make build` is unaffected.

To produce attested binaries without a release tag, use the **Build Attested Binaries**
workflow (`.github/workflows/build-attested.yaml`) from the Actions tab. It runs
`goreleaser release --snapshot` with cosign and uploads tar.gz archives as artifacts.

#### Bundle Attestation

`aicr bundle` can attest bundles using Sigstore keyless OIDC signing (opt-in via `--attest`):

- **GitHub Actions**: Uses the ambient OIDC token automatically (requires `id-token: write`)
- **Local**: Opens a browser for Sigstore OIDC authentication (GitHub, Google, or Microsoft)
- **Opt-in**: Use `--attest` to enable signing (not required for local development)

Verify a bundle with `aicr verify <dir>`. Update the trusted root cache with
`aicr trust update` (run automatically by the install script).

### Local Development

| Target | Description |
|--------|-------------|
| `make dev-env` | Create cluster and start Tilt |
| `make dev-env-clean` | Stop Tilt and delete cluster |
| `make dev-restart` | Restart Tilt without recreating cluster |
| `make dev-reset` | Full reset (tear down and recreate) |
| `make server` | Start local API server with debug logging |
| `make cluster-create` | Create Kind cluster with registry |
| `make cluster-delete` | Delete Kind cluster and registry |
| `make cluster-status` | Show cluster and registry status |

### Code Maintenance

| Target | Description |
|--------|-------------|
| `make tidy` | Format code and tidy dependencies |
| `make notices` | Generate `THIRD_PARTY_NOTICES.md` (untracked; `make release` runs it) |
| `make fmt-check` | Check code formatting (CI-friendly) |
| `make upgrade` | Upgrade all dependencies |
| `make generate` | Run go generate |
| `make license` | Add/verify license headers |
| `make license-check` | Verify license allowlist compliance (verify-only, CI-friendly) |

### Tools

| Target | Description |
|--------|-------------|
| `make tools-check` | Check tools and compare versions |
| `make tools-setup` | Install all development tools (first-time) |
| `make tools-update` | Upgrade existing tools to the pinned versions |

### Utilities

| Target | Description |
|--------|-------------|
| `make info` | Print project info (version, commit, tools) |
| `make docs` | Serve Go documentation on localhost:6060 |
| `make clean` | Clean build artifacts |
| `make clean-all` | Deep clean including module cache |
| `make cleanup` | Clean up AICR Kubernetes resources |
| `make help` | Show all available targets |

## Debugging

### Common Issues

| Issue | Solution |
|-------|----------|
| `make tools-check` shows a Go version mismatch | Run `make tools-setup` or `make tools-update`. Either installs the version in `.go-version`. This needs Go 1.21 or newer, the first release that reads `GOTOOLCHAIN`. With an older Go, install the pinned version from [go.dev/dl](https://go.dev/dl/) first. Go downloads that toolchain, and setup then sets `go env -w GOTOOLCHAIN=go$(cat .go-version)+auto`. That setting is per user and applies to every module you build. `+auto` still lets a module whose `go.mod` needs a newer Go download it, and setup leaves `+auto` off when your previous setting did not allow that (`local`, `path`, a fixed version, or a `+path` form). A `path` or `+path` setting cannot be kept, because Go would look for the downloaded toolchain only on your `PATH`, so a module of yours that switched to a newer Go on `PATH` no longer does. The setting keeps selecting that version, even over a newer Go you install later, until you change it, and `go env GOTOOLCHAIN` shows it. Either target writes the setting only when the Go that runs in this repository is not the pin. When it already is, setup changes nothing. That happens when you installed the pinned Go yourself, and when the setting ends in `+auto` and `go.mod` already requires the new version, in which case your other modules keep the older setting. Setup prints the command that puts back the setting from before that run, which after an earlier setup run is the version that run selected. `GOTOOLCHAIN=local go env -u GOTOOLCHAIN` removes the setting and returns to Go's default. A `GOTOOLCHAIN` exported in your shell overrides the setting, and `make tools-check` does not see that export, so remove it from your shell first |
| `make tools-check` shows a version mismatch for another tool | Run `make tools-update` to upgrade tools to the pinned versions |
| `make qualify` passes locally but lint fails in CI | Local toolchain has drifted behind CI; run `make tools-update` and re-run `make qualify` |
| `make scan` fails locally on a `stdlib` advisory for a Go version other than the one in `.go-version`, or on a module version that `go.mod` does not require | A stale Go binary sits in the checkout outside the `exclude` list of `.grype.yaml`, so list every Go binary with the Go and module versions it was built with by running `go version -m .` from the repository root, and move the stale one out of the checkout |
| Tests fail with race conditions | Ensure `context.Done()` is checked in loops |
| Linter errors about `errors.Is()` | Use `errors.Is()` instead of `==` for error comparison |
| Build failures | Run `make tidy` to update dependencies |
| K8s connection fails | Check `~/.kube/config` or `KUBECONFIG` env |

### Redeploying on Driver-Managed Clusters

On clusters where gpu-operator installs the NVIDIA kernel driver
(`driver.enabled: true` — e.g. EKS; GKE COS is host-managed and unaffected),
running `make cleanup` (`tools/cleanup`) can leave the `nvidia_uvm` kernel
module wedged mid-unload on GPU nodes. The symptom appears on the *next*
install: the driver validation init container crashes
(`Init:CrashLoopBackOff`, logs show `failed to create device node
nvidia-uvm`). The cleanup tool detects driver-managed mode (via the
`nvidia-driver-daemonset` or `driver.enabled` in the release values) and
prints this guidance; the fix is to reboot the GPU nodes before reinstalling:

```bash
NODE="my-gpu-node"                 # replace with a GPU node; repeat for each one
INSTANCE_ID="i-0123456789abcdef0"  # replace with the instance ID at the end of its .spec.providerID

kubectl cordon "${NODE}"
# reboot the instances, e.g. on EKS:
aws ec2 reboot-instances --instance-ids "${INSTANCE_ID}"
# wait for the nodes to report Ready, then
kubectl uncordon "${NODE}"
```

### Excluding Out-of-Band Installs from Cleanup

On shared or bring-up clusters, a registry component may be deliberately
installed and owned outside AICR (for example, nodewright/skyhook installed
out-of-band by the platform team, with the AICR recipe intentionally excluding
it). Stock `tools/cleanup` would otherwise destroy such an install three ways:
the Helm uninstall in its namespace, the CRD group match, and the namespace
deletion. Fence it out of all three phases:

```bash
go run ./tools/cleanup --exclude-ns skyhook --exclude-crd skyhook.nvidia.com,nodewright.nvidia.com
```

Both flags are repeatable and accept comma-separated values. `--exclude-ns`
protects a namespace from Helm uninstall and namespace deletion; `--exclude-crd`
protects CRDs whose name contains the given match from deletion. It is applied
*after* group matching, so it can fence out a group AICR otherwise owns
(`skyhook.nvidia.com`, and its v0.18.0 rename `nodewright.nvidia.com`). Run
with `--dry-run` first to confirm what will and will not be removed. A dry run
also reports when phase 1 would remove the conversion webhook of a CRD
`--exclude-crd` keeps, which skips namespace deletion (see below).

Phase 3 only deletes CRDs whose API group exactly matches a group AICR
components install (`aicrCRDGroups` in `tools/cleanup/cleaner.go`). An unrelated
`*.nvidia.com` group, such as a third-party harness, is never matched and needs
no `--exclude-crd`.

Some namespaces are kept without any flag:

- A namespace holding a Helm release AICR does not own (see below). Phase 1
  skips that release, and phase 4 keeps its namespace so the release can still
  be removed with `helm uninstall`.
- A namespace holding an AICR release that Flux's helm-controller manages.
  Phase 1 skips it, because helm-controller reinstalls a release removed
  behind its back. Delete the `HelmRelease` in the Flux namespace
  (`flux-system` by default) instead, which uninstalls it.
- `openshift-nfd` and `cert-manager-operator`, unless phase 1 finds an AICR
  release in them that is not in `uninstalled` status. On OpenShift the
  platform team often installs these operators through OperatorHub. The list
  is `sharedNamespaces` in `tools/cleanup/namespaces.go`.
- Every phase 4 namespace, when helm is not installed, or when `helm list`
  fails under `--dry-run`. Without the release list, cleanup cannot tell which
  namespaces hold releases it would orphan.
- A namespace, `aicr-validation` included, holding an AICR release whose
  `helm uninstall` failed and whose record may remain. Deleting the namespace
  would delete the record, and the next run would delete the release's CRDs.
  See [When Cleanup Ends Incomplete](#when-cleanup-ends-incomplete) below.

`--keep-namespaces` keeps `aicr-validation` too, but still deletes what
`aicr validate` left there: the validator Jobs and ConfigMaps, and the snapshot
agent's Job, ServiceAccount, Role and RoleBinding. The snapshot agent's
staging ConfigMap (`aicr-agent-snapshot-<runID>`) is left in place.

### When Cleanup Stops Before Changing the Cluster

The exit codes in this section and below are those of a built `tools/cleanup`
binary (`go build -o cleanup ./tools/cleanup`). `make cleanup` runs it with
`go run`, which exits 1 for any non-zero exit of the program, and make then
exits 2.

Deleting the CRDs of a release that is still installed leaves the release
unremovable, since helm can no longer map its custom resources. So cleanup
stops, before its confirmation prompt and before any change, and exits
non-zero, in these cases:

- `helm list` fails. Any failure is retried a few times first. When the last
  attempt timed out on the client side, cleanup exits with the timeout exit
  code (5); any other failure, an unreachable or erroring API server
  included, exits with the internal error code (8). Retry once the cluster
  responds.
- helm is not installed, and the cluster holds AICR Helm release records:
  those of AICR components or carrying the AICR stamp, in AICR namespaces,
  not excluded, not managed by Flux, and not in `uninstalled` status (records
  `helm uninstall --keep-history` leaves are skipped). A release cleanup would
  hold in those namespaces stops it too, whatever its status, since its
  status is never read. The error counts the AICR releases and the releases
  AICR may have installed separately, and names a few of each.
  Install helm and retry. A cluster with no such records, such as one
  deployed with Argo CD, is cleaned as before. The check always covers
  `aicr-validation`, which phase 2 deletes. With `--bundle`, it also covers
  the registry's namespaces outside the bundle, since phase 3 deletes CRDs
  cluster-wide.
- helm is not installed, and cleanup cannot read the release records.
- helm is installed, and cleanup holds a release, whatever the keep flags.
  It exits with the invalid-input exit code (2) and names a few of the held
  releases; the warnings before it name each one. See
  [Releases Cleanup Holds](#releases-cleanup-holds).
- helm is installed, and reading the installed Helm releases under the helm
  or flux naming fails, since the read may have missed a release cleanup must
  hold. A transient failure clears on retry. Otherwise grant the identity
  cluster-wide `list` on Secrets and ConfigMaps, or repair or remove the
  damaged release record the error names, in whichever namespace it is. A
  failed Argo CD read reads Applications, not Helm release records, so it does
  not stop cleanup, but without `--bundle` it leaves the run incomplete.

`--dry-run` never stops. It warns about each of these and goes on.

### How Cleanup Decides Which Releases AICR Owns

Phase 1 uninstalls a Helm release only when AICR owns it. Without `--bundle`,
a release is owned when any of these recognizes it:

- The installed-component inventory (`pkg/inventory`), read once per naming
  scheme. Helm, helmfile, Terraform and Fleet releases carry the component
  name. Flux releases are named `<targetNamespace>-<component>` and are
  recognized but left to helm-controller. Argo CD Applications are not Helm
  releases, so cleanup only warns that Argo CD re-syncs what it removes.
  Delete the Applications or their parent Application first.
- The AICR stamp (`aicr.run/generated-by`) on a Helm release, for
  releases no component name matches, such as an injected manifest folder.
- The registry's release names, plus the few retired components in
  `legacyComponents` (`tools/cleanup/helm.go`), which predate the stamp. Under
  `--dry-run`, this is also the fallback when an inventory read fails.

### Releases Cleanup Holds

A release with records under both helm storage drivers (Secret and
ConfigMap) that none of the checks above recognizes is held, for example a
`--data` custom component installed again after a `HELM_DRIVER` switch. The
release reader never decodes such a release, so its stamp is unread, and
cleanup cannot tell whether AICR installed it. Cleanup stops before its
confirmation prompt and changes nothing. Going on could delete CRDs the held
release uses, and with them its custom resources, and helm may then be unable
to uninstall it.
No keep flag prevents that: `--keep-crds` skips phase 3, but phase 1's
`helm uninstall` still deletes each CRD that a chart templates without a
`helm.sh/resource-policy` annotation, such as those of
`prometheus-operator-crds`.

Only releases in AICR namespaces, `aicr-validation` included, and outside
`--exclude-ns` namespaces are held. `--bundle` holds them too. It owns only the
bundle's releases, so there a release is held unless the bundle installed it or
the inventory attributes it to a component. An attributed release outside the
bundle is like any other component release there: phase 3 deletes its CRDs (see
[Limiting Cleanup to One Bundle](#limiting-cleanup-to-one-bundle)).

To find out whether cleanup can recognize a held release as AICR's, reconcile
its records to the storage driver AICR's other releases use and set
`HELM_DRIVER` to match it (`secret` or `configmap`). Phase 1 uninstalls only
the releases `helm list` returns, and it returns only those under that driver.
Then run `--dry-run` without `--bundle` and check that it selects every other
AICR release for uninstall too, except those Flux manages. One it does not list
may be stored under the other driver. Cleanup would leave that release
installed but delete the AICR CRDs it uses and its namespace, so reconcile it to
the same driver first.

The dry run does one of two things with the held release, unless it is in
`aicr-validation`:

- It selects the release for uninstall: AICR installed it. Without `--bundle`,
  cleanup removes it.
- It skips the release as one AICR does not own: cleanup found no sign that
  AICR installed it. AICR may still have: a `--data` component installed
  straight from its upstream chart, or by an AICR version that predates the
  stamp, carries none. Cleanup no longer holds the release either, so it would
  delete the AICR CRDs the release uses. If you know that AICR installed it,
  remove it with `helm uninstall` before cleanup. Otherwise keep it as below.

Phase 1 passes over `aicr-validation` without a log line, so a release there
gets neither result, and phase 2 deletes that namespace with the release's
record in it. Remove such a release with `helm uninstall` before cleanup, or
keep it as below.

`--bundle` never uninstalls a release outside the bundle. It no longer holds
the release once its records are reconciled, so there too, keep one you still
need as below.

To keep a release, held or not, and the CRDs it uses, run with
`--exclude-ns <namespace> --keep-crds`. `--keep-crds` does not stop
`helm uninstall` from deleting a CRD, so also exclude the namespace of the
release that installed each CRD it uses, unless that release's stored manifest
gives the CRD a `helm.sh/resource-policy` annotation. This prints that
namespace and the release, or `<none>` when helm did not template the CRD:

```shell
kubectl get crd <name> -o custom-columns='NAMESPACE:.metadata.annotations.meta\.helm\.sh/release-namespace,RELEASE:.metadata.annotations.meta\.helm\.sh/release-name'
```

Look for the annotation under the CRD in the output of
`helm get manifest <release> -n <namespace>`. Helm does not read it from the
live CRD, so one added there with `kubectl annotate` does not count.

See [#4462](https://github.com/NVIDIA/aicr/issues/4462).

### Limiting Cleanup to One Bundle

```bash
go run ./tools/cleanup --bundle ./bundles --dry-run
```

`--bundle` reads the release index in the bundle's `bundle-info.yaml`
(`layout.releases`). Phase 1 uninstalls only those releases, matched by name
and namespace. Phase 4 deletes only the namespaces those releases install
into, so namespaces no bundle names, such as `gang-scheduling-test`, are left
alone. A directory with no `bundle-info.yaml` is an error, so pass the root
of a `--split` bundle set, not one of its class directories. For a bundle
that predates the index, omit `--bundle`. An Argo CD bundle installs Applications, not
Helm releases, so phase 1 uninstalls nothing and cleanup warns to delete the
Applications first. `--bundle` does not limit phase 3, which still deletes
CRDs in AICR's API groups cluster-wide, and with them every custom resource
of those kinds. On a cluster shared with another tenant, add `--keep-crds`.

### Workloads That Outlive Their Operator

A user workload can hold objects of an AICR CRD in a namespace AICR does not
own, for example a `DynamoGraphDeployment` or Grove `PodClique` in a serving
namespace. Phase 1 uninstalls the operator that serves the CRD's conversion
webhook and removes its finalizers, so deleting the CRD in phase 3 would hang:

- the instances keep finalizers nothing will remove, so the CRD stays
  `Terminating` and the next install of that operator fails on it;
- every list of the kind fails on the dead webhook, so an AICR namespace that
  phase 4 deletes stays `Terminating` with `NamespaceDeletionContentFailure`,
  even when it is empty.

Phase 3 therefore sets a webhook-converted CRD's conversion strategy to `None`
before deleting it. After a short wait, for each CRD still `Terminating`, it
clears the finalizers of the instances its deletion has already marked, except
in `--exclude-ns` namespaces. Those objects are already being deleted with the
CRD.

A CRD that phase 3 keeps changes neither, since it must keep its webhook for
the reinstalled operator. Phase 3 keeps every AICR CRD under `--keep-crds` or
for a release that may still be installed; otherwise it keeps the CRDs
`--exclude-crd` matches. Cleanup checks the webhook of each kept CRD and
warns about each whose Service is gone: deleting any namespace hangs until its
operator is reinstalled, so namespace deletion is skipped (see
[When Cleanup Ends Incomplete](#when-cleanup-ends-incomplete)). Reinstall the
operator before deleting namespaces, or run with `--keep-namespaces` as well.

Cleanup also warns before the prompt about each kept CRD whose webhook Service
a `helm uninstall` in phase 1 will delete: the Service carries the
`meta.helm.sh/release-name` and `meta.helm.sh/release-namespace` annotations of
a release phase 1 uninstalls, and that release's stored manifest has it with no
`helm.sh/resource-policy` annotation. That Service is gone once phase 1 runs,
and deleting any namespace then hangs until its operator is reinstalled. It
warns under `--keep-namespaces` too, since a namespace deleted after cleanup
hangs just the same. A `--dry-run`, which uninstalls nothing, treats that
Service as gone too, so it reports the dead webhook, and without
`--keep-namespaces` the skipped namespace deletion, that the real run will
have. Any other Service is checked as it is found. In the stored manifest, a
`helm.sh/resource-policy` of `keep`, `Keep`, `delete` or an empty value all
leave the object in place, while the annotation on the live object changes
nothing. If a Service's live Helm label or annotations were changed after the
install, Helm versions differ on whether they delete it, so the warning can be
wrong. When cleanup cannot read a release's manifest, it warns that it cannot
make this prediction. No warning is given for a kept CRD that phase 1 deletes
in the same way, since such a CRD normally goes with its release. Its deletion
can stall, though: the same uninstall deletes the
operator and the Service, and the CRD stays `Terminating` while an instance
keeps that operator's finalizer. Phase 1 then reports `helm uninstall failed`
for that release: `helm uninstall --wait` waits for the CRD to be gone and
gives up after 2 minutes, though Helm still purges the release record. The
check after phase 1 lists the `Terminating` CRD with its dead webhook, says
reinstalling the operator does not recover it, and skips namespace deletion.
Neither the warning before the prompt nor a `--dry-run` reports any of this.
A reinstall leaves the CRD `Terminating`: an install that waits fails, and one
that does not loses the CRD again once its instances are gone. To finish the
deletion, first make sure nothing depends on any instance of that CRD, in any
namespace, `--exclude-ns` ones included: the CRD's deletion removes them all.
Then set its conversion strategy to `None` and remove its webhook in the same
update, which the API server requires, as phase 3 does:

```shell
kubectl patch crd <name> --type merge -p '{"spec":{"conversion":{"strategy":"None","webhook":null}}}'
```

Once the API server can read the instances, it deletes each one without a
finalizer at once and marks the rest. Remove the finalizers of the marked ones
yourself. This touches no other CRD. Without the conversion change, an
instance stored at a version other than the storage version cannot be read,
so the API server deletes and marks none of them. Or re-run cleanup without what
kept the CRD: phase 3 then sets its conversion strategy to `None` and clears
the finalizers of its marked instances outside `--exclude-ns` namespaces. That
run also removes what the dropped flag protected. Without `--keep-crds`, phase
3 deletes every CRD in AICR's groups cluster-wide, with all their instances.
Without an `--exclude-crd` pattern, it deletes every CRD the pattern matched.
Without an `--exclude-ns` namespace, phases 1 and 4 uninstall AICR's releases
there and delete that namespace; an instance in a namespace still excluded keeps
holding the CRD. Phase 3 clears finalizers once, 10 seconds after its delete,
and only of instances the API server has marked by then. The API server marks
them only once it can list them, which takes the conversion strategy phase 3
has just set when instances are stored at a version other than the storage
version, so the marking can come later. If the CRD is still `Terminating`
after the re-run, re-run cleanup again.

### When Cleanup Ends Incomplete

Cleanup ends by checking once more for every CRD and namespace it tried to
delete, `aicr-validation` included, and for each CRD whose delete call failed,
since the API server may have accepted it. It names each object left:

- still `Terminating`, with the namespace's deletion-failure condition;
- not marked for deletion, when the object has no deletion timestamp: RBAC
  or admission refused the delete, the delete failed before it was applied
  (for example on a timeout), cleanup never sent it because reading the
  object first failed, or a controller recreated the object after it was
  deleted;
- not confirmed gone, when it cannot read the object.

A failed `helm uninstall` does not stop cleanup. Cleanup runs helm uninstall
with `--debug`, since helm prints the cause of a failure only then. The
warning carries the end of helm's stderr before the `Error:` line, each line
prefixed with `helm|` so it is not mistaken for cleanup's own output.

Right after phase 1, cleanup lists the releases again. If a release whose
uninstall failed still has its record, as after a failed pre-delete hook, or
the list fails, cleanup keeps every CRD and the namespace holding that
release, `aicr-validation` included, and names the releases. The namespace is
kept under `--keep-crds` too. In `aicr-validation`, phase 2 still removes the
`aicr validate` objects, which never include a release's Secret. Deleting the
namespace would delete the release record, so the next run would no longer see
the release and would delete the CRDs. A release whose record helm removed
despite the failure blocks neither.

A list that fails skips its step but does not stop cleanup, which goes on
through the later phases. This covers listing CRDs (phase 3 deletes none),
each validator artifact sweep, and listing namespaces to find the per-run
`gang-scheduling-test-*` namespaces conformance checks leave behind. A
validator artifact whose delete fails counts the same way. So does a failed
read of the Argo CD Applications, since cleanup then cannot warn about the
ones that re-sync what it removes. When a CRD that phase 3 keeps
converts through a webhook whose Service is gone, namespace deletion is
skipped too, since it would hang until the operator is reinstalled. That holds
for every kept CRD, whether `--keep-crds`, `--exclude-crd` or a release whose
uninstall failed kept it. Phase 2 then keeps `aicr-validation` for the same
reason, and still removes the `aicr validate` objects in it. Phases 2 and 4 also keep a
namespace serving a kept CRD's live conversion webhook, since deleting it
leaves the webhook dead. A Service in a namespace already being deleted counts
as gone, since it goes with the namespace. When cleanup cannot check the
webhooks, because the CRDs cannot be listed or a webhook Service or its
namespace cannot be read, phase 2 keeps `aicr-validation` and namespace
deletion is skipped. Each skipped step is
named with the namespace it ran in, when it has one, and the error that
caused it.

When any uninstall failed, any object is left, or any step was skipped,
cleanup finishes with "AICR cleanup incomplete" instead of
"AICR cleanup complete". It then exits non-zero, with an error naming the
failed releases, those whose CRDs and namespaces were kept, the objects left
in each state, and each skipped step with its reason. `--dry-run` changes
nothing, so it never fails this way.

### Debugging Tests

```bash
# Run specific test with verbose output
go test -v ./pkg/recipe/... -run TestSpecificFunction

# Run tests with race detector (already included in make test)
go test -race ./...

# Generate coverage report
go test -coverprofile=coverage.out ./...
go tool cover -html=coverage.out
```

### Debugging the API Server

```bash
# Start with debug logging
AICR_LOG_LEVEL=debug go run cmd/aicrd/main.go

# Or use make target
make server
```

### Debugging Tilt Issues

```bash
# Check cluster status
make cluster-status

# View Tilt logs
tilt logs -f

# Reset everything
make dev-reset
```

## Local Health Check Validation

Health checks are Chainsaw test YAMLs in `recipes/checks/<component>/health-check.yaml` that assert component health (deployments exist, pods are running). Two workflows let you validate these locally without a release build.

### Prerequisites

- Kind cluster running: `make dev-env` (or `make cluster-create` for cluster only)
- Component deployed to the cluster (the health check asserts against live resources)
- Chainsaw installed: `make tools-setup` (or `make tools-check` to verify)

### Quick Check (Direct Chainsaw)

Runs chainsaw directly against the Kind cluster. Fast (~5s), validates YAML syntax and assertions.

```bash
# Run health check for a single component
make check-health COMPONENT=nvsentinel

# Run health checks for every registry-linked component
# (opt-in-only checks are excluded; run those with check-health COMPONENT=<name>)
make check-health-all

# List available components
make check-health
```

**When to use:** Iterating on health check YAML — writing new checks or modifying existing ones. This validates your Chainsaw assertions work against the live cluster.

### Full Pipeline Validation

Builds the validator image, loads it into Kind, and runs the real validation pipeline (Job creation, RBAC, ConfigMap mounts, chainsaw execution inside the container).

```bash
# Build validator image and run deployment validation
make validate-local RECIPE=path/to/recipe.yaml

# With custom image tag
make validate-local RECIPE=recipe.yaml IMAGE_TAG=dev
```

**When to use:** Before pushing changes, to confirm health checks work through the full validator pipeline — not just the chainsaw assertions but the entire Job-based execution.

### Workflow for New Health Checks

1. **Create the check file:**

   ```bash
   mkdir -p recipes/checks/my-component/
   ```

   Create `recipes/checks/my-component/health-check.yaml`:

   ```yaml
   apiVersion: chainsaw.kyverno.io/v1alpha1
   kind: Test
   metadata:
     name: my-component-health-check
   spec:
     timeouts:
       assert: 5m
     steps:
       - name: validate-deployment-exists
         try:
           - assert:
               resource:
                 apiVersion: apps/v1
                 kind: Deployment
                 metadata:
                   name: my-component
                   namespace: my-namespace
                 status:
                   (availableReplicas > `0`): true
       - name: validate-all-pods-healthy
         try:
           - error:
               resource:
                 apiVersion: v1
                 kind: Pod
                 metadata:
                   namespace: my-namespace
                 status:
                   phase: Pending
           - error:
               resource:
                 apiVersion: v1
                 kind: Pod
                 metadata:
                   namespace: my-namespace
                 status:
                   phase: Failed
           - error:
               resource:
                 apiVersion: v1
                 kind: Pod
                 metadata:
                   namespace: my-namespace
                 status:
                   phase: Unknown
   ```

2. **Register in registry:**

   Add to `recipes/registry.yaml` on the component entry:

   ```yaml
   healthCheck:
     assertFile: checks/my-component/health-check.yaml
   ```

3. **Deploy component to Kind cluster:**

   ```bash
   make dev-env  # if not already running
   helm install my-component <chart> -n my-namespace --create-namespace
   ```

4. **Iterate with quick check:**

   ```bash
   make check-health COMPONENT=my-component
   # Edit health-check.yaml, re-run, repeat
   ```

5. **Verify full pipeline:**

   ```bash
   make validate-local RECIPE=path/to/recipe.yaml
   ```

6. **Run qualify before pushing:**

   ```bash
   make qualify
   ```

## Testing a New Component

The component test harness validates that a component deploys and passes its
health check in an isolated Kind cluster. No GPU hardware required for most
components.

### Quick Start

```bash
# Build aicr, then test your component
make build
make component-test COMPONENT=cert-manager
```

The harness auto-detects the test tier (`scheduling`, `deploy`, or `gpu-aware`),
creates a Kind cluster, deploys the component, and runs its health check.

### Available Targets

```bash
make component-test COMPONENT=cert-manager              # Full end-to-end test
make component-detect COMPONENT=cert-manager            # Show detected tier
make component-cluster                            # Create/reuse cluster
make component-deploy COMPONENT=cert-manager            # Deploy only
make component-health COMPONENT=cert-manager            # Health check only
make component-cleanup COMPONENT=cert-manager           # Uninstall component
```

### Debugging

```bash
# Keep cluster for inspection
KEEP_CLUSTER=true make component-test COMPONENT=cert-manager

# Inspect and re-run
kubectl -n cert-manager get pods
make component-health COMPONENT=cert-manager
```

See [tools/component-test/README.md](tools/component-test/README.md) for full
environment variable reference and troubleshooting.

## Validator Development

For detailed information on adding validation checks and constraint validators, see:

**[docs/contributor/validator.md](docs/contributor/validator.md)**

This comprehensive guide covers:
- Declarative constraints and the constraint evaluation algorithm
- Quick start for adding a container-per-validator check
- The container contract and the `validators.Context` API
- Component validations (bundle-time)
- Chainsaw health checks
- Testing checklist and common pitfalls

## Additional Resources

### Project Documentation
- [Architecture Overview](docs/contributor/index.md) - System design and components
- [CLI Architecture](docs/contributor/cli.md) - CLI command structure
- [Data Architecture](docs/contributor/recipe.md) - Recipe data model
- [Components](docs/contributor/component.md) - Adding components to the registry

### External Resources
- [Go Documentation](https://golang.org/doc/)
- [Effective Go](https://golang.org/doc/effective_go.html)
- [Go Code Review Comments](https://github.com/golang/go/wiki/CodeReviewComments)
- [urfave/cli Documentation](https://cli.urfave.org/)
