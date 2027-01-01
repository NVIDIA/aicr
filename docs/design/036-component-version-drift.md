# ADR-036: Component Version Drift in Validation and Evidence

## Status

**Proposed** (2027-01-01). Addresses part 1 of
[#2977](https://github.com/NVIDIA/aicr/issues/2977). The lint from part 2
merged as [#4186](https://github.com/NVIDIA/aicr/pull/4186).

It would amend [ADR-007](007-recipe-evidence.md) and
[ADR-034](034-validation-results-and-evidence-trust.md) with a predicate field, a
verifier check and a trust policy field. What makes evidence current does not
change.

## Decision Summary

1. **Validation compares each pinned component with the cluster, in two steps.**
   - Step 1 compares the version in the release record with the pin.
   - Step 2 compares running images with the images the pinned chart renders.
     It is opt-in, because it needs the helm binary and the chart.
2. **Only step 2 can say `same`.** Step 1 says `record-matches`.
3. **Drift never fails `aicr validate`.** It prints a warning. Check counts, the
   verdict and the exit code stay as they are.
4. **Evidence records it.** Predicate `schemaVersion` 1.3.0 adds
   `componentVersions`: the pin, the recorded version and the result for each
   pinned component.
5. **The verifier's policy decides.** By default, drift does not refuse evidence.

## Problem

`aicr validate` does not compare what runs with what the recipe pins. In #2977,
a cluster ran gpu-operator v26.7.1, the recipe pinned v26.7.0, and validation
passed 16 of 16 checks without naming the difference. The
`Deployment.<component>.version` constraints are compatibility floors, and that
is intended.

Evidence has the same gap. The predicate carries no component version. The
generated SBOM lists each component at its pinned version and does not say
whether that version ran.

Two sources can tell what runs, and each is incomplete alone:

- **The release record** is what Helm or Argo CD recorded about its last
  install or sync. An image changed by hand afterwards leaves it untouched.
- **Running images** show what runs, but an image tag does not name a chart
  version.

## Goals and Non-Goals

**Goals:**

- In a run that reads the cluster, every enabled component with a pin gets
  exactly one result.
- A result says how much was compared, and not more.
- A verifier can read from signed evidence which components were compared and
  which differed, and choose what to do about it.

**Non-Goals:**

- Raising version floors to the pin, or adding floors for more components.
- Validating components that the recipe does not deploy. That is
  [#3933](https://github.com/NVIDIA/aicr/issues/3933).
- Comparing Helm values, or resources other than container images.
- Changing the SBOM.
- Watching for drift after validation.

## Decision

### Results

| Result | Meaning |
|---|---|
| `record-matches` | The release record names the pinned version. Either images were not compared, or the comparison could not decide and a reason says why |
| `same` | The record matches, and every container of the rendered workloads has the image that was rendered for it |
| `different` | The record names another version (`record-version`), or the record matches and a compared container has another image (`image`). Another registry host or another digest at run time is not enough, see step 2 |
| `not-readable` | The record does not settle the question. A reason says why |
| `not-found` | No installed release was recognized for the component. A record that Helm keeps after an uninstall does not count |

`not-found` does not mean that the component is not installed. It may have been
installed without the named deployer or under another release name. A component
turned off when the bundle was built also gets `not-found`.

Versions are compared as `aicr upgrade-check` compares them: as written, except
for a leading `v`. A component without a pin is left out.

### Step 1: the release record

**Reader.** `pkg/inventory` already reads installed versions from Helm release
records and Argo CD Applications for `aicr upgrade-check --from cluster`.
`ValidateState` calls it once, before it hands over to the validator. It runs in
the client and not in a validator Job, because the deployer and the bundle are
known there. With `--no-cluster` or the `scale` phase nothing is read, the report
has no result, and the new flags are refused.

**Deployer.** Attribution needs the deployer, because deployers name releases in
different ways.

- With `--bundle`, it comes from `build.deployer` in `bundle-info.yaml`.
- Otherwise it comes from a new `--deployer` flag, with a config key and an SDK
  option.
- If both are given and disagree, the command fails before it starts a Job.
- The pins always come from the recipe, also when the bundle was built from
  another one.
- If neither is given, every result is `not-readable`. Guessing could attribute
  the wrong release.

**Reasons for `not-readable`.** When several apply, the first in the table is
written:

| Reason | When |
|---|---|
| `no-deployer` | The deployer is not known |
| `read-failed` | The cluster read failed, for example because a permission is missing |
| `bad-record` | The component's own record cannot be decoded, or the destination of its Application cannot be resolved |
| `ambiguous` | Several installs match, and the component's namespaces do not select one |
| `other-namespace` | The only install found is known to be outside the component's namespaces |
| `no-version` | A record was found, but it does not establish a version, for example after a failed Helm upgrade |
| `not-compared` | The caller ran no comparison, for example an SDK caller that emits evidence on its own |

**Needed change in the reader.** `inventory.Read` returns an error for the whole
read when one component is `ambiguous` or has a `bad-record`. That suits an upgrade
check. Here, one component must not hide the others, so the reader gains an option
that reports such a failure for that component only. It must also return the
install namespace, which `other-namespace` and step 2 need. `ReadReleases` in the
same package returns it today. The reader accepts a
single install in any namespace today. Validation is stricter on purpose: a
release of another team with the same name must not count as the recipe's.

**Argo CD.** For a synced Application, the reader takes the version Argo CD
compared, and otherwise the version of the last completed sync. After a failed
sync, `record-matches` can therefore describe a partly changed cluster. An
Application with a path source has no chart version, and a vendored chart is
deployed that way, so its result is `not-readable` with `no-version`. Applications
on another cluster are not seen, and give `not-found`.

**Kustomize.** The pin is a tag. Deployers that install through Helm stamp it on
the carrier chart, and the reader returns it. Argo CD has no such stamp, so the
result there is `no-version`.

### Step 2: running images

**Opt-in.** A new flag, `--compare-images`, turns step 2 on. Without it,
`aicr validate` needs neither the helm binary nor a chart repository, as today.

**When it runs.** Only for a component whose result is `record-matches`. It then
changes the result to `same` or `different`, or leaves it and adds a reason. So
turning step 2 on can reveal a difference, but it never turns a match into an
unknown.

**Where the pinned chart's images come from.** They are rendered during
validation. `mirror.Lister.DiscoverComponent` already renders a pinned chart with
given values and returns the render.

- **Values.** With `--bundle`, they are the values recorded in the bundle, so an
  image registry set at bundle time is expected and not reported. So is every
  other image value set at bundle time: `same` then means the same as the bundle.
  Without `--bundle`, they are the recipe's values. The evidence says which of the
  two was used. Values given only at install time are not seen, and can show as a
  difference. The reader of bundle values fails as a whole today and needs to
  report a failure for one component.
- **Names.** The render uses the release name of the deployer and the namespace
  of the install that step 1 found. `DiscoverComponent` uses a name of its own
  today, so this needs an option.
- **Kubernetes version.** It is read from the cluster before the render. A chart
  can still render differently from the install, because the render has a fixed
  list of API versions and cannot look up objects in the cluster.
- **Failure.** When a chart does not render, discovery returns a warning and can
  still return images from other files. Step 2 therefore looks at the render and
  not at the image list: a chart without a render means `render-failed`. An error
  from discovery has the same effect for that component and does not fail the run.
- **Time.** Components render in parallel, as in `aicr mirror list`, within one
  deadline. A component that is not rendered by then gets `render-failed`.
- **Manifest files.** Discovery does not return the render of a component's own
  manifest files, so step 2 renders them itself. One that cannot be read or
  rendered also means `render-failed`.

When the run is cancelled, the comparison stops without a result, and the run ends
as an interrupted run does today.

**What is compared.** Each container and init container of each Deployment,
StatefulSet and DaemonSet in the chart's render and in the component's manifest
files. The workload is found in the cluster by kind, namespace and name. Its
rendered image is compared with two places: the workload's own Pod template, and
the specs of the Pods that the workload owns. The template shows a change whose
Pods were never created, and the Pods show a rollout that has not finished. Pods
that have finished or are being deleted are skipped.

Matching by image name alone would be simpler, and it is wrong in two cases:

- During a stuck rollout to another registry, the old Pods still run the pinned
  images. Matching by image name sees only those and answers `same`.
- cert-manager passes its `acmesolver` image as an argument. The image is in the
  Deployment, and no container of that Deployment runs it.

**When the answer is `same`.** All of these must hold:

- every rendered workload exists, and owns at least one Pod unless it renders with
  zero replicas;
- every rendered container is in the workload's template and in each of its Pods,
  with the rendered repository and tag;
- its image was pulled, and a digest in the render is equal to the digest in the
  spec, if it has one, and to the digest the container runtime reports;
- at least one container was compared;
- the Pod list was read to its end.

**When the answer is `different`.** A container has another tag, another
repository path, or another digest in its spec. A repository that differs only in
the registry host is `other-registry`, because a mirror can cause it. A mirror that
also changes the path gives `different`, unless the bundle's values name it.

`different` comes before every reason below. When several reasons apply, the first
in the table is written.

**Reasons beside `record-matches` after step 2:**

| Reason | When |
|---|---|
| `values-not-readable` | The bundle does not hold the component's values for the pinned version. It pins another version, or it is a Flux bundle that reads the values from a ConfigMap |
| `render-failed` | The pinned chart or a manifest file could not be rendered |
| `no-workloads` | There is no container to compare, for example in a chart with CRDs only |
| `no-chart` | The component comes from Kustomize, which step 2 does not render |
| `other-registry` | Only the registry host differs |
| `workload-missing` | A rendered workload or container does not exist, or a workload owns no Pod. A DaemonSet that selects no node is one cause |
| `not-started` | A container has the right image, which was not pulled yet |
| `digest-differs` | The runtime reports another digest than the render. An index digest and a platform digest of one image also differ |
| `images-incomplete` | The Pods or workloads were not read to the end, for example because a permission is missing |

**Images an operator starts.** In the recipe we tested, gpu-operator renders one
workload. The other ten images that discovery lists for it are not in a workload
of the chart. The
operator starts some of them on GPU nodes, depending on its configuration. They
are not compared, and neither are images of Jobs, CronJobs and hooks.
`uncomparedImages` records how many listed images were not compared, so `same` is
never read as a statement about them.

### Coverage of the running images

The comment on #2977 suggested `workload-images` from the snapshot, and only when
its coverage is `complete`. This ADR proposes another source, for two reasons:

- **Size.** The list is bounded to 256 containers and 64 KiB. In our test its
  coverage was `complete` with 114 containers in the cluster and `limited` with
  118, not counting the snapshot's own Pod. At 118, every container was still in
  the list, and only details of the node did not fit. But the coverage has one word
  for both, and a larger cluster loses containers too. Most of the containers were
  in small Pods with short names.
- **Owner.** A row names the Pod and not the workload that owns it, which the
  matching needs.

Step 2 therefore lists Pods itself, page by page, only in the namespaces of the
rendered workloads. It keeps a tally for each rendered container and no list of
Pods. The list has a deadline of its own, and when it passes, the reason is
`images-incomplete`.

Release records and Pods are both read at the start of validation. They describe
the cluster at that time, also when `--snapshot` names an older file.

### Report and warning

- The result goes into the report at
  `results.environment.extra.componentVersions`. It is not a CTRF test, so it
  changes no count, phase state or verdict, and `--strict-results` ignores it.
- The SDK returns the result through a new option of `ValidateState`, so the
  signature of that method does not change.
- `aicr validate` prints one warning on stderr that lists each `different`
  component with the pinned and the observed version, or the rendered and the
  running image. A second line gives the number of components that were not
  compared, and the reasons.

### Evidence schema

`schemaVersion` 1.3.0 adds one field to `recipe-evidence/v4`:

```yaml
componentVersions:
  deployer: helm
  values: bundle                # or: recipe. Absent when step 2 was not requested
  components:
    - name: cert-manager
      pin: v1.20.5
      recordedVersion: v1.20.5
      result: different
      reason: image
      uncomparedImages: 2
    - name: gpu-operator
      pin: v26.7.3
      recordedVersion: v26.7.1
      result: different
      reason: record-version
    - name: nfd
      pin: 0.20.1
      result: not-readable
      reason: no-version
```

- **Required.** A 1.3.0 predicate for a recipe with at least one pin must carry
  the field. A missing list could hide that nothing was compared. An emitter that
  has no comparison writes `not-compared` for each component. Older predicates
  stay valid, as when 1.2.0 added required fields.
- **What it leaves out.** It holds no release name, namespace, Pod name or image
  reference.
- **`recordedVersion`.** It comes from the cluster and can hold free text. It is
  written only when it passes the rule that redaction has for a version today,
  with the `v` optional: one to three numbers up to 9999, and at most an `alpha`,
  `beta` or `rc` suffix. Otherwise the result stays and the version is left out. The
  limit applies to the report and to the predicate. The warning on the terminal
  also shows a version that fails this rule. Each version and image goes through
  `termtext.Escape` first, as in the table of `aicr upgrade-check`, so it cannot
  add a line or control the terminal.
- **Redaction.** Minimal redaction drops the list from the bundled reports. A
  `--full` bundle keeps it there, and evidence ingest copies those reports. The
  predicate has it in both.
- **Predicate type.** It stays `recipe-evidence/v4`. The field does not decide
  currentness, and drift refuses nothing by default. An older verifier skips the
  field.

### Verification and policy

For evidence at 1.3.0 or later, `aicr evidence verify`:

- rejects it when the names and pins differ from the enabled, pinned components
  in the bound `recipe.yaml`;
- rejects a result or reason it does not know;
- rejects it when a result contradicts the fields beside it, for example
  `record-matches` with two different versions, or `same` without `values`. A
  missing `recordedVersion` contradicts nothing;
- lists in its report every component that is not `same`, with its reason.

The verifier cannot repeat the comparison, because the evidence does not hold the
release records, or which workload runs which image. The signer vouches for the
result.

`EvidenceTrustPolicy` gains an optional field in `evidence`. It applies wherever
that block is applied, also to evidence for external catalogs. Only
`aicr evidence verify` lists the drift:

| `versionDrift` | Effect |
|---|---|
| `accept` (default) | Drift is reported and does not refuse the evidence |
| `reject-different` | Refuses evidence with a `different` component. It accepts `not-readable` and `not-found`, also when nothing was compared |
| `require-match` | Refuses evidence unless every component is `same` or `record-matches`. It accepts every reason beside `record-matches`, also `workload-missing` |
| `require-same` | Refuses evidence unless every component is `same`, or `record-matches` with `no-workloads` |

`require-match` and `require-same` also refuse a cluster where a component of the
recipe was turned off in the bundle.

All but `accept` also refuse evidence older than 1.3.0. The policy is decoded
strictly, so an older `aicr` refuses a policy with this field and does not
ignore it.

## Measurements

A prototype of these rules read a kind cluster without a GPU. The recipe was the
`kind` training recipe of aicr v1.5.0, cut to seven components and installed with
Helm. Each state was tested once.

**Everything at its pin, nothing changed.** nodewright-operator was not
installed.

| Component | Step 1 | Step 2 |
|---|---|---|
| cert-manager, gpu-operator, nfd, k8s-ephemeral-storage-metrics | `record-matches` | `same` |
| nvidia-dra-driver-gpu | `record-matches` | `record-matches`, `workload-missing`: its DaemonSet selected no node |
| prometheus-operator-crds | `record-matches` | `record-matches`, `no-workloads` |
| nodewright-operator | `not-found` | not run |

**The record matches the pin, and the workloads do not.**

| Change | Step 1 | Step 2 |
|---|---|---|
| k8s-ephemeral-storage-metrics: another image tag in the values, set after the bundle was built | `record-matches` | `different` |
| cert-manager: controller image by hand to v1.19.1 | `record-matches` | `different` |
| cert-manager: images by hand from another registry, rollout stuck | `record-matches` | `record-matches`, `other-registry` |
| nfd: workloads deleted | `record-matches` | `record-matches`, `workload-missing` |

**The record does not match the pin.** Step 2 does not run.

| Change | Step 1 |
|---|---|
| gpu-operator: v26.7.1 installed | `different` |
| nfd: an upgrade to the pin failed | `not-readable`, `no-version` |
| nvidia-dra-driver-gpu: another version under another release name | `not-found` |
| k8s-ephemeral-storage-metrics: another version without Helm | `not-found` |

In these states, no component was called `same` wrongly. The prototype called
`helm template` itself, with the bundle's values, took step 1 from the output of
`aicr upgrade-check`, and read one list of all Pods. Not tested: the workload's own
template, manifest files, init containers, StatefulSets, digests, Argo CD, Flux,
the recipe's values without a bundle, `DiscoverComponent` as the source, paged
reads, the other reasons of step 1, and a real GPU cluster.

**Rendering.** `aicr mirror list`, which uses the same discovery, took 3.8 s for
these 7 components, 5.7 s for the full `kind` recipe with 14, and 5.9 s for an EKS
GB300 recipe with 18. Without the helm binary, or without network, it exited 0
with a warning and no image for each of the 7 components.

## Alternatives considered

| Alternative | Why not |
|---|---|
| Fail validation or refuse to write evidence on drift | A cluster above the floor can be compatible. The reader of the evidence knows what it is used for |
| Compare image tags only | A tag does not name a chart version, and not every chart renders a workload |
| Store the expected images in the bundle when it is built | It needs helm at bundle time for every user, and validation without a bundle would still have to render. It would help air-gapped clusters and can be added as a second source |
| Take the expected images from the manifest in the Helm release record | It shows what was applied and not what the pin renders. A changed tag in the values would look right. Argo CD has no such record |
| Raise the limits of `workload-images` | The list is part of the snapshot and of full evidence bundles, so both would grow with the cluster, and a larger cluster still passes any limit |
| Write `not-readable` when step 2 cannot decide | A policy would then refuse a healthy cluster only because more was compared |
| A validator Job for the comparison | It would be a check with a pass or a fail, and the Job knows neither the deployer nor the bundle |
| A new predicate type | Released verifiers reject an unknown type. No field here decides currentness |

## Consequences

**Positive:**

- When the deployer is given and the record holds a version, the case in #2977 is
  reported, and the evidence names both versions.
- Evidence that was produced without a comparison says so.
- Step 1 needs no new dependency.

**Negative:**

- Users who pass neither `--bundle` nor `--deployer` get no comparison, only a
  line that says so.
- The caller needs more permissions: for Helm, to list Secrets and ConfigMaps; for
  Argo CD, to list Applications and cluster Secrets; for step 2, to read Pods,
  ReplicaSets, Deployments, StatefulSets and DaemonSets. Without the first, the
  result is `not-readable`. Without the last, it stays `record-matches` with a
  reason. Validation goes on in both cases.
- Under Argo CD, a component from a path source, every vendored chart included,
  can never be `same`.
- The cluster is read once, at the start. A later change is missed, and a rollout
  that finishes during validation is recorded as unfinished.
- Step 2 reads every Pod in the namespaces concerned, so its time grows with them.
- Without access to the chart repository, as in an air-gapped cluster, step 2
  decides nothing.
- A chart that renders differently offline than in the cluster can show as
  `different`.
- An image tag changed at bundle time is not reported when that bundle is given.
  The signed `values: bundle` is the only sign of it.
- The signed predicate shows which versions a cluster's records name, also in a
  minimal bundle, and there is no option to leave them out.

## Adoption plan

1. This ADR.
2. Step 1: the reader option, `--deployer`, the report field and the warning.
3. Predicate 1.3.0, the verifier checks and `versionDrift`. ADR-007 and
   ADR-034 get an "Amended by" banner.
4. Step 2: `--compare-images`, the Pod reader and `same`.

Each change updates its docs in the same pull request.

## Open questions

1. Should step 2 list Pods itself, as proposed, or should `workload-images` gain
   the owner and a higher limit?
2. Is opt-in right for step 2, or should it run whenever helm is on the `PATH`?
3. Are the three stricter values of `versionDrift` wanted, or is one enough?
4. On #2977, a match of the record was to be named only until step 2 exists. Is it
   right to keep `record-matches` after that, for components that step 2 did not
   compare or could not decide?
5. Should a signer be able to leave `recordedVersion` out?

## References

- [#2977](https://github.com/NVIDIA/aicr/issues/2977): report deployed-vs-pinned
  component version drift.
- [#3933](https://github.com/NVIDIA/aicr/issues/3933): validate externally
  managed components.
- [ADR-006](006-image-pinning-policy.md): image pinning policy.
- [ADR-007](007-recipe-evidence.md): verifiable recipe test evidence.
- [ADR-021](021-component-upgrade-safety.md): component upgrade safety, which
  introduced the version reader.
- [ADR-034](034-validation-results-and-evidence-trust.md): validation results and
  evidence trust.
