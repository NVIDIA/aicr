<!--
Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# Renovate

Self-hosted Renovate keeps the project's dependencies up to date across `go.mod`, Dockerfiles, Terraform, Helm chart values, and — crucially — the tool versions pinned in [`.settings.yaml`](../.settings.yaml), which a vanilla Renovate setup cannot reach without the custom regex manager configured here. GitHub Actions / composite-action digests are owned by Dependabot (Renovate's `github-actions` manager is disabled in `renovate.json5`).

- Configuration: [`.github/renovate.json5`](renovate.json5)
- Workflow: [`.github/workflows/renovate.yaml`](workflows/renovate.yaml)
- Companion scripts: [`tools/update-chainsaw-checksums`](../tools/update-chainsaw-checksums), [`tools/update-helmfile-checksums`](../tools/update-helmfile-checksums), [`tools/update-helm-diff-checksums`](../tools/update-helm-diff-checksums), [`tools/update-oras-checksums`](../tools/update-oras-checksums), [`tools/update-oasdiff-checksums`](../tools/update-oasdiff-checksums), [`tools/update-addlicense-checksums`](../tools/update-addlicense-checksums), [`tools/update-setup-envtest-checksums`](../tools/update-setup-envtest-checksums), [`tools/update-grype-checksums`](../tools/update-grype-checksums), [`tools/update-gitleaks-checksums`](../tools/update-gitleaks-checksums), [`tools/update-clamav-checksums`](../tools/update-clamav-checksums)

Policy choices (schedule, cooldown, auto-merge scope, group consolidation) are documented inline in `renovate.json5`. This doc covers what's covered, how to extend coverage, and the known gotchas.

## Coverage

