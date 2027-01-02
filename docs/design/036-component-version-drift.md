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

1. **Validation compares each enabled, pinned component with the cluster, in two
   steps.**
   - Step 1 compares the version in the release record with the pin.
   - Step 2 compares running images with the images the pinned chart renders.
     It is opt-in, because it needs the helm binary and the chart.
2. **Only step 2 can say `same`.** Step 1 says `record-matches`. `same` is always
   measured against the recipe, also when a bundle is given.
3. **Drift found by this comparison never fails `aicr validate`.** It prints a
   warning. Check counts, the verdict and the exit code stay as they are.
4. **Evidence records it.** Predicate `schemaVersion` 1.3.0 adds
   `componentVersions`: the pin, the result and, when it may be published, the
   recorded version for each enabled, pinned component and, with `--bundle`,
   whether the bundle installs it. Its words have a version of their own.
5. **The verifier's policy decides.** By default, drift does not refuse evidence.

## Problem

Apart from one recipe, `aicr validate` does not compare the components that run
with the versions that the recipe pins for them. In #2977, a cluster ran
gpu-operator v26.7.1, the recipe pinned v26.7.0, and validation passed 16 of 16
checks without naming the difference. The `Deployment.<component>.version`
constraints are compatibility floors in almost every recipe, and that is intended.
That one recipe, B300 inference with Dynamo on mk8s, pins gpu-operator there
exactly, and its check fails on another major, minor or patch number. That check
and this comparison stay separate.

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

- In a run that reads the release records and writes a report, every enabled
  component with a pin gets exactly one result.
- A result says how much was compared, and not more.
- A verifier can read from signed evidence the result of each component, and why a
  record or the images did not settle it, and choose what to do about it.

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
| `record-matches` | The release record names the pinned version. Either images were not compared, or a reason says why the result is not `same` |
| `same` | The record matches, and every container of the workloads rendered with the recipe's values has the image that was rendered for it. For a component that the bundle installs, both must also name the same images, see step 2 |
| `different` | The record names another version (`record-version`), or the record matches and a compared container has another image than the recipe gives it, and also than the bundle if there is one (`image`). Another registry host, or another digest reported by the container runtime, is not enough, see step 2 |
| `not-readable` | The record does not settle the question. A reason says why |
| `not-found` | No installed release was recognized for the component. A record that the reader sees as uninstalled does not count |

`not-found` does not mean that the component is not installed. It may have been
installed without the named deployer or under another release name. A component
without a pin gets no result.

`same` is a statement about the containers of the rendered Deployments,
StatefulSets and DaemonSets only. It does not cover Jobs, CronJobs and hooks, a
container or workload that was added to the cluster, an image that an operator
starts or that a container passes as an argument, or a Pod that has finished or is
being deleted. Where no digest is named, it says that the tag is the same and not
that the content is.

**Left out of the bundle.** `--set <component>:enabled=false` and the `bundlers`
filter leave a component out of a new bundle. That alone does not uninstall an
earlier release, unless the deployer prunes what the new bundle no longer has. So
this is recorded beside the result and not as a result:

- With `--bundle`, each component has `inBundle`. It is `false` when the bundle
  has no release for the component. It does not say why.
- The result still says what was found in the cluster, for example an earlier
  release.
- Without `--bundle` this is not known, and the field is absent. It is also absent
  when the caller ran no comparison.
- A check that fails today because the bundle leaves out a component, such as
  `secondary-network-attachment`, still fails.
- It needs the recipe the bundle was built from. The `recipe.yaml` inside a bundle
  no longer names the components that were left out, so a validation with that
  file has no result for them.

**How versions are compared.** For a component whose source in the recipe is an
`oci://` repository, the pin and the recorded version both go through
`helm.ChartVersion`, which writes `_` as `+`. Both sides need it: a direct install
records `v1.3.0+build.1` for the pin `v1.3.0_build.1`, and a vendored chart
carries the pin as written in a stamp. A vendored upstream chart from before the
stamp records only its wrapper version, `0.1.0`, and can give `different` under a
deployer that installs through Helm. Then a leading `v` is ignored, as in `aicr
upgrade-check`. The rest must be equal, so `+build.1` and `+build.2` differ.

This holds for Helm chart versions only. The pin of a component from Kustomize is a
Git ref and is compared exactly as it is written, because `v1.2.3` and `1.2.3` can
be two tags on different commits. This is stricter than `aicr upgrade-check`, which
ignores the `v` there too. An equal ref does not show that the commit is the same: a
branch moves, and a tag can be moved.

### Step 1: the release record

**Reader.** `pkg/inventory` already reads installed versions from Helm release
records and Argo CD Applications for `aicr upgrade-check --from cluster`. With the
new SDK option, `ValidateState` calls it once, before the validator deploys
anything. It runs in the client and not in a validator Job, because the deployer
and the bundle are known there. Its time counts toward the deadline of the run,
see "Time limits" below. An older `--snapshot` does not change that: the records
are read from the cluster, and not from the snapshot. With `--no-cluster`, or the
`scale` phase alone, nothing is read, and the report has no result. The new flags,
their config keys and the new SDK option are refused there. For `--bundle` nothing
changes: it works with `--no-cluster` and is refused for the `scale` phase alone.
All reads use the cluster client of the run, so `WithValidationKubeconfig` covers
them.

