# Maintaining AICR

Runbook for AICR maintainers. Two surfaces:

- **Releases** — cadence, tag flow, supply-chain verification.
- **Recipe contributions** — reviewing PRs against `recipes/` paths,
  including the evidence-backed flow from ADR-007 (partly shipped).

For end-user release verification, see
[RELEASE.md](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md).
For contribution mechanics (DCO, CI, signing), see
[CONTRIBUTING.md](https://github.com/NVIDIA/aicr/blob/main/CONTRIBUTING.md).

## Cutting a Release

The full release procedure lives in
[RELEASE.md](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md).
The short form:

| Step | Command | Notes |
|------|---------|-------|
| 1. Pre-flight | `make qualify` on `main` | Must pass. Tests + lint + e2e + scan. |
| 2. Bump | `make bump-patch` (or `bump-minor`/`bump-rc`) | Tags HEAD and pushes the tag. To take an RC to GA on the RC's own commit, run `make bump-promote TAG=<rc-tag>`; RC tags and releases stay in place. See [Promoting an RC to GA](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#promoting-an-rc-to-ga). |
| 3. Push | `git push origin <tag>` (done by the bump target) | Triggers the `On Tag Release` (`on-tag.yaml`) workflow. |
| 4. Verify | `gh release view <tag>` + `cosign verify-attestation ...` | See RELEASE.md §Verification. |

Bi-weekly cadence; hotfix between cycles when a fix is critical.

### SDK API Compatibility

`make api-diff` compares the exported `pkg/client/v1` surface to the latest
stable release tag. It runs through `make qualify` and the qualification
workflow; additive changes are reported, while removals and incompatible type
changes fail the gate.

Local runs require the repository-pinned `apidiff` and `yq`; install them with
`make tools-setup`. They also require full tag history and a stable release tag
reachable from `HEAD`. The gate checks out that baseline in a temporary
detached worktree, so it leaves the current working tree unchanged but adds
checkout and filesystem I/O cost to `make qualify`.

The gate compares declarations exported by `pkg/client/v1`. Because `apidiff`
does not recursively compare an external named type reached through an alias,
the gate derives the repository-local named-type closure exposed by
`BundleConfig`, `BundleAttester`, `BundleArtifact`, `OIDCResolveOptions`, and
`CriteriaRegistry` from both the release baseline and current source. It then
compares only that baseline/current closure, including nested fields and method
signatures; unrelated exports in the evolving target packages remain filtered
out. Closure derivation and an out-of-sync transparent-alias root list both fail
the gate closed. Generic target aliases are supported only when they forward
every type parameter unchanged with identical constraints. Concrete,
transformed, and narrowed instantiations fail before `apidiff` because its
package-level report cannot distinguish one instantiation from the generic
origin.

To acknowledge an intentional break, first run `make api-diff`. Add a
baseline-scoped entry to `pkg/client/v1/api-diff-exceptions.yaml` containing the
reported baseline plus non-empty `issue`, `summary`, and `rationale` fields.
Exactly one acknowledgement entry is allowed per baseline. Copy every reported
incompatible line that begins with `- ` into `incompatible_changes`, omitting
the `- ` prefix. The `incompatible_changes` list must exactly and completely
match the command output; omissions and extras both fail the gate.

The acknowledgement authorizes a break only for the active baseline, so keep it
in place through the release that ships that break — it is what keeps the gate
green until the release tag lands. Once the tag advances the baseline, the entry
is obsolete and should be pruned. The gate is deliberately asymmetric about
this. When the diff against the new baseline is clean there is nothing for a
stale entry to authorize, so the gate only warns that the entry is prunable and
still exits successfully; this is what lets the release pipeline and open pull
requests stay green while the cleanup lands. When the diff is *not* clean, a
stale entry is a hard failure: an acknowledgement scoped to an older baseline
must never be accepted for a break against the current one. Prune the entry in a
follow-up change after the release; Git history retains the release-notes record
of the breaking change.

### Common Release Breakages

**`goreleaser` fails with auth conflict.** `goreleaser` panics if both
`GITLAB_TOKEN` and `GITHUB_TOKEN` are set. Always `unset GITLAB_TOKEN`
before `make build`, `make qualify`, `make e2e`, or any release tooling
that wraps goreleaser. Local-shell hazard; CI is unaffected.

**Tag exists but workflow did not trigger.** Delete the local tag and
re-push from a fresh shell. If the workflow ran but failed, fix on
`main` and re-tag — never amend a published tag.

**Attestation verification fails for users.** Confirm the GitHub
attestation predicate type matches `https://slsa.dev/provenance/v1`
and that the user's `gh` is recent enough (`gh attestation verify` is
v2.49+). RELEASE.md §Container Attestations has both `gh` and
`cosign` flows.

## Release Supply-Chain Monitoring

