# ADR-035: CIS Kubernetes Benchmark Section 5 for Recipe Components

## Status

**Proposed** — 2026-12-18. Answers
[#4422](https://github.com/NVIDIA/aicr/issues/4422), under the CIS section 5
epic [#4203](https://github.com/NVIDIA/aicr/issues/4203).

## Decision Summary

AICR checks the components its recipes install against section 5 of the CIS
Kubernetes Benchmark, and publishes what it checked, what passed, and what
fails with the reason.

- **Scope.** Seven checks from section 5 (RBAC, service accounts and pod
  security), applied to every component a stock recipe can install. Sections
  1 to 4 belong to the cluster provider.
- **Two verifiers.** A render audit checks everything a recipe renders, on
  pull requests and without a cluster. A cluster audit runs the same checks
  on the clusters AICR's UAT lanes deploy, for what only a running cluster
  shows, such as the workloads an operator creates.
- **One record.** A generated coverage log says, for each component, whether
  it was audited, which checks its rendered objects pass and on which cloud
  services they fail, and whether it creates objects at run time that only
  the cluster audit can check. A register of exceptions lists
  each object that fails a check, with the reason it needs the access once
  one is written. Both are published on one page in the user docs.
- **Advisory first.** Both verifiers report without blocking. A project
  administrator makes each one enforcing once there is confidence in it.

## Context

### The benchmark and what AICR owns

The CIS Kubernetes Benchmark has five sections. Sections 1 to 4 cover the
control-plane components (API server, controller manager and scheduler),
etcd, control-plane configuration, and worker nodes (kubelet and kube-proxy).
On every platform AICR supports, the cluster provider owns those. Section 5
(Policies) covers RBAC, service accounts and pod security: properties of the
roles and workloads installed on the cluster, which for an AICR cluster
largely means the components a recipe installs. Section 5 is the part AICR is
responsible for.

Every section 5 check is Manual in the benchmark, so kube-bench, the common
scanner, reports a failure as a warning. kube-bench audits eleven of them
automatically. NVKE's scan, described below, found AICR's components failing
seven, and this design checks those seven.

### Why now

NVKE, NVIDIA's Kubernetes platform, qualifies hardware by installing an AICR
recipe and scanning the cluster with kube-bench. That scan, reported in
[#4203](https://github.com/NVIDIA/aicr/issues/4203), found AICR's components
failing seven checks. The epic's triage asked for two things: one page
listing each finding with the reason the component needs the access, so the
sub-issues can close by adding rows and NVKE's kube-bench README can link to
it; and a check that keeps fixed findings fixed, since nothing stops a chart
bump from bringing a wildcard rule back.

Two facts shape the design:

- **NVKE's scan covers one recipe.** AICR ships many. The goal is AICR's
  components, so findings in components that scan never installs count too;
  as NVKE put it on the epic, the check "covers the recipes and components
  NVKE's run does not install".
- **Much of what fails is invisible to a render.** Of the twelve privileged
  containers in NVKE's scan, ten belong to workloads the GPU Operator creates
  at run time. No chart renders a namespace's `default` service account;
  Kubernetes creates it with the namespace. Nothing in AICR checks a deployed
  cluster for section 5 today.

### What AICR answers for

AICR answers for what its recipes install and what the components it
installs do: the objects its charts and manifests render, the objects the
operators it installs create, and the changes the admission webhooks it
installs make to pods. A recipe that installs an operator which mutates pods
owns that mutation.

It does not answer for what anything else on a cluster does. A webhook,
policy engine or controller run by the cloud provider, the cluster owner or
another tool can change a pod too, and a cluster AICR does not provision can
hold any number of them. This design does not try to prove compliance on
such clusters. The cluster audit runs on the clusters AICR's UAT lanes
provision, where the only other parties are the cloud provider's own
components, and it separates their changes from AICR's as section 3 of the
decision describes.

## Goals and Non-Goals

**Goals**

- Check every component a stock recipe can install, and say which were
  checked and passed, not only which failed.
- Keep one list of the objects that fail, with reasons.
- Tell a pull request that adds a rendered failure, or fixes one without
  removing its row.
- Check what only a running cluster shows, on a schedule.
- State plainly what is not checked.

**Non-goals**

- **Sections 1 to 4.** NodeWright customizations can change node settings
  that section 4 covers; that is left for a later decision.
- **The other four checks kube-bench audits.** 5.1.1 (bindings to
  `cluster-admin`) and 5.2.6 (privilege escalation) can be judged from a
  render and could be added to both verifiers later. 5.1.2 and 5.1.4 ask what
  any authenticated user can do across the cluster, which no single
  component decides.
- **Other parties' changes, and other clusters.** What a cloud provider,
  cluster owner or other tool changes on a cluster, and the compliance of
  clusters AICR does not provision. A user scanning their own cluster can
  find failures this design does not, and the page says so.
- **Proving that a cluster is compliant.** Both verifiers cover seven of
  section 5's checks, on the recipes and clusters described below.
- **Fixing the findings.** The epic's sub-issues do that, component by
  component.
- **Deciding who approves an exception.** A reason records why the access is
  needed, not that anyone has signed off on it.

## Options

**A. Scan a cluster on every pull request.** Run kube-bench or an equivalent
against a deployed recipe for each change. It sees everything, but needs a
cluster per recipe per pull request.

**B. Hand-maintained page only.** Write the page by hand and rely on review.
Cheap, but nothing notices when a chart bump changes what it should say, and
it cannot show what was checked.

**C. Admission policy.** Ship Gatekeeper or Kyverno policies that reject the
failing objects. It enforces on the cluster, not on the pull request, and
every legitimate exception would need a policy exemption.

**D. Render audit only.** Render each recipe offline, as `tools/bom` and
`tools/crd-inventory` already do, and check what renders. It runs on every
pull request without a cluster, but operator-created workloads are never
checked.

**E. Render audit on pull requests, cluster audit on a schedule (chosen).**
Option D for everything a render contains, plus the same checks run against
the clusters the UAT lanes already deploy. It needs no new cluster and leaves
the least unchecked, though cluster coverage is limited to the recipes the
lanes deploy, and the decision lists what each verifier does not see.

[ADR-019](019-k8s-aibom-runtime-inventory.md) reviewed rendered manifests for
RBAC and pod security when k8s-aibom was added to the registry (its Decision
6). This applies the same kind of review to every component, on every change,
and adds a check of the running result.

## Decision

### 1. The checks

| Check | An object fails when | Judged by |
|---|---|---|
| 5.1.3 | A Role or ClusterRole has `*` in the `apiGroups`, `resources`, `verbs` or `nonResourceURLs` of a rule | Both |
| 5.1.5 | A workload names no service account, or names `default` | Both |
| 5.1.5 | A namespace's `default` service account does not turn token mounting off | Cluster audit |
| 5.1.6 | A workload is given a token that can call the Kubernetes API, as listed below | Both |
| 5.2.2 | A container, init container or ephemeral container is privileged | Both |
| 5.2.3 | A workload uses the host PID namespace | Both |
| 5.2.4 | A workload uses the host IPC namespace | Both |
| 5.2.5 | A workload uses the host network namespace | Both |

Both verifiers use the same code, and judge each object only by the rules
this section gives. Anything those rules do not describe is not checked: the
lists below of what each verifier does not see name the cases most likely to
matter, not every one. An object whose result depends on something the
verifier cannot see, such as a Secret the render does not contain, is not
judged for that check rather than passed. This section sets what each check
means; the exact rules that implement it, and the tests that pin them, live
with `tools/cis-audit` and its contributor guide. The numbers are those of CIS Kubernetes Benchmark
1.12, which kube-bench v0.17.0 runs as `cis-2.0`. The main
differences from kube-bench:

- **5.1.6** asks whether a container can read a service account token that
  can call the Kubernetes API, through Kubernetes' token mechanisms:
  automatic mounting (the pod's `automountServiceAccountToken` if set,
  otherwise its service account's), a projected token volume, or a Secret of
  type `kubernetes.io/service-account-token` that a container mounts or reads
  into its environment. A token a pod declares but no container reads does
  not count, and neither does a projected token for another audience, such as
  the one EKS injects for AWS credentials, which cannot call the Kubernetes
  API.

  The render audit judges a token Secret when the Secret is in the render. A
  Secret it cannot see, such as one another controller creates, leaves the
  workload not judged for 5.1.6 in the render; the cluster audit reads the
  Secret's type on the cluster. Neither audit sees a token that reaches a
  workload another way: one it requests from the API at run time, which its
  RBAC grants (`create` on `serviceaccounts/token`); one copied into an
  ordinary Secret; a projected token that names an API audience explicitly,
  since the audiences an API server accepts are set per cluster; or
  credentials reachable through a host path, such as the kubelet's
  directory.

  kube-bench checks only the first way, and judges it by the two fields
  separately, so it also flags a pod that turns mounting off while its
  service account leaves the field unset, although no token is mounted. On
  [#4206](https://github.com/NVIDIA/aicr/issues/4206) the maintainers and
  NVKE agreed to record such workloads as compliant with a note about the
  scanner, so they pass here. NVKE's scan will still report them.
- **5.1.5** also flags a workload that runs as `default`, which the benchmark's
  title ("default service accounts are not actively used") covers but
  kube-bench's audit does not check.
- **5.1.3** looks for `*` in the four fields that grant access. kube-bench
  looks for a list that is exactly `["*"]` in any field. Neither counts a
  subresource pattern such as `pods/*`.

### 2. The render audit

`tools/cis-audit` renders every enabled component of every recipe in the
catalog, once for each value of the recipe's configuration profile
([ADR-015](015-recipe-configuration-profiles.md)). That includes the recipes
that are not leaves, which a query resolves to when it leaves a criterion
open. A leaf can turn off what its parent enables, so a parent can install
something none of its leaves does. Each recipe is audited as it resolves.

It stops with an error, instead of passing, when it meets something it cannot
judge: a workload with no pod spec, an audited field that is not a boolean, a
built-in kind it does not know, or an enabled component it cannot render,
such as a Kustomize component. So every component a stock recipe installs is
judged, and the only components the record lists as not judged are those no
stock recipe installs.

It does not judge the following, and the record says so:

- **Custom resources.** A `ClusterPolicy` or a `Prometheus` object is an
  instruction to an operator. What the operator builds from it is left to the
  cluster audit.
- **Namespaces' `default` service accounts**, which no chart renders.
- **Helm test hooks**, which an install does not create.
- **What the recipe's own objects become on the cluster.** A ClusterRole with
  an `aggregationRule` renders with no rules and is filled in from the
  ClusterRoles the recipe labels for it, and a chart can render differently
  when it can see the cluster, for example when it creates OpenShift
  security-context RBAC only where that API exists. The cluster audit sees
  the result.
- **Objects the `aicr` CLI creates itself**, such as the validator Jobs and
  the snapshot agent, which are not part of a bundle, and **the readiness
  gate** that `aicr bundle --readiness-hooks` adds, which is not part of a
  default bundle. Checking these from the code that builds them is left to a
  follow-up.

The merge gate runs it on pull requests that change its inputs and on every
push to `main`.

### 3. The cluster audit

The cluster audit runs the same checks against a deployed recipe, as a step
in the UAT lanes. Those lanes already deploy recipes on EKS, GKE, AKS and Kind
on a nightly schedule, with the stack converged and credentials that can
install it, so the audit needs no cluster of its own.

- **When.** After the lane's readiness step (`aicr validate --phase
  deployment`) passes, so operators have created their workloads, and before
  any step that changes node state. It runs only in lanes that build AICR
  from `main`. A lane that installs a released version checks out `main`'s
  record, which describes a different stack.
- **What it reads.** Every workload, Role, ClusterRole and ServiceAccount it
  can attribute to one of the deployed recipe's components, and the `default`
  service account of each namespace only those components use. It judges
  the running Pods as well as the workloads that own them, so a change an
  admission webhook made is seen. It reads a Secret a Pod uses only to learn
  its type, and records nothing else from it. An object is
  attributed by the marker its deployer writes, the
  `meta.helm.sh/release-name` annotation for the Helm-based deployers or
  `argocd.argoproj.io/tracking-id` for Argo CD, as `pkg/inventory` already
  does, or through its owner references to an object that has one. That is
  how a DaemonSet the GPU Operator creates traces back to the operator's
  `ClusterPolicy`.
  A namespace's `default` service account is attributed to the components
  installed into that namespace, and a row for it may sit with any of them.
  A component installed into `kube-system` therefore does not bring the cloud
  provider's own objects with it. An object in a namespace only the recipe's
  components use, which cannot be attributed, is reported as unattributed.
- **Whose change a failure is.** A failure a Pod has but its workload's
  pod template does not was made at admission. The audit lists the cluster's
  mutating webhooks whose rules match that Pod, attributed like any other
  object; a webhook whose match the audit cannot evaluate, such as one with
  CEL match conditions, counts as matching.
  - If every matching webhook belongs to one recipe component, the failure is
    that component's, even when the Pod belongs to another, and is matched
    against that component's rows.
  - If none belongs to a recipe component, another party made the change,
    such as the cloud provider's own webhook. It is reported as such but is
    not a finding.
  - If webhooks of different owners match, the audit cannot tell which made
    the change. It reports the failure as unresolved, naming the webhooks,
    and matches it against no component's rows. A contributor works out the
    cause from the report.
- **What it compares.** Each failure it finds is matched against the record,
  as section 4 describes.
- **What it reports.** A findings file uploaded with the lane's artifacts, and
  a summary on the run, each naming the cloud service and recipe the lane
  deployed. While advisory it does not fail the step.

Its coverage is the recipes the UAT lanes deploy. No lane runs GB200 or NVKE
today, so some of what NVKE's scan reports will not be checked until one does.
It also does not see, and does not report:

- an object with no deployer marker and no owner reference that leads to one,
  outside the namespaces only the recipe's components use, such as a
  ClusterRole an operator creates without an owner reference;
- under the Helm-based deployers, a Helm hook, which Helm writes no release
  name onto;
- objects in a namespace other components share, such as `kube-system`,
  unless they can be attributed, and the `default` service account of such a
  namespace.

AICR's own validator Jobs and snapshot agent run in `aicr-validation`, outside
the recipe's namespaces, and are deleted or expire after they finish, so the
cluster audit does not cover them either.

### 4. The record

#### Coverage

The render audit writes a coverage log, `recipes/cis-coverage.yaml`. It has
one entry for every component in the registry:

- whether any stock recipe installs it;
- whether the render audit judged it, or why not;
- for each check, whether any rendered object is in scope for it, the number
  of distinct rendered objects (by kind and name) that fail, and the cloud
  services (`service` in the recipe criteria, `any` for a recipe that names
  none) whose recipes render them failing;
- whether it creates objects at run time, which the render cannot show: it
  renders custom resources; its rendered RBAC lets it create pods or
  workloads, or grants `bind`, `escalate` or `impersonate`, which can lead to
  that; or it binds a ClusterRole whose rules the render cannot read, because
  the render does not contain it (such as `cluster-admin`, `admin` or `edit`)
  or it is filled in by aggregation. The log names the custom-resource
  kinds;
- whether it installs a mutating admission webhook, whose changes only the
  cluster audit sees.

A recipe's cloud service is the dimension where the same component most often
differs: a value one service's overlay sets can make a container privileged
on that service only. The log records services, not recipe names or counts of
recipes, so adding a recipe changes it only where a component's coverage
changes.

A component passes a check in the log when it renders at least one object in
scope for that check, none of them fail it, and none were left not judged.
One with an object not judged shows that, not a pass. One that renders nothing in
scope, such as a chart of only CRDs, shows as having nothing to check, not as
passing. A pass says nothing about the objects it creates at run time. For a
component that creates them, the page says its run-time objects are not
checked by the render audit, lists its rows found by a cluster scan, and
links to the cluster audit's latest reports. The log is committed, and
the render audit reports it stale when a render no longer matches, as
`tools/crd-inventory` does for its inventories. While the render audit is
advisory, a stale log can merge; the next run reports it, and
`make cis-audit` regenerates it.

The log is a plain YAML file with no `aicr.run` `apiVersion`, so the recipe
loader, which skips unmarked files when it walks a `--data` directory, never
reads it as recipe data. It sits under `recipes/` so that it falls under the
same CODEOWNERS rule as the components it describes.

The log is what lets the page say that a component's rendered objects were
checked and passed. A component with no exceptions is otherwise
indistinguishable from one nobody checked. The cluster audit's results are
per run, so the page links to the latest reports instead of committing them.

#### Exceptions

Each object that fails a check is a row in its component's
`recipes/components/<name>/cis-exceptions.yaml`, with a reason, the issue that
tracks it, or both. Keeping the rows per component puts each finding next to
the values and manifests that cause it, so a pull request that changes a
component changes its findings in the same directory.

A row is one of two kinds:

- **Found by the render.** The default. The render audit checks these in
  both directions: a rendered failure with no row, or a row whose object no
  longer fails, is a problem. A row names an object by kind and name, and
  covers it in every recipe and namespace that installs it.
- **Found by a cluster scan** (`foundBy: cluster-scan`). Objects that fail
  only on a running cluster: those a render does not contain, such as
  operator-created workloads and namespaces' `default` service accounts, and
  rendered objects that fail only once the cluster fills them in, such as a
  ClusterRole built by aggregation. A row can also name a namespace,
  since the `default` service accounts differ only by namespace. The cluster
  audit checks these.

A cluster-scan row never excuses a rendered failure. If a chart starts to
render an object that fails a check, and its row is marked as found by a
cluster scan, the render audit fails until the row is marked as rendered. A
hand-written row cannot hide a regression the render audit could see.

The cluster audit matches each failure it finds against both kinds of row,
and reports a failure no row lists. A failure is matched against the rows of
the component it is attributed to: the object's own component, or for a
change made at admission, the component whose webhook made it. A rendered row
therefore cannot excuse another component's object of the same kind and
name.

For each cluster-scan row of a component the lane deploys, the cluster audit
reports whether the object failed, passed or was not created on that lane.
Because a component can differ by cloud service, one lane showing an object
passing does not make its row stale. Each cluster-scan row records where its
failure was found, such as a cloud service and recipe, or NVKE's scan of a
release. A contributor removes a row only once that configuration shows the
object passing, whether in a lane or in the scan that reported it. A row
whose configuration no lane runs stays until that evidence exists.

The render audit's work seeds the rendered rows. No cluster-scan rows are
seeded. Contributors add them in pull requests, with a reason or the issue
that tracks them: first from the sub-issues, which carry NVKE's scan results,
and later from the cluster audit's reports.

A row with a reason shows as **Reason documented**; one without shows as
**No reason yet**, with its tracking issue. The record does not say
"accepted": several sub-issues expect review by the security team, and that
process is not decided here. Who reviews a reason can be added later without
changing the record.

#### The page

`make cis-docs` generates `docs/user/cis-benchmark.md`, "CIS Benchmark
Section 5", from the coverage log and the exceptions files: what is checked
and how, the coverage table, the exceptions by check, what is not checked,
and a link to the cluster audit's latest reports. It is published in the
user docs from the start, although no row has a reason yet; it says what each
status means.

The coverage log and the exceptions files are under `recipes/**`, which
CODEOWNERS already assigns to maintainers. A change to a verifier can hide a
finding as easily as a new row can, so `tools/cis-audit/**` and the generated
page also need maintainer review.

### 5. Advisory first

Each verifier starts as advisory: the render audit runs in the merge gate but
is left out of the jobs the gate requires, and the cluster audit reports
without failing its step. The advisory period is for confirming that each
works and seeing what it catches or misses. A project administrator makes
each one enforcing once there is confidence in it: the render audit by adding
its job to the gate's list, the cluster audit by letting its step fail, once
the UAT dashboard classifies that step's failures.

### 6. Departures from #4422

Three points differ from the wording of #4422 and the epic's triage:

- **The allowlist.** The triage described "a check ... with the exception
  page as its allowlist", and #4422 has the check read its allowlist from the
  page. The verifiers read the per-component files instead, and the page is
  generated from them, so the page is still the list people read and cannot
  drift from what is enforced. Parsing a hand-edited page for a gate would be
  fragile.
- **"Accepted".** The triage and #4422 describe the page as listing accepted
  findings. It lists every finding, with a status that says whether a reason
  has been written; see [the record](#4-the-record).
- **5.1.6.** #4422 says the check judges 5.1.6 as kube-bench does; see
  [the checks](#1-the-checks).

#4422 also asked whether operator-created workloads could be covered from the
operators' own manifests. The cluster audit covers them from the running
cluster instead, which shows what the operator actually created.

## Consequences

- **A new obligation on contributors.** A pin bump, a values change, a new
  component or a change to which components a recipe enables can change the
  coverage log and the findings. While the render audit is advisory, the pull
  request shows it; once it is required, both have to match.
- **The page lists findings before they have reasons.** At the time of writing
  every row is "No reason yet". The page says what that means.
- **The page and kube-bench differ** on 5.1.6, 5.1.5 and 5.1.3, as section 1
  describes.
- **A pass covers rendered objects only.** For a component that creates
  objects at run time, the page cannot say they pass until the cluster audit
  has checked them, and says so.
- **Both verifiers have blind spots.** Sections 2 and 3 list what each does
  not see. An object in both lists, such as a ClusterRole an operator creates
  without an owner reference, is checked by neither.
- **Identity is by kind and name.** A row does not record the object's
  content, so a ClusterRole with a documented reason keeps it if a bump widens
  its rules under the same name. The contributor guide asks whoever bumps a
  chart to check that the reason still holds.
- **Cluster coverage follows the UAT lanes.** Rows for components no lane
  deploys are unverified, and a regression in an operator-created workload
  shows up the night after it merges, not on the pull request.
- **CI cost.** One more merge-gate job that pulls every pinned chart, on pull
  requests that touch recipes, components or the code the render audit builds
  from, and on every push to `main`; and one more step in each UAT lane.

## Adoption plan

1. This ADR, on its own.
2. A small preparatory change: a test helper shared with `tools/crd-inventory`
   that checks a merge-gate path filter covers what a tool builds from.
3. The render audit, the coverage log, the exceptions files seeded with every
   current rendered finding, the generated page, the contributor guide, and
   the advisory merge-gate job.
4. Once this ADR merges, the tracking work moves to the sub-issues. Each
   seeded row points at the per-check sub-issue for its check
   ([#4205](https://github.com/NVIDIA/aicr/issues/4205) to
   [#4210](https://github.com/NVIDIA/aicr/issues/4210)), whatever component it
   is in. For 5.1.3,
   [#4290](https://github.com/NVIDIA/aicr/issues/4290) covers only
   kube-prometheus-stack, so the wildcard findings in other components get one
   new sub-issue. The sub-issues add reasons, fixes and cluster-scan rows.
5. The cluster audit as an advisory UAT step, under its own sub-issue.
6. A project administrator makes each verifier enforcing once there is
   confidence in it.
7. Follow-up, under the epic: checking the objects AICR itself creates, the
   validator Jobs, the snapshot agent and the readiness gate, from the code
   that builds them.
