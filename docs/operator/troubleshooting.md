# Troubleshooting

Runbooks by symptom. Each one starts from what the runtime reports, so begin
with its conditions:

```shell
kubectl get clusterruntime cluster \
  -o jsonpath='{range .status.conditions[*]}{.type}{"\t"}{.status}{"\t"}{.reason}{"\t"}{.message}{"\n"}{end}'
kubectl describe clusterruntime cluster   # adds the Events
```

`Stalled=True` means progress needs you, and its reason picks the runbook. A
`Resolved=False` reason other than `Resolving` stalls the runtime with the same
reason and message.

| Reason | Runbook |
| --- | --- |
| `NodeGroupEmpty`, `PlacementOverlap`, `AcceleratedGroupHeterogeneous`, `SnapshotIncomplete`, `CriteriaConflict` | [Discovery](#discovery) |
| `OverridePathUnknown`, `InvalidOverride`, `InvalidPlacement`, `NamespaceNotAllowed`, `ChartSourceUnsupported`, `ContentTooLarge`, `Conflict`; `InvalidRequest` with `chart of release` in the `Resolved` message | [Render and registry content](#render-and-registry-content) |
| `AICRInvalidRequest`, `AICRNotFound`, `AICRUnauthorized`, `AICRInternal`, `AICRTimeout` | [AICR Job failures](#aicr-job-failures) |
| `retrying after a transient failure` or `[SERVICE_UNAVAILABLE]` in the `Resolved` message, `RegistryCredentialsUnavailable`, `Unauthorized` on `Resolved`, `RegistryCredentialsStale` | [Registry and credential outages](#registry-and-credential-outages) |
| `AICRVersionMismatch`, `AICRArtifactUnsupported` | [AICR version mismatch](#aicr-version-mismatch) |
| `EngineMissing`, `ProjectMissing`; `Unauthorized` on `EngineAvailable` | [Argo CD not available](#argo-cd-not-available) |
| `AwaitingApproval`, `AwaitingAcknowledgement` | [Waiting for approval](#waiting-for-approval) |
| `TransitionBlocked` | [Transition blocked](#transition-blocked) |
| `ForeignObject` | [Application name taken](#application-name-taken) |
| `InventoryDrift`, `StepUnknown`, `MovedReleaseMissing`, `EngineSuspensionRefused` | [Rollout stalled](#rollout-stalled) |
| `RolloutFailed`, `RolloutExpired`, `RolloutRevoked`; `ForeignObject` on `Ready` | [Rollout failed, expired or revoked](#rollout-failed-expired-or-revoked) |
| `ValidationUnavailable` | [Validation](#validation) |
| `PlanUnreadable`, `PlanMissing`, `PlanOfAnotherRuntime`, `PlanWithoutRecipe`, `NotFound` | [Unreadable or missing plans](#unreadable-or-missing-plans) |
| `RemovalFailed`, or a runtime that stays `Terminating` | [Stuck finalizers](#stuck-finalizers) |
| `OrphanedObjectsPresent`, `AdoptionBlocked` | [Orphaned objects and re-adoption](#orphaned-objects-and-re-adoption) |

Nothing the operator refuses is written to Argo CD: a stalled resolution,
version mismatch, blocked transition or unreadable plan leaves the running
stack as it is.

## Discovery

The resolver checks the node groups and AICR's snapshot before it renders.

| Reason | Cause | Fix |
| --- | --- | --- |
| `NodeGroupEmpty` | No node matches `spec.placement.system` or `.accelerated` | Correct the selector, or label the nodes |
| `PlacementOverlap` | Nodes match both selectors; the message lists them | Make the selectors disjoint |
| `AcceleratedGroupHeterogeneous` | The accelerated nodes differ, or AICR sampled more than one GPU product. A node whose container runtime is restarting (`containerd://Unknown`) is not counted | One runtime manages one homogeneous profile; narrow the accelerated selector |
| `SnapshotIncomplete` | AICR measured no service, accelerator or OS; before the GPU stack is installed the accelerator is often unmeasured | Declare the missing dimension in `spec.criteria` |
| `CriteriaConflict` | The snapshot disagrees with `spec.criteria`, or with the criteria of the active plan. A snapshot that reads `mistral` confirms a plan resolved as `metal3` (see [below](#a-metal3-runtime-on-a-mistral-cluster)) | Correct `spec.criteria`, or find out why the cluster changed |

The latest snapshot is a ConfigMap in the operator namespace
(`status.discovery.snapshot.configMap`). Once the cause is fixed, the next
resolution picks it up; to re-run discovery now, request a snapshot:

```shell
kubectl annotate clusterruntime cluster operator.aicr.run/resnapshot="$(date +%s)" --overwrite
```

### A Metal3 runtime on a Mistral cluster

AICR releases before the `mistral` service read a Mistral Compute cluster as
`service: metal3`. A runtime whose active plan was resolved that way now gets
a snapshot that reads `mistral`. The operator accepts that as the same
cluster and resolves a new plan for `mistral`, which selects the Mistral GB300
recipe and its `gpuStack` profile. Any other change of service is still a
`CriteriaConflict`, and so is declaring `service: metal3` in `spec.criteria`
on such a cluster: remove that declaration.

Decide the `gpuStack` value before you upgrade the operator:

- **AICR installed the GPU Operator** (the cluster was created without
  Mistral's GPU Operator option). Label its `ClusterPolicy` and select
  `operator-managed`, so the new plan keeps the GPU Operator:

  ```shell
  kubectl label clusterpolicies.nvidia.com --all aicr.run/installed-by=aicr
  kubectl patch clusterruntime cluster --type merge \
    -p '{"spec":{"profile":"gpuStack=operator-managed"}}'
  ```

- **Mistral installed the GPU Operator.** Leave `spec.profile` empty. The
  default, `mistral-managed`, expects it.

Without the label, an AICR-installed GPU Operator reads as Mistral's. The new
plan then resolves as `mistral-managed`, which contains no GPU Operator, and
its rollout proposes a `Remove` step for it. That step needs approval: do not
approve it unless Mistral's GPU Operator is installed. See
[GPU Operator installs that read foreign](../integrator/mistral-gb300-setup.md#gpu-operator-installs-that-read-foreign).

## Render and registry content

| Reason | Cause | Fix |
| --- | --- | --- |
| `OverridePathUnknown` | An override names a path absent from the base render and the chart's defaults, often a typo | Fix the path, or set `additive: true` on the override if the path is new on purpose |
| `InvalidOverride` | The override cannot be passed to AICR as a value | Fix the override's `value` |
| `InvalidPlacement` | A toleration cannot be passed to AICR | Fix `spec.placement` |
| `NamespaceNotAllowed` | The recipe renders a release into a namespace missing from the chart's `namespaces.components`; the message names each release | Add the namespace to `namespaces.components` with its Pod Security level and `helm upgrade` |
| `ChartSourceUnsupported` | A bundle release names no chart the operator can serve | A recipe the operator does not support yet; report it |
| `ContentTooLarge` | A values or recipe document exceeds a ConfigMap (1 MiB) | Reduce the overrides |
| `InvalidRequest` with `chart of release <name>` in the message | The named release's chart cannot be read: it is not a gzip tar archive, its values do not parse, or it exceeds one of the operator's read limits. The largest is 64 MiB decompressed or 4,096 files and directories over the operator's two reads of a component's chart, for its CRDs and its default values, packaged subcharts included | A recipe the operator does not support yet; report it with the release name |
| `Conflict` | A chart tag in your registry already holds different bytes, or an upstream archive does not match its index digest | Upstream content changed after it was mirrored, or the registry was modified. Find out which before deleting the tag; the operator never overwrites it |

Fixing the runtime's `spec` starts a new resolution.

## AICR Job failures

Every AICR command runs as a Job: snapshots in `aicr-discovery`, recipe,
render and assessment in `aicr-jobs`, validation in `aicr-validation`. The
condition message carries AICR's exit code and the end of its error output:

```shell
kubectl get jobs -n aicr-jobs -L operator.aicr.run/stage,operator.aicr.run/input
kubectl logs -n aicr-jobs "job/<job>"
```

| Exit | Reason | Handling |
| --- | --- | --- |
| 2 | `AICRInvalidRequest` | Not retried; AICR refused the input (an unsupported OS, a recipe constraint). Change the input |
| 3 | `AICRNotFound` | Not retried; usually no recipe matches the criteria |
| 4 | `AICRUnauthorized` | Retried after a backoff, three runs in all, then stalled; usually registry permissions for a pushing Job, or a ServiceAccount recreated moments before. While it waits, the message reads `retrying after an authorization failure` |
| 5, 6, 7, 9 | none: `Resolving`, `retrying after a transient failure` | Retried with backoff from 10 seconds to 5 minutes, without a bound |
| 1, 8, other | `AICRInternal` | Three runs for the same input, then stalled |
| none (deadline, a pod that never started) | `AICRTimeout` | Three runs for the same input, then stalled. A pod evicted by a drain or node repair is replaced within the run and spends nothing. The message keeps the last reason the pod was not running (`last: Job <name> is not scheduled: …`) |
| none (`InvalidImageName`, `CreateContainerConfigError`) | `AICRInvalidRequest` | Not retried: the cluster can never start the container as configured. Fix the AICR image reference or the missing configuration, then request a snapshot |

Deployment validation is stricter: it is run at most three times, and only
after exits 5, 6, 7 or 9. Any other failed run ends the rollout
([Validation](#validation)).

While a run waits, the runtime's message names its Job and why its pod is
not running, instead of `AICR Jobs are running`:
`Job <name> is not scheduled: 0/9 nodes are available: …` (taints, node
selectors, capacity), `Job <name>: ImagePullBackOff: …` (registry access to
the AICR image), or `Job <name> has no pod` (a quota or Pod Security refusal;
`kubectl describe job <name>` shows it). AICR Jobs carry no node selector or tolerations unless
the chart's `aicr.jobs.nodeSelector` and `aicr.jobs.tolerations` give them, so
on a cluster whose nodes are all tainted, set those values.

Each failed run is a Warning Event `AICRRunFailed` on the runtime
(`kubectl describe clusterruntime cluster`). A stage that stalls keeps its
failed Jobs, with their pods' logs, for seven days instead of 24 hours, so
the record and the three-run bound outlive the usual TTL. A stalled stage is
not run again for the same inputs. After fixing a cause
outside the runtime (registry permissions, node capacity), request a snapshot
as above: each snapshot is new, so the snapshot, recipe and render stages run
again. The assessment (`upgrade-check`) is keyed on the two plans' recipes
instead; to run a stalled one again, delete its failed `aicr-assessment-*`
Jobs in `aicr-jobs`.

A successful Job is deleted once its output is read. A failed one stays, with
its pod and logs, until the inputs change or its TTL ends: 24 hours, or seven
days once its stage stalls.

## Registry and credential outages

**Registry unreachable.** Retried with backoff, and resolution resumes by
itself when the registry returns. What the runtime shows depends on who hit
it:

- an AICR Job (exit 6): the `Resolved` message reads
  `retrying after a transient failure: aicr <stage> exited 6: …`. The status stays `True` with
  the earlier plan while resolution only re-runs for changed inputs, and is
  `False` with `Resolving` after a `spec` change;
- the operator's own mirroring or pulls: `Resolved=False` with `Resolving` and
  the error, `[SERVICE_UNAVAILABLE] …`.

The active plan and the running stack are unaffected, but Argo CD cannot fetch
charts for new comparisons until the registry returns.

With the in-cluster registry, check its pod and volume:
`kubectl -n aicr-system get pods -l app.kubernetes.io/name=aicr-registry` and
`kubectl -n aicr-system get pvc aicr-registry`. A pod `Pending` on an unbound
volume means no StorageClass serves it: set a default StorageClass, or
`registry.inCluster.storage.storageClassName`. Pushes that fail once the volume
is full need a larger `registry.inCluster.storage.size`, which a StorageClass
that allows expansion applies in place; nothing is ever deleted from the
registry.

**Upstream chart repository unreachable.** A chart that the candidate or
active plan already mirrored, at the same version, from the same upstream and
into the same `registry.repository`, is reused from your registry with no
upstream request, so a re-resolution that pins the same charts rides out the
outage. A chart not mirrored before, or one your registry no longer holds
(its tag or a blob is gone), is mirrored from upstream, so it is retried like
a registry outage, with `[SERVICE_UNAVAILABLE] fetch …` on `Resolved`. After
`registry.repository` changes, every chart is mirrored from upstream again.

**`Unauthorized`** (`Resolved=False`, stalled). The registry refused the
operator's own push or pull (HTTP 401 or 403). Check the identity's policy and
the repository prefix in `registry.repository` ([installing on
EKS](eks-installation.md#2-the-operators-aws-identity)), then request a
snapshot to resolve again.

**`RegistryCredentialsUnavailable`** (`Resolved=False`). The operator could not
get registry credentials:

- `aws`: minting an ECR token failed. Check the operator's AWS identity: the
  EKS Pod Identity association or the IRSA annotation
  (`operator.serviceAccountAnnotations`), and the role's policy
  ([installing on EKS](eks-installation.md)).
- `static`: the docker config Secret `registry.auth.staticSecretRef` is missing
  or unreadable in the operator namespace. Recreate it there, and in the Job
  and validation namespaces.
- In-cluster registry: the chart's Secret `aicr-registry-auth` is missing in
  the operator namespace. `helm upgrade` with the same values recreates it
  from the kept login.

Resolution resumes once credentials work.

**`RegistryCredentialsStale`** (`EngineAvailable=False`, `aws` only). Argo CD's
`repo-creds` Secret holds a token that expires within 75 minutes, or none. The
operator refreshes it at start and every 6 hours; after a failed refresh it
retries with backoff from 10 seconds to 5 minutes, logging each failure. No new
rollout or step starts while it is stale. Fix the AWS identity; the next retry,
within 5 minutes, refreshes it. To refresh at once, restart the operator:

```shell
kubectl -n aicr-system rollout restart deployment/aicr-operator
kubectl -n argocd get secret aicr-registry \
  -o jsonpath='{.metadata.annotations.operator\.aicr\.run/token-expires-at}'
```

`aicr_operator_registry_token_expiry_timestamp_seconds` shows the same expiry
as a Unix time. Once a token has expired, Argo CD reports `ComparisonError` on
the Applications; running workloads are unaffected, and comparisons recover
after the refresh.

**Minting a new ECR token fails while the current one is valid** (`aws`
only). The operator keeps using its current token for its own registry calls
and pushing Jobs until it has 75 minutes left, enough for the longest pushing
Job (deployment validation: 70 minutes plus its termination grace), and Argo
CD keeps the token in `repo-creds`. `EngineAvailable` stays `True`, and its
message says when minting started to fail and why.
`aicr_operator_registry_token_mint_failures_total` counts each failure, and
the refresh timestamp stays at the last success. Fix the AWS identity as
above. Once the token is within 75 minutes of expiry, this turns into
`RegistryCredentialsStale`.

An operator that restarts or takes over leadership during the outage holds no
token of its own. Its registry calls and pushing Jobs fail with
`RegistryCredentialsUnavailable` until a mint succeeds. Argo CD keeps using
the token in `repo-creds` only until it expires. The `EngineAvailable` message
says the operator holds no token it can use, and within 75 minutes of the
token's expiry this turns into `RegistryCredentialsStale`.

## AICR version mismatch

| Reason | Cause | Fix |
| --- | --- | --- |
| `AICRVersionMismatch` | `aicr.version` is outside `>=1.3.0, <2.0.0`, or the AICR image reports a different version than `aicr.version` | Set `aicr.version` and `aicr.image` to the same release in one `helm upgrade`. To run a prerelease, also set `aicr.allowPrerelease: true` |
| `AICRArtifactUnsupported` | AICR produced output the operator cannot parse: an unknown `apiVersion` or a missing required field | Use a supported AICR release ([support policy](support.md)); report it if it is one |

Some `aicr.version` values set no condition. The chart fails to render with
them, and an operator given one directly exits at startup.
[Installation values](api.md#installation-values) lists them.

## Argo CD not available

| Reason (`EngineAvailable=False`) | Cause | Fix |
| --- | --- | --- |
| `EngineMissing` | The Argo CD `Application` CRD is not served | Install Argo CD; the operator checks every 30 seconds and starts watching once it is |
| `ProjectMissing` | The `aicr` AppProject does not exist | `helm upgrade` the operator chart to recreate it |
| `Unauthorized` | The operator may not read the AppProject, the Argo CD CRDs or the `repo-creds` Secret, as after an RBAC change | `helm upgrade` the operator chart to restore its RBAC |

Nothing is written to Argo CD while the engine is unavailable. See
[Argo CD](argocd.md).

## Waiting for approval

`Stalled=True` with `AwaitingAcknowledgement` means a `manual` release is
applied and its record has steps after its `apply` step: do them
(`kubectl aicr describe` lists them under "Recorded steps"), then
`kubectl aicr acknowledge` the rollout. Nothing further starts until then. A
record that names no `apply` step holds all of its steps, since the operator
cannot tell which follow the apply, and the message says
`its record names no apply step, so acknowledge all of its steps`; confirm the
earlier ones were done too. A message that says
`acknowledge the steps its record holds` means the operator could not tell
which: it could not read the rollout's plan or assessment report, or the steps
came from an earlier rollout that did not finish. `kubectl aicr describe` lists
the record the rollout was assessed with.

`Stalled=True` with `AwaitingApproval` means a rollout needs an approver.
Nothing has been written. Approve it with `kubectl aicr approve`
([operations](operations.md#approving-a-rollout)). A rollout nobody approves
ends `Expired` at its deadline. While resolution is stalled or `aicr.version`
is unsupported, the runtime reports that reason instead and its message names
the rollout that needs approval: an approval starts nothing until the cause is
fixed. A removal rollout is never held: it reports `AwaitingApproval`, and
approving it starts the deletion.

If approval is refused, the message says why:

| Message | Fix |
| --- | --- |
| `[UNAUTHORIZED] read rollout <name>: … is forbidden` (plugin) | You are not an approver: add the user or group to the chart's `approvers` and `helm upgrade`, or bind them to the `aicr-operator-approver` roles yourself |
| `approving, revoking or acknowledging <rollout> needs update on runtimerollouts/approve` | You can patch rollouts but are not an approver; as above |
| `approvedBy must be the approver's own username` | Approve with the plugin, which records the username the API server reports |
| `acknowledge only while the rollout awaits acknowledgement` | The release is not applied yet; acknowledge once the rollout is `AwaitingAcknowledgement` |
| `rollout <name> needs no approval` (plugin) | Nothing to do; the rollout proceeds on its own |

## Transition blocked

`TransitionBlocked` means the operator will not start the move from the active
plan to the target, and creates no rollout for it. Either the move needs a
migration the operator does not perform, or a `manual` record holds more for
acknowledgement than a rollout records.

A migration is needed when AICR assessed a component `blocked`, or a release
would change namespace or chart name. Return to a plan without that change
(revert the input, or [pin](operations.md#rolling-back-by-pinning) the active
plan); a supported migration is a separate procedure, outside the operator.

A rollout records at most 16 steps for acknowledgement per release, each step
id at most 63 characters. The message names the release past either bound.
AICR's released records stay within both, so this takes an AICR image built
with other records. Run an AICR whose records fit, or return to a plan without
that upgrade as above.

## Application name taken

Before it creates a rollout, the operator checks the name of every release the
target plan would install, that is, every release of the plan that the runtime
does not already own. If an Application with one of those names exists
without the operator's labels and this runtime's UID annotation, the runtime
stalls with `ForeignObject` and names it. No rollout is created, so nothing
of the target plan is applied; the active plan's releases stay in place and
are still repaired. The operator never writes or deletes an Application it
does not own.

How to clear it depends on what the Application deploys:

- **Something else.** Recreate it under another name, or remove it.
- **This component**, as a child Application written by
  `aicr bundle --deployer argocd` does by default, under the release's name.
  Release it from its parent first: the parent's automated sync recreates a
  child that is only deleted, and the stall never clears. Then remove it. Do
  not rename it, which leaves two Applications writing the same resources
  ([what to leave alone](argocd.md#what-to-leave-alone)).

Deleting an Application that carries a
`resources-finalizer.argocd.argoproj.io` finalizer, with or without its
`/foreground` or `/background` suffix, also deletes the resources it manages.
Removing the finalizer first, or deleting with
`argocd app delete <name> --cascade=false`, leaves them in the cluster, still
tracked under the Application's name. Once the stall clears, the release's
Application has that name, takes them over, and prunes those its release does
not render. To keep such a resource, first annotate it
`argocd.argoproj.io/sync-options: Prune=false`, which holds under any
tracking method, or remove what Argo CD tracks it by: the
`argocd.argoproj.io/tracking-id` annotation, or under label tracking the
instance label (`app.kubernetes.io/instance` unless configured otherwise).

The stall clears at the next reconcile, with no retry, and the rollout is
then created as any other is: after the stabilization window, and not while
the runtime is paused or the engine suspended. An Application an earlier
runtime left carries that
runtime's UID and stalls with
[`OrphanedObjectsPresent`](#orphaned-objects-and-re-adoption) instead.

An Application that takes a release's name after the rollout was created is
not caught here. It fails the rollout at that release's step
([Rollout failed, expired or revoked](#rollout-failed-expired-or-revoked)).

## Rollout stalled

`kubectl aicr describe <rollout>` shows the message and the step in flight.

- **`InventoryDrift`.** Applications were deleted, created or recreated,
  moved to another plan, or edited after the rollout was created and
  approved; the message lists each change (`appeared`, `disappeared`,
  `was recreated`, `is at plan …`, `was edited`). An edit is a change to an
  Application's source, Helm values or destination, whether the rollout has
  not reached the release yet or already wrote it; its sync policy and
  status are not compared. The check repeats, so undoing the change resumes
  the rollout. Otherwise, a retry ends it `Superseded` and creates a new
  rollout from the current state, which needs a fresh approval. A hand edit
  of the release whose step is in flight is not written back: its step stays
  `SpecDrifted` until the edit is undone or its action timeout fails the
  rollout.
- **`StepUnknown`.** A step names a release the target plan lacks. Retry.
- **`MovedReleaseMissing`** (on the runtime, with no rollout in progress). A
  rollout that did not succeed may have moved a release to its target plan,
  and that release's Application was then deleted. The operator does not write
  it again from the active plan, which would roll it back without approval.
  Retry: the new rollout installs the release at its target plan, with a fresh
  approval. To keep the active plan instead, revert the runtime change behind
  the failed target: the operator then creates a rollout to the active plan
  that installs the release there, also with a fresh approval.
- **`EngineSuspensionRefused`** (on the runtime). The API server refused for
  good to turn an Application's automated sync off for `spec.suspendEngine`,
  or back on after it, as for an Application edited outside the admission
  policy. That Application is not in the declared state: during an emergency
  stop it keeps syncing. The message and the `EngineSuspensionRefused` Event
  name it. Undo the edit to the Application; the operator tries again on every
  reconcile, and no new rollout starts until it succeeds.

## Slow rollout

Each release in a rollout's `status.releases` records when its step started
and ended and the last reason it waited on, and each step transition is an
Event on the rollout:

```shell
ROLLOUT="<rollout>"
kubectl get runtimerollout "$ROLLOUT" \
  -o jsonpath='{range .status.releases[*]}{.id}{"\t"}{.startedAt}{"\t"}{.finishedAt}{"\t"}{.waitedOn}{"\n"}{end}'
kubectl describe runtimerollout "$ROLLOUT"   # StepStarted, StepWaiting, StepFinished
```

- **`ReconcileStale`.** The release is synced and healthy, but Argo CD's
  view of it is older than the step. For a readiness release, which each of
  its steps syncs, no sync of its revision has succeeded since the step
  started, and the step waits for one. For any other release, Argo CD has not
  compared it since the step started, and the step asks Argo CD to compare it
  at once. Before v1.3.0, a step whose Application already carried the plan,
  as a release the failed rollout had not reached does in a recovery that
  pins the previous plan, did not ask, and waited for Argo CD's periodic
  reconcile (`timeout.reconciliation`, three minutes by default) instead: a
  minute or more for each such release. A step also waits with
  `ReconcileStale` on a resource rejection Argo CD recorded in the second the
  step started: Argo CD's timestamps have whole seconds, so that comparison
  may predate the step. The step treats it as stale evidence, as above, and
  fails with `ResourceRejected` once a later comparison reports it.
- **`HealthProgressing`, `SyncRunning`.** The release's own workloads are
  still starting; the time is theirs, not the operator's.
- **`SyncPending`.** A sync is waiting for Argo CD's application controller to
  start it. A long wait points at that controller, not at the release.

## Rollout failed, expired or revoked

The rollout's message and its `RolloutFailed`, `RolloutExpired` or
`RolloutRevoked` Event say why. Releases the rollout already moved stay on
its target plan, and the runtime stays `Stalled` until the target changes or a
[retry](operations.md#retrying). Changing the target back to the active plan
creates a rollout to it, with a fresh approval, that also reinstalls releases
the failed rollout removed. Once that rollout succeeds the runtime is `Ready`,
even when an Application's last operation still shows the failed sync
([why](argocd.md#readiness-at-the-current-revision)).

| Message | Cause | Next |
| --- | --- | --- |
| `release <id>: SyncFailed` or `SyncError` | Argo CD's sync failed. The message continues with Argo CD's own error, folded to one line and cut to 240 characters (`release <id>: SyncFailed: <error>`) | Read the error in the message; `kubectl -n argocd get application <id> -o yaml` (`status.operationState`, `status.conditions`) has the full text. Fix, then retry. For a failed hook, see the note below this table |
| `release <id>: ResourceRejected` | The API server refused a change to one of the release's existing resources when Argo CD compared the plan against the cluster: the change failed validation or changed an immutable field, or an admission webhook or policy denied it. Argo CD v3.6 checks this before it syncs, so no sync ran ([why](argocd.md#readiness-at-the-current-revision)). The message continues with the resource and the API server's error (`release <id>: ResourceRejected: <kind>/<name>: <error>`) | Read the error in the message; the Application's `status.conditions` has the full text. Fix the values or overrides that produce an invalid resource, or the webhook or policy that denies it. For an immutable field, delete the resource so the next sync creates it. Then retry |
| `[CONFLICT] Application argocd/<name> exists without this runtime's ownership` | An Application took the release's name after the rollout was created, without the operator's labels and this runtime's UID annotation (`ForeignObject`); the operator never writes or deletes it. One that exists earlier [stalls the runtime](#application-name-taken) before a rollout is created | Remove or rename it, then retry. If an earlier runtime left it, [adopt](#orphaned-objects-and-re-adoption) instead. On an active-plan release it shows as `Ready=False` with `ForeignObject` |
| `release <id> not ready within 30m0s (<reason>)` | The release did not become ready at its current revision within `actionTimeout`; the reason is the last observation, such as `HealthProgressing`, `HealthDegraded`, or `SpecDrifted` when its Application was edited while the step ran | Inspect the component's workloads in its namespace; fix, then retry. Raise `spec.rollout.actionTimeout` if the component is slow but healthy |
| `release <id> not removed within …` | Argo CD did not finish deleting the release's resources | See [Argo CD Application](#argo-cd-application) |
| `the approval expired` | The approval expired before every step ran | Retry, and approve with a longer `--expires` |
| `the rollout deadline passed` | The whole rollout, including the wait for approval, exceeded `spec.rollout.deadline` | Retry; raise the deadline if the change needs more time |
| `the approval was revoked` | An approver revoked it | Retry when ready |

**A failed hook.** A retry starts a new sync of the release, so its hooks run
again, and every rollout that reaches the release fails there until the hook
succeeds. When the hook fails because of a component the plan installs in a
later step, a rollout fails before it reaches that component's fix. In the same
rollout, also turn the hook off with an
[override](operations.md#changing-inputs) on the failing release (for
cert-manager, set `startupapicheck.enabled` to `false`), and remove the
override once the fix is active.

A step in flight while the runtime was paused or the engine suspended for
longer than `actionTimeout` can fail on resume
([operations](operations.md#pausing-versus-suspending-the-engine)).

## Validation

**`ValidationUnavailable`.** Deployment validation cannot run. Without
validation installed, the runtime stalls before any step runs; otherwise the
rollout is in `Validating`:

| Message | Fix |
| --- | --- |
| `deployment validation is not installed (validation.enabled)` | Install the validation identities (`validation.enabled: true` with `aicr.validatorImages`) or set `spec.validation.deployment: Disabled`. The runtime stalls before any step; a rollout created while validation was installed stalls in `Validating` |
| `plan <digest> records no recipe to validate against` | The rollout targets a plan rebuilt from Applications and was created by an operator that predates `PlanWithoutRecipe`; set `Disabled` for this rollout, or roll to a resolved plan. Current operators refuse such a rollout before any step |
| `taking the deployment snapshot` (rollout message, not a stall) | Validation waits for the snapshot the rollout takes after its last step; it runs in `aicr-discovery` like discovery's. The message continues with `; retrying after a transient failure: <cause>` while a failed run waits for its next one. If it fails, the rollout ends `Failed` with `the deployment snapshot failed: <cause>`: fix the cause as for a discovery snapshot, then retry |

**Validation is retried.** A transient exit (5, 6, 7 or 9: timeout,
unavailable, rate limited, canceled) means AICR could not finish the run.
AICR can exit that way after its checks ran, when pushing or signing the
evidence fails, so the operator first reads the evidence the run pushed. If
it records failed checks, checks that ended without a verdict (`other`, from
AICR evidence schema 1.1.0), or otherwise does not record that validation
passed, the rollout ends `Failed` on that run and nothing is run again. Its
message leads with the verdict, for example
`deployment validation failed: the evidence run <id> pushed records failed checks`
or `... pushed records checks that ended without a verdict`,
followed by how the run ended. The evidence is bound and recorded as for any
failed run. Where `validation.signingKey` is set and the run failed before
signing, it cannot be bound: the message continues with
`that evidence is not recorded on the rollout` and the evidence digest, and
`status.validation.evidence` stays empty.

Otherwise the run left no verdict of failure, and the rollout runs validation
again after a backoff of 10 or 20 seconds, without a new approval. That
includes a run that pushed nothing, and evidence that cannot be read as a
verdict. The rollout stays `Validating`, and its message reads
`deployment validation run <id> failed; retrying after a transient failure: <cause>`.
The runtime's `Reconciling` message carries the same cause. While the
registry does not answer or refuses the operator's credential, no run starts:
the rollout's message says the run failed and that
`its evidence cannot be read yet`, and the runtime records `ReconcileFailed`
Events until the evidence can be looked for.

Validation is run at most three times: a third transient exit ends the
rollout `Failed` with `deployment validation failed after 3 runs`, and any
other failed run ends it on that run. A failed run's Job stays while the next
run runs and is deleted when the run after that starts; all of them are
deleted when the rollout ends. Each failed run is recorded as an
`AICRRunFailed` Event on the runtime, which the cluster keeps only for its
Event TTL (an hour by default), and as an `AICR run failed` line in the
operator's log. Retries lengthen `Validating`, never past
`spec.rollout.deadline`: each run is bounded by the 70 minutes a validation
Job is allowed and by the time the rollout has left.

**Validation failed.** The rollout ends `Failed`. AICR exits 8 when checks
fail, after pushing their evidence, and 2 when it refuses the recipe or its
readiness pre-flight. `status.validation` names the Job and the run, unless
no run could be started, and the evidence reference when evidence was bound.
The rollout's end deletes its validation Jobs, so read the cause in the
rollout's message, the `AICRRunFailed` Event on the runtime (kept for the
cluster's Event TTL) and the operator's log; a Job in `aicr-validation` can
be read only while its rollout is still `Validating`. Fix the cause, and
retry: a retry is a new rollout and a new run. Validation
checks the components the bundle deploys: it runs against the recipe the
bundle records, so a component an override turns off is not required.

A validator image that is not pinned in `aicr.validatorImages` at the tag AICR
names, or a pinned tag that resolves to another digest, also fails the run. So
does a recorded digest that is neither the pinned digest nor a manifest its
image index lists.

**Running AICR's other phases yourself.** Rollouts run only the deployment
phase. To run conformance or performance against the cluster with the AICR CLI,
give `aicr validate` its own namespace, not `aicr-validation`, so its Jobs and
evidence never mix with the operator's runs.

**`helm upgrade` fails with a server-side apply conflict** on
`app.kubernetes.io/managed-by` (or another `app.kubernetes.io` label) of
`aicr-discovery` or `aicr-validation`, with field manager `aicr`. The AICR CLI
run by hand, and AICR v1.0.x launchers from an earlier install, relabel the
namespace they run in, and Helm 4 always applies its own `managed-by` label.
Run the upgrade with `--force-conflicts`; it takes back only the fields the
chart declares. The operator's own runs leave namespace labels alone.

**`helm install` fails after an uninstall** with `Namespace "aicr-discovery"
... exists and cannot be imported into the current release: ... key
"app.kubernetes.io/managed-by" must equal "Helm": current value is "aicr"`.
The same relabeling left the kept namespaces with AICR's label, and on an
install `--force-conflicts` does not help: Helm checks the label before it
applies. Give the label back to Helm, then install:

```shell
kubectl label namespace aicr-discovery aicr-validation app.kubernetes.io/managed-by=Helm --overwrite
```

The operator's own runs do not relabel, so this applies only after the AICR
CLI ran by hand in those namespaces, or an earlier install ran AICR v1.0.x.

## Unreadable or missing plans

- **`PlanUnreadable`** with `rollouts written by a newer operator: …;
  upgrade the operator`. An operator was downgraded after a newer one wrote
  rollouts or plans in a newer schema. It writes nothing to Argo CD. Upgrade
  the operator again ([lifecycle](lifecycle.md#downgrade)); the newer objects
  are never rewritten down.
- **`PlanUnreadable`** with a message about a plan, such as `unsupported plan
  schema version label "2"`. A plan ConfigMap's schema label, payload or
  digest annotation disagree. Only the operator can create or update these
  ConfigMaps, so this follows a downgrade or a restore. Find it by its schema
  label:

  ```shell
  kubectl get configmaps -n aicr-system -l operator.aicr.run/role=plan -L operator.aicr.run/schema-version
  ```

  After a downgrade, upgrade again. Otherwise deleting the ConfigMap makes the
  operator re-resolve it, or rebuild it from the Applications when it is the
  active plan.
- **`PlanMissing`.** The active plan's ConfigMap is gone and cannot be written
  back: the Applications rebuild to a different digest (the message names
  both), so one was edited outside the operator, or they cannot be rebuilt at
  all (`is missing and cannot be rebuilt`, with the cause). The next rollout
  assesses every upgrade `unknown` and needs approval. A plan that rebuilds to
  the same digest is written back without intervention, with a `PlanRebuilt`
  Event.
- **`PlanOfAnotherRuntime`.** The target plan records the UID of an earlier
  runtime of the same name (the message names both), so its Applications
  would belong to that runtime. A pinned plan must be one this runtime
  resolved: pin another, or return to `Automatic`. A candidate is resolved
  again for this runtime, which replaces the ConfigMap.
- **`PlanWithoutRecipe`.** The target plan was rebuilt from the Applications,
  by adoption or after its ConfigMap was lost, so it has no recipe, and
  deployment validation is `Required`. Nothing was written. Change the inputs
  so that resolution reproduces the plan, which writes the resolved plan with
  its recipe in its place; pin another plan; or set
  `spec.validation.deployment: Disabled` for this rollout, which leaves it
  without validation evidence.
- **`NotFound`** with `plan aicr-plan-… is missing`. `spec.selection` pins a
  plan that retention has removed. Pin a plan that exists, or return to
  `Automatic`.

## Stuck finalizers

### ClusterRuntime

Deleting the runtime runs its `operator.aicr.run/cleanup` finalizer.

- **`deletionPolicy: Orphan`** (default) annotates every Application with
  `operator.aicr.run/orphaned-from`, ends any unfinished rollout `Orphaned`,
  records `RuntimeOrphaned` and removes the finalizer. If the runtime stays
  `Terminating`, check that the operator is running and that Argo CD's
  `Application` CRD is served; on this path a failure to list Applications is
  reported only in the operator's log. `PlanUnreadable` also blocks it.
- **`deletionPolicy: Delete`** creates a removal rollout that deletes every
  release, dependents first. The order is the reverse of an install order:
  the active plan's releases in plan order, then any others, each placed
  after every release its Application's `depends-on` and `readiness-for`
  annotations name. It comes from the live Applications, so it holds when the
  active plan cannot be read. A dependency that is missing from the
  annotations is not enforced, and releases in a dependency cycle cannot all
  go before what they follow. The removal runs either way, and its steps are
  listed on the rollout before approval. It always needs approval
  (`AwaitingApproval`). It does not start while the runtime is paused or the
  engine suspended. If it fails or expires, the runtime is `Stalled` with
  `RemovalFailed` and keeps the finalizer until a
  [retry](operations.md#retrying). Before it starts, a rollout in progress is
  superseded at its next step boundary. One in deployment validation finishes
  validating first, unless `aicr.version` is unsupported: then it is
  superseded without validating.

Removing the finalizer by hand is safe for the stack: nothing has an owner
reference, so nothing cascades, and Argo CD keeps reconciling. The Applications
keep the old runtime's UID, and a new runtime stalls with
`OrphanedObjectsPresent` until it adopts them.

```shell
kubectl patch clusterruntime cluster --type merge -p '{"metadata":{"finalizers":null}}'
```

### Argo CD Application

An owned Application carries Argo CD's `resources-finalizer.argocd.argoproj.io`
only during an approved `Remove` step, together with the
`operator.aicr.run/delete-rollout` annotation. Argo CD then deletes the
release's resources and the Application.

- **Stuck in a `Remove` step.** Argo CD cannot delete a resource, often one
  held by its own finalizer. The step fails after `actionTimeout`. Fix the
  resource, then retry. Argo CD never deletes CRDs or resources annotated
  `helm.sh/resource-policy: keep`, so a removed component's custom resources
  stay; deleting them is your decision.
- **Added by hand.** The admission policy denies every operator write to an
  Application that carries the finalizer without the annotation, so the
  operator can no longer update it. Remove the finalizer. Deleting the
  Application with the finalizer in place would delete the release's
  resources.

  ```shell
  kubectl -n argocd patch application "<name>" --type merge -p '{"metadata":{"finalizers":null}}'
  ```

Deleting an owned Application without the finalizer leaves its resources
running. While no rollout is in progress the operator writes it again
(`ApplicationRecreated`); during a rollout, the deletion is
[drift](#rollout-stalled). The exception is a release that a rollout which did
not succeed may have moved to its target plan: writing it from the active plan
would roll it back without approval, so the runtime stalls with
`MovedReleaseMissing` instead ([Rollout stalled](#rollout-stalled)).

## Orphaned objects and re-adoption

A runtime that finds Applications annotated with another runtime's UID stalls
with `OrphanedObjectsPresent`, naming the UIDs and Applications. It never adopts
silently. This follows a new `ClusterRuntime` after an `Orphan` deletion or a
finalizer removed by hand. Deleting only the operator namespace does not cause
it: the same runtime rebuilds its active plan from the Applications
(`PlanRebuilt`).

```shell
kubectl -n argocd get applications -l app.kubernetes.io/managed-by=aicr-operator -o custom-columns=\
'NAME:.metadata.name,RUNTIME:.metadata.annotations.operator\.aicr\.run/runtime-uid,ORPHANED:.metadata.annotations.operator\.aicr\.run/orphaned-from,PLAN:.metadata.annotations.operator\.aicr\.run/plan-digest'
```

To adopt them, name the earlier runtime:

```shell
kubectl patch clusterruntime cluster --type merge -p '{"spec":{"adoption":{"runtimeUID":"<uid>"}}}'
```

The operator rebuilds the plan from the Applications alone (no plan
ConfigMap, recipe or operator namespace is needed) and creates an `Adopt`
rollout whose only change is the ownership annotations. Its `RolloutCreated`
Event says whether every Application was written by one plan or, after an
orphaning mid-rollout, by several. It needs approval. After it succeeds, the
runtime rolls forward to its candidate as usual; that first rollout cannot be
assessed by AICR (a rebuilt plan has no recipe), so every changed step is
`unknown` and needs approval. A later rollout back to the rebuilt plan cannot
be validated either; see `PlanWithoutRecipe` under
[Unreadable or missing plans](#unreadable-or-missing-plans).

**`AdoptionBlocked`** means the Applications do not rebuild into a plan: one
was edited outside the operator (values, chart or namespace), an annotation is
missing, or a dependency names an Application that is not there. The message
names the object. Undo the edit; the operator does not adopt a stack it cannot
verify. Applications of a runtime that `spec.adoption` does not name keep the
runtime stalled. Adopting a stack installed by the AICR CLI, without operator
annotations, is not supported.

To leave the stack unmanaged instead, delete the old Applications. Without the
resources finalizer their resources keep running, and nothing reconciles them
any more.

## When status does not explain it

A transient failure in the rollout controller, such as an Argo CD or API
server error, is retried with backoff and reported only in the operator's log;
the runtime's conditions keep their last values until the retry succeeds:

```shell
kubectl -n aicr-system logs deployment/aicr-operator
```

Log lines carry the runtime UID, plan digest, rollout and run ID, and never
values or credentials.
