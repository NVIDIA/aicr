# Support policy

What the operator supports, what has been qualified on hardware, and when a
qualification stops applying.

## Qualified profiles

No profile is qualified yet. A profile is supported only after it has run on
real hardware with a release, and its hardware, security and recovery evidence
is published. Simulators (envtest, kind) prove the operator's behavior, never
GPU, fabric, isolation or performance. GB200 is not claimed: it is a separate
profile that never inherits H100 evidence.

A release that qualifies a profile names the exact operator image and chart
digests it qualified, with the AICR image digest they were qualified against.

### In qualification

| Profile | AICR recipe | Still needed |
| --- | --- | --- |
| H100 on EKS, Ubuntu GPU nodes, training on Kubeflow | `h100-eks-ubuntu-training-kubeflow` | A run on hardware |
| H100 on GKE, Container-Optimized OS, training on Kubeflow | `h100-gke-cos-training-kubeflow` | Published security and recovery evidence. Artifact Registry, instead of the in-cluster registry, needs the `static` provider and a credential refresher you run |

## Versions

| Component | Supported | Tested in CI |
| --- | --- | --- |
| AICR | `>=1.3.0, <2.0.0`, enforced by the chart and checked against the version AICR records in its snapshot, recipe, bundle and evidence | v1.3.0 and v1.4.0 |
| Kubernetes | 1.34 or later (the chart's `kubeVersion`) | The newest 1.34 patch and 1.37 |
| Argo CD | v3.6.4 (Argo Helm chart 10.20.6), the release AICR's own CI pins | v3.6.4 |
| Deployment engine | Argo CD; a Flux adapter follows | — |
| Registry | The chart's in-cluster registry, the default; ECR through EKS Pod Identity or IRSA (`aws`); any OCI registry with administrator-provided credentials (`static`) | The in-cluster registry |
| Cluster shape | One homogeneous accelerator and OS profile per cluster, one `ClusterRuntime` | — |

**AICR.** v1 surfaces are frozen until v2, so any v1 release from the floor
on runs. The floor is v1.3.0 and moves only by decision, never with the
releases CI tests. CI tests one release of each of the newest three AICR
minors, ending at the release the operator is built against, and none below
the floor. A supported release outside that window is in range but
unqualified; release notes list the qualified ones. AICR v2 is a new contract
and needs a new operator.

**Kubernetes.** The floor is 1.34, the first release with DRA
`resource.k8s.io/v1` GA. It stays at 1.34 while managed providers offer
extended support for it, including after upstream end of life on 2026-10-27;
from then on it relies on provider patches. CI always tests the floor and the
newest upstream minor. The floor moves only through a design record. Each recipe
also declares its own Kubernetes constraint, which AICR checks.

**Argo CD.** The operator relies on Application fields and native OCI chart
sources confirmed on v3.6.4. It moves when AICR's pin moves.

## When qualification goes stale

A qualification covers exact identities. Change any of them and the result no
longer applies until the affected checks run again:

| Change | Effect |
| --- | --- |
| Any rebuild of the operator image or chart, or a changed manifest | New digests; nothing qualified carries over |
| Chart values that are deployment inputs (the AICR image, the validator images) | Unqualified until the profile runs with them |
| A different AICR image, even at the same version | Unqualified until the profile runs with it |
| The profile's hardware or software tuple: instance type, node image, kernel, driver, GPU Operator or DRA mode, fabric, workload image | The profile's evidence no longer applies |
| A new plan on a running cluster | Needs its own deployment validation; evidence from an earlier rollout, plan or run never satisfies it |

Evidence from a rollout that ran under the development approval bypass never
counts, and the operator records it as `qualifying: false`.

### Checking what you run

```shell
kubectl -n aicr-system get deployment aicr-operator -o jsonpath='{.spec.template.spec.containers[0].image}{"\n"}'
kubectl get clusterruntime cluster -o jsonpath='{.status.aicr.image}{"\n"}'
helm -n aicr-system get values aicr-operator --all | grep -A3 validatorImages
```

Compare the digests with the ones the release publishes and the profile's
published evidence.

### Evidence on a running cluster

With `spec.validation.deployment: Required`, each rollout runs AICR's
deployment validation and, when it passes, records the evidence reference on
the rollout. A run that ends on a transient AICR exit (5, 6, 7 or 9) is run
again, up to three runs in all, when it pushed no evidence, when its evidence
cannot be read as a verdict, or when its evidence records a pass. Evidence
that records failed or unfinished (`other`) checks, or a phase in which no
check passed, ends the rollout `Failed` on that run, as does any other failed
run or a third transient exit; while the registry cannot be asked for the
evidence, no new run starts
([troubleshooting](troubleshooting.md#validation)). Only the last run's
evidence is recorded:

```shell
kubectl get runtimerollouts -l operator.aicr.run/outcome=Succeeded \
  -o custom-columns='NAME:.metadata.name,EVIDENCE:.metadata.annotations.operator\.aicr\.run/evidence'
```

The reference is the operator's binding statement, pushed next to AICR's
evidence in your registry's `evidence/` repository. It binds AICR's evidence to
the runtime, rollout, plan digest, operator and AICR image digests, snapshot,
chart and validator digests, and the approval. Without a signing key, evidence
is unsigned: your registry's access control and the recorded digest are its
integrity boundary. With `validation.signingKey`, AICR signs it with your KMS
key, and the binding records the key's fingerprint
(`aicrEvidence.keyFingerprint`); check the signature with `aicr evidence
verify --key`. Key-signed evidence is for your own use: AICR's upstream
evidence gate accepts only keyless signatures.
