# AICR v1.4.0 golden fixtures

Produced on 2026-12-01 by the pinned AICR image
`ghcr.io/nvidia/aicr@sha256:7589bf9c78a02960baef8fe8d9560bd93d57ed8d58b1e751c7b34cda1848c0df`
(v1.4.0, commit `6760b11`), unmodified, for the lane criteria.

| Fixture | Produced by |
| --- | --- |
| `recipe-h100-eks-ubuntu-training-kubeflow.json` | `aicr recipe --service eks --accelerator h100 --os ubuntu --intent training --platform kubeflow --format json` |
| `recipe-h100-eks-ubuntu-training.json` | The same without `--platform` |
| `recipe-h100-gke-cos-training-kubeflow.json` | `aicr recipe --service gke --accelerator h100 --os cos --intent training --platform kubeflow --gke-tcpxo-interfaces eth1=pilot-gpu-nic-0,eth2=pilot-gpu-nic-1,eth3=pilot-gpu-nic-2,eth4=pilot-gpu-nic-3,eth5=pilot-gpu-nic-4,eth6=pilot-gpu-nic-5,eth7=pilot-gpu-nic-6,eth8=pilot-gpu-nic-7 --format json` |
| `upgrade-check-v1.3.0-to-v1.4.0-eks.json` | `aicr upgrade-check --from <v1.3.0 EKS lane recipe> --to <v1.4.0 EKS lane recipe> --deployer argocd --format json --fail-on-error=false`: kai-scheduler and kubeflow-trainer `blocked`, aws-ebs-csi-driver and nvsentinel `manual`, the other five `safe` |
| `upgrade-check-v1.3.0-to-v1.4.0-gke.json` | The same for the GKE lane recipes, which have no aws-ebs-csi-driver |
| `upgrade-check-eks-training-to-kubeflow.json` | `aicr upgrade-check` from the training recipe to the training + kubeflow recipe (an added component) |
| `bundle-h100-eks-ubuntu-training-kubeflow/` | `aicr bundle --recipe <EKS lane recipe> --deployer helm --readiness-hooks`: the same file selection as the v1.3.0 fixture, and the full top-level listing (`LISTING.txt`) |
| `snapshot-rbac/` | `aicr snapshot --add-roles-to-service-account aicr-snapshot-agent --namespace aicr-discovery` from the same image, run on 2026-12-02: the agent's Role (`01-role.yaml`) and ClusterRole (`03-clusterrole.yaml`), whose rules the chart grants; the bindings it also writes are left out |

Notes:

- The `<v1.3.0 ... lane recipe>` inputs are the v1.3.0 fixtures in `../v1.3.0/`.
- Against v1.3.0 the lane recipes resolve the same components in the same
  namespaces. aws-ebs-csi-driver moves from 2.59.0 to 2.68.1 (EKS only),
  cert-manager from v1.20.2 to v1.20.5, gpu-operator from v26.7.2 to v26.7.3,
  kai-scheduler from v0.16.9 to v0.18.8, kube-prometheus-stack from 84.5.0 to
  88.6.5, kubeflow-trainer from 2.2.0 to 2.4.0, nodewright-operator from
  v0.21.0 to v0.22.0, nvsentinel from v1.31.0 to v1.32.0 and
  prometheus-operator-crds from 28.0.1 to 31.0.1.
- Both `blocked` verdicts stop the operator's transition with
  `TransitionBlocked`. kai-scheduler crosses three recorded boundaries
  (`reason: multiple-boundaries`, `stoppedAt: =0.17.1`). kubeflow-trainer's
  record blocks the move from 2.2.0, which upstream requires to land on 2.3.0
  first.
- aws-ebs-csi-driver's record holds `verify-taint` after its `apply` step;
  nvsentinel's ends with its `apply` step, so nothing is held after it.
- The bundle has the same folders as the v1.3.0 fixture (`LISTING.txt`).
- `schemas/` holds AICR's published `RecipeResult` and `Snapshot` schemas from
  the same commit. Against v1.3.0, `RecipeResult` adds the `gb10`
  accelerator and `crdOwnership` under `metadata.artifacts`, which the lane
  recipes do not carry; `Snapshot` is unchanged.
- No snapshot JSON fixture: the operator's snapshot parsing is unchanged, and
  the v1.3.0 snapshot fixtures still cover it.
