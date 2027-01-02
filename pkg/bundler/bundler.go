// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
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

package bundler

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/bundler/bundleinfo"
	"aicr.run/pkg/bundler/checksum"
	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/bundler/deployer"
	"aicr.run/pkg/bundler/deployer/argocd"
	"aicr.run/pkg/bundler/deployer/argocdhelm"
	"aicr.run/pkg/bundler/deployer/fleet"
	"aicr.run/pkg/bundler/deployer/flux"
	"aicr.run/pkg/bundler/deployer/helm"
	"aicr.run/pkg/bundler/deployer/helmfile"
	"aicr.run/pkg/bundler/deployer/localformat"
	tfdeployer "aicr.run/pkg/bundler/deployer/terraform"
	"aicr.run/pkg/bundler/drainscope"
	"aicr.run/pkg/bundler/result"
	"aicr.run/pkg/bundler/types"
	"aicr.run/pkg/bundler/validations"
	"aicr.run/pkg/bundler/verifier"
	"aicr.run/pkg/component"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/fileformat"
	"aicr.run/pkg/header"
	"aicr.run/pkg/netutil"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/serializer"
	"aicr.run/pkg/upgrade"
	"aicr.run/pkg/valuepath"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
)

// readBoundedFile streams a file through io.LimitReader against maxBytes.
// Used in place of os.ReadFile on paths that may be attacker-influenced
// (e.g., symlinks into /proc, NFS swaps) so the process cannot be forced
// to allocate an unbounded buffer before the size limit kicks in.
func readBoundedFile(path string, maxBytes int64) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // caller validates path
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("file %q exceeds %d-byte limit", path, maxBytes))
	}
	return data, nil
}

const (
	// digestAlgoSHA256 is the algorithm key used in attestation digest maps.
	digestAlgoSHA256 = "sha256"

	accountingDatabaseUsername = "slurm"
	componentInstallKey        = "install"
)

// RecipeFileName is the resolved recipe written at the root of every bundle.
// Exported because reading it back is how a consumer recognizes a directory as
// a bundle and recovers the recipe it was built from, and a second copy of the
// literal would drift silently.
const RecipeFileName = "recipe.yaml"

// attestComposedCatalogMessage is why --attest refuses a bundle built from a
// composition that includes a catalog directory or a --data layer.
const attestComposedCatalogMessage = "--attest cannot sign a bundle built from a composed catalog (--with) " +
	"that includes a catalog directory or a --data layer: the bundle does not carry those files as captured in data/, " +
	"so the attestation would not describe the recipe data the bundle was built from; " +
	"remove --attest, or build the bundle from a single --data catalog, which is captured and copied into the bundle"

// errCtxKeyComponent is the structured-error context key carrying the
// component name in bundle value-override failures.
const errCtxKeyComponent = "component"

// DefaultBundler generates Helm per-component bundles from recipes.
//
// The per-component approach produces a directory per component, each with its
// own values.yaml, README, and optional manifests. A root deploy.sh orchestrates
// installation in order:
//
//	chmod +x deploy.sh
//	./deploy.sh
//
// DefaultBundler is safe for concurrent use by Make calls whose output
// directories do not overlap and that do not share an Attester. Neither
// directory may be the other or lie inside it. ComponentValues and
// EnabledOverride are safe for concurrent use.
type DefaultBundler struct {
	// Config provides bundler-specific configuration including value overrides.
	Config *config.Config

	// AllowLists defines which criteria values are permitted for bundle requests.
	// When set, the bundler validates that the recipe's criteria are within the allowed values.
	AllowLists *recipe.AllowLists

	// Attester signs bundle content. NoOpAttester is used when --attest is not set.
	Attester attestation.Attester

	// verifiedBinaryAttestation, when non-empty, is a pre-verified binary
	// attestation (Sigstore bundle bytes) supplied by the caller. It lets a
	// long-running server verify its in-image binary attestation ONCE at
	// startup and reuse it per bundle: New's fail-fast gate is satisfied
	// without a file next to the binary, and attestBundle embeds these bytes
	// directly instead of re-finding/re-verifying/re-reading. Empty (the CLI
	// default) preserves the discover-and-verify-per-run path exactly.
	verifiedBinaryAttestation []byte

	// chartPuller replaces the default chart puller of a split set; tests
	// set it to vendor charts without a registry.
	chartPuller localformat.ChartPuller

	// executable replaces os.Executable for attestation; tests set it to
	// place a binary and its attestation sidecar in a directory they own.
	executable func() (string, error)

	// verifyBinary replaces verifier.VerifyBinaryAttestationData; tests set it
	// to accept a sidecar without a signed fixture.
	verifyBinary func(ctx context.Context, data []byte, identityPattern string, digest []byte) (string, error)
}

func (b *DefaultBundler) executablePath() (string, error) {
	if b.executable != nil {
		return b.executable()
	}
	return os.Executable()
}

// bundleRun holds the state of one Make call.
type bundleRun struct {
	*DefaultBundler

	// warnings stores warning messages to be added to deployment notes.
	warnings []string

	// warningRecords is index-aligned with warnings and holds the code,
	// component and text for each one, before recordWarnings normalizes
	// them into what bundle-info.yaml records.
	warningRecords []bundleinfo.Warning

	// profileGated holds the references the selected profile's install gate
	// turned off. Deployers never see them, but recipe.yaml keeps them so a
	// reload can hold their absence to the selected value.
	profileGated []recipe.ComponentRef
}

// Option defines a functional option for configuring DefaultBundler.
type Option func(*DefaultBundler)

// validateConfig returns an error if cfg is invalid, or if its repository URL
// or OCI parent namespace carries a credential, which the deployers would write
// into the bundle. A URL that the chosen deployer ignores is checked too. The
// error never quotes the URL.
func validateConfig(cfg *config.Config) error {
	if err := cfg.Validate(); err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest,
			"invalid bundler configuration")
	}
	if repoURLCarriesCredential(cfg.RepoURL()) || strings.ContainsAny(cfg.OCIParentNamespace(), "?@") {
		return errors.New(errors.ErrCodeInvalidRequest,
			"the GitOps repository URL (repo) or OCI parent namespace has a \"?\", or an \"@\" that is not a "+
				"plain ssh login such as ssh://git@host/org/repo, so it is refused and not shown, "+
				"since it can carry a credential. "+
				"Remove the user name, password and query from the URL, and give the repository credential "+
				"to Argo CD, Flux or Fleet instead")
	}
	return nil
}

// repoURLCarriesCredential reports whether raw, the GitOps repository URL, can
// carry a credential. A login with no scheme also counts unless a ":" ends its
// host, as in git@host:org/repo, since git reads no other such form as ssh. A
// ":" inside the brackets of an IPv6 host does not end it.
func repoURLCarriesCredential(raw string) bool {
	if recipe.URLCarriesCredential(raw) {
		return true
	}
	login, rest, found := strings.Cut(raw, "@")
	host, _, _ := strings.Cut(rest, "/")
	afterBrackets := host[strings.LastIndex(host, "]")+1:]
	return found && !strings.Contains(login, "/") && !strings.Contains(afterBrackets, ":")
}

// WithConfig sets the bundler configuration.
// The config contains value overrides, node selectors, tolerations, etc.
func WithConfig(cfg *config.Config) Option {
	return func(db *DefaultBundler) {
		if cfg != nil {
			db.Config = cfg
		}
	}
}

// WithAttester sets the attestation provider for bundle signing.
func WithAttester(a attestation.Attester) Option {
	return func(db *DefaultBundler) {
		if a != nil {
			db.Attester = a
		}
	}
}

// WithAllowLists sets the criteria allowlists for the bundler.
// When configured, the bundler validates that recipe criteria are within allowed values.
func WithAllowLists(al *recipe.AllowLists) Option {
	return func(db *DefaultBundler) {
		db.AllowLists = al
	}
}

// WithVerifiedBinaryAttestation supplies a pre-verified binary attestation
// (Sigstore bundle bytes) to embed in attested bundles, bypassing the per-run
// FindBinaryAttestation + VerifyBinaryAttestation discovery. The caller is
// responsible for having verified these bytes (identity + binary-digest binding)
// before injecting them. Empty leaves the default discover-and-verify behavior.
func WithVerifiedBinaryAttestation(data []byte) Option {
	return func(db *DefaultBundler) {
		if len(data) > 0 {
			db.verifiedBinaryAttestation = append([]byte(nil), data...) // defensive copy
		}
	}
}

// New creates a new DefaultBundler with the given options.
//
// Example:
//
//	b, err := bundler.New(
//	    bundler.WithConfig(config.NewConfig(
//	        config.WithValueOverrides(overrides),
//	    )),
//	)
func New(opts ...Option) (*DefaultBundler, error) {
	db := &DefaultBundler{
		Config:   config.NewConfig(),
		Attester: attestation.NewNoOpAttester(),
	}

	for _, opt := range opts {
		opt(db)
	}
	if err := validateConfig(db.Config); err != nil {
		return nil, err
	}

	// Fail fast: if attestation is requested, verify that the binary attestation
	// file exists before any expensive work (OIDC auth, recipe resolution, bundle
	// generation). Binaries installed via "go install" or manual download won't
	// have the attestation file that is included in release archives.
	if db.Config.Attest() && len(db.verifiedBinaryAttestation) == 0 {
		binaryPath, err := os.Executable()
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal,
				"could not resolve executable path; remove --attest to skip", err)
		}
		if _, err := attestation.FindBinaryAttestation(binaryPath); err != nil {
			return nil, errors.New(errors.ErrCodeNotFound,
				fmt.Sprintf("binary attestation not found at %s\n\n"+
					"The --attest flag requires a binary installed using the install script, which\n"+
					"includes a cryptographic attestation from NVIDIA. Binaries installed via\n"+
					"\"go install\" or manual download do not include this file.\n\n"+
					"To fix:\n"+
					"  - Reinstall using the install script\n"+
					"  - Or remove --attest to generate bundles without attestation",
					binaryPath+attestation.AttestationFileSuffix))
		}
	}

	return db, nil
}

// NewWithConfig creates a new DefaultBundler with the given config.
// This is a convenience function equivalent to New(WithConfig(cfg)).
func NewWithConfig(cfg *config.Config) (*DefaultBundler, error) {
	return New(WithConfig(cfg))
}

// Make generates a deployment bundle from the given recipe.
// By default, generates a Helm per-component bundle. If deployer is set to "argocd",
// generates Argo CD Application manifests.
//
// Every deployer writes recipe.yaml at the bundle root: the resolved recipe the
// bundle was generated from. When a pinned version lands inside a manual or
// blocked transition record, it also writes upgrade.GuideFile there with the
// steps for the configured deployer, and points to it from README.md and the
// first deployment note.
//
// For Helm per-component output:
//   - README.md: Root deployment guide with ordered steps
//   - deploy.sh: Automation script (0755)
//   - NNN-<component>/values.yaml: Helm values per component
//   - NNN-<component>/install.sh: Component install/upgrade script
//   - checksums.txt: SHA256 checksums of generated files
//
// For Argo CD output:
//   - app-of-apps.yaml: Parent Argo CD Application
//   - NNN-<component>/application.yaml: Argo CD Application per component
//   - NNN-<component>/values.yaml: Values for each component
//   - README.md: Deployment instructions
//
// Returns a result.Output summarizing the generation results.
//
//nolint:funlen // linear gate sequence; every check must precede the first filesystem write.
func (b *DefaultBundler) Make(ctx context.Context, recipeResult *recipe.RecipeResult, dir string) (*result.Output, error) {
	start := time.Now()
	r := &bundleRun{DefaultBundler: b}

	// Validate input
	if recipeResult == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "recipe result cannot be nil")
	}

	if len(recipeResult.ComponentRefs) == 0 {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"recipe must contain at least one component reference")
	}

	// New initializes Config for every supported construction path. Fail
	// closed when a caller bypasses it with a zero-value or struct-literal
	// bundler instead of panicking on the first configuration lookup.
	if r.Config == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"bundler config is required; construct the bundler with New")
	}
	if err := validateConfig(r.Config); err != nil {
		return nil, err
	}
	if err := r.validateDeployerConfig(); err != nil {
		return nil, err
	}
	// A composition that includes a catalog directory (--with) copies none of
	// that catalog into data/, and a --data layer over a composition is not
	// captured, so the files rendered and the files copied may differ. Refuse
	// to sign either until compositions are captured and carried into the
	// bundle.
	if r.Config.Attest() && recipe.ComposesExternalCatalogs(recipeResult.DataProvider()) {
		return nil, errors.New(errors.ErrCodeInvalidRequest, attestComposedCatalogMessage)
	}

	// Reject incoherent component refs (e.g. a Helm ref that also carries a
	// Kustomize tag/path, which the deployers silently build as Kustomize)
	// before generating anything. DefaultBundler.Make is a public entry point
	// (docs/integrator/public-api.md) reachable without the CLI/server
	// validation boundaries, so it must apply the same coherence gate. Validate
	// a provider-preserving defensive copy — a struct copy keeps the bound
	// provider, and a fresh ComponentRefs slice keeps type back-fill/
	// canonicalization from mutating the caller's RecipeResult. See #1584.
	//
	// A recipe saved by an earlier release is bundled in the current
	// spellings, on a copy: the bundle then names nothing by an earlier
	// name, and the caller's recipe keeps the digest of its file.
	if err := recipeResult.RenamedManifestNamedTwice(); err != nil {
		return nil, err
	}
	recipeResult = recipeResult.InCurrentSpellings()
	validated := *recipeResult
	validated.ComponentRefs = append([]recipe.ComponentRef(nil), recipeResult.ComponentRefs...)
	if err := validated.PrepareAndValidateWithContext(ctx); err != nil {
		return nil, err
	}
	recipeResult = &validated
	profileBaseline := recipeResult
	r.profileGated = profileGatedRefs(profileBaseline)

	if err := r.enforceConfigurationOwnership(recipeResult); err != nil {
		return nil, err
	}

	// The PromQL scrape scope spans the platform, not the bundlers subset.
	recipeResult, platformRefs, err := r.filterAndValidateRecipe(ctx, recipeResult)
	if err != nil {
		return nil, err
	}
	if ownershipErr := r.enforcePromQLServerOwnership(recipeResult, platformRefs); ownershipErr != nil {
		return nil, ownershipErr
	}
	if ownershipErr := r.enforceNodewrightMonitorOwnership(recipeResult); ownershipErr != nil {
		return nil, ownershipErr
	}
	// Before values are extracted, so an operator on the wrong deployer
	// hears that first rather than a required-value hint to declare the
	// secret --dynamic, which that deployer would then refuse.
	if secretErr := r.rejectInstallTimeSecretsOutsideHelm(recipeResult.ComponentRefs, recipeResult.DataProvider()); secretErr != nil {
		return nil, secretErr
	}

	// Bundle-time override policy for GPU allocation-policy keys (#1327):
	// reject --dynamic declarations, warn on static overrides. Runs after
	// alias resolution against the recipe-bound registry, before values are
	// extracted, so REST/SDK callers get the same enforcement as the CLI.
	if policyErr := r.enforceAllocationPolicyOverrides(recipeResult.DataProvider()); policyErr != nil {
		return nil, policyErr
	}

	// The declared union lets the NVSentinel drain scope cover components this
	// bundle filters out.
	componentValues, err := r.extractComponentValues(ctx,
		recipeResult.WithDeclaredComponents(profileBaseline.ComponentRefs))
	if err != nil {
		if _, ok := stderrors.AsType[*errors.StructuredError](err); ok {
			return nil, err
		}
		return nil, errors.Wrap(errors.ErrCodeInternal,
			"failed to extract component values", err)
	}
	if validationErr := ValidateAccountingValues(recipeResult, componentValues); validationErr != nil {
		return nil, validationErr
	}
	dynamicValues, err := r.buildDynamicValuesMap(recipeResult.DataProvider())
	if err != nil {
		return nil, err
	}
	if dynamicErr := rejectDRAEvictionDynamicPaths(recipeResult, dynamicValues, r.Config.DRAEvictionNodeLabel()); dynamicErr != nil {
		return nil, dynamicErr
	}
	if dynamicErr := rejectFluxDynamicManifestOperator(ctx, recipeResult, r.Config.Deployer(), dynamicValues); dynamicErr != nil {
		return nil, dynamicErr
	}

	// Bundler-derived integration values that must reflect the final resolved
	// recipe state are applied AFTER extractComponentValues so global
	// scheduling and user overrides cannot make either cross-chart contract
	// drift. Every deployer sees the same final map.
	r.injectDRAChartVersionAnnotation(componentValues, recipeResult)
	if evictionErr := r.injectDRAEvictionLabel(componentValues, recipeResult); evictionErr != nil {
		return nil, evictionErr
	}
	if scopeErr := r.injectPromQLScrapeScope(recipeResult, platformRefs, componentValues); scopeErr != nil {
		return nil, scopeErr
	}
	if monitorErr := InjectNodewrightMonitorNamespace(recipeResult.DataProvider(), platformRefs, componentValues); monitorErr != nil {
		return nil, monitorErr
	}
	if r.omitsNodewrightMonitorForHelmOp() && hasNodewrightMonitor(recipeResult) {
		if warnErr := r.warnNodewrightMonitorOmission(ctx, recipeResult, componentValues); warnErr != nil {
			return nil, warnErr
		}
	}
	if nicErr := r.checkNFDNICLabelMismatch(recipeResult, componentValues, dynamicValues); nicErr != nil {
		return nil, nicErr
	}
	r.warnNRIManagementAllowlist(recipeResult, componentValues)

	if warningErr := r.warnMissingStorageClassForPVCs(ctx, recipeResult, componentValues); warningErr != nil {
		return nil, warningErr
	}

	if exposureErr := r.resolveAgentgatewayExposure(componentValues); exposureErr != nil {
		return nil, exposureErr
	}
	// A value override can still spell the tuning accelerator the earlier
	// way. Bring it to the current value before the locks compare it.
	for component, values := range componentValues {
		if notice, earlier := recipe.CanonicalTunedAccelerator(component, values); earlier {
			warnDeprecated(notice)
		}
	}

	if artifactErr := profileBaseline.ValidateArtifactLock(ctx, recipeResult.ComponentRefs, componentValues, dynamicValues); artifactErr != nil {
		return nil, artifactErr
	}
	if lockErr := profileBaseline.ValidateProfileLock(
		ctx, recipeResult.ComponentRefs, componentValues, dynamicValues,
	); lockErr != nil {
		return nil, lockErr
	}
	// After the locks: they compare against what the recipe and its profile
	// declare, which is the AICR value, not the one deployed.
	ResolveNodewrightTunedAccelerator(componentValues)
	// After every value change: required NicClusterPolicy gates are decided
	// from these values when the deployer is built, including --set overlays.

	// Run component-specific validations against the SAME resolved values
	// this bundle emits. componentValues (extractComponentValues plus the
	// bundler-derived mutations above) is what the deployers render;
	// pinning it via WithResolvedValues makes the gates read-once coherent
	// with the artifact (issue #1873 item A — Client.BundleComponents has
	// pinned since then; this path re-read through the DataProvider, so a
	// LayeredDataProvider re-reading external --data files between
	// extraction and validation could let a gate validate values the
	// bundle does not contain).
	// profileBaseline still carries the PRE-filter component union, so
	// cross-component gates keep their evidence: a subset bundle (e.g.
	// bundlers=nvsentinel) must not skip the NVSentinel gates just
	// because the gpu-operator ref they key on was filtered out of the
	// OUTPUT — the declaration still describes the platform.
	if validationErr := r.runComponentValidations(ctx,
		recipeResult.WithResolvedValues(componentValues).
			WithDeclaredComponents(profileBaseline.ComponentRefs)); validationErr != nil {
		return nil, componentValidationError(validationErr)
	}

	upgradeNotes, upgradeNotice, err := r.selectUpgradeNotes(ctx, recipeResult)
	if err != nil {
		return nil, err
	}

	if catalogErr := RefuseCatalogCredentials(ctx, recipeResult.DataProvider()); catalogErr != nil {
		return nil, catalogErr
	}

	// A class-partitioned set (ADR-018) branches here: every gate above ran
	// once on the complete component set, and the partition is rendered
	// into private staging and published atomically.
	if r.Config.Split() {
		return r.makeSplit(ctx, profileBaseline.ComponentRefs, recipeResult, componentValues, dir, upgradeNotes, start)
	}

	// No filesystem output is created until the final candidate has passed the
	// profile state and mutability invariant above.
	if dir == "" {
		dir = "."
	}
	// The result reports dir as written, as its OutputDir and in deployment steps.
	dir = filepath.Clean(dir)
	// After component validations, so a bundle that ships gpu-operator hears
	// CheckDriverOwnershipCoherence's dynamic-path verdict first. Checked
	// against dir, because Generate sees only the fresh stage.
	if r.Config.Deployer() == config.DeployerArgoCDHelm {
		if ownershipErr := argocdhelm.ValidateDriverOwnership(
			ctx, recipeResult, dynamicValues, r.Config.VendorCharts(), dir,
		); ownershipErr != nil {
			return nil, ownershipErr
		}
	}
	stage, err := stageBundle(ctx, dir)
	if err != nil {
		return nil, err
	}
	defer stage.discard()

	// Copy external data files before deployer construction so the file list
	// is available for both the deployer (checksum tracking) and post-generation
	// attestation. This is a no-op when --data is not set.
	dataFiles, err := r.copyDataFiles(ctx, stage.path, recipeResult.DataProvider())
	if err != nil {
		if _, ok := stderrors.AsType[*errors.StructuredError](err); ok {
			return nil, err
		}
		return nil, errors.Wrap(errors.ErrCodeInternal,
			"failed to copy external data files", err)
	}

	// Build the deployer and run it
	d, err := r.buildDeployer(ctx, recipeResult, componentValues, dataFiles, upgradeNotice)
	if err != nil {
		return nil, err
	}
	out, inventory, err := r.runDeployer(ctx, d, recipeResult, stage, dataFiles, upgradeNotes, start)
	if err != nil {
		return nil, err
	}
	if pubErr := stage.publish(ctx, inventory); pubErr != nil {
		return nil, pubErr
	}
	return out, nil
}

// bundleStagePrefix names the private directory a single bundle is built in.
const bundleStagePrefix = ".aicr-stage-"

// staleOutputFiles are top-level files of an earlier bundle that publishing
// removes even when the new bundle does not write them.
var staleOutputFiles = []string{localformat.ProvenanceFileName, "undeploy.sh"}

// staleOutputDirs are top-level directories of an earlier bundle that
// publishing removes when they are empty.
var staleOutputDirs = []string{"static", "sizing", "sources"}

// bundleStage is the private directory a single bundle is built in. When dir
// is absent the stage sits beside it and one rename publishes it. When dir
// exists the stage sits inside it, so publishing renames within one
// filesystem and dir itself, which may be the working directory, stays put.
type bundleStage struct {
	dir     string
	path    string
	inPlace bool
}

// stageBundle creates the private directory a bundle for dir is built in.
func stageBundle(ctx context.Context, dir string) (*bundleStage, error) {
	s := &bundleStage{dir: dir}
	parent := filepath.Join(dir, "..")
	info, err := os.Lstat(dir)
	switch {
	case stderrors.Is(err, os.ErrNotExist):
		if mkErr := os.MkdirAll(parent, 0755); mkErr != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal, "failed to create output parent directory", mkErr)
		}
	case err != nil:
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("failed to inspect output directory %s", dir), err)
	case info.Mode()&os.ModeSymlink != 0 || !info.IsDir() && !info.Mode().IsRegular():
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("output path %s is a symlink or special object, not a directory", dir))
	case !info.IsDir():
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("output path %s is not a directory", dir))
	default:
		if rootErr := checksum.ValidateOutputRoot(ctx, dir); rootErr != nil {
			return nil, rootErr
		}
		s.inPlace = true
		parent = dir
	}

	// os.Mkdir applies the umask, which os.MkdirTemp's fixed 0700 does not, and
	// the stage becomes the bundle root when dir is absent.
	stage := filepath.Join(parent, bundleStagePrefix+rand.Text())
	if err := os.Mkdir(stage, 0755); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to create bundle staging directory", err)
	}
	s.path = stage
	return s, nil
}

// publish puts the staged bundle at dir. A non-nil inventory, the stage's
// verified checksum inventory, requires an existing dir to hold only an
// earlier bundle, so the published tree is exactly what checksums.txt lists.
func (s *bundleStage) publish(ctx context.Context, inventory *checksum.Inventory) error {
	if s.inPlace {
		return s.publishInPlace(ctx, inventory)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return errors.WrapCtxErr(ctxErr, errors.ErrCodeTimeout, "bundle publish canceled")
	}
	if err := renameNoReplace(s.path, s.dir); err != nil {
		code := errors.ErrCodeInternal
		if destinationTaken(err) {
			code = errors.ErrCodeConflict
		}
		return errors.Wrap(code, fmt.Sprintf("failed to publish bundle to %s", s.dir), err)
	}
	s.path = ""
	return nil
}

// publishInPlace replaces the earlier bundle in dir with the staged one. It
// removes each entry of dir that the stage also holds or that is stale
// output, then moves the stage's entries in. Any other entry survives, unless
// inventory is set. Then an entry made up only of earlierBundle files is
// removed too, and any other entry fails publishing before dir changes.
// Without inventory, it also removes the checksums.txt and attestation files
// of an earlier bundle that earlierBundle recognizes, which would vouch for
// content the new bundle replaced.
func (s *bundleStage) publishInPlace(ctx context.Context, inventory *checksum.Inventory) error {
	staged, err := os.ReadDir(s.path)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to read bundle staging directory", err)
	}
	names := make([]string, len(staged))
	for i, e := range staged {
		names[i] = e.Name()
	}
	var earlier, signing bundlePaths
	if inventory != nil {
		var checkErr error
		if earlier, checkErr = s.requireReplaceable(ctx, inventory.RelativeFiles()); checkErr != nil {
			return checkErr
		}
	} else {
		// Read before the removals below, which can take bundle-info.yaml.
		var signErr error
		if signing, signErr = earlierBundle(ctx, s.dir); signErr != nil {
			return signErr
		}
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf("failed to read output directory %s", s.dir), err)
	}

	stageName := filepath.Base(s.path)
	var replaced []string
	for _, e := range entries {
		name := e.Name()
		if name == stageName {
			continue
		}
		stale, staleErr := isStaleOutput(s.dir, e)
		if staleErr != nil {
			return staleErr
		}
		if stale || slices.Contains(names, name) || earlier.has(name, e.IsDir()) {
			replaced = append(replaced, name)
		}
	}

	if ctxErr := ctx.Err(); ctxErr != nil {
		return errors.WrapCtxErr(ctxErr, errors.ErrCodeTimeout, "bundle publish canceled")
	}
	for _, name := range replaced {
		if rmErr := os.RemoveAll(filepath.Join(s.dir, name)); rmErr != nil {
			return errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf(
				"failed to remove %s from %s, leaving the bundle in %s", name, s.dir, s.keep()), rmErr)
		}
	}
	if inventory == nil {
		if rmErr := removeSigningFiles(s.dir, signing); rmErr != nil {
			return errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf(
				"failed to remove the earlier bundle's checksums and attestation from %s, leaving the bundle in %s",
				s.dir, s.keep()), rmErr)
		}
	}
	for _, name := range names {
		if mvErr := renameNoReplace(filepath.Join(s.path, name), filepath.Join(s.dir, name)); mvErr != nil {
			return errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf(
				"failed to move %s into %s, leaving the rest of the bundle in %s", name, s.dir, s.keep()), mvErr)
		}
	}
	return nil
}

