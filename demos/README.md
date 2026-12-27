# Demos

Runbooks for testing and demonstrating AICR end-to-end workflows. Most run
against live clusters; [query.md](query.md) and [dynamic.md](dynamic.md) need
no cluster, and [recipe-data-architecture.md](recipe-data-architecture.md)
needs one only for its snapshot step.

## Available Demos

| Demo | Description |
|------|-------------|
| [AICR video series](videos/README.md) | One-minute walkthroughs with editable sources and local rebuild instructions |
| [cuj1-training.md](cuj1-training.md) | CUJ1 (training) - EKS + GKE end-to-end, plus a config-driven GKE + signed-evidence variant |
| [cuj1-slinky-slurm.md](cuj1-slinky-slurm.md) | CUJ1 - Slinky Slurm on EKS / GKE / Kind (recipe → bundle → validate → `srun`) |
| [slinky-slurm-demo.html](slinky-slurm-demo.html) | CUJ1 Slinky Slurm — slide deck |
| [runai-platform-demo.html](runai-platform-demo.html) | Run:ai platform (`--platform runai`, Preview) — slide deck with terminal recordings: recipe, bundle, install, Connected, a PyTorchJob. Dated capture (2026-11-17) of a live GKE H100 run |
| [cuj2-inference.md](cuj2-inference.md) | CUJ2 (inference) - EKS + GKE end-to-end with the Dynamo platform |
| [cuj2-demo.md](cuj2-demo.md) | CUJ2 (inference) - Annotated slide-style demo walkthrough (training vs inference) |
| [recipe-data-architecture.md](recipe-data-architecture.md) | Recipe metadata system: inheritance, criteria matching, deployment order, runtime external data |
| [validation-acceptance.md](validation-acceptance.md) | Validation acceptance runbook (snapshot/recipe/bundle/validate across all phases) |
| [end-to-end-cli.md](end-to-end-cli.md) | End-to-end CLI demo (includes the runtime external-data `--data` flow) |
| [query.md](query.md) | Querying hydrated recipes with dot-path selectors |
| [evidence.md](evidence.md) | Recipe evidence demo (validate emit + verify) |
| [evidence-demo-slides.html](evidence-demo-slides.html) | Recipe evidence demo — slide deck |
| [evidence-demo.sh](evidence-demo.sh) | Interactive split-leg evidence walkthrough (validate with cluster access → publish with Sigstore and registry access → verify) |
| [provenance.md](provenance.md) | Binary & image SLSA provenance demo (verify, SBOM, Rekor, in-cluster enforcement) |
| [provenance-demo-slides.html](provenance-demo-slides.html) | Build provenance — slide deck |
| [provenance-demo.sh](provenance-demo.sh) | Interactive consumer-side verification walkthrough |
| [bundle-attestation.md](bundle-attestation.md) | Bundle attestation demo (`aicr bundle --attest` + `aicr verify` trust levels) |
| [bundle-attestation-demo-slides.html](bundle-attestation-demo-slides.html) | Bundle attestation — slide deck |
| [bundle-attestation-demo.sh](bundle-attestation-demo.sh) | Interactive bundle sign + verify + tamper walkthrough |
| [third-party-catalog.md](third-party-catalog.md) | Third-party catalog demo (publish and sign a partner catalog, gate its recipes on signed evidence) |
| [third-party-catalog-demo.sh](third-party-catalog-demo.sh) | Interactive partner-to-consumer walkthrough with a local KMS emulator and registry (Linux only, no cluster) |
| [dynamic.md](dynamic.md) | Dynamic install-time values (cluster-values.yaml split, install-time override, OCI artifact) |
| [private-signing.md](private-signing.md) | Private/enterprise signing & verification (self-hosted Sigstore, KMS-backed, headless OIDC) |
| [examples/CUJ2-Test-Report.md](examples/CUJ2-Test-Report.md) | Dated historical capture (2026-03-13) of a CUJ2 inference run — example test report, not a runbook |

## KubeCon NA 2026: Presentation and Demos

