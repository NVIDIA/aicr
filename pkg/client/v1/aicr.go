// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package aicr is the public, compatibility-reviewed Go library surface for
// external consumers of the AI Cluster Runtime.
//
// External projects should import THIS package and use the types and
// constructors re-exported here. The underlying pkg/* packages are
// public and will remain importable, but this facade is the reviewed
// compatibility contract the project intends to stabilize at v1.0.
//
// # Surface
//
// Client exposes the end-to-end operations the CLI / server share:
//
//   - ResolveRecipe / ResolveRecipeFromCriteria / ResolveRecipeFromSnapshot
//     and LoadRecipe — produce or load a *RecipeResult.
//   - RequirePublishedEvidence — reject a resolved recipe that has no
//     committed evidence pointer. Callers decide whether to invoke it;
//     ResolveRecipe does not.
//   - RequireCatalogEvidence — reject a recipe resolved from a third-party
//     catalog unless an EvidenceIndex lists evidence for it that verifies
//     under a trust policy. Like RequirePublishedEvidence, it is the
//     caller's to invoke.
//   - BundleComponents — resolve Helm values and stitched manifests for
//     each component in a *RecipeResult.
//   - CollectSnapshot — deploy the snapshotter Job and retrieve a *Snapshot.
//   - LoadSnapshot — read a previously captured *Snapshot from a file,
//     URL, or cm:// ConfigMap, for the common case where the snapshot
//     already exists and no cluster is needed.
//   - DiffSnapshots — compare two loaded or collected snapshots in memory and
//     return facade-owned field-level changes for drift detection.
//   - ValidateState — evaluate a resolved recipe against a snapshot,
//     running deployment / conformance / performance phases.
//   - PlanValidationSweep / ApplyValidationSweep — list, then delete, the
//     per-run resources an interrupted validation leaves behind.
//   - LoadConfig — read and validate the AICRConfig a team commits, from a
//     file or an HTTP(S) URL. WrapConfig lifts one already parsed elsewhere;
//     it does no parsing itself. Either way the resulting Config DERIVES
//     options (Config.BundleVerifyOptions, Config.RecipeSource,
//     Config.RecipeCriteria, ...) rather than applying them: a Config never
//     attaches to a Client and is never consulted implicitly, so caller
//     precedence stays one readable line at the call site.
//
// Resolution behavior is tuned per call with RecipeResolveOption —
// WithProfile, WithAccountingMode, and WithSnapshotCriteriaRelaxation (the
// relax-and-retry policy behind `aicr recipe --snapshot`, which takes the
// criteria dimensions the caller stated explicitly and may clear the rest).
//
// The supply-chain half covers both producing and checking artifacts:
//
//   - VerifyBundle — check a deployment bundle's checksums and attestation
//     chain, and evaluate a trust-floor / creator / version policy.
//   - VerifyEvidence — check a recipe-evidence bundle's signature and hash
//     chain, from a pointer file, an OCI reference, or a directory.
//   - VerifyCatalog / SignCatalog — check or produce the Sigstore signature
//     over this Client's recipe catalog.
//   - VerifyCatalogArtifact — check an OCI or directory catalog against the
//     catalog rules of a trust policy without loading it.
//   - RecipeDigest — the canonical recipe digest an evidence predicate
//     records, for CI gates detecting stale evidence.
//   - EmitRecipeEvidence / PublishEvidence — build, then sign and push, a
//     recipe-evidence bundle.
//   - AddCatalogEvidence — verify a third-party catalog's evidence bundle
//     under a trust policy and add it to an EvidenceIndex.
//   - RenderCNCFEvidence writes CNCF AI Conformance evidence markdown from a
//     CTRF report. CollectCNCFEvidence collects behavioral submission
//     evidence from a live cluster.
//   - VerifyBinaryAttestation — package-level; prove an aicr binary was
//     built by the AICR release workflow in NVIDIA/aicr.
//
// All facade types (Snapshot, SnapshotDiff, SnapshotChange, AgentConfig,
// Criteria, RecipeRequest, RecipeResult, ComponentBundle, ComponentRef,
// PhaseResult, AllowLists) are facade-owned structs translated to and from the
// upstream pkg/* shapes, so internal field renames don't churn external callers.
//
// Seventeen types remain deliberate transparent aliases: ArtifactOptions,
// BundleConfig, BundleAttester, BundleArtifact, OIDCResolveOptions,
// CriteriaRegistry, CatalogIdentity, CatalogArtifactVerification,
// BundleVerifyReport, EvidenceVerification, CatalogEvidenceVerification,
// CatalogEvidenceEntry, UpgradeReport, CNCFRequirementAggregate,
// RecipeSummary, ImageAssessment, and ImageScan.
// They preserve direct interoperability with the configuration builders,
// attestation implementations, bundle results, provider-scoped criteria
// registry, and the records and reports that other AICR packages and tools
// read and write. The API compatibility gate compares their
// repository-local reachable type closure without freezing unrelated exports
// in the evolving target packages.
//
// # Example
//
//	client, err := aicr.NewClient(
//	    aicr.WithRecipeSource(aicr.FilesystemSource("/etc/aicr/recipes")),
//	)
//	if err != nil {
//	    return err
//	}
//	defer func() {
//	    if closeErr := client.Close(); closeErr != nil {
//	        slog.Error("failed to close AICR client", "error", closeErr)
//	    }
//	}()
//
//	result, err := client.ResolveRecipe(ctx, aicr.RecipeRequest{
//	    Service:     "eks",
//	    Region:      "us-east-1",
//	    Accelerator: "h100",
//	    Nodes:       8, // worker-node count, not GPU count
//	    Intent:      "training",
//	})
//
// # Stability
//
// AICR is currently pre-1.0. Under Go module versioning, a v0 minor release may
// contain breaking API changes. The project detects and explicitly records
// incompatible changes to this facade, but v0 consumers must pin a patch
// version and audit upgrades.
//
// Starting with v1.0, this package's exported API follows semantic versioning:
// breaking changes require a major release, minor releases may add API, and
// patch releases contain compatible fixes. The underlying pkg/* packages may
// continue to evolve under the stability tiers documented in
// docs/integrator/public-api.md.
//
// # Concurrency and Client lifecycle
//
// Each Client owns its own DataProvider and per-DataProvider cached
// metadata store, component registry, and criteria registry. Multiple Clients
// constructed from different sources can resolve recipes concurrently without
// clobbering each other — a property multi-tenant consumers (e.g., a
// controller managing one Client per per-tenant configuration) rely
// on. This is a v0.12+ guarantee; earlier facade builds mutated a
// process-global DataProvider via recipe.SetDataProvider and were
// unsafe to construct concurrently.
//
// **Retain and reuse Client instances.** The recipe package keys its
// internal caches on DataProvider identity (pointer-equality of the
// interface value). Each call to NewClient builds a fresh
// DataProvider, so two Clients constructed from the same recipe
// source still produce distinct cache entries and do their own
// directory walk on first use. Long-running consumers should cache
// Clients keyed by their configuration (e.g., a content hash of the
// recipe-source settings) rather than constructing one per request.
//
// **Call Close when done.** When a Client is no longer needed
// (cache eviction, controller shutdown), call Close to drop its
// metadata store, component registry, and criteria registry from the recipe
// package's internal caches. Without this, memory grows monotonically with
// the number of unique DataProviders ever observed.
//
// See docs/integrator/go-library.md for the integration guide.
package aicr

import (
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"aicr.run/pkg/artifact"
	"aicr.run/pkg/bundler"
	"aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/bundler/bundleinfo"
	bundlerconfig "aicr.run/pkg/bundler/config"
	"aicr.run/pkg/bundler/drainscope"
	"aicr.run/pkg/bundler/validations"
	"aicr.run/pkg/constraints"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/evidence/catalogevidence"
	"aicr.run/pkg/evidence/catalogindex"
	evverifier "aicr.run/pkg/evidence/verifier"
	"aicr.run/pkg/fingerprint"
	"aicr.run/pkg/inventory"
	"aicr.run/pkg/oci"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/ocisource"
	"aicr.run/pkg/snapshotter"
	"aicr.run/pkg/trustpolicy"
	"aicr.run/pkg/validator"
	"aicr.run/pkg/validator/sweep"
	validatorv1 "aicr.run/pkg/validator/v1"
	"golang.org/x/sync/errgroup"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/yaml"
)

// catalogRemovalRelease is the release that removes the catalog behaviors the
// notices in this package announce.
const catalogRemovalRelease = "v2.0.0"

// uncapturedCatalogNotice announces that a --data directory the startup
// capture refuses (over the artifact catalog limits, or holding a file that is
// not a regular file or is not permitted to be read) still loads uncaptured.
var uncapturedCatalogNotice = deprecation.Notice{
	Subject:     "loading a --data directory the startup catalog capture refuses",
	Replacement: "a --data directory holding only readable catalog files within the capture limits",
	RemovedIn:   catalogRemovalRelease,
	Anchor:      "--data-directories-the-startup-capture-refuses",
}

// Indirections that tests replace: one to force a capture error, and one to
// observe deprecation notices without the process-wide per-subject dedup.
var (
	newCatalogSnapshot = recipe.NewCatalogSnapshot
	warnDeprecation    = deprecation.Warn
)

// Compile-time assertion that *Client satisfies io.Closer. Anchoring the
// Close() error signature against the standard interface documents its
// checked teardown contract. OCI-backed Clients own a private materialized
// workspace whose removal can fail and must be reported to the caller.
var _ io.Closer = (*Client)(nil)

// Client is the single entry point for external Go consumers.
//
// Concurrent ResolveRecipe calls are safe — the Builder itself is
// thread-safe over its read-only state. The mu guards the small
// window where Close swaps builder/dp to nil; without it,
// concurrent ResolveRecipe + Close on the same Client is a data
// race because the field write in Close is unsynchronised against
// the field read at the top of ResolveRecipe.
type Client struct {
	// mu protects builder and dp. Read locked by ResolveRecipe
	// (multiple concurrent reads are safe), write locked by Close
	// (exclusive while clearing). source doesn't change after
	// construction so it doesn't need locking.
	mu              sync.RWMutex
	builder         *recipe.Builder
	dp              recipe.DataProvider
	source          recipeSource
	artifactOptions *ArtifactOptions

	// catalogDir identifies a filesystem source's directory, read at
	// construction so CheckOutputPath compares against the directory the
	// provider opened, whatever the working directory is later. Nil for any
	// other source.
	catalogDir os.FileInfo
	// catalogPath is that directory's absolute path at construction.
	catalogPath string

	// version is threaded into the Builder via recipe.WithVersion so
	// resolved recipes carry it in Metadata.Version. Set by WithVersion;
	// applied once in NewClient before the builder is constructed. Doesn't
	// change after construction, so it doesn't need locking.
	version string

	// deps holds the injectable entry points (OCI provider construction,
	// snapshot-Job deployment). Populated once in NewClient from
	// defaultClientDependencies; only tests substitute anything. Doesn't
	// change after construction, so it doesn't need locking.
	//
	// A POINTER, not a value: clientDependencies holds func fields, and funcs
	// are not comparable, so embedding it by value would silently make Client
	// itself non-comparable. That is a breaking change to a frozen v1 type
	// (api-diff reports "Client: old is comparable, new is not"), and no test
	// seam is worth spending it.
	deps *clientDependencies

	// allowLists fences which criteria values the resolve path accepts.
	// nil means "no fencing — all values allowed". Set by WithAllowLists;
	// enforced in enforceAllowLists on the shared resolve path. Doesn't
	// change after construction, so it doesn't need locking.
	allowLists *AllowLists

	// allowListsFromEnv makes construction parse allowLists from the
	// environment against this Client's catalog. Set by
	// WithAllowListsFromEnv.
	allowListsFromEnv bool

	// requireCapture makes construction fail when a --data catalog cannot
	// be captured, instead of loading it uncaptured. Set by
	// WithRequiredCatalogCapture.
	requireCapture bool

	// ociSource captures source-only workspace settings.
	// Options are recorded independently of source so their order is
	// irrelevant; NewClient rejects them when the final source is not OCI.
	ociSource ociSourceConfig

	// trustPolicyPath is the WithTrustPolicy path, nil when the option is not
	// given.
	trustPolicyPath *string

	// trustPolicyDigest is the ContentDigest of the policy WithTrustPolicy
	// loaded, empty when the option is not given.
	trustPolicyDigest string

	// catalogArtifact is an OCISource's provider, which keeps the record of
	// its catalog check. Nil for any other source.
	catalogArtifact catalogArtifactRecorder

	// inflight tracks in-flight cache-using operations so Close
	// can drain them before evicting the per-Client metadata-store
	// component-registry, and criteria-registry caches. Without this, a
	// ResolveRecipe goroutine that releases mu before calling LoadMetadataStoreFor
	// can repopulate storeCache[dp] AFTER Close already evicted it
	// — violating the "Close frees this Client's caches" guarantee.
	// Each entry point Add(1)s under RLock (so Close's Wait can see
	// the increment) and Done()s on return; Close marks the Client
	// closed under write-lock, releases, then Wait()s.
	inflight sync.WaitGroup

	// unrecordedIdentityWarned limits the warning about a recipe that
	// records no catalog identity to one per Client.
	unrecordedIdentityWarned atomic.Bool

	// closeOnce serializes teardown and publishes closeErr to every concurrent
	// or repeated caller only after teardown has completed. Reading closeErr
	// after sync.Once.Do returns is synchronized by Once's completion edge.
	closeOnce sync.Once
	closeErr  error
}

type clientDependencies struct {
	newOCIProvider func(
		context.Context,
		*recipe.EmbeddedDataProvider,
		ocisource.Config,
	) (recipe.DataProvider, error)

	// deployAndCollect is the snapshot-Job deployment entry point. It is a
	// seam because everything CollectSnapshot decides about the Job —
	// including the fields it defaults — is otherwise observable only from a
	// live apiserver, which is exactly where the #2256 foot-gun surfaced.
	deployAndCollect func(
		context.Context,
		*snapshotter.AgentConfig,
	) (*snapshotter.Snapshot, []byte, error)

	// readInventory, scanAtRisk and scanCRDOwners are the cluster reads
	// UpgradeCheck makes. They are seams for the reason deployAndCollect is: what the
	// facade decides about each call, namely the deployer the release names
	// are mapped under and that the scan looks only for the kinds the match
	// actually crossed, is otherwise observable only from a live apiserver.
	readInventory func(context.Context, inventory.Options) (inventory.Result, error)
	scanAtRisk    func(context.Context, inventory.AtRiskOptions) (inventory.AtRiskResult, error)
	scanCRDOwners func(context.Context, inventory.CRDOwnersOptions) (inventory.CRDOwnersResult, error)

	// sweepPlan and sweepApply are the validation-residue sweep's entry
	// points. They are seams for the reason readInventory is: what the facade
	// decides — the option defaults and the report mapping — is otherwise
	// observable only from a live apiserver.
	sweepPlan  func(context.Context, kubernetes.Interface, dynamic.Interface, sweep.Options) (*sweep.Report, error)
	sweepApply func(context.Context, kubernetes.Interface, dynamic.Interface, *sweep.Report) error

	// stageCatalog and catalogTrustedRoot are what VerifyCatalogArtifact
	// pulls a catalog with and checks its signatures against; a nil trust
	// root is the public-good one. They are seams because a registry and a
	// Sigstore trust root that sign test catalogs are otherwise out of reach.
	stageCatalog       func(context.Context, oci.RecipePullOptions) (stagedCatalogArtifact, error)
	catalogTrustedRoot attestation.TrustedRootSource

	// requireCatalogEvidence and verifyCatalogEvidence are the checks
	// RequireCatalogEvidence and AddCatalogEvidence run on indexed evidence.
	// They are seams because the evidence bundles they pull are otherwise out
	// of reach of unit tests.
	requireCatalogEvidence func(context.Context, []byte, catalogevidence.Catalog,
		catalogevidence.Options) (*catalogevidence.Verification, error)
	verifyCatalogEvidence func(context.Context, catalogindex.Entry, string, catalogevidence.Catalog,
		catalogevidence.Options) (*evverifier.VerifyResult, error)
}

func defaultClientDependencies() clientDependencies {
	return clientDependencies{
		newOCIProvider: func(
			ctx context.Context,
			embedded *recipe.EmbeddedDataProvider,
			config ocisource.Config,
		) (recipe.DataProvider, error) {

			return ocisource.New(ctx, embedded, config)
		},
		deployAndCollect:       snapshotter.DeployAndCollect,
		readInventory:          inventory.Read,
		scanAtRisk:             inventory.ScanAtRisk,
		scanCRDOwners:          inventory.ScanCRDOwners,
		sweepPlan:              sweep.Plan,
		sweepApply:             sweep.Execute,
		stageCatalog:           stageCatalogArtifact,
		requireCatalogEvidence: catalogevidence.Require,
		verifyCatalogEvidence:  catalogevidence.VerifyEntry,
	}
}

