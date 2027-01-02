# Using AICR as a Go library

AICR ships as both a CLI and a Go library. External projects that need
to resolve validated recipes, generate bundles, or collect observed
state can import AICR directly. This page is for those consumers.

## Which package to import

**Import the `aicr.run/pkg/client/v1` package.** This is the
compatibility-reviewed facade and the surface AICR intends to stabilize at
v1.0.

```go
import aicr "aicr.run/pkg/client/v1"
```

The facade provides a single `Client` type with constructors for the
supported recipe sources. Internally it delegates to the functional
packages under `pkg/*`.

You _may_ also import `pkg/*` subpackages directly, but their APIs are
not covered by the same stability guarantees — see the [public API
surface](./public-api.md) for the details.

## Runnable examples

Each facade entry point below has a compiled counterpart in
[`pkg/client/v1`](https://pkg.go.dev/aicr.run/pkg/client/v1#pkg-examples).
They are ordinary Go example functions, so `go test` builds them on every
change — a facade change that breaks one of these fails in AICR's tree rather
than in yours.

| Example | Covers | Runs |
|---|---|---|
| `Example` | Quick start: client, resolve from criteria | yes |
| `Example_errorCodes` | Matching structured error codes | yes |
| `Example_bundleAndVerify` | Resolve → bundle → verify, hermetically | yes |
| `Example_workflow` | Full Snapshot → Recipe → Bundle: load, derive criteria, resolve, bundle, verify | yes |
| `Example_trustLevels` | The accepted trust levels, and their ordering trap | yes |
| `Example_criteriaDimensions` | The coverage dimensions | yes |
| `Example_committedConfig` | `AICRConfig` → source → catalog → criteria, in the required order | no |
| `Example_resolveFromSnapshot` | `LoadSnapshot` plus snapshot criteria relaxation | no |
| `ExampleClient_CriteriaFromSnapshot` | Deriving criteria from a snapshot; undetermined dimensions stay `any` | no |
| `ExampleClient_DiffSnapshots` | In-memory drift detection between two loaded snapshots | no |
| `ExampleClient_LoadRecipe` | Reading a previously emitted recipe | no |
| `ExampleClient_CollectSnapshot` | Capturing cluster state via the snapshotter Job | no |
| `ExampleClient_ValidateState` | Selecting validation phases, and `--no-cluster` mode | no |
| `ExampleClient_RecipeDigest` | The digest a CI staleness gate compares | no |
| `ExampleClient_MirrorInventory` | The images and charts to stage into an air-gapped registry | no |
| `ExampleClient_VerifyEvidence` | Evidence verification and exit classes | no |
| `ExampleClient_VerifyCatalog` / `ExampleClient_SignCatalog` | Checking and producing the catalog signature | no |
| `ExampleClient_PublishEvidence` | Signing and pushing an evidence bundle | no |
| `ExampleVerifyBinaryAttestation` | Proving a binary came from the AICR release workflow | no |

**What "runs" means, and what it does not.** Examples marked *yes* print an
`Output:` block, so `go test` executes them and asserts the output. The rest
are **compiled but not executed** — they need a cluster, a registry, a signing
identity, or files that belong to your environment. Compilation still pins
every signature, field name, and option they touch, so a renamed method or a
dropped field breaks the build; it does not prove those flows behave
correctly at runtime.

The guarantee covers the examples, not this page. Prose here can still drift,
and short illustrative snippets outside the table are not compiled — prefer
copying from the examples, which are complete and known to build.

## Installing

```bash
go get aicr.run@latest
```

For reproducibility in downstream projects, pin a specific tag:

```bash
go get aicr.run@vX.Y.Z
```

Releases up to v1.2.0 were published as `github.com/NVIDIA/aicr`. {/* module-rename:keep */}
To upgrade past them, change your imports to `aicr.run` and run `go mod tidy`.

## Quick start

```go
package main

import (
	"context"
	"log"
	"time"

	aicr "aicr.run/pkg/client/v1"
)

func main() {
	// FilesystemSource layers an external recipe directory over the
	// embedded recipe data. OCISource pulls a digest-pinned recipe
	// catalog from an OCI registry instead; see "Recipe sources" and
	// "Digest-pinned OCI recipe sources" below for both.
	client, err := aicr.NewClient(
		aicr.WithRecipeSource(
			aicr.FilesystemSource("/etc/aicr/recipes"),
		),
	)
	if err != nil {
		log.Fatal(err)
	}
	// Always Close when done — releases this Client's cached
	// metadata store and component registry from the recipe
	// package's per-DataProvider caches.
	defer client.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	result, err := client.ResolveRecipe(ctx, aicr.RecipeRequest{
		Service:     "eks", // K8s flavour, not cloud vendor — map aws→eks etc. on your side
		Region:      "us-east-1",
		Accelerator: "h100",
		Nodes:       8, // worker-node count, not GPU count
		OS:          "ubuntu", // REQUIRED to reach the OS-pinned kubeflow overlay; see "Recipe sources" below
		Intent:      "training",
		Platform:    "kubeflow",
		// Profile:  "gpuStack=operator-managed", // only when the composition declares one (e.g. AKS; values azure-managed [default] / operator-managed)
	})
	if err != nil {
		log.Fatalf("resolve recipe: %v", err)
	}

	log.Printf("resolved recipe %s (%d components)", result.Name, len(result.Components))
}
```

## Snapshotting and validation

Beyond recipe resolution, the facade exposes the rest of the
Snapshot → Validate workflow, including comparison of two snapshots for
configuration drift. These operations are stateless w.r.t. the Client's recipe
source; they are surfaced through the Client to keep the facade uniform and
leave room for future per-Client telemetry hooks.

### Loading a snapshot you already have

Most integrations do not capture a snapshot inline. One pipeline stage
records cluster state, a later stage resolves or validates against it —
or the snapshot is committed and replayed. `LoadSnapshot` is the entry
point for that case, and needs no cluster for a local file or an
HTTP(S) URL:

```go
snap, err := client.LoadSnapshot(ctx, "./snapshot.yaml", "")
if err != nil {
	log.Fatalf("load snapshot: %v", err)
}

results, err := client.ValidateState(ctx, recipe, snap,
	aicr.WithValidationNoCluster(true))
```

`path` takes a local file, an HTTP(S) URL, or a `cm://namespace/name`
ConfigMap URI; the `kubeconfig` argument resolves the `cm://` form and
is ignored for the other two.

**It fails closed on a document that is not a snapshot** — a wrong
`kind` (an `AICRConfig`, say) or an `apiVersion` this build does not
understand. That gate matters more than it looks: snapshot
deserialization is non-strict, so without it a typo'd path would decode
into an empty `Snapshot`, derive `criteria(any)`, and silently resolve
the generic fallback recipe with exit 0. An empty `kind` is tolerated
for snapshots that predate the field; an empty `apiVersion` is rejected
from v1.0.0 (see
[Deprecations](../user/deprecations.md#empty-apiversion-on-artifacts)).

`Snapshot.Raw` is **not** populated by `LoadSnapshot` — only
`CollectSnapshot` sets it. The source you loaded from is already the
durable artifact.

If you need the bytes, you can read the source again — but that returns
its **current** contents, which for a URL or a ConfigMap (or a file
someone rewrote) need not be what this call parsed. When byte-for-byte
identity with the loaded snapshot matters, such as hashing what you
validated, capture the source contents yourself and load from that
capture instead of re-reading afterward.

### Workload image observations

Find the `workload-images` subtype on the `K8s` measurement in
`Snapshot.Unwrap().Measurements`. Its `items` contain one observation per
regular, init, or ephemeral container. A missing subtype means this
measurement is unavailable, as it is for older snapshots. The existing
`image` summary still reports its original name and tag values.

| Item field | Meaning |
|---|---|
| `context.namespace`, `pod`, `pod-uid`, `container` | Pod and container identity |
| `context.container-type` | `regular`, `init`, or `ephemeral` |
| `context.node` | Node name from the Pod, empty for an unscheduled Pod |
| `context.node-uid`, `node-os`, `node-architecture` | Optional facts read by that node name during capture |
| `data.requested-image` | Full requested image reference, including any requested digest |
| `data.runtime-image-id` | Raw kubelet-reported `imageID`, when present and unambiguous |
| `data.runtime-digest` | Digest parsed from a recognized runtime ID form, when it is a sha256 or sha512 digest |
| `data.status` | `observed`, `status-missing`, `image-id-missing`, or `status-ambiguous` |

Check `workload-images.data.coverage` before interpreting the list.
`complete` means all requested container rows fit and no facts successfully
read from Nodes were dropped for size. `limited` means the 256-row or 64 KiB
compact JSON budget omitted rows or Node facts already read. `partial` means a
later Pod page failed, and earlier observations may also have hit a budget.
`unavailable` means no Pod page was read. Status entries without a matching
requested container do not produce rows.

The byte budget often limits digest-pinned observations to around 100 rows,
depending on reference and field lengths. The collector admits rows in the
order returned by the Pod API, so earlier namespaces can fill the budget
before later ones appear. It sorts the retained rows for output.

Node enrichment runs only after a completed Pod scan (`complete` or `limited`
coverage); `partial` and `unavailable` results carry no Node facts. It attempts
up to eight distinct referenced Nodes concurrently
within two seconds or the remaining collector deadline, whichever is shorter.
Missing node fields can reflect an omitted, failed, or incomplete Node read,
even with `complete` row coverage. If the collector reads Node facts that
would exceed the byte budget, it omits those fields and reports `limited`.
See the [measurement schema](measurement-api.md#k8s-workload-images-shape).

Raw snapshots, full (`--full`) evidence bundles, and operator-stored
snapshots retain these observations, including Pod namespaces, names and UIDs,
Node identity, and full image references that can name private registry paths.
Minimal evidence drops this subtype.

Keep requested and runtime identities separate. A runtime digest's syntax
does not identify its OCI object kind or prove that it matches the requested
image. This point-in-time measurement does not verify signatures, mutable
tags, writable layers, mounted content, or process memory.

### Comparing snapshots for drift

`DiffSnapshots` compares the measurement payloads already held by two facade
snapshots. The comparison is in memory: it does not read a cluster or revisit
the file, URL, or ConfigMap the snapshots came from. The comparison excludes
`K8s.workload-images`, which contains run-scoped Pod identities.

```go
baseline, err := client.LoadSnapshot(ctx, "before.yaml", "")
if err != nil {
	log.Fatalf("load baseline: %v", err)
}
target, err := client.LoadSnapshot(ctx, "after.yaml", "")
if err != nil {
	log.Fatalf("load target: %v", err)
}

result, err := client.DiffSnapshots(ctx, baseline, target, aicr.SnapshotDiffOptions{
	BaselineSource: "before.yaml",
	TargetSource:   "after.yaml",
})
if err != nil {
	log.Fatalf("diff snapshots: %v", err)
}
if result.HasDrift() {
	log.Printf("detected %d change(s)", result.Summary.Total)
}
```

Drift is returned as data, not as an error. `SnapshotDiff.Changes` preserves
added, removed, and modified values, while `Summary` provides aggregate counts.
The source labels are optional output metadata and do not affect comparison.
Use `aicr.WriteSnapshotDiffTable` for the same human-readable table format as
`aicr diff`; JSON and YAML serializers can consume the facade-owned result
directly.

Inputs must retain at least one typed measurement through `LoadSnapshot`,
`CollectSnapshot`, or `WrapSnapshot`. A hand-constructed `&aicr.Snapshot{}` or
a wrapped snapshot with no usable measurement is rejected instead of being
reported as no drift.

### Capturing a snapshot from a live cluster

```go
// CollectSnapshot deploys a snapshotter Job to the target cluster and
// returns the resulting Snapshot. cfg is a facade-owned struct that
// mirrors pkg/snapshotter.AgentConfig field for field; the mirror is
// enforced by TestAgentConfigMirrorsInternal, so a field added upstream
// cannot silently stay at its zero value here.
//
// The returned Snapshot carries the parsed form plus Snapshot.Raw — the
// exact bytes the agent emitted. Persist Raw rather than re-serializing
// the parsed snapshot: a newer agent image can emit fields this module
// version does not model, and a typed round trip drops them silently.
//
// CollectSnapshot itself writes the snapshot nowhere unless AgentConfig.Output
// names a ConfigMap (cm://namespace/name), in which case the agent Job stages
// it there directly. To persist it anywhere else, hand Raw to
// snapshotter.DeliverSnapshot — a file, stdout, a ConfigMap, or a Go template
// render — which is what `aicr snapshot` does.
//
// On AKS, set AKSGPUPoolsPath to an `az aks nodepool list -o json` dump
// on the machine running this client: the pool projection is merged
// controller-side into the returned snapshot, and AKS profile-qualified
// resolution from that snapshot REQUIRES the resulting
// K8s.aks-gpu-pools.gpu-driver reading (a snapshot without it fails
// closed). On OKE, OKEAddonsPath plays the same role from an
// `oci ce cluster list-addons --cluster-id <cluster-ocid> --all --output json`
// dump, merged as the K8s.oke-addons.nvidia-gpu-plugin reading. The same
// dump supplies K8s.oke-addons.nvidia-network-operator, which OKE recipes
// that deploy network-operator require to be absent, so resolving them from
// a snapshot without it fails closed. On GKE, GKEGPUPoolsPath plays the same
// role from a
// `gcloud container node-pools list --cluster <cluster> --format=json`
// dump, merged as the K8s.gke-gpu-pools.gpu-driver-installation reading.
// It's required only when resolving the GKE `bundle-installer` or `dra`
// gpuStack value from a snapshot. The default `gke-default` value needs no pool
// dump.
// Give the Job-backed snapshot its own deadline: contexts cap the
// configured timeouts from the parent side, so reusing the 30-second
// resolve ctx above would override the 5-minute AgentConfig.Timeout.
snapCtx, cancelSnap := context.WithTimeout(context.Background(), 10*time.Minute)
defer cancelSnap()
snap, err := client.CollectSnapshot(snapCtx, &aicr.AgentConfig{
	Kubeconfig: "/path/to/target-kubeconfig",
	// Namespace is the only required field: the Job, its RBAC, and the result
	// ConfigMap are created there, and an empty value is rejected with
	// ErrCodeInvalidRequest before any cluster access. Image is defaulted
	// when empty to the tag matching the Client's WithVersion; it is pinned
	// explicitly here because that is what a version-skew-sensitive or
	// air-gapped deployment wants.
	//
	// JobName is an optional name prefix; leaving it unset defaults to
	// "aicr" with a generated run ID appended, so every run gets its own
	// uniquely named Job without the caller managing that.
	//
	// ServiceAccountName carries two meanings and is EXACT-IF-EXISTS. When
	// a ServiceAccount of exactly that name already exists in Namespace it
	// is used verbatim and the run creates NO ServiceAccount, Role,
	// RoleBinding, ClusterRole or ClusterRoleBinding — and deletes none at
	// cleanup. Otherwise it is a prefix and the run creates and owns the
	// full run-scoped RBAC set. Leaving it unset, as here, keeps the
	// run-scoped default and never probes for an existing ServiceAccount.
	Namespace:       "aicr-snapshot",
	Image:           "ghcr.io/nvidia/aicr:v1.0.0",
	Timeout:         5 * time.Minute,
	Cleanup:         true,
	AKSGPUPoolsPath: "/path/to/aks-gpu-pools.json", // AKS only
	OKEAddonsPath:   "/path/to/oke-addons.json",    // OKE only
	GKEGPUPoolsPath: "/path/to/gke-gpu-pools.json", // GKE bundle-installer and dra only
})
if err != nil {
	log.Fatalf("collect snapshot: %v", err)
}

// NOTE: AgentConfig.GKEGPUPoolsPath is not in v0.22.0 or earlier; pin a
// later release when reproducing this example.
// On AKS, resolve FROM the collected snapshot so the profile selection is
// verified against the recorded pool modes (ResolveRecipeFromSnapshot uses
// the declaration default, azure-managed, which requires pools reading
// Install; gpuStack=operator-managed as below requires a pool dump reading None —
// i.e. pools created with --gpu-driver none). A snapshot whose reading
// mismatches the selection — or that was collected without
// AKSGPUPoolsPath — fails closed.
resolveCtx, cancelResolve := context.WithTimeout(context.Background(), 30*time.Second)
defer cancelResolve()
aksResult, err := client.ResolveRecipeFromSnapshotWithProfile(resolveCtx,
	&aicr.Criteria{
		Service:     "aks",
		Accelerator: "h100",
		OS:          "ubuntu",
		Intent:      "training",
	}, snap, "gpuStack=operator-managed")
if err != nil {
	log.Fatalf("resolve from snapshot: %v", err)
}

// ValidateState runs the validation phases against the resolved recipe +
// observed snapshot. Pass the same kubeconfig you used for snapshot collection
// so that namespace, RBAC, ConfigMap, validator Job, and result operations all
// target that cluster. With no WithValidationPhases option it runs all three
// phases (Deployment, Conformance, Performance) in canonical order.
// Validation runs cluster Jobs per phase and can take well over an
// hour on the performance phase — bound it independently of the short
// resolve context (the SDK's own per-phase caps still apply inside).
valCtx, cancelVal := context.WithTimeout(context.Background(), 2*time.Hour)
defer cancelVal()
// WithValidationTimeout(0) removes the facade's default 75-minute
// operation cap (a per-check ordering guarantee, not a bound on a
// serial all-phase run) so valCtx above is the governing deadline.
results, err := client.ValidateState(valCtx, aksResult, snap,
	aicr.WithValidationKubeconfig("/path/to/target-kubeconfig"),
	aicr.WithValidationTimeout(0))
if err != nil {
	log.Fatalf("validate state: %v", err)
}
for _, r := range results {
	log.Printf("phase=%s status=%s duration=%s", r.Phase, r.Status, r.Duration)
}
```

**Results and error together.** `ValidateState` can return non-nil
`results` **together with** a non-nil error, so an `err != nil` check alone
discards them. When the run is interrupted (`ErrCodeCanceled` for a canceled
`ctx`, `ErrCodeTimeout` for a deadline), the results hold every completed phase
plus the partial current phase. Unstarted checks in it are `skipped`, and the
phase reports a blocking status (`other` unless already `failed`). If
privileged RBAC revocation also fails after either interruption, the error is
`ErrCodeInternal`, wrapping both causes and warning that the cluster-admin
binding may be orphaned. Other errors, such as a later phase's pre-flight
rejection, can also arrive alongside the phases completed before it. Partial
results never mean the run succeeded: inspect both return values, and treat a
non-nil error as a failed run even when the results look complete.

```go
results, err := client.ValidateState(valCtx, aksResult, snap,
	aicr.WithValidationKubeconfig("/path/to/target-kubeconfig"),
	aicr.WithValidationTimeout(0))
for _, r := range results { // may be non-empty even when err != nil
	log.Printf("phase=%s status=%s", r.Phase, r.Status)
}
if err != nil {
	log.Fatalf("validate state: %v", err) // the run did not complete
}
```

When `WithValidationKubeconfig` is omitted or passed an empty string,
`ValidateState` uses the shared default Kubernetes client and its standard
discovery chain: `KUBECONFIG`, `~/.kube/config`, then in-cluster configuration.
When an explicit path is provided, the SDK reloads that kubeconfig and creates a
fresh client for each validation run. The run reuses that client for all of its
Kubernetes operations.

The `recipe` argument to `ValidateState` MUST be the `*RecipeResult`
returned by the same Client's `ResolveRecipe` (or `LoadRecipe`) call —
the unexported internal recipe state is required for constraint
evaluation.

To restrict the run to specific phases, pass `WithValidationPhases` in
the order you want them executed. A repeated phase runs once, at its first
position:

```go
results, err := client.ValidateState(ctx, result, snap,
	aicr.WithValidationPhases(aicr.PhaseDeployment, aicr.PhaseConformance))
```

Valid phase values are `PhaseDeployment`, `PhaseConformance`,
`PhasePerformance` (canonical execution order) and `PhaseScale`. `PhaseScale`
is explicit-only: the default run never includes it, and it must be requested
alone. In this release it resolves and validates the recipe's scale contract and
then returns `ErrCodeInvalidRequest`, because no scale runner exists yet (the
verdict does not depend on the cluster, so retrying it never helps); with
`WithValidationNoCluster(true)` it reports the selected scenarios as skipped.
`Client.PreflightScale` runs the same contract check without a cluster, for a
caller that does cluster work of its own first. An unrecognized phase is rejected with
`ErrCodeInvalidRequest` before any cluster work, so a typo cannot
silently degrade to an empty run.

#### Running the agent as an existing ServiceAccount

`AgentConfig.ServiceAccountName` is **exact-if-exists**, so it carries two
meanings depending on the cluster:

- A ServiceAccount of exactly that name already exists in `Namespace`: the
  agent pod runs as it verbatim, and `CollectSnapshot` creates **no**
  ServiceAccount, Role, RoleBinding, ClusterRole, or ClusterRoleBinding, and
  deletes none at cleanup. It also leaves the namespace alone: it does not
  create, read, or relabel it, so the caller needs no permission on the
  Namespace object.
- Otherwise it is a name prefix and the run creates and owns the full
  run-scoped RBAC set, named `<prefix>-<run-id>`.

Leaving the field empty keeps the run-scoped default and never probes for an
existing ServiceAccount, so a stray ServiceAccount cannot capture a run.

Use the first form when the ServiceAccount must carry EKS IRSA or GKE Workload
Identity annotations: both providers pin trust to the ServiceAccount *name*, so
a run-scoped name can never be trusted by either. Grant it the agent's
permissions once by writing the RBAC manifests and applying them yourself —
the applied objects are permanent and no run cleanup removes them:

```go
// Admin step, run once. Writes manifests into a new snapshot-rbac-<runID>/
// directory under the working directory; it contacts no cluster, applies
// nothing, and does not verify that the ServiceAccount exists.
res, err := snapshotter.WriteAgentRoleManifests(&snapshotter.AgentRolesConfig{
	Namespace:          "gpu-operator",
	ServiceAccountName: "irsa-snapshotter",
	// DiscoverNetwork also renders the one read-only rule live network
	// discovery needs (configuration.net.nvidia.com nicdevices get/list).
	DiscoverNetwork: false,
})
if err != nil {
	log.Fatalf("write agent role manifests: %v", err)
}
for _, obj := range res.Objects {
	log.Printf("wrote %s %s to %s", obj.Kind, obj.Name, obj.Path)
}
// Review the files, then: kubectl apply -f <res.Dir>/
// The annotated irsa-snapshotter ServiceAccount must already exist in the
// namespace; pass the same name as AgentConfig.ServiceAccountName to
// CollectSnapshot so the agent runs as it.
```

Adopting one ServiceAccount across runs waives per-run permission isolation:
concurrent runs sharing it hold the same grants, and the grants (read-only,
including the `DiscoverNetwork` nicdevices read) stay in place until an
operator removes them. See
[Agent Deployment](../user/agent-deployment.md#using-an-existing-serviceaccount-irsa-and-workload-identity)
for the full migration path and teardown commands.

### Loading an existing recipe

When a recipe has already been resolved and persisted (for example a
recipe file checked into a GitOps repo, or a `cm://` ConfigMap URI), load
it back through the same Client with `LoadRecipe` instead of re-resolving
from criteria:

```go
result, err := client.LoadRecipe(ctx, "/etc/aicr/recipe.yaml", "")
if err != nil {
	log.Fatalf("load recipe: %v", err)
}
```

`LoadRecipe` and `AdoptRecipe` compare the catalog the recipe records
(`metadata.catalog`) with the Client's catalog. A recipe from the embedded
catalog of another `aicr` release loads against the embedded catalog. Any
other difference is deprecated: through v1.x the recipe loads, once any
artifact provenance checks have passed, a warning is
logged, and `RecipeResult.CatalogNotice()` returns the deprecation notice.
Read its fields and methods, such as `RemovedIn` and `URL()`, from the
returned value; do not import `pkg/deprecation`. From v2.0.0 both methods
return `ErrCodeInvalidRequest`, except for one case the entry lists as still
loading and two it lists as not settled. See
[Recipes loaded against a different catalog](../user/deprecations.md#recipes-loaded-against-a-different-catalog).

Through v1.x `LoadRecipe` loads the first document of an `aicr.run/v1` recipe
that has a second one, and logs a warning. A final `---` starts a second
document. From v2.0.0 `LoadRecipe` returns `ErrCodeInvalidRequest` for such a
recipe. See
[Recipes with more than one document](../user/deprecations.md#recipes-with-more-than-one-document).

`LoadRecipe` hydrates overlay inputs (`kind: RecipeMetadata`) against the
Client's own data provider and returns a Client-owned `*RecipeResult`
ready for `ValidateState` / `BundleComponents` — it passes the same
ownership check as a `ResolveRecipe` result. An already-hydrated
`RecipeResult` file is returned with its provider bound to the Client. For a
profile-bearing overlay, the effective declaration resolved from that provider
must structurally match the file's declaration after JSON normalization;
otherwise loading fails rather than returning a recipe selected from a
different profile contract.
Note that bundle generation runs blocking preflight validations (for
example `CheckDriverOwnershipCoherence`, which rejects a recipe whose
snapshot recorded `gpuDriverState: absent` under a preinstalled-driver
profile). For recipes carrying `metadata.selectedProfile` (the AKS
family), the remedy is out-of-band: fix or recreate the GPU pools,
recapture the snapshot, and regenerate — the driver-ownership paths are
profile-owned, so `--set` overrides diverging from the selected value
are rejected. Only legacy pre-profile artifacts are remedied through
`--set` override flags, whose SDK surface is `MakeBundle` with
`BundleOptions.Config` — `BundleComponents` takes no overrides, so a
blocked legacy recipe must be bundled through `MakeBundle` (or
regenerated) rather than retried on the same call.
The kubeconfig argument (third parameter) is only needed when the recipe
path (first argument) is a `cm://` ConfigMap URI.

For unit tests that exercise the facade surface without a live
cluster, pass `aicr.WithValidationNoCluster(true)`: every check
reports as "skipped - no-cluster mode" and no Kubernetes resources
are created. The other facade options cover the production-controller knobs:

- `WithValidationKubeconfig`, `WithValidationNamespace`,
  `WithValidationRunID`, `WithValidationCleanup` — the target cluster,
  namespace, and run identity, and whether validator Jobs, ConfigMaps, and
  RBAC are deleted afterwards.
- `WithValidationImagePullSecrets`, `WithValidationTolerations`,
  `WithValidationNodeSelector` — image pulls and scheduling for the
  validation workload pods.
- `WithValidationPhases`, `WithValidationTimeout` — described above.
- `WithValidationFailFast(true)` stops after the first failed phase. By
  default every requested phase runs.
- `WithValidationSkipChecks(names...)` withholds the named checks from every
  phase that runs. Each is reported as skipped rather than dropped. A name
  that matches no validator, or a list that leaves a requested phase with
  nothing to run, is rejected before any cluster work. Not in v0.22.0 or
  earlier.
- `WithValidationCommit`, `WithValidationImageRegistryOverride`,
  `WithValidationImageTagOverride` — resolve validator images against a
  commit SHA, a mirror registry prefix, or a fixed tag. Empty values leave
  the default resolution in place.
- `WithValidatorServiceAccountName(name)` runs the validator Jobs as an
  existing ServiceAccount in the validation namespace instead of a per-run
  ServiceAccount bound to `cluster-admin`, so the caller needs no permission
  to grant `cluster-admin`. The run creates and deletes no ServiceAccount or
  ClusterRoleBinding and does not apply the namespace. It verifies the
  ServiceAccount's `cluster-admin` grant with a `SubjectAccessReview` before
  deploying anything and fails with `ErrCodeNotFound` when it is missing,
  `ErrCodeInvalidRequest` when it disables token automount,
  `ErrCodeUnauthorized` when it is not bound or the caller may not read it or
  create the review, and `ErrCodeCanceled`, `ErrCodeTimeout`,
  `ErrCodeUnavailable` or `ErrCodeInternal` when the check cannot complete.
  Unrelated
  to `ValidateSettings().ServiceAccountName`, which names the snapshot agent's
  ServiceAccount. Not in v1.0.0 or earlier. See
  [Running under a pre-provisioned ServiceAccount](../user/validation.md#running-under-a-pre-provisioned-serviceaccount).
- `WithValidationBundle(dir)` names the directory of the bundle, as
  `aicr bundle` wrote it, that deployed the recipe. The
  `secondary-network-attachment` check then probes the networks that bundle's
  deployer rendered, and its verdict needs a validator image that reads
  validation input version 3. A directory that is not a bundle fails with
  `ErrCodeNotFound`, `--no-cluster` included. The `aicr validate --bundle`
  flag. Not in v1.4.0 or earlier.

`PreflightSkipChecks(ctx, recipe, opts...)` runs only the skip-list guard
from `ValidateState`, with no Kubernetes call, so a caller that does its own
cluster work first can reject an unusable skip list before creating anything.
The CLI does this before deploying a snapshot agent. Pass the same options you
will pass to `ValidateState`; it returns nil at once when no skip list is set.
`PreflightSkipChecks` is not in v0.22.0 or earlier.

`PreflightValidatorServiceAccount(ctx, opts...)` runs only the
`WithValidatorServiceAccountName` check from `ValidateState`: a Get and a
`SubjectAccessReview`, creating nothing. The CLI runs it before deploying a
snapshot agent, so a missing or unbound ServiceAccount is reported before any
object exists. Pass the same options you will pass to `ValidateState`; it
returns nil without contacting the cluster when no name is set or
`WithValidationNoCluster(true)` is. Not in v1.0.0 or earlier.

`MergeReports(results)` merges the per-phase CTRF reports from a
`ValidateState` run into one `*ctrf.Report` (`pkg/validator/ctrf`) stamped
with the Client's version.

`CombinedReport(recipe, phases, results)` is `MergeReports` with the run's
[outcome](../user/cli-reference.md#run-outcome) set at
`results.environment.extra.outcome`, the combined document `aicr validate`
writes. It classifies the run against the checks `recipe` declares. `phases`
are the phases the run requested, in order; empty means deployment, conformance
and performance, so pass the ones you ran, or the others read as `not-run`. A
nil or unresolved recipe fails with `ErrCodeInvalidRequest`. A repeated phase
is listed once, at its first position. Not in v1.5.0 or earlier.

`StrictResultsError(report)` applies
[strict results](../user/validation.md#exit-modes) to a `CombinedReport`
document. It returns nil when the run passes, `ErrCodeInternal` naming each
failing phase when it does not, and `ErrCodeInvalidRequest` when the report is
nil or carries no outcome, as `MergeReports` output does not. The SDK never
applies it on its own. Not in v1.5.0 or earlier.

```go
report, err := client.CombinedReport(rec, phases, results)
if err != nil {
    return err
}
if err := aicr.StrictResultsError(report); err != nil {
    return err
}
```

### CNCF AI Conformance evidence

Four methods render CNCF AI Conformance evidence pages from a CTRF report,
two write and pre-check the complete submission directory, and one composes
the whole submission run, matching
`aicr validate --phase conformance --cncf-submission --evidence-dir`:

- `RenderCNCFEvidence(ctx, report, dir)` writes one markdown file per
  requirement a non-skipped check evidenced, plus `index.md` listing every
  requirement of the checklist, from a CTRF report such as the one
  `MergeReports` returns, against the latest checklist version the build
  carries (`cncf.LatestVersion`). A report from a run that used
  `WithValidationSkipChecks` is refused with `ErrCodeInvalidRequest`: the
  withheld requirements would read `NOT TESTED`, and a run narrower than the
  recipe cannot evidence it.
- `RenderCNCFEvidenceWithOptions(ctx, report, dir, opts)` is the same render
  with the checklist version selected by `RenderCNCFEvidenceOptions`:
  `ConformanceVersion` names it explicitly (`"v1.36"`; an unsupported version
  is refused with `ErrCodeInvalidRequest`), else `KubernetesVersion` (the
  value `Snapshot.KubernetesVersion()` returns) selects the checklist for the
  cluster's minor, or the nearest carried one with a warning when this build
  has none for it (below v1.35 renders v1.35, above v1.37 renders v1.37).
  `Documented` attests requirements the run only observed by public
  documentation (`spec.validate.evidence.cncf.documented`), which
  establishes them for the verdict without changing their status;
  `NotApplicable` declares conditional MUSTs not applicable with a
  justification (`spec.validate.evidence.cncf.notApplicable`; only
  `cluster_autoscaling` today, any other id is refused with
  `ErrCodeInvalidRequest`). The requirement set, levels and descriptions come
  from `pkg/evidence/cncf` (`SupportedVersions`, `ChecklistFor`); a check
  whose requirement the selected version no longer lists (`dra_support` from
  v1.36 on) renders as supporting evidence rather than a requirement row.
- `ValidateCNCFEvidenceOptions(opts)` checks `RenderCNCFEvidenceOptions` the
  way the render will, without rendering: the version resolves, every
  `Documented` entry names a requirement of that version not also in
  `NotApplicable` and carries at least one absolute http(s) URL and a note,
  and every
  `NotApplicable` id is a conditional MUST with a justification. `aicr
  validate` calls it before any recipe, snapshot or cluster work so a bad
  `notApplicable` key fails in milliseconds; the render repeats the check as
  the backstop.
- `RenderCNCFEvidenceWithResult(ctx, report, dir, opts)` is
  `RenderCNCFEvidenceWithOptions` returning the `*CNCFRequirementAggregate`
  (a transparent alias of `cncf.Aggregate`) the pages and index were
  rendered from. **Matching `aicr validate --evidence-dir`
  means this method**, with `KubernetesVersion: snap.KubernetesVersion()`
  from the snapshot `ValidateState` ran against and `NotApplicable` from
  `CNCFEvidenceOptions()`; `RenderCNCFEvidence` alone renders the latest
  checklist whatever the cluster runs. The aggregate is fail-closed and
  scoped by level (see [Requirement status](https://github.com/NVIDIA/aicr/blob/main/docs/conformance/cncf/index.md#requirement-status)):
  `Requirements` holds every requirement in checklist order with its
  `Status` (`passed`, `observed`, `failed`, `not tested`, `not applicable`),
  `Reason`, the `Proof` checks that established a pass, and the result of
  every expected `Checks` entry; `observed` is a pass marked observation-only
  by the check (`extra.observationOnly`) and does not establish a MUST.
  `Passed()` reports whether every applicable MUST passed and
  `IncompleteMusts()` lists those that did not. A
  SHOULD never fails `Passed()`. A report with no submission-required result
  writes nothing, and the aggregate reports every requirement not tested
  except those `NotApplicable` declares, which stay not applicable.

```go
agg, err := client.RenderCNCFEvidenceWithResult(ctx, report, "./evidence", aicr.RenderCNCFEvidenceOptions{
	KubernetesVersion: snap.KubernetesVersion(),
	NotApplicable:     cncfOpts.NotApplicable,
})
if err != nil {
	return err
}
for _, r := range agg.IncompleteMusts() {
	log.Printf("%s: %s (%s)", r.ID, r.Status, r.Reason)
}
```

- `WriteCNCFSubmission(ctx, report, dir, snap, rec, opts)` writes the
  complete submission directory `aicr validate --cncf-submission` writes:
  `PRODUCT.yaml`, `README.md`, `junit.xml`, `e2e.log` and the evidence pages
  under `evidence/`, redacted in one pass (`pkg/evidence/redact`), then
  checked by the pinned upstream validator (`cncf/k8s-ai-conformance`
  `scripts/validate.go`, compiled in at the revision recorded in the README;
  it needs network access to the CNCF landscape and to every URL cited).
  `opts.Vendor` (`CNCFVendor`, the PRODUCT.yaml metadata) is required;
  `opts.Documented` (`CNCFDocumentation` per requirement id) attests
  requirements the run only observed by public documentation, and
  `opts.NotApplicable`, `opts.ConformanceVersion` and `opts.KubernetesVersion`
  are `RenderCNCFEvidenceOptions`'. `snap` and `rec` supply the README's
  platform facts (Kubernetes version, service, OS, node counts, the recipe's
  pinned component versions) and the node names the redaction aliases. The
  directory is written under `<dir>.incomplete` and moved to `dir` only when
  every applicable MUST is established and the validator accepts it, so a
  `PRODUCT.yaml` at `dir` is complete by construction (an empty directory
  that existed before an incomplete run stays empty). Two outcomes are not
  errors: a complete directory (`Complete` true, `Dir` the requested path),
  and an applicable MUST that is not established (a nil error, `Complete`
  false, `Dir` the kept staged copy under `<dir>.incomplete/`, the validator
  not run); the exit status is then the aggregate's `Outcome`, as for the
  pages render. Errors return a nil result: a write error before the
  redaction pass completes removes the staging tree (nothing unredacted is
  left behind); a write error after it, or a validator rejection, is
  `ErrCodeInternal` with the validator's report in the message and the
  redacted staged copy kept; a validator that cannot fetch the landscape is
  `ErrCodeUnavailable`; a `<dir>.incomplete` that appeared since the
  pre-flight is `ErrCodeConflict` and is never removed. The statuses, the export rule for `junit.xml` and
  `e2e.log`, and the manual-attestation rule are documented under
  [Submission directory](https://github.com/NVIDIA/aicr/blob/main/docs/conformance/cncf/index.md#submission-directory).
- `ValidateCNCFSubmissionOptions(opts, dir)` checks `CNCFSubmissionOptions`
  and the directory the way `WriteCNCFSubmission` will, without a run: the
  version resolves, `NotApplicable` and `Documented` are well-formed, every
  required vendor field is present and well-formed (absolute http(s) URLs, a
  mail address, a `k8sConformanceUrl` in the k8s-conformance tree, no
  bracketed placeholder), and `dir` is absent or empty with no stale
  `.incomplete` sibling. `aicr validate` runs it before any check so a bad
  config fails in milliseconds; whether the URLs answer and whether the vendor
  is a CNCF member is the validator's check at the end of the run.

```go
if cncfOpts.Vendor == nil {
	return errors.New(errors.ErrCodeInvalidRequest, "spec.validate.evidence.cncf.vendor is required for a submission run")
}
res, err := client.WriteCNCFSubmission(ctx, report, "./submission", snap, rec, aicr.CNCFSubmissionOptions{
	KubernetesVersion: snap.KubernetesVersion(),
	NotApplicable:     cncfOpts.NotApplicable,
	Documented:        cncfOpts.Documented,
	Vendor:            *cncfOpts.Vendor,
})
if err != nil {
	return err // write, redaction or validator failure; the staged copy is kept
}
if !res.Complete {
	log.Printf("incomplete; staged at %s", res.Dir)
}
return res.Aggregate.Outcome(report, true)
```

- `CollectCNCFEvidence(ctx, recipe, opts)` is the submission run composed
  from the methods above: `CollectSnapshot` deploys the snapshot agent,
  `ValidateState` runs the conformance phase the recipe declares,
  `MergeReports` combines the results and `RenderCNCFEvidenceWithResult`
  writes the evidence pages under `opts.Dir` against the checklist of the
  cluster's Kubernetes minor, or, when `opts.Vendor` is set,
  `WriteCNCFSubmission` writes the complete submission directory there
  instead (`opts.Documented` applies either way). With a vendor, the
  snapshot's Kubernetes version is checked against the carried checklists
  (`ValidateCNCFSubmissionOptions`) between the snapshot and the validator
  run: a submission certifies the cluster's exact minor, so a minor no
  carried checklist matches (1.34 or 1.38 alike) is refused with
  `ErrCodeInvalidRequest` before any validator Job unless
  `opts.ConformanceVersion` names a checklist (`"v1.37"`), which is then
  carried into the write and recorded in the README as selected explicitly;
  the write repeats the check as the backstop. The pages render keeps its
  nearest-checklist fallback. Each stage keeps its own bound (the snapshot its 5-minute
  budget plus grace, the run the 75-minute `ValidateState` default), and
  `opts.Kubeconfig` and `opts.Namespace` (default `aicr-validation`, as
  `aicr validate --namespace`) apply to both the agent and the validator
  Jobs; a caller that needs the agent or validator configured further calls
  the four methods itself. `recipe` is required:
  the conformance checks are selected from it, and a nil recipe is refused
  with `ErrCodeInvalidRequest`. `opts.NotApplicable` declares conditional
  MUSTs not applicable with a justification, exactly as
  `RenderCNCFEvidenceOptions.NotApplicable` and the CLI's
  `spec.validate.evidence.cncf.notApplicable`; it is checked before the
  cluster is touched. The call fails with `ErrCodeInternal` after rendering
  under the rule the CLI applies (`CNCFRequirementAggregate.Outcome`): a
  check that failed or errored fails it, as in any run, and so does an
  applicable MUST requirement that is not established; the aggregation
  itself never fails it on a SHOULD. If the validator run is canceled or
  reaches its deadline, the call returns `ValidateState`'s error before
  rendering; when privileged RBAC revocation also failed, that error is
  `ErrCodeInternal` too, wrapping both causes and warning that the
  cluster-admin binding may be orphaned. Flags never change check execution: the
  verdicts are those `ValidateState` produces.

  Until #3602 the method ran a bash collector that scoped sections with
  `opts.Features` and short-circuited in `opts.NoCluster` mode. Both fields
  remain for shape compatibility and are refused: a non-empty `Features` is
  rejected with `ErrCodeInvalidRequest` naming the removed option, and
  `NoCluster` true is rejected because submission evidence needs a live
  cluster (call `ValidateState` with `WithValidationNoCluster(true)` for an
  offline dry-run). `CNCFEvidenceFeatures()` returns an empty list.

```go
err := client.CollectCNCFEvidence(ctx, rec, aicr.CNCFCollectOptions{
	Dir:                "./cncf-evidence",
	NotApplicable:      map[string]string{"cluster_autoscaling": "fixed-size cluster with no node autoscaler"},
	ConformanceVersion: "", // empty: the cluster's exact minor must be a carried checklist
})
```

None of these methods is in v0.22.0 or earlier. `RenderCNCFEvidenceWithOptions`,
`RenderCNCFEvidenceOptions` and `Snapshot.KubernetesVersion` are not in v1.0.0
or earlier either; `RenderCNCFEvidenceWithResult`,
`ValidateCNCFEvidenceOptions`, `CNCFRequirementAggregate`,
`RenderCNCFEvidenceOptions.NotApplicable`, `CNCFEvidenceOptions.NotApplicable`,
`WriteCNCFSubmission`, `ValidateCNCFSubmissionOptions`, `CNCFSubmissionOptions`,
`CNCFSubmissionResult`, `CNCFVendor`, `CNCFDocumentation`,
`RenderCNCFEvidenceOptions.Documented`, `CNCFEvidenceOptions.Vendor`,
`CNCFEvidenceOptions.Documented`, `CNCFCollectOptions.Vendor`,
`CNCFCollectOptions.Documented`, `CNCFCollectOptions.ConformanceVersion` and
`ValidateCNCFRecipeCoverage` are not in v1.2.0 or earlier.

## Recipe sources

AICR exposes four production recipe sources; pick one via
`aicr.WithRecipeSource`:

| Source | Constructor | Status |
|--------|-------------|--------|
| Embedded | `aicr.EmbeddedSource()` | Production. Uses only AICR's built-in recipe data with no external overlay. |
| Local filesystem | `aicr.FilesystemSource(path)` | Production. Use a directory containing a `registry.yaml` (layered over the embedded recipe data). |
| OCI registry | `aicr.OCISource(repository, digest)` | Production. Pulls one immutable, digest-pinned recipe catalog into a private per-Client workspace, and checks who signed it before extracting it; see [Who published an OCI catalog](#who-published-an-oci-catalog). |
| Composed catalogs | `aicr.ComposedSource(catalogs...)` | Production. Unions several named catalogs by graph; see below. |

`EmbeddedSource` resolves against the recipe data compiled into the
AICR binary — no filesystem path required. Use it when you want AICR's
bundled recipe data and no local overrides. `FilesystemSource`
layers an external directory over that same embedded data, so files in
the directory override their embedded equivalents. The Client reads the
directory once, at construction, and serves every later read from those
bytes, so edits after construction are not seen. The capture takes at most
20,000 files and 128 MiB, VCS metadata included, and only regular files it
is permitted to read. Without an artifact inventory, a directory it refuses still loads
until v2.0.0: the Client reads its files as they are needed, so later edits
can reach it, recipes carry no `metadata.catalog`, and a warning is logged.
An unreadable base values file under an overlay values file is the exception
and fails from v1.6.0. See
[A base values file that cannot be read under an overlay values file](../user/deprecations.md#a-base-values-file-that-cannot-be-read-under-an-overlay-values-file).
`ExternalFilesystemSource` behaves the same way, except on a
case-insensitive filesystem such as the macOS default, where, without an
active artifact inventory, it is read as files are needed and records no
`metadata.catalog`. This case-insensitive fallback
(`recipe.IsCatalogCaseInsensitive`) is not deprecated and stays after
v2.0.0. See
[Catalog identity in recipes](data-extension.md#catalog-identity-in-recipes).

### Composed catalogs

`ComposedSource` unions several named catalogs, the SDK form of the repeatable
`--with` flag. Each argument is one catalog: `aicr.EmbeddedSource()` is the
built-in catalog, named `nvidia`, and `aicr.ExternalFilesystemSource(dir)` is a
directory catalog whose `registry.yaml` declares `metadata.name`.
`aicr.CatalogSource(ref)` maps a `--with` value (`"nvidia"` or a directory) to
the right source.

```go
client, err := aicr.NewClientContext(ctx,
	aicr.WithRecipeSource(aicr.ComposedSource(
		aicr.EmbeddedSource(),
		aicr.ExternalFilesystemSource("/etc/aicr/partner-catalog"),
	)),
)
```

The result does not depend on argument order. Two catalogs that declare the
same name, or define the same component, validator, overlay, mixin or file,
fail `NewClientContext` with an error naming both; so does an overlay whose
`spec.base` or `spec.mixins` entry no composed catalog defines. Leave
`EmbeddedSource` out to compose only directory catalogs, in which case no
embedded file is read. `ComposedSource(...).WithOverride(dir)` layers one more
directory over the composition with last-wins precedence, as `--data` does.
Only the embedded and filesystem sources can be composed in this release.
`Config.RecipeSource` returns a `ComposedSource` when `spec.recipe.catalogs` is
set. See [Composing catalogs](data-extension.md#composing-catalogs).

### Digest-pinned OCI recipe sources

`OCISource` keeps the repository and immutable selector separate. The
repository may start with `oci://`, but must not contain a tag or digest.
The selector must be a complete `sha256:<64-hex-character>` manifest
digest obtained through trusted configuration; tags and implicit `latest`
are rejected.

The accepted artifact is one OCI image manifest with the AICR artifact type,
the canonical empty config, and exactly one gzip-compressed layer. Downloads
and extraction are bounded, content digests are checked while streaming, and
archive traversal, links, devices, oversized content, and malformed catalogs
fail closed before the provider is activated.

OCI sources use credentials from the standard Docker configuration
(`~/.docker/config.json` or `$DOCKER_CONFIG`) and may invoke the configured
credential helper for the selected registry host.

A registry that issues bearer tokens names its token endpoint in the `realm`
of its `WWW-Authenticate` challenge. Every realm must use `https`, or `http`
only when the registry itself was contacted over `http`. A realm on the
registry's own host skips the address check that follows. A realm on a
different host is refused when that host is an IP literal, or resolves through
DNS to any address, that is loopback, link-local, private, unspecified, or
carrier-grade NAT (`100.64.0.0/10`); a failed DNS lookup is allowed. A refused realm fails authentication with an error naming
the host and the address class: `is a ... address` for an IP literal and
`resolves to ...` for a DNS result. The same check applies to the ORAS clients
behind OCI recipe sources, OCI bundle pushes, and evidence fetches; chart
vendoring pulls through Helm and does not use it.

Use `NewClientContext` so caller cancellation and tighter deadlines
propagate through registry authentication, download, extraction, and catalog
validation:

```go
import (
	"context"
	"errors"

	aicr "aicr.run/pkg/client/v1"
)

func useOCIRecipes(ctx context.Context, repository, manifestDigest, tempDir string) (retErr error) {
	client, err := aicr.NewClientContext(ctx,
		aicr.WithRecipeSource(aicr.OCISource(repository, manifestDigest)),
		aicr.WithOCISourceTempDir(tempDir),
	)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, client.Close()) }()

	return client.LoadCatalog(ctx)
}
```

`NewClient` remains a bounded compatibility wrapper. OCI construction
never exceeds `defaults.OCIRecipeConstructionTimeout` (eight minutes), while
`NewClientContext` also honors any shorter caller deadline. Registry staging
and materialization each retain the five-minute
`defaults.OCIRecipePullTimeout` phase ceiling; the larger construction
envelope reserves more than three minutes for materialization and catalog
validation after maximum-jitter pull retries.
`Client.Close` waits for in-flight reads, evicts provider-scoped caches,
and removes only the unique child workspace it owns.

### Who published an OCI catalog

Before `OCISource` extracts a catalog, it checks the signatures attached to the
artifact as OCI referrers against the built-in `nvidia` rule, which admits only
catalogs AICR's release workflow signed. Pass `aicr.WithTrustPolicy(path)`
to admit other publishers through the `oci` catalog rules of an
`EvidenceTrustPolicy`, and to make the check fail closed. The rule format and
the checks are in [Catalog rules](../user/artifact-verification.md#catalog-rules).

```go
client, err := aicr.NewClientContext(ctx,
	aicr.WithRecipeSource(aicr.OCISource(repository, manifestDigest)),
	aicr.WithTrustPolicy("/etc/aicr/catalog-policy.yaml"),
)
if err != nil {
	return err
}
defer func() { retErr = errors.Join(retErr, client.Close()) }()

v := client.CatalogArtifactVerification()
log.Printf("catalog %s admitted by %s, signer %s", v.CatalogName, v.Rule, v.SignerIdentity)
```

**With a policy**, construction fails unless a catalog signature verifies
against the built-in rule or the policy's `oci` rule for the repository, and
the catalog declares the `metadata.name` that rule allows. Nothing is extracted
before a signature verifies. A catalog no rule admits is
`ErrCodeUnauthorized`; one whose signatures could not be checked fails with
that failure's own code. The policy is loaded and validated at construction: a
file that is missing or invalid fails construction with
`ErrCodeInvalidRequest`, and so does an empty path. Every other source loads
and validates the policy, then ignores it. `WithTrustPolicy` does not affect
`VerifyEvidence`, which takes its policy from `EvidenceVerifyOptions.Policy`.

**Without a policy**, `OCISource` runs the same check but loads the catalog
whatever it finds, as it has since v0.14.0. A catalog the check does not admit
is deprecated: construction logs a warning once through `slog`, and v2.0.0
refuses it. The two warnings that say so are, with `<ref>` the repository and
digest passed to `OCISource`:

```text
catalog <ref> is not signed by AICR's release workflow; v2.0.0 refuses it. Pass aicr.WithTrustPolicy with a catalog rule that admits its signer.
catalog <ref> could not be checked: <cause>; v2.0.0 refuses an unverified catalog. Pass aicr.WithTrustPolicy with a catalog rule that admits its signer.
```

Other warnings can appear with them or in their place, for example for a
catalog AICR's release workflow signed whose `metadata.name` is not `nvidia`,
or for a content digest not recorded because the catalog was extracted on a
case-insensitive filesystem; the latter does not stop a catalog being
admitted. See
[`OCISource` loading a catalog no trust rule admits](../user/deprecations.md#ocisource-loading-a-catalog-no-trust-rule-admits).

The check adds work to every `OCISource` construction, with or without a
policy. It lists the artifact's Sigstore bundle referrers, and loads the
Sigstore trust root when a catalog signature is attached. Referrer reads are
capped at 32 referrers and 16 MiB in total. A registry that stalls the
referrers call adds latency. If the construction deadline, or a shorter
deadline of your own context, expires during the call, construction fails with
a timeout. Otherwise, without a policy, a referrer list that cannot be read or
exceeds a cap gives the "could not be checked" warning rather than a failure;
with one, it refuses the catalog.

`Client.CatalogArtifactVerification()` returns the record of the check, an
alias of `pkg/recipe/catalog.ArtifactVerification`: the manifest and content
digests, the catalog name, `Admitted`, the admitting `Rule` and `Signer`, the
signer's identity, issuer and class, the Rekor log index, and `Warnings`. It is
`nil` for every source other than `OCISource`. Without a policy, `Admitted` is
`false` for a catalog that loaded only because nothing enforced the check, and
`Warnings` says why. `ContentDigest` is empty when it could not be recorded.

## Client options

Beyond `WithRecipeSource`, `NewClient` accepts these functional options:

```go
allowLists, err := aicr.ParseAllowListsFromEnv()
if err != nil {
	log.Fatal(err)
}

client, err := aicr.NewClient(
	aicr.WithRecipeSource(aicr.EmbeddedSource()),
	aicr.WithVersion("1.2.3"),
	aicr.WithAllowLists(allowLists),
)
```

- **`WithVersion(version string)`** stamps the given version string into
  resolved recipe metadata (accessible via `result.Resolved().Metadata.Version`).
  Typically the consuming binary's build version.
- **`WithAllowLists(al *AllowLists)`** fences which criteria values the
  Client's resolve path accepts. A resolve whose criteria fall outside
  the allowlist is rejected before the recipe is built. Pass `nil` (or
  omit the option) to allow all values.
- **`ParseAllowListsFromEnv()`** builds an `AllowLists` from the
  `AICR_ALLOWED_ACCELERATORS`, `AICR_ALLOWED_SERVICES`,
  `AICR_ALLOWED_INTENTS`, and `AICR_ALLOWED_OS` environment variables.
  It returns `nil` when none are set — `WithAllowLists` treats a `nil`
  `AllowLists` as allow-all, so the result is always safe to pass straight
  to `WithAllowLists`. It accepts only the built-in criteria values, so it
  rejects a value that only a `FilesystemSource` catalog defines.
- **`WithAllowListsFromEnv()`** reads the same variables, but parses them
  against the Client's own catalog. When the policy comes from those
  variables and the source is not embedded, use it instead of the two options
  above. Construction loads the catalog to learn its values. By default, a
  value that is neither built in nor defined by the catalog fails
  construction; with `AICR_CRITERIA_STRICT=1`, a value only the catalog
  defines fails it too ([strict mode](data-extension.md#strict-mode--gating-the-oss-catalog)).
  Construction does not check that the catalog has a recipe for a value; a
  request for one it has none for fails at resolution. It replaces any
  `WithAllowLists`, so with the variables unset the Client accepts every
  value: a caller whose policy comes from its own configuration keeps
  `WithAllowLists` and does not add this option.
- **`WithRequiredCatalogCapture()`** makes construction fail with
  `INVALID_REQUEST` when a filesystem source cannot be captured, instead of
  loading it uncaptured with no catalog identity. When the capture refuses the
  directory, the error names the reason and the fix. With an artifact
  inventory (`artifacts/inventory.yaml`), composing the inventory captures the
  catalog instead, so a refusal there fails construction with its own error
  and no remedy. A catalog directory the process cannot read or search fails
  earlier, when the directory is first opened, also without a remedy.
- **`WithOCISourceTempDir(parent string)`** selects an existing writable
  parent for an OCI-backed Client's private workspace. It is rejected for
  embedded and filesystem sources. Budget capacity for up to a 64 MiB staged
  compressed layer plus a 128 MiB extracted tree, along with filesystem and
  manifest overhead.
- **`WithTrustPolicy(path string)`** loads the `EvidenceTrustPolicy` at
  `path` and refuses an `OCISource` catalog that none of its catalog rules, nor
  the built-in `nvidia` rule, admits. Other sources ignore it once it loads.
  See [Who published an OCI catalog](#who-published-an-oci-catalog).

A constructed Client reports what it serves:

- **`Client.AllowLists()`** returns a copy of the allowlists that fence its
  resolve path, or `nil` when none were set. With `WithAllowListsFromEnv` this
  is the parsed result. An empty `AllowLists`, as from
  `WithAllowLists(&aicr.AllowLists{})`, restricts nothing but is returned as a
  non-nil empty copy, so check its lists, not only `nil`, to tell whether a
  value is restricted.
- **`Client.CatalogIdentity()`** returns the catalog's mode and content
  digest, as each recipe it resolves records them in `metadata.catalog`. The
  identity is `nil` for a directory that was not captured, and the error is
  set for a nil or closed Client.
- **`Client.CatalogArtifactVerification()`** returns the record of the
  signature check run on an `OCISource` catalog at construction, and `nil` for
  any other source. See [Who published an OCI catalog](#who-published-an-oci-catalog).
- **`Client.VerifyCatalogReferences(ctx)`** checks that the catalog serves
  every values file and manifest its recipes read: each overlay's own recipe
  and the base recipe. It returns `INVALID_REQUEST` naming every missing file
  such a recipe reads, or when an overlay's own recipe does not resolve. A
  registry entry's health check (`healthCheck.assertFile`) is required too,
  whether or not any recipe uses the component. It logs other missing
  references as warnings, and also warns when `MakeBundle` would refuse to copy
  the catalog, for example for
  [a credential in a URL](../user/deprecations.md#credentials-in-urls-of-a-catalog-copied-into-a-bundle).
  It is stricter than `aicr recipe validate`.

`AllowLists` is a facade-owned struct whose `Accelerators`, `Services`,
`Intents`, and `OSTypes` fields are plain `[]string` slices, so callers
can construct one directly without depending on `pkg/recipe`'s enum
identifiers. When you already hold a `pkg/recipe.AllowLists`, use
`aicr.WrapAllowLists` to project it onto the facade shape.

## Resolving from criteria

`ResolveRecipe` takes the stable `RecipeRequest` shape and returns the
facade `RecipeResult` — a deliberately small struct exposing the
`Name`, `Version`, `Components`, and optional `SelectedProfile` of the
resolved recipe. Set `RecipeRequest.Profile` to the exact `name=value`
selection when the resolved composition declares a profile. Empty applies
the declaration's required default; a nonempty selection against an
unprofiled composition fails closed.

`Components` lists enabled (deployable) components only; disabled refs remain
visible via `Resolved().ComponentRefs`. When you
already hold an `*aicr.Criteria` value — for example, a REST handler
that parsed criteria from an incoming HTTP request and wrapped them with
`aicr.WrapCriteria` — use `ResolveRecipeFromCriteria`. Use
`ResolveRecipeFromCriteriaWithProfile` for an explicit selection and
`ResolveRecipeFromSnapshotWithProfile` for snapshot-filtered resolution.
These return the same facade `*RecipeResult`; call `result.Resolved()` when you need the
complete underlying `*pkg/recipe.RecipeResult` (constraints, deployment
order, validation config, metadata):

```go
rec, err := client.ResolveRecipeFromCriteria(ctx, aicr.WrapCriteria(criteria))
if err != nil {
	log.Fatalf("resolve recipe: %v", err)
}

// Facade surface — Name, Version, Components.
log.Printf("recipe %s components: %d", rec.Name, len(rec.Components))
if rec.SelectedProfile != nil {
	log.Printf("profile %s=%s", rec.SelectedProfile.Name, rec.SelectedProfile.Value)
}

// Full upstream shape, when needed.
resolved := rec.Resolved()
log.Printf("recipe constraints: %d", len(resolved.Constraints))
```

For a per-resolution Slurm accounting mode, use
`ResolveRecipeFromCriteriaWithOptions` or
`ResolveRecipeFromSnapshotWithOptions` with
`aicr.WithAccountingMode("customer-managed")`. The original criteria and
snapshot method signatures remain unchanged for source compatibility.

The same two methods take `aicr.WithRuntimeInventoryMode("enabled")` or
`("disabled")`, the SDK form of `aicr recipe --runtime-inventory`. The
selection is recorded in the emitted recipe; an invalid mode, or one the
resolved recipe cannot honor, is rejected when the resolve runs.

h100 GKE kubeflow training recipes ship the `torch-distributed-tcpxo`
runtime, which needs the ordered GPU-NIC network mapping. Set
`RecipeRequest.GKETCPXOInterfaces` on `ResolveRecipe`, or pass
`aicr.WithGKETCPXOInterfaces(value)` to the `WithOptions` methods, in the form
`eth1=<network>,...,eth8=<network>`. It has no default: resolution fails when
the recipe ships that runtime and the mapping is missing, and also when a
mapping is set for a recipe that does not ship it.

### Keeping a prior artifact's namespaces

A component's namespace is re-derived from the registry on every resolve, so
a registry default that moved between two AICR releases relocates a component
that is already running. Helm cannot move a release between namespaces, so the
bundle installs a second copy beside it. Name the prior artifact to keep its
namespaces instead:

```go
result, err := client.ResolveRecipe(ctx, aicr.RecipeRequest{
	Service:     "eks",
	Accelerator: "h100",
	Intent:      "training",
	InheritFrom: "./bundles-v0.17.0", // or a recipe file
	Inherit:     "namespace",
})
```

`RecipeRequest.InheritFrom` is honored by `ResolveRecipe`;
`aicr.WithInheritFrom(ref)` with `aicr.WithInherit("namespace")` is the
equivalent for
`ResolveRecipeFromCriteriaWithOptions` and
`ResolveRecipeFromSnapshotWithOptions`. A bundle directory is read through the
`recipe.yaml` at its root. A component the prior artifact does not name keeps
the registry default. Omit `Inherit` / `WithInherit`, or select `"all"`, to
preserve the prior chart, source, kustomize path and manifest sets as well as
the namespace.

A **bundle directory** carries one thing a recipe file cannot: the merged
values each release installed with, which is where `fullnameOverride` and
`nameOverride` live. In `"all"` mode, the resolve also pins those object names,
writing a `ComponentRef.Overrides` entry only where the inherited name differs
from what this binary resolves. Given a recipe file, namespaces are still
pinned and a warning records that object names were not, because a recipe
stores `valuesFile` as a path resolved against whichever binary reads it.

The same warning, and namespaces only, applies to two kinds of bundle: one
built before v0.22.0, which carries no `bundle-info.yaml` to locate its values,
and a flux bundle whose HelmReleases take `--dynamic` values through
`spec.valuesFrom`. A bundle that names files it does not contain is refused
with `ErrCodeInvalidRequest` instead, since it is incomplete rather than merely
unreadable.

The reference is read when the resolve runs, and it fails closed rather than
silently resolving as a first deploy: a path that does not exist, a directory
holding no `recipe.yaml`, and a `cm://` URI (not supported yet) each return
`ErrCodeInvalidRequest`. Nothing is read from a cluster, so no kubeconfig is
involved.

### Checking an upgrade between two artifacts

`UpgradeCheck` compares two artifacts against the ADR-021 transition records in
this Client's registry. It is the SDK form of
[`aicr upgrade-check`](../user/cli-reference.md#aicr-upgrade-check):

```go
report, err := client.UpgradeCheck(ctx, aicr.UpgradeCheckRequest{
	From:     "./deployed-bundle", // recipe file, bundle directory, cm:// URI, or aicr.FromCluster
	To:       "./recipe.yaml",     // empty re-resolves From's own criteria
	Deployer: "helm",
})
if err != nil {
	log.Fatalf("upgrade check: %v", err)
}
if err := aicr.WriteUpgradeReportTable(os.Stdout, report); err != nil {
	log.Fatal(err)
}
if report.FailsRun() {
	os.Exit(1)
}
```

- `From` takes a recipe file, a bundle directory (read through its
  `recipe.yaml`), or a `cm://` URI. `aicr.FromCluster` reads the installed
  inventory through `Kubeconfig` instead, and then requires `To`.
- `Deployer` scopes the operator steps. It is required for a cluster read, and
  whenever a result is `manual` or `blocked`.
- Object names are compared only when `From` is a bundle directory, because
  only a bundle records the merged values. `report.ObjectNamesCompared` says
  whether they were, and `ObjectNamesSkipped` says why not.
- `report.NotCompared` names the renamed manifests whose renderings in the
  two bundles could not be compared, with the reason. One that no row
  reports as a change counts as unchanged, with a `slog` warning, and fails
  the run from v2.0.0. It leaves out a manifest that one side holds no
  rendering of, such as a templated one in a `flux` bundle, or any when
  `From` or `To` is a recipe file or `To` is empty. Not in v1.5.0 or earlier.
- `ScanAtRisk` (`*bool`) controls the two advisory cluster checks: the scan
  for objects the crossed records name that carry no deployer ownership
  marker, and the CRD owner check, which lists the CRDs the target installs
  from manifest files that another Helm release, or no release, owns, and
  reads every CRD on the cluster to do so; `upgrade.CRDOwnersReport` says
  which CRDs it covers. Nil runs them only on a cluster
  read, a pointer to `true` runs them for any source, and a pointer to
  `false` suppresses both even on a cluster read. A failure of either is
  reported in its section rather than returned as an error, unless the
  caller's own context ended, which returns `ErrCodeCanceled` or
  `ErrCodeTimeout`.
- A Helm-sourced cluster read that reports an ordinary removal with no
  stamp and, under the `helm` deployer, no matching component label
  warns once per run through the process `slog` logger, with `components`,
  `reason`, and `remedy` attributes naming the components whose ownership
  the read cannot establish from a stamp or, under `helm`, AICR's
  component label on the selected deployed record (a label on a failed,
  pending or passed-over record does not count); an Argo CD read never warns.
  A removed row carrying `unreadable` or `dual-driver` unproven records
  is left out of the warning, and nothing logs when no other removal that
  needs a name remains. Absence of a warning does not establish that AICR
  installed the release. There is no report field for that set, so a
  caller whose default handler drops WARN records loses it; treat log
  output as cluster metadata.

`aicr.FromCluster`, `ScanAtRisk`, and `ObjectNamesCompared`/`ObjectNamesSkipped`
are not in v0.22.0 or earlier; pin a later release to use them.

`*UpgradeReport` is a transparent alias of `pkg/upgrade.Report`. Verdicts are
data, not errors: `WriteUpgradeReportTable` renders the table the CLI prints,
and `FailsRun` makes the CLI's `--fail-on-error` decision. A record that cannot
be read or is malformed fails the call rather than reporting `unknown`.

### Refusing an incomplete mirror inventory

`MirrorInventory` returns an inventory even when discovery could not find every
image, such as when a chart does not render. Each such problem is in the
component's `Gaps`. `IncompleteError` turns them into one error, as
[`aicr mirror list`](../user/cli-reference.md#aicr-mirror-list) does:

```go
inventory, err := client.MirrorInventory(ctx, result)
if err != nil {
	log.Fatalf("mirror inventory: %v", err)
}
if err := inventory.IncompleteError(true); err != nil { // false counts only enforced gaps
	log.Fatal(err)
}
```

An invalid image in a manifest is in `Warnings` and is not a gap. `Gaps` and
`IncompleteError` are not in v1.5.0 or earlier.

### Checking a mirror list against a cluster's pods

`MirrorCheck` reports how a mirror list covers the images in exported pod lists.
It is the SDK form of
[`aicr mirror check`](../user/cli-reference.md#aicr-mirror-check):

```go
report, err := client.MirrorCheck(ctx, aicr.MirrorCheckRequest{
	MirrorList: "mirror.json",         // written by aicr mirror list
	Pods:       []string{"pods.json"}, // kubectl get pods -A -o json
})
if err != nil {
	log.Fatalf("mirror check: %v", err)
}
for _, image := range report.Images {
	if image.Coverage != aicr.MirrorCovered {
		fmt.Println(image.Coverage, image.Image, image.Reason)
	}
}
if report.FailsRun(true) { // false lets a mismatch pass
	os.Exit(1)
}
```

An uncovered image is data, not an error. `EmptyPods` names the pods files that
hold no container, and `ListWarnings` the components whose discovery warned when
the list was made. Neither fails the run, so check them where a gap matters.
Not in v1.5.0 or earlier.

### Sweeping stale validation resources

`PlanValidationSweep` and `ApplyValidationSweep` are the SDK form of
[`aicr sweep`](../user/cli-reference.md#aicr-sweep): they find and delete the
per-run resources an interrupted or `--no-cleanup` validation run leaves
behind. The split exists so the caller confirms the exact list that is
deleted:

```go
plan, err := client.PlanValidationSweep(ctx, aicr.SweepOptions{
	Kubeconfig: "", // empty follows the standard chain: flag, KUBECONFIG, ~/.kube/config, in-cluster
	Namespace:  "aicr-validation",
	OlderThan:  2 * time.Hour,
})
if err != nil {
	log.Fatalf("sweep plan: %v", err)
}
for _, o := range plan.Objects {
	fmt.Printf("%s %s/%s: %s (%s)\n", o.Kind, o.Namespace, o.Name, o.Status, o.Reason)
}
// plan.Candidates() is the exact set the apply step attempts. Confirm with
// the operator first — ClusterContext and Server name the cluster — then:
result, err := client.ApplyValidationSweep(ctx, plan)
```

- `PlanValidationSweep` is read-only. `ApplyValidationSweep` re-plans
  against the cluster's current state with the plan's namespace and age
  floor, then deletes only the intersection — candidates a fresh plan still
  marks would-delete — with UID-pinned deletes, so an object recreated
  between plan and apply is left alone and a re-run is idempotent. Before
  deleting run-scoped objects it also lists the run-labeled Jobs and
  watches from the list's ResourceVersion for the
  `defaults.ValidationSweepSettleWindow` (~5m30s — a conservative margin
  over the usual between-checks gap, not a proven bound) for a validator
  Job to appear, because a live run with cleanup on shows no Job between
  its checks; the wait sits between the re-plan's reads and the deletes, so
  a second re-plan re-applies every guard after it. The observation fails
  closed: a watch the apiserver ends before the window elapses aborts the
  apply with `ErrCodeUnavailable` and nothing is deleted. A partial failure
  still returns the report, with the failed objects marked `SweepFailed`,
  alongside an `ErrCodeInternal` naming them.
- `SweepOptions.OlderThan` defaults to `defaults.ValidationSweepMinAge` (2h)
  when zero; negative is rejected. The floor outlasts the facade's whole-run
  cap and the largest embedded single-check envelope (which bounds a test
  namespace's life), not a whole uncapped CLI run; a `--data` catalog that
  raises a check's `timeout` keeps the default unless that timeout plus 4m5s
  exceeds it, and then needs `OlderThan` above that sum; the liveness guards
  (below the default floor, no non-terminal pods in a test namespace — at
  or above the floor an aged namespace cannot belong to a live check and
  leaked workloads never go terminal, so it is deleted with its pods; below
  the floor, no non-terminal gang pod for a Run:ai residue object's run
  token; no
  validator Job carrying the
  run's `aicr.run/run-id` label in any namespace) plus the settle
  observation cover run-scoped objects.
- `SweepReport` and `SweepObject` are facade-owned (not aliases of
  `pkg/validator/sweep`), with the JSON/YAML shape the CLI's `--format`
  output publishes.
- `ApplyValidationSweep` accepts only a report `PlanValidationSweep`
  produced: the marker and the sweep target are unexported fields, so a
  hand-built `SweepReport` — or a plan that round-tripped through JSON,
  which drops unexported fields — is rejected with `ErrCodeInvalidRequest`.
  Re-plan instead of reusing a serialized report.

### Criteria relaxation on the snapshot path

A snapshot resolve is strict by default — every criteria dimension you state
must be honored by an applied overlay, or resolution fails with
`ErrCodeInvalidRequest` and a `details.uncovered` payload.

That is right for criteria a user typed, but wrong for criteria you *derived*
from the snapshot. An overlay tree can be deliberately agnostic to a dimension
(Kind's overlays state no `os`) while `Client.CriteriaFromSnapshot` still
detects a concrete value on the node — nothing in the recipe distinguishes it,
so failing there rejects a legitimate query.

Pass `aicr.WithSnapshotCriteriaRelaxation` and name the dimensions **you
received explicitly**. Anything else is treated as derived, and a coverage
failure limited to derived dimensions is retried once with those cleared:

```go
// Every dimension the snapshot could not determine comes back as the "any"
// wildcard; nothing is guessed.
criteria, err := client.CriteriaFromSnapshot(snap)
if err != nil {
    log.Fatalf("derive criteria: %v", err)
}
criteria.Intent = "training" // the user asked for this one

result, err := client.ResolveRecipeFromSnapshotWithOptions(
    ctx, criteria, snap,
    aicr.WithSnapshotCriteriaRelaxation(aicr.DimensionIntent))
if err != nil {
    log.Fatalf("resolve: %v", err)
}
for _, dim := range result.RelaxedDimensions {
    log.Printf("resolved recipe is broader than requested: %s was relaxed", dim)
}
```

Runnable version: `Example_workflow` in `pkg/client/v1/example_test.go`, which
loads a snapshot, derives criteria from it, resolves, bundles and verifies —
and carries an `Output:` block, so it executes on every test run rather than
only compiling. `ExampleClient_CriteriaFromSnapshot` shows this step on its own,
but reads a snapshot path it does not ship and so is compile-only.

Relaxation is deliberately narrow. Three cases propagate the original coverage
error rather than retrying:

- **A dimension you named.** Relaxing a value the caller asked for would
  silently resolve a different recipe than requested.
- **A constraint-excluded dimension.** An overlay carrying it exists, but the
  observed cluster failed its constraints — a Kubernetes version below the
  overlay's floor, say. Relaxing there converts "your cluster does not meet
  this overlay's requirements" into a broader recipe that resolves cleanly,
  discarding the finding you most need.
- **A relaxation that would leave no stated coverage dimension.** Such criteria
  match every overlay and resolve the generic fallback recipe at exit 0 — the
  fail-open the pre-resolution specificity guard exists to prevent (#1888).
  Note this is not the same as "criteria is empty": a fingerprint-derived
  `nodes` value survives the clear, but no overlay gates on `nodes`, so it
  selects nothing.

The distinction in the second case is *why* the dimension is uncovered: no
overlay states it at all (safe to relax — nothing in the recipe distinguishes
the value) versus an overlay states it but was constraint-excluded (not safe).
The resolver reports which, per dimension, in the coverage error's
`details.uncovered[].constraintExcluded`.

Two more properties:

- **Passing no dimensions is meaningful,** not a no-op: it means every
  dimension was derived and all are relaxable. That is the common case for a
  pure fingerprint query. Presence of the option is what enables the policy, so
  omitting it entirely is how you keep strict behavior.
- **It is snapshot-only.** On `ResolveRecipeFromCriteria` there is no
  fingerprint, so the option is rejected with `ErrCodeInvalidRequest` rather
  than ignored.

Both attempts share the call's timeout budget, and relaxation happens at most
once.

The returned `*RecipeResult` carries:

- `Name`, `Version`, `TranslatedAt` — stable identity
- `Components` — `[]ComponentRef` (Name, Kind, Version, Tag, Source, Chart, Namespace)
- `SelectedProfile` — selected name/value and declaration-wide `OwnedPaths`;
  nil for legacy recipes
- `RelaxedDimensions` — criteria dimensions cleared by
  `WithSnapshotCriteriaRelaxation`. Non-empty only when the first attempt failed
  coverage on derived dimensions **and** the retry succeeded. Every other
  outcome — option not passed, first attempt succeeded, relaxation refused, or
  the retry itself failed — yields either an empty slice or `nil, error` with no
  `RecipeResult` at all, so this field is never the way to detect a failure
- `Resolved()` — the upstream `*pkg/recipe.RecipeResult` for callers that
  need constraints, deployment order, validation config, or metadata
  (e.g., evidence emission). Do not mutate; do not retain past the
  facade `RecipeResult`'s lifetime — marshal first if persistence is
  needed.

`Criteria` is a facade-owned struct whose enum-typed fields project to
plain strings, decoupling the public surface from `pkg/recipe`'s enum
identifiers. Construct one directly or wrap an upstream
`*pkg/recipe.Criteria` via `aicr.WrapCriteria`. Allowlist enforcement
(`WithAllowLists`) applies here just as it does on `ResolveRecipe`; a
`nil` Client, `nil` context, or `nil` criteria each return
`ErrCodeInvalidRequest`, and the same facade-level timeout bounds the
resolve.

`ListCatalog` projects the effective inherited profile declaration on each
entry as `CatalogEntry.Profile`. The summary contains its name, description,
required default, and sorted value names; it is nil when the composition is
unprofiled.

`ComputeHealth(ctx, filter)` scores the structural health (ADR-009) of every
leaf recipe in this Client's catalog, including any external data layered over
it, and returns a `*health.Report` (`pkg/health`). A nil `filter` scores every
leaf; set criteria fields to narrow it. It is the computation behind the health
columns of [`aicr recipe list`](../user/cli-reference.md#aicr-recipe-list), and
it applies its own catalog-wide timeout rather than the resolve cap.

To extract a single value from a resolved recipe, use
`SelectFromRecipeWithContext` with a dot-path selector. It hydrates the
recipe's component values and returns the value at the path; an empty
selector returns the entire hydrated structure, and a `nil` `*RecipeResult`
returns `ErrCodeInvalidRequest`. Hydration reads values files through the
recipe's `DataProvider`, so the context bounds real I/O — cancel it and the
hydration aborts. This is the same call the `aicr query` CLI command and the
REST query handler run:

```go
v, err := aicr.SelectFromRecipeWithContext(ctx, rec, "components.gpu-operator.values.driver.version")
if err != nil {
	log.Fatalf("select: %v", err)
}
log.Printf("driver version: %v", v)
```

`SelectFromRecipe` is the context-less form, kept for source compatibility.
It derives a `defaults.FileReadTimeout`-bounded context internally, so the
reads stay bounded but the caller cannot cancel them. Prefer the
context-aware form wherever a `context.Context` is available.

The **outermost** structured code distinguishes the two failure stages, so a
caller can shape a response without reimplementing hydrate-then-select:
`ErrCodeNotFound` means the selector path does not exist, and any other code
(`ErrCodeInternal`, `ErrCodeTimeout`, ...) means hydration failed. Match with
`errors.As` on the outermost error rather than `errors.Is` — `Is` walks the
wrap chain and would match an `ErrCodeNotFound` cause nested inside a
hydration failure.

`SummarizeRecipe(rec)` returns the overview `aicr query --summary` prints, as
an `*aicr.RecipeSummary` (a transparent alias of `pkg/recipe.Summary`):
identity, criteria, applied overlays, constraints, enabled components in
deployment order, and the validation checks per phase. It performs no I/O and
does not hydrate component values. A `nil` `*RecipeResult`, or one without
internal recipe state, returns `ErrCodeInvalidRequest`.

### Delivering a collected snapshot

`snapshotter.DeliverSnapshot(ctx, raw, snapshotter.SnapshotDelivery{...})`
writes captured bytes to a destination independent of where the agent staged
them:

```go
err = snapshotter.DeliverSnapshot(snapCtx, snap.Raw, snapshotter.SnapshotDelivery{
	Output:     "snapshot.json",                 // file; "" or "-" for stdout; cm://ns/name for a ConfigMap
	Kubeconfig: "/path/to/target-kubeconfig",    // only used for a cm:// Output
	Format:     serializer.FormatJSON,           // "" and FormatYAML deliver the agent's bytes verbatim to a file or stdout
})
```

A `cm://` destination is written, not assumed — including when it differs from
the `AgentConfig.Output` used at collection time. Set `TemplatePath` to render
through a Go template instead of copying bytes; `Output` then names the
rendered report, and `Format` is ignored.

The agent always stages YAML, so `Format` is where a JSON or table rendering
happens. YAML (and the zero value, for callers written before the field
existed) is a byte copy for file and stdout destinations — fields a newer agent
image emits than the calling binary models survive. `FormatJSON` re-encodes the
same keys through a generic map, preserving those fields; `FormatTable` renders
the typed `Snapshot` and is therefore the one format that can drop them.

A `cm://` destination is the exception to the byte copy: the writer derives the
`snapshot.<ext>` data key, the `format` and `timestamp` entries, and the
resource labels from the parsed document, so it re-serializes even for YAML. It
does so deterministically and through a generic map, so unmodeled fields still
survive; only the exact bytes do not. Deliver to a file or stdout when you need
byte-identical YAML.

`WrapResolved` turns a `*pkg/recipe.RecipeResult` — typically one taken from
`RecipeResult.Resolved()` and then projected by the caller — back into a
facade `*RecipeResult` that `SelectFromRecipeWithContext` accepts. The result
is not owned by any `Client`: the bundle, validate, preflight, and evidence
methods reject it, and `Client.MirrorInventory` accepts it by design. Use
`Client.AdoptRecipe` when you need a bundle-able result.

`AdoptRecipe` canonicalizes the artifact `Kind` on the copy it returns: an
absent, empty, or legacy `Recipe` kind is stamped as `RecipeResult`, and any
other kind is rejected with `ErrCodeInvalidRequest`. This keeps a bundle
generated from an externally-decoded recipe reloadable by the file loader. The
caller's own `RecipeResult` is never mutated, and `APIVersion` is validated but
never rewritten.

## Using a committed AICRConfig

A team that has standardized on an `AICRConfig` — the version-controlled
document `aicr --config` reads — can consume the same file from their own
tooling, so the CLI and an embedding runtime agree on the settings by
construction rather than by convention.

```go
import (
	"context"
	"errors"

	aicr "aicr.run/pkg/client/v1"
)

func resolveCommittedConfig(ctx context.Context) (retErr error) {
	cfg, err := aicr.LoadConfig(ctx, "aicr-config.yaml") // path or HTTP(S) URL
	if err != nil {
		return err
	}

	// spec.recipe.data decides how the Client is constructed.
	source := aicr.EmbeddedSource()
	if configured, ok := cfg.RecipeSource(); ok {
		source = configured
	}
	client, err := aicr.NewClientContext(ctx, aicr.WithRecipeSource(source))
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, client.Close()) }()

	// REQUIRED before deriving criteria: loading the catalog is what seeds this
	// Client's registry with the values its overlays contribute. Skip it and a
	// value defined only by spec.recipe.data is still unknown, so the derivation
	// below rejects it.
	if err = client.LoadCatalog(ctx); err != nil {
		return err
	}

	// spec.recipe.criteria, parsed against this Client's registry so a value
	// contributed by a --data overlay validates against the same catalog.
	criteria, err := cfg.RecipeCriteria(client.CriteriaRegistry())
	if err != nil {
		return err
	}
	opts, err := cfg.RecipeResolveOptions() // profile + accounting + runtime inventory + GKE TCPXO interfaces
	if err != nil {
		return err
	}

	_, retErr = client.ResolveRecipeFromCriteriaWithOptions(ctx, criteria, opts...)
	return retErr
}
```

**Config derives options; it never applies them.** A `Config` does not attach
to a `Client` and is never consulted implicitly. Each method returns a
populated value you may then override:

```go
verifyOpts, err := cfg.BundleVerifyOptions()   // from spec.verify
verifyOpts.MinTrustLevel = "verified"          // caller wins, visibly
v, err := client.VerifyBundle(ctx, "./bundle", verifyOpts)
```

That is deliberate rather than incidental. The facade's options are plain
structs, so a field left at its zero value is indistinguishable from one set
to the zero value on purpose — there is no equivalent of the CLI's
`cmd.IsSet`. An implicit merge would have to guess, and would silently hand
the config's value back to a caller who deliberately cleared a setting.
Deriving keeps precedence to one readable line at the call site.

It also mirrors what the CLI does: build options from config, then let an
explicitly-set flag win. The flag half necessarily stays in `pkg/cli`, the
only layer that knows a flag was set.

**Every method is nil-safe.** A nil `*Config` — what you get when no document
was supplied — returns zero values rather than panicking, so derivations can
run unconditionally.

**Criteria values are validated at `RecipeCriteria`, not at `LoadConfig`.**
Whether a value is legal depends on the `CriteriaRegistry`, which is
per-`DataProvider` — so a value your own catalog contributes is unknown until
that provider is built and its catalog loaded. That is why the order in the
example above matters: load, construct, `LoadCatalog`, *then* derive criteria.
Loading checks structure only; a value in no catalog still fails, at the
derive step rather than the load step.

| Method | Reads |
|---|---|
| `BundleVerifyOptions()` | `spec.verify.policy` + `spec.verify.trust` |
| `BundleOptions()` | `spec.bundle.deployment` + `spec.bundle.scheduling` + `spec.bundle.runtimeMetrics` + `spec.bundle.attestation` |
| `BundleInputOptions()` | `spec.bundle.input` + `.output` + `.registry` |
| `ValidateSettings()` | `spec.validate.agent` + `.execution` |
| `ValidateInputOptions()` | `spec.validate.input` + `.execution.failOnError` + `.execution.strictResults` |
| `EvidenceAttestationOptions()` | `spec.validate.evidence.attestation` |
| `CNCFEvidenceOptions()` | `spec.validate.evidence.cncf` |
| `SnapshotAgentConfig()` | `spec.snapshot.agent` + `.execution` (**not** `.output`) |
| `SnapshotOutputOptions()` | `spec.snapshot.output` |
| `RecipeSource()` | `spec.recipe.catalogs` (a `ComposedSource` of `CatalogSource` values), else `spec.recipe.data` |
| `CatalogList()` | `spec.recipe.catalogs`, each entry whole (`nil` when unset) |
| `RecipeCriteria(reg)` | `spec.recipe.criteria` |
| `RecipeResolveOptions()` | `spec.recipe.profile`, `spec.recipe.configuration.slurm.accounting.mode`, `spec.recipe.configuration.runtimeInventory.mode`, `spec.recipe.configuration.gke.tcpxoInterfaces` |
| `RecipeProfile()` / `RecipeAccountingMode()` / `RecipeRuntimeInventoryMode()` / `RecipeGKETCPXOInterfaces()` | the same four, raw, for callers applying their own precedence first |
| `RecipeOutputOptions()` | `spec.recipe.output` |
| `SnapshotPath()` | `spec.recipe.input.snapshot` |
| `IsCriteriaStrict()` | `spec.recipe.criteriaStrict` |
| `IsRequireEvidence()` | `spec.recipe.requireEvidence` |

`IsRequireEvidence()` is a read, like `IsCriteriaStrict()`. It does not change
resolution. After `ResolveRecipe`, call `PublishedEvidenceRequired` to combine
that field with a flag and `AICR_REQUIRE_EVIDENCE` (named by
`aicr.RequireEvidenceEnvVar`), then
`Client.RequirePublishedEvidence` when it reports true. That call rejects a
Client whose recipe source is not `EmbeddedSource()`, including
`FilesystemSource` from `--data` or `spec.recipe.data`, before it checks the
leaf. A committed pointer attests the embedded catalog only. It also rejects
a result the Client does not own, such as one from another Client or from
`WrapResolved`; a result from `LoadRecipe` or `AdoptRecipe` is owned and is
checked as-is. `ResolveRecipe`
itself does not apply the check, so bundle, mirror, and upgrade stay
unaffected.

All five spec sections have a derivation, and every one of them has a
destination. `SnapshotOutputOptions()` projects `spec.snapshot.output` even
though `Client.CollectSnapshot` does not consume it, because the caller
performing delivery does. Needing `Unwrap()` anywhere is worth reporting — it
means a derivation is missing, and `pkg/config` carries no stability
guarantee.

### What `BundleOptions()` does and does not carry

`BundleOptions()` returns 21 bundler settings (those `spec.bundle.deployment`,
`spec.bundle.scheduling` and `spec.bundle.runtimeMetrics` configure, plus the
two attestation flags the bundler itself reads) as plain fields — not a built `Config` — so you read and
override individual settings directly, the same as `ValidateSettings()`. It
also returns `OIDCResolve` (the four signing settings that reach the attester
rather than the bundler):

```go
opts, err := cfg.BundleOptions()
if err != nil {
    return err
}
opts.Nodes = 32 // caller wins, visibly
```

`Config` is still on the struct, as an escape hatch: when you already have a
fully built `*BundleConfig` from something the flat fields cannot express (a
CLI-flag-only setting such as `Version` or `Serial`, or a config object you
mutate in place), set it and it wins outright over the 21 bundler-config flat
fields (`Deployer` through `ArgoCD`) and over `Split`, which follows them
and is caller-set only: no config file setting derives it. `BundleOptions()`
leaves `Config` and `Split` unset. `Config` does NOT override `Attester`, `OIDCResolve`,
`BinaryAttestation`, `OutputDir` or `Timeout`: those five stay
caller-supplied regardless of `Config`, which is why the REST `/v1/bundle`
handler can set `Config` and `OutputDir`/`Timeout` in the same struct
literal and have all three take effect.

The credential for vendoring from a private HTTPS chart repository is not an
option either. `MakeBundle` reads it from the environment of the calling
process, as the CLI does. See
[Vendoring Charts for Air-Gap](../user/cli-reference.md#vendoring-charts-for-air-gap).

`MakeBundle` copies a directory catalog into the bundle, and returns
`ErrCodeInvalidRequest` for one with
[a credential in a URL](../user/deprecations.md#credentials-in-urls-of-a-catalog-copied-into-a-bundle)
or [an overlay or mixin that does not decode](../user/deprecations.md#unreadable-overlays-and-mixins-in-a-catalog-copied-into-a-bundle).

`MakeBundle` renders into a private `.aicr-stage-*` directory, inside
`OutputDir` when it exists and beside it when it does not, and moves the
bundle into `OutputDir` only once it is complete. A call that fails while
rendering removes the stage and leaves `OutputDir` as it found it. A call
that is killed leaves the stage behind. A stage inside an existing
`OutputDir` fails a later call with checksums on until you delete it. A stage
beside a missing `OutputDir` is not detected, so delete it by hand. An
`OutputDir` that holds an earlier bundle is replaced when that bundle's
`checksums.txt` lists a matching `bundle-info.yaml`. An earlier bundle made with
`config.WithIncludeChecksums(false)` is not recognized, so a later call with
checksums on fails on any of its files the new bundle does not write.
Every top-level folder named like a component folder, such as
`001-notes/`, is removed whatever it holds, even when the new bundle does not
write it, and so are the other leftover entries
[Output directory](../user/bundling.md#output-directory) lists. Other content
that is neither part of the earlier bundle nor named like the new bundle's
output fails the call. With `config.WithIncludeChecksums(false)`, nothing
else is checked. A top-level entry the new bundle also writes is replaced
whole, so a directory such as `data/` loses every file the new bundle does
not write, and other top-level entries are kept. A recognized earlier
bundle's `checksums.txt` and attestation files are removed, because they
describe content the new bundle replaced and it carries none of its own. A
`checksums.txt` that does not list a matching `bundle-info.yaml` is kept.
Copy out any file you need before reusing `OutputDir`.

To generate a class-partitioned bundle set ([ADR-018](https://github.com/NVIDIA/aicr/blob/main/docs/design/018-class-partitioned-bundles.md)),
set `Split` and give `OutputDir` a path that does not exist yet; the set is
published there atomically, and the helm deployer is the only one supported:

```go
opts, err := cfg.BundleOptions()
if err != nil {
    return err
}
opts.Split = true
opts.OutputDir = filepath.Join(workDir, "bundles") // must not exist yet
out, err := client.MakeBundle(ctx, rec, opts)
```

`out.OutputDir` is the set root with `recipe.yaml`, `split.yaml`,
`bundle-info.yaml` and `checksums.txt`; `out.Deployment.Steps` holds three
commands per class in `classOrder` (`cd <set>/<class>`, `chmod +x deploy.sh`,
`./deploy.sh`). See [Split a bundle by class](../user/bundling.md#split-a-bundle-by-class)
for the layout, ordering contract and rejections.

The six caller-side fields have their own type, `BundleInputOptions()`, not
because they are declined but because `MakeBundle` never reads them — see the
next section.

Signing follows the same derive-don't-apply rule as everything else: a non-nil
`Attester` wins over `OIDCResolve`, so an explicitly supplied signer is never
silently rebuilt from config. When `Attester` is nil, `MakeBundle` also
requires `Config.Attest()` (when `Config` is set) and `OIDCResolve.Attest` to
agree — a hand-built `BundleOptions` that sets both and disagrees (say,
`config.WithAttest(false)` baked into `Config` while `OIDCResolve.Attest` is
`true`) is rejected with `ErrCodeInvalidRequest` rather than silently
producing unsigned output that looks attested, or deriving a real signer
whose result `Config.Attest()` then discards. `BundleOptions()` itself always
keeps the two in agreement (`opts.Attest` and `opts.OIDCResolve.Attest` come
from the same `spec.bundle.attestation.enabled` value), so this only matters
for a caller who assembles `BundleOptions` by hand.

A KMS key and keyless OIDC are mutually exclusive, and the rule lives where
`spec.bundle` is converted to its typed form rather than in any one derivation:
a whitespace-only `signingKey` is rejected (it must not be blank after
trimming), as is `signingKey` combined with `fulcioURL`. Because that
conversion is what validates the section, a document setting both fails at
`LoadConfig`, for every command that loads a config rather than only the ones
that bundle. That is the same reach a malformed `fulcioURL` has always had. The
`SigningKey` a derivation carries is already trimmed.

This conversion-time rule deliberately does NOT cover `signingKey` combined
with `oidcDeviceFlow`. Conversion happens before the CLI's flag-over-config
merge, so rejecting that pair there would make `--oidc-device-flow=false`
unable to correct a document that sets both — the error would fire before that
flag is ever read.

That pair is rejected one layer later instead, by `ResolveAttester` and
`ResolveAttesterLazy`, which is where KMS-versus-keyless is actually decided
and which every caller reaches after applying its own precedence. The CLI
merges flags first, so a corrected invocation never arrives there in conflict;
an SDK caller that derives `BundleOptions()` straight from a document and calls
`MakeBundle` without merging anything gets `ErrCodeInvalidRequest` rather than a
bundle signed with the KMS key while its device-flow setting was ignored.

The rejection is conditional on attestation being enabled. Both resolvers
short-circuit to a no-op attester when `Attest` is false, before the check —
nothing signs in that case, so there is no mode to conflict over, and
`MakeBundle` returns normally.

`IdentityToken` is not part of that check. A CI environment can populate it
without the caller asking for keyless signing, so a non-empty `SigningKey`
still takes precedence over it rather than failing.

**Device flow needs a prompt writer.** `spec.bundle.attestation.oidcDeviceFlow`
sets `OIDCResolve.DeviceFlow`, but config cannot carry an `io.Writer`, so the
derived value leaves `PromptWriter` nil. Set one before signing or the
verification code the user has to enter goes nowhere:

```go
opts, err := cfg.BundleOptions()
if err != nil {
    return err
}
opts.OIDCResolve.PromptWriter = os.Stderr   // or any caller-owned writer
```

```go
opts, err := cfg.BundleOptions()       // from spec.bundle
if err != nil {
    return err                         // malformed spec.bundle, or mixed
}                                      // KMS + keyless signing settings
opts.OutputDir = "./bundles"           // caller wins, visibly
artifact, err := client.MakeBundle(ctx, rec, opts)
```

Check that first error rather than letting the second assignment overwrite it.
`BundleOptions()` returns a zero value alongside its error, so a swallowed
failure bundles with defaults — no deployer, no overrides, no attestation —
from a document that looked configured.

### What `BundleInputOptions()` does and does not carry

`MakeBundle` takes an already-resolved `RecipeResult` and does not push its
own result anywhere — the caller does, after it returns. `BundleInputOptions()`
carries the `spec.bundle` fields that describe that caller-side work instead:
which recipe to bundle, which image-refs file to write to, where to push the
finished bundle, and how to reach that registry:

```go
input, err := cfg.BundleInputOptions()
if err != nil {
    return err
}
rec, err := client.LoadRecipe(ctx, input.RecipePath, "")
```

| Field | Source |
|---|---|
| `RecipePath` | `spec.bundle.input.recipe` |
| `ImageRefsPath` | `spec.bundle.output.imageRefs` |
| `OutputTarget`, `OutputTargetRaw` | `spec.bundle.output.target`, parsed and raw |
| `InsecureTLS`, `PlainHTTP` | `spec.bundle.registry.insecureTLS`, `.plainHTTP` — the document already chose the push destination in `OutputTarget`, so it is trusted to describe how to reach it too, the same reasoning `EvidenceOptions` and `SignOptions` apply to their own transport fields |

None of these six reach `MakeBundle`; `BundleOptions()` carries what the
bundler itself reads.

One asymmetry worth knowing: `IgnoreTLog` has no config counterpart, so
`BundleVerifyOptions()` always leaves it false. It weakens the trust floor by
dropping the transparency-log requirement, and keeping it command-line-only
means a checked-in file can never silently disable that check.

### What `ValidateSettings()` does and does not carry

`spec.validate` is the one section that does not map to a single destination,
so `ValidateSettings()` carries settings from both `spec.validate.agent` and
`spec.validate.execution` as a plain value, not an option slice, so you read
and override individual fields directly — but not every field it carries
reaches `Client.ValidateState`.
Eleven do, via a matching option: namespace, image pull secrets, node
selector, tolerations, no-cluster, cleanup, phases, skip checks, fail-fast,
timeout, and the validator service account name
(`ValidatorServiceAccountName`, through `WithValidatorServiceAccountName`).
`WithValidationSkipChecks` is not in v0.22.0 or earlier and
`WithValidatorServiceAccountName` is not in v1.0.0 or earlier, so a module
pinned to v1.0.0 has ten and one pinned to v0.22.0 has nine. Four do not: image, job name, service account name and
require-GPU configure the snapshot agent, and `ValidateState` has no option to
accept them through. They ride on `ValidateSettings()`
anyway so a caller building its own validator agent config (the CLI's
`parseValidateAgentConfig`, in particular) can read them with its own
flag-over-config precedence instead of reaching for `Unwrap()` — see the
table below.

```go
opts, ok, err := cfg.ValidateSettings()
if err != nil {
    return err
}
if !ok {
    opts.Cleanup = true // no spec.validate at all: supply a safe default
}
results, err := client.ValidateState(ctx, rec, snap,
    aicr.WithValidationNamespace(opts.Namespace),
    aicr.WithValidationImagePullSecrets(opts.ImagePullSecrets),
    aicr.WithValidationNodeSelector(opts.NodeSelector),
    aicr.WithValidationTolerations(opts.Tolerations),
    aicr.WithValidationNoCluster(opts.NoCluster),
    aicr.WithValidationCleanup(opts.Cleanup),
    aicr.WithValidatorServiceAccountName(opts.ValidatorServiceAccountName),
    // Phases, SkipChecks, FailFast and Timeout map the same way, through
    // WithValidationPhases, WithValidationSkipChecks, WithValidationFailFast
    // and WithValidationTimeout; FailFast and Timeout are pointers, so pass
    // them only when non-nil.
)
```

**The second return is a presence signal, not decoration — skipping it is the
failure mode.** The zero value's `Cleanup: false` is not a safe default: it is
the opposite of the CLI's own default (clean up). A caller that cannot
distinguish "no `spec.validate` at all, supply your own defaults" from
"`spec.validate` is present but silent about cleanup", and always applies the
returned value as-is, leaves the cluster-admin `ClusterRoleBinding` and
validator Jobs active on a plain, no-config invocation — silently, since
nothing errors. That is why the sample above guards the default rather than
the override: `ok` must gate what `Cleanup` becomes when the section is
absent, not whether the caller's own choice is applied — the two look similar
but only one avoids the leak. `ok` is `true` when the section exists at all
(even if silent about every field) and `false` for a nil `Config`, a nil
internal document, or a document that omits the section entirely.
`SnapshotAgentConfig()` returns the same signal for the same reason, guarding
`Privileged` instead of `Cleanup`; see
[below](#what-snapshotagentconfig-does-and-does-not-carry).

The rest of the section has other homes, and knowing which saves a search:

| Field | Home |
|---|---|
| `spec.validate.agent.image`, `.jobName`, `.serviceAccountName`, `.requireGpu` | Still on `ValidateSettings()` (`Image`, `JobName`, `ServiceAccountName`, `RequireGPU`), but not passed to `ValidateState`: they configure the snapshot-capture agent, not the validator Jobs, so a `ValidateState` option here would have nothing to translate into. The CLI reads them directly to build the agent Job. `.validatorServiceAccountName` is not in this row; it reaches `ValidateState` through `WithValidatorServiceAccountName`. |
| `spec.validate.input.recipe`, `.snapshot`, `spec.validate.execution.failOnError`, `.strictResults` | `ValidateInputOptions()`, which targets the CALLER rather than `ValidateState` — see below. |
| `spec.validate.evidence.attestation` | `EvidenceAttestationOptions()`, which targets `EmitRecipeEvidence` rather than `ValidateState` — see below. |
| `spec.validate.evidence.cncf` | `CNCFEvidenceOptions()`, which the caller reads and carries into `RenderCNCFEvidenceWithResult` after `ValidateState`. See below. |

One inversion worth knowing: config says `noCleanup`, the field says
`Cleanup`. `ValidateSettings()` flips it, so `noCleanup: true` becomes
`Cleanup: false`.

### What `ValidateInputOptions()` does and does not carry

`ValidateState` takes an already-resolved recipe and snapshot and reports
check results without acting on them, so the four `spec.validate` fields a
CALLER needs — which recipe and snapshot to validate, whether a failed check
should fail the caller, and whether strict results apply — have no home on
`ValidateSettings()`.
`ValidateInputOptions()` carries them instead, so a caller applying its own
flag-over-config precedence does not need `Unwrap()` to read them:

```go
input, err := cfg.ValidateInputOptions()
if err != nil {
    return err
}
rec, err := client.LoadRecipe(ctx, input.RecipePath, "")
```

| Field | Source |
|---|---|
| `RecipePath` | `spec.validate.input.recipe` |
| `SnapshotPath` | `spec.validate.input.snapshot` |
| `FailOnError` | `spec.validate.execution.failOnError` — a pointer so "config said nothing" stays distinct from an explicit `false`, letting the caller's own default apply, the same pattern the CLI's `--fail-on-error` flag uses to win over a configured value |
| `StrictResults` | `spec.validate.execution.strictResults` — a pointer, nil when config said nothing. A caller that wants the rule applies `StrictResultsError` to the `CombinedReport` result. Not in v1.5.0 or earlier |

None of these four reach `ValidateState`; `ValidateSettings()` carries what
the validator itself accepts.

### What `EvidenceAttestationOptions()` does and does not carry

`spec.validate.evidence` carries two kinds of evidence. This method covers one
of them, and the name says which, so it cannot quietly grow to imply both:

```go
opts, ok, err := cfg.EvidenceAttestationOptions()
if err != nil {
    return err
}
if ok {
    opts.Commit = buildCommit  // caller-owned, no config counterpart
    err = client.EmitRecipeEvidence(ctx, rec, snap, results, opts)
}
```

**`out` is the enable gate, not a zeroing gate.** An empty `out` leaves the
path off (`ok == false`) even when `bom`/`push`/`plainHTTP`/`insecureTLS` are
set, matching the spec field's own contract and what the CLI does — but those
four still populate on the returned `EvidenceOptions`; only `OutDir` stays
empty. `out` can come from somewhere other than this document — the CLI's
`--emit-attestation` flag can supply it while `bom`/`push` are configured —
so zeroing the whole struct whenever `out` is empty would silently drop that
half of the configuration on every run where `out` arrives another way. So
`ok == false` means "config didn't enable the path," never "misconfigured"
and never "config said nothing else" — a malformed section returns an error
instead. That is why there is a `bool` at all: `EmitRecipeEvidence` rejects an
empty `OutDir`, so a zero-value `EvidenceOptions` could not tell you which of
the two happened, and it also could not carry a partially-configured section
for a caller resolving `out` itself to finish.

Five fields project: `out`, `bom`, `push`, `plainHTTP`, `insecureTLS`. The
rest of `EvidenceOptions` stays yours, and the reasons differ:

| Field | Why it is not derived |
|---|---|
| `Commit` | Names the running binary, not the document. The predicate records it as `aicrCommit`. Set it after deriving. |
| `Phases`, `FailFast`, `FailOnError`, `StrictResults`, `ChecklistVersion` | Describe the run that produced the results, so the caller passes what it ran with. See [Signing artifacts](#signing-artifacts). |
| `OIDCResolve` | Excluded by the spec itself. A keyless-signing identity token is a short-lived secret and must not sit in a version-controlled file, and the signing mode it selects (a KMS `SigningKey`, private Sigstore endpoints) is set per invocation; resolve it at sign time. |
| `NoSign`, `Full`, `AllowMutableValidatorTags` | Command-line-only, for the same reason as `IgnoreTLog` and `failOnError`. All three weaken the **artifact** — `NoSign` pushes an unsigned bundle, `Full` ships unredacted payloads, `AllowMutableValidatorTags` lets the predicate name validator images that can later resolve to different code — and a checked-in file that can silently disable signing or provenance is a supply-chain downgrade no reviewer would see in a diff. |

**Why `plainHTTP` and `insecureTLS` project anyway.** They weaken a run too, so
the rule above is not "config may never weaken anything" — stated that broadly
it would be contradicted by two of the five fields that do project. The line is
the *artifact* versus the *hop*.

Both configure the transport to a registry the same document already names in
`push`. A document trusted to choose the destination is trusted to describe how
to reach it, which is why `EvidenceOptions` and `SignOptions` carry these while
the bundler's own options do not — `MakeBundle` never reaches a registry (see
[`spec.bundle.registry`](#what-bundleinputoptions-does-and-does-not-carry)).

Neither field changes what the bundle attests or whether it is signed, and that
is structural rather than a promise: both reach only the OCI transport, never
the Fulcio/Rekor signing call and never predicate or redaction construction.

How the subject digest is pinned differs by path, and neither path reads it back
from the weakened hop. Emit-and-push binds the digest computed locally while
packaging, before any push begins. Signing an already-pushed artifact
(`aicr evidence sign`) resolves the digest at pull time instead, but the pull is
content-addressed and the materialized digest is checked for equality against
the value the original packaging run recorded, failing closed on mismatch.

So a tampered hop can corrupt or break the transfer; it cannot make the
signature vouch for content that was never packaged.

That is narrower than "harmless". A committed `plainHTTP` or `insecureTLS` does
weaken that hop, and it widens the threat model rather than just restating it:
redirecting `push` needs a malicious document, whereas downgrading TLS on a
destination the operator believes is protected only needs someone on the
network path. It is accepted because the destination is already the document's
call. Treat it as a reviewable transport decision, not as evidence that
excluding `NoSign` and `Full` is arbitrary.

### What `CNCFEvidenceOptions()` does and does not carry

`spec.validate.evidence` carries two kinds of evidence; `CNCFEvidenceOptions()`
covers the other one — CNCF AI Conformance submission evidence, gated behind
`--evidence-dir` / `--cncf-submission`:

```go
cncfOpts, err := cfg.CNCFEvidenceOptions()
if err != nil {
    return err
}
evidenceDir := cncfOpts.Dir // caller applies its own flag-over-config precedence
```

Unlike `EvidenceAttestationOptions()`, it does not map onto one method's
options. The caller applies its own flag-over-config precedence, the same way
`SnapshotOutputOptions()` and `ValidateInputOptions()` do. `Dir` and
`CNCFSubmission` require each other, which the CLI enforces and a Go caller
applies itself; when both are set, `Dir` goes to
`RenderCNCFEvidenceWithResult` after `ValidateState`, with
`KubernetesVersion` from the snapshot and `NotApplicable` carried into
`RenderCNCFEvidenceOptions`, which is what the CLI does, and the aggregate it
returns decides the run's outcome through `agg.Outcome(report, failOnError)`,
which fails on any failed or errored check in the merged report (mapped to a
requirement or not) and adds the requirement verdict; gating on
`IncompleteMusts()` alone would pass a run in which `platform-health` or a
Slinky health check failed. `Features` is always
nil: `spec.validate.evidence.cncf.features` was removed with the collector
script (#3602) and a document that sets it fails to load.
`CNCFEvidenceOptions()` returns the zero value (never an error) for an absent
section, and an error only when `spec.validate` is present but malformed.

### What `SnapshotAgentConfig()` does and does not carry

`AgentConfig`'s fields are exported, so unlike the bundle path there is no
options slice — derive it, then set any field directly. The returned
`*AgentConfig` is never nil, even for a nil `Config`:

```go
agent, ok, err := cfg.SnapshotAgentConfig()
if err != nil {
    return err
}
agent.Kubeconfig = kubeconfigPath // caller-owned, no config counterpart —
                                  // set unconditionally, not gated on ok
if !ok {
    agent.Privileged = true // no spec.snapshot at all: supply a safe default
}
snap, err := client.CollectSnapshot(ctx, agent)
```

Three mappings are transforms rather than copies, and two of them fail
silently if you reimplement them by hand:

| Field | Behavior |
|---|---|
| `noCleanup` → `Cleanup` | **Inverted**, same as `spec.validate` |
| `privileged` → `Privileged` | **Defaults to true** when config says nothing. The resolved field is a pointer so unset stays distinct from an explicit `false`; treating nil as `false` drops privileges the collector needs, and it surfaces as missing data rather than an error |
| `requests`, `limits` | Parsed from raw `name=quantity,...` strings. `Resolve()` deliberately leaves them unparsed, so a malformed value errors here instead of becoming an empty `ResourceList` |

The whole `spec.snapshot.output` section is **not** projected, and that is
deliberate. Output describes *delivery*; `AgentConfig` describes the collection
Job.

- `output.format` is applied at delivery. The Job always stages YAML in a
  ConfigMap, so a format routed through `AgentConfig` would be silently ignored
  (#2398).
- `output.path` and `output.template` are **not** `AgentConfig.Output` and
  `.TemplatePath`. Any `Output` value that is not a `cm://` URI stages to an
  internal ConfigMap and delivery becomes yours, so projecting a file path
  there would look configured and write nothing.

Deliver with `snapshotter.DeliverSnapshot`, passing `Snapshot.Raw`.

`OS` is parsed through the criteria registry rather than copied, matching what
the CLI does with `--os`. An unparsed `Talos` would miss the agent's exact
`talos` check and select incompatible host mounts, and an undocumented value
errors here instead of traveling.

`Kubeconfig`, `Debug`, `ClusterConfigPath`, `AKSGPUPoolsPath`,
`OKEAddonsPath`, `GKEGPUPoolsPath`, `DiscoverNetwork`, `RunID` and `NameBase` have no config
counterpart and stay
zero — they are per-invocation or caller-owned.

**A document with no `spec.snapshot` yields a zero value, which is not a
working configuration** — `Privileged` is false, which the collector generally
needs true. That is deliberate: defaults apply when the section exists and is
silent about a field, but a document that made no snapshot decisions at all
does not get decisions invented for it. Supply your own defaults in that case,
as the CLI does from its flag defaults.

**The second return, `ok`, is the presence signal that resolves this — skip it
and the failure mode is silent.** `ok` is `true` when `spec.snapshot` exists at
all (even if silent about every field) and `false` for a nil `Config`, a nil
internal document, or a document that omits the section. A caller that always
applies the returned `*AgentConfig` as-is, without checking `ok`, cannot tell
"no `spec.snapshot`, supply your own defaults" from "`spec.snapshot` decided
every field, apply them as-is" — both produce a populated, non-nil
`*AgentConfig` — and silently drops privileges the collector needs on the
common no-config case. `ValidateSettings()` returns the same signal for the
same reason, guarding `Cleanup` instead of `Privileged`; see
[above](#what-validatesettings-does-and-does-not-carry).

### What `SnapshotOutputOptions()` does and does not carry

`CollectSnapshot` never reads `spec.snapshot.output` — the whole section
describes *delivery*, which `SnapshotAgentConfig()` deliberately excludes (see
above): the Job always stages YAML in a ConfigMap, so a format routed through
`AgentConfig` would be silently ignored (#2398). `SnapshotOutputOptions()`
carries the three fields a caller needs AFTER `CollectSnapshot` returns, to
write the snapshot where the document asked:

```go
out, err := cfg.SnapshotOutputOptions()
if err != nil {
    return err
}
err = snapshotter.DeliverSnapshot(ctx, snap.Raw, snapshotter.SnapshotDelivery{
    Output:       out.Path,
    Format:       serializer.Format(out.Format),
    TemplatePath: out.Template,
})
```

| Field | Source |
|---|---|
| `Path` | `spec.snapshot.output.path` |
| `Format` | `spec.snapshot.output.format` (`yaml`, `json`, or `table`), validated by the loader |
| `Template` | `spec.snapshot.output.template`, a Go template rendered instead of the structured formats; requires `Format` `yaml` |

Returns the zero value — never an error — for a nil `Config`, an absent
`spec.snapshot`, or an absent `output` block, since delivery is optional. None
of these three reach `CollectSnapshot`; `SnapshotAgentConfig()` carries what
the collection Job itself reads.

### What `RecipeOutputOptions()` does and does not carry

`ResolveRecipe` and `LoadRecipe` never see `spec.recipe.output` either, for the
same reason `CollectSnapshot` never sees `spec.snapshot.output`: writing the
resolved recipe is a caller decision made AFTER resolution returns, not part
of resolving it. `RecipeOutputOptions()` carries the two fields:

```go
out := cfg.RecipeOutputOptions()
if out.Path != "" {
    // write rec to out.Path in out.Format, mirroring `aicr recipe --output`
}
```

| Field | Source |
|---|---|
| `Path` | `spec.recipe.output.path`. Empty when unset. |
| `Format` | `spec.recipe.output.format`. Empty when unset, leaving the caller's own default in place. |

Unlike every other derivation on `Config`, `RecipeOutputOptions()` returns no
error: the underlying accessors are nil-safe and perform no parsing, so
nothing here can fail. A nil `Config` or an absent `spec.recipe.output` each
yield the zero value.

## Verifying artifacts

Every artifact AICR produces can be checked back through the same facade,
so an integrator never has to reach into `pkg/bundler/verifier`,
`pkg/evidence/verifier`, or `pkg/recipe/catalog` to establish trust.

### Verifying a bundle

`VerifyBundle` checks a bundle's checksums and attestation chain, then
evaluates the policy assertions you supply:

```go
verification, err := client.VerifyBundle(ctx, "./my-bundle", aicr.BundleVerifyOptions{
	MinTrustLevel:  "verified",
	RequireCreator: "release@nvidia.com",
})
if err != nil {
	log.Fatal(err) // could not verify: missing bundle, bad trust root, bad options
}
if verification.PolicyFailure != "" {
	log.Fatalf("policy not met: %s", verification.PolicyFailure)
}
if len(verification.Report.Errors) > 0 {
	log.Fatalf("verification failed: %v", verification.Report.Errors)
}
log.Printf("trust level %s, created by %s",
	verification.Report.TrustLevel, verification.Report.BundleCreator)
```

A failed policy is **data, not an error**: the call still returns the
full `Report` so you can log or render why the bundle fell short. A
non-nil error means verification could not run at all.

`MinTrustLevel` is the one field whose empty value is not "no
constraint". Leaving it empty means `"max"` — auto-detect the highest
level this bundle could achieve and require it. Naming a level
explicitly (`aicr.TrustLevels()` returns the valid values) can *lower*
the floor as readily as raise it.

Verification is offline: the chain resolves against the locally cached
or embedded Sigstore trusted root. The one network path is a KMS URI in
`Key`, which makes a live `GetPublicKey` call.

`BundleVerifyOptions` mirrors the [`spec.verify`](../user/cli-config.md#specverify)
section of an `AICRConfig` field-for-field — the first three fields come from
`spec.verify.trust`, the next three from `spec.verify.policy` — so a
team that has standardized on a committed policy can populate this
struct without a translation table. `IgnoreTLog` deliberately has no
config counterpart: it drops the transparency-log requirement, and
keeping it out of the schema means a checked-in file can never silently
disable that check.

### Verifying evidence

`VerifyEvidence` checks a recipe-evidence bundle's signature and hash
chain. The input is auto-detected as a pointer file, an OCI reference,
or an unpacked directory:

```go
result, err := client.VerifyEvidence(ctx, aicr.EvidenceVerifyOptions{
	Input: "recipes/evidence/h100-eks-training/eks/sha256-abc.yaml",
})
if err != nil {
	log.Fatal(err) // verification could not be attempted
}

switch result.Exit {
case aicr.EvidenceExitValidPassed:
	log.Printf("valid: %s", result.RecipeName)
case aicr.EvidenceExitValidPhaseFailures:
	log.Printf("evidence sound, but recorded phases failed")
case aicr.EvidenceExitInvalid:
	log.Fatalf("bundle invalid")
case aicr.EvidenceExitIncomplete:
	if result.FailureCause != nil && result.FailureCause.Class == aicr.EvidenceCauseCanceled {
		log.Fatalf("run canceled before a verdict")
	}
	log.Fatalf("no verdict reached") // result.FailureCause.Hint says why
}

fmt.Print(aicr.RenderEvidenceMarkdown(result))
```

An invalid bundle is a verdict, not an error — branch on `Exit`. The
`EvidenceExitIncomplete` case is the one worth handling separately: it
means "we could not check this", which is different from "we checked it
and it failed".

Set `EvidenceVerifyOptions.StrictResults` to apply
[strict results](../user/cli-reference.md#aicr-evidence-verify): a bundle that
would get `EvidenceExitValidPassed` and has findings gets
`EvidenceExitValidPhaseFailures` instead, and no other verdict changes.
`EvidenceVerification` carries three fields for this:

- `Outcome`: the run's [outcome](../user/cli-reference.md#run-outcome),
  recomputed from the bundled recipe and reports. Nil when the recount did not
  run or did not complete, or could not decode them.
- `StrictFindings`: what fails strict results, set whether or not
  `StrictResults` is on. Empty when the results pass, or the recount did not
  run or did not complete.
- `StrictResults`: true when the option was set.

`result.HasPhaseFailures()` reports whether any phase recorded a failed or
other result. With `EvidenceExitValidPhaseFailures`, false means strict results
alone set the verdict.

The SDK logs no notice about findings, so read `StrictFindings` to learn that a
passing bundle would fail under strict results.

Evidence signed with a KMS key (`OIDCResolve.SigningKey` on
`EvidenceOptions` or `EvidencePublishOptions`) verifies with `Key`, a KMS
URI or a PEM public-key path; `result.Signer` then reports issuer `key` and
the key's `sha256:` fingerprint. `Key` is the signer pin, so setting it with
`ExpectedIssuer` or `ExpectedIdentityRegexp` is an error, as is
`IgnoreTLog` without `Key`. `TrustRoot` adds a private Sigstore root for
evidence signed against a private Fulcio/Rekor. A bad key or trust root
returns an error, not a verdict.

Set `Policy` to the path of an
[EvidenceTrustPolicy](../user/artifact-verification.md#evidence-trust-policy)
file to name who may sign evidence. It cannot be combined with
`ExpectedIssuer`, `ExpectedIdentityRegexp`, `Key` or `IgnoreTLog`; empty means
no policy. A file that cannot be loaded returns an `ErrCodeInvalidRequest`
error, not a verdict, while a signer or bundle the policy refuses is
`EvidenceExitInvalid` with `FailureCause.Class` `"policy"`.

`EvidenceVerification.Trust` records the trust the run applied, with or without
a policy: `Source` (`policy`, `flags` or `none`), `Policy`, `Catalog`, `Signer`,
`Class` and `Warnings`. It is nil when the bundle could not be read. See
[Flags and the trust block](../user/artifact-verification.md#flags-and-the-trust-block).

Pair it with `RecipeDigest` to detect evidence that has gone stale
against the recipe on your branch:

```go
current, err := client.RecipeDigest(ctx, aicr.RecipeDigestOptions{
	Path: "recipes/overlays/h100-eks-training.yaml",
})
if err != nil {
	log.Fatal(err)
}
if result.Predicate.Recipe.Digest != current {
	log.Fatal("evidence is stale: the recipe changed since it was signed")
}
```

### Verifying the recipe catalog

`VerifyCatalog` recomputes the deterministic digest over the Client's
recipe catalog and verifies it against the Sigstore bundle shipped as
the `recipe-catalog.sigstore.json` release asset:

```go
catalog, err := client.VerifyCatalog(ctx, "./recipe-catalog.sigstore.json",
	aicr.CatalogVerifyOptions{})
if err != nil {
	log.Fatalf("catalog verification failed: %v", err)
}
log.Printf("catalog sha256:%s signed by %s", catalog.Digest, catalog.Identity)
```

The digest is computed over **this Client's** `DataProvider`, not the
process-wide embedded catalog. A Client built on `EmbeddedSource()`
verifies the catalog the AICR release workflow signed. A Client whose source
layers external data over the embedded tree is verifying different content, so
verification will not match the released signature — that is the
correct answer to "is the catalog I am resolving against the signed
one", not a bug.

`aicr.CatalogVerification` and `VerifyCatalog` are about the embedded
catalog's release signature only. To check an OCI or directory catalog
against catalog rules without loading it, use `VerifyCatalogArtifact`.

### Verifying a third-party catalog

`VerifyCatalogArtifact` checks who published an OCI or directory catalog,
without loading it into the Client, and returns the same
`CatalogArtifactVerification` record that
[`OCISource`](#who-published-an-oci-catalog) keeps. It is the SDK form of
`aicr recipe verify-catalog --ref` and `--dir`. Set exactly one of `Ref` and
`Dir`:

```go
v, err := client.VerifyCatalogArtifact(ctx, aicr.CatalogArtifactVerifyOptions{
	Ref:    "ghcr.io/example/catalogs/partner-x@" + manifestDigest,
	Policy: "/etc/aicr/catalog-policy.yaml",
})
if err != nil {
	log.Fatalf("catalog refused: %v", err)
}
for _, w := range v.Warnings {
	log.Printf("warning: %s", w)
}
log.Printf("%s admitted by %s, content %s", v.CatalogName, v.Rule, v.ContentDigest)
```

- **`Ref`** is a digest-pinned OCI reference, `registry/repository@sha256:<hex>`,
  with an optional `oci://`; a tag is refused. It is pulled and checked as
  `OCISource` checks it under `WithTrustPolicy`, always failing closed: without
  `Policy`, only the built-in `nvidia` rule applies, so any other catalog is
  refused. It is staged beneath the `WithOCISourceTempDir` parent when the
  Client has one, and everything pulled is removed before the call returns.
- **`Dir`** is a local catalog directory, read without the embedded catalog
  under it. It requires `Policy`, and is admitted only by a `dir` rule whose
  `match.digest` is its content digest and whose name is its `metadata.name`.
  On a case-insensitive filesystem the digest cannot be computed, and the
  directory is refused.
- **`Policy`** is the path to an `EvidenceTrustPolicy`. A policy is never read
  from the catalog itself.

A catalog no rule admits is `ErrCodeUnauthorized`. Options that do not validate,
and a policy that does not load, are `ErrCodeInvalidRequest`. The record's
`Warnings` are returned, not logged: present them yourself. The signature check
itself can still log a warning through `slog` when it cannot resolve a `key` or
`kms` signer, or when a `key` or `kms` signer admits a signature without a
transparency log entry under `transparencyLog: ignore`. The Client's own recipe
catalog is not consulted, so a Client built on any source can verify any
catalog.

### Requiring evidence for a third-party catalog

`RequireCatalogEvidence` admits a recipe resolved from a third-party catalog
only when an [EvidenceIndex](../user/artifact-verification.md#evidence-index)
lists evidence for it that passes the
[admission rule](../user/artifact-verification.md#admission-rule) under your
policy. It is the SDK form of `aicr recipe --require-catalog-evidence`.
`ResolveRecipe` does not call it, and `RequirePublishedEvidence` is unchanged.

```go
v, err := client.RequireCatalogEvidence(ctx, result, aicr.CatalogEvidenceOptions{
	Index:  "evidence-index.yaml",
	Policy: "/etc/aicr/catalog-policy.yaml",
})
if err != nil {
	return err
}
log.Printf("admitted by %s@%s, signer %s (%s)",
	v.Entry.Bundle.OCI, v.Entry.Bundle.Digest, v.SignerIdentity, v.Class)
```

`CatalogEvidenceOptions` has `Index` and `Policy`, both required, and an
optional `TrustRoot` (a private `trusted_root.json` added to the public-good
root). The returned `CatalogEvidenceVerification` holds `Recipe` (the resolved
recipe's name, whose v4 digest selected the entry, or that digest when the
recipe derives no name), `Entry`, `Signer` (the signer rule), `Class`,
`SignerIdentity`, `Verdict` and `Phases`. Show `Recipe`, not `Entry.Recipe`,
which nothing verifies.

The Client's source decides how the catalog is admitted:

| Source | Requirement |
|--------|-------------|
| `FilesystemSource`, `ExternalFilesystemSource` | A `dir` rule pins the directory's standalone content digest. The directory is captured again and must hold the files the Client captured when it was built; a change is `ErrCodeConflict`. |
| `OCISource` | The Client was built with `WithTrustPolicy` and admitted the catalog then. `Policy` must hold the same policy content, at any path, and select the same rule. Another policy is `ErrCodeInvalidRequest`. |
| `EmbeddedSource`, `ComposedSource` | `ErrCodeInvalidRequest`. |

A catalog the policy does not admit, no entry for the recipe's digest and the
catalog name, or a refused entry when none passes, is `ErrCodeUnauthorized`.
When no entry could be checked, the error carries the first entry's code, such
as `ErrCodeNotFound`. A nil result is `ErrCodeInternal`, and a result this
Client did not produce is `ErrCodeInvalidRequest`.

`AddCatalogEvidence` is the SDK form of `aicr evidence index add`, run by the
catalog publisher. It verifies the bundle and adds an entry, creating the index
file when it is missing. It returns the `CatalogEvidenceEntry` and whether it
added it:

```go
digest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
entry, added, err := client.AddCatalogEvidence(ctx, aicr.CatalogEvidenceAddOptions{
	Index:   "evidence-index.yaml",
	Bundle:  "ghcr.io/example/evidence@" + digest,
	Catalog: "partner-x",
	Policy:  "/etc/aicr/catalog-policy.yaml",
})
```

`Index`, `Bundle`, `Catalog` and `Policy` are required. `Name` (default
`Catalog`) names an index the call creates, and `TrustRoot` is as above.
`CatalogDigest`, `sha256:<hex>`, selects the `dir` rule whose `match.digest`
equals it, as `RequireCatalogEvidence` does for a catalog directory (for an
`OCISource` catalog the gate selects an `oci` rule by repository). Without it,
rules named `Catalog` whose `evidence` blocks differ are
`ErrCodeInvalidRequest`; rules without a block are ignored (see
[Adding an entry](../user/artifact-verification.md#adding-an-entry)). The
Client's own recipe source is not consulted. An entry identical in every field
to a listed one is returned with `added` false and the file is not written, so
a call can be repeated. One with the same recipe digest, catalog and bundle
digest that differs in another field is `ErrCodeConflict`. Concurrent calls on one file are not serialized.

Both calls are bounded by `defaults.CatalogEvidenceTimeout` (10 minutes).

### Verifying the binary

`VerifyBinaryAttestation` proves an `aicr` binary was built by the AICR
release workflow (`on-tag.yaml`) in `NVIDIA/aicr`. It is package-level rather than a `Client` method because it
involves no recipe catalog and no configurable policy:

```go
identity, err := aicr.VerifyBinaryAttestation(ctx, aicr.BinaryAttestationVerifyOptions{
	Attestation:  attestationBytes, // raw Sigstore bundle
	BinaryDigest: rawSHA256,        // raw bytes, not hex
})
```

Passing bytes rather than a path is deliberate: it lets you verify the
exact content you are about to use, with no verify-then-reread window.
Override the pinned identity with `IdentityRegexp` (defaults to
`aicr.TrustedIdentityPattern`); `aicr.ValidateIdentityPattern`
pre-validates operator-supplied input against the same rule the verify
entry points apply internally.

An override must be *confined* to the `NVIDIA/aicr` repository, not merely
mention it. Two rules enforce that, and they are load-bearing together:
the pattern must **begin with** `https://github.com/NVIDIA/aicr/` (a
leading `^` is allowed, and `github\.com` is accepted too), and it must
not use **top-level alternation**. Both exist because the identity
matcher pins only the OIDC issuer beyond this pattern, so a widened
pattern silently degrades the gate to "any GitHub Actions workflow in
any repository" rather than failing visibly.

```go
// Rejected: begins with the prefix, but the second branch matches
// anything — only one branch of an alternation has to match.
aicr.ValidateIdentityPattern(`^https://github\.com/NVIDIA/aicr/.*|.*$`)

// Rejected: the alternation is nested in a group, so the pattern no
// longer begins with the prefix and one branch escapes the repository.
aicr.ValidateIdentityPattern(
	`(https://github.com/NVIDIA/aicr/.*|https://github.com/attacker/x/.*)`)

// Accepted: alternatives sit AFTER the prefix, so every branch is
// already behind the pin.
aicr.ValidateIdentityPattern(
	`^https://github\.com/NVIDIA/aicr/\.github/workflows/(on-tag|release)\.yaml@.*`)
```

## Signing artifacts

The producing half of the supply chain is on the facade too.
`EmitRecipeEvidence` builds a bundle from a completed validation run;
`EmitRecipeEvidenceWithResult` does the same and also returns an
`EvidenceEmission` carrying the pushed reference and digest (the `bundle.oci`
and `bundle.digest` values in `pointer.yaml`; both empty without `Push`), so a
caller can hand on what was published without reading `pointer.yaml` back. It
is not in v1.0.0 or earlier.

Each CTRF report in the bundle carries the run's
[outcome](../user/cli-reference.md#run-outcome). `EvidenceOptions.Phases`
(`*[]Phase`) names the phases the run requested, in order. Nil or empty means
the phases that have results, so validating only conformance does not sign a
bundle reporting the other phases as `not-run`. Every listed phase must have
results, and every phase with results must be listed, or the call fails with
`ErrCodeInvalidRequest`: a run that did not finish is not evidence. Not in
v1.5.0 or earlier.

`FailFast`, `FailOnError` and `StrictResults` (`*bool`) and `ChecklistVersion`
(`string`) record in the predicate the settings the run used and the CNCF AI
Conformance checklist version (`"v1.36"`) it rendered a submission for. A nil
pointer or an empty string omits the field. They record only: none of them
changes how the run or the emission behaves. Not in v1.5.0 or earlier.

`PublishEvidence` signs and pushes a bundle that already exists on disk:

```go
err := client.PublishEvidence(ctx, aicr.EvidencePublishOptions{
	BundleDir: "./out",
	Push:      "ghcr.io/myorg/aicr-evidence",
})
```

Splitting emit from publish lets the cluster-bound step run where the
cluster is reachable and the Sigstore-bound step run where Fulcio and
Rekor are. The result is content-identical to the one-shot path.

`SignCatalog` is the counterpart to `VerifyCatalog`, signing this
Client's catalog and returning the serialized Sigstore bundle.

**`SignCatalog` rejects the signing modes it can tell `VerifyCatalog`
will not verify.** Verification checks against the public-good Sigstore
root, requires a transparency-log entry, and accepts keyless GitHub OIDC
certificates only, so these four `OIDCResolve` settings are rejected
with `ErrCodeInvalidRequest` before any signing work runs:

| Setting | Why it is rejected |
|---|---|
| `SigningKey` | A key-signed catalog has no verification path at all. |
| `FulcioURL` | A private CA's certificate does not chain to the public-good root. |
| `RekorURL` | A private log's entries do not verify against the public-good root either. A public-good v1 URL would verify, but the two are indistinguishable from the URL alone, so this fails closed. |
| `DisableTLogUpload` | Verification requires a transparency-log entry. |

The point of the guard is that you should not be able to sign a catalog
successfully and then discover the documented counterpart refuses it;
if private catalog signing is ever needed, both halves move together.

**`SigningConfigPath` is checked rather than rejected.** It passes
through because the release path requires it — naming the public-good
Rekor v2 target is its normal use — but a Sigstore signing config can
itself name a private Fulcio or Rekor, which would have made the four
rejections above bypassable by moving the same endpoints into a file. So
the config is loaded and every Fulcio, Rekor, OIDC provider, and
timestamp-authority URL in it must sit under the `sigstore.dev` domain;
anything else fails with `ErrCodeInvalidRequest` naming the offending
endpoint. The check is on the domain, not a list of exact URLs, because
the public-good Rekor shards carry the year in their hostname
(`log2025-1.rekor.sigstore.dev`) and an exact-URL allowlist would start
rejecting legitimate signing at the next rotation. Matching is on a
label boundary, so a lookalike domain such as `evilsigstore.dev` is
rejected, and every URL must be HTTPS — the public-good services are
HTTPS-only, and these URLs are handed to the Rekor and timestamp
clients as-is, so `http://rekor.sigstore.dev` would pass a
hostname-only check while sending signing traffic in the clear.

The config that passes this check is the config signed with. `SignCatalog`
hands the parsed value to the signing path rather than letting it re-read
the file, so there is no window in which the file changes between the
check and the use.

Neither signing method imposes a facade timeout, unlike their
verification counterparts: keyless OIDC can block on a human completing
a browser or device-code flow. Pass a context with a deadline for
unattended use. Neither prompts — interactive signing disclosure is a UI
concern the caller owns, so both can run unattended from a server.

## Errors

All errors returned by the facade are `*pkg/errors.StructuredError`
values carrying an `ErrorCode`. Match on the code with `errors.Is` —
`StructuredError.Is` reports a match when the target is a `StructuredError`
with the same code, so this works through wrap chains:

```go
import (
	stderrors "errors"
	aicr "aicr.run/pkg/client/v1"
	aicrerrors "aicr.run/pkg/errors"
)

_, err := client.ResolveRecipe(ctx, req)
switch {
case stderrors.Is(err, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, "")):
	// handle invalid input
case stderrors.Is(err, aicrerrors.New(aicrerrors.ErrCodeNotFound, "")):
	// handle missing recipe
}
```

Runnable version: [`Example_errorCodes`](https://pkg.go.dev/aicr.run/pkg/client/v1#example-package-ErrorCodes).

Reach for `errors.As` only when you need the error's *payload* rather than
its class — `se.Context`, which carries structured detail such as a coverage
failure's `uncovered` dimensions:

```go
var se *aicrerrors.StructuredError
if stderrors.As(err, &se) {
	uncovered := se.Context["uncovered"]
	_ = uncovered
}
```

## Context handling

`ResolveRecipe` (and every other context-aware facade method) honors
context cancellation. Capped entry points wrap the caller's context
with `context.WithTimeout` against their per-operation cap; the
effective deadline is then the smaller of the caller's deadline and the
facade cap, per `context.WithTimeout` semantics — a caller passing a
tighter deadline keeps it; a caller passing `context.Background()` gets
the facade cap.

Not every entry point is capped. `PublishEvidence` and `SignCatalog`
never are, and `MakeBundle` is not when `BundleOptions.Timeout` is `0`
(its default). Those run under the caller's context unchanged, so a
caller passing `context.Background()` gets no deadline at all.

Per-operation caps:

- `ResolveRecipe` / `BundleComponents`: `defaults.RecipeOperationTimeout`
- `LoadSnapshot`: `defaults.SnapshotLoadTimeout` — bounds the whole
  load whatever the source: a local file read, an HTTP(S) fetch, or a
  `cm://` ConfigMap read against the Kubernetes API. Distinct from
  `SnapshotOperationTimeout` below, which bounds deploying an agent Job.
- `DiffSnapshots`: **no facade cap** — comparison is in memory and the caller's
  context governs unchanged.
- `MirrorCheck`: `defaults.FileReadTimeout` for each file, with no cap on the
  whole call.
- `CollectSnapshot`: caller-controlled via `AgentConfig.Timeout` (falling
  back to `defaults.SnapshotOperationTimeout` when unset), plus
  `defaults.SnapshotOperationGrace`. The grace exists because
  `AgentConfig.Timeout` budgets Job *completion* only — deployment and
  result retrieval sit outside it, so a bare cap would silently shrink the
  completion budget you asked for.
- `ValidateState`: `defaults.ValidationOperationTimeout`
- `VerifyBundle` / `VerifyEvidence` / `VerifyCatalog` / `RecipeDigest`:
  `defaults.VerifyOperationTimeout` by default, overridable per call via the
  `Timeout` field on each options struct. `nil` (the zero value) keeps the
  default cap; a pointer to `0` imposes **no** facade cap and runs under the
  caller's context unchanged; a positive value sets an explicit cap.

  The pointer is what makes `0` mean uncapped here, matching
  `WithValidationTimeout(0)`, while leaving the zero value as today's
  behavior. Reach for it when a registry is slow rather than broken:
  `VerifyEvidence` pulls from the network, and a cap breach arrives as an
  **error** rather than the `EvidenceExitIncomplete` verdict a CI gate
  branches on — so a slow pull, which is exactly what that verdict describes,
  otherwise reports through the wrong channel. The override can only relax
  the facade ceiling; the caller's own deadline still applies.
- `VerifyCatalogArtifact`: a fixed facade cap, with no per-call override:
  `defaults.OCIRecipeConstructionTimeout` for a `Ref`, the bound `OCISource`
  construction has for the same pull and check, and
  `defaults.VerifyOperationTimeout` for a `Dir`. The caller's own deadline
  still applies.
- `PublishEvidence` / `SignCatalog`: **no facade cap** — the caller's
  context governs unchanged. Keyless OIDC can block on a human
  completing a browser or device-code flow, so a fixed cap would cut
  short a run that legitimately waits.
- `MakeBundle`: opt-in via `BundleOptions.Timeout`. When unset (`0`) the
  caller's context governs unchanged — large bundles, `--vendor-charts`,
  and attestation/signing can exceed any fixed cap. The REST `/v1/bundle`
  handler sets it to `defaults.BundleHandlerTimeout`; the CLI `bundle`
  command leaves it `0`.

Passing a `nil` `context.Context` returns `ErrCodeInvalidRequest`. Use
`context.Background()` (or a deadline-bounded child) for unbounded callers.

## The integrator contract

Four commitments, stated plainly, so you know what you are depending on.

**Import `pkg/client/v1`. That is the contract.** Everything else under
`pkg/*` stays importable, but only this package is compatibility-reviewed, and
only its exported surface is checked by the API-diff gate on every PR. The
[stability matrix](./public-api.md#stability-tiers) tiers each package;
`Internal` packages will break you on upgrade.

**When the facade is missing something, tell us instead of routing around
it.** [Open an issue](https://github.com/NVIDIA/aicr/issues/new/choose)
describing the capability. Reaching into an evolving subpackage works today
and is the thing most likely to break you later, and we would rather extend
the facade — that is how `LoadSnapshot`, `LoadConfig`,
`Client.CriteriaFromSnapshot`, and the verification surface all arrived.

**Breaking changes are detected, not merely intended.** `tools/api-diff`
compares the facade and its transparent-alias targets against the last release
on every PR; an incompatible change fails CI and requires a recorded, reviewed
exception. That is a mechanical guarantee, not a policy promise — but note
what it does *not* cover: behavior. A function keeping its signature while
changing what it does passes the gate.

**The examples are compiled.** Every entry in the [examples
table](#runnable-examples) builds in AICR's own test suite, so a facade change
that invalidates one fails here first. Scope that honestly: it covers those
examples, not this page's prose or its shorter inline snippets, and for the
majority it proves compilation rather than runtime behavior.

## Compatibility

Today AICR is pre-1.0. Under Go module versioning, a v0 minor release may
contain breaking API changes. The project mechanically detects and explicitly
records incompatible changes to the facade, but consumers must **pin a patch
version** in `go.mod` and audit upgrades.

Starting with v1.0, the facade's exported API follows [Semantic
Versioning][semver]:

- **Major** bumps may rename, remove, or change the shape of exported
  types and function signatures.
- **Minor** bumps may add new exported types, fields, or methods.
- **Patch** bumps contain compatible bug fixes.

### How you learn something is going away

Nothing in `pkg/client/v1` is removed without first being marked deprecated for
the notice period in
[`RELEASE.md`](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#deprecation-policy)
— two minor releases before v1.0, and after v1.0 the next major. The one
exception is an identifier that belongs to a preview component and acts only on
state that component wrote: it may go in the release that removes the
component, announced in
[`docs/user/deprecations.md`](https://github.com/NVIDIA/aicr/blob/main/docs/user/deprecations.md)
and the release notes rather than by a `// Deprecated:` marker (see
[`RELEASE.md`](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#notice-owed-before-removal)).

A deprecated identifier carries a standard Go `// Deprecated:` godoc paragraph:

```go
// OldName is a hypothetical method, shown only to illustrate the marker.
//
// Deprecated: use [Client.NewName] instead. OldName is removed in v2.0.0.
func (c *Client) OldName(...) { ... }
```

For an identifier this is deliberately not a runtime warning. `staticcheck`
reports `SA1019` for every use of a deprecated identifier, so the notice arrives
in your build — at the point you can act on it — rather than in a log line from
a production run.
`go doc`, `gopls`, and every major Go IDE surface the same paragraph. If you run
`staticcheck` (or `golangci-lint` with the `staticcheck` linter enabled) in CI,
you get the deprecation channel for free with no AICR-specific tooling.

A deprecated behavior has no identifier to mark, so it warns through `slog` at
run time instead. `staticcheck` reports nothing for it, so keep `slog` warnings
from the SDK visible. These are some of them. They fail from v2.0.0, the last
with the exceptions its bullet names:

- `NewClient` and `NewClientContext` still load a `--data` directory the
  startup capture refuses. See
  [`--data` directories the startup capture refuses](../user/deprecations.md#--data-directories-the-startup-capture-refuses).
- `MakeBundle`, `SignCatalog` and the evidence writers still write to an
  output path inside the directory of a `FilesystemSource` or
  `ExternalFilesystemSource`.
  Call `Client.CheckOutputPath` with the path of any other output you write,
  such as a serialized recipe. See
  [Outputs written inside the `--data` directory](../user/deprecations.md#outputs-written-inside-the---data-directory).
- Without `WithTrustPolicy`, `NewClient` and `NewClientContext` still load an
  `OCISource` catalog that no trust rule admits. See
  [`OCISource` loading a catalog no trust rule admits](../user/deprecations.md#ocisource-loading-a-catalog-no-trust-rule-admits).
- `LoadRecipe` still loads the first document of an `aicr.run/v1` recipe that
  has a second one. See
  [Recipes with more than one document](../user/deprecations.md#recipes-with-more-than-one-document).
- `LoadRecipe` and `AdoptRecipe` still accept a recipe that records a catalog
  other than the Client's. A recipe from the embedded catalog of another
  `aicr` release, loaded against the embedded catalog, is not deprecated and
  logs at info level only. From v2.0.0 the two methods return
  `ErrCodeInvalidRequest`, except for one case the entry lists as still
  loading and two it lists as not settled. `RecipeResult.CatalogNotice`
  reports the deprecated case as well. See
  [Recipes loaded against a different catalog](../user/deprecations.md#recipes-loaded-against-a-different-catalog).

Each marker names the replacement and the removal release. The complete list of
active deprecations across all surfaces is in
[Deprecations](../user/deprecations.md).

## See also

- [Public API surface](./public-api.md) — stability matrix per package
- [Automation guide](./automation.md) — CI integration patterns
- [Recipe development](./recipe-development.md) — authoring recipes

[semver]: https://semver.org/spec/v2.0.0.html
