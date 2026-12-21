# EKS Dynamo Networking Prerequisites

This page lists the traffic an EKS cluster must allow between node groups that
sit in separate security groups, such as clusters that use VPC CNI custom
networking with an allowlist per group. It covers:

- NKTP's collector traffic, which every EKS recipe needs, training and
  inference alike.
- Dynamo Frontend and Worker traffic, for Dynamo inference recipes.
- The `9090` dials of the `ai-service-metrics` and `pod-autoscaling`
  conformance checks, and in-cluster clients of the inference gateway.

## NKTP Collector Traffic

Every EKS recipe installs NKTP, the telemetry pipeline, in the `nktp`
namespace. Its node collectors talk to receivers on other nodes:

- `nktp-daemonset-collector` runs on every node. It exports OTLP to the headless
  `nktp-gateway-{metrics,logs,traces}-collector-headless` Services. Its sidecar
  exports the collector's own telemetry to `nktp-watchdog-collector`.
- Each node collector fetches its scrape targets from
  `nktp-daemonset-targetallocator`.
- The target allocators send their own telemetry to the watchdog.
- With `--system-node-selector`, the gateways, watchdog, large-target and
  nodeless collectors, and all target allocators run on the system node group.

### NKTP ports

Allow these TCP ports into the security group of each receiver. The node
security group applies to a receiver on the host network; for any other
receiver, it is the pod security group.

| Port | Receiver | Sender | Notes |
|------|----------|--------|-------|
| `4317` | Metrics gateway | Daemonset, large-target and nodeless collectors | OTLP gRPC with mTLS |
| `4317` | Logs gateway | Daemonset and cluster-events collectors | OTLP gRPC with mTLS |
| `4317` | Traces gateway | Daemonset collectors | OTLP gRPC with mTLS |
| `4317` | Watchdog | Daemonset collectors and all collector sidecars except the watchdog's own | OTLP gRPC with mTLS |
| `4317` | `lgtm` | Gateways, watchdog and `nktp-dependency-inventory` | Plaintext OTLP gRPC. Only when the bundled `otel-lgtm` backend is enabled, as by default |
| `8443` | `nktp-daemonset-targetallocator` | Daemonset collectors | mTLS. Service port `443` maps to pod port `8443`. Collector startup waits for the first sync |
| `8443` | `nktp-watchdog-targetallocator`, `nktp-large-target-metrics-targetallocator` | Watchdog and large-target collectors | mTLS, as above |
| `8443` | `nktp-nodeless-metrics-targetallocator` | Nodeless collectors | mTLS, as above |
| `8443` | `nktp-operator` | Watchdog | Metrics only, over HTTPS with a bearer token |
| `4320` | Watchdog | Target allocators | Plaintext: the `otlp/insecure` receiver, with no TLS or client authentication |
| `8080`-`8081` | Central kube-state-metrics shards (`nktp-ksm-*` Deployments) | Large-target collectors | Metrics only, plain HTTP with no client authentication |
| `9153` | CoreDNS pods | Large-target collectors | Metrics only. CoreDNS can run on any node |
| `10249` | kube-proxy on every node | Large-target collectors | Metrics only. kube-proxy runs on the host network, so the receiver is the node security group |

A blocked metrics-only path leaves every collector healthy, but those metrics
silently stop.

**Direction.** With `--system-node-selector` set, every NKTP receiver runs on
the system node group, as do the large-target and nodeless collectors. You need:

- every pod security group in the cluster into each pod security group that
  system nodes use, on `4317` and `8443`;
- the pod security groups of system nodes into each other and into
  themselves, on `4317`, `4320`, `8443`, and `8080`-`8081`, where they do not
  already admit that traffic;
- those system pod security groups into the pod security groups of CoreDNS on
  `9153`, and into every node security group on `10249`.

Without that selector, any node can host a receiver, a large-target collector
or a nodeless collector. Open `4317`, `4320`, `8443`, and `8080`-`8081` between every pair of
pod security groups, in both directions, and within each. Also open every pod
security group into the CoreDNS pod security groups on `9153`, and into every
node security group on `10249`.