// requireReplaceable returns ErrCodeInvalidRequest unless publishing may
// replace every entry of the existing dir, because it is stale output, part
// of the earlier bundle in dir, or one of files, the slash-separated files the
// new bundle writes. It returns the earlier bundle's files.
func (s *bundleStage) requireReplaceable(ctx context.Context, files []string) (bundlePaths, error) {
	earlier, err := earlierBundle(ctx, s.dir)
	if err != nil {
		return bundlePaths{}, err
	}
	owned := newBundlePaths()
	for _, rel := range files {
		owned.add(rel)
	}
	for rel := range earlier.files {
		owned.add(rel)
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return bundlePaths{}, errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf("failed to read output directory %s", s.dir), err)
	}
	skipped := []string{filepath.Base(s.path)}
	for _, e := range entries {
		stale, staleErr := isStaleOutput(s.dir, e)
		if staleErr != nil {
			return bundlePaths{}, staleErr
		}
		if stale {
			skipped = append(skipped, e.Name())
		}
	}
	if err := requireBundleOutput(ctx, s.dir, owned, skipped); err != nil {
		return bundlePaths{}, err
	}
	return earlier, nil
}

// removeSigningFiles removes the regular files among dir's checksums.txt and
// attestation files that earlier, from earlierBundle, holds. When earlier
// holds attestation files, it then removes the attestation directory if that
// leaves it empty. Other files in the attestation directory are kept.
func removeSigningFiles(dir string, earlier bundlePaths) error {
	for _, rel := range append([]string{checksum.ChecksumFileName}, attestation.BundleMetadataPaths()...) {
		if !earlier.files[rel] {
			continue
		}
		p := filepath.Join(dir, filepath.FromSlash(rel))
		info, err := os.Lstat(p)
		if stderrors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf("failed to inspect %s", p), err)
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err := os.Remove(p); err != nil {
			return errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf("failed to remove %s", p), err)
		}
	}
	if !earlier.dirs[attestation.AttestationDir] {
		return nil
	}
	attestDir := filepath.Join(dir, attestation.AttestationDir)
	info, err := os.Lstat(attestDir)
	switch {
	case stderrors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		return errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf("failed to inspect %s", attestDir), err)
	case !info.IsDir():
		return nil
	}
	sub, err := os.ReadDir(attestDir)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf("failed to read %s", attestDir), err)
	}
	if len(sub) > 0 {
		return nil
	}
	if err := os.Remove(attestDir); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf("failed to remove %s", attestDir), err)
	}
	return nil
}

// keep stops discard from removing the stage and returns its path.
func (s *bundleStage) keep() string {
	kept := s.path
	s.path = ""
	return kept
}

// isStaleOutput reports whether e, a top-level entry of dir, is output an
// earlier bundle left that publishing removes even when the new bundle has
// no entry of that name.
func isStaleOutput(dir string, e fs.DirEntry) (bool, error) {
	name := e.Name()
	switch {
	case e.Type().IsRegular():
		return slices.Contains(staleOutputFiles, name), nil
	case !e.IsDir():
		return false, nil
	case localformat.IsFolderName(name):
		return true, nil
	case slices.Contains(staleOutputDirs, name):
		sub, err := os.ReadDir(filepath.Join(dir, name))
		if err != nil {
			return false, errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf("failed to read %s", filepath.Join(dir, name)), err)
		}
		return len(sub) == 0, nil
	default:
		return false, nil
	}
}

// bundlePaths is a set of slash-separated bundle files and the directories
// above them.
type bundlePaths struct {
	files map[string]bool
	dirs  map[string]bool
}

func newBundlePaths() bundlePaths {
	return bundlePaths{files: make(map[string]bool), dirs: make(map[string]bool)}
}

func (p bundlePaths) add(rel string) {
	p.files[rel] = true
	for d := path.Dir(rel); d != "."; d = path.Dir(d) {
		p.dirs[d] = true
	}
}

func (p bundlePaths) has(rel string, isDir bool) bool {
	if isDir {
		return p.dirs[rel]
	}
	return p.files[rel]
}

// earlierBundle returns the files in dir that the bundle described by its
// checksums.txt wrote and that still match their digests, along with
// checksums.txt and that bundle's attestation files. It is empty unless dir
// holds a regular checksums.txt that parses and lists a matching
// bundle-info.yaml, because sha256sum writes a manifest in the same format.
func earlierBundle(ctx context.Context, dir string) (bundlePaths, error) {
	p := newBundlePaths()
	manifestPath := filepath.Join(dir, checksum.ChecksumFileName)
	info, err := os.Lstat(manifestPath)
	if stderrors.Is(err, os.ErrNotExist) {
		return p, nil
	}
	if err != nil {
		return p, errors.Wrap(errors.ErrCodeInternal, "failed to inspect the earlier bundle's checksums", err)
	}
	if !info.Mode().IsRegular() {
		return p, nil
	}
	f, err := os.Open(manifestPath)
	if err != nil {
		return p, errors.Wrap(errors.ErrCodeInternal, "failed to open the earlier bundle's checksums", err)
	}
	data, err := io.ReadAll(io.LimitReader(f, defaults.MaxChecksumFileBytes+1))
	_ = f.Close()
	if err != nil {
		return p, errors.Wrap(errors.ErrCodeInternal, "failed to read the earlier bundle's checksums", err)
	}
	if int64(len(data)) > defaults.MaxChecksumFileBytes {
		return p, nil
	}
	opts := checksum.InventoryOptions{AllowedMetadataPaths: attestation.BundleMetadataPaths()}
	manifest, err := checksum.ParseManifest(ctx, data, opts)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return p, errors.WrapCtxErr(ctxErr, errors.ErrCodeTimeout, "bundle publish canceled")
	}
	if err != nil {
		return p, nil
	}
	for _, entry := range manifest.Entries() {
		file := filepath.Join(dir, filepath.FromSlash(entry.Path))
		if info, statErr := os.Lstat(file); statErr != nil || !info.Mode().IsRegular() {
			continue
		}
		digest, digestErr := checksum.SHA256RawContext(ctx, file)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return p, errors.WrapCtxErr(ctxErr, errors.ErrCodeTimeout, "bundle publish canceled")
		}
		if digestErr == nil && hex.EncodeToString(digest) == entry.Digest {
			p.add(entry.Path)
		}
	}
	if !p.files[bundleinfo.FileName] {
		return newBundlePaths(), nil
	}
	p.add(checksum.ChecksumFileName)
	for _, rel := range opts.AllowedMetadataPaths {
		if info, statErr := os.Lstat(filepath.Join(dir, filepath.FromSlash(rel))); statErr == nil && info.Mode().IsRegular() {
			p.add(rel)
		}
	}
	return p, nil
}

// requireBundleOutput returns ErrCodeInvalidRequest unless every entry of
// dir, other than the skipped top-level names, is a file or directory of
// owned.
func requireBundleOutput(ctx context.Context, dir string, owned bundlePaths, skipped []string) error {
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return errors.Wrap(errors.ErrCodeInvalidRequest, "failed to inspect output directory entry", walkErr)
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.WrapCtxErr(ctxErr, errors.ErrCodeTimeout, "bundle publish canceled")
		}
		if p == dir {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return errors.Wrap(errors.ErrCodeInternal, "failed to resolve output directory entry path", err)
		}
		rel = filepath.ToSlash(rel)
		if slices.Contains(skipped, rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if owned.has(rel, d.IsDir()) {
			return nil
		}
		return unexpectedOutput(dir, rel, d.IsDir())
	})
}

// unexpectedOutput returns the ErrCodeInvalidRequest error for rel, an entry
// of dir that is not part of the bundle.
func unexpectedOutput(dir, rel string, isDir bool) error {
	kind := "file"
	if isDir {
		kind = "directory"
	}
	return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
		"output directory %s holds an unexpected %s that is not part of the bundle: %q, "+
			"remove it or bundle into another directory", dir, kind, rel))
}

// discard removes the stage, unless publishing renamed it to dir.
func (s *bundleStage) discard() {
	if s.path == "" {
		return
	}
	if err := os.RemoveAll(s.path); err != nil {
		slog.Warn("failed to remove bundle staging directory", "path", s.path, "error", err)
	}
}

// publishedPath maps a path under stage to the same path under dir, keeping
// it absolute when it was absolute. Paths outside stage are returned as is.
func publishedPath(stage, dir, p string) string {
	base, target := stage, dir
	if filepath.IsAbs(p) {
		absStage, err := filepath.Abs(stage)
		if err != nil {
			return p
		}
		absDir, err := filepath.Abs(dir)
		if err != nil {
			return p
		}
		base, target = absStage, absDir
	}
	rel, err := filepath.Rel(base, p)
	if err != nil || !filepath.IsLocal(rel) && rel != "." {
		return p
	}
	return filepath.Join(target, rel)
}

// publishedText rewrites stage to dir in deployer-reported steps and notes.
func publishedText(stage, dir string, lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = strings.ReplaceAll(l, stage, dir)
	}
	return out
}

// ValidateAccountingValues verifies that resolved component values preserve
// the ownership contract selected by configuration.slurm.accounting.mode.
// Bundle producers must call it after all enabled component values are
// resolved and before emitting deployable output.
func ValidateAccountingValues(result *recipe.RecipeResult, values map[string]map[string]any) error {
	mode, present := result.AccountingMode()
	if !present {
		return nil
	}
	slurmValues, ok := values["slinky-slurm"]
	if mode == recipe.AccountingModeDisabled {
		if ok {
			return requireAccountingValue(slurmValues, "accounting.enabled", false)
		}
		return nil
	}
	if !ok {
		return errors.New(errors.ErrCodeInvalidRequest,
			"selected accounting mode requires slinky-slurm in the deployable component inventory")
	}
	if err := requireAccountingValue(slurmValues, "accounting.enabled", true); err != nil {
		return err
	}

	requiredStrings := []string{
		"accounting.storageConfig.host",
		"accounting.storageConfig.database",
		"accounting.storageConfig.username",
		"accounting.storageConfig.passwordKeyRef.name",
		"accounting.storageConfig.passwordKeyRef.key",
	}
	for _, valuePath := range requiredStrings {
		value, found := valuepath.Get(slurmValues, valuePath)
		text, isString := value.(string)
		if !found || !isString || strings.TrimSpace(text) == "" {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("accounting mode %s requires non-empty string %s", mode, valuePath))
		}
	}
	port, found := valuepath.Get(slurmValues, "accounting.storageConfig.port")
	if !found || !validAccountingPort(port) {
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("accounting mode %s requires accounting.storageConfig.port to be an integer from 1 to 65535", mode))
	}

	if mode != recipe.AccountingModeAICRProvided {
		return nil
	}
	for valuePath, expected := range slurmAICRProvidedContract() {
		if err := requireAccountingValue(slurmValues, valuePath, expected); err != nil {
			return err
		}
	}

	mariaDBValues, ok := values["slurm-accounting-mariadb"]
	if !ok {
		return errors.New(errors.ErrCodeInvalidRequest,
			"AICR-provided accounting requires slurm-accounting-mariadb in the deployable component inventory")
	}
	for valuePath, expected := range mariaDBAICRProvidedContract() {
		if err := requireAccountingValue(mariaDBValues, valuePath, expected); err != nil {
			return err
		}
	}
	return nil
}

func slurmAICRProvidedContract() map[string]any {
	return map[string]any{
		"accounting.storageConfig.host":                "mariadb",
		"accounting.storageConfig.port":                3306,
		"accounting.storageConfig.database":            "slurm_acct_db",
		"accounting.storageConfig.username":            accountingDatabaseUsername,
		"accounting.storageConfig.passwordKeyRef.name": "mariadb-password",
		"accounting.storageConfig.passwordKeyRef.key":  "password",
	}
}

func mariaDBAICRProvidedContract() map[string]any {
	return map[string]any{ //nolint:gosec // values are Secret object/key identifiers, not credentials
		"fullnameOverride":                          "mariadb",
		"namespaceOverride":                         "slurm",
		"mariadb.rootPasswordSecretKeyRef.name":     "mariadb-root-password",
		"mariadb.rootPasswordSecretKeyRef.key":      "root",
		"mariadb.rootPasswordSecretKeyRef.generate": true,
		"mariadb.username":                          accountingDatabaseUsername,
		"mariadb.database":                          "slurm_acct_db",
		"mariadb.passwordSecretKeyRef.name":         "mariadb-password",
		"mariadb.passwordSecretKeyRef.key":          "password",
		"mariadb.passwordSecretKeyRef.generate":     true,
		"mariadb.cleanupPolicy":                     "Skip",
		"users":                                     []any{},
		"databases":                                 []any{},
		"grants":                                    []any{},
	}
}

func validAccountingPort(value any) bool {
	switch port := value.(type) {
	case int:
		return port >= 1 && port <= 65535
	case int32:
		return port >= 1 && port <= 65535
	case int64:
		return port >= 1 && port <= 65535
	case float64:
		return port >= 1 && port <= 65535 && float64(int64(port)) == port
	default:
		return false
	}
}

func requireAccountingValue(values map[string]any, valuePath string, expected any) error {
	actual, found := valuepath.Get(values, valuePath)
	if !found || !accountingValuesEqual(actual, expected) {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"accounting-owned value %s must be %v for the selected mode (got %v)",
			valuePath, expected, actual))
	}
	return nil
}

func accountingValuesEqual(actual, expected any) bool {
	switch value := expected.(type) {
	case bool:
		actualBool, ok := actual.(bool)
		return ok && actualBool == value
	case string:
		actualString, ok := actual.(string)
		return ok && actualString == value
	case int:
		switch actualNumber := actual.(type) {
		case int:
			return actualNumber == value
		case int32:
			return int64(actualNumber) == int64(value)
		case int64:
			return actualNumber == int64(value)
		case float64:
			return actualNumber == float64(value)
		default:
			return false
		}
	default:
		return reflect.DeepEqual(actual, expected)
	}
}

// enforceConfigurationOwnership checks typed ownership before filtering, so
// removing a component cannot hide a protected path.
func (r *bundleRun) enforceConfigurationOwnership(result *recipe.RecipeResult) error {
	if err := r.enforceAccountingOwnership(result); err != nil {
		return err
	}
	return r.enforceGKETCPXOOwnership(result)
}

// enforceAccountingOwnership prevents bundle-time inputs from becoming a
// second representation of the typed ownership mode recorded in the recipe.
// It runs before component filtering so a required component cannot disappear
// before the check observes it.
func (r *bundleRun) enforceAccountingOwnership(result *recipe.RecipeResult) error {
	mode, present := result.AccountingMode()
	if r.Config == nil {
		return nil
	}
	if !present {
		return r.warnLegacyAccountingOverride(result.DataProvider())
	}

	if err := r.enforceOwnedPaths(result, recipe.AccountingOwnership(mode)); err != nil {
		return err
	}

	if requested := r.Config.Bundlers(); len(requested) > 0 {
		if mode == recipe.AccountingModeDisabled {
			return nil
		}
		required := map[string]struct{}{"slinky-slurm": {}}
		if mode == recipe.AccountingModeAICRProvided {
			required["mariadb-operator-crds"] = struct{}{}
			required["mariadb-operator"] = struct{}{}
			required["slurm-accounting-mariadb"] = struct{}{}
		}
		selected := make(map[string]struct{}, len(requested))
		for _, name := range requested {
			selected[name] = struct{}{}
		}
		for name := range required {
			if _, ok := selected[name]; !ok {
				return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
					"bundlers filter cannot omit accounting-required component %q for mode %s",
					name, mode))
			}
		}
	}

	return nil
}

// enforceOwnedPaths rejects bundle-time override channels (--set,
// --set-json/--set-file, --dynamic) that intersect an ownership domain's
// component paths. Alias resolution is load-bearing: each canonical
// component expands through the registry's ValueOverrideKeys before
// matching, so kubeflow-trainer is matched under both `kubeflowtrainer` and
// `trainer` — a check keyed only on the canonical name would let
// `--set trainer:...` straight through.
func (b *DefaultBundler) enforceOwnedPaths(result *recipe.RecipeResult, domain recipe.OwnershipDomain) error {
	protected := domain.Paths

	aliases := make(map[string]string)
	registry, err := recipe.GetComponentRegistryFor(result.DataProvider())
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			"failed to load component registry for ownership validation")
	}
	for canonical := range protected {
		aliases[canonical] = canonical
		if componentConfig := registry.Get(canonical); componentConfig != nil {
			for _, alias := range componentConfig.ValueOverrideKeys {
				aliases[alias] = canonical
			}
		}
	}

	checkPath := func(componentName, valuePath, source string) error {
		canonical, ok := aliases[componentName]
		if !ok {
			return nil
		}
		for _, ownedPath := range protected[canonical] {
			if recipe.PathsIntersect(valuePath, ownedPath) {
				return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
					"%s cannot override %s:%s: the path is owned by %s",
					source, componentName, valuePath, domain.Name))
			}
		}
		return nil
	}

	for componentName, paths := range b.Config.ValueOverrides() {
		for valuePath := range paths {
			if err := checkPath(componentName, valuePath, "--set"); err != nil {
				return err
			}
		}
	}
	for componentName, paths := range b.Config.ValueOverridesTyped() {
		for valuePath := range paths {
			if err := checkPath(componentName, valuePath, "--set-json/--set-file"); err != nil {
				return err
			}
		}
	}
	for componentName, paths := range b.Config.DynamicValues() {
		for _, valuePath := range paths {
			if err := checkPath(componentName, valuePath, "--dynamic"); err != nil {
				return err
			}
		}
	}
	return nil
}

// enforceGKETCPXOOwnership applies the recipe-recorded TCPXO interface
// mapping's ownership to bundle-time inputs. Two deliberate divergences from
// the accounting precedent:
//
// The not-present branch fails closed instead of warning:
// warnLegacyAccountingOverride warns because a legacy Slurm recipe plus a
// bundle-time accounting.enabled override still means something; a recipe
// that ships torch-distributed-tcpxo without the recorded mapping cannot
// render a usable runtime at all, so there is nothing to tolerate. Do not
// "align" this branch with the accounting warning.
//
// The fail-closed runs before the bundler-config nil check. The values-only
// SDK path (BundleComponents) never reaches this function — its fail-closed
// comes from CheckGKETCPXOInterfacesCoherence via runComponentValidations —
// and Make rejects a nil config before this point, so the ordering is
// defense-in-depth against future callers, not a live path. There is no
// bundlers-filter clause — the accounting one protects required database
// components from being filtered out, while this mapping is data on a
// component the recipe already requires.
func (b *DefaultBundler) enforceGKETCPXOOwnership(result *recipe.RecipeResult) error {
	if !result.ShipsGKETCPXORuntime() {
		return nil
	}
	if _, present := result.GKETCPXOInterfaces(); !present {
		return errors.New(errors.ErrCodeInvalidRequest,
			"recipe ships the torch-distributed-tcpxo ClusterTrainingRuntime but records no "+
				"configuration.gke.tcpxoInterfaces mapping; regenerate the recipe with "+
				"--gke-tcpxo-interfaces eth1=<network>,...,eth8=<network>")
	}
	if b.Config == nil {
		return nil
	}
	return b.enforceOwnedPaths(result, recipe.GKETCPXOOwnership())
}

func (r *bundleRun) warnLegacyAccountingOverride(provider recipe.DataProvider) error {
	const accountingEnabledPath = "accounting.enabled"
	_, scalarPresent := r.getValueOverridesForComponent(
		"slinky-slurm", provider)[accountingEnabledPath]
	_, typedPresent := r.getTypedValueOverridesForComponent(
		"slinky-slurm", provider)[accountingEnabledPath]
	dynamicValues, err := r.buildDynamicValuesMap(provider)
	if err != nil {
		return err
	}
	dynamicPresent := slices.Contains(dynamicValues["slinky-slurm"], accountingEnabledPath)
	if scalarPresent || typedPresent || dynamicPresent {
		warning := "deprecated: bundle-time slinky-slurm:accounting.enabled on a legacy recipe " +
			"selects only customer-managed accounting and is not recorded in recipe evidence; " +
			"regenerate the Slurm recipe with --slurm-accounting-mode customer-managed"
		slog.Warn(warning)
		r.appendWarning(warnSlurmAccountingOverrideDeprecated, slinkySlurmComponentName, warning)
	}
	return nil
}

// upgradeGuidanceUnavailableWarning returns the record and console text of the
// warning for unreadable transition records. Only the console carries err,
// whose text can differ between runs with the same inputs.
func upgradeGuidanceUnavailableWarning(err error) (recordMessage, consoleMessage string) {
	recordMessage = "upgrade guidance was not added to this bundle; run aicr upgrade-check " +
		"to review upgrade steps. A transition record could not be read"
	return recordMessage, fmt.Sprintf("%s: %v", recordMessage, err)
}

// selectUpgradeNotes loads the recipe-bound transition records, selects the
// guidance for the versions this bundle pins, and renders the README notice
// for it, which is empty when nothing qualifies.
//
// Bundling renders records and never fails on them: checking records is the
// job of aicr upgrade-check and make lint, and a --data pin override outside a
// record's coverage is the user's deliberate choice. A record that cannot be
// read drops all guidance with a warning; one that loads but is ill-formed
// renders what it can, since BundleNotes leaves unparseable ranges inert.
func (r *bundleRun) selectUpgradeNotes(ctx context.Context, rr *recipe.RecipeResult) ([]upgrade.BundleNote, string, error) {
	set, _, err := recipe.LoadUpgradeRecords(ctx, rr.DataProvider())
	if err != nil {
		// Cancellation is the caller stopping the bundle, not a record fault.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, "", errors.Wrap(errors.ErrCodeTimeout, "context cancelled during upgrade record loading", ctxErr)
		}
		recordMsg, warning := upgradeGuidanceUnavailableWarning(err)
		slog.Warn(warning)
		r.appendWarningText(warnUpgradeGuidanceUnavailable, "", recordMsg, warning)
		return nil, "", nil
	}
	refs := deployer.SortComponentRefsByDeploymentOrder(rr.ComponentRefs, rr.DeploymentOrder)
	pins := make([]upgrade.BundlePin, 0, len(refs))
	for _, ref := range refs {
		v := ref.Version
		if v == "" {
			v = ref.Tag
		}
		pins = append(pins, upgrade.BundlePin{Component: ref.Name, Version: v})
	}
	notes := upgrade.BundleNotes(set, pins)
	if len(notes) == 0 {
		return nil, "", nil
	}
	var sb strings.Builder
	if err := upgrade.WriteNotice(&sb, notes, string(r.Config.Deployer())); err != nil {
		return nil, "", err
	}
	return notes, sb.String(), nil
}

