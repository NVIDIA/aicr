# ADR-033: Signed Scale Claims for Recipes

## Status

**Proposed** — 2026-11-25. Addresses the validation and evidence part of
[#2429](https://github.com/NVIDIA/aicr/issues/2429) under the scalability epic
[#2427](https://github.com/NVIDIA/aicr/issues/2427). The check is built under
[#2432](https://github.com/NVIDIA/aicr/issues/2432) and component requalification
under [#2430](https://github.com/NVIDIA/aicr/issues/2430).
[ADR-030](030-node-count-sizing.md) governs sizing;
[ADR-007](007-recipe-evidence.md) governs evidence and signing.

## Decision Summary

A recipe opts in by listing the scale scenarios it wants validated in
`validation.scale.checks`. A **scenario** defines what to exercise, under
what conditions, and what counts as a pass. `aicr validate --phase scale`
runs those scenarios against a cluster the tester provides. The tester
names the environment, such as KWOK, Mokka, or real hardware. AICR runs
the checks and records each scenario's result and the load it observed.

A **scale claim** is a collection of independently evaluated, attested
scenario results. Each passing result states that a specific revision of
a scenario passed for a specific resolved recipe at the observed load in
the declared environment. Think of these as earned tags backed by
verifiable evidence, not labels an author can assign to a recipe. A
recipe can earn several independent entries in a claim; it never earns a blanket
“scalable” verdict. The consumer decides which authors, checks, environments,
and signers are relevant and trustworthy.

## Problem

`--nodes` can inform sizing, but it does not establish that a recipe has
passed a test at a stated size. Production incidents expose different
limits: the number of GPU nodes, pod churn, caches of NodeFeature or
NicDevice objects, or snapshot size. Passing one test says nothing about
another. Different recipes and use cases need different scenarios and
acceptance conditions.

Real capacity at large sizes is scarce, but simulated results are useful
when they say what actually ran. A controller observed under API-object
load on KWOK and an agent observed on real kubelets with mocked GPUs are
two different results, even if both report the same node count. Neither
can stand in for the other or for a run on real GPU nodes.

## Goals and Non-Goals

- Recipe authors choose or define appropriate scenarios as data, following
  the existing validation pattern of named checks and explicit conditions.
  AICR provides execution and evidence, not a universal scale standard.
- Consumers can tell what was tested and what passed, at what observed
  load and in which declared environment. Given the same inputs, the claim
  is deterministic.
- Neither node counts nor results select an overlay, change deployed
  values, or set a sizing tier. Recipes without the opt-in are unchanged.
- AICR does not provision environments, require a simulator, classify nodes
  by simulator markers, or migrate existing test pipelines. The proposal
  does not change how recipe-test evidence is verified or qualify a provider control plane,
  hardware, or any behavior the scenarios did not check.

## Options

- **Counts or tags in the recipe.** Rejected. Those would be author
  declarations rather than evidence of a test. Updating a count would also
  change the recipe digest the evidence signs.
- **A recipe axis or one overlay per size band.** Rejected. It couples
  evidence to deployment selection and multiplies the recipe matrix.
- **One recipe-wide result against AICR-defined criteria and bands.**
  Rejected. It makes incomparable scenarios share a verdict and risks
  combining counts and densities that were never exercised together.
- **Scenario definitions in the validation catalog; signed results outside
  the recipe.** Chosen. The recipe selects tests explicitly. Publishing a
  result changes neither the resolved recipe digest nor the digest of a
  scenario's effective definition.

## The recipe contract

An overlay opts in with named checks using the existing inheritance rules.
V1 has no recipe-level scale timeout. Each scenario uses its catalog Job
deadline within the existing validator limits: the SDK operation cap stays
75 minutes and the sweep age floor stays two hours. Multi-hour runs are
out of scope. The effective phase is
covered by the recipe digest, appears in the bundle's `recipe.yaml`, and is
available through `aicr query --selector validation.scale`. It affects no
other deployment output.

```yaml
spec:
  validation:
    scale:
      checks: [scale-api-object-load, scale-controller-recovery]
```

Each named check resolves to a `scale` catalog entry. A recipe author can
select a shipped scenario or supply a new entry through `--data`. The
entry's scenario definition includes:

- the runner configuration and the workload to exercise, including any
  workload and component references it depends on;
- prerequisites, how to apply the load, and the measurements and units
  that describe it (for example, nodes and pods per node, or the number
  and size of cached objects);
- which observations are required to judge the result, the pass
  conditions, and the completion condition or deadline.

For example, `scale-api-object-load` could require a named controller to
remain running without OOM kills while the scenario applies API-object
load. `scale-controller-recovery` could require the restarted controller
to return to Ready within the scenario's own threshold. Another recipe
can select different checks or thresholds. Neither the cluster size nor
the environment label chooses any of these conditions. A new threshold for an existing measurement can be data alone; a new
kind of observation requires a check that knows how to make it. AICR may ship
reusable measurements and example scenarios, but their thresholds are
not policy for the scale phase.

Resolve and validate the contract after inheritance and profile selection.
Fail with `ErrCodeInvalidRequest` on an opted-in contract with no checks,
an unknown check or one from another phase, or a scenario referencing a
missing or disabled recipe component. Profile-bearing recipes decode
strictly: release a reader for the new field before adding it to those
recipes ([ADR-022](022-artifact-maturity-and-deprecation.md) §3).

## The scale check

`aicr validate --recipe <file> --phase scale --environment <name>` explicitly requests
scale checks; `all` never includes them. Reject any invocation that combines `scale` with another phase, whether
or not it emits evidence. Other phases retain their readiness pre-flight. Scale skips the ordinary
readiness constraints, which can require hardware that a supplied
simulated environment does not have. It still checks each scenario's own
prerequisites. A scale result is not a readiness or conformance result.

A **run** is one invocation on one supplied cluster. It may execute
multiple scenarios and sign their results in one bundle. Each scenario is
one validator Job. Start with kube-burner running directly in the scale
validator image, pinned by version and architecture-specific checksum.
Scenario configs, measurement profiles and result interpretation are
runner-specific; the signed result model is not. This ADR does not add
another runner or an orchestrator. Where not all nodes have real kubelets,
the tester supplies `--scale-runner-node-selector` as a hard constraint
on the validator Job only. It does not select targets for generated load.

A scenario declares any disruptive action it performs and its target, so
the tester can decide whether to run it on the supplied cluster. For example,
a recovery scenario can restart a controller and measure its return to Ready.
Kubernetes enforces the runner's permissions; AICR does not sandbox the
runner or restrict its writes to the declared targets.

Label scenario-created load and namespaces with run and check ownership.
If a Job is abandoned or cancelled, validator cleanup removes resources
owned by that attempt, never pre-existing tester resources. Cleanup diagnostics
identify the run, check and observation point. Report confirmed residue or a
confirmed clean inventory only after cleanup finishes and inventory can be read.
In partial CTRF captured before the pod-termination wait, report pending cleanup
if deletion is still in progress, or unreadable inventory if the read failed.

The tester declares the environment of the run and provides the cluster.
The declaration describes the environment actually used, including the
relevant simulation limits or hardware, and is signed with the results.
It is not a way to skip a scenario's required measurements. AICR does not
need to recognize KWOK, Mokka, or any other simulator to run the test.
For example, API-only nodes do not provide evidence that a kubelet started
a pod, regardless of what the declaration says.

Each scenario's check evaluates its conditions and uses the existing
[validator contract](../contributor/validator.md#container-contract).
Record the final per-test CTRF status: `passed`, `failed`, `skipped`, or
`other`. Neither the phase summary nor the CLI exit code is a scenario
verdict. Report what failed: a Job that expired before its pod could
schedule did not establish that the workload failed under load.

A check reports success only when its required observations establish its
conditions. For an API readiness check, a reported Ready transition can
suffice. A controller stability check must establish that the controller
actually ran and cover its pod lifecycles, including replacements, during
its measurement window. Neither a simulated Ready status nor a relist
after lost watch history proves that the controller survived without an OOM.

Record the actual observed load and context of each result. A reported
load tuple comes from contemporaneous measurements during that scenario's
qualifying measurement window; never combine independent peaks, even
within one scenario. A target that was configured but not observed is
not a measured count. A scenario without a snapshot prerequisite skips both
snapshot capture and snapshot ConfigMap transport. Before shipping one that
needs capture at scale, fix [#3253](https://github.com/NVIDIA/aicr/issues/3253).
On mixed clusters the tester supplies `--snapshot-node-selector` matching
only real-kubelet nodes. It places the capture agent, not the runner or load.

## Scale evidence and signing

`aicr validate --recipe <file> --phase scale --environment <name> --emit-attestation <dir>`
writes an unsigned ADR-007-style bundle locally. Add `--push <oci-ref>`
(without `--no-sign`) to sign at emission, or sign later with `aicr evidence publish`.
The bundle carries an in-toto Statement with `_type` set to
`https://in-toto.io/Statement/v1` and `predicateType` set to `https://aicr.run/scale-evidence/v1`,
the resolved `recipe.yaml`, one CTRF test per attempted scenario, and a
manifest binding the report and inputs to the signed statement. Bind the
following in the evidence:

- the resolved recipe digest (including the selected profile, if any),
  the recipe-scoped policy-descriptor identity for a profiled recipe
  ([ADR-015](015-recipe-configuration-profiles.md)), AICR version and timestamp;
- the tester's declared environment and relevant observed context, such as
  control-plane distribution and Kubernetes version, when known;
- for each scenario, its name and digest of its effective definition
  (including its pass conditions and referenced runner config), the
  runner identity and result-interpretation version, relevant resolved
  component versions and values, the observed load and measurements, and
  the final per-test status with bounded diagnostics.

Include the effective condition definitions in the bundle so a consumer
can inspect what earned a pass, not just recognize a scenario name. If a
provider supplies referenced content such as chart values or a runner
config, bind the content actually used, not only its path. Keep CTRF
redaction bounded as in ADR-007; carry structured scenario identity and
results in the signed predicate, not unrestricted `Extra` fields or stdout.
A positive entry requires the signed record to match the individual CTRF
result and contain the required load measurements for that scenario.
Missing load is not zero. The claim checks this evidence; it does not
re-evaluate thresholds.

For the components and settings each scenario exercises, record the requested
revisions and values separately from the running revisions and effective values.
Label each running revision and effective value as observed, signer-declared, or
unknown in both the signed predicate and the claim entry. A matching signer
declaration can earn credit without independent observation. If any relevant
revision or value is unknown or differs from the request, the result cannot
qualify the requested target.

Bind the deployment's sizing input to each result and print it per entry:
`none` for defaults, otherwise the explicit GPU node count and applicable
component tiers. Record whether the sizing was observed or declared by
the signer; do not infer defaults from the recipe digest or observed node
count. If sizing is unknown, say so rather than claiming default sizing. The
signature binds the signer's statement; it does not prove every live value
was independently inspected. This rule is the same in simulated and real
environments and does not change how ADR-030 selects sizing tiers.

Reuse `aicr evidence verify`, the existing signing modes and ADR-007's
bundle materialization, signature and manifest verification. A scale
bundle cannot enter recipe-test ingest or corroboration. The separate
predicate type is not an alias for recipe-test evidence.

## The claim

`aicr evidence claim <recipe> --recipe <file> --pointers <dir>` computes
text and JSON from ADR-007-style scale pointers under
`<dir>/<recipe>/<source>/`. As with `aicr evidence digest`, `--recipe` is
the required input file or URI. For an overlay, resolve its catalog data
through the selected provider and apply its default profile unless
`--profile <name=value>` is given. A hydrated recipe already carries its
profile and rejects that flag. The positional `<recipe>` is the pointer
slug, not an overlay lookup: require it to match the resolved slug before
reading pointers.

Verification and admission answer different questions. `aicr evidence verify`
checks bundle integrity and, for keyless signatures, verifies against the
Sigstore trust roots. It does not consult the signer allowlist. Its existing
identity pins and `--key` verification mode are unchanged.

After verification, `aicr evidence claim` matches the verified signer against
a dedicated scale allowlist (`recipes/scale-evidence/allowlist.yaml`) shipped
with the binary. It uses the same schema and signer classes as the
[recipe-test allowlist](../../recipes/evidence/allowlist.yaml), but neither
list inherits entries from the other. A signer must be listed separately
for each kind of evidence it contributes. A verified
but unlisted signer is **reported only**: show the source separately, without
adding a claim entry or failing other signers' results. `--allowlist <file>`
replaces the shipped list; it does not extend it. Neither `--pointers` nor
`--data` selects a signer policy.

Unsigned evidence never earns an entry. Before admission, `claim` selects the
verification mode from each bundle's signature material. It verifies a keyless
certificate against the Sigstore roots even when `--key` is supplied, and uses
that key only for key-signed bundles. With no key, it reports “not verified: no
key supplied” for a key-signed bundle and continues without crediting it.
Verify each pointer independently. If its bundle is unavailable, corrupt,
wrong-kind, for another recipe, or fails signature verification, identify
that pointer and reason without crediting it. Do not retry a bad signature
in another mode. Keep verified results from other pointers, mark the report
incomplete in text and JSON, and exit nonzero after emitting both results
and diagnostics. A pointer path is not a verified signer identity.
Admission never changes or independently verifies the declared environment.

List each admitted, current, passing scenario result in the environment
where it was reported, with its verified source, observed load and a reference
to its signed evidence. Compare currency against the resolved recipe revision and
the effective inputs for that scenario, including pass conditions,
referenced values, runner identity and result-interpretation version.
First verify the recipe digest, slug, profile presence, selection and advertiser
against the manifest-verified bundle recipe. An inconsistent binding rejects
the pointer and makes the report incomplete. For profiled scale evidence, compare the selection and well-formed
signed policy-descriptor identity with the current selection and recipe-scoped
policy when checking currency: lock rules can change without changing the
recipe digest. Descriptor drift alone makes the result historical; it does not
fail verification or the claim. Change the interpretation version when an evaluator change can alter a
verdict. A mismatch makes the result historical, not current.
Only `passed` earns a positive entry. List admitted `failed`, `skipped`
and `other` results separately without suppressing passes in the same
published bundle. Cancellation may leave a local partial report; it is
not signed and contributes no entry. Deduplicate identical evidence, not different
observations. Print the recipe and effective input identities and the
trust inputs used (including the effective allowlist's digest), and order
results deterministically.

For example, one recipe has these passing results from separate runs:

| Scenario | Declared environment | Observed load | Result |
|---|---|---|---|
| `scale-api-object-load` | KWOK (API-only) | 25,000 nodes, 20 pods/node | Passed |
| `scale-controller-recovery` | Mokka (mocked GPUs) | 10,000 nodes, 40 pods/node | Passed |

This says nothing about recovery at 25,000 nodes or either scenario on
real hardware. A larger run does not hide a smaller result, and a result
is not projected into a different environment, even one the consumer
might consider lower fidelity. There is no combined node count, implied
range, recipe-wide pass, or built-in expiry. Consumers decide what
coverage and freshness they require.

## Consequences

- Two scenarios for the same recipe can pass at different loads, and
  failure of one need not invalidate the other's evidence. To require a
  particular combination of behavior and load, author a scenario that
  actually tests it.
- A well-signed pass on a weak scenario remains a weak claim. Keeping the
  pass conditions inspectable lets consumers make that distinction.
- Claims depend on the input pointers. A publisher can omit failed runs;
  a claim is not a complete history of every attempt.
- Editing `checks` changes the recipe digest for each leaf whose
  resolved recipe bytes change. Prior recipe-test evidence and all prior scale
  entries for that leaf then become historical. Editing only a referenced
  catalog threshold leaves the recipe digest unchanged: the effective-input
  comparison retires only results for scenarios that use the changed threshold.
  Neither kind of edit changes Helm values or sizing.

## Adoption plan

1. Add the recipe opt-in, schema and loader checks, query support, and
   explicit `scale` phase excluded from `all`. No scale execution yet.
2. Add the pinned scale Job image, the scenario result transport,
   `scale-evidence/v1` verification, and `aicr evidence claim`. Include the
   image in the full validator release lifecycle. Round-trip a mixed pass/fail run through default redaction,
   signing and claim generation: only the passing scenario earns an entry.
   An all-skipped phase or a passing exit without measured load earns none;
   a scheduling deadline is not reported as a workload regression. Test
   that a claim never joins loads across scenarios or projects between
   environments, that a changed evaluator version retires an old pass,
   and that recipe-test ingest rejects scale evidence while a scale claim
   rejects recipe-test evidence. With two verified
   signers and only one on the shipped list, both signatures must verify
   but only the listed signer's passing result earns an entry. Replacing
   the list with one naming only the other signer must reverse admission
   without changing either verification result. At a fixed recipe digest, process
   old and current descriptor pointers together: only the current pass earns
   credit. Corrupt either manifest or sign a profile selection that contradicts
   the bundled recipe: neither earns credit, but a valid sibling still appears
   in the incomplete report and the command exits nonzero. Test isolated runner and snapshot
   selectors, snapshot-free execution, and cleanup of an abandoned check without
   deleting tester resources. Cancel during deletion: the unsigned partial CTRF
   must identify the run and check and report cleanup as pending, not final.
   Test that cleanup leaves a pre-existing object with a colliding name unchanged.
   At identical recipe digest and load, verify that running revision A cannot
   qualify requested B and that an 8 Gi or unknown NFD memory limit cannot
   qualify the 4 Gi default. A passing run with a matching declaration but no
   independent observation must earn an entry labelled signer-declared.
   Test one pointer directory with passing keyless and key-signed bundles from
   admitted signers. The correct key credits both; no key credits only the
   keyless pass and reports the missing key. A signature that fails under its
   matching key makes the report incomplete without erasing the keyless pass.
   Embed the scale allowlist separately. Test a listed, main-pinned scale
   workflow alongside a non-main `uat-kind.yaml` run listed only for recipe
   tests: both signatures verify, but only the scale workflow earns a scale
   entry. Conversely, listing a scale-only signer must not give it any
   weight in recipe-test corroboration.
   With two passing scenarios, change only one scenario's catalog threshold:
   the recipe digest must stay fixed and only the sibling pass must remain current.
   Then change the effective checks list: neither prior pass is current.
3. Opt in one reference recipe. Demonstrate different scenarios passing
   at different observed loads or in different declared environments, and
   reproduce the claim from the signed bundles. A second recipe should
   opt in with data alone. Document the CLI, recipe contract, and evidence
   behavior with each implementation change.

## Appendix A: NVIDIA's own runs

Project workflows are one producer of signed results, not part of the CLI
contract. NVIDIA can provision its own environments and run scenarios at
loads available to it. Existing scale tests and simulator pipelines are
not prerequisites and are not changed by this proposal.

When onboarding an NVIDIA scale workflow, add its GitHub Actions issuer and
exact workflow identity at `refs/heads/main` to the scale allowlist through
normal review. Do not add it to the recipe-test allowlist for this purpose.
For NVIDIA's own scale report, select only its reviewed, main-pinned scale
workflow identities with `--allowlist <file>`. If
using a released candidate binary, verify the exact bytes and authenticated
source provenance against reviewed `main` before executing it in a signing
job. Where a workflow uses reserved GPU capacity, use the reservation's
shared lease through teardown. These controls belong to the producer, not
to all consumers of the scale phase.

Record published pointers for passing and unsuccessful attempts in a
separate scale evidence tree. Generate the published claim from a pinned
evidence checkout and the designated release binary; record both
identities. Link the resulting report from release notes without adding
an undeclared asset to the exact release asset set. A scenario failure
appears in the report; this ADR does not make it a release gate.

## Appendix B: The #2429 requirements

| Requirement | How it is met |
|---|---|
| Explicit intent | The recipe opts in with `validation.scale`; the tester explicitly requests `--phase scale`. |
| No size-driven recipe selection | Observed node counts are result data. Only an explicit sizing input can choose an ADR-030 tier. |
| Reproducible configuration and output | The recipe digest covers the effective checks list; each scenario's effective-definition digest covers its catalog definition and referenced runner config. Claim output depends on the resolved inputs, signed results and trust inputs. |
| One source for requirements | The scenario defines the load, prerequisites and pass conditions; evidence records what happened. ADR-030 still owns sizing. |
| Override and deployer behavior | The contract changes no deployed values. Existing `--set*`, `--dynamic`, and deployer compatibility rules still apply. The test speaks only for the configuration it exercised. |
| Query, bundle and evidence | The contract appears in the resolved recipe, query output and bundle `recipe.yaml`; the result is in separate, signed scale evidence. |
| Actual load or conditions differ | The scenario judges its own prerequisites and conditions. A passing result reports only the measured load in the declared environment and never a band the cluster was expected to meet. |
