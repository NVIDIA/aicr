# Evidence Dashboard Publish (GP5)

The dashboard-publish pipeline is the repo's **first GitHub Pages** surface.
On every merge to `main`, on demand, and after every successful
[evidence-ingest (GP2)](evidence-ingest.md) run (its `trigger-publishes` job
dispatches this workflow), it regenerates the interim-evidence dashboard from
the source-keyed evidence tree in GCS and deploys the static site to GitHub
Pages. It is the consumer end of the chain whose producer is evidence-ingest:
ingest writes the tree, publish renders and serves it. (For the full `GPn`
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
  generate  corroborate -in evidence -out _site   (×2, byte-identical)
        │
        ▼
  determinism gate  diff -r _site _site_check  (fails closed)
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
| `EVIDENCE_DASHBOARD_DOMAIN` | `validation.aicr.run` | Hostname written to the Pages artifact's `CNAME` file. GitHub ignores that file for a custom Actions workflow, so set the same domain in the repository's Pages settings. Recipe-health Evidence deep links and the weekly `testgrid-link-check` use `pkg/testgrid.Origin`, which stays `https://validation.aicr.run` until code changes it. |
| `EVIDENCE_PROJECT_URL` | `https://github.com/NVIDIA/aicr` | GitHub link in the header. |
| `EVIDENCE_DOCS_URL` | `https://docs.aicr.run/` | Docs link in the header. |
| `EVIDENCE_INSTALL_COMMAND` | `curl -sfL https://get.aicr.run \| bash` | One line of text for visitors to copy. Review it as a shell command before publishing. |
| `EVIDENCE_COMMIT_BASE_URL` | `https://github.com/NVIDIA/aicr/commit/` | The renderer appends the commit SHA. Set this separately from the project URL. |

For example, to use `lab-results` with `lab.example.org`, grant
`lab-reader@lab-project.iam.gserviceaccount.com` only
`roles/storage.objectViewer` on that bucket. Grant a separate writer access
to sync runs, and make sure no other principal can write the `results/`
prefix. The generator re-derives each source class from the signer recorded
at ingest but does not re-verify attestations, so anything written there
can appear on the dashboard. Restrict WIF impersonation to the canonical
repository and trusted refs.

The dashboard shows only the configured bucket, and each deploy replaces
the whole site. To switch buckets without losing history:

1. Wait for in-flight ingest runs to finish, and re-run any that failed,
   so no run is left partly written.
2. Note the time, then copy the old bucket's runs into the new bucket's
   empty `results/` prefix, for example
   `gcloud storage rsync -r gs://OLD/results gs://NEW/results`.
3. Note the time, set the bucket, provider and both account variables
   together, and wait for ingest runs already in progress to finish.
4. Recopy in full, as described below, each old-bucket run that has any
   object created after the time noted in step 2, unless its new-bucket
   `meta.json` was created after the time noted in step 3. Ingest can
   rewrite such a run while step 2 copies it, and the new bucket's copy
   then looks newer than its source.
5. Dispatch this workflow.

Ingest replaces each run directory, the one that holds `meta.json`, as a
unit, so a re-ingested run can have
fewer phase reports than before. A copy into a `results/` prefix that
already holds runs, such as when switching back or in step 4, must keep
that. When switching back, drain and re-run failed ingests first, as in
step 1. For
a run that exists in both buckets, compare the creation times of the two
`meta.json` objects (`gcloud storage ls -l`). If the
source's is newer, or in step 4, copy the run on its own with
`gcloud storage rsync -r --delete-unmatched-destination-objects gs://FROM/results/RUN gs://TO/results/RUN`,
where `RUN` is that directory's path under `results/`; otherwise leave it
alone. Copy runs that exist only in the source, and leave runs that exist
only in the destination alone. Configure DNS and the Pages custom domain before setting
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
  bucket, create or delete managed folders, or change IAM on the bucket,
  an object or a managed folder, and fails if it can or if GCS rejects the
  request. GCS answers only for the permissions named, so a
  permission outside that list is not checked. The check sees bucket-level grants, not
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
shared account and cannot write the bucket before it syncs; the determinism gate is wired; and every job carries the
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