// buildDeployer constructs the appropriate deployer.Deployer based on config.
// It handles deployer-specific pre-flight validation and data collection.
//
//nolint:funlen // one generator literal per deployer; splitting them scatters the shared field wiring.
func (b *DefaultBundler) buildDeployer(ctx context.Context, recipeResult *recipe.RecipeResult, componentValues map[string]map[string]any, dataFiles []string, upgradeNotice string) (deployer.Deployer, error) {
	dynamicValues, err := b.buildDynamicValuesMap(recipeResult.DataProvider())
	if err != nil {
		return nil, err
	}

	slog.Debug("generating bundle",
		"deployer", b.Config.Deployer(),
		"component_count", len(recipeResult.ComponentRefs),
		"dynamic_components", len(dynamicValues),
	)

	if err = b.validateDeployerConfig(); err != nil {
		return nil, err
	}

	argoOpts, err := b.argoDeployerOptions()
	if err != nil {
		return nil, err
	}

	switch b.Config.Deployer() {
	case config.DeployerArgoCDHelm:
		// --repo is meaningful for --deployer argocd (baked into child
		// Application sources) but a no-op here: the argocd-helm bundle
		// is URL-portable and the publish location is supplied at
		// install time through Helm's `--set repoURL=...`. Warn loudly so
		// users don't think their flag value is taking effect.
		if b.Config.RepoURL() != "" {
			slog.Warn("--repo is ignored with --deployer argocd-helm; supply the URL at install time through Helm's `--set repoURL=...`",
				"repo", b.Config.RepoURL())
		}
		componentPreManifests, err := b.collectComponentPreManifests(ctx, recipeResult)
		if err != nil {
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				"failed to collect component pre-manifests")
		}
		componentPostManifests, err := b.collectComponentManifests(ctx, recipeResult)
		if err != nil {
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				"failed to collect component post-manifests")
		}
		componentReadiness, err := b.collectComponentReadiness(ctx, recipeResult, componentValues, dynamicValues)
		if err != nil {
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				"failed to collect component readiness gates")
		}
		sizingRows, err := b.installSizing(ctx, recipeResult, componentValues)
		if err != nil {
			return nil, err
		}
		return &argocdhelm.Generator{
			RecipeResult:           recipeResult,
			ComponentValues:        componentValues,
			Version:                b.Config.Version(),
			RepoURL:                b.Config.RepoURL(),
			TargetRevision:         b.Config.TargetRevision(),
			IncludeChecksums:       false,
			DynamicValues:          dynamicValues,
			DataFiles:              dataFiles,
			ComponentPreManifests:  componentPreManifests,
			ComponentPostManifests: componentPostManifests,
			ComponentReadiness:     componentReadiness,
			SizingRows:             sizingRows,
			SizingNodeCount:        b.Config.SizingNodeCount(),
			VendorCharts:           b.Config.VendorCharts(),
			UpgradeNotice:          upgradeNotice,
			Serial:                 b.Config.Serial(),
			ChartName:              b.Config.BundleChartName(),
			BundleChartVersion:     b.Config.BundleChartVersion(),
			AppName:                b.Config.AppName(),
			OCIParentNamespace:     b.Config.OCIParentNamespace(),
			NamePrefix:             argoOpts.NamePrefix,
			DestinationServer:      argoOpts.DestinationServer,
			Project:                argoOpts.Project,
			CascadeDelete:          argoOpts.CascadeDelete,
			SyncRetry:              argoOpts.SyncRetry,
		}, nil

	case config.DeployerArgoCD:
		componentPreManifests, err := b.collectComponentPreManifests(ctx, recipeResult)
		if err != nil {
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				"failed to collect component pre-manifests")
		}
		componentPostManifests, err := b.collectComponentManifests(ctx, recipeResult)
		if err != nil {
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				"failed to collect component post-manifests")
		}
		componentReadiness, err := b.collectComponentReadiness(ctx, recipeResult, componentValues, dynamicValues)
		if err != nil {
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				"failed to collect component readiness gates")
		}
		return &argocd.Generator{
			RecipeResult:           recipeResult,
			ComponentValues:        componentValues,
			Version:                b.Config.Version(),
			RepoURL:                b.Config.RepoURL(),
			TargetRevision:         b.Config.TargetRevision(),
			RepoBranch:             b.Config.RepoBranch(),
			RepoTag:                b.Config.RepoTag(),
			IncludeChecksums:       false,
			DataFiles:              dataFiles,
			ComponentPreManifests:  componentPreManifests,
			ComponentPostManifests: componentPostManifests,
			ComponentReadiness:     componentReadiness,
			VendorCharts:           b.Config.VendorCharts(),
			UpgradeNotice:          upgradeNotice,
			Serial:                 b.Config.Serial(),
			AppName:                b.Config.AppName(),
			NamePrefix:             argoOpts.NamePrefix,
			DestinationServer:      argoOpts.DestinationServer,
			Project:                argoOpts.Project,
			CascadeDelete:          argoOpts.CascadeDelete,
			SyncRetry:              argoOpts.SyncRetry,
			// Inline values when the bundle repo is OCI. Argo CD's $values
			// multi-source ref is Git-only, so an OCI repoURL must use
			// single-source with a helm.values string embedded.
			InlineUpstreamValues: strings.HasPrefix(b.Config.RepoURL(), "oci://"),
		}, nil

	case config.DeployerHelm:
		componentPreManifests, err := b.collectComponentPreManifests(ctx, recipeResult)
		if err != nil {
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				"failed to collect component pre-manifests")
		}
		componentPostManifests, err := b.collectComponentManifests(ctx, recipeResult)
		if err != nil {
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				"failed to collect component post-manifests")
		}
		componentReadiness, err := b.collectComponentReadiness(ctx, recipeResult, componentValues, dynamicValues)
		if err != nil {
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				"failed to collect component readiness gates")
		}
		return &helm.Generator{
			RecipeResult:           recipeResult,
			ComponentValues:        componentValues,
			Version:                b.Config.Version(),
			IncludeChecksums:       false,
			ComponentPreManifests:  componentPreManifests,
			ComponentPostManifests: componentPostManifests,
			ComponentReadiness:     componentReadiness,
			DataFiles:              dataFiles,
			DynamicValues:          dynamicValues,
			VendorCharts:           b.Config.VendorCharts(),
			UpgradeNotice:          upgradeNotice,
		}, nil

	case config.DeployerFlux:
		componentPreManifests, preErr := b.collectComponentPreManifests(ctx, recipeResult)
		if preErr != nil {
			return nil, errors.PropagateOrWrap(preErr, errors.ErrCodeInternal,
				"failed to collect component pre-manifests")
		}
		componentManifests, manifestErr := b.collectComponentManifests(ctx, recipeResult)
		if manifestErr != nil {
			return nil, errors.PropagateOrWrap(manifestErr, errors.ErrCodeInternal,
				"failed to collect component manifests")
		}
		componentReadiness, readinessErr := b.collectComponentReadiness(ctx, recipeResult, componentValues, dynamicValues)
		if readinessErr != nil {
			return nil, errors.PropagateOrWrap(readinessErr, errors.ErrCodeInternal,
				"failed to collect component readiness gates")
		}
		return &flux.Generator{
			RecipeResult:          recipeResult,
			ComponentValues:       componentValues,
			Version:               b.Config.Version(),
			RepoURL:               b.Config.RepoURL(),
			TargetRevision:        b.Config.TargetRevision(),
			RepoBranch:            b.Config.RepoBranch(),
			RepoTag:               b.Config.RepoTag(),
			IncludeChecksums:      false,
			DataFiles:             dataFiles,
			ComponentPreManifests: componentPreManifests,
			ComponentManifests:    componentManifests,
			ComponentReadiness:    componentReadiness,
			DynamicValues:         dynamicValues,
			Namespace:             b.Config.FluxNamespace(),
			OCISourceName:         b.Config.OCISourceName(),
			VendorCharts:          b.Config.VendorCharts(),
			UpgradeNotice:         upgradeNotice,
			Serial:                b.Config.Serial(),
		}, nil

	case config.DeployerHelmfile:
		componentPreManifests, err := b.collectComponentPreManifests(ctx, recipeResult)
		if err != nil {
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				"failed to collect component pre-manifests")
		}
		componentPostManifests, err := b.collectComponentManifests(ctx, recipeResult)
		if err != nil {
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				"failed to collect component post-manifests")
		}
		componentReadiness, readinessErr := b.collectComponentReadiness(ctx, recipeResult, componentValues, dynamicValues)
		if readinessErr != nil {
			return nil, errors.PropagateOrWrap(readinessErr, errors.ErrCodeInternal,
				"failed to collect component readiness gates")
		}
		return &helmfile.Generator{
			RecipeResult:           recipeResult,
			ComponentValues:        componentValues,
			Version:                b.Config.Version(),
			IncludeChecksums:       false,
			ComponentPreManifests:  componentPreManifests,
			ComponentPostManifests: componentPostManifests,
			ComponentReadiness:     componentReadiness,
			DataFiles:              dataFiles,
			DynamicValues:          dynamicValues,
			VendorCharts:           b.Config.VendorCharts(),
			UpgradeNotice:          upgradeNotice,
			Serial:                 b.Config.Serial(),
		}, nil

	case config.DeployerFleet:
		componentPreManifests, err := b.collectComponentPreManifests(ctx, recipeResult)
		if err != nil {
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				"failed to collect component pre-manifests")
		}
		componentPostManifests, err := b.collectComponentManifests(ctx, recipeResult)
		if err != nil {
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				"failed to collect component post-manifests")
		}
		componentReadiness, readinessErr := b.collectComponentReadiness(ctx, recipeResult, componentValues, dynamicValues)
		if readinessErr != nil {
			return nil, errors.PropagateOrWrap(readinessErr, errors.ErrCodeInternal,
				"failed to collect component readiness gates")
		}
		return &fleet.Generator{
			RecipeResult:           recipeResult,
			ComponentValues:        componentValues,
			Version:                b.Config.Version(),
			AppName:                b.Config.AppName(),
			Namespace:              b.Config.FleetNamespace(),
			Mode:                   b.Config.FleetMode(),
			RepoURL:                b.Config.RepoURL(),
			TargetRevision:         b.Config.TargetRevision(),
			RepoBranch:             b.Config.RepoBranch(),
			RepoTag:                b.Config.RepoTag(),
			IncludeChecksums:       false,
			ComponentPreManifests:  componentPreManifests,
			ComponentPostManifests: componentPostManifests,
			ComponentReadiness:     componentReadiness,
			DataFiles:              dataFiles,
			DynamicValues:          dynamicValues,
			VendorCharts:           b.Config.VendorCharts(),
			UpgradeNotice:          upgradeNotice,
		}, nil
	case config.DeployerTerraform:
		return b.terraformDeployer(ctx, recipeResult, componentValues, dynamicValues, dataFiles, upgradeNotice)

	default:
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("unsupported deployer type: %s", b.Config.Deployer()))
	}
}

// validateDeployerConfig rejects deployer settings that are invalid whatever
// the recipe.
func (b *DefaultBundler) validateDeployerConfig() error {
	// Readiness gate emission is wired for the deployers whose ordering
	// primitive can block on the gate Job:
	//   - helm: deploy.sh runs the folder's install.sh with
	//     `helm upgrade --install --wait`. The gate Job is a helm hook, and
	//     helm blocks on hook completion as part of the release.
	//   - argocd / argocd-helm: the gate folder inherits the next sync-wave.
	//     Later waves wait for the gate Job only when argocd-cm holds a
	//     health check for Application objects, which Argo CD does not ship,
	//     and the parent Application creates the children, which helm install
	//     of an argocd-helm bundle does itself.
	//   - terraform: the gate is the last helm_release in the component's
	//     module call, and the provider blocks on the hook as helm does.
	// Flux, helmfile and fleet wrap each folder in HelmRelease / needs /
	// dependsOn semantics that need dedicated gating wiring (not yet
	// implemented). Fail clearly rather
	// than silently dropping the opt-in flag and shipping a bundle without the
	// readiness gate the user asked for. See #904.
	if b.Config.ReadinessHooks() {
		switch b.Config.Deployer() {
		case config.DeployerHelm, config.DeployerArgoCD, config.DeployerArgoCDHelm, config.DeployerTerraform:
			// supported. terraform gates on the emitted readiness release
			// natively: the gate arrives as one more folder in the
			// component's chain and becomes the last helm_release in its
			// module; the gate Job is a helm hook, so that release does not
			// apply until the Job COMPLETES, and a dependent's depends_on
			// on the module call waits for it.
		case config.DeployerFlux, config.DeployerHelmfile, config.DeployerFleet:
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("--readiness-hooks is not supported with --deployer %q; supported deployers: helm, argocd, argocd-helm, terraform",
					b.Config.Deployer()))
		}
	}

	if _, err := b.resolveArgoDeployerOptions(); err != nil {
		return err
	}
	if b.Config.Deployer() == config.DeployerArgoCD && b.Config.HasDynamicValues() {
		return errors.New(errors.ErrCodeInvalidRequest,
			"dynamic declarations are not supported with deployer \"argocd\"; use deployer \"argocd-helm\" instead")
	}
	return nil
}

// argoDeployerOptions resolves the deployer-level Argo Application options
// from the dedicated Argo CD settings and the deprecated
// `--set deployer:<key>=<value>` value overrides. Resolving here, in front
// of deployer construction, validates the final layered settings for every
// caller, whatever it checked on the way in. The options only apply to the Argo CD
// generators; fail closed for every other deployer so a typo or unsupported
// combination never silently ships a misconfigured bundle. See #1625, #3264.
// Typed (--set-json / --set-file) deployer overrides are rejected up front:
// every deprecated deployer option is a scalar, so silently dropping typed
// input would ship a misconfigured artifact.
// Returns a zero-value options struct when nothing was set.
func (b *DefaultBundler) argoDeployerOptions() (*config.ArgoDeployerOptions, error) {
	opts, err := b.resolveArgoDeployerOptions()
	if err != nil {
		return nil, err
	}
	legacy := b.Config.ValueOverrides()[config.DeployerOverrideKey]
	keys := make([]string, 0, len(legacy))
	for key := range legacy {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		warnDeprecated(config.LegacyDeployerNotice(key))
	}
	return opts, nil
}

// resolveArgoDeployerOptions is argoDeployerOptions without the deprecation
// warnings, so validateDeployerConfig can run it without warning twice.
func (b *DefaultBundler) resolveArgoDeployerOptions() (*config.ArgoDeployerOptions, error) {
	if typed := b.Config.ValueOverridesTyped()[config.DeployerOverrideKey]; len(typed) > 0 {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"deployer options do not support --set-json/--set-file; use the --argocd-* settings")
	}
	legacy := b.Config.ValueOverrides()[config.DeployerOverrideKey]
	opts, err := config.ResolveArgoDeployerOptions(legacy, b.Config.ArgoCDSettings())
	if err != nil {
		return nil, err
	}
	if opts == nil {
		return &config.ArgoDeployerOptions{}, nil
	}
	if d := b.Config.Deployer(); d != config.DeployerArgoCD && d != config.DeployerArgoCDHelm {
		if len(legacy) > 0 {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("--set deployer:<key> options are only supported with --deployer argocd or argocd-helm (got %q)", d))
		}
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("Argo CD settings are only supported with deployer argocd or argocd-helm (got %q)", d))
	}
	return opts, nil
}

// warnDeprecated is deprecation.Warn, a variable so tests can observe each
// notice despite the process-wide once-per-subject deduplication.
var warnDeprecated = deprecation.Warn

// runDeployer executes a deployer into the stage and builds the result output
// as it reads once the stage is published. It also returns the verified
// checksum inventory of the stage, nil when checksums are disabled.
// dataFiles is the list of external data file paths already copied by Make().
func (r *bundleRun) runDeployer(ctx context.Context, d deployer.Deployer, recipeResult *recipe.RecipeResult, stage *bundleStage, dataFiles []string, upgradeNotes []upgrade.BundleNote, start time.Time) (*result.Output, *checksum.Inventory, error) {
	dir, publishedDir := stage.path, stage.dir
	output, err := d.Generate(ctx, dir)
	if err != nil {
		if _, ok := stderrors.AsType[*errors.StructuredError](err); ok {
			return nil, nil, err
		}
		return nil, nil, errors.Wrap(errors.ErrCodeInternal, "failed to generate bundle", err)
	}
	if len(upgradeNotes) > 0 {
		guidePath, guideSize, guideErr := r.writeUpgradeGuide(dir, upgradeNotes)
		if guideErr != nil {
			return nil, nil, guideErr
		}
		output.Files = append(output.Files, guidePath)
		output.TotalSize += guideSize
	}
	recipeSize, writeErr := r.writeRecipeFile(r.emittedRecipe(recipeResult), dir)
	if writeErr != nil {
		return nil, nil, errors.Wrap(errors.ErrCodeInternal, "failed to write recipe file", writeErr)
	}
	output.Files = append(output.Files, filepath.Join(dir, RecipeFileName))
	output.TotalSize += recipeSize

	recipePath, joinErr := deployer.SafeJoin(dir, RecipeFileName)
	if joinErr != nil {
		return nil, nil, errors.Wrap(errors.ErrCodeInternal, "unsafe recipe file path", joinErr)
	}
	// SHA256RawContext returns raw bytes; %x is how this repo renders them
	// (checksum.go:156).
	rawDigest, digestErr := checksum.SHA256RawContext(ctx, recipePath)
	if digestErr != nil {
		return nil, nil, errors.PropagateOrWrap(digestErr, errors.ErrCodeInternal,
			"failed to digest recipe for bundle info")
	}
	recipeDigest := fmt.Sprintf("sha256:%x", rawDigest)

	info := r.buildBundleInfo(recipeResult, output, recipeDigest)
	withRecordedWarnings(info, recordWarnings(r.warningRecords))
	infoSize, infoErr := bundleinfo.Write(ctx, dir, info)
	if infoErr != nil {
		return nil, nil, errors.PropagateOrWrap(infoErr, errors.ErrCodeInternal, "failed to write bundle info")
	}
	output.Files = append(output.Files, filepath.Join(dir, bundleinfo.FileName))
	output.TotalSize += infoSize

	verifyOpts := checksum.InventoryOptions{AllowedMetadataPaths: attestation.BundleMetadataPaths()}
	if r.Config.IncludeChecksums() {
		if checksumErr := checksum.WriteChecksums(ctx, dir, output); checksumErr != nil {
			return nil, nil, errors.PropagateOrWrap(
				checksumErr, errors.ErrCodeInternal, "failed to finalize bundle checksums")
		}
		// Publishing checks again. Checking before signing keeps a run that
		// cannot publish from signing a bundle it discards.
		if stage.inPlace {
			_, staged, _, verifyErr := checksum.ReadAndVerifyBundle(ctx, dir, verifyOpts)
			if verifyErr != nil {
				return nil, nil, errors.PropagateOrWrap(
					verifyErr, errors.ErrCodeInternal, "failed bundle inventory verification")
			}
			// attestBundleAt writes the attestation files after this check.
			files := append(staged.RelativeFiles(), attestation.BundleMetadataPaths()...)
			if _, checkErr := stage.requireReplaceable(ctx, files); checkErr != nil {
				return nil, nil, checkErr
			}
		}
	}

	// Attest bundle (skips internally when not configured)
	attestFiles, err := r.attestBundleAt(ctx, dir, publishedDir, dataFiles, recipeResult)
	if err != nil {
		return nil, nil, err
	}
	var inventory *checksum.Inventory
	if r.Config.IncludeChecksums() {
		var verifyErr error
		_, inventory, _, verifyErr = checksum.ReadAndVerifyBundle(ctx, dir, verifyOpts)
		if verifyErr != nil {
			return nil, nil, errors.PropagateOrWrap(
				verifyErr, errors.ErrCodeInternal, "failed final bundle inventory verification")
		}
		output.Files = inventory.AbsoluteFiles()
		output.TotalSize = inventory.TotalSize()
	} else {
		for _, rel := range attestFiles {
			output.Files = append(output.Files, filepath.Join(dir, filepath.FromSlash(rel)))
		}
	}

	for i, f := range output.Files {
		output.Files[i] = publishedPath(dir, publishedDir, f)
	}

	// Map deployer type to result and deployment names
	resultType, deploymentType := deployerResultNames(r.Config.Deployer(), r.Config.TerraformChildModule())

	// Build result
	resultOutput := &result.Output{
		Results:       make([]*result.Result, 0),
		Errors:        make([]result.BundleError, 0),
		TotalDuration: time.Since(start),
		TotalSize:     output.TotalSize,
		TotalFiles:    len(output.Files),
		OutputDir:     publishedDir,
	}

	bundleResult := &result.Result{
		Type:     resultType,
		Success:  true,
		Files:    append([]string(nil), output.Files...),
		Size:     output.TotalSize,
		Duration: output.Duration,
	}
	resultOutput.Results = append(resultOutput.Results, bundleResult)

	// Deployment info
	notes := upgrade.NoteLines(upgradeNotes)
	if len(output.DeploymentNotes) > 0 {
		notes = append(notes, publishedText(dir, publishedDir, output.DeploymentNotes)...)
	}
	if len(r.warnings) > 0 {
		notes = append(notes, r.warnings...)
	}
	resultOutput.Deployment = &result.DeploymentInfo{
		Type:  deploymentType,
		Steps: publishedText(dir, publishedDir, output.DeploymentSteps),
		Notes: notes,
	}

	slog.Debug("bundle generation complete",
		"deployer", r.Config.Deployer(),
		"files", len(output.Files),
		"size_bytes", output.TotalSize,
		"duration", output.Duration,
	)

	return resultOutput, inventory, nil
}

// terraformDeployer builds the terraform Generator, the one deployer that
// collects all three manifest kinds (pre, post, readiness).
func (b *DefaultBundler) terraformDeployer(
	ctx context.Context,
	recipeResult *recipe.RecipeResult,
	componentValues map[string]map[string]any,
	dynamicValues map[string][]string,
	dataFiles []string,
	upgradeNotice string,
) (deployer.Deployer, error) {

	componentPreManifests, err := b.collectComponentPreManifests(ctx, recipeResult)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			"failed to collect component pre-manifests")
	}
	componentPostManifests, err := b.collectComponentManifests(ctx, recipeResult)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			"failed to collect component post-manifests")
	}
	componentReadiness, err := b.collectComponentReadiness(ctx, recipeResult, componentValues, dynamicValues)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			"failed to collect component readiness manifests")
	}
	return &tfdeployer.Generator{
		RecipeResult:           recipeResult,
		ComponentValues:        componentValues,
		Version:                b.Config.Version(),
		IncludeChecksums:       false,
		UpgradeNotice:          upgradeNotice,
		ComponentPreManifests:  componentPreManifests,
		ComponentPostManifests: componentPostManifests,
		ComponentReadiness:     componentReadiness,
		DataFiles:              dataFiles,
		DynamicValues:          dynamicValues,
		VendorCharts:           b.Config.VendorCharts(),
		ClusterRollover:        b.Config.TerraformClusterRollover(),
		ChildModule:            b.Config.TerraformChildModule(),
		Serial:                 b.Config.Serial(),
	}, nil
}

// deployerResultNames returns the result type and deployment type display names
// for a given deployer type, preserving the human-readable names used in output.
// terraformChildModule distinguishes the two forms the terraform deployer emits;
// it is ignored for every other deployer.
func deployerResultNames(dt config.DeployerType, terraformChildModule bool) (types.BundleType, string) {
	switch dt {
	case config.DeployerHelm:
		return "helm-bundle", "Helm per-component bundle"
	case config.DeployerArgoCD:
		return "argocd-applications", "Argo CD applications"
	case config.DeployerArgoCDHelm:
		return "argocd-helm-chart", "Argo CD Helm chart app-of-apps"
	case config.DeployerFlux:
		return "flux-manifests", "Flux manifests"
	case config.DeployerHelmfile:
		return "helmfile-bundle", "Helmfile release graph"
	case config.DeployerFleet:
		return "fleet-bundle", "Rancher Fleet bundle"
	case config.DeployerTerraform:
		if terraformChildModule {
			return "terraform-bundle", "Terraform child module"
		}
		return "terraform-bundle", "Terraform root module"
	default:
		return types.BundleType(dt), string(dt)
	}
}

// extractComponentValues extracts and processes values for each component in the recipe.
// It loads base values from the recipe, applies user overrides, and applies node selectors.
func (b *DefaultBundler) extractComponentValues(ctx context.Context, recipeResult *recipe.RecipeResult) (map[string]map[string]any, error) {
	componentValues := make(map[string]map[string]any)
	provider := recipeResult.DataProvider()
	sizedAny := false

	for _, ref := range recipeResult.ComponentRefs {
		if err := ctx.Err(); err != nil {
			return nil, errors.Wrap(errors.ErrCodeTimeout, "context cancelled during component value extraction", err)
		}

		resolved, err := b.resolveComponentValues(ctx, recipeResult, ref)
		if err != nil {
			return nil, err
		}
		values := resolved.values

		sized, sizeErr := b.finishSizing(resolved.plan, &ref, values, provider)
		if sizeErr != nil {
			return nil, sizeErr
		}
		sizedAny = sizedAny || sized

		// Requires every override, including --set-json/--set-file, to have
		// already been applied; see validateRequiredNodeSelectors.
		if err := b.validateRequiredNodeSelectors(ref.Name, values, provider, resolved.policy); err != nil {
			return nil, err
		}
		if err := b.validateRequiredAndSecretValues(ref.Name, values, provider); err != nil {
			return nil, err
		}

		// After every override, so an operator's own systemNamespaces is
		// kept alongside the generated one rather than replacing it.
		if ref.Name == drainscope.ComponentName {
			if drainErr := ApplyNVSentinelDrainScope(ctx, values, recipeResult); drainErr != nil {
				return nil, drainErr
			}
		}

		if ref.Name == slinkySlurmComponentName {
			supported := hasSlinkySharedStoragePreManifest(ref.PreManifestFiles)
			if materializeErr := materializeSlinkySharedStorage(values, supported); materializeErr != nil {
				return nil, materializeErr
			}
		}

		componentValues[ref.Name] = values
	}

	if n := b.Config.SizingNodeCount(); n > 0 && !sizedAny {
		slog.Warn("memory sizing was requested but changed nothing: no component in this bundle has a sizing table "+
			"that lowers a value at this count, or overrides cover every value it names", "gpuNodes", n)
	}

	return componentValues, nil
}

// resolvedComponent is one component's resolved values, with the sizing plan
// and scheduling policy that finishing its bundle checks them against.
type resolvedComponent struct {
	values map[string]any
	plan   sizingPlan
	policy schedulingPathPolicy
}

// resolveComponentValues returns ref's recipe values with sizing, every value
// override and the scheduling and storage settings applied.
func (b *DefaultBundler) resolveComponentValues(ctx context.Context, recipeResult *recipe.RecipeResult, ref recipe.ComponentRef) (*resolvedComponent, error) {
	provider := recipeResult.DataProvider()

	// Get base values from recipe
	values, err := recipeResult.GetValuesForComponentWithContext(ctx, ref.Name)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			fmt.Sprintf("failed to resolve values for component %q", ref.Name))
	}

	plan, err := b.planSizing(ctx, recipeResult, &ref, values)
	if err != nil {
		return nil, err
	}

	// Apply user value overrides from --set flags.
	// Strip "enabled" key — it controls component inclusion, not Helm chart values.
	setOverrides := b.getValueOverridesForComponent(ref.Name, provider)
	if len(setOverrides) > 0 {
		if _, has := setOverrides["enabled"]; has {
			filtered := make(map[string]string, len(setOverrides)-1)
			for k, v := range setOverrides {
				if k == "enabled" {
					continue
				}
				filtered[k] = v
			}
			setOverrides = filtered
		}
		// dynamo-platform:a4xStorageClass.create is an AICR bundling
		// toggle (see collectComponentManifestsByPhase), not a real
		// ai-dynamo chart value. Strip it before it reaches Helm.
		if ref.Name == dynamoPlatformComponentName {
			if _, has := setOverrides[dynamoA4xStorageClassCreateOverridePath]; has {
				filtered := make(map[string]string, len(setOverrides)-1)
				for k, v := range setOverrides {
					if k == dynamoA4xStorageClassCreateOverridePath {
						continue
					}
					filtered[k] = v
				}
				setOverrides = filtered
			}
		}
		if applyErr := component.ApplyMapOverrides(values, setOverrides); applyErr != nil {
			// User-supplied --set overrides must produce the values the
			// user asked for; silently dropping them ships a bundle
			// that doesn't reflect the CLI inputs. Fail loudly so the
			// user can correct the typo or invalid path.
			return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
				"failed to apply --set value overrides",
				applyErr,
				map[string]any{errCtxKeyComponent: ref.Name})
		}
	}

	// Compute the set of scheduling paths the user explicitly populated
	// (recipe overlay's inline overrides + CLI --set). These take
	// precedence over CLI/config defaults inside
	// applyNodeSchedulingOverrides. Component default valuesFile values
	// are intentionally excluded — see authoritativeSchedulingPaths godoc.
	policy := b.computeSchedulingPathPolicy(&ref, provider, setOverrides)

	// Paths declared via --dynamic must not have scheduling values baked in.
	// Merging them into optOut causes applyNodeSchedulingOverrides to skip
	// injection for those paths; the path will be absent from values entirely
	// so operators can supply the toleration at install time without
	// rebuilding the bundle. See #1371.
	if dynPaths := b.dynamicPathSetFor(ref.Name, provider); len(dynPaths) > 0 {
		// A requireNodeSelector path left --dynamic would otherwise
		// pass validateRequiredNodeSelectors for the wrong reason.
		// That check treats an opted-out path as satisfied, but a
		// dynamic path is not opted out. It is deferred to an
		// install-time value the bundle cannot verify. Reject it
		// here, before it reaches optOut.
		if err := b.rejectDynamicRequiredNodeSelectorPaths(ref.Name, provider, dynPaths); err != nil {
			return nil, err
		}
		for path := range dynPaths {
			policy.optOut[path] = struct{}{}
		}
	}

	// Apply node selectors, tolerations, workload selector, and taints based on component type
	b.applyNodeSchedulingOverrides(ref.Name, values, provider, policy)
	if sharedStorageErr := b.applySharedStorageClassOverride(ref.Name, values, provider); sharedStorageErr != nil {
		return nil, sharedStorageErr
	}

	// Apply structured --set-json / --set-file overrides last so they take
	// precedence over base values, scalar --set, and scheduling injection.
	// Unlike --set, these carry lists/objects: object values deep-merge into
	// any existing map at the path, while lists and scalars replace it. This
	// is the type-safe path for list/object fields like
	// agentgateway.allowedSourceRanges that --set cannot express. See #1161.
	if typedOverrides := b.getTypedValueOverridesForComponent(ref.Name, provider); len(typedOverrides) > 0 {
		// Reject the "enabled" toggle on the typed path here — below the CLI
		// boundary — so non-CLI/SDK callers that build TypedComponentPath
		// values directly are guarded too, not just the CLI flag parser.
		// Routing it through --set-json/--set-file would write a stray
		// literal `enabled:` into chart values rather than toggle the
		// component; it is honored only via scalar --set.
		if _, hasEnabled := typedOverrides[config.ComponentEnabledKey]; hasEnabled {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("component %q: %q is the enable/disable toggle and must be set with --set "+
					"(e.g. --set %s:%s=false), not --set-json/--set-file",
					ref.Name, config.ComponentEnabledKey, ref.Name, config.ComponentEnabledKey))
		}
		// a4xStorageClass.create is a bundling-only toggle, not a
		// real chart value. Reject it here too, rather than letting
		// it silently write a stray value into Helm values. This
		// must catch not just an exact-path match but also a parent
		// path (e.g. a4xStorageClass={"create":false}, which deep-merges
		// create into chart values the same way) and a child path
		// (e.g. a4xStorageClass.create.x), since ApplyTypedOverrides
		// keys its map on the literal path string, not on parsed
		// segments.
		if ref.Name == dynamoPlatformComponentName {
			for path := range typedOverrides {
				if overridePathsIntersect(path, dynamoA4xStorageClassCreateOverridePath) {
					return nil, errors.New(errors.ErrCodeInvalidRequest,
						fmt.Sprintf("component %q: %q is a bundling toggle and must be set with --set "+
							"(e.g. --set %s:%s=false), not --set-json/--set-file (got typed path %q)",
							ref.Name, dynamoA4xStorageClassCreateOverridePath,
							ref.Name, dynamoA4xStorageClassCreateOverridePath, path))
				}
			}
		}
		if applyErr := component.ApplyTypedOverrides(values, typedOverrides); applyErr != nil {
			return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
				"failed to apply --set-json/--set-file value overrides",
				applyErr,
				map[string]any{errCtxKeyComponent: ref.Name})
		}
	}

	return &resolvedComponent{values: values, plan: plan, policy: policy}, nil
}

