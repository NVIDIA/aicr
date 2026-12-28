# Validator v1 API

`pkg/validator/v1` is the canonical home of AICR's validator input format
and the job-plan API external Kubernetes controllers use to render and
deploy AICR validator Jobs.

> **Stability.** This package implements `v1alpha1`. The schema may have
> breaking changes before `v1`. Breaking changes once we reach `v1` will
> require a major version bump (`v2.0.0`). See `doc.go` for the full
> stability contract.
>
> **Provenance.** This package previously lived at
> `pkg/api/validator/v1` and was relocated under `pkg/validator/v1` so the
> on-disk layout matches its position in the validation pipeline.

## Package surface

The package is intentionally narrow and exports four concerns:

1. **`ValidationInput`** (`validation_input.go`) — the wire format consumed
   by a recipe's `spec.validation` block. Carries phases, checks,
   constraints, criteria, the resolved component refs, and the resolved
   `gpuAllocationPolicy` (`allocation_policy.go`). **Migration note for
   external controllers:** recipe-backed callers should build inputs with
   `ToValidationInputWithContext`, which resolves the GPU allocation policy
   from the recipe's hydrated values; the legacy `ToValidationInput` leaves
   the policy empty, which validators normalize to `unspecified` and keep
   capability-driven selection (also the behavior for inputs from
   pre-policy producers — the field is `omitempty` in both directions).
   Unknown and reserved configured policies fail closed at the gated
   checks.
2. **`ValidatorCatalog` + `ValidatorEntry`** (`catalog.go`) — the catalog
   schema and the `Phase`/filtering helpers. Catalog *loading* lives in
   `pkg/validator/catalog`; this package owns the types.
3. **`JobPlan` + planners + renderers** (`job_plan.go`) — the data shape
   external controllers customize, plus the functions that build one
   (`Plan`, `BuildJobPlan`, and `BuildScaleJobPlan` in `scale_job_plan.go`
   for the explicit-only scale phase) and render it into a `batchv1.Job` or
   an apply-config (`RenderPlan`, `RenderPlanToApplyConfig`).
4. **Affinity helpers** (`affinity.go`, `dependency_affinity.go`) —
   support for the catalog's `dependencyAffinity` declaration.

`GenerateRunID` and `ImagePullPolicy` are exported utilities for callers
that build their own renderer.

## Quick start

### 1. Generate a run ID

```go
import v1 "aicr.run/pkg/validator/v1"

runID := v1.GenerateRunID()
// Example: "20260514-143052-a1b2c3d4e5f6g7h8"
```

### 2. Create the snapshot + validation ConfigMaps

Derive what the checks read from the recipe catalog first. Most checks listed
in `v1.CatalogInputVersion` take their expectations from
`validationInput.Catalog` and fail with `INVALID_REQUEST` without it; they
never read the catalog built into the validator image. `inference-gateway`
and `inference-perf` read the inference gateway declaration on
`componentRefs` instead, which the derivation completes from the registry.
Without it they recognize agentgateway by name and give a verdict. Pass the
`recipe.DataProvider` the recipe was resolved from, or `nil` for the embedded
catalog, and the validator catalog, which says which checks the declared
entries run. Load the validator catalog from the same provider, so an entry
a `--data` overlay adds is planned and gets its inputs, and plan from it in
step 3.

```go
import (
    v1 "aicr.run/pkg/validator/v1"
    "aicr.run/pkg/validator"
    "aicr.run/pkg/validator/catalog"
)

cat, err := catalog.LoadWithDataProvider(ctx, dataProvider, version, commit)
if err != nil {
    return err
}

if err := validator.DeriveCatalogInputs(ctx, dataProvider, cat, validationInput); err != nil {
    return err
}

err = validator.EnsureDataConfigMaps(
    ctx,
    clientset,
    namespace,
    runID,
    snapshot,        // *snapshotter.Snapshot
    validationInput, // *v1.ValidationInput
)
```

