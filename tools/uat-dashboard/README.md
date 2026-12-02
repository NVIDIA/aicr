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
  --out-markdown out/uat-status.md \
  --out-json out/uat-status.json \
  --slack-out out/slack-payload.json
# lanes=12 pass=4 fail=4 no_run=0 in_progress=0 opted_out=4 unparsed=0
```

### Inputs

| Flag | What it reads |
|---|---|
| `--registry` | The reservation registry — the authoritative lane set |
| `--notes` | `lane-notes.yaml`; a missing file is fine, an unknown lane is not |
| `--runs` | `gh run list --workflow uat-run.yaml --created ">=$(date -u -d '3 days ago' +%Y-%m-%dT%H:%M:%S)" --limit 500 --json databaseId,displayTitle,conclusion,status,createdAt,url,headBranch` |
| `--details-dir` | Per-failing-run `<run-id>.json`, each `{"jobs": [...], "annotations": {"<job-id>": [...]}}`. Optional, and a missing file costs only the Detail column its specifics |

Pass `--created` matching `--days`. The tool trims anything older than the
window anyway (reported as `stale` under "Runs not counted"), but fetching a
narrower list is cheaper and keeps the two numbers honest.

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
- **Reached a conclusion.** A canceled run counts for nothing: the batch and
  the reservation lease both cancel superseded runs routinely. A lane whose
  runs all ended that way is `no-run`, not `in-progress`.

Only `main` cells are reported. Release cells answer a different question and
belong to the on-demand `aicr-uat-report` skill.

Both exclusion counts are rendered on the page under "Runs not counted", so a
filter is visible rather than silent.

### Outputs

The Markdown page, the JSON report, and optionally a Slack webhook payload.
Counts go to stdout for the workflow to gate on.

`--generated-at` is omitted by default so a render is reproducible, which is
what makes the output diffable in tests.

## Tests

```sh
go test ./tools/uat-dashboard/...
```

Fixtures are built inline; nothing reaches the network.
