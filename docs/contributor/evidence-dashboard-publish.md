# Evidence Dashboard Publish (GP5)

The site-publish pipeline (workflow `Site: Publish`, file
`evidence-dashboard-publish.yaml`) is the repo's **first GitHub Pages** surface.
On every merge to `main`, on demand, and after every successful
[evidence-ingest (GP2)](evidence-ingest.md) run (its `trigger-publishes` job
dispatches this workflow by file name), it regenerates the interim-evidence
dashboard from the source-keyed evidence tree in GCS and deploys it, with the
project landing page, to GitHub Pages. It is the consumer end of the chain
whose producer is evidence-ingest: ingest writes the tree, publish renders and
serves it. (For the full `GPn`
stage map of the evidence-corroboration pipeline, see
[evidence-ingest.md](evidence-ingest.md).)

The `pages` concurrency group (`cancel-in-progress: false`) serializes to one
running build plus one queued build, the newest dispatch superseding the
queued one — so the burst of ingests from a multi-cell nightly UAT batch
coalesces into a single rebuild instead of a backlog.

Fern publishes the product docs to docs.nvidia.com via `publish-fern-docs.yml`;
that is a separate surface. This workflow is the only one that deploys to
GitHub Pages.

## Pipeline

```
GCS source-keyed tree (read-only)
        │
        ▼
  rsync  gs://<bucket>/results → evidence/results
        │
        ▼
  generate  corroborate -in evidence -out _site/validation   (×2, byte-identical)
        │
        ▼
  determinism gate  diff -r _site/validation _site_check  (fails closed)
        │
        ▼
  copy  site/ → _site   (landing page at the root; refuses site/validation and symlinks)
        │
        ▼
  upload-pages-artifact (_site)
        │
        ▼
  deploy-pages → github-pages environment
```

