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

package aicr

import (
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"aicr.run/pkg/recipe"
	"aicr.run/pkg/validator"
)

// Option configures a Client.
type Option func(*Client)

// ValidateOption configures a validation run launched via
// Client.ValidateState or Client.ValidateScale, and the run the Preflight*
// methods check ahead of one. It is a facade-owned functional option type:
// each factory below (the WithValidation* family and
// WithValidatorServiceAccountName) captures its argument into an
// internal validateConfig, and Client.ValidateState translates the
// captured config into pkg/validator options at call time.
//
// The wrap insulates the facade's semver contract from pkg/validator's
// own evolving Option signature. Adding a field to pkg/validator's
// Validator struct, renaming validator.WithXxx, or changing the
// validator.Option function signature can all be absorbed inside the
// translation function without breaking facade consumers.
type ValidateOption func(*validateConfig)

// validateConfig is the internal capture struct populated by the
// ValidateOption factories. Pointer fields distinguish "unset" (nil,
// inherit validator default) from "set to zero/false/empty" (non-nil
// pointer whose value happens to be the zero). Slice/map fields use
// nil to mean unset because the empty slice has different semantics
// (e.g., "no tolerations at all" vs "no override; use default").
type validateConfig struct {
	kubeconfig       string
	namespace        *string
	runID            *string
	cleanup          *bool
	imagePullSecrets []string
	noCluster        *bool
	tolerations      []corev1.Toleration
	// tolerationsSet records that WithValidationTolerations was called,
	// even with a nil/empty slice. nil tolerations cannot itself signal
	// "explicitly override" because nil is also the zero value — but the CLI
	// must ALWAYS override the validator's default tolerate-all ("*") so it
	// doesn't ship AICR_TOLERATIONS. When tolerationsSet is true the option
	// is emitted regardless of nil-ness; when false (controllers that never
	// call the option) the validator keeps its default.
	tolerationsSet bool
	nodeSelector   map[string]string

	// timeout opts into a facade-level deadline for ValidateState. nil means
	// "use the default (ValidationOperationTimeout)" — the controller path.
	// A non-nil *0 means "no facade cap; run under the caller's ctx as-is"
	// (the CLI path, where per-validator timeouts govern). A non-nil >0 sets
	// that explicit cap. Pointer-wrapped so the zero (0 = uncapped) is
	// distinguishable from unset (nil = default).
	timeout *time.Duration

	// phases selects which validation phases run. nil/empty means
	// "run all phases" (validator.PhaseOrder) — the prior behavior.
	// Unlike the pointer fields above, an empty slice is treated the
	// same as nil (run all), because there is no meaningful "run zero
	// phases" request: a caller wanting a subset names that subset.
	phases []Phase

	// commit, imageRegistryOverride, and imageTagOverride mirror the
	// validator.WithCommit / WithImageRegistryOverride / WithImageTagOverride
	// options. These are string values whose validator-side handling already
	// treats empty as "unset" (commit only influences dev-image SHA
	// resolution; the two overrides only apply when non-empty), so an empty
	// string here is the natural "unset" sentinel — no pointer wrapper is
	// needed to disambiguate it from a meaningful zero value.
	commit                string
	imageRegistryOverride string
	imageTagOverride      string

	// failFast, when non-nil true, stops validation after the first phase that
	// reports StatusFailed. nil means "unset; use validator default (false)".
	failFast *bool

	// skipChecks names checks to withhold from every phase that runs. nil
	// means "unset"; unlike phases, an EXPLICIT empty slice is also unset,
	// because "skip nothing" and "say nothing" ask for the same run.
	skipChecks []string
	// bundleDir is the bundle that deployed the recipe
	// (WithValidationBundle). Empty validates without one.
	bundleDir string

	// serviceAccountName names the existing ServiceAccount validator Jobs run
	// as. Empty is unset: the run creates its own per-run RBAC.
	serviceAccountName string

	// scaleEnvironment names the cluster a scale run is measured on. Empty is
	// unset, which only a no-cluster scale run may be: a live one is rejected
	// without it. No pointer is needed because the validator holds an empty
	// string to the same "not recorded" meaning.
	scaleEnvironment string

	// scaleRunnerNodeSelector confines the scale runner pod. nil is unset;
	// an explicit empty map means the same as unset downstream (no node
	// affinity term is built from zero labels), so no set-flag is kept.
	scaleRunnerNodeSelector map[string]string
}