| Source | Manager |
|---|---|
| `go.mod` | `gomod` (groups: `kubernetes`, `golang-x`, `opencontainers`, `sigstore-modules`, `aws-sdk-go-v2`; every other non-major bump shares `go-modules`, majors stay one PR each) |
| `.github/workflows/*.yaml`, `.github/actions/*/action.yml` | `github-actions` (**disabled** — Dependabot owns workflow / composite-action bumps; Renovate cannot push `.github/workflows/*` with the auto-issued `GITHUB_TOKEN`) |
| `validators/*/Dockerfile` | `dockerfile` |
| `validators/performance/requirements.txt` (aiperf) | `pip_requirements` (`aiperf` group) |
| `validators/performance/requirements-overrides.txt` (transitive overrides, e.g. pillow) | `pip_requirements` (default file pattern; needs the same `make python-licenses` refresh) |
| `validators/performance/aiperf-bench.Dockerfile` `ARG AIPERF_VERSION` | dedicated `pypi` customManager (`aiperf` group, so it moves with `requirements.txt`) |
| `infra/**/*.tf` | `terraform` (grouped) |
| `recipes/components/*/values.yaml` | `helm-values` (partial — see limitations; `docker.io/percona/*` images share the `percona` group; the operator image gets patch and digest updates only, because its minor moves with the chart pins and `crVersion`) |
| `recipes/components/*/manifests/*.yaml` image references | `kubernetes` (digest rotations share the `component-manifest-digests` group) |
| `recipes/components/*/manifests/*.yaml` digests in CRD fields (NicClusterPolicy `version: sha256:<hex>`, Skyhook Package `containerSHA`) | dedicated `crd-digest` customManager: digest PRs only, never auto-merged. A NicClusterPolicy digest needs a `# renovate: datasource=docker depName=<image> tag=<tag>` line directly above it, because the digest replaces the tag; change `tag=` and the digest together, or the next rotation moves the digest back to the tag the line still names. `recipes/manifest_digest_renovate_test.go` fails on a digest the manager cannot read, and on a `network-operator-v*` tag that differs from the chart pin |
| `tools/mdx/package.json` | `npm` (non-major bumps share the `mdx-tools` group) |
| `fern/fern.config.json` (Fern CLI) | dedicated `npm` customManager; own PR, never auto-merged |
| `recipes/registry.yaml` (35 chart pins) | custom regex manager (`# renovate:` annotations) — **report-only**, see [Registry drift report](#registry-drift-report) |
| `.settings.yaml` (39 tool entries) | custom regex manager (`# renovate:` annotations) |
| `.settings.yaml` `nvkind` SHA | dedicated git-refs digest customManager (`# renovate-digest:`) |
| `.settings.yaml` `buildkit_image` | dedicated tag-and-digest customManager (`# renovate-image:`); own `buildkit` PR, never auto-merged |
| `.settings.yaml` `chainsaw_checksums` | `postUpgradeTasks` → `tools/update-chainsaw-checksums` |
| `.settings.yaml` `helmfile_checksums` | `postUpgradeTasks` → `tools/update-helmfile-checksums` |
| `.settings.yaml` `helm_diff_checksums` | `postUpgradeTasks` → `tools/update-helm-diff-checksums` |
| `.settings.yaml` `oras_sha256_*` | `postUpgradeTasks` → `tools/update-oras-checksums` |
| `.settings.yaml` `oasdiff_sha256_linux_amd64` | `postUpgradeTasks` → `tools/update-oasdiff-checksums` |
| `.settings.yaml` `addlicense_sha256_linux_amd64` | `postUpgradeTasks` → `tools/update-addlicense-checksums` |
| `.settings.yaml` `grype_sha256_linux_amd64` | `postUpgradeTasks` → `tools/update-grype-checksums` |
| `.settings.yaml` `gitleaks_sha256_linux_amd64` | `postUpgradeTasks` → `tools/update-gitleaks-checksums` |
| `.settings.yaml` `clamav_sha256_linux_amd64` | `postUpgradeTasks` → `tools/update-clamav-checksums` (hashes the `.deb`; ClamAV publishes GPG signatures but no `checksums.txt`) |
| `.settings.yaml` `setup_envtest_sha256_linux_amd64` | `postUpgradeTasks` → `tools/update-setup-envtest-checksums` (hashes the asset; controller-runtime publishes no `checksums.txt`) |
| `go.mod` `golang.org/x/exp` / `github.com/google/go-licenses/v2` | the only pin for tools built from this module; the `gomod` manager is re-enabled for these two `// indirect` entries and `.settings.yaml` deliberately does not repeat them — `TestToolPinsLiveOnlyInGoMod` fails if it does |
| `.go-version` (Go toolchain) | dedicated `golang-version` customManager (`go-toolchain` group) |

The `go` directive in `go.mod` is intentionally not bumped — the Go toolchain version is owned by `.go-version`. Makefile (`GOTOOLCHAIN`), the `load-versions` composite action, `install-karpenter-kwok`, and validator Dockerfiles (`--build-arg GO_VERSION`) all read from that single file.

## Adding a new pin to `.settings.yaml`

Place a `# renovate:` annotation directly above the value. The annotation **must** include `depType=<section>` naming the top-level YAML section (e.g. `build_tools`, `testing_tools`); `packageRules` use this to bundle PRs by section.

```yaml
# Plain version string (no embedded ':')
# renovate: datasource=github-releases depName=owner/repo depType=build_tools
mytool: 'v1.2.3'

# Docker image with embedded tag — captures only the tag
# renovate: datasource=docker depName=registry.example.com/path/image depType=testing
mytool_image: 'registry.example.com/path/image:1.2.3'

# YAML list item
some_list:
  # renovate: datasource=github-releases depName=owner/repo depType=build_tools
  - 'v1.2.3'
```

`depType` must come immediately after `depName` (the regex captures it as the next whitespace-separated token). Block scalars (`|` / `>`) and unquoted values are not supported — keep version pins as quoted scalars.

Optional metadata (`extractVersion`, `versioning`, `packageNames`, `registryUrls`) belongs in `renovate.json5`'s `packageRules` keyed off `matchDepNames`, not in the annotation comment.

### Tracking an image by tag and digest

For an image pinned as `repo:tag@sha256:...`, use the distinct `# renovate-image:` prefix, which moves the tag and digest together:

```yaml
# renovate-image: datasource=docker depName=example/image depType=build_tools
my_image: 'example/image:v1.2.3@sha256:<64-hex index digest>'
```

### Tracking a git-refs SHA

For tools pinned by 40-char commit SHA (no upstream releases), use the distinct `# renovate-digest:` prefix:

```yaml
# renovate-digest: datasource=git-refs depName=mytool packageName=https://github.com/owner/repo branch=main depType=testing_tools
mytool: '1234567890abcdef1234567890abcdef12345678'
```

The distinct prefix prevents the broad regex from double-extracting it.

### Validating changes

```sh
make lint-renovate    # requires Docker; runs the same image the workflow uses
```

CI re-runs `make lint-renovate` automatically via `merge-gate.yaml` whenever `.github/renovate.json5` changes.

## Registry drift report

The 35 chart pins in `recipes/registry.yaml` are extracted by a custom regex
manager but never bumped by PR: `packageRules` disables the `registry-chart`
depType, and [`registry-drift.yaml`](workflows/registry-drift.yaml) re-enables it
weekly under `RENOVATE_DRY_RUN=full` to produce a Slack digest and a
`drift-report.json` artifact. An AICR component bump is not a version-string
edit — it can rename a values path `nodeScheduling` writes into, move the
rendered image set, or need an ADR-021 upgrade record — so detection is
automated and the decision stays human, assisted by the
`aicr-reviewing-component-drift` skill. When the component's health check
asserts a CRD, the bump PR must also commit the
`recipes/components/<name>/crds.yaml` that `make crd-inventory` regenerates.
`TestHealthCheckCRDAssertionsAnchored` fails `make test` until it does.

If the component has a `recipes/components/<name>/images.yaml`, the bump PR
must also re-read the images its operator launches at the new version and
the values paths their `pins` name, and, for any `rendered` list, which
images the chart renders by tag and every values path that renders each,
and update that file. `TestDeclaredImagesAnchored` fails `make test` until
the file has an entry for the new version, but it checks only that the
entry exists and parses, not that what it lists matches the new version.
A bump of the chart that a `values` entry names as its `operatorComponent`
needs the same update, in the `images.yaml` of the component that holds the
entry and not of the bumped one.
`make bom-docs` checks which images a `rendered` list names and, for each
image value it extracts from the render, that writing every rendered pin
together sets that value only to its own image's digest, for each version
it surveys. A value may keep its tag when an item checked against the same
render gives its image a `blockedBy`. `make bom-docs` does not check a
`launched` item's `pins`, compare driver descriptors, resolve a `launched`
template with the pins written, write one pin without the others, or turn on
two `enabledBy` values that `values.yaml` leaves off at once. These are
manual checks:

- Re-read the launched images and the values paths their `pins` name.
- Check that no pin changes a driver descriptor or what a `launched`
  template resolves to.
- Check that no pin sets a value another image reads only when its own pin
  is absent.
- Check that no pin of an item with `enabledBy` sets a value that an image
  of another `enabledBy` reads, when `values.yaml` leaves both off.
- When an image has both an item with `pins` and one with `blockedBy`, check
  that the pins name every values path that renders it, since the check
  passes a value that keeps the tag.
- Check that no pin sets a label, which cannot hold a digest, unless the
  chart turns the value into a valid label. To tell, render the chart with
  a digest written through the pin and read the label.
- Check the `rendered` list of an entry for a repository other than the
  registry's, since `make bom-docs` renders every version it surveys from
  the registry's repository.

Unlike the `.settings.yaml` manager, these annotations carry `registryUrl`
inline:

```yaml
      defaultChart: jetstack/cert-manager
      # renovate: datasource=helm depName=cert-manager registryUrl=https://charts.jetstack.io
      defaultVersion: v1.20.2
```

Sixteen HTTP charts span ten repository URLs; hoisting those into `packageRules`
would put sixteen near-identical rules far from the pins they describe. OCI
charts use `datasource=docker` with the full image path as `depName` and no
`registryUrl`. `tools/drift-report`'s `TestRegistryPinsAreRenovateTracked` fails
closed when a new component arrives without an annotation.

A same-repo PR touching `recipes/registry.yaml`, `.github/renovate.json5`,
`tools/drift-report/**`, or the workflow itself also runs the report against the
PR branch and uploads the `drift-report` artifact, so a change to the
annotations or the parser is verified against real upstream lookups before
merge, without posting to Slack; fork PRs skip this check because Renovate
cannot resolve a fork's head branch against the base repository.

The global `minimumReleaseAge: "3 days"` and `internalChecksFilter: "strict"`
settings above apply to this run too, so a chart's reported "latest" is really
its latest release at least 3 days old — the same cooldown that protects
auto-merged bumps elsewhere in this file.

## Renovate PRs and the render golden

`pkg/bundler/testdata/stock_render_golden.yaml` pins, for every leaf overlay, a digest of each file in its fully rendered output. The `kubernetes` manager's digest bumps inside `recipes/components/*/manifests/**` and the `helm-values` manager's tag bumps in `recipes/components/*/values.yaml` both change rendered bytes and move this golden. Left alone, such a PR goes red on an unregenerated golden until a human clones the repo and runs the regeneration command by hand (this happened on PR #2773 and took `main` down when the red PR was merged anyway).

[`render-golden-refresh.yaml`](workflows/render-golden-refresh.yaml) closes half of that gap: on a PR whose branch matches `renovate/*`, it regenerates the golden and, if it drifted, commits the refresh back onto the same PR branch (via GraphQL `createCommitOnBranch`, pinned to the branch's current tip so a concurrent push during regeneration fails loudly instead of landing a stale commit). It does **not** re-fire the PR's checks: a `GITHUB_TOKEN`-authored commit fires no `pull_request` event, and dispatching `merge-gate.yaml` via `workflow_dispatch` does not substitute for that — its checks attach to the commit but never appear in the PR's status-check rollup, so they cannot satisfy the required `gate` check (confirmed against PR #2780: dispatching `merge-gate.yaml` at the refreshed head produced 27 check-runs on the commit and 0 entries in the PR's rollup). After a refresh commit, the PR's checks still point at the pre-refresh head SHA; the workflow leaves a `::notice::` and job-summary line saying that a PR-associated run needs **Update branch**, or any pushed commit if the branch is already level with `main`, and when not to do either.

This refresh deliberately does **not** run on human PRs, even ones that touch `recipes/components/**`. The golden exists so a human sees an unintended change to rendered output; a Renovate digest/tag bump's effect on the golden is arithmetic, so that narrow class is safe to automate, but auto-refreshing on a contributor's PR would silently absorb the signal the golden exists to give.

If a Renovate PR's checks are still pinned to a stale SHA after the refresh commits, do **not** try to work around it with `workflow_dispatch` — a manually re-run `merge-gate.yaml` has the same rollup problem the workflow itself hit. Do **not** assume `/ok-to-test` unblocks it either: that path (`.github/workflows/ok-to-test.yaml`) dispatches `qualification.yaml` directly, producing individual qualification check names, not `merge-gate.yaml`'s `gate` aggregate, so it has not been shown to satisfy the `gate` required check either. The fix is a PR-associated run, and **Update branch** is the way to get one: it fires the `pull_request` event that rebinds the checks, and satisfies the up-to-date-branch requirement the PR has to meet before merging anyway. Do it only to merge that PR by hand now, and only once its release-age cooldown has passed: for a PR that changes a digest, the batching skill's `first-seen.sh` prints `PASS` for every pin it changes, whatever `renovate/stability-days` reports; for any other PR, `renovate/stability-days` is `SUCCESS`. Check before you push. Renovate stops updating a branch someone else has pushed to, so after the push neither check can pass, and the batching skill no longer takes the PR, whatever its kind. GitHub offers that control only while the branch is behind `main`, and `rebaseWhen: "behind-base-branch"` leaves Renovate's branches level right after a rebase — when it is not there, push any commit to the branch. Closing and reopening also rebinds the checks, but re-queues the workflow-approval gate.

This is guidance for a Renovate-owned branch. `AGENTS.md`'s branch-hygiene rule — rebase from the CLI, never the **Update branch** button — governs a PR you authored, where the point is to keep inline-comment anchors and history intact. Neither concern applies to a bot branch on a squash-merge-only repo.

A `kubernetes` manager PR that changes the tag or digest of an operator image in `recipes/components/<name>/manifests/` that a `manifests` entry of `recipes/components/<name>/images.yaml` names as its `operatorImage`, or a `helm-values` manager PR that changes the value in `recipes/components/<name>/values.yaml` those manifests render that image from, must also re-read the images that operator launches at the new image and update `images.yaml`. `TestDeclaredImagesAnchored` fails `make test` until `images.yaml` has an entry for the new operator image, and once no deployment runs the old image, until its entry is gone, so the PR replaces the old image's entry with the new one. The test checks only that the entry exists and parses, not that what it lists matches. The golden refresh above regenerates only the golden, so a human updates `images.yaml`. A `helm-values` manager PR that changes the value a `values` entry keys on must also re-read the images the operator launches for the new value and update the `images.yaml` that holds the entry.

## Digest updates and the release-age cooldown

Renovate attaches no release date to most digest updates, such as an image digest rotation or a Go pseudo-version on a tagged base like `github.com/sigstore/protobuf-specs`. `minimumReleaseAgeBehaviour` defaults to `timestamp-required`, so such a PR's `renovate/stability-days` check stays pending however old the digest gets. `internalChecksFilter: "strict"` does not hold the PR back, because it only chooses among versions, and `prCreation` is the default `immediate`, so Renovate opens the PR at once. Nor is the check required on `main`: GitHub auto-merge landed #3784 the day it opened, with the check still pending. So Renovate no longer arms auto-merge on a digest update, nor on a group branch that carries one, because it arms a branch only when every update in it auto-merges. It never disarms a PR it armed earlier, so the batching skill below turns auto-merge off on any open PR that carries a digest. The skill dates each digest instead from when its PR's branch first carried it, which GitHub records with every push to the branch, and lands it after 7 days.

## Landing bot PRs in a batch

Bot PRs never run the Merge Gate on their own (copy-pr-bot holds their workflows for vetting), and `main`'s up-to-date rule makes landing them one at a time cost one serial CI run each. A maintainer lands the day's eligible bot PRs together with the [`aicr-batching-bot-prs`](../.agents/skills/aicr-batching-bot-prs/SKILL.md) skill: it triages each PR (release-age cooldown, update type, digest provenance, open reviews), builds one PR with the regeneration the bumps imply, and closes the bot PRs it supersedes after that PR merges.

## Known limitations

- **AWS EFA device-plugin image** (`recipes/components/aws-efa/values.yaml`) is published only to AWS's authenticated public ECR (`602401143452.dkr.ecr.us-west-2.amazonaws.com/...`); no `public.ecr.aws` mirror. The image is in `ignoreDeps`; bumps must be coordinated manually with EKS add-on releases.
- **`recipes/components/*/values.yaml`** is partially covered, and cannot be extended in place. `helm-values` auto-detects two shapes under any key ending in `image`: a `{ repository, tag }` (or `version`) map, and a single `name:tag` string such as the `mariadb.image` pin in `slurm-accounting-mariadb`, which a `packageRules` cap holds below MariaDB 12. Anything else goes undetected. No custom manager's `managerFilePatterns` covers this path, so a `# renovate:` annotation added in one of these files rotates nothing and reports nothing — extending coverage means adding a custom manager, as `.settings.yaml` and `recipes/registry.yaml` each do.
- **aiperf PRs need a manual license refresh and VEX re-audit.** The committed `validators/performance/licenses/python-notices.md` records the sha256 of `requirements.txt`, so an `aiperf` group PR fails `notices-generator` until a maintainer runs `make python-licenses` (network access to PyPI) and pushes the regenerated fragment; no `postUpgradeTasks` entry regenerates it. The same maintainer must re-audit `.openvex.json` against the new closure with the `aicr-managing-openvex` skill: its statements cite the installed aiperf version as evidence, and nothing gates them against `requirements.txt`.
- **No vulnerability fast-path.** Self-hosted Renovate cannot consume GitHub vulnerability alerts (Mend-hosted feature). The weekday cron is the mitigation.
- **The Renovate runner image** (`ghcr.io/renovatebot/renovate`) is not yet auto-managed. The digest is pinned in two places — the `RENOVATE_VALIDATOR_IMAGE` variable in `Makefile` and the `renovate-version` input in the workflow — and must be bumped manually in lockstep. The `# renovate-image:` manager reads only `.settings.yaml`, and neither pin is there.