// ComponentValues returns the values a bundle of rec resolves for the
// component called name, with b's value overrides and its sizing, scheduling
// and storage settings applied. It does not run the checks or apply the
// generated values that finish a bundle, so it succeeds for a component whose
// required values are missing. It returns an ErrCodeNotFound error when rec
// has no such component, an ErrCodeInvalidRequest error when an override or
// setting does not apply, and the load error when the values do not load. When
// the component registry does not load, it returns an error that holds the
// registry's load error if b sizes memory, leaves the component's sizing to
// install time or sets a shared storage class. Otherwise it returns no error
// for the registry, but the only alias an override can use is the name without
// hyphens, and b's scheduling and storage settings are not applied.
func (b *DefaultBundler) ComponentValues(ctx context.Context, rec *recipe.RecipeResult, name string) (map[string]any, error) {
	ref := rec.GetComponentRef(name)
	if ref == nil {
		return nil, errors.New(errors.ErrCodeNotFound, fmt.Sprintf("component %q not found in recipe", name))
	}
	resolved, err := b.resolveComponentValues(ctx, rec, *ref)
	if err != nil {
		return nil, err
	}
	return resolved.values, nil
}

// componentOverrideKeys returns the candidate override-map keys for
// componentName, in priority order: the exact name first, then either its
// non-hyphenated form (when the registry is unavailable) or the registry's
// ValueOverrideKeys aliases. Shared by the string (--set) and typed
// (--set-json / --set-file) override lookups so both resolve component
// aliases identically. The provider argument scopes the registry lookup to
// the recipe's bound DataProvider; a nil provider falls back to the
// package-global registry via GetComponentRegistryFor.
func (b *DefaultBundler) componentOverrideKeys(componentName string, provider recipe.DataProvider) []string {
	keys := []string{componentName}

	registry, err := recipe.GetComponentRegistryFor(provider)
	if err != nil {
		// Registry unavailable: fall back to the non-hyphenated form only.
		if nonHyphenated := removeHyphens(componentName); nonHyphenated != componentName {
			keys = append(keys, nonHyphenated)
		}
		return keys
	}

	if comp := registry.Get(componentName); comp != nil {
		keys = append(keys, comp.ValueOverrideKeys...)
	}

	return keys
}

// mergeOverridesAcrossKeys merges the per-path override maps stored under every
// candidate key (the exact component name plus its registry aliases) into a
// single map, so overrides supplied under a mix of canonical and alias names —
// e.g. both gpu-operator and gpuoperator — are all honored rather than the
// first-matching key silently dropping the rest. When the same path appears
// under more than one key, the higher-priority key (earlier in keys: the exact
// name before its aliases) wins. Returns nil when no candidate key has
// overrides, preserving the callers' "no overrides" contract.
func mergeOverridesAcrossKeys[V any](allOverrides map[string]map[string]V, keys []string) map[string]V {
	var merged map[string]V
	// Apply in reverse priority order so earlier (higher-priority) keys
	// overwrite later ones on a path collision.
	for _, key := range slices.Backward(keys) {
		overrides, ok := allOverrides[key]
		if !ok {
			continue
		}
		if merged == nil {
			merged = make(map[string]V, len(overrides))
		}
		maps.Copy(merged, overrides)
	}
	return merged
}

// getValueOverridesForComponent returns scalar (--set) value overrides for a
// specific component, merging overrides supplied under both the exact name and
// any registry override-key aliases via componentOverrideKeys. Returns nil when
// none apply.
func (b *DefaultBundler) getValueOverridesForComponent(componentName string, provider recipe.DataProvider) map[string]string {
	if b.Config == nil {
		return nil
	}

	allOverrides := b.Config.ValueOverrides()
	if allOverrides == nil {
		return nil
	}

	return mergeOverridesAcrossKeys(allOverrides, b.componentOverrideKeys(componentName, provider))
}

// getTypedValueOverridesForComponent returns structured (--set-json /
// --set-file) value overrides for a specific component, resolving and merging
// component aliases the same way getValueOverridesForComponent does. Returns
// nil when none apply.
func (b *DefaultBundler) getTypedValueOverridesForComponent(componentName string, provider recipe.DataProvider) map[string]any {
	if b.Config == nil {
		return nil
	}

	allOverrides := b.Config.ValueOverridesTyped()
	if allOverrides == nil {
		return nil
	}

	return mergeOverridesAcrossKeys(allOverrides, b.componentOverrideKeys(componentName, provider))
}

// filterAndValidateRecipe also returns the platform's refs, before the
// bundlers filter.
func (r *bundleRun) filterAndValidateRecipe(ctx context.Context, recipeResult *recipe.RecipeResult) (*recipe.RecipeResult, []recipe.ComponentRef, error) {
	selection, filterErr := r.filterEnabledComponents(ctx, recipeResult)
	if filterErr != nil {
		return nil, nil, filterErr
	}

	// A --set / --set-json / --set-file naming a component that is not in
	// the generated bundle cannot take effect. Reject it rather than drop
	// it on the floor. Runs immediately after filtering, so the "present"
	// set is exactly what will be rendered.
	if overrideErr := r.rejectOverridesForAbsentComponents(recipeResult, selection.emitted, selection.excluded, "bundle"); overrideErr != nil {
		return nil, nil, overrideErr
	}

	// Work on a shallow copy so the caller's RecipeResult is not mutated
	filtered := *recipeResult
	filtered.ComponentRefs = selection.emitted
	filtered.DeploymentOrder = selection.order
	spec := recipe.RecipeMetadataSpec{ComponentRefs: filtered.ComponentRefs}
	if err := spec.ValidateDependencies(); err != nil {
		return nil, nil, err
	}
	return &filtered, selection.platform, nil
}

// componentSelection is what filterEnabledComponents selected. emitted has
// dangling dependency edges pruned; platform is before the bundlers filter;
// excluded holds the reason rejectOverridesForAbsentComponents quotes.
type componentSelection struct {
	emitted  []recipe.ComponentRef
	order    []string
	excluded map[string]string
	platform []recipe.ComponentRef
}

// filterEnabledComponents narrows platformEnabledComponents by the bundlers
// filter (config.WithBundlers, #1531).
func (r *bundleRun) filterEnabledComponents(ctx context.Context, recipeResult *recipe.RecipeResult) (componentSelection, error) {
	// declaredSet is every component the recipe names, regardless of enabled
	// state. It distinguishes a declared-but-disabled dependency (prune the
	// edge — satisfied externally) from an undeclared one (keep it so topology
	// validation still errors on a malformed recipe).
	declaredSet := make(map[string]struct{}, len(recipeResult.ComponentRefs))
	for _, ref := range recipeResult.ComponentRefs {
		declaredSet[ref.Name] = struct{}{}
	}

	platformRefs, excludedReasons, platformErr := r.platformEnabledComponents(ctx, recipeResult)
	if platformErr != nil {
		return componentSelection{}, platformErr
	}
	enabledRefs := slices.Clone(platformRefs)
	enabledSet := make(map[string]struct{}, len(enabledRefs))
	for _, ref := range enabledRefs {
		enabledSet[ref.Name] = struct{}{}
	}

	// Apply the positive component-name filter (POST /v1/bundle ?bundlers=…,
	// config.WithBundlers). Requested names must be declared AND enabled —
	// an unknown name is a typo the operator needs to hear about, and a
	// disabled one mirrors the --set re-enable rejection above (the recipe
	// author disabled it because the platform provides it). Enabled
	// components outside the requested set are skipped exactly like
	// disabled ones, so the dependency-edge pruning below treats them as
	// satisfied externally. See #1531.
	if r.Config != nil {
		if requested := r.Config.Bundlers(); len(requested) > 0 {
			requestedSet := make(map[string]struct{}, len(requested))
			for _, name := range requested {
				if _, declared := declaredSet[name]; !declared {
					declaredNames := make([]string, 0, len(recipeResult.ComponentRefs))
					for _, ref := range recipeResult.ComponentRefs {
						declaredNames = append(declaredNames, ref.Name)
					}
					return componentSelection{}, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
						"unknown component %q in bundlers filter; recipe declares: %s",
						name, strings.Join(declaredNames, ", ")))
				}
				if _, enabled := enabledSet[name]; !enabled {
					return componentSelection{}, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
						"component %q is disabled and cannot be selected via the bundlers filter", name))
				}
				requestedSet[name] = struct{}{}
			}
			kept := make([]recipe.ComponentRef, 0, len(requestedSet))
			for _, ref := range enabledRefs {
				if _, ok := requestedSet[ref.Name]; !ok {
					slog.Info("skipping component excluded by bundlers filter", "component", ref.Name)
					excludedReasons[ref.Name] = "the bundlers filter excludes it"
					r.warnExcludedDriverInstaller(recipeResult, ref.Name, "excluded by the bundlers filter")
					r.warnExcludedToolkitHardening(ctx, recipeResult, ref.Name, "excluded by the bundlers filter")
					delete(enabledSet, ref.Name)
					continue
				}
				kept = append(kept, ref)
			}
			enabledRefs = kept
		}
	}

	// After the positive filter, so a `bundlers` selection that keeps the
	// labeler but drops either half of the contract it serves still removes it.
	enabledRefs, labelerErr := r.dropUnservedDRANodeLabeler(enabledRefs, enabledSet, excludedReasons)
	if labelerErr != nil {
		return componentSelection{}, labelerErr
	}

	if len(enabledRefs) == 0 {
		return componentSelection{}, errors.New(errors.ErrCodeInvalidRequest,
			"recipe has no enabled components after filtering")
	}

	// Prune dependency edges that point at a declared-but-disabled component
	// removed above. After filtering, such a dependency is no longer present in
	// the ref slice, so a deployer that recomputes ordering from these refs
	// (e.g. helmfile via ComponentRefsTopologicalLevels) would otherwise treat
	// the dangling edge as an undeclared dependency and report it as missing.
	// The dependency is assumed satisfied externally
	// (the reason it was disabled). An edge to a genuinely undeclared component
	// is left intact so topology validation still errors on a malformed recipe.
	for i := range enabledRefs {
		deps := enabledRefs[i].DependencyRefs
		if len(deps) == 0 {
			continue
		}
		pruned := make([]string, 0, len(deps))
		for _, dep := range deps {
			_, isEnabled := enabledSet[dep]
			_, isDeclared := declaredSet[dep]
			if isDeclared && !isEnabled {
				// declared-but-disabled: satisfied externally, drop the edge.
				continue
			}
			pruned = append(pruned, dep)
		}
		if len(pruned) != len(deps) {
			enabledRefs[i].DependencyRefs = pruned
		}
	}

	// Filter DeploymentOrder to match enabled components, preserving the
	// recipe's authored order.
	filteredOrder := make([]string, 0, len(recipeResult.DeploymentOrder))
	for _, name := range recipeResult.DeploymentOrder {
		if _, ok := enabledSet[name]; ok {
			filteredOrder = append(filteredOrder, name)
		}
	}

	return componentSelection{
		emitted:  enabledRefs,
		order:    filteredOrder,
		excluded: excludedReasons,
		platform: platformRefs,
	}, nil
}

// platformEnabledComponents is enabledComponents with a log line and the
// bundle's warnings for each component it leaves out.
func (r *bundleRun) platformEnabledComponents(ctx context.Context, recipeResult *recipe.RecipeResult) ([]recipe.ComponentRef, map[string]string, error) {
	return r.enabledComponents(recipeResult, func(name string, disabledBySet bool) {
		msg, how := "skipping disabled component", "disabled by the recipe"
		if disabledBySet {
			msg, how = "skipping component disabled via --set", "disabled via --set"
		}
		slog.Info(msg, "component", name)
		r.warnExcludedDriverInstaller(recipeResult, name, how)
		r.warnExcludedToolkitHardening(ctx, recipeResult, name, how)
	})
}

// enabledComponents returns the recipe's enabled refs minus those
// --set <c>:enabled=false removes, and why each other component was dropped.
// It calls onExcluded for each dropped component, with whether an override
// disables it.
//
// Bundle-time --set can disable a component the recipe enabled
// (--set <c>:enabled=false), but it cannot re-enable a component the recipe
// deliberately disabled: the author disables a component because the platform
// already provides it (e.g. a CSP-managed cert-manager on OKE), so re-enabling
// would install a conflicting second copy and there is no authored deployment
// order for it. Such an attempt is rejected with ErrCodeInvalidRequest.
func (b *DefaultBundler) enabledComponents(recipeResult *recipe.RecipeResult, onExcluded func(name string, disabledBySet bool)) ([]recipe.ComponentRef, map[string]string, error) {
	enabledRefs := make([]recipe.ComponentRef, 0, len(recipeResult.ComponentRefs))
	// excludedReasons records, per dropped component, the reason phrase
	// rejectOverridesForAbsentComponents quotes back to the operator.
	excludedReasons := make(map[string]string)
	for _, ref := range recipeResult.ComponentRefs {
		setEnabled, ok, overrideErr := b.EnabledOverride(ref.Name, recipeResult.DataProvider())
		if overrideErr != nil {
			return nil, nil, overrideErr
		}
		recipeEnabled := ref.IsEnabled()
		if ok {
			if setEnabled && !recipeEnabled {
				return nil, nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
					"component %q is disabled by the recipe and cannot be re-enabled with "+
						"--set %s:%s=true", ref.Name, ref.Name, config.ComponentEnabledKey))
			}
			if !setEnabled {
				// A redundant enabled=false on a component the recipe
				// already disables keeps the recipe-disabled reason — it
				// is the more fundamental one, and the override merely
				// agrees with it.
				if recipeEnabled {
					excludedReasons[ref.Name] = "an " + config.ComponentEnabledKey + "=false value override removed it"
				} else {
					excludedReasons[ref.Name] = "the recipe disables it"
				}
				onExcluded(ref.Name, true)
				continue
			}
			// setEnabled && recipeEnabled: explicit --set enabled=true is a no-op.
		} else if !recipeEnabled {
			excludedReasons[ref.Name] = "the recipe disables it"
			onExcluded(ref.Name, false)
			continue
		}
		enabledRefs = append(enabledRefs, ref)
	}
	return enabledRefs, excludedReasons, nil
}

// RejectIneffectiveOverrides returns an ErrCodeInvalidRequest error when a
// value override or dynamic declaration names, by name or by registry alias, a
// component that rec does not declare, that rec disables, or that an
// enabled=false override removes. That override itself is accepted on a
// component rec declares. A typed override of the reserved deployer key is an
// error too. output names what the caller generates from rec, such as "bundle",
// in the error for a component rec declares. It must not be empty.
func (b *DefaultBundler) RejectIneffectiveOverrides(rec *recipe.RecipeResult, output string) error {
	if b.Config != nil && len(b.Config.ValueOverridesTyped()[config.DeployerOverrideKey]) > 0 {
		return errors.New(errors.ErrCodeInvalidRequest,
			"deployer options are not component values and do not support --set-json/--set-file")
	}
	enabledRefs, excludedReasons, err := b.enabledComponents(rec, func(string, bool) {})
	if err != nil {
		return err
	}
	return b.rejectOverridesForAbsentComponents(rec, enabledRefs, excludedReasons, output)
}

// rejectOverridesForAbsentComponents rejects a value override
// (--set / --set-json / --set-file, and the equivalent REST `set`
// parameters) whose component key names something that will not appear
// in what is generated. Without this check such an override is silently
// discarded. The operator asked for a configuration change and got an
// output that does not contain it, exit 0, no warning. The likeliest
// causes are a typo in the component name or alias, and a
// misunderstanding of what `--set <c>:enabled=false` removed. For example,
// `--set nv-sentinel:enabled=false --set nv-sentinel:labeler.x=true` is
// two contradictory requests, one of which used to vanish.
//
// This closes the last gap in a rule the neighboring paths already
// enforce: an unknown name in the `bundlers=` filter and an unknown
// component in a `--dynamic` declaration are both already rejected with
// ErrCodeInvalidRequest. Value overrides were the outlier.
//
// Scope, in order of the checks below:
//
//   - The reserved `deployer:` key carries Argo deployer options rather
//     than component values, so it is never a component name.
//   - A component present in the output accepts every path.
//   - On an ABSENT but recipe-declared component, the `enabled` path
//     itself is still accepted. `--set <c>:enabled=false` is the
//     supported way to remove a component, and it is also accepted (as a
//     no-op that agrees with reality) on one the recipe already
//     disabled. Only the OTHER paths on such a component are rejected.
//     `--set <c>:enabled=true` on a recipe-disabled component never
//     reaches here, because enabledComponents rejects it first. The
//     two errors cannot double-report.
//   - On a name the recipe does not declare at all, every path is
//     rejected including `enabled`: nothing can act on it. The message
//     lists the declared component names, mirroring the `bundlers=`
//     rejection.
//
// Alias resolution matches the bundler's own: an override supplied under
// a registry alias (gpuoperator, nv-sentinel) resolves to its canonical
// component exactly as extractComponentValues would resolve it.
//
// output names what is generated, such as "bundle", in the error for a
// component the recipe declares.
func (b *DefaultBundler) rejectOverridesForAbsentComponents(
	recipeResult *recipe.RecipeResult,
	enabledRefs []recipe.ComponentRef,
	excludedReasons map[string]string,
	output string,
) error {

	if b.Config == nil {
		return nil
	}
	provider := recipeResult.DataProvider()

	// present holds every override key (canonical name plus registry
	// aliases) of a component that WILL be rendered; declared maps the
	// same key space to a canonical name for everything the recipe names,
	// rendered or not. The two populations are what the checks below
	// distinguish.
	present := make(map[string]struct{})
	for i := range enabledRefs {
		for _, key := range b.componentOverrideKeys(enabledRefs[i].Name, provider) {
			present[key] = struct{}{}
		}
	}
	declared := make(map[string]string)
	declaredNames := make([]string, 0, len(recipeResult.ComponentRefs))
	for i := range recipeResult.ComponentRefs {
		name := recipeResult.ComponentRefs[i].Name
		declaredNames = append(declaredNames, name)
		for _, key := range b.componentOverrideKeys(name, provider) {
			declared[key] = name
		}
	}

	check := func(overrideKey, valuePath, flag string, expressesDisable bool) error {
		if overrideKey == config.DeployerOverrideKey {
			return nil
		}
		if _, ok := present[overrideKey]; ok {
			return nil
		}
		canonical, isDeclared := declared[overrideKey]
		if isDeclared {
			// Only enabled=FALSE is exempt on an absent component. It is
			// the supported removal mechanism, and a truthful no-op on
			// one the recipe already disables. enabled=TRUE on an absent
			// component is a discarded request. It gets here when the
			// bundlers filter removed the component, since
			// enabledComponents treats enabled=true as a no-op and the
			// positive filter then drops the component AFTER it.
			// Recipe-disabled re-enables never get here, because
			// enabledComponents rejects them first.
			if valuePath == config.ComponentEnabledKey && expressesDisable {
				return nil
			}
			reason := excludedReasons[canonical]
			if reason == "" {
				reason = "it is not in the generated " + output
			}
			return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"%s %s:%s cannot take effect: component %q is not in the generated %s "+
					"because %s. Drop the override, or keep the component in the %s",
				flag, overrideKey, valuePath, canonical, output, reason, output))
		}
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"%s %s:%s cannot take effect: unknown component %q; recipe declares: %s",
			flag, overrideKey, valuePath, overrideKey, strings.Join(declaredNames, ", ")))
	}

	// expressesDisable is resolved for scalar --set ONLY, with
	// strconv.ParseBool as in EnabledOverride. An unparseable value on a
	// declared component never reaches here (enabledComponents rejects it
	// first), and on an undeclared name every path is rejected anyway.
	// The typed sources get no exemption, because "enabled" is valid only
	// on scalar --set, as config.ComponentEnabledKey documents. The typed
	// path would write a stray literal `enabled:` into chart values, and
	// extractComponentValues rejects it on every PRESENT component. A
	// typed enabled on an ABSENT component is therefore rejected here too
	// rather than exempted into silence.
	// Config.ValueOverrides() deep-copies the whole map on every call, so
	// snapshot it once instead of once per checked path.
	scalarOverrides := b.Config.ValueOverrides()
	scalarDisables := func(overrideKey, valuePath string) bool {
		raw, ok := scalarOverrides[overrideKey][valuePath]
		if !ok {
			return false
		}
		parsed, err := strconv.ParseBool(raw)
		return err == nil && !parsed
	}

	// --dynamic declarations follow the same rule: a dynamic path on a
	// component absent from the bundle exports nothing (there is no
	// cluster-values.yaml to defer it to), so it is a discarded request
	// exactly like a --set. Never a removal idiom, so no path — enabled
	// included — is exempt. This check OWNS the registry-known-but-
	// recipe-absent rejection, which buildDynamicValuesMap accepts.
	// Registry-UNKNOWN names are rejected with ErrCodeInvalidRequest by
	// whichever gate sees them first — this check ("recipe declares:
	// ...") or buildDynamicValuesMap ("not found in component
	// registry") — and WHICH fires first depends on recipe
	// configuration (enforceAccountingOwnership walks dynamic values on
	// some accounting shapes and not others; both orders verified end
	// to end). No caller may rely on a specific message, only on the
	// invariant: an unknown name never survives to bundle output, this
	// check is the unconditional backstop for names it sees, and
	// buildDynamicValuesMap is the registry-membership authority for
	// what reaches it (including the reserved deployer: key, which this
	// check exempts).
	dynamicPaths := make(map[string][]string, len(b.Config.DynamicValues()))
	for componentKey, paths := range b.Config.DynamicValues() {
		dynamicPaths[componentKey] = slices.Sorted(slices.Values(paths))
	}
	never := func(string, string) bool { return false }

	// Deterministic order so a bundle with several bad overrides always
	// reports the same one first.
	for _, source := range []struct {
		flag     string
		paths    map[string][]string
		disables func(overrideKey, valuePath string) bool
	}{
		{"--set", overridePathsByComponent(b.Config.ValueOverrides()), scalarDisables},
		{"--set-json/--set-file", overridePathsByComponent(b.Config.ValueOverridesTyped()), never},
		{"--dynamic", dynamicPaths, never},
	} {
		for _, overrideKey := range slices.Sorted(maps.Keys(source.paths)) {
			for _, valuePath := range source.paths[overrideKey] {
				if err := check(overrideKey, valuePath, source.flag,
					source.disables(overrideKey, valuePath)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// overridePathsByComponent flattens a value-override map to sorted value
// paths per component key, so rejection order does not depend on Go map
// iteration order.
func overridePathsByComponent[V any](overrides map[string]map[string]V) map[string][]string {
	out := make(map[string][]string, len(overrides))
	for componentKey, paths := range overrides {
		out[componentKey] = slices.Sorted(maps.Keys(paths))
	}
	return out
}

// warnExcludedDriverInstaller surfaces a driverless-cluster hazard when
// gpu-operator is left out of the bundle on a cluster whose snapshot
// recorded no NVIDIA kernel driver (metadata.gpuDriverState=absent).
// Exclusion is deliberate, not incoherent — a declared-but-disabled
// component is "satisfied externally" by design (see the dependency-edge
// pruning in filterEnabledComponents) and subset bundles via the
// bundlers filter are first-class (#1531) — so unlike
// CheckDriverOwnershipCoherence's Rule 1 this cannot be a blocking
// error: the excluded component contributes nothing to the artifact for
// the gate to verify. But nothing else in the bundle installs a driver
// either, so an exclusion made by mistake (or to dodge a Rule 1
// rejection) turns into late, opaque scheduling failures on driverless
// GPU nodes. Warn at the point of exclusion instead.
func (r *bundleRun) warnExcludedDriverInstaller(recipeResult *recipe.RecipeResult, componentName, how string) {
	if !isGPUOperatorComponent(componentName) {
		return
	}
	if recipeResult.Metadata.GPUDriverState != recipe.GPUDriverStateAbsent {
		return
	}
	warning := fmt.Sprintf(
		"%s is excluded from this bundle (%s), but the snapshot that produced this "+
			"recipe observed no NVIDIA kernel driver on the sampled GPU node — nothing in "+
			"this bundle installs one, so deploying it alone leaves GPU nodes driverless. "+
			"This is expected only when the driver stack is provided out-of-band or by a "+
			"separate bundle that includes %s.", componentName, how, componentName)
	slog.Warn(warning, "component", componentName)
	r.appendWarning(warnGPUDriverInstallerExcluded, componentName, warning)
}

// aksToolkitHardeningManifest and okeToolkitHardeningManifest are the
// nodewright-customizations manifests that set the NVIDIA container toolkit
// device-isolation keys on AKS and OKE GPU nodes.
const (
	aksToolkitHardeningManifest = "components/nodewright-customizations/manifests/toolkit-hardening-aks.yaml"
	okeToolkitHardeningManifest = "components/nodewright-customizations/manifests/toolkit-hardening-oke.yaml"
)

// warnExcludedToolkitHardening warns when a component carrying the AKS or OKE
// toolkit hardening is left out of the bundle while gpu-operator's effective
// values leave the node-image toolkit in place (toolkit.enabled=false: the
// azure-managed and oci-managed profiles). The hardening ships in nvidia-setup
// through nodewright-customizations, so leaving that component out is an
// explicit opt-out of it; this warns rather than blocks, but nothing else in
// the bundle sets those keys. When gpu-operator's values cannot be resolved it
// warns too.
func (r *bundleRun) warnExcludedToolkitHardening(ctx context.Context, recipeResult *recipe.RecipeResult, componentName, how string) {
	ref := recipeResult.GetComponentRef(componentName)
	if ref == nil {
		return
	}
	aks := slices.Contains(ref.ManifestFiles, aksToolkitHardeningManifest)
	if !aks && !slices.Contains(ref.ManifestFiles, okeToolkitHardeningManifest) {
		return
	}
	if recipeResult.GetComponentRef(gpuOperatorComponentName) == nil {
		return
	}
	toolkitEnabled, err := r.effectiveGPUOperatorToolkitEnabled(ctx, recipeResult)
	if err == nil && toolkitEnabled != "false" {
		return
	}
	warning := fmt.Sprintf(
		"%s is excluded from this bundle (%s), which removes the NVIDIA container toolkit "+
			"device-isolation hardening it delivers through nvidia-setup: any unprivileged pod "+
			"that sets NVIDIA_VISIBLE_DEVICES gets every GPU on the node, and "+
			"secure-accelerator-access fails.",
		componentName, how)
	if aks {
		warning += " To skip only the InfiniBand/RDMA host prep, keep the component and set " +
			"nodewrightcustomizations:accelerator=generic instead."
	}
	recordMsg := warning
	if err != nil {
		recordMsg += " (gpu-operator toolkit.enabled could not be resolved)"
		warning += fmt.Sprintf(" (gpu-operator toolkit.enabled could not be resolved: %v)", err)
	}
	slog.Warn(warning, "component", componentName)
	r.appendWarningText(warnToolkitHardeningExcluded, componentName, recordMsg, warning)
}

// effectiveGPUOperatorToolkitEnabled returns gpu-operator's toolkit.enabled as
// the bundler will render it: recipe values, then --set, then
// --set-json/--set-file.
func (b *DefaultBundler) effectiveGPUOperatorToolkitEnabled(ctx context.Context, recipeResult *recipe.RecipeResult) (string, error) {
	values, err := recipeResult.GetValuesForComponentWithContext(ctx, gpuOperatorComponentName)
	if err != nil {
		return "", errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to resolve gpu-operator values")
	}
	provider := recipeResult.DataProvider()
	if setOverrides := b.getValueOverridesForComponent(gpuOperatorComponentName, provider); len(setOverrides) > 0 {
		filtered := maps.Clone(setOverrides)
		delete(filtered, config.ComponentEnabledKey)
		if applyErr := component.ApplyMapOverrides(values, filtered); applyErr != nil {
			return "", errors.Wrap(errors.ErrCodeInvalidRequest, "failed to apply gpu-operator --set overrides", applyErr)
		}
	}
	if typed := b.getTypedValueOverridesForComponent(gpuOperatorComponentName, provider); len(typed) > 0 {
		filtered := maps.Clone(typed)
		delete(filtered, config.ComponentEnabledKey)
		if applyErr := component.ApplyTypedOverrides(values, filtered); applyErr != nil {
			return "", errors.Wrap(errors.ErrCodeInvalidRequest, "failed to apply gpu-operator --set-json/--set-file overrides", applyErr)
		}
	}
	toolkit, _ := values["toolkit"].(map[string]any)
	return fmt.Sprint(toolkit["enabled"]), nil
}

// EnabledOverride returns the scalar --set override of the component's enabled
// toggle, supplied under its name or an alias from provider's registry, and
// whether there is one. It returns an ErrCodeInvalidRequest error when the
// value is not a boolean. When the registry does not load, the only alias
// an override can use is the name without hyphens.
func (b *DefaultBundler) EnabledOverride(componentName string, provider recipe.DataProvider) (enabled, set bool, err error) {
	overrides := b.getValueOverridesForComponent(componentName, provider)
	if overrides == nil {
		return false, false, nil
	}
	val, ok := overrides["enabled"]
	if !ok {
		return false, false, nil
	}
	parsed, parseErr := strconv.ParseBool(val)
	if parseErr != nil {
		return false, false, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			"invalid --set enabled value", parseErr,
			map[string]any{errCtxKeyComponent: componentName, "value": val})
	}
	return parsed, true, nil
}

// schedulingPathPolicy is the per-path policy the bundler applies during
// node-scheduling injection. It is derived from the recipe overlay's
// inline overrides (componentRefs[].overrides) and CLI --set values; the
// component's default valuesFile is intentionally NOT consulted so a
// chart-default toleration shipped in values.yaml (e.g., kueue's
// `controllerManager.tolerations: [{Exists}]`) does not silently turn
// --system-node-toleration into a no-op.
type schedulingPathPolicy struct {
	// optOut paths are populated by the overlay/--set with an explicitly
	// empty value (empty slice for tolerations, empty map for selectors).
	// Injection is skipped entirely — e.g. kind.yaml's
	// `daemonsets.tolerations: []` keeps GPU operands off the
	// control-plane by letting the chart default kick in.
	optOut map[string]struct{}
	// appendMode paths are populated by the overlay/--set with a
	// NON-empty toleration list — the overlay's intent is "ALSO tolerate
	// these", so CLI tolerations augment the overlay list rather than
	// replace it (e.g. bcm.yaml's `controller.tolerations` for the
	// BCM-master taints must coexist with the KWOK system-pool taint
	// passed via --system-node-toleration). Appended entries are deduplicated.
	appendMode map[string]struct{}
}

// computeSchedulingPathPolicy classifies every registry-declared scheduling
// path for the component into optOut / appendMode / (implicit) replace.
func (b *DefaultBundler) computeSchedulingPathPolicy(ref *recipe.ComponentRef, provider recipe.DataProvider, setOverrides map[string]string) schedulingPathPolicy {
	if ref == nil {
		return schedulingPathPolicy{}
	}
	registry, err := recipe.GetComponentRegistryFor(provider)
	if err != nil {
		return schedulingPathPolicy{}
	}
	comp := registry.Get(ref.Name)
	if comp == nil {
		return schedulingPathPolicy{}
	}
	allPaths := make([]string, 0, 16)
	allPaths = append(allPaths, comp.GetSystemNodeSelectorPaths()...)
	allPaths = append(allPaths, comp.GetSystemTolerationPaths()...)
	allPaths = append(allPaths, comp.GetAcceleratedNodeSelectorPaths()...)
	allPaths = append(allPaths, comp.GetAcceleratedTolerationPaths()...)
	allPaths = append(allPaths, comp.GetWorkloadSelectorPaths()...)
	return classifySchedulingPaths(ref.Overrides, setOverrides, allPaths)
}

// classifySchedulingPaths returns the opt-out / append classification for
// the given dot-notation paths. A path is opt-out when the overlay or --set
// resolves it to an empty slice/map; append when it resolves to a non-empty
// value; otherwise unclassified (treated as replace by the caller).
func classifySchedulingPaths(overrides map[string]any, setOverrides map[string]string, paths []string) schedulingPathPolicy {
	policy := schedulingPathPolicy{
		optOut:     make(map[string]struct{}),
		appendMode: make(map[string]struct{}),
	}
	for _, p := range paths {
		val, hasOverlay := valuepath.Get(overrides, p)
		_, hasSet := setOverrides[p]
		if !hasOverlay && !hasSet {
			continue
		}
		// Opt-out is gated on the OVERLAY only: --set passes string values
		// that cannot meaningfully represent a "no tolerations" sentinel
		// (an empty-list overlay literal is the canonical opt-out gesture).
		if hasOverlay && isEmptyOverlayValue(val) {
			policy.optOut[p] = struct{}{}
			continue
		}
		policy.appendMode[p] = struct{}{}
	}
	return policy
}

// isEmptyOverlayValue reports whether v is the recipe author's deliberate
// "no value here" sentinel — an empty slice/map, an explicit nil, or any
// representation that yields zero entries. Used to detect opt-out semantics
// (kind.yaml's `daemonsets.tolerations: []`).
func isEmptyOverlayValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	case map[any]any:
		return len(x) == 0
	default:
		return false
	}
}

// isNonEmptyMap reports whether v is a map with at least one entry. Accepts
// both map[string]any and the map[any]any shape a generic YAML/JSON decode
// produces for a nested object, so a selector an SDK caller places directly
// as an override without first normalizing its key type still counts.
func isNonEmptyMap(v any) bool {
	switch x := v.(type) {
	case map[string]any:
		return len(x) > 0
	case map[any]any:
		return len(x) > 0
	default:
		return false
	}
}

// filterPaths returns paths not present in skip.
func filterPaths(paths []string, skip map[string]struct{}) []string {
	if len(paths) == 0 || len(skip) == 0 {
		return paths
	}
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if _, blocked := skip[p]; !blocked {
			out = append(out, p)
		}
	}
	return out
}