// buildValidateConfig replays each WithValidation* option into a fresh
// validateConfig. Client.ValidateState reads BOTH the derived
// []validator.Option (via validateOptionsFromConfig) AND the configured
// phases from this single options pass — the phases don't map to a
// validator.Option (they're a parameter to ValidatePhases), so they
// can't be expressed in the option slice.
func buildValidateConfig(opts []ValidateOption) *validateConfig {
	cfg := &validateConfig{}
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}
	return cfg
}

// validateOptionsFromConfig translates an already-built validateConfig into
// the pkg/validator option slice. Called from Client.ValidateState AFTER it
// releases Client.mu — the translation is pure (no Client state read) and
// runs once per call, so a future field added to validator.With* is one edit
// here and zero edits on the facade surface. phases is intentionally NOT
// translated here — it is passed directly to ValidatePhases by the caller.
func validateOptionsFromConfig(cfg *validateConfig) []validator.Option {
	out := make([]validator.Option, 0, 17)
	if cfg.kubeconfig != "" {
		out = append(out, validator.WithKubeconfig(cfg.kubeconfig))
	}
	if cfg.namespace != nil {
		out = append(out, validator.WithNamespace(*cfg.namespace))
	}
	if cfg.runID != nil {
		out = append(out, validator.WithRunID(*cfg.runID))
	}
	if cfg.cleanup != nil {
		out = append(out, validator.WithCleanup(*cfg.cleanup))
	}
	if cfg.imagePullSecrets != nil {
		out = append(out, validator.WithImagePullSecrets(cfg.imagePullSecrets))
	}
	if cfg.noCluster != nil {
		out = append(out, validator.WithNoCluster(*cfg.noCluster))
	}
	if cfg.tolerationsSet {
		// Emit even on a nil/empty slice: an explicit override must clear the
		// validator's default tolerate-all ("*") so AICR_TOLERATIONS isn't
		// sent. Gating on non-nil would silently drop the CLI's intentional
		// "no tolerations" override back to the default.
		out = append(out, validator.WithTolerations(cfg.tolerations))
	}
	if cfg.nodeSelector != nil {
		out = append(out, validator.WithNodeSelector(cfg.nodeSelector))
	}
	if cfg.commit != "" {
		out = append(out, validator.WithCommit(cfg.commit))
	}
	if cfg.imageRegistryOverride != "" {
		out = append(out, validator.WithImageRegistryOverride(cfg.imageRegistryOverride))
	}
	if cfg.imageTagOverride != "" {
		out = append(out, validator.WithImageTagOverride(cfg.imageTagOverride))
	}
	if cfg.failFast != nil {
		out = append(out, validator.WithFailFast(*cfg.failFast))
	}
	if len(cfg.skipChecks) > 0 {
		out = append(out, validator.WithSkipChecks(cfg.skipChecks...))
	}
	if cfg.serviceAccountName != "" {
		out = append(out, validator.WithServiceAccountName(cfg.serviceAccountName))
	}
	if cfg.bundleDir != "" {
		out = append(out, validator.WithBundle(cfg.bundleDir))
	}
	if cfg.scaleEnvironment != "" {
		out = append(out, validator.WithScaleEnvironment(cfg.scaleEnvironment))
	}
	if len(cfg.scaleRunnerNodeSelector) > 0 {
		out = append(out, validator.WithScaleRunnerNodeSelector(cfg.scaleRunnerNodeSelector))
	}
	return out
}

// WithValidationKubeconfig sets an explicit, run-scoped kubeconfig path for
// every Kubernetes API operation performed by Client.ValidateState, including
// namespace, RBAC, ConfigMap, validator Job, and result operations. The file is
// reloaded for each validation run. Empty uses the shared default Kubernetes
// client and its standard KUBECONFIG, ~/.kube/config, then in-cluster discovery
// chain.
func WithValidationKubeconfig(kubeconfig string) ValidateOption {
	return func(c *validateConfig) { c.kubeconfig = kubeconfig }
}

