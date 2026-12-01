# Installation Guide

This guide describes how to install the AI Cluster Runtime (AICR) CLI tool (`aicr`) on Linux, macOS, or Windows.

**What is AICR**: AI Cluster Runtime (AICR) is an open source project created by NVIDIA. It provides a common workflow for discovering cluster capabilities, selecting a recipe, generating deployment artifacts, and validating AI infrastructure on Kubernetes. See [README](https://github.com/NVIDIA/aicr#readme) for project overview.

This guide installs the CLI. To run AICR continuously inside a cluster instead, see the [AICR Operator](../operator/index.md). The operator is in Preview: its API may change, and no hardware profile is qualified for it yet.

## Prerequisites

- **Operating System**: Linux, macOS, or Windows (via WSL)
- **Kubernetes Cluster** (optional): For agent deployment or bundle generation testing
- **GPU Hardware** (optional): Generating recipes and bundles needs no GPU. Snapshotting or validating a GPU cluster needs that cluster's GPU nodes; snapshot accelerator detection reads NVIDIA GPU signals, and the built-in recipes target NVIDIA GPUs
- **kubectl** (optional): For Kubernetes agent deployment

## Install aicr CLI

### Option 1: Homebrew (macOS/Linux)

```shell
brew tap NVIDIA/aicr
brew install aicr
```

### Option 2: Automated Installation

Install the latest version using the install script:

```shell
curl -sfL https://get.aicr.run | bash -s --
```

To install to a custom directory instead of the default `/usr/local/bin`:

```shell
curl -sfL https://get.aicr.run | bash -s -- -d ~/bin
```

Optional: if you hit GitHub API rate limits, set `GITHUB_TOKEN` before running the install command. No special repository scope is required for public releases.

This script:
- Detects your OS and architecture automatically
- Downloads the appropriate binary from GitHub releases
- Verifies the archive's SHA-256 checksum, and the binary's provenance attestation when [Cosign](https://docs.sigstore.dev/cosign/system_config/installation/) v3.1.0 or newer is installed. If the provenance check fails, the script stops and leaves any existing `aicr` in place. Without Cosign, or with an older version, it skips the check with a warning.
- Installs to `/usr/local/bin/aicr` by default (use `-d <dir>` for a custom location)
- Installs shell completions for bash, zsh, and fish (set `AICR_NO_COMPLETIONS=1` to skip)
- Verifies the installation
- Uses `GITHUB_TOKEN` environment variable for authenticated API calls (avoids rate limits)

> **Supply Chain Security**: AICR includes SLSA Build Level 3 image provenance with signed image SBOMs and verifiable attestations. See [SECURITY](https://github.com/NVIDIA/aicr/blob/main/SECURITY.md#supply-chain-security) for verification instructions.

### Option 3: Manual Installation

1. **Download the latest release**

Visit the [releases page](https://github.com/NVIDIA/aicr/releases/latest) and download the appropriate binary for your platform:

- **macOS ARM64** (M1/M2/M3): `aicr_<version>_darwin_arm64.tar.gz`
- **macOS Intel**: `aicr_<version>_darwin_amd64.tar.gz`
- **Linux ARM64**: `aicr_<version>_linux_arm64.tar.gz`
- **Linux x86_64**: `aicr_<version>_linux_amd64.tar.gz`

2. **Extract and install**

```shell
# Example for Linux x86_64 (substitute the version you downloaded for 0.19.0)
tar -xzf aicr_0.19.0_linux_amd64.tar.gz
sudo mv aicr /usr/local/bin/
# keep the binary attestation beside it so `aicr bundle --attest` works
[ -f aicr-attestation.sigstore.json ] && sudo mv aicr-attestation.sigstore.json /usr/local/bin/
sudo chmod +x /usr/local/bin/aicr
```

### Option 4: Build from Source

**Requirements:**
- Go 1.27 or higher (the toolchain CI builds with is pinned in
  [`.go-version`](https://github.com/NVIDIA/aicr/blob/main/.go-version))

```shell
go install aicr.run/cmd/aicr@latest
```

## Verify Installation

Check that aicr is correctly installed:

```shell
# Check version
aicr --version

# View available commands
aicr --help

# Test snapshot (requires access to a Kubernetes cluster; deploys the snapshot agent Job)
aicr snapshot --format json | jq '.measurements | length'
```

Expected output shows version information and available commands.

## Post-Installation

### Shell Completion

Tab completion for commands and flags is installed automatically by both the Homebrew formula and the install script. No manual setup is required.

**Opt out** (install script only): set `AICR_NO_COMPLETIONS=1` before running the script:

```shell
curl -sfL https://get.aicr.run | AICR_NO_COMPLETIONS=1 bash -s --
```

**Manual setup** (build from source or `go install`):

Bash:
```shell
aicr completion bash > "${BASH_COMPLETION_USER_DIR:-${XDG_DATA_HOME:-$HOME/.local/share}/bash-completion}/completions/aicr"
```

Zsh:
```shell
aicr completion zsh > "${XDG_DATA_HOME:-$HOME/.local/share}/zsh/site-functions/_aicr"
```

Fish:
```shell
aicr completion fish > ~/.config/fish/completions/aicr.fish
```

Alternatively, source completions dynamically in your shell RC file (evaluates on every shell start):

```shell
# Bash (~/.bashrc)
source <(aicr completion bash)

# Zsh (~/.zshrc)
source <(aicr completion zsh)
```

## Container Images

AICR is also available as container images for integration into automated pipelines:

### CLI Image

```shell
docker pull ghcr.io/nvidia/aicr:latest
docker run ghcr.io/nvidia/aicr:latest --version
```

### API Server Image (Self-hosting)

```shell
docker pull ghcr.io/nvidia/aicrd:latest
docker run -p 8080:8080 ghcr.io/nvidia/aicrd:latest
```

## Next Steps

- [End-to-End Tutorial](tutorial.md): recipe, bundle, deploy, and validate, start to finish
- [CLI Reference](cli-reference.md): command usage

## Troubleshooting

### Command Not Found

If `aicr` is not found after installation:

```shell
# Check if binary is in PATH
echo $PATH | grep -q /usr/local/bin && echo "OK" || echo "Add /usr/local/bin to PATH"

# Add to PATH (bash)
echo 'export PATH="/usr/local/bin:$PATH"' >> ~/.bashrc
source ~/.bashrc
```

### Permission Denied

```shell
# Make binary executable
sudo chmod +x /usr/local/bin/aicr
```

### GPU Detection Issues

Snapshot GPU detection is driver-free: it enumerates PCI devices via sysfs
(NFD) and resolves the accelerator SKU from the device ID — no `nvidia-smi` or
NVIDIA driver required. The GPU Operator's `nvidia.com/gpu.product` node label
is **not** required to collect GPU data; when present (read in-cluster via the
node topology), it improves SKU accuracy and powers the "GPU placement
mismatch" warning. If a snapshot reports no GPU on a node you expect to have
one, confirm the agent landed on the GPU node (it needs host `/sys` access).

## Uninstall

```shell
# Remove binary
sudo rm /usr/local/bin/aicr

# Remove shell completions (remove whichever exist)
sudo rm -f /usr/share/bash-completion/completions/aicr
sudo rm -f /usr/local/share/zsh/site-functions/_aicr
sudo rm -f /opt/homebrew/share/zsh/site-functions/_aicr
sudo rm -f /opt/homebrew/etc/bash_completion.d/aicr
sudo rm -f /usr/local/etc/bash_completion.d/aicr
sudo rm -f /usr/share/fish/vendor_completions.d/aicr.fish
rm -f "${XDG_DATA_HOME:-$HOME/.local/share}/bash-completion/completions/aicr"
rm -f "${XDG_DATA_HOME:-$HOME/.local/share}/zsh/site-functions/_aicr"
rm -f "${XDG_CONFIG_HOME:-$HOME/.config}/fish/completions/aicr.fish"
```

## Getting Help

- **Documentation**: [User Documentation](https://github.com/NVIDIA/aicr/blob/main/docs/user/index.md)
- **Support**: [Where to ask questions](https://github.com/NVIDIA/aicr/blob/main/SUPPORT.md)
- **Bugs and scoped feature requests**: [GitHub Issues](https://github.com/NVIDIA/aicr/issues)
- **API Server**: See [Kubernetes Deployment](../integrator/kubernetes-deployment.md)