The `Rekor Monitor` workflow (`.github/workflows/rekor-monitor.yaml`) runs
hourly and runs our own monitor, `tools/rekor-monitor`, against the **Rekor v2**
transparency log (where AICR release signing writes since
[#1650](https://github.com/NVIDIA/aicr/issues/1650)). In one job it checks two
things: that the log stays append-only (consistency), and that no entry appears
under AICR's release signing identity that a release did not produce (identity).

The monitor classifies every failure and the workflow branches on it, so infra
flakiness never pages like a security event. A tamper (consistency break) or
identity failure opens a security tracking issue that mentions the maintainers
and posts a Slack page. An operational failure (Sigstore/Rekor/TUF/GitHub-API
trouble) pages no one: a single red hourly job with no issue is usually a
transient blip that clears on a later run, and only after three consecutive
failed runs does a calm `area/ci` "degraded" issue open. A persistent operational
failure is usually an upstream outage, but it can also be an upstream API change
the monitor needs a fix for: the 2026-11-06 move of the v2 shard under `/api/v2`
failed every run until [#4172](https://github.com/NVIDIA/aicr/pull/4172). Read
the run log's error before waiting one out. That same degraded issue also covers
a `degraded` classification, which is different: the identity catch-up is not
converging (the log outpacing the bounded per-run scan). There the monitor
completed every pass and will not self-heal, so its issue body gives a concrete
remediation (more scan budget per run, or triage a held finding). The job still
goes red on any failure, and a later clean run closes both the security and
degraded issues.

This protects the trust root every AICR consumer depends on: the release
binaries, the signed recipe catalog, and the container images all chain to that
one identity. When the workflow files a security issue, follow the triage steps
in the workflow file's header comment; an unrecognized identity hit should be
treated as potential OIDC/key compromise.

### Known-release correlation (why a release no longer pages)

The identity scan matches every entry under the release SAN, which includes
every legitimate release: each real release signs an entry under exactly that
identity, so a naive scan would page on every tag. To separate real releases
from an attacker, the workflow fetches the tags a real release actually signed
and passes them to the tool via `--known-tags-file`. The tool then suppresses
any identity match whose certificate SAN carries an `@refs/tags/<tag>` that is a
known signed tag, so only an entry for a tag **no release signed** alerts.

The correlation source is the **`on-tag.yaml` (release signing workflow) run
history** (`RELEASE_WORKFLOW_FILE`), not the repo's current tags or releases.
The SAN is `on-tag.yaml@refs/tags/<tag>`, so a tag-push run of that workflow is
the authoritative proof that a real release signed `<tag>`. Crucially, run
history **persists after a tag or release is deleted**, whereas `/tags` and
`/releases` do not: an ephemeral release candidate (`vX.Y.Z-rc1`, whose tag and
GitHub Release are cleaned up once the final ships) would otherwise reappear as
an unexplained identity hit even though it was a genuine signing. That exact
false positive is what [#1902](https://github.com/NVIDIA/aicr/issues/1902)
caught.

Runs count in any lifecycle state and with any conclusion, so the query filters
on neither. GitHub mints the SAN only while a run of the workflow is executing
at `refs/tags/<tag>`, which makes the run's *existence* at that ref the proof;
its lifecycle state is not part of the identity. Filtering on
`status=completed` hid a release for the ~32 minutes it takes to run even
though its signing jobs write entries ~20 minutes in, which is exactly where
the hourly scan lands: that is the false positive
[#2153](https://github.com/NVIDIA/aicr/issues/2153) caught on `v0.19.0`. It also
let a re-run of a job that signs nothing (a flaky post-publish deploy) revoke a
tag's allowlist entry by flipping the run back to `in_progress`. Widening to
in-flight runs does not weaken the control: under the old gate, anyone able to
push a tag could already allowlist it by waiting for the run to finish.

The correlation fetch reads the workflow name from the
`RELEASE_WORKFLOW_FILE` env var; `CERT_SUBJECT` is a
separate literal regex that names the same workflow, kept in sync by convention
(both sit in the env block with a "change both together" note). They are not
auto-derived from one value: building the anchored, regex-escaped `CERT_SUBJECT`
from the var in shell would be more error-prone than the drift it prevents, and
a mismatch fails safe anyway (the runs query 404s, surfaced as operational, not
a false page).

The suppression is fail-closed: an unknown tag or a malformed SAN still alerts,
an *empty* allowlist file disables suppression (so every match alerts), and a
*missing* allowlist file is a hard error that fails the run (exit 2, surfaced as
operational). A broken correlation input can never silently silence a real hit.

Two residual gaps are accepted, both requiring the attacker to also subvert the
signing path (not just forge a log entry). First, an attacker who re-signs an
*existing* release tag is suppressed, because that tag is on the allowlist.
Second, the allowlist keys on the existence of an on-tag run at
`refs/tags/<tag>` in **any state and of any conclusion**, not on proof that the
sign step itself ran: signing happens mid-run, so a real release whose later
step flakes still concludes `failure` (e.g. `v0.18.0` itself) and must stay on
the allowlist, which means gating on `conclusion == success` is not viable (it
would re-create the [#1902](https://github.com/NVIDIA/aicr/issues/1902) false
positive on genuine releases). A run that failed *before* the sign step
therefore still allowlists its tag. Closing both tightly needs a
per-signing-step or per-tag entry-count / provenance check (did the sign step
succeed; how many entries a known tag is expected to have), tracked as a
follow-up in
[#1887](https://github.com/NVIDIA/aicr/issues/1887).

### Why v2, and why identity monitoring is feasible now

Identity monitoring is a linear scan of every entry added to the log since the
last checkpoint, because Rekor's index cannot be queried by certificate SAN and
AICR's keyless release identity has no email or fixed public key to search on.
On the Rekor **v1** firehose that scan runs roughly 50x slower than the log
grows, so it can never keep up inside a bounded CI job: the earlier v1
identity config timed out on every run and never completed a single scan
([#1623](https://github.com/NVIDIA/aicr/issues/1623)). Rekor **v2** is
tile-based: bulk 256-entry reads let a single worker outpace the log, so the
identity scan is a cheap job that always finishes.

### Why our own tool, not the upstream reusable workflow

AICR opted into v2 **early** via a separate TUF target,
`signing_config_rekor_v2.v0.2.json` (see `pkg/trust`). Sigstore's **default**
signing config, `signing_config.v0.2.json`, lists only Rekor v1 and, per
Sigstore's [rekor-evolution](https://blog.sigstore.dev/rekor-evolution/) plan,
stays the ecosystem default "for the foreseeable future". Before
[sigstore/rekor-monitor#1118](https://github.com/sigstore/rekor-monitor/pull/1118)
(merged 2026-12-01), the upstream `sigstore/rekor-monitor` read only the default
config, so a v2 shard URL fell through to v1 and failed. From #1118 on it reads
the v2 target first. AICR has not run the upstream reusable workflow against v2.

Upstream still has no release allowlist, no identity scan that resumes across
runs and reports `degraded` when it stops converging, and no classification that
lets the workflow page only on a security signal. `tools/rekor-monitor` adds
those, reads the v2 signing config AICR signs against
(`trust.ResolveSigningConfig`), and reuses the upstream rekor-monitor
**library** packages for the security-critical work (tile consistency proofs and
identity search), so we do not reimplement transparency-log verification.
Retiring it in favor of upstream needs upstream to cover those first. To inspect
the current v2 shard the way the tool resolves it:

```bash
go run ./cmd/aicr trust update --emit-signing-config signing-config.json
jq -er '[.rekorTlogUrls[] | select(.majorApiVersion == 2)] | sort_by(.validFor.start) | last | .url' signing-config.json
```

### Checkpoint and first run

The monitor persists its cursor as the `rekor-v2-checkpoint` artifact between
runs (a deliberately fresh name, so the stale v1 `checkpoint` artifact from the
earlier design is simply ignored, no migration). The **first** run has no prior
checkpoint, so it establishes a baseline at the current v2 tree head and skips
the identity scan; every run after that scans only the newly-added window.
Entries predating the baseline are covered by release-time verification (the
`aicr verify` path), not by this monitor.

### Catching up across runs (large backlog windows)

The identity scan is linear in the window size, so a window that has not
advanced for a while (a multi-hour Sigstore/TUF outage, or a finding that
deliberately holds the cursor) can grow past what one run can scan inside the
pass deadline. Rather than re-scan (and time out on) the whole window every run,
the scan is **resumable**: each run scans (in `scanChunkSize` chunks) whatever
fits before a **soft time budget** expires -- it stops once the pass deadline is
within `scanBudgetHeadroom` -- and persists how far it got in a `<checkpoint>.scan`
companion carried in the same artifact. The time budget is the primary bound, so
catch-up adapts to scan speed (a slow run covers fewer entries, a fast run more)
and never overruns the deadline; `maxScanEntriesPerRun` is only an outer safety
ceiling on a single run. On a same-shard window the signed checkpoint advances
(and the companion resets) only once the scan reaches head; the other advance
paths (first-run baseline, an empty window, and a shard rotation) re-baseline and
are reported as such. So a large backlog is caught up over several hourly runs
while each run stays within budget, with no coverage gap for a same-shard window.
A partial catch-up run is a clean (exit 0) pass; its log line reads `catching up,
N entr(y/ies) remaining`. A finding halts catch-up at that chunk (it is
re-detected until triaged), so a partial-clean same-shard pass never coexists with
an open finding alert; the one exception is a shard rotation, which re-baselines
past any held finding (rare, yearly) and reports the abandoned prior-shard count.
This is what unblocks a backlog like the ~1.2M-entry window that followed the
[#1902](https://github.com/NVIDIA/aicr/issues/1902) correlation fix, where the
earlier single-pass scan timed out every run and never advanced.

A catch-up is only healthy if it converges. Each partial pass records its
`remaining` count in a second `<checkpoint>.stall` companion; if `remaining`
fails to decrease for `maxCatchUpStallRuns` consecutive passes (the log is growing
faster than the per-run scan), the run returns a `degraded` classification instead
of `clean`. That is a non-security failure, so it never pages like a compromise,
but it makes the run go red and — after the workflow's usual consecutive-failure
streak — opens the low-urgency degraded issue. The stall trend resets on any
checkpoint advance, so once catch-up resumes (or the log growth slows) the monitor
returns to `clean` on its own. This closes the gap where a permanently-behind
catch-up would otherwise report green indefinitely.

### Recovering a wedged checkpoint artifact

The cursor and its `.scan`/`.stall` companions travel in one GitHub artifact
(`rekor-v2-checkpoint`). A corrupt companion is self-healing on most paths (an
advance rewrites it), but a malformed `.scan` on the identity-scan path fails the
pass, and the `if: !cancelled()` upload re-publishes the bad artifact, so the next
run re-reads it: a wedge that only a human can clear. Symptom: consecutive
`operational` runs whose logs show a scan-progress parse error (`failed to parse
scan-progress file` / `scan progress exceeds window end`), not an upstream outage.

To recover, delete the poisoned artifact so the next run re-baselines from head:

```bash
# find the latest rekor-v2-checkpoint artifact from a main run
gh api "repos/NVIDIA/aicr/actions/artifacts?name=rekor-v2-checkpoint&per_page=100" \
  --jq '[.artifacts[] | select(.workflow_run.head_branch == "main")] | sort_by(.created_at) | last | {id, created_at}'
# delete it (replace <id>)
gh api -X DELETE "repos/NVIDIA/aicr/actions/artifacts/<id>"
```

Coverage cost: re-baselining skips identity-scanning the window between the last
good checkpoint and the current head (consistency is unaffected). That gap is the
same one a first run has, and is acceptable for recovery; note it if the skipped
window is large.

### Shard rotation (and what the operator sees)

Shard rotation (`log2025-1` -> `log2026-1` -> ...) needs no config change here:
the tool reads the live shard set from the signing config every run. It does,
however, leave a small, **intentionally visible** identity-scan gap that a
maintainer should recognize in the run logs:

- **On the first pass after rotation**, the previous checkpoint is on the old
  shard and the current one is on the new shard (different logs), so there is no
  meaningful cross-shard window. The monitor **re-baselines on the new shard**
  and logs `shard rotation detected: ... re-baselining ...`. Entries appended to
  the old shard just before rotation, and new-shard entries before the
  re-baseline, are not identity-scanned this pass (the vendored `IdentitySearch`
  only reads the latest shard).
- **If the new shard is still empty** when the monitor first sees it, the
  size-0 checkpoint is not persisted (`WriteCheckpointRekorV2` skips size-0
  writes), so the pass collapses to a normal first run and logs `baseline
  established at tree size N (first run; identity scan skipped)` once the shard
  has entries. Those `[0, N-1]` entries are the standard forward-looking
  first-run gap.

In both cases the un-scanned entries are covered by **release-time verification**
(`aicr verify` runs against each release's own bundle), so this is a
monitoring-coverage gap, not a verification gap. A follow-up may add a one-time
new-shard backfill; until then, treat a rotation log line as a prompt to
spot-check releases made around the rotation boundary.

### Daily release re-verification

`Release Re-Verification` (`.github/workflows/release-reverify.yaml`) runs daily
and answers the question the Rekor monitor cannot: did the release we published
actually **ship** the artifacts a consumer needs to verify it? The monitor proves
the log is sound; it says nothing about a signing-side upload that silently
failed or was skipped, which leaves a published release whose provenance cannot
be reconstructed while nothing in the log is wrong
([#1461](https://github.com/NVIDIA/aicr/issues/1461)).

It also declares `workflow_dispatch`, which matters operationally: GitHub
disables scheduled workflows after 60 days of repository inactivity, so a manual
dispatch is how a maintainer re-arms the schedule. It is also the way to get an
on-demand run right after cutting a release, rather than waiting for the next
day's cron to be the first thing that looks at the new artifacts.

Each run resolves the latest non-draft, non-prerelease release (never a hardcoded
tag; the resolved tag is written to the job summary) and runs the **shipped**
verification commands against it, exactly as
[`supply-chain-verification.md`](../integrator/supply-chain-verification.md)
documents them:

- the `linux/amd64` archive against `aicr_checksums.txt`, then its
  `aicr-attestation.sigstore.json` SLSA provenance bundle via
  `cosign verify-blob-attestation` pinned to `on-tag.yaml@refs/tags/<exact tag>`.
  This is delegated wholesale to the `install-aicr-release` composite that UAT
  release cells already use, so there is one hardened implementation of the
  binary check, not two. When that composite fails, the classifier re-runs
  **both** of its sub-checks (the checksum and the provenance) rather than
  presuming which one broke: the attestation binds the *binary* while
  `aicr_checksums.txt` covers the *archive*, so a manifest that stopped matching
  an otherwise-valid archive would otherwise report "transient" every day while
  every consumer following the documented checksum flow fails every time;
- `recipe-catalog.sigstore.json` (a loose asset, deliberately outside
  `aicr_checksums.txt`) via `aicr recipe verify-catalog`, run with the released
  binary just verified — the only check that proves the *shipped* binary's
  embedded `registry.yaml` and `validators/catalog.yaml` still digest to what the
  release signed;
- the `linux/amd64` SPDX SBOM every release must publish for each binary in
  `EXPECTED_SBOM_BINARIES`, and each one's sibling `.sigstore.json` bundle. The
  expected set is derived from the **tag**, mirroring
  `expected_release_asset_names()` in `.github/scripts/release-images.sh`, never
  from the release's own inventory: derived from the release, only a zero-SBOM
  release would be a finding, and deleting one of the two would leave the check
  verifying the survivor and reporting clean. Gated on `SBOM_SIGNING_FLOOR`
  (`v0.18.0`): releases at or before it predate SBOM signing
  ([#1957](https://github.com/NVIDIA/aicr/issues/1957)) and legitimately ship
  unsigned SBOMs, while every later release must ship a bundle per SBOM.

Classification reuses the monitor's vocabulary and exit codes so both workflows
triage identically: `clean` (0), `tamper` (1, security), `operational` (3). A
`tamper` finding opens a security issue **and** posts a Slack alert through the
same `SLACK_SERVICE` webhook rekor-monitor uses, so an incident-grade finding
does not depend on one channel. Operational failures page no one, and only three
consecutive failed scheduled runs open a calm `area/ci` degraded issue. Only a
`failure` conclusion counts toward that streak: a canceled or timed-out run says
nothing about upstream health.

**The alert is tag-scoped, and that is a deliberate divergence from
rekor-monitor.** The issue title carries the resolved tag, and a clean run only
closes the alert for the tag it actually verified. The job checks the latest
release, so a clean run on `vX+1` proves nothing about `vX`; closing `vX`'s issue
would silently resolve a live finding on a release that is never re-checked
again. The degraded issue has no such scoping, because it tracks the checker's
own health rather than a release, so any clean run clears it. rekor-monitor's
alert is release-agnostic (it tracks the log), which is why a clean run genuinely
clears it there.

**`tamper` is asserted only on positive evidence**, never as a fallback, so an
outage cannot masquerade as a missing entry. "Missing" means an asset name is
absent from the release's own asset inventory, or an attestation is absent from
an archive that already downloaded and checksummed. Neither is reachable from a
failed network call: a failed read aborts the step before any comparison, and an
inventory file that cannot be read at all demotes and stops rather than reporting
every asset as missing. A failed *cryptographic* check is promoted to `tamper`
only when every demotion test declines it:

- the command was not killed (`timeout` exit 124, or 137 from a SIGKILL or the
  OOM killer);
- it produced a non-empty, readable log: `grep` declines to match an empty file
  and exits 2 on an unreadable one, either of which would otherwise sail straight
  through the pattern guard;
- every Sigstore liveness probe answered. Both the TUF CDN and Fulcio are
  probed and **all** must respond, so a Fulcio-only outage demotes too. Rekor v2
  shard hostnames rotate, so no fixed shard is probed;
- the captured output carries no transport or outage signature.

All of these are demote-only, so the worst case is a real finding reported as
operational: still a red job, still a degraded issue after three days, and it
re-fires the next day. Never the reverse. The cost of that bias is that a probe
URL which broke permanently would silently disable paging, so each probe failure
is logged by name. Any failure *before* the classifier runs leaves the
classification empty, which the gates treat as operational by construction.

One fault in the step fails in the **opposite** direction and is guarded
separately: if `sort -V` cannot order the tag against the SBOM signing floor, an
unguarded comparison would read as "at or before the floor" and skip every SBOM
check while logging that it did so on purpose. That is silent under-verification
rather than a false page, and it is demoted explicitly.

Two things are deliberately out of scope, both tracked as follow-ups:

- **Container-image OCI referrer attestations** (SBOM / OpenVEX / SLSA
  provenance, [#1982](https://github.com/NVIDIA/aicr/issues/1982)). Those live in
  ghcr.io's referrer store — a different system with a different retention and GC
  model from GitHub Releases — and re-verifying eight images times nine
  attestations each (provenance on the index and on each of the two platform
  manifests, plus a CycloneDX SBOM, an OpenVEX document and a signed check
  results Test Result on each of those two manifests) would add roughly
  seventy-two registry round-trips per run,
  multiplying operational noise
  against the one signal this job exists to keep crisp. The images are already pulled and scanned weekly by
  `vuln-scan-images.yaml`. A registry-side sibling check must use
  `gh attestation verify --bundle-from-oci`, otherwise it reads GitHub's
  attestations API and proves nothing about the registry copy's retrievability.
- **Rekor entry liveness by log index.** `cosign verify-blob-attestation`
  verifies a self-contained bundle: the inclusion proof and RFC3161 timestamp
  travel inside it and are checked against the live Sigstore trust root. A pass
  proves the bundle is retrievable and cryptographically sound, not that Rekor
  would still serve that entry by index.

Triage is in the workflow file's header comment. In short, a security issue names
the exact artifact:

- **Absent asset**: a signing or upload step silently skipped. Re-upload and
  re-sign the asset, or re-cut the release.
- **Present asset that fails verification**: read the **verifier's reported
  failure reason** before concluding anything. `cosign verify-blob-attestation`
  fails on a certificate-identity or predicate-type mismatch just as it does on a
  digest mismatch, so an asset re-signed under a different workflow identity, with
  its bytes fully intact, produces the same red as tampering. A digest mismatch
  means the published bytes are not what the release signed and is an incident;
  an identity or predicate mismatch is a signing-path problem, and the remediation
  is different.

## Recipe Catalog Release

`Catalog Release` (`.github/workflows/catalog-release.yaml`) publishes the
recipe catalog a release embeds as a signed OCI artifact at
`ghcr.io/nvidia/aicr/catalog` (#3925). It runs on every release tag beside
`On Tag Release`, which does not wait for it.

| Job | What it does |
|-----|--------------|
| `publish` | Packages the catalog the tagged commit embeds (`recipes.FS`, so the Go sources and docs under `recipes/` stay out) with the catalog version and supported AICR range as manifest annotations, pushes it as `candidate-<run-id>`, signs the manifest digest keylessly with the workflow's identity, and attaches the Sigstore bundle as an OCI referrer. |
| `qualify` | Fetches the candidate by digest and refuses it unless a signature verifies and the AICR version is in its range. Then it resolves the `uat-kind-sim` lane's recipe from the fetched catalog alone (`externalOnly`), deploys it on a kind cluster with simulated GPUs, and runs the conformance validator Jobs against that recipe. It validates the resolved recipe, not the bundle's copy: the lane disables the GPU operator and DRA driver, so the bundle's recipe names no GPU advertiser. It fails unless both recipes record the fetched catalog's content digest and at least one validator Job ran. The `catalog-qualification` report records the AICR commit and the image IDs of the validators it built from that commit; side-loaded into kind, they have no registry digest. |
| `promote` | Tags the qualified digest, and nothing else. |

| Trigger | Catalog version | Supported AICR range | Promoted tag | Signer identity |
|---------|-----------------|----------------------|--------------|-----------------|
| `vX.Y.Z` or `vX.Y.Z-rcN` tag | the tag | `>=X.Y.0-0 <X.(Y+1).0-0` | the tag | `catalog-release.yaml@refs/tags/v…` |
| Manual dispatch from `main` | `0.0.0-staging.<run>` | `>=0.0.0-0` | `staging` | `catalog-release.yaml@refs/heads/main` |

The dispatch is a rehearsal of the whole pipeline that never touches a release
tag: `gh workflow run catalog-release.yaml --ref main`.

**When a run fails.** Use **Re-run failed jobs**, not **Re-run all jobs**:
`qualify` and `promote` then act on the candidate `publish` already signed,
where re-running `publish` pushes and signs a new one. A qualification failure
promotes nothing and leaves only `candidate-<run-id>` in the package. The
catalog a tag ships is the one its commit embeds, so a catalog defect is fixed
by the next release, not by republishing. `crane tag` is idempotent, so a
failed `promote` is safe to re-run.

**Verifying a published catalog.** Fetch it by digest; the tool refuses to
extract it unless a signature from the release identity verifies. `fetch`
records the catalog's content digest from its staged extraction under the
temporary directory (`TMPDIR`), not from `-out`, and refuses the catalog when
it cannot compute that digest. On a case-insensitive filesystem, such as the
macOS default, it cannot: there `fetch` verifies the signature, then fails
without writing `catalog` or the report, so `aicr recipe` does not run. To
fetch on such a host, point `TMPDIR` at a case-sensitive volume. `aicr recipe`
then reads `catalog` itself, and records the report's `contentDigest` only when
`catalog` is on a case-sensitive filesystem too; on a case-insensitive one it
resolves the recipe without capturing the catalog, logs a warning, and the
recipe records no `metadata.catalog`. `aicr recipe` checks no signature on a
`--data` directory, so a catalog is verified only when `fetch` produced it. See
[Catalog identity in recipes](../integrator/data-extension.md#catalog-identity-in-recipes).

```shell
go run ./tools/catalog-release fetch \
  -reference "ghcr.io/nvidia/aicr/catalog@$(crane digest ghcr.io/nvidia/aicr/catalog:v1.6.0)" \
  -identity '^https://github\.com/NVIDIA/aicr/\.github/workflows/catalog-release\.yaml@refs/tags/v.+$' \
  -aicr-version v1.6.0 -out catalog -report report.json &&
aicr recipe --data catalog --external-only --service eks --accelerator h100 --intent training
```

The recipe's `metadata.catalog` records mode `standalone` and the report's
`contentDigest`. Go callers can load the catalog by the report's
`manifestDigest` with `aicr.OCISource(repository, digest)`, which checks the
same signature before extracting it; without `aicr.WithTrustPolicy` it only
warns when that check does not admit the catalog. See
[Who published an OCI catalog](../integrator/go-library.md#who-published-an-oci-catalog).
`fetch` verifies only catalogs AICR's release workflow signed: its one rule is
the built-in keyless rule. A catalog signed with `publish -signing-key`, or by
another publisher, is verified through a trust policy instead; see
[Catalog rules](../user/artifact-verification.md#catalog-rules). Resolving a
named catalog by reference belongs to #3913.

## Registry Chart Drift Report

`Registry Drift Report` (`.github/workflows/registry-drift.yaml`) runs weekly
(Mondays 07:00 UTC) and answers a question the weekday Renovate PR run
deliberately does not: which of the chart pins in `recipes/registry.yaml`
have moved upstream? Renovate's custom manager extracts every pin, but a
`packageRules` guard disables the `registry-chart` depType for the weekday
run, because an AICR component bump is never a version-string edit — it can
rename a values path `nodeScheduling` writes into, move the rendered image
set, or need an ADR-021 upgrade record, none of which a one-line bot PR
checks. This workflow force-re-enables that depType under
`RENOVATE_DRY_RUN=full`, so Renovate can report drift without ever pushing a
branch or opening a PR.

Each run posts a one-line digest to Slack, counts only, with a `details` link
to the run. The run's job summary carries the same headline, the call to review
and a table each of the charts behind, withheld and unresolved, plus any newer
prerelease lines. The run also
uploads a `drift-report` artifact (`drift-report.json` plus the raw Renovate
report) retained for 90 days — long enough to review weeks after the Monday post. A
manual `workflow_dispatch` run has Slack posting off by default so it can be
validated silently, and a same-repo PR touching the drift surface also runs
the report against its own branch, always without posting.

Renovate offers the highest version number per release line, which is not the
same as the newest release: a registry can carry a frozen or retracted line
numbered above the maintained one. The report therefore screens candidates by
publish date. Helm dates come from Renovate, and OCI dates come from each chart
manifest's `org.opencontainers.image.created` annotation. Within each release
line (a major for a major update, a major and minor otherwise), the report
walks down from the highest version. A version published more than a day
before the current pin is withheld and listed in the row's `predating` field.
The first version that is not withheld is offered, and older versions of that
line are dropped. Every line is offered on its own terms, so a chart two minors
ahead offers both, and the nearer one is listed in `alternatives`: it is often
the step to take, as when a chart refuses an upgrade that skips a minor. A chart
whose every candidate was withheld
is counted as `withheld` rather than behind, so a reviewer decides it
explicitly. A version that could not be dated is still offered, as before the
screen existed. Its row's `unscreened` field says why, and the digest counts
such rows.

Renovate does not move a pin on a prerelease to another line's prerelease, so
for an OCI chart pinned to one the report lists the repository's tags itself.
The report's `prerelease` array names the newest version of each newer
prerelease line, such as grove's `v0.2.2-beta1` beside its `v0.1.0-alpha.17`
pin. It is information: the pin stays where Renovate's answer put it, the digest
does not count it, and a `problem` says the tags could not be listed.

On receiving the Monday digest, review it with the
[`aicr-reviewing-component-drift`](https://github.com/NVIDIA/aicr/blob/main/.agents/skills/aicr-reviewing-component-drift/SKILL.md)
skill: it turns "what moved" into a ranked take/hold/defer recommendation per
component, gathering values-path, lockstep-family, BOM, CRD/upgrade-record,
and Kubernetes-compatibility evidence. The skill only recommends — the
registry edit, `make bom-docs`, and the PR are separate, human-initiated work.

## Recipe Image Scan

`Recipe Image Scan` (`.github/workflows/recipe-image-scan.yaml`) scans every image each leaf recipe deploys and matches the results back to each recipe with [`aicr assess`](../user/cli-reference.md#aicr-assess) ([#1473](https://github.com/NVIDIA/aicr/issues/1473)). It is the inventory signal: what each recipe ships, how complete the coverage is, and the Medium and higher findings in it. The `Weekly Image Vulnerability Scan` is the review queue, the findings we triage and fix, and it is unchanged. This workflow runs only on manual dispatch, posts nothing to Slack and keeps no history between runs.

The workflow has three jobs:

1. **Inventory.** `aicr recipe list` lists the leaf recipes, and `tools/recipe-image-scan leaves` turns each one's criteria into `aicr recipe` flags, leaving out any value of `any`. Each recipe resolves at its default profile.
   - Two leaves get special handling. A leaf whose criteria are all `any`, today only `monitoring-hpa`, is skipped and named in the job log: no query selects it alone, and every recipe already applies it. `h100-gke-cos-training-kubeflow` gets a placeholder `--gke-tcpxo-interfaces` mapping, the one the recipe-overlays chainsaw test uses, because its recipe fails closed without one and the mapping changes no image.
   - A leaf whose criteria resolve to a recipe that does not apply it, or that fails to resolve or to assess, is listed in `inventory/failures.txt`, and the job goes on with the rest.
   - `aicr assess` without scans lists each recipe's images. `tools/recipe-image-scan plan` then plans one scan for each distinct platform manifest the recipes need, so an image that several recipes deploy is scanned once.
2. **Scan.** Twelve shards run grype, at the version `.settings.yaml` pins, over the plan. A matrix of one job per image would pass the 256-job limit. A scan that fails is listed in the summary, and its image platform counts as unscanned.
3. **Assess.** It runs `aicr assess --scan-results --min-severity medium` for each recipe, against that recipe's own scans. `--digests-from` points at the recipe's inventory report, so a tag that moves or fails to resolve again between the jobs keeps the digest that was planned and scanned.
   - The summary has one row per recipe, with coverage and unsuppressed Critical, High and Medium finding counts summed over the matched scans. Lower severities are left out as noise, though each scan's `counts` still cover every severity.
   - A catalog line follows the rows. It counts each manifest once across recipes, and each unsuppressed advisory once at the highest severity any report gives it. An advisory is keyed by its CVE when its ID or one of its aliases is a CVE, so a `GHSA-` or `GO-` ID in one scan and its CVE in another count once.
   - The summary then lists failed scans, leaves that were not inventoried and recipes that were not assessed. Either of the last two fails the job, after the reports upload.

The `recipe-image-inventory` artifact holds the generated recipes, the inventory reports, `inventory/failures.txt` and the plan. The `recipe-image-assessments` artifact holds the `ImageAssessment` reports.

Registries are read anonymously, so an image in a private registry, such as the EKS EFA plugin in ECR, is reported unresolved. The workflow applies no VEX and writes none. `.openvex.json` covers AICR's own images, and grype matches a bare `pkg:oci/<name>` product to any repository with that name, so applying it to upstream images could hide a finding in an unrelated image. It caches no scans: every run scans every planned manifest.

## PR Approval Reminder

The repository requires a maintainer to approve CI for every pull request from
an author outside the NVIDIA GitHub organization. Until someone clicks
**Approve and run workflows**, the PR's `pull_request` workflows, the Merge
Gate included, do not run, and each new push needs another approval. A bot PR
can wait the same way; pushing a signed maintainer commit to its branch also
starts its CI.

`PR Approval Reminder` (`.github/workflows/pr-approval-notify.yaml`) runs at
06:07, 11:07 and 15:07 Pacific time. It posts one Slack message listing the
open, non-draft PRs whose latest commit is waiting for that approval, oldest
wait first. Bot PRs are listed too, except Renovate's dependency PRs (opened by
`github-actions[bot]` from a `renovate/` branch), which maintainers land with
the [`aicr-batching-bot-prs`](https://github.com/NVIDIA/aicr/blob/main/.agents/skills/aicr-batching-bot-prs/SKILL.md)
skill. The message carries any alert, naming the PRs it is about, and one
line of waiting PR numbers with a **details** link to the run. The line for
each PR is in that run's job summary. Slack folds attachment text only past
700 characters or 5 line breaks, and a folded attachment still shows its first
lines, so the per-PR lines stay out of the post.

A run posts only when something is new since the last delivered reminder: a
waiting PR or commit it did not list, or a listed commit that has since failed
`ci-safety`. A PR leaving the list is not news. An Actions cache entry records
what the last post listed. When GitHub evicts that entry, the next run posts
again. When nothing is waiting, it posts nothing. If the lookup of waiting PRs
fails or hangs, it posts a link to the run instead, every time. A
Slack delivery failure or a scheduled run that GitHub drops still leaves the
channel quiet, so check the workflow's run history if reminders stop. A manual
`workflow_dispatch` run only logs the message unless `notify_slack` is set, and
then it posts even when nothing is new. The
reminder does not cover `/ok-to-test` or copy-pr-bot's `/ok to test`, which
leave no pending state to query.

### CI Safety Verdict

Each PR's line names the commit waiting for approval and carries the verdict
of CodeRabbit's `ci-safety` check on it. The check is defined in
`.coderabbit/pre-merge-checks/ci-safety.md` and reports as its own check run,
red when it fails. CodeRabbit reads a fork PR's check from the base branch, so
a contributor cannot change it, and `.coderabbit.yaml` lifts CodeRabbit's
default exclusions for Go and module files and for `package-lock.json`, so the
check sees every file Go compiles and the npm lockfile the docs gate installs
from.

| Verdict | Meaning |
|---------|---------|
| `pass` | CodeRabbit found no CI-abuse signals. This is not a safety guarantee. |
| `FAILED` | CodeRabbit found a change that would make CI do more than build and test AICR. Read its findings in the check run before approving. Any failure also puts an alert line at the top of the message. |
| `FAILED on an earlier commit, not re-run` | The waiting commit has no result, as after a merge from `main`, and the newest result on a commit before it is a failure. Treat it as `FAILED`. |
| `not re-run on the newest commit, an earlier commit passed` | The waiting commit has no result and the newest result on a commit before it is a pass. Read what changed since the commit that passed. |
| `pending` | The check is still running. |
| `inconclusive` | CodeRabbit could not finish the check. |
| `missing` | Neither the waiting commit nor any of the 20 commits before it has a result, for example because CodeRabbit paused its reviews of the PR. A result on an older commit is not read. |
| `lookup failed` | The reminder could not read the check, or the PR changed while it looked. A warning line at the top links the run log, which names the error. Treat it as `missing`. |

For any verdict other than `pass`, comment `@coderabbitai run pre-merge checks`
on the PR to run the check on its latest commit. A line also flags a PR that
edits `.github/workflows/`, which decides what an approved run executes and on
which runners, or one with too many changed files, or a failed lookup, for
that to be checked. Read those PRs' workflow files in full.

### Screening Flags

Fixed rules then read the waiting commit's changed files from the GitHub API,
never by checking out the PR. Each line ends in one of these:

- `flags:` and what fired: up to eight flags, each with up to three files,
  then a count of the rest.
- `no flags`, only when no rule fired and `ci-safety` passed on that commit.
- `screening incomplete, needs a human`, when no rule fired but the
  `ci-safety` result is pending, missing, inconclusive or from an earlier
  commit, or the changed files could not be read.

A `FAILED` verdict with no rule flags ends with the verdict itself.

| Flag | Fires on |
|------|----------|
| `first-time contributor` | An author who has not committed to the repository before. |
| `N changed lines` | More than 2,000 added and deleted lines. |
| `only the first 300 files checked` | A file list the compare API capped. |
| A path label, such as `CI definition`, `Makefile`, `tools/`, `script`, `Go module files`, `container build`, `Python dependencies`, `kind cluster config`, `agent instructions` or `CodeRabbit config` | A changed or renamed file under a path that decides what CI runs, how it builds, or what agents are told. `script` includes script templates such as `deploy.sh.tmpl`, `container build` includes names such as `aiperf-bench.Dockerfile`, and `kind cluster config` covers `.ctlptl.yaml`, which `make cluster-create` applies to the PR E2E cluster, `kwok/kind-config.yaml`, from which the KWOK recipe lanes create theirs, and `.ctlptl-kwok.yaml`, which the local `make kwok-cluster` applies. |
| A code label, such as `runs processes`, `network access`, `reads the environment`, `TestMain`, `credential name`, `network tool` or `home or runner path` | An added line that does more than build and test AICR. The Go labels apply only to `.go` files, and `home or runner path` skips Markdown files and `docs/`. |
| `long base64-like string`, `hex-escaped bytes`, `hidden Unicode` | An added line that could hide a payload or disguise code. Hidden Unicode is any character Unicode marks as default-ignorable, such as zero-width, direction-control and tag characters, plus the Arabic letter mark. The variation selector U+FE0F is flagged too, except where it selects an emoji: right after an emoji, or in a keycap emoji such as the digit-one keycap. |
| `very long added line` | An added line over 4,000 characters. The other line rules skip it. |
| `no text diff (binary or too large)` | An added or changed file with no patch to read. |
| `renamed, content not compared` | A renamed file GitHub reports with no changes and no patch. A renamed file with edits too large for a patch reads `no text diff (binary or too large)` instead. GitHub reports a renamed binary as unchanged even when its bytes changed, so a pure rename and a renamed, modified binary read the same. |
| `text aimed at automated reviewers` | An added line, or the PR title or description, addressed to a reviewing bot or model. |
| `YAML step that runs a command` | A `script`, `command`, `shell`, `run` or `args` step added under `tests/` or `kwok/`. |
| `image or chart source not used on main` | An added image or chart reference in a YAML, JSON or `.tpl` file under `recipes/`, `tests/`, `kwok/`, `validators/`, `infra/`, `deploy/` or `charts/` whose registry, or registry and org on a shared registry such as `ghcr.io`, matches no image entry in `docs/user/container-images.md` and no source field in `recipes/registry.yaml` on `main`. A single-field reference without a registry host, such as `image: org/name:tag`, counts as Docker Hub, and a trailing YAML comment is ignored. A Helm `repository:` value follows the next row instead. Other file types there, such as `.txt` or shell scripts, are not screened, and neither is a `testdata/` directory under the other six trees. Validator `testdata/` counts, because validator images ship it. Only added lines are read, one at a time, so a file renamed into these trees without edits is not checked, and neither is a source written as a YAML block scalar, inside a flow mapping, through an anchor and alias, as a string literal inside a template expression, or under a Kustomize `newName:` key. A registry given as an IP address, such as `192.0.2.1:5000`, or as a host name without a dot is not recognized. A manual run started on another branch compares against that branch's two files instead. |
| `image source changed, publisher not checked` | A Helm `registry:` or `repository:` change the screen cannot resolve: an added shared-registry `registry:` line such as `docker.io` or `ghcr.io` with no `repository:` in the same mapping, an added host-less `repository:`, a single name such as `busybox` included, with no `registry:` in its mapping, which inherits the chart's default registry, or a removed `registry:` or `repository:` override, which hands the choice to the chart's default. A removed line too long to read counts as a removed override. An in-place edit is checked through the line that replaces it, unless the mapping keys the hunk shows around it differ before and after, as when a parent is renamed or a new key is inserted above it. A `repository:` beside a `registry:` in the same mapping is checked as that registry plus its org, and a single name on Docker Hub as `library/`. JSON values files are read the same way, one-line objects included, with escaped strings decoded. |
| `image or chart source not checked, allowlist unavailable` | Every added image or chart source, when `docs/user/container-images.md` or `recipes/registry.yaml` could not be read. The run log carries a warning naming the error. |
| `unusual file name` | A file name with characters outside letters, digits and `._/@+-`, or longer than 200 characters. Such names are never shown. |

The rules live in `.github/scripts/pr-approval-notify.cjs`. Its tests include
planted attacks that must each be flagged with `ci-safety` passing. No CI job
runs them, so a PR that changes a rule must run
`node --test .github/scripts/pr-approval-notify.test.cjs` and report the
result. A rule match is a reason to read a file first, not a
finding. A clean result is not an approval either.

Approving runs the contributor's code in AICR CI, and the verdict and flags
only tell you where to look first. Read the full diff, starting with the
flagged files, and looking hardest at `.github/`, the `Makefile`,
`.goreleaser.yaml`, `tools/`, scripts, `go.mod` and `go.sum`, and tests,
including fixtures. The reminder never approves anything itself.

## Scheduled Run Failure Notifications

`Notify on Scheduled Run Failure`
(`.github/workflows/scheduled-run-failure-notify.yaml`) posts to Slack through
the `SLACK_SERVICE` webhook when a scheduled run on `main` of a watched
workflow fails. Most scheduled workflows report their result as their last
step, so a run that fails earlier, times out or never starts would otherwise
post nothing, and a failed week would look like a quiet one. The message is one
line that names the workflow, gives the run's conclusion unless it is a plain
`failure`, and links the run. A run that would post still posts when a lookup
it needs fails. If the decide step fails or times out, the message says the
notifier could not tell why the run ended. It posts through the same webhook as
the workflows it watches, so it cannot report a webhook that Slack rejects. A
watched run that fails for that reason, such as the UAT Status Dashboard's
11:00 UTC run, and the notifier's message about it both fail, and the failure
shows only as failed runs in Actions.

It posts on `failure`, `timed_out` and `startup_failure`. GitHub concludes a
run whose job exceeded its `timeout-minutes` as `cancelled`, so for a
cancelled run the notifier reads the cancelled jobs' annotations. A cancelled
run stays quiet in two cases. In the first, an annotation shows that a newer
run in the same concurrency group replaced it, no job timed out, a newer
scheduled run was waiting to report in its place, and the newest completed run
among the ten newest listed scheduled runs created before it exists and was
not cancelled, since a chain of replaced runs would otherwise never report. In
the second, it was cancelled before any job was created, which happens when it
is replaced while it waits behind another run of the same workflow, and a
newer scheduled run was waiting to run in its place. A newer scheduled run was
waiting when it was created before the cancelled run completed. One created
later does not count, since a manual dispatch in the same concurrency group
may be what replaced the run, and a dispatched run never posts. Every other
cancel posts,
including a timeout and a person's cancel of a run that has a job, with a
short detail saying what the notifier found. The notifier reads the
annotations of at most 50 cancelled jobs of a run, so a run with more posts
even when a newer run replaced it. Runs started by a push, a pull request or a
manual dispatch never post, and neither does a re-run attempt.

For a few workflows a plain `failure` does not post, and every other conclusion
is handled as above. Rekor Monitor and Release Re-Verification classify their
own failures. A security finding opens an issue and posts to Slack at once, and
an operational one opens an issue after three failed runs in a row. That count
reads the workflow's own run history, and a failed read counts nothing, so a
GitHub API outage that fails both the run and that read reports nowhere, and the
notifier does not post it either.

A run that would post stays quiet when the previous run would also have posted
by the rules above, completed on the same UTC date, and the notifier's run for
its first attempt left a receipt, so a workflow that keeps failing posts about
once per UTC day. A receipt is that notifier run's `Post to Slack` step
succeeding, which it does only once Slack accepted the message with HTTP 200 and
the body `ok`, or its `Held by an earlier message` step succeeding, which it
does only when this rule held it on an earlier receipt. A message Slack never
accepted does not hold the next one, and neither does a notifier run that
succeeded without posting for any other reason, such as a re-run's. Only the
previous run and its receipt are read, so a message passed on this way stands
for the rest of the day even after the run it names succeeds on a re-run. That
success says nothing of the later runs, which each failed on their own. The
chain ends at a run that would not post, a run re-run before the next one
decides, a missing receipt, or the end of the UTC day. The notifier finds its
run by its `run-name`, which starts with the id and attempt of the run it
notified for, and reads that run's steps in every one of its attempts, so a
re-run of the notifier run that failed or is still running does not hide an
earlier attempt's receipt. The previous run is the newest completed scheduled
run created before this one, skipping a run whose only attempt was cancelled
before any job was created, which never stands for the day's message. Only one
run stands as the previous run, only if it was created less than two days before
this run, and only among the ten newest listed scheduled runs created before
this one. The next failure posts again when the previous run would not have
posted, such as a success or a replaced cancel, or when its latest attempt is a
re-run. That attempt is read again after the receipt is found, so a re-run
started after the runs were listed counts. A re-run started after that read came
after the next failure was decided. A run still in progress is skipped as the
previous run, unless it is a re-run, whose first attempt may have ended the
failures, so the next failure posts. A previous run that was cancelled is judged
by the cancel rules above from its own creation and completion times, as its
notifier judged it, so one a dispatched run replaced, which posted, holds the
next failure. When a newer run replaced the previous run while a newer scheduled
run was waiting, and no job of it timed out, the scheduled run before it decides
whether the previous run posted. The next failure then posts if that run was
re-run, is still running, completed after the previous one, or may exist past
the page of runs the notifier lists, and that run's attempt is read again after
the receipt is found, so a change since the runs were listed posts. A previous
run that timed out, or that a dispatched run replaced, posted whatever the run
before it was, so that run is not read. If a lookup of why the previous run was
cancelled fails, or the notifier runs cannot be listed, the next failure posts.
The notifier run's job summary repeats the posted message. It adds "If the next
scheduled run also fails by the end of 2026-06-30 (UTC), this message may stand
for it, and it may not post. This message stands for no later run if this run
is re-run first or the notifier cannot confirm it." only when the next failure
would stay quiet once the notifier confirms this message. It says "may" because
the next run reads this one only once it completed and while it was created
less than two days earlier, which a long or overlapping run may miss. A re-run or a missing receipt keeps
this message from standing for the next run, which may still stay quiet by
another rule, such as a plain failure of Rekor Monitor. The date is the UTC date
this run completed, which the rule compares, not the date the message arrives.
Without that line, the next failure the same day may post again. The line stays
out of Slack, so the channel does not say when a later failure may stay quiet.
Such a failure shows in Actions as a notifier run whose `Held by an earlier
message` step ran.

When you add or rename a scheduled workflow,
`TestScheduledRunNotifyCoversEveryScheduledWorkflow` in `tests/releasepolicy`
fails until you do one of two things. Add its exact `name:` to the notifier's
`workflows:` list, in a single-quoted entry with `\` before any `\`, `+`, `*`,
`?`, `[` or leading `!`, since each entry is a filter pattern. The test fails on
any other entry, a glob included, even one that matches only this workflow
today. That escaping is the filter's. YAML's single quoting also applies, so an
apostrophe in the name is written twice, as in `'Bob''s Nightly Scan'`. Or add
it to `scheduledRunNotifyExempt` in
`tests/releasepolicy/scheduled_run_notify_test.go` with the reason it is not
watched, saying which of its failures reach someone and how. A workflow that
posts only when it succeeds is not exempt. The test also fails on an exemption
that names no scheduled workflow, so when you rename an exempt workflow, rename
its `scheduledRunNotifyExempt` entry too, or remove the entry if you add the new
name to the `workflows:` list instead. The test also fails on a workflow that
`main-red-notify.yaml` watches too, since its failure would post twice.

UAT Nightly Batch is exempt. One failing cell fails the whole batch, so it often
fails, and a message for each failure would repeat the UAT Status Dashboard's
nightly digest. A batch that fails before it dispatches a cell, or never starts,
leaves `no-run` in that digest for every enrolled `main` lane with no nightly
cell created since 04:00 UTC. A cell from a batch someone dispatched on `main`
since then still counts, since the dashboard reads cells, not which batch
dispatched them. The dashboard run the batch's completion starts is not
scheduled, so the notifier ignores it. The dashboard's own 11:00 UTC scheduled
run tries to send the digest when no earlier run delivered it, and the notifier
watches that run, but only for its own failure. With `SLACK_SERVICE` unset, that
run skips the post and succeeds, so neither the digest nor a failure message
reaches Slack. The digest is the dashboard's delivery of cell results, not a
report that the batch failed, and nothing posts a batch failure itself. The
dashboard reports only `main` cells. A failed release cell shows in the
on-demand `aicr-uat-report` skill only when it is run with `--all-versions`. A
rejected compatibility floor in `tests/uat/compat.yaml` shows only as an error
annotation on the failed UAT Nightly Batch run, so nothing reports it.

The notifier cannot see a run that never happened, such as a schedule GitHub
disabled after 60 days without repository activity, or a scheduled run GitHub
dropped. If a weekly digest stops arriving, check that workflow's run history.

## Reviewing Recipe Contributions

A recipe PR touches `recipes/overlays/`, `recipes/mixins/`,
`recipes/components/`, or `recipes/registry.yaml`. Three concerns:

1. **The recipe parses and resolves.** Covered by `make qualify` and
   the recipe unit tests; trust CI here.
2. **The BOM stays in sync.** `make bom-docs` must have been run; the
   `docs/user/container-images.md` change must be present in the PR
   when a chart pin, values file or `images.yaml` changed. See
   [recipe.md](recipe.md#bom-regeneration).
3. **The configuration is correct on the target hardware.** This is
   the hard one — maintainers cannot run a contributor's GB200 recipe
   on an H100. ADR-007 closes that gap with bundled evidence.

The evidence flow below is partly shipped: the pointer gates and ingest
run today, but evidence is not required to merge (the `recipe-evidence`
check is warning-only), so recipe acceptance still relies on author
attestation + maintainer judgement, informed by evidence when a pointer
is present.

## Evidence-Backed Review (ADR-007)

> **Status (partially landed).** `recipes/evidence/` now exists: the
> per-source pointer tree (`#1347` Option A / `#1401`) shipped, and
> signed nested pointers are committed today
> (e.g. `h100-gke-cos-training`, `gb200-eks-ubuntu-training`), each under
> `recipes/evidence/<recipe>/<src>/<digest>.yaml`. Two gates run on
> `recipes/evidence/**`: the **blocking** *Evidence Pointer Contract*
> (`tools/evidence-pointercheck`) rejects any committed pointer that lacks a
> signer claim, lives at a flat path, sits under the wrong signer directory,
> or whose *claimed* signer is not allowlisted — a structural check on the
> pointer's signer fields, not cryptographic signature verification (#1535);
> and the **warning-only**
> recipe-evidence verify gate (signature/integrity against OCI). Cryptographic
> trust is enforced **after merge, at ingest** (`evidence-ingest.yaml`), which
> verifies the signature pinned to the claimed signer before any result is
> counted (#1535). The ADR-007 `spec.maintainers` work (PR-D) and the
> `evidence/known-failure` and `evidence/exempt` labels are still future
> state. Treat
> proposed-only items below as design contract, not operational guide.

The motivating constraint: maintainers cannot independently re-run a
contributor's validator on hardware they don't have. The evidence
bundle is the trust artifact that lets a maintainer accept a recipe
they cannot reproduce.

### Reviewing a Recipe PR You Can't Run

Use this checklist on any PR that touches `recipes/overlays/**`,
`recipes/mixins/**`, `recipes/components/**`, or `recipes/registry.yaml`.
Items 1, 2, and 5 are validated automatically by the `recipe-evidence`
check; items 3–4 and 6–8 are maintainer judgement calls. The sticky comment
renders only Recipe / Source / Pointer / Verify / Digest-match columns — it
does not surface the signer identity or OCI ref, so review those from the
committed pointer file and the PR description.

1. **Pointer file present.** At least one per-source pointer file under
   `recipes/evidence/<recipe>/<src>/<bundle-digest>.yaml` — one immutable
   file per signed run — exists for every touched overlay. The CI gate is
   warning-only: when a recipe change has no matching pointer it flags the
   gap in the sticky comment but does not block merge.
2. **`recipe-evidence` check is green.** This warning-only OCI check runs
   `aicr evidence verify` per pointer; exit 0 means the bundle verified
   (predicate/schema parse, manifest-inventory hash binding, and — when the
   bundle is signed — signature + claimed-signer cross-check) **or** is a
   valid *pending* (unsigned) pointer. It does not by itself prove the signer
   is a trusted identity: the blocking on-disk pointer-contract gate is
   structural (it checks the *claimed* signer against the allowlist, not a
   cryptographic signature — see
   [#1535](https://github.com/NVIDIA/aicr/issues/1535)). A structured `exit: 1` (in `--format json`) requires explicit disposition
   (see [Exit-1 Review Process](#exit-1-review-process)); `exit: 2` is a hard
   fail. Both collapse to OS exit code 2, so distinguish them by reading
   `.exit` from `aicr evidence verify --format json`. A structured `exit: 3` is **not** a verdict on
   the bundle — verification never reached one. `failureCause.class:
   transient` (OS exit code 5) means the bundle was not readable (dead mount,
   unreachable registry) or the results recount did not finish before the
   deadline; re-run the check. `failureCause.class: canceled`
   (OS exit code 9) means the run was deliberately aborted. In neither case
   should the contributor be asked to change anything.
3. **Signer identity is acceptable.** Open the committed pointer file under
   `recipes/evidence/<recipe>/<src>/` and review its `signer` block. See
   [Signer Identity Trust Patterns](#signer-identity-trust-patterns).
4. **Bundle Open Container Initiative (OCI) ref matches PR description.** The PR template
   has no dedicated evidence section, so contributors paste the `bundle.oci` field
   into the PR description (see the recipe-development guide); confirm the
   pointer's `bundle.oci` matches the ref pasted in the PR description.
5. **Manifest inventory hash matches.** The shipped verifier binds
   `manifest.json` to the predicate's manifest digest and verifies every
   bundle file and phase-report digest against it. (The semantic
   material-slice / JCS subject-digest binding is proposed in ADR-007 but
   not yet implemented — today's canonicalization hashes the normalized
   full recipe, not a material slice.)
6. **Test environment is plausible.** The PR template captures cloud,
   accelerator, OS, Kubernetes version, and cluster size. A GB200
   recipe attested from a single-node Minikube is a red flag.
7. **BOM reflects the recipe's image set.** Spot-check the CycloneDX
   BOM in the bundle against `docs/user/container-images.md` for the
   touched components. Drift indicates the contributor's `aicr
   validate` ran against a different recipe than the one in the PR.
8. **Recipe changes are scoped.** A new accelerator overlay should not
   touch unrelated overlays or component values.

### Signer Identity Trust Patterns

`aicr evidence verify` records the OIDC issuer and identity from the
cosign keyless certificate but does not classify it. Classification against
the signer allowlist
([`recipes/evidence/allowlist.yaml`](https://github.com/NVIDIA/aicr/blob/main/recipes/evidence/allowlist.yaml))
is enforced in two places:

| Where | What is enforced |
|-------|------------------|
| Pull request | The blocking Evidence Pointer Contract (`tools/evidence-pointercheck`) rejects a pointer whose *claimed* signer is missing, sits under the wrong signer directory, or is not allowlisted. That is a structural check of the pointer's fields, not signature verification. The warning-only `recipe-evidence` check verifies the bundle signature and cross-checks it against the claimed signer. |
| Ingest, after merge | [`evidence-ingest.yaml`](evidence-ingest.md#classification) verifies the signature pinned to the claimed signer before it counts any result, and classifies the **verified** issuer and identity against the allowlist. A verified signer with no allowlist entry is reported with zero weight and never counts toward corroboration. |

Membership in a company or GitHub organization admits no evidence by
itself. Every signer, maintainers included, carries weight only through an
allowlist entry, so the allowlist change in a contributor's pull request is
the trust decision. Review it by class:

| Class | Who | Review |
|-------|-----|--------|
| `firstParty` | AICR project UAT workflows | Anchored `identityPattern` on a UAT workflow in `NVIDIA/aicr`. Only AICR project workflows belong here. |
| `community` | Individual contributor signers | Confirm the certificate identity belongs to the pull request author (for a GitHub Actions identity, a workflow in the author's fork). A mismatch warrants a comment, not an approval. |
| `partner` | Vetted partner organizations | Note the issuer, for example `login.microsoftonline.com/<tenant>/v2.0` or a workspace Google domain. The tenant is the trust anchor. None are onboarded yet. |

A signer attests that the bundle records the `aicr validate` run they
performed and the result it reported. That is provenance, not independent
proof that the recipe works; see
[What corroboration proves](../user/evidence-dashboard.md#what-corroboration-proves--and-does-not-prove).

### Exit-1 Review Process

A structured `exit: 1` (the `.exit` field from `aicr evidence verify --format
json`; the process itself exits with OS code 2) means the bundle verified
cleanly (signature, predicate/schema,
manifest-inventory hash, signer cross-check) but one or more validator
phases reported failures: a `failed` check, or an `other` check that ended
without a verdict (predicate schema `1.1.0` and later). Common causes: a
conformance check failed on the contributor's hardware, a performance
threshold was not met, an optional check requires a feature the
contributor's cluster does not have, or the run lost its connection to the
cluster while a check was running.

The CI check does not pass `--strict-results`, so an `exit: 0` bundle can still
list `strictFindings` in the JSON output. For predicate schema `1.2.0` and later,
signed results that disagree with the bundled reports are `exit: 2` (class
`integrity`), not `exit: 1`; for older evidence the same disagreement is only a
warning. The CI check runs verify with `--format json`, so its output has no
"Check warnings" section. Run `aicr evidence verify <pointer>` locally and read
that section of the summary, or read the `subRows` of the `results-recount`
entry (step 5) in the JSON `steps`. See
[`aicr evidence verify`](../user/cli-reference.md#aicr-evidence-verify).

A structured `exit: 1` is **not** the same as evidence/exempt: `exit: 1` means
"evidence was produced and shows a partial failure"; exempt means
"no evidence was produced."

**Workflow:**

1. Contributor declares exit-1 intent in the PR description (the PR
   template has no dedicated evidence section), with a reason.
2. If acceptable, apply `evidence/known-failure` label (not yet created — future state) and merge.
3. If not, request changes. Typical resolutions: narrow the recipe
   criteria so the failing check is not selected, fix the underlying
   constraint, or attest against a different cluster where the check
   passes.

**Acceptable** reasons cluster into: optional check not applicable to
this hardware; performance ceiling is hardware-limited; validator
under active rework. **Unacceptable**: "test was flaky, please merge"
or any reason that asks the maintainer to extend trust beyond what
the evidence shows.

### evidence/exempt Bypass Policy

> **Future state.** The `evidence/known-failure` and `evidence/exempt` labels
> are not yet created, and the recipe-evidence check does not yet implement the
> exemption bypass. This section describes the intended process, not current
> operational behavior.

The `evidence/exempt` label bypasses the recipe-evidence check
entirely. It exists for PRs that modify files under `recipes/` for
non-recipe reasons.

**Appropriate uses:**

- Mechanical refactors (file renames, comment-only changes, license
  header sweeps).
- Self-bootstrapping changes that wire up the evidence pipeline
  itself.
- Documentation edits that touch `recipes/` paths but no recipe
  semantics.

**Inappropriate uses:**

- "I don't have the hardware right now, please merge." Maintainers
  MUST NOT apply the label to skip an inconvenient evidence check.
- Recipe value changes (image versions, constraint thresholds,
  overlay merge behavior).

A PR carrying `evidence/exempt` must include a sentence in the
description explaining why the bypass is appropriate. The label is
queryable via `is:pr label:evidence/exempt` for audit.

### 6-Month Audit Runbook

Quarterly or semi-annually, walk the merged-recipe history to confirm
that what merged is still verifiable:

```bash
# Enumerate recently-touched pointers
git log --since='6 months ago' --diff-filter=AM \
  --name-only --pretty=format: \
  -- recipes/evidence/ ':(exclude)recipes/evidence/allowlist.yaml' | sort -u

# For each, re-verify against the current OCI artifact (POINTER = one path
# from the list above)
POINTER="recipes/evidence/<recipe>/<src>/<digest>.yaml"
aicr evidence verify "$POINTER"
```

Exit 0 confirms the bundle is still fetchable and the signature still
chains. If the OCI registry has been deleted the bytes are gone, so
`aicr evidence verify` (and `cosign verify-attestation`, which also pulls the
artifact) can no longer run. The only remaining record is the Rekor
transparency log: search it by the bundle digest recorded in the pointer to
confirm the entry existed and who signed it (it cannot recover the bytes).

```bash
# pull the digest out of the pointer and strip the algorithm prefix
DIGEST=$(yq -r '.attestations[0].bundle.digest' "$POINTER")
UUID=$(rekor-cli search --sha "${DIGEST#sha256:}" --format json | jq -er '.UUIDs[0]')
rekor-cli get --uuid "$UUID"
```

Pointers older than 24 months are past the V1 re-cert age cutoff (see
ADR-007 §"What V1 does not ship"). File an issue asking the
contributor (or a replacement) to re-attest.

### `maintainers:` Block Routing (Post PR-D)

ADR-007 PR-D adds an optional `maintainers:` block to recipe
metadata. It is a **routing surface**, not a merge-authority surface:
it provides a durable contact for re-cert prompts and lets the audit
runbook file re-cert issues. It does not confer merge authority and
does not replace the signer identity on the bundle.
