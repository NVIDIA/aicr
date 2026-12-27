# ADR-034: Validation Results and Evidence Trust

## Status

**Accepted** — 2026-12-27 (proposed 2026-12-21). This ADR is item 1 of
milestone 1 in [#3923](https://github.com/NVIDIA/aicr/issues/3923). That issue
covers the validation and evidence part of
[ADR-032](032-portable-integrations.md). Every step of the
[Adoption plan](#adoption-plan) has merged. Step 6
([#4714](https://github.com/NVIDIA/aicr/pull/4714)) departs from this text on
the evidence index in three ways, which its pull request describes.

It amends [ADR-007](007-recipe-evidence.md):
- It adds predicate fields.
- The verifier recounts the CTRF results the signature binds.
- `aicr evidence verify` takes a trust policy.
- It reserves a digest-keyed evidence index.

ADR-007's currentness rule is unchanged (see
[Currentness](#currentness-is-unchanged)). ADR-007 carries only an "Amended by"
banner for this ADR, as it does for
[ADR-015](015-recipe-configuration-profiles.md).

## Decision Summary

1. **One result vocabulary.**
   - Every declared check ends with exactly one result word.
   - One classifier in shared Go computes check results, phase states and the
     run verdict. It is versioned together with every rule it applies.
   - `aicr validate`, signed evidence, the verifier and the CNCF requirement
     mapping all read it, and none keeps its own rules.
2. **Default blocking stays as it is today.**
   - `aicr validate` and `aicr evidence verify` still block on any CTRF `failed`
     or `other` result.
   - Stricter outcomes are reported in a new `outcome` field.
   - They block only under `--strict-results`, until a major release makes that
     the default.
3. **Evidence says what ran.**
   - Predicate `schemaVersion` 1.2.0 adds descriptive fields to
     `recipe-evidence/v4`: run settings, expected and withheld checks, counts per
     result word, phase states, the signed verdict, the validation-input digest
     and the checklist version.
   - The predicate type does not change.
4. **The verifier recounts.**
   - It recomputes counts, phase states and the verdict from the CTRF reports
     the signature binds, and rejects 1.2.0 evidence that disagrees with them.
   - Older evidence verifies as before; a mismatch in it is reported, not
     rejected.
5. **Trust is a policy the verifier is given.**
   - `aicr evidence verify --policy` reads an `EvidenceTrustPolicy`.
   - The policy is never taken from the catalog being verified.
   - One first-party rule, in shared Go, replaces the five copies that exist
     today.

## Problem

Validation results can claim more than was proven, and evidence does not say
which signers to believe. #3923 lists the gaps. This ADR covers its gaps 2, 4
and 5.

**Results can overstate what was proven.** Each defect below is filed with
the current code it applies to:
- [#4621](https://github.com/NVIDIA/aicr/issues/4621): a live phase whose checks
  all skipped themselves reports `passed`.
- [#4622](https://github.com/NVIDIA/aicr/issues/4622): a panic in a goroutine a
  check starts exits 2. The validator exit-code contract documents that this
  reads as a skip.
- [#4623](https://github.com/NVIDIA/aicr/issues/4623): fail-fast and
  `--no-cluster` list checks the recipe never declared, and give no reason code.
- [#4624](https://github.com/NVIDIA/aicr/issues/4624): `robust-controller`'s
  Dynamo path passes without demonstrating reconciliation.

**The predicate does not say what was tested.**
- It records per-phase CTRF status counts and the digest of each CTRF report.
- The verifier checks those digests but never reads the reports. It flags a
  phase only when the signed `failed` or `other` count is nonzero, so a signed
  summary can disagree with the results it binds.
- The predicate does not record:
  - which checks the recipe expected, or which the operator withheld with
    `--skip-check`;
  - the validation input the Jobs read;
  - the checklist version a conformance run used.

**Trust is narrow.**
- With no flags, `aicr evidence verify` accepts any keyless identity. It warns
  on stderr when it does.
- The first-party identity is written separately in five places: the signer
  classifier, the ingest workflow, the publish workflow, the allowlist, and each
  UAT lane's verify step. The copies differ in the workflows and the branches
  they admit.
- Key-signed evidence cannot be contributed at all.

## Goals and Non-Goals

**Goals:**
- Every declared check has exactly one result.
- A pass means something was demonstrated, and the evidence says which kind of
  pass it was.
- Any verifier can recompute signed counts from the signed results, under the
  rules they were signed with.
- Trust in a signer is explicit, versioned and supplied by the verifier's user.
- Stock NVIDIA recipes produce the same results as the golden baseline (#3923
  milestone 1, item 2), except for the deltas listed there.

**Non-Goals:**
- **Accelerator definitions and the probe protocol.** These are owned by #3922,
  and #3923 part 2 adds the validation fields (milestone 2).
- **A new validator catalog `apiVersion`.** This covers how older binaries
  refuse it (#3923 part 3) and its API group (#3923 question 5). Both are
  decided by the change that adds the catalog's compatibility fields in
  milestone 2, together with #3922's schema.
- **Running checks safely when the project did not build their images.** This
  is #3923 part 6. It needs no evidence-format decision.
- **The requirement mapping as catalog data (part 10), and performance
  qualification records (part 13).**
- **Dashboard rendering, ingest and contributor enrollment.** These belong to
  #3924, which adopts the trust policy defined here.
- **Catalog publishing and catalog signatures.** The official catalog is #3925.
  Catalogs signed by others are #4607, whose rules share the policy file but
  stay separate (see [Trust policy](#trust-policy)).
- **Any change to what makes evidence current.**

## Decision

### Result vocabulary

The classifier assigns each declared check exactly one result word. It works
from the CTRF status, the result's `extra` keys, and the run settings.

| Result | Meaning | Recorded today as | Counts as a pass | Blocks under `--strict-results` |
|---|---|---|---|---|
| demonstrated | Exercised the behavior, which worked | `passed` | yes | no |
| observed | Passed by recording state without exercising the behavior: the `observationOnly` marker, or a check on the observation-only list | `passed` | no | no |
| failed | Exercised the behavior, which did not work | `failed` | no | yes |
| indeterminate | No verdict, for a recorded cause: timeout, crash, unreadable logs, or an image too old for its validation input | `other`, or `skipped` with the orchestrator's `crashed` code (see [Crash classification](#crash-classification)) | no | yes |
| skipped | Skipped itself, with a reason code | `skipped` | no | no |
| not applicable | Built for another accelerator | `skipped`, with a new reason code | no | no |
| unsupported | Applies, but the accelerator definition lacks what it needs | `skipped`, with a new reason code | no | through its phase |
| withheld | Excluded with `--skip-check` | `skipped` with `named-in-skip-checks` | no | through its phase |
| not run | Not started because the run stopped (fail-fast, cancellation, `--no-cluster`) | `skipped` | no | through its phase |
| missing | Declared, with no result | none | no | yes |
| unexpected | A result for a check the recipe did not declare | any | never counted | yes |

**The interrupted-phase entry.** The orchestrator records an interrupted phase
with a synthetic `validation-interrupted` entry, status `other`. That entry is
a phase-level result: it makes its phase `indeterminate` and is never
classified as `unexpected`.

**Phase state.** A phase takes the first state in this list that applies:
1. `failed`: any check failed.
2. `indeterminate`: any check is indeterminate or missing, or the phase was
   interrupted.
3. `incomplete`: any check is unsupported, withheld or not run.
4. `demonstrated`: at least one check is demonstrated.
5. `observed`: at least one check is observed.
6. `skipped`: anything else, including a phase that declares no checks.

**Run verdict.** The run verdict is the phase state that comes first in that
order among the phases the run requested. A requested phase that never started
contributes `not run` for each of its declared checks.

**Versioning.** The vocabulary version, `resultVocabulary: 1`, covers more
than the result words. It also covers everything else the classifier reads
apart from the reports:
- the observation-only list;
- the mapping from `skipReason` codes to result words.

Changing either one bumps the version. Verifiers carry every version that has
shipped, so they recompute old evidence under the rules it was signed with. A
decision on #4624 that adds `robust-controller` to the observation-only list is
therefore a vocabulary bump.

**Classifier inputs.**
- The classifier reads only CTRF fields that minimal redaction keeps: the test
  name, status, `observationOnly`, and a `skipReason` from redaction's closed
  set of codes.
- Every new reason code joins that set, with a redaction version bump, in the
  same change.
- The emitter classifies the reports as they are bundled, after redaction, so
  the verifier recomputes from the same bytes the signature binds.

**Reason codes.**
- Fail-fast, cancellation, `--no-cluster`, not applicable and unsupported each
  get their own `skipReason` code, so no result word is inferred from free text.
- The orchestrator records its own decisions about a result the same way. It
  writes `crashed` and `unattributed` (see
  [Crash classification](#crash-classification)) as `skipReason` codes on the
  CTRF result, before redaction. A recount therefore never depends on the
  termination file or the pod log.
- `--no-cluster` lists only the declared checks, as a normal run does (#4623).
- A declared check with no catalog entry is `missing`. Today such a check is
  dropped without a trace.

**The `outcome` field.**
- `aicr validate --output` writes the combined CTRF report. The outcome goes
  into that report's `results.environment.extra.outcome`, beside AICR's other
  additions such as the catalog identity.
- It carries each check's result word, each phase state, and the run verdict,
  and it is additive structured output.
- The per-phase reports in an evidence bundle carry it too, but the verifier
  does not rely on it: it recomputes everything from the reports.

### Exit codes

RELEASE.md treats a change in an exit code's meaning as breaking, and allows it
without a deprecation window only when it closes a fail-open gate.

**By default, nothing changes.**
- Default blocking is defined in CTRF terms, not result words.
  `aicr validate --fail-on-error` (the default) exits nonzero when any CTRF
  result is `failed` or `other`, as today.
- `--no-cluster` keeps its exit code.

**What the outcome field reports.** The outcome field reports each stricter
result now, without changing the exit code:
- an all-skipped live phase (#4621) reports `skipped`, not `demonstrated`;
- a crash read as a skip (#4622) reports `indeterminate`;
- `missing`, `incomplete` and `unexpected` are reported as such.

**What the opt-in flag adds.** A new flag, `--strict-results`, defaults to
false. It has a config key, `spec.validate.strictResults`, and an SDK option,
`aicr.WithStrictResults`. With it, `aicr validate` also exits nonzero when:
- a requested phase that declares at least one check is `skipped` or
  `incomplete`; or
- any check is indeterminate, missing or unexpected.

A phase that declares no checks never fails `--strict-results`, so a recipe
without, say, performance checks is unaffected.

**Notice.**
- When `--strict-results` would have failed a run that passed, `aicr validate`
  prints a warning on stderr. The warning names the outcome and the flag.
- That warning, the release notes and an entry in `docs/user/deprecations.md`
  are the notice RELEASE.md requires.
- The next major release makes strict results the default.

#### Crash classification

The rule for an exit 2 depends on the image:

- **Images that speak the result contract.** Their results carry the
  `resultSchema` stamp, as results from images built on `validators.Run` do.
  Their runner writes the termination file on every deliberate skip. So the
  orchestrator records an exit 2 without one as `skipReason: crashed`, which the
  vocabulary maps to `indeterminate`.
- **Results with no readable stamp.** The orchestrator reads the stamp from the
  pod log. A log the kubelet rotated past the stamp looks the same as an image
  that never wrote one. The rotation case is therefore covered by this rule,
  which also applies to third-party images:
  - An exit 2 with neither a termination message nor a readable stamp is
    recorded as `skipReason: unattributed`.
  - It stays `skipped` and does not block under `--strict-results`.
  - It is listed in the outcome and in the verification report, so a crash
    hidden this way is visible, not silent.
  - The integrator contract requires a termination message only on failure, so
    treating these results as crashes waits for that contract to be amended,
    with notice.
- **Later: a declaration in the catalog.** Once catalog entries declare the
  result contract they speak, which is part of milestone 2's catalog
  compatibility fields, the rule keys on that declaration instead of the log.
  An unattributed exit 2 from an entry that declares the contract is then
  `crashed`.

In every case, the CTRF status stays `skipped`, so the default exit code is
unchanged, as for every other stricter outcome.

**The CNCF submission.** `--cncf-submission` keeps its own verdict, which
already fails a run on an unestablished MUST. It reads the same classifier:
- an `observed` result alone never establishes a MUST;
- with a documented vendor attestation it does, as today.

### Predicate fields

`schemaVersion` 1.2.0 adds the fields below to `recipe-evidence/v4`.

**Required fields.** A 1.2.0 predicate must carry:
- `resultVocabulary`, `run.phases` and `run.verdict`;
- for every requested phase, `state`, `expected` and `results`.

The verifier rejects a 1.2.0 predicate that lacks any of them, because it
cannot recount without them.

**Optional fields.** The other fields are optional, and must match the reports
when present: `failFast`, `strictResults`, `withheld`, `validationInputDigest`
and `checklistVersion`.

Predicates at older schema versions carry none of these fields.

```yaml
resultVocabulary: 1
run:
  phases: [deployment, conformance]   # requested, in order
  failFast: false
  strictResults: false
  withheld: [gang-scheduling]          # --skip-check, by name
  validationInputDigest: sha256:...    # the input the Jobs read (#3921)
  verdict: incomplete                  # a withheld check makes its phase incomplete
checklistVersion: v1.36                # present when the run rendered a CNCF submission
phases:
  conformance:
    passed: 3                          # CTRF status counts, unchanged
    failed: 0
    skipped: 1
    other: 0
    ctrfDigest: sha256:...
    state: incomplete
    expected: [accelerator-metrics, cluster-autoscaling, gang-scheduling, robust-controller]
    results: {demonstrated: 2, observed: 1, withheld: 1}
```

**What the signature covers.** The predicate signs:
- the counts per result word;
- each phase state;
- the verdict.

Per-check words are not signed separately. The verifier recomputes them from
the bound CTRF reports.

**Fields added later.** Later changes add the following fields under further
minor bumps, with no change of predicate type:
- #3921's catalog identity, which supplements `validatorCatalogVersion`.
- The content digests of the files and catalog entries the recipe uses. These
  implement ADR-007's `chainManifest`.
- The digest of the bundle attestation.
- The detected accelerator, topology and allocation path.
- #3933's externally managed marker.

The image references, digests and platforms of the validators are already
recorded, since #3811.

**Readers of the verdict.** #3923 part 9 named the AICR Operator as a reader
of the signed verdict. The Operator has since been removed (#4467), so the
verifier and the opt-in gates are its only readers.

**Why no new predicate type.**
[ADR-015](015-recipe-configuration-profiles.md) requires a new predicate type
for a field that decides currentness, or a gate, and must not be ignored.

None of these fields decides currentness. `run.verdict` and `phases.*.state`
feed only `--strict-results` and the future external-catalog gate, and both are
opt-in. So these fields may be ignored, as #4020's `other` count was:

- **Older verifiers ignore the new fields.** A verifier that predates 1.2.0
  decodes the predicate non-strictly, so it skips them and applies the rules it
  applies today. It misses the stricter states, just as a verifier that predates
  1.1.0 misses the `other` count.
- **Default verification is unaffected.** No default gate depends on the new
  fields, so ignoring them accepts nothing that the same verifier accepts
  today.
- **The one gate that must see them fails closed.** The external-catalog gate
  must not miss these states. It requires a verifier that knows the evidence's
  `resultVocabulary`, and such a verifier rejects a version it does not know.

### Recount

After checking each CTRF report against its digest, the verifier parses the
report, within the existing per-file size limit.

**For predicates at `schemaVersion` 1.2.0 or later:**
- **Counts.** It recounts the CTRF status counts.
- **Results.** Under the recorded `resultVocabulary`, it recomputes each check's
  result word, each phase state and the run verdict.
- **Required fields.** It rejects a predicate that lacks a field 1.2.0
  requires.
- **Expected checks.** The verifier derives each requested phase's declared
  checks from the bound `recipe.yaml`, from its `validation` section, the same
  input `aicr validate` selects checks by. It rejects a predicate whose
  `expected` differs, so evidence cannot drop a declared check by leaving it
  out of both the predicate and the report.
- **Missing and unexpected results.** An `expected` name with no result is
  counted `missing`. A result for a name outside `expected` is counted
  `unexpected`, except the interrupted-phase entry.
- **Comparison.** Every recomputed value is compared with the predicate. Any
  disagreement rejects the evidence with `ErrCodeInvalidRequest`.
- **Unknown vocabulary.** A `resultVocabulary` version the verifier does not
  know also rejects it. Verifying fails closed, in the spirit of what ADR-022 §8
  requires of readers of external data.

**For older predicates:**
- It recounts only the CTRF status counts.
- It reports a mismatch as a warning in the verification report and does not
  reject the evidence, so bundles signed before this change verify exactly as
  before.
- The verification report shows the recomputed phase states beside the signed
  counts, so reviewers see an all-skipped phase in old evidence too.

**Exit codes of `aicr evidence verify`.** These follow the same rule as
`aicr validate`:
- By default it flags a phase when its CTRF `failed` or `other` count is
  nonzero, as today.
- Under `--strict-results` it also flags the stricter states.

### Trust policy

**The policy file.**
- `aicr evidence verify --policy` reads an `EvidenceTrustPolicy` at
  `aicr.run/v1beta1`. It is a new authoring kind, which starts at its target
  version under ADR-022 §7.
- The loader validates `kind` and `apiVersion` before reading anything else,
  and rejects any other value, as ADR-022 §8 requires.
- The policy is given by the person verifying. No catalog field can point to
  one, because a catalog cannot vouch for itself.

**What the policy holds.** The schema is defined by the implementing change;
this ADR fixes what it holds:

```yaml
kind: EvidenceTrustPolicy
apiVersion: aicr.run/v1beta1
metadata:
  name: example
spec:
  catalogs:
    - match: {name: nvidia, source: embedded}
      evidence:
        signers:
          - class: first-party
            firstParty: {workflows: [uat-aws, uat-gcp, uat-azure], branches: [main, "release/*"]}
          - class: partner
            keyless:
              issuer: https://token.actions.githubusercontent.com
              identity: '^https://github\.com/example/validation/\.github/workflows/uat\.yaml@refs/heads/main$'
          - class: partner
            key: {publicKey: keys/partner.pub}   # or kms: <provider URI>
        transparencyLog: required
        registries:
          evidence: [ghcr.io/example/]
          validatorImages: [ghcr.io/nvidia/aicr-validators/]
        legacyEvidence: accept                    # predicates before 1.2.0; or: reject
      catalogSigners: []                          # #3925 and #4607; never evidence signers
    - match: {name: partner-x, digest: sha256:...}  # pinned until #4607 verifies its signer
      evidence:
        signers:
          - class: partner
            key: {publicKey: keys/partner-x.pub}
```

**Matching a catalog.**
- Rules key on the catalog's name plus its source, its signer, or a pinned
  digest. A digest pin is how a policy admits a catalog whose signer #4607
  cannot verify yet.
- Until milestone 2, evidence records no catalog identity. Evidence without one
  matches only a rule for the embedded catalog.
- When #3913 settles whether names are unique, a rule can key on the name
  alone.

**Signers.**
- A signer rule is one of:
  - a keyless issuer and identity pattern;
  - a public key;
  - a KMS key.
- Each rule assigns a class: `first-party`, `partner` or `community`.
- A key rule is how key-signed evidence becomes contributable. Today the
  discovery path rejects issuer `key`.

**Evidence that cannot be recounted.** `legacyEvidence` chooses what happens to
evidence whose predicate predates 1.2.0: `accept` verifies it as before, and
`reject` refuses it.

**Without `--policy`.**
- `--policy` is mutually exclusive with `--expected-issuer` and
  `--expected-identity-regexp`, because the policy carries the signers.
- Without a policy, those flags keep their documented meaning. They act as an
  implicit policy with one `community` rule that matches every catalog.
- With neither the flags nor a policy, the verifier still accepts any keyless
  identity, as documented. Key-signed bundles still fail there, as today. The
  stderr warning it already prints is also recorded in the verification report.

**The first-party rule.**
- It lives in one shared Go package, as a function of the workflows and branches
  it admits.
- It replaces the copies in the signer classifier, the ingest and publish
  workflows, the allowlist and the UAT lanes' verify steps.
- The UAT lanes adopt it with this change. #3924 moves the classifier, ingest,
  publish and the allowlist onto the policy.
- Publication keeps admitting only main and release branches.

**Catalog signers.** Rules for who may sign a catalog sit in the same file under
`catalogSigners`, separate from evidence signers. A catalog and the evidence
about it are often signed by different identities. #3925 verifies only the
official catalog's signer. #4607 reads these rules for catalogs signed by
anyone else.

### Evidence index

The opt-in gate for external catalogs (#3923 part 12, milestone 4) needs to
find evidence for a recipe that does not come from the embedded catalog. This
ADR reserves the shape of that index:
- **Keys.** It is keyed by the v4 recipe digest and the catalog identity.
- **Entries.** Each entry points to a bundle pinned by digest.
- **Verification.** CI verifies every entry under the project's trust policy
  before the entry is committed.
- **`--require-evidence`** keeps its documented meaning and its embedded
  pointer index. So do REST `requireEvidence` and `RequirePublishedEvidence`.

The gate itself is decided with milestone 4.

### Currentness is unchanged

Evidence stays current while the recipe digest matches. This is
`recipe-evidence/v4`'s digest, which already excludes `metadata.catalog`. The
catalog identity and the content digests are recorded for identity and
forensics, as ADR-007 intended for `chainManifest`. They do not decide
currentness.

Keying currentness to the exact catalog composition would make every piece of
evidence stale on any catalog edit (#3923 question 1). When file contents need
to enter the recipe digest, [ADR-031](031-artifact-inventory-and-bindings.md)'s
artifact inventory is the path, not this ADR.

## Alternatives considered

| Alternative | Why not |
|---|---|
| A new predicate type for all of these changes | Every release that predates it rejects the evidence as an unknown type, and every producer must re-sign. No field here decides currentness or a default gate |
| Change the default exit codes now | RELEASE.md treats an exit code's meaning as breaking. Only closing a fail-open gate is exempt, and most of these outcomes have no other path that already rejects them |
| Sign each check's result word | It duplicates what the bound CTRF reports already fix. Recomputing under a versioned vocabulary gives the same assurance with less to keep consistent |
| Recount only in project CI | Any verifier, including a consumer's, must be able to check that a signed summary matches its signed results |
| Read the trust policy from the catalog | A catalog cannot vouch for itself |
| Keep a first-party identity per workflow | The copies have already drifted. One function of workflows and branches covers the differences that are deliberate |
| Make `observed` a pass | It hides that nothing was exercised. The CNCF mapping already refuses an observation alone for a MUST, and the classifier keeps that rule in one place |

## Consequences

**Positive:**
- `aicr validate`, evidence, the verifier, the CNCF mapping and the dashboard
  agree on what each result means, because they share one classifier.
- A signed summary can no longer disagree with the results it binds without
  the verifier rejecting it.
- Reviewers can see an all-skipped or withheld phase in evidence, including in
  evidence signed before this change.
- Partner and key-signed evidence gets an explicit path to trust.

**Negative:**
- **A second exit-code mode.** Until the next major release, operators must
  pass `--strict-results` to fail on the stricter outcomes. The two modes are
  documented side by side.
- **More versioned contract.** The observation-only list and the reason-code
  mapping become versioned. Changing either bumps `resultVocabulary`, and
  verifiers keep every version.
- **A cost on every new input.** The classifier and the redaction allowlist
  must change together. A field the classifier reads but redaction drops would
  make minimal bundles fail recount.
- **A new artifact kind.** The trust policy has its own schema, read gate and
  documentation, and each signer is enrolled by editing it.

## Adoption plan

1. **This ADR.** It adds a contingent `EvidenceTrustPolicy` row to ADR-022 §2.
   ADR-007's "Amended by" banner is added on acceptance.
2. **The golden baseline of today's NVIDIA outputs.** This is #3923 milestone 1,
   item 2, and it lands before any behavior change.
3. **The classifier.** This change adds the `outcome` field, `--strict-results`
   with its config key and SDK option, the stderr notice, and the new reason
   codes. That fixes #4621, #4622 and #4623. #4624 is decided separately.
4. **Predicate 1.2.0 and the recounting verifier.**
5. **The trust policy and the shared first-party rule.** The UAT lanes adopt it
   in the same change. #3924 follows for the classifier, ingest, publish and the
   allowlist.
6. **The evidence index and the external-catalog gate.** This is #3923
   milestone 4.

Each change updates its docs in the same PR. Each stricter default goes in
`docs/user/deprecations.md` with its major release.

## References

- [#3923](https://github.com/NVIDIA/aicr/issues/3923): make validation checks
  and signed evidence portable.
- [#3155](https://github.com/NVIDIA/aicr/issues/3155): run validation reliably
  and produce trustworthy evidence.
- [ADR-007](007-recipe-evidence.md): verifiable recipe test evidence.
- [ADR-015](015-recipe-configuration-profiles.md): the precedent for when a new
  predicate type is required.
- [ADR-022](022-artifact-maturity-and-deprecation.md): artifact maturity and
  read gates.
- [ADR-031](031-artifact-inventory-and-bindings.md): artifact inventory.
- [ADR-032](032-portable-integrations.md): portable integrations.
- `docs/integrator/validator-extension.md`: the validator exit-code contract.