// NewClient constructs a Client with the supplied functional options. OCI
// source construction uses a bounded compatibility context; callers that need
// cancellation or a tighter deadline should use NewClientContext.
// Callers must provide a recipe source via WithRecipeSource.
//
// For FilesystemSource, the external directory is layered OVER the
// embedded recipe data — files in the directory override embedded
// equivalents, and recipes must include a registry.yaml at the root.
// ExternalFilesystemSource disables all embedded catalog merging and fallback.
//
// OCI sources require an immutable sha256 manifest digest. One
// defaults.OCIRecipeConstructionTimeout deadline bounds the complete OCI
// source construction; nested per-phase pull deadlines can only shorten that
// shared budget.
func NewClient(opts ...Option) (*Client, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaults.OCIRecipeConstructionTimeout)
	defer cancel()
	return newClientWithContextAndDependencies(ctx, defaultClientDependencies(), opts...)
}

// NewClientContext constructs a Client with the supplied functional options
// and derives all OCI source I/O from ctx. The complete operation remains
// bounded by defaults.OCIRecipeConstructionTimeout when the caller provides a
// longer deadline or no deadline.
func NewClientContext(ctx context.Context, opts ...Option) (*Client, error) {
	if ctx == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"context is required for client construction")
	}
	ctx, cancel := context.WithTimeout(ctx, defaults.OCIRecipeConstructionTimeout)
	defer cancel()
	return newClientWithContextAndDependencies(ctx, defaultClientDependencies(), opts...)
}

func newClientWithContextAndDependencies(
	ctx context.Context,
	deps clientDependencies,
	opts ...Option,
) (*Client, error) {

	if ctx == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"context is required for client construction")
	}
	if err := clientConstructionContextError(ctx); err != nil {
		return nil, err
	}
	c := &Client{deps: &deps}

	for _, opt := range opts {
		// Skip nil Option entries defensively — a caller building a
		// dynamic []Option (e.g., conditional appends) can hand us nil
		// without intending a panic. The cost of the guard is one
		// branch per option; the alternative is a hard crash inside
		// the With*-applied closure dereference.
		if opt == nil {
			continue
		}
		opt(c)
	}

	if c.source.kind == sourceKindUnset {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"recipe source is required — pass WithRecipeSource")
	}
	if err := validateSourceConfiguration(c); err != nil {
		return nil, err
	}

	if err := c.recordCatalogDir(); err != nil {
		return nil, err
	}
	dp, err := c.buildSource(ctx, deps)
	if err != nil {
		return nil, err
	}
	if c.source.kind == sourceKindOCI {
		_, inventoryErr := dp.ReadFile(ctx, "artifacts/inventory.yaml")
		if inventoryErr == nil {
			return nil, joinDataProviderCleanup(artifact.Invalid("artifact-source-unsupported", "OCI catalogs cannot supply an artifact inventory"), dp)
		}
		if !stderrors.Is(inventoryErr, fs.ErrNotExist) && !stderrors.Is(inventoryErr, errors.New(errors.ErrCodeNotFound, "")) {
			return nil, joinDataProviderCleanup(errors.PropagateOrWrap(inventoryErr, errors.ErrCodeInvalidRequest, "inspect OCI catalog artifact inputs"), dp)
		}
	}
	var artifactOptions ArtifactOptions
	if c.artifactOptions != nil {
		artifactOptions = *c.artifactOptions
	}
	composed, composeErr := recipe.ComposeArtifacts(ctx, dp, artifactOptions)
	if composeErr != nil {
		return nil, joinDataProviderCleanup(composeErr, dp)
	}
	dp = composed
	// Serve a --data catalog from bytes captured once, so the identity
	// recorded in a recipe describes every file this Client reads. A
	// directory the capture refuses for its contents was accepted before the
	// capture existed, so it keeps loading uncaptured, without an identity,
	// until uncapturedCatalogNotice's removal release. A case-insensitive
	// refusal is not deprecated and keeps loading after that release.
	//
	// A catalog composed with ComposedSource is not captured, and records no
	// identity: the identity describes one embedded catalog, or one --data
	// directory over it, and per-catalog digests are a later phase.
	if layered, ok := dp.(*recipe.LayeredDataProvider); ok && !recipe.IsComposedCatalog(layered) {
		snapshot, snapshotErr := newCatalogSnapshot(ctx, layered)
		switch {
		case snapshotErr == nil:
			dp = snapshot
		case c.requireCapture:
			message := "capture recipe catalog " + layered.ExternalDir()
			if recipe.IsCatalogNotCaptured(snapshotErr) {
				return nil, joinDataProviderCleanup(errors.Wrap(errors.ErrCodeInvalidRequest,
					message+": a captured catalog is required; "+captureRemedy(snapshotErr), snapshotErr), dp)
			}
			return nil, joinDataProviderCleanup(errors.PropagateOrWrap(snapshotErr, errors.ErrCodeInvalidRequest, message), dp)
		case recipe.IsCatalogCaseInsensitive(snapshotErr):
			slog.Warn("--data catalog not captured on a case-insensitive filesystem; "+
				"recipes resolved from it record no metadata.catalog", "dataDir", layered.ExternalDir(), "reason", snapshotErr)
		case recipe.IsCatalogNotCaptured(snapshotErr):
			slog.Warn("--data catalog not captured; recipes resolved from it record no metadata.catalog",
				"dataDir", layered.ExternalDir(), "error", snapshotErr)
			warnDeprecation(uncapturedCatalogNotice)
		default:
			return nil, joinDataProviderCleanup(errors.PropagateOrWrap(snapshotErr, errors.ErrCodeInvalidRequest, "capture recipe catalog"), dp)
		}
	}
	if err = clientConstructionContextError(ctx); err != nil {
		return nil, joinDataProviderCleanup(err, dp)
	}
	if c.allowListsFromEnv {
		// Loading the catalog seeds its criteria registry with the values
		// its overlays declare.
		if _, loadErr := recipe.LoadMetadataStoreFor(ctx, dp); loadErr != nil {
			return nil, joinDataProviderCleanup(errors.PropagateOrWrap(loadErr, errors.ErrCodeInvalidRequest, "load recipe catalog for allowlists"), dp)
		}
		parsed, parseErr := recipe.ParseAllowListsFromEnvFor(recipe.GetCriteriaRegistryFor(dp))
		if parseErr != nil {
			return nil, joinDataProviderCleanup(parseErr, dp)
		}
		c.allowLists = WrapAllowLists(parsed)
	}

	// Bind the Builder to this Client's own DataProvider via
	// recipe.WithDataProvider. Pre-v0.12 the facade used
	// recipe.SetDataProvider here, mutating a process-global —
	// concurrent Clients constructed from different sources would
	// silently clobber each other. The per-Builder binding makes
	// each Client's resolve path use its own cached metadata
	// store and component registry.
	// Construction-time write to builder/dp doesn't need the lock —
	// the Client isn't visible to other goroutines until NewClient
	// returns — but using the same mu Lock pattern here keeps the
	// access pattern uniform and makes the field-mutation rule
	// trivial to verify by grep.
	builderOpts := []recipe.Option{recipe.WithDataProvider(dp)}
	if c.version != "" {
		builderOpts = append(builderOpts, recipe.WithVersion(c.version))
	}
	c.mu.Lock()
	c.builder = recipe.NewBuilder(builderOpts...)
	c.dp = dp
	c.mu.Unlock()

	slog.Debug("aicr client constructed",
		"source.kind", c.source.kind,
		"source.path", c.source.path,
		"source.registry", c.source.registry,
	)

	return c, nil
}

// recordCatalogDir records a filesystem source's directory at construction: its
// identity, and its absolute path, so a later change of working directory moves
// neither CheckOutputPath nor the catalog evidence gate's re-capture.
func (c *Client) recordCatalogDir() error {
	if c.source.kind != sourceKindFilesystem {
		return nil
	}
	// A directory that cannot be read is reported by the provider.
	if info, statErr := os.Stat(c.source.path); statErr == nil {
		c.catalogDir = info
	}
	abs, err := filepath.Abs(c.source.path)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("resolve catalog directory %q", c.source.path), err)
	}
	c.catalogPath = abs
	return nil
}

// validateSourceConfiguration validates the order-independent combination of
// recipe-source and source-only options before any provider or registry I/O.
func validateSourceConfiguration(c *Client) error {
	// WithRequiredCatalogCapture promises a captured catalog, whose identity a
	// recipe records. A composition has no captured identity yet: per-catalog
	// digests are a later phase.
	if c.source.kind == sourceKindComposed && c.requireCapture {
		return errors.New(errors.ErrCodeInvalidRequest,
			"a captured catalog is required, and a catalog composed with ComposedSource cannot be captured")
	}
	if c.source.kind == sourceKindOCI && c.artifactOptions != nil {
		return artifact.Invalid("artifact-source-unsupported", "OCI catalog composition is not supported")
	}
	hasOCIOptions := c.ociSource.tempDir != nil
	if c.source.kind != sourceKindOCI {
		if hasOCIOptions {
			return errors.New(errors.ErrCodeInvalidRequest,
				"OCI source options require WithRecipeSource(OCISource(...))")
		}
		return nil
	}

	pullOptions := oci.RecipePullOptions{
		Repository: c.source.registry,
		Selector:   c.source.selector,
	}
	if c.ociSource.tempDir != nil {
		if *c.ociSource.tempDir == "" {
			return errors.New(errors.ErrCodeInvalidRequest,
				"OCI source temporary-directory parent must be non-empty")
		}
		pullOptions.TempDir = *c.ociSource.tempDir
	}
	digestSelector, err := oci.ValidateRecipePullOptions(pullOptions)
	if err != nil {
		return err
	}
	if !digestSelector {
		return errors.New(errors.ErrCodeInvalidRequest,
			"OCI recipe source requires a sha256 manifest digest selector")
	}
	if c.ociSource.tempDir != nil {
		if err := validateOCITempDir(*c.ociSource.tempDir); err != nil {
			return err
		}
	}
	return nil
}

func validateOCITempDir(parent string) error {
	abs, err := filepath.Abs(parent)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest,
			"resolve OCI source temporary-directory parent", err)
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest,
			"inspect OCI source temporary-directory parent", err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New(errors.ErrCodeInvalidRequest,
			"OCI source temporary-directory parent must be an existing real directory")
	}
	if info.Mode().Perm()&0o222 == 0 {
		return errors.New(errors.ErrCodeInvalidRequest,
			"OCI source temporary-directory parent must be writable")
	}
	return nil
}

// Close releases this Client's cached metadata store, component registry,
// and criteria registry from the recipe package's internal caches. Call when
// a Client is no longer needed (cache eviction in a higher-level
// memoiser, controller shutdown) to prevent unbounded memory
// growth — the recipe package keys its caches on DataProvider
// identity and does not auto-evict, so a process that observes many
// distinct recipe sources over time would otherwise grow memory
// monotonically.
//
// Safe to call on a nil receiver and safe to call concurrently or multiple
// times. Every non-nil caller waits for the same teardown and receives the
// same cached cleanup result. OCI-backed Clients remove only the private child
// workspace they own; a removal failure is returned with its structured code.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		c.closeErr = c.close()
	})
	return c.closeErr
}

func (c *Client) close() error {
	c.mu.Lock()
	dp := c.dp
	c.dp = nil
	c.builder = nil
	c.mu.Unlock()

	// Drain in-flight cache-using calls before evicting. Each
	// entry point Add(1)s under the read lock; because Close
	// acquires the write lock, any in-flight increment is visible
	// here. New callers arriving after the write-lock release see
	// c.builder == nil and reject early without incrementing, so
	// the WaitGroup converges. Without this drain a resolve in
	// progress could repopulate storeCache[dp] after the Evict
	// calls below — silently leaking cache entries after Close.
	c.inflight.Wait()

	// Evict every cache before closing the provider: an OCI provider removes
	// its private workspace during Close, so no cache may retain materialized
	// catalog state past that ownership boundary.
	evictProviderCaches(dp)
	closer, ok := dp.(io.Closer)
	if !ok {
		return nil
	}
	return errors.PropagateOrWrap(closer.Close(), errors.ErrCodeInternal,
		"failed to close recipe data provider")
}

// LoadCatalog eagerly loads (and caches) this Client's metadata store,
// which has the side effect of seeding THIS Client's per-provider criteria
// registry from every overlay's spec.criteria. Call it before parsing
// criteria through CriteriaRegistry so values contributed by a
// FilesystemSource --data overlay are admitted by the registry's lookups.
//
// This mirrors the pre-facade eager recipe.LoadCatalog the CLI ran after
// SetDataProvider, but seeds the Client's OWN provider registry rather than
// the process-global one — so two Clients built from different sources keep
// isolated criteria registries.
//
// Errors propagate with their structured codes preserved (a malformed
// overlay surfaces as ErrCodeInvalidRequest, not masked as ErrCodeInternal)
// via PropagateOrWrap.
//
// The same guards as the resolve methods apply: nil receiver and nil context
// are rejected with ErrCodeInvalidRequest, and a closed Client is rejected.
func (c *Client) LoadCatalog(ctx context.Context) error {
	if c == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if ctx == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}

	// Snapshot the per-Client provider under the read lock so a concurrent
	// Close can't race the read; Add to inflight under the lock so Close's
	// drain observes the increment. Same protocol as ResolveRecipeFromCriteria.
	c.mu.RLock()
	if c.builder == nil {
		c.mu.RUnlock()
		return errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized (or already closed)")
	}
	dp := c.dp
	c.inflight.Add(1)
	c.mu.RUnlock()
	defer c.inflight.Done()

	ctx, cancel := context.WithTimeout(ctx, defaults.RecipeOperationTimeout)
	defer cancel()

	if _, err := recipe.LoadMetadataStoreFor(ctx, dp); err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to load recipe catalog")
	}
	return nil
}

// ListCatalog returns catalog entries for all overlays known to this Client,
// optionally narrowed by the filter criteria. Call LoadCatalog first so the
// catalog is fully populated before calling this.
//
// Each entry carries the overlay name, its criteria, whether it is a leaf
// (IsLeaf=true means no other overlay inherits from it), its data provenance
// ("embedded" or "external"), and its effective configuration profile — the
// declaration reachable from that overlay after inheritance and co-match
// resolution, nil when the overlay reaches none. Entries are returned in
// ascending name order for deterministic output.
//
// When filter is non-nil, only overlays whose criteria carry the exact values
// specified in each non-empty/non-"any" filter dimension are returned. Setting
// a filter dimension to "" or "any" places no constraint on that dimension.
//
// Returns ErrCodeInvalidRequest on a nil or closed Client, or when an overlay
// reachable from the filtered set declares an invalid profile — profile
// declarations are validated during projection, so a malformed declaration
// fails the whole call rather than yielding a partial catalog. Returns
// ErrCodeTimeout if ctx is canceled during projection, and propagates
// ErrCodeInternal if the underlying metadata store cannot be loaded.
func (c *Client) ListCatalog(ctx context.Context, filter *Criteria) ([]CatalogEntry, error) {
	if c == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if ctx == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}

	c.mu.RLock()
	if c.builder == nil {
		c.mu.RUnlock()
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized (or already closed)")
	}
	dp := c.dp
	c.inflight.Add(1)
	c.mu.RUnlock()
	defer c.inflight.Done()

	ctx, cancel := context.WithTimeout(ctx, defaults.RecipeOperationTimeout)
	defer cancel()

	store, err := recipe.LoadMetadataStoreFor(ctx, dp)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to load recipe catalog")
	}

	raw, err := store.ListCatalogWithProfiles(ctx, toInternalCriteria(filter))
	if err != nil {
		return nil, err
	}
	entries := make([]CatalogEntry, len(raw))
	for i, e := range raw {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, errors.Wrap(errors.ErrCodeTimeout, "catalog response conversion canceled", ctxErr)
		}
		var crit Criteria
		if wrapped := WrapCriteria(e.Criteria); wrapped != nil {
			crit = *wrapped
		}
		entries[i] = CatalogEntry{
			Name:     e.Name,
			Criteria: crit,
			IsLeaf:   e.IsLeaf,
			Source:   e.Source,
		}
		if e.Profile != nil {
			entries[i].Profile = &ProfileSummary{
				Name:        e.Profile.Name,
				Description: e.Profile.Description,
				Default:     e.Profile.Default,
				Values:      append([]string(nil), e.Profile.Values...),
			}
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, errors.Wrap(errors.ErrCodeTimeout, "catalog response conversion canceled", ctxErr)
	}
	return entries, nil
}

