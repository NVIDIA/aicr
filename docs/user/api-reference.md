# API Reference

Complete reference for using the AICR API Server.

## Overview

AICR discovers a cluster's capabilities, selects a recipe that fits them, generates deployment artifacts from it, and validates the result. The AICR API Server (`aicrd`) serves the recipe selection and artifact generation steps over HTTP REST (`/v1/recipe`, `/v1/query`, `/v1/bundle`); discovery (`aicr snapshot`) and validation (`aicr validate`) run from the CLI.

> Version numbers in the sample requests and responses below (server version, chart versions, driver versions) are illustrative. The authoritative, current versions are in the [Component Catalog](component-catalog.md) and the [Container Images BOM](https://github.com/NVIDIA/aicr/blob/main/docs/user/container-images.md).

```
┌─────────────────┐      ┌──────────────┐
│ GET /v1/recipe  │─────▶│   Recipe     │
└─────────────────┘      └──────────────┘
         │
         ▼
┌─────────────────┐      ┌──────────────┐
│ POST /v1/bundle │─────▶│  bundles.zip │
└─────────────────┘      └──────────────┘
```

### API vs CLI

- Use the **API** for remote recipe generation and bundle creation
- Use the **CLI** for local operations, snapshot capture, and ConfigMap integration

| Feature | API | CLI |
|---------|-----|-----|
| Recipe generation | ✅ profile- and Slurm-accounting-aware GET/POST `/v1/recipe` | ✅ `aicr recipe` |
| Value query | ✅ profile- and Slurm-accounting-aware GET/POST `/v1/query` | ✅ `aicr query` |
| Bundle creation | ✅ profile- and Slurm-accounting-aware POST `/v1/bundle` | ✅ `aicr bundle` |
| Bundle attestation | ✅ POST `/v1/bundle?attest=true` (server signs as itself) | ✅ `aicr bundle --attest` (interactive or ambient OIDC) |
| External catalog | ✅ one per server, selected at startup ([Recipe catalog](#recipe-catalog)) | ✅ `--data`, `--external-only` |
| Bundles with Kustomize components | ❌ Use CLI | ✅ `aicr bundle` |
| Snapshot capture | ❌ Use CLI | ✅ `aicr snapshot` |
| ConfigMap I/O | ❌ Use CLI | ✅ `cm://` URIs |
| Agent deployment | ❌ Use CLI | ✅ `aicr snapshot` |

## Base URL

Local development (example):
```
http://localhost:8080
```

Start the local server:
```shell
docker pull ghcr.io/nvidia/aicrd:latest
docker run -p 8080:8080 ghcr.io/nvidia/aicrd:latest
```

## Quick Start

### Get a Recipe

Generate an optimized configuration recipe for your environment:

```shell
# GET: Basic recipe for H100 on EKS (query parameters)
curl "http://localhost:8080/v1/recipe?accelerator=h100&service=eks"

# GET: Training workload on Ubuntu
curl "http://localhost:8080/v1/recipe?accelerator=h100&service=eks&intent=training&os=ubuntu"

# POST: Recipe from a criteria envelope (YAML body)
curl -X POST "http://localhost:8080/v1/recipe" \
  -H "Content-Type: application/x-yaml" \
  -d 'criteria:
  service: eks
  accelerator: h100
  intent: training'

# Save recipe to file
curl -s "http://localhost:8080/v1/recipe?accelerator=h100&service=eks" -o recipe.json
```

### Generate Bundles

Create deployment bundles from a recipe:

```shell
# Pipe recipe directly to bundle endpoint.
# The POST body must be a fully-hydrated RecipeResult; piping GET /v1/recipe
# output (as below) supplies one. Do not hand-author a partial body.
curl -s "http://localhost:8080/v1/recipe?accelerator=h100&service=eks" | \
  curl -X POST "http://localhost:8080/v1/bundle" \
    -H "Content-Type: application/json" -d @- -o bundles.zip

# Extract the bundles
unzip bundles.zip -d ./bundles

# Verify the complete extracted inventory before deployment
(cd ./bundles && aicr verify .)
```

## Endpoints

### GET /

Service information and available routes.

```shell
curl "http://localhost:8080/"
```

**Response:**
```json
{
  "service": "aicrd",
  "version": "vX.Y.Z",
  "routes": [
    "/v1/bundle", "/v1/query", "/v1/recipe"
  ]
}
```

---

### GET /v1/recipe

Generate an optimized configuration recipe based on environment parameters.

**Query Parameters:**

| Parameter | Type | Default | Description |
|-----------|------|---------|-------------|
| `service` | string | any | K8s service: `eks`, `gke`, `aks`, `oke`, `ocp`, `kind`, `lke`, `bcm`, `metal3`, `rke2`, `generic`, `k0s`, `mk8s`, `nkp`, `nvke`, `cks`, `mistral`, `any`. `mk8s` is Nebius Managed Service for Kubernetes; `nkp` is Nutanix Kubernetes Platform; `nvke` is NVIDIA Kubernetes Engine (Forge/NICo bare metal); `mistral` is Mistral Compute, detected from Metal3 nodes carrying a non-empty `mistralcompute.ai/node-pool` label; a Metal3 node whose label is empty stays `metal3`. `generic` is a concrete value (self-managed Kubernetes with no distinguishing distro or provisioner; aliases: `self-managed`, `self`, `vanilla`); `any` is the wildcard and does not select `generic` recipes. `generic` is never inferred from a snapshot (the fingerprint reports the detected provisioner, such as `metal3` or `rke2`), so `generic` recipes require `service=generic` explicitly, also when a snapshot is supplied; recipe evidence records that dimension as `not-inferable` with the observed provider, which does not disqualify the evidence |
| `accelerator` | string | any | GPU type: `h100`, `h200`, `gb10`, `gb200`, `gb300`, `b200`, `b300`, `a100`, `a40`, `l4`, `l40`, `l40s`, `rtx-pro-6000`, `vera-rubin-nvl72`, `any`. `b300` is B300 SXM, distinct from Grace Blackwell `gb300`. The earlier Vera Rubin accelerator value is deprecated in favor of `vera-rubin-nvl72`: it is still accepted, and the response then carries a `Link` header with `rel="deprecation"` |
| `gpu` | string | any | Alias for `accelerator`, including its deprecated earlier Vera Rubin value |
| `intent` | string | any | Workload: `training`, `inference`, `any` |
| `os` | string | any | Node OS: `ubuntu`, `rhel`, `cos`, `amazonlinux`, `ol`, `talos`, `sles`, `rocky`, `any` |
| `platform` | string | any | Platform/framework: `dynamo`, `kubeflow`, `kueue`, `nim`, `runai`, `slurm`, `any` |
| `nodes` | integer | 0 | GPU node count hint (0 = unspecified). Advisory metadata — does not select or filter overlays. |
| `profile` | string | | Configuration profile selection in exact `name=value` form (e.g. `gpuStack=operator-managed`). Omit to take the declaration's default. See [Profile and Slurm-accounting endpoints](#profile-and-slurm-accounting-endpoints). |
| `slurmAccountingMode` | string | disabled | Slurm accounting database ownership: `disabled`, `customer-managed`, `aicr-provided`. Valid only with `platform=slurm`. |
| `gkeTcpxoInterfaces` | string | | Ordered `eth1=<network>,...,eth8=<network>` GPU-NIC Network mapping for the `torch-distributed-tcpxo` runtime. Required when the resolved recipe ships that runtime (`service=gke`, `accelerator=h100`, `platform=kubeflow`). |
| `requireEvidence` | string | | When `1`, `true`, `yes`, or `on`, reject the resolved recipe unless a committed evidence pointer exists for its id, including the selected profile value. The check is offline presence only. A pointer on a base id does not cover a profiled resolve, and a leaf that is not the embedded catalog recipe fails. `0`, `false`, `no`, and `off` leave the request unchanged. Any other value is `400`. `AICR_REQUIRE_EVIDENCE` enables the same check for the process when this parameter is absent or false. Send it as a query parameter on `GET` and `POST`. It is not a body field. |

> **`service=rke2` and `accelerator=vera-rubin-nvl72` are Preview.** They publish an early-adopter recipe path without the full production support and lifecycle qualification required for Supported status. See the published validation evidence at [www.aicr.run/validation](https://www.aicr.run/validation/) for current coverage.

> **`service=k0s` is Preview**, covering the single `k0s / h200 / ubuntu / training` coordinate. See [k0s H200 Setup](../integrator/k0s-h200-setup.md) for its prerequisites and known gaps.

> **`service=cks` is Preview**, covering H100 and RTX PRO 6000 on Ubuntu for training. Set the service explicitly, including when supplying a snapshot. See [CoreWeave H100 Setup](../integrator/cks-h100-setup.md) and [CoreWeave RTX PRO 6000 Setup](../integrator/cks-rtx-pro-6000-setup.md) for provider ownership and qualification gaps.

> **`service=mistral` is Preview**, covering `mistral / gb300 / ubuntu / training`. See [Mistral GB300 Setup](../integrator/mistral-gb300-setup.md) for the `gpuStack` profile and provider ownership.

> **`service=nvke` is Preview**, covering the `ubuntu` `training`, `training / kubeflow`, `inference` and `inference / dynamo` coordinates on `gb200`, `gb300`, `gb10` and `vera-rubin-nvl72`. See [NVKE GB200 Setup](../integrator/nvke-gb200-setup.md), [NVKE GB300 Setup](../integrator/nvke-gb300-setup.md), [NVKE GB10 Setup](../integrator/nvke-gb10-setup.md) and [NVKE Vera Rubin NVL72 Setup](../integrator/nvke-vera-rubin-nvl72-setup.md) for their prerequisites and known gaps.

> **`platform=runai` is Preview**, covering the `eks / h100 / ubuntu / training / runai`, `gke / h100 / cos / training / runai`, `eks / h100 / ubuntu / inference / runai` and `gke / h100 / cos / inference / runai` coordinates. See [Run:ai cluster](component-catalog.md#runai-cluster) for its per-cluster inputs and known gaps.

**Examples:**

```shell
# Minimal request — at least one criteria dimension is required
curl "http://localhost:8080/v1/recipe?accelerator=h100"

# Specify accelerator with service
curl "http://localhost:8080/v1/recipe?service=eks&accelerator=h100"

# Full specification
curl "http://localhost:8080/v1/recipe?service=eks&accelerator=h100&intent=training&os=ubuntu&nodes=8"

# Using gpu alias
curl "http://localhost:8080/v1/recipe?gpu=gb200&service=eks&os=ubuntu&intent=training"

# Pretty print with jq
curl -s "http://localhost:8080/v1/recipe?accelerator=h100" | jq '.'
```

---

### POST /v1/recipe

Generate an optimized configuration recipe from a criteria body. This endpoint provides an alternative to query parameters.

**Content Types:**
- `application/json` - JSON format
- `application/x-yaml` - YAML format

An explicit, supported `Content-Type` is required; a missing, aliased, or unsupported media type is rejected.

`GET` and `POST` return **identical documents** for equivalent criteria, including the `criteria` object echoed in the response: unspecified dimensions are reported as `any` on both. `HEAD` is accepted on `/v1/recipe`, `/v1/query`, and `/metrics` (`/health`, `/ready`, and `/` allow `GET` only) and returns the same headers without a body — it resolves the recipe to produce them, so it costs what `GET` costs rather than serving as a cheap probe. Use `/health` or `/ready` for liveness.

**Request Body:**

The request body is a strict envelope. Unknown fields are rejected, so a typo fails loudly instead of being silently ignored:

```yaml
criteria:
  service: eks
  accelerator: gb200
  os: ubuntu
  intent: training
  platform: kubeflow
  nodes: 8
profile: gpuStack=operator-managed  # optional
```

`profile` is optional; omit it to take the composition's declared default. If you also pass `profile=` as a query parameter, the two must agree.

The Kubernetes-style `RecipeCriteria` resource body that this endpoint accepted before v0.21 is no longer supported and returns `400`.

**Examples:**

```shell
# POST with YAML body
curl -X POST "http://localhost:8080/v1/recipe" \
  -H "Content-Type: application/x-yaml" \
  -d 'criteria:
  service: eks
  accelerator: h100
  intent: training'

# POST with JSON body
curl -X POST "http://localhost:8080/v1/recipe" \
  -H "Content-Type: application/json" \
  -d '{
    "criteria": {
      "service": "eks",
      "accelerator": "h100",
      "intent": "training"
    }
  }'

# POST with criteria file
curl -X POST "http://localhost:8080/v1/recipe" \
  -H "Content-Type: application/x-yaml" \
  -d @criteria.yaml

# Pretty print response
curl -s -X POST "http://localhost:8080/v1/recipe" \
  -H "Content-Type: application/json" \
  -d '{"criteria":{"service":"eks","accelerator":"h100"}}' \
  | jq '.'
```

**Error Responses:**
- `400 Bad Request` - No criteria provided: at least one of `service`, `accelerator`, `intent`, `os`, `platform`, or `nodes` must be non-zero. An empty request returns `"no criteria provided: specify at least one of service, accelerator, intent, os, platform, nodes"`. This guard applies to `GET /v1/recipe`, `POST /v1/recipe`, `GET /v1/query`, and `POST /v1/query`.
- `400 Bad Request` - Invalid criteria format, missing required fields, or invalid enum values
- `400 Bad Request` - A stated criteria dimension is not honored by any applicable recipe overlay (uncovered dimension). This applies to `GET /v1/recipe`, `POST /v1/recipe`, `GET /v1/query`, and `POST /v1/query`: every dimension you state (`service`, `accelerator`, `intent`, `os`, `platform`) must be matched by at least one applied overlay, or the request fails instead of silently returning a recipe that ignores it. `nodes` is exempt — it is advisory and never required to be covered. The response's `details.uncovered` array names the offending dimension(s), the requested value, and any `validCompletions` (additional criteria that would make the request coverable). Snapshot-driven resolution (CLI `--snapshot` / Go SDK) may additionally attach `excludedOverlays` and `constraintWarnings` to the error; the HTTP API resolves from criteria only and never emits those two fields.
- `404 Not Found` - `requireEvidence` is set (or `AICR_REQUIRE_EVIDENCE` is on) and the resolved recipe has no committed evidence pointer. The message names the resolved recipe id and links to [Recipe Health](recipe-health.md). This applies to `GET`, `HEAD`, and `POST` on `/v1/recipe`, and to `/v1/query` before selector lookup, so a missing pointer is not reported as a missing selector.
- `405 Method Not Allowed` - Only GET, HEAD, and POST are supported; the response carries `Allow: GET, HEAD, POST`

**Uncovered-Dimension Error Example:**

```json
{
  "code": "INVALID_REQUEST",
  "message": "platform 'kubeflow' for criteria(service=eks, accelerator=h100, intent=training, platform=kubeflow) requires os (valid: ubuntu)",
  "details": {
    "uncovered": [
      {
        "dimension": "platform",
        "requestedValue": "kubeflow",
        "validCompletions": [{"os": "ubuntu"}]
      }
    ]
  },
  "requestId": "550e8400-e29b-41d4-a716-446655440000",
  "timestamp": "2025-01-15T10:30:00Z",
  "retryable": false
}
```

**Response** (abbreviated: most `componentRefs` entries and fields, and the `validation` section, are omitted):

```json
{
  "apiVersion": "aicr.run/v1",
  "kind": "RecipeResult",
  "metadata": {
    "version": "vX.Y.Z",
    "catalog": {
      "mode": "embedded",
      "digest": "sha256:..."
    },
    "appliedOverlays": [
      "base",
      "monitoring-hpa",
      "gb200-any",
      "eks",
      "eks-training",
      "gb200-eks-training"
    ]
  },
  "criteria": {
    "service": "eks",
    "accelerator": "gb200",
    "intent": "training",
    "os": "any",
    "platform": "any"
  },
  "constraints": [
    {
      "name": "K8s.server.version",
      "value": ">= 1.34"
    }
  ],
  "componentRefs": [
    {
      "name": "gpu-operator",
      "namespace": "gpu-operator",
      "type": "Helm",
      "chart": "gpu-operator",
      "source": "https://helm.ngc.nvidia.com/nvidia",
      "version": "vXX.Y.Z"
    },
    {
      "name": "nvidia-dra-driver-gpu",
      "namespace": "nvidia-dra-driver",
      "type": "Helm",
      "chart": "dra-driver-nvidia-gpu",
      "source": "oci://registry.k8s.io/dra-driver-nvidia/charts",
      "version": "X.Y.Z"
    }
  ],
  "deploymentOrder": [
    "gpu-operator",
    "nvidia-dra-driver-gpu"
  ]
}
```

`validation` is keyed by phase: `readiness`, `deployment`, `performance`, `conformance` and `scale`. The `scale` key (additive; no existing value changed) is explicit-only and carries `checks` only, and the response omits it for a recipe that has not opted in. `GET` and `POST /v1/query` select it with `validation.scale`; a recipe without the opt-in returns `404 Not Found` for that selector.

`metadata.excludedOverlays` is optional and appears only for snapshot-driven recipes. When present, each entry includes the overlay `name` and a machine-readable `reason` such as `constraint-failed` or `mixin-constraint-failed`.

`metadata.gpuDriverState` is optional and appears only for snapshot-driven recipes. It records the NVIDIA kernel driver state observed on the sampled GPU node — `preinstalled` or `absent` — and is omitted when no snapshot was provided or the snapshot carried no usable driver-loaded reading. The bundle-time `CheckDriverOwnershipCoherence` validation consumes it: a recipe whose snapshot observed no driver (`absent`) is blocked from bundling with the preinstalled-driver assumption, since that would leave GPU nodes driverless.

`metadata.mariaDBOperatorState` is optional and appears when a snapshot supplies MariaDB Operator conflict evidence during resolution of AICR-provided Slurm accounting. It records `absent`, `api-detected`, `crs-detected`, or `unknown`; query-generated recipes and older snapshots without the collector subtype omit the field. Recipe generation remains observational: `api-detected`, `crs-detected`, and `unknown` emit warnings but still produce a recipe. At bundle time, `crs-detected` and `unknown` block AICR-provided installation, while `api-detected` or omitted evidence warns but proceeds; `absent` proceeds silently.

`metadata.defaultStorageClassState` and `metadata.perconaOperatorState` are optional and appear when a snapshot supplies the matching evidence during resolution of a recipe containing the `nvsentinel-mongodb` component (added by the NVSentinel remediation step mixins). `defaultStorageClassState` records `present`, `multiple`, `absent`, or `unknown` for the StorageClass annotated as the cluster default, which the component's class-less volumes bind through. `perconaOperatorState` records `absent`, `api-detected`, `aicr-owned` (only AICR's own `nvsentinel/nvsentinel-mongodb` cluster exists), `operator-detected` (a Percona operator AICR did not install runs outside the `nvsentinel` namespace, or inside it under another Helm release), `crs-detected` (another PerconaServerMongoDB exists), or `unknown`. Query-generated recipes and older snapshots omit both fields. Recipe generation remains observational and only warns.

`metadata.rdmaNamespaceMode` is optional and appears when the snapshot records the RDMA subsystem's network namespace mode (`OS.kmod-param./sys/module/ib_core/parameters/netns_mode`): `exclusive` (`N`), `shared` (`Y`), or `unknown` for any other value. Snapshots from nodes without the RDMA core module, query-generated recipes, and older snapshots omit it. Recipe generation records it without judging it; `aicr bundle` warns when it disagrees with the recipe's RDMA attachment (see [OKE GB300 fabric](../integrator/oke-gpu-setup.md#fabric)).

---

### GET /v1/query

Query a specific value from a fully hydrated recipe. Resolves a recipe from criteria (same parameters as GET /v1/recipe), merges all base, overlay, and inline overrides, then returns the value at the given selector path.

**Query Parameters:**

All GET /v1/recipe parameters are supported, plus:

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `selector` | string | Yes | Dot-delimited path to the value to extract (e.g. `components.gpu-operator.values.driver.version`). Empty string returns the entire hydrated recipe. |

`selector` also resolves `validation.<phase>` for the effective validation phases (`readiness`, `deployment`, `performance`, `conformance`, `scale`), and the whole-document response (empty `selector`) includes `validation`. A phase with nothing to report is omitted, so its selector returns `404 Not Found`; `validation.scale` is present only when the recipe opts in (see the `validation` notes under [POST /v1/recipe](#post-v1recipe) above).

**Response:**

- **Scalar values** (string, number, bool) are returned as plain JSON values
- **Complex values** (maps, lists) are returned as JSON objects/arrays

**Error Responses:**

- `400 Bad Request` - No criteria provided: at least one criteria dimension (`service`, `accelerator`, `intent`, `os`, `platform`, or `nodes`) must be non-zero. Returns `"no criteria provided: specify at least one of service, accelerator, intent, os, platform, nodes"`. See the [POST /v1/recipe error responses](#post-v1recipe) entry for full details.
- `400 Bad Request` - Omitting `selector` returns `INVALID_REQUEST`. An explicitly empty `selector=` remains valid and returns the entire hydrated recipe.
- `400 Bad Request` - A stated criteria dimension not honored by any applicable overlay (uncovered dimension) — same `details.uncovered` shape as described in the [POST /v1/recipe error responses](#post-v1recipe) above.
- `404 Not Found` - Selector path not found, or `requireEvidence` rejected the resolved recipe. A missing pointer is returned before selector lookup. See the [POST /v1/recipe error responses](#post-v1recipe).

**Examples:**

```shell
# Get a specific Helm value
curl -s "http://localhost:8080/v1/query?service=eks&accelerator=h100&intent=training&selector=components.gpu-operator.values.driver.version"

# Get deployment order
curl -s "http://localhost:8080/v1/query?service=eks&accelerator=h100&intent=training&selector=deploymentOrder" | jq '.'

# Get a component subtree
curl -s "http://localhost:8080/v1/query?service=eks&accelerator=h100&selector=components.gpu-operator.values.driver" | jq '.'

# Get the effective deployment validation phase
curl -s "http://localhost:8080/v1/query?service=eks&accelerator=h100&intent=training&selector=validation.deployment" | jq '.'
```

---

### POST /v1/query

Alternative to `GET /v1/query` that accepts the criteria and selector in the request body. The body is a strict envelope with a `criteria` object (the same dimensions accepted as query parameters on `GET /v1/query`), a required `selector` string, and an optional `profile`. Unknown fields are rejected.

**Content Types:**
- `application/json` - JSON format
- `application/x-yaml` - YAML format

**Request Body:**

```yaml
criteria:
  service: eks
  accelerator: h100
  intent: training
selector: "components.gpu-operator.values.driver.version"
```

**Examples:**

```shell
curl -X POST "http://localhost:8080/v1/query" \
  -H "Content-Type: application/json" \
  -d '{
    "criteria": {"service": "eks", "accelerator": "h100", "intent": "training"},
    "selector": "components.gpu-operator.values.driver.version"
  }'
```

The response format matches `GET /v1/query`: scalar values are returned as plain JSON values; maps and lists are returned as JSON objects/arrays.

**Error Responses:**

Same as `GET /v1/query` — see the [GET /v1/query error responses](#get-v1query) section above. The no-criteria and uncovered-dimension 400 cases apply. `selector` must be present on both GET and POST; omitting it is a 400. Passing it explicitly empty (`selector=` on GET, `"selector": ""` in a POST envelope) is the documented way to ask for the entire hydrated recipe.

---

### Profile and Slurm-accounting endpoints

The `v1` in the route and the `apiVersion` in a recipe document are
independent version axes. The route segment versions the HTTP contract;
`aicr.run/v1` and `aicr.run/v1beta2` are the recipe schemas, emitted from v0.22
and the only ones read from v1.0.0: `aicr.run/v1` for a default recipe and
`aicr.run/v1beta2` for a profile/configuration recipe. The superseded
`aicr.run/v1alpha2` and `aicr.run/v1alpha3`, and versionless legacy artifacts,
were retired in v1.0.0 (ADR-022 N+2). Selecting a profile or resolving a Slurm
accounting mode determines which schema track applies.

There is a single route family. `/v1/recipe`, `/v1/query`, and `/v1/bundle`
serve every composition — profiled and unprofiled alike — with one contract.
The AKS, GKE, OKE, CKS, and Mistral families are the embedded profile adopters (`gpuStack`) and
need no special routing.

**GET `/v1/recipe`.** Accepts the `/v1/recipe` criteria parameters plus
optional `profile=name=value`, `slurmAccountingMode`, and
`gkeTcpxoInterfaces`. Profile omission
applies the resolved declaration's required default. Slurm accounting accepts
`disabled`, `customer-managed`, or `aicr-provided`; omission defaults a Slurm
recipe to `disabled`. The setting is recorded at
`configuration.slurm.accounting.mode` in an `aicr.run/v1beta2` RecipeResult.
`gkeTcpxoInterfaces` carries the ordered `eth1=<network>,...,eth8=<network>`
GPU-NIC Network mapping for the `torch-distributed-tcpxo` runtime; it is
required when the resolved recipe ships that runtime (h100 GKE kubeflow
training) and is recorded at `configuration.gke.tcpxoInterfaces`.
The route rejects unknown query parameters and conflicting repeated values.

```shell
# AKS, non-default value (omit profile= for the azure-managed default):
curl "http://localhost:8080/v1/recipe?service=aks&accelerator=h100&os=ubuntu&intent=training&profile=gpuStack=operator-managed"

# Slurm with AICR-provided accounting
curl "http://localhost:8080/v1/recipe?service=eks&accelerator=h100&intent=training&os=ubuntu&platform=slurm&slurmAccountingMode=aicr-provided"

# GKE h100 kubeflow training (required TCPXO mapping):
curl "http://localhost:8080/v1/recipe?service=gke&accelerator=h100&os=cos&intent=training&platform=kubeflow&gkeTcpxoInterfaces=eth1=gpu-nic-0,eth2=gpu-nic-1,eth3=gpu-nic-2,eth4=gpu-nic-3,eth5=gpu-nic-4,eth6=gpu-nic-5,eth7=gpu-nic-6,eth8=gpu-nic-7"
```

**POST `/v1/recipe`.** Accepts a strict JSON or YAML envelope. `criteria` is
the plain criteria object, not a `RecipeCriteria` resource. Profile selection
may be supplied in the envelope, as the `profile` query parameter, or in both
places when the values agree. `slurmAccountingMode` is supplied as the same
query parameter used by GET, as is `gkeTcpxoInterfaces` (required for the GKE
h100 kubeflow training family — e.g.
`gkeTcpxoInterfaces=eth1=gpu-nic-0,...,eth8=gpu-nic-7`). Conflicting selections
are rejected:

```yaml
criteria:
  service: aks
  accelerator: h100
  intent: training
profile: gpuStack=azure-managed
```

Unknown fields, duplicate or trailing documents, malformed selections, and
selections against an unprofiled composition fail with `400
INVALID_REQUEST`. POST envelopes require `Content-Type: application/json` or
`Content-Type: application/x-yaml`; missing, aliased, or unsupported media
types are rejected.

**GET and POST `/v1/query`.** GET accepts the recipe parameters, including
`slurmAccountingMode` and `gkeTcpxoInterfaces`, plus
`selector`. POST accepts the same strict envelope with a required selector.
POST profile selection follows the same query/envelope agreement rule as
`/v1/recipe`:

```yaml
criteria:
  service: aks
  accelerator: h100
profile: gpuStack=azure-managed
selector: metadata.selectedProfile
```

**POST `/v1/bundle`.** Uses the query parameters and ZIP response documented
under [POST /v1/bundle](#post-v1bundle) below. It carries no
profile-selection field because its body is
an already-selected `RecipeResult`. It accepts `aicr.run/v1` default recipes
and strictly decodes profiled or accounting-configured `aicr.run/v1beta2`
recipes. The
request requires `Content-Type: application/json` or `Content-Type:
application/x-yaml`; missing, aliased, or unsupported media types are
rejected.

```shell
# The AKS, GKE, OKE, CKS, and Mistral families are the embedded adopters (gpuStack profiles).
# -f stops on an HTTP error so a 4xx/5xx recipe body is never staged and
# an error response is never written to bundles.zip. POSIX sh suffices:
# the commands are sequential (no pipeline), so pipefail is not needed.
set -eu
curl -fsS -o recipe.json \
  "http://localhost:8080/v1/recipe?service=aks&accelerator=h100&os=ubuntu&intent=training&profile=gpuStack=operator-managed"
curl -fsS -X POST "http://localhost:8080/v1/bundle" \
  -H "Content-Type: application/json" -d @recipe.json -o bundles.zip
```

Profile-bearing responses record `metadata.selectedProfile`; accounting-aware
responses record `configuration.slurm.accounting`. Both use recipe apiVersion
`aicr.run/v1beta2`. Their owned paths are immutable across AICR's supported
override surfaces: divergent static values, intersecting dynamic paths,
owned-component removal, and argocd-helm install-time values fail closed before
output.

A recipe resolved without an explicit profile or `slurmAccountingMode` uses
the default-track response shape. That track is `aicr.run/v1`, and from
v1.0.0 it is the only value the schema admits. Profile and
Slurm-accounting selection are available on every endpoint; no composition
needs special routing.

The AKS, GKE, OKE, CKS, and Mistral families are the embedded profile adopters (`gpuStack`). Their
compositions resolve like any other: omit `profile=` to take the declared
default, or select one explicitly. CKS has a single value, `coreweave`,
which preserves provider ownership and requires a loaded driver and enabled
device plugin when resolving from a snapshot. See
[CoreWeave H100 Setup](../integrator/cks-h100-setup.md) and
[CoreWeave RTX PRO 6000 Setup](../integrator/cks-rtx-pro-6000-setup.md).
Mistral defaults to `mistral-managed` (the provider's GPU Operator) and offers
`operator-managed` (the recipe installs it); see
[Mistral GB300 Setup](../integrator/mistral-gb300-setup.md).

```shell
# GKE: omit profile= for the gke-default default, or select
# gpuStack=bundle-installer (or gpuStack=dra) explicitly, then POST to
# /v1/bundle.
# -f stops on an HTTP error so a 4xx/5xx recipe body is never staged and
# an error response is never written to bundles.zip.
set -euo pipefail
curl -fsS -o recipe.json \
  "http://localhost:8080/v1/recipe?service=gke&accelerator=h100&os=cos&intent=training&profile=gpuStack=bundle-installer"
curl -fsS -X POST "http://localhost:8080/v1/bundle" \
  -H "Content-Type: application/json" -d @recipe.json -o bundles.zip
```

---

### POST /v1/bundle

Generate deployment bundles from a recipe.

**Query Parameters:**

| Parameter | Type | Default | Description |
|-----------|------|---------|-------------|
| `bundlers` | string | (all) | Comma-delimited list of recipe component names to bundle (e.g. `gpu-operator,network-operator`). Whitespace around names is trimmed. Components not listed are skipped as if disabled (their dependency edges are treated as satisfied externally). A name the recipe does not declare, or one that is disabled (by the recipe or a `set` `enabled=false` override), is rejected with HTTP 400. |
| `set` | string[] | | Value overrides (format: `bundler:path.to.field=value`). Repeat for multiple. The reserved prefix `deployer:` (`namePrefix`, `destinationServer`, `project`, `cascadeDelete`), e.g. `set=deployer:namePrefix=tenant-a-`, is **deprecated** in favor of the `argocd-*` parameters below. It still works, and a request that uses it gets a `Link: <…/deprecations.md#argo-cd-options-as-deployer-value-overrides>; rel="deprecation"` response header; no `Sunset` header is sent until a removal date is set. Supplying the same setting both ways, unknown `deployer:` keys, and the prefix with any deployer other than `argocd` or `argocd-helm` are rejected with HTTP 400. An override whose component is absent from the generated bundle is rejected with HTTP 400 (`INVALID_REQUEST`, "cannot take effect") rather than silently discarded; the scalar `enabled=false` spelling is exempt on a declared component. See [Overrides that cannot take effect are rejected](bundling.md#overrides-that-cannot-take-effect-are-rejected) and the CLI reference's [Argo CD Deployer Options](cli-reference.md#argo-cd-deployer-options) for full semantics. |
| `dynamic` | string[] | | Declare value paths as install-time parameters (format: `component:path.to.field`). Repeat for multiple. Supported with `deployer=helm`, `deployer=argocd-helm`, `deployer=flux`, `deployer=helmfile`, `deployer=terraform`, and `deployer=fleet`. `helm`, `helmfile`, `terraform` and Fleet's default GitRepo mode write the values to per-folder `cluster-values.yaml`; `flux` writes per-component `configmap-values.yaml`; `argocd-helm` writes the bundle's root `values.yaml`; Fleet's HelmOp mode inlines them into `helmops.yaml`. A declaration whose component is absent from the generated bundle is rejected with HTTP 400 (`INVALID_REQUEST`, "cannot take effect"); no path is exempt. A declaration on a manifest-only component is also rejected with HTTP 400, because its templates are rendered when the bundle is built. The exception is `deployer=flux`, which renders a manifest-only component at reconcile time, unless the component's `images.yaml` has `manifests` entries. Under `deployer=flux` such a declaration also fails when that `images.yaml` on the server is invalid, with HTTP 400 (`INVALID_REQUEST`) although the file is in the server's catalog. An `images.yaml` the server cannot read stops it from starting, since it reads its whole catalog then. This endpoint rejects a recipe that carries a Kustomize component whatever the parameters (see below). AICR also returns HTTP 400 if it can verify that only the chart's selected pre- or post-manifests read a dynamic path and the deployer renders them at bundle time. This check allows shared paths. If AICR cannot tell whether the chart reads a path, it accepts it and logs a warning. Certain gate- or contract-owned paths on **present** components are also rejected — driver-ownership paths, GPU allocation-policy keys, the DRA eviction paths `kubeletPlugin.nodeSelector` and `driver.manager.env` when both contract components are enabled **and** `dra-eviction-node-label` is supplied, and, where the corresponding NVSentinel gate applies on the recipe's platform and configuration, the NVSentinel remedy/consumer/runtime-class paths; see [NVSentinel on provider-installed-driver platforms](component-catalog.md#nvsentinel-on-provider-installed-driver-platforms). See [Overrides that cannot take effect are rejected](bundling.md#overrides-that-cannot-take-effect-are-rejected). |
| `system-node-selector` | string[] | | Node selectors for system components (format: `key=value`). Repeat for multiple. A key or value the Kubernetes API server would reject returns HTTP 400. |
| `system-node-toleration` | string[] | | Tolerations for system components (format: `key=value:effect`). Repeat for multiple. A toleration the Kubernetes API server would reject returns HTTP 400. |
| `accelerated-node-selector` | string[] | | Node selectors for GPU nodes (format: `key=value`). Repeat for multiple. A key or value the Kubernetes API server would reject returns HTTP 400. |
| `accelerated-node-toleration` | string[] | | Tolerations for GPU nodes (format: `key=value:effect`). Repeat for multiple. A toleration the Kubernetes API server would reject returns HTTP 400. |
| `dra-eviction-node-label` | string | _(none)_ | Opt in to DRA kubelet-plugin eviction coordination with GPU Operator driver upgrades (format: `key=value`). Unset means AICR injects nothing and the plugin needs no extra node label. When set, and both components are enabled, the bundle also carries `dra-node-labeler`, which applies the label to every node GFD reports as `nvidia.com/gpu.present=true`. The labeler is omitted when a positive `bundlers` filter leaves it out, or when `dra-node-labeler:enabled=false` is set; a `bundlers` selection that names `dra-node-labeler` without the flag or without both prerequisites is rejected with `400 INVALID_REQUEST`. Manual node labeling is required only when both prerequisites remain in the bundle and the labeler is omitted or disabled; without both, no eviction configuration is rendered at all. OpenShift recipes are not wired for the labeler (#2828). |
| `workload-gate` | string | | Taint for nodewright-operator runtime-required workload gating (format: `key=value:effect` or `key:effect`). The key must have no DNS prefix (no `/`) and be at most 53 characters. Day 2 option; same as the CLI `--workload-gate`. |
| `workload-selector` | string[] | | Label selector for nodewright-customizations to prevent eviction of running training jobs (format: `key=value`). Repeat for multiple. A key or value the Kubernetes API server would reject returns HTTP 400. |
| `nodes` | int | 0 | Estimated number of GPU nodes (0 = unset). Written to Helm value paths declared in the registry under `nodeScheduling.nodeCountPaths`. With `size-memory=true` it also selects the memory tier of controllers with a sizing table, and a `set` override that leaves a sized memory request above the selected tier's limit returns HTTP 400 (`INVALID_REQUEST`). |
| `size-memory` | bool | false | Lower the memory of controllers with a sizing table to the measured tier for the `nodes` count (with `deployer=argocd-helm`, the count becomes the default `deployer.sizing.nodeCount` instead, for upstream charts that are not vendored; vendored and local charts are sized at bundle time). Rejected without `nodes`. State the count the cluster will reach. See [Size controller memory to the cluster](bundling.md#size-controller-memory-to-the-cluster). |
| `runtime-metrics-series` | string[] | | Metric name pattern the runtime Prometheus server keeps, on top of the series the recipe's components declare. RE2, matched against the whole name as scraped. Repeat for multiple. An invalid pattern, a recipe with no runtime Prometheus server, or a `bundlers` list that leaves that server out returns HTTP 400. |
| `runtime-metrics-namespace` | string[] | | Namespace whose ServiceMonitors and PodMonitors the runtime Prometheus server loads, on top of its own namespace and the namespaces the recipe's own consumers read; a monitor in any other namespace, another component's included, needs it listed. Repeat for multiple. An invalid name, a recipe with no runtime Prometheus server, or a `bundlers` list that leaves that server out returns HTTP 400. |
| `vendor-charts` | bool | false | Pull each Helm chart into the bundle, so that the bundle deploys without reaching a chart repository. Rejected unless the server sets `AICR_ALLOW_VENDOR_CHARTS=true`. See [Vendored Charts](#vendored-charts) for private repositories, limits and errors. |
| `serial` | bool | false | Sequence components strictly one at a time in deployment order, disabling the parallel rollout of independent components. Affects `deployer=argocd`, `argocd-helm`, `flux`, `helmfile`, and `terraform` (`helm` is already serial): argocd falls back to a linear sync-wave per folder, flux chains each `HelmRelease` `dependsOn` to the previous component, helmfile chains every release via `needs:`, and terraform chains every module call via `depends_on`, into one linear apply order. An escape hatch for reproducing the pre-parallelism ordering or bisecting a rollout. |
| `split` | bool | false | Return a bundle set partitioned by registry class ([ADR-018](https://github.com/NVIDIA/aicr/blob/main/docs/design/018-class-partitioned-bundles.md)): one directory per class with enabled components (`core`, then `ops`) under a set root holding the full `recipe.yaml`, `split.yaml`, `bundle-info.yaml`, `checksums.txt` and, with `attest`, the attestation. The complete recipe is validated once before the partition is rendered. Install the classes in order and tear them down in reverse. `deployer=helm` only; rejected with `bundlers`, with a non-Helm deployer, or when the recipe is OCP, has a component without a registry entry, has a dependency from an earlier class to a later one, or disables every component of a declared class. See [Split a bundle by class](bundling.md#split-a-bundle-by-class). |
| `deployer` | string | helm | Deployment method: `helm`, `argocd`, `argocd-helm`, `flux`, `helmfile`, `terraform`, or `fleet`. With `argocd` and `argocd-helm`, components wait for the health of the ones before them, `serial` included, only under [two conditions](cli-reference.md#sync-waves-and-child-health) |
| `repo` | string | | Git repository URL for GitOps deployments (used with `deployer=argocd`, `deployer=flux`, and `deployer=fleet`, where it is written to `gitrepo.yaml` as `spec.repo`; ignored by `deployer=argocd-helm`). With any deployer, a `?` is refused with `400 INVALID_REQUEST`, and so is an `@`, except to end a plain ssh login such as `ssh://git@host/org/repo`, since either can carry a credential |
| `app-name` | string | | Parent Argo Application name (default: `aicr-stack` for `deployer=argocd-helm`, `nvidia-stack` for `deployer=argocd`), or the Fleet GitRepo name and bundle-name prefix for `deployer=fleet` (default: `aicr`). Must be a DNS-1123 subdomain. With `--deployer fleet` it must be a DNS-1123 label, and every `<app-name>-<release>` bundle name must be at most 63 characters (Fleet copies it into a label value). Required when deploying multiple non-overlapping AICR bundles to the same Argo CD namespace so the parent Applications do not collide. For `deployer=argocd-helm`, the value is the chart default and can still be overridden at install time through Helm's `--set appName=...`. Rejected with HTTP 400 on other deployers. |
| `argocd-name-prefix` | string | | Prefix prepended to every child Application name. This and the other `argocd-*` parameters apply to `deployer=argocd` and `deployer=argocd-helm` only, are rejected with HTTP 400 on other deployers, and mirror the CLI `--argocd-*` flags; see [Argo CD Deployer Options](cli-reference.md#argo-cd-deployer-options). |
| `argocd-destination-server` | string | `https://kubernetes.default.svc` | Cluster API URL child Applications deploy to. The parent stays on the Argo CD cluster. |
| `argocd-project` | string | `default` | Argo CD project for child Applications. The parent stays in `default`. |
| `argocd-cascade-delete` | bool | false | Add Argo CD's resources finalizer to the parent and every child Application. |
| `argocd-sync-retry-limit` | int | _(unset)_ | `spec.syncPolicy.retry.limit` on every child Application. Unset leaves Argo CD's auto-sync default, except where a component declares its own default (`dynamo-platform` when the recipe includes `grove`); set, it replaces those defaults. `0` disables retries. Required by the backoff parameters. |
| `argocd-sync-retry-backoff-duration` | string | _(Argo CD: `5s`)_ | Delay before the first sync retry, as a Go duration (`30s`). |
| `argocd-sync-retry-backoff-factor` | int | _(Argo CD: `2`)_ | Multiplier applied to the retry delay after each failed sync (at least `1`). |
| `argocd-sync-retry-backoff-max-duration` | string | _(Argo CD: `3m`)_ | Upper bound on the delay between sync retries, as a Go duration (`5m`); must not be less than `argocd-sync-retry-backoff-duration`. |
| `attest` | bool | false | Return a cryptographically signed bundle. When `true`, the server signs the bundle as **itself** using its operator-configured signing identity; no signing key, token, or identity is ever taken from the request. Parsed with Go `strconv.ParseBool` semantics; a present-but-unparseable value is rejected with HTTP 400. Absent or `false` returns an unsigned bundle. If the server has no signing identity configured, `attest=true` is rejected with HTTP 400 (`Server is not configured for attestation`). See [Server-Side Signing](#server-side-signing) for setup. |

**Request Body:**

The request body is the recipe (`RecipeResult`) directly. A recipe carrying a key other than `checks` under `validation.scale` is rejected with `INVALID_REQUEST`. No wrapper object is
needed. This release emits `apiVersion: aicr.run/v1` or
`aicr.run/v1beta2` and `kind: RecipeResult`, and its bundle readers accept only
those. The profile track identifies
recipes carrying `metadata.selectedProfile`, typed
`configuration.slurm.accounting`, or both; profile-bearing artifacts must use
`/v1/bundle`. New clients should preserve the version emitted by recipe
resolution.

For backward compatibility, the endpoint also accepts an artifact that omits
`kind` or carries it as an empty string after a decode/remarshal round trip. It
normalizes `kind` on ingest, stamping `kind: RecipeResult`, so the generated
bundle's `recipe.yaml` always carries the canonical `kind` and reloads through
`aicr bundle -r`, `aicr validate -r`, and the tooling that reads a bundle's
`recipe.yaml` (TestGrid publication, evidence synthesis).

Any other `kind` is rejected with a 400, including the `kind: Recipe` value this
contract published through v0.18.0, so the endpoint never emits an artifact it
would refuse to read back. This matches the `/v1/bundle` decode path, and the
CLI file loader for the same values — `aicr bundle -r` accepts a
`RecipeMetadata` file as an *overlay* to hydrate, but as a hydrated
`RecipeResult` artifact it too accepts only `RecipeResult` or an absent kind.
`apiVersion` is validated separately, as described next.

The shared artifact gate rejects any `apiVersion` outside `aicr.run/v1` and
`aicr.run/v1beta2` with a 400, on this endpoint as well as on the CLI file-load
path. An absent or empty `apiVersion` is rejected with them: that tolerance was
scoped to `RecipeResult`, which predates the field, and v1.0.0 retired it
(ADR-022 N+2). A `RecipeMetadata` overlay is a catalog document however it
arrives, so since v0.21 `aicr bundle -r` and `aicr validate -r` reject a
headerless one exactly as a `--data` catalog scan does
([#2421](https://github.com/NVIDIA/aicr/issues/2421)). v0.21 and v0.22 read the
alpha values, the target values and the empty header; generated recipes carried
alpha headers through v0.21 and the target values from v0.22 onward, so no
artifact produced by a supported binary carries a retired value. v0.22 warned
when it read one — on the CLI path, naming the file — and v1.0.0 rejects
instead. See
[Catalog and binary compatibility](../integrator/data-extension.md#catalog-and-binary-compatibility)
for the release-by-release table.

**Kustomize components are not built by the API server.** A Kustomize
component is built when the bundle is made, from a git clone of its `source` or
from a local directory, on the machine that makes the bundle. The `aicrd` image
contains no `git`, and a local `path` names a directory on the server, where
the client's kustomization is not present. A recipe that carries one (a
`componentRef` with `type: Kustomize`, or one that sets `tag` or `path`) is
rejected with HTTP 400 (`INVALID_REQUEST`) before any bundle work, and
`details.components` names the components. The check reads the recipe as
posted, so it also applies to a component that is disabled, or that the
`bundlers` or `set` parameters would leave out of the bundle. Bundle such a
recipe with `aicr bundle`, which builds on the machine that runs it. No
component in the embedded catalog is a Kustomize component, so a recipe
resolved from it is unaffected.

**The server's catalog can fail the request.** A server whose external catalog
has a URL that can carry a credential rejects every request with HTTP 400
(`INVALID_REQUEST`), and only its operator can correct that. See
[Recipe catalog](#recipe-catalog).

**The recipe's recorded catalog is compared with the server's.** A recipe
records the catalog it was resolved from in `metadata.catalog`, and the server
reads values files and manifests from its own catalog. A recipe resolved from
the embedded catalog of another `aicr` release is accepted when the server
also uses the embedded catalog. A recipe resolved by the CLI with `--data` is accepted when it records the
catalog the server serves. A recipe that records a different catalog, such as
one resolved with `--data` against a server that serves another catalog, is
**deprecated**: through v1.x it still gets its bundle, with a
`Link: <…/deprecations.md#recipes-loaded-against-a-different-catalog>; rel="deprecation"`
response header, and from v2.0.0 it is rejected with HTTP 400
(`INVALID_REQUEST`). A recipe without `metadata.catalog` is accepted. A
recipe resolved with an artifact inventory is still rejected first when its
recorded inputs differ from the server's. See
[Recipes loaded against a different catalog](deprecations.md#recipes-loaded-against-a-different-catalog).

**A second document in the body is deprecated.** An `aicr.run/v1` recipe with
a second document still gets a bundle built from its first document through
v1.x, and the response carries a
`Link: <…/deprecations.md#recipes-with-more-than-one-document>; rel="deprecation"`
header. From v2.0.0 it is rejected with HTTP 400 (`INVALID_REQUEST`). See
[Recipes with more than one document](deprecations.md#recipes-with-more-than-one-document).

**The earlier Vera Rubin names are deprecated here too.** A posted recipe
written by a release that used the earlier accelerator value, or the overlay
and manifest names built from it, still gets its bundle through v1, and the
bundle uses the current names. So does a `set` override that gives the earlier
value as the node tuning accelerator
(`nodewright-customizations:accelerator`). Either response carries a
`Link: <…/deprecations.md#earlier-vera-rubin-accelerator-value>; rel="deprecation"`
header. Use `vera-rubin-nvl72`. See
[Earlier Vera Rubin accelerator value](deprecations.md#earlier-vera-rubin-accelerator-value).

#### Vendored Charts

With `vendor-charts=true` the server pulls each chart while it makes the bundle,
and lists the charts it pulled in the bundle's `provenance.yaml`. A vendored
bundle keeps installing a chart version after its publisher withdraws it. See
[Vendoring Charts for Air-Gap](cli-reference.md#vendoring-charts-for-air-gap)
for that tradeoff and for how a chart is checked against its pinned digest.

The server's operator controls what it can pull:

- **HTTPS repositories.** The server logs in only to the one host that
  `AICR_HELM_REPOSITORY_HOST` names, with `HELM_REPOSITORY_USERNAME` and
  `HELM_REPOSITORY_PASSWORD`. A request cannot supply a credential.
- **OCI registries.** The server uses its own docker config
  (`~/.docker/config.json` or `$DOCKER_CONFIG`).
- **Limits.** A repository host that resolves to a loopback, link-local, private
  or cloud metadata address is refused, and so is a chart archive over 64 MiB.

See [Environment Variables](../integrator/kubernetes-deployment.md#environment-variables)
for how to set these up, and
[Network Egress from the Vendor-Charts Path](../integrator/kubernetes-deployment.md#network-egress-from-the-vendor-charts-path)
for the risks that remain.

A chart that cannot be vendored fails the whole request. [Error Codes](#error-codes)
gives the HTTP status of each code.

| Cause | Code |
|-------|------|
| The server does not allow `vendor-charts`, or a limit above refuses the chart | `INVALID_REQUEST` |
| The repository, chart or version does not exist | `NOT_FOUND` |
| The repository needs a login, or refuses the one the server sent | `UNAUTHORIZED` |
| The archive differs from its pinned digest | `CONFLICT` |
| The repository refuses the index request for any other reason | `INVALID_REQUEST` |
| The repository is failing, limiting requests or unreachable, or the server has no `helm` binary | `SERVICE_UNAVAILABLE` |
| The pull runs out of time | `TIMEOUT` |
| `helm` fails for any other reason | `INTERNAL` |

#### Components

These are the recipe **components** in [`recipes/registry.yaml`](https://github.com/NVIDIA/aicr/blob/main/recipes/registry.yaml) — the names the `bundlers` query parameter accepts (a request may only name components the recipe declares). The registry is the authoritative source — see the [component catalog](component-catalog.md) for detailed descriptions, pinned versions, and per-component caveats.

| Component | Description |
|-----------|-------------|
| `agentgateway` | Kubernetes Gateway API implementation for AI/ML inference (InferencePool routing) |
| `agentgateway-crds` | Kubernetes Gateway API CRDs for AI/ML inference (Gateway API + Inference Extension) |
| `aws-ebs-csi-driver` | Amazon EBS CSI driver (EKS) |
| `aws-efa` | AWS Elastic Fabric Adapter device plugin (EKS) |
| `cert-manager` | TLS certificate management |
| `cert-manager-ocp` | cert-manager variant for OpenShift (OCP) |
| `cert-manager-ocp-olm` | cert-manager for OpenShift via Operator Lifecycle Manager (OLM) |
| `dra-node-labeler` | Applies the DRA eviction node label to GPU nodes; bundled only when `dra-eviction-node-label` is set |
| `dranet` | DRA network driver for the ConnectX-9 RDMA fabric (Vera Rubin NVL72 RKE2) |
| `dynamo-platform` | NVIDIA Dynamo inference serving platform |
| `gatekeeper` | OPA Gatekeeper policy controller |
| `gateway-api-crds` | Gateway API + Inference Extension CRDs for a non-agentgateway inference gateway (no shipped recipe enables it) |
| `gcp-driver-installer` | Google cos-gpu-installer DaemonSet; renders only under `gpuStack=bundle-installer` and `gpuStack=dra` (GKE) |
| `gke-gb200-rdma` | NCCL gIB (GPUDirect-RDMA over RoCE) plugin installer for GB200 (GKE) |
| `gke-nccl-tcpxo` | NCCL TCPXO network plugin for optimized collective communication (GKE) |
| `gpu-operator` | NVIDIA GPU Operator — driver and runtime lifecycle |
| `gpu-operator-ocp` | GPU Operator variant for OpenShift (OCP) |
| `gpu-operator-ocp-olm` | GPU Operator for OpenShift via Operator Lifecycle Manager (OLM) |
| `grove` | Dynamo pod lifecycle management |
| `k8s-aibom` | Optional runtime AI workload inventory — namespace-scoped CycloneDX ML-BOM resources |
| `k8s-ephemeral-storage-metrics` | Ephemeral storage usage metrics |
| `k8s-nim-operator` | NVIDIA NIM Operator for inference microservice deployments |
| `k8s-nim-operator-ocp` | NIM Operator variant for OpenShift (OCP) |
| `kai-scheduler` | DRA-aware gang scheduler with topology-aware placement |
| `knative-operator` | Knative Operator, which installs Knative Serving from `knative-serving` (not installed by default) |
| `knative-serving` | Knative Serving with the Kourier ingress — request-driven model serving with scale to zero (not installed by default) |
| `kube-prometheus-stack` | Prometheus operator and the Prometheus that serves runtime PromQL queries |
| `kubeflow-trainer` | Kubeflow Trainer v2 for distributed training |
| `kubeflow-training-operator` | Kubeflow Training Operator v1 (`kubeflow.org/v1` jobs) for the Run:ai training leaves |
| `kueue` | Kubernetes-native job queuing for batch and AI workloads |
| `lws` | LeaderWorkerSet — leader/worker pod groups for multi-node inference serving (not installed by default) |
| `mariadb-operator` | Official MariaDB Operator; installed only for AICR-provided Slurm accounting |
| `mariadb-operator-crds` | Official MariaDB Operator CRDs; installed only for AICR-provided Slurm accounting |
| `mpi-operator` | Kubeflow MPI Operator v2 (`kubeflow.org/v2beta1` MPIJob) for the Run:ai training leaves |
| `network-operator` | NVIDIA Network Operator — RDMA, SR-IOV, host networking |
| `network-operator-ocp` | Network Operator variant for OpenShift (OCP) |
| `network-operator-ocp-olm` | Network Operator for OpenShift via Operator Lifecycle Manager (OLM) |
| `nfd` | Node Feature Discovery — labels nodes with hardware features; publishes per-node `NodeResourceTopology` CRDs on production GPU recipes |
| `nfd-ocp` | Node Feature Discovery variant for OpenShift (OCP) |
| `nfd-ocp-olm` | Node Feature Discovery for OpenShift via Operator Lifecycle Manager (OLM) |
| `nktp` | NKTP telemetry pipeline: OpenTelemetry collectors for metrics, logs, events, and traces, with an evaluation backend |
| `node-problem-detector` | Publishes node-level faults as Node Conditions for NVSentinel (opt-in) |
| `nodewright-customizations` | Environment-specific node tuning profiles |
| `nodewright-operator` | OS-level node tuning and kernel configuration |
| `nvcre` | NVIDIA Cluster Readiness Engine — GPU cluster burn-in certification (not installed by default) |
| `nvidia-dra-driver-gpu` | Dynamic Resource Allocation driver for GPUs |
| `nvidia-dra-driver-gpu-ocp` | DRA GPU driver variant for OpenShift (OCP) |
| `nvsentinel` | GPU health monitoring; remediation components off by default |
| `nvsentinel-mongodb` | NVSentinel health-event datastore (Percona Server for MongoDB replica set); added only by the NVSentinel remediation step mixins |
| `prometheus-adapter` | Custom metrics for HPA scaling |
| `prometheus-adapter-ocp` | Prometheus Adapter variant for OpenShift (OCP) |
| `prometheus-operator-crds` | CRDs for the prometheus-operator (`Alertmanager`, `Prometheus`, `ServiceMonitor`, etc.) |
| `psmdb-operator` | Percona Operator for MongoDB, reconciling `nvsentinel-mongodb`; added only by the NVSentinel remediation step mixins |
| `rdma-modules` | NodeWright package that loads the in-tree RDMA ULP kernel modules (NVKE GB200 training overlay and its Kubeflow variant) |
| `runai-cluster` | NVIDIA Run:ai cluster side (operator, KAI Scheduler, Karta, agent) registering with a Run:ai control plane you run (`platform=runai` leaves, Preview) |
| `slinky-drainer` | NVSentinel slinky-drainer plugin; drains quarantined Slurm nodes through Slurm by reconciling `DrainRequest`s (opt-in `nvsentinel-slinky-drainer` mixin) |
| `slinky-drainer-crds` | `drainrequests.nvsentinel.nvidia.com` CRD required by `node-drainer` and `slinky-drainer` (opt-in `nvsentinel-slinky-drainer` mixin) |
| `slinky-slurm` | Slinky-managed Slurm cluster instance (Controller, LoginSet, NodeSet, RestApi); reconciled by `slinky-slurm-operator` |
| `slinky-slurm-operator` | SchedMD Slinky Slurm operator and admission webhook |
| `slinky-slurm-operator-crds` | CRDs for the SchedMD Slinky Slurm operator (`slinky.slurm.net`) |
| `slinky-topograph` | Generates Slurm `topology.conf` from cloud topology APIs for topology-aware Slinky placement |
| `slurm-accounting-mariadb` | Installation-managed MariaDB instance and Secret generation contract for Slurm accounting; installed only for AICR-provided Slurm accounting |
| `snapshot` | Snapshot, GPU checkpoint/restore for fast replica startup (not installed by default; added by the opt-in `dynamo-snapshot` mixin) |
| `sriov-ib-networks` | Per-rail SR-IOV networks for the Network Operator: InfiniBand on GB200, RoCE on Vera Rubin NVL72 (NVKE GB200 and Vera Rubin NVL72 training overlays and their Kubeflow variants) |
| `topograph` | Kubernetes-scoped Topograph; writes network-topology node labels for topology-aware Kueue scheduling (`platform=kueue` leaves) |
| `workload-map` | Opt-in workload status and Pod attribution metrics exporter |

**Examples:**

> **Note:** The POST body must be a **fully-hydrated** `RecipeResult` — the
> server adopts the body as-is and does **not** hydrate registry defaults, so a
> hand-authored partial body (missing `namespace`, `valuesFile`, `overrides`,
> `dependencyRefs`) yields empty values and namespaces in the generated bundle.
> Obtain a complete body from `aicr recipe ... --format json --output -` (the
> CLI defaults to YAML, but `POST /v1/bundle` JSON-decodes its body) or `GET /v1/recipe`
> and pass it unchanged. The inline bodies below are **elided** for brevity (only
> a few component fields shown) — use a generated `RecipeResult`, not these
> literals.
>
> To bundle a subset of the recipe's components, use the `bundlers` query
> parameter (e.g. `?bundlers=gpu-operator,network-operator`) rather than
> hand-trimming `componentRefs` — trimming the body silently drops required
> dependencies and breaks deployers like Helmfile on dangling
> `dependencyRefs`. The filter prunes those edges safely (a filtered-out
> dependency is assumed satisfied externally) and rejects unknown or disabled
> component names with HTTP 400.
> Slurm accounting adds required-component checks: customer-managed mode
> requires `slinky-slurm`, while AICR-provided mode also requires
> `mariadb-operator-crds`, `mariadb-operator`, and
> `slurm-accounting-mariadb`. A `bundlers` filter that omits any required
> component is rejected with HTTP 400; required components are not
> automatically added to the selection.
>
> Enabled Helm refs must reference a deployable primary, which is an external
> chart or local primary `manifestFiles`. An external chart needs a `source`
> repository and an effective `version`. An empty or whitespace-only version, or
> a bare `v`, is rejected. The chart name falls back to the component name when
> `chart` is unset, but a `chart` without a `source` is rejected. `chart`,
> `source`, and `version` values carrying surrounding whitespace are rejected,
> since deployers consume them verbatim. On an enabled or disabled ref, a `source` or `chart` that holds a
> `?`, or an `@` that can carry a credential, is rejected and not quoted.
> Incoherent refs are rejected with HTTP 400 naming the component. An
> enabled ref whose `archiveDigest` differs from its registry entry's
> `helm.defaultDigest` for the same chart pin is rejected with HTTP 409.
> Component ref names must also be unique within a recipe (enabled or
> disabled refs) when non-empty. A duplicate non-empty name is rejected
> with HTTP 400 naming the conflicting positions. Refs with an empty
> name are exempt from the uniqueness check.

```shell
# Basic: pipe recipe to bundle
curl -s "http://localhost:8080/v1/recipe?accelerator=h100&service=eks" | \
  curl -X POST "http://localhost:8080/v1/bundle" \
    -H "Content-Type: application/json" -d @- -o bundles.zip

# Advanced: with value overrides and Argo CD deployer
curl -s "http://localhost:8080/v1/recipe?accelerator=h100&service=eks" | \
  curl -X POST "http://localhost:8080/v1/bundle?deployer=argocd&repo=https://github.com/my-org/my-gitops-repo.git&set=gpuoperator:gds.enabled=true" \
    -H "Content-Type: application/json" -d @- -o bundles.zip

# With node scheduling for system and GPU nodes
# (recipe.json must be a fully-hydrated RecipeResult, e.g. from GET /v1/recipe)
curl -X POST "http://localhost:8080/v1/bundle?system-node-selector=nodeGroup=system&system-node-toleration=dedicated=system:NoSchedule&accelerated-node-selector=nvidia.com/gpu.present=true&accelerated-node-toleration=nvidia.com/gpu=present:NoSchedule" \
  -H "Content-Type: application/json" \
  -d @recipe.json \
  -o bundles.zip

# Override the shared DRA eviction label when bundling DRA with GPU Operator
curl -X POST "http://localhost:8080/v1/bundle?dra-eviction-node-label=example.com%2Fdra-ready%3Denabled" \
  -H "Content-Type: application/json" \
  -d @recipe.json \
  -o bundles.zip

# Generate bundles from a saved (fully-hydrated) recipe
curl -X POST "http://localhost:8080/v1/bundle" \
  -H "Content-Type: application/json" \
  -d @recipe.json \
  -o bundles.zip

# Elided literal body (NOT complete — use a generated RecipeResult instead)
curl -X POST "http://localhost:8080/v1/bundle" \
  -H "Content-Type: application/json" \
  -d '{
    "apiVersion": "aicr.run/v1",
    "kind": "RecipeResult",
    "componentRefs": [
      {"name": "gpu-operator", "type": "Helm", "chart": "gpu-operator", "source": "https://helm.ngc.nvidia.com/nvidia", "version": "v26.7.3", "namespace": "gpu-operator", "valuesFile": "components/gpu-operator/values.yaml"},
      {"name": "network-operator", "type": "Helm", "chart": "network-operator", "source": "https://helm.ngc.nvidia.com/nvidia", "version": "26.4.1", "namespace": "nvidia-network-operator", "valuesFile": "components/network-operator/values.yaml"}
    ],
    "deploymentOrder": ["gpu-operator", "network-operator"]
  }' \
  -o bundles.zip
```

The chart versions in the literal body are illustrative; take real ones from
`aicr recipe` output or `recipes/registry.yaml`.

**Response Headers:**

| Header | Description | Example |
|--------|-------------|---------|
| `Content-Type` | Always `application/zip` | `application/zip` |
| `Content-Disposition` | Download filename | `attachment; filename="bundles.zip"` |
| `X-Bundle-Files` | Number of verified regular files streamed into the archive | `10` |
| `X-Bundle-Size` | Aggregate uncompressed bytes of those verified regular files | `45678` |
| `X-Bundle-Duration` | Generation time | `1.234s` |

Before writing the response, the server stages a private, revalidated
closed-world inventory. The ZIP contains only the inventory-derived
directories and regular files, including `recipe.yaml` when present;
unverified entries are rejected rather than archived. `X-Bundle-Files` and
`X-Bundle-Size` are derived from that same frozen inventory.

#### Bundle Structure

```text
bundles.zip
├── deploy.sh                    # root automation script (executable)
├── README.md                    # root deployment guide
├── bundle-info.yaml             # deployer and generation metadata
├── checksums.txt                # SHA256 for every regular payload file in the archive
├── recipe.yaml                  # canonical post-resolution recipe (helm deployer)
├── 001-<component>/             # per-component folder (NNN-prefixed)
│   ├── install.sh               # component install script
│   ├── values.yaml              # static Helm values
│   ├── cluster-values.yaml      # per-cluster dynamic values
│   └── upstream.env             # CHART/REPO/VERSION (upstream-helm only)
└── 002-<component>/
    ├── install.sh
    ├── values.yaml
    └── cluster-values.yaml
```

Checksums are root-level only; component folders carry `install.sh` at their
root (no `scripts/` subdirectory), and no `uninstall.sh`/`undeploy.sh` is
generated. After extraction, `aicr verify .` performs full closed-world
verification: every manifest digest must match and every additional file or
directory, symlink, or other non-regular object is rejected, except the exact
allowed inventory metadata paths.

#### Server-Side Signing

Pass `?attest=true` to `POST /v1/bundle` to receive a cryptographically signed
bundle. The server signs the bundle as **itself** using an operator-configured
signing identity. This is the trust boundary: no signing key, token, or identity
is ever taken from the request, so any client that can reach the endpoint gets
bundles signed under the server's identity, never its own.

A signed bundle additionally carries, inside the returned zip:

```text
attestation/bundle-attestation.sigstore.json   # signature over the bundle
attestation/aicr-attestation.sigstore.json     # aicrd tool-provenance attestation
```

`attest=true` requires a configured signing identity. If none is configured the
request is rejected with HTTP 400 (`Server is not configured for attestation`).
An unparseable `attest` value is also HTTP 400. Absent or `false` returns an
unsigned bundle, as before.

The server supports two mutually exclusive signing modes, selected by
environment variables at startup. The configuration is validated fail-fast: a
malformed or ambiguous setting stops the server from starting.

**Mode A: KMS key.** Set `AICR_SIGNING_KEY` to a cosign KMS URI. The bundle is
signed with a long-lived key held in the KMS; no OIDC identity is involved.

**Mode B: keyless against a private Sigstore.** Set `AICR_FULCIO_URL` to a
private Fulcio CA plus a token source. The server obtains a short-lived signing
certificate from Fulcio using its own OIDC identity. Operator setup for Mode B:

- Run a private Fulcio that trusts the cluster's ServiceAccount token issuer.
- Mount a projected ServiceAccount token with audience `sigstore` into the aicrd
  pod, and point `AICR_IDENTITY_TOKEN_FILE` at it. The token is read fresh for
  every signed request because ServiceAccount tokens rotate.
- Alternatively, when aicrd itself runs inside GitHub Actions, its ambient OIDC
  environment is used as the token source.

| Variable | Mode | Purpose |
|----------|------|---------|
| `AICR_SIGNING_KEY` | A | cosign KMS URI (`awskms://`, `gcpkms://`, `azurekms://`, `hashivault://`). Its presence selects Mode A. |
| `AICR_FULCIO_URL` | B | Private Fulcio CA endpoint. Its presence (with a token source) selects Mode B. |
| `AICR_IDENTITY_TOKEN_FILE` | B | Path to the server's OIDC token (projected ServiceAccount token, audience `sigstore`). Read fresh per request. |
| `AICR_REKOR_URL` | A, B | Rekor transparency-log endpoint override. |
| `AICR_SIGNING_CONFIG_PATH` | A, B | Sigstore SigningConfig JSON for Rekor v2 targeting. |
| `AICR_TLOG_UPLOAD` | A | Set `false` to skip the Rekor upload for air-gapped KMS signing. KMS-only; keyless always uploads. |
| `AICR_BINARY_ATTESTATION_FILE` | A, B | Absolute path to the aicrd binary attestation. Unset defaults to the conventional `<executable>-attestation.sigstore.json` next to the running binary. Set it when the attestation ships elsewhere in the image, e.g. a ko build stages assets under `KO_DATA_PATH` (`/var/run/ko/aicrd-attestation.sigstore.json`) rather than next to the binary. |
| `AICR_BINARY_ATTESTATION_IDENTITY_REGEXP` | A, B | Certificate-identity pattern the server pins its own binary attestation to. Unset uses the release-workflow default (`on-tag.yaml`). A custom value MUST begin with `https://github.com/NVIDIA/aicr/` (leading `^` allowed) and must not use top-level alternation, so it stays confined to the `NVIDIA/aicr` repository; it retargets which `NVIDIA/aicr` workflow attested the binary (e.g. an e2e workflow), not the org, and a value that is not so pinned fails startup. Mirrors the CLI's `--certificate-identity-regexp`. |

Setting both `AICR_SIGNING_KEY` and the keyless variables is ambiguous and the
server refuses to start.

Server signing also requires the aicrd **binary attestation**
(`aicrd-attestation.sigstore.json`, issued under the identity of the AICR
release workflow in `NVIDIA/aicr` and bound to the aicrd binary digest) to be
shipped inside the container image. The server verifies it once at startup and embeds it as tool provenance
(`attestation/aicr-attestation.sigstore.json`) in every signed bundle. If
signing is enabled but that attestation is missing or invalid, the server fails
to start. Producing that attestation in the CI/release pipeline is a separate
dependency, tracked outside this feature.

By default the server discovers that attestation next to its own executable. Set
`AICR_BINARY_ATTESTATION_FILE` to point at an explicit path when the image stages
it elsewhere: a ko-built image places assets under `KO_DATA_PATH`
(`/var/run/ko/aicrd-attestation.sigstore.json`), not next to the binary. Only the
attestation file path changes; it is still verified against the aicrd binary's
own digest.

---

### GET /health

Service health check (liveness probe).

```shell
curl "http://localhost:8080/health"
```

**Response:**
```json
{
  "status": "healthy",
  "timestamp": "2026-01-11T10:30:00Z"
}
```

---

### GET /ready

Service readiness check (readiness probe).

```shell
curl "http://localhost:8080/ready"
```

**Response:**
```json
{
  "status": "ready",
  "timestamp": "2026-01-11T10:30:00Z"
}
```

---

### GET and HEAD /metrics

Prometheus metrics endpoint. `HEAD` returns the same headers with no body;
every other method is rejected with `405` and an `Allow: GET, HEAD` header.

```shell
curl "http://localhost:8080/metrics"
```

**Key Metrics:**

| Metric | Type | Description |
|--------|------|-------------|
| `aicr_http_requests_total` | counter | Total HTTP requests by method, path, status |
| `aicr_http_request_duration_seconds` | histogram | Request latency distribution |
| `aicr_http_requests_in_flight` | gauge | Current concurrent requests |
| `aicr_rate_limit_rejects_total` | counter | Rate limit rejections |

## Complete Workflow Example

Fetch a recipe and generate bundles in one workflow:

```shell
#!/bin/bash

# Step 1: Get recipe for H100 on EKS for training
echo "Fetching recipe..."
curl -s "http://localhost:8080/v1/recipe?accelerator=h100&service=eks&intent=training" \
  -o recipe.json

# Display recipe summary
echo "Recipe components:"
jq -r '.componentRefs[] | "  - \(.name): \(.version)"' recipe.json

# Step 2: Generate bundles from recipe (pipe directly)
# recipe.json is the fully-hydrated RecipeResult fetched in Step 1.
echo "Generating bundles..."
curl -s -X POST "http://localhost:8080/v1/bundle" \
  -H "Content-Type: application/json" \
  -d @recipe.json \
  -o bundles.zip

# Alternative: one-liner without intermediate file
# curl -s "http://localhost:8080/v1/recipe?accelerator=h100&service=eks" | \
#   curl -X POST "http://localhost:8080/v1/bundle" \
#     -H "Content-Type: application/json" -d @- -o bundles.zip

# Step 3: Extract and verify
echo "Extracting bundles..."
unzip -q bundles.zip -d ./deployment

# Verify the complete inventory (checksums.txt is at the bundle root)
echo "Verifying bundle inventory..."
cd deployment
aicr verify .

# Step 4: Deploy (example)
echo "Bundle ready for deployment:"
ls -la
```

## Error Handling

### Error Response Format

```json
{
  "code": "ERROR_CODE",
  "message": "Human-readable error description",
  "details": { ... },
  "requestId": "550e8400-e29b-41d4-a716-446655440000",
  "timestamp": "2026-01-11T10:30:00Z",
  "retryable": true
}
```

### Error Codes

| Code | HTTP Status | Description | Retryable |
|------|-------------|-------------|-----------|
| `INVALID_REQUEST` | 400 | Invalid query parameters, request body, or disallowed criteria value | No |
| `UNAUTHORIZED` | 401 | Authentication or authorization failure | No |
| `NOT_FOUND` | 404 | Selector path not found in the resolved configuration | No |
| `METHOD_NOT_ALLOWED` | 405 | Wrong HTTP method | No |
| `CONFLICT` | 409 | Resource state conflict (e.g., already exists or version mismatch) | No |
| `CANCELED` | 408 | The operation was aborted before completion (CLI-originated; not expected from the HTTP API) | No |
| `RATE_LIMIT_EXCEEDED` | 429 | Too many requests | Yes |
| `INTERNAL` | 500 | Server error | Yes |
| `SERVICE_UNAVAILABLE` | 503 | Server temporarily unavailable | Yes |
| `TIMEOUT` | 504 | Operation exceeded its time limit | Yes |

> `INVALID_REQUEST` is not always `400`: `POST /v1/query` and `POST /v1/recipe`
> return it with HTTP **413 Request Entity Too Large** when the request body
> exceeds the server's body-size limit (`MaxRecipePOSTBytes`), and `POST /v1/bundle`
> does the same above `MaxBundlePOSTBytes`.

### Handling Rate Limits

```shell
# Check rate limit headers. HEAD resolves the recipe exactly as GET does and
# returns the same headers without the body -- it is not a cheap probe.
curl -I "http://localhost:8080/v1/recipe?accelerator=h100"

# Response headers:
# X-RateLimit-Limit: 100
# X-RateLimit-Remaining: 95
# X-RateLimit-Reset: 1736589000
```

When rate limited (HTTP 429), use the `Retry-After` header:

```shell
# Retry with backoff
response=$(curl -s -w "%{http_code}" "http://localhost:8080/v1/recipe?accelerator=h100")
if [ "${response: -3}" = "429" ]; then
  # HTTP headers end in CRLF, so strip the carriage return before sleep reads
  # the value.
  retry_after=$(curl -sI "http://localhost:8080/v1/recipe?accelerator=h100" | grep -i "Retry-After" | awk '{print $2}' | tr -d '\r')
  echo "Rate limited. Retrying after ${retry_after}s..."
  sleep "$retry_after"
fi
```

## Rate Limiting

- **Limit**: 100 requests per second (a single process-global token bucket shared across all clients, not per-IP)
- **Burst**: 200 requests
- **Headers**: `X-RateLimit-Limit`, `X-RateLimit-Remaining`, `X-RateLimit-Reset`
- **429 Response**: Includes `Retry-After` header

## Recipe Catalog

Each server serves one catalog, selected when it starts. By default it is the
catalog embedded in the `aicrd` binary. Two environment variables select
another one, as the CLI's `--data` and `--external-only` flags do:

| Variable | Effect |
|----------|--------|
| `AICR_DATA_DIR` | Layer this catalog directory on the embedded catalog. Unset or empty serves the embedded catalog. |
| `AICR_EXTERNAL_ONLY` | When true, serve `AICR_DATA_DIR` alone, without the embedded catalog. Parsed as a Go boolean (`true`, `1`, `false`, `0`, and so on). |

The server reads the directory once, at startup, and serves those bytes for its
lifetime: edits made to the directory afterwards are not served. A recipe it
resolves is the recipe `aicr recipe` resolves with the same `--data` and
`--external-only`. The criteria parameters accept the values the catalog's
overlays define, as well as the built-in values listed for each endpoint.

**Mount the catalog as a directory of regular files.** An image layer, an
`emptyDir` that an init container fills, or a persistent volume all work. A
ConfigMap or Secret volume does not: Kubernetes builds those from symbolic
links, which the server rejects.

**A bundle carries the whole catalog.** `/v1/bundle` copies every file of the
external catalog into the bundle's `data/` directory, not only the files the
requested recipe reads. A criteria allowlist limits which recipes a client can
request, not what a bundle contains, so mount only a directory you are willing
to distribute to every client that can request a bundle.

Every `/v1/bundle` request fails with `INVALID_REQUEST` while the catalog has a
chart repository, chart or Kustomize source URL that can carry a credential,
even on a component the recipe does not use. The error names the catalog file,
the field and the component, and only the server's operator can correct it. If a
recipe that startup builds uses the component, the server does not start. If
none does, it starts, logs a warning with the same error, and `/v1/recipe` still
works. A secret anywhere else in the catalog, such as in a values file, is not
detected and reaches every client. See
[Deprecations](deprecations.md#credentials-in-urls-of-a-catalog-copied-into-a-bundle).

**The server refuses to start on a catalog it cannot serve.** Startup fails
when:

- `AICR_EXTERNAL_ONLY` is not a boolean, or is true without `AICR_DATA_DIR`;
- the directory cannot be captured: it holds more files or bytes than the
  catalog limits allow, a file that is not a regular file, a file the server
  may not read, or more than it can read in time, or it is an external-only
  catalog on a case-insensitive filesystem without an active artifact
  inventory (see [Data extension](../integrator/data-extension.md)). The
  error names the reason;
- the catalog does not load, for example a malformed overlay;
- the recipe an overlay resolves to for its own criteria, or the base recipe a
  request that names no overlay criteria resolves to (`GET /v1/recipe?nodes=1`;
  a request with no parameters at all is rejected), does not build, for
  example because its default profile reads a values file that is missing or
  does not parse. Every missing values file and manifest is then reported as
  well, since a failed build does not show which of them it would read;
- a file its recipes read is missing: a values file or manifest that one of
  those recipes reads, the values file of a component one of them keeps
  disabled (a query hydrates it), or a component's health check; or
- an `AICR_ALLOWED_*` allowlist names a value that is neither built in nor
  defined by the catalog (with `AICR_CRITERIA_STRICT=1`, also one only the
  catalog defines). Startup does not check that the catalog has a recipe for
  an allowed value: a request for one it has none for fails with
  `INVALID_REQUEST`.

The error names each missing file and each recipe that does not build. The
check follows `aicr recipe validate --data <dir>`, except that it also fails on
a disabled component's missing values file, which catalog validation reports
as `info` because bundling does not read it. Other missing references,
such as an upgrade record or a file that only an overlay without criteria
names, are logged as warnings.

**What startup does not check.** It verifies that the files recipes read
exist and that each overlay's own recipe, and the base recipe, builds. It does not render
components or parse every values file: a values file is parsed at startup
only when a default profile reads it. A values file or manifest that is
present but malformed, or a recipe resolved for other criteria or another
profile value, fails on the request that reads it, as it would fail
`aicr bundle`.

**Responses name the catalog.** Every response the `/v1/recipe`,
`/v1/query`, and `/v1/bundle` handlers write, errors included, carries two
headers. A request rejected before it reaches the handler, such as a
rate-limited `429`, carries neither.

| Header | Value |
|--------|-------|
| `X-Catalog-Mode` | `embedded`, `layered` (`AICR_DATA_DIR` on the embedded catalog), or `standalone` (`AICR_EXTERNAL_ONLY`) |
| `X-Catalog-Digest` | The catalog's content digest, `sha256:<hex>` |

They match the `metadata.catalog` a resolved recipe records.

## Criteria Allowlists

The API server can be configured to restrict which criteria values are allowed. This enables operators to limit the API to specific accelerators, services, intents, or OS types.

### Configuration

Allowlists are configured via environment variables when starting the server:

| Environment Variable | Description | Example |
|---------------------|-------------|---------|
| `AICR_ALLOWED_ACCELERATORS` | Comma-separated list of allowed GPU types | `h100,l40` |
| `AICR_ALLOWED_SERVICES` | Comma-separated list of allowed K8s services | `eks,gke` |
| `AICR_ALLOWED_INTENTS` | Comma-separated list of allowed workload intents | `training` |
| `AICR_ALLOWED_OS` | Comma-separated list of allowed OS types | `ubuntu,rhel` |

**Behavior:**
- If an environment variable is **not set**, all values for that criteria are allowed
- If an environment variable is **set**, only the specified values are permitted
- The `any` value is always allowed regardless of allowlist configuration
- Allowlists apply to `/v1/recipe`, `/v1/query`, and `/v1/bundle`
- Values are checked against the catalog the server serves, so an allowlist
  can name a value only that catalog defines. By default, a value that is
  neither built in nor defined by the catalog stops the server from starting;
  with `AICR_CRITERIA_STRICT=1`, so does a value only the catalog defines. A
  built-in value the catalog has no recipe for still starts, and its requests
  fail with `INVALID_REQUEST`

### Example Configuration

```shell
# Start server allowing only H100 and L40 GPUs on EKS
docker run -p 8080:8080 \
  -e AICR_ALLOWED_ACCELERATORS=h100,l40 \
  -e AICR_ALLOWED_SERVICES=eks \
  ghcr.io/nvidia/aicrd:latest
```

### Error Response

When a disallowed criteria value is requested:

```shell
curl "http://localhost:8080/v1/recipe?accelerator=gb200&service=eks"
```

**Response** (HTTP 400):
```json
{
  "code": "INVALID_REQUEST",
  "message": "accelerator type not allowed",
  "details": {
    "requested": "gb200",
    "allowed": ["h100", "l40"]
  },
  "requestId": "550e8400-e29b-41d4-a716-446655440000",
  "timestamp": "2026-01-27T10:30:00Z",
  "retryable": false
}
```

### CLI Behavior

The CLI (`aicr`) is **not affected** by allowlists. Allowlists only apply to the API server, allowing operators to restrict API access while maintaining full CLI functionality for administrative tasks.

## Programming Language Examples

### Python

```python
import requests
import zipfile
import io

BASE_URL = "http://localhost:8080"

# Get recipe
params = {
    "accelerator": "h100",
    "service": "eks",
    "intent": "training",
    "os": "ubuntu"
}

resp = requests.get(f"{BASE_URL}/v1/recipe", params=params)
resp.raise_for_status()
recipe = resp.json()

print(f"Recipe has {len(recipe['componentRefs'])} components")

# Generate bundles — the (fully-hydrated) recipe is the request body.
resp = requests.post(
    f"{BASE_URL}/v1/bundle",
    json=recipe,
)
resp.raise_for_status()

# Extract zip
with zipfile.ZipFile(io.BytesIO(resp.content)) as zf:
    zf.extractall("./deployment")
    print(f"Extracted {len(zf.namelist())} files")
```

### Go

```go
package main

import (
    "encoding/json"
    "fmt"
    "io"
    "net/http"
    "net/url"
    "os"
)

func main() {
    baseURL := "http://localhost:8080"

    // Get recipe
    params := url.Values{}
    params.Add("accelerator", "h100")
    params.Add("service", "eks")
    
    resp, err := http.Get(baseURL + "/v1/recipe?" + params.Encode())
    if err != nil {
        panic(err)
    }
    defer resp.Body.Close()

    var recipe map[string]interface{}
    json.NewDecoder(resp.Body).Decode(&recipe)
    
    fmt.Printf("Got recipe with %d components\n", 
        len(recipe["componentRefs"].([]interface{})))
}
```

### JavaScript/Node.js

```javascript
const BASE_URL = "http://localhost:8080";

async function main() {
    // Get recipe
    const params = new URLSearchParams({
        accelerator: "h100",
        service: "eks",
        intent: "training"
    });
    
    const recipeResp = await fetch(`${BASE_URL}/v1/recipe?${params}`);
    const recipe = await recipeResp.json();
    
    console.log(`Recipe has ${recipe.componentRefs.length} components`);
    
    // Generate bundles — the (fully-hydrated) recipe is the request body.
    const bundleResp = await fetch(`${BASE_URL}/v1/bundle`, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(recipe),
    });
    
    // Save zip
    const buffer = await bundleResp.arrayBuffer();
    require("fs").writeFileSync("bundles.zip", Buffer.from(buffer));
    console.log("Bundles saved to bundles.zip");
}

main();
```

### Shell Script (Batch Processing)

```bash
#!/bin/bash
# Generate recipes for multiple environments

# /v1/recipe accepts every family, profiled and unprofiled alike.
environments=(
  "os=ubuntu&accelerator=h100&service=eks"
  "os=cos&accelerator=h100&service=gke"
  "os=ubuntu&accelerator=h100&service=aks"
)

for env in "${environments[@]}"; do
  echo "Fetching recipe for: $env"

  curl -s "http://localhost:8080/v1/recipe?${env}" \
    | jq -r '.componentRefs[] | "\(.name): \(.version)"'

  echo ""
done
```

## OpenAPI Specification

The full OpenAPI 3.1 specification is available at:
[api/aicr/v1/server.yaml](https://github.com/NVIDIA/aicr/blob/main/api/aicr/v1/server.yaml)

Generate client SDKs:

```shell
# Download spec
curl https://raw.githubusercontent.com/NVIDIA/aicr/main/api/aicr/v1/server.yaml \
  -o openapi.yaml

# Generate Python client
openapi-generator-cli generate -i openapi.yaml -g python -o ./python-client

# Generate Go client
openapi-generator-cli generate -i openapi.yaml -g go -o ./go-client

# Generate TypeScript client
openapi-generator-cli generate -i openapi.yaml -g typescript-fetch -o ./ts-client
```

## Troubleshooting

### Common Issues

**"Invalid accelerator type" error:**
```shell
# Use valid values: h100, h200, gb10, gb200, gb300, b200, b300, a100, a40, l4, l40, l40s, rtx-pro-6000, vera-rubin-nvl72, any
curl "http://localhost:8080/v1/recipe?accelerator=h100"
```

**"Recipe must contain at least one component reference" error:**
```shell
# The body IS the RecipeResult itself — not wrapped in a {"recipe": ...} field.
# Pass a fully-hydrated RecipeResult (e.g. from GET /v1/recipe) directly:
curl -s "http://localhost:8080/v1/recipe?accelerator=h100&service=eks" | \
  curl -X POST "http://localhost:8080/v1/bundle" \
    -H "Content-Type: application/json" -d @- -o bundles.zip
```

**Empty zip file:**
```shell
# Check recipe has componentRefs
curl -s "http://localhost:8080/v1/recipe?accelerator=h100" | jq '.componentRefs'
```

**Connection refused (local):**
```shell
# Start local server first
make server
```

## See Also

- [CLI Reference](cli-reference.md) - Command-line interface
- [Agent Deployment](agent-deployment.md) - Kubernetes agent for snapshot capture
- [Installation Guide](installation.md) - Setup instructions
- [Data Flow](../integrator/data-flow.md) - Understanding recipe data architecture
- [Automation Guide](../integrator/automation.md) - CI/CD integration patterns
- [Kubernetes Deployment](../integrator/kubernetes-deployment.md) - Self-hosted API server deployment