**Deployer.** Attribution needs the deployer, because deployers name releases in
different ways.

- With `--bundle`, it comes from `build.deployer` in `bundle-info.yaml`. A bundle
  without this file fails the run, as it does today.
- Otherwise it comes from a new `--deployer` flag, with a config key. In the SDK it
  is part of the new option `WithValidationComparison`.
- A name that the reader does not know is refused. If both are given and disagree,
  the run fails before the validator deploys anything to the cluster.
- The pins always come from the recipe, also when the bundle was built from
  another one.
- If neither is given, every result is `not-readable` with `no-deployer`, and the
  cluster is not read for it. Guessing could attribute the wrong release.

**Reasons for `not-readable`.** When several apply, the first in the table is
written:

| Reason | When |
|---|---|
| `not-compared` | The caller ran no comparison, for example an SDK caller that emits evidence on its own |
| `no-deployer` | The deployer is not known |
| `read-failed` | The cluster read failed, for example because a permission is missing, or it reached its time limit |
| `bad-record` | The component's own record cannot be decoded, or the destination of its Application cannot be resolved |
| `ambiguous` | Several installs match, and the component's namespace does not select one |
| `other-namespace` | The only install found is known to be outside the component's namespace |
| `no-version` | A record was found, but it does not establish a version, for example after a failed Helm upgrade |

**Needed change in the reader.** `inventory.Read` returns an error for the whole
read when one component is `ambiguous`, or has a bad record under a name that the
deployer itself writes. That suits an upgrade check. Here, one component must not
hide the others, so the reader gains an option that reports such a failure for
that component only. For Argo CD and Flux, the reader also finds records under
other names, such as one with a prefix. Here, a bad one among them has to be a
`bad-record` too. It must also return the release name and the namespace of the
install, which `other-namespace` and step 2 need.

The component's namespace is the one in the recipe, and the registry's default
only when the recipe names none. The reader is less strict today: it takes both,
and in most cases accepts a single install in any namespace. In validation, a
release of another team with the same name must not count as the recipe's, also
when its record cannot be decoded.

**Argo CD.** For a synced Application, the reader takes the version Argo CD
compared, and otherwise the version of the last completed sync. After a failed
sync, `record-matches` or `different` can therefore describe a partly changed
cluster. An Application with a path source has no chart version, and a vendored
chart is deployed that way, so its result is `not-readable` with `no-version`.
Applications that are shown to be on another cluster are not seen, and give
`not-found`. So do Applications that name this cluster by its external address.
One whose destination cannot be resolved is a `bad-record`.

**Kustomize.** The pin is a Git ref: a tag, a branch or a commit. Deployers that
install such a component through Helm stamp it as written on the carrier chart,
and the reader returns the stamp. In the following cases the result is
`not-readable` with `no-version`. A component that also sets a chart version has
that version in the stamp, so the stamp says nothing about the ref. A ref that
equals the `aicr` version stamped beside it is taken for no version by the reader.
Argo CD has no such stamp, and neither has a release from a bundle that is older
than the stamp.

### Step 2: running images

**Opt-in.** A new flag, `--compare-images`, turns step 2 on, with a config key. In
the SDK it is part of `WithValidationComparison`. Without it, `aicr validate`
needs neither the helm binary nor a chart repository, as today.

**When it runs.** Only for a component whose result is `record-matches`. It then
changes the result to `same` or `different`, or leaves it and adds a reason. So
turning step 2 on can reveal a difference, but it never turns a match into an
unknown.

**Where the pinned chart's images come from.** They are rendered during
validation. `mirror.Lister.DiscoverComponent` already renders a pinned chart with
given values and returns the render.

- **Values.** They are the recipe's values. With `--bundle`, the chart is rendered
  a second time with the values recorded in the bundle, see "An image changed in
  the bundle" below. Values given only at install time are not seen, and can show
  as a difference. Without `--bundle`, so can values given at bundle time. The
  reader of bundle values fails as a whole today and needs an option to report a
  failure for one component, so that its callers of today keep their behavior. For
  `argocd-helm` it returns the values without the `--dynamic` paths, and needs to
  report that as a failure too.
- **Catalog.** The recipe's values have to come from the catalog the recipe was
  resolved from, see "The catalog behind the recipe" below.
- **Names.** The render uses the release name and the namespace of the install
  that step 1 found. `DiscoverComponent` uses a name of its own today, so this
  needs an option.
- **Kubernetes version.** It is read from the cluster before the render. If that
  fails, nothing is rendered, and the reason is `render-failed`. A chart can still
  render differently from the install, because the render has a fixed list of API
  versions, cannot look up objects in the cluster, and is always a first install.
- **Failure.** When a chart does not render, discovery returns a warning and can
  still return images from other files. Step 2 therefore looks at the render and
  not at the image list: a chart without a render means `render-failed`. An error
  from discovery has the same effect for that component and does not fail the run.