// CriteriaRegistry returns the per-DataProvider criteria registry for THIS
// Client. CLI/library callers use it to parse criteria values (so --data
// overlay contributions validate) and to apply strict mode against the same
// provider the Client resolves with. Call LoadCatalog first so the registry
// is seeded from the provider's overlays before parsing.
//
// Returns the registry for this Client's provider via
// recipe.GetCriteriaRegistryFor. On a nil or closed Client this returns a
// fresh ephemeral registry so callers can defensively call without
// nil-checking, matching the existing lenient accessor behavior.
func (c *Client) CriteriaRegistry() *CriteriaRegistry {
	return c.criteriaRegistry(recipe.GetCriteriaRegistryFor)
}

// AllowLists returns a copy of the allowlists that fence the Client's
// resolve path, or nil when none do.
func (c *Client) AllowLists() *AllowLists {
	if c == nil || c.allowLists == nil {
		return nil
	}
	return &AllowLists{
		Accelerators: slices.Clone(c.allowLists.Accelerators),
		Services:     slices.Clone(c.allowLists.Services),
		Intents:      slices.Clone(c.allowLists.Intents),
		OSTypes:      slices.Clone(c.allowLists.OSTypes),
	}
}

// CriteriaFromSnapshot derives recipe criteria from a snapshot's measurements.
//
// This is the snapshot-to-recipe entry point. Without it the workflow could not
// be completed through pkg/client/v1 alone: the CLI reached into
// pkg/fingerprint and pkg/recipe to do this, and the integrator guide had to
// document that escape hatch, which contradicts this package's promise to be
// the whole integration surface (#2437, #2016).
//
// Criteria are parsed against this Client's provider-scoped registry, so an
// external --data catalog that registers its own accelerator or service values
// resolves them the same way the Client will when it resolves the recipe. A
// package-level helper could not do that.
//
// The returned criteria are a starting point, not a verdict: callers layer
// config and flag overrides on top before resolving. Every dimension the
// snapshot could not determine is left as the "any" wildcard rather than
// guessed.
//
// Returns ErrCodeInvalidRequest for a nil snapshot, since a caller asking for
// criteria from nothing has a bug rather than an empty result.
func (c *Client) CriteriaFromSnapshot(snap *Snapshot) (*Criteria, error) {
	// The lifecycle guards are not boilerplate here. CriteriaRegistry() is
	// deliberately lenient -- a nil or closed Client gets a fresh ephemeral
	// registry so callers can use it defensively -- so without these checks a
	// nil or closed Client silently derived criteria against the DEFAULT
	// registry and returned them with no error. That is the one thing this
	// method exists to avoid: an external --data catalog's registered values
	// would be missing and the caller would never know.
	if c == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if snap == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"snapshot is required to derive criteria")
	}

	c.mu.RLock()
	if c.builder == nil {
		c.mu.RUnlock()
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"aicr client not initialized (or already closed)")
	}
	c.inflight.Add(1)
	c.mu.RUnlock()
	defer c.inflight.Done()

	internal := snap.Unwrap()
	if internal == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"snapshot could not be read")
	}

	// A snapshot with no measurements yields the all-"any" criteria rather than
	// an error: that is a legitimate result for a cluster the collectors could
	// not characterize, and the caller's own minimum-specificity check is what
	// decides whether it is usable.
	derived := fingerprint.FromMeasurements(internal.Measurements).
		ToCriteria(c.CriteriaRegistry())
	return WrapCriteria(derived), nil
}

// criteriaRegistry isolates the cache getter so the Close lifecycle can be
// tested with a deterministically blocked cache access.
func (c *Client) criteriaRegistry(
	getRegistry func(recipe.DataProvider) *recipe.CriteriaRegistry,
) *CriteriaRegistry {

	if c == nil {
		return recipe.NewCriteriaRegistry()
	}

	// Join the same operation-vs-Close protocol as every other cache-using
	// entry point. The increment must happen under the read lock so Close
	// either observes this operation and drains it before eviction, or marks
	// the Client closed before this operation can begin. Call the cache getter
	// after releasing the lock so callbacks cannot deadlock with Close.
	c.mu.RLock()
	if c.builder == nil {
		c.mu.RUnlock()
		return recipe.NewCriteriaRegistry()
	}
	dp := c.dp
	c.inflight.Add(1)
	c.mu.RUnlock()
	defer c.inflight.Done()

	return getRegistry(dp)
}

// assertOwns rejects RecipeResults that were not produced by this Client.
// Every Client method that returns a RecipeResult stamps the owner field
// with the producing Client's pointer identity; passing result A to
// client B silently mixed A's component refs with B's DataProvider reads
// before this check existed, producing wrong Helm values or supplemental
// manifests with no error.
//
// A nil owner means the RecipeResult did not come from a Client (e.g.,
// WrapResolved or a struct literal). The bundle, validate, preflight,
// CombinedReport and evidence methods reject such a result, so the check
// rejects nil owner as well; MirrorInventory does not call this and accepts an
// unowned result by design.
//
// The error embeds %p of both pointers; in controller logs that lets an
// operator distinguish "wrong Client" from "no Client at all" without
// adding telemetry surface.
func (c *Client) assertOwns(r *RecipeResult) error {
	if r.owner == c {
		return nil
	}
	return errors.NewWithContext(errors.ErrCodeInvalidRequest,
		"RecipeResult was produced by a different Client (or constructed outside ResolveRecipe); cross-client use is not permitted",
		map[string]any{
			"expectedOwner": fmt.Sprintf("%p", c),
			"actualOwner":   fmt.Sprintf("%p", r.owner),
		})
}

// enforceAllowLists rejects criteria values outside the Client's
// configured allowlists. When no allowlists are set (the common case),
// it is a no-op. The underlying AllowLists.ValidateCriteria already
// returns a pkg/errors-coded error, so the result is returned as-is
// rather than re-wrapped.
//
// Accepts the upstream pkg/recipe.Criteria because all in-tree callers
// (resolveCriteria, ResolveRecipeFromSnapshot) already hold the internal
// shape post-translation; routing back through the facade would force a
// pointless round-trip.
func (c *Client) enforceAllowLists(criteria *recipe.Criteria) error {
	if c.allowLists == nil {
		return nil
	}
	return ToInternalAllowLists(c.allowLists).ValidateCriteria(criteria)
}

// ResolveRecipe maps a RecipeRequest to a concrete validated recipe.
// It wraps pkg/recipe.Builder.BuildFromCriteria with a stable external
// request shape so AICR's internal Criteria type can evolve without
// breaking consumers.
//
// Pinned recipe references (req.PinnedName / req.PinnedVersion) are
// not yet supported by the facade and return ErrCodeUnavailable. The
// field is reserved so callers can adopt it without API churn when
// the underlying builder gains pinning support.
func (c *Client) ResolveRecipe(ctx context.Context, req RecipeRequest) (*RecipeResult, error) {
	if c == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if ctx == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}

	// Snapshot builder under the read lock so a concurrent Close
	// can't race with the read. Multiple ResolveRecipe calls run
	// in parallel; only Close blocks them (briefly).
	//
	// Add to inflight while holding the read lock so Close's
	// write-lock-then-Wait protocol observes the increment. Done()
	// runs on return so Close's Wait converges once this call's
	// LoadMetadataStoreFor work has finished — preventing the
	// resolve from repopulating storeCache[dp] after Close evicted.
	c.mu.RLock()
	builder := c.builder
	if builder == nil {
		c.mu.RUnlock()
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized (or already closed)")
	}
	c.inflight.Add(1)
	c.mu.RUnlock()
	defer c.inflight.Done()

	// Apply a hard deadline so callers that pass an unbounded
	// context still get a bounded resolve. context.WithTimeout
	// honors the smaller of the parent deadline and ours, so
	// callers with a tighter deadline keep their value. Placed
	// AFTER the nil-receiver and closed-Client guards so tests
	// that pass an already-canceled context still flow through
	// the same error paths they did before.
	ctx, cancel := context.WithTimeout(ctx, defaults.RecipeOperationTimeout)
	defer cancel()

	if req.PinnedName != "" || req.PinnedVersion != "" {
		return nil, errors.NewWithContext(
			errors.ErrCodeUnavailable,
			"pinned recipe references are not yet supported by the facade",
			map[string]any{
				"pinnedName":    req.PinnedName,
				"pinnedVersion": req.PinnedVersion,
			},
		)
	}

	criteria, err := criteriaFromRequest(req, recipe.GetCriteriaRegistryFor(builder.DataProvider()))
	if err != nil {
		return nil, err
	}

	var resolveOpts []RecipeResolveOption
	if req.InheritFrom != "" {
		resolveOpts = append(resolveOpts, WithInheritFrom(req.InheritFrom))
	}
	if req.Inherit != "" {
		resolveOpts = append(resolveOpts, WithInherit(req.Inherit))
	}
	if req.Profile != "" {
		resolveOpts = append(resolveOpts, WithProfile(req.Profile))
	}
	if req.AccountingMode != "" {
		resolveOpts = append(resolveOpts, WithAccountingMode(req.AccountingMode))
	}
	if req.GKETCPXOInterfaces != "" {
		resolveOpts = append(resolveOpts, WithGKETCPXOInterfaces(req.GKETCPXOInterfaces))
	}
	resolveCfg, err := resolveRecipeConfig(resolveOpts...)
	if err != nil {
		return nil, err
	}
	internal, err := c.resolveCriteria(ctx, builder, criteria, resolveOpts...)
	if err != nil {
		// Don't re-wrap with ErrCodeInternal — the builder already
		// returns a structured error with the appropriate code
		// (ErrCodeInvalidRequest for bad criteria, ErrCodeTimeout
		// for context expiry, etc.). Wrapping unconditionally would
		// mask the inner code from callers doing errors.Is checks
		// downstream. See AGENTS.md "Don't double-wrap errors that
		// already have proper codes".
		return nil, err
	}

	// Applied to the resolved refs before the facade projection, so the
	// emitted recipe, the Components view and anything bundled from them all
	// name the namespace the prior artifact deployed into.
	if req.InheritFrom != "" {
		if inheritErr := c.inheritIdentity(ctx, req.InheritFrom, resolveCfg.inheritMode, builder.DataProvider(), internal); inheritErr != nil {
			return nil, inheritErr
		}
	}

	if artifactErr := internal.ValidateArtifactLock(ctx, internal.ComponentRefs, nil, nil); artifactErr != nil {
		return nil, artifactErr
	}
	result, err := recipeResultFromInternal(internal)
	if err != nil {
		return nil, err
	}
	// Stamp the owning Client so the bundle, validate, preflight, and
	// evidence methods can reject cross-client misuse. Pointer identity
	// is the token — unforgeable from outside this package because
	// RecipeResult.owner is unexported.
	result.owner = c
	return result, nil
}

// inheritIdentity overwrites the selected parts of resolved's component
// identity with the ones a prior recipe or
// bundle already deployed, so a moved registry default does not relocate or
// replace a running component when the recipe is regenerated.
//
// No kubeconfig is threaded through: inheritedRecipePath rejects the only
// artifact form that would need one.
// dp is the provider the outer operation already captured under mu, and the
// prior artifact loads through it directly rather than through the public
// LoadRecipe. LoadRecipe re-runs the closed-client check, so a concurrent Close
// that cleared c.builder after the outer call was admitted would fail this
// nested load with "already closed" while Close itself is still waiting on that
// same call's inflight count to drain.
func (c *Client) inheritIdentity(
	ctx context.Context, inheritFrom string, selection *recipe.InheritMode, dp recipe.DataProvider, resolved *recipe.RecipeResult,
) error {

	path, err := inheritedRecipePath(inheritFrom)
	if err != nil {
		return err
	}
	// Checked before loading, because the loader auto-hydrates a RecipeMetadata
	// overlay against the CURRENT data provider. That hydration would succeed
	// and hand back identity derived from the registry this binary ships,
	// which are the values inheritance exists to override, so the flag would
	// silently do the opposite of what it promises.
	if kindErr := requireHydratedRecipe(path, inheritFrom); kindErr != nil {
		return kindErr
	}
	// Empty kubeconfig is safe: inheritedRecipePath rejects cm://, the only
	// artifact form whose load would contact a cluster.
	mode := recipe.InheritAll
	if selection != nil {
		mode = *selection
	}
	priorInternal, err := loadInheritanceSource(ctx, path, c.version, mode, dp)
	if err != nil {
		// The loader already returns structured errors with the right code.
		return err
	}
	// Empty is the reachable half of this guard, not nil: nothing on the load
	// path rejects a recipe whose componentRefs list is empty, and
	// ApplyInheritedIdentity returns immediately for one. Letting that through
	// would re-derive every identity from the current registry while reporting
	// success, which is the relocation this flag exists to prevent.
	if priorInternal == nil || len(priorInternal.ComponentRefs) == 0 {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"inherit-from %s carries no components to inherit identity from", inheritFrom))
	}
	if criteriaErr := checkInheritCriteria(resolved.Criteria, priorInternal.Criteria, inheritFrom); criteriaErr != nil {
		return criteriaErr
	}
	if mode == recipe.InheritAll && priorInternal.Metadata.Artifacts != nil {
		if err := recipe.CheckArtifactInputs(priorInternal.Metadata.Artifacts, dp); err != nil {
			return err
		}
	}
	if applyErr := recipe.ApplyInheritedIdentityWithMode(resolved.ComponentRefs, priorInternal.ComponentRefs, mode); applyErr != nil {
		return applyErr
	}
	if mode == recipe.InheritAll {
		if namesErr := c.inheritObjectNames(ctx, inheritFrom, resolved); namesErr != nil {
			return namesErr
		}
	}
	// An inherited namespace lands after registry defaulting checked it, so a
	// prior artifact could otherwise move a component out of a namespace its
	// chart hard-codes.
	if nsErr := recipe.CheckFixedNamespaces(dp, resolved.ComponentRefs); nsErr != nil {
		return nsErr
	}
	// The inherited fields land after the resolved recipe was last validated,
	// and a prior artifact can carry a combination the current registry's
	// shape rejects, so check again before anything is emitted or bundled.
	// Object-name pins are written into Overrides above, so this sees them too.
	if err := resolved.ValidateCoherence(); err != nil {
		return err
	}
	// The builder left this check for the manifest lists the prior artifact
	// supplies, which can give two components the same CRD or take one away.
	return resolved.CheckCRDOwnership(ctx)
}

// checkInheritCriteria rejects a prior artifact resolved for a different
// service, accelerator, intent or OS. Same-named components differ across
// those, so inheriting their manifest sets and charts would import another
// environment's deployment. A dimension either side leaves unset or "any" does
// not count, and neither do platform and nodes, which grow a deployment rather
// than relocate it.
func checkInheritCriteria(resolved, prior *recipe.Criteria, inheritFrom string) error {
	if resolved == nil || prior == nil {
		return nil
	}
	for _, d := range []struct{ name, now, was string }{
		{"service", string(resolved.Service), string(prior.Service)},
		{"accelerator", string(resolved.Accelerator), string(prior.Accelerator)},
		{"intent", string(resolved.Intent), string(prior.Intent)},
		{"os", string(resolved.OS), string(prior.OS)},
	} {
		unset := func(v string) bool { return v == "" || v == "any" }
		if unset(d.now) || unset(d.was) || d.now == d.was {
			continue
		}
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"inherit-from %s was resolved for %s %q but this recipe resolves for %q, "+
				"so its component identity does not describe this deployment",
			inheritFrom, d.name, d.was, d.now))
	}
	return nil
}

// inheritObjectNames pins the object names the prior bundle deployed with, so
// a values-file edit that drops a fullnameOverride does not rename a running
// release's objects on the next regenerate.
//
// Only a bundle can answer. A resolved recipe records valuesFile as a path
// resolved against whichever binary reads it, so re-reading a prior recipe's
// values would yield the values THIS binary ships — the very ones inheritance
// is meant to override. That is reported rather than silently skipped, and it
// is a warning rather than an error because the namespace half of the flag
// still did its job.
func (c *Client) inheritObjectNames(
	ctx context.Context, inheritFrom string, resolved *recipe.RecipeResult,
) error {

	dir, isBundle := bundleDirectory(inheritFrom)
	if !isBundle {
		slog.Warn("inherit-from cannot pin object names from a recipe file",
			"inheritFrom", inheritFrom,
			"reason", "a recipe records its values by reference, so it does not state the object "+
				"names it deployed with",
			"remedy", "pass the bundle directory that was deployed")
		return nil
	}

	values, err := bundleinfo.ReadReleaseValues(ctx, dir)
	if err != nil {
		if stderrors.Is(err, errors.New(errors.ErrCodeNotFound, "")) {
			slog.Warn("inherit-from cannot pin object names from this bundle",
				"inheritFrom", inheritFrom,
				"reason", "it has no "+bundleinfo.FileName+", so it predates build-record stamping")
			return nil
		}
		// A well-formed bundle whose names are not all stated where they can
		// be read. Like the case above, and unlike an incomplete bundle, the
		// namespace half still holds, so this warns rather than refusing.
		if stderrors.Is(err, errors.New(errors.ErrCodeUnavailable, "")) {
			slog.Warn("inherit-from cannot pin object names from this bundle",
				"inheritFrom", inheritFrom, "reason", err.Error())
			return nil
		}
		return err
	}

	prior, err := projectObjectNames(values)
	if err != nil {
		return err
	}
	// Read before pinning, so references are found under the current names.
	currentValues, err := internalMergedValues(ctx, resolved)
	if err != nil {
		return err
	}
	current, err := projectObjectNames(currentValues)
	if err != nil {
		return err
	}
	pins, err := recipe.ApplyInheritedObjectNames(resolved.ComponentRefs, prior, current)
	if err != nil {
		return err
	}
	warnUnreboundObjectNames(inheritFrom, pins,
		recipe.FindObjectNameReferences(pins, resolved.ComponentRefs, currentValues))
	return nil
}