// WithValidationNamespace sets the Kubernetes namespace where
// validation Jobs run. Default: "aicr-validation".
func WithValidationNamespace(namespace string) ValidateOption {
	return func(c *validateConfig) { c.namespace = &namespace }
}

// WithValidationRunID overrides the auto-generated identifier shared
// across the Jobs and resources produced by a single validation run.
// Use this to make repeated runs in the same namespace
// distinguishable (e.g., a controller's reconcile-key suffix).
func WithValidationRunID(runID string) ValidateOption {
	return func(c *validateConfig) { c.runID = &runID }
}

// WithValidationCleanup controls whether validator-emitted Jobs,
// ConfigMaps, and RBAC are deleted at the end of the run. Default:
// true. Set to false to leave artifacts behind for post-mortem
// inspection.
func WithValidationCleanup(cleanup bool) ValidateOption {
	return func(c *validateConfig) { c.cleanup = &cleanup }
}

// WithValidationImagePullSecrets sets imagePullSecrets on the
// validator pods. Use this when the validator images live in a
// private registry whose credentials live in a Secret in the
// validation namespace.
//
// The input is defensively copied; a caller that mutates the slice
// after this returns won't race with ValidateState reading it on a
// goroutine. nil-in maps to nil stored (preserves the "unset" sentinel
// downstream), empty-in maps to an empty-non-nil copy.
func WithValidationImagePullSecrets(secrets []string) ValidateOption {
	return func(c *validateConfig) {
		c.imagePullSecrets = cloneStringSlice(secrets)
	}
}

// WithValidationNoCluster enables dry-run mode: no Kubernetes
// resources are created, all checks report as "skipped - no-cluster
// mode (test mode)". Constraints are still evaluated inline (they
// don't need cluster access). Use this for unit tests that exercise
// the facade surface without a live cluster.
func WithValidationNoCluster(noCluster bool) ValidateOption {
	return func(c *validateConfig) { c.noCluster = &noCluster }
}

// WithValidationTolerations passes tolerations through to the
// validation workload pods (e.g. NCCL benchmark pods). Does NOT
// affect the orchestrator Job itself, which runs with
// snapshotter.DefaultTolerations.
//
// The input is defensively copied; mutation after this returns won't
// race with downstream serialization on a validator goroutine.
func WithValidationTolerations(tolerations []corev1.Toleration) ValidateOption {
	return func(c *validateConfig) {
		// Mark set even for a nil/empty slice so validateOptionsFromConfig
		// always emits validator.WithTolerations — clearing the validator's
		// default tolerate-all is an explicit override, not a no-op.
		c.tolerationsSet = true
		c.tolerations = cloneTolerations(tolerations)
	}
}

// WithValidationTimeout opts into a facade-level deadline for the
// ValidateState run. By default (option unset) ValidateState wraps the
// caller's context with defaults.ValidationOperationTimeout (75m), which
// suits controllers that pass an unbounded context. Pass a positive
// duration to set an explicit cap, or 0 to impose NO facade cap — the run
// then proceeds under the caller's context unchanged so per-validator
// timeouts (e.g. the 65m inference-perf check) govern. The CLI validate
// command passes 0 so an all-phase run isn't cut short by a fixed cap.
func WithValidationTimeout(d time.Duration) ValidateOption {
	return func(c *validateConfig) { c.timeout = &d }
}

// WithValidationNodeSelector passes a node selector through to the
// validation workload pods. Use when GPU nodes carry non-standard
// labels and the platform-default selector wouldn't match. Does NOT
// affect the orchestrator Job itself.
//
// The input is defensively copied; without this, a caller mutating the
// map after handing off would race with the validator's map iteration
// (potential "concurrent map iteration and map write" panic in
// serializeNodeSelector).
func WithValidationNodeSelector(nodeSelector map[string]string) ValidateOption {
	return func(c *validateConfig) {
		c.nodeSelector = cloneStringMap(nodeSelector)
	}
}

