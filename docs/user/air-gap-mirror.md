# Air-Gapped Image Mirroring

Discover every container image and Helm chart a recipe needs, then mirror them
into a private registry for air-gapped deployment. For the per-flag reference,
see [CLI reference: aicr mirror list](cli-reference.md#aicr-mirror-list). For
the static image inventory across all registered components, see
[Container Image Inventory](https://github.com/NVIDIA/aicr/blob/main/docs/user/container-images.md).

## Overview

`aicr mirror list` renders each component's Helm chart with recipe-resolved
values, scans referenced manifests as those values render them, adds the images
each component declares in its `images.yaml`, and produces a deduplicated list of
container images and chart references. Manifest reads honor the data source
resolved for the `mirror list` invocation itself: pass `--data <dir>` to
`aicr mirror list` and an overlay manifest shadowing an embedded path is used
in place of the embedded copy. The data directory is **not** remembered from
when the recipe was generated — a saved recipe carries no `--data` path, so
you must supply `--data` again on each `mirror list` run that needs the
overlay. The output is available in four formats — two general-purpose
(YAML, JSON) and two tool-specific (Hauler, Zarf).

An image is found in a container's `image:` field, and in its
`args`, `command` and `env` values. Such a value is listed when it is a whole
image reference. In `args` and `command`, the part after the first `=` in an
element that starts with `-` is also checked, such as kube-prometheus-stack's
`--prometheus-config-reloader=<image>`. An `env` value is checked only as a
whole, and one that a later entry of the same name always replaces is
skipped. In these three fields the reference must carry a tag or digest, and its
registry host must contain a `.` or be `localhost`, optionally with a port. A
container's `image` needs none of these. A chart passes an operator an image it
launches at run time as such an argument or environment value.

By default, the `aws-ebs-csi-driver` chart deploys its snapshotter sidecar only
on a cluster that serves a `snapshot.storage.k8s.io` API. The list names the
sidecar's image either way.

An image in a manifest is listed as the recipe's values and any value override
render it. An image written in a manifest that those values replace is not
listed, and its replacement is. One that they leave out stays listed. So the
list names what the recipe's manifests can deploy and what the render adds, and
it can name an image a given bundle does not deploy. A replaced image also stays
listed when AICR cannot match it to its replacement, as when the object's name
or namespace comes from a template, or when it is an argument, an environment
value or an operator's driver. The exception is a manifest file, or YAML
embedded in a string value of one, that AICR cannot parse before the render. AICR
then lists only the images in its render, and gives no warning about one the
values leave out. A template action or comment that spans lines is the usual
cause, so keep each on one line. A manifest that does not render fails the
command. So does a manifest file that itself holds an invalid mapping-valued
`image` or `scalingPodImage` descriptor. When only a value makes such a
descriptor invalid, the component gets a warning, and the list holds the images
that file holds as written, without the ones its values supply. An image that is
not a valid reference is left out with a warning, except one that starts with
`/`. From v2.0.0 both fail the command (see
[Deprecations](deprecations.md#invalid-images-in-a-manifest-aicr-mirror-list-reads)).

An `image` that lost a part to an unset value can be missing or wrong in the
list with no warning, so check that every value a manifest's images use is set:

- One that starts with `/`, such as `/app:v1` with its registry unset, is not
  listed.
- One with no tag, digest or registry host, such as `nvidia/app`, is listed as
  written when it is the `image` of a container or init container. A mirror tool
  resolves such a name as containerd does, to `docker.io/nvidia/app:latest`.
  CRI-O can resolve it to another registry or refuse it, so write the image in
  full for a cluster that runs CRI-O. In any other `image` field, such as one in
  a `ClusterPolicy`, a name like this is not listed.
- One that lost its tag but has a registry host, such as
  `nvcr.io/nvidia/cloud-native/dcgm`, is listed with no tag, which means
  `latest`. This happens when the tag is a field of its own, such as `version`
  or `tag`. An `image` that holds its tag in the same string is left out with a
  warning when the tag's value is unset, and so is an operator's driver with no
  version.
- When `repository` is a field beside `image`, as in a `ClusterPolicy`, and is
  unset, `image` is listed alone. `dcgm` with a `version` of `v1` is listed as
  `dcgm:v1`, which is an image on Docker Hub.

A template directive that the render leaves in place, for Helm to resolve at
install, hides the image it names from the list, or fails the command for a
component whose `images.yaml` has `manifests` entries. No manifest AICR ships
has one.

Manifests are rendered with AICR's own renderer, as every deployer but `flux`
renders them, also for a recipe you bundle for `flux`. Besides the functions
built into Go templates, it has `default`, `fail`, `nindent`, `quote`, `replace`,
`toString`, `toYaml`, `trimSuffix` and `trunc`. It provides `.Values`,
`.Chart.Name`, `.Chart.Version`, `.Release.Namespace` and `.Release.Service`. A
template that uses anything else, such as `include` or `.Release.Name`, does not
render.

An `args`, `command` or `env` value with neither a tag nor a digest is not
listed, nor is one such as `registry:5000/team/app:v1` or
`nvidia/cuda:12.8.0`, or a reference inside a shell command. A value tagged
`NoSchedule`, `PreferNoSchedule` or `NoExecute`, with or without the trailing
`-` kubectl uses to remove a taint, is not listed either, because a
Kubernetes taint such as `nvidia.com/gpu:NoSchedule` has the same shape as an
image reference. Mirror any real image these rules miss yourself, along with
any image an operator builds from parts or has compiled in, unless its
component declares it in `images.yaml` (see below). A value shaped like an
image that is not one, such as the extended resource and quantity
`example.com/foo:1`, cannot be told apart and is listed. Pulling it fails, so
remove such an entry from the list before mirroring.

> **Trust boundary:** Discovery shells out to `helm template`, which executes
> the full Go template engine (`tpl`, `include`, `lookup`). AICR recipes
> reference trusted, pinned charts from known repositories. Do not run
> `mirror list` against untrusted or unvetted recipe files — doing so executes
> arbitrary template code from those charts.

```text
                      ┌───────────────────────┐
  aicr recipe ───────▶│  aicr mirror list     │
  (or query params)   │  --format hauler|zarf │
                      └──────────┬────────────┘
                                 │
              ┌──────────────────┼──────────────────┐
              ▼                                     ▼
     ┌────────────────┐                   ┌───────────────────┐
     │  hauler store  │                   │  zarf package     │
     │  sync → copy   │                   │  create → mirror  │
     └───────┬────────┘                   └────────┬──────────┘
             │                                     │
             ▼                                     ▼
     ┌────────────────────────────────────────────────────┐
     │              Private Registry                      │
     └────────────────────────────────────────────────────┘
```

**How this relates to chart vendoring:** `aicr bundle --vendor-charts` embeds
Helm chart tarballs into a bundle so installing it needs no chart registry
egress.
`aicr mirror list` discovers the *container images* those charts reference plus
the chart coordinates themselves. For a fully air-gapped deployment, use both:
mirror images and charts into your private registry, then deploy the vendored
bundle.

**Images an operator launches at run time:** some operators start images that
no rendered chart or manifest names, such as the operands of the Run:ai
operator. A component lists those in `recipes/components/<name>/images.yaml`,
one entry per chart version, and `mirror list` adds the entry for the chart
version the recipe deploys. With `--data`, `components/<name>/images.yaml` in
the data directory replaces the embedded one. A declared image is listed at the
reference the file names, whatever the override, unless it has a `template` or
an `enabledBy`. Whether an image has one is in its entry in the component's
`images.yaml`. An image with an `enabledBy` is left out when the chart value it
names is `false` (see
[Overriding Component Values](#overriding-component-values)). An image with a
template is listed at the reference the template resolves to in the chart
render, so it follows a `--set` override of the registry or tag the operator
reads. A template that does not resolve, including when the chart does not
render, lists its image at the reference the file names with a warning. When
the deployed chart version has no entry, the component's
declared images are omitted with a warning, unless no entry in the file lists
`launched` images, since then no declared image is omitted. A component with
no chart or Kustomize source keys its `manifests` entries on its operator image
instead. `mirror list` renders its manifests with the recipe's values and any
`--set` override, lists the container images they run, and adds the
`launched` images of each entry whose operator image is one of them. Manifests
that run no container add no `launched` image, with no warning.

You can replace a declared operator image, through `--set`, your `--data`
directory or an edited recipe, with another version, a copy in a private
registry or another operator. `mirror list` then lists your operator image. It
leaves out the `launched` images of the entry for the image you replaced,
because they were recorded for that image and not for yours. It does not know
which images your operator launches, so it puts a warning on the component.
[`aicr assess`](cli-reference.md#aicr-assess) counts the component as
incomplete for the same reason. Check which images your operator launches at run
time. A copy of the same operator in another registry usually launches the same
images. Add them to the list yourself, or declare them in a `manifests` entry
for your operator image, in an `images.yaml` of your own under
`components/<name>/` in the `--data` directory. Only declaring them clears the
warning. If your operator launches no other image, list its own image under
`launched`.

An entry applies only when its `operatorImage` is written exactly as the
container's image in the rendered manifest, tag and digest included. The same
image with a digest added, or spelled another way, counts as replaced.

Manifests that cannot be read or run a container image that is
not a valid reference fail the command when the component's `images.yaml` has
`manifests` entries. So do `manifests` entries on a component that deploys a
chart or Kustomize source, a `template` on an image of a `manifests` entry, and
a malformed `images.yaml`. See
[Declared Images](../contributor/component.md#declared-images).

**Enforcing signatures on the mirror:** to admit only images you have signed,
sign the mirrored digests with your own key and enforce the signature at
admission; see
[Enforcing Your Signatures on Mirrored Images](../integrator/supply-chain-verification.md#enforcing-your-signatures-on-mirrored-images).
With the Sigstore-bundle signatures cosign v3 writes by default, those policies
need the registry to serve TLS, so the plain-HTTP examples below suit only a
test registry. Those policies were measured on a cluster with outbound network
access, not an air-gapped one.

## Prerequisites

- `aicr` CLI installed (see [Installation](installation.md))
- A recipe file (`aicr recipe --output recipe.yaml`) or query parameters
- `helm` v3+ on `$PATH` (required for chart rendering during discovery)
- For the Hauler workflow: `hauler` CLI
- For the Zarf workflow: `zarf` CLI
- YAML/JSON output works without any additional tools

## Output Formats

| Format | Description | Consumable By |
|--------|-------------|---------------|
| `yaml` | Full mirror list with per-component breakdown, global image list, chart refs, and metadata (default) | Any YAML parser, CI/CD pipelines, custom scripts |
| `json` | Same structure as YAML in JSON encoding | `jq`, programmatic tooling |
| `hauler` | Hauler content manifest (`content.hauler.cattle.io/v1`) with `Images` and `Charts` documents | `hauler store sync` |
| `zarf` | Zarf package config (`ZarfPackageConfig`) with images and charts in a single component | `zarf package create` |

## Quick Start

### Discover Images

From an existing recipe file:

```shell
aicr mirror list --recipe recipe.yaml
```

Or resolve a recipe from query parameters:

```shell
aicr mirror list --service eks --accelerator h100 --intent training --os ubuntu
```

### Save to File

```shell
aicr mirror list --recipe recipe.yaml --format hauler --output hauler-manifest.yaml
```

## Hauler Workflow

[Hauler](https://docs.hauler.dev/) syncs container images and Helm charts into
a local store, then copies them to a target registry.

### 1. Generate the Hauler manifest

```shell
aicr mirror list --recipe recipe.yaml --format hauler --output manifest.yaml
```

The output is a multi-document YAML with an `Images` document (and optionally a
`Charts` document):

```yaml
apiVersion: content.hauler.cattle.io/v1
kind: Images
metadata:
  name: aicr-images
spec:
  images:
    - name: nvcr.io/nvidia/gpu-operator:v26.7.3
    - name: registry.k8s.io/nfd/node-feature-discovery:v0.20.1
    # ...
---
apiVersion: content.hauler.cattle.io/v1
kind: Charts
metadata:
  name: aicr-charts
spec:
  charts:
    - name: gpu-operator
      repoURL: https://helm.ngc.nvidia.com/nvidia
      version: v26.7.3
    # ...
```

### 2. Sync into the Hauler store

```shell
hauler store sync \
  --store ./hauler-store \
  --filename manifest.yaml
```

To pull only a single platform (reduces download size):

```shell
hauler store sync \
  --store ./hauler-store \
  --platform linux/amd64 \
  --filename manifest.yaml
```

### 3. Copy to your private registry

```shell
hauler store copy \
  --store ./hauler-store \
  registry://my-registry.example.com:5000
```

For registries using plain HTTP (e.g., local test registries):

```shell
hauler store copy \
  --store ./hauler-store \
  --plain-http \
  registry://localhost:5001
```

## Zarf Workflow

[Zarf](https://docs.zarf.dev/) packages container images into a single
distributable tarball that can be carried to an air-gapped environment and
mirrored into a registry.

### 1. Generate the Zarf package config

```shell
aicr mirror list --recipe recipe.yaml --format zarf --output zarf.yaml
```

The output is a `ZarfPackageConfig`:

```yaml
apiVersion: zarf.dev/v1alpha1
components:
  - charts:
      - name: gpu-operator
        namespace: gpu-operator
        repoName: gpu-operator
        url: https://helm.ngc.nvidia.com/nvidia
        version: v26.7.3
      # ...
    images:
      - nvcr.io/nvidia/gpu-operator:v26.7.3
      - registry.k8s.io/nfd/node-feature-discovery:v0.20.1
      # ...
    name: aicr-images
    required: true
kind: ZarfPackageConfig
metadata:
  description: AI Cluster Runtime (AICR) container images and Helm charts for air-gapped deployment
  name: aicr
```

Keys are sorted at every level: the renderer marshals through
`serializer.MarshalYAMLDeterministic`, so given the same discovered inventory it
produces byte-identical output. Discovery itself can omit a component's images
without failing the command. See [Gaps in the List](#gaps-in-the-list).

### 2. Create the Zarf package

Place `zarf.yaml` in its own directory and create the package:

```shell
mkdir -p zarf-pkg && cp zarf.yaml zarf-pkg/
cd zarf-pkg
zarf package create . --confirm
```

This pulls every listed image and produces a `zarf-package-*.tar.zst` file.

### 3. Mirror to your private registry

Transfer the tarball to the air-gapped environment, then mirror:

```shell
zarf package mirror-resources zarf-package-aicr-*.tar.zst \
  --registry-url my-registry.example.com:5000 \
  --confirm
```

For registries using plain HTTP:

```shell
zarf package mirror-resources zarf-package-aicr-*.tar.zst \
  --registry-url localhost:5001 \
  --plain-http \
  --confirm
```

## Overriding Component Values

The `--set` flag overrides Helm values at discovery time, changing which images
appear in the output. This is useful when you know certain sub-components will
be disabled in your deployment and want to exclude their images from the mirror
list.

```shell
# Exclude GPU driver images (pre-installed driver scenario)
aicr mirror list --recipe recipe.yaml \
  --set gpuoperator:driver.enabled=false

# Pin a specific driver version
aicr mirror list --recipe recipe.yaml \
  --set gpuoperator:driver.version=570.86.16

# Override several driver values with one object
aicr mirror list --recipe recipe.yaml \
  --set-json gpuoperator:driver='{"repository":"registry.example.com/nvidia","version":"570.86.16"}'
```

For a list or an object, use `--set-json` or `--set-file`. Their values merge as
on [`aicr bundle`](cli-reference.md#list-and-object-value-overrides). What this
page says about a `--set` override holds for them too, except that only `--set`
turns a component off. On `mirror list` a comma separates two `--set` overrides,
so a value that holds a comma needs `--set-json`.

The GPU driver, GDRCopy, GDS, vGPU Manager and DOCA driver images are listed
with the tag the operator pulls on a node: `<version>-<os><os-version>` for the
GPU driver, GDRCopy (`gdrdrv`), GDS (`nvidia-fs`) and vGPU Manager
(`vgpuManager`, when enabled) (for example `570.86.16-ubuntu24.04` and
`v2.6-ubuntu24.04`) and `<version>-<os><os-version>-<arch>` for the DOCA
driver. `mirror list` reads the OS from the recipe's `OS.release.ID` and
`OS.release.VERSION_ID` constraints, and the DOCA architecture from the
accelerator. The supported OS values are `ubuntu` and `rhel`. For `rhel` the GPU
Operator tags use only the major version, for example `580.173.02-rhel9`. The
accelerators `gb10`, `gb200`, `gb300` and `vera-rubin-nvl72` are `arm64`, and
other accelerators are `amd64`. A driver whose tag cannot be resolved
for the recipe is not listed. This happens when the recipe does not pin one OS,
the OS has no known tag pattern, the accelerator is `any` (DOCA driver only),
or the driver is precompiled (its tags also name the node kernel). That driver is named in the
component's `warnings` instead, so mirror the tag for your nodes yourself. When
the recipe does not pin one OS, the warning names the constraints to set. Where
a service has Ubuntu recipes, `aicr recipe --os ubuntu` sets them. The
OpenShift recipes pin none, and [Mirroring the DOCA Driver Image](../integrator/openshift.md#mirroring-the-doca-driver-image)
shows how to set them. The
Hauler and Zarf formats carry no warnings, so there the driver is simply absent
while the command still exits 0 until v2.0.0 (the warning is also logged to
stderr). Pass `--allow-incomplete=false` to fail instead, or run the
YAML or JSON format first to see which driver tags you must add. A
driver switched off with `driver.enabled=false` is not listed, and neither are
its GDRCopy and GDS containers. GDRCopy and GDS also follow their own `enabled`
flag.

The override key format is `component:path.to.field=value`, where the component
name matches either the component name in the recipe or its `valueOverrideKeys`
alias from the registry (e.g., `gpuoperator` for `gpu-operator`). As on
`aicr bundle`, an override fails the command when its component is not in the
recipe, is disabled by the recipe, or is turned off by another override. This
check accepts an `enabled=false` override of any component the recipe declares.
See [Overrides that cannot take effect are
rejected](bundling.md#overrides-that-cannot-take-effect-are-rejected).

`--set <component>:enabled=false` drops the component and every image its
`images.yaml` declares. For a component with no chart or Kustomize source, an
override that changes the operator image its manifests run also changes which
entry's images are listed. Give `mirror list` the overrides you give
`aicr bundle`, including the ones a config file sets for the bundle, which
`mirror list` does not apply. The bundle also changes component values through
flags such as `--system-node-selector`, `--nodes` and `--storage-class`, and `--dynamic`
leaves a value to be set at install time. An image that only one of those
supplies to a manifest is not listed, so add it yourself. When one of those
changes that operator image, the list still names the operator the recipe's values and your
overrides choose. Before you copy the images, check that the listed operator
image is the one your deployment runs. When it is not, add the operator image it
runs and the `launched` images of that image's entry in
`images.yaml` yourself. Apart from that, an override changes a declared image
only when the image's entry in `images.yaml` has a `template` or an `enabledBy`.
An image with a template is listed at the reference the template resolves to in the chart
render, so it follows an override that points the operator at another registry
or tag. An image with no template is listed at the reference the file names
whatever the override, and so is an image whose template does not resolve, with
a warning.

An image whose entry has an `enabledBy` is left out when the recipe's values or
your overrides set the chart value it names to `false`. It is listed when they
do not set that value, since the chart may turn it on by default, and, with a
warning, when they set it to something other than `true` or `false` or set a
value on its path that is not a map. When you leave that value to install time
with `--dynamic`, run `mirror list` with `--set <component>:<path>=true` to list
the image. An override that turns off what launches an image with no `enabledBy`
does not remove the image. Remove it from the list yourself.

## Checking a Cluster Against the List

After you deploy, `aicr mirror check` reports each image the cluster's pods
request that the list does not cover, such as one an operator launches that no
`images.yaml` declares. Run it where the images can still be pulled, such as a
connected staging cluster, to find a gap before the air-gapped install meets
it.

```shell
aicr mirror list --recipe recipe.yaml --format json --output mirror.json
kubectl get pods -A -o json > pods.json
aicr mirror check --mirror-list mirror.json --pods pods.json
```

The export needs `kubectl` and permission to list pods in the namespaces it
covers.

Generate the list with the `aicr` release, `--data` directory and overrides you
bundled with. An image you overrode in the bundle and not in the list prints as
missing. See
[Running the comparison](../contributor/component.md#running-the-comparison)
for every input that has to match.

The check covers every pod in the export. With `-A`, that includes pods AICR
did not deploy, such as the CNI and `kube-proxy`, whose images print as missing.
To leave other namespaces out, export the ones you need one at a time and pass
each file with its own `--pods`. A narrower export checks less:

- Some components install into `kube-system`. The list's `charts` entries name
  each chart's namespace. A component deployed from manifests alone has none.
- Operators inject containers into workload pods, which run in namespaces of
  their own.
- A file with no container, which `kubectl` also writes for a mistyped
  namespace, is logged as a warning and does not fail the run when another file
  has one.

A pod that is absent at export time is not checked, such as one of a Deployment
or GPU node pool scaled to zero, or of a Helm hook Job deleted after it
succeeds. The export holds pod specs, including inline environment values, so
delete it afterward.

Compare pods that name the upstream references. If an admission webhook such as
Zarf's agent rewrites them, the check reports nearly every image. See
[How images match](../contributor/component.md#how-images-match).

The command prints nothing and exits 0 when the list covers every image. See
[`aicr mirror check`](cli-reference.md#aicr-mirror-check) for the output and
exit codes.

## Relationship to Container Image Inventory

The [Container Image Inventory](https://github.com/NVIDIA/aicr/blob/main/docs/user/container-images.md) is a static reference
generated from `recipes/registry.yaml` with default values. It lists every
image across all registered components regardless of recipe.

`aicr mirror list` is recipe-specific: it renders charts with the actual
resolved values for your target configuration (service, accelerator, intent,
OS). The resulting image list is typically a subset of the full inventory,
limited to the components and sub-components your recipe enables.

Use the inventory for security audit and compliance. Use `mirror list` to
generate the deployment-specific manifest for a specific deployment.

### Gaps in the List

A gap is a problem that can leave an image out of the list, or name one at a
reference other than the one deployed. `aicr mirror list` logs each gap as a
warning. The YAML and JSON outputs also carry it in the component's `warnings`
field, and the Hauler and Zarf outputs do not.

A manifest file that cannot be read fails the command unless you pass
`--allow-incomplete`. Each gap below is a warning, and fails the command from
v2.0.0 unless you pass `--allow-incomplete`:

- `helm template` does not render the chart, or its render does not parse.
- A manifest does not parse as YAML once rendered.
- The recipe does not determine a driver's tag (see
  [Overriding Component Values](#overriding-component-values)).
- An `images.yaml` cannot be read, has no entry for the deployed chart version
  or operator image, matches several entries from other repositories, or has
  `charts` entries on a component that deploys no Helm chart. An `images.yaml`
  that lists no `launched` images omits no declared image when it has no entry,
  so that is no gap.
- A declared image is listed at the reference its `images.yaml` names, because
  its `template` does not resolve in the chart render or there is no render.
  Under an override, that may not be the reference the operator pulls.
- The component deploys a Kustomize source, which `mirror list` does not build.

To fail on any of these gaps today, pass `--allow-incomplete=false`. If you
accept the gaps, pass `--allow-incomplete` and mirror the missing images
yourself. A command that fails on a gap writes no list in any format. See
[Deprecations](deprecations.md#incomplete-lists-from-aicr-mirror-list).

An invalid image in a manifest also leaves images out with a warning. It is not
a gap, so the command exits 0 even with `--allow-incomplete=false`. It fails the
command from v2.0.0 (see
[Deprecations](deprecations.md#invalid-images-in-a-manifest-aicr-mirror-list-reads)).

> **Completeness caveat.** A run with no warnings can still miss declared
> images. A component with no `images.yaml` in the data
> source, such as an `--external-only` directory that does not provide one,
> declares nothing and gives no warning. As a known limit, the
> images an operator launches are also missing with no warning when the operator
> you put in place of a declared one comes from another repository path and
> another declared operator still runs.

> **Errors `--allow-incomplete` does not cover.** Invalid members in a recognized
> mapping-valued `image` or `scalingPodImage` descriptor of a chart render or of
> a manifest file as written, a YAML alias inside the node it refers to in a
> manifest file or in YAML embedded in a string value, a malformed
> `images.yaml`, `manifests` entries on a component that deploys a chart or
> Kustomize source, a `template` on an image of a `manifests` entry, a
> manifest that does not render, manifests that cannot be read or run a
> container image that is not a valid reference on a component with
> `manifests` entries, component values that do not load, a value override
> that does not apply, and a run that times out or is canceled.
> For these, `mirror list` always exits nonzero instead of emitting a
> known-incomplete image set. In a chart template, such an alias fails
> `helm template`, which is a gap like any failed render. To find images a
> running cluster uses that the list misses, such as ones an operator launches
> that no `images.yaml` declares, see
> [Checking a Cluster Against the List](#checking-a-cluster-against-the-list).

> **Run:ai recipes need steps that `mirror list` does not cover.** A run with
> no warnings is still incomplete for a `--platform runai --intent inference`
> recipe, and a `--platform runai --intent training` recipe needs a registry
> redirect on its nodes. `mirror list` lists the operands that
> `runai-cluster`'s `images.yaml` declares for the deployed chart version, which
> in the embedded file are all the operands that the Run:ai operator and its
> bundled KAI, KRM and GPU-fractioning operators start. A `--data` copy of the
> file replaces that list, and with `--external-only` a data directory without
> the file lists none of them and gives no warning. On the inference recipes,
> Knative Serving's images are started by the Knative Operator at run time and
> `mirror list` reports none of them either way. The repositories to copy are
> listed under
> [Enabling Knative Serving](component-catalog.md#enabling-knative-serving).
> On the training recipes, the Kubeflow Training Operator adds an
> `init-pytorch` init container to the workers of every PyTorchJob that has a
> Master replica. `mirror list` lists its image from
> `recipes/components/kubeflow-training-operator/images.yaml`. The reference is
> compiled into the operator and no AICR value rewrites it. Have the nodes'
> container runtime redirect that image's registry to yours, keeping its
> repository path and tag. Otherwise PyTorch workers wait in
> `Init:ImagePullBackOff`. See
> [Explicit vs. implicit images](https://github.com/NVIDIA/aicr/blob/main/docs/user/container-images.md#explicit-vs-implicit-images).
> On the inference and the training recipes, Run:ai creates a Prometheus that
> names no image, so the Prometheus operator starts it from its own default
> image. `mirror list` lists that image as
> `recipes/components/kube-prometheus-stack/images.yaml` names it. The stack's
> `global.imageRegistry` alone does not relocate it. Redirect its registry on
> the nodes in the same way, or bundle with both
> `--set kubeprometheusstack:prometheusOperator.prometheusDefaultBaseImageRegistry=<registry>`
> and
> `--set kubeprometheusstack:prometheusOperator.prometheusDefaultBaseImage=<repository path>`.
> Give the path without a tag, since the operator adds its own. If
> `global.imageRegistry` is set too, the chart uses that registry in place of
> `prometheusDefaultBaseImageRegistry`, so mirror the image there.

> **Runtime validation image:** `slinky-slurm-health` launches
> `docker.io/library/alpine:3.23.3` dynamically through `srun` on GPU-backed
> NodeSets. This image is already covered by `aicr mirror list`: it is the same
> Alpine tag the slinky-slurm chart's initconf/logfile sidecars pin, so chart
> rendering surfaces it for every Slurm recipe. Mirroring alone, however, does
> not redirect the `srun` pull — set `AICR_VALIDATOR_IMAGE_REGISTRY` to your
> destination registry so the runtime pull resolves there; the validator
> preserves the `library/alpine:3.23.3` repository and tag. Without a registry
> override, Slurm workers need Docker Hub egress for this check.

## AICR agent and validator images

`aicr mirror list` covers what the recipe's components deploy. It does not list
the images AICR itself runs in the cluster, so mirror these separately:

- The snapshot agent, `ghcr.io/nvidia/aicr`, run by `aicr snapshot` and by
  `aicr validate` when no `--snapshot` is given.
- The validator images under `ghcr.io/nvidia/aicr-validators/` (`deployment`,
  `performance`, `conformance`, and `aiperf-bench` for inference performance
  checks), run by `aicr validate`.

A CNCF submission run (`aicr validate --cncf-submission`) cannot complete
offline: its last step runs the upstream submission validator on the machine
`aicr` runs on, which fetches the CNCF landscape from
`raw.githubusercontent.com` and requests every vendor and documentation URL
the submission cites. Without that egress the run exits 6
(`SERVICE_UNAVAILABLE`); see
[Exit status of a submission run](validation.md#exit-status-of-a-submission-run).

Release builds use each image at the CLI's own version tag. Copy them into your
registry, then point AICR at the copies:

```shell
AICR_VERSION=vX.Y.Z  # release tag; `aicr --version` prints it without the leading v
REGISTRY=my-registry.example.com

# Snapshot agent: --image takes the full reference
aicr snapshot --image "${REGISTRY}/nvidia/aicr:${AICR_VERSION}"

# Validators: the env var replaces the registry prefix of every validator image
export AICR_VALIDATOR_IMAGE_REGISTRY="${REGISTRY}"
aicr validate --recipe recipe.yaml \
  --image "${REGISTRY}/nvidia/aicr:${AICR_VERSION}"
```

`AICR_VALIDATOR_IMAGE_REGISTRY` replaces the registry host and the first path
segment, so `ghcr.io/nvidia/aicr-validators/conformance` resolves to
`${REGISTRY}/aicr-validators/conformance`. If your mirroring tool keeps the
source path (`${REGISTRY}/nvidia/aicr-validators/...`), set the variable to
`${REGISTRY}/nvidia` instead. Add `--image-pull-secret` when the registry needs
credentials; the deployment and conformance checks that create a per-run
namespace copy the named Secrets into it for their probe pods, and the copies are deleted with the
namespace. Some benchmark checks pin workload images the variable does not
rewrite, such as the NCCL runtime image (override it with
`AICR_NCCL_RUNTIME_IMAGE`) and the vanilla `docker.io/library/ubuntu:22.04`
probe image of the `driver-runtime-management` and `workload-sandboxing`
conformance checks (override it with `AICR_DRIVER_RUNTIME_IMAGE` and
`AICR_SANDBOX_PROBE_IMAGE`, each a full reference to your copy); see
[Validation](validation.md). The CRE checks `nccl-cre-all-reduce-bw`,
`nccl-cre-all-reduce-bw-net` and `cre-training-goodput` pull their workload images by digest with no
override variable, so mirror them at the digests the closure for your
combination records: `recipes/components/nvcre/workload-images.yaml` for
`eks` x `h100`, and `recipes/components/nvcre/workload-images-gb300.yaml` for
`eks` x `gb300` (`gb300-eks-ubuntu-training-kubeflow`), and
`recipes/components/nvcre/workload-images-azure.yaml` for `aks` x `h100`; see the CRE section
of [Validation](validation.md). The `gke` x `h100` entry pins no digest.
For the TCPXO plugin release AICR's `gke-nccl-tcpxo` installer pins (v1.0.15),
`recipes/components/nvcre/workload-images-gcp.yaml` lists the set to mirror,
with the digest each tag should be served at; it is a union, so it also lists
base images the v1.0.15 profile replaces. Copying the `tcpxo-daemon` image into
the mirror needs pull access to Google's auth-gated `us-docker.pkg.dev/gce-ai-infra`
registry; the closure records its tag and digest but cannot fetch it for you.
AICR's weekly image vulnerability scan cannot pull it either and lists it as not
scanned, so scan your mirrored copy yourself. On a cluster running plugin v1.0.16
or v1.0.17, which that file does not cover, mirror by tag
`nvcr.io/nvidia/pytorch:25.06-py3` (v1.0.16) or
`nvcr.io/nvidia/pytorch:26.01-py3` (v1.0.17) for `nccl-cre-all-reduce-bw`,
plus the `cre-training-goodput` image (`25.06-py3` again for v1.0.16,
`nvcr.io/nvidia/pytorch:25.08-py3` for v1.0.17), together with the
`tcpxo-daemon` image CRE pairs with that plugin release:
`us-docker.pkg.dev/gce-ai-infra/gpudirect-tcpxo/tcpgpudmarxd-dev` at `v1.0.22`
(v1.0.16) or `v1.0.23` (v1.0.17). CRE pulls the daemon with
`imagePullPolicy: Always`. Their references keep the `public.ecr.aws`,
`nvcr.io` and `us-docker.pkg.dev` hosts, so a disconnected cluster also needs
its nodes' container runtime to redirect those registries to your mirror, for example with a
containerd registry mirror per host. A digest reference resolves through such a
mirror unchanged.

`cre-training-goodput` also needs Megatron-LM source at pod start, which
mirroring the unmodified upstream images does not supply. The workload uses a
mounted workspace if one is present, then copies `/opt/megatron-lm` from its
image, and only when neither exists clones
`https://github.com/NVIDIA/Megatron-LM.git` at the tag `core_v0.15.2` (commit
`45b404c8aa2f` when last checked). The pinned `pytorch` images do not carry
`/opt/megatron-lm`. The `Certification` AICR generates mounts no workspace and
sets no alternative source repository, and on `eks` x `h100`, `eks` x `gb300`
and `aks` x `h100` it pins the qualification entry's image by digest. So on
those combinations AICR's check cannot run on a disconnected cluster; it fails
at the clone. On `gke` x `h100` the entry pins no image and CRE pulls its
training image by tag (`nvcr.io/nvidia/pytorch:25.06-py3` for plugin v1.0.15),
so a mirror that serves, at that tag, an image built from it with Megatron-LM
added at `/opt/megatron-lm` lets the check copy the source instead of cloning
it. With plugin v1.0.15 or v1.0.16 the NCCL check there pulls the same tag, so
the replacement must keep everything the upstream image carries, and with
v1.0.15 its digest differs from the one `workload-images-gcp.yaml` records. A
`Certification` you write yourself can supply the source through a workspace or
an image that carries it on any combination; see the nvcre row of the
[Component Catalog](component-catalog.md).

`h100-eks-ubuntu-training-kubeflow` and `h100-aks-ubuntu-training-kubeflow`
declare `cre-training-goodput`, so on a disconnected cluster their performance
phase fails at that check. To run the rest of the phase, withhold it with
`aicr validate --skip-check cre-training-goodput`. `--skip-check` cannot be
combined with `--evidence-dir`: a withheld check leaves its requirement NOT
TESTED, so that run produces no conformance evidence for the recipe.

The inference performance check also runs the Dynamo runtime images
`nvcr.io/nvidia/ai-dynamo/vllm-runtime` and
`nvcr.io/nvidia/ai-dynamo/dynamo-frontend`. The variable rewrites them by the
same rule, so `nvcr.io/nvidia/ai-dynamo/vllm-runtime:<version>` resolves to
`${REGISTRY}/ai-dynamo/vllm-runtime:<version>`. `<version>` is the
`dynamo-platform` chart version your recipe deploys, which `aicr mirror list`
reports. The check tags both images with that version, so an overlay or
`--data` override of the chart moves them with it. Mirror both images to that
path at that tag. The check copies the Secrets named by `--image-pull-secret`
that exist in the validator namespace into its per-run namespace, so the Dynamo
pods and the model-cache Job pull with the same credentials. A named Secret
missing from the validator namespace is skipped with a warning in the check's
log, and those pods then pull without it. If the check times out while one of
those pods is still failing to pull, the error names the pod and the image it
could not pull.
`AICR_VALIDATOR_IMAGE_TAG` does not retag the Dynamo images, because their tag
follows the `dynamo-platform` chart the recipe deploys, so a retag would run a
runtime that differs from the operator. Registry redirection does not make the
check fully offline, since its model-cache Job still downloads weights from
Hugging Face.

The opt-in `dynamo-snapshot-restore` conformance check runs the
`vllm-runtime` image, redirected by the same rule and tagged with the
`dynamo-platform` version, and its worker downloads `Qwen/Qwen3-0.6B` from
Hugging Face with no endpoint or cache override, so it needs egress to
huggingface.co and cannot run on a disconnected cluster. Unlike
`inference-perf`, it has no model-cache Job. Its capture pod also runs the
Snapshot agent image (`ghcr.io/ai-dynamo/snapshot/agent`), which Snapshot
injects as an init container. That image follows the `snapshot` chart, not
`AICR_VALIDATOR_IMAGE_REGISTRY`. Mirror it through the chart's image values and
pass a Secret that can pull it with `--image-pull-secret`.
