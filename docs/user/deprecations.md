# Deprecations

Every active AICR deprecation, the replacement, and the release that removes it.
An entry stays on this page until the removal ships, then moves to
[Removed](#removed) for one further release so an operator upgrading across
several versions can still find out what happened.

The policy behind this page — what counts as a breaking change on each surface,
and the notice a removal owes — is in
[`RELEASE.md`](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#deprecation-policy).

## How you will find out

You do not have to read this page to be warned. Every deprecation is announced
on the affected surface through that surface's own channel — which is not always
a runtime warning, because the most useful moment to be told differs by surface:

| Surface | What you see | When |
|---|---|---|
| CLI | A warning on stderr naming the replacement and the removal release | At run time |
| REST | A `Deprecation` header ([RFC 9745](https://www.rfc-editor.org/rfc/rfc9745.html)) with the deprecation date, a `Sunset` header ([RFC 8594](https://www.rfc-editor.org/rfc/rfc8594.html)) with the removal date, a `Link` with `rel="deprecation"`, and `deprecated: true` on the operation in the OpenAPI spec | On every response |
| REST, one parameter value | A `Link` with `rel="deprecation"` pointing at the entry on this page; `Deprecation` and `Sunset` once their dates are set. The operation and parameter stay undeprecated in the OpenAPI spec, whose parameter description names the deprecated value. See [RELEASE.md](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#a-deprecated-parameter-value-not-a-deprecated-operation) | On responses to requests that use the value |
| Go SDK | A `// Deprecated:` godoc marker, which `staticcheck` reports as `SA1019`. A deprecated behavior with no identifier to mark warns through `slog` instead | At **build** time; at run time for a behavior |
| Bundles and artifacts | A loader warning naming the file and the release that stops reading it | When the artifact is read |

The Go SDK is deliberately build-time rather than run-time: the compiler and
your linter can tell you before you ship, which beats a log line from
production. The exception is a behavior with no identifier to mark, such as
a fallback inside `NewClient`; that one warns through `slog` at run time, so
keep `slog` warnings from an SDK caller visible.

That announcement is the contract. One exception is a control that belongs to a
preview component and goes in the release that removes the component: it gets
no runtime warning, and is announced on this page and in the release notes
instead (see
[RELEASE.md](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#notice-owed-before-removal)).
Another is input that would write a credential into a generated file. It is
refused with no runtime warning first, and is announced on this page. Anything
else removed without an announcement is a bug worth
[filing](https://github.com/NVIDIA/aicr/issues/new/choose).

## Active

### Bundle-time GPU allocation-policy overrides

**Surface:** bundle value overrides ·
**Deprecated in:** v0.17 · **Removed in:** not scheduled

A static bundle-time override (`--set`, `--set-json`, `--set-file`, or a config
file) of a key that selects the GPU allocation policy still applies, but warns.
The keys are `devicePlugin.enabled` on `gpu-operator`(`-ocp`),
`resources.gpus.enabled` and `gpuResourcesEnabledOverride` on
`nvidia-dra-driver-gpu`(`-ocp`), and the `enabled` toggle of those components.
Validators verify the allocation policy resolved from the recipe, so a
bundle-time change is reported as recipe/cluster drift. `--dynamic` on these
keys is already rejected. See
[Configured GPU allocation policy](validation.md#configured-gpu-allocation-policy).

No removal release is set yet, so the warning does not name one.

**What to do.** Set the allocation mode in a recipe overlay instead of at
bundle time.

### Bundle-time `slinky-slurm:accounting.enabled` on legacy Slurm recipes

**Surface:** bundle value overrides ·
**Deprecated in:** v0.19 · **Removed in:** not scheduled

A Slurm recipe that records no accounting mode (no
`configuration.slurm.accounting`) predates `--slurm-accounting-mode`. Bundling
one with a `slinky-slurm:accounting.enabled` override still works, but warns:
the override selects only customer-managed accounting, and it is not recorded
in recipe evidence. On a recipe that records a mode, the same override is
rejected; see [Slurm Accounting](slinky-slurm-accounting.md).

No removal release is set yet, so the warning does not name one.

**What to do.** Regenerate the recipe with `--slurm-accounting-mode` (for
example `customer-managed`) and drop the override.

### Argo CD options as `deployer:` value overrides

**Surface:** CLI, REST, config file, Go SDK ·
**Deprecated in:** v1.2 · **Removed in:** v2.0.0

The four Argo CD bundle options were set with a reserved `deployer` prefix on
the value-override flag: `--set deployer:<key>=<value>`, `set=deployer:<key>=<value>`
on `POST /v1/bundle`, or a `deployer:<key>=<value>` entry in
`spec.bundle.deployment.set`. Each now has a dedicated setting:

| Deprecated | CLI flag | Config field (`spec.bundle.deployment.argocd`) | REST parameter |
|---|---|---|---|
| `deployer:namePrefix` | `--argocd-name-prefix` | `namePrefix` | `argocd-name-prefix` |
| `deployer:destinationServer` | `--argocd-destination-server` | `destinationServer` | `argocd-destination-server` |
| `deployer:project` | `--argocd-project` | `project` | `argocd-project` |
| `deployer:cascadeDelete` | `--argocd-cascade-delete` | `cascadeDelete` | `argocd-cascade-delete` |

The `deployer:` spelling still works and produces the same bundle. Bundling
warns once per key, whether the entry came from the CLI, a config file or the
Go SDK, and a REST request that uses it gets a
`Link` response header with `rel="deprecation"` pointing here. Only the
`deployer:` spelling is deprecated: the bundle operation and the `set`
parameter are not. Giving the same setting both ways in one source is
rejected. A Go SDK caller passing `deployer:` entries in
`BundleOptions.ValueOverrides` gets the same warning; use
`BundleOptions.ArgoCD` instead.

The argocd-helm install-time values are unaffected. Helm's
`--set deployer.namePrefix=...` (a dot, not a colon) sets a chart value, not
this bundle-time option.

The spelling is on frozen v1 surfaces, so it keeps working through v1.x and
is removed in v2.0.0, per the
[deprecation policy](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#deprecation-policy).

**What to do.** Replace each `deployer:<key>` entry with the setting in the
table, then confirm the bundle is unchanged.

### `--data` directories the startup capture refuses

**Surface:** CLI, Go SDK ·
**Deprecated in:** v1.5 · **Removed in:** v2.0.0

Recipes now record the catalog they were resolved from (`metadata.catalog`).
To make that record describe every file a command reads, the `--data`
directory is captured once, at startup, by `aicr recipe`, `recipe list`,
`query`, `bundle`, `validate` and `mirror list`, and by a Go SDK `Client`
built with `FilesystemSource` or `ExternalFilesystemSource`. Without an
artifact inventory, the capture refuses a directory that:

- holds more than 20,000 files;
- holds more than 128 MiB in total;
- contains a file that is not a regular file, such as a named pipe, a socket
  or a device file;
- contains a file it is not permitted to read, even one no recipe references; or
- cannot be read in full within 30 seconds.

The embedded catalog is counted separately. Every file under `--data` counts,
VCS metadata included, so a git clone's `.git/` directory counts toward both
limits. Symbolic links are not part of this change: `--data` already rejected
them. A catalog with an artifact inventory is unchanged too, since it was
already captured under the same limits, except time: its read shares the
two-minute deadline for composing the catalog with the inventory.

Through v1.x, a directory the capture refuses still loads as before, reading
files as they are needed. Recipes resolved from it carry no
`metadata.catalog`, and each command warns once, naming the reason. From
v2.0.0 the command fails instead. Go SDK callers see the warning through
`slog` when `NewClient` or `NewClientContext` falls back; no identifier is
deprecated, so `staticcheck` reports nothing. An unreadable base values file
under an overlay values file is the exception and fails from v1.6.0. See
[A base values file that cannot be read under an overlay values file](#a-base-values-file-that-cannot-be-read-under-an-overlay-values-file).

**What to do.** Point `--data` at a directory that holds only the catalog: no
`.git/`, build output or other files, and every file readable. See
[Catalog identity in recipes](../integrator/data-extension.md#catalog-identity-in-recipes).

### Outputs written inside the `--data` directory

**Surface:** CLI, Go SDK ·
**Deprecated in:** v1.5 · **Removed in:** v2.0.0

A recipe records the catalog it was resolved from (`metadata.catalog`), and
that record covers every file under the `--data` directory. An output written
there joins the catalog. The next command then reads a catalog whose identity
differs from the one the recipe recorded.

These outputs are checked against the `--data` directory:

- `aicr recipe --output`;
- `aicr bundle --output`, for a bundle directory or an `oci-layout:` path,
  the `bundle` directory an `oci://` or `oci-layout:` output stages in the
  working directory, and `--image-refs`;
- `aicr validate --output`, `--image-refs`, `--evidence-dir` and
  `--emit-attestation`;
- `aicr mirror list --output`; and
- the output path of the Go SDK's `Client.MakeBundle`, `SignCatalog`,
  `WriteCNCFSubmission`, `CollectCNCFEvidence`, `RenderCNCFEvidence` and
  `EmitRecipeEvidence` methods.

A path counts as inside when it is the directory or lies below it, under any
spelling the filesystem treats as the same name. Symbolic links along the path
are followed, including a link whose target does not exist yet.

For `aicr recipe --output` and `aicr validate --output`, standard output (`-`)
and a ConfigMap (`cm://`) destination are not paths and are not checked. The
other flags take a file name as written, so `-` there names a file.

Through v1.x, the output is still written and the command warns, naming the
path. From v2.0.0 the command fails instead. An `argocd-helm` bundle written
there makes the next `aicr bundle` with the same `--data` fail from v1.6.0. See
[Unreadable overlays and mixins in a catalog copied into a bundle](#unreadable-overlays-and-mixins-in-a-catalog-copied-into-a-bundle).
Go SDK callers see the warning
through `slog`; no identifier is deprecated, so `staticcheck` reports nothing.
`Client.CheckOutputPath` runs the same check for an output the caller writes
itself, and returns an error from v2.0.0.

Two cases are not reported through v1.x:

- **A relative evidence directory starting with `..`, from a working directory
  entered through a symbolic link.** This applies to `aicr validate
  --emit-attestation` and the SDK's `RenderCNCFEvidence` and
  `EmitRecipeEvidence`. The check applies `..` to the working directory's
  name, while these writers let the filesystem resolve it, so the two can
  name different directories. Pass an absolute path.
- **A `--data` directory replaced while a Go SDK `Client` is in use.** The
  `Client` checks against the directory it opened. If that directory is
  replaced at the same path, for example when a bundle whose `data/` is the
  catalog is regenerated, the `Client` does not report writes into the new
  directory. Build a new `Client` after the directory is replaced. Each CLI
  invocation opens the catalog at startup. An invocation that already opened
  the old directory can miss the warning if the directory is replaced during
  the command.

**What to do.** Write outputs to a path outside the `--data` directory. For
`aicr bundle` with an `oci://` or `oci-layout:` output, no flag moves the
staged `bundle` directory, so also run the command from a working directory
outside the `--data` directory.

### Recipes loaded against a different catalog

**Surface:** CLI, REST, Go SDK ·
**Deprecated in:** v1.5 · **Removed in:** v2.0.0

A saved recipe records the catalog it was resolved from (`metadata.catalog`).
Its values files and manifests are read again, from the catalog selected at
that time, when the recipe is bundled or validated. If that catalog is not the
recorded one, the bundle can combine the recipe's component versions with
another catalog's files.

These read a saved recipe and compare its record with the selected catalog:

- `aicr bundle --recipe`, `aicr validate --recipe`, `aicr query --recipe` and
  `aicr mirror list --recipe`;
- `POST /v1/bundle`, for the recipe in the request body; and
- the Go SDK's `Client.LoadRecipe` and `Client.AdoptRecipe`.

The comparison has four outcomes:

- **The same catalog.** Nothing is reported.
- **Both are the embedded catalog, with different digests.** The recipe was
  resolved by another `aicr` release. It loads, and an info-level log line
  says so. This is not deprecated and stays after v2.0.0, so a saved recipe
  keeps loading after an upgrade.
- **Any other difference.** This is the deprecated case. Examples are a
  `--data` directory edited since the recipe was resolved, a recipe resolved
  with `--data` and loaded without it, and a recipe resolved without `--data`
  and loaded with it. A layered recipe also differs after an `aicr` upgrade
  that changes the embedded catalog, because its digest covers the embedded
  files as well as the directory.
  A `--data` directory that is the root of a git clone differs after a
  commit or a fetch, and between two clones of the same commit, because
  files under `.git/` count.
- **No record.** A recipe written by v1.4 or earlier, or resolved from a
  source that records no identity, loads. The command warns that the recipe
  cannot be compared, for the embedded catalog too, because a recipe
  resolved with `--data` and loaded without it looks the same. A Go SDK
  `Client` and the API server log this warning once. This is not deprecated.

Through v1.x, the deprecated case still loads and the command warns, naming
the recorded and selected mode and digest. The warning does not name the
recipe file or URL. `POST /v1/bundle` returns the bundle with a `Link` response
header, `rel="deprecation"`, pointing at this entry. Go SDK callers see the
warning through `slog`, and `RecipeResult.CatalogNotice` reports it; no
identifier is deprecated, so `staticcheck` reports nothing.

From v2.0.0 the deprecated case fails with `INVALID_REQUEST`. One of its
examples keeps loading and two are not settled.
[#4216](https://github.com/NVIDIA/aicr/issues/4216) tracks all three:

- **A layered recipe after an `aicr` upgrade.** It keeps loading when its
  `--data` directory is unchanged. It warns through v1.x because the record
  cannot yet tell that case from an edited directory.
- **A `--data` directory given only to `aicr validate`.** Whether this stays
  supported for a recipe resolved without the directory is undecided.
- **A directory that differs only under `.git/`.** Whether VCS metadata
  counts toward the digest is undecided.

Three cases make no comparison:

- **A catalog that records no identity.** This is an OCI catalog source, or a
  `--data` directory read without capture. Recipes resolved from it carry no
  record, so a recipe without one is not reported here either. See
  [Catalog identity in recipes](../integrator/data-extension.md#catalog-identity-in-recipes).
- **The recipes of `aicr upgrade-check --from` and `--to`.** The command
  compares the two recipes with each other. It always runs on the embedded
  catalog and has no `--data` flag.
- **The prior recipe of `--inherit-from`.** It supplies component
  identity to a new resolution, which records the selected catalog.

If the selected catalog's identity cannot be computed, the command warns that
a saved recipe was not checked and continues. A recipe overlay
(`kind: RecipeMetadata`) given to `--recipe` is resolved from that catalog and
records it, so there the command fails.

A recipe resolved with an artifact inventory is unchanged: it is already
rejected when its recorded inputs differ from the supplied ones.

**What to do.** Load the recipe with the catalog it was resolved from: the
same `--data` directory, unedited, and the same `--external-only` choice.
Where that catalog no longer exists, resolve the recipe again with `aicr
recipe`, from the catalog you load it with:

- **The catalog changed on purpose.** Resolve again.
- **A layered recipe after an `aicr` upgrade.** The earlier embedded catalog
  is gone, so resolve again with the new release and the same `--data`
  directory.
- **A `--data` directory with VCS metadata.** Point `--data` at a directory
  without it, such as a `git archive` export or a subdirectory of the clone,
  and resolve again there. A recipe resolved from the clone recorded the
  files under `.git/`, so it does not match the export.
- **A recipe posted to `POST /v1/bundle`.** Start the API server with the
  recipe's catalog (`AICR_DATA_DIR`, and `AICR_EXTERNAL_ONLY` for a standalone
  catalog), or build the bundle with `aicr bundle` and the recipe's `--data`
  directory instead.
- **A recipe with no record.** Resolve it again from the catalog you intend
  to load it with. That records the catalog and stops the warning, provided
  the catalog records an identity: an OCI source or a `--data` directory
  read without capture does not.

### Earlier Vera Rubin accelerator value

**Surface:** CLI, REST, recipe and overlay files, Go SDK ·
**Deprecated in:** v1.5 · **Removed in:** v2.0.0

The accelerator value for NVIDIA Vera Rubin NVL72 is `vera-rubin-nvl72`. It
replaces the value AICR used for that system through v1.4. The eight overlays
named after the earlier value were renamed with it, so their names now start
with `vera-rubin-nvl72-`.

The earlier value and the earlier overlay names are still accepted as input:

- `--accelerator` and `--gpu` on the CLI, and `accelerator` and `gpu` on the
  REST API.
- `criteria.accelerator` in a recipe, overlay or config file.
- `metadata.name` and `spec.base` in an overlay under a `--data` directory, and
  an overlay or manifest file there that is still named for the earlier value.
  A directory that holds one overlay or one manifest under both its earlier
  and its current name is rejected: keep one of the two.
- `conditions.accelerator` in a `--data` registry.
- The `accelerator` override of `nodewright-customizations` in an overlay,
  mixin or profile declaration, and on `--set`.
- The accelerator half of an `nccl-benchmark-profile` constraint in an overlay.
- In the Go SDK: `Criteria` and `AllowLists` passed to the client, and a
  recipe from an earlier release passed to `AdoptRecipe`.

Each is read as the current value, and AICR warns once for each. A REST
response carries a `Link` header with `rel="deprecation"` that points at this
entry. A recipe AICR resolves carries only the current value, so a request that
used the earlier one returns a recipe whose `criteria.accelerator` and
`metadata.appliedOverlays` differ from what v1.4 returned for the same request.
Two component manifests named for the earlier value were renamed as well, so
the `manifestFiles` paths of the NVKE training recipes differ too.

A recipe file saved by an earlier release still loads, bundles and validates.
AICR warns about it and does not rewrite the file, so `aicr evidence digest`
returns the same value for it as before. What AICR produces from it uses the
current value: `aicr query` answers with the current names, and a bundle built
from it is written with them, including the `recipe.yaml` inside the bundle.
That copy therefore has a different digest from the file you passed in. To
move the saved file itself to the current value, resolve the recipe again.

One value keeps its earlier form on purpose. The `accelerator` value of the
`nodewright-customizations` component selects a tuning profile, and the
tuning package still publishes that profile under the earlier identifier. So
the bundle's values file and rendered tuning manifest for that component,
`BundleComponents` in the Go SDK, and `aicr query` and `/v1/query` for that
value carry the earlier identifier, while the recipe itself carries
`vera-rubin-nvl72`. A Go caller that reads the value through
`RecipeResult.GetValuesForComponent` gets the recipe's value, and has to
pass it through `recipe.ResolveTunedAccelerator` before rendering the tuning
manifest.

The recipes now resolve under new names, so they no longer match the digests
their evidence was published for. The published evidence is unchanged and is
still found for the renamed recipes, as historical evidence.

`aicr upgrade-check` reads a renamed manifest's earlier and current paths as
one manifest, so an upgrade across the rename reports no change for it. The
exception is when it compares two bundle directories that both hold the
rendered manifest. If the two renderings differ, your own copy of the file
changed along with its name, and the manifest list is reported as changed.
Comments are ignored. If a rendering cannot be compared, the report names the
manifest and the reason. See
[Renamed manifests `aicr upgrade-check` could not compare](#renamed-manifests-aicr-upgrade-check-could-not-compare).

A file in your `--data` directory at the current path of a renamed manifest
replaces the stock manifest, as a file at any stock path does. A file still
at the earlier path keeps replacing it too, with a warning.

A recipe, overlay or mixin that names one of the renamed manifests by both
its earlier and its current path is rejected: the two are one file now. Keep
the current path. From v1.6.0 `aicr upgrade-check` rejects one too, with an
`INVALID_REQUEST` error, as `aicr bundle` already does.

The earlier value is no longer listed in the CLI help, in shell completion, in
the error for an invalid value, in the OpenAPI enums, or in the generated JSON
schemas. A tool that validates a file against those schemas before it calls
AICR has to use the current value.

**What to do.**

- Use `vera-rubin-nvl72` wherever you pass the accelerator, and update
  scripts that match on the accelerator or on an overlay name in recipe
  output.
- In your own overlays, rename `metadata.name` and `spec.base` to start with
  `vera-rubin-nvl72-`.
- In a `--data` directory, rename an overlay file or a manifest file that is
  named for the earlier value to its current name, and update the
  `manifestFiles` and `preManifestFiles` entries that list the two renamed
  NVKE manifests. Their current paths are
  `components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml`
  and `components/sriov-ib-networks/manifests/nvke-vera-rubin-nvl72.yaml`.
- In Go code, compare validated criteria against
  `recipe.CriteriaAcceleratorVeraRubinNVL72`. Validation rewrites the earlier
  value to it, so a comparison against the deprecated constant no longer
  matches.

### Mixins that introduce `dynamo-platform` with a values file or other overrides

**Surface:** CLI, Go SDK, aicrd serving an `AICR_DATA_DIR` catalog ·
**Deprecated in:** v1.5 · **Removed in:** v2.0.0

`dynamo-platform` now declares `mixinSafeOverridePaths`
(`dynamo-operator.checkpoint.enabled`), so the `dynamo-snapshot` mixin can turn
on the Dynamo operator's checkpoint feature. A mixin may introduce a component
that declares the list only without a `valuesFile` and with overrides on the
listed paths ([Mixin Composition](../contributor/recipe.md#mixin-composition)).
Before v1.5, a `RecipeMixin` in a `--data` catalog could introduce
`dynamo-platform` on a recipe without it with any `valuesFile` or `overrides`.

Through v1.x, such a mixin resolves as before, and resolution warns, naming
the mixin, its `valuesFile`, every override path outside the list and any
override key that is empty or contains a dot. From v2.0.0
resolution fails with `INVALID_REQUEST`. Go SDK callers see the warning through
`slog`; no identifier is deprecated, so `staticcheck` reports nothing. The
embedded catalog has no such mixin.

An API server started with an `AICR_DATA_DIR` catalog resolves the base recipe
and every overlay that declares criteria at startup. It logs the warning then
for such a mixin those recipes reach, and again on each request that resolves
one. From v2.0.0 such a recipe no longer resolves, and the server refuses to
start. Startup skips the mixin only if neither the base recipe nor any
selectable recipe reaches it, including through inheritance. This is a notice
to the server's operator: the warning is in the server's log only, and
responses carry no `Deprecation` or `Link` header for it.

**What to do.** Declare `dynamo-platform` in your overlay's `componentRefs`,
where its `valuesFile` and `overrides` are not restricted, and keep only the
listed paths in the mixin.

### Recipes in which two components install the same CustomResourceDefinition

**Surface:** CLI, Go SDK, aicrd serving an `AICR_DATA_DIR` catalog ·
**Deprecated in:** v1.5 · **Removed in:** v2.0.0

Recipe resolution now reads the `manifestFiles` and `preManifestFiles` of
every enabled component and checks that no CustomResourceDefinition is carried
by two of them. Under the `helm` deployer the second release fails Helm's
ownership check on a CRD the first one installed. No recipe in the embedded
catalog is affected. A `--data` catalog can be, and so can a recipe that takes
manifest lists from a prior artifact with `--inherit-from`; there the check
runs once, on the lists the recipe ends up with. The check reads CRD names; it
does not validate the manifests. Where it has to decode a CRD document to find
the name and the document is not valid YAML, or has no `metadata.name`, it
logs a warning for that too.

Through v1.x such a recipe still resolves. Every command that resolves it logs
a warning that names the CRD and both components, and warns once per run that
v2.0.0 rejects it. From v2.0.0 resolution fails with an `INVALID_REQUEST`
error, reason `crd-duplicate-owner`. Go SDK callers see both warnings through
`slog`; no identifier is deprecated, so `staticcheck` reports nothing. An API
server started with an `AICR_DATA_DIR` catalog runs the check on each recipe a
request resolves. It logs the warning, and from v2.0.0 such a request returns
`INVALID_REQUEST`. The server's startup check does not run it, so the server
still starts. This is a notice to the server's operator: the warning is in the
server's log only, and responses carry no `Deprecation` or `Link` header for
it.

**What to do.** Enable one of the two components, or list the file that
carries the CRD under one of them. See
[Declaring the inference gateway](../integrator/data-extension.md#declaring-the-inference-gateway)
for what the check reads and what it cannot see.

### `overrides.inferenceGateway` on a componentRef

**Surface:** recipe, overlay and mixin files, CLI, Go SDK, aicrd serving an
`AICR_DATA_DIR` catalog ·
**Deprecated in:** v1.6 · **Removed in:** v2.0.0

A component declared itself as the recipe's inference gateway, for the
`inference-gateway` conformance check and the performance validator's
`gateway-epp` mode, through a reserved `overrides.inferenceGateway` key on its
`componentRef`, and agentgateway was recognized by its name. The declaration is
now a field of its own, `inferenceGateway`, on the registry entry and the
`componentRef`, with the same `gatewayClass`, `gateway` and `dataPlane` fields.
Recipe resolution copies it from the registry, and the embedded registry
declares agentgateway.

Through v1.x the validators still read the override, whose fields apply over
the declaration. Resolving a recipe with one on an enabled component, and
validating such a recipe, warns once per process; Go SDK callers see the
warning through `slog`. `aicr bundle` on a recipe file that is already
resolved does not warn. Because it is an override, it is also merged into the
chart's values, as before. A recipe file resolved before the field existed
carries no declaration; `aicr validate` fills it from the registry it loads.
From v2.0.0 the override is an ordinary chart value and declares nothing.

A `--data` registry entry replaces the embedded entry of the same name whole,
so a copy of agentgateway's entry written before the field existed has none.
Through v1.x such a copy keeps the embedded declaration, with a warning. A
standalone (`--external-only`) catalog has no embedded entry to keep; through
v1.x its agentgateway is recognized by name, as before, when no enabled
component carries an `inferenceGateway` field. From v2.0.0 the component such a copy describes is no
longer the recipe's inference gateway, and the `inference-gateway` check skips.

aicrd serving a layered `AICR_DATA_DIR` catalog reaches both warnings; with
`AICR_EXTERNAL_ONLY` it reaches only the override warning. This is a notice to
the server's operator: the warnings are in the server's log only, and
responses carry no `Deprecation` or `Link` header for them.

**What to do.** Move the fields from `overrides.inferenceGateway` to an
`inferenceGateway` field on the component's `componentRef`, or on its registry
entry in a `--data` directory. On the ref, the fields you leave out come from
the registry entry, so re-pointing agentgateway at another Gateway needs only
`gateway`. Add the `inferenceGateway` block to any `--data` copy of an entry
that has one. See
[Declaring the inference gateway](../integrator/data-extension.md#declaring-the-inference-gateway).

### Registry entries for Network Operator without `deploy.readinessReads`

**Surface:** `--data` registry entries, aicrd serving an `AICR_DATA_DIR`
catalog · **Deprecated in:** v1.6 · **Removed in:** v2.0.0

A readiness gate's ClusterRole granted `mellanox.com` NicClusterPolicy reads
to `network-operator` and `network-operator-ocp` by component name. A registry
entry now declares the groups its gate reads in `deploy.readinessReads`, and
the embedded entries for both components declare that read. A `--data` entry
replaces the embedded entry of the same name whole, so a copy written before
the field existed declares none.

Through v1.x the gate of such an entry, and of a standalone
(`--external-only`) catalog's entry, keeps the read its name granted, and
`aicr bundle --readiness-hooks` warns once per process when it emits that
gate. From v2.0.0 the
entry is read as written: its gate gets only the base rules, and the bundle
fails because the readiness Test reads a group nothing covers.

**What to do.** Add the read to the entry:

```yaml
    deploy:
      readinessReads:
        - group: mellanox.com
          resources: [nicclusterpolicies]
```

See [API groups the gate reads](../integrator/recipe-development.md#api-groups-the-gate-reads).

### YAML aliases that lead to more than 100,000 nodes in a chart render or manifest

**Surface:** CLI, Go SDK (`pkg/client/v1`) ·
**Deprecated in:** v1.6 · **Removed in:** v2.0.0

`aicr mirror list` and `aicr assess`, and `Client.MirrorInventory` and
`Client.Assess` in the Go SDK, find images by walking each chart render and
manifest, following every YAML alias into the node it refers to. Aliases
nested in aliases make that walk take time exponential in the size of the
document, so it is limited to 100,000 nodes reached through aliases in one
chart render or manifest file, counted across all of its YAML documents and
the YAML embedded in its string values. No chart AICR ships comes close.

Through v1.x, a chart render or manifest past that limit is still read in
full. The command logs a warning that names the component, and the manifest
when it is one, and warns once per process that v2.0.0 rejects it. Go SDK
callers see both warnings through `slog`. No identifier is deprecated, so
`staticcheck` reports nothing. From v2.0.0 the command fails with an
`INVALID_REQUEST` error instead. An alias inside the node it refers to is not
part of this change. In a manifest file, or in YAML embedded in a string value,
it crashed the command before, and now fails it. In a chart template,
`helm template` refuses the render, so the component's chart images are left
out with a render warning, as before.

**What to do.** Write out the content a repeated alias stands for. Splitting
a chart render or manifest file into more YAML documents does not help, since
the limit counts all of them. A manifest can instead be split into separate
files listed in the component's `manifestFiles`, each counted on its own.

### `upgrade-check --operator-namespace` and `UpgradeCheckRequest.OperatorNamespace`

**Surface:** CLI, Go SDK (`pkg/client/v1`) ·
**Deprecated in:** none (preview-component exception) ·
**Removed in:** v1.6.0 (entry moves to Removed when its tag lands)

Both named the namespace where `aicr upgrade-check --from cluster` read the plan
ConfigMaps of the preview AICR Operator, which versioned the Argo CD
`Application`s it wrote. They acted on nothing else, so they go in the release
that removes that preview, under the preview-component exception in
[RELEASE.md](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#notice-owed-before-removal),
with no runtime warning first.

From v1.6.0:

- A command that passes `--operator-namespace` fails with an unknown-flag
  error before it reads anything. Go code that sets `OperatorNamespace` no
  longer compiles.
- On a cluster that still holds `Application`s the Operator wrote, which its
  default uninstall left in place, `--from cluster` reads each one as installed
  with no version: `unversioned`, which needs attention and, by default, exits
  non-zero.

**What to do.** Drop the flag or the field. Where such `Application`s remain,
compare from the bundle they were rendered from, with `--from <bundle>`. That
reads the bundle, not the cluster, so it holds only once every one of those
`Application`s has finished syncing that bundle. Do not delete them to make
`--from cluster` pass: a plain delete leaves their workloads running with
nothing managing them, which `--from cluster` then reports as `added` rather
than installed, and an Argo CD cascading delete removes the workloads too.

### Renamed manifests `aicr upgrade-check` could not compare

**Surface:** `aicr upgrade-check` exit code, Go SDK (`Client.UpgradeCheck`) ·
**Deprecated in:** v1.6 · **Removed in:** v2.0.0

When `aicr upgrade-check` compares two bundle directories across the rename of
a [Vera Rubin manifest](#earlier-vera-rubin-accelerator-value) and both hold a
rendering of it, it compares the two renderings. It cannot when one cannot be
read, is not YAML, or is held as more than one file. A rendering cannot be read
when it, or the `bundle-info.yaml` that locates it, is a symlink, is not a
regular file, is larger than 1 MiB, or cannot be opened or parsed.

Through v1.x such a manifest counts as unchanged, so the check can exit `0`
without comparing it. It logs a warning that names the component, the manifest
and the reason, and warns once per process that this ends in v2.0.0. The report
names each one above the table, and `--format json` and `--format yaml` carry
them as `notCompared`. Go SDK callers see both warnings through `slog`, and the
list in `UpgradeReport.NotCompared`. No identifier is deprecated, so
`staticcheck` reports nothing.

From v2.0.0 the component's manifest list is reported as changed. The row's
verdict is `unknown`, unless a transition record already makes it `manual` or
`blocked`, so by default the run exits non-zero.

**What to do.** Fix what the reason names, or rebuild the bundle it names, then
re-run the check. Rebuild a deployed bundle only with the release that built
it. A later release writes the manifest under its current path, so the check
passes without comparing what you deployed. Or compare the two renderings
yourself. If they hold the same objects, the rename changes nothing that runs.
To fail a pipeline on one now, run the check with v1.6.0 or later and check
that `notCompared` is absent from the JSON report. An earlier release never
writes `notCompared`, so its absence there shows nothing.

`notCompared` also leaves out a manifest that one side holds no rendering of, so
its absence does not show that such a manifest was compared. Examples of such a
side are a `flux` bundle that keeps the manifest as a template, as the stock
ones do, a recipe file, an omitted `--to`, and a bundle with no
`bundle-info.yaml`. Such a manifest counts as unchanged with no warning, and
still does from v2.0.0. Compare the two manifests yourself.

### Flux `--dynamic` on a manifest-only component with `manifests` entries

**Surface:** CLI, Go SDK, aicrd ·
**Deprecated in:** none (closes a fail-open path) ·
**Removed in:** v1.6.0 (entry moves to Removed when its tag lands)

From v1.6.0, `aicr bundle --deployer flux` rejects a `--dynamic` path on a
component that deploys manifests and no Helm chart when the component's
`images.yaml` has `manifests` entries. The error is `INVALID_REQUEST` and
names the component, its paths and the deployer. `POST /v1/bundle` returns
HTTP 400 for its `dynamic` parameter, and the Go SDK returns the same error
for `BundleOptions.DynamicValues`. To decide, `aicr bundle` reads the
component's `images.yaml`, so the same request also fails when that file is
invalid or cannot be read. An invalid file is `INVALID_REQUEST`, so the
CLI exits 2 and `POST /v1/bundle` returns HTTP 400, also when the file is
in the server's own catalog. A file that cannot be read fails the CLI with
the read error. The server reads its whole catalog when it starts, so a
file it cannot read stops it from starting and never reaches a request. In
the embedded catalog, only `kubeflow-training-operator` has `manifests`
entries, and no component has an invalid `images.yaml`. The Run:ai training
recipes are the only embedded recipes that deploy it, and `flux` already
rejects them while `runai-cluster` is on, because of its install-time secret.
The refusal therefore reaches three cases:

- A Run:ai training bundle without `runai-cluster`, which is turned off with
  `--set runai:enabled=false` or left out of the `bundlers` parameter of
  `POST /v1/bundle`.
- A recipe of your own that deploys the operator.
- A catalog from `--data`, `--with` or `AICR_DATA_DIR` that adds such a file.

A `manifests` entry lists the images an operator launches at run time, and
the operator image the component's manifests run chooses the entry. Flux
fills a dynamic value in on the cluster, from a ConfigMap, after the bundle
is built, so such a value could run another operator than the one the
entries were written for.

Under [`RELEASE.md`](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#notice-owed-before-removal)
this aligns the permissive path with the strict ones, so it has no notice
window. In v1.5 the `helm`, `helmfile`, `terraform`, `fleet` and
`argocd-helm` deployers reject `--dynamic` on every manifest-only component,
`argocd` rejects every `--dynamic` declaration, and `aicr mirror list` fails
on an `images.yaml` with `manifests` entries, which it reads from v1.6.

**What to do.** Set the value at bundle time instead, with `--set`,
`--set-json`, or the node scheduling flags such as `--system-node-selector`
and `--system-node-toleration`. See
[Overrides that cannot take effect are rejected](bundling.md#overrides-that-cannot-take-effect-are-rejected).

### A second document in an overlay, mixin or `registry.yaml`

**Surface:** CLI, Go SDK, artifact schemas, aicrd serving an `AICR_DATA_DIR` catalog ·
**Deprecated in:** none (closes a fail-open path) ·
**Removed in:** v1.6.0 (entry moves to Removed when its tag lands)

An overlay, a mixin and a `registry.yaml` each hold one document. Through v1.5
the paths that load them read the first document and dropped anything after a
`---` line, with no error and no warning. From v1.6.0 a second document is
rejected with `INVALID_REQUEST`, also when it is empty or does not parse. This
covers:

- a `v1beta1` overlay, a mixin or a `registry.yaml` in a catalog from
  `--data`, `--with`, `AICR_DATA_DIR` or the Go SDK, which fails the whole
  catalog load, so aicrd does not start
- a `v1beta1` overlay passed to a command, such as `aicr bundle -r`,
  `aicr validate -r` or `aicr query -r`

A JSON overlay passed to a command is rejected the same way when it has content
after its first value, which `aicr recipe validate` in v1.5 already rejects.

An `aicr.run/v1beta2` overlay was already held to one document, with one
exception that v1.6.0 also closes. An overlay in a `--with` catalog was not
checked when a `--data` file at the same path added values to its profile.

Under [`RELEASE.md`](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#notice-owed-before-removal)
this aligns the permissive paths with the strict one, so it has no notice
window. In v1.5 `aicr recipe validate` rejects a second document in an
overlay, mixin or `registry.yaml` file passed to it. No ADR governs this
check, so this entry records the rationale.

**What to do.** Delete every document after the first, and a `---` line that
ends the file. That keeps the v1.5 result, since v1.5 never read them. To use
an overlay or mixin that sat in a later document, move it to a file of its own.
It then takes effect for the first time and can change the recipes you
resolve. Registry entries belong in the `components` list of the first
document instead, since a catalog reads one `registry.yaml`.

### Validator catalogs with more than one YAML document

**Surface:** CLI, Go SDK, aicrd serving an `AICR_DATA_DIR` catalog ·
**Deprecated in:** v1.6 · **Removed in:** v2.0.0

The `validators/catalog.yaml` of an external catalog is read as one YAML
document. A file with a second document after a `---` marker loads its first
document only and drops the rest. A validator in the second document then does
not exist, and with `--data` one meant to replace a built-in validator leaves
the built-in one in place. A final `---` with nothing after it counts as a
second document, and so does a second document that does not parse.

Through v1.x such a file still loads its first document, and AICR logs a
warning that names v2.0.0. This covers `--data`, `--with`, `AICR_DATA_DIR` and
the Go SDK. From v2.0.0 AICR refuses the file with an `INVALID_REQUEST` error.

A catalog that is read on its own, with `--external-only` or
`ExternalFilesystemSource`, is covered too. AICR reads its validators only when
a command needs them, as `aicr validate` does, so the warning appears then and
not in `aicr recipe`. An API server never reads them, so with
`AICR_EXTERNAL_ONLY` it logs no warning.

Go SDK callers see the warning through `slog`. No identifier is deprecated, so
`staticcheck` reports nothing. A process that loads several `--data` catalogs
logs one warning for all of them. Catalogs composed with `--with` each get
their own warning, which names the catalog. An API server logs the warning in
its own log, and responses carry no `Deprecation` or `Link` header for it.

**What to do.** Move the entries of every later document into the `validators`
and `scale` lists of the first one, and remove a final `---` that has nothing
after it. Entries you move take effect for the first time. In a `--with`
catalog, a moved entry with a name that another catalog defines fails the load,
so rename it or leave it out. To keep the result you get today, delete every
document after the first instead.

### NCCL checks on GPU nodes with mixed or partial `nvidia.com/gpu.product` labels

**Surface:** CLI, config file, Go SDK ·
**Deprecated in:** v1.6 ·
**Removed in:** v1.6.0 (entry moves to Removed when its tag lands)

From v1.6.0, the NCCL all-reduce checks of `aicr validate --phase performance`
on OKE, AKS, NVKE, Mistral and generic clusters fail with `INVALID_REQUEST`
when no node selector is set and the target GPU nodes carry different
`nvidia.com/gpu.product` values, or only some of them carry one. The error
names the products. The same applies to a config file with no
`spec.validate.agent.nodeSelector`, and to a Go SDK run with no
`WithValidationNodeSelector`. A benchmark runtime the recipe supplies or ships
keeps its own worker placement, so the check does not apply to it.

These runs used to give their workers no node selector. When the accelerator
filter had set GPU nodes of another product aside, the workers could schedule
on them, so the result measured nodes the check had not counted, or the run
stalled. Otherwise the result mixed products, or nodes whose product the check
could not see, into one number. This ships without a notice window because
neither result showed the bandwidth of one known product. GKE already failed
the same way on `cloud.google.com/gke-accelerator`.

A run with a node selector no longer checks either label on any service: the
selector already decides both the count and the placement. On GKE this
accepts runs that used to fail.

**What to do.** Set a node selector to choose the nodes: `--node-selector`,
for example `--node-selector nvidia.com/gpu.product=NVIDIA-H100-80GB-HBM3`,
`spec.validate.agent.nodeSelector`, or `WithValidationNodeSelector`. See
[Where the NCCL workers run](validation.md#where-the-nccl-workers-run).

### `aicr mirror list` passing manifests it did not render

**Surface:** `aicr mirror list`, Go SDK (`Client.MirrorInventory`) ·
**Deprecated in:** none (closes a fail-open path) ·
**Removed in:** v1.6.0 (entry moves to Removed when its tag lands)

From v1.6.0, `aicr mirror list` renders each manifest file of a component with
the component's values, and lists the images of that render, with those the file
holds as written that the values leave out. When AICR cannot parse a file, or
YAML embedded in it, before the render, the images the values leave out of it are
not listed, with no warning. In v1.5 the command only scanned the file as
written, and exited 0 with a list that could lack an image the bundle deploys.
`Client.MirrorInventory` finds images the same way, and so do `aicr assess` and
`Client.Assess`, which are new in v1.6. All of them fail in these cases:

- A manifest does not render. The error is `INVALID_REQUEST` and names the
  component and the file.
- The values of a component that deploys manifests and no chart do not load, or
  a value override does not apply to them, such as one that sets a field below a
  string. In v1.5 the command ignored both unless the recipe's profile covers
  the component or the recipe records its artifact inputs.

Every recipe in the embedded catalog passes both, so only a manifest or value
from `--data` or `--with`, or a value override, is affected.

Under [`RELEASE.md`](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#notice-owed-before-removal)
both align the permissive path with the strict ones, so they have no notice
window. In v1.5 the `helm`, `helmfile`, `terraform`, `argocd`,
`argocd-helm` and `fleet` deployers already fail `aicr bundle` on a manifest that
does not render, and every deployer fails it on the values and the override. The
`flux` deployer fails on such a manifest only when its template calls `fail`. For
a template that does not parse or execute, `flux` logs a warning and writes the
bundle.

**What to do.** Fix the template, or supply the value it needs. Pass
`aicr mirror list` the same `--set`, `--set-json` and `--set-file` overrides as
`aicr bundle`, since a manifest can need a value that only an override sets.
Also pass the ones a config file sets for the bundle, which `aicr mirror list`
does not apply. A manifest can also need a value that `aicr bundle` takes from a
flag of its own, such as `--storage-class`, `--nodes` or
`--system-node-selector`, or from its default tolerations. Pass such a value with
`--set-json`. `aicr assess` takes no override at all, so for it, put the value
in the recipe or the catalog. Pass a value that a `flux` bundle leaves to
`--dynamic` with `--set`.

A manifest has to render with AICR's own renderer, even one you only bundle for
`flux`. Rewrite a template that uses a function or field it lacks, such as
`include` or `.Release.Name`. The [air-gap mirroring guide](air-gap-mirror.md#overview)
lists the ones it has.

### Invalid images in a manifest `aicr mirror list` reads

**Surface:** CLI, Go SDK (`pkg/client/v1`) ·
**Deprecated in:** v1.6 · **Removed in:** v2.0.0

`aicr mirror list` and `aicr assess`, and `Client.MirrorInventory` and
`Client.Assess` in the Go SDK, find an image in a manifest that is not valid in
two forms:

- An image given as separate fields that the component's values make invalid,
  such as an unset `repository` inside an `image` mapping, or a `version` beside
  `image` that holds a truncated digest.
- An image reference that does not parse, such as
  `registry.example.com/app@sha256:abc`, from a value or in the file itself.

Through v1.x each adds a warning to the component, `aicr mirror list` exits 0,
and `aicr assess` counts the component as incomplete. For the first form, the
list holds the images the manifest file holds as written. Images that values
supply to that file are missing, and an image they replace can be listed. For
the second, only that image is left out. v1.5 listed the same images for the
first form with no warning, and listed the invalid reference of the second when
the file itself held it with a tag, a digest or a registry host. The command
also warns once per process that v2.0.0 rejects such an image. Go SDK callers
see that warning through `slog`. No identifier is deprecated, so `staticcheck`
reports nothing. From v2.0.0 both fail with an `INVALID_REQUEST` error.

Some images that lost a part to an unset value are in neither form, and get no
warning. The [air-gap mirroring guide](air-gap-mirror.md#overview) lists them.

Two cases fail already. One is an image given as separate fields that is
invalid in the manifest file itself. The other is a container image that does
not parse, on a component whose `images.yaml` has `manifests` entries.

**What to do.** Correct the value or the manifest file the warning names. A
digest is `sha256:` and 64 lowercase hexadecimal characters.

### Incomplete lists from `aicr mirror list`

**Surface:** `aicr mirror list` ·
**Deprecated in:** v1.6 · **Removed in:** v2.0.0

`aicr mirror list` exits 0 when a problem leaves its list incomplete. Until
v2.0.0 it still does for these problems, with a warning for each and one more
per run that v2.0.0 fails:

- A component's chart does not render, or its render does not parse.
- A manifest does not parse as YAML once rendered with the component's values.
- The recipe does not determine a driver's tag.
- A component's `images.yaml` cannot be read, has no entry for the deployed
  chart version or operator image, matches several entries from other
  repositories, or has `charts` entries on a component that deploys no Helm
  chart.
- A declared image is listed at the reference its `images.yaml` names, because
  its `template` does not resolve or there is no chart render.
- A component deploys a Kustomize source, which the command does not build. v1.5
  gave no warning for this one.

From v2.0.0 the command exits 2 with an `INVALID_REQUEST` error that names each
component and cause, and writes no list. `Client.MirrorInventory` in the Go SDK
does not change. It returns the problems in `MirrorComponent.Gaps`, and
`MirrorInventory.IncompleteError` turns them into an error.

**What to do.** Fix the cause each warning names. If you accept the gaps and
mirror the missing images yourself, pass `--allow-incomplete`, which keeps the
exit code 0 in v2.0.0 too and stops the notice. To get the v2.0.0 behavior now,
pass `--allow-incomplete=false`. See
[Gaps in the List](air-gap-mirror.md#gaps-in-the-list).

### `aicr mirror list` passing a manifest it cannot read

**Surface:** `aicr mirror list` ·
**Deprecated in:** none (closes a fail-open path) ·
**Removed in:** v1.6.0 (entry moves to Removed when its tag lands)

When a manifest file the recipe names cannot be read, such as one that is
missing from the `--data` directory, `aicr mirror list` exited 0 with a warning
and without the images of that manifest. From v1.6.0 it exits 2 with an
`INVALID_REQUEST` error that names the component and the file, and writes no
list. This does not apply to a component whose `images.yaml` has `manifests`
entries, which never exited 0.

`aicr bundle` already rejects the same recipe with every deployer, so under
[`RELEASE.md`](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#notice-owed-before-removal)
this aligns the permissive path with the strict one and has no notice window.
`Client.MirrorInventory` in the Go SDK still returns the list, with the problem
in `MirrorComponent.Gaps`.

v1.5 rejects every component whose `images.yaml` has `manifests` entries. From
v1.6.0 one that deploys no chart or Kustomize source is listed. When one of its
manifests cannot be read, both the command and `Client.MirrorInventory` return an
error, and `--allow-incomplete` does not change that.

**What to do.** Add the file the error names, or pass the `--data` directory that
holds it. For any other component, pass `--allow-incomplete` to get the list
without that manifest's images, as before.

### Credentials in Kustomize source and GitOps repository URLs

**Surface:** CLI, REST, Go SDK, bundle and artifact schemas ·
**Deprecated in:** none (refuses a credential bound for a generated file) ·
**Removed in:** v1.6.0 (entry moves to Removed when its tag lands)

From v1.6.0, AICR rejects two URLs with `INVALID_REQUEST` (HTTP 400) when they
hold a `?`, or an `@` that can carry a credential. The deployers write both
into the bundle, so a credential there ended up in files meant for a Git
repository, and in errors and logs that quoted the URL.

- **A Kustomize component's `source`.** Rejected when the recipe is resolved
  or loaded, on every Kustomize component in it, enabled or not. That includes
  a `source` that comes from an overlay or a registry `defaultSource` in a
  `--data` or `AICR_DATA_DIR` catalog. A component that sets `tag` or `path`
  counts as Kustomize whatever its `type`. A `defaultSource` that no component
  in the recipe uses is checked only when
  [the catalog is copied into a bundle](#credentials-in-urls-of-a-catalog-copied-into-a-bundle).
- **The GitOps repository URL.** `aicr bundle --repo`,
  `spec.bundle.deployment.repo`, the `repo` query on `POST /v1/bundle` and
  `BundleOptions.Repo` are rejected when the bundle is made, even with a
  deployer that does not write the URL. So is a `?` or any `@` in the OCI
  parent namespace of an SDK `BundleConfig`, which takes no ssh login.

Both accept one `@` that ends a plain ssh login, as in `git@host:org/repo` or
`ssh://git@host/org/repo`. Any other `@` is rejected, including one that holds
no credential, such as an `@` in a repository path or an email address used as
an ssh login. The error names the component or the field and does not quote
the value.

Under [`RELEASE.md`](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#notice-owed-before-removal)
refusing input that would write a credential into a generated file has no
notice window.

**What to do.**

- If either URL held a credential in a bundle made before v1.6.0, revoke and
  reissue the credential first. Changing the URL does not remove it from the
  history of a Git repository or from a bundle already pushed to a registry.
- For a Kustomize source, clone over ssh with a key, or give git the
  credential through a credential helper. Drop the user name from a copied
  HTTPS clone URL such as `https://user@bitbucket.org/team/repo.git`, and set
  the git ref in `tag` instead of a query. Do the same in an older recipe that
  you pass to `--inherit-from` or `aicr upgrade-check`. For an older bundle
  directory, edit `recipe.yaml` in a copy and pass the copy, since the edited
  file no longer matches `checksums.txt`. Both commands read the object names
  from the copy as they would from the original. A bundle that has no
  `bundle-info.yaml` does not record them, so neither command can pin or
  compare the names.
- Remove a credential from the `--data` or `AICR_DATA_DIR` catalog itself.
  The catalog's files are copied into the bundle's `data/` folder. See
  [Credentials in URLs of a catalog copied into a bundle](#credentials-in-urls-of-a-catalog-copied-into-a-bundle).
- For the GitOps repository URL, give Argo CD, Flux or Fleet the repository
  credential in their own configuration, and write an ssh login as
  `ssh://git@host/org/repo`. If you drop a user name from the URL, drop it from
  the URL in the Argo CD repository Secret too, or the Secret no longer matches.

### Credentials in Helm chart repository URLs

**Surface:** CLI, REST, Go SDK, bundle and artifact schemas ·
**Deprecated in:** none (refuses a credential bound for a generated file) ·
**Removed in:** v1.6.0 (entry moves to Removed when its tag lands)

From v1.6.0, AICR rejects a Helm component whose `source` or `chart` holds a
`?`, or an `@` that can carry a credential, with `INVALID_REQUEST` (HTTP 400).
The deployers write both into the bundle, as they do the
[Kustomize source](#credentials-in-kustomize-source-and-gitops-repository-urls).

The check runs when the recipe is resolved or loaded, on every component in it,
enabled or not. It covers a `source` from an overlay, and a registry
`defaultRepository` in a `--data` or `AICR_DATA_DIR` catalog. A
`defaultRepository` or `defaultChart` that no component in the recipe uses is
checked only when
[the catalog is copied into a bundle](#credentials-in-urls-of-a-catalog-copied-into-a-bundle).
The error names the component and does not quote the value.

Any `@` in an `https://` or `oci://` URL is rejected, including one in a path
that holds no credential. The check looks only for `@` and `?`, so it does not
find a token in the path of a URL. Two forms that worked with some deployers have no
replacement. One is a signed URL, with a token in its query. The other is a URL
for a Helm plugin that uses `@` or `?`, such as
`git+https://github.com/org/repo@charts?ref=v1`. Publish such a chart to a chart
repository or an OCI registry.

Under [`RELEASE.md`](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#notice-owed-before-removal)
refusing input that would write a credential into a generated file has no
notice window.

**What to do.**

- If a chart repository URL held a credential in a bundle made before v1.6.0,
  revoke and reissue the credential first. Changing the URL does not remove it
  from the history of a Git repository or from a bundle already pushed to a
  registry.
- Remove the user name, password and query from the URL, in the recipe and in
  the `--data` or `AICR_DATA_DIR` catalog itself.
- Do the same in an older recipe that you pass to `--inherit-from` or
  `aicr upgrade-check`. For an older bundle directory, edit `recipe.yaml` in a
  copy, as described for a
  [Kustomize source](#credentials-in-kustomize-source-and-gitops-repository-urls).
- To make a bundle that needs no chart repository, use `--vendor-charts` and set
  `HELM_REPOSITORY_USERNAME`, `HELM_REPOSITORY_PASSWORD` and
  `AICR_HELM_REPOSITORY_HOST`. This needs an `https` repository that is not on a
  private address. See
  [Vendoring Charts for Air-Gap](cli-reference.md#vendoring-charts-for-air-gap).
- Without `--vendor-charts`, give the credential to what installs the charts:
  - `argocd` and `argocd-helm`: a repository Secret in the Argo CD namespace
    whose URL matches the `repoURL` of the `Application` source that sets
    `chart`. For an OCI chart, that URL ends in the chart name.
  - `flux`: a Secret in the same namespace, named in `spec.secretRef` of the
    generated `HelmRepository`.
  - `fleet`: a Secret in the same namespace, named in `spec.helmSecretName` of
    the generated `GitRepo` beside a `spec.helmRepoURLRegex` that matches the
    repository, or in `spec.helmSecretName` of the generated `HelmOp`.
  - `helmfile`: `<NAME>_USERNAME` and `<NAME>_PASSWORD` in the environment.
    `<NAME>` is the repository's `name` in the generated `helmfile.yaml` or
    `level-N.yaml`, in upper case with `_` for each `-`. No file changes.
  - `terraform`: `repository_username` and `repository_password` on
    `helm_release.this` in `modules/component/main.tf`. Every component shares
    that module, so read them from module variables that default to `null`, and
    set those only on the `module` block of the component that uses the private
    repository. Pass them from root variables marked `sensitive`, set with
    `TF_VAR_` environment variables, and never write the value in a file.
    Terraform keeps the password in its state.
  - `helm`: serve the chart from an OCI registry and run `helm registry login`
    before `deploy.sh`. The generated scripts pass no credential for an `https`
    repository.
- A generated file that you edit no longer matches the bundle's
  `checksums.txt`, and the next `aicr bundle` run writes it again without the
  edit.
- `aicr mirror list` and `aicr assess` have no way to log in to a private
  `https` chart repository. They warn and miss the images that only the chart
  names, unless the chart is in an OCI registry that you are logged in to.

### Credentials in URLs of a catalog copied into a bundle

**Surface:** `aicr bundle --data`, `POST /v1/bundle` serving an `AICR_DATA_DIR`
catalog, Go SDK `MakeBundle` ·
**Deprecated in:** none (refuses a credential bound for a generated file) ·
**Removed in:** v1.6.0 (entry moves to Removed when its tag lands)

A bundle made with a directory catalog from `--data`, `AICR_DATA_DIR` or the Go
SDK holds a copy of every file of the catalog in its `data/` folder, including
the files the recipe does not use. From v1.6.0, AICR makes no bundle from a
catalog with a `?`, or an `@` that can carry a credential, in one of these
fields of any `.yaml`, `.yml` or `.json` file:

- `helm.defaultRepository`, `helm.defaultChart` and `kustomize.defaultSource` of
  a `components` entry, as in `registry.yaml`
- `source` and `chart` of a `componentRefs` entry, as in an overlay, a mixin or
  a saved recipe

The check covers components that the recipe does not use. It fails with
`INVALID_REQUEST` (HTTP 400) before anything is written. The error names each
file, field and component, and does not quote the value. One `@` that ends a
plain ssh login, as in `git@host:org/repo`, is accepted. `aicr recipe`,
`aicr query` and `aicr mirror list` still accept such a catalog when no recipe
they resolve uses the component.

The check reads only these fields, and looks only for `@` and `?`. A secret
anywhere else in the catalog, such as in a values file or in the path of a URL,
is still copied into the bundle. So is one in a JSON value that a later repeat
of its key replaces. A file that is neither valid YAML nor valid JSON, such as a
YAML recipe with a repeated key, is not checked. It is copied unless AICR reads
it as an [overlay or mixin](#unreadable-overlays-and-mixins-in-a-catalog-copied-into-a-bundle).

Under [`RELEASE.md`](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#notice-owed-before-removal)
refusing input that would write a credential into a generated file has no
notice window.

**What to do.**

- If a catalog held a credential when a bundle was made from it before v1.6.0,
  revoke and reissue the credential first. Changing the catalog does not remove
  it from the history of a Git repository or from a bundle already pushed to a
  registry.
- Remove the user name, password and query from each URL that the error names.
  Move a saved recipe or an older bundle that it names out of the catalog.
- Point `--data` at a directory without Git metadata, such as a `git archive`
  export. Every file is copied, so a `.git/` folder carries the old value into
  the bundle after you correct the file.
- Before you upgrade a server, run `aicr bundle` from v1.6.0 with a recipe and
  with `--data` on the server's catalog directory. It makes the same check. The
  server reads its catalog once, so restart it after you correct a file.
- Give the credential to what fetches from the repository, as described for a
  [Kustomize source](#credentials-in-kustomize-source-and-gitops-repository-urls)
  and a [Helm chart repository](#credentials-in-helm-chart-repository-urls). A
  chart repository reached through a signed URL, such as one with an Azure Blob
  SAS token, has no supported form. Publish such a chart to a chart repository
  or an OCI registry.

### Unreadable overlays and mixins in a catalog copied into a bundle

**Surface:** `aicr bundle --data` with a saved recipe, Go SDK `MakeBundle` ·
**Deprecated in:** none (closes a fail-open path) ·
**Removed in:** v1.6.0 (entry moves to Removed when its tag lands)

AICR reads each `.yaml` file in `mixins/` as a mixin, and every other `.yaml`
file as a possible overlay unless it has a fixed role, such as `registry.yaml`,
or lies under `components/` or `checks/`. `aicr recipe --data` rejects a catalog
with such a file if its content is not a YAML mapping. It also rejects an
overlay or a mixin that has a field of the wrong type or holds
[a second document](#a-second-document-in-an-overlay-mixin-or-registryyaml), and
an unknown field in a mixin or in an `aicr.run/v1beta2` overlay.

Through v1.5, `aicr bundle --data` with a recipe saved earlier did not load these
files and copied them into the bundle unchecked. From v1.6.0 the bundle fails
with `INVALID_REQUEST` before anything is written. The error names each file and
shows none of its content. Any other file that is not valid YAML, such as a
manifest template under `components/`, is still copied.

The refusal covers a Helm chart template kept elsewhere in the catalog, such as
one in an earlier `argocd-helm` bundle written inside the `--data` directory.

Under [`RELEASE.md`](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#notice-owed-before-removal)
this aligns the permissive path with the strict one, so it has no notice
window. ADR-022 §8 has external data fail closed.

**What to do.** Correct an overlay or a mixin that the error names. Move any
other file that it names, such as a chart template or an older bundle, out of
the catalog. `aicr recipe` with the same `--data` reports what is wrong.

### `aicr validate` passing runs that strict results would fail

**Surface:** `aicr validate` exit code ·
**Deprecated in:** v1.6 · **Removed in:** v2.0.0

By default `aicr validate` exits `0` when every phase reports `passed` or
`skipped`, even if checks were withheld, never ran, all skipped themselves, or
crashed and were recorded as a skip, or if a result was unexpected or a
declared check had none. From v2.0.0,
[strict results](validation.md#exit-modes) are the default, and such a run
exits `8`.

Through v1.x, a run that exits `0` but would fail strict results logs a warning
on stderr naming the run verdict and each failing phase. Runs under
`--no-cluster` or `--fail-on-error=false` are unaffected: they get no warning,
and stay on today's rule in v2.0.0.

**What to do.** Pass `--strict-results` (or set
`spec.validate.execution.strictResults: true`) to adopt the new rule now. To
keep today's rule, including after v2.0.0, pass `--strict-results=false` (or set
`strictResults: false`), which also silences the warning.

### `aicr evidence verify` verdicts that strict results would change

**Surface:** `aicr evidence verify` verdict and exit code ·
**Deprecated in:** v1.6 · **Removed in:** v2.0.0

By default `aicr evidence verify` gives verdict `0` to a valid bundle that
records no `failed` or `other` result, even if the results recomputed from its
reports show checks that were withheld, never ran or all skipped themselves, a
crash recorded as a skip, an unexpected result, a declared check with no result,
or no requested phase at all. From v2.0.0,
[strict results](cli-reference.md#aicr-evidence-verify) are the default, and
such a bundle gets verdict `1` (process exit `2`). Evidence produced before
predicate schema `1.2.0` is judged the same way, from its recomputed results.
When its recipe or a report cannot be decoded, which today is only a warning,
it has the finding `outcome could not be recomputed` instead, so it too moves
from verdict `0` to verdict `1`.

Through v1.x, a bundle that gets verdict `0` but would fail strict results logs
a warning on stderr naming each finding.

Unlike [`aicr validate`](#aicr-validate-passing-runs-that-strict-results-would-fail),
there is no exemption for evidence from a `--fail-on-error=false` run: verify
judges what the evidence demonstrates, not how its run exited.

**What to do.** Pass `--strict-results` to adopt the new rule now. To keep
today's rule, including after v2.0.0, pass `--strict-results=false`, which also
silences the warning.

### `OCISource` loading a catalog no trust rule admits

**Surface:** Go SDK (`pkg/client/v1`) ·
**Deprecated in:** v1.6 · **Removed in:** v2.0.0

A `Client` built with `OCISource` now checks who signed the catalog before it
extracts it. Without `WithTrustPolicy`, the only rule is the built-in `nvidia`
rule, which admits only catalogs AICR's release workflow signed. A catalog it
does not admit still loads, as it has since `OCISource` shipped: one with no
catalog signature, one signed by anyone else, or one whose signatures could not
be checked, for example because the registry's referrers could not be read.

Through v1.x, construction logs a warning once through `slog`, and
`Client.CatalogArtifactVerification()` returns the record with `Admitted` set
to `false` and the warnings. The two main warnings are, with `<ref>` the
repository and digest passed to `OCISource`:

```text
catalog <ref> is not signed by AICR's release workflow; v2.0.0 refuses it. Pass aicr.WithTrustPolicy with a catalog rule that admits its signer.
catalog <ref> could not be checked: <cause>; v2.0.0 refuses an unverified catalog. Pass aicr.WithTrustPolicy with a catalog rule that admits its signer.
```

Other warnings can appear with them or in their place, such as one for a
catalog AICR's release workflow signed whose `metadata.name` is not `nvidia`.

From v2.0.0, `NewClient` and `NewClientContext` refuse a catalog the check
does not admit. A `Client` built with `WithTrustPolicy` already does, and is
unaffected. No identifier is deprecated, so `staticcheck` reports nothing.

**What to do.** Pass `aicr.WithTrustPolicy` with an `oci` catalog rule that
admits the catalog's publisher, or use the official catalog, signed by AICR's
release workflow. See
[Catalog rules](artifact-verification.md#catalog-rules) and
[Who published an OCI catalog](../integrator/go-library.md#who-published-an-oci-catalog).

### Values files with more than one YAML document

**Surface:** CLI, Go SDK, aicrd serving an `AICR_DATA_DIR` catalog ·
**Deprecated in:** v1.6 · **Removed in:** v2.0.0

A component values file is read as one YAML document. A file with a second
document after a `---` marker loads its first document only and drops the
rest, so a bundle built from it lacks values the file sets. Helm 4 reads every
document of such a file, so `helm template -f` with the same file renders
values the bundle never had. A final `---` with nothing after it counts as a
second document, and so does a second document that does not parse.

Through v1.x such a file still loads its first document, and AICR logs a
warning that names the file and v2.0.0, once per file per run. It warns
wherever it reads component values, which covers resolving a component's
values, the check that a mixin's overrides do not collide with a values file,
and binding an artifact image into a values file. From v2.0.0 AICR refuses the
file with an `INVALID_REQUEST` error that names it. Go SDK callers see the
warning through `slog`. A process that loads several catalogs warns once for
each path relative to the catalog root, so files at the same path in two
catalogs share one warning. No identifier is deprecated, so `staticcheck`
reports nothing. An API server logs the warning in its own log, once per file
while it runs, and responses carry no `Deprecation` or `Link` header for it.
Every values file in the embedded catalog holds one document, so only a values
file that an external catalog supplies, such as one under `--data` or
`AICR_DATA_DIR`, is affected.

A values file whose first document does not parse, or whose top level is not a
mapping, is refused as before, with the same error code.

**What to do.** Merge the documents into one mapping. Remove a final `---`
that has nothing after it.

### Recipes with more than one document

**Surface:** CLI, REST, Go SDK ·
**Deprecated in:** v1.6 · **Removed in:** v2.0.0

A recipe that `aicr recipe` writes is one document. An `aicr.run/v1` recipe
with a second document loads its first document only and drops the rest. In
YAML a second document follows a `---` marker, and in JSON it is anything
other than whitespace after the first value. A final `---` with nothing after
it counts as a second document, and so does content that does not parse.

Through v1.x such a recipe still loads its first document, and AICR logs a
warning that names the recipe and v2.0.0. From v2.0.0 AICR refuses it with an
`INVALID_REQUEST` error. This covers:

- a recipe that a command or the Go SDK loads, such as one passed with
  `--recipe`, `--inherit-from`, or the `--from` and `--to` flags of
  `aicr upgrade-check`
- a recipe sent to `POST /v1/bundle`, whose response also carries a `Link`
  header with `rel="deprecation"` that points to this entry
- the `recipe.yaml` of an evidence bundle that `aicr evidence verify`,
  `aicr evidence sign` or `aicr evidence publish` reads

Go SDK callers see the warning through `slog`. No identifier is deprecated, so
`staticcheck` reports nothing. An API server logs the warning once while it
runs.

An `aicr.run/v1beta2` recipe with a second document is refused as before, and
so is a prior recipe that `--inherit-from` reads under an artifact inventory or
that was resolved with one.

**What to do.** Delete everything after the first document, including a final
`---`. That keeps the result you get today.

### A base values file that cannot be read under an overlay values file

**Surface:** CLI, Go SDK ·
**Deprecated in:** none (closes a fail-open path) ·
**Removed in:** v1.6.0 (entry moves to Removed when its tag lands)

When a component reference names a values file other than the component's
`components/<name>/values.yaml`, AICR reads that base file first and lays
the named file over it. A base file that is missing still leaves the named
file to stand alone. A base file that exists but cannot be read, such as one
under `--data` without read permission, was treated the same way, so its
values were dropped without an error. Resolving the component's values now
fails with the read error, which names the file. The check that a mixin's
overrides do not collide with a values file already refused such a base
file, so the two readers disagreed. Under
[`RELEASE.md`](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#deprecation-policy)
this aligns the permissive reader with the stricter one, so it has no notice
window. It is an exception to
[`--data` directories the startup capture refuses](#--data-directories-the-startup-capture-refuses).
Through v1.x such a directory still loads, but resolving the values of a
component whose base values file it may not read now fails.

**What to do.** Make the base values file readable, or remove it if the
component has no base values.

### Profile-owned values under a vendored chart's name in an argocd-helm bundle

**Surface:** Bundle, CLI, Go SDK, aicrd ·
**Deprecated in:** none (closes a fail-open path) ·
**Removed in:** v1.6.0 (entry moves to Removed when its tag lands)

A bundle built with `--deployer argocd-helm --vendor-charts` takes an
install-time value in two forms, `gpuoperator.<path>` and
`gpuoperator.gpu-operator.<path>`, where `gpu-operator` is the vendored
chart's name. When the recipe has a selected profile, the bundle's profile
lock refused a value on a profile-owned path in the first form only. A bundle
from v1.6.0 or later refuses both when Helm renders it. `aicr bundle` and
`POST /v1/bundle` refuse a `--dynamic` or `dynamic` path in the second form
with `INVALID_REQUEST`, as they already do for the first, and so does the Go
SDK for `BundleOptions.DynamicValues`.

Under [`RELEASE.md`](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#deprecation-policy)
this aligns the permissive path with the strict one, so it has no notice
window. A bundle that is already built does not change.

**What to do.** Drop the value from the install, and from any Application
that sets it. To change what the profile decides, regenerate the recipe with
another `aicr recipe --profile` value.

### `aicr mirror list` overrides of a component the list leaves out

**Surface:** CLI, Go SDK ·
**Deprecated in:** none (closes a fail-open path) ·
**Removed in:** v1.6.0 (entry moves to Removed when its tag lands)

`aicr mirror list` ignored a `--set` that cannot take effect. It exited 0 with
the same list as without that override, so a typo in a component name left the
image the override chose out of the mirror. From v1.6.0 the command fails with
`INVALID_REQUEST` (exit code 2) in these cases:

- The recipe does not declare the component.
- The recipe declares the component but disables it, or
  `--set <component>:enabled=false` removes it. The check accepts that
  `enabled=false` override itself on any component the recipe declares.

`--set-json` and `--set-file` fail in the same cases. `Client.MirrorInventory`
returns the same error for an override passed with `WithMirrorValueOverrides` or
`WithMirrorTypedValueOverrides`.

`aicr bundle` already rejects each of these overrides for the same recipe, so
under [`RELEASE.md`](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#deprecation-policy)
this aligns the permissive path with the strict one and has no notice window.
No ADR governs this check, so this entry records the rationale.

**What to do.** Correct the component name, or remove the override. A script
that passes one list of overrides for several recipes has to leave out those
whose component a recipe does not deploy, as it already does for
`aicr bundle`. See
[Overrides that cannot take effect are rejected](bundling.md#overrides-that-cannot-take-effect-are-rejected).

## Removed

### Alpha artifact `apiVersion` values

**Surface:** bundle and artifact schemas ·
**Deprecated in:** v0.22 · **Removed in:** v1.0.0

Every artifact AICR generates carried an alpha `apiVersion` — `aicr.run/v1alpha2`
for most kinds, `aicr.run/v1alpha3` for profile-bearing recipes. Those values were
replaced by maturity-appropriate targets, per
[ADR-022](https://github.com/NVIDIA/aicr/blob/main/docs/design/022-artifact-maturity-and-deprecation.md).

| Kind | Retired | Replacement |
|---|---|---|
| `Snapshot`, default `RecipeResult`, `RecipeCriteria`, `BundleProvenance` | `aicr.run/v1alpha2` | `aicr.run/v1` |
| `AICRConfig`, catalog `RecipeMetadata`, `RecipeMixin`, `ComponentRegistry` | `aicr.run/v1alpha2` | `aicr.run/v1beta1` |
| Profile-bearing `RecipeMetadata` and `RecipeResult` | `aicr.run/v1alpha3` | `aicr.run/v1beta2` |

**What to do.** Generated artifacts — snapshots, resolved recipes, bundle
provenance — are recaptured or regenerated by re-running the command that
produced them. Files you authored — `AICRConfig`, and any external
`RecipeMetadata`, `RecipeMixin`, or `ComponentRegistry` in a `--data` catalog —
are edited by hand. AICR has no conversion layer and does not rewrite your
catalog.

**The window was v0.22 only, and it has closed.** v0.21 and v0.22 read both the
alpha and the target values; v1.0.0 reads only the target, and rejects an alpha or
absent `apiVersion` with a message naming the value, the expected value, and the
release that withdrew it. An archived artifact whose source cannot be recaptured
stays readable only with a retained v0.21 or v0.22 binary. See
[catalog and binary compatibility](../integrator/data-extension.md#catalog-and-binary-compatibility)
for the release-by-release table.

**Go importers.** The retirement also removed the exported `pkg/header`
identifiers that named the alpha values. `pkg/header` sits outside the
`pkg/client/v1` SDK surface the API compatibility gate covers, so this reaches
you as a compile error rather than a recorded API break.

| Removed | Replace with |
|---|---|
| `APIVersionV1Alpha2` | the bare segment for your track — `APIVersionV1`, `APIVersionV1Beta1`, or `APIVersionV1Beta2` |
| `APIVersionV1Alpha3` | `APIVersionV1Beta2`; it only ever named the profile-bearing track |
| `GroupVersion` | the full group/version for your track — `GroupVersionV1`, `GroupVersionV1Beta1`, or `GroupVersionV1Beta2` |
| `RecipeResultGroupVersion` | `GroupVersionV1Beta2`, for the same reason |
| `WarnDeprecatedAPIVersion` | nothing — a retired value is rejected now, not warned about. `RetirementNote` supplies the `(… was retired in v1.0.0)` clause for the rejection message |
| `ResetAPIVersionRecorderForTest` | nothing — the warning recorder it reset is gone |

The two constant families are not interchangeable: an `APIVersion*` constant is
a bare segment (`v1beta1`), while a `GroupVersion*` constant carries the group
as well (`aicr.run/v1beta1`). Use the Kind table above to pick your track, and
alias the constant rather than the string it happens to equal — the tracks hold
distinct values now, so a collapsed alias shows up as a wrong value rather than
a latent one.

### Empty `apiVersion` on artifacts

**Surface:** bundle and artifact schemas ·
**Deprecated in:** v0.22 ·
**Removed in:** v1.0.0 for `Snapshot`, `RecipeCriteria`, and `RecipeResult`
inputs; v0.21 for `RecipeMetadata` overlays

Artifacts predating the `apiVersion` field loaded with the field absent or
empty. That tolerance retired alongside the alpha values — except for
`RecipeMetadata`, which lost it a release early and without a warning window;
see below.

One narrowing landed earlier than the rest: as of v0.21, a `RecipeMetadata`
overlay passed directly (`aicr bundle -r overlay.yaml`,
`aicr validate -r overlay.yaml`) must carry an `apiVersion`, because the catalog
scanner already required one and the two paths disagreed on the same bytes
([#2421](https://github.com/NVIDIA/aicr/issues/2421)). `Snapshot`,
`RecipeCriteria`, and hydrated `RecipeResult` inputs kept the tolerance until
v1.0.0.

**What to do.** Add an `apiVersion` header to any artifact you author or retain.
Use the target value from the table above; v1.0.0 and later accept only the
target.

### The `--feature` flag and `evidence.cncf.features` key

**Surface:** CLI, config file, Go SDK ·
**Deprecated in:** v1.3 · **Removed in:** v1.3

The `validate` command's `--feature` (`-f`) scoped the sections of the bash evidence
collector that `--cncf-submission` ran. The collector was deleted when
`aicr validate --phase conformance` became the only runner for CNCF AI
conformance ([#3602](https://github.com/NVIDIA/aicr/issues/3602), ADR-007
amendment): every conformance check the recipe declares runs, so there is no
section list to scope: the recipe's `validation.conformance.checks` decides
what runs, `--skip-check` already scopes a CI run by name, and a submission
run refuses `--skip-check` on purpose. The flag is removed outright (the CLI
reports it as an unknown flag), a config document that sets
`spec.validate.evidence.cncf.features` does not load, and the Go SDK refuses a
non-empty `CNCFCollectOptions.Features` with `INVALID_REQUEST`. The frozen v1
surface owes notice before a removal; the removal shipped with the collector
because the behavior the flag selected no longer exists, and it is recorded
here for that reason.

**What to do.** Drop the flag or key. To write the submission directory, pass
`--cncf-submission --evidence-dir <dir>` with `spec.validate.evidence.cncf.vendor`
in `--config`; see
[CNCF submission evidence](validation.md#cncf-submission-evidence).

### `--evidence-dir` without `--cncf-submission`

**Surface:** CLI, config file ·
**Deprecated in:** v1.3 · **Removed in:** v1.3

`--evidence-dir` alone rendered the CNCF evidence pages from a conformance run
that was not a submission. The ADR-007 amendment makes the two flags require
each other (evidence is written only for a submission run), so `--evidence-dir`
without `--cncf-submission`, and `spec.validate.evidence.cncf.dir` without
`cncfSubmission: true`, are refused with `INVALID_REQUEST`
([#3602](https://github.com/NVIDIA/aicr/issues/3602)).

**What to do.** Add `--cncf-submission` (or `cncfSubmission: true`). The same
checks run with the same verdicts; the run additionally adds the requirement
aggregation to its exit status, see
[Exit status of a submission run](validation.md#exit-status-of-a-submission-run).

### `--cncf-submission` without `--recipe` or without the conformance phase

**Surface:** CLI, config file ·
**Deprecated in:** v1.3 · **Removed in:** v1.3

A submission run used to accept no recipe: the collector detected the
cluster's capabilities itself. The single runner selects the conformance
checks from the recipe, so `--cncf-submission` without `--recipe` (or
`spec.validate.input.recipe`) is refused with `INVALID_REQUEST`, as every
other validate run already was. It is also refused when the `--phase`
selection leaves the conformance phase out, since the evidence is rendered
from that phase's checks and every requirement would otherwise read not
tested ([#3602](https://github.com/NVIDIA/aicr/issues/3602)).

**What to do.** Pass `--recipe <recipe.yaml>` (the deployed bundle's
`bundle/recipe.yaml` is the usual input) and `--phase conformance` or
`--phase all`.

### `Client.CollectCNCFEvidence` argument contract

**Surface:** Go SDK ·
**Deprecated in:** v1.3 · **Removed in:** v1.3

The signature is unchanged, and three documented semantics changed with the
collector's removal ([#3602](https://github.com/NVIDIA/aicr/issues/3602)):

- A nil `*RecipeResult`, documented as optional (the collector then detected
  the cluster's capabilities), is refused with `ErrCodeInvalidRequest`: the
  run selects its conformance checks from the recipe.
- `CNCFCollectOptions.NoCluster`, documented as a test mode that reported
  every section skipped, is refused with `ErrCodeInvalidRequest`: submission
  evidence comes from checks that ran on a live cluster. The field is marked
  `Deprecated`.
- `CNCFEvidenceFeatures()` returns an empty slice instead of the nine feature
  names, and is marked `Deprecated` together with
  `CNCFCollectOptions.Features`, which is refused when non-empty (see the
  entry above).

The method is now the submission run itself: snapshot, the conformance phase
the recipe declares, render, and the exit rule of
`CNCFRequirementAggregate.Outcome`. Its cluster footprint is the CLI's, not
the kubectl collector's: the snapshot agent runs privileged (hostPID,
hostNetwork and host mounts for the GPU, SystemD and OS collectors) in
`CNCFCollectOptions.Namespace` (default `aicr-validation`), and
`ValidateState` creates per-run RBAC for the validator Jobs, a cluster-admin
binding by default. A caller that needs a restricted agent or its own
validator ServiceAccount composes `CollectSnapshot`, `ValidateState`,
`MergeReports` and `RenderCNCFEvidenceWithResult` (or `WriteCNCFSubmission`)
directly. `staticcheck`
reports the deprecated members as `SA1019` at build time.

**What to do.** Pass the recipe from `LoadRecipe` or `ResolveRecipe`; for an
offline dry-run call `ValidateState` with `WithValidationNoCluster(true)`
instead; drop `Features` and any use of `CNCFEvidenceFeatures()`. See
[Go library](../integrator/go-library.md#cncf-ai-conformance-evidence).

### `aicr evidence verify` passing a bundle with an unfinished check

**Surface:** CLI, Go SDK ·
**Deprecated in:** v1.4 · **Removed in:** v1.4

A check that ends without a verdict (CTRF status `other`: a crash, a timeout, a
wait the run gave up on) blocks `aicr validate`, but the evidence predicate
counted only `passed`, `failed` and `skipped`. A phase whose only blocking
result was `other` summarized as clean, and `aicr evidence verify` reported the
bundle as passing (verdict `0`, process exit `0`). From predicate schema
`1.1.0` the phase summary records an `other` count, and a phase with `other`
above zero gets verdict `1`, "recorded validator phase results show failures"
(process exit `2`), exactly as a `failed` check does. The Go SDK's
`EvidenceVerification.Exit` reports `EvidenceExitValidPhaseFailures` for the
same bundles.

This closes a fail-open gate rather than deprecating a behavior:
`aicr validate` already rejected these runs, and the verifier now agrees with
it, so per the
[deprecation policy](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#deprecation-policy)
it owes no notice window. Bundles whose predicate has no `other` field,
including every bundle produced before schema `1.1.0`, verify exactly as
before. An `aicr` verifier older than this change ignores the new field and
verifies a schema `1.1.0` bundle as it did before.

**What to do.** Nothing, unless a CI gate expects verdict `0` from a bundle
whose run had a check end without a verdict. Fix that check and re-run
validation, or treat verdict `1` the way the gate already treats a `failed`
check.

### Negative `BundleOptions.Nodes` in the Go SDK

**Surface:** Go SDK (`pkg/client/v1`) ·
**Deprecated in:** none (closes a fail-open path) ·
**Removed in:** v1.5

`Client.MakeBundle` clamped a negative `BundleOptions.Nodes` to 0 and built the
bundle, while the CLI already rejected a negative `--nodes` and the REST
`nodes` parameter is declared with a minimum of 0. [ADR-030](https://github.com/NVIDIA/aicr/blob/main/docs/design/030-node-count-sizing.md)
has every count input reject a negative value, so the SDK rejects it the same
way, with `INVALID_REQUEST`, whether or not `SizeMemory` is set. A `BundleOptions`
that sets `Config` is unaffected: `Config` supersedes the flat fields. Under
[`RELEASE.md`](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#deprecation-policy)
this aligns a permissive path with the stricter ones, so it has no notice
window.

**What to do.** Pass 0 for "no count" instead of a negative value.

### `archiveDigest` on a component ref where readers ignored it

**Surface:** CLI, REST, Go SDK, artifact schemas ·
**Deprecated in:** none (closes a fail-open path) ·
**Removed in:** v1.5

A component ref's `archiveDigest` names the SHA-256 of its chart archive
([#3221](https://github.com/NVIDIA/aicr/issues/3221)). Before v1.5 no reader
knew the key. Paths that decode strictly rejected it as unknown: static
validation of an overlay or mixin, an `aicr.run/v1beta2` recipe, and a recipe
read for `--inherit-from` under an artifact inventory. Paths that decode
leniently dropped it: a `v1beta1` overlay loaded from a catalog or passed with
`-r`, and an `aicr.run/v1` recipe loaded from a file (`aicr bundle -r`,
`aicr validate -r`, `aicr query -r`, `aicr mirror list -r`,
`aicr evidence digest -r`, and `--inherit-from` without an artifact
inventory) or sent to `POST /v1/bundle`. Both kinds of path now accept a
well-formed digest a release before AICR writes it, and the lenient paths now
reject the following, each of which a strict path already rejected:

- An overlay or mixin that sets `archiveDigest` is rejected with
  `INVALID_REQUEST`, which fails the whole catalog load.
- An enabled recipe ref whose `archiveDigest` is malformed, or sits on a ref
  that names no Helm chart source, is rejected with `INVALID_REQUEST`.
- An enabled recipe ref whose `archiveDigest` differs from its registry
  entry's `helm.defaultDigest` for the same chart pin is rejected with
  `CONFLICT` when the recipe is loaded, with or without `--vendor-charts`.
- With `--vendor-charts`, a pulled chart that does not match the recipe's
  `archiveDigest` fails the bundle with `CONFLICT`.

Under [`RELEASE.md`](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#deprecation-policy)
this aligns the permissive paths with the strict ones, so it has no notice
window.

**What to do.** Remove `archiveDigest` from overlays and mixins, and pin the
digest as `helm.defaultDigest` in the component's registry entry instead. In a
recipe, remove an `archiveDigest` you did not mean to set, or correct it to
the SHA-256 of the chart archive the ref names.

### Kustomize target syntax in a component's `path` or `source`

**Surface:** CLI, REST, Go SDK, bundle and artifact schemas ·
**Deprecated in:** v1.5 · **Removed in:** v1.5

A Kustomize component's `source`, `path` and `tag` are joined into one build
target, `SOURCE//PATH?ref=TAG`. The fields were not checked one by one,
so three undocumented forms built. Each field is now checked on its own, and
each form is rejected with `INVALID_REQUEST`:

- **A whole target in `path`, with no `source`**
  (`path: https://github.com/org/repo//deploy?ref=v1.0.0`). A `path` without a
  `source` is now read as a local directory only, so this is rejected when the
  bundle is built, because no such directory exists.
- **A query after the path** (`path: deploy?ref=v1.0.0`), or a `?` in `source`.
  Rejected when the recipe is resolved and again when the bundle is built.
- **A local directory in `source`** (`source: /srv/kustomize`, `path: app`).
  A `source` is now a git repository URL in a form Kustomize clones. Rejected
  when the recipe is resolved and again when the bundle is built.

The rules are listed under
[Kustomize components](../integrator/recipe-development.md#kustomize-components).
A `tag` is now passed to git exactly as written. A `tag` that was written
already escaped for the target's query (`release%2F1.4`) was decoded before;
now it reaches git as written.

The documented form, with the three fields set separately, is unchanged. The
frozen v1 surface owes notice before a removal; this one ships without a
window because a field can only be checked once it holds its own part of the
target and nothing else, and it is recorded here for that reason.

**What to do.** Move the repository URL to `source` and the git ref to `tag`,
and leave only the directory in `path`. For a local directory, set `path` to
the whole directory and leave `source` out. Write a `tag` as git names it.

### `flux` bundles with values a manifest template rejects

**Surface:** CLI, REST, Go SDK ·
**Deprecated in:** v1.5 · **Removed in:** v1.5

A manifest template can reject its values with `fail`. The `helm`,
`helmfile`, `terraform`, `argocd`, `argocd-helm` and `fleet` deployers render
manifest templates when the bundle is generated, so such values fail
`aicr bundle` with `INVALID_REQUEST`. The `flux` deployer ships the templates
unrendered, so the same values produced a bundle, and the release failed when
Flux rendered it on the cluster. `flux` now renders each template once when
the bundle is generated, discards the output, and fails the bundle on a
template's `fail`, with the same message as the other deployers. The check
evaluates `default` as Helm does, so where a template's `fail` depends on a
`false`, `0` or empty value passed to `default`, `flux` follows Helm and not
the other deployers.

This closes a fail-open gate rather than deprecating a behavior: Flux already
refused these values when it rendered the release, so per the
[deprecation policy](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#deprecation-policy)
it owes no notice window. Only a template's own `fail` refuses the bundle. A
component with a `--dynamic` path is logged and not checked, because `flux`
moves that path's value into a ConfigMap that is completed at install time,
and a template that AICR's renderer cannot evaluate is logged and left for
Flux. A file whose name starts with `_`, which Helm treats as a partial, is
not checked either. See
[Overrides that cannot take effect are rejected](bundling.md#overrides-that-cannot-take-effect-are-rejected).

**What to do.** Nothing, unless a pipeline generates a `flux` bundle from
values a template rejects and expects `aicr bundle` to succeed. Supply the
values the template's message asks for, or declare them with `--dynamic` to
set them at install time.

### Kustomize components on `POST /v1/bundle`

**Surface:** REST ·
**Deprecated in:** v1.5 · **Removed in:** v1.5

`POST /v1/bundle` rejects a recipe that carries a Kustomize component: a
`componentRef` with `type: Kustomize`, or one that sets `tag` or `path`. The
response is HTTP 400 (`INVALID_REQUEST`), and `details.components` names the
components. The check reads the recipe as posted, so it also applies to a
component that is disabled, or that the `bundlers` or `set` parameters would
leave out of the bundle.

A Kustomize component is built when the bundle is made, from a git clone of its
`source` or from a local directory, on the machine that makes the bundle. For
this endpoint that machine is the server. The published `aicrd` image contains
no `git`, so a component with a `source` never produced a bundle there: the
request failed with HTTP 500 partway through the build. A component with only
a `path` names a directory on the server, where the client's kustomization is
not present.

The frozen v1 surface owes notice before a removal. This one ships without a
window because the published image could not build a client's Kustomize
component over this endpoint, and it is recorded here for that reason. Two
kinds of request that returned a bundle before now get the 400:

- A recipe whose Kustomize component was disabled (`overrides.enabled: false`),
  or left out with `bundlers` or `set=<component>:enabled=false`. The bundle
  was built without that component.
- A request to a deployment that runs its own server image with `git` added,
  or that keeps kustomizations on the server's filesystem. Such a deployment
  could build these components over the API.

**What to do.** Bundle the recipe with `aicr bundle`, which builds Kustomize
components on the machine that runs it, or remove the Kustomize component from
the recipe you post. A recipe resolved from the embedded catalog carries no
Kustomize component and is unaffected.

### `--require-gpu` skipping GPU node auto-targeting in restricted snapshot mode

**Surface:** CLI, config file, Go SDK ·
**Deprecated in:** v1.5 · **Removed in:** v1.5

`aicr snapshot --privileged=false --require-gpu`, with no `--node-selector` or
`--runtime-class`, now targets nodes labeled `nvidia.com/gpu.present=true`, as
every other restricted run does. It used to skip
[GPU node auto-targeting](agent-deployment.md#gpu-node-auto-targeting). Restricted
mode adds no `nvidia.com/gpu` request, so the agent could land on a CPU node. The
same applies to `spec.snapshot.agent.requireGpu` with
`spec.snapshot.execution.privileged: false`, and to a Go SDK `AgentConfig` with
`RequireGPU` set and `Privileged` false. Each run placed this way logs a warning.

If the labeled GPU nodes cannot run the agent, the run now times out instead of
finishing on a CPU node. This ships without a notice window because the skipped
auto-targeting left restricted `--require-gpu` runs with no GPU placement at all.

**What to do.** Nothing, if the agent should run on a GPU node. To choose its node,
set `--node-selector`, `spec.snapshot.agent.nodeSelector`, or
`AgentConfig.NodeSelector`.

### Missing values and manifest files in `aicr recipe validate`

**Surface:** CLI, Go SDK ·
**Deprecated in:** v1.5 · **Removed in:** v1.5

`aicr recipe validate` now fails when a recipe it resolves reads a values
file or manifest file that the catalog does not have. Validating the catalog
resolves one recipe for each overlay that declares criteria, and the base
recipe a request that names no overlay criteria resolves to, such as
`aicr recipe --nodes 1`; validating one
file resolves at most that file's own overlay. It used to pass such a
catalog, which then failed when a bundle was built from that recipe. The Go
SDK's `ValidateRecipeCatalog` functions return the same `error` diagnostic.

This ships without a notice window. Bundling already rejects the recipe as
authored, so the change brings the static check in line with it, as
[RELEASE.md](https://github.com/NVIDIA/aicr/blob/main/RELEASE.md#notice-owed-before-removal)
allows for closing a fail-open gate.

One case is newly rejected even though it bundles. Validation does not apply
bundle-time options, so a recipe that bundles only because an option drops
the missing file now fails. Two examples are `--set <component>:enabled=false`
and `--set dynamo-platform:a4xStorageClass.create=false`. The maintainers
decided that the waiver covers this case too. A bundle-time option is the
operator's change to the recipe at install time, not part of the catalog,
and the catalog itself names a file it does not have. No ADR governs this
check, so this entry records the rationale.

A missing health check also fails the command, as before. Any other missing
file that the catalog names is reported as `info` and does not fail the
command. See
[`aicr recipe validate`](cli-reference.md#aicr-recipe-validate) for which
files those are.

**What to do.** Add the file, or correct or remove the path that names it.