The byte-deterministic generator (no clock, no random — see
[`tools/corroborate`](https://github.com/NVIDIA/aicr/blob/main/tools/corroborate/README.md)) makes the publish a
straight deploy: there is no drift-PR for the site. The in-job determinism
gate runs the generator twice and diffs the output, so a non-reproducible
build fails loudly instead of shipping.

The site is served at `www.aicr.run`
([#4574](https://github.com/NVIDIA/aicr/issues/4574)). Its root is the landing
page from `site/`, and the dashboard is under `/validation/`. A redirect rule on
the `aicr.run` zone sends every `validation.aicr.run` path to the same path
under `www.aicr.run/validation/`, so existing dashboard links keep working. Do
not link to `validation.aicr.run/validation/`: that link would lead to
`/validation/validation/`, which does not exist.

The landing page is plain HTML and CSS with no build step. It loads nothing
from another host and runs no script: each page carries a Content Security
Policy that says so, which the browser enforces. `404.html` refers to the
site's files from `/`, because GitHub serves it at any depth. Add a file to
`site/` and the next publish serves it at the root. The copy step refuses
`site/validation`, which would overwrite the dashboard, and any symlink,
because packing the artifact follows symlinks and could publish a file from
the runner.

**Service display names:** `pkg/recipe.CriteriaServiceType.DisplayName` is the
canonical source beside the service ID constants. The generator adds
`groups[].displayName` to `data/index.json`; this is presentation metadata within
`aicr-corroboration/v1`, not a new schema or identity. The renderer falls back to
`groups[].service` when the field is absent or empty, and HTML-escapes labels.
Custom IDs are returned unchanged. Keep new built-in constants, the canonical
name map, and `GetCriteriaServiceTypes` in sync; the declaration-based test
checks all three. Do not add another name map in JavaScript or documentation.
The renderer regressions run during `make test` through
`tools/corroborate-renderer_test.sh`. They require Node.js but no additional
packages. Without Node.js, the wrapper skips locally and fails in CI.
They can also run with
`node --test pkg/corroborate/testdata/renderer-services.test.cjs`; renderer layout is
checked manually in a browser.

## Deployment settings

Set repository variables under **Settings → Secrets and variables → Actions → Variables**.
Unset or empty values keep the defaults below. Ingest and the dashboard use
the same bucket and Workload Identity Federation (WIF) provider. These
settings do not change TestGrid's own bucket or the OCI registry. A variable edit changes
the live site without a pull request, so give these variables the same
review as a merge to `main`.

| Repository variable | Default | Purpose |
| --- | --- | --- |
| `EVIDENCE_BUCKET` | `aicr-testgrid-staging` | Bare GCS bucket name. Both workflows use the `results/` prefix. |
| `EVIDENCE_WIF_PROVIDER` | `projects/116689922666/locations/global/workloadIdentityPools/github-actions-pool/providers/github-actions-provider` | Full provider resource name for both service accounts. |
| `EVIDENCE_WRITE_SERVICE_ACCOUNT` | `github-actions@eidosx.iam.gserviceaccount.com` | Ingest writer. The per-run sync needs permission to delete stale objects. |
| `EVIDENCE_READ_SERVICE_ACCOUNT` | `evidence-read@eidosx.iam.gserviceaccount.com` | Dashboard reader. Both workflows fail when it equals the writer, and the dashboard also refuses the shared `github-actions@eidosx` account. IAM must keep the reader read-only. |
| `EVIDENCE_DASHBOARD_DOMAIN` | `www.aicr.run` | Hostname written to the Pages artifact's `CNAME` file. GitHub ignores that file for a custom Actions workflow, so the build job stops unless the repository's Pages settings name the same domain. Recipe-health Evidence deep links and the weekly `testgrid-link-check` use `pkg/testgrid.Origin`; keep its host on this domain, because the link check refuses redirects to another host. |
| `EVIDENCE_PROJECT_URL` | `https://github.com/NVIDIA/aicr` | GitHub link in the dashboard header. |
| `EVIDENCE_DOCS_URL` | `https://docs.aicr.run/` | Docs link in the dashboard header. |
| `EVIDENCE_INSTALL_COMMAND` | `curl -sfL https://get.aicr.run \| bash` | One line of text for dashboard visitors to copy. Review it as a shell command before publishing. |
| `EVIDENCE_COMMIT_BASE_URL` | `https://github.com/NVIDIA/aicr/commit/` | The renderer appends the commit SHA. Set this separately from the project URL. |

These variables change only the dashboard. The landing page's links and
install commands are fixed in `site/`.

For example, to use `lab-results` with `lab.example.org`, enable uniform
bucket-level access on the bucket and grant
`lab-reader@lab-project.iam.gserviceaccount.com` only
`roles/storage.objectViewer` on it. Grant a separate writer access
to sync runs, and make sure no other principal can write the `results/`
prefix. The generator re-derives each source class from the signer recorded
at ingest but does not re-verify attestations, so anything written there
can appear on the dashboard. Restrict WIF impersonation to the canonical
repository and trusted refs.

The dashboard shows only the configured bucket, and each deploy replaces
the whole site. To switch buckets without losing history, pause every
writer and deploy for the whole switch:

1. Disable the `UAT Run`, `Evidence: Ingest` and
   `Site: Publish` workflows (`gh workflow disable`), and
   wait until none of their runs is queued or in progress. UAT ingests
   evidence in the `ingest-evidence` job of a `UAT Run` run, and UAT
   batches cannot dispatch `UAT Run` while it is disabled. This also prevents
   the 02:00 UTC daytime teardown (`uat-daytime.yaml`) and the 04:00 UTC
   nightly batch (`uat-nightly-batch.yaml`) from dispatching their runs. A
   switch spanning 02:00 UTC leaves any held daytime cluster and its
   reservation up. Hold merges that touch
   `recipes/evidence/` until step 4, because a push while ingest is
   disabled starts no run.
2. Require an empty `results/` prefix in the new bucket unless it was this
   deployment's evidence bucket before. Copy every run from the current
   bucket into the new one, each run on its own, replacing that run whole
   at the destination. Repeat any copy
   the loop reports as failed. If listing fails, stop and repeat step 2
   before continuing to step 3. Leave runs that exist only in the
   destination alone:

   ```bash
   run_list_dir="$(mktemp -d)"
   gcloud storage ls 'gs://FROM/results/**/meta.json' > "$run_list_dir/runs" || {
     echo 'listing failed: repeat step 2' >&2
     exit 1
   }
   while read -r m; do
     run="${m%/meta.json}"
     gcloud storage rsync -r --delete-unmatched-destination-objects \
       "$run" "gs://TO/${run#gs://FROM/}" || echo "copy failed: $run"
   done < "$run_list_dir/runs"
   ```

3. Set the bucket, provider and both account variables together.
4. Enable the three workflows. If the switch spanned 02:00 UTC, dispatch
   `UAT Daytime Human-Access` with `action=down`. Then re-run ingests whose
   `Publish to GCS` job failed and has not since succeeded, whether an
   `Evidence: Ingest` run or a UAT `ingest-evidence` job. A re-run uses the
   workflow at the original run's commit, so older workflows may still
   write the old bucket. After each successful re-run, confirm the run's
   `meta.json` is in the new bucket; if not, copy that run there using the
   step-2 `rsync` command. Confirm each re-run and any required copy succeeds
   before treating the switch as done.
5. Dispatch `Site: Publish`.

Switching back follows the same steps. Ingest replaces each run directory,
the one that holds `meta.json`, as a unit, so a re-ingested run can have
fewer phase reports than before. The per-run copy replaces each run as a unit too; a single
`rsync` of `results/` would leave the old reports in a destination that
already holds the run. Nothing writes while the workflows are disabled, and
each switch copies every run forward, so the current bucket holds the
latest version of every run it shares with the destination.

Configure DNS and the Pages custom domain before setting
`EVIDENCE_DASHBOARD_DOMAIN` to `lab.example.org`. The workflow does not
provision resources, move historical evidence or change Pages settings.

Both generator runs use the same [link flags](https://github.com/NVIDIA/aicr/blob/main/tools/corroborate/README.md#usage).
The generator writes them to `data/index.json` under `meta.links`. They
affect presentation only. Older indexes without `commitBase` use the GitHub
link followed by `/commit/`.

## Identity and fork safety

Two jobs, neither holding the other's scope:

- **`build`** authenticates to GCS with a **read-only** (`objectViewer`)
  identity through WIF, syncs the tree, runs the generator, and uploads the Pages
  artifact. It holds `id-token: write` (for GCS WIF) but **not** `pages: write`.
  Before authentication, both workflows fail when the reader and writer
  are the same account. After authentication, the build asks GCS whether
  the reader can create, update or delete objects, update or delete the
  bucket, create or delete managed folders, or change IAM on the bucket
  or a managed folder, and fails if it can. It also fails if GCS rejects
  the request, and then prints the start of the response. GCS answers
  only for the permissions named, so a permission outside that list is
  not checked. Changing object ACLs is not checked: GCS rejects that test
  for a bucket with uniform bucket-level access, which disables object
  ACLs, so enable it on the evidence bucket. The check sees bucket-level grants, not
  conditions scoped to an object prefix or IAM policies set on a managed
  folder.
  `infra/uat-gcp-account/evidence-dashboard.tf` grants the default reader
  access to the evidence bucket.
- **`deploy`** holds `pages: write` + `id-token: write` and deploys the
  artifact to the `github-pages` environment. It holds **no** GCS credentials,
  and runs only on `refs/heads/main`. With the default provider, a branch
  dispatch fails at GCP authentication and a tag dispatch builds; only
  `main` deploys.

Every job is gated `if: github.repository == 'nvidia/aicr'`, so a fork never
obtains GCS credentials or Pages write.

## Tests

`tools/corroborate/publish_workflow_test.go` pins the contract that
actionlint cannot express: the deploy job declares `pages: write` +
`id-token: write` and targets the `github-pages` environment; the canonical
publish chain (`configure-pages` → `upload-pages-artifact` → `deploy-pages`)
is present; the build job checks its identity is not the writer or the
shared account and cannot write the bucket before it syncs; the determinism gate is wired; the
build steps, run each in its own shell with a stand-in generator and the
repo's `site/`, publish the landing page at the root and the dashboard under
`/validation/`, none of them can be skipped or allowed to fail, and a failed
determinism gate, a `site/validation` or a symlink in `site/` stops before the
root copy; every landing page carries its Content Security Policy and
`404.html` refers to files from `/`; and every job carries the
canonical-repo guard. Workflow syntax is covered by the repo actionlint gate
in `merge-gate.yaml`.

## Forward limitations

- The default read SA's impersonation is repository-scoped. The shared
  `github-actions-pool` provider, owned by `infra/gcp-shared`, accepts only
  this repository on `main` or a tag, so a branch dispatch fails at
  authentication. It is least-privilege on the resource side
  (`objectViewer` on one bucket). Tightening the subject condition further
  was part of GP3 (#1403), which was closed as not planned.
- The build passes `-allowlist recipes/evidence/allowlist.yaml` to the
  generator, re-deriving each source's class from its verified signer against
  the in-tree GP1 allowlist — defense in depth on top of the class GP2 baked
  into `meta.json` at ingest time. `pkg/corroborate`'s loader delegates to
  the shared `pkg/evidence/allowlist` parser, so it reads the canonical
  `identityPattern`/`source` schema directly (#1505).
