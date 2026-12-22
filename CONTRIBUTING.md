# Contributing to AICR

We welcome contributions from developers of all backgrounds and experience levels.

## Code of Conduct

This project adopts the Contributor Covenant v2.1. Please be respectful and professional in all interactions. See [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) for details.

## Getting Started

Before contributing:

1. Read the [README.md](README.md) to understand the project
2. Check existing [issues](https://github.com/NVIDIA/aicr/issues) to avoid duplicates
3. Review the [security policy](SECURITY.md) for security-related contributions
4. Set up your development environment following [DEVELOPMENT.md](DEVELOPMENT.md)
5. If using coding assistants, review [AGENTS.md](AGENTS.md) for project rules and workflows

You don't need write access to `NVIDIA/aicr` or a GPU to contribute. Fork the
repository, push branches to your fork, and open pull requests from it
([DEVELOPMENT.md](DEVELOPMENT.md#quick-start) shows the setup). Building,
testing, linting, and generating deployment artifacts need no GPU or cloud
credentials, and [KWOK simulated clusters](kwok/README.md) test recipe
deployments without GPU hardware.

## How to Contribute

### Reporting Bugs

- Use the [bug report template](https://github.com/NVIDIA/aicr/issues/new?template=bug_report.yml)
- Describe the issue clearly with steps to reproduce
- Include system information (OS, Go version, Kubernetes version)
- Attach logs or screenshots if applicable
- Check if the issue already exists before creating a new one

### Suggesting Enhancements

- Use the [feature request template](https://github.com/NVIDIA/aicr/issues/new?template=feature_request.yml)
- Clearly describe the proposed feature and its use case
- Explain how it benefits the project and users
- Provide examples or mockups if applicable

### Improving Documentation

- Fix typos, clarify instructions, or add examples
- Update README.md for user-facing changes
- Update API documentation when endpoints change
- Ensure code comments are accurate and helpful

### Contributing Validation Capacity

- GPU providers and operators can contribute capacity for AICR's real-hardware validation runs
- See [Contributing Validation Capacity](docs/integrator/validation-capacity.md) for requirements, access, and onboarding

### Contributing an Integration

An integration brings an environment you know (a cloud service, an
accelerator, an OS, or a workload platform) into AICR's catalog. It moves
through these steps:

1. **Propose it.** Open a [feature request](https://github.com/NVIDIA/aicr/issues/new?template=feature_request.yml)
   that names the recipe criteria (service, accelerator, OS, intent, platform),
   the components the environment needs, and the hardware you can test on.
2. **Author it.** Add overlays, mixins, and component values as described in
   the [recipe development guide](docs/integrator/recipe-development.md). If
   snapshots should detect the new hardware automatically, that can also need a
   [collector](docs/contributor/collector.md), not only recipe data.
   Environment-specific checks go through the
   [validator extension](docs/integrator/validator-extension.md) path.
3. **Pass the static checks.** `aicr recipe validate` checks catalog files
   without a cluster, `make test` and `make qualify` run the repository gates,
   and `make kwok-e2e RECIPE=<name>` deploys the recipe on simulated nodes.
4. **Validate on real hardware.** Deploy the bundle and run
   [`aicr validate`](docs/user/validation.md) on a cluster with the target
   hardware.
5. **Publish signed evidence.** Sign the validation result and submit it as
   described in [Publishing Recipe Evidence](docs/contributor/evidence-publishing.md),
   including your signer's allowlist entry.
6. **Keep it current.** Re-run validation and publish fresh evidence when
   pinned components move, and answer issues about your environment. The
   [maturity policy](ROADMAP.md#maturity) defines when a coordinate counts as
   Supported or Preview.

[ADR-032](docs/design/032-portable-integrations.md) (Proposed) and epic
[#3920](https://github.com/NVIDIA/aicr/issues/3920) track common contracts for
catalogs, discovery, and validation, so platform teams and community
contributors can maintain integrations for the environments they know.

### Contributing Code

- Fix bugs, add features, or improve performance
- Follow the development workflow in [DEVELOPMENT.md](DEVELOPMENT.md)
- Ensure all tests pass and code meets quality standards
- Write tests for new functionality

#### Start with an issue

Every pull request, documentation included, links an issue assigned to its
author, one line per issue: `Fixes: #N` if it closes the issue, `Related: #N` if
it is partial work. Claim the issue with `/assign` first (see
[Claiming an Issue](#claiming-an-issue)). Bots are exempt; vulnerability fixes
follow [SECURITY.md](SECURITY.md) instead.

For a new feature, a change to existing behavior, or any change whose approach
is worth agreeing on first, describe the problem and the approach in the issue
and give maintainers a chance to respond before writing code. Settling the design
in an issue costs less than reworking a finished pull request.

#### Go dependencies

Dependencies resolve through the Go module proxy; this project does not vendor them (see ADR-023). After changing imports, run `make tidy` and commit `go.mod` and `go.sum`. CI fails if the manifests are not tidy (`go mod tidy -diff`). `THIRD_PARTY_NOTICES.md` is not committed — it is generated by `make release` and published as a release asset — but the merge gate does verify on dependency changes that the generator still runs, since a release depends on it.

Module integrity comes from `go.sum`, which Go verifies on every build; `sum.golang.org` is consulted when a module is first added. A build needs network access to a Go proxy only for modules not already in your local module cache; anything cached is served from there.

#### Adding Validation Constraints

AICR uses a validator framework to check cluster state against requirements. A declarative constraint needs no code: add it to a recipe overlay's `constraints:` list. To add a check that probes a live cluster:

1. Implement it in `validators/<phase>/`
2. Register it in that phase's `main.go`
3. Add a catalog entry in `recipes/validators/catalog.yaml`
4. Run `make test` and submit the PR

**See [docs/contributor/validator.md](docs/contributor/validator.md) for complete guide with examples, architecture overview, and troubleshooting.**

#### Adding a Component

AICR components are declarative — add an entry to `recipes/registry.yaml` with
Helm or Kustomize settings, create a `values.yaml`, and optionally add a health
check. No Go code needed.

**Validate your component:**
```bash
make build
make component-test COMPONENT=my-component
```

This auto-detects the right test tier, creates a Kind cluster, deploys the
component, and runs its health check. See
[tools/component-test/README.md](tools/component-test/README.md) for details.

## Design Principles

These principles guide all design decisions in AICR. When faced with trade-offs, these principles take precedence.

### Local Development Equals CI

The same tools, same versions, and same validation run locally and in CI.

**What:** The Go toolchain version is pinned in `.go-version`, the apidiff and go-licenses versions in `go.mod`, and every other tool version is centralized in `.settings.yaml`. `make tools-setup` (first-time install), `make tools-update` (upgrade to current pins), `make tools-check` (verify), and GitHub Actions all read their pins from these three files. `make qualify` runs the exact same checks as CI.

**Why:** "Works on my machine" is not acceptable. If a contributor can run `make qualify` locally and it passes, CI will pass. This eliminates surprise failures and reduces feedback loops. Note that this only holds when your local toolchain matches `.settings.yaml` — run `make tools-update` after a `git pull` that touches `.settings.yaml` or `.go-version`, or whenever `make tools-check` shows a `⚠` for a lint-sensitive tool. A behind-CI `golangci-lint` will silently miss lint findings that CI catches.

### Adoption Comes from Idiomatic Experience

The system integrates into how users already work. We provide validated configuration, not a new operational model.

**What:** AICR outputs standard formats (Helm values, Kubernetes manifests) that work with existing tools (kubectl, Argo CD, Flux). Users don't need to learn "the AICR way" of deploying.

**Why:** If adoption requires retraining users on a new workflow, our design has failed. Value comes from correctness, not from lock-in.

### Correctness Must Be Reproducible

Given the same inputs, the same system version must always produce the same result (e.g. recipe, bundle artifacts).

**What:** No hidden state, no implicit defaults, no non-deterministic behavior. A recipe/bundle/image digest generated using the same version of aicr today must be identical to one generated tomorrow.

**Why:** Reproducibility is a prerequisite for debugging, validation, and trust. If users can't reproduce a result, they can't trust it.

### Metadata Is Separate from Consumption

Validated configuration exists independent of how it is rendered, packaged, or deployed.

**What:** Recipes define *what* is correct. Bundlers and deployers determine *how* to deliver it (Helm, Argo CD, raw manifests). The recipe doesn't change based on the deployment mechanism.

**Why:** This prevents tight coupling of correctness to a specific tool, workflow, or delivery mechanism. Users can adopt new deployment tools without re-validating their configurations.

### Recipe Specialization Requires Explicit Intent

More specific recipes are never matched unless explicitly requested. Generic intent cannot silently resolve to specialized configurations.

**What:** If a user requests a "training" recipe, they get the training configuration. The system never silently upgrades to a more specific variant (e.g., "training-distributed-horovod") without explicit opt-in.

**Why:** This prevents accidental misconfiguration and preserves user control. Surprises in infrastructure configuration are dangerous.

### Trust Requires Verifiable Provenance

Trust is established through evidence, not assertions. Every released artifact carries verifiable proof of origin and build process.

**What:** Releases include SLSA Build Level 3 provenance for container images (via the reusable attestation workflow, since v0.17.0) and SLSA Build Provenance v1 for CLI binaries, plus SBOM attestations and Sigstore signatures. Users can verify exactly which commit, workflow, and build produced any artifact.

**Why:** This underpins supply-chain security, compliance, and confidence. "Trust us" is not a security model.

## Pull Request Process

### Before Submitting

1. **Ensure all checks pass:**
   ```bash
   make qualify
   ```

2. **Update documentation if needed:**
   - README.md for user-facing changes
   - DEVELOPMENT.md for developer workflow changes
   - Code comments and godoc for API changes

3. **Sign and sign off every commit:** all contributors use `git commit -s -S` — `-s` adds the DCO sign-off, `-S` cryptographically signs the commit. See [Developer Certificate of Origin](#developer-certificate-of-origin) for one-time setup and what it certifies.

### Creating the Pull Request

1. Push your branch and open a PR against `main`
2. Fill out the PR template completely:
   - **Summary**: Brief description of changes
   - **Motivation / Context**: Why the change is needed, with `Fixes:` / `Related:` naming the issue assigned to you (see [Start with an issue](#start-with-an-issue))
   - **Type of Change**: Bug fix, feature, breaking change, etc.
   - **Component(s) Affected**: The areas the change touches
   - **Implementation Notes**: Design choices reviewers should know about
   - **Testing**: What testing was performed
   - **Risk Assessment**: Low / Medium / High, with rollout notes
   - **Checklist**: Verify all items
3. Track priority in the linked issue’s GitHub **Priority** field. The PR Label Guard workflow strips legacy `P<number>` labels from pull requests. See [Issue Priority](#issue-priority).
4. A pull request with no assignee when it is opened, reopened, or marked ready for review is assigned to its author. An existing assignee is kept, and pull requests opened by bots are not assigned.

### Review Process

1. **Automated Checks** run via GitHub Actions — the same gate `make qualify` runs locally. See [Full Qualification](DEVELOPMENT.md#7-full-qualification) and the [Make Targets Reference](DEVELOPMENT.md#make-targets-reference) in the development guide.

   If you are not a member of the NVIDIA GitHub organization, GitHub holds
   these workflows on your pull request until someone with write access to the
   repository approves them, and each new push needs another approval.
   Maintainers get a reminder for pull requests that are waiting, so you don't
   need to ask. Draft pull requests are left out of the reminder until you mark
   them ready for review.

   When CodeRabbit reviews a pull request, its **CI safety** check looks for
   changes that would make CI do more than build and test AICR, such as network
   calls from tests or a dependency from an unfamiliar source. Maintainers see
   its result before they approve. It is not required to merge, but a
   maintainer reads the findings of a failed check before approving CI.

2. **Maintainer Review** covers:
   - Correctness and functionality
   - Code style and Go idioms
   - Test coverage and quality
   - Documentation completeness

3. **Address Feedback** by pushing new commits (signed and signed off, same as every commit):
   ```bash
   git commit -s -S -m "address review: improve error handling"
   git push origin your-branch
   ```

   Append commits rather than amending or rebasing while the PR is open for review.
   The exceptions are narrow: a catch-up rebase onto `main` that the merge gate
   requires when your branch falls behind, a missing signature or sign-off, a wrong
   base branch, or a committed secret. Say on the PR whenever you do any of them.
   A force-push outdates every inline comment and drops the anchors reviewers left,
   which makes "was this addressed?" a manual diff. There is no need to tidy the
   history first: pull requests merge by squash, so the branch's commits become one
   commit on `main` regardless. Keep the PR in draft while you are still reshaping
   it — draft PRs do not page reviewers, and that is the phase where rewriting
   history is free.

4. **Merge**: Once approved and CI passes, a maintainer will merge

### AI-Assisted Contributions Policy

We welcome the use of AI tools (e.g., GitHub Copilot, ChatGPT, Claude) to help you write code, brainstorm, or refactor. However, we maintain a strict human-in-the-loop policy for all submissions:

- **Full accountability**: By submitting a PR, you (the human author) accept full responsibility for the code — its correctness, security, maintainability, and license compliance. "The AI wrote it" is not an acceptable explanation for bugs or security flaws.
- **Understand what you submit**: Do not submit AI-generated code you do not fully understand. Reviewers expect you to explain and defend every line of code in your PR.

### Issue and PR Lifecycle

Automated bots manage the lifecycle of issues and pull requests:

| When | Action |
|------|--------|
| On open or reopen | `needs-triage` label added to issues |
| 14 days of PR inactivity | PR author receives a reminder comment (once per PR) |
| 30 days of PR inactivity | PR marked `lifecycle/stale` |
| 30 days after being marked stale | Stale PR auto-closed |
| 90 days of issue inactivity | Issue marked `lifecycle/stale` |
| 30 days after being marked stale | Stale issue auto-closed |
| 90 days of inactivity while closed | Issue/PR thread locked |

These are **inactivity windows, not days since opening**: any comment or update
restarts the applicable counter — including the day-14 reminder itself, which is
a comment and so pushes the stale mark out.

The day-14 reminder is the exception: it is posted **at most once per pull
request**. The workflow skips any PR that already carries a reminder, so
replying and later going quiet again does not produce a second nudge — the next
automated action on that PR is the day-30 stale mark.

Each bot runs on a daily schedule, so an action lands on its next scheduled run
rather than the moment a threshold is crossed — expect up to ~24 hours of lag.

Stale automation leaves issues open through their active fix targets. The target
clock starts when the issue is created. See [Issue Priority](#issue-priority).

**To stay out of the stale process entirely:** Add the `lifecycle/frozen` label.
Exempt items are never marked `lifecycle/stale` in the first place, not merely
spared from closing. `good first issue` also exempts issues, and `do-not-merge`
exempts pull requests.

#### Issue Priority

Maintainers and triagers with field edit access set the native GitHub **Priority**
field in the issue sidebar. Only members of the `NVIDIA` GitHub organization and
repository collaborators can see that field. Everyone else sees the tier as a
public label, and everyone can browse the
[repository’s shared issue views](https://github.com/NVIDIA/aicr/issues/views).

| GitHub Priority | Public label | Applies to | Target from issue creation |
|-----------------|--------------|------------|----------------------------|
| `Urgent` or `High` | `priority/P0` | Major functionality is broken, with significant impact and no workaround | Fix within 1 month |
| `Medium` | `priority/P1` | Functionality falls short of expected behavior, with limited impact and a workaround | Fix within 6 months |
| `Low` | `priority/P2` | Minor impact on users, tenants, or performance | No fix commitment |
| Blank | None | Awaiting a priority decision | Review within 7 days |

Issue Triage keeps the public label in sync with the field. Clearing the native
field removes the public label. To
resync an existing issue, maintainers can run Issue Triage with its issue number.

The feature and documentation request templates ask how important the change is
to the reporter. The feature request scale runs from `Nice to have` up to
`Critical`, and the documentation request scale from `Low` up to `Critical`.
Describe the impact and any available workaround in the issue body or a comment.
Triage reviews the discussion before changing an assigned priority.

#### Issue Queues

Use [Ready](https://github.com/NVIDIA/aicr/issues?q=is%3Aissue+is%3Aopen+label%3Aready+no%3Aassignee+-label%3Ablocked+-label%3Aneeds-info+-label%3Aneeds-triage)
to find unassigned issues approved for work.
[Triage](https://github.com/NVIDIA/aicr/issues?q=is%3Aissue+is%3Aopen+label%3Aneeds-triage)
tracks issues awaiting a triage decision.
[Blocked](https://github.com/NVIDIA/aicr/issues?q=is%3Aissue+is%3Aopen+label%3Ablocked)
and [Waiting](https://github.com/NVIDIA/aicr/issues?q=is%3Aissue+is%3Aopen+label%3Aneeds-info)
show issues awaiting a dependency or more information.
Use [Bugs](https://github.com/NVIDIA/aicr/issues?q=is%3Aissue+is%3Aopen+type%3ABug)
and [Epics](https://github.com/NVIDIA/aicr/issues?q=is%3Aissue+is%3Aopen+type%3AEpic)
to browse open work by issue type.

Triagers clear `needs-triage` after recording a disposition. Reopening an issue
returns it to triage for a fresh workflow-state decision and preserves its
Priority.

### Claiming an Issue

To pick up an unassigned issue, comment `/assign` and a bot assigns it to you
(or `/assign @user` to assign someone else). Issues use a single-owner model:
if one is already assigned, the bot refuses and asks the current assignee to
release it first with `/unassign`. Comment `/unassign` to release an issue
assigned to you — it only ever removes your own claim. GitHub only allows
assigning users with triage/write access or prior activity in the repository;
the bot comments if it cannot assign a requested user.

Limits apply to every author except bot accounts; a pull request an agent opens
for you counts as yours. These limits are project policy; no bot enforces them:

- **Claims:** at most 3 issues assigned to you, however assigned.
- **Pull requests:** at most 3 open, drafts included. A fourth may be closed;
  open it again when a slot frees up.
- **Expiry:** an issue may be unassigned after 7 days without activity from you
  (3 days for [`Urgent`, `High`, or `Medium`](#issue-priority)). Activity is a
  comment on the issue until you open the pull request, then a push to it. Time
  a ready, green, conflict-free pull request waits on a reviewer does not count. The pull
  request stays open and counts toward your cap, but does not merge until you
  reclaim the issue.

Maintainers can release or reassign any claim. Existing pull requests and claims
count toward the caps.

### After Merging

```bash
# Update your local repository
git checkout main
git pull upstream main   # or `git pull origin main` if you cloned NVIDIA/aicr directly

# Delete your feature branch
git branch -d your-branch
git push origin --delete your-branch
```

## Developer Certificate of Origin

Every commit — from every contributor — must be both **signed off** and **cryptographically signed**:

```bash
git commit -s -S -m "Your commit message"
```

- `-s` (lowercase) adds a `Signed-off-by` line, certifying the [Developer Certificate of Origin 1.1](#what-youre-certifying) below.
- `-S` (uppercase) attaches a GPG or SSH signature, proving the commit came from you.

The two are independent — use both, every time. A branch ruleset enforces **Require signed commits** on every branch, so a push containing an unsigned (`-S`-less) commit is rejected before review. The `Signed-off-by` line looks like:

```
Signed-off-by: Jane Developer <jane@example.com>
```

### One-Time Setup

```bash
# Identity used in the Signed-off-by line (must match your signing key)
git config user.name "Your Name"
git config user.email "your.email@example.com"

# Sign every commit by default, so you only need -s going forward
git config commit.gpgsign true
```

You also need a signing key registered with GitHub. Follow GitHub's guide to
[generate a GPG or SSH signing key and add it to your account](https://docs.github.com/en/authentication/managing-commit-signature-verification),
then point git at it (`git config user.signingkey <key>`).

### Forgot to Sign or Sign Off?

Fix the most recent commit and re-push:

```bash
git commit --amend -s -S --no-edit
git push --force-with-lease --force-if-includes origin your-branch
```

For an entire branch, re-sign every commit at once:

```bash
git rebase --exec 'git commit --amend -s -S --no-edit' origin/main
git push --force-with-lease --force-if-includes origin your-branch
```

`--force-if-includes` checks your local **branch reflog**, so in a fresh clone it can
reject the push even when nothing is wrong — the clone's only reflog entry is the
clone itself, which is not a valid rewrite base. It fails safe. Fetching does not
help, because what is missing is a local reflog entry rather than remote data; push
once with a pinned lease instead. Read the remote's current tip first and check it is
the commit you meant to replace, then pass that recorded value explicitly:

```bash
git ls-remote origin your-branch          # note the SHA, and confirm it is yours
git push --force-with-lease=your-branch:<that-sha> origin your-branch
```

Do not inline the lookup into the push (`--force-with-lease=your-branch:$(git ls-remote …)`).
That re-reads the remote at push time, so a commit someone else pushed in the meantime
becomes the expected value and is silently overwritten — the same failure the pinned
lease exists to prevent.

If the PR is already under review, say on the PR that you force-pushed and name the
old and new SHA, since re-signing rewrites every commit and outdates the inline
comments.

### What You're Certifying

By signing off, you certify the Developer Certificate of Origin 1.1:

```
Developer's Certificate of Origin 1.1

By making a contribution to this project, I certify that:

(a) The contribution was created in whole or in part by me and I
    have the right to submit it under the open source license
    indicated in the file; or

(b) The contribution is based upon previous work that, to the best
    of my knowledge, is covered under an appropriate open source
    license and I have the right under that license to submit that
    work with modifications, whether created in whole or in part
    by me, under the same open source license (unless I am
    permitted to submit under a different license), as indicated
    in the file; or

(c) The contribution was provided directly to me by some other
    person who certified (a), (b) or (c) and I have not modified
    it.

(d) I understand and agree that this project and the contribution
    are public and that a record of the contribution (including all
    personal information I submit with it, including my sign-off) is
    maintained indefinitely and may be redistributed consistent with
    this project or the open source license(s) involved.
```

## Tips for Contributors

### First-Time Contributors

**Recommended starting points:**

1. Start with the [Ready queue](#issue-queues)
2. Read existing code in the package you're modifying before writing
3. Run `make tools-check` to verify your environment. Run `make tools-update` if any tool is behind. For Go it installs the version in `.go-version` when Go 1.21 or newer is present, as [Common Issues](DEVELOPMENT.md#common-issues) describes
4. Study the [Design Principles](#design-principles) section

**Good first contributions:**

- Documentation improvements (typos, clarifications)
- Adding test cases to existing tests
- Improving error messages with better context

### Writing Good Commit Messages

```
Short summary (50 chars or less)

More detailed explanation if needed. Wrap at 72 characters.
Explain the problem being solved and why this approach was chosen.

- Bullet points are fine
- Use present tense ("Add feature" not "Added feature")
- Reference issues: "Fixes: #123" or "Related: #456", one line per issue

Signed-off-by: Your Name <your@email.com>
```

**Where this text ends up.** Pull requests merge by squash, and the repo composes the
merged commit from the **PR title** with an empty body, so a branch commit's body is
discarded at merge — only the title and trailers reach `main`. Write the body for
your reviewers, and put anything that needs to outlive the PR in the PR title and
description.

**PR titles are linted.** Because the title becomes the whole commit message on
`main` and cannot be corrected after merge, CI checks it against Conventional
Commits format:

```text
type: subject            # scope optional
type(scope): subject
type!: subject           # "!" marks a breaking change
type(scope)!: subject
```

Valid types: `build`, `chore`, `ci`, `docs`, `feat`, `fix`, `perf`, `refactor`,
`revert`, `style`, `test`. A malformed title fails the check; editing the title
re-runs it automatically, so no new commit is needed. Titles over 70 characters
produce a warning but do not block: dependency-bot titles embed pseudo-versions
that cannot be shortened. Titles of 70 characters or fewer pass without a
warning.

### Code Style

- Follow existing patterns in the codebase
- Use `pkg/errors` for error handling (not `fmt.Errorf`)
- Always check `ctx.Done()` in loops and long operations
- Write table-driven tests for multiple test cases
- Use functional options for configuration

### Getting Help

- **Questions**: See [SUPPORT.md](SUPPORT.md) for where to ask
- **Existing Issues**: Search for similar problems first
- **Recent PRs**: Look at merged PRs for examples

## Additional Resources

- [DEVELOPMENT.md](DEVELOPMENT.md) - Development setup, architecture, and tooling
- [README.md](README.md) - Project overview and quick start
- [docs/README.md](docs/README.md) - System overview and glossary
- [docs/contributor/index.md](docs/contributor/index.md) - Architecture documentation
