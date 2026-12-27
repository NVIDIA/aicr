# Third-Party Catalog Demo

A recipe catalog can be published by someone other than AICR: a partner signs it,
and a consumer verifies that signature before resolving recipes from it. The
signature says who published the catalog, not that its recipes were validated.
`aicr recipe --require-catalog-evidence` adds that check: it returns a recipe
from such a catalog only when an `EvidenceIndex` holds signed evidence for that
exact recipe, and the evidence verifies under the consumer's trust policy (see
[ADR-034](../docs/design/034-validation-results-and-evidence-trust.md)).

[third-party-catalog-demo.sh](third-party-catalog-demo.sh) walks through it on
one machine, with no cloud account and no cluster:

```shell
./demos/third-party-catalog-demo.sh                   # pauses before each step
DEMO_NO_PAUSE=1 ./demos/third-party-catalog-demo.sh   # unattended
```

## Prerequisites

* Linux. A catalog directory is pinned by a content digest, which AICR computes
  only on a case-sensitive filesystem, and macOS volumes are case-insensitive by
  default. The script refuses to run elsewhere.
* `docker`, the `aws` CLI, `mkcert`, `go`, `jq`, `yq`, `oras`, `openssl`,
  `curl`, and `base64`. The script names any that are missing.
* `mkcert -install` may prompt for sudo the first time. Its CA stays installed;
  `mkcert -uninstall` removes it.

## What it shows

| Step | Side | Command |
|------|------|---------|
| Publish and sign the catalog with a KMS key | Partner | `go run ./tools/catalog-release publish -sign -signing-key awskms://… -tlog=false …` |
| Verify it by digest | Consumer | `aicr recipe verify-catalog --ref <repo>@sha256:… --policy policy.yaml` |
| Pull it and pin its content digest | Consumer | `oras pull <repo>@sha256:… -o catalog`, add a `dir` rule pinning the content digest to `policy.yaml`, then `aicr recipe verify-catalog --dir catalog --policy policy.yaml` |
| Resolve the partner recipe | Consumer | `aicr recipe --data catalog --service partner-cloud --accelerator h100 --intent training` |
| Sign and push the evidence | Partner | `aicr evidence publish <bundle> --push <ref> --signing-key awskms://… --tlog-upload=false` |
| Index the evidence | Partner | `aicr evidence index add --index idx.yaml --bundle <ref> --catalog partner-x --policy <partner policy.yaml>` |
| Admit the recipe | Consumer | `aicr recipe … --require-catalog-evidence --evidence-index idx.yaml --policy policy.yaml` |
| Refuse incomplete evidence | Consumer | the same command, with an index naming a bundle that has a withheld check (exit 4) |

The partner builds the index in its CI under its own policy, which the demo
prints at that step. The consumer's gate verifies each entry again under the
consumer's policy. A consumer can also build its own index.

The gate reports the evidence it used:

```text
catalog evidence: h100-partner-cloud-training admitted by <repo>:good@sha256:… (signer sha256:…, partner)
```

The evidence is generated test data, not the result of a cluster run. Signatures
carry no transparency-log entry, which the demo's policy allows with
`transparencyLog: ignore`.

## Files and settings

The run's files stay in `${TMPDIR:-/tmp}/aicr-third-party-catalog-demo/flow`
(set `CEL_WORK` to move them), including `partner/policy.yaml`,
`consumer/policy.yaml` and `consumer/idx.yaml`. The containers and the localhost certificate are removed on
exit, so the registry references in those files stop resolving. The script header
lists the other settings.

The setup and every step are the functions in
[`lib.sh`](../tests/chainsaw/signing/catalog-evidence-kms-ministack/lib.sh) of the
[CI suite](../tests/chainsaw/signing/catalog-evidence-kms-ministack/README.md),
which also covers the other refusals.
