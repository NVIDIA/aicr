# Security

This is the AICR security policy. It covers the AI Cluster Runtime (AICR) project in this repository: the `aicr` CLI, the `aicrd` API server, the AICR Operator, the container images and charts the project publishes, and the embedded recipe catalog. AICR is an open source project created by NVIDIA, and NVIDIA PSIRT receives AICR vulnerability reports, coordinates disclosure, and assigns CVEs. Report a vulnerability in AICR through the NVIDIA channels below.

NVIDIA is dedicated to the security and trust of our software products and services, including all source code repositories.

**Please do not report security vulnerabilities through GitHub.**

## Reporting Security Vulnerabilities

To report a potential security vulnerability in any NVIDIA product:

- **Web**: [Security Vulnerability Submission Form](https://www.nvidia.com/object/submit-security-vulnerability.html)
- **Email**: psirt@nvidia.com
  - Use [NVIDIA PGP Key](https://www.nvidia.com/en-us/security/pgp-key) for secure communication

**Include in your report**:
- Product/Driver name and version
- Type of vulnerability (code execution, denial of service, buffer overflow, etc.)
- Steps to reproduce
- Proof-of-concept or exploit code
- Potential impact and exploitation method

NVIDIA offers acknowledgement for externally reported security issues under our coordinated vulnerability disclosure policy. Visit [PSIRT Policies](https://www.nvidia.com/en-us/security/psirt-policies/) for details.

## Acknowledgement and Response

Reports submitted through the channels above are received by NVIDIA PSIRT.
PSIRT acknowledges receipt of each report, coordinates with the reporter
throughout the investigation, and provides progress updates as the issue moves
toward remediation. The expectations for acknowledgement, ongoing
communication, and reporter credit are defined in the
[PSIRT Policies](https://www.nvidia.com/en-us/security/psirt-policies/), which
set the response timeline for AICR. If you do not receive an acknowledgement,
re-send your report to psirt@nvidia.com rather than opening a public issue.

## Embargo, Coordinated Disclosure, and CVEs

Confirmed vulnerabilities are handled under embargo. NVIDIA PSIRT manages the
coordinated disclosure timeline: the issue is kept confidential while a fix is
prepared, affected downstream consumers are notified where appropriate, and a
security advisory is published when the embargo lifts. NVIDIA is a CVE Numbering
Authority (CNA) and assigns CVE identifiers for resolved issues that require
user action, so downstream users can track and patch them through standard
vulnerability databases.

AICR maintainers support this process by developing fixes privately and holding
public discussion of an issue until PSIRT lifts the embargo. Please keep any
reported vulnerability confidential until then.

## Out of Scope

The following generally do **not** qualify as security vulnerabilities in AICR.
Reviewing this list before reporting helps PSIRT focus on real issues:

- Findings that require physical access to a node or control-plane host.
- Social engineering, phishing, or attacks that depend on an already-compromised
  operator credential or workstation.
- Theoretical weaknesses with no demonstrated, practical exploit path.
- Vulnerabilities in upstream components that AICR only deploys (for example the
  GPU Operator, Network Operator, or other Helm chart sub-images) — report those
  to the owning project. We will help coordinate when an AICR default is involved.
- Missing cluster hardening that is the operator's responsibility, such as
  network policy, secrets management, or RBAC tightening covered by the
  deployment documentation.

When in doubt, report it — PSIRT would rather triage an out-of-scope report than
miss a real one.

## Supported Versions

AICR supports the latest released minor and the one before it. Both receive
security fixes, so you have a full release of overlap to upgrade in. Older
minors are end-of-life and should be upgraded.

| Version | Supported |
|---------|-----------|
| `1.2.x` (latest released minor) | ✅ Receives security fixes |
| `1.1.x` (previous minor) | ✅ Receives security fixes |
| `< 1.1` | ❌ End-of-life — upgrade to a supported release |

Security fixes ship in a new patch or minor release cut from `main`, and reach
the previous supported minor as a manually tagged hotfix. They are never
backported to an end-of-life version.

## Product Security Resources

For all security-related concerns: [NVIDIA Product Security](https://www.nvidia.com/en-us/security)

## Supply Chain Security

AICR (AI Cluster Runtime) provides supply chain security artifacts for its release container images (the AICR Operator preview carries less; see [Trust Guarantees](#trust-guarantees)):

- **SBOM Attestation**: Complete inventory of packages, libraries, and components in CycloneDX format, one per platform manifest
- **VEX Attestation**: OpenVEX triage recording which CVEs do not affect the image and why, published alongside each platform SBOM
- **SLSA Build Provenance**: Verifiable build information (how and where images were created)
- **Signed Check Results**: An in-toto Test Result per platform manifest recording the release's license, CodeQL, vulnerability, malware and secret checks, signed by the workflow that ran them (from the first release after v1.4.0)

### Deployed Image Inventory and Pinning Policy

Beyond AICR's own runtime images, every cluster deployed by AICR pulls a set
of upstream container images selected by the recipe and the Helm charts it
references. The complete list — chart-by-chart and image-by-image — is
published as a versioned doc artifact and refreshed weekly as upstream
charts evolve:

- [`docs/user/container-images.md`](docs/user/container-images.md) — human
  readable summary of every component, chart, and image AICR can deploy.
- A machine-readable [CycloneDX 1.6][cyclonedx] BOM is produced by `make
  bom` (generated locally; not currently a published release asset). Tooling that consumes SBOMs
  (Trivy, Grype, Cosign attestation, in-toto) should prefer the JSON; the
  Markdown is its companion.

**Pinning policy** ([ADR-006][adr-006]) defines AICR's three-layer
contract:

1. **Chart versions** are pinned for every Helm component, with no
   exceptions. `recipes/registry.yaml` MUST declare `defaultVersion`. `bom-pinning-check`
   (a `make lint` dependency) enforces this with `-strict`, with no exceptions.
2. **Explicit image overrides** that AICR pins in-tree (in
   `recipes/components/<name>/values.yaml` or embedded manifests) carry
   `@sha256:` digests in addition to tags (Renovate handles digest rotation). A
   small documented exemption map covers refs that cannot take a digest (e.g.
   CRD schemas); explicit digest pinning is not yet universal.
3. **Chart-default sub-images** (the ones the upstream chart pulls
   without AICR overriding) ship at whatever the chart resolves at the
   pinned chart version. Reproducibility for these images is *planned* via
   admission-time digest verification (Stage 3 roadmap, not yet enforced — see
   the [supply-chain epic][epic-739]), not per-sub-image overrides.

**Upstream attestation coverage.** AICR's own runtime images and the
[NVSentinel][nvsentinel] images deployed by AICR ship with full
keyless cosign signatures, SLSA build provenance, and SBOM attestations
verifiable from the public Sigstore Rekor transparency log. Other
NVIDIA-owned images that AICR deploys today (gpu-operator,
network-operator, k8s-dra-driver-gpu, nodewright/skyhook) ship legacy
key-based cosign signatures but do not yet ship keyless signatures,
SLSA provenance, or SBOM attestations. Issues requesting parity have
been filed with each upstream and are tracked under the
[supply-chain epic][epic-739] (Stage 3).

[cyclonedx]: https://cyclonedx.org/specification/overview/
[adr-006]: docs/design/006-image-pinning-policy.md
[epic-739]: https://github.com/NVIDIA/aicr/issues/739
[nvsentinel]: https://github.com/NVIDIA/nvsentinel

### Trust Guarantees

All AICR artifacts published from tagged releases carry cryptographically
verifiable supply chain guarantees. The table below summarizes what exists
and how it is signed:

| Guarantee | Artifact | Format / Standard | Signing |
|-----------|----------|-------------------|---------|
| Build provenance | Container images | SLSA Build Level 3 (provenance v1) | Sigstore keyless via GitHub Actions OIDC, generated from a reusable workflow |
| Build provenance | CLI binaries | SLSA Build Provenance v1 (Sigstore bundle) | Cosign keyless, logged to public Rekor |
| Signed SBOM | Container images | CycloneDX 1.6 JSON attestation, per platform manifest | Cosign keyless (Fulcio + Rekor) |
| Signed VEX | Container images | OpenVEX 0.2.0 attestation, per platform manifest | Cosign keyless (Fulcio + Rekor) |
| Signed check results | Container images, from the first release after v1.4.0 | in-toto Test Result v0.1, per platform manifest | Sigstore keyless via GitHub Actions OIDC, signed by the reusable workflow that ran the checks |
| Binary SBOM | CLI binaries | SPDX v2.3 JSON (via GoReleaser) | Separate release asset (`*.sbom.json`), not embedded |
| Bundle attestation | `aicr bundle` output | SLSA Build Provenance v1 | Sigstore keyless OIDC (opt-in `--attest`) |
| Recipe / bundle validity | `aicr verify` trust levels | `verified` / `attested` / `unverified` / `unknown` | Checksums + Sigstore trusted root |

**The AICR Operator preview.** Its images (`ghcr.io/nvidia/aicr-operator`
and the in-cluster registry, `ghcr.io/nvidia/aicr-registry`) carry the same
evidence as AICR's images, from the reusable `attest-operator.yaml`: SLSA Build
Level 3 provenance, and a CycloneDX SBOM and OpenVEX per platform. Its chart
(`oci://ghcr.io/nvidia/charts/aicr-operator`) and `kubectl-aicr` binaries carry
Level 3 provenance. Verify them with
`--signer-workflow NVIDIA/aicr/.github/workflows/attest-operator.yaml` and the
release tag. From the first release after v1.4.0 its two images also carry
signed check results, from `check-operator.yaml`, in GitHub's attestations API
only. v1.2.0 and its release candidates carry Level 2 provenance from
`on-tag.yaml`, SPDX SBOMs and no OpenVEX; verify those with
`--signer-workflow NVIDIA/aicr/.github/workflows/on-tag.yaml`
([RELEASE.md](RELEASE.md#aicr-operator-preview)).

**Why image provenance is Build Level 3.** Image attestations are generated
from a dedicated *reusable* workflow
([`.github/workflows/attest-images.yaml`](.github/workflows/attest-images.yaml)),
not inline in the release job. That reusable workflow is what raises the level
from 2 to 3: it isolates provenance generation from the build, so the signing
identity (the Fulcio certificate's subject) is the reusable workflow itself —
which the calling workflow cannot alter. Because the build steps cannot forge or
tamper with the provenance, it satisfies the defining requirement of SLSA Build
Level 3 ([SLSA v1.0 levels](https://slsa.dev/spec/v1.0/levels)). GitHub issues
Build Level 2 for attestations generated directly in a caller workflow and Build
Level 3 only when they are produced by a reusable workflow
([GitHub docs](https://docs.github.com/actions/security-guides/using-artifact-attestations-and-reusable-workflows-to-achieve-slsa-v1-build-level-3)).
Confirm the trusted builder by pinning verification to it:

```shell
gh attestation verify "oci://${IMAGE}@${DIGEST}" --repo NVIDIA/aicr \
  --signer-workflow NVIDIA/aicr/.github/workflows/attest-images.yaml
```

CLI binaries remain SLSA Build Provenance v1 (Build Level 2): they are signed
with `cosign attest-blob` from the release job (`on-tag.yaml`), which does not
provide the reusable-workflow isolation.

`aicr verify` reports one of four trust levels for a bundle: `verified`
(full chain verified, binary identity pinned to the AICR release workflow in `NVIDIA/aicr`), `attested`
(bundle attestation verified but the chain is incomplete — binary attestation
missing or external data used),
`unverified` (checksums valid but no attestation files, e.g. `--attest` was
not used), and `unknown` (missing/invalid checksums, or a bundle or binary attestation that fails verification).

### Verify an Artifact (Happy Path)

Verify the latest released CLI image against its immutable digest:

```shell
# Resolve the latest release tag to an immutable digest
export TAG=$(curl -s https://api.github.com/repos/NVIDIA/aicr/releases/latest | jq -r '.tag_name')
export IMAGE="ghcr.io/nvidia/aicr"
export DIGEST=$(crane digest "${IMAGE}:${TAG}")

# Verify build provenance (the CycloneDX SBOM and the OpenVEX document use the Cosign flow
# in docs/integrator/supply-chain-verification.md, against the per-platform manifest digest)
# --signer-workflow pins the trusted reusable builder; passing it is the SLSA Build Level 3 check.
gh attestation verify "oci://${IMAGE}@${DIGEST}" --repo NVIDIA/aicr --signer-workflow NVIDIA/aicr/.github/workflows/attest-images.yaml --source-ref "refs/tags/${TAG}"
# ✓ Verification succeeded!
#   • Build provenance (SLSA v1.0)
```

Verify a generated deployment bundle, enforcing the highest trust level:

```shell
aicr verify ./my-bundle --min-trust-level verified
```

### Deep-Dive: Verifying Artifacts

For the full operational reference — resolving digests, inspecting SLSA
provenance and SBOM contents, verifying CLI binary and bundle attestations,
enforcing verification in clusters with Kyverno or the Sigstore Policy
Controller, and offline/air-gapped verification with a local trusted root —
see [Supply Chain Verification](docs/integrator/supply-chain-verification.md).

For full CLI flag documentation, see the
[CLI Reference](docs/user/cli-reference.md#aicr-verify) (`aicr verify`,
`aicr bundle --attest`, `aicr trust update`). For a hands-on walkthrough,
see the [Bundle Attestation Demo](demos/bundle-attestation.md).