// warnUnreboundObjectNames logs a warning for each of pins with
// HealthCheckMayBeStale set and for each of refs.
func warnUnreboundObjectNames(inheritFrom string, pins []recipe.ObjectNamePin, refs []recipe.ObjectNameReference) {
	for _, pin := range pins {
		if !pin.HealthCheckMayBeStale {
			continue
		}
		slog.Warn("inherit-from pinned an object name its health check may not assert",
			"inheritFrom", inheritFrom,
			"component", pin.Component,
			"field", pin.Path,
			"inherited", pin.Inherited,
			"current", pin.Current,
			"reason", "a check is rebound only for a fullnameOverride both artifacts state, only where an "+
				"object name begins with it, and only when no other pin moves the same current name to a "+
				"different inherited one. An unset side takes a name the chart derives from the release",
			"remedy", "check the component's health check against the deployed object names")
	}
	for _, ref := range refs {
		slog.Warn("inherit-from pinned an object name that another setting may still address by its current name",
			"inheritFrom", inheritFrom,
			"component", ref.Pin.Component,
			"field", ref.Pin.Path,
			"inherited", ref.Pin.Inherited,
			"current", ref.Pin.Current,
			"referencedBy", ref.Component,
			"location", ref.Location,
			"remedy", "override the reference to the inherited name if it addresses this object")
	}
}

// requireHydratedRecipe rejects an inheritance source that is not already a
// resolved RecipeResult.
//
// Only the kind is read, from a bounded prefix: the document is operator-
// supplied and the full parse belongs to the loader. An empty kind is accepted
// because the loader still treats a headerless document as a RecipeResult.
func requireHydratedRecipe(path, ref string) error {
	f, err := os.Open(path)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("inherit-from %s is not readable", ref), err)
	}
	defer f.Close() //nolint:errcheck // read-only handle
	data, err := io.ReadAll(io.LimitReader(f, defaults.MaxRecipePOSTBytes))
	if err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("inherit-from %s is not readable", ref), err)
	}
	var probe struct {
		Kind string `yaml:"kind"`
	}
	if err := yaml.Unmarshal(data, &probe); err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("inherit-from %s is not valid YAML", ref), err)
	}
	if probe.Kind != "" && probe.Kind != recipe.RecipeResultKind {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"inherit-from %s is a %s; it must be a resolved %s (a recipe generated by "+
				"aicr recipe, or the recipe.yaml at a bundle root). An overlay would be "+
				"hydrated against the current registry, producing the identity inheritance "+
				"is meant to override", ref, probe.Kind, recipe.RecipeResultKind))
	}
	return nil
}

// resolveCriteria is the shared path: allowlist enforcement + build. Callers
// snapshot the builder under the read lock and pass it in; they own the lossy-
// vs-lossless projection and owner stamping. The criteria parameter is the
// upstream pkg/recipe.Criteria shape — facade entry points translate via
// toInternalCriteria before reaching here.
func (c *Client) resolveCriteria(
	ctx context.Context,
	builder *recipe.Builder,
	criteria *recipe.Criteria,
	opts ...RecipeResolveOption,
) (*recipe.RecipeResult, error) {

	if err := c.enforceAllowLists(criteria); err != nil {
		return nil, err
	}
	cfg, buildOpts, err := recipeBuildOptions(opts...)
	if err != nil {
		return nil, err
	}
	if err := rejectSnapshotOnlyOptions(cfg); err != nil {
		return nil, err
	}
	return builder.BuildFromCriteriaWithProfile(ctx, criteria, cfg.profile, buildOpts...)
}

func recipeBuildOptions(opts ...RecipeResolveOption) (*recipeResolveConfig, []recipe.BuildOption, error) {
	cfg, err := resolveRecipeConfig(opts...)
	if err != nil {
		return nil, nil, err
	}
	var buildOpts []recipe.BuildOption
	if cfg.accountingMode != nil {
		buildOpts = append(buildOpts, recipe.WithAccountingMode(*cfg.accountingMode))
	}
	if cfg.runtimeInventoryMode != nil {
		buildOpts = append(buildOpts, recipe.WithRuntimeInventoryMode(*cfg.runtimeInventoryMode))
	}
	if cfg.tcpxoInterfaces != nil {
		buildOpts = append(buildOpts, recipe.WithGKETCPXOInterfaces(*cfg.tcpxoInterfaces))
	}
	if cfg.inheritFrom != "" {
		// inheritIdentity runs the check on the manifest lists it leaves.
		buildOpts = append(buildOpts, recipe.WithDeferredCRDOwnershipCheck())
	}
	return cfg, buildOpts, nil
}

func resolveRecipeConfig(opts ...RecipeResolveOption) (*recipeResolveConfig, error) {
	cfg := &recipeResolveConfig{}
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}
	if cfg.optErr != nil {
		return nil, cfg.optErr
	}
	if cfg.inheritMode != nil && cfg.inheritFrom == "" {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"inherit selection (--inherit / Inherit) requires --inherit-from (InheritFrom)")
	}
	return cfg, nil
}

// rejectSnapshotOnlyOptions fails a criteria-only resolve that was handed an
// option meaningful only on the snapshot path.
//
// WithSnapshotCriteriaRelaxation is rejected rather than ignored: with no
// fingerprint every dimension is caller-supplied, so relaxing one would clear
// a value the caller explicitly stated — and silently dropping the option
// would leave the caller believing they had `--snapshot` semantics.
func rejectSnapshotOnlyOptions(cfg *recipeResolveConfig) error {
	if cfg.relaxDerived {
		return errors.New(errors.ErrCodeInvalidRequest,
			"WithSnapshotCriteriaRelaxation is valid only on the snapshot resolve path "+
				"(ResolveRecipeFromSnapshot); a criteria-only resolve derives no dimensions, "+
				"so every dimension is caller-stated and none may be relaxed")
	}
	return nil
}

// ResolveRecipeFromCriteria resolves a facade Criteria into a facade
// RecipeResult. The Components projection mirrors ResolveRecipe; callers
// needing the full upstream recipe (constraints, deployment order, metadata)
// access it via the returned result's Resolved() helper.
//
// Use this when the caller already speaks the facade Criteria type (e.g.,
// a REST handler that parsed criteria from an HTTP request and translated
// via WrapCriteria) rather than the RecipeRequest shape ResolveRecipe takes.
//
// Allowlist enforcement (WithAllowLists) applies here just as it does on the
// shared resolve path: criteria outside the configured allowlist are rejected
// before the recipe is built.
//
// The same guards and synchronization as ResolveRecipe apply: nil receiver,
// nil context, and nil criteria are rejected with ErrCodeInvalidRequest; a
// closed Client is rejected; a facade-level timeout bounds the resolve.
func (c *Client) ResolveRecipeFromCriteria(ctx context.Context, criteria *Criteria) (*RecipeResult, error) {
	return c.ResolveRecipeFromCriteriaWithOptions(ctx, criteria)
}

// ResolveRecipeFromCriteriaWithProfile resolves criteria with an optional
// name=value profile selection.
func (c *Client) ResolveRecipeFromCriteriaWithProfile(
	ctx context.Context,
	criteria *Criteria,
	profile string,
) (*RecipeResult, error) {

	return c.ResolveRecipeFromCriteriaWithOptions(ctx, criteria, WithProfile(profile))
}

// ResolveRecipeFromCriteriaWithOptions is ResolveRecipeFromCriteria with
// optional per-resolution behavior such as profile selection and Slurm
// accounting ownership.
func (c *Client) ResolveRecipeFromCriteriaWithOptions(
	ctx context.Context,
	criteria *Criteria,
	opts ...RecipeResolveOption,
) (*RecipeResult, error) {

	if c == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if ctx == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}
	if criteria == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "criteria is required (got nil)")
	}

	// Snapshot builder under the read lock so a concurrent Close can't
	// race the read; Add to inflight under the lock so Close's drain
	// observes the increment. Same protocol as ResolveRecipe.
	c.mu.RLock()
	builder := c.builder
	if builder == nil {
		c.mu.RUnlock()
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized (or already closed)")
	}
	c.inflight.Add(1)
	c.mu.RUnlock()
	defer c.inflight.Done()

	ctx, cancel := context.WithTimeout(ctx, defaults.RecipeOperationTimeout)
	defer cancel()

	internal, err := c.resolveCriteria(ctx, builder, toInternalCriteria(criteria), opts...)
	if err != nil {
		return nil, err
	}
	// Re-read the options for the inherit reference alone. resolveCriteria has
	// already surfaced any option validation failure, so reading them here
	// rather than before the resolve keeps the reported error the one the
	// caller would have seen without this option.
	cfg, err := resolveRecipeConfig(opts...)
	if err != nil {
		return nil, err
	}
	if cfg.inheritFrom != "" {
		if inheritErr := c.inheritIdentity(ctx, cfg.inheritFrom, cfg.inheritMode, builder.DataProvider(), internal); inheritErr != nil {
			return nil, inheritErr
		}
	}
	if artifactErr := internal.ValidateArtifactLock(ctx, internal.ComponentRefs, nil, nil); artifactErr != nil {
		return nil, artifactErr
	}
	result, err := recipeResultFromInternal(internal)
	if err != nil {
		return nil, err
	}
	result.owner = c
	return result, nil
}

// ResolveRecipeFromSnapshot resolves a recipe from explicit Criteria and
// evaluates its constraints against an observed cluster Snapshot, mirroring
// `aicr recipe --snapshot`. It returns the facade RecipeResult; callers
// needing the upstream recipe (ComponentRefs, deployment order, per-
// constraint evaluation results) access it via Resolved().
//
// Unlike ResolveRecipeFromCriteria — which builds the recipe without
// observing the cluster — this variant threads a constraint evaluator that
// runs each resolution constraint against snap via pkg/constraints.Evaluate.
// The CLI's `recipe --snapshot` path does the same: it derives criteria from
// the snapshot fingerprint, then calls BuildFromCriteriaWithEvaluator so the
// resolved recipe records whether each constraint passed against the observed
// state.
//
// Allowlist enforcement (WithAllowLists) applies here just as it does on the
// shared resolve path: criteria outside the configured allowlist are rejected
// before the recipe is built.
//
// The criteria-coverage post-condition (issue #1542) is STRICT by default
// here: every stated criteria dimension must be honored by an applied overlay
// or resolution fails with ErrCodeInvalidRequest carrying details.uncovered.
//
// To reproduce `aicr recipe --snapshot`, which additionally relaxes
// dimensions derived from the snapshot fingerprint and retries once, pass
// WithSnapshotCriteriaRelaxation and name the dimensions you received
// explicitly:
//
//	result, err := client.ResolveRecipeFromSnapshotWithOptions(ctx, criteria, snap,
//	    aicr.WithSnapshotCriteriaRelaxation(aicr.DimensionIntent))
//
// Only the caller knows which dimensions a user stated versus which it
// derived, so the facade cannot infer that — but it does accept it as a
// parameter and applies the policy itself. Dimensions actually cleared are
// reported in RecipeResult.RelaxedDimensions.
//
// The same guards and synchronization as ResolveRecipeFromCriteria apply: nil
// receiver, nil context, nil criteria, and nil snapshot are rejected with
// ErrCodeInvalidRequest; a closed Client is rejected; a facade-level timeout
// bounds the resolve. Builder errors propagate as-is (they already carry the
// appropriate pkg/errors code) rather than being re-wrapped.
func (c *Client) ResolveRecipeFromSnapshot(ctx context.Context, criteria *Criteria, snap *Snapshot) (*RecipeResult, error) {
	return c.ResolveRecipeFromSnapshotWithOptions(ctx, criteria, snap)
}

// ResolveRecipeFromSnapshotWithProfile is the snapshot-filtered profile
// resolution path.
func (c *Client) ResolveRecipeFromSnapshotWithProfile(
	ctx context.Context,
	criteria *Criteria,
	snap *Snapshot,
	profile string,
) (*RecipeResult, error) {

	return c.ResolveRecipeFromSnapshotWithOptions(ctx, criteria, snap, WithProfile(profile))
}

// ResolveRecipeFromSnapshotWithOptions is ResolveRecipeFromSnapshot with
// optional per-resolution behavior such as profile selection and Slurm
// accounting ownership.
func (c *Client) ResolveRecipeFromSnapshotWithOptions(
	ctx context.Context,
	criteria *Criteria,
	snap *Snapshot,
	opts ...RecipeResolveOption,
) (*RecipeResult, error) {

	if c == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if ctx == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}
	if criteria == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "criteria is required (got nil)")
	}
	if snap == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "snapshot is required (got nil)")
	}

	// Snapshot builder under the read lock so a concurrent Close can't
	// race the read; Add to inflight under the lock so Close's drain
	// observes the increment. Same protocol as ResolveRecipeFromCriteria.
	c.mu.RLock()
	builder := c.builder
	if builder == nil {
		c.mu.RUnlock()
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized (or already closed)")
	}
	c.inflight.Add(1)
	c.mu.RUnlock()
	defer c.inflight.Done()

	ctx, cancel := context.WithTimeout(ctx, defaults.RecipeOperationTimeout)
	defer cancel()

	// Translate facade Criteria once; remaining steps operate on the
	// upstream shape.
	internalCriteria := toInternalCriteria(criteria)

	// Enforce allowlists before building — same fence resolveCriteria applies
	// on the criteria-only path. AllowLists.ValidateCriteria returns a
	// pkg/errors-coded error, so enforceAllowLists propagates it as-is.
	if err := c.enforceAllowLists(internalCriteria); err != nil {
		return nil, err
	}

	// Convert once — both the constraint evaluator and the snapshot-driven
	// post-processor read from the internal shape, so the same *Snapshot
	// value threads through the whole path without a second copy.
	internalSnap := toInternalSnapshot(snap)

	// Evaluate each resolution constraint against the observed snapshot,
	// mirroring the CLI's `recipe --snapshot` path. The evaluator bridges
	// pkg/constraints.EvalResult into the recipe package's
	// ConstraintEvalResult (kept distinct to avoid a recipe→constraints
	// import cycle).
	evaluator := func(constraint recipe.Constraint) recipe.ConstraintEvalResult {
		v := constraints.Evaluate(constraint, internalSnap)
		return recipe.ConstraintEvalResult{
			Passed: v.Passed,
			Actual: v.Actual,
			Error:  v.Error,
		}
	}

	// Don't re-wrap the builder's error — it already returns a structured
	// error with the appropriate code (ErrCodeInvalidRequest for bad
	// criteria, ErrCodeTimeout for context expiry, etc.).
	resolveCfg, buildOpts, err := recipeBuildOptions(opts...)
	if err != nil {
		return nil, err
	}
	internal, err := builder.BuildFromCriteriaWithEvaluatorAndProfile(
		ctx, internalCriteria, evaluator, resolveCfg.profile, buildOpts...)

	// Relax-and-retry: when the caller opted in via
	// WithSnapshotCriteriaRelaxation and the build failed the criteria-coverage
	// post-condition on dimensions it DERIVED rather than stated, clear those
	// and build once more. Both attempts share this call's timeout budget, so
	// relaxation cannot extend the bound a caller set.
	var relaxedDims []CriteriaDimension
	if err != nil {
		if !resolveCfg.relaxDerived {
			return nil, err
		}
		relaxedCriteria, cleared, ok := relaxDerivedCoverage(err, internalCriteria, resolveCfg.stated)
		if !ok {
			// Not a coverage failure, or an uncovered dimension was
			// caller-stated. Either way the original error stands.
			return nil, err
		}
		// Re-fence the relaxed criteria. Relaxation only ever clears a
		// dimension to "any", which ValidateCriteria always permits, so this
		// cannot fail today — it is here so "every criteria the builder sees
		// was allowlist-checked" holds locally, rather than depending on that
		// property of pkg/recipe/allowlist.go staying true.
		if allowErr := c.enforceAllowLists(relaxedCriteria); allowErr != nil {
			return nil, allowErr
		}
		slog.Info("retrying recipe resolution with snapshot-derived criteria relaxed",
			"criteria", relaxedCriteria.String())
		internal, err = builder.BuildFromCriteriaWithEvaluatorAndProfile(
			ctx, relaxedCriteria, evaluator, resolveCfg.profile, buildOpts...)
		if err != nil {
			// One retry only. The relaxed attempt's error is the useful one:
			// it describes the resolve the caller actually ended up asking for.
			return nil, err
		}
		relaxedDims = cleared
	}
	// Snapshot-driven post-processing: when the sampled GPU node already
	// has the NVIDIA kernel driver loaded AND the resolved overlay
	// declares the coordinated preinstalled-driver profile, inject
	// gpu-operator.driver.enabled=false so the Operator does not install
	// a second driver on top. Bare EKS overlays get a warning
	// instead of the injection. The observed driver state is also
	// recorded in Metadata.GPUDriverState so the inverse mismatch — a
	// preinstalled-driver overlay (e.g. the AKS driver-only default)
	// resolved against a cluster with no driver on the sampled GPU node —
	// warns here and fails closed at bundle generation, where --set
	// overrides are known (see gpu_driver_state.go and
	// pkg/bundler/validations CheckDriverOwnershipCoherence).
	applyGPUDriverAutoOverride(ctx, internal, internalSnap)
	// MariaDB Operator conflict evidence is observational at recipe
	// generation. Record it and warn here; bundle generation blocks only the
	// unsafe AICR-provided states after the complete recipe is available.
	if applyErr := applyMariaDBOperatorState(ctx, internal, internalSnap); applyErr != nil {
		return nil, applyErr
	}
	// NVSentinel datastore prerequisites follow the same observational
	// pattern; CheckNVSentinelDatastorePrerequisites enforces them.
	if applyErr := applyNVSentinelDatastoreState(ctx, internal, internalSnap); applyErr != nil {
		return nil, applyErr
	}
	// The RDMA namespace mode is evidence only; CheckRDMANamespaceModeCoherent
	// compares it with the bundle's RDMA attachment.
	if applyErr := applyRDMANamespaceMode(ctx, internal, internalSnap); applyErr != nil {
		return nil, applyErr
	}
	// Last write to the refs before the facade projection, so the emitted
	// recipe and the Components view agree on where each component lives.
	if resolveCfg.inheritFrom != "" {
		if inheritErr := c.inheritIdentity(
			ctx, resolveCfg.inheritFrom, resolveCfg.inheritMode, builder.DataProvider(), internal); inheritErr != nil {
			return nil, inheritErr
		}
	}
	if artifactErr := internal.ValidateArtifactLock(ctx, internal.ComponentRefs, nil, nil); artifactErr != nil {
		return nil, artifactErr
	}
	result, err := recipeResultFromInternal(internal)
	if err != nil {
		return nil, err
	}
	result.RelaxedDimensions = relaxedDims
	result.owner = c
	return result, nil
}

