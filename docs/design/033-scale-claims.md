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
recipe can earn several independent claims; it never earns a blanket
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
  does not alter recipe-test evidence or qualify a provider control plane,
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
  the recipe.** Chosen. The recipe selects tests explicitly. Results build
  up independently without changing the recipe or weakening existing
  recipe-test evidence.

## The recipe contract

An overlay opts in with an ordinary validation phase. The named checks and
phase timeout use the existing inheritance rules. The effective phase is
covered by the recipe digest, appears in the bundle's `recipe.yaml`, and is
available through `aicr query --selector validation.scale`. It affects no
other deployment output.

```yaml
spec:
  validation:
    scale:
      timeout: 8h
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
the environment label chooses any of these conditions. AICR may ship
reusable measurements and example scenarios, but their thresholds are
not policy for the scale phase.

Resolve and validate the contract after inheritance and profile selection.
Fail with `ErrCodeInvalidRequest` on an opted-in contract with no checks,
an unknown check or one from another phase, or a scenario referencing a
missing or disabled recipe component. Profile-bearing recipes decode
strictly: release a reader for the new field before adding it to those
recipes ([ADR-022](022-artifact-maturity-and-deprecation.md) §3).

## The scale check

`aicr validate --phase scale --environment <name>` explicitly requests
scale checks; `all` never includes them. An attested invocation with
`scale` cannot include another validation phase. Scale skips the ordinary
readiness constraints, which can require hardware that a supplied
simulated environment does not have. It still checks each scenario's own
prerequisites. A scale result is not a readiness or conformance result.

A **run** is one invocation on one supplied cluster. It may execute
multiple scenarios and sign their results in one bundle. Each scenario is
one validator Job. Start with kube-burner running directly in the scale
validator image, pinned by version and architecture-specific checksum.
Scenario configs, measurement profiles and result interpretation are
runner-specific; the signed result model is not. This ADR does not add
another runner or an orchestrator.

The tester declares the environment of the run and provides the cluster.
The declaration describes the environment actually used, including the
relevant simulation limits or hardware, and is signed with the results.
It is not a way to skip a scenario's required measurements. AICR does not
need to recognize KWOK, Mokka, or any other simulator to run the test.
For example, API-only nodes do not provide evidence that a kubelet started
a pod, regardless of what the declaration says.

For each attempted scenario, record the **scenario result** independently:

- **Pass:** The scenario completed and every required condition passed
  using the required observations. The scenario's result, not the Job
  exit code alone, establishes the pass.
- **Fail:** The evidence shows a required condition was false.
- **Incomplete:** Completion, prerequisites or measurements could not be
  established, and no required condition was shown to be false. Record
  the reason, retaining diagnostics and any measurements already obtained.
  A scenario that never ran is not a pass.

A failure or incomplete result earns no positive claim and does not erase
an independently passing scenario. If a scenario needs to observe
workload stability, evidence must cover the workload's pod lifecycles in
its measurement window. A watch that resumes with full replay preserves
that coverage; a relist after lost history does not prove that no pod
restarted or was OOM-killed. Without coverage, do not report a stability
pass unless an independent source supplies the missing evidence.

Record the actual observed load and context of each result. A reported
load tuple comes from contemporaneous measurements during that scenario's
qualifying measurement window; never combine independent peaks, even
within one scenario. A target that was configured but not observed is
not a measured count. If a scenario needs snapshot capture at scale,
[#3253](https://github.com/NVIDIA/aicr/issues/3253) must be fixed before
shipping that scenario. A snapshot-agent placement selector, when
needed, applies to capture only, not to scenario workloads or load
accounting.

## Scale evidence and signing

`aicr validate --phase scale --environment <name> --emit-attestation`
writes an ADR-007-style bundle of predicate type
`https://aicr.run/scale-evidence/v1`. The bundle carries a signed statement,
the resolved `recipe.yaml`, one CTRF test per attempted scenario, and a
manifest binding the report and inputs to the signed statement. Bind the
following in the evidence:

