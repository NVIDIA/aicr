# Kubernetes Deployment

Deploy the AICR API Server in your Kubernetes cluster for self-hosted recipe generation.

## Overview

**API Server deployment** enables self-hosted recipe generation:

- Isolated deployment: Recipe data stays within your infrastructure
- Custom recipes: Modify embedded recipe data (see `recipes/`)
- High availability: Deploy multiple replicas with load balancing
- Observability: Prometheus `/metrics` endpoint and structured logging

**API Server scope:**

- Recipe generation from query parameters (query mode)
- Does not capture snapshots (use agent Job or CLI)
- Generates bundles via `POST /v1/bundle`
- Does not analyze snapshots (query mode only)

**Agent deployment** (separate component):

- Kubernetes Job captures cluster configuration
- Writes snapshot to ConfigMap via Kubernetes API
- Requires RBAC: ServiceAccount with ConfigMap create/update permissions
- See [Agent Deployment](../user/agent-deployment.md)

**Typical workflow:**

1. Deploy agent Job → Captures snapshot → Writes to ConfigMap
2. CLI reads ConfigMap → Generates recipe → Writes to file or ConfigMap
3. CLI reads recipe → Generates bundle → Writes to filesystem
4. Apply bundle to cluster (Helm install, kubectl apply)

## Quick Start

```shell
# Create namespace
kubectl create namespace aicr

# Deploy API server (save the manifest from the Deployment section below as aicrd-deployment.yaml)
kubectl apply -f aicrd-deployment.yaml

# Check deployment
kubectl get pods -n aicr
kubectl get svc -n aicr
```

> **Helm chart**: Not yet available. Use the manual manifests below.

## Manual Deployment

### 1. Create Namespace

```yaml
# namespace.yaml
apiVersion: v1
kind: Namespace
metadata:
  name: aicr
  labels:
    app: aicrd
```

```shell
kubectl apply -f namespace.yaml
```

### 2. Create Deployment

```yaml
# deployment.yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: aicrd
  namespace: aicr
  labels:
    app: aicrd
spec:
  replicas: 3
  selector:
    matchLabels:
      app: aicrd
  template:
    metadata:
      labels:
        app: aicrd
      annotations:
        prometheus.io/scrape: "true"
        prometheus.io/port: "8080"
        prometheus.io/path: "/metrics"
    spec:
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        fsGroup: 65532
      
      containers:
        - name: api-server
          image: ghcr.io/nvidia/aicrd:latest
          imagePullPolicy: IfNotPresent
          
          ports:
            - name: http
              containerPort: 8080
              protocol: TCP
          
          env:
            - name: PORT
              value: "8080"
            - name: AICR_LOG_LEVEL
              value: "info"
          
          livenessProbe:
            httpGet:
              path: /health
              port: http
            initialDelaySeconds: 10
            periodSeconds: 30
            timeoutSeconds: 5
            failureThreshold: 3
          
          readinessProbe:
            httpGet:
              path: /ready
              port: http
            initialDelaySeconds: 5
            periodSeconds: 10
            timeoutSeconds: 5
            failureThreshold: 3
          
          resources:
            requests:
              cpu: 100m
              memory: 128Mi
            limits:
              cpu: 500m
              memory: 512Mi
          
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: ["ALL"]
          # POST /v1/bundle writes to a per-request os.MkdirTemp under /tmp.
          # With readOnlyRootFilesystem: true, mount a writable emptyDir at
          # /tmp or every bundle request fails with HTTP 500.
          volumeMounts:
            - name: tmp
              mountPath: /tmp
      volumes:
        - name: tmp
          emptyDir: {}
```

```shell
kubectl apply -f deployment.yaml
```

### 3. Create Service

```yaml
# service.yaml
apiVersion: v1
kind: Service
metadata:
  name: aicrd
  namespace: aicr
  labels:
    app: aicrd
spec:
  type: ClusterIP
  selector:
    app: aicrd
  ports:
    - name: http
      port: 80
      targetPort: http
      protocol: TCP
```

```shell
kubectl apply -f service.yaml
```

### 4. Create Ingress (Optional)

```yaml
# ingress.yaml
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: aicrd
  namespace: aicr
  annotations:
    cert-manager.io/cluster-issuer: letsencrypt-prod
    nginx.ingress.kubernetes.io/limit-rps: "100"  # per client IP
spec:
  ingressClassName: nginx
  tls:
    - hosts:
        - aicr.yourdomain.com
      secretName: aicr-tls
  rules:
    - host: aicr.yourdomain.com
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: aicrd
                port:
                  number: 80
```

