# ADR-033: Signed Scale Claims for Recipes

## Status

**Proposed** — 2026-11-25. Addresses the validation and evidence part of
[#2429](https://github.com/NVIDIA/aicr/issues/2429) under the scalability epic
[#2427](https://github.com/NVIDIA/aicr/issues/2427). The check is built under
[#2432](https://github.com/NVIDIA/aicr/issues/2432) and component requalification
under [#2430](https://github.com/NVIDIA/aicr/issues/2430).
The proposed [ADR-030](030-node-count-sizing.md) covers sizing;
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
V1 has no recipe-level scale timeout. The SDK and controller share one
75-minute operation budget across all scenarios in an invocation. The CLI
sets no such overall deadline. Before creating any Job, validate every
selected entry, including entries from `--data`, against the embedded
catalog's timeout rules: the per-check wait and cleanup envelope must fit
strictly below the operation budget and the two-hour sweep age floor.
Multi-hour scenarios are out of scope. The effective phase is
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
- a declaration of disruptive actions: an empty list if none, otherwise
  the operation and target for each (for example, restart the NFD controller);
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
the environment label chooses any of these conditions. A new threshold
for an existing measurement can be data alone; a new
kind of observation requires a check that knows how to make it. AICR may ship
reusable measurements and example scenarios, but their thresholds are
not policy for the scale phase.

Resolve and validate the contract after inheritance and profile selection.
Only `checks` is accepted in `validation.scale`; reject other fields,
including `constraints`, `infrastructure`, `timeout` and `nodeSelection`.
An empty effective list is not an opt-in: a leaf may clear inherited checks
with `checks: []`. Fail with `ErrCodeInvalidRequest` on an unknown check,
a check from another phase, or a scenario referencing a
missing or disabled recipe component. Reject a missing disruption declaration
or an action without an operation or target. Profile-bearing recipes decode
strictly: release a reader for the new field before adding it to those
recipes ([ADR-022](022-artifact-maturity-and-deprecation.md) §3).

## The scale check

`aicr validate --recipe <file> --phase scale --environment <description>`
explicitly requests scale checks; `all` never includes them. Reject mixed
phases, with or without attestation. Reject generic `--node-selector` and
`--toleration` for scale rather than silently forwarding them to load or
capture. Other phases retain their readiness pre-flight. Scale skips the ordinary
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

Before choosing to run a scenario, the tester can inspect its declaration
in the selected catalog entry. Before creating the first Job, `validate`
prints each selected scenario's resolved operations and targets. Validator
Jobs run with `cluster-admin`, including when the tester supplies the
ServiceAccount. Run only trusted scenarios on the chosen cluster: the
declaration describes intended writes but does not restrict them.

Label scenario-created load and namespaces with run and check ownership.
If a Job is abandoned or cancelled, validator cleanup removes resources
owned by that attempt, never pre-existing tester resources. Cleanup diagnostics
identify the run, check and observation point. Report confirmed residue or a
confirmed clean inventory only after cleanup finishes and inventory can be read.
In partial CTRF captured before the pod-termination wait, report pending cleanup
if deletion is still in progress, or unreadable inventory if the read failed.
For a killed CLI, `aicr sweep` must recognize each supported scale namespace
prefix and cluster-scoped load kind, require the ownership labels, and retain
its existing age and liveness safeguards. Do not ship a scenario whose load
cannot be recovered this way.

The tester supplies the cluster. `--environment` is one required, nonblank
single-line description including the relevant hardware or simulation limits
(e.g. `KWOK: API objects only`). Sign its trimmed value verbatim; group only
identical signed strings, without aliases or inference about actual hardware.
It is not a way to skip a scenario's required measurements. AICR does not
need to recognize KWOK, Mokka, or any other simulator to run the test.
For example, API-only nodes do not provide evidence that a kubelet started
a pod, regardless of what the declaration says.

Each scenario's check evaluates its conditions and uses the existing
[validator contract](../contributor/validator.md#container-contract).
Record the final per-test CTRF status: `passed`, `failed`, `skipped`, or
`other`. Neither the phase summary nor the CLI exit code is a scenario
verdict. Report what failed: a Job that expired before its pod could
schedule did not establish that the workload failed under load. Keep the
validator's deadline status. If pod observations establish that the runner
never started, say so; if that history is unavailable, say execution is
unknown. Neither case is evidence of a workload regression.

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

`aicr validate --recipe <file> --phase scale --environment <description> --emit-attestation <dir>`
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
  (including declared operations and targets, pass conditions and referenced
  runner config), the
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
`none` for defaults, otherwise the explicit GPU node count sizing resolved:
the bundle's node count when memory sizing is on (`--nodes` with
`--size-memory`, or their config-file, REST or SDK equivalents), or
`deployer.sizing.nodeCount` on an `argocd-helm` bundle. A node count with
memory sizing off sizes nothing, so it is `none`. The count is the input,
not the result. A count above a component's highest tier leaves that
component's defaults in place. A request or limit the user set keeps the
user's value, while sizing still lowers the component's other fields. The
effective values above record both. Report component tiers only once
implemented.
Record whether sizing was observed or signer-declared; do not infer
defaults from the recipe digest or observed node count. If sizing is
unknown, say so rather than claiming default sizing. The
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
`<dir>/<recipe>/<source>/`. The project's scale pointer root and emit
copy hint use `recipes/scale-evidence/`; never put scale pointers under
`recipes/evidence/`. The allowlist at the root is policy, not a pointer.
As with `aicr evidence digest`, `--recipe` is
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
replaces the shipped list; it does not extend it. Removing an identity
from the project list takes effect in later binaries, or immediately for a
consumer using an updated replacement list. Neither `--pointers` nor
`--data` selects a signer policy.

Unsigned evidence never earns an entry. Before admission, `claim` selects the
verification mode from each bundle's signature material. It verifies a keyless
certificate against the Sigstore roots even when `--key` is supplied, and uses
that key only for keyed material matching its fingerprint. No matching key
means not verified, never admitted. A key verifies a signature, not signer
policy: a key-signed pass needs a list naming that verified key's source slug.
Verify each pointer independently. If its bundle is unavailable, corrupt,
wrong-kind, for another recipe, or fails signature verification, identify
that pointer and reason without crediting it. Do not retry a bad signature
in another mode. Keep verified results from other pointers, mark the report
incomplete in text and JSON, and exit nonzero after emitting both results
and diagnostics. A pointer path is not a verified signer identity.
Admission never changes or independently verifies the declared environment.

Report outcomes in this order; do not invent another validator verdict:

1. **Not verified:** list broken pointers and unsigned or unverifiable bundles
   with the reason and no entry. Integrity, fetch, signature and binding errors
   make the report incomplete. Unsigned material or an unsupplied key is an
   explicit exclusion, not proof of corruption. Check digest, slug and profile
   presence, selection and advertiser against the manifest-bound recipe.
2. **Reported only:** list verified sources not admitted by policy.
3. **Historical:** for admitted results compare the resolved recipe digest,
   effective scenario inputs (including conditions and referenced values),
   runner and result-interpretation versions, and any selected profile and
   policy-descriptor identity. Drift is not corruption. Bump the interpretation
   version when an evaluator change can alter a verdict.
4. **Current, no positive entry:** list non-passing CTRF results as reported,
   with their signed diagnostics. Show a deadline reached before the runner
   started, or with unknown execution, as such, not as a failure under load.
   Also list a pass here, with its reason, if required load is missing or the
   running target is unknown or differs from the request.
5. **Current passing entry:** show the verified source, declared environment,
   observed load, sizing and evidence reference. A failed sibling cannot erase it.

Deduplicate identical evidence, not distinct observations. Order output
deterministically. Print input identities, allowlist digest and (for the
embedded list) source revision, and the content digest of each added trust
root. Identity pins depend on all accepted roots being trusted for that
identity. A cancelled run's unsigned local report contributes no entry.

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
- Any change to a leaf's canonical resolved recipe changes its digest,
  including inherited chart-pin changes unrelated to a given scenario.
  Prior recipe-test evidence and all prior scale entries for that leaf
  then become historical. Editing only a referenced
  catalog threshold leaves the recipe digest unchanged: the effective-input
  comparison retires only results for scenarios that use the changed threshold.
  Neither kind of edit changes Helm values or sizing.

## Adoption plan

1. **Resolve the contract.** Add `validation.scale.checks`, query support and
   the explicit phase excluded from `all`. Cover inherited opt-in and leaf
   opt-out. Update both validation enums in `api/aicr/v1/server.yaml`,
   `server.baseline.yaml`, the response-enum release note and API docs.
2. **Run locally.** Ship the pinned image through the full validator image
   lifecycle and emit one CTRF result per attempted scenario. In a small,
   path-filtered kind or KWOK CI lane, test placement isolation, conflicting
   selectors, snapshot-free execution, and a runner that never schedules.
   Test cancellation and killed-CLI sweep recovery without deleting a
   pre-existing resource. Partial output reports pending cleanup, not success.
   Test that an oversized `--data` entry or an incomplete action declaration
   is rejected before any Job is created. For a restart, check that the CLI
   shows the operation and resolved target before Job creation and that
   changing either changes the signed scenario-definition digest.
3. **Sign and verify.** Bind each scenario and its observed load through
   the default redacted bundle. In the isolated CI lane sign with a test
   key, not a production identity. Reject scale evidence in recipe-test
   ingest. A cancelled run leaves no signed entry.
4. **Generate the claim.** Embed the separate scale list and extend the CI
   round trip through `claim`. Check these cases:

   - Mix passing, failing and skipped scenarios. Give no credit for missing
     load, unknown or mismatched deployment identity, or an untested value;
     label matching signer-declared inputs. Never join loads or environments.
   - Keep a valid sibling when another pointer is missing or invalid; verify
     incomplete text and JSON and nonzero exit. Treat descriptor drift as
     historical, but a contradictory bundle binding as invalid. Changing a
     scenario threshold or evaluator revision retires only affected entries;
     a changed recipe digest retires all entries for that leaf.
   - Test keyless and keyed bundles together with a replacement list naming
     both sources. A missing or unrelated key cannot verify the keyed bundle;
     a damaged signature checked with its matching key is an error. Verify
     every output category, including unsigned and historical evidence.
   - A main-pinned scale workflow earns no recipe-test credit merely by
     appearing in the scale list. A recipe-test-only signer earns no scale
     entry. Changing lists changes admission, not signature verification.
5. **Adopt.** Opt in a reference recipe, reproduce the claim from its signed
   evidence, then opt in a second recipe with data alone. Document the CLI,
   API, recipe and evidence surfaces with each implementation. Keep the
   small CI check continuous; run full-scale qualification on demand under
   #2432 as capacity permits, not as a per-PR or release gate.

## Appendix A: NVIDIA's own runs

Project workflows are one producer of signed results, not part of the CLI
contract. NVIDIA can provision its own environments and run scenarios at
loads available to it. Existing scale tests and simulator pipelines are
not prerequisites and are not changed by this proposal.

When onboarding an NVIDIA scale workflow, add its GitHub Actions issuer and
exact workflow identity at `refs/heads/main` to the scale allowlist through
normal review. Do not add it to the recipe-test allowlist for this purpose.
Use non-reusable signing workflows guarded to `NVIDIA/aicr` and `main`;
restrict their runner group to those workflows at that ref, on fresh single-job
hosts. Do not admit a reusable callee's identity alone as NVIDIA source proof.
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