- **Time.** Components render in parallel, as in `aicr mirror list`, and all
  renders share a limit of two minutes, with the reading of the values and of the
  Kubernetes version in it. A component that is not rendered by then gets
  `render-failed`.
- **Manifest files.** Discovery does not return the render of a component's own
  manifest files, so step 2 renders them itself, with the same values as the
  chart. The files are always the recipe's. One that cannot be read or rendered
  also means `render-failed`.

**The catalog behind the recipe.** A recipe names its values files and manifest
files by path, and the running `aicr` reads them from the catalog it has selected.
After an upgrade that catalog can give other images for the same chart pin. Then a
correct install would show as `different`. So before it renders, step 2 compares
`metadata.catalog` of the recipe with the selected catalog, with
`CompareCatalogIdentity`:

- Only `CatalogIdentityMatched` lets step 2 go on. A recipe that was resolved with
  an artifact inventory does not load at all when the inventory, its bindings or
  the catalog differ. That stays as it is. From v2.0.0, most recipes from another
  `--data` catalog do not load either.
- In every other case no component is compared. That is when the recipe records no
  catalog, when the selected one cannot be identified, and when the two differ,
  for example after an upgrade that changed the built-in catalog. A component with
  `record-matches` keeps it, with the reason `catalog-not-matched`, or `no-chart`
  for Kustomize. `require-same` refuses both.
- `--bundle` does not change this. The bundle's values show what the bundle
  expects, and can already hold overrides.

For a recipe that loads, step 1 goes on without the same catalog, because the pins
are in the recipe. To use step 2 with a saved recipe that records a catalog,
validate with the same one: the same built-in catalog, and, if `--data` was used,
the same options over a directory with the same files. `aicr` has to be able to
identify that `--data` catalog, too. The other way is to resolve the recipe again,
which can change its pins.

When the run is cancelled or its deadline passes, the comparison stops without a
result, and the run ends as it does today in that case. When only a limit of the
comparison passes, validation goes on, see "Time limits" below.

**What is compared.** Each container and init container of each Deployment,
StatefulSet and DaemonSet in the chart's render with the recipe's values and in
the component's manifest files. The workload is found in the cluster by kind,
namespace and name. An object without a namespace is in the namespace of the
release. Every image reference is completed first with
`bom.ParseNormalizedImageRef`. The image rendered for a container is compared with
two places: the workload's own Pod template, and the specs of the Pods that the
workload owns. The template shows a change whose Pods were never created, and the
Pods show a rollout that has not finished. Pods that have finished or are being
deleted are skipped, and so are objects in the chart's render with a Helm hook
annotation.

Matching by image name alone would be simpler, and it is wrong in two cases:

- During a stuck rollout to another registry, the old Pods still run the pinned
  images. Matching by image name sees only those and answers `same`.
- cert-manager passes its `acmesolver` image as an argument. The image is in the
  Deployment, and no container of that Deployment runs it.

**An image changed in the bundle.** Agreement with the recipe and agreement with
the bundle are kept apart. With `--bundle`, the two renders of the chart and of
the manifest files are compared with each other, container by container. So are
the image references that `bom.ExtractImageSetFromYAML` finds in the two renders,
also those that a custom resource holds as repository, image and version, and the
two lists of images that discovery returns. This covers images that an operator
starts, such as the GPU driver. When an image has another tag, path or digest,
names a tag or a digest in only one of the two renders, or is only on one side,
without regard to the registry host, the result is never `same`, and the reason is
`bundle-override`. This holds whichever of the two images runs. Only `different`
and the reasons above `bundle-override` in the table below come first. Only images
are compared and not values, because `aicr bundle` adds values of its own, such as
tolerations. This also covers a bundle that was built from another recipe with the
same pins and other image values. Exceptions are a manifest file whose text
differs in the bundle or that only one of the two recipes lists, and the gaps
below. `build.recipe.digest` in `bundle-info.yaml` is not used for that. It hashes
the file as written and the evidence digest a canonical form, so the two cannot be
compared, and an equal digest would not exclude an override.

For a container in the recipe's render this means:

- The cluster runs the bundle's image, and the recipe names another tag:
  `record-matches` with `bundle-override`.
- The cluster runs an image whose tag, path or digest differs from both renders:
  `different`. Where the bundle changed the image, and a tag and a digest on the
  same path cannot be compared, it is `bundle-override`.
- The bundle changes only the registry host, and the cluster runs that image:
  `other-registry`, as without a bundle.

The comparison has gaps:

- Discovery can leave out a declared image, or list it at its default. Then the
  reason is `list-incomplete`, unless one above it in the table applies. A driver
  image whose full tag is not known before the install does not count here,
  because the renders show its version when the chart sets one. Discovery reports
  this only as a warning today, and needs to report it as a field of its own.
- An image that is declared without a template is listed as declared, and an image
  that is used twice is listed once. So a changed image can be missed here.
- An image that is passed as an argument is recognized today only with a registry
  host that looks like a domain and with a tag or digest. Nor is an image
  recognized that a custom resource or a ConfigMap holds as a plain value under a
  key that discovery does not know, such as `sidecarImage`.
