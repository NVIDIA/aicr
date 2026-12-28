# Artifact Verification

A consumer-facing guide to verifying the artifacts `aicr` produces (deployment
bundles and recipe-evidence bundles) across public-trust, KMS-key, and
offline deployment shapes. For the exhaustive per-flag reference, see the
[CLI reference](cli-reference.md): [`aicr verify`](cli-reference.md#aicr-verify),
[`aicr evidence verify`](cli-reference.md#aicr-evidence-verify), and
[`aicr trust update`](cli-reference.md#aicr-trust-update).

## What Can Be Verified

| Artifact | Produced by | Verified by |
|----------|-------------|-------------|
| Deployment bundle | `aicr bundle` | [`aicr verify`](cli-reference.md#aicr-verify) |
| Recipe-evidence bundle | `aicr validate --emit-attestation` | [`aicr evidence verify`](cli-reference.md#aicr-evidence-verify) |
| Embedded recipe catalog | shipped in the `aicr` binary | [`aicr recipe verify-catalog`](cli-reference.md#aicr-recipe-verify-catalog) |
| OCI recipe catalog | a publisher, with `tools/catalog-release publish` | `aicr recipe verify-catalog --ref`, or the Go SDK's `OCISource` |
| Local catalog directory | you | `aicr recipe verify-catalog --dir` |

This guide focuses on the first two. Verifying the embedded catalog is a single
self-contained command; see its [CLI reference entry](cli-reference.md#aicr-recipe-verify-catalog).
OCI and directory catalogs are verified against a trust policy; see
[Catalog rules](#catalog-rules).

Bundles are unsigned by default; attestation is opt-in via `aicr bundle
--attest`. An unsigned bundle can still have its closed-world inventory
verified, but it cannot reach the higher trust levels described below.
The bundle attestation is signed by whoever runs `aicr bundle --attest`. By
default it carries their OIDC identity, certified by public Sigstore (Fulcio,
with the entry logged in Rekor); `--fulcio-url`/`--rekor-url` move that to a
private Sigstore, and `--signing-key` signs with their own KMS key instead.
The AICR project does not sign your bundles: the only AICR project signature in
your bundle is the release workflow's attestation of the `aicr` binary.

A bundle set generated with `aicr bundle --split` is verified the same way
at its set root, where `checksums.txt` and the attestation cover every
class directory; a class directory on its own has no inventory to verify
(see [Split a bundle by class](bundling.md#split-a-bundle-by-class)).

AICR treats a deployment bundle as a closed-world inventory. `checksums.txt` contains one SHA256 entry for every regular payload file, including `recipe.yaml` when present. Verification derives the required directories from those paths and rejects every additional file or directory, symlink, and other non-regular filesystem object. Only `checksums.txt`, `attestation/bundle-attestation.sigstore.json`, and `attestation/aicr-attestation.sigstore.json` may exist outside the manifest; they remain part of the verified inventory. Inventory validation accepts valid manifest entries in any order, while AICR generates them sorted by canonical slash-relative path. AICR ZIP and CLI OCI publication revalidate a private snapshot and publish only that inventory. Legacy bundles with incomplete manifests report `unknown` trust and must be regenerated.

## Released Container Image Metadata

The artifacts above are the ones *you* produce with `aicr`. The container images
AICR releases carry their own metadata, and all of it is retrievable from the
registry as signed OCI referrers on the image: SLSA build provenance on the
multi-platform index, plus a CycloneDX SBOM and an OpenVEX document on each
platform's own manifest digest, recording the CVEs AICR has triaged as not
affected. From the first release after v1.4.0, each platform manifest also
carries the signed results of the release's checks; see
[Release check results](../integrator/supply-chain-verification.md#release-check-results).
One command per kind:

```shell
# Extract under pipefail, and only write a predicate file once the whole
# pipeline has succeeded. `jq` exits 0 on empty input, so without pipefail a
# failed `cosign verify-attestation` would still end the pipeline with status 0,
# and a plain `>` redirect would leave a zero-length file that reads as a
# successful extraction.
set -o pipefail

export IMAGE="ghcr.io/nvidia/aicr"
export TAG=$(curl -s https://api.github.com/repos/NVIDIA/aicr/releases/latest | jq -r '.tag_name')
export DIGEST=$(crane digest "${IMAGE}:${TAG}")
# Resolve the platform digest from the pinned index, not from the tag: a tag
# repointed between the two lookups would pair this SBOM and VEX with a
# different release's index.
export DIGEST_AMD64=$(crane digest --platform linux/amd64 "${IMAGE}@${DIGEST}")
export AICR_ISSUER="https://token.actions.githubusercontent.com"
export AICR_SIGNER="https://github.com/NVIDIA/aicr/.github/workflows/attest-images.yaml@refs/tags/${TAG}"

# Build provenance (attached to the index digest and to each platform manifest;
# any of the three verifies, and the index copy is the one an admission policy can reach)
gh attestation verify "oci://${IMAGE}@${DIGEST}" --repo NVIDIA/aicr \
  --signer-workflow NVIDIA/aicr/.github/workflows/attest-images.yaml \
  --source-ref "refs/tags/${TAG}" \
  --bundle-from-oci

# CycloneDX SBOM (attached to the per-platform manifest digest)
sbom=$(cosign verify-attestation --type cyclonedx \
  --certificate-oidc-issuer "${AICR_ISSUER}" \
  --certificate-identity "${AICR_SIGNER}" \
  "${IMAGE}@${DIGEST_AMD64}" | jq -r '.payload' | base64 -d | jq '.predicate') \
  && printf '%s\n' "${sbom}" > sbom.cdx.json

# OpenVEX triage document (attached to the same per-platform manifest digest)
openvex=$(cosign verify-attestation --type openvex \
  --certificate-oidc-issuer "${AICR_ISSUER}" \
  --certificate-identity "${AICR_SIGNER}" \
  "${IMAGE}@${DIGEST_AMD64}" | jq -r '.payload' | base64 -d | jq '.predicate') \
  && printf '%s\n' "${openvex}" > aicr-openvex.json
```

`--bundle-from-oci` makes `gh attestation verify` read the provenance from the
registry referrer. Without it the command fetches from GitHub's attestations
API, which is a different discovery path and would still succeed if the
referrer push had silently failed. `--source-ref` and the exact
`--certificate-identity` bind the result to release `${TAG}` rather than to any
NVIDIA/aicr release.

The SBOM and the VEX are attested to the platform manifest, not to the index,
because each describes exactly one root filesystem, and because a consumer that
has resolved `linux/amd64` enumerates referrers there. Repeat both commands
against `linux/arm64` to retrieve that platform's pair. The two documents are in
different formats on purpose: a referrer descriptor has no name field, so
publishing the VEX as OpenVEX rather than as a second CycloneDX document is what
lets you tell them apart in a listing without downloading both.

Pass the VEX document to your scanner so it suppresses the same findings AICR's
own release scan suppresses, instead of re-reporting CVEs that have already been
analyzed as unreachable:

```shell
grype "${IMAGE}@${DIGEST_AMD64}" --vex aicr-openvex.json --only-fixed --fail-on high
trivy image --vex aicr-openvex.json "${IMAGE}@${DIGEST_AMD64}"
```

Each statement names one product, `pkg:oci/<image>@sha256:<platform-digest>`, so
it binds to the manifest it was triaged against; scan the same digest you
retrieved it from. Each also carries a `justification` and an
`impact_statement` explaining why the vulnerable code is not reachable. Read
those before adopting a suppression: the analysis is specific to how AICR
invokes the affected component.

An empty `statements` array is a valid result, not a failure: it means AICR has
triaged no CVE for that image. Most released images are in that state at any
given time; which ones is a property of the release you are verifying, so read
the document you retrieved rather than assuming. **An empty VEX means "no
exceptions asserted", not "no vulnerabilities."** It says what AICR has claimed, not what a scanner would
find, so do not read one as a clean bill of health, and do not read the absence
of a statement about a CVE as a claim that the image is unaffected by it. Every
released image carries a document so that "no exceptions asserted" stays
distinguishable from evidence that never reached the registry. The two `cosign verify-attestation` commands
above need Cosign v3.0.1 or newer; `gh attestation verify` ships with the GitHub
CLI and does not use Cosign, so it carries no such floor. For
the full walkthrough, including the remaining release images and the signed
binary SBOMs, see
[Supply Chain Verification](../integrator/supply-chain-verification.md#unified-metadata-retrieval).

## Trust Levels

`aicr verify` computes a trust level for a bundle. The levels are ordered;
each one subsumes the guarantees of the levels beneath it.

| Level | Name | What it guarantees |
|-------|------|--------------------|
| 4 | `verified` | Closed-world inventory valid, bundle attestation verified, binary attestation verified with identity pinned to the AICR release workflow in `NVIDIA/aicr`, and no external data |
| 3 | `attested` | Closed-world inventory and bundle attestation valid, but the chain is incomplete — the binary attestation is missing or external `--data` was used |
| 2 | `unverified` | Closed-world inventory valid, but no attestation files exist (the bundle was created without `--attest`) |
| 1 | `unknown` | Inventory is missing, incomplete, or invalid; or an attestation (bundle or binary) is present but *fails* verification — a present binary attestation that does not verify is a hard failure, not a degraded `attested` |

The ordering matters for enforcement: `verified` > `attested` > `unverified` >
`unknown`. A bundle that uses external data can never exceed `attested`, and a
bundle created without `--attest` can never exceed `unverified`, regardless of
anything else. This is why `--min-trust-level max` (the default) auto-detects
the *highest level a given bundle could achieve* and verifies against that,
rather than failing a deliberately unsigned bundle.

## Public-Trust Bundle Verification

The default path. Verification is offline and makes no network calls (the one
exception, a KMS URI passed to `--key`, is covered below).

```shell
# Verify a bundle, auto-detecting and enforcing its maximum achievable trust level.
aicr verify ./my-bundle
```

Under the hood this runs three checks:

1. **Closed-world inventory**: every regular payload file, including `recipe.yaml` when present, must have a matching entry in `checksums.txt`; every additional filesystem entry is rejected except the three allowed inventory metadata files.
2. **Bundle attestation**: the bundle creator's signature is verified against the Sigstore trusted root.
3. **Binary attestation**: the provenance chain is verified with identity pinned to the AICR release workflow (`on-tag.yaml`) in `NVIDIA/aicr`.

Manifest entry order does not affect inventory validation. AICR nevertheless
generates `checksums.txt` in canonical slash-relative path order. Reordering an
already signed manifest changes its bytes and invalidates the existing bundle
attestation.

You can also pin the bundle's creator identity or the CLI version that produced it:

```shell
# Require that a specific identity created the bundle.
aicr verify ./my-bundle --require-creator jdoe@company.com

# Require a minimum aicr CLI version (recorded in the attestation predicate).
aicr verify ./my-bundle --cli-version-constraint ">= 0.8.0"
```

## Minimum Trust Level Enforcement

By default `aicr verify` uses `--min-trust-level max`, which resolves to the
highest level the bundle could achieve and fails if verification falls short.
To require an explicit floor regardless of the bundle's contents, name a level:

```shell
# Fail unless the bundle reaches full `verified` trust.
aicr verify ./my-bundle --min-trust-level verified

# Accept `attested` or higher (e.g. when external --data is expected).
aicr verify ./my-bundle --min-trust-level attested
```

Valid values are `verified`, `attested`, `unverified`, `unknown`, and `max`.
A bundle whose computed level is below the requested floor exits non-zero.
An incomplete legacy manifest cannot establish a closed-world inventory, so it
reports `unknown` and the bundle must be regenerated.

## KMS-Key Verification

Some environments cannot use keyless OIDC signing, so bundles are signed with a
KMS key via `aicr bundle --attest --signing-key <kms-uri>`. Verify those
bundles with `--key`, supplying the same KMS URI used to sign. Supported
schemes are `awskms://`, `gcpkms://`, `azurekms://`, and `hashivault://`.

```shell
# Sign with a KMS key, then verify it with the same key.
aicr bundle -r recipe.yaml --attest \
  --signing-key gcpkms://projects/p/locations/l/keyRings/r/cryptoKeys/k \
  -o ./bundles
aicr verify ./bundles \
  --key gcpkms://projects/p/locations/l/keyRings/r/cryptoKeys/k
```

Resolving a KMS URI makes network calls to the KMS provider to fetch the public
key, so credentials for that provider must be available in the environment.

## Local PEM Key Verification

To verify without granting KMS access, export the public key once and verify
against the local PEM file; this part makes no provider calls:

```shell
# Export the public key once (requires KMS access at export time).
cosign public-key --key gcpkms://projects/p/locations/l/keyRings/r/cryptoKeys/k > bundle-signer.pub

# Verify anywhere afterward, with no KMS access needed.
aicr verify ./bundles --key ./bundle-signer.pub
```

A local PEM key is read from disk only. The bundle's Rekor transparency-log
entry is also checked by default, but its inclusion proof is embedded in the
bundle and the trusted root falls back to the embedded copy on a cache miss —
so verification runs fully offline without `aicr trust update`.

## Privately-Signed Bundle Verification

Air-gapped and private-deployment sites often run their own Sigstore stack (a
self-hosted Fulcio CA and Rekor log, for example from sigstore/scaffolding)
rather than the public-good infrastructure. `aicr bundle --attest` signs
against that stack with `--fulcio-url` / `--rekor-url`; `aicr verify
--trust-root` is the verify counterpart. Point it at the `trusted_root.json`
your private Sigstore stack emits:

```shell
# Verify a bundle signed against a private Fulcio/Rekor.
aicr verify ./my-bundle --trust-root ./trusted_root.json
```

`--trust-root` is **additive**: the supplied root is unioned with AICR's
built-in public-good root, not substituted for it. So a single command verifies
both org-signed bundles (against the private root) and bundles signed through
public Sigstore (against the public-good root); you do not need to switch
flags per artifact.

The flag supplies trust anchors only; it does not by itself require a bundle to
be privately signed. To pin a specific signer, keep using `--require-creator`
(and, for the binary attestation's identity, `--certificate-identity-regexp`):

```shell
# Verify against the org root and require a specific signer identity.
aicr verify ./my-bundle \
  --trust-root ./trusted_root.json \
  --require-creator ci@myorg.example.com
```

`--trust-root` composes with `--key`, so a KMS- or PEM-key-signed bundle whose
signature was logged to a private Rekor verifies with both flags together:

```shell
aicr verify ./my-bundle \
  --trust-root ./trusted_root.json \
  --key ./bundle-signer.pub
```

Only the **bundle attestation** consults the private root. The **binary
attestation** is always produced by the AICR release workflow through public
Sigstore and continues to verify against the public-good root, regardless of
`--trust-root`. Errors with the supplied `trusted_root.json` (missing,
unreadable, oversized, or malformed) are reported as invalid-request failures.

## Offline and Air-Gapped Considerations

`aicr verify` is offline by default and does not call out to Sigstore at verify
time; the Rekor inclusion proof is embedded in the bundle, so no live Rekor
call is made. The check needs the Sigstore *trusted root*, but verification forces the local
cache (`WithForceCache`) and falls back to the **embedded** trusted root on a
cache miss — it does not fetch on the verify path, so offline verification works
out of the box. `aicr trust update` refreshes the cached trust material (it
contacts the TUF CDN once) but is **not** required for offline verification.

Two further shapes, both reflected in the current CLI reference:

- **Fully transparency-log-free verification**: a bundle signed with
  `aicr bundle --attest --signing-key <kms-uri> --tlog-upload=false` carries no
  Rekor entry at all. Verify it with
  `aicr verify ./my-bundle --key ./bundle-signer.pub --insecure-ignore-tlog`,
  which drops the transparency-log requirement entirely. The flag requires
  `--key`, because the air-gapped path is key-based rather than keyless, and it
  is named "insecure" because with no transparency log there is no trusted
  timestamp proving when the signature was made. It does not affect the binary
  attestation, which always requires a transparency log.
- **Private Sigstore verification**: `aicr bundle --attest` can redirect
  *signing* to a private Fulcio/Rekor with `--fulcio-url` / `--rekor-url`, and
  `aicr verify --trust-root` verifies the resulting bundles against that
  infrastructure's `trusted_root.json`. See
  [Privately-Signed Bundle Verification](#privately-signed-bundle-verification).

## Recipe Evidence Verification

Recipe-evidence bundles, produced by `aicr validate --emit-attestation`, are
verified with `aicr evidence verify`. When the bundle carries a signature, the
command verifies it against the Sigstore trusted root, recomputes every
manifest-listed payload file's sha256 against `manifest.json`, and surfaces the predicate's fingerprint, phase
counts, and BOM info.

Bundles are **minimized by default**. The published `snapshot.yaml` keeps only
an allowlisted set of fields and the CTRF reports omit per-test stdout/message,
keeping sensitive operational detail (node names, provider instance IDs, the
node label/taint set, OS tuning, raw container logs, and workload image
observations with Pod identities and full image references) out of the
published artifact. Each test's CTRF `extra` keeps only allowlisted counts, measurements,
thresholds, versions, allocation modes, transport, fabric, and runtime-source
codes, the `nodeLocal` and `versionSatisfied` booleans, and skip-reason codes,
never node names or IPs, and is omitted when none remain. See [Structured
evidence that survives redaction](../contributor/validator.md#structured-evidence-that-survives-redaction)
for the keys. Each test that ran a validator Job lists, in `images`, the
validator image, then any image the check reports itself (today, the inference
performance check's aiperf-bench pod). Other pods a check launches, such as NCCL
or conformance probe pods, are not listed. `images` keeps up to 16 well-formed
image records, unaliased, including any mirror registry host. A record with no
digest does not prove the image ran, and a digest identifies an image only
together with its platform. A report's `environment.extra.catalog` is kept only
as a catalog mode and a sha256 digest, and its `environment.extra.artifacts`
only beside a kept catalog, as two sha256 digests. The predicate records the applied policy in a
`redaction` block, which `aicr evidence verify` surfaces. Minimal bundles
self-verify exactly like full ones, because the digests cover whatever bytes
shipped. Pass `--full` to `aicr validate --emit-attestation` to publish the raw
payloads instead.

The positional argument is auto-detected. Prefer the committed **pointer file**,
which pins the bundle by digest:

```shell
RECIPE="h100-eks-ubuntu-training"                                                 # replace with the pointer's recipe segment
SRC="0123456789abcdef0123456789abcdef"                                            # replace with the pointer's signer segment
DIGEST="sha256-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"  # replace with the pointer's file name, without .yaml
# Verify a pointer a contributor committed alongside a recipe change (preferred).
aicr evidence verify "recipes/evidence/${RECIPE}/${SRC}/${DIGEST}.yaml"

# Verify a pushed OCI bundle directly, pinned by digest.
aicr evidence verify ghcr.io/myorg/aicr-evidence@sha256:abc...

# Verify a local bundle directory (self-debug before push).
aicr evidence verify ./out/summary-bundle
```

To require a specific signer, pin the OIDC issuer and identity:

```shell
RECIPE="h100-eks-ubuntu-training"                                                 # replace with the pointer's recipe segment
SRC="0123456789abcdef0123456789abcdef"                                            # replace with the pointer's signer segment
DIGEST="sha256-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"  # replace with the pointer's file name, without .yaml
aicr evidence verify "recipes/evidence/${RECIPE}/${SRC}/${DIGEST}.yaml" \
  --expected-issuer https://token.actions.githubusercontent.com \
  --expected-identity-regexp '^https://github\.com/myorg/myrepo/\.github/workflows/release\.yaml@refs/tags/.+$'
```

### Key-Signed Evidence

Where no OIDC identity is available, sign evidence with a KMS key: pass
`--signing-key <kms-uri>` to `aicr validate --push`, `aicr evidence publish`, or
`aicr evidence sign`. The same schemes as bundle signing are supported
(`awskms://`, `gcpkms://`, `azurekms://`, `hashivault://`), and the signature
goes to Rekor v2 by default. The pointer records `signer.issuer: key` and, as
`signer.identity`, the key's public-key fingerprint: `sha256:` and the SHA-256
of the PKIX DER public key. The KMS URI is never recorded, since it names a
cloud account and cannot be recovered from the signature.

Verify with `--key`, supplying the KMS URI or an exported PEM public key. The
key is the signer pin, so `--expected-issuer` and `--expected-identity-regexp`
are rejected alongside it, and a pointer whose `signer` block names another key
fails the cross-check. A
[trust policy](#evidence-trust-policy) can instead list `key` or `kms` signers,
and `--policy` then verifies the bundle without `--key`:

```shell
# Sign and push with a KMS key.
aicr validate -r recipe.yaml -s snapshot.yaml --emit-attestation ./out \
  --push ghcr.io/myorg/aicr-evidence --signing-key awskms:///alias/aicr-evidence

# Verify the pointer against the same key, or its exported public key.
aicr evidence verify ./out/pointer.yaml --key awskms:///alias/aicr-evidence
cosign public-key --key awskms:///alias/aicr-evidence > evidence-signer.pub
aicr evidence verify ./out/pointer.yaml --key ./evidence-signer.pub
```

For air-gapped signing, add `--tlog-upload=false`: no Rekor entry is written
and the pointer carries no `rekorLogIndex`. Verify such evidence with
`--key <public-key.pem> --insecure-ignore-tlog`; without a transparency log
there is no trusted proof of when the signature was made. Evidence signed
against a private Fulcio/Rekor (`--fulcio-url`, `--rekor-url`,
`--signing-config`) verifies with `--trust-root <trusted_root.json>`.

Key-signed evidence is for private use. The `Evidence Pointer Contract` gate
rejects a committed key-signed pointer, because the signer allowlist pins
keyless OIDC identities, not public keys.

### Evidence Trust Policy

An `EvidenceTrustPolicy` file names who may sign evidence, so the rule can be
reviewed and committed instead of repeated as flags:

```shell
aicr evidence verify ./out/pointer.yaml --policy evidence-policy.yaml
```

The same file can also name who may publish a third-party recipe catalog, and
who may sign evidence for it; see [Catalog rules](#catalog-rules) and
[Evidence for a third-party catalog](#evidence-for-a-third-party-catalog). This
section describes the `embedded` evidence rule, the one
`aicr evidence verify` uses.

The document has `kind: EvidenceTrustPolicy` and `apiVersion: aicr.run/v1beta1`,
in YAML or JSON:

```yaml
kind: EvidenceTrustPolicy
apiVersion: aicr.run/v1beta1
metadata:
  name: example
spec:
  catalogs:
    - match: {name: nvidia, source: embedded}
      evidence:
        signers:
          # AICR's own GitHub Actions workflows.
          - class: first-party
            firstParty: {workflows: [uat-aws, uat-gcp], branches: [main, "release/*"]}
          # A partner's keyless CI identity.
          - class: partner
            keyless:
              issuer: https://token.actions.githubusercontent.com
              identity: '^https://github\.com/example/validation/\.github/workflows/uat\.yaml@refs/heads/main$'
          # A public key, relative to this file's directory.
          - class: partner
            key: {publicKey: keys/partner.pub}
          # A KMS key.
          - class: community
            kms: awskms:///arn:aws:kms:us-east-1:111122223333:key/example
        transparencyLog: required
        registries:
          evidence: [ghcr.io/nvidia/, ghcr.io/example/]
          validatorImages: [ghcr.io/nvidia/aicr-validators/]
        legacyEvidence: accept
```

The file must be a single document of at most 1 MiB. Unknown fields, repeated
keys and keys spelled in another case (`Kind` for `kind`) are refused, in JSON
as in YAML. A load error is `INVALID_REQUEST` and names the field, such as
`spec.catalogs[0].evidence.signers[1].class`.

| Field | Rule |
|-------|------|
| `metadata.name` | Required. |
| `spec.catalogs` | At least one rule, with at most one `embedded` rule. |
| `match` | `source` is `embedded`, `oci` or `dir`. An `embedded` rule takes only `name: nvidia` and carries `evidence`; `repository`, `digest` and a `catalog` block are refused on it. `oci` and `dir` rules are [catalog rules](#catalog-rules): an `oci` rule requires a `catalog` block, a `dir` rule refuses one, and both may carry an [`evidence` block](#evidence-signers-on-a-catalog-rule). |
| `evidence.signers` | At least one signer. Each sets exactly one of `keyless`, `key`, `kms` or `firstParty`, and a `class` of `first-party`, `partner` or `community`. A catalog rule's `catalog.signers` and `evidence.signers` follow the same rules. |
| `keyless` | `issuer` is matched exactly. `identity` is a regular expression anchored as a whole (`^…$`): write alternatives as `^(?:a\|b)$`, not `^a$\|^b$`. Checks the issuer and identity only; the first-party signer additionally requires the source repository `https://github.com/NVIDIA/aicr`, so use `firstParty` for AICR's own workflows. |
| `key.publicKey` | Path to a PEM public key, relative to the policy file's directory unless absolute. Read when the policy loads, which refuses a key that cannot verify signatures, such as X25519. |
| `kms` | An `awskms://`, `gcpkms://`, `azurekms://` or `hashivault://` URI. Not resolved when the policy loads. |
| `firstParty` | Requires `class: first-party`. `workflows` are NVIDIA/aicr workflow names matching `^[a-z0-9]+(-[a-z0-9]+)*$` (`uat-aws` means `.github/workflows/uat-aws.yaml`), with the GitHub Actions issuer. As defense in depth for reusable workflows, the signing certificate's source repository (Fulcio extension `1.3.6.1.4.1.57264.1.12`) must also be exactly `https://github.com/NVIDIA/aicr`. `branches` are literal names or a prefix ending in `*` (`release/*`); `*` alone admits any branch. No `refs/` prefix and no other wildcards. |
| `transparencyLog` | `required` (default) or `ignore`, set in a rule's `evidence` or `catalog` block. `ignore` is refused when that block has a `keyless` or `firstParty` signer. |
| `registries.evidence`, `registries.validatorImages` | Optional prefixes; an empty or absent list allows any. Each must end in `/`, have no scheme (`oci://` is refused) and not repeat. |
| `legacyEvidence` | `accept` (default) or `reject`. |

#### What a policy run checks

The bundle is pulled first, and every policy check runs after that. The steps
and their order do not change.

- At the signature step, verify selects the catalog rule, checks the pulled
  reference against `registries.evidence` (a directory input is refused when
  that list is non-empty), verifies the signature, and matches the signer to the
  signer rules in document order. The first match wins. `aicr evidence verify`
  always selects the `embedded` `nvidia` rule; `oci` and `dir` catalog rules
  play no part in it, so a policy without an `embedded` rule refuses all
  evidence it checks. The
  [external-catalog gate](#evidence-for-a-third-party-catalog) selects a
  catalog rule's `evidence` block instead.
- An unsigned bundle, which would otherwise be
  [pending](cli-reference.md#aicr-evidence-verify), is refused.
- `key` and `kms` signers are tried only for a key-signed bundle, so a KMS key
  is resolved only then. An unreachable KMS signer adds a `trust.warnings` entry
  and the next signer is tried. If nothing verifies and a KMS signer could not
  be resolved, the run reports that resolution error, for example verdict `3`
  with class `transient`.
- At the predicate step, `legacyEvidence: reject` refuses a predicate schema
  below `1.2.0`, and every recorded `validatorImages[].image` must start with a
  `registries.validatorImages` prefix. A predicate that records no images passes.

A refusal is verdict `2` with `failureCause.class: policy` and a hint naming
what to change. A key-signed bundle that no listed key verifies stays class
`signature`, because a key missing from the policy cannot be told apart from
tampering.

#### Flags and the trust block

`--policy` cannot be combined with `--expected-issuer`,
`--expected-identity-regexp`, `--key` or `--insecure-ignore-tlog`. It composes
with `--trust-root`. Those signer flags act as an implicit one-rule `community`
policy: any catalog, the one signer they pin, no registry limits, legacy
evidence accepted and an unsigned bundle allowed.

With or without a policy, the JSON output of a run whose bundle was read carries
a `trust` block, and the Markdown summary a "Trust" section:

| Field | Value |
|-------|-------|
| `source` | `policy`, `flags` or `none`. |
| `policy` | The policy's `metadata.name`. |
| `catalog` | `nvidia (embedded)` under a policy, or `any catalog` without one. |
| `signer` | The rule that accepted the signer, such as `signers[0] first-party: uat-aws on any branch`, `flags: key sha256:…` or `any keyless identity`. |
| `class` | The trust class that rule grants. |
| `warnings` | For example, `signature verified but no signer pinned — any Fulcio identity will pass`, recorded when neither flags nor a policy restrict a keyless signer. |

#### Catalog rules

Catalog rules say who may publish a recipe catalog that AICR reads from
somewhere other than its own binary. They apply in three places:

- [`aicr recipe --require-catalog-evidence` and `aicr evidence index add`](#evidence-for-a-third-party-catalog),
  and their SDK forms, which use a catalog rule to admit the catalog and its
  evidence.
- `aicr recipe verify-catalog --ref` or `--dir`, with `--policy`, which verifies
  a catalog without loading it; see the
  [CLI reference](cli-reference.md#aicr-recipe-verify-catalog).
- The Go SDK's `aicr.WithTrustPolicy`, which applies them when a `Client` loads
  an `OCISource` catalog; see
  [Who published an OCI catalog](../integrator/go-library.md#who-published-an-oci-catalog).

Nothing else reads them. `aicr evidence verify` uses only the `embedded` rule.
Without the evidence gate, `--data`, `--with` and the SDK's directory sources
load a directory without checking any rule.

A rule's `match.source` says how the catalog is identified: an `oci` catalog by
the repository it is pulled from, a `dir` catalog by its content digest. A
policy can hold catalog rules alone, or beside the `embedded` evidence rule:

```yaml
kind: EvidenceTrustPolicy
apiVersion: aicr.run/v1beta1
metadata:
  name: catalogs
spec:
  catalogs:
    # An OCI catalog, selected by the repository it is pulled from.
    - match:
        name: partner-x
        source: oci
        repository: ghcr.io/example/catalogs/
      catalog:
        signers:
          # The publisher's keyless release workflow.
          - class: partner
            keyless:
              issuer: https://token.actions.githubusercontent.com
              identity: '^https://github\.com/example/catalog/\.github/workflows/release\.yaml@refs/tags/v.+$'
          # The publisher's KMS key, as its exported PEM public key.
          - class: partner
            key: {publicKey: keys/partner-catalog.pub}
        transparencyLog: required
    # A local catalog directory, pinned by its content digest.
    - match:
        name: team-overlay
        source: dir
        digest: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```

| Field | Rule |
|-------|------|
| `match.name` | Required. The `metadata.name` the catalog's `registry.yaml` must declare: a lowercase DNS label of at most 63 characters. `nvidia` is refused; it belongs to the built-in rule below. Two rules may share a name when their sources, repositories or digests differ. |
| `match.repository` | Required for `oci`, refused for `dir`. A `registry/path/` prefix that ends in `/` and has no scheme. It selects the rule for every repository below it: `ghcr.io/example/catalogs/` selects `ghcr.io/example/catalogs/partner-x`, but not `ghcr.io/example/catalogs`. The repository is compared in canonical form, without `oci://`, tag or digest, so a Docker Hub short name such as `example/catalog` is `docker.io/example/catalog`. Two `oci` rules whose prefixes overlap, one starting with the other, are refused. |
| `match.digest` | Required for `dir`, refused for `oci`. The directory's content digest: `sha256:` and 64 lowercase hex characters. Two `dir` rules with the same digest are refused. |
| `catalog.signers` | Required for `oci`, refused for `dir`. At least one signer, with the same kinds and checks as `evidence.signers`. |
| `catalog.transparencyLog` | `required` (default) or `ignore`. `ignore` is refused with a `keyless` or `firstParty` signer. |

**The built-in `nvidia` rule.** To an OCI catalog, AICR always applies one
catalog rule that no policy holds or changes; a directory catalog is checked
only against the policy's `dir` rules. The built-in rule admits a catalog that
AICR's catalog release workflow signed keylessly from a release tag:

- issuer `https://token.actions.githubusercontent.com`;
- identity `^https://github\.com/NVIDIA/aicr/\.github/workflows/catalog-release\.yaml@refs/tags/v.+$`;
- source repository `https://github.com/NVIDIA/aicr`;
- a transparency-log entry, which is required.

It admits only a catalog whose `metadata.name` is `nvidia`, and is reported as
`built-in nvidia`. A policy cannot extend it: a rule that names `nvidia` with
`source: oci` or `source: dir`, or an `embedded` rule with a `catalog` block, is
refused when the policy loads. A catalog that declares `metadata.name: nvidia`
is admitted under this rule only.

**How an OCI catalog is checked.** The reference must pin a manifest digest.

1. Before extracting anything, AICR reads the Sigstore bundles attached to the
   artifact as OCI referrers. A bundle counts as a catalog signature only when
   it is a DSSE in-toto statement of SLSA provenance
   (`https://slsa.dev/provenance/v1`) whose `buildType` is
   `https://aicr.run/recipe-catalog/v1` and whose subject digest is the
   artifact's manifest digest. `tools/catalog-release publish` writes that
   statement. Any other bundle, such as an SBOM attestation from the same
   signer, is ignored.
2. Each catalog signature is verified against the built-in rule, then against
   the policy's `oci` rule for the artifact's repository. The first signer that
   verifies admits the catalog.
3. After extraction, the catalog's `registry.yaml` must declare the
   `metadata.name` the admitting rule allows: `nvidia` under the built-in rule,
   or the rule's `match.name` under a policy rule. A catalog that holds
   `artifacts/inventory.yaml` is refused with `INVALID_REQUEST`, with or
   without a policy: an OCI catalog cannot supply an artifact inventory.

With a policy, and always with `verify-catalog --ref`, nothing is extracted
until a signature verifies. A catalog no rule admits, or that declares another
name or none, is refused with `UNAUTHORIZED`. A catalog whose signatures could
not be checked is refused with that failure's own code: referrers the registry
cannot list, a Sigstore trust root that does not load, or a bundle that does
not parse. Referrer reads are capped, and an artifact with more than 32
Sigstore bundle referrers, or more than 16 MiB of referrer manifests and layers
in total, cannot be checked. Without a policy, the SDK's `OCISource` runs the
same check but still loads such a catalog, with a warning, until v2.0.0; see
[`OCISource` loading a catalog no trust rule admits](deprecations.md#ocisource-loading-a-catalog-no-trust-rule-admits).

**What admission means.** Admission says who published the catalog, nothing
more. It does not change how the catalog is used: `OCISource` layers an
admitted catalog over the embedded one, last file wins, as it always has, so an
admitted catalog can still replace files of the embedded `nvidia` catalog. That
no other catalog can claim `nvidia` refers to its declared name and its signer,
not to the files it carries. Review what a publisher ships before you admit
them.

**Directory catalogs.** A `dir` rule pins a directory by its content digest, the
`metadata.catalog.digest` that a recipe resolved with
`--data <dir> --external-only` records with mode `standalone`. The digest
covers the path, size and content of every regular file, VCS metadata
included, with one exception: `artifacts/bindings.yaml` counts only when
another catalog file uses it as data. Empty directories and file modes do not
count. See
[Catalog identity in recipes](../integrator/data-extension.md#catalog-identity-in-recipes)
for the full rules. `aicr recipe verify-catalog --dir`, the SDK's
`VerifyCatalogArtifact` and the
[external-catalog gate](#evidence-for-a-third-party-catalog) check a `dir`
rule's digest and name. All three refuse a directory that holds
`artifacts/inventory.yaml`, and a directory on a case-insensitive filesystem,
such as the macOS default, where the digest cannot be computed.

```shell
# Verify an OCI catalog pinned by its manifest digest, and keep the record.
DIGEST="sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"  # replace with the catalog's manifest digest
aicr recipe verify-catalog --ref "ghcr.io/example/catalogs/partner-x@${DIGEST}" \
  --policy catalog-policy.yaml --report catalog-report.json

# Verify a local catalog directory against the dir rule that pins it.
aicr recipe verify-catalog --dir ./team-overlay --policy catalog-policy.yaml
```

Without `--policy`, `--ref` applies only the built-in rule, so it admits only
AICR's own catalog. A refusal exits non-zero and writes no report. On success,
the command prints the rule that admitted the catalog and what it checked:

```text
catalog verified
  rule:            partner-x (oci ghcr.io/example/catalogs/)
  signer:          https://github.com/example/catalog/.github/workflows/release.yaml@refs/tags/v1.0.0
  class:           partner
  manifest digest: sha256:<hex>
  content digest:  sha256:<hex>
```

#### Publishing a signed catalog

A publisher packages, pushes and signs a catalog with
`tools/catalog-release publish`, the tool AICR's own catalog releases use. Run
it from a clone of `NVIDIA/aicr`, pinned to a commit you have reviewed.
`go run aicr.run/tools/catalog-release@<version>` works only with an AICR
release that contains the tool; v1.5.0 and earlier do not.

`publish` packages the catalog tree that `-dir` names, with `registry.yaml` at
its root, as the OCI artifact `OCISource` reads. The catalog version and the
AICR versions it supports go in as manifest annotations: `catalog-release fetch`
checks that range, and `verify-catalog` and `OCISource` do not. It pushes the
artifact to `-repository` under `-tag`, using the registry credentials in the
standard Docker configuration. With `-sign`, it signs the manifest digest and
attaches the Sigstore bundle to the artifact as an OCI referrer. It writes what
it published to `-out`, `publish.json` by default. Hand consumers the
digest-pinned `reference` recorded there, not the tag.

Set `metadata.name` in the catalog's `registry.yaml` first. Consumers' rules
admit the catalog only under that name, and `nvidia` is reserved.

Without `-signing-key`, `-sign` signs keylessly with the GitHub Actions OIDC
token, so run it in a GitHub Actions job that has the `id-token: write`
permission. The signature carries that workflow's identity, such as
`https://github.com/example/catalog/.github/workflows/release.yaml@refs/tags/v1.0.0`:

```shell
CATALOG_DIR="${PWD}/catalog"                               # the catalog tree, registry.yaml at its root
AICR_COMMIT="0123456789abcdef0123456789abcdef01234567"     # replace with the reviewed NVIDIA/aicr commit
git clone https://github.com/NVIDIA/aicr.git aicr-src
git -C aicr-src checkout "${AICR_COMMIT}"
cd aicr-src
go run ./tools/catalog-release publish \
  -dir "${CATALOG_DIR}" \
  -repository ghcr.io/example/catalogs/partner-x \
  -tag v1.0.0 \
  -version v1.0.0 \
  -aicr-versions '>=1.6.0 <1.7.0' \
  -sign \
  -out publish.json
```

To sign with a KMS key instead, add `-signing-key` with an `awskms://`,
`gcpkms://`, `azurekms://` or `hashivault://` URI. It requires `-sign`, and a
local key file is refused. The KMS provider's credentials come from the
environment, and the signature is recorded in the transparency log, as with
`aicr bundle --signing-key`:

```shell
go run ./tools/catalog-release publish \
  -dir "${CATALOG_DIR}" \
  -repository ghcr.io/example/catalogs/partner-x \
  -tag v1.0.0 \
  -version v1.0.0 \
  -aicr-versions '>=1.6.0 <1.7.0' \
  -sign \
  -signing-key awskms:///alias/partner-catalog \
  -out publish.json

# Export the public key for consumers who verify without KMS access.
cosign public-key --key awskms:///alias/partner-catalog > partner-catalog.pub
```

For offline signing, add `-tlog=false`, as with
`aicr evidence sign --tlog-upload=false`. It requires `-signing-key`, and no
transparency-log entry is written. Consumers then admit the catalog only with a
rule whose `catalog.transparencyLog` is `ignore`; without a transparency log
there is no trusted proof of when the signature was made.

Consumers admit a keyless-signed catalog with a `keyless` signer that pins the
workflow identity, and a KMS-signed one with a `kms` signer naming the key or a
`key` signer holding the exported public key, as in the
[example above](#catalog-rules). `catalog-release fetch` verifies only AICR's
own catalogs: its one rule is the built-in keyless rule, pinned to
`NVIDIA/aicr`, so it refuses a catalog signed with `-signing-key` or by any
other publisher. Consumers verify a third-party catalog through a trust policy,
with `aicr recipe verify-catalog --ref --policy` or `aicr.WithTrustPolicy`.

## Evidence for a Third-Party Catalog

A signature on a catalog says who published it, not that its recipes were
validated. The external-catalog gate adds that check: it returns a recipe from
a third-party catalog only when an index lists signed
[recipe evidence](#recipe-evidence-verification) for that exact recipe, and the
evidence passes under your own trust policy. The gate is opt-in. It does not
change `--require-evidence`, the REST API's `requireEvidence` or the SDK's
`RequirePublishedEvidence`, which check the committed pointers for the embedded
catalog.

Two parties take part:

| Who | What they run |
|-----|---------------|
| The partner that publishes the catalog | Validates its recipes, pushes signed evidence, and runs [`aicr evidence index add`](cli-reference.md#aicr-evidence-index-add) in its CI. The command verifies each bundle under the policy the runner supplies before listing it. |
| The consumer | Runs [`aicr recipe --require-catalog-evidence`](cli-reference.md#external-catalog-evidence-gate), which verifies every candidate entry again, under the consumer's own `--policy`, at the time of use. |

The index only points at bundles, so listing an entry grants no trust. The Go
SDK forms are in
[Requiring evidence for a third-party catalog](../integrator/go-library.md#requiring-evidence-for-a-third-party-catalog).

### Evidence signers on a catalog rule

An `oci` or `dir` [catalog rule](#catalog-rules) may carry an `evidence` block
that names who may sign evidence for that catalog. It has the same fields and
checks as the [`embedded` rule's block](#evidence-trust-policy), including
`transparencyLog`, `registries` and `legacyEvidence`. A rule without one admits
no evidence. On an `oci` rule it sits beside the `catalog` block, which is
still required:

```yaml
kind: EvidenceTrustPolicy
apiVersion: aicr.run/v1beta1
metadata:
  name: partner-x
spec:
  catalogs:
    # The pulled catalog directory, pinned by its content digest.
    - match:
        name: partner-x
        source: dir
        digest: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
      evidence:
        signers:
          - class: partner
            key: {publicKey: keys/partner-evidence.pub}
        registries:
          evidence: [ghcr.io/example/]
```

The class of the signer that verifies is reported; the gate does not require a
particular class.

### Evidence index

An `EvidenceIndex` is a file that lists evidence bundles. It has
`kind: EvidenceIndex` and `apiVersion: aicr.run/v1beta1`:

```yaml
kind: EvidenceIndex
apiVersion: aicr.run/v1beta1
metadata:
  name: partner-x
spec:
  entries:
    - recipe: h100-partner-cloud-training
      recipeDigest: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
      catalog: partner-x
      catalogDigest: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
      bundle:
        oci: ghcr.io/example/evidence
        digest: sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```

| Field | Rule |
|-------|------|
| `metadata.name` | Required. A lowercase DNS label of at most 63 characters. |
| `spec.entries[].recipe` | Optional. The recipe name, for a reader. Not part of the key, and not verified. |
| `spec.entries[].recipeDigest` | Required. The recipe's [v4 digest](cli-reference.md#aicr-evidence-digest), as `sha256:` and 64 lowercase hex characters. |
| `spec.entries[].catalog` | Required. The catalog name. `nvidia` is refused. |
| `spec.entries[].catalogDigest` | Optional. The catalog digest the bundled recipe recorded. It is recorded only, never compared. |
| `spec.entries[].bundle.oci` | Required. The bundle's repository, with an optional `oci://` and tag, and never a digest. A tag is ignored. |
| `spec.entries[].bundle.digest` | Required. The manifest digest the bundle is pulled by. |

The gate looks entries up by (`recipeDigest`, `catalog`). One pair may list
several bundles, and an entry repeating a pair's `bundle.digest` is refused.
The file is one YAML or JSON document of at most 1 MiB. Unknown fields,
repeated keys and keys spelled in another case are refused, and so is any other
`kind` or `apiVersion`, all with `INVALID_REQUEST`.

### Adding an entry

```shell
DIGEST="sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"  # replace with the evidence bundle's digest
aicr evidence index add --index evidence-index.yaml \
  --bundle "ghcr.io/example/evidence@${DIGEST}" \
  --catalog partner-x --policy policy.yaml
```

The command picks the policy rule whose `evidence` block verifies the bundle,
and that rule must have one.

- **With `--catalog-digest sha256:<hex>`**, it picks the `dir` rule whose
  `match.digest` equals the digest, as the
  [gate](#requiring-evidence-at-resolve-time) does for a catalog directory
  (`--data`). That rule must be named `--catalog`. For an OCI catalog loaded
  with the SDK's `OCISource`, the gate selects an `oci` rule by repository
  instead.
- **Without it**, it considers the `dir` and `oci` rules named `--catalog` that
  have an `evidence` block; a rule without one is not a candidate. If their
  blocks are equal, it uses the first such `dir` rule, or else the first such
  `oci` rule. If they differ, it refuses with `INVALID_REQUEST` and names the
  rules. Blocks are compared after the policy's defaults are applied; signer
  order and the spelling of a `publicKey` path count.

`--catalog-digest` selects only `dir` rules. When the differing rules are all
`oci` rules, either give them the same `evidence` block, or pin the catalog's
content digest in a `dir` rule with an `evidence` block and pass the flag.

A policy can hold one `dir` rule per catalog version, so pass the digest of the
version the evidence is for. It is the `content digest` that
`aicr recipe verify-catalog --dir <path> --policy <file>` prints when a rule
admits the directory:

```shell
aicr evidence index add --index evidence-index.yaml \
  --bundle "ghcr.io/example/evidence@${DIGEST}" \
  --catalog partner-x --policy policy.yaml \
  --catalog-digest "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"  # replace with the catalog's content digest
```

The command
pulls the bundle by digest and applies the [admission rule](#admission-rule)
except the recipe match, because there is no resolved recipe: the entry's
`recipeDigest` comes from the bundle, which must therefore be `recipe-evidence`
v4. It creates a missing index file and leaves the file unchanged on any error.
Adding an entry the index already lists, identical in every field, succeeds
without writing.
Entries are written sorted by `recipeDigest`, `catalog` and `bundle.digest`.
Concurrent runs against one file are not serialized; the last writer wins, so
run one at a time.

### Requiring evidence at resolve time

```shell
aicr recipe --data ./catalog --service partner-cloud --accelerator h100 --intent training \
  --require-catalog-evidence \
  --evidence-index evidence-index.yaml \
  --policy policy.yaml -o recipe.yaml
```

Before it looks at any evidence, the gate admits the catalog itself:

- **A directory (`--data`, or `spec.recipe.data` in `--config`).** A `dir` rule
  must pin the directory's standalone content digest, the one
  `--external-only` records, and name its `metadata.name`. Layered and
  `--external-only` use are admitted by the same rule. The gate captures the
  directory again and compares it with what was loaded at startup; any
  difference is refused with `CONFLICT`.
- **An OCI catalog (Go SDK only).** The gate's policy must have the same
  content as the one the `Client` verified the catalog with through
  `WithTrustPolicy`, and select the same rule. A different policy is refused.

It then verifies the index entries for the recipe's digest and the catalog's
name in index order. The first entry that passes admits the recipe, and the
command reports it on stderr:

```text
catalog evidence: <recipe> admitted by <bundle.oci>@<bundle.digest> (signer <identity>, <class>)
```

`<recipe>` is the resolved recipe's name. When the rule's `evidence` block sets
`registries.evidence`, an entry whose `bundle.oci` is under none of those
prefixes is refused before the registry is contacted.

Currency is decided by the recipe digest alone. A change to the resolved
recipe, whether from other criteria or a profile, an edited catalog, or another
`aicr` release, gives a digest with no entry, so the evidence has to be
produced again.

A refusal writes no recipe. Every refusal names what to change:

| Condition | Error code | Exit code |
|-----------|------------|-----------|
| No rule admits the catalog, or the rule has no `evidence` block | `UNAUTHORIZED` | 4 |
| No entry for the recipe digest and catalog | `UNAUTHORIZED` | 4 |
| No entry passes, and at least one was refused | `UNAUTHORIZED` | 4 |
| No entry could be checked, such as a bundle that cannot be fetched | The first entry's code, such as `NOT_FOUND`, `UNAVAILABLE` or `TIMEOUT` | 3, 6 or 5 |
| No entry could be checked because the `--trust-root` file does not load | `INVALID_REQUEST` | 2 |
| The `--data` directory changed after it was loaded | `CONFLICT` | 2 |
| A flag combination, an index or policy that does not load, or a source the gate does not cover (the embedded catalog or `--with`) | `INVALID_REQUEST` | 2 |

A whole gate or `index add` call is limited to 10 minutes, and each entry's
verification to 5.

### Admission rule

An entry passes only when the verifier's recomputed outcome, not the
predicate's own report, shows all of the following. The signature must also
satisfy the rule's `evidence` block.

1. The predicate schema is `1.2.0` or later.
2. The bundle is signed and verifies with exit `0`. Recorded phase failures
   (exit `1`), an unsigned bundle and any refusal fail.
3. The run verdict is `demonstrated`.
4. No check is `withheld`.
5. Every validation phase the recipe declares (`deployment`, `conformance`,
   `performance`) is present, as `demonstrated` or `observed`. `scale` and
   readiness are not counted. A recipe that declares no phases is refused.
6. The bundle's recipe digest equals the resolved recipe's v4 digest.
   `evidence index add` skips this check only.

### Third-party catalog end to end

1. **Partner:** publish and sign the catalog; see
   [Publishing a signed catalog](#publishing-a-signed-catalog). For offline
   signing use `-tlog=false`, described there.
2. **Consumer:** verify it by digest with
   `aicr recipe verify-catalog --ref --policy`, which prints the content
   digest. The policy needs an `oci` rule with a `catalog.signers` block.
3. **Consumer:** pull the same `repo@sha256:<manifest digest>` that was passed
   to `--ref` into a directory (for example with `oras pull`), and add a `dir`
   rule that pins the content digest step 2 printed and carries the `evidence`
   block.
4. **Partner:** resolve a recipe from the catalog with `--data`, validate it
   with `aicr validate --emit-attestation`, and sign and push the bundle (see
   [Publishing Recipe Evidence](../contributor/evidence-publishing.md)).
5. **Partner:** list the bundle with `aicr evidence index add`, and publish the
   index file to consumers. The command needs the partner's own policy with an
   `evidence` block for the catalog; see [Adding an entry](#adding-an-entry).
6. **Consumer:** resolve with `--require-catalog-evidence`.

[`demos/third-party-catalog.md`](https://github.com/NVIDIA/aicr/blob/main/demos/third-party-catalog.md)
and its script,
[`demos/third-party-catalog-demo.sh`](https://github.com/NVIDIA/aicr/blob/main/demos/third-party-catalog-demo.sh),
run this flow on one Linux machine with a local KMS and registry. The same flow
runs in CI; see the
[suite README](https://github.com/NVIDIA/aicr/blob/main/tests/chainsaw/signing/catalog-evidence-kms-ministack/README.md).

## Per-Source Pointer Layout and the Signer Allowlist

Committed evidence pointers are **per-source** so two parties can attest to the
same recipe without overwriting each other. The on-disk layout is add-only and
immutable (ADR-007; issue [#1347](https://github.com/NVIDIA/aicr/issues/1347)):

```
recipes/evidence/<recipe>/<src>/<bundle-digest>.yaml   # one immutable pointer per run
recipes/evidence/allowlist.yaml                            # maintained signer allowlist
```

Each file is a single-attestation V1 pointer — the same schema that
`aicr evidence verify` already consumes. The `<src>` segment is a stable slug
derived from the signer OIDC identity recorded in the pointer — the first 32 hex
characters (128 bits) of `sha256(issuer + "\n" + identity)`. Because the slug is
computed from the signer fields rather than chosen freely, the
`Evidence Pointer Contract` CI job recomputes the slug from each pointer's own
signer block and rejects any file that does not live under the directory its
signer hashes to.

> **Where cryptographic trust enters (#1535).** The on-disk
> pointer-contract merge gate is *structural*: it derives the slug from the
> signer fields the pointer declares and checks path ownership + allowlist
> membership, but does not itself verify a signature. Cryptographic trust is
> enforced **after merge, at ingest** (`evidence-ingest.yaml`), which verifies
> the signature pinned to the claimed signer and cross-checks the certificate
> before any result is counted — so a pointer that lied about its signer passes
> the gate but fails ingest. See
> [#1535](https://github.com/NVIDIA/aicr/issues/1535) and ADR-007.

Consumers discover a recipe's evidence by glob —
`recipes/evidence/<recipe>/*/*.yaml` — and aggregate across sources; nothing is
ever modified in place.

The **allowlist** (`recipes/evidence/allowlist.yaml`) is the trust root. It
pins, per class — `first-party`, `community`, `partner` — the signers that may
contribute corroborating evidence. Community and partner entries are keyed by
the one-way `source` slug only — the cleartext identity (e.g. a personal
email) is **never** stored in the *allowlist*; an optional non-PII `label`
(e.g. a GitHub handle) is for display and may be omitted. (The committed
pointer and Rekor still carry `signer.identity` — see the note below — so a
contributor is not anonymous.)
First-party entries pin a tightly-bounded anchored `identityPattern` whose
issuer/org/repo/workflow segment is literal (a wildcard is permitted only in
the ref) — these are CI workflow URLs, not personal identities. The classes
are disjoint and no two entries overlap, so a verified signer classifies
exactly one way. A verified signer that is **not** listed is admitted as
*reported* only — it never counts toward corroboration.

(Only the **allowlist** is slug-only — its loader rejects a stray `identity:`
field. Committed **pointers** (`recipes/evidence/<recipe>/<src>/*.yaml`) do
carry `signer.identity`, and keyless Sigstore also records it in the public
Rekor log, so the signer identity is public regardless. Sign with a
non-personal identity — a GitHub `users.noreply.github.com` address or CI's
ambient OIDC — not a personal email.)

First-party AICR CI (the UAT workflows) signs with the GitHub Actions OIDC
issuer and **ingests evidence directly** — it does not commit a per-run pointer,
which would churn `main` nightly. Committed per-source pointers are therefore
the community/partner channel.

### Contributing evidence (community / partner)

1. Run `aicr validate --emit-attestation` and push the signed bundle to a
   registry you control. The command prints a `copyTo` hint with the exact
   per-source destination path.
2. Open a PR that adds **your own** pointer file under
   `recipes/evidence/<recipe>/<src>/` — alongside, never replacing, any
   other party's — plus a slug entry (`source:` + `issuer:`, optional
   `label:`) for your signer in the correct class of
   `recipes/evidence/allowlist.yaml`. The `<src>` slug is printed in the
   `copyTo` hint; use that same value as `source:`.
3. Maintainer review (enforced by `CODEOWNERS`) is the trust gate; the
   `Evidence Pointer Contract` job verifies the path-ownership and allowlist
   invariants before merge.

A tag-only OCI reference is refused by default because tags are
registry-rewritable; pass the pointer file (which carries the digest) or a
digest-pinned ref instead. See the
[`aicr evidence verify`](cli-reference.md#aicr-evidence-verify) reference for the
full input-detection rules and the `--allow-unpinned-tag` escape hatch.

## JSON Output for CI

Both verifiers emit machine-readable JSON for pipeline gating.

```shell
RECIPE="h100-eks-ubuntu-training"                                                 # replace with the pointer's recipe segment
SRC="0123456789abcdef0123456789abcdef"                                            # replace with the pointer's signer segment
DIGEST="sha256-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"  # replace with the pointer's file name, without .yaml
# Bundle verification as JSON.
aicr verify ./my-bundle --format json

# Evidence verification as JSON to a file.
aicr evidence verify "recipes/evidence/${RECIPE}/${SRC}/${DIGEST}.yaml" --format json -o result.json
```

`aicr evidence verify` exits `0` when every check passes, `2` when the
bundle is invalid, recorded validator results show failures, or, with
[`--strict-results`](cli-reference.md#aicr-evidence-verify), the recomputed
results fail strict results, `5` when
verification could not complete because the bundle was not readable (a dead
mount or an unreachable registry) or the results recount did not finish before
the deadline, and `9` when the run was aborted by the
operator. The last two are deliberately distinct process codes: nothing was
proven about the bundle in either case, so a gate must not reject the artifact.
Retry the `5` case; a `9` means someone stopped the run on purpose. The JSON
output's `exit` field further distinguishes recorded phase failures (`1`) from
an invalid bundle (`2`), so a shell consumer can branch on it. Write the JSON to
a file and read the `exit` field from it rather than piping `aicr evidence
verify` straight into `jq`: under `set -o pipefail` (common in CI) the verifier's
non-zero exit would otherwise propagate through the pipeline and abort the script
before the `case` runs. The `|| true` keeps that exit from tripping `set -e`:

```shell
RECIPE="h100-eks-ubuntu-training"                                                 # replace with the pointer's recipe segment
SRC="0123456789abcdef0123456789abcdef"                                            # replace with the pointer's signer segment
DIGEST="sha256-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"  # replace with the pointer's file name, without .yaml
rm -f result.json
aicr evidence verify "recipes/evidence/${RECIPE}/${SRC}/${DIGEST}.yaml" --format json -o result.json || true
if [ ! -s result.json ]; then
  echo "verifier wrote no result — treat as a failure"; exit 1
fi
case "$(jq '.exit' result.json)" in
  0) echo "evidence valid" ;;
  1) echo "validator phases failed"; exit 1 ;;
  2) echo "bundle invalid"; exit 1 ;;
  3) echo "no verdict reached (infrastructure fault or aborted) — retry, do not reject"; exit 3 ;;
  *) echo "unrecognized verdict — treat as a failure"; exit 1 ;;
esac
```

## Monitoring Your Signing Identity

Verification is only half the picture. It proves that an artifact you hold came
from the identity you expect, but it cannot tell you that somebody else signed
something *as you*: an entry in the transparency log under your signing identity
that you did not produce may indicate the identity was used without you. Keyless signing
leaves no local trace of a signing event, so the log is the only place that
misuse shows up. For what each signing mode records and how to watch for it, see
[Monitoring Your Signing Identity](../integrator/supply-chain-verification.md#monitoring-your-signing-identity).

## Troubleshooting Common Failures

**Certificate chain errors / stale trusted root.** Sigstore rotates signing
keys a few times per year. If verification fails with certificate-chain errors,
refresh the local trusted root:

```shell
aicr trust update
```

**`--key` cannot reach the KMS provider.** A KMS URI requires provider
credentials in the environment. If you only need to verify (not sign), export
the public key once with `cosign public-key --key <kms-uri>` and pass the local
PEM file to `--key` instead; see [Local PEM Key Verification](#local-pem-key-verification).

**Tag-only OCI reference refused.** `aicr evidence verify` rejects tag-only
references because tags are registry-rewritable. Pass the committed pointer file
(which carries the `sha256:` digest) or a digest-pinned ref (`...@sha256:<hex>`).

**Trust level lower than expected.** A bundle created without `--attest` caps at
`unverified`; a bundle built with external `--data` caps at `attested`. If you
require a stricter level, re-create the bundle with attestation and without
external data, then verify with `--min-trust-level verified`. If an older
bundle has an incomplete `checksums.txt`, regenerate it; listed-digest checks
cannot establish closed-world trust.

**Private-Sigstore-signed bundle won't verify.** A bundle signed against a
private Fulcio/Rekor needs that infrastructure's trusted root. Pass it with
`aicr verify --trust-root ./trusted_root.json`. See
[Privately-Signed Bundle Verification](#privately-signed-bundle-verification).