// splitPaths partitions paths into (append-mode, replace-mode) based on
// policy.appendMode. Opt-out paths must already be filtered out by the caller.
func splitPaths(paths []string, appendMode map[string]struct{}) (appendPaths, replacePaths []string) {
	for _, p := range paths {
		if _, ok := appendMode[p]; ok {
			appendPaths = append(appendPaths, p)
		} else {
			replacePaths = append(replacePaths, p)
		}
	}
	return
}

// applyTolerationPaths writes tolerations to paths under the policy: opt-out
// paths are skipped, append-mode paths are appended to, the rest replaced.
func applyTolerationPaths(values map[string]any, tolerations []corev1.Toleration, paths []string, policy schedulingPathPolicy) {
	if len(tolerations) == 0 {
		return
	}
	paths = filterPaths(paths, policy.optOut)
	if len(paths) == 0 {
		return
	}
	appendPaths, replacePaths := splitPaths(paths, policy.appendMode)
	if len(replacePaths) > 0 {
		component.ApplyTolerationsOverrides(values, tolerations, replacePaths...)
	}
	if len(appendPaths) > 0 {
		component.AppendTolerationsOverrides(values, tolerations, appendPaths...)
	}
}

// pathSet returns paths as a set, in the shape filterPaths takes for skip.
func pathSet(paths []string) map[string]struct{} {
	if len(paths) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		set[p] = struct{}{}
	}
	return set
}

// applyNodeSchedulingOverrides applies node selectors and tolerations to component values.
// Uses the component registry to determine the correct paths for each component.
// The provider argument scopes the registry lookup to the recipe's bound DataProvider;
// a nil provider falls back to the package-global registry via GetComponentRegistryFor.
//
// The policy argument carries the per-path opt-out / append classification
// computed once by resolveComponentValues. opt-out paths are
// skipped entirely; append-mode paths receive CLI tolerations appended to
// whatever the overlay already wrote (so bcm.yaml's BCM-master tolerations
// coexist with --system-node-toleration); other paths use REPLACE semantics.
// A toleration path declared under both tiers (component.SharedTolerationPaths)
// is written once with component.SharedTolerations, so NFD's worker DaemonSet
// tolerates both system and GPU taints (#3135).
//
// Does not enforce requireNodeSelector: a later --set-json/--set-file
// override can null out an injected selector, so validateRequiredNodeSelectors
// checks the final value instead.
func (b *DefaultBundler) applyNodeSchedulingOverrides(componentName string, values map[string]any, provider recipe.DataProvider, policy schedulingPathPolicy) {
	if b.Config == nil {
		return
	}

	// Get component configuration from registry
	registry, err := recipe.GetComponentRegistryFor(provider)
	if err != nil {
		slog.Debug("failed to load component registry for node scheduling",
			"error", err,
			"component", componentName,
		)
		return
	}

	comp := registry.Get(componentName)
	if comp == nil {
		return // Unknown component, skip
	}

	// Apply system node selector. NodeSelector uses REPLACE semantics even
	// for overlay-set non-empty values — no current overlay sets selector
	// paths, and the cuj1-training contract assumes CLI replaces.
	nodeSelector := b.Config.SystemNodeSelector()
	if systemPaths := filterPaths(comp.GetSystemNodeSelectorPaths(), policy.optOut); len(systemPaths) > 0 {
		if len(nodeSelector) > 0 {
			component.ApplyNodeSelectorOverrides(values, nodeSelector, systemPaths...)
		}
	}

	// Tolerations: a path declared under both tiers is written once with the
	// union (after the accelerated pass); every other path gets its tier's list.
	systemTols := b.Config.SystemNodeTolerations()
	acceleratedTols := b.Config.AcceleratedNodeTolerations()
	systemTolPaths := comp.GetSystemTolerationPaths()
	acceleratedTolPaths := comp.GetAcceleratedTolerationPaths()
	shared := component.SharedTolerationPaths(systemTolPaths, acceleratedTolPaths)
	sharedSet := pathSet(shared)
	applyTolerationPaths(values, systemTols, filterPaths(systemTolPaths, sharedSet), policy)

	// Apply accelerated node selector
	acceleratedSelector := b.Config.AcceleratedNodeSelector()
	if acceleratedPaths := filterPaths(comp.GetAcceleratedNodeSelectorPaths(), policy.optOut); len(acceleratedPaths) > 0 {
		if len(acceleratedSelector) > 0 {
			component.ApplyNodeSelectorOverrides(values, acceleratedSelector, acceleratedPaths...)
		}
	}

	applyTolerationPaths(values, acceleratedTols, filterPaths(acceleratedTolPaths, sharedSet), policy)

	applyTolerationPaths(values, component.SharedTolerations(systemTols, acceleratedTols), shared, policy)

	// Apply workload selector
	if workloadSelector := b.Config.WorkloadSelector(); len(workloadSelector) > 0 {
		if paths := filterPaths(comp.GetWorkloadSelectorPaths(), policy.optOut); len(paths) > 0 {
			component.ApplyNodeSelectorOverrides(values, workloadSelector, paths...)
		}
	}

	// Apply workload-gate taint (as string format for nodewright-operator)
	if taint := b.Config.WorkloadGateTaint(); taint != nil {
		if paths := comp.GetAcceleratedTaintStrPaths(); len(paths) > 0 {
			taintStr := taint.ToString()
			overrides := make(map[string]string, len(paths))
			for _, path := range paths {
				overrides[path] = taintStr
			}
			if err := component.ApplyMapOverrides(values, overrides); err != nil {
				slog.Warn("failed to apply workload-gate taint",
					"component", componentName,
					"error", err,
				)
			}
		}
	}

	// Apply estimated node count to paths in nodeScheduling.nodeCountPaths.
	// ApplyMapOverrides uses convertMapValue, so numeric strings become ints in the values map; Helm gets integer type.
	if n := b.Config.EstimatedNodeCount(); n > 0 {
		if paths := comp.GetNodeCountPaths(); len(paths) > 0 {
			valStr := strconv.Itoa(n)
			overrides := make(map[string]string, len(paths))
			for _, path := range paths {
				overrides[path] = valStr
			}
			if err := component.ApplyMapOverrides(values, overrides); err != nil {
				// Failure is logged only; consider surfacing in bundle output in a future iteration.
				slog.Warn("failed to apply estimated node count",
					"component", componentName,
					"error", err,
				)
			}
		}
	}

	// Apply storage class to all registry-declared storageClassPaths, but only when the path
	// was not explicitly set via a per-component --set override. Overlay/default values in the
	// values map must not block injection; only CLI --set inputs take precedence.
	if sc := b.Config.StorageClass(); sc != "" {
		if paths := comp.GetStorageClassPaths(); len(paths) > 0 {
			explicitOverrides := b.getValueOverridesForComponent(componentName, provider)
			overrides := make(map[string]string, len(paths))
			for _, path := range paths {
				if _, isExplicit := explicitOverrides[path]; !isExplicit {
					overrides[path] = sc
				}
			}
			if len(overrides) > 0 {
				if err := component.ApplyMapOverrides(values, overrides); err != nil {
					slog.Warn("failed to apply storage class",
						"component", componentName,
						"error", err,
					)
				}
			}
		}
	}
}

// validateRequiredNodeSelectors returns an error if a component's registry
// entry sets requireNodeSelector, or sets requireNodeSelectorIfStorageClassSet
// with a storage class already configured (SchedulingPaths), but the
// resolved value at one of its non-opted-out node-selector paths is empty
// or missing.
//
// Must run after every override in resolveComponentValues, including
// --set-json/--set-file, which can null out a selector that
// applyNodeSchedulingOverrides already injected.
func (b *DefaultBundler) validateRequiredNodeSelectors(componentName string, values map[string]any, provider recipe.DataProvider, policy schedulingPathPolicy) error {
	registry, err := recipe.GetComponentRegistryFor(provider)
	if err != nil {
		// Unlike applyNodeSchedulingOverrides' best-effort injection, a
		// registry that fails to load leaves requireNodeSelector
		// unconfirmed either way. Fail closed instead of silently
		// skipping enforcement.
		return errors.WrapWithContext(errors.ErrCodeInternal,
			"failed to load component registry for required node selector validation",
			err,
			map[string]any{errCtxKeyComponent: componentName})
	}
	comp := registry.Get(componentName)
	if comp == nil {
		return nil
	}

	if comp.RequireSystemNodeSelector() ||
		(comp.RequireSystemNodeSelectorIfStorageClassSet() && componentHasConfiguredStorageClass(comp, values)) {

		if err := requireNonEmptyNodeSelectors(componentName, values,
			filterPaths(comp.GetSystemNodeSelectorPaths(), policy.optOut),
			"--system-node-selector"); err != nil {
			return err
		}
	}
	if comp.RequireAcceleratedNodeSelector() ||
		(comp.RequireAcceleratedNodeSelectorIfStorageClassSet() && componentHasConfiguredStorageClass(comp, values)) {

		if err := requireNonEmptyNodeSelectors(componentName, values,
			filterPaths(comp.GetAcceleratedNodeSelectorPaths(), policy.optOut),
			"--accelerated-node-selector"); err != nil {
			return err
		}
	}
	return nil
}

// componentHasConfiguredStorageClass reports whether any of comp's
// StorageClassPaths or SharedStorageClassPaths paths resolve to a
// configured value in values.
func componentHasConfiguredStorageClass(comp *recipe.ComponentConfig, values map[string]any) bool {
	paths := make([]string, 0, len(comp.GetStorageClassPaths())+len(comp.GetSharedStorageClassPaths()))
	paths = append(paths, comp.GetStorageClassPaths()...)
	paths = append(paths, comp.GetSharedStorageClassPaths()...)
	for _, path := range paths {
		if hasConfiguredStorageClass(values, path) {
			return true
		}
	}
	return false
}

// requireNonEmptyNodeSelectors returns an error naming every path in paths
// whose value in values is empty or not a map. Returns nil if paths is empty.
func requireNonEmptyNodeSelectors(componentName string, values map[string]any, paths []string, flagName string) error {
	var empty []string
	for _, path := range paths {
		val, ok := valuepath.Get(values, path)
		if !ok || !isNonEmptyMap(val) {
			empty = append(empty, path)
		}
	}
	if len(empty) == 0 {
		return nil
	}
	return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
		"component %q requires %s to be set (paths: %s); "+
			"pass a selector, opt this component's paths out with an explicit empty overlay "+
			"override, or check whether a later --set-json/--set-file override cleared it",
		componentName, flagName, strings.Join(empty, ", ")))
}

// applySharedStorageClassOverride injects the dedicated RWX StorageClass
// without allowing the generic, commonly RWO-only class to leak into shared
// filesystem PVCs.
func (b *DefaultBundler) applySharedStorageClassOverride(
	componentName string,
	values map[string]any,
	provider recipe.DataProvider,
) error {

	if b.Config == nil || b.Config.SharedStorageClass() == "" {
		return nil
	}
	registry, err := recipe.GetComponentRegistryFor(provider)
	if err != nil {
		return errors.WrapWithContext(errors.ErrCodeInternal,
			"failed to load component registry for shared storage",
			err,
			map[string]any{errCtxKeyComponent: componentName})
	}
	comp := registry.Get(componentName)
	if comp == nil || len(comp.GetSharedStorageClassPaths()) == 0 {
		return nil
	}

	explicitOverrides := b.getValueOverridesForComponent(componentName, provider)
	overrides := make(map[string]string, len(comp.GetSharedStorageClassPaths()))
	for _, path := range comp.GetSharedStorageClassPaths() {
		if _, isExplicit := explicitOverrides[path]; !isExplicit {
			overrides[path] = b.Config.SharedStorageClass()
		}
	}
	if len(overrides) == 0 {
		return nil
	}
	if err := component.ApplyMapOverrides(values, overrides); err != nil {
		return errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			"failed to apply shared storage class",
			err,
			map[string]any{errCtxKeyComponent: componentName})
	}
	return nil
}

// warnMissingStorageClassForPVCs emits a bundle note when a rendered component creates
// a PVC but leaves storageClassName unset, causing Kubernetes to rely on the
// target cluster's default StorageClass.
// dynamicPathSetFor returns the set of value paths declared as dynamic for
// componentName. Dynamic paths are excluded from scheduling injection so that
// the path stays absent from values entirely rather than carrying a baked-in
// value, letting operators supply tolerations at install time without
// rebuilding the bundle. See #1371.
func (b *DefaultBundler) dynamicPathSetFor(componentName string, provider recipe.DataProvider) map[string]struct{} {
	if b.Config == nil || !b.Config.HasDynamicValues() {
		return nil
	}
	registry, err := recipe.GetComponentRegistryFor(provider)
	if err != nil {
		slog.Debug("dynamicPathSetFor: failed to load registry, dynamic opt-out disabled",
			"component", componentName,
			"error", err,
		)
		return nil
	}
	raw := b.Config.DynamicValues()
	pathSet := make(map[string]struct{})
	for key, paths := range raw {
		comp := registry.GetByOverrideKey(key)
		if comp == nil {
			slog.Warn("dynamicPathSetFor: unresolved --dynamic override key, toleration will be baked in",
				"key", key,
				"component", componentName,
			)
			continue
		}
		if comp.Name != componentName {
			continue
		}
		for _, p := range paths {
			pathSet[p] = struct{}{}
		}
	}
	if len(pathSet) == 0 {
		return nil
	}
	return pathSet
}

// rejectDynamicRequiredNodeSelectorPaths returns an error if a path in
// dynPaths equals, contains, or is contained by one of componentName's
// required node selector paths, since --dynamic would defer that path to
// install time.
func (b *DefaultBundler) rejectDynamicRequiredNodeSelectorPaths(componentName string, provider recipe.DataProvider, dynPaths map[string]struct{}) error {
	registry, err := recipe.GetComponentRegistryFor(provider)
	if err != nil {
		return errors.WrapWithContext(errors.ErrCodeInternal,
			"failed to load component registry for dynamic node selector validation",
			err,
			map[string]any{errCtxKeyComponent: componentName})
	}
	comp := registry.Get(componentName)
	if comp == nil {
		return nil
	}

	var conflicts []string
	seen := make(map[string]struct{})
	// A dynamic override on an ancestor (e.g. prometheus.prometheusSpec) or a
	// descendant (e.g. prometheus.prometheusSpec.nodeSelector.disktype) of a
	// required path moves the required value into install-time control the
	// same way an exact-path override does, so intersectingPaths treats
	// either direction as a conflict, not just an exact match.
	addConflicts := func(paths []string) {
		for _, p := range intersectingPaths(paths, dynPaths) {
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			conflicts = append(conflicts, p)
		}
	}
	// Reject regardless of whether a storage class ends up configured for
	// RequireNodeSelectorIfStorageClassSet. A --dynamic path bypasses
	// validateRequiredNodeSelectors unconditionally by merging into
	// policy.optOut, so this is the only gate closing that loophole if a
	// storage class is configured now or added later without rebuilding
	// the bundle.
	if comp.RequireSystemNodeSelector() || comp.RequireSystemNodeSelectorIfStorageClassSet() {
		addConflicts(comp.GetSystemNodeSelectorPaths())
	}
	if comp.RequireAcceleratedNodeSelector() || comp.RequireAcceleratedNodeSelectorIfStorageClassSet() {
		addConflicts(comp.GetAcceleratedNodeSelectorPaths())
	}
	// A --dynamic override on the storage-class path removes its value
	// from values before componentHasConfiguredStorageClass evaluates it,
	// so the conditional flags could never fire once an operator defers
	// the storage class to install time.
	if comp.RequireSystemNodeSelectorIfStorageClassSet() || comp.RequireAcceleratedNodeSelectorIfStorageClassSet() {
		addConflicts(comp.GetStorageClassPaths())
		addConflicts(comp.GetSharedStorageClassPaths())
	}
	if len(conflicts) == 0 {
		return nil
	}
	return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
		"component %q cannot use --dynamic on %s. This component requires a real "+
			"node selector at bundle time, not one deferred to install time",
		componentName, strings.Join(conflicts, ", ")))
}

