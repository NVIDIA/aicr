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
uat-dashboard \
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
| `--runs` | `gh run list --workflow uat-run.yaml --json databaseId,displayTitle,conclusion,status,createdAt,url` |
| `--details-dir` | Per-failing-run `<run-id>.json`, each `{"jobs": [...], "annotations": {"<job-id>": [...]}}`. Optional, and a missing file costs only the Detail column its specifics |

Only `main` cells are reported. Release cells answer a different question and
belong to the on-demand `aicr-uat-report` skill.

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