// WithValidationPhases restricts the run to the named phases. A phase named
// more than once runs once, at the position of its first occurrence. Valid
// values are PhaseDeployment, PhasePerformance, PhaseConformance and
// PhaseScale. PhaseScale must be requested alone, is never part of the
// default run, and has its own snapshot-free entry point in
// Client.ValidateScale. When omitted (or called with no phases), all default
// phases run in their canonical order — the default behavior. ValidateState
// rejects any unrecognized phase value with ErrCodeInvalidRequest before
// touching the cluster, so a typo cannot silently produce an empty run.
//
// The input is defensively copied so a caller mutating the slice after
// this returns won't race with ValidateState reading it.
func WithValidationPhases(phases ...Phase) ValidateOption {
	return func(c *validateConfig) {
		if phases == nil {
			c.phases = nil
			return
		}
		c.phases = append([]Phase(nil), phases...)
	}
}

// WithValidationCommit sets the git commit SHA threaded into the
// validator (validator.WithCommit). Used to resolve dev-build validator
// images to SHA-tagged images. An empty string is the "unset" sentinel —
// no validator option is emitted, matching the validator's own behavior
// where an empty commit influences nothing.
func WithValidationCommit(commit string) ValidateOption {
	return func(c *validateConfig) { c.commit = commit }
}

// WithValidationImageRegistryOverride overrides the registry prefix on
// validator container images (validator.WithImageRegistryOverride), e.g.
// to point at a local registry mirror. Empty means "no override" — the
// validator keeps its default registry.
func WithValidationImageRegistryOverride(registry string) ValidateOption {
	return func(c *validateConfig) { c.imageRegistryOverride = registry }
}

// WithValidationImageTagOverride overrides the tag on every validator
// container image (validator.WithImageTagOverride), intended for
// feature-branch dev builds whose commit SHA has no published image.
// Empty means "no override" — the validator keeps its resolved tag.
func WithValidationImageTagOverride(tag string) ValidateOption {
	return func(c *validateConfig) { c.imageTagOverride = tag }
}

// WithValidationFailFast controls whether ValidateState stops after the
// first phase that reports StatusFailed. Default: false (all phases run
// and produce results). Set true to restore stop-on-first-failure behavior.
func WithValidationFailFast(failFast bool) ValidateOption {
	return func(c *validateConfig) { c.failFast = &failFast }
}

// WithValidationBundle names the directory of the bundle, as aicr bundle
// wrote it, that deployed the recipe being validated. The
// secondary-network-attachment check then probes the networks that bundle's
// deployer rendered: for Flux, with the chart version and namespace the
// bundle records, rather than networks compared across guessed values. A
// Flux bundle that builds no chart from a component's network manifests
// fails the run with ErrCodeInvalidRequest. With a bundle, that check's
// verdict also needs a validator image that reads the validation input
// version carrying the networks, whatever the catalog; an older image's
// verdict is reported other. Empty, the default, validates without a bundle.
func WithValidationBundle(dir string) ValidateOption {
	return func(c *validateConfig) { c.bundleDir = dir }
}

// WithValidationSkipChecks names checks to withhold from every phase that
// runs. Each named check is reported as skipped rather than dropped, so the
// phase report still accounts for it. ValidateState rejects a name that
// matches no validator in the catalog, and rejects a list that would leave a
// requested phase with nothing to run, before touching the cluster.
//
// Omitted (or called with no names) runs every check the recipe declares,
// which is the default. The input is defensively copied so a caller mutating
// the slice afterwards cannot change what the run skips.
func WithValidationSkipChecks(names ...string) ValidateOption {
	return func(c *validateConfig) { c.skipChecks = slices.Clone(names) }
}

// WithValidatorServiceAccountName runs the validator Jobs as name, an
// existing ServiceAccount in the validation namespace, instead of a per-run
// ServiceAccount bound to cluster-admin. The run then creates and deletes no
// ServiceAccount or ClusterRoleBinding and does not apply the namespace, so
// the caller needs no permission to grant cluster-admin. An administrator
// provisions the namespace and the ServiceAccount and binds it to
// cluster-admin; ValidateState verifies that binding with a
// SubjectAccessReview and fails before deploying anything when the
// ServiceAccount is missing, is not bound, or cannot be verified.
//
// Unrelated to ValidateSettings.ServiceAccountName, which names the live
// snapshot-capture agent's ServiceAccount. Empty (the default) keeps
// per-run RBAC.
func WithValidatorServiceAccountName(name string) ValidateOption {
	return func(c *validateConfig) { c.serviceAccountName = name }
}