**Receivers without client authentication.** The rules admit three: the
watchdog on `4320`, `lgtm` on `4317`, and kube-state-metrics on `8080`-`8081`.
`lgtm` runs on the system nodes, so in both modes the rule into the system pod
security groups admits it from every pod security group. Without the selector,
the pairwise rules also open `4320` and `8080`-`8081` across every group.

**Outbound rules.** These rules, like the [example](#example-nktp-rules) below,
grant ingress to the receiver only. If a sender's pod security group restricts
outbound traffic, also allow outbound TCP from it on the same port to the
receiver's security group: the pod security group, or the node security group
for kube-proxy on `10249`.

**Kubelet probes.** The kubelet probes each collector's `health_check`
extension on `13133` and its sidecar's on `13134`, from the node that hosts the
pod. It also probes target allocators on `8080`. When pod and node security
groups differ, allow these probes from the node security group to the respective
pod security groups. These probes stay on the hosting node.

### Use the pod security groups

With VPC CNI custom networking, pods sit on secondary ENIs whose security
groups come from the node's `ENIConfig`, not from the instance. A rule on the
instance security group can succeed while the connection to the pod still
times out.

The `ENIConfig` is chosen per node, often per availability zone, not per node
group. So one node group can put its pods in more than one security group, and
the receivers' security group depends on which nodes they land on. Check every
`ENIConfig` that a system node uses.

Find the security groups on the ENIs of the actual NKTP sender and receiver
pods, and use those as both `--group-id` and `--source-group`:

```shell
# Security groups per ENIConfig
kubectl get eniconfigs -o custom-columns=NAME:.metadata.name,SG:.spec.securityGroups

# Or the security groups on the ENI that carries a given pod IP
POD_IP="10.0.12.34"  # replace with the IP of an NKTP sender or receiver pod
aws ec2 describe-network-interfaces \
  --filters "Name=addresses.private-ip-address,Values=${POD_IP}" \
  --query "NetworkInterfaces[*].Groups[*].GroupId" --output text
```

**Security groups for pods.** With `ENABLE_POD_ENI=true` on `aws-node`, a
`SecurityGroupPolicy` can give matching pods their own security groups. They
override the `ENIConfig` groups and differ from the node's. So, with or without
custom networking, take the groups from the ENIs of the NKTP pods themselves.

The pod IP lookup finds the ENI that carries the pod. For a pod that a
`SecurityGroupPolicy` selects, that is a branch ENI whose primary IP is the pod
IP, even on a node that uses prefixes; use its groups. Only an ordinary pod
whose IP comes from a delegated prefix (`ENABLE_PREFIX_DELEGATION=true`) can
return nothing. For such a pod, use the security groups of the node's primary
ENI under default networking, or of the node's `ENIConfig` under custom
networking.

The instance security groups, found as in the [example](#example) below, are
the right ones only when pods share the node's ENI security groups. For pods
without a `SecurityGroupPolicy`, that is the case without custom networking, or
when an `ENIConfig` lists no `securityGroups`.

### Symptom and diagnosis

`nktp-daemonset-collector` crash-loops on some or all nodes:

```text
Startup probe failed: HTTP probe failed with statuscode: 503
```

Its log may show OTLP exports to a gateway or watchdog Service timing out:

```text
dial tcp <gateway pod IP>:4317: i/o timeout
```

A timeout like this shows that the export path to at least one replica is
blocked. Since 0.4.0, NKTP resolves the headless gateway Services to pod IPs and uses
gRPC round-robin across ready connections. The watchdog still uses a ClusterIP.
Check every replica because a restrictive security group can block just the
replicas on one node group.

For a startup 503, also check whether the collector finished its initial sync
with the target allocator on `8443`. The pinned collector's `health_check`
reports pipeline readiness, so a receiver that has not started keeps it at 503.
A collector that synced logs `Starting target allocator discovery` followed by
`Scrape job added` lines and `Everything is ready`.

### Check reachability

List the ready backends of each receiver Service. Every address listed is a
real backend for that Service's ports:

```shell
for SVC in nktp-gateway-metrics-collector-headless \
  nktp-gateway-logs-collector-headless nktp-gateway-traces-collector-headless \
  nktp-watchdog-collector lgtm \
  nktp-daemonset-targetallocator nktp-watchdog-targetallocator \
  nktp-large-target-metrics-targetallocator nktp-nodeless-metrics-targetallocator \
  nktp-operator; do
  echo "${SVC}:"
  kubectl get endpointslices -n nktp -l "kubernetes.io/service-name=${SVC}" \
    -o jsonpath='{range .items[*].endpoints[?(@.conditions.ready==true)]}{.addresses[0]}{"\n"}{end}'
done
```

Skip `lgtm` if the bundled backend is disabled. If a Service lists no
ready address, check why its pods are not ready
(`kubectl get pods -n nktp -o wide`, then `kubectl describe pod`) before
looking at security groups.

Probe each address from a real NKTP sender pod, with an ephemeral debug
container. It shares the pod's network namespace, so it uses that pod's ENI and
security groups exactly, whatever selects them. Pick the sender per port:

- `4317` to the gateway and watchdog addresses, and `8443` to
  `nktp-daemonset-targetallocator`: from a `nktp-daemonset-collector` pod on a
  node outside the system node group, such as a GPU node, and on a node in each
  other pod security group.
- `8443` to `nktp-watchdog-targetallocator` and
  `nktp-large-target-metrics-targetallocator`: from each watchdog and
  large-target collector pod, respectively.
- From each `nktp-nodeless-metrics-collector` pod, probe
  `nktp-nodeless-metrics-targetallocator` on `8443` and each
  `nktp-gateway-metrics-collector-headless` address on `4317`.
- From each large-target collector pod, probe each metrics gateway address
  on `4317`. From the cluster-events collector, probe each logs gateway
  address on `4317`.
- `4317` to the `lgtm` address: from each gateway, watchdog and
  `nktp-dependency-inventory` pod.
- `8443` to the `nktp-operator` address: from each watchdog pod.
- `4320` to the watchdog addresses: from each target allocator pod
  (`nktp-*-targetallocator-*`). This holds with or without
  `--system-node-selector`.
- `8080` and `8081` to the central kube-state-metrics pods, `9153` to the
  CoreDNS pods, and `10249` to each node: from each large-target collector pod.
  These receivers have no NKTP Service, so look them up directly:

```shell
# Central kube-state-metrics shards; the nktp-ksm-pods DaemonSet is scraped on its own node.
kubectl get pods -n nktp -o wide | grep nktp-ksm- | grep -v nktp-ksm-pods-
kubectl get pods -n kube-system -l k8s-app=kube-dns -o wide
kubectl get nodes -o jsonpath='{range .items[*]}{.status.addresses[?(@.type=="InternalIP")].address}{"\n"}{end}'
```

The target allocators set `runAsNonRoot` without a numeric user, so the
debugger must run as a non-root UID. Pass it in a partial container spec with
`--custom`, which needs kubectl 1.31 or later:

```shell
kubectl get pods -n nktp -o wide | grep -E 'collector|targetallocator'  # pick a sender pod

cat > nktp-probe-debugger.yaml <<'YAML'
securityContext:
  runAsUser: 65534
  runAsNonRoot: true
YAML

SENDER_POD="nktp-daemonset-collector-abcde"   # replace with the sender pod for the port under test
TARGET_POD_IP="10.0.12.34"                    # replace with an address from the lookups above
PORT="4317"                                   # replace with the port under test
kubectl debug -n nktp "${SENDER_POD}" --image=busybox:1.36 -i \
  --profile=restricted --custom=nktp-probe-debugger.yaml \
  -- nc -zv -w 5 "${TARGET_POD_IP}" "${PORT}"
```

A timeout on one address, with others reachable, is this failure.

Ephemeral containers are stable since Kubernetes 1.25. An ephemeral container
cannot be removed, so it stays in the pod spec until the pod is recreated.

In `nktp`, `kubectl debug -i` needs:

- `get`, `list`, and `watch` on `pods`, to read the target pod and wait for the
  debugger to start;
- `patch` on `pods/ephemeralcontainers`, to add the debugger;
- `create` on `pods/attach` and `get` on `pods/log`, to show the output. When
  the debugger has already exited or the attach fails, kubectl prints a warning
  and streams its logs instead.

`patch` on `pods/ephemeralcontainers` in `nktp` lets its holder add a
privileged container to the root `nktp-daemonset-collector` pod on every node.
That is node-level access, so grant it to cluster operators only.

### Example NKTP rules

With `--system-node-selector` set, using pod security group IDs:

```shell
SYSTEM_POD_SG_ID="sg-0a1b2c3d4e5f60789"   # replace with a pod SG that system nodes use
WORKER_POD_SG_ID="sg-0fedcba9876543210"   # replace with another pod SG in the cluster

# Every other pod SG into each pod SG that system nodes use.
for PORT in 4317 8443; do
  aws ec2 authorize-security-group-ingress --group-id "${SYSTEM_POD_SG_ID}" \
    --protocol tcp --port "${PORT}" --source-group "${WORKER_POD_SG_ID}"
done

# Within a system pod SG, only if it does not already admit itself. When
# system nodes use several pod SGs, also open these ports between them.
for PORT in 4317 4320 8443 8080-8081; do
  aws ec2 authorize-security-group-ingress --group-id "${SYSTEM_POD_SG_ID}" \
    --protocol tcp --port "${PORT}" --source-group "${SYSTEM_POD_SG_ID}"
done

# Metrics-only paths from the large-target collectors on the system nodes.
COREDNS_POD_SG_ID="sg-0123456789abcdef0"  # replace with the pod SG of the CoreDNS pods
NODE_SG_ID="sg-0f1e2d3c4b5a69788"         # replace with a node SG; repeat for each
aws ec2 authorize-security-group-ingress --group-id "${COREDNS_POD_SG_ID}" \
  --protocol tcp --port 9153 --source-group "${SYSTEM_POD_SG_ID}"
aws ec2 authorize-security-group-ingress --group-id "${NODE_SG_ID}" \
  --protocol tcp --port 10249 --source-group "${SYSTEM_POD_SG_ID}"
```

## Dynamo and Conformance Check Traffic

For `*-eks-ubuntu-inference-dynamo` and `h100-eks-amazonlinux-inference-dynamo` recipes, AICR configures
`dynamo-platform` with Kubernetes-native discovery. As of the Dynamo 1.4+
bump, AICR no longer installs bundled NATS by default: the request plane
defaults to TCP and the KV event plane defaults to ZMQ
(`ai-dynamo/dynamo#11951`). This removes the old `4222` NATS requirement,
but it does **not** remove the underlying networking requirement — the
request plane and KV events are now **direct frontend↔worker pod-to-pod
connections** instead of both sides talking to a `dynamo-platform-nats`
StatefulSet, and if your deployment places the Frontend and Worker
components on nodes in different security groups, that traffic can be
silently blocked.

**This only matters if your deployment actually splits Frontend and Worker
across security groups.** AICR's own supported paths often don't:
- The `inference-perf` performance validator (the canonical AICR-supported
  path) deliberately co-locates every Dynamo component — Frontend, EPP,
  Worker — on the same GPU node cohort specifically to avoid this class of
  bug (see the comment on `applyInferenceWorkerScheduling` in
  `validators/performance/inference_perf_constraint.go`).
- The demo workload (`demos/workloads/inference/vllm-agg.yaml`) puts the
  Frontend on a `cpu-worker` node group, separate from the Worker's
  `gpu-worker` group — that one **does** need the rules below.
- The UAT inference lane (`tests/uat/lib/phases.sh`) co-locates Frontend and
  Worker on the same `gpu-worker` group — no cross-nodegroup rules needed.

If your deployment co-locates every Dynamo component on one node group (one
security group), you can skip the Frontend↔Worker rules below — there is no
cross-SG traffic between them to allow. The separate Prometheus requirement
for the `ai-service-metrics` and `pod-autoscaling` conformance checks further
down still applies regardless of Frontend/Worker co-location; see that
section. The Frontend↔Worker rules below apply only
when Frontend and Worker sit in different security groups, described by
role rather than by fixed node-group name:

**Confirmed on a live Dynamo 1.4.1 EKS deployment (2026-09-01)
and against upstream runtime source (`lib/runtime/src/pipeline/network/manager.rs`,
`distributed.rs`).** The 1.4.2 chart pins the same `grove`/`kai-scheduler`
dependency versions as 1.4.1, so this is not expected to change in 1.4.2.
Traffic between the Frontend/router role and the Worker role is
**bidirectional**, by connection initiator:

- **Frontend/router → Worker** — request-plane connection to the worker's
  `DYN_TCP_RPC_PORT`. OS-assigned by default.
- **Worker → Frontend/router** — response-stream connection to the
  frontend's `DYN_TCP_RESPONSE_STREAM_PORT`. OS-assigned by default.
- **Frontend/router → Worker** — ZMQ subscriber connects to the worker's
  bound port `5557`. KV-event data then flows back over that established
  connection, but the SG rule follows the connecting side (frontend/router
  → worker), not the data direction.

If the Frontend/router and Worker roles sit in different security groups,
these ports may be blocked in one or both directions. **The two blocked
transports fail very differently — don't conflate them:**

- **Blocked TCP request/response plane (`DYN_TCP_RPC_PORT`,
  `DYN_TCP_RESPONSE_STREAM_PORT`) breaks inference outright.** A dispatched
  request that can't reach the worker (or a response that can't get back to
  the frontend) surfaces as a **request error**, not a pod crash — Dynamo's
  Rust TCP client returns connection failures as `Result` errors at the
  call site, it does not panic the process. Neither the Frontend nor
  Worker's own readiness probe exercises cross-pod networking at all
  (confirmed in upstream's `component_worker.go`: *"ReadinessProbe in
  Dynamo worker context doesn't determine that the worker is ready to
  receive traffic"*), so a pure TCP-plane block does not by itself cause
  `CrashLoopBackOff` or fail the DGD's own readiness gate — those pass
  normally, then the `inference-perf` performance validator's separate
  `/v1/chat/completions` health probe (up to ~5 min after normal DGD
  startup, not a fixed extra 15 min) is what actually fails, since that's
  the first real end-to-end request exercised.
- **Blocked ZMQ (`5557`) does *not* break inference by itself** — Dynamo's
  ZMQ event plane is deliberately best-effort/lossy (confirmed in upstream:
  *"the event plane is already best-effort/lossy ... so a dropped event
  costs routing-estimate freshness, not correctness"*), and the default
  `dynamo-router` mode (`least-loaded`) doesn't consume KV-cache events at
  all — only `DYN_ROUTER_MODE=kv` does. Blocking `5557` alone degrades
  KV-aware routing quality (or is a complete no-op under `least-loaded`);
  it will not fail the chat-completion health probe on its own. Verify it
  with a dedicated reachability check, not by watching inference requests
  fail.

You can confirm reachability for the fixed ZMQ port directly from a node in
the Frontend/router's security group before re-running. The probe pod needs
a toleration matching whatever taint that node group carries (e.g.
`dedicated=system-workload` on AICR's own `--system-node-selector`
convention — check your actual node group's taints and adjust), and must
target the **worker Pod IP directly, not a Service**: the operator-generated
worker Service only forwards the health port (`9090`), not `5557`.

```shell
# NAMESPACE is wherever your DynamoGraphDeployment actually runs
# (e.g. dynamo-workload for the demo; aicr-inference-perf-<run-id> for the
# inference-perf validator) -- check `kubectl get dynamographdeployments -A`
# if unsure.
NAMESPACE="dynamo-workload"  # replace with your workload namespace
kubectl get pod -n "${NAMESPACE}" -l nvidia.com/dynamo-component-type=worker -o wide  # find the worker Pod IP

WORKER_POD_IP="10.0.12.34"  # replace with the worker Pod IP from the output above
# Also replace the nodeSelector key and value in --overrides with a label on
# the Frontend node group, so the probe runs where the Frontend does.
kubectl run tcp-probe --rm -i --restart=Never --image=busybox:1.36 \
  --overrides='{"spec":{"nodeSelector":{"<frontend-node-label-key>":"<value>"},"tolerations":[{"operator":"Exists"}]}}' \
  -- sh -c "nc -zv -w 5 ${WORKER_POD_IP} 5557"
```

The bare `"tolerations":[{"operator":"Exists"}]` above tolerates every taint
regardless of key, value, or effect — simplest when you don't know exactly
which taints (and which effects, `NoSchedule` vs `NoExecute`) the target
node group carries. Narrow it to the specific key/value/effect if you want
the probe to land only on a specific node group.

This only validates the ZMQ port and only the frontend/router→worker
direction. It does **not** validate either dynamic TCP plane
(`DYN_TCP_RPC_PORT`, `DYN_TCP_RESPONSE_STREAM_PORT`) in either direction —
those bind to an OS-assigned port only once the pod is running, and the
frontend's response-stream listener specifically binds **lazily**, only
once a request/response has actually flowed. To check them: `kubectl exec`
into a running frontend or worker pod and inspect its actual listening
sockets (e.g. `ss -tlnp` if available in the image, or read
`/proc/net/tcp`) **after** sending at least one real inference request
through the deployment — checking immediately after the Pod reaches
`Running` will show nothing yet and does not by itself indicate a
networking failure. Then probe that specific port from the other side.

The conformance validator's `ai-service-metrics` check, and `pod-autoscaling`
when the recipe declares `kube-prometheus-stack`, add a third requirement: each
dials a metrics endpoint over a cluster Service on port 9090.
`ai-service-metrics` queries NKTP's `otel-lgtm` (typically
`lgtm.nktp.svc:9090`), and `pod-autoscaling` asks Prometheus (typically
`kube-prometheus-prometheus.monitoring.svc:9090`) for the scrape-pool API that
tells it when Prometheus has loaded the PodMonitor it created. The orchestrator
Job that runs either check tolerates every taint and sets a *preferred*
`dependencyAffinity` toward the pod it dials, so the scheduler co-locates the
two when possible. The preference is best-effort, not required, so it
can still fall back to any worker node (e.g. if that pod's node is
unschedulable) — including one whose ENI is in a security group that cannot
reach it.

When that happens, the dial times out at 5 s and the check is marked `failed`:

```text
[SERVICE_UNAVAILABLE] metrics backend unreachable at http://lgtm.nktp.svc:9090 — verify network connectivity
```

`pod-autoscaling` fails the same way at its preflight, before creating any
resource:

```text
[SERVICE_UNAVAILABLE] Prometheus at http://kube-prometheus-prometheus.monitoring.svc:9090 did not list its scrape pools (GET /api/v1/scrape_pools needs Prometheus >= v2.42 and network connectivity between the validator pod and the Prometheus service)
```

On a fallback placement the outcome can be **non-deterministic from run to
run**: scheduling tie-breaks and image-locality scoring decide which node wins,
so a re-run on a "freshly working" cluster is not a reliable signal that the SG
topology is correct.

The preferred `dependencyAffinity` ([issue #933](https://github.com/NVIDIA/aicr/issues/933),
resolved) makes this far less likely, but because it is best-effort the `9090`
SG rule below remains the reliable cluster-side guarantee.

## Required Security Group Rules

These rules cover Dynamo, the conformance checks, and the inference gateway.
NKTP's rules are in [NKTP Collector Traffic](#nktp-collector-traffic) above.

### Frontend↔Worker rules

Only applies if your deployment splits the Frontend/router and Worker roles
across security groups (see above — AICR's own validator and UAT paths
co-locate them and need none of this).

Allow ingress from the **Frontend/router security group to the Worker
security group** on:
- TCP `5557` - ZMQ KV-cache event plane (fixed port). Standard AICR worker
  replicas each run with the default `--data-parallel-size` of 1, so every
  replica listens on plain `5557` — the offset only applies if you
  explicitly configure a larger `--data-parallel-size` for a single
  deployment (DP ranks within one logical worker group, not one port per
  replica). If you do, widen this to `5557` through
  `5557 + (data-parallel-size - 1)`.
- TCP ephemeral range `1024-65535` - Dynamo request plane `DYN_TCP_RPC_PORT` (OS-assigned)

Allow ingress from the **Worker security group to the Frontend/router
security group** on:
- TCP ephemeral range `1024-65535` - Dynamo response-stream `DYN_TCP_RESPONSE_STREAM_PORT` (OS-assigned)

### Prometheus rule — always required, independent of Frontend/Worker placement

`kube-prometheus-stack` is scheduled via AICR's `--system-node-selector`
regardless of where Frontend and Worker land (`recipes/registry.yaml`'s
`kube-prometheus-stack` entry pins it to the `system` node scheduling
group), so this rule is needed **even when Frontend and Worker are
co-located** — it is not part of the Frontend↔Worker relationship above.

Allow ingress on TCP `9090` (required for the `ai-service-metrics` conformance
check, which dials NKTP's `otel-lgtm`, and for `pod-autoscaling`, which dials
Prometheus when the recipe declares `kube-prometheus-stack`) from **every security group that can host the
conformance orchestrator Job** into the **Prometheus/system security
group**. NKTP's `otel-lgtm` runs on the same system node group, so the one
rule covers both. The orchestrator Job tolerates every taint (can schedule on any
node group) and only *prefers* — via best-effort `dependencyAffinity` — to
co-locate with Prometheus; on a fallback placement it can land on any
worker node. Every node group whose pods can host the orchestrator must
therefore be able to reach the Prometheus pod's IP on `9090`, including
Worker's security group even if Frontend and Worker are co-located and
otherwise need none of the rules above. On clusters with separate
customer/system ENI subnets (e.g. DGXC EKS), this means the Prometheus-side
SG must accept ingress from every other worker SG, not only from itself.

If the cluster has more than two worker security groups (e.g. a separate
inference node group), repeat the `9090` rule for each SG that can host the
orchestrator — on a fallback placement it may land on any of them.

### Inference gateway rule — for in-cluster clients on other node groups

The `agentgateway` proxy behind the inference gateway runs on the system node
group, and it listens on the Gateway listener port itself (`80` in AICR's
Gateway), not on a remapped high port. In-cluster clients on other node groups,
such as a workload on the GPU nodes calling the gateway's Service, reach that
port on the proxy pod directly. Allow ingress on the listener port from every
security group that hosts such clients into the **system security group**.
Otherwise their requests time out.

A NetworkPolicy on `agentgateway-system` must allow the same traffic. Unlike a
security group, it applies even when the client runs on the gateway's own node.

The `inference-gateway` conformance check does not need this rule when it can
find the proxy pods, which it does for AICR's agentgateway through the proxy
Service's selector. Its traffic probe is then scheduled onto a node running a
gateway proxy pod, so with AICR's single proxy replica its requests to the
gateway stay on that node. If the proxy Service has no selector or no live pod,
the probe is not pinned and may need this rule like any other client.

The check's test backends are not pinned to any node group. They run on any
node the validator's tolerations admit (every node when none are set), so the
gateway's hop to them can leave the system node group. Allow TCP `8080` from the
system security group into every security group that can host them, not only
the GPU group. On a cluster with another admitted node group, such as a
`cpu-worker` group, a rule on the GPU group alone still fails the check with
`did not reach the test backends`.

### Example

Using AICR's own `--system-node-selector`/`--accelerated-node-selector`
convention (Frontend on the system node group, Worker on the GPU node
group) as a concrete instance of the frontend/router vs. worker roles
above. `kube-prometheus-stack` is a third, separate group in the general
case — it lands on whatever `--system-node-selector` targets, which is
often but not always the same group as your Frontend (e.g. the demo's
Frontend runs on `cpu-worker`, not AICR's system group, so Prometheus
there is a distinct SG). Don't assume `FRONTEND_SG_ID` and
`PROMETHEUS_SG_ID` are the same without checking:

```shell
FRONTEND_NODEGROUP="cpu-worker"   # replace with your Frontend/router nodegroup
WORKER_NODEGROUP="gpu-worker"     # replace with your Worker nodegroup
SYSTEM_NODEGROUP="system-worker"  # replace with the nodegroup Prometheus runs on

# 1) Find SG IDs for the Frontend/router, Worker, and Prometheus nodegroups
aws ec2 describe-instances \
  --filters "Name=tag:eks:nodegroup-name,Values=${FRONTEND_NODEGROUP}" \
  --query "Reservations[0].Instances[0].SecurityGroups[*].GroupId" \
  --output text

aws ec2 describe-instances \
  --filters "Name=tag:eks:nodegroup-name,Values=${WORKER_NODEGROUP}" \
  --query "Reservations[0].Instances[0].SecurityGroups[*].GroupId" \
  --output text

aws ec2 describe-instances \
  --filters "Name=tag:eks:nodegroup-name,Values=${SYSTEM_NODEGROUP}" \
  --query "Reservations[0].Instances[0].SecurityGroups[*].GroupId" \
  --output text

# Set these from the step 1 output.
FRONTEND_SG_ID="sg-0123456789abcdef0"    # replace with the Frontend/router nodegroup SG
WORKER_SG_ID="sg-0fedcba9876543210"      # replace with the Worker nodegroup SG
PROMETHEUS_SG_ID="sg-0a1b2c3d4e5f60789"  # replace with the SYSTEM_NODEGROUP SG

# 2a) ZMQ KV-events: frontend/router → worker on 5557
aws ec2 authorize-security-group-ingress --group-id "${WORKER_SG_ID}" \
  --protocol tcp --port 5557 --source-group "${FRONTEND_SG_ID}"

# 2b) Request plane: frontend/router → worker (ephemeral range)
aws ec2 authorize-security-group-ingress --group-id "${WORKER_SG_ID}" \
  --protocol tcp --port 1024-65535 --source-group "${FRONTEND_SG_ID}"

# 2c) Response stream: worker → frontend/router (ephemeral range)
aws ec2 authorize-security-group-ingress --group-id "${FRONTEND_SG_ID}" \
  --protocol tcp --port 1024-65535 --source-group "${WORKER_SG_ID}"

# 3) Prometheus: always required, from every SG that can host the
#    conformance orchestrator -- worker-sg and frontend-sg here, but
#    repeat for any other worker security group in the cluster (this
#    rule applies even if Frontend and Worker are co-located and skip
#    rules 2a-2c above). PROMETHEUS_SG_ID is NOT assumed to equal
#    FRONTEND_SG_ID -- use the SG you found for SYSTEM_NODEGROUP above.
aws ec2 authorize-security-group-ingress --group-id "${PROMETHEUS_SG_ID}" \
  --protocol tcp --port 9090 --source-group "${WORKER_SG_ID}"

aws ec2 authorize-security-group-ingress --group-id "${PROMETHEUS_SG_ID}" \
  --protocol tcp --port 9090 --source-group "${FRONTEND_SG_ID}"
```
