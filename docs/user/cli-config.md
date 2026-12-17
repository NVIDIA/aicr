# CLI Configuration File (AICRConfig)

`AICRConfig` is a Kubernetes-style YAML/JSON document that captures the inputs
to the five workflow commands — `aicr snapshot`, `aicr recipe`, `aicr bundle`,
`aicr validate`, and `aicr verify` — so an end-to-end run version-controls as a
single file instead of a shell script full of flags. Each command accepts it
through the same `--config` flag:

```shell
aicr snapshot --config aicr-config.yaml
aicr recipe   --config aicr-config.yaml
aicr bundle   --config aicr-config.yaml
aicr validate --config aicr-config.yaml
aicr verify   ./my-bundle --config aicr-config.yaml   # bundle dir is positional
```

The first four are the producer pipeline; `spec.verify` is the consumer side, so
one document can carry both how an artifact is built and the trust floor a
downstream consumer enforces against it.

This page documents the complete document schema in one place. The
[CLI Reference](cli-reference.md) shows per-command usage in its
[Snapshot](cli-reference.md#snapshot-config-file-mode),
[Recipe](cli-reference.md#config-file-mode-recommended),
[Validate](cli-reference.md#validate-config-file-mode),
[Bundle](cli-reference.md#bundle-config-file-mode), and
[Verify](cli-reference.md#verify-config-file-mode) config-file-mode sections.
The schema's source of truth is
[`pkg/config`](https://github.com/NVIDIA/aicr/tree/main/pkg/config).

## Document Envelope

```yaml
kind: AICRConfig               # required, exactly this value
apiVersion: aicr.run/v1beta1   # required; the only accepted value
metadata:
  name: gke-h100-training      # optional, identifying only
spec:
  snapshot: {}                 # each section optional —
  recipe: {}                   # at least ONE must be present
  bundle: {}
  validate: {}
  verify: {}
```

Each `spec.*` section is optional and each command reads only its own section,
so a file may carry just one section or any combination. A document with none
of the five sections is rejected.

Reading is per-command; **validation is not**. Every section present in the file
is checked when the file loads, whichever command loaded it — so a malformed
`spec.bundle` fails `aicr snapshot --config` too, naming the spec path that is
wrong. Keep that in mind for a single document spanning several sections: an
error can name a section the running command never reads.

`AICRConfig` is an authored file, so its `apiVersion` is yours to set. The
value is `aicr.run/v1beta1`, and as of v1.0.0 it is the only one accepted: the
superseded `aicr.run/v1alpha2` was read-with-a-warning in v0.22 and is rejected
now, as are empty and unknown values. A config still carrying it must be edited
by hand — AICR has no conversion layer. The full release-by-release table
is in
[Catalog and binary compatibility](../integrator/data-extension.md#catalog-and-binary-compatibility);
the policy behind it is
[ADR-022](https://github.com/NVIDIA/aicr/blob/main/docs/design/022-artifact-maturity-and-deprecation.md).

## Loading, Precedence, and Secrets

**Sources.** `--config` accepts a local file path or an HTTP/HTTPS URL
(format detected from the extension; fetches are timeout- and size-bounded).
ConfigMap `cm://` URIs are intentionally rejected — extract the data with
`kubectl` and pass the resulting file.

**Precedence.** A CLI flag always wins over the matching config field. For
slice and map fields (tolerations, selectors, `--set`), a flag given on the
command line **replaces** the file's value; it does not append.

**Nil vs. empty.** For agent selectors and tolerations, omitting the field
entirely (nil) inherits the compiled-in defaults (`tolerations` defaults to
*tolerate all taints*), while an explicit empty value (`{}` / `[]`) clears the
default. Several booleans are tri-state for the same reason: absent means
"inherit the CLI default", an explicit `false` is an opt-out
(`spec.validate.execution.failOnError`, `strictResults`, `failFast`,
`spec.snapshot.execution.privileged`, `spec.recipe.criteriaStrict`,
`spec.validate.evidence.*`). `spec.recipe.requireEvidence` is tri-state too,
but an explicit `false` does not turn off `AICR_REQUIRE_EVIDENCE` when that
variable is already on.

**Secrets are never part of the schema.** The cosign OIDC identity token used
by attestation and evidence push is deliberately absent — supply it via the
`COSIGN_IDENTITY_TOKEN` environment variable or the `--identity-token` flag.

## Complete Example

```yaml
kind: AICRConfig
apiVersion: aicr.run/v1beta1
metadata:
  name: eks-h100-training
spec:
  snapshot:
    output:
      path: snapshot.yaml            # same shape as -o
      format: yaml                   # yaml | json | table
      template: ""                   # optional Go template path
    agent:                           # in-cluster snapshot Job pod
      namespace: aicr-validation
      image: ""                      # default: matches the CLI version (:latest on dev/-next builds)
      imagePullSecrets: []
      # jobName is an optional PREFIX, not a name — the run ID is always
      # appended. serviceAccountName is exact-if-exists: an existing
      # ServiceAccount of exactly that name is used verbatim and the run
      # then creates and deletes NO RBAC; otherwise it is a prefix too.
      # Omit both to take the run-scoped defaults.
      nodeSelector:
        nodeGroup: gpu-worker
      tolerations:
        - dedicated=gpu-workload:NoSchedule
      requireGpu: false
      runtimeClassName: ""           # mutually exclusive with requireGpu
      os: ""                         # ubuntu | rhel | cos | amazonlinux | ol | talos | sles | rocky
      requests: ""                   # "cpu=500m,memory=1Gi"
      limits: ""
    execution:
      timeout: 5m
      noCleanup: false
      privileged: true               # false for PSS-restricted namespaces
      maxNodesPerEntry: 0            # 0 = unlimited topology entries

  recipe:
    criteria:                        # mutually exclusive with input.snapshot
      service: eks
      accelerator: h100
      intent: training
      os: ubuntu
      platform: kubeflow
      nodes: 2
    profile: ""                      # optional name=value; empty uses the declared default
    # configuration:                 # typed desired-state inputs (not matched on)
    #   slurm:                       # only valid when the resolved recipe platform is slurm
    #     accounting:
    #       mode: disabled           # disabled | customer-managed | aicr-provided
    #   gke:                         # only valid for the h100 gke-cos kubeflow training leaf
    #     tcpxoInterfaces:           # required when that leaf ships torch-distributed-tcpxo;
    #       - {interfaceName: eth1, network: <cluster>-gpu-nic-0}  # ordered eth1..eth8 (8 entries);
    #                                                          # names from the cluster provisioner
    # input:
    #   snapshot: snapshot.yaml      # derive criteria from a snapshot instead
    output:
      path: recipe.yaml
      format: yaml                   # yaml | json | table
    data: ""                         # optional data-overlay dir/archive
    criteriaStrict: false            # reject criteria outside the embedded catalog
    requireEvidence: false           # reject a resolved recipe with no committed pointer

  bundle:
    input:
      recipe: recipe.yaml            # must match recipe.output.path when both set
    output:
      target: ./bundles              # local dir, oci:// URI, or oci-layout:<dir>[:tag]
      imageRefs: ""                  # external digest file; OCI output only
    deployment:
      deployer: helmfile             # helm | helmfile | argocd | argocd-helm | flux | terraform | fleet
      repo: ""
      set: []                        # value overrides, "key:path=value"
      dynamic: []
      vendorCharts: false
      appName: ""                    # argocd parent Application name override
      # argocd:                      # argocd / argocd-helm only (rejected with helmfile above); omitted key = unset
      #   namePrefix: tenant-a-      # child Application name prefix
      #   destinationServer: https://prod.example.com:6443  # child destination; default in-cluster
      #   project: gpu-infra         # child project; default "default"
      #   cascadeDelete: true        # finalizer on parent and children
      #   syncRetry:                 # spec.syncPolicy.retry on every child
      #     limit: 20                # required when backoff is set; 0 disables retries
      #     backoff:                 # omitted fields keep Argo CD's defaults
      #       duration: 30s
      #       factor: 2
      #       maxDuration: 5m       # must not be less than duration
    scheduling:
      systemNodeSelector: {}
      systemNodeTolerations: []
      acceleratedNodeSelector:
        nodeGroup: gpu-worker
      acceleratedNodeTolerations:
        - nvidia.com/gpu=present:NoSchedule
      draEvictionNodeLabel: nvidia.com/dra-kubelet-plugin=true
      workloadGate: ""
      workloadSelector: {}
      nodes: 2
      sizeMemory: false               # lower sized controllers' memory for the nodes count; needs nodes
      storageClass: ""
      sharedStorageClass: ""          # RWX class for opt-in shared filesystems
    runtimeMetrics:
      series: []                      # metric name patterns the runtime Prometheus keeps
      namespaces: []                  # namespaces whose monitors it loads
    attestation:
      enabled: false
      certificateIdentityRegexp: ""
      oidcDeviceFlow: false
      fulcioURL: ""                  # private Sigstore overrides; empty = public good
      rekorURL: ""
      signingKey: ""                 # KMS key ref (awskms:// | gcpkms:// | ...); empty = keyless OIDC
    registry:                        # OCI transport for oci:// push
      insecureTLS: false
      plainHTTP: false

  validate:
    input:
      recipe: recipe.yaml
      snapshot: snapshot.yaml
    agent:                           # same nil-vs-empty semantics as snapshot.agent
      namespace: aicr-validation
      image: ""
      imagePullSecrets: []
      # Optional; omitted here so the defaults apply (both aicr-validate).
      # jobName is always a prefix with the run ID appended;
      # serviceAccountName is exact-if-exists — an existing ServiceAccount
      # of exactly that name is used verbatim and the run creates no RBAC.
      # validatorServiceAccountName (omitted: per-run RBAC) runs the
      # validator Jobs as an existing, administrator-bound ServiceAccount.
      nodeSelector:
        nodeGroup: gpu-worker
      tolerations:
        - nvidia.com/gpu=present:NoSchedule
      requireGpu: false
    execution:
      phases: [deployment, conformance, performance]
      skipChecks: []                 # checks this run cannot satisfy; empty = run them all
      failOnError: true              # tri-state; absent = CLI default (true)
      strictResults: false           # tri-state; absent = CLI default (false)
      failFast: false
      noCluster: false
      noCleanup: false
      timeout: 5m                    # aicr validate: live-capture agent Job only; inert here (input.snapshot is set)
    scale:                           # --phase scale only; see the note below on keeping it in its own file
      environment: ""                # cluster the scale run is measured on; required for a live scale run
      runnerNodeSelector: {}         # hard placement of the scale runner pod alone
    evidence:
      cncf:                          # CNCF AI Conformance submission directory
        dir: ./submission            # must be absent or empty; written only when complete
        cncfSubmission: true         # dir and cncfSubmission require each other
        notApplicable: {}            # conditional MUST id -> justification (only cluster_autoscaling)
        vendor:                      # PRODUCT.yaml metadata; required for a submission run
          name: Example Vendor       # exactly as listed under CNCF Members in the landscape
          platformName: Example Platform
          platformVersion: 1.0.0
          description: One sentence describing the offering.
          contactEmail: maintainers@example.com
          websiteUrl: https://example.com/platform
          documentationUrl: https://example.com/platform/docs
          repoUrl: ""                # optional
          productLogoUrl: https://example.com/platform/logo.svg
          k8sConformanceUrl: https://github.com/cncf/k8s-conformance/tree/master/v1.37/example-platform
        documented: {}               # requirement id -> {evidence: [urls], notes} for a requirement the run only observed
        conformanceVersion: ""       # explicit checklist (v1.35-v1.37); empty follows the cluster's minor exactly
      attestation:                   # recipe-evidence bundle (ADR-007)
        out: ./attestation           # directory; setting this enables the path
        bom: ""
        push: ""                     # OCI ref to push the signed bundle
        plainHTTP: false
        insecureTLS: false
  verify:                            # consumer side: policy for `aicr verify`
    policy:                          # assertions checked after verification
      minTrustLevel: verified        # unknown | unverified | attested | verified | max
      requireCreator: ci@myorg.example.com
      cliVersionConstraint: ">= 0.16.0"
    trust:                           # material verification runs against
      certificateIdentityRegexp: ""  # when set, must BEGIN with https://github.com/NVIDIA/aicr/
      key: ""                        # KMS URI or local PEM public-key path
      trustRoot: ""                  # private Sigstore trusted_root.json
```

## Field Reference

### spec.snapshot

Inputs to `aicr snapshot`. There is no input section — the snapshot is
produced from the live cluster.

| Field | Type | Notes |
|-------|------|-------|
| `output.path` | string | Output file path (same as `-o`) |
| `output.format` | string | `yaml` \| `json` \| `table` |
| `output.template` | string | Optional Go template path |
| `agent.*` | object | In-cluster capture Job pod: `namespace`, `image`, `imagePullSecrets`, `jobName`, `serviceAccountName`, `nodeSelector`, `tolerations`, `requireGpu`, `runtimeClassName` (mutually exclusive with `requireGpu`), `os`, `requests`, `limits`. Mirrors `spec.validate.agent` so one file pins matching placement for both |
| `agent.jobName` | string | Optional **prefix**, never an exact name — the run ID is always appended (`<prefix>-<run-id>`). Omit it unless you need a custom prefix (default: `aicr`) |
| `agent.serviceAccountName` | string | Optional and **exact-if-exists**, so unlike `jobName` it is not always a prefix. When a ServiceAccount of exactly this name already exists in `agent.namespace`, the pod runs as it verbatim, the run creates and deletes **no** ServiceAccount, Role, RoleBinding, ClusterRole, or ClusterRoleBinding, it leaves the namespace untouched (no create, no label change), and per-run permission isolation is waived — concurrent runs share that identity's persistent grants. When it does not exist, the value is a prefix, the run ID is appended (`<prefix>-<run-id>`), and the run owns a full run-scoped RBAC set it deletes at cleanup. Omitting the field is not the same as writing `aicr` into it: an omitted name is never probed, so the run always takes the run-scoped `aicr-<run-id>`. See [Using an existing ServiceAccount](agent-deployment.md#using-an-existing-serviceaccount-irsa-and-workload-identity) |
| `execution.timeout` | duration string | e.g. `5m` |
| `execution.noCleanup` | bool | Keep the capture Job after completion |
| `execution.privileged` | bool (tri-state) | Set `false` for PSS-restricted namespaces |
| `execution.maxNodesPerEntry` | int | `0` = unlimited topology entries |

### spec.recipe

Inputs to `aicr recipe`. `criteria` and `input.snapshot` are **mutually
exclusive** — query by criteria or derive from a snapshot, not both.

| Field | Type | Notes |
|-------|------|-------|
| `criteria.service` / `.accelerator` / `.intent` / `.os` / `.platform` | string | Same names and values as the CLI flags |
| `criteria.nodes` | int | Target GPU node count |
| `profile` | string | Optional configuration profile selection in `name=value` form. Empty applies the resolved declaration's default. |
| `configuration.slurm.accounting.mode` | string | Slurm accounting ownership: `disabled` (default) \| `customer-managed` \| `aicr-provided`; mirrors `--slurm-accounting-mode`. Only valid when the resolved recipe platform is `slurm` (whether from `criteria.platform`, a snapshot, or `--platform`) — an explicit mode (even `disabled`) on any other platform is rejected with `INVALID_REQUEST` |
| `configuration.runtimeInventory.mode` | string | Runtime AI inventory (`k8s-aibom`) selection: `enabled` \| `disabled`; mirrors `--runtime-inventory` |
| `configuration.gke.tcpxoInterfaces` | []object | Ordered `interfaceName`/`network` pairs (eth1–eth8) for the `torch-distributed-tcpxo` runtime; mirrors `--gke-tcpxo-interfaces` |
| `input.snapshot` | string | Snapshot path to derive the recipe from |
| `output.path` | string | Recipe output path |
| `output.format` | string | `yaml` \| `json` \| `table` |
| `data` | string | External catalog directory (same as `--data`); layered over embedded data by default |
| `externalOnly` | bool | Use only `data`, without embedded catalog reads, merges or fallbacks. Requires `data` or `--data`; explicit `--external-only=false` overrides this setting |
| `catalogs` | []string | Catalogs to compose by graph union, the config form of the repeatable `--with`. Each entry is `nvidia` (the built-in catalog) or a catalog directory whose `registry.yaml` declares `metadata.name`. `--with` on the command line replaces the list. `data`, when set, is layered over the composition. Each entry is used whole, so a path may contain a comma. Mutually exclusive with `externalOnly`; `bundle --attest` rejects it when an entry is a directory; `recipe validate` rejects it, because it checks one file or one `--data` directory |
| `criteriaStrict` | bool (tri-state) | Reject criteria values outside the embedded catalog; mirrors `--criteria-strict` / `AICR_CRITERIA_STRICT` (any of the three enables it) |
| `requireEvidence` | bool (tri-state) | Reject a resolved recipe with no committed evidence pointer; mirrors `--require-evidence` / `AICR_REQUIRE_EVIDENCE` (any of the three enables it). A false value does not turn off an environment value that is already on. A resolve that uses `data` or `--data` fails, even when the leaf overlay stays embedded. Applies to `aicr recipe` and `aicr query`; `aicr query --recipe` is rejected while it is on |

### spec.bundle

Inputs to `aicr bundle`.

| Field | Type | Notes |
|-------|------|-------|
| `input.recipe` | string | Recipe to bundle |
| `output.target` | string | Local directory, `oci://` URI, or `oci-layout:<dir>[:tag]` OCI image layout (see [OCI Layout Output](cli-reference.md#oci-layout-output)) |
| `output.imageRefs` | string | Optional external image-reference output file for an OCI `output.target` only. Local output is rejected. Its parent must be an existing real directory, and the target must be outside and not aliased to the planned or completed bundle. The target, including that it can be written, is checked before the bundle is generated. |
| `deployment.deployer` | string | Deployer choice (same values as `--deployer`) |
| `deployment.repo` | string | GitOps repo for repo-shaped deployers |
| `deployment.set` / `.dynamic` | []string | Value overrides, `key:path=value`. The `deployer:<key>` spelling is deprecated in favor of `deployment.argocd`; see [Deprecations](deprecations.md#argo-cd-options-as-deployer-value-overrides) |
| `deployment.vendorCharts` | bool | Vendor charts into the bundle |
| `deployment.appName` | string | Argo CD parent `Application` name override (multi-bundle installs sharing a namespace) |
| `deployment.argocd` | object | Argo CD bundle settings for `argocd` and `argocd-helm`: `namePrefix`, `destinationServer`, `project`, `cascadeDelete`, and `syncRetry` (`limit`, `backoff.duration`, `backoff.factor`, `backoff.maxDuration`). Each mirrors an `--argocd-*` flag, which overrides it field by field. Setting a field that a `deployer:<key>` entry in `deployment.set` also sets is rejected. See [Argo CD Deployer Options](cli-reference.md#argo-cd-deployer-options) |
| `scheduling.*` | object | `systemNodeSelector`/`Tolerations`, `acceleratedNodeSelector`/`Tolerations`, `draEvictionNodeLabel`, `workloadGate`, `workloadSelector`, `nodes`, `sizeMemory`, `storageClass`, `sharedStorageClass`. Selectors are YAML maps; tolerations use the CLI's `key=value:effect` strings. `draEvictionNodeLabel` accepts one `key=value` label and has no default: setting it opts in to DRA eviction coordination, which AICR applies only when DRA and GPU Operator are both enabled. |
| `runtimeMetrics.series` / `.namespaces` | []string | Metric name patterns (RE2) the runtime Prometheus server keeps, and namespaces whose ServiceMonitors and PodMonitors it loads, on top of what AICR's components declare. `--runtime-metrics-series` and `--runtime-metrics-namespace` each replace their own list. See [Autoscaling on a workload metric](component-catalog.md#autoscaling-on-a-workload-metric). |
| `attestation.enabled` | bool | Enable bundle attestation (signing); keyless OIDC by default, KMS-backed when `signingKey` is set |
| `attestation.certificateIdentityRegexp` | string | Expected signer identity |
| `attestation.oidcDeviceFlow` | bool | Device-code flow for headless signing |
| `attestation.fulcioURL` / `.rekorURL` | string | Private Sigstore endpoints; empty = public-good defaults |
| `attestation.signingKey` | string | KMS key reference for key-based signing (`awskms://` \| `gcpkms://` \| `azurekms://` \| `hashivault://`); empty = keyless OIDC. Mutually exclusive with the keyless-only inputs (`oidcDeviceFlow`, `fulcioURL`, `--identity-token`) |
| `registry.insecureTLS` / `.plainHTTP` | bool | OCI transport options for push |

When `output.imageRefs` is set, AICR writes the published OCI digest to it.
The target may be absent or an existing retained regular file; directories,
symlinks, other non-regular files, and bundle aliases are rejected. An
ordinary target is written through a mode-`0600` temporary file and an
anchored same-directory rename. The final validation and rename are ordered
but are not one atomic identity-conditioned filesystem operation, so no other
process should mutate the target directory while the bundle command runs. A
target on a different device from its directory, such as a Kubernetes Job's
default termination-message file, is truncated and written in place instead. See
[`aicr bundle --image-refs`](cli-reference.md#aicr-bundle).

### spec.validate

Inputs to `aicr validate`.

| Field | Type | Notes |
|-------|------|-------|
| `input.recipe` / `.snapshot` | string | Recipe + snapshot to validate |
| `agent.*` | object | The **live snapshot-capture** Job pod `aicr validate` deploys when `input.snapshot` is empty; same fields and nil-vs-empty semantics as `spec.snapshot.agent` (minus `runtimeClassName`/`os`/`requests`/`limits`). Neither `jobName` nor `serviceAccountName` names the validator Jobs. The one addition, `validatorServiceAccountName`, configures the validator Jobs instead and applies with or without `input.snapshot` |
| `agent.jobName` | string | Optional **prefix**, never an exact name — the run ID is always appended (`<prefix>-<run-id>`). Omit it to take the default (`aicr-validate`) |
| `agent.serviceAccountName` | string | Optional and **exact-if-exists**, with the same two branches as `spec.snapshot.agent.serviceAccountName`: an existing ServiceAccount of exactly this name in `agent.namespace` is used verbatim, the run creates and deletes **no** RBAC, the capture agent leaves the namespace untouched (the validator Jobs still apply it unless `agent.validatorServiceAccountName` is set), and per-run permission isolation is waived — concurrent runs share that identity's persistent grants; when it does not exist the value is a prefix with the run ID appended (`<prefix>-<run-id>`) and the run owns a full run-scoped RBAC set. Omitting the field is not the same as writing `aicr-validate` into it: an omitted name is never probed, so the run always takes the run-scoped `aicr-validate-<run-id>`. See [Using an existing ServiceAccount](agent-deployment.md#using-an-existing-serviceaccount-irsa-and-workload-identity) |
| `agent.validatorServiceAccountName` | string | Existing ServiceAccount in `agent.namespace` that the **validator Jobs** run as, instead of a per-run ServiceAccount bound to `cluster-admin`. For the validator Jobs the run creates and deletes no ServiceAccount or ClusterRoleBinding and does not apply the namespace; with `input.snapshot` empty, the live-capture agent still creates or labels the namespace and creates its own RBAC unless `agent.serviceAccountName` names an existing ServiceAccount. It applies with or without `input.snapshot`, and it is exact, never a prefix: a missing, unbound, or unverifiable ServiceAccount fails the run before anything is created rather than falling back to per-run RBAC. Omit it to keep per-run RBAC. Mirrors `--validator-service-account-name`. See [Running under a pre-provisioned ServiceAccount](validation.md#running-under-a-pre-provisioned-serviceaccount) |
| `execution.phases` | []string | e.g. `[deployment, conformance, performance]` |
| `execution.skipChecks` | []string | Checks to withhold from every phase that runs, one level below `phases`. For a caller that cannot satisfy a check the recipe declares, e.g. a lane deploying a subset of the recipe. Each named check is **reported as skipped**, not dropped, so the CTRF report and the recipe-evidence bundle still account for it. Rejected before any validation resource is created when a name matches no check, when the list would leave a requested phase with nothing to run, or when it is set alongside `evidence.cncf.dir` (a withheld check leaves its requirement `NOT TESTED`, so the run is narrower than the recipe and cannot evidence it). A `cm://` recipe is read from the cluster first, so that form contacts the API server before the list is judged. Mirrors `--skip-check` |
| `execution.failOnError` | bool (tri-state) | Absent = CLI default (`true`); explicit `false` opts out |
| `execution.strictResults` | bool (tri-state) | Absent = CLI default (`false`); explicit `false` also silences the strict-results notice. `true` is rejected with `noCluster: true` or `failOnError: false`. Mirrors `--strict-results`, see [Strict results](cli-reference.md#strict-results) |
| `execution.failFast` | bool (tri-state) | Stop after the first failed phase |
| `execution.noCluster` | bool | Test mode: no cluster access, constraints evaluated inline |
| `execution.noCleanup` | bool | Keep validation Jobs after completion, and the workload namespaces a check leaves behind when the run gives up waiting on it or its pod is killed |
| `execution.timeout` | duration string | `aicr validate`: timeout for the live snapshot-capture agent Job (`--timeout`, default `5m`); inert when `input.snapshot` is set, and validator Jobs keep their per-check timeouts. Go SDK: `Config.ValidateSettings().Timeout` carries the same value for `WithValidationTimeout`, which caps the whole `ValidateState` run (see [Go library](../integrator/go-library.md#what-validatesettings-does-and-does-not-carry)) |
| `scale.environment` | string | The cluster a scale run is measured on, recorded verbatim (after trimming) as the CTRF report's `testEnvironment`. **Required for a live `--phase scale` run**: a scale claim is about a particular cluster, and a result that does not name one is evidence of nothing. One printable line, at most 256 bytes. `noCluster` measures nothing and may omit it, but validates and records a value it is given. A non-empty value is rejected with `INVALID_REQUEST` when the run's phase selection is not `scale` alone, so it cannot share a document with the other phases. Mirrors `--environment` |
| `scale.runnerNodeSelector` | map[string]string | Confines the **scale runner pod** to nodes carrying these labels, as a hard scheduling requirement: it keeps a disruptive runner off the nodes under test, which a preference the scheduler declined would not. It places the runner pod alone — the load a scenario generates is scheduled by the cluster, which is what makes the scenario a measurement of the cluster rather than of one node. Unrelated to `agent.nodeSelector`, which a scale run rejects outright. A non-empty value is rejected with `INVALID_REQUEST` when the run's phase selection is not `scale` alone, so it cannot share a document with the other phases. Mirrors `--scale-runner-node-selector` |
| `evidence.cncf.dir` | string | CNCF AI Conformance submission evidence directory (`--evidence-dir`). Requires `cncfSubmission`; `dir` alone is rejected with `INVALID_REQUEST` (recorded on [Deprecations](deprecations.md#--evidence-dir-without---cncf-submission)) |
| `evidence.cncf.cncfSubmission` | bool (tri-state) | Write the submission directory from the conformance run (`--cncf-submission`); requires `dir`, `evidence.cncf.vendor` (a submission run without it is rejected with `INVALID_REQUEST` before any check runs), the conformance phase and a recipe input, and is rejected with `noCluster` or `skipChecks` |
| `evidence.cncf.notApplicable` | map[string]string | Conditional MUST requirements of the CNCF checklist declared not applicable, keyed by upstream id with the justification as value. The only source of a `NOT APPLICABLE` status; accepted only for a conditional MUST (today `cluster_autoscaling`), any other id is rejected with `INVALID_REQUEST`. Takes precedence over a check that ran, whose result is kept as an observation; PRODUCT.yaml renders the requirement `N/A` with the justification in `notes`. See [Requirement status](https://github.com/NVIDIA/aicr/blob/main/docs/conformance/cncf/index.md#requirement-status) |
| `evidence.cncf.vendor` | object | PRODUCT.yaml metadata of the submission, in the upstream field names: `name` (vendorName, exactly as listed under CNCF Members in the [CNCF landscape](https://landscape.cncf.io/members)), `platformName`, `platformVersion`, `description`, `contactEmail`, `websiteUrl`, `documentationUrl`, `productLogoUrl` (SVG, AI or EPS), `k8sConformanceUrl` (`https://github.com/cncf/k8s-conformance/tree/(master or main)/vX.Y/<product>`), and the optional `repoUrl`. **Required** for a submission run: a missing field, a bracketed placeholder, a relative URL or a conformance URL outside the k8s-conformance tree is rejected with `INVALID_REQUEST` before any check runs. Whether the URLs answer and whether `name` is a CNCF member is checked by the upstream validator at the end of the run. See [Submission directory](https://github.com/NVIDIA/aicr/blob/main/docs/conformance/cncf/index.md#submission-directory) |
| `evidence.cncf.conformanceVersion` | string | The CNCF checklist a submission run certifies against (`v1.35`, `v1.36` or `v1.37`), instead of the one the cluster's Kubernetes minor selects. A submission run refuses with `INVALID_REQUEST` a cluster whose minor no carried checklist matches; this key is the deliberate override and the README records the checklist used. The Go SDK's `CNCFSubmissionOptions.ConformanceVersion` |
| `evidence.cncf.documented` | map[string]object | Manual attestation of requirements the run only **observed** (a check that recorded the cluster's arrangement without a behavioral test, today `cluster-autoscaling`), keyed by upstream id: `evidence` lists public documentation URLs (at least one, absolute http(s)) and `notes` the PRODUCT.yaml note. An observed requirement with an entry renders `Implemented` citing the documentation and the evidence page, never the testcase, and counts as established for the exit status. An entry for a requirement in any other status is ignored: a passed requirement needs none, a failed or untested one is not papered over. An id the checklist lacks, one also in `notApplicable`, a missing URL or note is rejected with `INVALID_REQUEST` |
| `evidence.attestation.out` | string | Output directory for the recipe-evidence bundle (predicateType v4; same as `--emit-attestation`), which receives `summary-bundle/` and `pointer.yaml` — setting it **enables** the attestation path |
| `evidence.attestation.bom` / `.push` | string | BOM input; OCI ref for the signed bundle push |
| `evidence.attestation.plainHTTP` / `.insecureTLS` | bool (tri-state) | Push transport options |

### spec.verify

Verification policy for `aicr verify`, the one consumer-side section. The two
sub-sections mirror how the command consumes them: `policy` holds assertions
checked after verification runs, `trust` holds the material it verifies against.

| Field | Type | Notes |
|-------|------|-------|
| `policy.minTrustLevel` | string | `unknown` \| `unverified` \| `attested` \| `verified`, or `max` (the CLI default) to auto-detect the highest level the bundle can reach |
| `policy.requireCreator` | string | Pins the OIDC identity in the bundle attestation's signing certificate |
| `policy.cliVersionConstraint` | string | Constrains the `aicr` version in the attestation predicate; supports `>=`, `>`, `<=`, `<`, `==`, `!=`, and a bare version means `>=` |
| `trust.certificateIdentityRegexp` | string | Certificate identity pattern for binary attestation verification; must *begin with* `https://github.com/NVIDIA/aicr/` (leading `^` allowed) and must not use top-level alternation, so it stays confined to the repository |
| `trust.key` | string | KMS key URI (`awskms://` \| `gcpkms://` \| `azurekms://` \| `hashivault://`) or local PEM public-key path; the verify counterpart to `spec.bundle.attestation.signingKey` |
| `trust.trustRoot` | string | Path to a private Sigstore `trusted_root.json`, additive to the built-in public-good root |

`policy.minTrustLevel` sets **operator policy, not an org-enforced guardrail**.
A committed value lowers the effective floor as readily as it raises it
(`unknown` makes the trust check a no-op, since every level meets it), so treat
it as a reviewable choice rather than a control that cannot be relaxed.

A lowered floor admits any bundle whose actual trust level reaches it, which is
broader than unsigned bundles. It also covers chains that legitimately degraded:
an attested bundle whose binary attestation is absent, or one carrying external
`--data`, both report `attested` against a `verified` maximum, so the default
`max` rejects them while a lowered floor does not.

What no policy value can wave through: checksum failures, and attestations that
are present but fail verification. Those are rejected regardless of the floor.

`aicr verify` logs the floor at INFO when config is what supplies it: that is,
when `--min-trust-level` is absent and the configured value is anything other
than `max`. An explicit flag takes precedence instead, and that override is
logged separately by the flag-precedence path.

Every field is a durable, non-secret reference or policy value; no private key
material is part of the schema. Three `aicr verify` flags are deliberately
excluded: the bundle directory (a positional argument), `--format`
(presentation, not policy), and `--insecure-ignore-tlog`, which weakens the
trust floor and so stays command-line-only rather than something a committed
file can silently enable. It still composes with a config-supplied `trust.key`.

## Cross-Section Rules

- At least one of the five `spec.*` sections must be present.
- `spec.recipe.criteria` and `spec.recipe.input.snapshot` are mutually
  exclusive.
- When **both** `spec.recipe.output.path` and `spec.bundle.input.recipe` are
  set, they must reference the same file (compared after `filepath.Clean`;
  mixing absolute and relative forms is rejected). Mismatched paths in a
  workflow file are almost always a typo, so the loader fails up-front.
- Enum-valued fields (`criteria.*`, output formats, phases) are validated with
  the same parsers the CLI flags use, so error messages match the CLI's.
- Give the scale lane its own config file. `spec.validate.scale.*` is rejected
  for every phase selection other than `scale` alone, while
  `spec.validate.agent.nodeSelector`, `agent.tolerations` and
  `execution.skipChecks` are rejected *by* a scale run — so one document
  carrying both runs no phase at all. Each rejection names the key it objects
  to, so the diagnosis is quick, but the pairing has no valid invocation.

## See Also

- [CLI Reference](cli-reference.md) — per-command flags and config-file-mode
  examples
- [Validation](validation.md) — validation phases and evidence workflow
- [Bundling](bundling.md) — deployers and bundle outputs

## Artifact composition

`spec.recipe.artifacts` configures [artifact inventories and bindings](artifact-inventory.md) for recipe resolution and consumers, starting in AICR v1.3.0.
`inventory` selects a local inventory file; `allowCatalogPins` lists components permitted to retain missing catalog matches.
The default inventory location is `<data>/artifacts/inventory.yaml`.
Without an inventory, composition is inactive.
