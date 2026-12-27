# Publishing Recipe Evidence

Recipe evidence is a signed bundle that records a recipe's validator results
and binds them to a signer's identity (it attests the recorded result, not that
a specific cluster existed). Producing it has two legs:

1. **Validate + push (network-light).** Runs where the cluster lives —
   often a corporate VPN. Captures a snapshot, runs the validators, builds
   the bundle, and pushes it to an OCI registry.
2. **Sign (Fulcio-bound).** Signs the pushed bundle with keyless OIDC
   (Sigstore Fulcio + Rekor) and records the signature in the committed
   pointer.

The two legs need different network access, and the signing leg is the one
contributors most often can't complete locally.

## Validator image provenance

**On a release or merged-`main` build, pass no `AICR_VALIDATOR_IMAGE_TAG`.**
The binary already resolves an immutable validator tag on its own — `:vX.Y.Z`
for a release build, `:sha-<commit>` for a `main`-tip build — and the override
replaces it unconditionally, including over a release tag.

That matters more here than in an ordinary validate run, because the predicate
identifies a validator image without a
[recorded digest](#recorded-validator-digests) by *tag alone*, and one without
a recorded platform by a digest that may name only its multi-arch index. Once `:edge`
advances, the bundle's claim about that validator code is no longer true, and
nothing in the bundle records that. This is not hypothetical. `:edge` has been
observed moving to a commit with a breaking rename about 75 minutes after a
run it was recorded in, and moving twice within a single working session
([#2873](https://github.com/NVIDIA/aicr/issues/2873)).

`aicr validate --emit-attestation` therefore **fails closed** on a mutable
validator tag that lacks a recorded digest or platform:

```text
[INVALID_REQUEST] refusing to emit evidence naming validator images that are not
immutably pinned: ghcr.io/nvidia/aicr-validators/performance:edge: validator
image tag can be repointed after the run, leaving the attestation unverifiable
```

(One line in the terminal; wrapped here.)

An image whose run recorded its digest and platform passes on any tag (see
[Recorded validator digests](#recorded-validator-digests)). Otherwise its
reference qualifies two ways, and only two:

1. **It is digest-pinned** (`name@sha256:…`), from any registry. A digest is
   self-verifying, so no promise about the publisher is needed.
2. **It carries a tag AICR's CI freezes _and_ lives under
   `ghcr.io/nvidia/aicr-validators/`** — `:vX.Y.Z` and its pre-releases
   (`on-tag.yaml`), `:sha-<full-40-char-commit>` (`on-push.yaml`), or
   `:uat-<run-id>` (the UAT lanes).

The second half of that is the part worth internalizing: **tag syntax is not
proof of immutability.** `example.com/validators/performance:v1.0.0` looks
exactly like a release pin and means nothing — no workflow in this repository
governs how that registry moves its tags, and it may repoint `:v1.0.0`
whenever it likes. The same applies to a mirror of AICR's own validator images reached
via `AICR_VALIDATOR_IMAGE_REGISTRY`, and to any validator supplied by an
external catalog. Those must be pinned by digest to vouch for provenance.

Everything else is mutable: `:edge`, `:latest`, a bare `:1.0.0` with no `v`, a
leading-zero `:v01.0.0`, a short `:sha-` prefix, an untagged ref, and any tag
or registry the allowlist does not recognize. It is an allowlist precisely so
a shape nobody anticipated fails closed rather than slipping through.

Use `:edge` only when `:sha-<commit>` is genuinely unpublished (a
feature-branch build, or right after a docs-only merge to `main`, which
publishes no image). Check before assuming it is:

```shell
crane digest ghcr.io/nvidia/aicr-validators/performance:sha-$(git rev-parse origin/main)
```

If it resolves, drop the override and re-run — that is all the correction
takes. When you genuinely must publish a moving tag whose digest or platform
was not recorded, pass
`--allow-mutable-validator-tags` and **say so in the PR body**, naming which
tag and why no immutable one was available. A reviewer cannot otherwise tell a
deliberate exception from an override left over from a previous command.

On the CLI the opt-out is a flag only — no environment variable, no
config-file key. That is deliberate: an override exported once for a throwaway
run is exactly how `:edge` reached committed evidence in the first place, and a
guard that can be switched off by an inherited variable is not a guard. (Go
callers set `EvidenceOptions.AllowMutableValidatorTags` explicitly, which is
the same deliberate per-call act — see the
[Go library guide](../integrator/go-library.md#what-evidenceattestationoptions-does-and-does-not-carry).)

### Recorded validator digests

Each check records its validator image in the CTRF `images` field, with the
registry digest from the pod's `containerStatuses[].imageID` and the `os/arch`
the image's own process printed on its `##AICR-PLATFORM##` line. Only the
inference performance check reports an image it launches, its `aiperf-bench`
pod, with the `##AICR-IMAGE##` sentinel. See
[Stdout sentinels](validator.md#stdout-sentinels).

`validatorImages` lists each distinct image, digest and platform in the
bundled CTRF reports, after redaction. The catalog supplies only
`validatorCatalogVersion`.

- A check records its validator image once its Job is created, even if it
  skips itself in its pod.
- A check skipped before its Job was created (`--no-cluster`,
  `--skip-check`), or whose Job failed to deploy, records nothing.
- Other pods a check launches, such as NCCL or conformance probe pods, are
  never listed, so the mutable-tag check does not cover their images.
- Cluster workload images from the snapshot are never listed.

The digest is what the kubelet pulled, not what the tag resolves to now.
containerd reports the multi-arch index digest. Other runtimes may report the
node platform's manifest digest. Either way the digest identifies the image
that ran only together with `platform`, so the mutable-tag check treats an
entry as pinned only when it has both.

A check whose pod could not be read, or whose image was side-loaded into kind,
records no digest. A check records no platform when its output was not read,
or its log lacks the stamp `validators.Run` writes with the Job's result nonce,
without which the orchestrator ignores `##AICR-PLATFORM##` lines. That includes
a custom `--data` validator not built on `validators.Run`, a validator image
from a release that predates the nonce, and a log the kubelet rotated past the
stamp. Each such image is listed even when another run recorded its digest and
platform, so it still gets the mutable-tag check. Unset
`AICR_VALIDATOR_IMAGE_TAG` so an immutable tag resolves, pin a catalog image by
digest, or pass `--allow-mutable-validator-tags`. A launched image such as
`aiperf-bench` is not a catalog entry, so only the first and last apply to it.

A launched image is listed only from a result whose log holds that stamp.
Without it the orchestrator drops every `##AICR-IMAGE##` line, so the image is
missing from `validatorImages` and the BOM, and the mutable-tag check never
sees it.

## Predicate schema 1.2.0 fields

Predicate `schemaVersion: 1.2.0` adds the run's classified outcome, the
[run outcome](../user/cli-reference.md#run-outcome) of `aicr validate`
projected onto these fields. The per-phase fields are required on each phase
that `run.phases` names.
[`aicr evidence verify`](../user/cli-reference.md#aicr-evidence-verify) rejects,
with class `schema`, a predicate that is missing a required field, and a
predicate older than `1.2.0` that carries any of these fields.

| Field | Required | Meaning |
|-------|----------|---------|
| `resultVocabulary` | Yes | Version of the classifier rules the outcome was classified under. `aicr` writes `1`, and verify rejects a value it does not know. |
| `run.phases` | Yes | The requested phases, in run order. May be empty. An unknown or repeated phase is rejected, and the list must name the same phases as the `phases` keys. |
| `run.failFast` | No | The run's fail-fast setting. Omitted when the producer did not give it. A `false` beside a check that was not run because of fail-fast is rejected. |
| `run.failOnError` | No | The run's fail-on-error setting, recorded as given. Omitted when the producer did not give it. |
| `run.strictResults` | No | The run's strict-results setting, recorded as given. Omitted when the producer did not give it. |
| `run.withheld` | No | Names of the checks classified `withheld` in any phase, sorted and unique. Omitted when there are none. |
| `run.verdict` | Yes | The highest-precedence state among the requested phases (`failed`, then `indeterminate`, `incomplete`, `demonstrated`, `observed`, `skipped`); `skipped` when no phase was requested. |
| `checklistVersion` | No | CNCF AI Conformance checklist version the run rendered a submission for, recorded as given. Omitted when the run rendered none. |
| `phases.<phase>.state` | Yes | The phase's state. |
| `phases.<phase>.expected` | Yes | The phase's declared checks, in recipe order; `[]` when it declares none. |
| `phases.<phase>.results` | Yes | The phase's count of checks per result word, unexpected results included, listing only nonzero counts; `{}` when it has none. |

The verifier recomputes `run.verdict`, `run.withheld` when present, and each
phase's `state`, `expected` and `results` from the bundled `recipe.yaml` and
`ctrf/<phase>.json` reports, and rejects any disagreement with class
`integrity`. `failOnError`, `strictResults` and `checklistVersion` are recorded
as given, because the reports hold nothing to check them against.

## Signing needs v1.6 or later for schema 1.2.0

A bundle with predicate `schemaVersion: 1.2.0` must be signed, by
`aicr evidence publish` or `aicr evidence sign`, with v1.6 or later. An older
binary re-encodes the predicate and drops the fields it does not know, and
[`aicr evidence verify`](../user/cli-reference.md#aicr-evidence-verify) then
rejects the signed result as missing required fields (class `schema`). This
matters when the signing leg builds `aicr` from a fork: update the fork before
signing. From v1.6, both commands sign the on-disk predicate verbatim.

## The Fulcio connectivity problem

Keyless signing reaches `fulcio.sigstore.dev` and `rekor.sigstore.dev`.
**Corporate VPNs and some home networks block TLS to these hosts** — the
connection is rejected at the IP level upstream, not by AICR. The symptom
is a hang or a TLS/connection-reset error during the sign step, even though
`aicr validate` and the registry push succeed.

This is not an AICR bug and AICR cannot work around it; the block is on the
path to Sigstore's public-good infrastructure. Contributors have reported
needing a phone hotspot to sign from a laptop.

## Recommended path: split the legs, sign in CI

The fix is to keep the network-light leg local and move only the
Fulcio-bound leg to GitHub Actions, where Sigstore is reachable. The signer
identity becomes your fork's GitHub Actions OIDC identity rather than a
personal one.

### 1. Validate and push an unsigned bundle (local, on VPN)

```shell
SLUG="h100-eks-ubuntu-training"  # replace with the target overlay's file name, without .yaml
OWNER="my-github-user"           # replace with your fork's GitHub owner
aicr snapshot -o snapshot.yaml
aicr validate \
  -r "recipes/overlays/${SLUG}.yaml" \
  -s snapshot.yaml \
  --emit-attestation ./out \
  --push "ghcr.io/${OWNER}/aicr-evidence" \
  --no-sign
RECIPE="h100-eks-ubuntu-training"  # replace with the recipe: field of ./out/pointer.yaml
cp ./out/pointer.yaml "recipes/evidence/${RECIPE}.yaml"
```

**Profiled families (the AKS and GKE `gpuStack` recipes)** need two
adjustments, because validating the raw overlay resolves only the
declaration default and `aicr validate` has no `--profile` flag:

```shell
RESOURCE_GROUP="my-resource-group"  # AKS only: replace with your cluster's resource group
CLUSTER="my-cluster"                # replace with your AKS or GKE cluster name
INTENT="training"                   # replace with training or inference, from the target overlay's criteria
GPU_STACK="azure-managed"           # replace with the profile to attest: azure-managed or operator-managed (AKS), gke-default, bundle-installer, or dra (GKE)
# AKS only: capture the pool projection first.
az aks nodepool list -g "${RESOURCE_GROUP}" --cluster-name "${CLUSTER}" -o json > pools.json
aicr snapshot --aks-gpu-pools pools.json -o snapshot.yaml
# GKE gke-default: a plain `aicr snapshot -o snapshot.yaml` suffices.
# GKE bundle-installer and dra: also capture the pool projection.
#   gcloud container node-pools list --cluster "${CLUSTER}" --format=json > pools.json
#   aicr snapshot --gke-gpu-pools pools.json -o snapshot.yaml
aicr recipe -s snapshot.yaml \
  --intent "${INTENT}" \
  --profile "gpuStack=${GPU_STACK}" \
  -o recipe.yaml
# Add --platform <kubeflow|dynamo|slurm> ONLY when the target leaf's
# criteria pin one (e.g. h100-gke-cos-training is platformless — no flag).
aicr validate -r recipe.yaml -s snapshot.yaml ... # rest as above
```

On AKS, capture the snapshot with the pool projection (resolution fails
closed without the `K8s.aks-gpu-pools.gpu-driver` reading); on GKE the
plain snapshot already carries the node labels `gke-default`'s constraint
reads, but `bundle-installer` and `dra` also need the `--gke-gpu-pools`
projection
(resolution fails closed without the `K8s.gke-gpu-pools.gpu-driver-installation`
reading). Then hydrate the recipe with the target leaf's criteria AND the
profile selection, and validate that recipe. A v2 pointer records its
selection in a `profile:` field — replay it verbatim. Legacy v1 pointers
(`schemaVersion: 1.0.0`, e.g. the pre-profile `h100-gke-cos-training`
pointers) predate profiles and carry no such field: converting one to
profiled evidence selects the value from the **target cluster** — the
profile the refreshed evidence is meant to attest — not from anything in
the legacy pointer. This hydrated-recipe path is the only way to regenerate
`bundle-installer` or `dra` evidence (on GKE, validating the raw overlay
selects the `gke-default` default, whose
`!gke-no-default-nvidia-gpu-device-plugin` constraint fails against those
values' labeled pools).
State `--intent` (and `--platform` when the leaf pins one — omit it
otherwise) explicitly: the snapshot fingerprint supplies service,
accelerator, and OS, but intent and platform are author-selected and
default to `any`, so omitting them hydrates a different recipe identity
than the slug you mean to refresh. Read them off the target overlay's
`criteria:` block (or the pointer's recipe slug).

`--no-sign` skips all OIDC/Fulcio/Rekor work, so this runs even where
Sigstore egress is blocked. It pushes the content-addressed bundle and
writes a pointer with an empty `signer` block.

Commit it **flat** at `recipes/evidence/<recipe>.yaml` (where `<recipe>` is
the pointer's `recipe:` field). This is the *only* committable location for
an unsigned pointer: the nested per-source path
`recipes/evidence/<recipe>/<src>/<digest>.yaml` includes a `<src>`
segment derived from the **signer**, which a `--no-sign` pointer does not yet
have. The signing leg below relocates the pointer to that nested path once it
is signed. See
[`aicr validate`](../user/cli-reference.md#aicr-validate) and
[`aicr evidence publish`](../user/cli-reference.md#aicr-evidence-publish)
(which also accepts `--no-sign` if you push as a separate step).

> **Make the registry package public.** The signing step (and the
> repository's evidence gate) pull the bundle back to sign and verify it.
> If your fork's `aicr-evidence` package is private, the pull fails with an
> HTTP **403** and the gate reports `registry-forbidden`. On GHCR, set the
> `aicr-evidence` package visibility to **public** under your account's
> *Packages* settings. Any OCI-1.1 registry works; it just has to be
> readable.

> **Grant the fork's Actions write access to the package.** Signing in CI
> *attaches* the signature as an OCI referrer — a registry **write**, separate
> from the public-read above. Two GHCR prerequisites the signing leg needs:
> 1. The package's **Actions access** must include your fork repo with the
>    **Write** role (GHCR package → *Settings* → *Manage Actions access* → add
>    your fork). Without it the attach fails with HTTP **403** even though
>    `packages: write` is granted in the workflow.
> 2. A package first pushed from a local `aicr validate --push` may be linked
>    to **NVIDIA/aicr** (the chart/repo it was built against) rather than your
>    fork. Re-link it to your fork (GHCR package → *Settings* → *Change
>    repository*) so your fork's Actions token is authorized. The first push
>    from the fork's own CI links it correctly.

### 2. Commit the unsigned pointer and push your branch

```shell
RECIPE="h100-eks-ubuntu-training"  # replace with the pointer's recipe: field
git add "recipes/evidence/${RECIPE}.yaml"
# Every commit from every contributor must be both signed off (-s, DCO) and
# cryptographically signed (-S). See CONTRIBUTING.md.
git commit -s -S -m "evidence: ${RECIPE} (unsigned; sign in CI)"
git push
```

`aicr evidence verify` reports an unsigned pointer as a non-failing
**pending signature** state, so an in-flight PR is not flagged as broken.

### 3. Sign in your fork via GitHub Actions

The **Recipe Evidence: Sign** workflow (`.github/workflows/evidence-publish.yaml`)
runs two ways in your fork:

- **Automatically** when you push a change under `recipes/evidence/**` to any
  branch other than your default — so step 2's push usually triggers it for you.
- **Manually** from your fork's *Actions* tab (`workflow_dispatch`, no inputs) —
  use this to re-run after making the registry package public, or if the auto-run
  didn't fire.

The auto-trigger is fork-only (it never runs on the canonical repo) and skips its
own signing commit, so it can't loop. The workflow:

- discovers every flat pointer in `recipes/evidence/*.yaml` with an empty
  `signer` (i.e. unsigned),
- signs the bundle each one already references using the runner's ambient
  OIDC token and **relocates** the now-signed pointer to its canonical
  per-source path `recipes/evidence/<recipe>/<src>/<digest>.yaml`
  ([`aicr evidence sign --relocate`](../user/cli-reference.md#aicr-evidence-sign)),
- commits the move back to the branch.

It is a clean no-op when there are no flat pointers, and it fails with a
clear message if it cannot pull a bundle (the public-package requirement
above). Pull the commit it pushes (`git pull`) — your PR now carries a
**signed, nested** pointer (the flat pending file is gone). The *bundle* is
signed; the commit-back is created through GitHub's `createCommitOnBranch`
API, so GitHub applies its web-flow signature and it shows **Verified** (the
DCO sign-off is preserved). The evidence trust anchor remains the Sigstore
bundle signature, verified by `aicr evidence verify` — independent of the
git commit's signature status.

> **Run this leg before merge.** The blocking per-source contract gate
> requires a **signed, nested** pointer; it rejects a flat pending pointer
> still sitting at the evidence root. That is deliberate — an unsigned pointer
> must not merge to `main`, where the fork-only sign workflow would never run
> to complete it. So a PR whose pointer is still flat stays red until this leg
> signs and relocates it (and you `git pull` the commit-back). Local tooling
> can validate the transient flat state with
> `evidence-pointercheck --allow-pending`, but the merge gate does not set it.

> The workflow declares `id-token: write` in its own `permissions:` block —
> it is not a default. Your fork must have GitHub Actions enabled and not
> restrict workflow OIDC token issuance (the default fork setting allows it).
>
> Avoid pushing other commits to the branch while the workflow runs: it
> commits the patched pointers back, and a concurrent push would cause a
> non-fast-forward — re-dispatch after `git pull` if that happens.

### 4. Add your signer to the allowlist

A signed, nested pointer is **not** sufficient on its own. The contract gate
also requires the pointer's claimed signer to be listed in
[`recipes/evidence/allowlist.yaml`](https://github.com/NVIDIA/aicr/blob/main/recipes/evidence/allowlist.yaml) as a
`community` or `partner` entry; an unlisted signer is rejected (it would only
ever count as "reported", never corroborating). Your fork's GitHub Actions OIDC
identity is a **new signer** that the existing entries do not cover, so you must
add it in the same PR.

The entry is keyed by the one-way `source` slug — the exact `<src>` directory
the signing leg just created under `recipes/evidence/<recipe>/<src>/`. Add it
under the `community` class (no cleartext identity; an optional `label` may
carry a non-PII handle):

```yaml
# recipes/evidence/allowlist.yaml
community:
  - issuer: https://token.actions.githubusercontent.com  # required
    source: <src>          # the <src> directory segment from step 3
    label: <your-gh-handle> # optional, non-PII
```

See the header of `recipes/evidence/allowlist.yaml` and
[artifact verification](../user/artifact-verification.md) for the anti-sybil
rules; maintainer review of this entry is the trust gate.

> **Regenerate the embedded pointer index.** The binary embeds pointer
> presence in `pkg/evidence/index/pointers.yaml` (recipe id, source slug,
> signer class). `TestPointersYAMLMatchesTree` fails when a new recipe
> directory or signer slug lands under `recipes/evidence/` and that file was
> not updated. The sign workflow does not regenerate it. After the signed
> pointer and the allowlist entry are both on the branch:
>
> ```shell
> AICR_UPDATE_EVIDENCE_INDEX=1 go test ./pkg/evidence/index/ -run TestPointersYAMLMatchesTree -count=1
> go test ./pkg/evidence/index/ -run TestPointersYAMLMatchesTree -count=1
> ```
>
> The first command rewrites `pointers.yaml` and fails on purpose, so the
> next run embeds the new file. Commit `pointers.yaml` with the evidence
> change. Then run `make recipe-health-docs` and commit the regenerated
> `docs/user/recipe-health.md`, so the recipe's Signer class column shows
> the class of the new pointer.

Only keyless signers count. Evidence signed with a KMS key
(`--signing-key`) records `signer.issuer: key`, and the contract gate rejects
it however the allowlist reads, because the allowlist pins OIDC identities and
has no way to say which public key a contribution must carry. Key-signed
evidence is for private verification with
[`aicr evidence verify --key`](../user/artifact-verification.md#key-signed-evidence).

## Fallback: split the legs locally

If you have a host with Sigstore egress (a jump box, CI runner, or
hotspot), you can run the signing leg there instead of in Actions:

```shell
SLUG="h100-eks-ubuntu-training"  # replace with the target overlay's file name, without .yaml
OWNER="my-github-user"           # replace with your fork's GitHub owner
# On VPN, where the cluster is: produce an unsigned bundle.
aicr validate -r "recipes/overlays/${SLUG}.yaml" -s snapshot.yaml --emit-attestation ./out
# Profiled families (AKS/GKE gpuStack): validate the hydrated recipe
# instead, built from an --aks-gpu-pools snapshot (AKS; a plain snapshot
# on GKE) with the target leaf's criteria and the pointer's recorded
# --profile selection (see above):
#   aicr recipe -s snapshot.yaml --intent <intent> [--platform <platform>] \
#     --profile gpuStack=<value> -o recipe.yaml
#   aicr validate -r recipe.yaml -s snapshot.yaml --emit-attestation ./out
# The h100 GKE kubeflow training leaf ships torch-distributed-tcpxo, which
# requires the ordered GPU-NIC interface mapping — overlay-direct validate/
# bundle/evidence-digest fails closed on it (auto-hydration supplies none).
# Hydrate first and add --gke-tcpxo-interfaces eth1=<net>,...,eth8=<net>:
#   aicr recipe -s snapshot.yaml --intent training --platform kubeflow \
#     --profile gpuStack=<value> --gke-tcpxo-interfaces eth1=<net>,...,eth8=<net> -o recipe.yaml

# Off VPN, where Sigstore is reachable: sign, push, and write the pointer.
aicr evidence publish ./out --push "ghcr.io/${OWNER}/aicr-evidence"
```

`aicr evidence publish` signs the pointer, so commit it directly at its
**canonical per-source path**, not flat. The command logs the exact
destination (`copyTo=…`) — copy the pointer there:

```shell
# The path is recipes/evidence/<recipe>/<src>/<digest>.yaml; <src> is
# derived from your signer identity. Use the copyTo path the command printed.
DEST="recipes/evidence/h100-eks-ubuntu-training/0123456789abcdef0123456789abcdef/sha256-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef.yaml"  # replace with the printed copyTo path
mkdir -p "$(dirname "${DEST}")"
cp ./out/pointer.yaml "${DEST}"
```

The flat commit-then-CI-sign flow above is only for the unsigned case: a
signed pointer already has the signer the `<src>` segment derives from, so
it goes straight to its nested path and needs no relocation. The *bundle* is
content-addressed, so its bytes (and `bundle.digest`) are identical regardless
of which host ran which leg — but the committed *pointer path* still depends on
the signer: `<src>` is derived from your signing identity, so a different
signer lands the pointer under a different `<src>` directory.

## Which digest the staleness gate compares

The gate reads the committed pointers under `recipes/evidence/`. A pointer carries the
digest of the recipe its signer validated:

- A pointer made with `aicr validate -r recipes/overlays/<slug>.yaml` (the contributor path above) carries the hydrated overlay digest.
- A pointer records a `profile:` whenever its signed recipe carries `metadata.selectedProfile`: an explicit `--profile` selection, or the declared default of a profiled family (AKS, GKE, OKE and others), whether the signer validated an overlay, a snapshot-hydrated recipe or a bundle's `recipe.yaml`. The gate compares it against the overlay hydrated with that profile.
- A UAT lane validates the bundle's `recipe.yaml` ([#2848](https://github.com/NVIDIA/aicr/issues/2848)) and signs that digest, but lane evidence is ingested by reference and never reaches this gate, so no committed pointer is known to carry the bundle digest today.

For every pointer the gate computes the hydrated overlay digest with `aicr evidence digest -r <overlay>`.
For a pointer without a recorded `profile:`, or one whose profile is the overlay's default, it also bundles the
overlay with `aicr bundle -r <overlay>` and computes the digest of the bundle's `recipe.yaml`. A row is current
when the signed digest equals either digest.

A change to a component the default bundle deploys changes both digests, so the row reads as stale. The
bundle's `recipe.yaml` leaves out components the bundle drops, such as a component the recipe disables
(`enabled: false`) or `dra-node-labeler` without the eviction opt-in, so a change confined to one of them
changes only the overlay digest and a pointer signed over the bundle still reads as a match. A component the
selected profile turns off stays in `recipe.yaml`, so a change to it changes both digests. An edit inside a file the recipe
references changes neither digest: the recipe records `valuesFile` and `manifestFiles` as paths, so the row
still reads as a match. A match cell names the digest that matched. A stale cell prints
both digests by name and what was compared.

- `aicr bundle` takes no `--profile` and applies the overlay's default profile, so the bundle digest also serves a pointer whose recorded `profile:` is that default (for example `gpuStack=azure-managed` on the AKS overlays). The gate recognizes the default because the overlay hydrated with it has the same digest as the overlay hydrated with no selection. A pointer with any other profile is compared against the overlay digest only, and no bundle is built or warned about for it. One bundle per overlay serves all of its pointers.
- The bundle is built with default settings plus `--accelerated-node-toleration nvidia.com/gpu:NoSchedule`, because the AKS overlays fail bundle validation on the wildcard default toleration, and placeholder `--accelerated-node-selector` and `--system-node-selector` values, because the GB300 OKE and Mistral overlays refuse a bundle without an accelerated selector and the Slurm training overlays refuse one without both. The two placeholders give one label key different values, because a Slurm recipe that drains through slinky-drainer refuses selectors that one node can match. None of these flags changes the bundle's `recipe.yaml`. The Run:ai overlays still fail the bundle, because `runai-cluster` requires registration values the gate cannot supply, so their rows compare the overlay digest only and log a warning.
- If `aicr bundle` fails, or its `recipe.yaml` cannot be digested, the gate logs a warning with the tail of the error output and compares the overlay digest only.
- If an unprofiled pointer's overlay digest cannot be computed but the bundle digest can, the row is compared against the bundle digest only. Only a stale cell says so; a match cell names the digest that matched. A profiled pointer whose overlay digest fails builds no bundle, because its profile cannot be recognized as the default, so its row reads "could not compute current digest".
- A lane that bundles with settings that change `recipe.yaml` (for example `--dra-eviction-node-label`) can still read as stale. A bundle-digest match proves currentness only for the default bundle, and an overlay-digest match says only that the evidence matches the hydrated overlay.

## Trust policy package

`pkg/trustpolicy` holds the
[EvidenceTrustPolicy](../user/artifact-verification.md#evidence-trust-policy)
format behind `aicr evidence verify --policy` and the
[catalog rules](../user/artifact-verification.md#catalog-rules) behind
`aicr recipe verify-catalog --policy` and `aicr.WithTrustPolicy`: its read gate
(`Load`, `Read`), validation, rule selection and rule types, including
`SignerRule`. `SelectCatalog` selects the `embedded` rule that carries
`evidence`; `CatalogRuleForRepository` selects the `oci` rule whose
`match.repository` prefix a repository starts with, and `CatalogRuleForDigest`
the `dir` rule that pins a content digest. Because catalog code imports it,
`pkg/trustpolicy` imports only `pkg/errors`, `pkg/header`, `pkg/defaults` and
`pkg/internal/boundedio`, and `TestPackageStaysLeaf` holds it to that. It
therefore repeats two lists it cannot import, the KMS URI schemes of
`pkg/bundler/attestation` and the catalog name grammar of `pkg/recipe`, and a
drift test pins each copy to its source.

`pkg/trustpolicy/sigverify` is the signer matching both verifiers share, kept
out of `pkg/trustpolicy` because it needs sigstore-go and
`pkg/bundler/attestation`. `sigverify.Verify` verifies a Sigstore bundle over a
digest against one rule's signer list. A keyless signature is verified first,
then matched to the `keyless` and `firstParty` signers in document order,
checking the certificate's source repository where the rule pins one
(`firstParty`, and the built-in `nvidia` catalog rule). A key signature is
tried against the `key` and `kms` signers in document order, resolving a `kms`
signer only when it is reached. The rule's `transparencyLog` setting decides
whether a Rekor entry is required. It returns the admitting signer as a
`Match`, or a `*Refusal` that the caller classifies. Its callers:

- `pkg/evidence/verifier` (`policy.go`) uses `VerifyOptions.CatalogRule` when
  the caller sets it, and otherwise selects the `embedded` rule. It maps a
  refusal to verdict `2` with class `policy`;
- `pkg/recipe/catalog.VerifyArtifact` checks an OCI catalog before extraction.
  It keeps only bundles that are catalog statements (SLSA provenance with
  `attestation.CatalogBuildType`, over the manifest digest), tries the built-in
  `nvidia` rule and then the policy's `oci` rule, and after extraction checks
  `metadata.name` against the admitting rule. With a policy or `Enforce` it
  refuses a catalog it does not admit; otherwise it records warnings and
  `Admitted: false`. Either way it refuses an extracted catalog that holds
  `artifacts/inventory.yaml`. The SDK's
  `OCISource`, `Client.VerifyCatalogArtifact` (behind `verify-catalog --ref`)
  and `tools/catalog-release fetch` all call it.

`sigverify/sigverifytest` holds the keyless and key fixtures both suites use.

`trustpolicy.FirstParty(workflows, branches)` builds the keyless rule for AICR's
own GitHub Actions workflows. It pins the issuer, the workflow identity (an
anchored regexp) and the source repository: as defense in depth for reusable
workflows, the rule's `SourceRepository` requires the certificate's Source
Repository URI extension to equal `trustpolicy.FirstPartySourceRepository`
(`https://github.com/NVIDIA/aicr`). A `keyless` signer in a policy document
cannot set a source repository. `FirstParty([]string{"uat-aws"}, []string{"*"})`
yields exactly the identity regexp the UAT lanes pinned before. The classifier,
ingest, publish and allowlist paths still carry their own copies of the
first-party identity;
[#3924](https://github.com/NVIDIA/aicr/issues/3924) moves them onto
`FirstParty`.

## External-catalog evidence index and gate

The
[external-catalog gate](../user/artifact-verification.md#evidence-for-a-third-party-catalog)
is separate from the committed pointers above, and reads none of them.

| Where | What it holds |
|-------|---------------|
| `pkg/evidence/catalogindex` | The `EvidenceIndex` format: its read gate (`Load`, `Read`), validation, `Lookup`, `Add` and the deterministic, atomic `Write`. |
| `pkg/evidence/catalogevidence` | The admission rule: `Require` over an index, `VerifyEntry` for one bundle. It reads the verifier's recomputed outcome, and passes the admitting rule as `verifier.VerifyOptions.CatalogRule`. |
| `pkg/client/v1` (`catalog_evidence.go`) | `RequireCatalogEvidence` and `AddCatalogEvidence`: admits the catalog for the Client's source, then calls the package above. |
| `pkg/cli` | `require_evidence.go` (the `aicr recipe` flags) and `evidence_index.go` (`aicr evidence index add`). |

## See also

- [ADR-007: Verifiable Recipe Test Evidence](https://github.com/NVIDIA/aicr/blob/main/docs/design/007-recipe-evidence.md) — trust model and bundle format.
- [`aicr evidence` CLI reference](../user/cli-reference.md#aicr-evidence-sign) — `sign`, `publish`, `verify`.