- Two renders can name the same driver image and differ in whether the driver is
  turned on or precompiled. That is not seen for a driver image whose full tag is
  not known in either render.

A component with `inBundle: false` has no values in the bundle and is compared
with the recipe alone.

**When the answer is `same`.** All of these must hold:

- the recipe's catalog matches the selected one;
- no list is incomplete, and for a component in the bundle the two renders and the
  two lists name the same images, without regard to the registry host;
- every rendered workload exists, and owns at least one Pod that is not skipped,
  unless it renders with zero replicas;
- every rendered container is in the workload's template and in each of its Pods,
  with the rendered repository and tag;
- its image was pulled. If the render or the spec names a digest, both name the
  same one, and the container runtime reports it;
- at least one container was compared in a Pod;
- the lists of workloads, ReplicaSets and Pods were read to their end.

**When the answer is `different`.** The workload's template or a Pod gives a
container an image with another tag or repository path than the recipe's render,
or another digest where both name one. With `--bundle`, it must also differ in one
of these ways from the bundle's render, if the container is in it. When the paths
are equal and nothing that both name differs, but one side names a tag or a digest
that the other does not, the result is not `different`. It stays `record-matches`
with `digest-differs`, or with `bundle-override` when the two renders differ in
this way. A repository that differs only in the registry host is `other-registry`,
because a mirror can cause it. A mirror that also changes the path gives
`bundle-override` when the bundle's values name it, and `different` otherwise.

A component that could not be rendered is not compared, and gets one of the first
four reasons below. That holds for both renders: without the bundle's render, a
cluster that runs exactly what the bundle installs could be called `different`.
For all other components `different` comes before every reason. When several
reasons apply, the first in the table is written. So an override in the bundle is
recorded only beside `record-matches`.

**Reasons beside `record-matches` after step 2:**

| Reason | When |
|---|---|
| `no-chart` | The component comes from Kustomize, which step 2 does not render |
| `catalog-not-matched` | The recipe records no catalog, the selected catalog cannot be identified, or the two are not the same |
| `values-not-readable` | The bundle's values for the component at the pinned version cannot be read in full, for example because the bundle pins another version or takes values from a ConfigMap |
| `render-failed` | Discovery failed, or the pinned chart or a manifest file could not be rendered, with the recipe's or with the bundle's values. Also when the Kubernetes version could not be read, or the time limit passed first |
| `bundle-override` | The bundle's values give another image than the recipe's: another tag, path or digest, a tag or digest that only one of them names, or an image that only one of them has |
| `list-incomplete` | Discovery could not read the images of a render, left out a declared image, or listed it at its default, so a change of it cannot be excluded |
| `no-workloads` | The chart and the manifest files render no Deployment, StatefulSet or DaemonSet, the chart's Helm hooks not counted, for example in a chart with CRDs only |
| `other-registry` | Only the registry host differs |
| `images-incomplete` | The workloads, ReplicaSets or Pods were not read to the end, for example because a permission is missing |
| `workload-missing` | A rendered workload or container does not exist, or a workload that does not render with zero replicas owns no Pod, apart from skipped ones. A DaemonSet that selects no node is one cause. Also when every rendered workload has zero replicas and no Pod was compared |
| `not-started` | A container has the right image, which was not pulled yet |
| `digest-differs` | The runtime reports another digest than the render, or one of render and spec names a tag or a digest that the other does not. An index digest and a platform digest of one image also differ |

**Images an operator starts.** In the recipe we tested, gpu-operator renders one
workload. The other ten images that discovery lists for it are not in a workload
of the chart. The operator starts some of them on GPU nodes, depending on its
configuration. They are not compared with the cluster, and neither are images of
Jobs, CronJobs and hooks. `uncomparedImages` records how many listed images were
not compared with the cluster. It also counts a driver image whose full tag is not
known.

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
Pods. Reading the workloads, ReplicaSets and Pods has a limit of one minute for
all components together. When it passes, a component whose lists were not read to
the end gets `images-incomplete`, unless it is `different` or a reason above this
one applies.

Release records and Pods are both read at the start of validation. They describe
the cluster at that time, also when `--snapshot` names an older file.

### Time limits

`WithValidationTimeout` is documented as the deadline for the `ValidateState` run.
The comparison is part of that run, so its time counts. `ValidateState` starts the
deadline where it does today, before anything reads the cluster. The comparison
comes after the checks that reject a run before it touches the cluster, such as
those of the readiness constraints and the skip list, and before the validator
creates anything in the cluster. So a run that they reject does not wait for it.
These checks are inside the validator today, so it has to offer a place for the
comparison between them and its first change to the cluster. A deadline in the
caller's context counts in the same way.

Inside that deadline the comparison has limits of its own. Those of step 1 exist
today. The others are proposals, sized with room above the few seconds that the
renders took in our test. Reading the Pods of a large cluster was not timed.

