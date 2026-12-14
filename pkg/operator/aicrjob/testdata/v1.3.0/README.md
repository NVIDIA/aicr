# AICR v1.3.0 golden fixtures

Produced on 2026-11-22 by the pinned AICR image
`ghcr.io/nvidia/aicr@sha256:4c7ac0f9461c14b7d9a4e86d7742b968a25149ed83bcbc52cd87e11d22871304`
(v1.3.0, commit `d349348`), unmodified, for the lane criteria, except the
snapshot JSON and registry fixtures, which say how they were made. v1.3.0 is the
lowest supported release.

| Fixture | Produced by |
| --- | --- |
| `recipe-h100-eks-ubuntu-training-kubeflow.json` | `aicr recipe --service eks --accelerator h100 --os ubuntu --intent training --platform kubeflow --format json` |
| `recipe-h100-eks-ubuntu-training.json` | The same without `--platform` |
| `recipe-h100-gke-cos-training-kubeflow.json` | `aicr recipe --service gke --accelerator h100 --os cos --intent training --platform kubeflow --gke-tcpxo-interfaces eth1=pilot-gpu-nic-0,eth2=pilot-gpu-nic-1,eth3=pilot-gpu-nic-2,eth4=pilot-gpu-nic-3,eth5=pilot-gpu-nic-4,eth6=pilot-gpu-nic-5,eth7=pilot-gpu-nic-6,eth8=pilot-gpu-nic-7 --format json` |
| `upgrade-check-v1.2.0-to-v1.3.0-eks.json` | `aicr upgrade-check --from <v1.2.0 EKS lane recipe> --to <v1.3.0 EKS lane recipe> --deployer argocd --format json --fail-on-error=false`: kube-prometheus-stack and nvsentinel `manual`, nodewright-operator `safe`, nktp added |
| `upgrade-check-v1.2.0-to-v1.3.0-gke.json` | The same for the GKE lane recipes, with the same verdicts |
| `upgrade-check-eks-training-to-kubeflow.json` | `aicr upgrade-check` from the training recipe to the training + kubeflow recipe (an added component) |
| `bundle-h100-eks-ubuntu-training-kubeflow/` | `aicr bundle --recipe <EKS lane recipe> --deployer helm --readiness-hooks --system-node-selector pool=system --system-node-toleration dedicated=system:NoSchedule --accelerated-node-selector pool=gpu --accelerated-node-toleration nvidia.com/gpu:NoSchedule`, rendered again on 2026-12-02 with that placement: every release's values, its wrapper charts, `bundle-info.yaml`, the bundle's `recipe.yaml`, and the full top-level listing (`LISTING.txt`) |
| `registry-node-scheduling.json` | The `nodeScheduling` of every EKS lane recipe component in `recipes/registry.yaml` at tag v1.3.0, keyed by component, keys sorted |
| `snapshot-kind-no-gpu.json` | `aicr snapshot` from AICR v1.0.0 in exact-ServiceAccount mode on a kind v1.37 node without GPUs (`make operator-e2e`), keys sorted, with `metadata.version` set to `1.3.0`. The `Snapshot` schema is the same in v1.0.0, v1.3.0 and v1.4.0 |
| `snapshot-eks-amazonlinux.json` | `snapshot-kind-no-gpu.json` edited to an EKS node on Amazon Linux 2023: the K8s node provider, OS image, kernel and OS release, with AICR's fingerprint to match. Not a capture; AICR relaxes `os=amazonlinux` to `any` unless the OS is stated |
| `snapshot-eks-pre-driver.json` | `snapshot-kind-no-gpu.json` edited to an EKS Ubuntu node before the GPU stack: no GPU feature-discovery labels, the GPU hardware subtype reporting a PCI-detected H100 (`model: h100`), with AICR's fingerprint to match. Not a capture |
| `snapshot-rbac/` | `aicr snapshot --add-roles-to-service-account aicr-snapshot-agent --namespace aicr-discovery` from the same image, run on 2026-12-02: the agent's Role (`01-role.yaml`) and ClusterRole (`03-clusterrole.yaml`), whose rules the chart grants; the bindings it also writes are left out |

Notes:

- The `<v1.2.0 ... lane recipe>` inputs were the v1.2.0 fixtures, removed
  when the supported floor moved to v1.3.0.
- Against v1.2.0 the lane recipes add nktp 0.2.0; kube-prometheus-stack moves
  from 84.4.0 to 84.5.0, nodewright-operator from v0.20.0 to v0.21.0 and
  nvsentinel from v1.28.0 to v1.31.0.
- kube-prometheus-stack's record names no `apply` step (`export`, `upgrade`,
  `clean-up`), so the operator holds all three steps for acknowledgement after
  the apply. `export` still has to happen before approving, since the upgrade
  removes what it preserves; `docs/operator/operations.md` gives the order. nvsentinel's record ends with its `apply` step, so nothing is held
  after it.
- The bundle adds the nktp folder, so the numbered folder names after it
  differ from the v1.2.0 fixture (`LISTING.txt`).
- Against v1.0.0's registry, `registry-node-scheduling.json` adds nktp and
  changes kube-prometheus-stack's paths.
- `schemas/` holds AICR's published `RecipeResult` and `Snapshot` schemas from
  the same commit. Against v1.2.0, `RecipeResult` adds the optional
  `metadata.artifacts` and `metadata.rdmaNamespaceMode`; `Snapshot` is
  unchanged.
- The snapshot JSON fixtures were captured or edited for v1.0.0 and moved
  here with the floor. Only the release stamp the version gate checks changed.