`EnsureDataConfigMaps` stays in `pkg/validator` because it touches
Kubernetes API objects and is not part of the v1 wire contract.

### 3. Plan

Plan from the catalog loaded in step 2.

```go
import (
    v1 "aicr.run/pkg/validator/v1"
)

serviceAccount := "my-validator-sa-" + runID

plans, err := v1.Plan(
    cat,
    validationInput,
    runID,
    namespace,
    version,        // controller version
    commit,         // controller commit SHA
    serviceAccount, // SA name your controller manages
    nil,            // imagePullSecrets
    nil,            // tolerations (forwarded to inner workloads)
    nil,            // nodeSelector (forwarded to inner workloads)
    "",             // imageRegistryOverride
    "",             // imageTagOverride
    componentRefs,  // []recipe.ComponentRef, may be nil
)
```

Notes:

- A `nil` `dataProvider` in step 2 reads the embedded catalog for both
  calls. Pass a layered `recipe.DataProvider` to honor a `--data` overlay.
- `serviceAccount` is yours to name. AICR's own CLI uses
  `aicr-validator-<runID>`; external controllers should pick a strategy
  consistent with their RBAC.
- `tolerations` and `nodeSelector` apply to *inner workloads* (GPU
  benchmarks, NCCL tests). The orchestrator pod itself uses
  tolerate-all scheduling and gets its affinity from
  `BuildOrchestratorAffinity` (prefer-CPU NodeAffinity, plus PodAffinity
  for any `dependencyAffinity` declarations).
- A plan has no cluster input, so its affinity carries no node-affinity
  rule excluding control-plane nodes. AICR's own deployer adds a required
  `node-role.kubernetes.io/control-plane` `DoesNotExist` term to
  `Affinity.NodeAffinity` when its node lookup succeeds and finds a Ready,
  uncordoned node without that label. External controllers can add the
  same term after their own node check.
- `componentRefs` is the resolved recipe's component list and is used
  exclusively to resolve `dependencyAffinity.componentRef` entries to
  namespaces. Pass `nil` when no component-targeted affinity applies.
- `Plan` returns `ErrCodeInvalidRequest` when an entry declares a
  `required` `dependencyAffinity.componentRef` that is not present in
  `componentRefs`.

### 4a. Deploy with `Create` (simple path)

```go
for _, plan := range plans {
    job := v1.RenderPlan(plan)
    if _, err := clientset.BatchV1().Jobs(namespace).Create(
        ctx, job, metav1.CreateOptions{},
    ); err != nil {
        return err
    }
}
```

### 4b. Deploy with server-side apply (idempotent)

```go
for _, plan := range plans {
    apply := v1.RenderPlanToApplyConfig(plan, plan.JobName)
    if _, err := clientset.BatchV1().Jobs(namespace).Apply(
        ctx, apply, metav1.ApplyOptions{
            FieldManager: "my-controller",
            Force:        true,
        },
    ); err != nil {
        return err
    }
}
```

Use the apply path when the same plan may be reconciled more than once
or when more than one controller owns fields on the same Job.

## JobPlan

```go
type JobPlan struct {
    ValidatorName    string                      // unique validator identifier
    Phase            string                      // "deployment" | "performance" | "conformance"
    JobName          string                      // generated; aicr-{validator}-{hex}
    Namespace        string                      // Kubernetes namespace
    Image            string                      // resolved container image
    Args             []string
    Env              []corev1.EnvVar
    Volumes          []corev1.Volume             // snapshot + validation ConfigMaps
    VolumeMounts     []corev1.VolumeMount
    Resources        corev1.ResourceRequirements
    CheckTimeout     int64                       // check's own budget; published as AICR_CHECK_TIMEOUT
    JobDeadline      int64                       // activeDeadlineSeconds = CheckTimeout + ValidatorJobDeadlineHeadroom
    ServiceAccount   string
    Tolerations      []corev1.Toleration         // forwarded; orchestrator pod is tolerate-all
    ImagePullSecrets []string
    Labels           map[string]string
    Affinity         *corev1.Affinity            // orchestrator pod affinity (NodeAffinity + optional PodAffinity)
}
```

