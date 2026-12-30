# bom — AICR Container Image Bill-of-Materials

Generates an authoritative inventory of every container image AICR can deploy.
Renders each Helm chart in `recipes/registry.yaml` at its pinned version,
extracts recognized container-image references, walks embedded manifests under
`recipes/components/<name>/manifests/`, adds the images each component declares
in `recipes/components/<name>/images.yaml`, and emits:

- `bom.cdx.json` — CycloneDX 1.6 JSON (canonical, machine-readable)
- `bom.md` — human-readable Markdown summary

This is a **reference BOM**: it lists images that *would* be deployed at the
pinned chart versions, based on rendering and on each component's declared
images. It does not pull or scan the images themselves, which belongs to a
separate provenance audit.

## Architecture

Reusable BOM logic lives in [`pkg/bom`](../../pkg/bom): YAML image extraction, image reference parsing, CycloneDX assembly, Markdown rendering. This tool is a thin CLI wrapper that loads `recipes/registry.yaml`, shells out to `helm template` per chart, walks embedded manifest directories, and reads each component's `images.yaml`. The container images that choose a manifest component's `manifests` entries come from [`pkg/componentfiles`](../../pkg/componentfiles), which `aicr mirror list` calls too, so both choose entries the same way for the same manifests and values. `pkg/bom` is also intended for consumption by `pkg/bundler` to emit a per-bundle SBOM during `aicr bundle`.

## Usage

From the repo root:

```bash
# Default — writes to dist/bom/
make bom

# Skip helm rendering (embedded manifests and declared images only, no network needed)
BOM_SKIP_HELM=1 make bom

# Fail on unpinned chart versions or render errors
BOM_STRICT=1 make bom

# Custom output directory
BOM_OUT_DIR=/tmp/aicr-bom make bom
```

Direct invocation:

```bash
go run ./tools/bom -repo-root . -out-dir /tmp/bom
```

Flags:

| Flag | Default | Description |
|------|---------|-------------|
| `-repo-root` | `.` | Path to the AICR repo root |
| `-out-dir` | `dist/bom` | Output directory |
| `-aicr-version` | `dev` | AICR version embedded in the BOM |
| `-skip-helm` | `false` | Skip `helm template` rendering |
| `-strict` | `false` | Fail on unpinned charts, render errors, or a Helm chart that renders no images and is not in `expectedNoImages` |
| `-deterministic` | `false` | Suppress per-run metadata (timestamps, version churn) in Markdown for committable artifacts |
| `-no-title` | `false` | Omit the H1 title so the body can be embedded as a section |

## Output schema

`bom.cdx.json` is CycloneDX 1.6 with this modeling:

- `metadata.component` — AICR itself (`type: application`).
- `components[]` contains:
  - One entry per AICR component (`type: application`, `bom-ref: aicr/<name>`)
    with helm chart metadata in `properties[]`.
  - One entry per unique container image (`type: container`,
    `bom-ref: img:<image>`, `purl: pkg:oci/<name>@<version>?repository_url=...`).
- `dependencies[]` expresses the deployment graph:
  - `aicr` → all `aicr/<name>` refs
  - Each `aicr/<name>` → its image refs

This shape is consumable by Trivy, Grype, Cosign attestation, and most
supply-chain dashboards without conversion.

## Limitations

- Charts that fail to render (missing required values, network unreachable)
  emit a warning property on the component and contribute no rendered
  images. Use `-strict` to make these fatal. `make bom-docs` always runs
  strict. Render failures are retried up to three times before they count.