// buildDataProvider constructs an isolated DataProvider for a single
// Client from the facade's recipeSource. Unlike the previous
// applySource, this does NOT call recipe.SetDataProvider — the
// returned provider is bound directly to one Client's Builder via
// recipe.WithDataProvider, so concurrent Clients with different
// sources don't interfere.
//
// FilesystemSource: layered provider over the embedded data and the
// external directory.
//
// OCISource: staged, digest-authorized, signature-checked (enforced under
// policy, when it is non-nil), materialized into an owned private workspace
// and validated before the provider is returned. Other sources ignore policy.
func buildDataProvider(
	ctx context.Context,
	s recipeSource,
	sourceConfig ociSourceConfig,
	policy *trustpolicy.Policy,
	deps clientDependencies,
) (recipe.DataProvider, error) {

	switch s.kind {
	case sourceKindUnset:
		// Unreachable: NewClient rejects sourceKindUnset before calling
		// buildDataProvider. Kept as an explicit case for lint exhaustiveness.
		return nil, errors.New(errors.ErrCodeInvalidRequest, "no recipe source configured")
	case sourceKindFilesystem:
		embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), ".")
		layered, err := recipe.NewLayeredDataProvider(embedded, recipe.LayeredProviderConfig{
			ExternalDir:  s.path,
			ExternalOnly: s.externalOnly,
		})
		if err != nil {
			return nil, layeredProviderError(err)
		}
		return layered, nil
	case sourceKindEmbedded:
		return recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "."), nil
	case sourceKindComposed:
		return buildComposedDataProvider(ctx, s)
	case sourceKindOCI:
		return buildOCIDataProvider(ctx, s, sourceConfig, policy, deps)
	default:
		return nil, errors.New(errors.ErrCodeInvalidRequest, "unknown recipe source kind")
	}
}

// buildComposedDataProvider unions the catalogs of a ComposedSource and, when
// an override directory is set, layers it over the union with last-wins
// precedence. The embedded catalog is read only when the composition names it.
func buildComposedDataProvider(ctx context.Context, s recipeSource) (recipe.DataProvider, error) {
	if s.composed == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "composed source has no catalogs")
	}
	inputs := make([]recipe.CatalogInput, 0, len(s.composed.children))
	for _, child := range s.composed.children {
		switch child.kind {
		case sourceKindEmbedded:
			inputs = append(inputs, recipe.CatalogInput{
				Provider: recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "."),
				Label:    recipe.CatalogSourceEmbedded,
				Embedded: true,
			})
		case sourceKindFilesystem:
			dirPath, err := absCatalogDir(child.path)
			if err != nil {
				return nil, err
			}
			dir, err := recipe.NewLayeredDataProvider(nil, recipe.LayeredProviderConfig{
				ExternalDir:  dirPath,
				ExternalOnly: true,
			})
			if err != nil {
				return nil, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest,
					fmt.Sprintf("construct catalog provider for %q", child.path))
			}
			inputs = append(inputs, recipe.CatalogInput{Provider: dir, Label: child.path})
		case sourceKindUnset, sourceKindOCI, sourceKindComposed:
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				"only EmbeddedSource and filesystem sources can be composed")
		}
	}
	composed, err := recipe.NewComposedDataProvider(ctx, inputs)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest, "compose catalogs")
	}
	override := s.composed.override
	if override == "" {
		return composed, nil
	}
	overrideDir, err := absCatalogDir(override)
	if err != nil {
		return nil, err
	}
	layered, err := recipe.NewLayeredDataProviderOver(composed, recipe.LayeredProviderConfig{ExternalDir: overrideDir})
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest,
			fmt.Sprintf("layer %q over the composed catalogs", override))
	}
	return layered, nil
}

// absCatalogDir resolves a composed catalog or override directory once, when
// the client is built. The provider opens the directory on every read, so a
// relative path would otherwise follow a later change of working directory.
func absCatalogDir(dir string) (string, error) {
	// filepath.Abs("") is the working directory, so an unset path would
	// otherwise compose whatever directory the caller runs in.
	if strings.TrimSpace(dir) == "" {
		return "", errors.New(errors.ErrCodeInvalidRequest, "a composed catalog directory must not be empty")
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("resolve catalog directory %q", dir), err)
	}
	return abs, nil
}

// layeredProviderError returns the error for a failure to open a
// filesystem recipe source. A timeout keeps its code. A directory that
// could not be read in time is not an invalid source.
func layeredProviderError(err error) error {
	if errors.IsTransient(err) {
		return err
	}
	return errors.Wrap(errors.ErrCodeInvalidRequest, "construct layered data provider", err)
}

func buildOCIDataProvider(
	ctx context.Context,
	s recipeSource,
	sourceConfig ociSourceConfig,
	policy *trustpolicy.Policy,
	deps clientDependencies,
) (recipe.DataProvider, error) {

	if deps.newOCIProvider == nil {
		return nil, errors.New(errors.ErrCodeInternal,
			"OCI recipe provider constructor is unavailable")
	}
	config := ocisource.Config{
		PullOptions: oci.RecipePullOptions{
			Repository: s.registry,
			Selector:   s.selector,
		},
		Policy:    policy,
		Reference: s.registry + "@" + s.selector,
	}
	if sourceConfig.tempDir != nil {
		config.PullOptions.TempDir = *sourceConfig.tempDir
	}

	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), ".")
	provider, err := deps.newOCIProvider(ctx, embedded, config)
	if err != nil {
		return nil, joinDataProviderCleanup(err, provider)
	}
	if provider == nil {
		return nil, errors.New(errors.ErrCodeInternal,
			"OCI recipe provider constructor returned an incomplete provider")
	}
	return provider, nil
}

func clientConstructionContextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		if stderrors.Is(err, context.Canceled) {
			return errors.Wrap(errors.ErrCodeCanceled, "client construction canceled", err)
		}
		return errors.Wrap(errors.ErrCodeTimeout, "client construction timed out", err)
	}
	return nil
}

// evictProviderCaches drops the metadata store, registry and criteria
// registry cached for provider, as Close does.
func evictProviderCaches(provider recipe.DataProvider) {
	if provider == nil {
		return
	}
	recipe.EvictCachedStore(provider)
	recipe.EvictCachedRegistry(provider)
	recipe.EvictCachedCriteriaRegistry(provider)
}

// captureRemedy names the fix for a catalog NewCatalogSnapshot declined, by the
// cause in err: a file the server may not read, a capture that ran out of
// time, or the directory's contents.
func captureRemedy(err error) string {
	switch {
	case stderrors.Is(err, fs.ErrPermission):
		return "give the user this process runs as read access to every file in the catalog, or remove a file that must stay private, since every captured file is copied into the bundles the catalog serves"
	case stderrors.Is(err, context.DeadlineExceeded):
		return "the catalog could not be read within the capture time limit; serve it from faster storage or make it smaller"
	default:
		return "use a directory of regular files within the catalog limits, on a case-sensitive filesystem"
	}
}

// joinDataProviderCleanup releases what a failed construction acquired for
// provider, as Close would have: its caches, then the provider itself.
func joinDataProviderCleanup(primary error, provider recipe.DataProvider) error {
	evictProviderCaches(provider)
	closer, ok := provider.(io.Closer)
	if !ok {
		return primary
	}
	cleanupErr := closer.Close()
	if cleanupErr == nil {
		return primary
	}
	return stderrors.Join(primary, errors.PropagateOrWrap(
		cleanupErr, errors.ErrCodeInternal,
		"failed to clean up OCI recipe data provider after construction failure"))
}

// criteriaFromRequest translates a facade RecipeRequest into AICR's
// internal Criteria type. Fields not representable in Criteria
// (Region is informational and recorded but not filtered on;
// PinnedName/PinnedVersion are rejected upstream in ResolveRecipe)
// are not passed through.
//
// Validation:
//   - req.Nodes < 0 is rejected. Zero is a valid "unspecified" sentinel
//     (matches CLI behavior and the doc on RecipeRequest.Nodes), but a
//     negative count is a programming error and the criteria builder
//     would silently treat it the same as zero — masking the bug.
func criteriaFromRequest(req RecipeRequest, reg *recipe.CriteriaRegistry) (*recipe.Criteria, error) {
	if req.Nodes < 0 {
		return nil, errors.NewWithContext(errors.ErrCodeInvalidRequest,
			"RecipeRequest.Nodes must be >= 0",
			map[string]any{"nodes": req.Nodes})
	}

	opts := make([]recipe.RegistryCriteriaOption, 0, 6)

	if req.Service != "" {
		opts = append(opts, recipe.WithServiceRegistry(req.Service))
	}
	if req.Accelerator != "" {
		opts = append(opts, recipe.WithAcceleratorRegistry(req.Accelerator))
	}
	if req.Intent != "" {
		opts = append(opts, recipe.WithIntentRegistry(req.Intent))
	}
	if req.OS != "" {
		opts = append(opts, recipe.WithOSRegistry(req.OS))
	}
	if req.Platform != "" {
		opts = append(opts, recipe.WithPlatformRegistry(req.Platform))
	}
	if req.Nodes > 0 {
		opts = append(opts, recipe.WithNodesRegistry(int(req.Nodes)))
	}

	criteria, err := recipe.BuildCriteriaWithRegistry(reg, opts...)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest, "build criteria")
	}
	return criteria, nil
}

// recipeResultFromInternal converts AICR's internal RecipeResult into
// the facade shape. Isolating this mapping means field renames inside
// pkg/recipe only require a one-line facade edit.
//
// The internal RecipeResult has no authoritative Name field — recipes
// are keyed by Criteria. The facade therefore derives Name from
// Criteria.String(). If Criteria is nil an error is returned rather
// than returning an unusable unnamed result.
func recipeResultFromInternal(r *recipe.RecipeResult) (*RecipeResult, error) {
	if r == nil {
		return nil, errors.New(errors.ErrCodeInternal,
			"recipe builder returned nil RecipeResult")
	}
	if r.Criteria == nil {
		return nil, errors.New(errors.ErrCodeInternal,
			"recipe result has no criteria; cannot derive stable name")
	}
	return facadeResultFromInternal(r, r.Criteria.String()), nil
}

// loadedResultFromInternal wraps a recipe loaded from a file into the
// facade shape. Unlike recipeResultFromInternal — which is the resolve
// path, where a nil Criteria is a builder bug — a file loaded via
// LoadRecipe may legitimately carry no Criteria: an already-hydrated
// RecipeResult, or a bare/empty-kind RecipeResult file, both of which
// recipe.LoadFromFile accepts. Those flow through validate/bundle by
// their internal state and component refs, not by a criteria-derived
// Name, so the facade Name is derived from Criteria when present and is
// left empty otherwise. This preserves the CLI loader's tolerance of
// criteria-less recipe files (already-hydrated or bare RecipeResult),
// which the strict resolve path intentionally rejects.
func loadedResultFromInternal(r *recipe.RecipeResult) (*RecipeResult, error) {
	if r == nil {
		return nil, errors.New(errors.ErrCodeInternal,
			"recipe loader returned nil RecipeResult")
	}
	var name string
	if r.Criteria != nil {
		name = r.Criteria.String()
	}
	return facadeResultFromInternal(r, name), nil
}

// facadeResultFromInternal builds the facade RecipeResult from an internal
// recipe result and a pre-derived Name. Both the resolve path
// (recipeResultFromInternal) and the load path (loadedResultFromInternal)
// share this mapping so a pkg/recipe field rename is a single edit.
func facadeResultFromInternal(r *recipe.RecipeResult, name string) *RecipeResult {
	out := &RecipeResult{
		Name:         name,
		Version:      r.Metadata.Version,
		TranslatedAt: time.Now(),
		internal:     r,
	}
	if r.Metadata.SelectedProfile != nil {
		out.SelectedProfile = &SelectedProfile{
			Name:       r.Metadata.SelectedProfile.Name,
			Value:      r.Metadata.SelectedProfile.Value,
			Advertiser: r.Metadata.SelectedProfile.Advertiser,
			OwnedPaths: make(map[string][]string, len(r.Metadata.SelectedProfile.OwnedPaths)),
		}
		for component, paths := range r.Metadata.SelectedProfile.OwnedPaths {
			out.SelectedProfile.OwnedPaths[component] = append([]string(nil), paths...)
		}
	}
	for _, c := range r.ComponentRefs {
		if !c.IsEnabled() {
			continue
		}
		// Project the chart the component actually deploys: a source-only
		// Helm ref falls back to the component name (the deployers'
		// EffectiveChart rule), so SDK consumers never see an empty chart
		// for a deployable external chart. Manifest-only Helm refs and
		// Kustomize refs stay chartless.
		chart := c.Chart
		if c.HasExternalChart() {
			chart = c.EffectiveChart()
		}
		out.Components = append(out.Components, ComponentRef{
			Name:      c.Name,
			Kind:      string(c.Type),
			Version:   c.Version,
			Tag:       c.Tag,
			Source:    c.Source,
			Chart:     chart,
			Namespace: c.Namespace,
		})
	}
	return out
}