// intersectingPaths returns the paths in paths that equal, contain, or are
// contained by a path in set, preserving paths' order. Returns nil if
// either is empty.
func intersectingPaths(paths []string, set map[string]struct{}) []string {
	if len(paths) == 0 || len(set) == 0 {
		return nil
	}
	var out []string
	for _, p := range paths {
		for dyn := range set {
			if valuePathsIntersect(p, dyn) {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

func (r *bundleRun) warnMissingStorageClassForPVCs(ctx context.Context, recipeResult *recipe.RecipeResult, componentValues map[string]map[string]any) error {
	if r.Config == nil {
		return nil
	}

	registry, err := recipe.GetComponentRegistryFor(recipeResult.DataProvider())
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			"failed to load component registry for storage class warnings")
	}

	for _, ref := range recipeResult.ComponentRefs {
		if err := ctx.Err(); err != nil {
			return errors.Wrap(errors.ErrCodeTimeout,
				"context cancelled during storage class warning evaluation", err)
		}

		comp := registry.Get(ref.Name)
		if comp == nil {
			continue
		}

		values := componentValues[ref.Name]
		if values == nil {
			continue
		}

		for _, path := range comp.GetStorageClassPaths() {
			if !storageClassPathHasPVCSpec(values, path) || hasConfiguredStorageClass(values, path) {
				continue
			}

			msg := fmt.Sprintf(
				"%s renders a PVC without storageClassName at %s; set --storage-class <name> or --set %s:%s=<name> to avoid relying on the cluster default StorageClass",
				ref.Name,
				path,
				ref.Name,
				path,
			)
			r.appendWarning(warnStorageClassUnresolved, ref.Name, msg)
			slog.Warn("component PVC storageClassName is unset",
				"component", ref.Name,
				"path", path,
			)
		}
	}

	return nil
}

// agentgateway component name and the value path that renders into the
// inference-gateway Service's spec.loadBalancerSourceRanges.
const (
	agentgatewayComponentName    = "agentgateway"
	agentgatewaySourceRangesPath = "allowedSourceRanges"
	agentgatewayServiceTypePath  = "serviceType"
	agentgatewayServiceTypeLB    = "LoadBalancer"
)

// agentgatewayServiceTypes are the Service types the inference-gateway
// manifest accepts in serviceType; the comparison is case-sensitive, as the
// apiserver's is.
var agentgatewayServiceTypes = []string{agentgatewayServiceTypeLB, "ClusterIP", "NodePort"}

// agentgatewayDefaultSourceRanges is the private-by-default scope applied to the
// inference-gateway LoadBalancer when the operator supplies no allowedSourceRanges
// (and does not override it via a recipe componentRef). These are the RFC1918
// private ranges: they keep the gateway reachable from inside the cluster/VPC and
// from privately-routed peers, while denying the public internet (which includes
// VPN egress that presents a public source IP). Operators open specific public
// clients with --set-json agentgateway:allowedSourceRanges='["<cidr>"]', or
// expose it publicly with ["0.0.0.0/0"]. This is deliberately generic (not a
// customer-specific network) to avoid firewalling every deployment to one site.
// To flip to a deny-all default instead, replace this with a single unreachable
// CIDR such as "255.255.255.255/32". See #1373.
var agentgatewayDefaultSourceRanges = []string{
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
}

// agentgatewayExposure classifies how the agentgateway.allowedSourceRanges
// value scopes the inference-gateway LoadBalancer.
type agentgatewayExposure int

const (
	// exposureScoped: a non-empty list of valid CIDRs, none of them an
	// any-source range. The LoadBalancer is locked to trusted networks.
	exposureScoped agentgatewayExposure = iota
	// exposureOpen: a non-empty list that includes an any-source CIDR
	// (0.0.0.0/0 or ::/0) — a deliberate, explicit public opt-in.
	exposureOpen
	// exposureUnset: the value is missing or an empty list. Kubernetes treats
	// an empty loadBalancerSourceRanges as allow-all, so this would render an
	// internet-facing gateway by default.
	exposureUnset
	// exposureInvalid: the value is not a list of valid CIDR strings (e.g. a
	// bare scalar from a mistaken --set, a non-string entry, or an
	// unparseable CIDR) and would render an invalid Service.
	exposureInvalid
)

// resolveAgentgatewayExposure enforces a private-by-default posture for the
// agentgateway inference-gateway LoadBalancer. Kubernetes treats an empty
// loadBalancerSourceRanges as allow-all (0.0.0.0/0), so when the operator
// supplies no allowedSourceRanges (and no recipe componentRef override),
// emitting nothing would silently expose the gateway to the whole internet.
// Instead this injects a private RFC1918 default (see
// agentgatewayDefaultSourceRanges) into the merged values so the deployed
// gateway denies the public internet while staying reachable from inside the
// cluster/VPC. Operators scope to specific public clients via
// --set-json agentgateway:allowedSourceRanges='["<cidr>"]'; an explicit
// any-source opt-in is still permitted but logged loudly; an invalid value is
// rejected. It mutates componentValues only in the unset case. See #1373.
func (r *bundleRun) resolveAgentgatewayExposure(componentValues map[string]map[string]any) error {
	values := componentValues[agentgatewayComponentName]
	if values == nil {
		return nil
	}

	serviceType, err := agentgatewayServiceType(values)
	if err != nil {
		return err
	}
	if serviceType != "" && serviceType != agentgatewayServiceTypeLB {
		return r.noteAgentgatewayNonLBService(values, serviceType)
	}

	state, detail := classifyAgentgatewaySourceRanges(values, agentgatewaySourceRangesPath)
	switch state {
	case exposureScoped:
		return nil

	case exposureOpen:
		// Deliberate, explicit public opt-in: allowed, but logged loudly and
		// surfaced as a bundle warning so it is never silent.
		msg := fmt.Sprintf(
			"%s: inference-gateway is explicitly opened to the entire internet "+
				"(%s includes an any-source CIDR such as 0.0.0.0/0). This is a deliberate opt-in; "+
				"scope it to trusted networks unless public exposure is intended.",
			agentgatewayComponentName, agentgatewaySourceRangesPath,
		)
		r.appendWarning(warnGatewaySourceRangesAnySource, agentgatewayComponentName, msg)
		slog.Warn("agentgateway inference-gateway is explicitly opened via an any-source CIDR (deliberate public opt-in)",
			"component", agentgatewayComponentName,
			"path", agentgatewaySourceRangesPath,
		)
		return nil

	case exposureInvalid:
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"%s: %s must be a list of CIDR strings (%s); set it via "+
				"--set-json %s:%s='[\"<cidr>\"]' — a bare --set value renders an invalid Service",
			agentgatewayComponentName, agentgatewaySourceRangesPath, detail,
			agentgatewayComponentName, agentgatewaySourceRangesPath,
		))

	case exposureUnset:
		// Private-by-default: inject RFC1918 ranges so the gateway is never
		// emitted open to 0.0.0.0/0 without an explicit operator choice.
		ranges := make([]any, len(agentgatewayDefaultSourceRanges))
		for i, r := range agentgatewayDefaultSourceRanges {
			ranges[i] = r
		}
		values[agentgatewaySourceRangesPath] = ranges
		r.appendWarning(warnGatewaySourceRangesDefaulted, agentgatewayComponentName, fmt.Sprintf(
			"%s: %s was not set; defaulting the inference-gateway to private ranges (%s) so it is "+
				"not exposed to the public internet. To allow specific public clients (e.g. a corporate VPN), "+
				"set --set-json %s:%s='[\"<cidr>\"]'; to expose it publicly, use [\"0.0.0.0/0\"]. "+
				"See docs/user/component-catalog.md.",
			agentgatewayComponentName, agentgatewaySourceRangesPath,
			strings.Join(agentgatewayDefaultSourceRanges, ", "),
			agentgatewayComponentName, agentgatewaySourceRangesPath,
		))
		slog.Info("defaulting agentgateway inference-gateway to private source ranges (allowedSourceRanges unset)",
			"component", agentgatewayComponentName,
			"path", agentgatewaySourceRangesPath,
			"ranges", agentgatewayDefaultSourceRanges,
		)
		return nil

	default:
		return errors.New(errors.ErrCodeInternal, fmt.Sprintf(
			"unhandled agentgateway exposure state %d", state))
	}
}

// agentgatewayServiceType returns the validated serviceType value, or "" when
// it is unset or empty. Anything but a string naming one of
// agentgatewayServiceTypes is rejected, so a typo such as "clusterip" fails
// bundle generation instead of rendering a Service the apiserver refuses.
func agentgatewayServiceType(values map[string]any) (string, error) {
	v, ok := valuepath.Get(values, agentgatewayServiceTypePath)
	if !ok || v == nil {
		return "", nil
	}
	s, isString := v.(string)
	if !isString {
		return "", errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"%s: %s must be a string, got %T", agentgatewayComponentName, agentgatewayServiceTypePath, v))
	}
	if s == "" {
		return "", nil
	}
	if !slices.Contains(agentgatewayServiceTypes, s) {
		return "", errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"%s: %s %q is not one of %s (case-sensitive)",
			agentgatewayComponentName, agentgatewayServiceTypePath, s, strings.Join(agentgatewayServiceTypes, ", ")))
	}
	return s, nil
}

// agentgatewayNonLBReach describes who can reach the inference-gateway for a
// non-LoadBalancer Service type, since no source-range filter applies there.
func agentgatewayNonLBReach(serviceType string) string {
	if serviceType == "NodePort" {
		return "A NodePort is reachable by every client that can reach a node, so restrict access " +
			"with network policy or a firewall."
	}
	return "The gateway is reachable only from inside the cluster."
}

// noteAgentgatewayNonLBService records that allowedSourceRanges does not apply
// when serviceType is not LoadBalancer: loadBalancerSourceRanges is a
// LoadBalancer-only Service field, so the manifest renders no ranges and the
// private-by-default injection is skipped. Ranges the operator passed
// explicitly are reported as a warning because they will not take effect.
func (r *bundleRun) noteAgentgatewayNonLBService(values map[string]any, serviceType string) error {
	state, detail := classifyAgentgatewaySourceRanges(values, agentgatewaySourceRangesPath)
	switch state {
	case exposureInvalid:
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"%s: %s must be a list of CIDR strings (%s)",
			agentgatewayComponentName, agentgatewaySourceRangesPath, detail))
	case exposureScoped, exposureOpen:
		r.appendWarning(warnGatewaySourceRangesIgnored, agentgatewayComponentName, fmt.Sprintf(
			"%s: %s is set but %s is %s; loadBalancerSourceRanges applies only to a LoadBalancer "+
				"Service, so the inference-gateway renders without them. %s",
			agentgatewayComponentName, agentgatewaySourceRangesPath, agentgatewayServiceTypePath, serviceType,
			agentgatewayNonLBReach(serviceType)))
		slog.Warn("agentgateway allowedSourceRanges ignored for a non-LoadBalancer inference-gateway Service",
			"component", agentgatewayComponentName,
			"serviceType", serviceType,
		)
	case exposureUnset:
		r.appendWarning(warnGatewaySourceRangesNotDefaulted, agentgatewayComponentName, fmt.Sprintf(
			"%s: %s is %s, so the inference-gateway Service is not a LoadBalancer and %s does not apply; "+
				"the private-by-default source ranges are not injected. %s",
			agentgatewayComponentName, agentgatewayServiceTypePath, serviceType, agentgatewaySourceRangesPath,
			agentgatewayNonLBReach(serviceType)))
		slog.Info("agentgateway inference-gateway Service is not a LoadBalancer; skipping source-range default",
			"component", agentgatewayComponentName,
			"serviceType", serviceType,
		)
	default:
		return errors.New(errors.ErrCodeInternal, fmt.Sprintf(
			"unhandled agentgateway exposure state %d", state))
	}
	return nil
}

// classifyAgentgatewaySourceRanges inspects the value at path and reports how it
// scopes the LoadBalancer. The detail string is populated only for
// exposureInvalid to explain why the value was rejected. See #1373.
func classifyAgentgatewaySourceRanges(values map[string]any, path string) (agentgatewayExposure, string) {
	v, ok := valuepath.Get(values, path)
	if !ok || v == nil {
		return exposureUnset, ""
	}

	var items []string
	switch list := v.(type) {
	case []any:
		items = make([]string, 0, len(list))
		for _, e := range list {
			s, ok := e.(string)
			if !ok {
				return exposureInvalid, fmt.Sprintf("entry %v is not a string", e)
			}
			items = append(items, s)
		}
	case []string:
		items = list
	default:
		return exposureInvalid, fmt.Sprintf("got %T, not a list", v)
	}

	if len(items) == 0 {
		return exposureUnset, ""
	}

	hasAnySource := false
	for _, r := range items {
		if !netutil.IsValidCIDR(r) {
			return exposureInvalid, fmt.Sprintf("%q is not a valid CIDR", r)
		}
		if netutil.IsAnySourceCIDR(r) {
			hasAnySource = true
		}
	}
	if hasAnySource {
		return exposureOpen, ""
	}
	return exposureScoped, ""
}

func storageClassPathHasPVCSpec(values map[string]any, path string) bool {
	parentPath, ok := storageClassPathParent(path)
	if !ok {
		return false
	}

	parent, ok := valuepath.Get(values, parentPath)
	if !ok || parent == nil {
		return false
	}
	_, ok = parent.(map[string]any)
	return ok
}

func storageClassPathParent(path string) (string, bool) {
	idx := strings.LastIndex(path, ".")
	if idx <= 0 {
		return "", false
	}
	return path[:idx], true
}

func hasConfiguredStorageClass(values map[string]any, path string) bool {
	value, ok := valuepath.Get(values, path)
	if !ok || value == nil {
		return false
	}

	if s, ok := value.(string); ok {
		return strings.TrimSpace(s) != ""
	}
	return true
}

// warningNotePrefix starts every warning line in the deployment notes.
const warningNotePrefix = "Warning: "

// appendWarning adds a warning to the deployment notes and to the warnings
// bundle-info.yaml records. component is the one recipe component to inspect
// or change to clear it, or "" for a bundle-wide warning.
func (r *bundleRun) appendWarning(code warningCode, component, message string) {
	r.appendWarningText(code, component, message, message)
}

// appendWarningText is appendWarning for a warning whose console text carries
// detail, such as an error string, that would make the record differ between
// runs with the same inputs.
func (r *bundleRun) appendWarningText(code warningCode, component, recordMessage, consoleMessage string) {
	if !strings.HasPrefix(consoleMessage, warningNotePrefix) {
		consoleMessage = warningNotePrefix + consoleMessage
	}
	r.warnings = append(r.warnings, consoleMessage)
	r.warningRecords = append(r.warningRecords, bundleinfo.Warning{
		Code:      string(code),
		Component: component,
		Message:   recordMessage,
	})
}

// runComponentValidations executes all component-specific validations registered in the registry.
// Collects warnings and errors based on validation severity. The iteration
// itself lives in validations.RunComponentValidationFindings, which the SDK
// bundle path (Client.BundleComponents) reaches through
// validations.RunComponentValidations, so both run the identical preflight.
func (r *bundleRun) runComponentValidations(ctx context.Context, recipeResult *recipe.RecipeResult) error {
	if r.Config == nil {
		return nil
	}

	findings, err := validations.RunComponentValidationFindings(ctx, recipeResult, r.Config)

	// Collect warnings, including any gathered before a blocking error.
	r.recordValidationFindings(findings)

	return err
}

// recordValidationFindings adds each validation finding as a warning.
func (r *bundleRun) recordValidationFindings(findings []validations.Finding) {
	for _, f := range findings {
		r.appendWarning(validationWarningCode(f), f.Component, f.Message)
	}
}

// componentValidationError preserves an already-coded validation failure
// (e.g. ErrCodeTimeout, ErrCodeInternal) instead of flattening every failure to
// ErrCodeInvalidRequest. A plain, uncoded error falls back to
// ErrCodeInvalidRequest — a component-validation failure is, by default, a
// problem with the request's effective values.
func componentValidationError(err error) error {
	return errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest,
		"component validation failed")
}

// copyDataFiles copies external data files from the --data directory into the bundle.
// Returns a list of relative paths to the copied files (e.g., "data/overrides.yaml").
// The provider argument supplies the LayeredDataProvider whose external directory is
// the source of truth; a nil provider falls back to the package-global provider so
// pre-WithDataProvider callers (legacy CLI path) still emit the same bundles.
// Only tracked files are copied, so a directory under --data with no files never
// reaches the bundle. A copied file keeps its execute bits.
func (r *bundleRun) copyDataFiles(ctx context.Context, dir string, provider recipe.DataProvider) ([]string, error) {
	if captured, ok := provider.(*recipe.ArtifactProvider); ok {
		inputs := captured.ArtifactInputs()
		copied := make([]string, 0, len(inputs))
		for name, data := range inputs {
			if err := ctx.Err(); err != nil {
				return nil, errors.WrapCtxErr(err, errors.ErrCodeTimeout, "copy captured artifact inputs")
			}
			relative := filepath.Join("data", name)
			destination, err := deployer.SafeJoin(dir, relative)
			if err != nil {
				return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "unsafe captured artifact input path", err)
			}
			if err := os.MkdirAll(filepath.Dir(destination), 0o750); err != nil {
				return nil, errors.Wrap(errors.ErrCodeInternal, "create captured artifact input directory", err)
			}
			if err := writeCapturedInput(destination, data); err != nil {
				return nil, errors.Wrap(errors.ErrCodeInternal, "write captured artifact input", err)
			}
			copied = append(copied, relative)
		}
		slices.Sort(copied)
		return copied, nil
	}

	if snapshot, ok := provider.(*recipe.CatalogSnapshot); ok {
		return copySnapshotDataFiles(ctx, dir, snapshot)
	}

	// Check if the bound provider is a LayeredDataProvider with external
	// files. A nil-interface receiver returns (nil, false) from the type
	// assertion without panicking — equivalent to no external data.
	layered, ok := provider.(*recipe.LayeredDataProvider)
	if !ok {
		return nil, nil // No external data
	}

	externalFiles := layered.ExternalFiles()
	if len(externalFiles) == 0 {
		return nil, nil
	}

	dataDir, joinErr := deployer.SafeJoin(dir, "data")
	if joinErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "unsafe data directory path", joinErr)
	}

	copiedFiles := make([]string, 0, len(externalFiles))
	for _, relPath := range externalFiles {
		dst, pathErr := deployer.SafeJoin(dataDir, relPath)
		if pathErr != nil {
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "unsafe external data path", pathErr)
		}
		// Reads the directory again, so an edit made after
		// RefuseCatalogCredentials ran is copied unchecked.
		data, readErr := layered.ReadExternalFile(ctx, relPath)
		if readErr != nil {
			return nil, errors.PropagateOrWrap(readErr, errors.ErrCodeInternal, "failed to read external data file")
		}
		info, statErr := os.Stat(filepath.Join(layered.ExternalDir(), filepath.FromSlash(relPath)))
		if statErr != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf("failed to inspect external data file %s", relPath), statErr)
		}
		if mkErr := os.MkdirAll(filepath.Dir(dst), 0755); mkErr != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal, "failed to create data directory", mkErr)
		}
		if writeErr := os.WriteFile(dst, data, 0666|info.Mode().Perm()&0111); writeErr != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf("failed to copy external data file %s", relPath), writeErr)
		}
		copiedFiles = append(copiedFiles, filepath.Join("data", relPath))
	}

	slog.Info("external data files copied into bundle", "count", len(copiedFiles))
	return copiedFiles, nil
}

// UnreadableFilesContextKey is the StructuredError.Context key under which Make
// lists, as a []string of paths in the catalog, the files that are read as an
// overlay or mixin and do not decode.
const UnreadableFilesContextKey = "unreadableFiles"

// RefuseCatalogCredentials returns an ErrCodeInvalidRequest error if a YAML or
// JSON file that Make would copy from provider into a bundle has a URL that can
// carry a credential, or is read as an overlay or mixin but does not decode and
// so cannot be checked. The error names every file with such a URL, or every
// unreadable file if there is none, and quotes no content.
func RefuseCatalogCredentials(ctx context.Context, provider recipe.DataProvider) error {
	var names []string
	var read func(context.Context, string) ([]byte, error)
	switch p := provider.(type) {
	case *recipe.ArtifactProvider:
		inputs := p.ArtifactInputs()
		names = slices.Sorted(maps.Keys(inputs))
		read = func(_ context.Context, name string) ([]byte, error) { return inputs[name], nil }
	case *recipe.CatalogSnapshot:
		names, read = p.ExternalFiles(), p.ReadExternalFile
	case *recipe.LayeredDataProvider:
		names, read = p.ExternalFiles(), p.ReadExternalFile
	}
	var found, unreadable []string
	for _, name := range names {
		if !fileformat.IsYAMLOrJSON(strings.ToLower(name)) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return errors.WrapCtxErr(err, errors.ErrCodeTimeout, "check external data files for credentials")
		}
		data, err := read(ctx, name)
		if err != nil {
			return errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to read external data file")
		}
		for _, field := range catalogCredentialFields(data) {
			found = append(found, fmt.Sprintf("%s in %q", field, name))
		}
		if recipe.UnreadableCatalogDocument(name, data) {
			unreadable = append(unreadable, name)
		}
	}
	if len(found) == 0 && len(unreadable) == 0 {
		return nil
	}
	if len(found) > 0 {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"the bundle would hold a copy of the catalog, and the catalog has a URL with a \"?\", or an \"@\" that is "+
				"not a plain ssh login such as git@host:org/repo. It can carry a credential, so the catalog is refused "+
				"and the value is not shown. Remove the user name, password and query from %s, even if the recipe does "+
				"not use the component. For a Kustomize source, set the git ref in the tag, and clone over ssh with a "+
				"key or give git the credential through a credential helper. To vendor a chart from a private https "+
				"repository, set %s, %s and %s where the bundle is made. Otherwise give the credential to the deployer, "+
				"or serve the chart from an OCI registry that helm is logged in to",
			strings.Join(found, ", "), defaults.EnvHelmRepositoryUsername, defaults.EnvHelmRepositoryPassword,
			defaults.EnvHelmRepositoryHost))
	}
	quoted := make([]string, 0, len(unreadable))
	for _, name := range unreadable {
		quoted = append(quoted, strconv.Quote(name))
	}
	return errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
		"the bundle would hold a copy of the catalog, and a file that AICR reads as an overlay or mixin does not decode, "+
			"so it cannot be checked for a credential. The catalog is refused and the content is not shown. Correct %s, "+
			"or move it out of the catalog if it is not an overlay or mixin, such as a chart template or an older bundle. "+
			"aicr recipe with the same catalog reports what is wrong",
		strings.Join(quoted, ", ")), map[string]any{UnreadableFilesContextKey: unreadable})
}

// catalogCredentialFields returns the chart repository, chart and Kustomize
// source fields in data that can carry a credential, each with its component,
// for a registry, overlay, mixin or recipe file. Other content has none.
func catalogCredentialFields(data []byte) []string {
	var found []string
	check := func(component, field, value string) {
		if !recipe.URLCarriesCredential(value) {
			return
		}
		if name := fmt.Sprintf("%s of component %q", field, component); !slices.Contains(found, name) {
			found = append(found, name)
		}
	}
	// AICR reads a JSON recipe with encoding/json, which accepts some files that
	// yaml.v3 does not, such as one with a repeated key or an escaped slash.
	for _, dec := range []interface{ Decode(v any) error }{
		yaml.NewDecoder(bytes.NewReader(data)), json.NewDecoder(bytes.NewReader(data)),
	} {
		for {
			var doc struct {
				Components    []recipe.ComponentConfig `yaml:"components" json:"components"`
				ComponentRefs []recipe.ComponentRef    `yaml:"componentRefs" json:"componentRefs"`
				Spec          struct {
					ComponentRefs []recipe.ComponentRef `yaml:"componentRefs" json:"componentRefs"`
				} `yaml:"spec" json:"spec"`
			}
			// Decode fills the fields that decode even when it returns an error
			// for one that does not. yaml.v3 can read on after a TypeError.
			err := dec.Decode(&doc)
			for i := range doc.Components {
				c := &doc.Components[i]
				check(c.Name, "helm.defaultRepository", c.Helm.DefaultRepository)
				check(c.Name, "helm.defaultChart", c.Helm.DefaultChart)
				check(c.Name, "kustomize.defaultSource", c.Kustomize.DefaultSource)
			}
			for _, ref := range slices.Concat(doc.ComponentRefs, doc.Spec.ComponentRefs) {
				check(ref.Name, "source", ref.Source)
				check(ref.Name, "chart", ref.Chart)
			}
			var typeErr *yaml.TypeError
			if err != nil && !stderrors.As(err, &typeErr) {
				break
			}
		}
	}
	return found
}

// copySnapshotDataFiles writes a snapshot's captured external files under
// dir/data, keeping each file's execute bits as copyDataFiles does for a
// LayeredDataProvider.
func copySnapshotDataFiles(ctx context.Context, dir string, snapshot *recipe.CatalogSnapshot) ([]string, error) {
	externalFiles := snapshot.ExternalFiles()
	if len(externalFiles) == 0 {
		return nil, nil
	}
	dataDir, joinErr := deployer.SafeJoin(dir, "data")
	if joinErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "unsafe data directory path", joinErr)
	}
	copiedFiles := make([]string, 0, len(externalFiles))
	for _, relPath := range externalFiles {
		dst, pathErr := deployer.SafeJoin(dataDir, relPath)
		if pathErr != nil {
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "unsafe external data path", pathErr)
		}
		data, readErr := snapshot.ReadExternalFile(ctx, relPath)
		if readErr != nil {
			return nil, errors.PropagateOrWrap(readErr, errors.ErrCodeInternal, "failed to read captured external data file")
		}
		if mkErr := os.MkdirAll(filepath.Dir(dst), 0755); mkErr != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal, "failed to create data directory", mkErr)
		}
		if writeErr := os.WriteFile(dst, data, 0666|snapshot.ExternalFileExecBits(relPath)); writeErr != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf("failed to copy external data file %s", relPath), writeErr)
		}
		copiedFiles = append(copiedFiles, filepath.Join("data", relPath))
	}
	slog.Info("external data files copied into bundle", "count", len(copiedFiles))
	return copiedFiles, nil
}

// writeCapturedInput creates destination with data. It fails if destination
// already exists.
func writeCapturedInput(destination string, data []byte) error {
	file, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "create captured artifact input", err)
	}
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if writeErr != nil {
		return errors.Wrap(errors.ErrCodeInternal, "write captured artifact input", writeErr)
	}
	if closeErr != nil {
		return errors.Wrap(errors.ErrCodeInternal, "close captured artifact input", closeErr)
	}
	return nil
}

// attestBundleAt signs the bundle checksums under dir and copies the binary
// attestation into the bundle, recording publishedDir as the statement's
// output directory. A bundle or bundle set is attested in its staging
// directory before it moves to publishedDir, and the signed provenance must
// name the path the bundle lives at, not the transient stage.
// dataFiles is the list of external data file paths (relative to bundle dir) to include
// in resolvedDependencies. Returns the list of attestation files added, or nil if skipped.
func (b *DefaultBundler) attestBundleAt(ctx context.Context, dir, publishedDir string, dataFiles []string, recipeResult *recipe.RecipeResult) ([]string, error) {
	dir = filepath.Clean(dir)
	publishedDir = filepath.Clean(publishedDir)
	if b.Attester == nil || b.Config == nil || !b.Config.Attest() {
		return nil, nil
	}
	if !b.Config.IncludeChecksums() {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"bundle attestation requires checksums to be enabled")
	}

	// Read checksums.txt and compute its digest
	checksumPath, joinErr := deployer.SafeJoin(dir, checksum.ChecksumFileName)
	if joinErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "unsafe checksum path", joinErr)
	}
	digest, err := attestation.ComputeFileDigestContext(ctx, checksumPath)
	if err != nil {
		return nil, errors.PropagateOrWrap(
			err, errors.ErrCodeInternal, "failed to compute bundle checksum digest")
	}

	// Build attestation subject with full SLSA metadata
	metadata := attestation.StatementMetadata{
		ToolVersion:   b.Config.Version(),
		OutputDir:     publishedDir,
		Deterministic: b.Config.Deterministic(),
	}

	if recipeResult != nil {
		if recipeResult.Criteria != nil {
			metadata.Recipe = recipeResult.Criteria.String()
		}
		components := make([]string, 0, len(recipeResult.ComponentRefs))
		for _, ref := range recipeResult.ComponentRefs {
			components = append(components, ref.Name)
		}
		metadata.Components = components
	}

	if len(dataFiles) > 0 {
		metadata.RecipeSource = "external"
	} else {
		metadata.RecipeSource = "embedded"
	}

	subject := attestation.AttestSubject{
		Name:     checksum.ChecksumFileName,
		Digest:   map[string]string{digestAlgoSHA256: digest},
		Metadata: metadata,
	}

	// Find and add binary attestation as a resolved dependency
	binaryPath, err := b.executablePath()
	if err == nil {
		binaryDigest, digestErr := attestation.ComputeFileDigestContext(ctx, binaryPath)
		if digestErr != nil {
			return nil, errors.PropagateOrWrap(
				digestErr, errors.ErrCodeInternal, "failed to compute binary dependency digest")
		}
		subject.ResolvedDependencies = append(subject.ResolvedDependencies, attestation.Dependency{
			URI:    fmt.Sprintf("file://%s", binaryPath),
			Digest: map[string]string{digestAlgoSHA256: binaryDigest},
		})
	}

	// Add data files as resolved dependencies
	for _, dataFile := range dataFiles {
		dataPath, pathErr := deployer.SafeJoin(dir, dataFile)
		if pathErr != nil {
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "unsafe data file path in attestation", pathErr)
		}
		dataDigest, digestErr := attestation.ComputeFileDigestContext(ctx, dataPath)
		if digestErr != nil {
			return nil, errors.PropagateOrWrap(
				digestErr, errors.ErrCodeInternal, "failed to compute external data dependency digest")
		}
		subject.ResolvedDependencies = append(subject.ResolvedDependencies, attestation.Dependency{
			URI:    fmt.Sprintf("file://%s", dataFile),
			Digest: map[string]string{digestAlgoSHA256: dataDigest},
		})
	}

	// Verify the binary attestation before signing, so a sidecar from another
	// build fails here rather than after an OIDC login and a transparency-log
	// entry for a bundle that is then discarded.
	binaryAttestData, err := b.binaryAttestation(ctx)
	if err != nil {
		return nil, err
	}

	// Sign
	bundleJSON, err := b.Attester.Attest(ctx, subject)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "bundle attestation failed")
	}

	// If attester returned nil (NoOp), nothing to write
	if bundleJSON == nil {
		return nil, nil
	}

	var attestFiles []string

	// Create attestation subdirectory
	attestDir, joinErr := deployer.SafeJoin(dir, attestation.AttestationDir)
	if joinErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "unsafe attestation directory path", joinErr)
	}
	if mkdirErr := os.MkdirAll(attestDir, 0755); mkdirErr != nil { //nolint:gosec // attestDir validated by SafeJoin
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to create attestation directory", mkdirErr)
	}

	// Write bundle attestation
	bundleAttestPath, joinErr := deployer.SafeJoin(dir, attestation.BundleAttestationFile)
	if joinErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "unsafe bundle attestation path", joinErr)
	}
	if writeErr := os.WriteFile(bundleAttestPath, bundleJSON, 0600); writeErr != nil { //nolint:gosec // path validated by SafeJoin
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to write bundle attestation", writeErr)
	}
	attestFiles = append(attestFiles, attestation.BundleAttestationFile)
	slog.Info("bundle attestation written",
		"path", filepath.Join(publishedDir, filepath.FromSlash(attestation.BundleAttestationFile)))

	if err := writeBinaryAttestation(dir, publishedDir, binaryAttestData); err != nil {
		return nil, err
	}
	attestFiles = append(attestFiles, attestation.BinaryAttestationFile)

	return attestFiles, nil
}

