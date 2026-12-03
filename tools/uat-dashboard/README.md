# uat-dashboard

Renders the nightly UAT status page (#4159) from the reservation registry, the
`uat-run.yaml` run list, and the human lane annotations.

It holds no credentials and performs no network or git I/O — the calling
workflow runs `gh` and feeds it file paths, the same contract as
[`uat-broker`](../uat-broker) and `drift-report`. The report is a pure
function of its inputs, so it is unit-testable against fixtures.

## Build

```sh
go build -o ./bin/uat-dashboard ./tools/uat-dashboard
```

## Why the registry is the spine

Lanes are enumerated from `infra/uat/reservations.yaml`, not from the runs
observed. A lane that stopped dispatching produces no runs, so deriving rows
from the run list would make it vanish from the page — which is the exact
failure the dashboard exists to surface (#4137). An enrolled lane with no run
in the window reports `no-run` instead.

## Usage

```sh
./bin/uat-dashboard \
  --registry infra/uat/reservations.yaml \
  --notes infra/uat/lane-notes.yaml \
  --runs uat-runs.json \
  --details-dir details \
  --days 3 \
  --generated-at "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  --out-markdown out/uat-status.md \
  --out-json out/uat-status.json \
  --out-state out/uat-state.json \
  --slack-out out/slack-payload.json
# lanes=12 pass=4 fail=4 no_run=0 in_progress=0 opted_out=4 unparsed=0
```

### Inputs

| Flag | What it reads |
|---|---|
| `--registry` | The reservation registry — the authoritative lane set |
| `--notes` | `lane-notes.yaml`; a missing file is fine, an unknown lane is not |
| `--runs` | `gh run list --workflow uat-run.yaml --event workflow_dispatch --created ">=$(date -u -d '3 days ago' +%Y-%m-%dT%H:%M:%S)" --limit 500 --json databaseId,displayTitle,conclusion,status,createdAt,url,headBranch,event` |
| `--details-dir` | Per-run `<run-id>.json`, each `{"jobs": [...], "annotations": {"<job-id>": [...]}}`, for every run that did not succeed. Optional, but see the `cancelled` rule below: a missing file costs a failure its Detail specifics, and costs a cancelled run its classification |

Pass `--created` matching `--days`, and **pass `--generated-at`**. Window
trimming and the staleness rule are both measured from `--generated-at`;
without it there is no "now" to measure from, nothing is trimmed, and a
hand run over a wider run list lets an out-of-window success keep a silent
lane green. The workflow always passes it. The two flags are not redundant —
`--created` bounds what is fetched, `--days` with `--generated-at` bounds what
is counted.

`event` is required for the same reason `headBranch` is: a `pull_request` run
from a fork whose default branch is called `main` reports `headBranch: main`,
so the branch field alone does not establish provenance.

`headBranch` is required, not optional: the `@ main` token in a run title is
the `aicr_version` input, not the source ref, so it is the only field that
distinguishes a run dispatched from `main` from one dispatched off a feature
branch. Omit it and every run is treated as off-branch, which reports all
enrolled lanes as `no-run`.

## What counts as evidence

Only a **qualifying** run establishes a lane's health. Absent or pending
evidence never implies success, so each rule drops a run rather than letting
it stand in for one:

- **A nightly-batch cell.** `uat-run.yaml`'s run-name carries no lifecycle, so
  the daytime provision-and-hold and the evening teardown are titled
  identically to a nightly CUJ run — and a teardown succeeds for every
  non-kind reservation every working day without running prep or validate.
  The batch's dispatch key ends in a numeric cell index
  (`<run-id>-<attempt>-<reservation>-<cell>`) while the daytime scheduler's
  ends in `up` or `down`; that suffix is the only discriminator available.
- **Dispatched from `main`**, per `headBranch` above.
- **Started by `workflow_dispatch`**, per `event` above.
- **Produced a result.** `success`, `failure`, `timed_out` and
  `startup_failure` always do. `cancelled` depends on the run's jobs: a cancel
  before any job started is a supersede and says nothing, but a job that
  exceeds its `timeout-minutes` also concludes `cancelled` and the nightly
  batch scores that cell as failed. Any job with a `startedAt` makes the
  cancel a failure — the same line `uat-superseded-notice.yaml` draws. A lane
  whose runs all ended as supersedes is `no-run`, not `in-progress`.

  That line needs the jobs to have been **collected**. Collection is
  best-effort, so an absent detail file means "nobody looked", not "no job
  started": a canceled run with no collected detail is indeterminate and
  blocks the lane rather than letting an older success stand.
- **Recent enough to describe tonight.** A result older than the most recent
  nightly batch that was due (04:00 UTC) does not make a lane `pass`; the lane
  reads `no-run` with the stale result still linked. Otherwise a lane whose
  dispatch stopped would hold yesterday's success under today's date. The same
  cutoff governs active runs: one in flight for the current night reports
  `in-progress` and outranks a stale result, while one that started before the
  last batch and has not finished is stuck, not working.

Only `main` cells are reported. Release cells answer a different question and
belong to the on-demand `aicr-uat-report` skill.

Every exclusion count is rendered on the page under "Runs not counted", so a
filter is visible rather than silent.

### Outputs

The Markdown page, the JSON report, `--out-state` (the status-bearing
projection the workflow's change-detection guard compares), and optionally a
Slack webhook payload. Any of the four may be set to `""` to skip it. Counts
go to stdout for the workflow to gate on.

`--generated-at` is omitted by default so a render is reproducible, which is
what makes the output diffable in tests. That default is also why it must be
passed in anger: with no timestamp there is no "now", so neither the window
trim nor the staleness rule can apply.

## Tests

```sh
go test ./tools/uat-dashboard/...
```

Fixtures are built inline; nothing reaches the network.