```shell
kubectl apply -f ingress.yaml
```

## Capturing Snapshots (Agent)

The API server only generates recipes and bundles — it does not capture
cluster state. Snapshot capture is a separate concern handled by the AICR
agent Job, including its RBAC (ServiceAccount, Role, ClusterRole), the
privileged-mode requirement, ConfigMap storage (`cm://<ns>/<name>`), and the
full snapshot → recipe → bundle CLI flow. That material is documented
canonically in [Agent Deployment](../user/agent-deployment.md) and is not
duplicated here.

## Configuration Options

### Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `PORT` | 8080 | HTTP server port |
| `AICR_SERVER_ADDRESS` | (unset = all interfaces) | Listen address. Unset binds every interface (required for the in-tree Kubernetes Deployment: kubelet livenessProbe/readinessProbe and kube-proxy both dial the pod IP directly, not loopback). Set to `127.0.0.1` for a loopback-only bind on a sidecar or bare-host deployment fronted by a same-pod reverse proxy. Set to a specific interface to constrain listener binding. |
| `AICR_ALLOW_VENDOR_CHARTS` | `false` | Opt-in for `POST /v1/bundle?vendor-charts=true`. When off (default) the vendor path is rejected with 400 — this endpoint drives server-side `helm pull` against a caller-supplied URL and must not be exposed on an unauthenticated network. Parsed by Go's `strconv.ParseBool`: accepts `1`/`t`/`T`/`TRUE`/`true`/`True` to enable (or the matching false values to disable); any other value (including `yes`, `on`, or a typo) is treated as disabled and logged as a warning. |
| `AICR_HELM_REPOSITORY_HOST` | (unset = no credentials attached) | The single repository host the vendor-charts path may send `HELM_REPOSITORY_USERNAME`/`HELM_REPOSITORY_PASSWORD` to, with its port if the repository URL has one. Attaches credentials only when this env is set, the repository scheme is `https`, and the repository host case-insensitively matches this value. Any mismatch suppresses credentials silently so a caller-supplied `Repository` URL cannot exfiltrate the operator's helm credentials. Leave unset unless the server vendors from a specific private HTTPS repo. |
| `HELM_REPOSITORY_USERNAME` / `HELM_REPOSITORY_PASSWORD` | (unset) | Basic-auth credentials for a private HTTPS chart repository, used for the vendor-charts index pre-check and the chart pull. The server sends them only to the host that `AICR_HELM_REPOSITORY_HOST` above names. For what `helm` does on a redirect, see the residual risks below. Set both, since neither is sent when one is empty. Set the password from a Kubernetes Secret with `valueFrom.secretKeyRef`. Requires helm v3.18.0 or later, since earlier versions can send them to another host that the repository's index or a redirect names. The server passes them to `helm` in a temporary file with mode `0600`, not in its arguments. Every client that may call `POST /v1/bundle?vendor-charts=true` can then get charts from that host. |
| `SHUTDOWN_TIMEOUT_SECONDS` | 30 | Graceful-shutdown drain timeout (seconds) |
| `AICR_LOG_LEVEL` | info | Logging level: debug, info, warn, error |
| `AICR_ALLOWED_ACCELERATORS` | (unset = all) | Comma-separated allowlist of accelerator types (e.g. `h100,l40`) |
| `AICR_ALLOWED_SERVICES` | (unset = all) | Comma-separated allowlist of service types (e.g. `eks,gke`) |
| `AICR_ALLOWED_INTENTS` | (unset = all) | Comma-separated allowlist of intent types (e.g. `training,inference`) |
| `AICR_ALLOWED_OS` | (unset = all) | Comma-separated allowlist of OS types (e.g. `ubuntu,rhel`) |
| `AICR_DATA_DIR` | (unset = embedded catalog) | Catalog directory the server serves, layered on the embedded catalog. Read once at startup; see [Custom Recipe Data](#custom-recipe-data-advanced). |
| `AICR_EXTERNAL_ONLY` | `false` | When true, serve `AICR_DATA_DIR` alone, without the embedded catalog. Startup fails when it is not a boolean or is true without `AICR_DATA_DIR`. |

**Note:** These are the only environment variables the API server reads for catalog selection, criteria filtering and transport; server-side bundle signing (`POST /v1/bundle?attest=true`) reads an additional set documented in [API Reference › Server-Side Signing](../user/api-reference.md#server-side-signing). The four `AICR_ALLOWED_*` allowlists are parsed once at startup to restrict which criteria values the server will accept. Rate-limit, request-timeout, and body-size settings are compiled-in constants from `pkg/defaults`, not environment-tunable. The server uses structured JSON logging to stderr. The CLI supports three logging modes (CLI/Text/JSON), but the API server always uses JSON for consistent log aggregation.

### Network Egress from the Vendor-Charts Path

`POST /v1/bundle?vendor-charts=true` performs server-side `helm pull` against
the repository URL declared by each component in the submitted recipe. Four
controls keep this endpoint safe by default:

1. **Opt-in gate.** Off unless the operator sets
   `AICR_ALLOW_VENDOR_CHARTS=true`. The bundle handler rejects
   `vendor-charts=true` with `400` when the server is not opted in, so an
   accidentally-exposed instance never performs egress on behalf of a request.
2. **Repository egress policy.** Even with opt-in, the vendor layer rejects
   repository hosts that resolve to loopback, link-local, RFC1918 / CGNAT /
   ULA private ranges, multicast, unspecified, or the well-known cloud-
   metadata IPs (169.254.169.254, 100.100.100.200, fd00:ec2::254,
   fe80::a9fe:a9fe).
3. **Index-yaml pre-check (HTTP(S) only).** Before invoking `helm pull`, the
   server fetches `<repo>/index.yaml` through a hardened HTTP client
   (bounded body, redirect-hops validated against the same egress policy),
   parses the entries for the requested chart+version, resolves relative
   URLs, and rejects the request if ANY declared tarball URL points at a
   disallowed host. This closes the classic "public index.yaml points at a
   private-network tarball" SSRF vector at pre-check time.
4. **Artifact size cap.** The pulled `.tgz` is capped at 64 MiB — well
   above real charts, low enough to bound server memory.

**Residual risks that require operator-side controls:**

- **DNS rebinding** between the pre-check and helm's own re-resolution when
  it actually fetches (helm re-resolves without exposing the resolved IP to
  us).
- **HTTP redirects during helm's tarball fetch.** helm is a subprocess and
  its redirect hops are not visible to the pre-check. When the server
  authenticates to the repository, helm also sends the credential to a redirect
  target on another port, a subdomain or plain `http` of the allowed host.
- **OCI protocol.** The OCI distribution redirect chain is not intercepted. It
  runs from the manifest to the blob GETs, which registries commonly redirect
  to a CDN URL.
- **Resolver divergence.** The pre-check re-implements Helm's semver
  constraint resolution to select which chart-version entry from the
  fetched `index.yaml` to egress-check. Helm itself re-fetches the index
  and re-resolves independently when it actually pulls, so the URL the
  pre-check egress-validated can differ from the URL Helm pulls if the
  index changes between calls or if the two resolvers pick differently
  under ambiguous inputs. This is a defense-in-depth check that can bit-rot as
  Helm evolves. When the server authenticates to the repository, Helm reads
  the index the pre-check fetched, and only the resolvers can differ.

For all four, the operational control is a Kubernetes `NetworkPolicy` on
the aicrd pod or an equivalent egress firewall that allow-lists only the
public chart registries the deployment needs. If you cannot enforce that
network boundary, keep `AICR_ALLOW_VENDOR_CHARTS` off and front the server
with authenticated ingress. The tarball fetch does not run in-process yet,
so these residuals still need a network-layer control.

### Custom Recipe Data (Advanced)

> **Note:** `aicrd` serves one catalog, selected at startup with the
> `AICR_DATA_DIR` and `AICR_EXTERNAL_ONLY` environment variables, the server's
> equivalents of the CLI's `--data` and `--external-only` flags (see
> [Recipe catalog](../user/api-reference.md#recipe-catalog)). Mount the catalog
> directory into the pod and point `AICR_DATA_DIR` at it. The server serves
> only a catalog it can capture at startup, so mount it as a directory of
> regular files: an image layer, an `emptyDir` that an init container fills,
> or a persistent volume. A ConfigMap or Secret volume does not work:
> Kubernetes builds those from symbolic links, which the server rejects. Every
> file in the directory is copied into each bundle the server returns, so
> mount only what every bundle client may receive. That includes hidden files:
> an init container that runs `git clone` into the volume leaves `.git/`
> there, whose `config` can hold a clone token. Write a tree without VCS
> metadata or secrets instead, for example with `git archive`, or by copying
> only the catalog directory.
>
> Each bundle request holds two uncompressed copies of the generated bundle,
> catalog copy included, in the server's temporary directory until the
> response is written: the bundle it generates, and the verified copy it
> stages for the ZIP stream. The server does not limit how many requests do
> this at once. Size the pod's ephemeral storage, or an `emptyDir` with a
> `sizeLimit` mounted at `TMPDIR`, for twice the largest generated bundle
> times the concurrent bundle requests you expect, plus headroom. These
> limits protect the node's disk, not other requests: when staging exceeds a
> disk-backed `emptyDir`'s `sizeLimit` or the pod's ephemeral-storage limit,
> the kubelet evicts the whole `aicrd` pod, interrupting every request it is
> serving. Run more than one replica so an eviction does not stop the
> service.

## High Availability

### Horizontal Pod Autoscaler

```yaml
# hpa.yaml
apiVersion: autoscaling/v2
kind: HorizontalPodAutoscaler
metadata:
  name: aicrd
  namespace: aicr
spec:
  scaleTargetRef:
    apiVersion: apps/v1
    kind: Deployment
    name: aicrd
  minReplicas: 3
  maxReplicas: 10
  metrics:
    - type: Resource
      resource:
        name: cpu
        target:
          type: Utilization
          averageUtilization: 70
    - type: Resource
      resource:
        name: memory
        target:
          type: Utilization
          averageUtilization: 80
  behavior:
    scaleDown:
      stabilizationWindowSeconds: 300
      policies:
        - type: Percent
          value: 50
          periodSeconds: 60
    scaleUp:
      stabilizationWindowSeconds: 0
      policies:
        - type: Percent
          value: 100
          periodSeconds: 15
```

```shell
kubectl apply -f hpa.yaml
```

### Pod Disruption Budget

```yaml
# pdb.yaml
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata:
  name: aicrd
  namespace: aicr
spec:
  minAvailable: 2
  selector:
    matchLabels:
      app: aicrd
```

```shell
kubectl apply -f pdb.yaml
```

## Monitoring

### Prometheus ServiceMonitor

```yaml
# servicemonitor.yaml
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata:
  name: aicrd
  namespace: aicr
  labels:
    app: aicrd
spec:
  selector:
    matchLabels:
      app: aicrd
  endpoints:
    - port: http
      path: /metrics
      interval: 30s
      scrapeTimeout: 10s
```

```shell
kubectl apply -f servicemonitor.yaml
```

### Grafana Dashboard

**Key panels:**
- Request rate (by status code)
- Request duration (p50, p95, p99)
- Error rate
- Rate limit rejections
- Active connections

## Security

### Network Policies

```yaml
# networkpolicy.yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: aicrd
  namespace: aicr
spec:
  podSelector:
    matchLabels:
      app: aicrd
  policyTypes:
    - Ingress
    - Egress
  ingress:
    - from:
        - namespaceSelector: {}
      ports:
        - protocol: TCP
          port: 8080
  egress:
    - to:
        - namespaceSelector: {}
      ports:
        - protocol: UDP
          port: 53  # DNS
        - protocol: TCP
          port: 53  # DNS
    # Only with AICR_ALLOW_VENDOR_CHARTS=true or server-side signing: HTTPS to
    # the chart registries, or to the KMS / Fulcio / Rekor / Sigstore TUF
    # endpoints. NetworkPolicy matches IPs, not hostnames.
    - to:
        - ipBlock:
            cidr: 203.0.113.0/24  # placeholder: replace with those endpoints' ranges
      ports:
        - protocol: TCP
          port: 443
```

aicrd never calls the Kubernetes API, so it needs no egress to the API server.
Without vendor charts or server-side signing it needs no egress beyond DNS; drop
the second rule. NetworkPolicy cannot allow-list by hostname, so when the
registry or signing endpoints have no stable IP ranges, enforce the hostname
allowlist in an egress proxy or firewall instead (see
[Network Egress from the Vendor-Charts Path](#network-egress-from-the-vendor-charts-path)).

### Pod Security Standards

```yaml
# Add to namespace
apiVersion: v1
kind: Namespace
metadata:
  name: aicr
  labels:
    pod-security.kubernetes.io/enforce: restricted
    pod-security.kubernetes.io/audit: restricted
    pod-security.kubernetes.io/warn: restricted
```

### RBAC (If API server needs K8s access)

```yaml
# serviceaccount.yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: aicrd
  namespace: aicr

---
# role.yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: aicrd
rules:
  - apiGroups: [""]
    resources: ["nodes", "pods"]
    verbs: ["get", "list"]

---
# rolebinding.yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: aicrd
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: aicrd
subjects:
  - kind: ServiceAccount
    name: aicrd
    namespace: aicr
```

## Troubleshooting

### Check Pod Status

```shell
# Pod status
kubectl get pods -n aicr

# Describe pod
kubectl describe pod -n aicr -l app=aicrd

# View logs
kubectl logs -n aicr -l app=aicrd

# Follow logs
kubectl logs -n aicr -l app=aicrd -f
```

### Check Service

```shell
# Service status
kubectl get svc -n aicr

# Endpoints
kubectl get endpoints -n aicr

# Test from within cluster
kubectl run -it --rm debug --image=curlimages/curl --restart=Never -- \
  curl http://aicrd.aicr.svc.cluster.local/health
```

### Check Ingress

```shell
# Ingress status
kubectl get ingress -n aicr

# Describe ingress
kubectl describe ingress aicrd -n aicr

# Check cert-manager certificate
kubectl get certificate -n aicr
```

### Performance Issues

```shell
# Check resource usage
kubectl top pods -n aicr

# Check HPA status
kubectl get hpa -n aicr

# Check metrics
# aicrd ships on a distroless image (no shell or wget) — port-forward and curl locally
kubectl port-forward -n aicr deploy/aicrd 8080:8080 &
pf_pid=$!
trap 'kill "$pf_pid" 2>/dev/null' EXIT
# bounded wait; capture the metrics body from the successful probe itself, so
# there is no second curl that could fail unnoticed
ready=0; metrics=""
for _ in $(seq 1 30); do
  kill -0 "$pf_pid" 2>/dev/null || { echo "port-forward exited early"; break; }
  if metrics=$(curl -fsS http://localhost:8080/metrics 2>/dev/null); then ready=1; break; fi
  sleep 1
done
kill "$pf_pid" 2>/dev/null; trap - EXIT   # stop the port-forward
if [ "$ready" -eq 1 ]; then printf '%s\n' "$metrics"; else echo "metrics endpoint not reachable"; exit 1; fi
```

### Connection Refused

1. Check service exists: `kubectl get svc -n aicr`
2. Check endpoints: `kubectl get endpoints -n aicr`
3. Check pod is ready: `kubectl get pods -n aicr`
4. Check readiness probe: `kubectl describe pod -n aicr <pod-name>`

### Rate Limiting

Rate-limit settings are **compiled-in** constants from `pkg/defaults`; the
server does not read `RATE_LIMIT`/`RATE_BURST` (or any rate-limit) environment
variables. To change the effective limits, front the server with an
ingress/gateway that enforces its own rate limit (see the Ingress example
above, which sets ingress-nginx's per-client `limit-rps`), or build a custom
`aicrd` image with adjusted `pkg/defaults` values.

Rate-limit rejections surface in the `aicr_rate_limit_rejects_total` metric and
as HTTP 429 responses with the `X-RateLimit-*` headers.

## Upgrading

### Rolling Update

```shell
# Update image
kubectl set image deployment/aicrd \
  api-server=ghcr.io/nvidia/aicrd:v1.0.0 \
  -n aicr

# Watch rollout
kubectl rollout status deployment/aicrd -n aicr

# Rollback if needed
kubectl rollout undo deployment/aicrd -n aicr
```

The aicrd server is stateless — it holds no persistent data, so there is
nothing to back up beyond the manifests in this guide (keep them in version
control). Standard Kubernetes patterns apply unchanged for blue-green/canary
rollouts, backup/restore of resource definitions, and right-sizing requests
and limits (start small — see the requests/limits in the
[Deployment](#2-create-deployment) above — and adjust from `kubectl top`
output or a Vertical Pod Autoscaler). Refer to the upstream
[Kubernetes documentation](https://kubernetes.io/docs/concepts/workloads/)
for these; none require AICR-specific handling.

## See Also

- [API Reference](../user/api-reference.md) - API endpoint documentation
- [Automation](automation.md) - CI/CD integration
- [Data Flow](data-flow.md) - Understanding data architecture
- [API Server Architecture](../contributor/api-server.md) - Internal architecture