// binaryAttestation returns the running binary's attestation, verified: the
// injected bytes the caller already verified, or the sidecar next to the
// binary, verified here (REQ-6) against the CI identity and this binary's
// digest. The bytes returned are the bytes verified, so the copy written into
// the bundle cannot differ from them.
func (b *DefaultBundler) binaryAttestation(ctx context.Context) ([]byte, error) {
	if len(b.verifiedBinaryAttestation) > 0 {
		return b.verifiedBinaryAttestation, nil
	}

	binaryPath, execErr := b.executablePath()
	if execErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal,
			"could not resolve executable path; remove --attest to skip", execErr)
	}

	binaryAttestPath, findErr := attestation.FindBinaryAttestation(binaryPath)
	if findErr != nil {
		return nil, errors.Wrap(errors.ErrCodeNotFound,
			"binary attestation not found; reinstall from a release archive or remove --attest to skip", findErr)
	}

	binaryDigest, digestErr := checksum.SHA256RawContext(ctx, binaryPath)
	if digestErr != nil {
		return nil, errors.PropagateOrWrap(
			digestErr, errors.ErrCodeInternal, "failed to compute binary digest for provenance verification")
	}

	identityPattern := verifier.TrustedRepositoryPattern
	if b.Config.CertificateIdentityRegexp() != "" {
		identityPattern = b.Config.CertificateIdentityRegexp()
		if err := verifier.ValidateIdentityPattern(identityPattern); err != nil {
			return nil, err
		}
		slog.Warn("using custom certificate identity pattern for binary attestation — "+
			"bundle will not pass verification with default settings",
			"pattern", identityPattern)
	}

	binaryAttestData, readErr := verifier.ReadBinaryAttestation(ctx, binaryAttestPath)
	if readErr != nil {
		return nil, errors.PropagateOrWrap(readErr, errors.ErrCodeInternal,
			"binary attestation exists but cannot be read: "+binaryAttestPath)
	}

	verify := verifier.VerifyBinaryAttestationData
	if b.verifyBinary != nil {
		verify = b.verifyBinary
	}
	binaryBuilder, verifyErr := verify(ctx, binaryAttestData, identityPattern, binaryDigest)
	if verifyErr != nil {
		if stderrors.Is(verifyErr, errors.New(errors.ErrCodeTimeout, "")) {
			return nil, verifyErr
		}
		return nil, errors.Wrap(errors.ErrCodeUnauthorized,
			"binary attestation verification failed: it must be an attestation of this exact binary from a workflow in NVIDIA/aicr "+
				"(the AICR release workflow unless --certificate-identity-regexp overrides it); "+
				"reinstall from a release archive or remove --attest to skip", verifyErr)
	}
	slog.Info("binary provenance verified", "builder", binaryBuilder)
	return binaryAttestData, nil
}

// writeBinaryAttestation writes a verified binary attestation into the bundle
// directory dir, which is published at publishedDir.
func writeBinaryAttestation(dir, publishedDir string, data []byte) error {
	destPath, joinErr := deployer.SafeJoin(dir, attestation.BinaryAttestationFile)
	if joinErr != nil {
		return errors.Wrap(errors.ErrCodeInternal, "unsafe binary attestation path", joinErr)
	}
	if err := os.WriteFile(destPath, data, 0600); err != nil { //nolint:gosec // path validated by SafeJoin
		return errors.Wrap(errors.ErrCodeInternal,
			"failed to copy binary attestation into bundle", err)
	}
	slog.Info("binary attestation copied into bundle",
		"path", filepath.Join(publishedDir, filepath.FromSlash(attestation.BinaryAttestationFile)))
	return nil
}

// profileGatedRefs returns the references the selected profile's install gate
// turned off, in recipe order.
func profileGatedRefs(rr *recipe.RecipeResult) []recipe.ComponentRef {
	var gated []recipe.ComponentRef
	for i := range rr.ComponentRefs {
		if rr.ProfileGatedOff(&rr.ComponentRefs[i]) {
			gated = append(gated, rr.ComponentRefs[i])
		}
	}
	return gated
}

// emittedRecipe is the recipe written to recipe.yaml: the deployed components
// plus the ones the selected profile gated off.
func (r *bundleRun) emittedRecipe(recipeResult *recipe.RecipeResult) *recipe.RecipeResult {
	if len(r.profileGated) == 0 {
		return recipeResult
	}
	emitted := *recipeResult
	emitted.ComponentRefs = slices.Clone(recipeResult.ComponentRefs)
	for _, ref := range r.profileGated {
		if recipeResult.GetComponentRef(ref.Name) == nil {
			emitted.ComponentRefs = append(emitted.ComponentRefs, ref)
		}
	}
	return &emitted
}

// writeRecipeFile serializes the recipe to the bundle directory.
// Uses deterministic YAML marshaling so the bundle's recipe.yaml is
// byte-stable across runs — required because the file feeds checksums.txt
// which is in turn the subject of the bundle attestation.
func (b *DefaultBundler) writeRecipeFile(recipeResult *recipe.RecipeResult, dir string) (int64, error) {
	recipeData, err := serializer.MarshalYAMLDeterministic(recipeResult)
	if err != nil {
		return 0, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to serialize recipe")
	}

	recipePath, joinErr := deployer.SafeJoin(dir, RecipeFileName)
	if joinErr != nil {
		return 0, errors.Wrap(errors.ErrCodeInternal, "unsafe recipe file path", joinErr)
	}
	if err := os.WriteFile(recipePath, recipeData, 0600); err != nil { //nolint:gosec // path validated by SafeJoin
		return 0, errors.Wrap(errors.ErrCodeInternal, "failed to write recipe file", err)
	}

	slog.Debug("wrote recipe file", "path", recipePath)
	return int64(len(recipeData)), nil
}

// writeUpgradeGuide writes upgrade.GuideFile at the bundle root and returns its
// path and size. The caller skips it for no notes: an empty guide would read
// as guidance that says nothing.
func (b *DefaultBundler) writeUpgradeGuide(dir string, notes []upgrade.BundleNote) (string, int64, error) {
	var sb strings.Builder
	if err := upgrade.WriteGuide(&sb, notes, string(b.Config.Deployer())); err != nil {
		return "", 0, err
	}
	guidePath, joinErr := deployer.SafeJoin(dir, upgrade.GuideFile)
	if joinErr != nil {
		return "", 0, errors.Wrap(errors.ErrCodeInternal, "unsafe upgrade guide path", joinErr)
	}
	if err := os.WriteFile(guidePath, []byte(sb.String()), 0600); err != nil { //nolint:gosec // path validated by SafeJoin
		return "", 0, errors.Wrap(errors.ErrCodeInternal, "failed to write upgrade guide", err)
	}
	return guidePath, int64(sb.Len()), nil
}

// buildBundleInfo assembles the bundle's build record from the resolved
// configuration, the recipe, and the layout the deployer just reported.
//
// It reads paths from out rather than re-deriving them: the NNN- prefix
// convention is the deployer's, and flux does not use it at all, so
// reconstructing a path here would be a guess that happens to be right four
// times out of five.
func (b *DefaultBundler) buildBundleInfo(
	recipeResult *recipe.RecipeResult,
	out *deployer.Output,
	recipeDigest string,
) *bundleinfo.BundleInfo {

	info := &bundleinfo.BundleInfo{
		Metadata: bundleinfo.Metadata{Version: b.Config.Version()},
		Build: bundleinfo.Build{
			Deployer: b.Config.Deployer().String(),
			Recipe: bundleinfo.Recipe{
				Path:    RecipeFileName,
				Digest:  recipeDigest,
				Version: recipeResult.Metadata.Version,
			},
			Settings: b.bundleInfoSettings(out),
		},
		Layout: bundleinfo.Layout{
			Entrypoint: out.Entrypoint,
			Provenance: out.Provenance,
			Releases:   make([]bundleinfo.Release, 0, len(out.Releases)),
		},
	}
	for _, r := range out.Releases {
		info.Layout.Releases = append(info.Layout.Releases, bundleinfo.Release{
			Name:      r.Name,
			Component: r.Component,
			Namespace: r.Namespace,
			Path:      r.Path,
			Manifest:  r.Manifest,
		})
	}
	return info
}

// bundleInfoSettings records the resolved bundler settings, admitting a
// setting only when its effect is already observable in the bundle's own
// files.
//
// repoURL, targetRevision and appName are the settings that survive that rule
// on some deployers and not others, and they are read from out rather than
// from b.Config: the deployer reports what it resolved and baked, defaults
// and placeholders included, so an unconfigured --repo is recorded as the
// placeholder URL the bundle actually ships instead of vanishing under
// omitempty. A deployer that consumes none of the three reports none, and the
// fields are omitempty, so no key is left behind.
func (b *DefaultBundler) bundleInfoSettings(out *deployer.Output) bundleinfo.Settings {
	return bundleinfo.Settings{
		RepoURL:            out.Source.RepoURL,
		TargetRevision:     out.Source.TargetRevision,
		AppName:            out.Source.AppName,
		Checksums:          b.Config.IncludeChecksums(),
		Attested:           b.Config.Attest(),
		VendorCharts:       b.Config.VendorCharts(),
		ReadinessHooks:     b.Config.ReadinessHooks(),
		Serial:             b.Config.Serial(),
		Components:         b.Config.Bundlers(),
		StorageClass:       b.Config.StorageClass(),
		SharedStorageClass: b.Config.SharedStorageClass(),
		NodeScheduling: nodeScheduling(
			b.Config.SystemNodeSelector(), b.Config.SystemNodeTolerations(),
			b.Config.AcceleratedNodeSelector(), b.Config.AcceleratedNodeTolerations()),
	}
}

// nodeScheduling converts the config's corev1 tolerations to the artifact's
// own wire type. Returns nil when nothing is pinned, so the key is omitted
// rather than emitted empty.
func nodeScheduling(sysSel map[string]string, sysTol []corev1.Toleration,
	accSel map[string]string, accTol []corev1.Toleration) *bundleinfo.NodeScheduling {

	system := scheduling(sysSel, sysTol)
	accelerated := scheduling(accSel, accTol)
	if system == nil && accelerated == nil {
		return nil
	}
	return &bundleinfo.NodeScheduling{System: system, Accelerated: accelerated}
}

func scheduling(selector map[string]string, tolerations []corev1.Toleration) *bundleinfo.Scheduling {
	if len(selector) == 0 && len(tolerations) == 0 {
		return nil
	}
	s := &bundleinfo.Scheduling{Selector: selector}
	for _, t := range tolerations {
		s.Tolerations = append(s.Tolerations, bundleinfo.Toleration{
			Key:               t.Key,
			Operator:          string(t.Operator),
			Value:             t.Value,
			Effect:            string(t.Effect),
			TolerationSeconds: t.TolerationSeconds,
		})
	}
	return s
}

// buildDynamicValuesMap re-keys the config's dynamic values from user override keys
// (e.g., "gpuoperator") to component names (e.g., "gpu-operator") using the registry.
// The provider argument scopes the registry lookup to the recipe's bound DataProvider;
// a nil provider falls back to the package-global registry via GetComponentRegistryFor.
func (b *DefaultBundler) buildDynamicValuesMap(provider recipe.DataProvider) (map[string][]string, error) {
	if !b.Config.HasDynamicValues() {
		return make(map[string][]string), nil
	}

	registry, err := recipe.GetComponentRegistryFor(provider)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to load component registry for dynamic resolution")
	}

	raw := b.Config.DynamicValues()
	result := make(map[string][]string, len(raw))
	for key, paths := range raw {
		comp := registry.GetByOverrideKey(key)
		if comp == nil {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("unknown component %q in dynamic declaration: not found in component registry", key))
		}
		result[comp.Name] = append(result[comp.Name], paths...)
	}

	return result, nil
}

// removeHyphens removes hyphens from a string.
func removeHyphens(s string) string {
	return strings.ReplaceAll(s, "-", "")
}

// missingManifestMessage formats remediation guidance for an fs.ErrNotExist manifest miss.
func missingManifestMessage(manifestPath, componentName string, hasExternalData bool) string {
	if hasExternalData {
		return fmt.Sprintf(
			"manifest %q (referenced by component %q) not found in embedded data or in the --data directory. "+
				"If the recipe was generated by a different AICR version, regenerate with `aicr recipe ...` and re-bundle. "+
				"If using --data, verify the manifest path exists in the external directory.",
			manifestPath, componentName)
	}
	return fmt.Sprintf(
		"manifest %q (referenced by component %q) not found in this binary's embedded data. "+
			"This usually means the recipe was generated by an older AICR version — regenerate with `aicr recipe ...` and re-bundle.",
		manifestPath, componentName)
}

// manifestPhase selects which slice of ComponentRef.{Pre,}ManifestFiles
// the collector reads. Pre- and post-phase share one collector body so
// any future change to manifest loading (auth, caching, validation,
// path normalization) lands in exactly one place.
//
// phasePostManifests is intentionally the iota zero value: a zero-value
// or unspecified manifestPhase falls through to the legacy
// post-manifests behavior, never the newer pre-manifests path.
type manifestPhase int

const (
	phasePostManifests manifestPhase = iota
	phasePreManifests
)

// dynamoPlatformComponentName, dynamoA4xStorageClassManifestPath, and
// dynamoA4xStorageClassCreateOverridePath identify the dynamo-platform
// component, its fixed a4x-compatible StorageClass manifest, and the
// bundling-time key that opts out of rendering it. See
// dynamoA4xStorageClassEnabled.
const (
	dynamoPlatformComponentName             = "dynamo-platform"
	dynamoA4xStorageClassManifestPath       = "components/dynamo-platform/manifests/a4x-storage-class.yaml"
	dynamoA4xStorageClassCreateOverridePath = "a4xStorageClass.create"
)

// overridePathsIntersect reports whether two dot-separated override paths
// reference overlapping data: equal paths, or one a dotted ancestor of the
// other. A typed override's map key is the literal path string the caller
// supplied, so "a4xStorageClass" (parent, value a whole object) and
// "a4xStorageClass.create.x" (child) both need to be caught alongside the
// exact "a4xStorageClass.create" match; a plain string-prefix check would
// wrongly match an unrelated sibling like "a4xStorageClassOther".
func overridePathsIntersect(a, b string) bool {
	if a == b {
		return true
	}
	return strings.HasPrefix(a, b+".") || strings.HasPrefix(b, a+".")
}

// dynamoA4xStorageClassEnabled reports whether the dynamo-platform bundle
// should include the fixed a4x-compatible StorageClass manifest. It
// defaults to true. Opt out with
// --set dynamo-platform:a4xStorageClass.create=false when redirecting
// inference-model-cache-storage-class to a StorageClass this release
// doesn't own.
func dynamoA4xStorageClassEnabled(overrides map[string]string) (bool, error) {
	raw, ok := overrides[dynamoA4xStorageClassCreateOverridePath]
	if !ok {
		return true, nil
	}
	enabled, err := strconv.ParseBool(raw)
	if err != nil {
		return false, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"component %q: %s must be a boolean, got %q",
			dynamoPlatformComponentName, dynamoA4xStorageClassCreateOverridePath, raw))
	}
	return enabled, nil
}

// collectComponentManifestsByPhase gathers manifest file contents from
// all components for the requested phase, keyed by component name then
// manifest path. The body is shared between phases via the manifestPhase
// switch; per-call-site behavior is identical except for which slice is
// read off each ComponentRef.
func (b *DefaultBundler) collectComponentManifestsByPhase(
	ctx context.Context,
	recipeResult *recipe.RecipeResult,
	phase manifestPhase,
) (map[string]map[string][]byte, error) {

	result := make(map[string]map[string][]byte)
	provider := recipeResult.DataProvider()

	for _, ref := range recipeResult.ComponentRefs {
		if err := ctx.Err(); err != nil {
			return nil, errors.Wrap(errors.ErrCodeTimeout,
				"context cancelled while collecting component manifests", err)
		}

		var paths []string
		switch phase {
		case phasePreManifests:
			paths = ref.PreManifestFiles
		case phasePostManifests:
			paths = ref.ManifestFiles
		default:
			return nil, errors.New(errors.ErrCodeInternal,
				fmt.Sprintf("unknown manifest phase %d", phase))
		}
		if len(paths) == 0 {
			continue
		}

		if phase == phasePostManifests && ref.Name == dynamoPlatformComponentName {
			createA4xStorageClass, err := dynamoA4xStorageClassEnabled(b.getValueOverridesForComponent(ref.Name, provider))
			if err != nil {
				return nil, err
			}
			if !createA4xStorageClass {
				paths = slices.DeleteFunc(slices.Clone(paths), func(p string) bool {
					return p == dynamoA4xStorageClassManifestPath
				})
				if len(paths) == 0 {
					continue
				}
			}
		}

		if phase == phasePostManifests && ref.Name == nktpComponentName && b.omitsNodewrightMonitorForHelmOp() {
			paths = slices.DeleteFunc(slices.Clone(paths), func(p string) bool {
				return p == nodewrightMonitorManifestPath
			})
			if len(paths) == 0 {
				continue
			}
		}

		componentManifests := make(map[string][]byte, len(paths))
		for _, manifestPath := range paths {
			content, err := recipe.GetManifestContentWithContext(ctx, provider, manifestPath)
			if err != nil {
				if stderrors.Is(err, fs.ErrNotExist) {
					// Use the bound provider for the type assertion. A nil
					// interface returns (nil, false) without panicking, so
					// callers without a layered provider correctly report
					// "no external data" in the error message.
					_, hasLayeredData := provider.(*recipe.LayeredDataProvider)
					_, hasSnapshotData := provider.(*recipe.CatalogSnapshot)
					hasExternalData := hasLayeredData || hasSnapshotData
					return nil, errors.New(errors.ErrCodeInvalidRequest,
						missingManifestMessage(manifestPath, ref.Name, hasExternalData))
				}
				return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
					fmt.Sprintf("failed to load manifest %s for component %s",
						manifestPath, ref.Name))
			}
			componentManifests[manifestPath] = content
		}
		result[ref.Name] = componentManifests
	}

	return result, nil
}

// collectComponentManifests preserves the original entry point used by
// existing call sites — equivalent to the post-phase call.
func (b *DefaultBundler) collectComponentManifests(ctx context.Context, recipeResult *recipe.RecipeResult) (map[string]map[string][]byte, error) {
	return b.collectComponentManifestsByPhase(ctx, recipeResult, phasePostManifests)
}

// collectComponentPreManifests gathers the pre-phase manifests (those
// the bundler will emit BEFORE each component's primary chart). Wired
// into each deployer call site in buildDeployer alongside the
// post-phase collector. Also folds in any synthesized pre-manifests
// (e.g. GKE critical-priority ResourceQuotas — see issue #915) so
// every deployer benefits from the same fix without per-deployer
// branching.
func (b *DefaultBundler) collectComponentPreManifests(ctx context.Context, recipeResult *recipe.RecipeResult) (map[string]map[string][]byte, error) {
	pre, err := b.collectComponentManifestsByPhase(ctx, recipeResult, phasePreManifests)
	if err != nil {
		return nil, err
	}
	return b.injectGKECriticalPriorityQuotas(pre, recipeResult)
}

// gkeCriticalPriorityQuotaPodFloor is the smallest `pods` cap the
// synthesized ResourceQuota carries. The cap is an admission allowlist
// — not a real capacity gate — so the value is intentionally generous.
// The floor handles recipes that did not declare a node count (Nodes
// defaults to 0 in CriteriaSpec when --nodes is omitted on both recipe
// and bundle), so demos and small clusters do not need to specify it.
const gkeCriticalPriorityQuotaPodFloor = 32

// gkeCriticalPriorityQuotaPodsPerNode is the multiplier applied to the
// recipe's declared node count. gpu-operator alone runs ~8-10
// critical-priority DaemonSet pods per GPU node (driver, toolkit,
// device-plugin, GFD, DCGM, DCGM exporter, MIG manager, validator)
// plus the controller Deployment; 32× covers steady-state plus
// rolling-update churn (old + new pods during a chart upgrade) with a
// ~3× safety margin.
const gkeCriticalPriorityQuotaPodsPerNode = 32

// gkeCriticalPriorityQuotaName is the metadata.name of the synthesized
// ResourceQuota. Stable across runs so idempotent re-apply by the
// deployer (helmfile / argocd / flux / fleet) updates the existing object
// rather than creating duplicates.
const gkeCriticalPriorityQuotaName = "aicr-gke-critical-pods"

// gkeCriticalPriorityQuotaFilename is the manifest filename injected
// into the pre-manifests map. It is unique to this synthesized object
// and namespaced under a directory prefix so it cannot collide with a
// real PreManifestFiles path declared in a component overlay.
const gkeCriticalPriorityQuotaFilename = "aicr/synthesized/gke-critical-pods-quota.yaml"

// injectGKECriticalPriorityQuotas appends a synthesized ResourceQuota
// pre-manifest to every component whose ComponentConfig declares
// GKECriticalPriority=true, when the recipe targets GKE. GKE Standard
// ships a kube-system ResourceQuota scoped to the system-*-critical
// PriorityClasses; per the Kubernetes spec, once any cluster-wide
// quota scopes by PriorityClass for those values, pods that request a
// matching priority class can only be created in namespaces that have
// a matching quota. Without the synthesized quota, gpu-operator (and
// any other marked component) hits a 10-minute helmfile-apply timeout
// when its first pod is rejected by admission. See issue #915.
//
// Non-GKE recipes return the input map unchanged, so the additive
// nature of the fix is preserved across services.
func (b *DefaultBundler) injectGKECriticalPriorityQuotas(
	pre map[string]map[string][]byte,
	recipeResult *recipe.RecipeResult,
) (map[string]map[string][]byte, error) {

	if recipeResult == nil || recipeResult.Criteria == nil ||
		recipeResult.Criteria.Service != recipe.CriteriaServiceGKE {

		return pre, nil
	}

	registry, err := recipe.GetComponentRegistryFor(recipeResult.DataProvider())
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			"failed to load component registry for GKE quota synthesis")
	}

	pods := computeGKECriticalPriorityQuotaPods(recipeResult.Criteria.Nodes)

	if pre == nil {
		pre = make(map[string]map[string][]byte)
	}

	for _, ref := range recipeResult.ComponentRefs {
		cfg := registry.Get(ref.Name)
		if cfg == nil || !cfg.GKECriticalPriority {
			continue
		}
		if ref.Namespace == "" {
			// Defensive — the recipe resolver fills Namespace from the
			// registry's defaultNamespace before bundling. An empty
			// namespace here would produce an invalid ResourceQuota,
			// so skip with a warning rather than emit broken YAML.
			slog.Warn("skipping GKE critical-priority quota: component has no namespace",
				"component", ref.Name)
			continue
		}
		manifest, err := renderGKECriticalPriorityQuota(ref.Namespace, pods)
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal,
				fmt.Sprintf("failed to render GKE critical-priority quota for %s", ref.Name), err)
		}
		if pre[ref.Name] == nil {
			pre[ref.Name] = make(map[string][]byte)
		}
		pre[ref.Name][gkeCriticalPriorityQuotaFilename] = manifest
	}

	return pre, nil
}

// computeGKECriticalPriorityQuotaPods returns the `hard.pods` value for
// the synthesized ResourceQuota. nodeCount of 0 (the CriteriaSpec
// default when --nodes is omitted) falls through to the floor.
func computeGKECriticalPriorityQuotaPods(nodeCount int) int {
	if nodeCount <= 0 {
		return gkeCriticalPriorityQuotaPodFloor
	}
	pods := nodeCount * gkeCriticalPriorityQuotaPodsPerNode
	if pods < gkeCriticalPriorityQuotaPodFloor {
		return gkeCriticalPriorityQuotaPodFloor
	}
	return pods
}

// renderGKECriticalPriorityQuota returns the YAML for a ResourceQuota
// that admits pods with system-*-critical priority classes in the
// given namespace. Uses serializer.MarshalYAMLDeterministic so the
// bytes are stable across runs — the synthesized manifest is part of
// the bundle artifact (checksummed and optionally attested), and
// yaml.v3 walks randomized Go map order, which would otherwise
// produce a different SHA on every invocation.
func renderGKECriticalPriorityQuota(namespace string, pods int) ([]byte, error) {
	quota := map[string]any{
		"apiVersion": "v1",
		"kind":       "ResourceQuota",
		"metadata": map[string]any{
			"name":      gkeCriticalPriorityQuotaName,
			"namespace": namespace,
		},
		"spec": map[string]any{
			"hard": map[string]any{
				"pods": strconv.Itoa(pods),
			},
			"scopeSelector": map[string]any{
				"matchExpressions": []map[string]any{
					{
						"operator":  "In",
						"scopeName": "PriorityClass",
						"values": []string{
							"system-node-critical",
							"system-cluster-critical",
						},
					},
				},
			},
		},
	}
	return serializer.MarshalYAMLDeterministic(quota)
}

// draChartVersionAnnotation is the key written onto the
// nvidia-dra-driver-gpu controller and kubelet-plugin pod templates.
// Its value mirrors the resolved gpu-operator componentRef version
// so that any gpu-operator chart bump produces a rendered pod-template
// diff that forces helm upgrade (and every other deployer) to re-roll
// the DaemonSet — clearing the kubelet plugin's stale NVML handle that
// would otherwise pin to the pre-migration driver state.
const draChartVersionAnnotation = header.Domain + "/gpu-operator-chart-version"