// LoadRecipe loads a recipe from a file path (or cm:// ConfigMap URI,
// honoring kubeconfig) through THIS Client's data provider, and returns
// it as a Client-owned *RecipeResult ready for ValidateState /
// BundleComponents. Overlay inputs (kind: RecipeMetadata) are hydrated
// against the Client's provider, so an external --data overlay resolves
// against the same recipe source the Client was constructed with rather
// than the package global. An already-hydrated RecipeResult file is
// returned with its provider bound to the Client's provider.
//
// The returned RecipeResult is owner-stamped with this Client, so it
// passes ValidateState / BundleComponents' assertOwns check — same as a
// RecipeResult produced by ResolveRecipe.
//
// # Catalog identity
//
// A saved recipe records the catalog it was resolved from (metadata.catalog).
// LoadRecipe compares that record with this Client's catalog:
//
//   - Both embedded, with different digests: the recipe came from another
//     aicr release. It loads, with an info log. This stays so after v2.0.0.
//   - Any other difference: through v1.x the recipe loads with a warning and
//     a deprecation notice, and RecipeResult.CatalogNotice reports it. From
//     v2.0.0 LoadRecipe returns ErrCodeInvalidRequest, with one exception
//     and two cases still undecided (NVIDIA/aicr#4216): a layered recipe
//     whose --data directory is unchanged keeps loading after an aicr
//     upgrade, and a directory supplied only for validation or differing
//     only in VCS metadata may. A recipe resolved with an artifact
//     inventory is rejected first, as before, when its recorded inputs
//     differ from the Client's.
//   - No record: the recipe loads, and the Client warns once that it
//     cannot be compared.
//
// A Client whose source records no identity (an OCI source, or a --data
// directory read without capture) makes no comparison. For a saved recipe, a
// catalog whose identity cannot be computed is logged as a warning and does
// not fail the load. An overlay input records the Client's catalog when it
// is hydrated, so there the same failure is a loader error.
//
// Errors:
//   - ErrCodeInvalidRequest when the Client is nil, ctx is nil, path is
//     empty, or the Client has been Closed.
//   - All loader errors propagate with their structured codes (e.g.,
//     ErrCodeInvalidRequest for an overlay without criteria,
//     ErrCodeInternal for a read or parse failure).
//   - ErrCodeCanceled or ErrCodeTimeout when ctx ends during the catalog
//     identity comparison.
func (c *Client) LoadRecipe(ctx context.Context, path, kubeconfig string) (*RecipeResult, error) {
	return c.loadRecipe(ctx, path, kubeconfig, true)
}

// loadRecipe is LoadRecipe with the catalog identity check optional. An
// upgrade check compares two saved recipes with each other, so it loads both
// without the check.
func (c *Client) loadRecipe(ctx context.Context, path, kubeconfig string, checkIdentity bool) (*RecipeResult, error) {
	if c == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if ctx == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}
	if path == "" {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "recipe path is required (got empty)")
	}

	// Snapshot the per-Client provider under the read lock so a
	// concurrent Close can't race the read; Add to inflight under the
	// lock so Close's drain observes the increment. Same protocol as
	// ResolveRecipeFromCriteria.
	c.mu.RLock()
	if c.builder == nil {
		c.mu.RUnlock()
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized (or already closed)")
	}
	dp := c.dp
	c.inflight.Add(1)
	c.mu.RUnlock()
	defer c.inflight.Done()

	ctx, cancel := context.WithTimeout(ctx, defaults.RecipeOperationTimeout)
	defer cancel()

	loaded, err := recipe.LoadFromFileWithProvider(ctx, path, kubeconfig, c.version, dp)
	if err != nil {
		if c.source.kind == sourceKindOCI {
			return nil, artifactConsumerError(err, "artifact-source-unsupported")
		}
		// Don't re-wrap — the loader already returns structured errors
		// with the right code (ErrCodeInvalidRequest for a bad overlay,
		// ErrCodeInternal for read/parse failures).
		return nil, err
	}

	mismatch := false
	if checkIdentity {
		if mismatch, err = c.checkCatalogIdentity(ctx, loaded, dp); err != nil {
			return nil, err
		}
	}

	// Use the load-path constructor (tolerant of a nil Criteria) rather than
	// the resolve-path one: recipe.LoadFromFile accepts already-hydrated and
	// bare RecipeResult files that carry no Criteria, and rejecting them here
	// would diverge from the CLI's historical loader behavior.
	result, err := loadedResultFromInternal(loaded)
	if err != nil {
		return nil, err
	}
	// Stamp the owning Client so ValidateState / BundleComponents accept
	// this result — same owner-token contract as ResolveRecipe.
	result.owner = c
	result.catalogMismatch = mismatch
	return result, nil
}

// BundleComponents resolves Helm values and rendered manifests for
// each component in a previously-resolved RecipeResult. The returned
// slice mirrors r.Components 1:1 — same order, same length — so
// callers correlate by index.
//
// # When to call
//
// Call AFTER ResolveRecipe; pass that call's *RecipeResult unchanged.
// BundleComponents reads the internal pkg/recipe.RecipeResult that
// ResolveRecipe attached to the facade RecipeResult — it does NOT
// re-resolve from criteria. A RecipeResult constructed by the caller
// (rather than returned from ResolveRecipe) has a nil internal field
// and BundleComponents returns ErrCodeInvalidRequest.
//
// # Per-Client DataProvider isolation
//
// Both values-file reads (Helm components) and manifest-file reads
// (Helm supplemental + Kustomize) are bound to this Client's own
// DataProvider via the WithProvider variants on the recipe package
// (recipe.RecipeResult.GetValuesForComponentWithProvider,
// recipe.GetManifestContentWithProvider). Two Clients constructed
// from different recipe sources can BundleComponents concurrently
// without contaminating each other's bundle output.
//
// History: pre-v0.2 the values and manifest paths short-circuited
// through recipe.GetDataProvider() — the process-global DataProvider
// singleton. With two Clients A and B pointing at different sources,
// an eviction+repopulate sequence on A's cache followed by a B
// BundleComponents call could return values or manifests resolved
// against A's recipe source. That gap is closed; the metadata store
// and component registry were already per-Client at the time and
// stayed correct throughout, so ResolveRecipe results never drifted.
//
// # Read-once value coherence
//
// Each component's effective Helm values are resolved exactly once per
// call, and that same snapshot feeds the accounting check, the
// registry-declared component validations (including the gpu-operator
// driver-ownership coherence gate), and the returned ComponentBundle. A
// DataProvider need not be stable — a LayeredDataProvider, built outside a
// Client or serving a --data catalog whose capture was refused, re-reads
// external files on every call — so a gate that resolved values
// independently could validate one set of values while a different set was
// returned. Pinning the snapshot removes that window: what the gates
// examined is what you get back (issue #1873 item A).
//
// # Synchronization
//
// Read-locks Client.mu so a concurrent Close can't race the values
// load. The lock is held only across the snapshot of c.builder and
// c.dp; the values and manifest reads themselves run unlocked
// (consistent with ResolveRecipe's pattern). The DataProvider
// snapshot is the per-Client provider this Client owns — the same
// one its Builder is bound to via recipe.WithDataProvider.
func (c *Client) BundleComponents(ctx context.Context, r *RecipeResult) ([]ComponentBundle, error) {
	if c == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if ctx == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}
	if r == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "nil RecipeResult")
	}
	if r.internal == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"RecipeResult has no internal recipe state — call Client.ResolveRecipe to obtain a bundle-able RecipeResult")
	}
	if err := c.assertOwns(r); err != nil {
		return nil, err
	}
	if err := r.internal.RenamedManifestNamedTwice(); err != nil {
		return nil, err
	}

	// Snapshot Client state under the read lock — same pattern as
	// ResolveRecipe. Capture both builder (for the closed-Client
	// check) and dp (the per-Client DataProvider used to bound
	// values + manifest reads to this Client's own recipe source).
	// Release the lock before iterating components; the reads
	// themselves don't touch Client state.
	c.mu.RLock()
	if c.builder == nil {
		c.mu.RUnlock()
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized (or already closed)")
	}
	dp := c.dp
	c.inflight.Add(1)
	c.mu.RUnlock()
	defer c.inflight.Done()

	// Apply a hard deadline so callers that pass an unbounded
	// context still get a bounded bundle pass. context.WithTimeout
	// honors the smaller of the parent deadline and ours, so a
	// caller passing a tighter deadline keeps their value. Placed
	// AFTER the nil-receiver, nil-result, and closed-Client guards
	// so tests that pass already-canceled contexts still flow
	// through the same paths they did before.
	ctx, cancel := context.WithTimeout(ctx, defaults.RecipeOperationTimeout)
	defer cancel()

	// Honor an early ctx cancellation before doing the (potentially
	// disk-bound) values reads.
	if err := ctx.Err(); err != nil {
		return nil, errors.Wrap(errors.ErrCodeTimeout, "context cancelled before bundling", err)
	}

	// Agree with DefaultBundler.Make (bundler.go), which fails closed with
	// ErrCodeInvalidRequest whenever there is nothing to deploy — whether
	// that's every component disabled or a zero-componentRef recipe. An
	// SDK caller that loops over the result and deploys would otherwise
	// silently no-op on either input.
	if len(r.Components) == 0 {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"recipe has no enabled components")
	}

	if artifactErr := validateArtifactFacade(r); artifactErr != nil {
		return nil, artifactErr
	}

	// Resolve the complete Helm-value inventory ONCE, before any gate runs and
	// before emitting any component. Two properties depend on this ordering:
	//
	//  1. Accounting ownership spans multiple charts, so validating one chart
	//     at a time could return a partial SDK bundle that
	//     DefaultBundler.Make rejects.
	//  2. Read-once coherence (#1873 item A). A --data catalog the Client
	//     could not capture is served by a LayeredDataProvider, which re-reads
	//     external files on every call, so a gate that resolves values
	//     independently can validate one set and let a different set be
	//     emitted. Pinning the resolved maps onto the recipe result the gates
	//     see makes the values they examine, by construction, the values
	//     returned below.
	helmValues, err := resolveHelmComponentValues(ctx, r)
	if err != nil {
		return nil, err
	}
	if sentinel, ok := helmValues[drainscope.ComponentName]; ok {
		if err := bundler.ApplyNVSentinelDrainScope(ctx, sentinel, r.internal); err != nil {
			return nil, err
		}
	}
	// Before pinning, so the gates read the injected values. With no bundlers
	// filter, --set or runtimeMetrics here, the platform is every enabled ref
	// and the scope is the registry's declarations alone.
	scope, scopeErr := bundler.InjectPromQLScrapeScope(
		r.internal.DataProvider(), r.internal.ComponentRefs, helmValues, bundlerconfig.RuntimeMetrics{})
	if scopeErr != nil {
		return nil, scopeErr
	}
	if scope.Server != "" && len(scope.Consumers) == 0 {
		slog.Warn("PromQL server is enabled but no enabled component declares telemetry.promql, so its Prometheus keeps no series",
			"component", scope.Server)
	}
	if artifactErr := r.internal.ValidateArtifactLock(ctx, r.internal.ComponentRefs, helmValues, nil); artifactErr != nil {
		return nil, artifactErr
	}
	pinned := r.internal.WithResolvedValues(helmValues)
	if err := bundler.ValidateAccountingValues(pinned, helmValues); err != nil {
		return nil, err
	}

	// Component preflight: run the registry-declared component validations
	// before handing back component values. DefaultBundler.Make runs the
	// same gate (runComponentValidations) before writing a bundle; without
	// it here the SDK path would return values the bundle path refuses to
	// render — e.g. the gpu-operator driver-ownership coherence check
	// (severity: error) on a recipe resolved from a snapshot that observed
	// no NVIDIA kernel driver. This path has no bundle-time --set
	// overrides, so the bundler config is nil; validations that act solely
	// on bundle-time flags no-op on a nil config. The two NVSentinel gates
	// used to be in that category and are no longer: since #2181 the
	// recipes carry the driver-label and RuntimeClass values for every
	// supported configuration, so both gates verify resolved values here
	// with no override channel.
	preflightWarnings, preflightErr := validations.RunComponentValidations(ctx, pinned, nil)
	for _, warning := range preflightWarnings {
		slog.Warn(warning, "source", "component-validation")
	}
	if preflightErr != nil {
		return nil, preflightErr
	}

	return encodeComponentBundles(ctx, r, dp, helmValues)
}

func encodeComponentBundles(ctx context.Context, r *RecipeResult, dp recipe.DataProvider, helmValues map[string]map[string]any) ([]ComponentBundle, error) {
	bundles := make([]ComponentBundle, 0, len(r.Components))
	for i := range r.Components {
		// Bail on every iteration so a long recipe doesn't hold
		// onto a canceled context.
		if err := ctx.Err(); err != nil {
			return bundles, errors.Wrap(errors.ErrCodeTimeout, "context cancelled mid-bundle", err)
		}

		facade := r.Components[i]
		bundle := ComponentBundle{Component: facade}

		// Normalise the Kind so callers that emit lowercased
		// kinds ("helm", "kustomize") and callers that emit the
		// canonical-cased kinds ("Helm", "Kustomize") both bundle
		// successfully. Downstream deployment code typically accepts
		// both forms, so the AICR contract intentionally matches.
		// Anything that doesn't normalise to one of the two
		// known kinds is rejected, not silently dropped — a
		// typo like "Helm " (trailing space) or "kustom" used
		// to fall through the default branch and return an
		// empty ComponentBundle with no signal to the caller.
		switch strings.ToLower(facade.Kind) {
		case "helm":
			values := helmValues[facade.Name]
			// Empty values map → nil HelmValues so callers can
			// distinguish "no recipe-contributed values" from
			// "explicit empty map" (the latter would marshal as
			// "{}\n", non-nil bytes).
			if len(values) > 0 {
				// sigs.k8s.io/yaml routes through encoding/json, which
				// emits map keys in sorted order — that determinism is
				// load-bearing here because downstream attestation
				// digests BundleStatement.HelmValues. Do NOT swap to
				// gopkg.in/yaml.v3 (randomized map order) without
				// switching to serializer.MarshalYAMLDeterministic.
				out, marshalErr := yaml.Marshal(values)
				if marshalErr != nil {
					return bundles, errors.Wrap(errors.ErrCodeInternal,
						"marshal Helm values for component "+facade.Name, marshalErr)
				}
				bundle.HelmValues = out
			}
			// Helm components MAY also carry supplemental manifest
			// files (e.g., gpu-operator's overlay attaches a
			// dcgm-exporter manifest, h100-gke-cos-training attaches
			// gke-nccl-tcpxo manifests). These are raw resources the
			// deployer should apply alongside the Helm release. Load
			// them into Manifests using the same multi-doc stitching
			// path Kustomize uses; downstream consumers split the
			// stream and apply each document. A Helm component
			// without manifestFiles leaves Manifests nil — the
			// existing one-Release-per-component path is unchanged.
			manifests, err := loadManifestFiles(ctx, r.internal, dp, facade.Name)
			if err != nil {
				return bundles, err
			}
			bundle.Manifests = manifests
		case "kustomize":
			// Kustomize components carry rendered manifests via
			// their ComponentRef.ManifestFiles — stitch each file's
			// content into a single multi-doc YAML byte slice.
			manifests, err := loadManifestFiles(ctx, r.internal, dp, facade.Name)
			if err != nil {
				return bundles, err
			}
			bundle.Manifests = manifests
		default:
			// Reject explicitly: a silent empty bundle hides
			// typos at the recipe-emit boundary and the caller
			// has no way to distinguish "component had nothing
			// to bundle" from "component Kind was unrecognized".
			return bundles, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("component %q has unknown Kind %q (expected Helm or Kustomize)",
					facade.Name, facade.Kind))
		}

		bundles = append(bundles, bundle)
	}

	return bundles, nil
}