| Part | Limit |
|---|---|
| Step 1: the release records | two minutes for Helm, one minute for Argo CD, as in the reader today |
| Step 2: values, Kubernetes version and all renders together | two minutes. One render of a chart has 90 seconds of it at most, the limit that one `helm template` call has today |
| Step 2: workloads, ReplicaSets and Pods of all components together | one minute |
| The whole comparison | five minutes, the sum of the longest limits above. If the run has a deadline, at most a quarter of the time that is left when the comparison starts |

So with a limit of 30 seconds the comparison takes 7.5 seconds at most,
and about 22 seconds are left for validation. What was not read or rendered by
then gives `read-failed`, `render-failed` or `images-incomplete`, unless the
component is already `different` or a reason above these applies. Validation goes
on.

**What starts it.** In the SDK, only a new option, `WithValidationComparison`. It
carries the deployer, if the caller names one, and whether step 2 runs.
`WithValidationBundle` alone starts no comparison and keeps its meaning of today.
Together with the new option it also supplies the deployer and the bundle's
values. The CLI passes the new option in every run but one with `--no-cluster` or
with the `scale` phase alone. It refuses `--compare-images` without `--bundle` or
`--deployer`, because nothing could be compared.

**The default.** Without `WithValidationTimeout`, the run is limited to
`ValidationOperationTimeout`, 75 minutes. The longest check of the embedded
catalog can take 74m05s with its cleanup. A comparison of more than 55 seconds
inside the 75 minutes would leave it too little. So:

- Without the new option, the default stays at 75 minutes.
- With the new option, it is 80 minutes: the 75 minutes and the five of the
  comparison. So the comparison takes nothing from the 75 minutes that a run
  without it has. The 75 minutes are also today no promise that several checks
  fit.
- An explicit limit is never raised. A caller who sets one, or a deadline in the
  context, and adds the comparison has to add its time. An explicit 75 minutes can
  leave 70 for the checks.
- `WithValidationTimeout(0)` still sets no limit for the run. The five minutes of
  the comparison stay. With a deadline in the caller's context, it also gets at
  most a quarter of the time that is left. The CLI runs this way.

**Compatibility.** No existing call of the SDK changes its deadline or what it
reads: the documented meaning of `WithValidationTimeout` and
`WithValidationBundle` and the default of 75 minutes stay as they are. Under
RELEASE.md a new functional option is additive. Its documentation, that of
`WithValidationTimeout`, the Go library guide and the validator guide name the 80
minutes. Raising the default for every caller would change documented semantics,
which is breaking. The 80 minutes stay below the two hours of
`ValidationSweepMinAge`, and a test has to keep it that way, so `aicr sweep` with
its default age still does not touch a run that is within its default. An SDK
caller who emits evidence without a comparison signs `not-compared` for each
component, see "Evidence schema". What changes for the CLI with `--bundle` is
under Consequences.

### Report and warning

- The result goes into the report at
  `results.environment.extra.componentVersions`, with the fields shown under
  "Evidence schema". It is not a CTRF test, so it changes no count, phase state or
  verdict, and `--strict-results` ignores it.
- The signature of `ValidateState` does not change. The result is in the report of
  each phase that it returns, and the emitter of the evidence reads it there
  before redaction. When the reports of several calls carry different results, or
  only some of them carry one, emitting the evidence fails. The images for the
  warning, and the versions that may not be published, are returned in a new field
  of the phase result, beside the report, and are not written into it.
- `aicr validate` prints one warning on stderr that lists each `different`
  component with the pinned and the observed version, or the rendered and the
  running image. It also lists each `bundle-override`, with the recipe's and the
  bundle's image, each `not-found` component, and each component with `inBundle:
  false`. A last line gives the number of components that are `not-readable`, and
  of those that are `record-matches` with a reason, and the reasons.

### Evidence schema

`schemaVersion` 1.3.0 adds one field to `recipe-evidence/v4`:

```yaml
componentVersions:
  vocabulary: 1
  deployer: helm
  compareImages: true           # false when step 2 was not requested
  components:
    - name: cert-manager
      pin: v1.20.5
      recordedVersion: v1.20.5
      inBundle: true            # absent without --bundle, for every component
      result: record-matches
      reason: bundle-override
      uncomparedImages: 2
    - name: gpu-operator
      pin: v26.7.3
      recordedVersion: v26.7.1
      inBundle: false
      result: different
      reason: record-version
    - name: nfd
      pin: 0.20.1
      inBundle: true
      result: not-readable
      reason: no-version