Recordings from the KubeCon + CloudNativeCon North America 2026 talk *One Recipe,
Five Clouds, One Query: Portable GPU Configuration with a Queryable Audit Layer*,
captured on a real EKS GB300 cluster with AICR v1.1.0.
Slides: [kubecon-na-2026-one-recipe-five-clouds-one-query.pdf](https://cdn.jsdelivr.net/gh/NVIDIA/aicr@main/demos/kubecon-na-2026-one-recipe-five-clouds-one-query.pdf)
opens in your browser, where the play buttons on slides 15 and 25 start the demos
([view on GitHub](kubecon-na-2026-one-recipe-five-clouds-one-query.pdf); its viewer does not follow PDF links).

**End-to-end workflow (2:13).** Install, snapshot, recipe, a signed bundle and its
verification, deploy, and validation across the deployment, conformance, and
performance phases. The deploy chapter replays the output of a `deploy.sh` dry run,
because the cluster was already deployed; every other step ran against the cluster.

https://github.com/user-attachments/assets/ca147a43-e5fc-49f7-85d0-9f210b8abf7c

**Audit trail (1:34).** `aicr query`, `aicr diff`, `aicr upgrade-check`, and
`aicr evidence verify` on the same cluster.

https://github.com/user-attachments/assets/77127851-16d9-4e71-92d7-464f26928685

## Workload Samples

Deployable manifests used by the demos above and by conformance evidence collection. Each carries its prerequisites and setup commands in its header.

| Sample | Description |
|--------|-------------|
| [workloads/inference/vllm-agg.yaml](workloads/inference/vllm-agg.yaml) | Dynamo vLLM aggregated inference (DynamoGraphDeployment); pulls an ungated Hugging Face model, no credential required. Submits to the KAI `dynamo` queue that `dynamo-platform` creates, so it ships no `Queue` of its own. Pins the Frontend to a `nodeGroup=cpu-worker` pool and the decode worker to `nodeGroup=gpu-worker`. |
| [workloads/inference/chat-server.sh](workloads/inference/chat-server.sh) + [chat.html](workloads/inference/chat.html) | Browser chat UI for the `vllm-agg` frontend: port-forwards the service and serves the UI on <http://127.0.0.1:9090/chat.html> |
| [workloads/inference/nim-chat-server.sh](workloads/inference/nim-chat-server.sh) + [nim-chat.html](workloads/inference/nim-chat.html) | The same chat UI for the `llama-3-2-1b` NIMService; set `NAMESPACE` / `SERVICE` to target another NIM |
| [workloads/inference/nimservice-llama-3-2-1b.yaml](workloads/inference/nimservice-llama-3-2-1b.yaml) | NIM inference via the NGC model path; requires two secrets as written — `ngc-api-secret` (`authSecret`, holding `NGC_API_KEY` for model download) and `ngc-pull-secret` (`image.pullSecrets`, for the `nvcr.io` pull) |
| [workloads/inference/nimservice-hf-nocred.yaml](workloads/inference/nimservice-hf-nocred.yaml) | NIM inference via an `hf://` model; no NGC credential required (see [NIM workload credentials](../docs/user/component-catalog.md#nim-workload-credentials)) |
| [workloads/inference/vllm-metrics-test.yaml](workloads/inference/vllm-metrics-test.yaml) | Standalone vLLM server with a Prometheus ServiceMonitor, used for AI Service Metrics evidence collection; no credential required |
| [workloads/training/gke-nccl-test-tcpxo.yaml](workloads/training/gke-nccl-test-tcpxo.yaml) | NCCL all-reduce bandwidth test for GKE TCPXO fabric |

## Recording Test Runs

Use the `script` command to capture a terminal session for sharing or archival:

```shell
script session.log
# ... run demo steps ...
exit  # stops recording
```

The raw log contains terminal escape codes from your shell prompt. Extract key events with:

```shell
cat session.log \
  | sed 's/\x1b\[[0-9;]*[a-zA-Z]//g' \
  | sed 's/\x1b\][^\x07\x1b]*[\x07]//g' \
  | sed 's/\x1b\][^\x1b]*\x1b\\//g' \
  | sed 's/\x1b[()][A-Z0-9]//g' \
  | sed 's/\x1b\[[?][0-9;]*[a-zA-Z]//g' \
  | sed 's/\x0d//g; s/\x07//g; s/\x08//g; s/\x0f//g' \
  | grep -E '^\[cli\]|^Installing |^Deploying |^Deployment |^Error|^Script '
```

This strips ANSI escape codes and filters to AICR log lines, deploy script progress, and errors.

### Writing a Test Report

From the cleaned output, create a markdown report covering:

1. **Environment** - AICR version, cluster type, node counts, OS
2. **Steps executed** - commands and key output for each step
3. **Validation results** - table of phases, pass/fail counts, per-validator status
4. **Workload verification** - pod status, API response
5. **Issues found** - any failures, workarounds, or bugs discovered

See [examples/CUJ2-Test-Report.md](examples/CUJ2-Test-Report.md) for an example.
