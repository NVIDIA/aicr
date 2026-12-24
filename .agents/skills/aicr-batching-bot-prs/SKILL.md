---
name: aicr-batching-bot-prs
description: |
  Use when open dependency-bump PRs from github-actions[bot] (self-hosted
  Renovate, `renovate/*` branches) have accumulated in NVIDIA/aicr and a
  maintainer wants to know whether they are safe to merge or wants them landed.
  Triggers on "batch the bot PRs", "merge today's Renovate PRs", "are these
  bot bumps safe", "/aicr-batching-bot-prs", or a pasted
  `author:github-actions[bot]` PR list. Maintainers only.
---

# Batching Bot Dependency PRs

Bot dependency PRs cannot land on their own in this repo, for three reasons
that compound:

- **They never run the Merge Gate.** copy-pr-bot holds a bot PR's workflows
  until a vetter approves them, so a bot PR shows only CodeQL and
  `renovate/stability-days`. Green-looking is not green.
- **`main` enforces up-to-date branches.** Landing N PRs one at a time costs N
  serial CI runs, each restarted by the previous merge.
- **Rendered-output bumps omit their regeneration.** A digest or tag bump in
  `recipes/components/**` changes rendered bundles, so it needs the stock
  render golden and the BOM regenerated; the bot does neither, and merging one
  red took `main` down before (PR #2773, `.github/RENOVATE.md`).

The batch is one maintainer-authored PR carrying exactly the eligible bot
diffs plus the regeneration they imply. A maintainer is a copy-pr-bot trustee,
so its CI runs at once; it lands once; the bot PRs it supersedes are closed
afterwards. Anything that needs judgment the batch cannot supply stays out and
stays open.

## Preconditions

- The operator is a maintainer: their login is in
  `.github/copy-pr-bot.yaml` `additional_trustees`, and they can bypass review
  on `main`. Stop otherwise.
- `unset GITLAB_TOKEN` (goreleaser in `make qualify` fails with both tokens).
- A Python with `pip` on `PATH`; `tests/notices` shells out to it.

## 1. Inventory

Non-draft PRs only. Collect everything triage reads in one pass:

```bash
gh pr list -R NVIDIA/aicr --author app/github-actions --state open --draft=false \
  --json number,title,headRefName,headRefOid,files,reviewDecision,statusCheckRollup,body,autoMergeRequest \
  > "${TMPDIR:-/tmp}/bot-prs.json"
jq -r -f .agents/skills/aicr-batching-bot-prs/triage.jq "${TMPDIR:-/tmp}/bot-prs.json"
```

Each row is: PR, branch, `renovate/stability-days` state, review decision,
`armed` when GitHub auto-merge is on (else `-`), highest update type across
the PR's `from → to` rows (`major`, `minor`, `patch` or `digest`), and changed
files. For every PR whose review decision is `CHANGES_REQUESTED`, read the
reviews and their inline comments before triaging it (`gh pr view <n> --json
reviews`, `gh api repos/NVIDIA/aicr/pulls/<n>/comments`).

## 2. Triage

Read each PR's diff (`gh pr diff <n> -R NVIDIA/aicr`), then decide it against
this table, top row first; the first row that matches decides. Record the
verdict and the reason for each PR, because both go in the batch PR's
description.

| Condition | Verdict |
|---|---|
| Branch is not `renovate/*` | **Exclude.** Not a dependency update: it lands on its own, and step 3 takes nothing from it. |
| The PR's `chore(deps):` commit changes a digest (an image `sha256:`, a commit SHA or a Go pseudo-version), or `renovate/stability-days` is not `SUCCESS`; and the first-seen check below does not print `PASS` for every pin that commit changes | **Exclude**, with what the check printed. The release-age cooldown has not been shown to elapse; `renovate.json5` calls it the only defense against a malicious release. |
| Any row's update type is `major` | **Exclude.** A major bump needs its own PR and a reading of the upstream breaking changes. |
| Branch is `renovate/crd-digest*`, or the diff changes a NicClusterPolicy `version: sha256:` or a Skyhook `containerSHA` | **Exclude.** Policy never auto-merges these; they need a human reading the component. |
| Branch is `renovate/aiperf*`, or the diff touches `validators/performance/requirements*.txt` or `aiperf-bench.Dockerfile` | **Exclude.** Needs `make python-licenses` and an `.openvex.json` re-audit with the `aicr-managing-openvex` skill. |
| The diff touches `infra/**` | **Exclude.** `make qualify` runs no `terraform plan`, so nothing in the batch would test it. |
| The diff changes an image digest or tag, and the provenance check below fails | **Exclude**, with the check's output as the reason. |
| `reviewDecision` is `CHANGES_REQUESTED` and a review point is something step 3 does not do | **Exclude**, citing the review. |
| Anything else | **Include.** |

Whatever its verdict, turn GitHub auto-merge off on every PR whose
`chore(deps):` commit changes a digest and whose triage row shows `armed`:
`gh pr merge <n> -R NVIDIA/aicr --disable-auto`. Renovate arms auto-merge when
every update in a PR auto-merges and never disarms it, so a group PR that
gained a digest later, or one armed before digest updates stopped
auto-merging, would merge on its first `gate` pass.

A `CHANGES_REQUESTED` review asking for exactly the regeneration step 3 does
(golden, BOM, checksums, CRD inventory) does not exclude the PR: the batch
resolves it.

**Provenance check.** For each new `<repo>@sha256:<digest>` in a diff, with
`<repo>` and `<tag>` exactly as the changed line names them:

```bash
docker buildx imagetools inspect "<repo>:<tag>" | awk '/^Digest:/{print $2}'
docker buildx imagetools inspect "<repo>@sha256:<digest>" --format '{{json .Image}}' \
  | jq -r 'to_entries[0].value.config.Labels["org.opencontainers.image.version"] // "none"'
```

It passes when the second command resolves (the digest exists in `<repo>`)
and either the first command prints `sha256:<digest>`, or the second prints a
version equal to `<tag>`. An official image that has rotated again since the
bot opened its PR passes on the label. Anything else fails, including an
image with no version label whose digest is no longer the tag's current one.

**First-seen check.** Renovate gives most digest updates no release date, and
`minimumReleaseAgeBehaviour` defaults to `timestamp-required`, so a digest
PR's `renovate/stability-days` stays pending however old the digest gets.
Where it does give one, as for a Go pseudo-version on no tag, the date is the
commit time inside the version, which the publisher sets. So for each PR the
first-seen row names, date each new pin in its `chore(deps):` commit by when
the PR's branch first carried it:

```bash
.agents/skills/aicr-batching-bot-prs/first-seen.sh <n> '<value>'
```

`<value>` is the new pin as the changed line writes it: an image's
`sha256:` digest, a commit SHA, or `<module> <version>` as `go.mod` writes it.
The script reads GitHub's record of every push to the PR's branch: the commit
each push left at the head, and when. Nobody can push a pin before its release
is published, so that time is never earlier than the release. The script
fails a PR whose push record has a gap or does not end at its head. It also
fails a PR that has a commit by any author but `github-actions[bot]`: Renovate
stops updating a branch once someone else commits to it, so it would no longer
move the PR off a digest that upstream withdrew. Every pin must print `PASS`: at least 7 days,
the `minimumReleaseAge` of the digest rules in `.github/renovate.json5`. Any
other output or a nonzero exit fails the check; the message is the exclusion
reason. When the message says the base branch already contains the value,
pass more of the changed line.

Date a pin no other way. A commit's date, the timestamp inside a Go
pseudo-version and an image's `created` field are all set by whoever publishes
the change, and a registry's upload date can predate the tag moving to it.

## 3. Build the batch

```bash
DATE=$(date -u +%F)
BRANCH=chore/deps-batch-${DATE}   # add -2, -3 ... when the remote already has it
git fetch origin main
bump() {
  git rev-list --reverse --no-merges --author='^github-actions\[bot\] <' \
    --grep='^chore(deps):' "origin/main..pr/$1"
}
stop=""
for n in <included PR numbers>; do
  git fetch origin "+refs/pull/$n/head:refs/remotes/pr/$n"
  want=$(jq -r --argjson n "$n" '.[] | select(.number == $n) | .headRefOid' "${TMPDIR:-/tmp}/bot-prs.json")
  [[ $(git rev-parse "pr/$n") == "$want" ]] || stop="$stop #$n:moved"
  [[ -n $(bump "$n") ]] || stop="$stop #$n:no-bump"
  authors=$(git log --format='%an' "origin/main..pr/$n") || authors="<git log failed>"
  [[ -z $(grep -vxF 'github-actions[bot]' <<<"$authors") ]] || stop="$stop #$n:foreign"
done
if [[ -n $stop ]]; then
  echo "stopped before cherry-picking:$stop"
else
  git switch -c "${BRANCH}" origin/main
  for n in <included PR numbers>; do
    for c in $(bump "$n"); do
      git cherry-pick -n "$c"
    done
  done
fi
```

When the block prints `stopped before cherry-picking`, it took nothing and
created no branch. A PR marked `no-bump` has no Renovate `chore(deps):`
commit: exclude it. A PR marked `foreign` has a commit by someone other than
`github-actions[bot]`, an **Update branch** merge included: exclude it, to be
landed by hand, because the cherry-picks would drop that commit and Renovate
no longer maintains the branch. A PR marked `moved` changed since step 1
recorded its head, so its provenance and first-seen results belong to the old
one: re-run step 1, which records a new head for every PR, and triage every
included PR again, not only the moved one. Then run the block again.

The cherry-picks take only Renovate's own `chore(deps):` commits. The
render-golden refresh that `render-golden-refresh.yaml` pushes on top of a
bot PR is regenerated below, and a merge from `main` is already in the base;
cherry-picking the tip alone would take the refresh and drop the bump.

The branch prefix is not cosmetic: `main`'s ruleset rejects branch names
outside `main|feat/|fix/|chore/|ci/|docs/|refactor/|test/|renovate/|release/|hotfix/|pull-request/|dependabot/`.
A bot branch may sit behind `main`; cherry-picking its commits onto current
`main` is what makes the batch level. When two Go-module groups conflict in
`go.sum`, keep both `go.mod` edits and let `go mod tidy` rebuild `go.sum`.

Then run the regeneration each included change implies. Run every row that
matches; skip none on the grounds that CI will catch it.

| The batch touches | Run |
|---|---|
| `go.mod` | `go mod tidy` (expect no further change), `go build ./...` |
| `.settings.yaml` | `make check-settings-checksums`. For a `security_tools` bump, read its release notes and say in the PR where the new version runs. PR CI runs cosign in the CLI E2E job and grype in the E2E job's `tools/setup-tools` install and the non-blocking Security Scan; only the checksum-pinned grype install in the release image checks is release-only. The `syft` pin reaches only `tools/setup-tools`: release SBOMs use the syft bundled with the pinned `anchore/sbom-action`, so a `syft` bump does not change them. |
| An image digest or tag in `recipes/components/**` | `AICR_UPDATE_GOLDEN=1 go test ./pkg/bundler -run '^TestStockRenderParityGolden$'`, `AICR_UPDATE_GOLDEN=1 go test ./pkg/recipe -run '^TestCatalogParityGolden$'`, `make bom-docs` |
| `recipes/components/*/values.yaml` | `make bom-docs`, and `make crd-inventory` |

Finally run `make qualify`. It must pass. If it fails, find the PR that causes
it by dropping one included PR at a time, exclude it with the failure as its
reason, and rebuild. Do not fix a bot change by hand in the batch.

## 4. Commit and open the PR

One commit, signed and signed off:

```bash
git add -A
git commit -S -s -m "chore(deps): batch bot dependency updates ${DATE}"
git push -u origin "${BRANCH}"
```

Open it as a draft with `gh pr create --draft --label dependencies`. The
Merge Gate runs on drafts, and a draft does not request code-owner reviews
the merge will not wait for. Fill the body from
`.github/PULL_REQUEST_TEMPLATE.md`; its parts, in order:

1. **Summary:** one line per included PR: number, package, from → to.
2. **Motivation:** bot PRs never run the Merge Gate; this batch does.
   `Fixes: N/A`, then one `Related: #<n>` line per included PR. The bot
   exemption in `CONTRIBUTING.md` covers a PR that carries only bot changes.
3. **Implementation Notes:** what was regenerated and why; each provenance
   and first-seen result; where each `security_tools` bump runs, from step 3;
   then every **excluded** PR with its triage reason.
4. **Testing:** the commands from step 3 and their results.
5. **Risk:** Low when every included update is `patch` or `digest`; Medium
   when one is `minor` or the batch moves `.go-version`.

For each PR excluded by the provenance check or by a `make qualify` failure,
comment the finding on that PR. The other exclusion reasons are already
visible on the PR itself.

## 5. Get CI green

Required checks are `gate` and `Check PR Title`, on the PR's head SHA, with
the branch up to date with `main`:

```bash
gh pr checks <N> -R NVIDIA/aicr --required --watch
```

When `main` moves and the PR shows `BEHIND`: `git fetch origin main && git
rebase origin/main`, re-run step 3's regeneration and `make qualify`, and push
with `--force-with-lease --force-if-includes`; the merge gate requires that
rebase. If regeneration changes files after the rebase, add them as a new
commit rather than amending.

When a required check fails, read the failing job. A failure caused by a
batched change follows the step 3 rule: drop that PR, rebuild, re-push. A
failure that also fails on `main` is not the batch's to fix; report it and
wait.

## 6. Merge and close

Merge only when all of these hold on the PR's current head SHA: `gate` and
`Check PR Title` are green, and `gh pr view <N> --json mergeStateStatus` is not
`BEHIND`. Then confirm no included PR moved while CI ran:

```bash
for n in <included PR numbers>; do
  git fetch origin "+refs/pull/$n/head:refs/remotes/pr/$n"
  want=$(jq -r --argjson n "$n" '.[] | select(.number == $n) | .headRefOid' "${TMPDIR:-/tmp}/bot-prs.json")
  [[ $(git rev-parse "pr/$n") == "$want" ]] || echo "#$n moved"
done
```

A moved PR may be Renovate taking it off a release that upstream withdrew,
and the batch still carries the old pin. Do not merge: return to step 1,
triage every included PR again, and rebuild. When nothing moved:

```bash
gh pr ready <N> -R NVIDIA/aicr
gh pr merge <N> -R NVIDIA/aicr --squash --admin
```

`--admin` stands in for the code-owner approval the author cannot give
themselves; the maintainer running this skill is that review. It never stands
in for a check that is red, pending, or attached to an older SHA, nor for the
up-to-date rule.

After the merge, not before, close each included bot PR:

```bash
gh pr close <n> -R NVIDIA/aicr --comment "Superseded by #<N>, which batches this update with the other eligible bot dependency PRs."
```

Excluded PRs stay open. Renovate deletes the closed PRs' branches on its next
run once `main` carries their versions.

## Common mistakes

| Mistake | Consequence |
|---|---|
| Treating a bot PR's green rollup as CI | Only CodeQL ran; the Merge Gate never did |
| Batching a digest PR, or one whose `renovate/stability-days` is pending, without a first-seen `PASS` for each pin | Skips the release-age cooldown the repo relies on |
| Trusting a digest PR's `renovate/stability-days` | It never passes for a digest without a release date, and a pass rests on the publisher's commit time; the first-seen check decides digest PRs |
| Clicking Update branch on a bot PR you mean to batch | Renovate stops updating the branch, so the first-seen check fails the PR from then on |
| Leaving auto-merge armed on a digest PR | Its first `gate` pass merges it, cooldown or not (#3784) |
| Dating a pin by a commit date, a pseudo-version timestamp or an image's `created` field | The publisher sets each one, so a malicious release can backdate itself past the cooldown |
| Cherry-picking a bot PR's tip | On a PR the golden refresh has touched, the batch gets the refresh and not the bump, then closes the bot PR as superseded |
| Merging a digest bump without the golden refresh | `TestStockRenderParityGolden` turns `gate` red on `main` (PR #2773) |
| Refreshing the golden but not `make bom-docs` | The BOM gate compares versions, not digests, so a stale digest merges green and air-gapped mirrors miss the new image |
| Closing the bot PRs before the batch merges | A failed batch leaves nothing open to retry |
| Branch named `deps/...` or `batch/...` | The `main` ruleset rejects the push |
| `--admin` while the PR is `BEHIND` | Lands a combination CI never tested against current `main` |
| `--admin` on a red or pending check | Bypasses CI, which is never what `--admin` is for here |
