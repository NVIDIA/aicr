# bom — AICR Container Image Bill-of-Materials

Generates an authoritative inventory of every container image AICR can deploy.
Renders each Helm chart in `recipes/registry.yaml` at its pinned version,
extracts recognized container-image references, walks embedded manifests under
`recipes/components/<name>/manifests/`, adds the images each component declares
in `recipes/components/<name>/images.yaml`, checks those declarations against
the charts and operator images, and emits:

- `bom.cdx.json` — CycloneDX 1.6 JSON (canonical, machine-readable)
- `bom.md` — human-readable Markdown summary

This is a **reference BOM**: it lists images that *would* be deployed at the
pinned chart versions, based on rendering and on each component's declared
images. It does not scan the images themselves, which belongs to a separate
provenance audit. It pulls one image, the Knative operator image, to compare
the Serving and Kourier manifests it carries with `knative-serving`'s
`images.yaml`.

## Architecture

Reusable BOM logic lives in [`pkg/bom`](../../pkg/bom): YAML image extraction, image reference parsing, CycloneDX assembly, Markdown rendering. This tool is a thin CLI wrapper that loads `recipes/registry.yaml`, shells out to `helm template` per chart, walks embedded manifest directories, and reads each component's `images.yaml`. `pkg/bom` is also intended for consumption by `pkg/bundler` to emit a per-bundle SBOM during `aicr bundle`.

## Usage

From the repo root:

```bash
# Default — writes to dist/bom/
make bom

# Skip helm rendering (embedded manifests and declared images only, no network needed)
BOM_SKIP_HELM=1 make bom

# Fail on unpinned chart versions, render errors, or an unreadable Knative operator image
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
| `-strict` | `false` | Fail on unpinned charts, render errors, an unreadable Knative operator image, or a Helm chart that renders no images and is not in `expectedNoImages` |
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
  emit a warning property on the component and contribute no rendered images. Use
  `-strict` to make these fatal. `make bom-docs` always runs strict. Render
  failures are retried up to three times before they count.
- A component's `images.yaml` adds the `launched` and `rendered` images of
  the entry for each surveyed chart version, default and variant, with or
  without `-skip-helm`, and of its `manifests` and `values` entries. A file
  with no entry for a surveyed chart version, operator image or value in the
  component's `values.yaml`, or an invalid file, fails the run in every mode,
  as does a missing file for a component in `declaredRequiredComponents`. See
  [Declared Images](../../docs/contributor/component.md#declared-images).
- For each `enabledBy` path of a `rendered` image in a surveyed chart's
  `images.yaml` entry, the chart is rendered again with that path set to
  `true`. A gated image that does not appear in a YAML scalar value of that
  render, or appears in one of the default render, fails the run in every
  mode. Comments do not count, and a render that does not parse as YAML fails
  the run in every mode. A failed gated render is a warning, so it fails only
  under `-strict`. `-skip-helm` skips the check, as does a failed default
  render.
- A declared image with a `template` must resolve to its `image` in the
  default render and the component's manifests, or in the render that sets
  its `enabledBy` path. Any other result, or a template that does not
  resolve, fails the run in every mode. `-skip-helm` and a failed render
  skip the check for a Helm chart.
- Each `knative-serving` `values` entry must list exactly the images in the
  Serving and Kourier manifests the knative-operator image carries for the
  entry's Serving release. The run pulls that image and reads every file
  in those directories, as the operator does. It fails in every mode on any
  difference, a link or other non-regular file, a file over 16 MiB or not
  valid YAML, or a missing Serving or Kourier directory. A failure to fetch or read the image
  is a warning, so it fails only under `-strict`. `-skip-helm` skips the
  check, as does any warning already on the `knative-operator` result.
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
- False positives are possible but rare in valid Kubernetes manifests. CRDs
  that use `image` as an unrelated scalar field may be flagged.
- Unrendered Go template directives (`{{ .Values.image }}`) are skipped — they
  appear when the chart's values don't supply a required override.