```

- **Required.** A 1.3.0 predicate for a recipe with at least one enabled, pinned
  component must carry the field. A missing list could hide that nothing was
  compared. An emitter that has no comparison writes `not-compared` for each
  component. Older predicates stay valid, as when 1.2.0 added required fields. An
  `aicr` older than v1.6 that signs a 1.3.0 predicate can drop the field, as it
  does with the fields of 1.2.0.
- **What it leaves out.** It holds no release name, namespace, Pod name or image
  reference. `deployer` is absent when it is not known.
- **`pin`.** It is written as in the recipe, also when it was compared in another
  form.
- **`recordedVersion`.** It comes from the cluster and can hold free text. It is
  written only when it passes the rule that redaction has for a version today,
  with the `v` optional, because the pins of many charts have none: one to three
  numbers up to 9999 without leading zeros, and at most an `alpha`, `beta` or `rc`
  suffix, which can end in up to four digits, with or without a dot before them.
  Otherwise the result stays and the version is left out. The rule rejects build
  metadata, so for a pin such as `v1.3.0_build.1` the recorded version is left out
  also when it matches. There is no option to leave out a version that passes. The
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
- rejects `componentVersions` without `vocabulary`, or with one below 1;
- for a vocabulary version it knows, rejects a result or reason that this version
  does not have, and a result that contradicts the fields beside it. Examples are
  `record-matches` with two versions that differ under the rule above for a chart or
  for Kustomize, whichever `recipe.yaml` names, and `same` with
  `compareImages: false`. A missing `recordedVersion` contradicts nothing;
- for such a version, rejects a `recordedVersion` that fails its rule for
  publishing;
- for such a version, rejects evidence in which some components have `inBundle`
  and others do not. Otherwise a missing field could hide a component that was
  left out of the bundle. It cannot see a field that is missing for every
  component;
- lists in its report, for a vocabulary version it knows, every component that is
  not `same` or has `inBundle: false`, with its reason if it has one.

It also rejects `componentVersions` under an older `schemaVersion`.

The verifier cannot repeat the comparison, because the evidence does not hold the
release records, or which workload runs which image. The signer vouches for the
result.

**How the words can grow.** `vocabulary` is the version of the results, the
reasons, the meaning of `inBundle`, `compareImages` and `uncomparedImages`, the
rules that compare versions and images, and the rule for publishing
`recordedVersion`. It follows `resultVocabulary` in ADR-034, with one exception:

- A new result or reason needs a new version, and so does a changed meaning or
  rule. Names and pins are not part of it, so they are checked under every
  version.
- Version 1 has every result and reason of this ADR, those of step 2 included. So
  a verifier that ships before step 2 reads the evidence of step 2, as long as
  step 2 changes no word and no rule of version 1.
- A verifier keeps every version that has shipped, and checks evidence by the
  version it was signed with.
- **A version it does not know.** The verifier does not interpret the results. It
  says in its report that it cannot read them and that a newer `aicr` can. Under
  `accept` the evidence is not refused for this. Each stricter value refuses it.

The last rule is the exception: ADR-034 rejects evidence with an unknown
`resultVocabulary` also without a policy. There the verifier recomputes the
results. Here it cannot, and by default nothing depends on them. For the same
reason `componentVersions` does not reuse `resultVocabulary`: every verifier that
reads that field today rejects a version it does not know.

`EvidenceTrustPolicy` gains an optional field in `evidence`. It applies wherever
that block is applied, also to evidence for external catalogs. Only
`aicr evidence verify` lists the drift:

| `versionDrift` | Effect |
|---|---|
| `accept` (default) | Drift is reported and does not refuse the evidence |
| `reject-different` | Refuses evidence with a `different` component, and evidence in which no component is `same` or `record-matches` although the recipe has enabled, pinned components. The others may be `not-readable` or `not-found` |
| `require-match` | Refuses evidence unless every enabled, pinned component is `same` or `record-matches`. It accepts every reason beside `record-matches`, also `workload-missing` and `bundle-override` |
| `require-same` | Refuses evidence unless every enabled, pinned component is `same`, or `record-matches` with `no-workloads` and `uncomparedImages: 0`. A missing `uncomparedImages` is not 0. So it refuses `bundle-override`. It accepts `same` with any number of uncompared images |

A component with `inBundle: false` is treated like this:

- `accept` reports it.
- `reject-different` judges it by its result, like any other component.
- `require-match` and `require-same` refuse the evidence, whatever its result is.

Without `--bundle` the field is absent, and `inBundle` plays no part.

An unknown value is refused, as for `legacyEvidence`. All but `accept` also refuse
evidence older than 1.3.0. The policy is decoded strictly, so an older `aicr`
refuses a policy with this field and does not ignore it.

## Measurements

A prototype of the comparison in both steps, older than the rules that came with
the review and without the parts listed below as not tested, read a kind cluster
without a GPU. The recipe was the `kind` training recipe of aicr v1.5.0, cut to
seven components and installed by hand with `helm upgrade --install` and the
values of the bundle. Each state was tested once.

**Every installed component at its pin, nothing changed.** nodewright-operator was
not installed.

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
| nfd: an upgrade to the pin failed | `not-readable` |
| nvidia-dra-driver-gpu: another version under another release name | `not-found` |
| k8s-ephemeral-storage-metrics: another version without Helm | `not-found` |

**An image changed in the bundle.** This is a separate test, on renders only and
not in a cluster. The seven charts were rendered with the recipe's values and with
the values of a bundle that aicr v1.5.0 wrote with `--deployer helm`, and the
images of the 12 containers in their workloads were compared. So were the 25
references in image fields of the renders, but not images that are passed as
arguments.

| `--set` at bundle time | Result of the comparison |
|---|---|
| nothing | equal for all 7 components |
| k8s-ephemeral-storage-metrics: another tag | `bundle-override` |
| k8s-ephemeral-storage-metrics: another registry host and path | `bundle-override` |
| k8s-ephemeral-storage-metrics: another registry host | only the host differs, so no `bundle-override` |
| gpu-operator: another driver version | `bundle-override`, seen only in the custom resource and not in a workload |

The driver was turned off in this recipe, and its version still stands in the
custom resource. To the unchanged bundle, `aicr` had added only tolerations and
one annotation. In five recipes for kind, EKS and AKS with 14 to 18 components,
the only images that `aicr mirror list` reported as left out were driver images.
After one run that was not timed, and with 8 renders at once, the renders took 1.7
s with one set of values and 2.5 s with both.

In the cluster states above, no component was called `same` wrongly. The rules of
the prototype had been corrected on the same states before, so this is not an
independent test. The prototype called `helm template` itself, with the bundle's
values, took step 1 from the output of `aicr upgrade-check`, and read one list of
all Pods. Not tested: reading workloads and ReplicaSets, leaving out Helm hooks,
completing image references, the Kubernetes version and the release name for the
render, the workload's own template, manifest files, init containers,
StatefulSets, digests, the time limits, Kustomize refs, Argo CD, Flux, OCI
versions with build metadata, `inBundle`, the comparison of catalogs, the
namespace rule and the other changes of the reader, the repository path of a
running image, the comparison of the two lists of discovery,
`bom.ExtractImageSetFromYAML` on the renders, the recipe's values against a
cluster, `DiscoverComponent` as the source, paged reads, the reasons that the
tables do not show, and a real GPU cluster.

**Rendering.** `aicr mirror list`, which uses the same discovery, took 3.8 s for
these 7 components, 5.7 s for the full `kind` recipe with 14, and 5.9 s for an EKS
GB300 recipe with 18. Without the helm binary, or without network, it exited 0
with a warning and no image for each of the 7 components.

## Alternatives considered

| Alternative | Why not |
|---|---|
| Fail validation or refuse to write evidence on drift | A cluster above the floor can be compatible. The reader of the evidence knows what it is used for |
| Compare image tags only | A tag does not name a chart version, and not every chart renders a workload |
| Expect the images of the bundle's values | `same` would then accept a tag that was changed in the bundle, and say nothing about it |
| Render a saved recipe with the values of another catalog | The images can differ for the same chart pin, so a correct install would be called `different` |
| A result for a component that was left out of the bundle | It would hide what the cluster still holds |
| Store the expected images in the bundle when it is built | It needs helm at bundle time for every user, and validation without a bundle would still have to render. It would help air-gapped clusters and can be added as a second source |
| Take the expected images from the manifest in the Helm release record | It shows what was applied and not what the pin renders. A changed tag in the values would look right. Argo CD has no such record |
| Raise the limits of `workload-images` | The list is part of the snapshot and of full evidence bundles, so both would grow with the cluster, and a larger cluster still passes any limit |
| Write `not-readable` when step 2 cannot decide | A policy would then refuse a healthy cluster only because more was compared |
| A validator Job for the comparison | It would be a check with a pass or a fail, and the Job knows neither the deployer nor the bundle |
| Run the comparison before the deadline of the run starts | A caller with a limit of 30 seconds could wait up to five minutes before validation starts. That would change what `WithValidationTimeout` is documented to do |
| Keep 75 minutes as the default with the comparison | The longest check would no longer fit when the comparison takes more than 55 seconds |
| A new predicate type | Released verifiers reject an unknown type. No field here decides currentness |

## Consequences

**Positive:**

- The case in #2977 is reported when the deployer is given, and the one install in
  the component's namespace has a record that the reader sees and that holds a
  version. The evidence names both versions when the recorded one passes the rule
  for publishing it.
- With `--bundle` and `--compare-images`, a tag, path or digest that the bundle's
  values change for a container of a rendered workload is never called `same`.
- Evidence that was produced without a comparison says so.
- Step 1 needs no new dependency.

**Negative:**

- For users who give neither a bundle nor a deployer, every result of a run that
  compares is `not-readable`, and the last line of the warning says so. So with
  the flags of today and no bundle, the case in #2977 still passes unseen.
- Everyone who already passes `--bundle` to a run that compares gets the read of
  the release records too. It is a list over the whole cluster, with a limit of
  two minutes for Helm and one minute for Argo CD. The run gets longer by that
  much at most, and with `--compare-images` by five minutes at most. An SDK caller
  who passes only `WithValidationBundle` gets no read. When the read reaches the
  limit and fails, every result is `not-readable` with `read-failed`.
- The user guide gives 70 minutes as the deadline for a Kubernetes Job that runs
  `aicr validate --phase deployment`. The embedded checks of that phase can take
  65m25s of it. Step 1 can take two of the 4m35s that are left, so less is left
  for the run's own setup. The five minutes of a run with `--compare-images` do
  not fit. The guide has to say that such a Job needs five minutes more.
- An SDK caller who compares in several calls and then emits evidence gets none
  when the results differ, for example because one call reached a limit, or when
  one of the calls did not compare.
- With a short deadline the comparison gets little time, so more results are
  `not-readable` or are not `same`. Each value of `versionDrift` but `accept` can
  then refuse the evidence.
- The caller needs more permissions: for Helm, to list Secrets and ConfigMaps in
  the whole cluster; for Argo CD, to list Applications, and Secrets in the whole
  cluster when an Application names its cluster by name; for step 2, to read Pods,
  ReplicaSets, Deployments, StatefulSets and DaemonSets. Without those for Helm or
  Argo CD, the result is `not-readable`. Without those for step 2, it is never
  `same`, and a reason says why. Validation goes on in all cases. The caller role
  that the user guide gives for a prepared ServiceAccount has none of these rights
  outside its namespace.
- Under Argo CD, a pinned component from a path source, every vendored chart
  included, is `not-readable` when it is found. `require-match` and `require-same`
  refuse it, and so does `reject-different` when no other component matched.
- The cluster is read once, at the start. A later change is missed, and a rollout
  that is still running at that time can be recorded as `different`.
- Step 2 reads every Pod in the namespaces concerned, so its time grows with them.
  When it reaches its limit on a large cluster, no component whose Pods were
  not read is `same`, and `require-same` refuses.
- Without access to the chart repository, as in an air-gapped cluster, step 2
  decides nothing for a component with a chart.
- A chart that renders differently offline than in the cluster can show as
  `different`. When the offline render leaves out a container, a changed image in
  it is not seen.
- Manifest files are always taken from the recipe. If the bundle was built with
  another text of such a file, an image changed there is not seen as an override,
  and a correct install of it can show as `different`.
- With `--bundle`, step 2 cannot compare the images of a component with `--dynamic`
  paths under Flux or `argocd-helm`. Step 1 does
  not need those values.
- After an upgrade of `aicr` that changed the built-in catalog, step 2 decides
  nothing for a recipe that was resolved before it, unless the recipe uses only an
  external catalog (`--external-only`). The same holds for a recipe that records
  no catalog. If an older release resolved it, resolving it again helps. That does
  not help for a catalog composed with `--with`, for one that the SDK reads from
  an OCI registry, or for a `--data` catalog that `aicr` cannot identify.
- With `--bundle`, step 2 renders twice for each component in the bundle that it
  compares.
- Without `--compare-images`, an image changed by hand is not seen. The evidence
  then says `compareImages: false`, and only `require-same` refuses it.
- A vendored chart that was installed from a bundle without the version stamp can
  be `different` under a deployer that installs through Helm, also when it is at
  its pin.
- `require-same` does not show that images started by an operator are the expected
  ones, such as the GPU driver. `uncomparedImages` counts those that discovery
  lists and a driver image whose full tag is not known. So 0 does not show that
  there are none.
- `require-same` can refuse a healthy cluster, for example because of a DaemonSet
  that selects no node, a component from Kustomize, or a workload that the bundle
  renames.
- `require-match` and `require-same` refuse the evidence of a run with `--bundle`
  and the original recipe when the bundle leaves out a pinned component on
  purpose. A recipe without that component avoids this.
- A component whose workloads run images from a private mirror named in the bundle
  can never be `same`, because they differ from the recipe's in host or path.
  `require-same` refuses it. A redirect in the container runtime of the nodes does
  not have this effect.
- A signer who validates without `--bundle`, or with the `recipe.yaml` inside the
  bundle, gives no sign that a component was left out of the bundle.
- The signed predicate shows the deployer when it is known, the results with their
  reasons, with `--bundle` also which pinned components the bundle leaves out, and
  the versions in a cluster's records that pass the publishing rule, also in a
  minimal bundle.

## Adoption plan

1. This ADR.
2. Step 1: the reader option, the place in the validator for the comparison,
   `WithValidationComparison` with its time limits, `--deployer`, the report field
   and the warning.
3. Predicate 1.3.0, the verifier checks and `versionDrift`, with all words of
   version 1, those of step 2 included. ADR-007 and ADR-034 get an "Amended by"
   banner.
4. Step 2: `--compare-images`, the Pod reader, the two renders and `same`. Until
   then `require-same` refuses all evidence with a pin.

Each change updates its docs in the same pull request.

## Open questions

None is left. The review answered seven:

1. Step 2 lists Pods itself.
2. Step 2 is opt-in. It does not depend on whether helm is on the `PATH`.
3. `versionDrift` keeps its three stricter values. `reject-different` does not
   pass when nothing was compared.
4. `record-matches` stays after step 2 exists.
5. There is no option to leave `recordedVersion` out.
6. Under `accept`, a `vocabulary` version that the verifier does not know does not
   refuse the evidence.
7. A component whose workloads run images from a private mirror named in the
   bundle is never `same`, because `same` means the recipe's own images. Such
   clusters can use `require-match`. If they also use `--compare-images` and the
   mirror changes the path, they need `--bundle` with a bundle that names the
   mirror. Otherwise a component that step 2 compares and whose workloads run such
   an image is `different`. Mapping mirrors can follow if someone needs it. The
   condition about the bundle and the new values under "Time limits" are the
   author's proposals.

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