// draComponentName / gpuOperatorComponentName are the registry-level names
// coupled by the bundler-owned DRA integrations. Both must be enabled in the
// filtered resolved recipe before derived values are written; recipes that
// disable either remain untouched.
const (
	gpuOperatorComponentName       = "gpu-operator"
	gpuOperatorOCPComponentName    = "gpu-operator-ocp"
	gpuOperatorOCPOLMComponentName = "gpu-operator-ocp-olm"
	draComponentName               = "nvidia-dra-driver-gpu"
	draEvictionEnvName             = "NODE_LABEL_FOR_GPU_POD_EVICTION"
	draEvictionNodeSelectorPath    = "kubeletPlugin.nodeSelector"
	gpuOperatorDRAEvictionEnvPath  = "driver.manager.env"

	// draNodeLabelerComponentName is the manifest-only component that mirrors
	// GFD's nvidia.com/gpu.present onto the eviction label, so the label is
	// derived from hardware rather than provisioned per node pool (#2676). It
	// is dropped from the bundle unless the eviction contract is opted into
	// (see filterEnabledComponents) and its label pair is bundler-owned.
	draNodeLabelerComponentName = "dra-node-labeler"
	draNodeLabelerKeyPath       = "labelKey"
	draNodeLabelerValuePath     = "labelValue"
	// draNodeLabelerEnabledPath is the manifest's render gate, default-off in
	// values.yaml, and the same key as the ComponentRef `enabled` override
	// IsEnabled reads: overrides merge into component values. On the opt-in
	// path the bundler sets it true in the Helm values AND on the labeler's
	// ref, so the recipe.yaml written into the bundle renders the labeler for
	// the deployment validator (#2846, #2848). A recipe without the opt-in
	// renders nothing and the validator suppresses the health check.
	draNodeLabelerEnabledPath = "enabled"
)

var (
	gpuOperatorComponentNames = config.GPUOperatorDriverOwnership.ComponentNames
	draComponentNames         = config.DRADriverOwnership.ComponentNames
)

func isDRAComponent(name string) bool {
	return slices.Contains(draComponentNames, name)
}

// recipeHasDRANodeLabeler reports whether the (filtered) recipe still carries
// the dra-node-labeler component, i.e. the eviction label is derived rather
// than provisioned.
func recipeHasDRANodeLabeler(recipeResult *recipe.RecipeResult) bool {
	if recipeResult == nil {
		return false
	}
	for _, ref := range recipeResult.ComponentRefs {
		if ref.Name == draNodeLabelerComponentName {
			return true
		}
	}
	return false
}

// dropUnservedDRANodeLabeler applies the bundle-time gate on dra-node-labeler.
// Recipes declare it enabled so the dependency graph is authored once, and the
// bundle carries it only when the eviction contract it serves is opted into
// (#2676). Dropping it here, like a --set enabled=false, lets
// filterEnabledComponents prune the nvidia-dra-driver-gpu edge and keeps the
// health check and BOM consistent with what is rendered.
//
// A labeler named explicitly in the bundlers filter is not dropped silently:
// like an unknown or disabled name there, a selection that asks for the
// labeler while the flag or a prerequisite is missing is a contradictory
// request and is rejected with ErrCodeInvalidRequest.
func (b *DefaultBundler) dropUnservedDRANodeLabeler(
	enabledRefs []recipe.ComponentRef,
	enabledSet map[string]struct{},
	excludedReasons map[string]string,
) ([]recipe.ComponentRef, error) {

	if _, declared := enabledSet[draNodeLabelerComponentName]; !declared {
		return enabledRefs, nil
	}
	reason, drop := b.draNodeLabelerDropReason(enabledSet)
	if !drop {
		return enabledRefs, nil
	}
	if b.Config != nil && slices.Contains(b.Config.Bundlers(), draNodeLabelerComponentName) {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"component %q was selected via the bundlers filter but cannot be rendered: %s",
			draNodeLabelerComponentName, reason))
	}
	slog.Info("skipping component", "component", draNodeLabelerComponentName, "reason", reason)
	excludedReasons[draNodeLabelerComponentName] = reason
	delete(enabledSet, draNodeLabelerComponentName)
	kept := make([]recipe.ComponentRef, 0, len(enabledRefs))
	for _, ref := range enabledRefs {
		if ref.Name != draNodeLabelerComponentName {
			kept = append(kept, ref)
		}
	}
	return kept, nil
}

// draNodeLabelerDropReason decides whether the labeler is rendered. It is
// useful only when the eviction contract is opted into AND both halves of
// that contract (a GPU Operator and a DRA driver) are in the bundle; in every
// other case it would label nodes nothing selects on. Returns the reason
// phrase quoted back by rejectOverridesForAbsentComponents, and ok=false when
// the component should be kept.
func (b *DefaultBundler) draNodeLabelerDropReason(enabledSet map[string]struct{}) (string, bool) {
	if b == nil || b.Config == nil || b.Config.DRAEvictionNodeLabel() == (config.NodeLabel{}) {
		return "DRA eviction is not opted in (--dra-eviction-node-label unset), so the eviction label it would apply is not selected on", true
	}
	// The exact non-OpenShift names, not the -ocp aliases: the labeler's
	// dependency edges in base.yaml point at gpu-operator and are declared on
	// nvidia-dra-driver-gpu, so on an OCP recipe (which disables both) it
	// would render unordered ahead of gpu-operator-ocp. OCP keeps the
	// provisioning workflow until #2828 wires it.
	_, hasDRA := enabledSet[draComponentName]
	_, hasGPUOperator := enabledSet[gpuOperatorComponentName]
	if !hasDRA || !hasGPUOperator {
		return "the DRA eviction contract needs both gpu-operator and nvidia-dra-driver-gpu in the bundle (the OpenShift variants are not wired for it; see NVIDIA/aicr#2828)", true
	}
	return "", false
}

func isGPUOperatorComponent(name string) bool {
	return slices.Contains(gpuOperatorComponentNames, name)
}

func draEvictionComponentNames(recipeResult *recipe.RecipeResult) ([]string, []string) {
	if recipeResult == nil {
		return nil, nil
	}

	draNames := make([]string, 0, 1)
	gpuOperatorNames := make([]string, 0, 1)
	for _, ref := range recipeResult.ComponentRefs {
		switch {
		case isDRAComponent(ref.Name):
			draNames = append(draNames, ref.Name)
		case isGPUOperatorComponent(ref.Name):
			gpuOperatorNames = append(gpuOperatorNames, ref.Name)
		}
	}
	return draNames, gpuOperatorNames
}

// rejectDRAEvictionDynamicPaths keeps the bundler-owned eviction contract
// static. Dynamic values are moved into operator-editable install-time files,
// where either half could otherwise be changed independently after AICR has
// made them consistent.
func rejectDRAEvictionDynamicPaths(
	recipeResult *recipe.RecipeResult,
	dynamicValues map[string][]string,
	label config.NodeLabel,
) error {

	// Nothing is managed unless the eviction contract was opted into, so a
	// --dynamic declaration on these paths is the user's own business.
	if label == (config.NodeLabel{}) {
		return nil
	}

	draNames, gpuOperatorNames := draEvictionComponentNames(recipeResult)
	if len(draNames) == 0 || len(gpuOperatorNames) == 0 {
		return nil
	}

	managedPaths := []struct {
		componentNames []string
		path           string
	}{
		{componentNames: draNames, path: draEvictionNodeSelectorPath},
		{componentNames: gpuOperatorNames, path: gpuOperatorDRAEvictionEnvPath},
		{componentNames: []string{draNodeLabelerComponentName}, path: draNodeLabelerKeyPath},
		{componentNames: []string{draNodeLabelerComponentName}, path: draNodeLabelerValuePath},
	}
	for _, managed := range managedPaths {
		for _, componentName := range managed.componentNames {
			for _, dynamicPath := range dynamicValues[componentName] {
				if !valuePathsIntersect(dynamicPath, managed.path) {
					continue
				}
				return errors.NewWithContext(
					errors.ErrCodeInvalidRequest,
					fmt.Sprintf("--dynamic declaration %s:%s intersects AICR-managed DRA eviction path %q", componentName, dynamicPath, managed.path),
					map[string]any{
						errCtxKeyComponent: componentName,
						"path":             dynamicPath,
						"managedPath":      managed.path,
					},
				)
			}
		}
	}
	return nil
}

func valuePathsIntersect(left, right string) bool {
	return left == right || strings.HasPrefix(left, right+".") || strings.HasPrefix(right, left+".")
}

// injectDRAEvictionLabel wires the GPU Operator and DRA driver halves of the
// Driver Manager eviction contract when both components are enabled AND an
// eviction label has been configured. DRA kubelet plugins receive the
// configured key/value node selector, while GPU Operators receive the same
// label key through their documented environment variable. Injection happens
// after scheduling and user overrides so the two values cannot drift;
// unrelated selectors and environment entries are kept.
//
// The contract is opt-in (issue #2469). Without a configured label AICR
// injects neither half, so the kubelet plugin carries no AICR-introduced
// placement requirement and a cluster with unlabeled GPU nodes behaves as it
// did before the contract existed. The cost is that the plugin cannot be
// descheduled ahead of a driver container restart; that is surfaced as a
// bundle-time warning where a Driver Manager actually runs.
func (r *bundleRun) injectDRAEvictionLabel(
	componentValues map[string]map[string]any,
	recipeResult *recipe.RecipeResult,
) error {

	if r.DefaultBundler == nil || r.Config == nil || componentValues == nil || recipeResult == nil {
		return nil
	}

	draNames, gpuOperatorNames := draEvictionComponentNames(recipeResult)
	if len(draNames) == 0 || len(gpuOperatorNames) == 0 {
		return nil
	}

	label := r.Config.DRAEvictionNodeLabel()
	if label == (config.NodeLabel{}) {
		r.warnDRAEvictionNotConfigured(componentValues, draNames, gpuOperatorNames)
		return nil
	}

	for _, name := range draNames {
		values := componentValues[name]
		if values == nil {
			values = make(map[string]any)
			componentValues[name] = values
		}
		if err := mergeDRAEvictionNodeSelector(name, values, label); err != nil {
			return err
		}
	}
	for _, name := range gpuOperatorNames {
		values := componentValues[name]
		if values == nil {
			values = make(map[string]any)
			componentValues[name] = values
		}
		if err := upsertGPUOperatorDRAEvictionEnv(name, values, label.Key); err != nil {
			return err
		}
	}

	if recipeHasDRANodeLabeler(recipeResult) {
		values := componentValues[draNodeLabelerComponentName]
		if values == nil {
			values = make(map[string]any)
			componentValues[draNodeLabelerComponentName] = values
		}
		values[draNodeLabelerKeyPath] = label.Key
		values[draNodeLabelerValuePath] = label.Value
		// Flip the manifest's default-off render gate: the labeler is kept in
		// the bundle only on this opt-in path, so this is where its objects
		// must start rendering (issue #2846).
		values[draNodeLabelerEnabledPath] = true
		persistDRANodeLabelerGate(recipeResult)
		r.warnDRAEvictionLabelDerived(draNames, label)
		return nil
	}

	r.warnDRAEvictionNodeLabelRequired(draNames, label)

	return nil
}

// persistDRANodeLabelerGate records the labeler's effective render gate on its
// ComponentRef. componentValues never reach the recipe.yaml written into the
// bundle; the deployment validator reads that file, so without this the
// deployed labeler resolves enabled=false there and its health check is
// suppressed (#2848). The Overrides map is copied first because the filtered
// recipe still shares it with the caller's RecipeResult.
func persistDRANodeLabelerGate(recipeResult *recipe.RecipeResult) {
	for i := range recipeResult.ComponentRefs {
		ref := &recipeResult.ComponentRefs[i]
		if ref.Name != draNodeLabelerComponentName {
			continue
		}
		overrides := serializer.DeepCopyAnyMap(ref.Overrides)
		overrides[draNodeLabelerEnabledPath] = true
		ref.Overrides = overrides
	}
}

// warnDRAEvictionLabelDerived is the counterpart of
// warnDRAEvictionNodeLabelRequired for bundles that carry dra-node-labeler:
// the label is applied by the labeler from GFD's nvidia.com/gpu.present, so no
// node-pool provisioning is required, and the remaining gap is a GPU node GFD
// has not labeled (no gpu.present, no eviction label, no kubelet plugin).
func (r *bundleRun) warnDRAEvictionLabelDerived(draNames []string, label config.NodeLabel) {
	for _, name := range draNames {
		msg := fmt.Sprintf(
			"%s schedules its kubelet plugin only on nodes labeled %s=%s; dra-node-labeler applies that label to every node GFD reports as nvidia.com/gpu.present=true, so no node-pool labeling is required. A GPU node without gpu.present (GFD not yet running, or a node GPU Operator does not manage) that does not already carry %s=%s runs no kubelet plugin and publishes no ResourceSlices. To provision the label yourself instead, pass --set %s:enabled=false",
			name,
			label.Key,
			label.Value,
			label.Key,
			label.Value,
			draNodeLabelerComponentName,
		)
		r.appendWarning(warnDRAEvictionLabelDerived, name, msg)
		slog.Warn("DRA kubelet plugin label derived by dra-node-labeler",
			"component", name,
			"label", label.String(),
		)
	}
}

// warnDRAEvictionNodeLabelRequired emits the non-blocking bundle-time warning
// for the DRA eviction node label, mirroring warnMissingStorageClassForPVCs:
// both describe a rendered dependency on cluster state AICR cannot verify or
// own. The kubelet-plugin nodeSelector is load-bearing for the Driver Manager
// blank/restore contract, so an unlabeled GPU node runs no kubelet plugin and
// publishes no ResourceSlices for itself, with no error from Helm or deploy.sh
// (see issue #2456).
//
// Partial coverage is the ordinary case, not an edge one: node replacement,
// recycling, autoscaling and scale-from-zero all add unlabeled nodes to a
// cluster whose existing nodes are labeled. Those nodes keep advertising
// nvidia.com/gpu through the device plugin, so they look healthy while
// silently lacking DRA — measured on an EKS GB300 cluster, where unlabeling
// one of two nodes moved the DaemonSet to DESIRED=1, not 0. DESIRED=0 applies
// only when no GPU node carries the label at all.
func (r *bundleRun) warnDRAEvictionNodeLabelRequired(draNames []string, label config.NodeLabel) {
	for _, name := range draNames {
		msg := fmt.Sprintf(
			"%s schedules its kubelet plugin only on nodes labeled %s=%s; apply that label to every GPU node at node-pool provisioning time (EKS managed nodegroup labels, Karpenter NodePool spec.template.metadata.labels, or equivalent) — including when upgrading an existing cluster. Unlabeled GPU nodes silently run without DRA: they publish no ResourceSlices, and if no GPU node carries the label the kubelet-plugin DaemonSet sits at DESIRED=0. Neither Helm nor deploy.sh reports an error either way",
			name,
			label.Key,
			label.Value,
		)
		r.appendWarning(warnDRAEvictionLabelRequired, name, msg)
		slog.Warn("DRA kubelet plugin requires a node label",
			"component", name,
			"label", label.String(),
		)
	}
}

// warnDRAEvictionNotConfigured is the opt-out counterpart of
// warnDRAEvictionNodeLabelRequired: it reports that AICR did not configure
// automatic DRA kubelet-plugin eviction, so a driver container restart is not
// preceded by descheduling the plugin.
//
// It fires only where a Driver Manager actually runs. With a provider-installed
// driver (driver.enabled=false — AKS azure-managed, GKE COS, OKE) GPU Operator
// deploys no driver pod, nothing can restart the driver under the plugin, and
// the warning would be noise. A missing field means enabled, matching the
// GPU Operator chart default.
func (r *bundleRun) warnDRAEvictionNotConfigured(
	componentValues map[string]map[string]any,
	draNames []string,
	gpuOperatorNames []string,
) {

	operatorManagesDriver := false
	for _, name := range gpuOperatorNames {
		if gpuOperatorDriverEnabled(componentValues[name]) {
			operatorManagesDriver = true
			break
		}
	}
	if !operatorManagesDriver {
		return
	}

	for _, name := range draNames {
		msg := fmt.Sprintf(
			"AICR did not configure automatic eviction for %s: no DRA eviction node label is set, so the kubelet plugin is not descheduled before a GPU driver container restart. The plugin runs on every accelerated node and needs no extra node label. On a driver upgrade the module unload can fail with \"failed to uninstall nvidia driver components\"; on an unchanged-config restart the stale driver rootfs is unmounted underneath the running plugin, which upstream documents as leaving NodePrepareResources unable to build CDI specs for full-GPU allocation, with no error at restart time. Set --dra-eviction-node-label (or scheduling.draEvictionNodeLabel) to opt in; the bundle then carries dra-node-labeler, which applies the label from GFD's nvidia.com/gpu.present, so no node-pool labeling is needed (pass --set dra-node-labeler:enabled=false to provision it yourself)",
			name,
		)
		r.appendWarning(warnDRAEvictionNotConfigured, name, msg)
		slog.Warn("DRA kubelet-plugin eviction not configured",
			"component", name,
		)
	}
}

// gpuOperatorDriverEnabled reports whether GPU Operator manages the GPU driver
// for this component. An absent driver.enabled means enabled, matching the
// chart default.
func gpuOperatorDriverEnabled(values map[string]any) bool {
	driver, ok := values["driver"].(map[string]any)
	if !ok {
		return true
	}
	enabled, ok := driver["enabled"].(bool)
	if !ok {
		return true
	}
	return enabled
}

func mergeDRAEvictionNodeSelector(componentName string, values map[string]any, label config.NodeLabel) error {
	var kubeletPlugin map[string]any
	rawKubeletPlugin, hasKubeletPlugin := values["kubeletPlugin"]
	if !hasKubeletPlugin || rawKubeletPlugin == nil {
		kubeletPlugin = make(map[string]any)
		values["kubeletPlugin"] = kubeletPlugin
	} else {
		var ok bool
		kubeletPlugin, ok = rawKubeletPlugin.(map[string]any)
		if !ok {
			return invalidDRAEvictionManagedValue(componentName, "kubeletPlugin", "an object", rawKubeletPlugin)
		}
	}

	var nodeSelector map[string]any
	rawNodeSelector := kubeletPlugin["nodeSelector"]
	switch current := rawNodeSelector.(type) {
	case nil:
		nodeSelector = make(map[string]any)
	case map[string]any:
		nodeSelector = current
	case map[string]string:
		nodeSelector = make(map[string]any, len(current))
		for key, value := range current {
			nodeSelector[key] = value
		}
	default:
		return invalidDRAEvictionManagedValue(
			componentName, draEvictionNodeSelectorPath, "an object", rawNodeSelector)
	}
	if label.Key != defaults.DRAEvictionNodeLabelKey {
		delete(nodeSelector, defaults.DRAEvictionNodeLabelKey)
	}
	nodeSelector[label.Key] = label.Value
	kubeletPlugin["nodeSelector"] = nodeSelector
	return nil
}

func upsertGPUOperatorDRAEvictionEnv(componentName string, values map[string]any, labelKey string) error {
	var driver map[string]any
	rawDriver, hasDriver := values["driver"]
	if !hasDriver || rawDriver == nil {
		driver = make(map[string]any)
		values["driver"] = driver
	} else {
		var ok bool
		driver, ok = rawDriver.(map[string]any)
		if !ok {
			return invalidDRAEvictionManagedValue(componentName, "driver", "an object", rawDriver)
		}
	}

	var manager map[string]any
	rawManager, hasManager := driver["manager"]
	if !hasManager || rawManager == nil {
		manager = make(map[string]any)
		driver["manager"] = manager
	} else {
		var ok bool
		manager, ok = rawManager.(map[string]any)
		if !ok {
			return invalidDRAEvictionManagedValue(componentName, "driver.manager", "an object", rawManager)
		}
	}

	var existingEnv []any
	rawEnv, hasEnv := manager["env"]
	if hasEnv && rawEnv != nil {
		var ok bool
		existingEnv, ok = rawEnv.([]any)
		if !ok {
			return invalidDRAEvictionManagedValue(componentName, gpuOperatorDRAEvictionEnvPath, "an array", rawEnv)
		}
	}
	env := make([]any, 0, len(existingEnv))
	found := false
	for _, entry := range existingEnv {
		envMap, ok := entry.(map[string]any)
		if !ok || envMap["name"] != draEvictionEnvName {
			env = append(env, entry)
			continue
		}
		if found {
			continue
		}
		delete(envMap, "valueFrom")
		envMap["value"] = labelKey
		env = append(env, envMap)
		found = true
	}
	if !found {
		env = append(env, map[string]any{
			"name":  draEvictionEnvName,
			"value": labelKey,
		})
	}
	manager["env"] = env
	return nil
}

func invalidDRAEvictionManagedValue(componentName, path, wantType string, value any) error {
	return errors.NewWithContext(
		errors.ErrCodeInvalidRequest,
		fmt.Sprintf("component %q value %q must be %s", componentName, path, wantType),
		map[string]any{
			errCtxKeyComponent: componentName,
			"path":             path,
			"type":             fmt.Sprintf("%T", value),
		},
	)
}

// injectDRAChartVersionAnnotation writes the resolved gpu-operator
// chart version into the nvidia-dra-driver-gpu controller and
// kubelet-plugin podAnnotations on the bundler's componentValues map.
// Replaces the prior hand-maintained value in
// recipes/components/nvidia-dra-driver-gpu/values.yaml — see #973.
//
// Why this exists:
//
// PR #965 mitigated the stale-NVML class of bug (gpu-operator chart
// bump → k8s-driver-manager reloads kernel modules async → DRA kubelet
// plugin's NVML handle goes stale → CDI spec generation fails) by
// hard-coding the gpu-operator chart version into the DRA pod-template
// annotation. The annotation works as long as it stays in lockstep
// with the chart pin, but the coupling depends on a maintainer
// remembering to bump both in the same PR. A future PR that bumps
// gpu-operator and forgets the annotation produces identical rendered
// DaemonSet manifests, so helm upgrade skips the re-roll and stale
// NVML returns silently. Bundler-derived injection removes the manual
// step entirely.
//
// Trigger gating: BOTH gpu-operator and nvidia-dra-driver-gpu must be
// enabled in the filtered recipe. The caller has already removed
// disabled components from recipeResult.ComponentRefs at this point,
// so iterating the filtered slice gives the right gating for free.
// Recipes that disable either component leave componentValues
// untouched.
//
// Injection point: called from DefaultBundler.Make AFTER
// extractComponentValues (so the values map is populated and user
// --set overrides have already been applied) and BEFORE buildDeployer
// (so every deployer — Helm, helmfile, Flux, Argo CD, argocd-helm, terraform —
// receives the same final map). Placing the call after --set means a
// user override of this specific annotation key is intentionally NOT
// honored; the annotation must always reflect the actual resolved
// gpu-operator chart version, or the rollout-trigger semantics break.
//
// Mutates componentValues in place; nested controller / kubeletPlugin
// / podAnnotations maps are created lazily so existing values under
// either path (priorityClassName, other annotations, etc.) are
// preserved.
func (b *DefaultBundler) injectDRAChartVersionAnnotation(
	componentValues map[string]map[string]any,
	recipeResult *recipe.RecipeResult,
) {

	if componentValues == nil || recipeResult == nil {
		return
	}

	var gpuOperatorEnabled, draEnabled bool
	var gpuOperatorVersion string
	var gpuOperatorComponentName, draComponentName string
	for _, ref := range recipeResult.ComponentRefs {
		switch {
		case isGPUOperatorComponent(ref.Name):
			gpuOperatorEnabled = true
			gpuOperatorVersion = ref.Version
			gpuOperatorComponentName = ref.Name
		case isDRAComponent(ref.Name):
			draEnabled = true
			draComponentName = ref.Name
		}
	}
	if !draEnabled || !gpuOperatorEnabled {
		// Either component disabled: nothing to mirror. Silent skip
		// matches the "no chart pin, no rollout trigger" semantic and
		// is exercised by the disabled-component unit tests.
		return
	}
	if gpuOperatorComponentName == gpuOperatorOCPComponentName && gpuOperatorVersion == "" {
		// gpu-operator-ocp is a ClusterPolicy CR, not a Helm chart, so
		// ComponentRef.Version is never populated for it — the empty
		// check below would always skip injection on OCP. Fall back to
		// the OLM Subscription channel (gpu-operator-ocp-olm) as the
		// rollout-trigger value instead.
		//
		// KNOWN LIMITATION: the channel (e.g. "v26.7") only changes
		// on a channel re-pin, not on every operator update. The stock
		// CSV pin defaults installPlanApproval to Manual
		// (components/gpu-operator-ocp-olm/values.yaml), but an
		// approved upgrade, or an automatic one once the pin is dropped
		// or approval is set to Automatic, moves to a newer CSV inside
		// the same channel — reloading the driver — without the
		// channel string changing. This annotation therefore catches
		// bundle-driven channel changes but NOT in-channel upgrades.
		// The stale-NVML gap this annotation exists to close (#973)
		// remains open for that case on OCP. See #2135.
		if olmValues, ok := componentValues[gpuOperatorOCPOLMComponentName]; ok {
			if sub, ok := olmValues["subscription"].(map[string]any); ok {
				if channel, ok := sub["channel"].(string); ok {
					gpuOperatorVersion = channel
				}
			}
		}
	}
	if gpuOperatorVersion == "" {
		// gpu-operator is enabled but the resolver produced an empty
		// Version string. This shouldn't happen in normal recipe
		// resolution; if it does the rollout-trigger semantics break
		// silently — the same drift class this helper exists to
		// eliminate. Warn so operators have a debugging signal, then
		// skip injection rather than write an empty annotation value
		// that itself would lock the DaemonSet to a meaningless pin.
		slog.Warn("gpu-operator enabled with empty Version, skipping DRA chart-version annotation injection",
			"component", gpuOperatorComponentName,
			"draComponent", draComponentName)
		return
	}

	draValues := componentValues[draComponentName]
	if draValues == nil {
		draValues = make(map[string]any)
		componentValues[draComponentName] = draValues
	}

	// Both pod templates carry the same annotation. The controller is
	// a Deployment (one replica per chart) and the kubeletPlugin is the
	// DaemonSet whose NVML handle is at risk; rolling both keeps the
	// two halves of the chart consistent across upgrades.
	//
	// The `, _` on the type assertions below is deliberate: values come
	// from `extractComponentValues`, which produces `map[string]any` via
	// yaml.v3 decoding, so a wrong-type value at `controller` /
	// `kubeletPlugin` / `podAnnotations` cannot happen in practice. If
	// it ever did (e.g., a hand-crafted unit test or a malformed
	// override that's also broken for the DRA chart itself), the helper
	// silently replaces the wrong-type value with a fresh map and lands
	// the annotation on top.
	for _, podPath := range []string{"controller", "kubeletPlugin"} {
		section, _ := draValues[podPath].(map[string]any)
		if section == nil {
			section = make(map[string]any)
			draValues[podPath] = section
		}
		annotations, _ := section["podAnnotations"].(map[string]any)
		if annotations == nil {
			annotations = make(map[string]any)
			section["podAnnotations"] = annotations
		}
		annotations[draChartVersionAnnotation] = gpuOperatorVersion
	}
}

// ResolveNodewrightTunedAccelerator applies recipe.ResolveTunedAccelerator to
// every component's resolved values.
func ResolveNodewrightTunedAccelerator(componentValues map[string]map[string]any) {
	for component, values := range componentValues {
		recipe.ResolveTunedAccelerator(component, values)
	}
}