// WithValidationScaleEnvironment records the cluster a scale run is measured
// on, verbatim after trimming, as the CTRF report's testEnvironment. A scale
// claim is about a particular cluster, so Client.ValidateScale rejects a live
// run that does not name one; a WithValidationNoCluster(true) run produces no
// measurement and may omit it, but a value it does give is held to the same
// rules. The value must be a single line of printable characters within
// defaults.ScaleEnvironmentMaxBytes.
//
// It reaches only the scale phase. Every other phase ignores it, so passing it
// to a run that is not scale-only changes nothing.
func WithValidationScaleEnvironment(environment string) ValidateOption {
	return func(c *validateConfig) { c.scaleEnvironment = environment }
}

// WithValidationScaleRunnerNodeSelector confines the scale runner pod to nodes
// carrying every one of these labels, as a hard scheduling requirement rather
// than a preference: the selector exists to keep a disruptive runner off the
// nodes under test, and a preference the scheduler declined would place it
// there silently.
//
// It applies to the runner pod alone. The load a scenario generates is
// scheduled by the cluster, so that what the scenario measures is the cluster
// and not one node — unlike WithValidationNodeSelector, which places inner
// validation workloads. A selector matching no node leaves the runner Job
// unschedulable, which is reported rather than worked around.
//
// The input is defensively copied, so a caller mutating the map after this
// returns cannot race with the validator reading it. Empty or nil places the
// runner by the default preference.
func WithValidationScaleRunnerNodeSelector(selector map[string]string) ValidateOption {
	return func(c *validateConfig) { c.scaleRunnerNodeSelector = cloneStringMap(selector) }
}

// cloneStringSlice returns a shallow copy of s, preserving the
// nil-vs-empty distinction. A nil input maps to nil out (so the
// "unset" sentinel survives through to validateOptionsFromConfig, which
// skips the validator option entirely on nil); an empty non-nil input
// maps to an empty non-nil copy (preserving caller intent for "no
// secrets" / "no tolerations" overrides).
func cloneStringSlice(s []string) []string {
	if s == nil {
		return nil
	}
	out := make([]string, len(s))
	copy(out, s)
	return out
}

// cloneTolerations is the corev1.Toleration analog of
// cloneStringSlice. corev1.Toleration is a value type so a shallow
// copy is enough — its fields are scalars and one string.
func cloneTolerations(t []corev1.Toleration) []corev1.Toleration {
	if t == nil {
		return nil
	}
	out := make([]corev1.Toleration, len(t))
	copy(out, t)
	return out
}

// cloneStringMap returns a shallow copy of m, preserving the
// nil-vs-empty distinction. Same rationale as cloneStringSlice;
// validateOptionsFromConfig checks for nil to decide whether to emit the
// validator.With* call at all.
func cloneStringMap(m map[string]string) map[string]string {
	if m == nil {
		return nil
	}
	out := make(map[string]string, len(m))
	maps.Copy(out, m)
	return out
}

// RecipeSourceOption identifies where recipes are sourced from.
type RecipeSourceOption struct {
	internal recipeSource
}

// WithRecipeSource sets the recipe source on the Client. Construct the
// argument with EmbeddedSource, FilesystemSource, ExternalFilesystemSource,
// ComposedSource, or OCISource.
func WithRecipeSource(s RecipeSourceOption) Option {
	return func(c *Client) {
		c.source = s.internal
	}
}

// WithOCISourceTempDir sets the existing writable parent directory beneath
// which an OCI recipe source creates its unique, private per-Client workspace.
// Client.Close removes only the child workspace; it never removes parent.
//
// When omitted, the system temporary directory is used. Supplying this option
// with any non-OCI source is invalid.
func WithOCISourceTempDir(parent string) Option {
	return func(c *Client) { c.ociSource.tempDir = &parent }
}

