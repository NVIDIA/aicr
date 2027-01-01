# Data Extension via `--data`

Extend AICR's embedded recipe catalog with your own overlays, components, and
criteria values at runtime — no fork, no rebuild. This is how operators add
private/proprietary content (internal cloud providers, in-house GPU SKUs,
commercial platforms, customer-specific scheduling) on top of the OSS catalog
shipped with the binary.

The `--data <dir>` flag layers an external directory on top of the embedded
catalog. The embedded catalog is precedence-low; your directory is
precedence-high. Adding a file under the right path either supplements (for
catalog content) or overrides (for component files) the embedded equivalent.

## Use a fully external catalog

Add `--external-only` to load only the directory selected by `--data`:

```bash
aicr recipe --data ./catalog --external-only --service my-cloud --accelerator my-gpu
aicr recipe list --data ./catalog --external-only
aicr recipe validate --data ./catalog --external-only ./catalog/overlays/base.yaml
```

The mode is available on every `--data` command: `recipe`, `recipe list`,
`recipe validate`, `query`, `bundle`, `validate`, and `mirror list`. In an
`AICRConfig`, set `spec.recipe.data` and `spec.recipe.externalOnly: true`.
An explicit `--external-only=false` overrides the config setting. The CLI
reads neither `--data` nor `--external-only` from the environment. The API
server takes the same selection from `AICR_DATA_DIR` and `AICR_EXTERNAL_ONLY`;
see [Recipe catalog](../user/api-reference.md#recipe-catalog).

Your directory must provide `registry.yaml`, `overlays/base.yaml` for recipe
resolution, and every referenced overlay, mixin, component values file,
manifest, upgrade record, sizing file and health-check assertion. Validator operations
also require `validators/catalog.yaml`. An NCCL check that self-installs
Kubeflow Trainer also needs a `kubeflow-trainer` entry in `registry.yaml`,
unless the recipe or `AICR_NCCL_TRAINER_VERSION` gives the version; without
one it fails with `INVALID_REQUEST`. Required files or entries that are
missing produce an error naming the missing input. Optional files remain
optional; they never inherit embedded content. `aicr recipe validate --data
./catalog --external-only` reports every referenced file that is missing in
one run, without a cluster.

Without its own `components/<name>/images.yaml`, a component declares none of
the images its operator launches, and `aicr mirror list` gives no warning.

The invoking CLI's catalog provider does not read, enumerate, merge or fall
back to embedded catalog files.
A same-path profile-only overlay therefore cannot extend an embedded overlay;
supply the complete external declaration. The layering rules and optional
folder layout below describe the default mode without `--external-only`.

The flag controls catalog data. Deployer and renderer templates, conformance
schemas and trust roots remain embedded implementation resources. `aicrd`
serves one catalog, selected when it starts. In-cluster validator images also carry their own embedded catalogs,
and the external catalog is not passed to them, in either layered or
external-only mode. `aicr validate` instead reads your catalog itself and
sends the checks what they need from it:

- the `kubeflow-trainer` pin the NCCL checks self-install when neither the
  recipe nor an environment override supplies a version;
- what `expected-resources` derives from component values and manifests:
  value-gated health checks, Nodewright CR names and RDMA fabric resources;
  and
- the secondary networks `secondary-network-attachment` probes: each
  NetworkAttachmentDefinition the recipe renders, directly or from a
  `SriovNetwork` or `SriovIBNetwork`, and each nv-ipam IPPool's subnet.

If you deploy with Flux and your network manifests are templates, pass the
bundle you deployed with `aicr validate --bundle <dir>`. Flux renders those
templates in the cluster, with a chart version and namespace that only the
bundle records, and `--bundle` makes validation render them in that context.
Validation still reads the manifests and values from your catalog and the
recipe, so validate with the catalog the bundle was built from; a value
changed with `aicr bundle --set` is not seen.

Each validator image reports the input version it reads. With `--data` or
an artifact inventory, a check's verdict is reported `other` when its image
reports a version below the one that check needs, or none. With `--bundle`,
the same applies to `secondary-network-attachment` with any catalog. The cutoff is per
check: an image that reads version 2 keeps its NCCL and `expected-resources`
verdicts, and only its `secondary-network-attachment` verdict is reported
`other`. The reverse
skew fails, whatever the catalog: a check in a newer image that needs a
derived value fails with `INVALID_REQUEST` on the older input. Use a
validator image that matches your `aicr`; a newer image, such as `edge`,
needs an `aicr` built from the same or a later commit.
Artifact-signing commands that specifically sign the shipped
catalog do not accept `--data` or `--external-only`.

## Composing catalogs

`--data` layers one directory over the embedded catalog. To bring in several
catalogs, each published by whoever owns it (a cloud provider, an ISV, a
partner), compose them with the repeatable `--with`:

```bash
# the built-in catalog plus a partner catalog
aicr recipe --with nvidia --with ./partner-catalog --service my-cloud --accelerator h100 --intent inference

# two catalogs and no built-in catalog at all
aicr recipe list --with ./base-catalog --with ./partner-catalog
```

Each value is `nvidia`, the built-in catalog, or the path of a catalog
directory. Repeat the flag to add a catalog. Each value is taken whole, so a
directory whose path contains a comma can be named. `--with` is available
wherever `--external-only` is, except `recipe validate`, which checks one
directory and rejects it. Give `--with`, `--data`, `--external-only` and
`--config` after the subcommand that reads them: `aicr recipe --with ./a list`
is rejected, because `recipe list` reads only its own flags; use
`aicr recipe list --with ./a`. In an `AICRConfig`,
list the catalogs under `spec.recipe.catalogs`; each entry is also taken whole.
`--with` on the command line replaces that list. With neither `--with` nor
`spec.recipe.catalogs`, nothing changes: the built-in catalog is used, and
`--data` and `--external-only` behave as described above.

**A catalog has a name.** Every catalog passed to `--with` declares it in its
`registry.yaml`:

```yaml
apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
metadata:
  name: partner
components: []
```

The built-in catalog declares `nvidia`, and the name is reserved: no other
catalog may declare it. Two catalogs in one composition may not share a name.
A catalog without `metadata.name` is rejected. The field is optional for a
`--data` directory.

A name is a lowercase DNS label: lowercase letters, digits and `-`, starting
and ending with a letter or digit, at most 63 characters. `NVIDIA` is
rejected rather than treated as a second spelling of `nvidia`, because names
appear in error messages and in the provenance of what a composition built.

**Composition is a union of graphs, not a stack of layers.** The catalogs are
sorted by declared name, so the result is the same whatever order they are
given in. A catalog's overlays and mixins can reference the other catalogs':
a partner overlay can name an `nvidia` overlay as its `spec.base`. A reference
that no composed catalog defines fails when the composition is built, naming
the missing overlay or mixin and the catalog and file that referenced it:

```text
catalog "partner": overlays/partner-leaf.yaml references overlay "h100-eks-ubuntu-training",
which no composed catalog defines (composed: partner); add the catalog that provides it with --with
```

**Every collision fails.** Two catalogs that define the same node are an
error that names both, never a silent override:

| Collision | Where it is found |
|---|---|
| The same component name | `registry.yaml` |
| The same override key: a component name or a `valueOverrideKeys` alias that another catalog's component also uses | `registry.yaml` |
| The same validator name | `validators/catalog.yaml` |
| The same overlay name, or the same mixin name; an overlay name is compared under its current spelling, so `vr200-x` collides with `vera-rubin-nvl72-x` | any `.yaml` file, at any path |
| The same file path (values, manifests, health checks, upgrade records); a manifest renamed with the accelerator counts under both its earlier and current path | any |
| A second base recipe | a `base.yaml` in any `overlays/` directory, at any depth |
| An overlay other than the base recipe named `base` | any `.yaml` file, at any path |

A composition has exactly one base recipe, the resolution root of every
overlay that does not name another overlay as its `spec.base`. Two base
files fail, even when one catalog ships both. A composition in which no
catalog supplies one fails too, naming the first overlay that needs it, or
saying that no catalog provides a base when no overlay names one:

```text
catalog "partner": overlays/leaf.yaml extends the base recipe, which no composed catalog provides (composed: partner);
add the catalog that supplies overlays/base.yaml, such as nvidia, with --with
```

So the `--with ./base-catalog --with ./partner-catalog` example above works
because `./base-catalog` ships an `overlays/base.yaml`.

Only files that a loader reads take part: `.yaml` files, any file under
`components/`, any file that the catalog's `registry.yaml` names by path
(`healthCheck.assertFile`, `upgrades.file` or `manifestFiles`), and any file
an overlay, base or mixin names in a `componentRef` (`valuesFile`,
`manifestFiles` or `preManifestFiles`), whatever its extension or directory.
Other files, such as a catalog's `README.md` or `LICENSE`, are not compared
or walked, so two catalogs may each ship one. A file only a `--data` overlay
or registry names is read from the one composed catalog that ships it; if
several ship it, reading it fails as a collision.

**Identity is never silently overridden; behavior can still be extended.**
Composition protects what a node is called. It does not stop a partner
overlay whose `criteria` match a request from being selected next to the
`nvidia` overlays and changing the version or values of a component that
`nvidia` defines, which is the point of an overlay. Read a catalog's overlays
before composing it, as you would read any dependency.

**Where the result comes from.** `aicr recipe list` reports each overlay's
`source` as `embedded` for the built-in catalog and `external` for a catalog
directory, so a partner overlay stays `external` whether or not `--data` is
also given.

**When directories are read.** At startup AICR takes a separate snapshot of
each `--with` directory and any `--data` override. It validates the composition
and serves later reads from those same bytes. Start a new client to see files
added, edited or removed after startup. The [capture limits](#catalog-identity-in-recipes)
apply per directory. If capture refuses a directory, AICR warns and reads
that directory live. Later edits to existing files will be visible to the
client, so keep the directory unchanged while using it. Cancellation or
expiry of the caller's deadline still stops construction.

**Limits.**

- `aicr bundle --attest` is rejected when the composition includes a catalog
  directory or a `--data` layer. Only the override is copied into `data/`, so
  the bundle cannot attest to the whole composition. Remove `--attest` or
  build the bundle from a single `--data` catalog.
- `--require-evidence` fails for any composed source, like `--data`.
- Capturing a catalog artifact from a composed catalog is not supported, and a
  catalog directory that ships `artifacts/inventory.yaml` is rejected by
  `--with`. Apply an inventory to a single catalog with `--data` and
  `--external-only`.
- A recipe resolved from a composition carries no `metadata.catalog`, and
  `WithRequiredCatalogCapture` refuses a composed source. A digest per declared
  catalog is a later phase.

**`--data` stays the override.** `--data <dir>` is still one override
directory applied last, with last-wins precedence, now on top of the composed
catalogs. `--with` and `--external-only` cannot be combined: external-only
composes nothing.

When `nvidia` is not selected, no embedded catalog file is read.
`--debug` logs the catalog that owns each file read through the composition.

## Use cases

| Need | How `--data` helps |
|---|---|
| Add a non-public Kubernetes service (`service=ncp-internal`) | Drop an overlay declaring that criteria value; the criteria registry admits it. |
| Add a proprietary platform (`platform=nvmesh`) | Same — an overlay's `spec.criteria.platform` registers the value. |
| Add a future GPU SKU before AICR's next release | Add `accelerator: <name>` in an overlay; CLI / API admit it on the fly. |
| Add an internal component (e.g., an in-house operator) | Add a component definition under `components/` and reference it in an overlay or mixin. |
| Override an embedded chart version / values file | Drop a same-path file under your `--data` dir; external takes precedence. |
| Customize per-deployment scheduling without an overlay | Use `--config aicr-config.yaml` with `bundle.scheduling.*` — `--data` is for catalog content, not per-cluster ephemera. |

## Folder layout

The external directory mirrors AICR's embedded `recipes/` tree. Drop only the
paths you need; AICR loads any subset.

```text
my-external-data/
├── registry.yaml             # REQUIRED — your component definitions
├── mixins/                   # Optional — composable overlay fragments
│   └── platform-internal.yaml
├── overlays/                 # Optional — your overlays (flat or subdirs ok)
│   └── ncp-internal-h100-training.yaml
├── components/               # Optional — Helm values, raw manifests, etc.
│   └── my-internal-operator/
│       ├── values.yaml
│       └── manifests/
│           ├── namespace.yaml
│           └── rbac.yaml
└── validators/               # Optional — validator catalog overrides
    └── catalog.yaml           # merged by validator name with the embedded catalog
```

The loader walks the tree recursively (`filepath.WalkDir`), so subdirectories
inside `overlays/` are supported and useful for organizing by service / customer
/ team:

```text
overlays/
├── ncp-customer-a/
│   ├── h100-training.yaml
│   └── h100-inference.yaml
├── ncp-customer-b/
│   └── gb200-training.yaml
└── runai/
    └── h100-eks-training.yaml
```

## `registry.yaml` is required

Even if your directory only adds overlays (no new components), AICR requires a
`registry.yaml` at the root. The minimal stub is:

```yaml
apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components: []
```

The file holds one YAML document. AICR rejects a second one after a `---` line,
here and in every overlay and mixin. A final `---` line with nothing after it
also counts as a second document.

External components in this file are merged with the embedded registry; on
name collision, the external definition wins. An entry replaces its embedded
counterpart **wholesale** — to override just `helm.defaultVersion`, copy the
full embedded entry and change that one field, or the other coordinates
(repository, chart, scheduling paths) are silently dropped. If the entry sets
`helm.defaultDigest`, update or remove it with the version: the digest names
one chart archive, so a stale one fails every `--vendor-charts` bundle of
that component. Copy the entry's `inferenceGateway` block too, when it has one
(agentgateway's does). Through v1.x a copy that leaves it out keeps the embedded
declaration and warns, and in a standalone (`--external-only`) catalog, which
has no embedded entry to keep, agentgateway is still recognized by name when no
enabled component carries an `inferenceGateway` field. From v2.0.0 the component is no longer the
recipe's inference gateway
([deprecation entry](../user/deprecations.md#overridesinferencegateway-on-a-componentref)).
To keep `--vendor-charts` verifying a version you choose,
override the registry entry with its digest rather than pinning the version
in an overlay: an overlay or mixin that pins another chart source, name or
version leaves that component unchecked, and overlays cannot carry a digest
(`componentRefs[].archiveDigest` is rejected there).

If the component has a `components/<name>/images.yaml`, copy it into your
directory and add an entry for the new version. When the file
`aicr mirror list` reads has no entry for that version, it warns and omits the
images the component's operator launches. A file whose entries list no
`launched` images, only `rendered` images, omits no declared image, so it does
not warn. It cannot list an image the new chart version starts to launch, so
check the new chart for one and declare it in the entry you add.
With `--external-only`, a directory without the
file omits them with no warning. The copy replaces the embedded file, so keep
the entries your other recipes still use.
[Declared Images](../contributor/component.md#declared-images) describes how
entries are matched.

Overriding a component's `defaultVersion` this way takes effect for every
embedded overlay that references the component: embedded overlays do not pin
versions that equal the registry default, so resolution falls back to your
merged default. The exception is an overlay with an explicit, intentionally
divergent pin — an explicit pin always wins over the registry default at
resolution. (The `versionPinExemptions` list is CI policy for recipes
embedded in the AICR repo, not a runtime input: the guard test that
consumes it never walks `--data` trees, so your external overlays may pin
freely without declaring anything or rebuilding AICR.) See issue
[#1616](https://github.com/NVIDIA/aicr/issues/1616) and
[Chart Version Pinning](recipe-development.md#chart-version-pinning).

## Catalog and binary compatibility

AICR validates every catalog header before it is used, so a catalog authored
against a binary you are not running fails loudly instead of resolving something
plausible and wrong. The accepted values per kind, and the releases in which
they change, are defined by
[ADR-022](https://github.com/NVIDIA/aicr/blob/main/docs/design/022-artifact-maturity-and-deprecation.md).

Each catalog kind migrated from a retired value to a target value:

| Kind | Retired | Target |
|---|---|---|
| `ComponentRegistry` | `aicr.run/v1alpha2` | `aicr.run/v1beta1` |
| `RecipeMetadata`, `RecipeMixin` (ordinary) | `aicr.run/v1alpha2` | `aicr.run/v1beta1` |
| `RecipeMetadata` (profile-bearing) | `aicr.run/v1alpha3` | `aicr.run/v1beta2` |
| `AICRConfig` (not a catalog file; see [CLI config](../user/cli-config.md)) | `aicr.run/v1alpha2` | `aicr.run/v1beta1` |

The Retired column is history as of v1.0.0: those values are rejected, not
accepted-with-a-warning. A catalog still carrying one fails to load with an
error naming the value and the release that withdrew it.

Which binary accepts which catalog:

| AICR release | Accepts | Writes and documents |
|---|---|---|
| v0.20 and earlier | anything — catalog headers were ungated | retired |
| v0.21 | retired and target | retired |
| v0.22 | retired and target | target |
| v1.0.0 and later | target only | target |

**v0.20 and earlier cannot tell you whether your catalog is compatible.** Those
releases did not gate catalog headers at all: an external `registry.yaml` whose
`apiVersion` differed was merged anyway and restamped with the embedded value,
and `RecipeMetadata` and `RecipeMixin` headers were never checked. So a
target-stamped catalog does not fail on them — it loads silently and may resolve
something you did not intend. Closing that fail-open behavior is what ADR-022 §8
did in v0.21 (issue
[#1812](https://github.com/NVIDIA/aicr/issues/1812)). Treat v0.20 as unable to
validate your catalog rather than as a compatibility floor you can rely on.

v1.0.0 and later accept the **target** value only. Catalogs are authored inputs,
so moving one off a retired value is a manual edit in your tree. AICR does not
rewrite them, and there is no conversion layer.

Empty, unknown, or wrong-kind AICR catalog headers fail with `INVALID_REQUEST`
naming the value observed, the values expected for that kind, and the
remediation. AICR validates the raw external `registry.yaml` header **before**
merging it with the embedded registry, and checks metadata and mixin headers
before hydration, so an unaccepted external header is never replaced by an
embedded one and silently carried forward. Unrelated YAML in the tree keeps its
existing skip behavior, and `ValidatorCatalog` sits on a separate API domain
outside this contract.

This gate follows the document, not the entry point. Passing a single overlay
directly — `aicr bundle -r overlay.yaml`, `aicr validate -r overlay.yaml` —
applies the same check as a `--data` catalog scan, so a `RecipeMetadata`
with a missing or empty `apiVersion` is rejected on both paths. Through v0.20
the direct path accepted it and hydrated silently
([#2421](https://github.com/NVIDIA/aicr/issues/2421)); if you author overlays
outside a catalog tree, confirm each one carries a header. The empty-value
tolerance that remains is for hydrated `RecipeResult` inputs only, and it
retires in v1.0.0.

## Adding a criteria value

Criteria value validation (`service`, `accelerator`, `intent`, `os`,
`platform`) is data-driven: the static OSS list is the fast path, and the
runtime *criteria registry* picks up any value declared in a loaded overlay's
`spec.criteria`. So **adding a new value to an overlay automatically makes it
a valid CLI / API input.** No code change, no rebuild.

Example overlay for an internal NCP:

```yaml
apiVersion: aicr.run/v1beta1
kind: RecipeMetadata
metadata:
  name: ncp-internal-h100-training
spec:
  base: base
  criteria:
    service: ncp-internal       # NEW — registers as a valid --service value
    accelerator: h100
    intent: training
  componentRefs:
    - { name: gpu-operator }
    - { name: my-internal-operator }
```

Run it:

```shell
aicr recipe \
  --service ncp-internal \
  --accelerator h100 \
  --intent training \
  --data ./my-external-data \
  --output recipe.yaml
```

Without `--data`, `--service ncp-internal` is rejected (the value isn't in
the embedded catalog and the registry hasn't been seeded). With `--data`
pointing at the overlay above, the registry registers `ncp-internal` at
catalog-load time and the CLI admits it.

The same applies to `accelerator`, `intent`, `os`, and `platform` — any
field on a `RecipeMetadata`'s `spec.criteria`.

**Validating a recipe with a new criteria value.** Most validation checks
apply to an external recipe as-is: the deployment and conformance phases gate
on component presence and cluster state, not criteria. The NCCL performance
benchmarks additionally key their default applicability to embedded
`service` + `accelerator` pairs, so a recipe with a new **service or
accelerator** value would skip them (new `intent`, `os`, or `platform` values
alone do not affect NCCL applicability) — declare an `nccl-benchmark-profile`
performance constraint (e.g. `gb200/eks`) in the overlay's `validation` block
to opt into one of the embedded benchmarks. The profile selects the benchmark
template and fabric handling; node identification still follows the recipe's
own accelerator. See
[Opting external recipes into a benchmark profile](../user/validation.md#opting-external-recipes-into-a-benchmark-profile).
If the private service's fabric matches none of the embedded templates, ship the
benchmark itself: put a Kubeflow `TrainingRuntime` in your `--data` tree at
`validators/performance/testdata/{accelerator}/{service}/runtime.yaml` and point
the `nccl-benchmark-runtime-ref` constraint at it (`{accelerator}/{service}`).
Pass the same `--data <dir>` to `aicr validate` so it can resolve the referenced
file; validation then gates it keyed on the recipe's own criteria with no
compiled entry required, and the file is a drop-in should the runtime ever be
upstreamed.
See [Supplying a benchmark runtime for a private service](../user/validation.md#supplying-a-benchmark-runtime-for-a-private-service).

## Adding a component

`registry.yaml` declares the component's identity and source:

```yaml
apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: my-internal-operator
    displayName: My Internal Operator
    helm:
      defaultRepository: https://charts.example.com
      defaultChart: example/my-internal-operator
      defaultVersion: v1.2.3
```

…or, for a Kustomize-shipped component:

```yaml
  - name: my-kustomize-app
    displayName: My Kustomize App
    kustomize:
      defaultSource: https://github.com/example/my-app
      defaultPath: deploy/production
      defaultTag: v1.0.0
```

Component values are **not** auto-discovered by filename. For a Helm
component, a values file under `components/<name>/` is consumed only when
an overlay's `componentRef` names it via a
`valuesFile:` path relative to the data directory. A `componentRef`, and thus
`valuesFile`, lives on an overlay, not on the `registry.yaml` entry. Base values
are merged first, then `valuesFile`, then inline `overrides`. For a Kustomize
component, the deployable source is built from the registry entry's
`defaultSource` / `defaultPath` / `defaultTag` (overridable per
`componentRef`). There is no implicit `kustomization.yaml` pickup. The source or chart a component, Helm
or Kustomize, resolves to is rejected if it holds a `?` or an `@`, since either
can carry a credential. One `@` that ends a plain ssh login, such as
`git@host:org/repo`, is accepted.

`aicr bundle --data` copies every file of the catalog into the bundle's `data/`
folder. It first makes the same check on every registry entry and
`componentRefs` entry in the catalog, including those of components the recipe
does not use, and makes no bundle if one fails or if a file that it reads as an
[overlay or mixin does not decode](../user/deprecations.md#unreadable-overlays-and-mixins-in-a-catalog-copied-into-a-bundle).
A secret anywhere else in the catalog, such as in a values file, is not
detected and is copied. See
[Credentials in URLs of a catalog copied into a bundle](../user/deprecations.md#credentials-in-urls-of-a-catalog-copied-into-a-bundle).

Reference the component from an overlay's `componentRefs:` to include it in
recipes that match the overlay's criteria.

**Install behavior is data, too.** A component that cannot be installed the
way the deployers install every other component declares the difference in a
`deploy` block, and the deployers apply it with no Go change:

```yaml
  - name: my-internal-operator
    # ...
    deploy:
      wait: false        # its custom resources reconcile after the pods start
      timeout: 20m       # helm timeout, Go duration in whole seconds
      maxRetries: 1      # deploy.sh install attempts (helm deployer only)
      crdGroups:         # CRD groups the release installs, for the
        - example.com    # orphaned-CRD scan
      readinessReads:    # custom resources its readiness.yaml reads
        - group: example.com
          resources: [widgets]
```

`wait: false` suits an operator whose custom resources reconcile after its
pods start, so that Helm's `--wait` would time out although the install
worked. Ordering still holds, readiness does not, so pair it with a health
check. `crdGroups` lists exact API groups, not suffixes. `readinessReads` gives a
[readiness gate](recipe-development.md#adding-a-component-readiness-gate) read
access to the custom resources its Test asserts on. The full field list
is in the contributor [Schema Reference](../contributor/component.md#schema-reference).

**Helm components must resolve with an effective chart version.** Declare
`helm.defaultVersion` in the registry entry (preferred — it keeps the version
in one place, matching the embedded catalog's convention; see
[Chart Version Pinning](recipe-development.md#chart-version-pinning)), or pin
`version:` on every `componentRef` that references the component. A Helm `componentRef` that
resolves without one is rejected at recipe resolution (`INVALID_REQUEST`)
rather than passed through — several deployers would otherwise emit the empty
version verbatim and Helm would silently install "latest" at deploy time.
Whitespace-only versions and a bare `v` count as absent — Flux and Argo CD
strip a leading `v` for non-OCI outputs (Helm resolves the empty remainder as
"latest"), non-vendored Helm/Helmfile and OCI outputs preserve it, and
vendored wrappers substitute a fabricated default; a bare `v` is rejected
uniformly to avoid output-dependent chart identities. Also,
`chart`, `source`, and `version` values carrying surrounding whitespace are
rejected outright, since deployers consume those fields verbatim. Manifest-only Helm components are exempt: a ref
whose chart and source are both empty and that ships at least one primary
`manifestFiles` entry has no chart version to pin. `preManifestFiles` alone
do not qualify — pre-manifests are auxiliary to a primary release, so a ref
with only pre-manifests is rejected as having no deployable primary.

## Declaring the inference gateway

The `inference-gateway` conformance check and the performance validator's
`gateway-epp` routing mode validate whichever component the recipe declares
as its inference gateway. A Gateway API implementation declares itself in its
registry entry, beside `healthCheck`. The embedded registry declares
`agentgateway`:

```yaml
components:
  - name: my-gateway
    displayName: My Gateway
    class: ops
    helm:
      defaultRepository: oci://charts.example.com
      defaultChart: my-gateway
      defaultVersion: v1.0.0
    inferenceGateway:
      gatewayClass: my-gateway-class   # required: the GatewayClass that programs the Gateway
      gateway: inference-gateway       # optional: the Gateway object's name (default shown)
      dataPlane: service-endpoints     # optional: service-endpoints (default) | gateway-address
```

Recipe resolution copies the declaration onto the component's `componentRef`.
An overlay can set `inferenceGateway` on the ref, with the same fields, for
example to point agentgateway at another Gateway name or data plane; each field
the ref leaves out comes from the registry entry, so `gateway: edge-gateway`
alone keeps agentgateway's `gatewayClass`. That works only where the overlay
chain itself declares the component. Most inference recipes take agentgateway
from the `platform-inference` mixin, and once an overlay names the component,
resolution refuses the mixin's ref to it, as the `agentgateway-crds` paragraph
below also notes. For such a recipe, change the declaration in a `--data`
copy of the component's full registry entry instead (see
[`registry.yaml` is required](#registryyaml-is-required)). The declaration is not a chart value, so a
chart with a strict values schema can carry it. The Gateway's namespace is the
component's resolved namespace (its `componentRef.namespace`, else the registry
`defaultNamespace`; a Kustomize component has no registry default and must set
`namespace` on its ref).

A recipe file resolved before componentRefs carried this field has no
declaration on its refs. `aicr validate` completes the refs from the registry
it loads (the embedded one merged with any `--data` directory, or an
`--external-only` catalog alone), as resolution does: a declaration takes the
fields it leaves empty from the registry entry. When no enabled ref carries a
declaration, each enabled component takes its entry's whole declaration. The
namespace is not filled: resolution already wrote the registry default onto
a Helm ref.

Through v1.x the validators also read the earlier form, a reserved
`overrides.inferenceGateway` key with the same fields, whose fields apply over
the declaration. It warns, it is merged into the chart's values like any other
override, and it is removed in v2.0.0
([deprecation entry](../user/deprecations.md#overridesinferencegateway-on-a-componentref)).

`dataPlane` names how the validators confirm the data plane is serving.
`service-endpoints` is for a controller that provisions the proxy Service in
the Gateway's namespace under the Gateway's name (its exact name or that name
with a `-` suffix, never a suffix naming a `controller-manager`, `webhook` or
`metrics` component), which is agentgateway's convention: the check requires
ready EndpointSlices behind that Service and assesses exposure from its
`loadBalancerSourceRanges`. A controller that provisions the proxy elsewhere or
under a generated name (Envoy Gateway's `envoy-<namespace>-<gateway>-<hash>` in
`envoy-gateway-system`) does not match and should declare `gateway-address`.
`gateway-address` reads what every implementation publishes, the Gateway's own
status, and is also the probe for a data plane that is not a Kubernetes
workload (a hardware or DPU-hosted proxy): the check requires the Gateway to be
programmed with at least one `status.addresses` entry, assesses exposure from
the class of those addresses (RFC 1918, RFC 6598 shared space, ULA, loopback
and link-local are private; anything else is public; a `Hostname`-type address
or an unspecified address such as `0.0.0.0` is unclassifiable and counts as not
confirmed scoped under `AICR_REQUIRE_SCOPED_INFERENCE_GATEWAY=true`), and the
performance validator sends its load to the first address on the port of the
first `HTTP` listener that sets no `hostname` (the benchmark sends the address
as the `Host` header; a Gateway with no `HTTP` listener, or whose `HTTP`
listeners all bind a hostname, fails the performance run before anything is
provisioned; the address itself is read once the workload is ready, so a
Gateway that publishes it while the workload deploys is fine). The benchmark's HTTPRoute names that listener as its
`sectionName`, so the `Accepted` wait below covers the listener the load goes
to rather than any listener on the Gateway.
A recipe that enables two inference gateway components fails the check; exactly
one may be enabled. No shipped recipe uses `gateway-address`; it is covered by
unit tests and by no CI lane.

A gateway other than agentgateway gets the Gateway API and Inference Extension
CRDs from the `gateway-api-crds` component: add a ref that lists the two
manifests, and list it in the gateway's `dependencyRefs` so the CRDs are
installed before it. Use it for a fresh install. On an existing Helm-managed
install where `agentgateway-crds` installed these CRDs, they carry that Helm
release's ownership annotations, AICR does not hand ownership over, and under
the `helm` deployer the `gateway-api-crds` release fails Helm's ownership
check on each of them.

```yaml
componentRefs:
  - name: gateway-api-crds
    type: Helm
    manifestFiles:
      - components/agentgateway-crds/manifests/gateway-api-crds.yaml
      - components/agentgateway-crds/manifests/inference-extension-crds.yaml
```

The files are the ones `agentgateway-crds` installs, so a recipe enables one of
the two components, never both. Recipe resolution checks this: when two
enabled components list manifest files that carry the same
CustomResourceDefinition, it logs a warning that names the CRD and both
components. Through v1.x the recipe still resolves; from v2.0.0 resolution
fails with an `INVALID_REQUEST` error, reason `crd-duplicate-owner`
([deprecation entry](../user/deprecations.md#recipes-in-which-two-components-install-the-same-customresourcedefinition)).
The check runs wherever a recipe is resolved; `aicr bundle` does not repeat it
on a recipe file that is already resolved. It reads `manifestFiles` and `preManifestFiles`
only, without rendering them, so it does not see CRDs an upstream chart
installs from its own `crds/` directory, CRDs inside a template block, or, in
a document that uses template actions, CRDs whose name is not a plain `name:`
line or follows a line with a quote or a flow collection that is not closed on
that line, or with a flow collection that nests or holds a quote.

To keep both components in a recipe, disable one of them in the overlay with
`overrides.enabled: false`. While `agentgateway` stays enabled, disable
`gateway-api-crds`: the `agentgateway-crds` chart also installs agentgateway's
own CRDs. Disabling `agentgateway-crds` works only where the overlay chain
itself declares that component. A recipe that takes it from the
`platform-inference` mixin instead, such as `eks-inference`, can only disable
`gateway-api-crds`: once an overlay names the component, resolution refuses
the mixin's ref to it.

For a fresh install of such a recipe with a gateway other than agentgateway,
replace the mixin instead. A file at `mixins/platform-inference.yaml` in the
`--data` directory replaces the embedded one (see
[Precedence rules](#precedence-rules)), so the replacement declares
`gateway-api-crds` and the other gateway, and no overlay has to name a
component the mixin carries. The gateway also needs its own entry in the
directory's `registry.yaml`, carrying the `inferenceGateway` declaration
described above:

```yaml
kind: RecipeMixin
apiVersion: aicr.run/v1beta1
metadata:
  name: platform-inference
spec:
  componentRefs:
    - name: gateway-api-crds
      type: Helm
      manifestFiles:
        - components/agentgateway-crds/manifests/gateway-api-crds.yaml
        - components/agentgateway-crds/manifests/inference-extension-crds.yaml

    - name: example-gateway
      type: Helm
      dependencyRefs:
        - gateway-api-crds
        - cert-manager
```

The replacement applies to every recipe that uses the mixin.

The bundler drops a dependency edge that points at a disabled
component, so in a recipe that declares both CRD components, a gateway that
needs these CRDs should list both in its `dependencyRefs`; the enabled one
keeps the ordering. A bundle-time
`--set <component>:enabled=false` does not clear the warning, because bundling
starts from a recipe that resolution already produced.

The performance validator's `gateway-epp` routing mode attaches its HTTPRoute
from a per-run namespace named `aicr-inference-perf-<run>`, so the Gateway's
`HTTP` listener must allow routes from that namespace
(`allowedRoutes.namespaces.from: All`, or a `Selector` on the label every
per-run namespace carries, `app.kubernetes.io/component=inference-perf`); the
shipped agentgateway Gateway does. A listener that keeps the Gateway API
default (`Same`) rejects the route, and the run fails at once with the
listener's `Accepted` reason rather than as a readiness timeout. The
`inference-gateway` conformance check's traffic phase attaches its HTTPRoute
from a per-run namespace `gateway-traffic-<run>` that carries the same label,
so a listener admitting either form admits both; a listener that rejects it
fails that check after the route-accept wait (`GatewayTrafficRouteAcceptTimeout`,
2 minutes) with a timeout error that carries the `Accepted` reason the
listener reported, such as `NotAllowedByListeners`.

`aicr validate --cncf-submission` runs the same `inference-gateway`
conformance check and renders its result as the `ai_inference` evidence page,
so a recipe that declares no inference gateway leaves that requirement not
tested rather than certifying a Gateway the recipe does not ship. `PASS`
requires, for the declared Gateway, the GatewayClass `Accepted`, the Gateway
`Programmed`, the InferencePool CRD `Established`, the gateway's network
exposure and data-plane readiness checks, and the traffic phase: the test HTTPRoute
`Accepted` with `ResolvedRefs` on the listener the probe targets, every
header-matched request reaching the canary backend, and one weighted round
splitting the rest within tolerance of the declared weights.

## Precedence rules

| Resource | Behavior |
|---|---|
| `registry.yaml` | **Merged**: embedded + external component lists. On name collision, external wins. |
| `validators/catalog.yaml` | **Merged**. The embedded and external validator lists are combined by validator name. A same-named external validator replaces the embedded one. New validators are appended. Only the [first YAML document](../user/deprecations.md#validator-catalogs-with-more-than-one-yaml-document) of the file is read. |
| Files in `components/`, `mixins/`, `overlays/` | **Replaced**: any external file at the same relative path completely replaces the embedded equivalent. No partial-content merge. |
| Profile-only file in `overlays/` | **Extended**. An external overlay that carries only a `spec.profile` adds its values to the embedded overlay at the same path and replaces nothing else (see below). |

When in doubt, `aicr --debug recipe ... --data <dir>` logs the resolved source
(`embedded` / `external` / `merged`) for every loaded file.

## Converting a family to a configuration profile

`recipes/overlays/aks.yaml` declares the `gpuStack` configuration profile
(`azure-managed` default, `operator-managed` alternative) over the GPU driver/toolkit
ownership paths, and `recipes/overlays/gke-cos.yaml` declares its own `gpuStack`
(`gke-default` default, `bundle-installer` and `dra` alternatives) over whole-GPU
advertiser ownership —
the GKE default value (`gke-default`) additionally declares
`advertiser: external`, and every GKE value triggers the #1327
allocation-policy closure, so their effective lock set is larger than the
declared paths (see
[Configuration Profiles](recipe-development.md#configuration-profiles)).
When an external data directory replaces a declaring overlay, or converts a
family to a profile, the replacement rules above interact with the profile
mechanics:

- **A profile-only file extends the declaration.** An external overlay at
  the path of an embedded one that carries only `apiVersion`, `kind`,
  `metadata.name` and `spec.profile` adds its values to the embedded
  overlay's profile. Nothing else in the embedded overlay is replaced, so the
  catalog does not fork the overlay or re-sync it on upgrade. This
  `overlays/gke-cos.yaml` adds a `custom` value to `gpuStack`:

  ```yaml
  apiVersion: aicr.run/v1beta2
  kind: RecipeMetadata
  metadata:
    name: gke-cos
  spec:
    profile:
      name: gpuStack
      values:
        custom:
          advertiser: external
          componentRefs:
            - name: gcp-driver-installer
              overrides: {installer: {enabled: false}}
            - name: gpu-operator
              overrides: {devicePlugin: {enabled: false}}
            - name: nvsentinel
              optional: true
              overrides: {labeler: {assumeDriverInstalled: true}}
  ```

  A patch can only add values. Catalog load fails when it redeclares an
  embedded value, sets `default` or `description`, names a different profile,
  or adds no values. Union totality is checked over the merged values, so
  each added value must assign exactly the path set the embedded values
  assign. A value that assigns other paths or leaves some out fails closed.
  An added value must also mark each component `optional` exactly where the
  embedded values do; the GKE-COS, OKE and Mistral `gpuStack` values
  reference `nvsentinel` with `optional: true`.
  An overlay that also carries `spec.criteria`, `componentRefs` or any other
  field is not a patch and follows the replacement rule below.
- **A same-path replacement replaces the declaration too.** An external
  `overlays/aks.yaml` that carries more than a profile block completely
  replaces the embedded file, including its `spec.profile` block. Keep the
  declaration in the replacement. Dropping it while keeping profile apiVersion `aicr.run/v1beta2` fails catalog validation
  (the version⟺declaration cross-check). That guardrail protects an
  integrator *editing* a profile-track file: de-profiling one requires BOTH
  removing the declaration AND downgrading the overlay to the legacy
  apiVersion. It does NOT protect the upgrade path — a pre-existing
  `aicr.run/v1beta1` external `overlays/aks.yaml`, authored before the
  family's conversion, already satisfies both conditions. Upgrading AICR
  with such a catalog in `--data` silently preserves the unprofiled family:
  resolution succeeds with no error, no `selectedProfile` on the recipe, and
  no `K8s.aks-gpu-pools.gpu-driver` constraint. **On upgrade, diff each
  external overlay against its embedded counterpart** and port the
  `spec.profile` declaration plus the `apiVersion` bump (or consciously keep
  the fork unprofiled). A load-time detection of an external overlay
  shadowing an embedded profile declaration (with an explicit opt-out) is a
  candidate follow-up; it is not shipped.
- **Static assignments to now-owned paths are superseded.** Descendant or
  external overlays that statically assign profile-owned paths (for the AKS
  declaration: `gpu-operator` `devicePlugin.version`, `driver.enabled`,
  `operator.runtimeClass`, `toolkit.enabled`; `nvidia-dra-driver-gpu`
  `nvidiaDriverRoot`) are
  overwritten by the selected value's fragment at resolution. The `enabled`
  entries in `ownedPaths` are different: they are the SYNTHETIC
  component-presence locks — fragments are forbidden from assigning
  `enabled`, and the lock instead rejects removing (or bundle-subsetting
  away) an owned component. A component every value references with
  `optional: true` carries no `enabled` entry and may be left out of a
  bundle. Review those overlays when converting a family — a
  static assignment that used to take effect no longer does.
- **Owned paths lock per surface.** The enforcement matrix:
  1. *`aicr bundle` static overrides* (ANY static source — `--set`,
     `--set-json`, `--set-file`, or a config-file override) on an
     ordinary owned value path (e.g. `driver.enabled`,
     `operator.runtimeClass`): a divergent value fails closed; an
     identical value is accepted. For the synthetic `enabled` presence
     key, typed sources (`--set-json`, `--set-file`) are ALWAYS rejected
     — even when the value is identical to the selected one — because
     routing the toggle through a typed flag would write a stray literal
     `enabled:` chart value instead of toggling the component
     (`pkg/cli/bundle_config.go`). `aicr mirror list` takes
     `--set`, `--set-json` and `--set-file` under the same rules. It
     does not apply a config file's `spec.bundle.deployment.set` overrides
     (`pkg/cli/mirror.go`).
  2. *`--dynamic` exports*: rejected on mere INTERSECTION with an owned
     path, regardless of value — install-time mutability of a locked path
     is itself the violation.
  3. *argocd-helm install-time values*: ANY install-time key whose path
     equals, contains, or is contained by an owned path fails closed at
     Helm render time, even when the value is identical — key presence
     alone trips the guard
     (`pkg/bundler/deployer/argocdhelm/argocdhelm.go`).
  4. *Component presence (the synthetic `enabled` owned path)*: not
     changeable by profile reselection — fragments cannot assign
     `enabled`, so no `--profile` choice adds a component or drops one
     from the recipe; the lock rejects removing (or bundle-subsetting
     away) an owned component, except one referenced with
     `optional: true`. Presence changes are catalog/composition changes.
     Reselecting a profile changes owned VALUE paths only. The root
     `install` gate is one such path: a value that sets it to `false`
     keeps the component in the recipe but out of every deployment, as
     Mistral's `mistral-managed` does for `gpu-operator` and
     `prometheus-adapter`, and a bundle-time `install` that diverges
     from the selected value is rejected.
- **Selection is explicit.** Pick a value with `aicr recipe --profile
  name=value` (or `spec.recipe.profile` in `--config`); omission applies the
  declared default.
- **Evidence identity gains a profile path segment.** A profiled recipe's
  evidence identity appends a lowercase `-<name>-<value>` segment, so
  per-value evidence lands in distinct directories rather than colliding on
  the criteria-only path.

## Strict mode — gating the OSS catalog

`--criteria-strict` (or `AICR_CRITERIA_STRICT=1`, or
`spec.recipe.criteriaStrict: true` in `--config`) rejects any criteria value
not in the embedded OSS catalog, ignoring `--data` contributions entirely.

This is intended for **CI gates** in the OSS repo so the upstream catalog
cannot accidentally start depending on internal-only values during
development. Integrator workflows that legitimately need `--data`-supplied
values should leave it off.

```shell
# Internal: accepts ncp-internal because --data registered it.
aicr recipe --service ncp-internal --data ./internal -o /dev/null

# OSS CI: rejects ncp-internal even though --data registered it,
# because strict mode hides external contributions.
AICR_CRITERIA_STRICT=1 \
  aicr recipe --service ncp-internal --data ./internal -o /dev/null
# → error: invalid service type: ncp-internal
```

`make qualify` in the OSS repo runs unit tests with `AICR_CRITERIA_STRICT=1`
exported automatically.

## Verifying what loaded

Use `aicr --debug` to inspect external-data discovery and per-file source
resolution:

```shell
aicr --debug recipe --service eks --accelerator h100 --data ./my-external-data
```

Sample output (truncated):

```text
[cli] initializing external data provider: directory=./my-external-data
[cli] layered data provider initialized: external_dir=./my-external-data external_files=12
[cli] building recipe from criteria: criteria=criteria(service=eks, accelerator=h100, intent=any, os=any)
[cli] recipe generation completed: output=stdout components=8 overlays=2
```

Tab-completion for `--service` / `--accelerator` / `--os` / `--intent` /
`--platform` reflects values from the registry at the moment the help text is
rendered. Run with `--data` early in the command line to populate it before
shell completion kicks in.

## Reading from a stalled mount

A `--data` directory on NFS, SMB or FUSE can stall. When opening a catalog,
reading external files or enumerating directory entries, AICR stops waiting
if the caller's deadline expires or the caller cancels the operation.
External reads include the file passed to `aicr recipe validate` and an
artifact inventory override.
When opening a directory, AICR checks overlay pairs named for both spellings
of a renamed accelerator. The caller's deadline and the 30-second limit on
that check both apply, whichever comes first.

Go cannot interrupt a blocked filesystem call. The caller can return, but
a goroutine remains until the mount responds or the process exits. Each
retry in a long-lived Go SDK process can leave another goroutine waiting.
Fix the mount before retrying. A validation input read from a pipe such as
`/dev/stdin` keeps reading after a timeout, so do not retry on the same stream.

The Go SDK runs directory walk callbacks synchronously. A callback already
in progress must finish before `WalkDir` returns.

## Catalog identity in recipes

A recipe records which catalog it was resolved from, in `metadata.catalog`.
Recipes resolved from an OCI catalog source or from a composition of catalogs
(`--with`) carry no `metadata.catalog` yet, so do not rely on the field being
present.

```yaml
metadata:
  catalog:
    mode: layered
    digest: sha256:4f0c...
```

- **`mode`** is `embedded` without `--data`, `layered` with `--data`, and
  `standalone` with `--data --external-only`.
- **`digest`** covers every regular file in the catalog, including files no
  recipe references. It is computed like the artifact inventory's
  `baseCatalogDigest`, so the two match when an inventory is active.
- **Inventory and bindings documents are left out.** Without an active
  artifact inventory, `artifacts/inventory.yaml` and
  `artifacts/bindings.yaml` count only when another catalog file uses them
  as data. With an active inventory, the digest is `baseCatalogDigest`, and
  two more rules apply:
  - An inventory file selected from elsewhere under the `--data` directory,
    and its `artifacts/selected-inventory-<sha256>.yaml` capture, are left
    out too, again unless another catalog file uses them as data.
  - A values file that a binding targets always counts, whatever its path.

  The inventory and bindings have their own digests, which the recipe
  records in `metadata.artifacts` and validation reports record in
  `results.environment.extra.artifacts`. See
  [ADR-031](https://github.com/NVIDIA/aicr/blob/main/docs/design/031-artifact-inventory-and-bindings.md).
- **Only regular files' paths, sizes and contents count.** The same files in
  another directory produce the same digest. Adding, removing or editing a
  file changes it. An empty directory or a changed execute bit does not, even
  though the bundle's `data/` copy keeps execute bits.
- **Every file under `--data` counts, including VCS metadata.** In a git
  clone, files under `.git/` enter the digest and the limits below, so two
  clones of the same commit record different digests and a `git fetch`
  changes it. Point `--data` at a directory without VCS metadata, such as a
  `git archive` export or a subdirectory of the clone.
- **It identifies the catalog, not a bundle.** A bundle's `data/` copy can
  include files the digest skips, such as an unused `artifacts/bindings.yaml`,
  and keeps execute bits the digest ignores.
- **Evidence digests ignore it.** New recipe evidence uses predicateType v4,
  whose recipe digest strips `metadata.catalog` as well as
  `metadata.version`, so for a recipe resolved without an artifact inventory
  a catalog edit elsewhere does not make its evidence stale. A recipe
  resolved with an inventory also records
  `metadata.artifacts.baseCatalogDigest`, which stays in the digest, so any
  catalog edit makes its evidence stale. `aicr evidence digest` computes the same digest. For a
  recipe without `metadata.catalog` it equals the v3 digest.
- **A saved recipe's value is checked for form.** `aicr` rejects, as
  `INVALID_REQUEST`, a saved recipe whose `metadata.catalog` has an unknown
  mode, a digest that is not `sha256:` followed by 64 lowercase hex digits,
  or a digest that differs from `metadata.artifacts.baseCatalogDigest`.
- **A saved recipe's value is compared with the catalog in use.** A recipe
  resolved from the embedded catalog of another `aicr` release loads against
  the embedded catalog. Any other difference loads with a warning until
  v2.0.0 and fails after that, except for one case that entry lists as still
  loading and two it lists as not settled. See
  [Recipes loaded against a different catalog](../user/deprecations.md#recipes-loaded-against-a-different-catalog).
- **Validation reports carry it.** The CTRF report of each phase that
  `aicr validate` runs records the catalog selected for the run, in
  `results.environment.extra.catalog`, with the same `mode` and `digest`. It
  can differ from the catalog the recipe records. A `--no-cluster` run, or a
  catalog that records no identity, records none. With an artifact
  inventory it is the catalog before bindings are applied, so it does not
  identify the inventory or the bindings. The report records those beside
  it, in `results.environment.extra.artifacts`, with the same
  `inventoryDigest` and `bindingsDigest` as the recipe's
  `metadata.artifacts` when the recipe was resolved under the same inventory
  and bindings. Without an inventory, `artifacts` is absent.
- **Older aicr releases.** A release that predates this field rejects v4
  evidence as an unknown predicateType. It also decodes saved
  `aicr.run/v1beta2` recipes strictly, so it rejects any such recipe carrying
  `metadata.catalog` as an unknown field wherever it reads a saved recipe.
  Profile, configured and inventory-composed recipes all use
  `aicr.run/v1beta2`.
  It still loads an `aicr.run/v1` recipe carrying the field.

`aicr recipe`, `recipe list`, `query`, `bundle`, `validate` and `mirror list`
read the `--data` directory once, when they start, and use those bytes
throughout. So does an SDK `Client` built with `FilesystemSource` or
`ExternalFilesystemSource`:

- **Edits after startup do not reach the command.**
- **Edits during startup can.** Files are read one at a time, so an edit made
  while the directory is being read can leave some files old and others new.
  Do not change the directory while a command starts.
- **Two changes are detected.** When no artifact inventory was active at
  startup, the capture fails if it is missing `registry.yaml` or includes
  `artifacts/inventory.yaml`.
- **Limits.** The capture takes at most 20,000 files and 128 MiB from the
  `--data` directory, and only regular files it is permitted to read. The embedded
  catalog is counted separately.
- **A directory the capture refuses still loads, for now.** Without an
  artifact inventory, a directory over a limit, holding a file that is not a
  regular file or is not permitted to be read, or too large to read within
  30 seconds, loads as before this change: files are read as they are
  needed, recipes carry no `metadata.catalog`, and the command warns. Any
  other read error fails the command. This is deprecated, and v2.0.0 fails
  such a directory instead; see
  [Deprecations](../user/deprecations.md#--data-directories-the-startup-capture-refuses).
  An unreadable base values file under an overlay values file is the
  exception and fails from v1.6.0. See
  [A base values file that cannot be read under an overlay values file](../user/deprecations.md#a-base-values-file-that-cannot-be-read-under-an-overlay-values-file).
  With an inventory, the directory was already captured under these limits,
  and exceeding them fails the command. Its time limit is two minutes rather
  than 30 seconds, because the read shares the deadline for composing the
  catalog with the inventory.
- **Write outputs outside the directory.** The identity covers every file
  under `--data`, so a recipe, bundle or other output written there changes
  the identity of the next read. A command that writes one there still does
  so, and warns. This is deprecated, and v2.0.0 fails the command instead; see
  [Deprecations](../user/deprecations.md#outputs-written-inside-the---data-directory).
- **Some catalogs on a case-insensitive filesystem are not captured.** On
  macOS and other case-insensitive filesystems, without an active artifact
  inventory, a `--data --external-only` catalog resolves a file under any
  spelling the filesystem treats as the same name, which a snapshot cannot
  reproduce. A layered catalog that gains a differently cased
  `artifacts/inventory.yaml`, such as `artifacts/Inventory.yaml`, between the
  inventory check and the capture is not captured either. Such a catalog is read as files are needed, as before this
  change, and its recipes carry no `metadata.catalog`; the command logs a
  warning. This is not deprecated. Other layered catalogs, and any catalog
  with an active artifact inventory, are captured on every filesystem.
- **`aicr recipe validate` is different.** Without an artifact inventory, it
  reads files as it needs them, records no catalog identity and applies none
  of the limits. With an inventory, it captures the directory and applies
  them, as the commands above do.

## Requiring evidence for an external catalog

`--data` loads a directory without checking who published it or whether its
recipes were validated. To return a recipe from an external catalog only when
signed validation evidence exists for that exact recipe, add
`--require-catalog-evidence` to `aicr recipe`, with an evidence index and a
trust policy whose `dir` rule pins the directory. See
[Evidence for a third-party catalog](../user/artifact-verification.md#evidence-for-a-third-party-catalog).
The gate takes one catalog, so it refuses a `--with` composition.

## Pinning your extension catalog

Treat your `--data` directory like any other artifact: tag it (git tag, OCI
tag, semver) and pin which AICR binary version it was tested against. The
overlay schema is the AICR YAML schema; bumping AICR may add new optional
fields but rarely changes existing ones, so backward compatibility is the
default — but check the AICR release notes when you upgrade the binary.

Typical organization patterns:

- **One repo per team / customer.** Each team owns its overlay catalog and
  releases it independently of AICR.
- **One central internal repo.** A single org-wide `--data` catalog with
  per-team subdirectories (`overlays/team-a/`, `overlays/team-b/`).
- **OCI distribution.** Package the directory into an OCI artifact and pull
  on demand; `aicr` itself doesn't care about source, only that the path
  contains a `registry.yaml` and the expected sub-tree.

External catalogs that fill chart slots through an artifact inventory may use
[`crdOwnership: retain`](../user/artifact-inventory.md#crd-ownership-under-bindings)
in external bindings for entries defined in their own `registry.yaml`. Every
changed binding must opt in to keep ownership across the catalog. Helm and
Flux check retained ownership against CRDs in vendored archives; vendoring is
optional, and the catalog author remains responsible for CRDs in templates.

## Related

- [Recipe Development](recipe-development.md) — overlay schema, criteria fields, mixins, base recipe
- [Data Architecture](../contributor/recipe.md) — internals of the layered data provider and criteria registry
- [CLI Reference](../user/cli-reference.md) — `--data`, `--criteria-strict`, `--debug` flag definitions
- [Component Catalog](../user/component-catalog.md) — embedded component list (the baseline you're extending)
- [Validator Extension](validator-extension.md) — adding custom validators (also via `--data`)