`JobName` is generated by `BuildJobPlan` as `aicr-{validatorName}-{hex}`.
It is stable within a plan but unique across invocations.

`Affinity`, when non-nil, is what the renderer applies to the
orchestrator pod. A nil value falls back to the default prefer-CPU
NodeAffinity.

## Grouping plans by phase

`Plan` returns a flat list. Controllers that want phase ordering should
group:

```go
groups := make(map[string][]v1.JobPlan)
for _, p := range plans {
    groups[p.Phase] = append(groups[p.Phase], p)
}

for _, p := range groups[string(v1.PhaseDeployment)] { /* … */ }
for _, p := range groups[string(v1.PhasePerformance)] { /* … */ }
for _, p := range groups[string(v1.PhaseConformance)] { /* … */ }
```

## Customizing a single plan

Change the timeout on the catalog entry, not on the returned plan.
`BuildJobPlan` bakes `AICR_CHECK_TIMEOUT` into `plan.Env` and derives
`plan.JobDeadline` from the same value, so both follow from `entry.Timeout`.
`terminationGracePeriodSeconds` is `ValidatorTerminationGracePeriod`. An
orchestrator that waits on the rendered Job should use `v1.OrchestratorWaitFor`
(bounded by `v1.WaitEnvelopeFor`), which outlives the Job deadline by the
SIGTERM window so a check terminated at the deadline can finish cleanup and
report its result:

```go
entry.Timeout = 10 * time.Minute // drives AICR_CHECK_TIMEOUT and activeDeadlineSeconds

plan, err := v1.BuildJobPlan(
    entry,
    runID,
    namespace,
    version, commit,
    serviceAccount,
    nil, tolerations, nodeSelector,
    "", "",
    componentRefs,
)
if err != nil {
    return err
}

plan.Env = append(plan.Env, corev1.EnvVar{Name: "MY_VAR", Value: "x"})

job := v1.RenderPlan(plan)
```

## API choice

| Scenario                          | Use                                      |
|-----------------------------------|------------------------------------------|
| Single-shot controller            | `RenderPlan` + `Create`                  |
| Idempotent reconciliation         | `RenderPlanToApplyConfig` + `Apply`      |
| Multi-controller field ownership  | `RenderPlanToApplyConfig` + `Apply`      |

Server-side apply is the default we recommend for any controller that
will run a reconcile loop.

## End-to-end example

```go
package main

import (
    "context"
    "fmt"

    metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
    "k8s.io/client-go/kubernetes"

    "aicr.run/pkg/snapshotter"
    "aicr.run/pkg/validator"
    "aicr.run/pkg/validator/catalog"
    v1 "aicr.run/pkg/validator/v1"
)

func RunValidation(
    ctx context.Context,
    clientset kubernetes.Interface,
    namespace, version, commit string,
    validationInput *v1.ValidationInput,
    snapshot *snapshotter.Snapshot,
    componentRefs []v1.ComponentRef,
) error {
    runID := v1.GenerateRunID()

    cat, err := catalog.LoadWithDataProvider(ctx, nil, version, commit)
    if err != nil {
        return err
    }

    // nil reads the embedded catalog, as LoadWithDataProvider does above.
    if err := validator.DeriveCatalogInputs(ctx, nil, cat, validationInput); err != nil {
        return err
    }

    if err := validator.EnsureDataConfigMaps(
        ctx, clientset, namespace, runID, snapshot, validationInput,
    ); err != nil {
        return err
    }

    serviceAccount := "my-validator-sa-" + runID

    plans, err := v1.Plan(
        cat, validationInput, runID, namespace,
        version, commit, serviceAccount,
        nil, nil, nil, "", "",
        componentRefs,
    )
    if err != nil {
        return err
    }

    for _, plan := range plans {
        fmt.Printf("apply %s (validator=%s phase=%s)\n",
            plan.JobName, plan.ValidatorName, plan.Phase)
        apply := v1.RenderPlanToApplyConfig(plan, plan.JobName)
        if _, err := clientset.BatchV1().Jobs(namespace).Apply(
            ctx, apply, metav1.ApplyOptions{
                FieldManager: "my-controller",
                Force:        true,
            },
        ); err != nil {
            return fmt.Errorf("apply %s: %w", plan.ValidatorName, err)
        }
    }
    return nil
}
```