// WithTrustPolicy verifies an OCISource catalog against the
// EvidenceTrustPolicy at path before the catalog is extracted. The catalog is
// admitted only when a Sigstore bundle attached to it as an OCI referrer
// verifies against the built-in nvidia rule or the policy's oci catalog rule
// for its repository, and the catalog declares the metadata.name that rule
// allows. Otherwise construction fails, with ErrCodeUnauthorized when no rule
// admits the catalog, or with the failure's own code when its signatures could
// not be checked. CatalogArtifactVerification returns the record of the check.
//
// Without this option an OCISource catalog is checked the same way, but loads
// even when the check does not admit it, and each problem is logged as a
// warning. v2.0.0 refuses a catalog the check does not admit.
//
// Construction loads and validates the policy before it builds the source. A
// policy that cannot be loaded fails construction with the loader's error
// code, and an empty path is ErrCodeInvalidRequest. For a source other than
// OCISource the policy is loaded and validated, then ignored.
func WithTrustPolicy(path string) Option {
	return func(c *Client) { c.trustPolicyPath = &path }
}

// WithVersion sets the version string stamped into resolved recipe
// metadata (RecipeResult.Metadata.Version). Threaded through to the
// underlying recipe.Builder via recipe.WithVersion. Typically the
// consuming binary's build version.
func WithVersion(version string) Option {
	return func(c *Client) { c.version = version }
}

// WithAllowLists fences which criteria values the Client's resolve path
// accepts. A resolve whose criteria fall outside the allowlist is rejected
// before the recipe is built. Pass nil (or omit the option) to allow all
// values. Construct an AllowLists directly or via ParseAllowListsFromEnv.
func WithAllowLists(al *AllowLists) Option {
	return func(c *Client) { c.allowLists = al }
}

// WithAllowListsFromEnv fences the Client's resolve path with the
// AICR_ALLOWED_* environment variables, parsed against the Client's own
// catalog, so an allowlist can name a value only that catalog defines.
// Construction loads the catalog to learn its values. By default, a value
// that is neither built in nor defined by the catalog fails construction;
// with AICR_CRITERIA_STRICT=1, so does a value only the catalog defines.
// Construction does not check that the catalog has a recipe for a value. It
// replaces any WithAllowLists; AllowLists returns the result.
func WithAllowListsFromEnv() Option {
	return func(c *Client) { c.allowListsFromEnv = true }
}

// WithRequiredCatalogCapture makes construction fail when a WithRecipeSource
// directory cannot be captured, rather than loading it uncaptured without an
// identity. The error is INVALID_REQUEST and carries the capture's reason (a
// directory over the catalog limits, a file that is not regular, a permission
// error, a timeout, or a case-insensitive filesystem) and what the directory
// must be instead.
func WithRequiredCatalogCapture() Option {
	return func(c *Client) { c.requireCapture = true }
}

// ParseAllowListsFromEnv builds an AllowLists from the AICR_ALLOWED_*
// environment variables (AICR_ALLOWED_ACCELERATORS, AICR_ALLOWED_SERVICES,
// AICR_ALLOWED_INTENTS, AICR_ALLOWED_OS). Returns nil when none are set —
// WithAllowLists treats a nil AllowLists as allow-all. Pass the result to
// WithAllowLists.
func ParseAllowListsFromEnv() (*AllowLists, error) {
	internal, err := recipe.ParseAllowListsFromEnv()
	if err != nil {
		return nil, err
	}
	return WrapAllowLists(internal), nil
}

// OCISource describes an OCI repository containing an AICR recipe tree rooted
// at registry.yaml. repository may optionally begin with "oci://", but must
// not contain a tag or digest: selector is the single source of truth for the
// artifact version.
//
// selector is required and must be a sha256:<64-hex-character> manifest
// digest supplied by trusted configuration. Tags and implicit "latest" are
// rejected so mutable registry state cannot change the selected catalog.
//
// The signatures attached to the catalog are checked before it is extracted;
// see WithTrustPolicy.
func OCISource(repository, selector string) RecipeSourceOption {
	return RecipeSourceOption{
		internal: recipeSource{
			kind:     sourceKindOCI,
			registry: repository,
			selector: selector,
		},
	}
}

// EmbeddedSource uses only AICR's built-in (embedded) recipe data, no overlay.
func EmbeddedSource() RecipeSourceOption {
	return RecipeSourceOption{internal: recipeSource{kind: sourceKindEmbedded}}
}

