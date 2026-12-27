# Third-Party Catalog with Gated Evidence (KMS MiniStack E2E)

End-to-end suite for a recipe catalog published by someone other than AICR
(ADR-034, issue #3923). A partner publishes and signs a catalog and its
evidence, and indexes the evidence under its own trust policy; a consumer
verifies the catalog, and `aicr recipe --require-catalog-evidence` verifies the
evidence again under the consumer's trust policy, admitting the partner's recipe
only with evidence that verifies.

Signing uses an ECDSA P-256 key in [MiniStack](https://ministack.org)'s KMS,
with no transparency-log entry, so the suite needs no cloud account and no
public Sigstore service. Every artifact is pushed to and pulled by digest from
a local registry served over TLS with the mkcert certificate MiniStack uses; no
plain-HTTP or insecure-TLS flag appears anywhere. See
[bundle-attestation-kms-ministack](../bundle-attestation-kms-ministack/README.md)
for MiniStack, mkcert and the three trust planes.

## The flow

| Step | Side | What it does and checks |
|------|------|-------------------------|
| `partner-publishes-catalog` | partner | `go run ./tools/catalog-release publish -sign -signing-key awskms://… -tlog=false` packages `testdata/partner-catalog` (`metadata.name: partner-x`) and signs its manifest digest; the partner's own `policy.yaml` is written, with an `oci` rule for its repository and an `evidence` block |
| `consumer-verifies-catalog` | consumer | `aicr recipe verify-catalog --ref <repo>@sha256:… --policy policy.yaml` admits it under the `oci` rule's `key` signer with `transparencyLog: ignore`, and records the content digest. The same rule with `transparencyLog: required` refuses it |
| `consumer-pulls-and-pins-catalog` | consumer | `oras pull` of the verified digest into `catalog/`; the policy gains a `dir` rule pinning that content digest, and `verify-catalog --dir` prints the same digest |
| `consumer-resolves-recipe` | consumer | `aicr recipe --data catalog --service partner-cloud --accelerator h100 --intent training` resolves the partner leaf, layered over the embedded catalog; it declares the `deployment` and `conformance` phases |
| `partner-signs-evidence` | partner | `testdata/gen.go` writes four bundles for that recipe; `aicr evidence publish --signing-key awskms://… --tlog-upload=false` signs and pushes each |
| `index-add` | partner | `aicr evidence index add --catalog partner-x` verifies `good` under the `evidence` signer of the partner's policy and records it; it refuses `withheld`, `observed` and `missing-phase` |
| `gate-admits` | consumer | the gate verifies the entry again under the consumer's policy, admits the recipe by the `good` bundle and reports its key fingerprint and class |

`catalog-release fetch` is not used: its one rule is the built-in keyless rule
for AICR's own catalog, so it refuses any other publisher.

## Evidence bundles

`testdata/gen.go` builds each bundle with `attestation.Emit`, as
`aicr validate --emit-attestation` would, from CTRF reports that hold one
result per check the recipe declares. Emit classifies the run and stamps the
outcome into every report, so the bundles survive the verifier's recount.

| Bundle | Reports | Recomputed verdict |
|--------|---------|--------------------|
| `good` | every declared check passed | `demonstrated` |
| `withheld` | the first conformance check skipped by name | `incomplete` |
| `observed` | every check passed as an observation only | `observed` |
| `missing-phase` | only the deployment phase ran | `demonstrated`, without conformance |

## Refusals

Each refusal exits 4 (`UNAUTHORIZED`), writes no recipe, and says why:

| Step | Input | Message checked |
|------|-------|-----------------|
| `refuse-no-evidence-block` | the `dir` rule has no `evidence` block | `has no evidence block` |
| `refuse-withheld` | an index holding only `withheld` | `verdict incomplete, want demonstrated` |
| `refuse-observed` | an index holding only `observed` | `verdict observed, want demonstrated` |
| `refuse-missing-phase` | an index holding only `missing-phase` | `declared phase conformance is missing from the evidence` |
| `refuse-wrong-recipe` | the `good` entry with its `recipeDigest` changed to another recipe's | `has no entry for recipe` for the partner recipe; `does not match the resolved recipe's digest` for the other |
| `refuse-edited-catalog` | a file added to `catalog/` after the pin | `no catalog rule admits catalog directory` |

`evidence index add` refuses the withheld, observed and missing-phase bundles,
so their indexes are written by replacing the bundle of the `good` entry. The
withheld bundle is refused on its verdict: a withheld check always leaves its
phase, and so the run, `incomplete`.

## Running locally

Run it on Linux. A `dir` rule pins a content digest, which AICR computes only
on a case-sensitive filesystem, and macOS volumes are case-insensitive by
default.

```bash
./tests/chainsaw/signing/catalog-evidence-kms-ministack/run.sh
```

It needs `docker`, the `aws` CLI, `mkcert`, `chainsaw`, `go`, `jq`, `yq`,
`oras`, `openssl` and `curl`. `mkcert -install` may prompt for sudo the first
time, and its CA stays installed (`mkcert -uninstall` removes it). The runner
removes its containers and certificate on exit, and its working directory on
success. Set `AICR_BIN` to test a prebuilt binary, `CEL_WORK` to choose the
working directory, and `MINISTACK_PORT` to move the emulator off 4566.

## Reusing the setup

`lib.sh` holds the setup and every step of the flow as functions, and is
sourced by `run.sh`, by each step of `chainsaw-test.yaml` and by the workflow.
Source it from a script that runs under `set -euo pipefail`:

```bash
. tests/chainsaw/signing/catalog-evidence-kms-ministack/lib.sh
trap cel_teardown EXIT
cel_aws_env; cel_setup_tls; cel_start_ministack; cel_provision_kms_key
cel_start_registry; cel_build_aicr
cel_flow_reset
cel_publish_catalog; cel_verify_catalog_ref; cel_pull_catalog; cel_resolve_recipe
cel_gen_bundles; cel_publish_evidence good
cel_index_add "${CEL_FLOW}/consumer/idx.yaml" good
cel_expect_admission "${CEL_FLOW}/consumer/idx.yaml" "${CEL_FLOW}/consumer/policy.yaml" good
```

The header of `lib.sh` lists every function and the environment it reads and
sets.

## CI

`.github/workflows/kms-ministack-e2e.yaml` runs this suite beside
`bundle-attestation-kms-ministack` in one chainsaw run, selected by
`requires=ministack`. The workflow provisions MiniStack, the KMS key and the
PEM public key itself, starts the registry with `cel_start_registry`, and
exports `CEL_REGISTRY` and `SSL_CERT_FILE` (the mkcert root CA, which Go reads
beside the system certificates). The suite is labelled `ci: "true"` and
`external-service: "true"`, so `make e2e` and the generic CLI lanes skip it.

## Environment variables

| Variable | Set by | Purpose |
|----------|--------|---------|
| `AICR_BIN` | CI / `cel_build_aicr` | The `aicr` binary under test |
| `KMS_URI` | CI / `cel_provision_kms_key` | `awskms://<host:port>/<arn>` signing key |
| `KMS_PEM_FILE` | CI / `cel_provision_kms_key` | The key's PEM public key, copied beside each policy |
| `CEL_REGISTRY` | CI / `cel_start_registry` | `127.0.0.1:<port>` of the TLS registry |
| `SSL_CERT_FILE` | CI / `cel_setup_tls` | The mkcert root CA |
| `CEL_CERT_DIR` | `MINISTACK_CERT_DIR` in CI | mkcert `cert.pem`/`key.pem`, mounted into both containers |
| `CEL_WORK` | default `${TMPDIR:-/tmp}/aicr-catalog-evidence-kms` | Working directory; the flow keeps its state in `CEL_WORK/flow` |
| `AWS_*` | CI / `cel_aws_env` | Dummy credentials and region for MiniStack |