func resolveHelmComponentValues(
	ctx context.Context,
	result *RecipeResult,
) (map[string]map[string]any, error) {

	if err := ctx.Err(); err != nil {
		return nil, errors.Wrap(errors.ErrCodeTimeout,
			"context cancelled while resolving bundle values", err)
	}

	type resolvedValues struct {
		name   string
		values map[string]any
	}
	resolved := make([]resolvedValues, len(result.Components))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(defaults.HelmValueResolutionConcurrency)
	for index := range result.Components {
		facade := result.Components[index]
		if !strings.EqualFold(facade.Kind, "helm") {
			continue
		}
		group.Go(func() error {
			values, valuesErr := result.internal.GetValuesForComponentWithContext(groupCtx, facade.Name)
			if valuesErr != nil {
				return errors.PropagateOrWrap(valuesErr, errors.ErrCodeInternal,
					"resolve values for component "+facade.Name)
			}
			resolved[index] = resolvedValues{name: facade.Name, values: values}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}

	helmValues := make(map[string]map[string]any)
	for _, component := range resolved {
		if component.name != "" {
			helmValues[component.name] = component.values
		}
	}
	// The values a caller deploys carry what the tuning package expects,
	// as the bundle does; the recipe keeps the AICR accelerator value.
	bundler.ResolveNodewrightTunedAccelerator(helmValues)
	return helmValues, nil
}

// CollectSnapshot deploys the snapshotter Job to the cluster identified
// by cfg.Kubeconfig and returns the captured Snapshot.
//
// This is the single Job-mode collection path in the tree: `aicr snapshot`
// and `aicr validate` both run it, so the facade AgentConfig mirror is
// exercised on every snapshot AICR takes.
//
// CollectSnapshot does NOT consult the Client's recipe data provider —
// the Client is required only to keep the facade surface uniform
// (every public operation goes through a Client) and to leave room
// for future per-Client telemetry hooks or cluster-connection caching
// without breaking signatures. CollectSnapshot is therefore safe even
// on a Client whose recipe source is unrelated to the target cluster.
//
// cfg.Kubeconfig is the path (or empty for in-cluster).
//
// # Required and defaulted fields
//
// cfg.Namespace is the only field you must set: it is where the Job, its RBAC,
// and the result ConfigMap are created, and deploying a privileged
// cluster-reading Job into an unstated namespace is not a safe default. An
// empty one is rejected with ErrCodeInvalidRequest before any cluster access.
//
// cfg.Image is defaulted when empty to the tag matching this Client's
// WithVersion (a Client with no version, like a development build, gets
// :latest). Set it explicitly to pin a different agent generation or a
// mirrored registry.
//
// cfg.JobName and cfg.ServiceAccountName are optional naming PREFIXES, not
// exact names. Leaving them empty is fine: cfg.NameBase (default
// defaults.AgentName) supplies the prefix instead. cfg.RunID is appended to
// whichever prefix applies, so two callers that both omit these names still
// get distinct objects rather than shared ones — see Concurrency. Other
// fields fall back to the defaults documented on snapshotter.AgentConfig.
//
// One exception to the prefix rule, because it is the point of the mode: a
// cfg.ServiceAccountName that names a ServiceAccount already present in
// cfg.Namespace is used VERBATIM, and this call then creates and deletes no
// RBAC at all. That is how a caller runs the agent under an IRSA or Workload
// Identity account, whose cloud trust is pinned to the account name and so
// cannot survive a run-scoped rename. It waives per-run permission isolation:
// concurrent runs sharing that account share its grants.
//
// # Output and delivery
//
// The returned Snapshot carries both the parsed form and, in Snapshot.Raw,
// the exact bytes the agent emitted. CollectSnapshot does not write them
// anywhere except when cfg.Output names a ConfigMap (cm://namespace/name),
// which the Job writes directly. Persisting to a file, stdout, or a Go
// template is the caller's step — pass Snapshot.Raw to
// snapshotter.DeliverSnapshot, as `aicr snapshot` does. Delivering Raw rather
// than re-serializing the parsed snapshot is what keeps the output
// byte-identical to the agent's when a newer agent image emits fields this
// binary does not model.
//
// # Fail-before-mutate
//
// Inputs that can be rejected without contacting the cluster are checked
// before the Kubernetes client is built, so a rejection never leaves RBAC or
// a Job behind (with cfg.Cleanup false — the zero value — they would
// persist). That covers a malformed cfg.Output ConfigMap URI and a non-empty
// cfg.ClusterConfigPath, both ErrCodeInvalidRequest.
//
// # Deliberately outside this method
//
// Two snapshot capabilities are NOT reachable through CollectSnapshot, by
// design, because neither deploys a Job:
//
//   - Local (in-pod) collection — the mode the agent container itself runs
//     under AICR_AGENT_MODE=true, and the dev bypass of the same name. It
//     runs collectors in-process against the local node instead of deploying
//     an agent, so it needs a collector.Factory and a serializer.Serializer,
//     types the semver-stable facade deliberately does not expose. Use
//     snapshotter.NodeSnapshotter directly, as pkg/cli/snapshot.go does. It
//     takes no AgentConfig, so leaving it out costs no coverage of the field
//     mirror: every deployed Job still projects through this method.
//   - cfg.ClusterConfigPath — an l8k cluster-config.yaml ingested by the
//     in-pod network collector. The path must resolve inside the pod and the
//     Job does not mount it, so Job mode rejects a non-empty value with
//     ErrCodeInvalidRequest. Use cfg.DiscoverNetwork for live discovery from
//     a Job, or the local mode above to read a host file.
//
// # Timeout
//
// The operation is bounded by cfg.Timeout + defaults.SnapshotOperationGrace
// (or defaults.SnapshotOperationTimeout + grace when cfg.Timeout is unset),
// so a caller passing context.Background() still gets a bounded run. The
// grace exists because cfg.Timeout budgets Job completion only — deployment
// and result retrieval sit outside it, and a bare cap would silently shrink
// the completion budget. A tighter caller deadline always wins.
//
// Errors:
//   - ErrCodeInvalidRequest when the Client is nil, cfg is nil, or
//     the Client has been Closed.
//   - All snapshotter errors propagate unwrapped — they already
//     carry the appropriate pkg/errors codes (ErrCodeInternal for
//     deployment failures, ErrCodeTimeout for context expiry, etc.).
//
// # Concurrency
//
// Concurrent CollectSnapshot calls are safe, at the Client level and against
// the same cluster. Each call gets its own RunID (cfg.RunID when set,
// otherwise generated) and, from it, its own Job, ServiceAccount, Role,
// RoleBinding, ClusterRole, ClusterRoleBinding and — when cfg.Output does not
// name one — its own staging ConfigMap. Every object is deleted under a UID
// precondition recorded when this run created it, so no run can delete
// something another run owns. This replaces the earlier one-at-a-time
// constraint (#2120).
//
// Two effects remain shared, both by design:
//
//   - Two calls that set cfg.Output to the SAME explicit cm://namespace/name
//     URI write to that one caller-named ConfigMap and overwrite each other.
//     Output identifies a caller-owned destination, not a run-scoped one, so
//     RunID does not disambiguate it.
//   - Two calls naming the same existing cfg.ServiceAccountName run under that
//     one identity and share its grants, since neither creates RBAC.
func (c *Client) CollectSnapshot(ctx context.Context, cfg *AgentConfig) (*Snapshot, error) {
	if c == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if ctx == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}
	if cfg == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "AgentConfig is required")
	}

	// Closed-Client check uses the same lock pattern as ResolveRecipe /
	// BundleComponents so a concurrent Close can't race with this read.
	c.mu.RLock()
	closed := c.builder == nil
	if closed {
		c.mu.RUnlock()
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized (or already closed)")
	}
	c.inflight.Add(1)
	c.mu.RUnlock()
	defer c.inflight.Done()

	// Apply a facade-level deadline so a caller passing context.Background()
	// still gets a bounded operation. Preference order:
	//   1. cfg.Timeout — caller-controlled, wins when set.
	//   2. SnapshotOperationTimeout — package default (matches CLISnapshotTimeout).
	// SnapshotOperationGrace is added on top because the chosen value budgets
	// Job COMPLETION only: deploy, pool projection, and ConfigMap retrieval
	// happen outside it, so a bare cap would quietly shrink the caller's
	// completion budget by however long deployment took.
	// context.WithTimeout honors the smaller of the parent deadline and
	// the value supplied here, so callers with a tighter context keep it.
	budget := cfg.Timeout
	if budget <= 0 {
		budget = defaults.SnapshotOperationTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, budget+defaults.SnapshotOperationGrace)
	defer cancel()

	// Defaults are applied to the internal copy, never to the caller's cfg:
	// an AgentConfig the caller can reuse must not silently acquire fields
	// after a call.
	agentCfg := toInternalAgentConfig(cfg)
	applyAgentDefaults(agentCfg, c.version)

	// A Client built by anything but NewClient (a zero-value literal in a
	// test) has no deps; fall back rather than nil-panic.
	deploy := snapshotter.DeployAndCollect
	if c.deps != nil && c.deps.deployAndCollect != nil {
		deploy = c.deps.deployAndCollect
	}

	snap, raw, err := deploy(ctx, agentCfg)
	if err != nil {
		return nil, err
	}
	out := fromInternalSnapshot(snap)
	out.Raw = raw
	return out, nil
}

// applyAgentDefaults fills Image, the one agent field the CLI has always
// supplied as a flag default and the facade did not.
//
// Image is copied verbatim into the Job's container and nothing under
// pkg/k8s/agent defaults it, so omitting it surfaced as a raw apiserver
// rejection from inside Deploy — after the ServiceAccount had already been
// created, which with Cleanup false leaves it behind (#2256). The CLI never hit
// it because pkg/cli/snapshot.go supplies it as a flag default; sharing the
// definition through pkg/defaults is what keeps the two paths deploying the
// same image.
//
// JobName and ServiceAccountName are deliberately NOT defaulted, though #2256
// originally set both to defaults.AgentName here. Under run isolation
// (ADR-020) they are naming PREFIXES that pkg/k8s/agent already defaults from
// Config.NameBase before appending the run ID, so filling them adds nothing —
// and for ServiceAccountName it actively harms. That field is exact-if-exists:
// agent.Deployer.resolveServiceAccount probes for a ServiceAccount of exactly
// the given name and, on a hit, runs under it and manages no RBAC for the run
// at all. Defaulting it means every SDK caller who omits it probes "aicr", so
// on any cluster carrying a leftover "aicr" ServiceAccount from a
// pre-ADR-020 install every run would silently enter that mode. An unset name
// is never probed, so exact mode stays reachable only from a name the caller
// actually chose. See CollectSnapshot's godoc, which documents both as
// optional prefixes.
//
// Namespace is deliberately NOT defaulted either. pkg/snapshotter already
// rejects an empty one with a coded error naming the field, and quietly
// deploying a privileged, cluster-reading Job into "default" is a worse outcome
// than being told to choose. The CLI defaults it because a person is watching a
// flag they can see; an SDK caller is not.
//
// A whitespace-only Image counts as unset: it cannot be a valid image
// reference, so treating it as a typo'd omission beats forwarding it to the
// apiserver. This mirrors how pkg/snapshotter reads Namespace.
func applyAgentDefaults(cfg *snapshotter.AgentConfig, version string) {
	if cfg == nil {
		return
	}
	if strings.TrimSpace(cfg.Image) == "" {
		cfg.Image = defaults.AgentImageForVersion(version)
	}
}

// PreflightSkipChecks runs ValidateState's skip-list guard on its own, without
// running any validation, so a caller that does cluster work of its own before
// ValidateState can reject an unusable skip list first.
//
// The CLI is that caller: `aicr validate` with neither --snapshot nor
// --no-cluster deploys a snapshot-capture agent before it has a Snapshot to
// hand ValidateState, so without this the guard fired only after a
// ServiceAccount, a Role and a Job existed, while the --skip-check help text
// promised rejection "before any validation resource is created".
//
// Pass the same options ValidateState will get. WithValidationSkipChecks
// supplies the list under test and WithValidationPhases the phase set it is
// judged against; WithValidationCommit also matters, because the catalog load
// resolves validator images against that commit. The remaining validation
// options reach the validator but nothing on this path consults them. recipe
// must come from a prior call on this Client, as for ValidateState. No
// Kubernetes call is made, so it is safe on a caller with no cluster access.
//
// It does not replace the guard inside ValidateState, which stays for callers
// that reach ValidateState directly. Running both is idempotent.
//
// Returns nil immediately when no skip list was passed, so the default path
// pays no catalog load. The Client and recipe guards still run first, so a
// closed Client is reported as such either way.
//
// Errors:
//   - ErrCodeInvalidRequest when the Client or recipe is nil, when recipe
//     lacks internal state, when the Client has been Closed, or when an entry
//     names no validator in the catalog (or would empty a requested phase).
//   - The catalog loader's own structured code when the catalog cannot be
//     loaded; ErrCodeInternal only when that failure carries no code.
func (c *Client) PreflightSkipChecks(
	ctx context.Context,
	recipe *RecipeResult,
	opts ...ValidateOption,
) error {

	if c == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if ctx == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}
	if recipe == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "nil RecipeResult")
	}
	if recipe.internal == nil {
		return errors.New(errors.ErrCodeInvalidRequest,
			"RecipeResult has no internal recipe state: call Client.ResolveRecipe to obtain a validatable RecipeResult")
	}
	if err := c.assertOwns(recipe); err != nil {
		return err
	}

	c.mu.RLock()
	if c.builder == nil {
		c.mu.RUnlock()
		return errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized (or already closed)")
	}
	dp := c.dp
	clientVersion := c.version
	c.inflight.Add(1)
	c.mu.RUnlock()
	defer c.inflight.Done()

	// After the Client guards, not before, so a closed Client is reported as
	// such whether or not there is a list to check: a caller must not learn
	// that its Client is unusable only on the next call. The catalog load and
	// the validator below are what the empty list actually skips.
	cfg := buildValidateConfig(opts)
	if len(cfg.skipChecks) == 0 {
		return nil
	}

	valOpts := append(validateOptionsFromConfig(cfg),
		validator.WithDataProvider(dp),
		validator.WithVersion(clientVersion))
	v := validator.New(valOpts...)

	internalPhases := make([]validator.Phase, len(cfg.phases))
	for i, p := range cfg.phases {
		internalPhases[i] = validator.Phase(p)
	}
	validationInput, err := validatorv1.ToValidationInputWithContext(ctx, recipe.internal)
	if err != nil {
		return err
	}
	return v.PreflightSkipChecks(ctx, internalPhases, validationInput)
}

// PreflightScale resolves the scale contract on its own, without running any
// validation, so a caller that does cluster work of its own before
// ValidateState can reject an unusable scale selection first. It checks that
// the recipe opts in with validation.scale.checks, that every check names a
// scale catalog entry, and that each selected entry is well formed, references
// enabled recipe components and fits the operation budget. No Kubernetes call
// is made, and the recipe and catalog reads are bounded by
// defaults.RecipeOperationTimeout.
//
// The CLI is that caller: `aicr validate --phase scale` without --snapshot
// would otherwise deploy a snapshot-capture agent before the contract is
// judged. Pass the same options ValidateState will get; WithValidationCommit
// matters because the catalog load resolves images against that commit.
// ValidateState runs the same guard itself, so running both is idempotent.
//
// Errors:
//   - ErrCodeInvalidRequest when the Client or recipe is nil, when recipe
//     lacks internal state, when the Client has been Closed, or when the
//     scale contract is not met.
//   - The catalog loader's own structured code when the catalog cannot be
//     loaded; ErrCodeInternal only when that failure carries no code.
func (c *Client) PreflightScale(
	ctx context.Context,
	recipe *RecipeResult,
	opts ...ValidateOption,
) error {

	if c == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if ctx == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}
	if recipe == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "nil RecipeResult")
	}
	if recipe.internal == nil {
		return errors.New(errors.ErrCodeInvalidRequest,
			"RecipeResult has no internal recipe state: call Client.ResolveRecipe to obtain a validatable RecipeResult")
	}
	if err := c.assertOwns(recipe); err != nil {
		return err
	}

	c.mu.RLock()
	if c.builder == nil {
		c.mu.RUnlock()
		return errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized (or already closed)")
	}
	dp := c.dp
	clientVersion := c.version
	c.inflight.Add(1)
	c.mu.RUnlock()
	defer c.inflight.Done()

	// Only recipe and catalog reads follow; bound them so a stalled provider
	// cannot hold Close, which waits on inflight.
	ctx, cancel := context.WithTimeout(ctx, defaults.RecipeOperationTimeout)
	defer cancel()

	valOpts := append(validateOptionsFromConfig(buildValidateConfig(opts)),
		validator.WithDataProvider(dp),
		validator.WithVersion(clientVersion))
	validationInput, err := validatorv1.ToValidationInputWithContext(ctx, recipe.internal)
	if err != nil {
		return err
	}
	return validator.New(valOpts...).PreflightScale(ctx, validationInput)
}

// PreflightValidatorServiceAccount runs ValidateState's check of the
// ServiceAccount named by WithValidatorServiceAccountName on its own, so a
// caller that does cluster work of its own before ValidateState can fail
// before that work instead of after it.
//
// The CLI is that caller: `aicr validate` without --snapshot deploys a
// snapshot-capture agent, and its RBAC, before it has a Snapshot to hand
// ValidateState. A missing or unbound validator ServiceAccount would
// otherwise surface only after that capture.
//
// Pass the same options ValidateState will get: WithValidatorServiceAccountName
// supplies the ServiceAccount, and WithValidationNamespace and
// WithValidationKubeconfig where to look for it. The check issues a Get and a
// SubjectAccessReview and creates nothing. It returns nil without contacting
// the cluster when no ServiceAccount is named or WithValidationNoCluster(true)
// is set. ValidateState runs the same check itself, so running both is
// idempotent.
//
// Errors:
//   - ErrCodeInvalidRequest when the Client is nil or has been Closed, when
//     the kubeconfig cannot be loaded, or when the ServiceAccount sets
//     automountServiceAccountToken: false.
//   - ErrCodeNotFound when the ServiceAccount does not exist.
//   - ErrCodeUnauthorized when it is not bound to cluster-admin, or when the
//     caller's credentials are rejected or it may not read the ServiceAccount
//     or create a SubjectAccessReview.
//   - ErrCodeCanceled, ErrCodeTimeout, ErrCodeUnavailable or ErrCodeInternal
//     when the check itself cannot complete.
func (c *Client) PreflightValidatorServiceAccount(ctx context.Context, opts ...ValidateOption) error {
	if c == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if ctx == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}

	c.mu.RLock()
	if c.builder == nil {
		c.mu.RUnlock()
		return errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized (or already closed)")
	}
	c.inflight.Add(1)
	c.mu.RUnlock()
	defer c.inflight.Done()

	return validator.New(validateOptionsFromConfig(buildValidateConfig(opts))...).PreflightServiceAccount(ctx)
}

