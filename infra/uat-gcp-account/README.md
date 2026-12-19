# UAT GCP Account Setup

IAM configuration for the GKE UAT pipeline (`.github/workflows/uat-gcp.yaml`), invoked through the shared dispatch surface (`uat-run.yaml`) for ad-hoc runs and via the nightly batch (`uat-nightly-batch.yaml`) on a cron.

## Relationship to gcp-shared

This config shares the `eidosx` GCP project with `infra/gcp-shared`, which
owns the foundational resources:

| Resource | Owner | This Config |
|----------|-------|-------------|
| Workload Identity Pool (`github-actions-pool`) | gcp-shared | references (not managed) |
| WIF Provider (`github-actions-provider`) | gcp-shared | references (not managed) |
| Service Account (`github-actions`) | gcp-shared | data source + additive IAM |
| GCP API enablement | gcp-shared | additive (idempotent) |

This config adds **only** the IAM roles the service account needs for GKE
cluster lifecycle management (create, connect, destroy):

- `roles/container.admin` -- GKE cluster CRUD
- `roles/compute.admin` -- VPC, subnets, firewall, instances
- `roles/cloudkms.admin` -- KMS for secrets encryption
- `roles/iam.serviceAccountAdmin` -- Create node pool service accounts
- `roles/resourcemanager.projectIamAdmin` -- Bind roles to node pool SAs

All bindings use `google_project_iam_member` (additive), so they cannot conflict
with `gcp-shared`'s bindings on the same service account.

## Evidence-dashboard read SA (GP5)

`evidence-dashboard.tf` adds a dedicated **read-only** service account,
`evidence-read`, for the GP5 Pages publish workflow
(`.github/workflows/evidence-dashboard-publish.yaml`). Its only grant is
`roles/storage.objectViewer` on the UAT evidence bucket
(`var.evidence_bucket`, default `aicr-testgrid-staging`) -- a bucket-scoped,
additive `google_storage_bucket_iam_member` binding; the bucket itself is
managed elsewhere and is **not** created or owned here. It is impersonated
through the existing `github-actions-pool` federation (repository-scoped) and
is separate from the shared `github-actions` SA that ingest uses by default.

The dashboard workflow defaults to this account. To change it, set the
`EVIDENCE_READ_SERVICE_ACCOUNT` repository variable to the Terraform output
of the same name. Match `EVIDENCE_BUCKET` to `var.evidence_bucket` in the
[deployment settings](../../docs/contributor/evidence-dashboard-publish.md#deployment-settings).
There is no dedicated data bucket or `objectCreator`-only writer. GP3
([#1403](https://github.com/NVIDIA/aicr/issues/1403)) was closed as not planned
in favor of the existing bucket and WIF identities, with the dedicated writer
deferred as a hardening item.

## State

Backend: `gs://eidos-tf-state/uat-gcp` (separate prefix from `demo`).

## Usage

```bash
cd infra/uat-gcp-account
terraform init
terraform plan
terraform apply
```
