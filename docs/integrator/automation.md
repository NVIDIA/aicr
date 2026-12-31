# Automation and CI/CD Integration

Integration patterns for using AICR in automated pipelines.

## Overview

Typical integration workflows:

1. **Snapshot capture**: Deploy agent Job to capture cluster configuration
2. **Recipe generation**: Generate configuration recommendations from snapshot or query parameters
3. **Bundle creation**: Create deployment artifacts (Helm values, manifests, scripts)
4. **Deployment**: Apply generated configuration to cluster
5. **Validation**: Verify deployment using test workloads

**CI/CD platforms covered**: GitHub Actions, plus a stage mapping for GitLab CI, CircleCI, and Terraform (see [Translating to other CI systems](#translating-to-other-ci-systems))

## Integration Patterns

### Pattern 1: Configuration Snapshot + Drift Detection

Periodically capture snapshots and compare against baseline.

**Use case:** Detect unauthorized configuration changes

```yaml
# GitHub Actions
name: Configuration Drift Detection
on:
  schedule:
    - cron: '0 */6 * * *'  # Every 6 hours

jobs:
  snapshot:
    runs-on: ubuntu-latest
    steps:
      - name: Configure kubectl
        uses: azure/k8s-set-context@v4
        with:
          kubeconfig: ${{ secrets.KUBECONFIG }}

      - name: Setup aicr
        run: |
          # GoReleaser archives are versioned (aicr_<version>_<os>_<arch>.tar.gz),
          # so resolve the latest tag first rather than a fixed filename.
          VERSION=$(curl -s https://api.github.com/repos/NVIDIA/aicr/releases/latest | jq -r '.tag_name')
          curl -sLO "https://github.com/NVIDIA/aicr/releases/download/${VERSION}/aicr_${VERSION#v}_linux_amd64.tar.gz"
          tar -xzf "aicr_${VERSION#v}_linux_amd64.tar.gz"
          sudo mv aicr aicr-attestation.sigstore.json /usr/local/bin/
      
      # On AKS, the gpuStack profile qualifies against the
      # K8s.aks-gpu-pools.gpu-driver reading — capture it BEFORE the
      # snapshot step or later snapshot-qualified resolution / validate
      # readiness fails closed. Export the path once; snapshot/validate
      # pick it up via AICR_AKS_GPU_POOLS_PATH. (Profile selection happens
      # at recipe generation — see Pattern 2.)
      # - name: Dump AKS GPU pool modes (AKS clusters only)
      #   run: |
      #     az aks nodepool list -g "$RG" --cluster-name "$CLUSTER" -o json \
      #       > "$GITHUB_WORKSPACE/aks-gpu-pools.json"
      #     echo "AICR_AKS_GPU_POOLS_PATH=$GITHUB_WORKSPACE/aks-gpu-pools.json" >> "$GITHUB_ENV"

      - name: Deploy AICR Agent
        run: |
          # aicr snapshot deploys the in-cluster Job, waits synchronously for
          # it to complete, writes the result, then cleans the Job up — no
          # separate `kubectl wait` step is needed.
          aicr snapshot --namespace gpu-operator \
            --output cm://gpu-operator/aicr-snapshot --timeout 300s

      - name: Capture snapshot from ConfigMap
        run: |
          kubectl get configmap aicr-snapshot -n gpu-operator -o jsonpath='{.data.snapshot\.yaml}' > snapshot.yaml
      
      - name: Compare with baseline
        run: |
          # Download baseline
          curl -O https://your-artifacts/baseline.yaml

          # Compare with the semantic differ. A raw `diff` would flag every
          # new snapshot timestamp as drift; `aicr diff --fail-on-drift`
          # exits non-zero only on a meaningful configuration change.
          aicr diff --baseline baseline.yaml --target snapshot.yaml \
            --fail-on-drift
      
      - name: Upload artifact
        uses: actions/upload-artifact@v4
        with:
          name: cluster-snapshots
          path: snapshot.yaml
```

### Pattern 2: Canonical Snapshot to Bundle Pipeline

Generate optimized configuration and deploy operators. The pipeline below is
the canonical reference: every stage uses the same `aicr` CLI invocations, so
it translates directly to any CI system (see [Translating to other CI
systems](#translating-to-other-ci-systems) below).

**Use case:** Deploy GPU Operator with environment-specific settings

```yaml
# GitHub Actions
name: GPU Stack Deploy
on:
  workflow_dispatch:

jobs:
  deploy:
    runs-on: ubuntu-latest
    steps:
      - name: Configure kubectl
        uses: azure/k8s-set-context@v4
        with:
          kubeconfig: ${{ secrets.KUBECONFIG }}

      - name: Setup aicr
        run: |
          # GoReleaser archives are versioned (aicr_<version>_<os>_<arch>.tar.gz),
          # so resolve the latest tag first rather than a fixed filename.
          VERSION=$(curl -s https://api.github.com/repos/NVIDIA/aicr/releases/latest | jq -r '.tag_name')
          curl -sLO "https://github.com/NVIDIA/aicr/releases/download/${VERSION}/aicr_${VERSION#v}_linux_amd64.tar.gz"
          tar -xzf "aicr_${VERSION#v}_linux_amd64.tar.gz"
          sudo mv aicr aicr-attestation.sigstore.json /usr/local/bin/

      # 1. Snapshot: agent Job writes cluster state to a ConfigMap.
      #    aicr snapshot waits synchronously for the Job and cleans it up,
      #    so no separate `kubectl wait` step is needed.
      #    On AKS, dump the GPU pool modes and export AICR_AKS_GPU_POOLS_PATH
      #    BEFORE this step (see Pattern 1's "Dump AKS GPU pool modes").
      - name: Capture snapshot
        run: |
          aicr snapshot --namespace gpu-operator \
            --output cm://gpu-operator/aicr-snapshot --timeout 300s

      # 2. Recipe: read the snapshot ConfigMap, emit an optimized recipe.
      #    Use --service/--accelerator/--intent flags for query mode instead.
      #    AKS: add `--profile gpuStack=operator-managed` when the GPU pools were
      #    created with --gpu-driver none (the default azure-managed value
      #    requires pools reading Install and fails closed otherwise).
      - name: Generate recipe
        run: |
          aicr recipe \
            --snapshot cm://gpu-operator/aicr-snapshot \
            --intent training \
            --platform kubeflow \
            --output recipe.yaml

      # 3. Bundle: render deployment artifacts. Add --set to override values,
      #    or --deployer argocd for GitOps output (see Pattern 3).
      - name: Create bundle
        run: aicr bundle --recipe recipe.yaml --output ./bundles

      # 4. Deploy: verify the closed-world inventory, then run the generated script.
      - name: Deploy
        run: |
          cd bundles
          aicr verify .
          chmod +x deploy.sh
          ./deploy.sh
```

#### Translating to other CI systems

The four stages above map one-to-one onto other platforms. Only the job/stage
syntax and artifact passing differ — the `aicr` commands are identical, except
that the Terraform bundle command names its deployer and form.

| Stage | GitLab CI | CircleCI | Terraform |
|-------|-----------|----------|-----------|
| Snapshot | `script:` step running `aicr snapshot`, declare `artifacts: paths: [snapshot.yaml]` (or write to a ConfigMap to skip artifacts) | `run:` step; `persist_to_workspace` to pass output downstream | a pipeline step before `terraform init` running `aicr snapshot` (not a `local-exec` provisioner: that runs at apply, after init has already resolved module sources); this needs an existing cluster, so when the same configuration creates the cluster, skip this stage and build the recipe from criteria |
| Recipe | `script:` step running `aicr recipe`, `dependencies:` on the snapshot job | `run:` step after `attach_workspace` | the same pre-init step running `aicr recipe` |
| Bundle | `script:` step running `aicr bundle`, publish `bundles/` as artifacts | `run:` step, `persist_to_workspace` | the same pre-init step running `aicr bundle --recipe recipe.yaml --deployer terraform --terraform-child-module --output bundles`, so `./bundles` exists when `terraform init` resolves it |
| Deploy | `script:` step running `cd bundles && aicr verify . && chmod +x deploy.sh && ./deploy.sh`, with `when: manual` for approval gating | `run:` step running `cd bundles && aicr verify . && chmod +x deploy.sh && ./deploy.sh` inside a held workflow | run `aicr verify ./bundles` in the pre-init step, then call the bundle as a module (`module "stack" { source = "./bundles" }`) from the configuration that owns the `helm` provider, so the releases are resources in the plan `terraform apply` approves — no `local-exec`. `--terraform-child-module` is what lets the call inherit that provider and take `depends_on` |

Use a container image with the CLI preinstalled (`ghcr.io/nvidia/aicr:latest`)
for the recipe/bundle stages, and a `kubectl`-capable image for snapshot/deploy.

### Pattern 3: GitOps Deployment with Argo CD

Use Argo CD for declarative, GitOps-based deployments with components ordered by sync waves. Argo CD needs [the Application health check](../user/cli-reference.md#sync-waves-and-child-health) before a wave waits for the wave before it to become healthy.

**Use case:** Automated deployment pipeline with Argo CD

```yaml
# GitHub Actions
name: GitOps Deploy with Argo CD
on:
  push:
    branches: [main]

jobs:
  generate-and-deploy:
    runs-on: ubuntu-latest
    permissions:
      contents: read
      id-token: write  # keyless signing for `aicr bundle --attest`
    env:
      GITOPS_REPO: my-org/my-gitops-repo
    steps:
      - name: Checkout GitOps repo
        uses: actions/checkout@v4
        with:
          repository: ${{ env.GITOPS_REPO }}
          path: gitops-repo
          token: ${{ secrets.GITOPS_REPO_TOKEN }}  # write access to GITOPS_REPO
      
      - name: Setup aicr
        run: |
          # GoReleaser archives are versioned (aicr_<version>_<os>_<arch>.tar.gz),
          # so resolve the latest tag first rather than a fixed filename.
          VERSION=$(curl -s https://api.github.com/repos/NVIDIA/aicr/releases/latest | jq -r '.tag_name')
          curl -sLO "https://github.com/NVIDIA/aicr/releases/download/${VERSION}/aicr_${VERSION#v}_linux_amd64.tar.gz"
          tar -xzf "aicr_${VERSION#v}_linux_amd64.tar.gz"
          # --attest needs the binary attestation next to the binary.
          sudo mv aicr aicr-attestation.sigstore.json /usr/local/bin/
      
      - name: Generate recipe
        run: |
          aicr recipe \
            --service eks \
            --accelerator h100 \
            --intent training \
            --os ubuntu \
            --output recipe.yaml
      
      - name: Generate Argo CD bundles
        run: |
          aicr bundle \
            --recipe recipe.yaml \
            --deployer argocd \
            --attest \
            --repo https://github.com/${{ env.GITOPS_REPO }}.git \
            --output ./bundles

      # Gate what enters the GitOps repo; Argo CD syncs whatever is committed.
      - name: Verify bundle
        run: aicr verify ./bundles --min-trust-level verified
      
      - name: Commit to GitOps repo
        run: |
          # Copy entire bundle to GitOps repository
          # Argo CD apps are in NNN-<component>/application.yaml files
          # app-of-apps.yaml is at bundle root
          cp -r bundles/* gitops-repo/
          
          cd gitops-repo
          git config user.name "github-actions[bot]"
          git config user.email "41898282+github-actions[bot]@users.noreply.github.com"
          git add .
          git commit -m "Update GPU stack components"
          git push
```

Verify the bundle directory, never the GitOps repository: verification is
closed-world and fails on any file not listed in the bundle's `checksums.txt`.
See [Gating Argo CD](supply-chain-verification.md#gating-argo-cd) for making
the commit itself a binding control.

**Generated Argo CD Application with multi-source:**
```yaml
# bundles/NNN-gpu-operator/application.yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: gpu-operator
  namespace: argocd
  annotations:
    argocd.argoproj.io/sync-wave: "<N>"  # dependency level × 4 + 1 (primary folder), so it is created after cert-manager and its other dependencies
spec:
  project: default
  sources:
    # Helm chart from upstream
    - repoURL: https://helm.ngc.nvidia.com/nvidia
      chart: gpu-operator
      targetRevision: v26.7.3
      helm:
        valueFiles:
          # Values live under the numbered bundle dir (NNN-<component>/)
          - $values/002-gpu-operator/values.yaml
    # Values from GitOps repo
    - repoURL: <YOUR_GIT_REPO>
      targetRevision: main
      ref: values
  # Post-install manifests (ClusterPolicy, etc.) are NOT a source on this
  # Application — the bundler emits them as a separate numbered Application
  # (e.g. NNN-gpu-operator-post/application.yaml) ordered by sync-wave.
  destination:
    server: https://kubernetes.default.svc
    namespace: gpu-operator
  syncPolicy:
    automated:
      prune: true
      selfHeal: true
    syncOptions:
      - CreateNamespace=true
      - ServerSideApply=true
```

### Pattern 4: Multi-Environment GitOps

Deploy to multiple environments with environment-specific deployers.

```bash
#!/bin/bash
# multi-env-gitops.sh

ENVIRONMENTS=(
  "staging:helm"       # Staging uses Helm per-component bundle
  "production:argocd"  # Production uses Argo CD
)

for env_config in "${ENVIRONMENTS[@]}"; do
  IFS=":" read -r ENV DEPLOYER <<< "$env_config"
  
  echo "Generating bundles for $ENV with $DEPLOYER deployer..."
  
  aicr bundle \
    --recipe "recipes/${ENV}.yaml" \
    --deployer "$DEPLOYER" \
    --output "./bundles/${ENV}"
  
  echo "Generated $DEPLOYER bundles in ./bundles/${ENV}/"
done
```

## Monitoring and Alerting

### Prometheus Metrics

**Scrape AICR API Server:**
```yaml
# prometheus-config.yaml
scrape_configs:
  - job_name: 'aicrd'
    static_configs:
      - targets: ['aicrd.aicr.svc.cluster.local:80']
    metrics_path: /metrics
```

**Key metrics:**
```promql
# Request rate
rate(aicr_http_requests_total[5m])

# Error rate
rate(aicr_http_requests_total{status=~"5.."}[5m])

# Latency (p95)
histogram_quantile(0.95, 
  rate(aicr_http_request_duration_seconds_bucket[5m])
)

# Rate limit rejections
rate(aicr_rate_limit_rejects_total[5m])
```

### Alerting Rules

```yaml
# prometheus-rules.yaml
groups:
  - name: aicr_alerts
    interval: 30s
    rules:
      - alert: AICRHighErrorRate
        expr: |
          rate(aicr_http_requests_total{status=~"5.."}[5m]) > 0.05
        for: 5m
        labels:
          severity: warning
        annotations:
          summary: "AICR API high error rate"
          description: "Error rate is {{ $value | humanizePercentage }}"
      
      - alert: AICRHighLatency
        expr: |
          histogram_quantile(0.95,
            rate(aicr_http_request_duration_seconds_bucket[5m])
          ) > 1
        for: 5m
        labels:
          severity: warning
        annotations:
          summary: "AICR API high latency"
          description: "P95 latency is {{ $value }}s"
      
      - alert: AICRRateLimitHit
        expr: |
          rate(aicr_rate_limit_rejects_total[5m]) > 1
        for: 5m
        labels:
          severity: info
        annotations:
          summary: "AICR API rate limit reached"
          description: "Rate limit rejections: {{ $value }}/s"
```

## Best Practices

### 1. Caching Recipes

API responses are cacheable (recipe and query responses carry
`Cache-Control: public, max-age=600` — a 10-minute TTL). Note this is the
HTTP response cache only; the server's internal per-`Client` provider caches
are not time-bounded and persist until `Client.Close()` is called.

> **Route note:** these helpers use `GET /v1/recipe` — it serves every
> family (profiled and unprofiled) with the same criteria parameters, plus
> optional `profile=gpuStack=azure-managed` or
> `profile=gpuStack=operator-managed` on AKS, and
> `profile=gpuStack=gke-default`, `profile=gpuStack=bundle-installer`, or
> `profile=gpuStack=dra` on GKE
> (see [GKE GPU Setup](gke-gpu-setup.md#gpu-device-plugin-ownership)).
> `/v1/recipe` serves profiled and unprofiled compositions alike: omit
> `profile=` to take the composition's declared default, or select one
> explicitly. See
> [API Reference › Profile and Slurm-accounting endpoints](../user/api-reference.md#profile-and-slurm-accounting-endpoints).

```python
import requests
from cachetools import TTLCache

# Cache recipes for 10 minutes, matching the server's max-age=600
recipe_cache = TTLCache(maxsize=100, ttl=600)

def get_recipe_cached(params):
    cache_key = frozenset(params.items())
    
    if cache_key not in recipe_cache:
        response = requests.get('http://localhost:8080/v1/recipe', params=params)
        recipe_cache[cache_key] = response.json()
    
    return recipe_cache[cache_key]
```

### 2. Error Handling and Retries

```python
import requests
from tenacity import retry, stop_after_attempt, wait_exponential

@retry(
    stop=stop_after_attempt(3),
    wait=wait_exponential(multiplier=1, min=4, max=10)
)
def get_recipe_with_retry(params):
    response = requests.get('http://localhost:8080/v1/recipe', params=params)
    response.raise_for_status()
    return response.json()
```

### 3. Parallel Recipe Generation

```python
from concurrent.futures import ThreadPoolExecutor
import requests

def get_recipe(params):
    response = requests.get('http://localhost:8080/v1/recipe', params=params)
    return response.json()

# Generate recipes for multiple environments in parallel
environments = [
    {'os': 'ubuntu', 'accelerator': 'h100', 'service': 'eks'},
    {'os': 'cos', 'accelerator': 'gb200', 'service': 'gke'},
    {'os': 'cos', 'accelerator': 'h100', 'service': 'gke'},
]

with ThreadPoolExecutor(max_workers=3) as executor:
    recipes = list(executor.map(get_recipe, environments))
```

### 4. Structured Logging

```python
import logging
import json

# Configure structured logging
logging.basicConfig(
    level=logging.INFO,
    format='%(message)s'
)

def log_recipe_request(params, recipe, duration):
    logging.info(json.dumps({
        'event': 'recipe_generated',
        'params': params,
        'component_refs': len(recipe.get('componentRefs', [])),
        'applied_overlays': len(recipe.get('metadata', {}).get('appliedOverlays', [])),
        'duration_ms': duration * 1000
    }))
```

### 5. Snapshot Versioning

```bash
#!/bin/bash
# Save snapshots with metadata

CLUSTER="prod-us-east-1"
TIMESTAMP=$(date +%Y%m%d-%H%M%S)
OUTPUT="snapshot-${CLUSTER}-${TIMESTAMP}.yaml"

# Capture snapshot from ConfigMap
kubectl get configmap aicr-snapshot -n gpu-operator -o jsonpath='{.data.snapshot\.yaml}' > "$OUTPUT"

# Add metadata
cat << EOF > "${OUTPUT}.meta"
cluster: $CLUSTER
timestamp: $TIMESTAMP
git_commit: $(git rev-parse HEAD)
k8s_version: $(kubectl version -o json | jq -r '.serverVersion.gitVersion')
EOF

# Upload to artifact storage
aws s3 cp "$OUTPUT" "s3://my-bucket/snapshots/"
aws s3 cp "${OUTPUT}.meta" "s3://my-bucket/snapshots/"
```

## Security Considerations

> **Note:** The API server does not yet provide built-in authentication
> (API keys or Bearer tokens). Front it with an ingress, service mesh, or
> API gateway that enforces authn/authz, and restrict reachability with the
> network policy below.

### Network Policies

Restrict AICR agent network access:

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: aicr-agent
  namespace: gpu-operator
spec:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: aicr
      app.kubernetes.io/component: snapshot-agent
  policyTypes:
    - Egress
  egress:
    - to:
        - namespaceSelector: {}
      ports:
        - protocol: TCP
          port: 443  # Kubernetes API
```

## Troubleshooting

### Debug API Calls

```bash
# Verbose curl
curl -v "http://localhost:8080/v1/recipe?service=eks&os=ubuntu&accelerator=h100&intent=training"

# With timing
curl -w "\nTime: %{time_total}s\n" \
  "http://localhost:8080/v1/recipe?service=eks&os=ubuntu&accelerator=h100&intent=training"

# Check headers. HEAD returns the same headers as GET without the body.
curl -I "http://localhost:8080/v1/recipe?service=eks&os=ubuntu&accelerator=h100&intent=training"
```

### Validate Snapshots

```bash
# Check YAML syntax
yamllint snapshot.yaml

# Validate structure
yq eval '.measurements | length' snapshot.yaml

# Check for required measurements
yq eval '.measurements[] | .type' snapshot.yaml | sort -u
```

### Test Recipe Generation

```bash
# Generate and validate
aicr recipe --os ubuntu --accelerator h100 --output recipe.yaml
yamllint recipe.yaml

# Check applied overlays
yq eval '.metadata.appliedOverlays' recipe.yaml

# Extract GPU Operator version from componentRefs
yq eval '.componentRefs[] | select(.name=="gpu-operator") | .version' recipe.yaml
```

## See Also

- [API Reference](../user/api-reference.md) - API endpoint documentation
- [Data Flow](data-flow.md) - Understanding data architecture
- [Kubernetes Deployment](kubernetes-deployment.md) - Self-hosted API server
- [CLI Reference](../user/cli-reference.md) - CLI commands
- [Agent Deployment](../user/agent-deployment.md) - Kubernetes agent