// ValidateState evaluates a resolved recipe against an observed cluster
// snapshot, runs the selected validation phases (by default
// PhaseDeployment, PhaseConformance, PhasePerformance) in order, and
// returns one PhaseResult per phase run. Pass WithValidationPhases to
// restrict the run to a subset. PhaseScale is never run by default; it is
// served by Client.ValidateScale, which takes no snapshot because the phase
// reads none. Requesting it here with WithValidationPhases(PhaseScale) still
// works and runs the same phase, but it costs the caller a Snapshot this
// method rejects as nil and the scale phase never reads; a live run also needs
// WithValidationScaleEnvironment, without which it returns
// ErrCodeInvalidRequest. On interruption, the returned results include
// completed checks and the partial current phase alongside ErrCodeCanceled
// (operator abort) or ErrCodeTimeout (deadline). If privileged RBAC revocation
// also fails after either interruption, ErrCodeInternal preserves both causes
// and warns that the cluster-admin binding may be orphaned. Other errors may also
// arrive with the results of phases completed before them. Callers must inspect
// both results and error; partial results do not mean the run succeeded.
//
// recipe must come from a prior Client.ResolveRecipe call on this
// Client — it carries the unexported internal recipe state needed to
// drive constraint evaluation. Passing a RecipeResult constructed by
// the caller (or one produced by a different Client whose internal
// has since been evicted) returns ErrCodeInvalidRequest.
//
// snap is the Snapshot returned by Client.CollectSnapshot or by any
// other snapshotter source.
//
// opts configure the validator run. Pass WithValidationNoCluster(true)
// from unit tests so no Kubernetes resources are created and every
// check reports as "skipped". WithValidationNamespace, WithValidationRunID,
// WithValidationCleanup, WithValidationTolerations,
// WithValidationNodeSelector, WithValidationKubeconfig,
// WithValidationPhases, and WithValidatorServiceAccountName cover the
// production-controller knobs. The validator
// catalog loads through this Client's own DataProvider, so a Client built from
// FilesystemSource validates against that recipe source rather than the
// package global.
//
// Errors:
//   - ErrCodeInvalidRequest when the Client, recipe, or snap is nil,
//     when recipe lacks internal state, or when the Client has been
//     Closed.
//   - All validator errors propagate unwrapped — readiness-check
//     failures surface as ErrCodeInvalidRequest, infrastructure
//     failures as ErrCodeInternal. With WithValidatorServiceAccountName,
//     the ServiceAccount check fails before anything is deployed, with the
//     codes PreflightValidatorServiceAccount documents.
//
// Every phase in validator.PhaseOrder runs by default (PhaseScale is
// explicit-only, never among them, and better reached through
// Client.ValidateScale) and produces results regardless of earlier
// failures. Pass WithValidationFailFast(true) to stop after the first
// failed phase (useful for skipping expensive checks like inference-perf
// when deployment already failed). Callers wanting per-phase control can
// reach into pkg/validator.ValidatePhase directly.
func (c *Client) ValidateState(
	ctx context.Context,
	recipe *RecipeResult,
	snap *Snapshot,
	opts ...ValidateOption,
) ([]*PhaseResult, error) {

	if c == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if ctx == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}
	if recipe == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "nil RecipeResult")
	}
	if recipe.internal == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"RecipeResult has no internal recipe state — call Client.ResolveRecipe to obtain a validatable RecipeResult")
	}
	if err := c.assertOwns(recipe); err != nil {
		return nil, err
	}
	if snap == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "nil Snapshot")
	}

	c.mu.RLock()
	closed := c.builder == nil
	if closed {
		c.mu.RUnlock()
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized (or already closed)")
	}
	// Snapshot the per-Client provider so the validator catalog loads
	// from THIS Client's recipe source rather than the package global.
	// version is snapshotted under the same lock so it can be threaded into
	// the validator (it rewrites :latest images to the release tag and
	// populates AICR_CLI_VERSION). It doesn't change after construction, so
	// the lock is belt-and-suspenders, but keeps the read uniform with dp.
	dp := c.dp
	clientVersion := c.version
	c.inflight.Add(1)
	c.mu.RUnlock()
	defer c.inflight.Done()

	// ValidateOption is a facade-owned wrapper that captures into an
	// internal validateConfig. Build the config once so we can read BOTH
	// the derived []validator.Option AND the configured phases from a
	// single options pass — the phases are a ValidatePhases parameter,
	// not a validator.Option, so they can't ride in the option slice.
	// A future renamed or added validator.With* is a one-line edit in
	// validateOptionsFromConfig and zero edits on the facade surface.
	cfg := buildValidateConfig(opts)

	// Apply a facade-level deadline only as opted into by WithValidationTimeout,
	// mirroring MakeBundle. The default (cfg.timeout == nil) keeps the
	// ValidationOperationTimeout cap (75m), which sits ABOVE the largest
	// per-check envelope: the 65m inference-perf catalog timeout plus the 3m
	// ValidatorJobDeadlineHeadroom, the 60s SIGTERM window and 5s margin
	// (v1.WaitEnvelopeFor, 69m05s), the 30s result capture and the 90s pod
	// termination wait, i.e. 71m05s, plus the 3m workload-namespace cleanup
	// after a failed wait or a killed check pod (74m05s); the
	// CheckExecutionTimeout fallback is
	// 55m. A single hung check therefore reaches its own verdict first and
	// surfaces as a structured check failure
	// rather than a wrapping deadline-exceeded that loses the per-check signal —
	// the behavior controllers rely on. It is a per-check ordering guarantee and
	// a coarse operation cap, not a bound on the serial sum of an all-phase run
	// (checks run serially), so a heavy all-phase run should set an explicit
	// timeout. A non-nil *0 imposes NO facade cap (the CLI path, where
	// per-validator timeouts govern an all-phase run that can include the 65m
	// inference-perf check); a non-nil >0 sets that explicit
	// cap. context.WithTimeout honors the smaller of the parent deadline and
	// ours, so a tighter caller deadline always wins.
	switch {
	case cfg.timeout == nil:
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaults.ValidationOperationTimeout)
		defer cancel()
	case *cfg.timeout > 0:
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *cfg.timeout)
		defer cancel()
	default:
		// *cfg.timeout == 0: no facade cap; run under the caller's ctx as-is.
	}

	// Reject unknown phase values before any cluster work. The CLI --phase
	// flag parses through validator.ParsePhase, but the facade's
	// WithValidationPhases takes typed Phase values directly — so a caller
	// typo like aicr.Phase("deploymnt") would otherwise reach ValidatePhases
	// and surface as an empty/skipped result instead of an error. Fail
	// closed with ErrCodeInvalidRequest.
	internalPhases := make([]validator.Phase, len(cfg.phases))
	for i, p := range cfg.phases {
		internalPhases[i] = validator.Phase(p)
	}
	internalPhases = validator.UniquePhases(internalPhases)
	if len(internalPhases) > 0 {
		valid := make([]string, 0, len(validator.PhaseNames))
		for _, name := range validator.PhaseNames {
			if name != validator.PhaseAll {
				valid = append(valid, name)
			}
		}
		for _, p := range internalPhases {
			if _, ok := validator.ParsePhase(string(p)); !ok {
				return nil, errors.New(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("invalid validation phase %q (valid: %s)",
						string(p), strings.Join(valid, ", ")))
			}
		}
	}
	valOpts := validateOptionsFromConfig(cfg)
	// Thread the Client's provider so catalog.Load reads from this
	// Client's recipe source (nil dp falls back to the package global
	// inside validator.WithDataProvider). Appended after the user opts
	// so it isn't overridden by a translated option.
	valOpts = append(valOpts, validator.WithDataProvider(dp))
	// Thread the Client's version: the validator catalog uses it to rewrite
	// :latest images to the release tag and to populate AICR_CLI_VERSION. The
	// pre-facade CLI passed validator.WithVersion(version); without this the
	// facade silently dropped it. Empty version (controllers that don't set
	// WithVersion) is the validator's "unset" sentinel and changes nothing.
	valOpts = append(valOpts, validator.WithVersion(clientVersion))
	v := validator.New(valOpts...)

	// cfg.phases is nil unless WithValidationPhases was set; nil → the
	// validator runs PhaseOrder (all phases) per its documented default.
	// The internal recipe pointer is the same one BundleComponents uses,
	// threading the per-Client data provider through without re-resolving
	// the recipe. ValidatePhases takes a *v1.ValidationInput, not a
	// *recipe.RecipeResult, on github/main (post-PR #1015/#1066 refactor
	// that promoted validation inputs into the v1 catalog package).
	// ToValidationInputWithContext translates the internal recipe result
	// into that shape without re-resolving the recipe, and resolves the
	// whole-GPU allocation policy from the recipe's hydrated values (#1327)
	// — an invalid allocation configuration fails closed here, before any
	// validator Job is deployed.
	validationInput, err := validatorv1.ToValidationInputWithContext(ctx, recipe.internal)
	if err != nil {
		return nil, err
	}
	results, err := v.ValidatePhases(ctx, internalPhases, validationInput, toInternalSnapshot(snap))
	return fromInternalPhaseResults(results), err
}

// ValidateScale runs the scale phase alone, against a cluster rather than a
// snapshot, and returns the single PhaseResult it produces.
//
// It takes no snapshot because the phase reads none: ADR-033 scale scenarios
// are snapshot-free (capture at scale is blocked on issue #3253), so a scale
// run deploys no capture agent and a caller needs none. That is why this is a
// method of its own rather than a nil snapshot passed to ValidateState, whose
// documented rejection of a nil Snapshot is unchanged.
//
// The run resolves the whole scale contract offline first — the recipe's
// validation.scale.checks opt-in, each entry's runner, disruptive-action
// targets and timeout envelope — and rejects it with ErrCodeInvalidRequest
// before any cluster object exists. It then deploys one validator Job per
// selected scenario, in recipe order, and those Jobs run with the privileges
// the run grants them: by default a per-run ServiceAccount bound to
// cluster-admin. A scenario's disruptive actions are logged with their
// resolved namespace, kind and name before the first Job starts.
//
// WithValidationScaleEnvironment is required for a live run: a scale result
// that does not name the cluster it measured is evidence of nothing. With
// WithValidationNoCluster(true) nothing is deployed, the environment may be
// omitted, and every selected scenario is reported as skipped with its
// definition digest. WithValidationScaleRunnerNodeSelector places the runner
// pod. WithValidationNodeSelector is rejected with ErrCodeInvalidRequest
// rather than ignored, so a caller that meant the runner selector is told so.
// WithValidationTolerations is ignored: it reaches no scale pod, and cannot be
// checked the same way, because New defaults it to tolerate-all and a
// non-empty value does not say the caller set one. The runner pod carries no
// tolerations of its own.
//
// The returned PhaseResult's status is the phase's, not a scenario's verdict:
// read each CTRF test's own status and its scale fields. A result travels with
// an interruption error, because a partial report is the only record of what
// the run did to the cluster.
//
// recipe must come from a prior Client.ResolveRecipe call on this Client, as
// for ValidateState.
//
// Errors:
//   - ErrCodeInvalidRequest when the Client, ctx or recipe is nil, when
//     recipe lacks internal state or came from another Client, when the
//     Client has been Closed, when WithValidationPhases names anything other
//     than PhaseScale alone, or when the scale contract or the recorded
//     environment is not acceptable.
//   - All validator errors propagate unwrapped, with the partial result
//     alongside them: ErrCodeCanceled for an operator abort, ErrCodeTimeout
//     for a deadline, ErrCodeInternal for an infrastructure failure. Callers
//     must inspect both results and error.
func (c *Client) ValidateScale(
	ctx context.Context,
	recipe *RecipeResult,
	opts ...ValidateOption,
) (*PhaseResult, error) {

	if c == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if ctx == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}
	if recipe == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "nil RecipeResult")
	}
	if recipe.internal == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"RecipeResult has no internal recipe state: call Client.ResolveRecipe to obtain a validatable RecipeResult")
	}
	if err := c.assertOwns(recipe); err != nil {
		return nil, err
	}

	c.mu.RLock()
	if c.builder == nil {
		c.mu.RUnlock()
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized (or already closed)")
	}
	dp := c.dp
	clientVersion := c.version
	c.inflight.Add(1)
	c.mu.RUnlock()
	defer c.inflight.Done()

	cfg := buildValidateConfig(opts)
	// A phase selection is accepted only when it says what this method already
	// does. Ignoring one would let WithValidationPhases(PhaseDeployment) run
	// scale instead, silently.
	for _, p := range cfg.phases {
		if p != PhaseScale {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("ValidateScale runs the scale phase alone; WithValidationPhases(%q) is not accepted "+
					"(use ValidateState for other phases)", string(p)))
		}
	}

	// Same deadline contract as ValidateState: nil opts into the 75-minute
	// operation cap, a non-nil 0 imposes no facade cap (the CLI path, where
	// the per-scenario timeout envelope governs), a non-nil positive value
	// caps explicitly.
	switch {
	case cfg.timeout == nil:
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaults.ValidationOperationTimeout)
		defer cancel()
	case *cfg.timeout > 0:
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *cfg.timeout)
		defer cancel()
	default:
	}

	valOpts := append(validateOptionsFromConfig(cfg),
		validator.WithDataProvider(dp),
		validator.WithVersion(clientVersion))
	validationInput, err := validatorv1.ToValidationInputWithContext(ctx, recipe.internal)
	if err != nil {
		return nil, err
	}
	result, err := validator.New(valOpts...).ValidatePhase(ctx, validator.PhaseScale, validationInput, nil)
	return fromInternalPhaseResult(result), err
}

// loadManifestFiles concatenates the recipe-attached ManifestFiles for
// a component into a single multi-doc YAML byte slice.
//
// Both Helm and Kustomize components may carry ManifestFiles:
//   - Kustomize components use ManifestFiles as their primary payload —
//     no Helm chart, just raw manifests stitched together.
//   - Helm components use ManifestFiles for SUPPLEMENTAL resources the
//     deployer should apply alongside the chart (e.g., gpu-operator's
//     dcgm-exporter overlay or h100-gke-cos-training's gke-nccl-tcpxo
//     manifests).
//
// Files are joined with a "\n---\n" separator so the result is a
// canonical multi-doc YAML stream callers can split with the standard
// `\n---\n` boundary or a yaml.NewYAMLOrJSONDecoder. A component with
// no ManifestFiles returns (nil, nil) — callers treat nil as "no
// supplemental manifests for this component."
//
// Errors:
//   - ErrCodeTimeout when ctx is canceled between manifest reads. The
//     helper rechecks ctx.Err() each iteration so a component with many
//     manifestFiles doesn't continue reading after the caller has given
//     up. The underlying provider.ReadFile itself is not ctx-aware
//     (DataProvider has no ctx parameter), so a single read in progress
//     when cancellation fires runs to completion — the bound is one
//     extra read per cancellation, not the whole remaining list.
//   - ErrCodeInternal when the component name isn't present on the
//     internal RecipeResult (would be a builder bug).
//   - ErrCodeInternal wrapped around the underlying read error when a
//     listed manifest file can't be loaded from the data provider.
func loadManifestFiles(ctx context.Context, internal *recipe.RecipeResult, dp recipe.DataProvider, componentName string) ([]byte, error) {
	ref := internal.GetComponentRef(componentName)
	if ref == nil {
		return nil, errors.New(errors.ErrCodeInternal,
			"component "+componentName+" missing from internal RecipeResult")
	}
	if len(ref.ManifestFiles) == 0 {
		return nil, nil
	}
	var combined []byte
	for _, path := range ref.ManifestFiles {
		// Bail before each read so a canceled caller doesn't keep
		// stitching manifests they no longer want. ctx.Err() is
		// cheap; doing this per-file gives a bounded worst case of
		// one in-flight read after cancellation.
		if err := ctx.Err(); err != nil {
			return nil, errors.Wrap(errors.ErrCodeTimeout,
				"context canceled mid-manifest-load", err)
		}
		// Read manifests via the per-Client DataProvider so multi-
		// Client processes don't cross-contaminate. dp may be nil if
		// the caller is the legacy CLI/API server path (Client always
		// supplies a non-nil dp); GetManifestContentWithProvider falls
		// back to the package global in that case.
		content, err := recipe.GetManifestContentWithContext(ctx, dp, path)
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal,
				"read manifest "+path, err)
		}
		if len(combined) > 0 {
			combined = append(combined, []byte("\n---\n")...)
		}
		combined = append(combined, content...)
	}
	return combined, nil
}