- the resolved recipe digest (including the selected profile, if any),
  AICR version, and evidence timestamp;
- the tester's declared environment and relevant observed context, such as
  control-plane distribution and Kubernetes version, when known;
- for each scenario, its name and digest of its effective definition
  (including its pass conditions and referenced runner config), the
  runner identity, relevant resolved component versions and values, the
  observed load and measurements, and the result with diagnostics.

Include the effective condition definitions in the bundle so a consumer
can inspect what earned a pass, not just recognize a scenario name. If a
provider supplies referenced content such as chart values or a runner
config, bind the content actually used, not only its path. Keep CTRF
redaction bounded as in ADR-007; carry structured scenario identity and
results in the signed predicate, not unrestricted `Extra` fields.

A claim about default-sized recipe values assumes those values were
actually deployed. A differently configured deployment cannot earn a
claim for an unchanged configuration that the scenario depends on. The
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
`<dir>/<recipe>/<source>/`. Load the target through the selected recipe
provider (embedded by default, optionally `--data` or `--external-only`)
and require its resolved evidence slug to match `<recipe>` before reading
pointers. For an overlay, `--profile <name=value>` selects a profile using
existing loading semantics. A hydrated recipe already carries its profile.

Verify the bundles before applying the consumer's signer policy. A
broken pointer or a bundle that fails verification, has the wrong
predicate kind, or belongs to a different recipe fails the claim. An
unsigned run or a run excluded by signer policy cannot supply a claim
entry. Consumers use the existing verification pins or a signer
allowlist. Trust choices admit or exclude evidence; they never rename or
translate the signed environment. A signature identifies the signer and
binds what was attested; it does not establish that the check is suitable
for a particular consumer or independently verify the declared environment.

List each admitted, current, passing scenario result in the environment
where it was reported, with its observed load and a reference to its
signed evidence. Compare currency against the resolved recipe revision and
the effective inputs for that scenario, including pass conditions and
referenced values. Results for different recipe or scenario revisions can
be identified as historical; they do not earn a current entry. List
admitted failures and incomplete results separately, without suppressing
independent passes. Deduplicate identical evidence, not different
observations. Print the recipe and effective input identities and the
trust inputs used, and order the results deterministically.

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
- Opting in and editing the recipe contract changes the recipe digest. It
  does not change Helm values, sizing, existing validator phases, or the
  behavior of a recipe that does not opt in.

## Adoption plan

1. Add the recipe opt-in, schema and loader checks, query support, and
   explicit `scale` phase excluded from `all`. No scale execution yet.
2. Add the pinned scale Job image, the scenario result transport,
   `scale-evidence/v1` verification, and `aicr evidence claim`. Include the
   image in the full validator release lifecycle. Test that an incomplete
   or failed scenario does not suppress a passing sibling, that a claim
   never joins loads across scenarios or projects between environments,
   that different scenario revisions remain distinct, and that recipe-test
   ingest rejects scale evidence.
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

Use main-pinned workflow identities for NVIDIA's signed scale evidence. If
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
| Reproducible configuration and output | The contract is versioned, digest-covered recipe data. Claim output depends on the resolved inputs, signed results and trust inputs. |
| One source for requirements | The scenario defines the load, prerequisites and pass conditions; evidence records what happened. ADR-030 still owns sizing. |
| Override and deployer behavior | The contract changes no deployed values. Existing `--set*`, `--dynamic`, and deployer compatibility rules still apply. The test speaks only for the configuration it exercised. |
| Query, bundle and evidence | The contract appears in the resolved recipe, query output and bundle `recipe.yaml`; the result is in separate, signed scale evidence. |
| Actual load or conditions differ | The scenario judges its own prerequisites and conditions. A passing result reports only the measured load in the declared environment and never a band the cluster was expected to meet. |