// FilesystemSource describes a local filesystem path containing AICR
// recipes. The Client reads the directory once, at construction, within the
// artifact catalog limits, and serves later reads from those bytes. Without an
// artifact inventory, a directory the capture refuses is served uncaptured,
// with no catalog identity, and a deprecation warning is logged. A refusal
// for a case-insensitive filesystem (recipe.IsCatalogCaseInsensitive) is
// served the same way with a plain warning; it is not deprecated.
func FilesystemSource(path string) RecipeSourceOption {
	return RecipeSourceOption{
		internal: recipeSource{
			kind: sourceKindFilesystem,
			path: path,
		},
	}
}

// ExternalFilesystemSource uses only the catalog at path, without embedded
// catalog merging or fallback. The directory must contain registry.yaml. It is
// read once at construction, as FilesystemSource describes, except on a
// case-insensitive filesystem without an active artifact inventory, where it
// is served uncaptured, with no catalog identity. That case is not
// deprecated.
func ExternalFilesystemSource(path string) RecipeSourceOption {
	source := FilesystemSource(path)
	source.internal.externalOnly = true
	return source
}

// ComposedSource composes several catalogs by graph union. Each argument is
// one catalog: EmbeddedSource is the built-in catalog, named "nvidia", and a
// FilesystemSource or ExternalFilesystemSource is a directory catalog. A
// directory catalog is always read on its own, never layered over the
// built-in one, and must declare metadata.name in its registry.yaml. In this
// release only those two kinds can be composed.
//
// The result does not depend on argument order. Two catalogs that declare the
// same name, or that define the same component, validator, overlay, mixin or
// file, fail Client construction with an error naming both. Leaving
// EmbeddedSource out composes only the directories given, and no embedded
// byte is read.
//
// Use WithOverride to layer one more directory over the composition with
// last-wins precedence, which is what --data does.
func ComposedSource(catalogs ...RecipeSourceOption) RecipeSourceOption {
	children := make([]recipeSource, 0, len(catalogs))
	for _, c := range catalogs {
		children = append(children, c.internal)
	}
	return RecipeSourceOption{internal: recipeSource{
		kind:     sourceKindComposed,
		composed: &composedSpec{children: children},
	}}
}

// CatalogSource turns one catalog reference, as given to --with or listed in
// spec.recipe.catalogs, into a source for ComposedSource: "nvidia" is the
// built-in catalog and anything else is the path of a catalog directory.
// Surrounding whitespace is ignored, so a configured " nvidia " selects the
// built-in catalog here exactly as it does on the command line.
func CatalogSource(ref string) RecipeSourceOption {
	ref = strings.TrimSpace(ref)
	if ref == recipe.NvidiaCatalogName {
		return EmbeddedSource()
	}
	return ExternalFilesystemSource(ref)
}

// IncludesDirectoryCatalog reports whether the source is a ComposedSource that
// includes a catalog directory, that is a catalog other than the built-in one.
// A bundle built from such a source cannot be attested: its catalog files are
// not carried into the bundle.
func (s RecipeSourceOption) IncludesDirectoryCatalog() bool {
	spec := s.internal.composed
	if spec == nil {
		return false
	}
	for _, child := range spec.children {
		if child.kind != sourceKindEmbedded {
			return true
		}
	}
	return false
}

// WithOverride returns a copy of a ComposedSource that also layers the
// directory at path over the composition. The directory wins over the
// composed catalogs file by file, as --data wins over the embedded catalog.
// It has no effect on other source kinds.
func (s RecipeSourceOption) WithOverride(path string) RecipeSourceOption {
	if s.internal.composed == nil {
		return s
	}
	spec := *s.internal.composed
	spec.override = path
	s.internal.composed = &spec
	return s
}

// sourceKind is an unexported enum for recipe source variants.
type sourceKind int

const (
	sourceKindUnset sourceKind = iota
	sourceKindOCI
	sourceKindFilesystem
	sourceKindEmbedded
	sourceKindComposed
)

// recipeSource is the internal representation passed to the Client.
type recipeSource struct {
	externalOnly bool
	kind         sourceKind
	registry     string
	selector     string
	path         string

	// composed is set only for sourceKindComposed. It is a pointer because
	// Client must stay comparable (see TestStability_Client): a slice field
	// here would take that away.
	composed *composedSpec
}

// composedSpec is the catalogs of a ComposedSource and its optional override
// directory.
type composedSpec struct {
	children []recipeSource
	override string
}

type ociSourceConfig struct {
	tempDir *string
}