- A component's `images.yaml` adds the `launched` images of its `charts`
  entry for each surveyed chart version, default and variant, with or
  without `-skip-helm`. For a component with no Helm chart or Kustomize
  source, it adds those of each `manifests` entry whose `operatorImage` is
  the image of a container the component's embedded manifests run, rendered
  with its `values.yaml`, and lists those rendered images too. A manifest of
  such a component with an `images.yaml` that does not render fails too. A file
  with no entry for a surveyed version, a manifest component whose embedded
  manifests run no declared operator image as a container or run another tag
  or digest of one, a manifest of such a component whose template actions
  call or define a named template (`include`, `template`, `define`,
  `block`), call `printf` or a method of Helm's `Values` type, read `.Chart`
  other than `.Chart.Name` or `.Release` other than `.Release.Namespace` and
  `.Release.Service`, or use a bare `.` or `$` (`.Values` fields and
  variables stay allowed), manifests of such a component that run no
  container at all or a container with no image, a rendered manifest of such
  a component that Kubernetes does not decode, that still holds a template
  directive, or that mentions `helm.sh/hook`, an
  invalid file, a
  template on a `manifests` entry, a file on a Kustomize component, an
  `enabledBy` of an image in a surveyed `charts` entry that the
  component's `values.yaml` does not parse, sets to a value that is not a
  bool, or sets a value on the path to that is not a map, or a
  missing file for a component in
  `launchingComponents` in `pkg/bom/declared.go` fails the run in every
  mode. An entry of such a component that lists no `launched` images makes
  the file invalid. A template that does not resolve to its `image`, or that
  reads a value from one of the component's manifests, fails the run too, but
  only without `-skip-helm` and when the chart renders with no warning. A
  `launched` image with `enabledBy` is listed like any other. In that same
  case, its template resolves against the chart and manifests rendered with
  the chart value its `enabledBy` names set to `true` over `values.yaml`, one
  render for each value, and a chart that does not render that way fails the
  run. An image that only that render runs, such as the workload of a
  subchart that `values.yaml` turns off, is added to the BOM only when a
  `rendered` item names the same value. See
  [Declared Images](../../docs/contributor/component.md#declared-images).
- When the entry also has a `rendered` list, each chart version that
  renders is checked against it, and rendered once more with a probe digest
  at each pin path, unless every item is a `blockedBy` item, and the two
  renders are compared value by value. A mismatch fails the run in every
  mode, and so do pinned images the chart places by position and a render
  whose image sites cannot be read. A `rendered` item with `enabledBy` is
  checked against the chart rendered with that value on and with it off, and
  every image the chart renders with the value on, other than a driver
  descriptor, is listed in the BOM. A chart that does not render that way
  fails the run.
  [Declared Images](../../docs/contributor/component.md#declared-images)
  says what else the check needs and what it leaves out.
  Under `-skip-helm`, or when the chart fails to render, the list is not
  checked, and the images that a render with an `enabledBy` value on adds are
  not listed. The check covers the images the BOM lists. A reference with no
  tag, no digest and no registry host, such as `busybox`, is in the BOM only
  as a container's image, and its item names it as `busybox:latest`. Elsewhere
  an item for it fails as listed but not rendered. The check does not cover a
  driver descriptor, whose tag its operator completes with the node OS, so the
  list does not name it.
- A Helm chart that legitimately renders no images (CRD-only charts) must be
  listed in `expectedNoImages` in `main.go`, with a reason. Under `-strict`,
  an unlisted chart with zero images fails, and a listed chart that starts
  rendering images fails, so a failed pull cannot look like an empty chart.
- `make bom-docs` requires the helm version pinned in `.settings.yaml`, and
  re-runs the committed-BOM freshness test so a dropped component row fails.
- Image extraction recognizes scalar `image:` values and mapping-valued
  `image:` or `scalingPodImage:` descriptors using the `name`, `repository`,
  and `tag` fields. A present field must be a non-null, non-empty scalar.
  Violations stop generation in all modes rather than publishing an incomplete
  reference. Other fields are ignored. Descriptors that rely on separate
  `registry` or `digest` fields are unsupported and can yield an incomplete or
  incorrectly resolved reference.
- A mapping with an `image:` scalar is treated as a container. Each of its
  `args` and `command` elements and each `env` entry's `value` is also listed
  when it parses on its own as an image reference, with a lowercase path and
  no whitespace, URL scheme, or leading `/` or `.`. Its first path segment
  must be a registry host that contains a `.` or is `localhost` (optionally
  with a port), followed by a repository path, and it must carry a tag or
  digest. For an `args` or `command` element that starts with `-`, such as
  `--flag=value` or `-flag=value`, the part after the first `=` is checked,
  and a flag with no `=` is skipped. An `env` value is checked only as a
  whole, and one that a later entry of the same name always replaces is
  skipped. A value with neither a tag nor a digest, such as a repository prefix
  an operator completes, is not listed. A value tagged with a taint effect
  (`nvidia.com/gpu:NoSchedule`, or `nvidia.com/gpu:NoSchedule-` to remove it)
  is taken to be a taint and is not listed. An extended resource and quantity
  such as `example.com/foo:1` cannot be told apart from an image and is listed.
- False positives are possible but rare in valid Kubernetes manifests. CRDs
  that use `image` as an unrelated scalar field may be flagged.
- Unrendered Go template directives (`{{ .Values.image }}`) are skipped — they
  appear when the chart's values don't supply a required override.
- Embedded manifests are scanned unrendered, with each directive replaced by a
  placeholder. A manifest that does not parse that way, such as one with a
  directive right after a quoted value, is a warning, which `-strict` fails,
  even when the manifest renders.