## API reference

### Session

**`GenerateRunID() string`**
Returns `{YYYYMMDD-HHMMSS}-{hex16}` — e.g. `20260514-123045-a1b2c3d4e5f6g7h8`.
Panics on entropy failure (preferred over a predictable ID).

### Planning

**`Plan(cat, validationInput, runID, namespace, version, commit, serviceAccount, imagePullSecrets, tolerations, nodeSelector, imageRegistryOverride, imageTagOverride, componentRefs) ([]JobPlan, error)`**

Builds one `JobPlan` per `(phase, validator entry)` pair that matches
`validationInput`. A nil catalog returns an empty slice and no error.

**`BuildJobPlan(entry, runID, namespace, version, commit, serviceAccount, imagePullSecrets, tolerations, nodeSelector, imageRegistryOverride, imageTagOverride, componentRefs) (JobPlan, error)`**

Builds a plan from a single catalog entry. Returns
`ErrCodeInvalidRequest` when a `required` `dependencyAffinity.componentRef`
is not present in `componentRefs`, or when the entry is `ai-service-metrics`
and `AICR_SERVICE_METRICS_QUERY_URL` is not a usable base URL (for example,
it carries credentials).

Parameter notes shared by both functions:

- `tolerations`, `nodeSelector` — forwarded to inner workloads via the
  `AICR_TOLERATIONS` and `AICR_NODE_SELECTOR` env vars. The orchestrator
  Pod itself is tolerate-all and has no node selector. The plan's affinity
  has no control-plane exclusion; AICR's own deployer adds one after its
  node lookup (see the notes under the quick start).
- `imageRegistryOverride` — replaces the registry prefix on every
  validator image. Matches `AICR_VALIDATOR_IMAGE_REGISTRY`. Empty
  disables the override.
- `imageTagOverride` — replaces the tag on every tag-based reference.
  Digest-pinned references (`name@sha256:…`) are left untouched.
  Matches `AICR_VALIDATOR_IMAGE_TAG`. Empty disables the override.
- `componentRefs` — resolved component list from the recipe. Used to
  resolve `dependencyAffinity.componentRef` to a namespace. Pass `nil`
  when dependencyAffinity is unused.

**`BuildScaleJobPlan(e ScaleEntry, opts ScaleJobOptions) (JobPlan, error)`**

Builds the plan for one scale scenario (ADR-033). `Plan` never returns one:
the scale phase is explicit-only, resolves from the catalog's `scale:` list
rather than `validators:`, and is planned by this function instead. A
controller that drives the scale phase itself calls it per scenario.

`ScaleJobOptions` is a struct, not a parameter list, because this is an
external entry point and a positional list of ten arguments is where a caller
swaps two. It carries `Image` (already through `catalog.ResolveImage` and any
registry override — this function resolves nothing), `RunID`, `Namespace`,
`ServiceAccount`, `Version`, `Commit`, `ImagePullSecrets`,
`RunnerNodeSelector`, `ImageRegistryOverride` and `ImageTagOverride`.

It differs from `BuildJobPlan` in four ways, each a property of the phase:

- **No snapshot volume, mount or path.** The phase runs snapshot-free
  ([#3253](https://github.com/NVIDIA/aicr/issues/3253)), and
  `AICR_SNAPSHOT_PATH` is set to the empty string, which
  `validators.LoadContext` reads as the declared no-snapshot mode rather than
  as a missing file.
- **No `AICR_NODE_SELECTOR` or `AICR_TOLERATIONS`.** Neither reaches the
  generated load. The `aicr` CLI rejects `--node-selector` and `--toleration`
  for a scale run; the Go SDK's preflight rejects only the node selector,
  because `validator.New` defaults the tolerations to tolerate-all, so a
  non-empty value does not say the caller set one.
- **`RunnerNodeSelector` becomes a required node affinity** on the runner pod,
  replacing the prefer-CPU default. It constrains the orchestrator pod alone
  — it never reaches the generated load, and it is a node affinity, so other
  pods still share the node.
- **No tolerations.** A disruptive runner must not land on a tainted node by
  accident; a Pending Job on a fully tainted cluster is the honest failure.

Returns `ErrCodeInvalidRequest` when the entry is not well formed, its name
cannot name a Job (`ScaleJobNameProblem` — a scale check name may be an RFC
1123 subdomain, while a Job name is a single DNS label of at most 63
characters), a required option is unset (`Image`, `Namespace`,
`ServiceAccount`, `RunID` — each decides something about a pod that patches
real workloads and each has a harmful default rather than an obvious one), or
`RunnerNodeSelector` carries a key or value Kubernetes would reject.

**`ScaleJobEntry(e ScaleEntry, image string) ValidatorEntry`**

The synthetic catalog entry that carries one scenario through the Job
machinery, which keys off a `ValidatorEntry` everywhere. `Args` holds the
runner type, so `ValidatorEntry.Check()` names the code that produced a
verdict; the scenario's own name is the entry's `Name` and travels to the
container in `AICR_SCALE_SCENARIO` (`ScaleScenarioEnv`).

### Rendering

**`RenderPlan(plan JobPlan) *batchv1.Job`**
Materializes a `batchv1.Job`. Uses `plan.JobName` and `plan.Namespace`.

**`RenderPlanToApplyConfig(plan JobPlan, jobName string) *applybatchv1.JobApplyConfiguration`**
Materializes an apply-config for server-side apply. Pass `plan.JobName`
as `jobName`.

### Image utilities

**`ImagePullPolicy(image string, imageTagOverride string) corev1.PullPolicy`**

| Input                                  | Policy            |
|----------------------------------------|-------------------|
| `ko.local/…`, `kind.local/…`           | `PullNever`       |
| digest pinned (`…@sha256:…`)           | `PullIfNotPresent`|
| `imageTagOverride != ""`               | `PullAlways`      |
| `:latest`                              | `PullAlways`      |
| anything else (versioned tag)          | `PullIfNotPresent`|

## RBAC

External controllers own their ServiceAccount, Role/ClusterRole, and
binding. Plug the SA name into `Plan` / `BuildJobPlan` via the
`serviceAccount` parameter. AICR's own CLI uses
`aicr-validator-<runID>`, but you are free to choose any convention.

## Where the moving parts live

| Concern                          | Package                              |
|----------------------------------|--------------------------------------|
| Wire types (`ValidationInput`, catalog schema, `JobPlan`) | `pkg/validator/v1` (this package) |
| Catalog loading + image rewriting | `pkg/validator/catalog`             |
| Job dispatch, watch, log streaming | `pkg/validator`                     |
| Snapshot capture                 | `pkg/snapshotter`                    |
| Recipe resolution / overlays     | `pkg/recipe`                         |

## Notes

- The public, semver-stable consumer surface is `pkg/client/v1`. This
  package is the underlying wire format the facade re-exports. Embed
  `ValidationConfig` directly (not `ValidationInput`) if you need to
  drop the wrapper `metadata`/`apiVersion`/`kind` fields in a custom
  resource spec.
- Both Create and server-side Apply deployment strategies are supported.
- `ConfigMap` creation (`EnsureDataConfigMaps`) stays in `pkg/validator`
  because it is an in-cluster side effect, not a wire-format concern.
