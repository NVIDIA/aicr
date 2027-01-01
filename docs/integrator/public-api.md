# Public API Surface

AICR is both a CLI and a Go library. This page documents the
stability contract for every exported Go package. External consumers
should prefer the `aicr.run/pkg/client/v1` facade described
in the [Go library integration guide](./go-library.md).

## Stability tiers

| Tier | Meaning |
|------|---------|
| **Public (stable)** | Compatibility-reviewed facade. During v0, breaks are detected and explicitly recorded; starting with v1.0, breaking changes require a major bump. |
| **Public (evolving)** | Exported today but may change in minor bumps. Pin and audit on upgrade. |
| **Internal** | Treated as implementation detail. May change without notice. |

## Package matrix

| Package | Tier | Purpose |
|---------|------|---------|
| `aicr.run/pkg/client/v1` | **Public (stable)** | Facade: `Client`, `NewClient`, `NewClientContext`, request/result types, source constructors. |
| `pkg/recipe` | Public (evolving) | Recipe resolution, criteria, overlay system, component registry. |
| `pkg/bundler` | Public (evolving) | Per-component Helm/Kustomize bundle generation. |
| `pkg/validator` | Public (evolving) | Constraint evaluation, three-phase validation (executed in order: Deployment, Conformance, Performance). |
| `pkg/collector` | Public (evolving) | Observed state collection from clusters. |
| `pkg/measurement` | Public (evolving) | Typed measurement model used by collectors and validators. |
| `pkg/version` | Public (evolving) | Semver constraint evaluation. |
| `pkg/errors` | Public (evolving) | Structured errors with error codes. Consumed at API boundaries. |
| `pkg/defaults` | Public (evolving) | Shared timeout and limit constants. |
| `pkg/component` | Internal | Bundler utilities and test helpers. |
| `pkg/constraints` | Internal | Constraint type definitions. |
| `pkg/bom` | Internal | Bill-of-materials / image inventory generation. |
| `pkg/config` | Internal | Config-file loading and flag/spec resolution. |
| `pkg/corroborate` | Internal | Recipe corroboration consensus model and the interim-evidence dashboard. |
| `pkg/diff` | Internal | Structural snapshot comparison implementation. External consumers use `Client.DiffSnapshots` and `aicr.WriteSnapshotDiffTable`. |
| `pkg/fileformat` | Internal | File format checks by file name extension, and the decode of a stream that must hold one document. |
| `pkg/fingerprint` | Internal | Cluster/provider fingerprint detection. |
| `pkg/health` | Internal | Per-recipe structural health scoring (ADR-009). External consumers use `Client.ComputeHealth`. |
| `pkg/helm` | Internal | Helm chart rendering helpers and Helm's template truth rule. |
| `pkg/mirror` | Internal | Chart/image mirroring to air-gapped registries. |
| `pkg/assess` | Internal | Image assessment of a resolved recipe: its images, their digests and platforms, and the scan results matched to them. The assessment and scan types reach the facade as the transparent aliases `aicr.ImageAssessment` and `aicr.ImageScan`; use `Client.Assess`, `aicr.ReadGrypeScan` and `aicr.ReadImageAssessment`. |
| `pkg/netutil` | Internal | Networking utilities. |
| `pkg/valuepath` | Internal, with Public (evolving) exceptions | Lookup of a value at a dotted path in a Helm values map. `State` and its constants, `Lookup` and `Get` are Public (evolving), since `pkg/recipe.PathObservation` exposes `State`. Anything else the package exports is Internal. |
| `pkg/digestform` | Internal | Form check of a content digest string, against one table of the digest algorithms AICR accepts. |
| `pkg/yamlalias` | Internal | Guard for a recursive walk of a YAML node tree that follows aliases, which refuses an alias cycle and bounds the walk, and a reader of a scalar node that treats a null as not set. |
| `pkg/lexpath` | Internal | Check of whether a path is a given directory or lies below it, from the text of the paths alone. |
| `pkg/snapshotter` | Public (evolving) | Snapshot orchestration. The facade exposes its own `Snapshot` and `AgentConfig` types; `pkg/snapshotter` is the underlying implementation. |
| `pkg/serializer` | Internal | YAML/JSON serialization helpers. |
| `pkg/manifest` | Internal | Helm-compatible manifest rendering, the reader of rendered manifests into objects (`ContainerImages` lists the images their containers run), and a parse-tree reader of a template's structure (`TemplateShape`). |
| `pkg/componentfiles` | Internal | The render of a component's manifests as the local-format deployers make it, and the container images they run, the key a `manifests` entry of its `images.yaml` is chosen by. |
| `pkg/evidence` | Internal | Conformance evidence capture. The CNCF requirement status aggregation reaches the facade as the transparent alias `aicr.CNCFRequirementAggregate` (`pkg/evidence/cncf.Aggregate`); use `Client.RenderCNCFEvidenceWithResult`. |
| `pkg/trust` | Internal | Sigstore / provenance integration. |
| `pkg/k8s` | Internal | Kubernetes client utilities. |
| `pkg/oci` | Internal | OCI registry helpers. |
| `pkg/logging` | Internal | Logging setup. |
| `pkg/header` | Internal | Common artifact `Header` (`apiVersion`, `kind`, metadata) for recipes, snapshots, and other AICR documents. |
| `pkg/server` | Internal | aicrd HTTP server: middleware chain and REST handlers (thin adapters over `pkg/client/v1`). Consumers use the HTTP API, not the Go types. |
| `pkg/cli` | Internal | CLI command implementations. |
| `pkg/allocpolicy` | Internal | GPU allocation-policy descriptor and advertiser vocabulary shared by the recipe, bundler, and validator (ADR-015). |
| `pkg/chainsaw` | Internal | In-process Chainsaw assertion executor and read-only operation allowlist used by health checks. |
| `pkg/chainsawgate` | Internal | Chainsaw-test evaluation and readiness state machine for the standalone `gate` CLI. |
| `pkg/deprecation` | Internal | Runtime deprecation warnings for the CLI, artifact loaders, and REST handlers. Active deprecations are listed in [Deprecations](../user/deprecations.md). The `Notice` type is the exception: the facade returns it, as [Facade type ownership](#facade-type-ownership) describes. |
| `pkg/inventory` | Internal, with Public (evolving) exceptions | Installed component inventory and the at-risk scan. `Read`, `ReadReleases`, `Options` (all fields), `Component`, `Deployer` and its constants, `Result`, `Releases`, `Record`, `UnprovenRecord`, `UnprovenReason` and its constants, `SourceInfo`, `HelmInfo` and `ArgoInfo` are Public (evolving). The rest, including the at-risk scan, is Internal; use `Client.UpgradeCheck` with `aicr.FromCluster` for it. |
| `pkg/runid` | Internal | Run identifiers shared by the validator and the snapshot agent. |
| `pkg/schema` | Internal | JSON Schema generation from artifact Go types. The committed schemas under `api/aicr/v1/schemas/` are the contract, not this package. |
| `pkg/testgrid` | Internal | Recipe-to-evidence-dashboard coordinate mapping and dashboard presence. |
| `pkg/tuning` | Internal | Nodewright tuning-status matrix behind the generated docs table. |
| `pkg/uatbroker` | Internal | UAT reservation registry and nightly schedule expansion for CI. |
| `pkg/upgrade` | Internal | ADR-021 upgrade transition records: loading, well-formedness rules, matching, and the report. The report type reaches the facade as the transparent alias `aicr.UpgradeReport`; use `Client.UpgradeCheck`. |

## Facade type ownership

The `aicr.run/pkg/client/v1` package is Public (stable). Types
reachable from this surface are either facade-owned structs or transparent
aliases — the table below documents which.

Transparent aliases extend that contract to their target types. They are kept
where identity and direct interoperability with an existing builder, interface,
result, or provider-scoped state are more valuable than a duplicative facade
wrapper. The API-diff gate scopes additional checks to the aliased definitions;
unrelated exports in their evolving packages remain free to change.

| Facade symbol | Translates to/from | Notes |
|---|---|---|
| `aicr.Snapshot` | `pkg/snapshotter.Snapshot` | **Facade-owned struct**. Public fields are identifying metadata; full measurement payload is preserved in an unexported field for round-trip through `ValidateState`. Obtain one from `Client.LoadSnapshot` (file, URL, or `cm://` ConfigMap) or `Client.CollectSnapshot` (live capture) — neither requires importing `pkg/snapshotter`. `aicr.WrapSnapshot` remains for the narrower case of lifting a `*snapshotter.Snapshot` you already hold from a direct `pkg/snapshotter` call. |
| `aicr.SnapshotDiff`, `aicr.SnapshotChange`, `aicr.SnapshotDiffSummary` | `pkg/diff` result shapes | **Facade-owned structs** returned by `Client.DiffSnapshots`. They preserve the CLI's JSON/YAML schema without exposing `pkg/diff` types. Drift is data (`SnapshotDiff.HasDrift`), while invalid or payload-less inputs and context cancellation are errors. |
| `aicr.SnapshotDiffOptions` | `Client.DiffSnapshots` input | **Facade-owned input struct** carrying optional baseline and target source labels. The labels are copied to output metadata and do not affect comparison semantics. |
| `aicr.SnapshotChangeKind` and its constants | `pkg/diff.ChangeKind` | **Facade-owned string enum** whose values describe added, removed, and modified readings. |
| `aicr.SnapshotChangeSeverity` and `aicr.SnapshotChangeSeverityInfo` | `pkg/diff.Severity` | **Facade-owned string enum** classifying change impact; informational is the currently defined severity. |
| `aicr.AgentConfig` | `pkg/snapshotter.AgentConfig` | **Facade-owned struct** covering the deployment-time agent fields. `Tolerations` keeps `k8s.io/api/core/v1.Toleration` since `k8s.io` is itself a stable contract. It is a field-for-field mirror of `pkg/snapshotter.AgentConfig`, enforced by `TestAgentConfigMirrorsInternal`. This includes the controller-side projection inputs `AKSGPUPoolsPath`, `OKEAddonsPath`, and `GKEGPUPoolsPath`, and the network-collector fields `ClusterConfigPath` (rejected by `Client.CollectSnapshot` because the Job does not mount it), `DiscoverNetwork`, and `BootstrapNICDaemon` (requires `DiscoverNetwork`; installs a privileged DaemonSet with the caller's credentials, see [Bootstrapping the NIC configuration daemon](../user/agent-deployment.md#bootstrapping-the-nic-configuration-daemon)). |
| `aicr.PhaseResult` | `pkg/validator.PhaseResult` | **Facade-owned struct**. Exposes `Summary` (CTRF counts) and `RawReport` (CTRF JSON bytes); `Report *ctrf.Report` is retained for in-tree consumers that merge per-phase reports. |
| `aicr.Phase`, `aicr.PhaseDeployment` / `PhasePerformance` / `PhaseConformance` / `PhaseScale` | string consts | **Facade-owned**. Values match `pkg/validator/v1` constants verbatim for byte-identical wire round-trip. `PhaseScale` is explicit-only and must be requested alone; `Client.PreflightScale` checks the scale contract without a cluster. |
| `aicr.ReportSummary` | `pkg/validator/ctrf.Summary` | **Facade-owned struct** with the CTRF count fields. |
| `aicr.ValidateOption` | `pkg/validator.Option` | **Facade-owned** functional-option type that captures into an internal struct and translates at call time. |
| `aicr.RecipeResult` | `pkg/recipe.RecipeResult` | **Facade-owned struct** exposing `Name`, `Version`, `TranslatedAt`, `SelectedProfile` (the recorded ADR-015 selection, nil for unprofiled recipes), `Components` (enabled/deployable components only — disabled refs remain visible via `Resolved().ComponentRefs`), and `RelaxedDimensions` (criteria dimensions cleared by `WithSnapshotCriteriaRelaxation`; non-empty only when that option was passed, the first attempt failed the coverage post-condition on derived dimensions, **and** the retry succeeded — a refused or failed retry returns `nil, error` with no `RecipeResult`, so this field never signals failure). Call `Resolved()` for the full upstream `*pkg/recipe.RecipeResult` (constraints, deployment order, validation config, metadata). The previous `aicr.Recipe` alias was removed in #1115; `ResolveRecipeFromCriteria` and `ResolveRecipeFromSnapshot` now return `*RecipeResult`. |
| `RecipeResult.CatalogNotice` | `pkg/deprecation.Notice` | Returned directly, not through an alias. `aicr.BundleConfig.LegacyDeployerNotice` returns the same type, so its fields and its `Message` and `URL` methods are part of the contract. Read them from the returned value. The rest of `pkg/deprecation`, including `Warn` and `SetHTTPHeaders`, stays Internal. |
| `aicr.AllowLists` | `pkg/recipe.AllowLists` | **Facade-owned struct** with `[]string` fields (Accelerators / Services / Intents / OSTypes). Use `aicr.WrapAllowLists` to lift a `*pkg/recipe.AllowLists`. |
| `aicr.Criteria` | `pkg/recipe.Criteria` | **Facade-owned struct** whose enum-typed fields (Service / Accelerator / Intent / OS / Platform) project to plain strings; Nodes stays an `int` per the facade's string/int contract. Use `aicr.WrapCriteria` to lift a `*pkg/recipe.Criteria`. |
| `aicr.BundleConfig` | `pkg/bundler/config.Config` | Deliberate transparent alias. It keeps the facade compatible with `config.NewConfig` and its functional options instead of duplicating the bundler's configuration builder. |
| `aicr.BundleAttester` | `pkg/bundler/attestation.Attester` | Deliberate transparent alias. Existing attester implementations pass directly into `BundleOptions` without an adapter. |
| `aicr.BundleArtifact` | `*pkg/bundler/result.Output` | Deliberate transparent alias. Callers receive the complete bundler result, including `HasErrors`, without a lossy projection. |
| `aicr.OIDCResolveOptions` | `pkg/bundler/attestation.ResolveOptions` | Deliberate transparent alias. CLI and server callers can pass the same late-bound signing inputs used by the attestation resolver. |
| `aicr.CriteriaRegistry` | `pkg/recipe.CriteriaRegistry` | Documented transparent alias. Kept as an alias intentionally because the registry is behavior-rich (`ParseService`, `SetStrict`, `Values`, ...) and carries mutable per-`DataProvider` state — wrapping would either break the per-Client identity coupling (copy) or add no isolation win over the alias (pointer). |
| `aicr.BundleVerifyReport` | `pkg/bundler/verifier.VerifyResult` | Deliberate transparent alias. Callers receive the verifier's complete report (`TrustLevel`, `TrustReason`, `Errors`, per-stage booleans) rather than a projection that would have to grow with every new check. |
| `aicr.EvidenceVerification` | `pkg/evidence/verifier.VerifyResult` | Deliberate transparent alias, for the same reason, and so `aicr.RenderEvidenceJSON` / `RenderEvidenceMarkdown` render the identical document `aicr evidence verify` emits. |
| `aicr.CNCFRequirementAggregate` | `pkg/evidence/cncf.Aggregate` | Deliberate transparent alias. `Client.RenderCNCFEvidenceWithResult` returns the aggregation the evidence index was rendered from, so the level-scoped verdict (`Passed`, `IncompleteMusts`) is read from one place by the SDK and the CLI. Through its fields the alias also exposes `cncf.RequirementResult`, `cncf.CheckResult` and `cncf.RequirementStatus`. |
| `aicr.UpgradeReport` | `pkg/upgrade.Report` | Deliberate transparent alias. The report is already a projection built for consumers, so `Client.UpgradeCheck` returns it unchanged and `aicr.WriteUpgradeReportTable` renders the same table `aicr upgrade-check` prints. |
| `aicr.RecipeSummary` | `pkg/recipe.Summary` | Deliberate transparent alias. The summary is already a projection built for consumers, so `aicr.SummarizeRecipe` returns it unchanged and `aicr query --summary` renders the same value. Through its fields the alias also exposes `recipe.SummarySource`, `recipe.SummaryConstraint`, `recipe.SummaryComponent`, `recipe.SummaryPhase` and `recipe.Criteria`. |
| `aicr.ImageAssessment` | `pkg/assess.Assessment` | Deliberate transparent alias. The assessment is the `ImageAssessment` document (`aicr.run/v1beta1`) `aicr assess` writes, so `Client.Assess` returns it unchanged and the CLI's exit code reads the same `Coverage.Complete` the SDK does. Through its fields the alias also exposes `assess.Coverage`, `assess.Component`, `assess.Image`, `assess.Use`, `assess.Finding`, `assess.Package`, `assess.Fix` and `oci.ImagePlatform`. |
| `aicr.ImageScan` | `pkg/assess.Scan` | Deliberate transparent alias. `aicr.ReadGrypeScan` returns the scan as the assessment records it, so a caller passes it to `WithAssessScans` without a projection. |
| `aicr.Config` | `pkg/config.AICRConfig` | **Facade-owned wrapper**, not an alias: Go cannot attach methods to another package's type through an alias, and the config document's ~30 nested types would otherwise freeze under the API-diff gate. Obtain one from `aicr.LoadConfig` (file or HTTP(S) URL) or `aicr.WrapConfig`. Its methods DERIVE options (`BundleVerifyOptions`, `RecipeSource`, `RecipeCriteria`, `RecipeResolveOptions`, ...) rather than applying them, so caller overrides stay explicit; `Unwrap()` reaches the raw document for fields the facade does not project. |
| `aicr.CriteriaDimension`, `aicr.DimensionService` / `DimensionAccelerator` / `DimensionIntent` / `DimensionOS` / `DimensionPlatform` | string consts | **Facade-owned.** The criteria dimensions subject to the coverage post-condition, and the values `WithSnapshotCriteriaRelaxation` accepts. Values match `pkg/recipe.CoverageDimensionNames` exactly, which a test asserts. `nodes` is absent: no overlay gates on it. |

## Recommended consumption pattern

1. Use `aicr.run/pkg/client/v1` for all library integration by default.
2. If the facade does not yet expose a feature you need, open an issue
   against [NVIDIA/aicr](https://github.com/NVIDIA/aicr) describing the
   missing capability — we'd rather extend the facade than have
   external consumers hard-couple to evolving subpackages.
3. If you must import a `Public (evolving)` subpackage, pin AICR to a
   patch version and audit diffs when upgrading.
4. Import an `Internal` package only for an explicitly listed public exception; other symbols may change without notice.

## See also

- [Go library integration guide](./go-library.md)
