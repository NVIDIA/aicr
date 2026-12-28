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

package aicr

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"

	"aicr.run/pkg/artifact"
	appconfig "aicr.run/pkg/config"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/oci"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/snapshotter"
)

// Config is a parsed AICRConfig document — the version-controlled file a team
// commits so their snapshot / recipe / bundle / validate / verify settings
// live beside the code they configure, rather than being retyped on each
// invocation.
//
// # Deriving options, not applying them
//
// A Config does not attach to a Client and is never consulted implicitly.
// Instead each method below DERIVES a populated options value, which the
// caller may then override:
//
//	cfg, err := aicr.LoadConfig(ctx, "aicr-config.yaml")
//	opts, err := cfg.BundleVerifyOptions()
//	opts.MinTrustLevel = "verified"   // caller wins, visibly
//	v, err := client.VerifyBundle(ctx, dir, opts)
//
// That shape is deliberate. The facade's options are plain structs, so a
// field left at its zero value is indistinguishable from one a caller set to
// the zero value on purpose — there is no equivalent of the CLI's
// cmd.IsSet. An implicit merge would therefore have to guess, and would
// silently hand back the config's value to a caller who deliberately cleared
// a setting. Deriving makes precedence one readable line at the call site
// instead of a merge rule the caller has to remember.
//
// It also matches what the CLI does: build options from config, then let an
// explicitly-set flag win. The flag half necessarily stays in pkg/cli, which
// is the only layer that knows a flag was set.
//
// # Nil safety
//
// Every method tolerates a nil Config and nil spec sections, returning zero
// values rather than erroring. A caller that did not supply a config can
// derive unconditionally and get "nothing configured", which is what the CLI
// does when --config is absent.
type Config struct {
	internal *appconfig.AICRConfig
}

// LoadConfig reads and validates an AICRConfig from a file path or an
// HTTP(S) URL.
//
// Errors keep the loader's structured codes — ErrCodeNotFound for a missing
// file, ErrCodeInvalidRequest for malformed input or a strict-decode
// rejection, ErrCodeUnavailable for an HTTP failure — rather than being
// flattened.
//
// # Criteria values are validated later, not here
//
// Loading checks structure, not criteria MEMBERSHIP. Whether "eks" or some
// value your own catalog defines is legal depends on the CriteriaRegistry,
// which is per-DataProvider — and the provider named by spec.recipe.data does
// not exist yet at load time. Validating here could only check the embedded
// catalog, which would reject every externally-contributed value and make a
// config-driven external catalog unusable.
//
// So membership is checked at RecipeCriteria, where a registry is in hand:
//
//	cfg, err := aicr.LoadConfig(ctx, path)          // structure
//	source, _ := cfg.RecipeSource()                 // spec.recipe.data
//	client, err := aicr.NewClient(aicr.WithRecipeSource(source))
//	err = client.LoadCatalog(ctx)                   // seeds the registry
//	criteria, err := cfg.RecipeCriteria(client.CriteriaRegistry())  // membership
//
// A value in no catalog still fails — at that last step rather than the
// first.
func LoadConfig(ctx context.Context, source string) (*Config, error) {
	if ctx == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}
	if source == "" {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "config source is required (got empty)")
	}
	loaded, err := appconfig.Load(ctx, source)
	if err != nil {
		// Don't re-wrap: Load already returns coded errors, and the code is
		// how a caller tells "no such file" from "this file is malformed".
		return nil, err
	}
	return WrapConfig(loaded), nil
}

// WrapConfig lifts an AICRConfig parsed elsewhere into the facade type, for
// callers that already hold one from pkg/config. Returns nil for nil input,
// mirroring WrapSnapshot.
func WrapConfig(c *appconfig.AICRConfig) *Config {
	if c == nil {
		return nil
	}
	return &Config{internal: c}
}

// Unwrap returns the underlying AICRConfig, for callers that need a spec field
// this facade does not project. Returns nil for a nil Config.
//
// Reaching for this is a signal worth acting on: it means the facade is
// missing a derivation someone needs. Prefer opening an issue over building
// on the raw document, since pkg/config carries no stability guarantee.
func (c *Config) Unwrap() *appconfig.AICRConfig {
	if c == nil {
		return nil
	}
	return c.internal
}

// BundleVerifyOptions derives Client.VerifyBundle options from spec.verify.
//
// The mapping is one-to-one: spec.verify.trust supplies
// CertificateIdentityRegexp, Key, and TrustRoot, and spec.verify.policy
// supplies MinTrustLevel, RequireCreator, and CLIVersionConstraint. That
// alignment is not a coincidence — BundleVerifyOptions was shaped to mirror
// VerifySpec so this stayed a copy rather than a translation table.
//
// IgnoreTLog has no config counterpart and is left false. It weakens the trust
// floor by dropping the transparency-log requirement, and keeping it
// command-line-only means a checked-in file can never silently disable that
// check.
//
// An empty MinTrustLevel is preserved rather than defaulted here, so
// VerifyBundle applies its own "max" default. Setting it in this layer would
// hide which of the two chose the floor.
//
// Returns an error when spec.verify is present but malformed.
func (c *Config) BundleVerifyOptions() (BundleVerifyOptions, error) {
	if c == nil || c.internal == nil {
		return BundleVerifyOptions{}, nil
	}
	resolved, err := c.internal.Verification().Resolve()
	if err != nil {
		// Already coded, and the message carries the spec path that failed.
		return BundleVerifyOptions{}, err
	}
	if resolved == nil {
		return BundleVerifyOptions{}, nil
	}
	return BundleVerifyOptions{
		CertificateIdentityRegexp: resolved.CertificateIdentityRegexp,
		Key:                       resolved.Key,
		TrustRoot:                 resolved.TrustRoot,
		MinTrustLevel:             resolved.MinTrustLevel,
		RequireCreator:            resolved.RequireCreator,
		CLIVersionConstraint:      resolved.VersionConstraint,
	}, nil
}

// RecipeSource derives the Client recipe source from spec.recipe.data and
// spec.recipe.catalogs, and reports whether the document configured one.
// spec.recipe.catalogs yields a ComposedSource of those catalogs with
// spec.recipe.data, when set, layered over it with last-wins precedence.
//
// This is the piece that lets a committed config stand up a Client at all: a
// non-empty data directory yields a FilesystemSource layered over the embedded
// recipe data, matching `aicr recipe --data`. When false is returned the
// caller supplies its own source, normally EmbeddedSource. externalOnly selects
// ExternalFilesystemSource instead; a missing directory then fails at Client
// construction rather than falling back to embedded data.
//
// Deliberately NOT folded into a Client option. Recipe source is fixed at
// construction — a Client owns its DataProvider for its whole lifetime — so
// this belongs in the NewClient call rather than in a per-operation options
// value.
func (c *Config) RecipeSource() (RecipeSourceOption, bool) {
	if c == nil || c.internal == nil {
		return RecipeSourceOption{}, false
	}
	dir := c.internal.Recipe().DataDir()
	if c.IsExternalOnly() {
		return ExternalFilesystemSource(dir), true
	}
	if refs := c.CatalogList(); len(refs) > 0 {
		catalogs := make([]RecipeSourceOption, 0, len(refs))
		for _, ref := range refs {
			catalogs = append(catalogs, CatalogSource(ref))
		}
		return ComposedSource(catalogs...).WithOverride(dir), true
	}
	if dir == "" {
		return RecipeSourceOption{}, false
	}
	return FilesystemSource(dir), true
}

// CatalogList reports spec.recipe.catalogs: the catalogs to compose, each
// "nvidia" or a catalog directory. It returns nil when none is set or the
// Config is nil.
func (c *Config) CatalogList() []string {
	if c == nil || c.internal == nil {
		return nil
	}
	return c.internal.Recipe().CatalogList()
}

// IsExternalOnly reports spec.recipe.externalOnly.
func (c *Config) IsExternalOnly() bool {
	return c != nil && c.internal != nil && c.internal.Recipe().IsExternalOnly()
}

// RecipeCriteria derives resolve criteria from spec.recipe.criteria, parsed
// against the supplied registry so a value contributed by a --data overlay
// validates against the same DataProvider the Client resolves with. Pass
// Client.CriteriaRegistry(); a nil registry falls back to the embedded
// catalog.
//
// Returns an empty (non-nil) Criteria when the document states none, so the
// result is always safe to hand to a resolve call or to overwrite field by
// field.
func (c *Config) RecipeCriteria(reg *CriteriaRegistry) (*Criteria, error) {
	if c == nil || c.internal == nil {
		return &Criteria{}, nil
	}
	resolved, err := c.internal.Recipe().ResolveCriteriaWithRegistry(reg)
	if err != nil {
		// Coded ErrCodeInvalidRequest, naming the offending spec field.
		return nil, err
	}
	return WrapCriteria(resolved), nil
}

// RecipeResolveOptions derives the resolve options spec.recipe carries:
// the configuration profile selection (spec.recipe.profile) and the Slurm
// accounting mode (spec.recipe.configuration.slurm.accounting.mode).
//
// Returns a nil slice when the document sets neither, so it can be appended to
// a caller's own options unconditionally:
//
//	opts, err := cfg.RecipeResolveOptions()
//	opts = append(opts, aicr.WithProfile(flagProfile))  // caller wins: later option overwrites
func (c *Config) RecipeResolveOptions() ([]RecipeResolveOption, error) {
	if c == nil || c.internal == nil {
		return nil, nil
	}
	spec := c.internal.Recipe()

	var out []RecipeResolveOption
	if profile := spec.ProfileSelection(); profile != "" {
		out = append(out, WithProfile(profile))
	}

	mode, set, err := spec.ResolveAccountingMode()
	if err != nil {
		return nil, err
	}
	if set {
		out = append(out, WithAccountingMode(string(mode)))
	}

	// Every generation-time selection must be projected here. This method is
	// the canonical config-to-options conversion for SDK callers, so omitting
	// one silently drops it for anyone who configures it in a document rather
	// than through an option.
	riMode, riSet, err := spec.ResolveRuntimeInventoryMode()
	if err != nil {
		return nil, err
	}
	if riSet {
		out = append(out, WithRuntimeInventoryMode(string(riMode)))
	}

	tcpxoMapping, tcpxoSet, err := spec.ResolveGKETCPXOInterfaces()
	if err != nil {
		return nil, err
	}
	if tcpxoSet {
		out = append(out, WithGKETCPXOInterfaces(recipe.FormatGKETCPXOInterfaces(tcpxoMapping)))
	}
	return out, nil
}

// RecipeProfile returns spec.recipe.profile, the configuration-profile
// selection in name=value form. Empty when unset.
//
// RecipeResolveOptions already folds this into a ready-to-use option; this
// raw accessor exists for callers that must apply their own precedence first,
// which is exactly what the CLI does when overlaying an explicitly-set
// --profile flag. Reach for the options form unless you need the raw value.
func (c *Config) RecipeProfile() string {
	if c == nil || c.internal == nil {
		return ""
	}
	return c.internal.Recipe().ProfileSelection()
}

// RecipeAccountingMode returns the Slurm accounting mode from
// spec.recipe.configuration.slurm.accounting.mode, and reports whether the
// document set one. Same raw-accessor rationale as RecipeProfile.
//
// Returns an error when the configured value is not a valid accounting mode.
func (c *Config) RecipeAccountingMode() (string, bool, error) {
	if c == nil || c.internal == nil {
		return "", false, nil
	}
	mode, set, err := c.internal.Recipe().ResolveAccountingMode()
	if err != nil {
		return "", false, err
	}
	return string(mode), set, nil
}

// RecipeRuntimeInventoryMode returns
// spec.recipe.configuration.runtimeInventory.mode and whether the document set
// one. Same raw-accessor rationale as RecipeAccountingMode.
//
// Returns an error when the configured value is not a valid mode.
func (c *Config) RecipeRuntimeInventoryMode() (string, bool, error) {
	if c == nil || c.internal == nil {
		return "", false, nil
	}
	mode, set, err := c.internal.Recipe().ResolveRuntimeInventoryMode()
	if err != nil {
		return "", false, err
	}
	return string(mode), set, nil
}

// RecipeGKETCPXOInterfaces returns
// spec.recipe.configuration.gke.tcpxoInterfaces in the canonical string form
// ParseGKETCPXOInterfaces accepts, and whether the document set one. Same
// raw-accessor rationale as RecipeProfile — RecipeResolveOptions is the
// ready-to-use form.
//
// Returns an error when the configured mapping is invalid.
func (c *Config) RecipeGKETCPXOInterfaces() (string, bool, error) {
	if c == nil || c.internal == nil {
		return "", false, nil
	}
	mapping, set, err := c.internal.Recipe().ResolveGKETCPXOInterfaces()
	if err != nil {
		return "", false, err
	}
	if !set {
		return "", false, nil
	}
	return recipe.FormatGKETCPXOInterfaces(mapping), true, nil
}

// SnapshotPath returns spec.recipe.input.snapshot, the snapshot a committed
// config resolves against. Empty when unset; hand a non-empty value to
// Client.LoadSnapshot.
func (c *Config) SnapshotPath() string {
	if c == nil || c.internal == nil {
		return ""
	}
	return c.internal.Recipe().SnapshotPath()
}

// IsCriteriaStrict reports spec.recipe.criteriaStrict, which rejects criteria
// values outside the embedded catalog — hiding registry entries contributed by
// a --data overlay.
//
// Exposed as a plain read rather than applied inside RecipeCriteria on
// purpose: strictness is a property of the CriteriaRegistry, which is shared
// per-DataProvider, so a derivation method that set it would mutate state the
// caller shares with every other operation on that Client. The caller applies
// it deliberately, or not at all.
func (c *Config) IsCriteriaStrict() bool {
	if c == nil || c.internal == nil {
		return false
	}
	return c.internal.Recipe().IsCriteriaStrict()
}

// IsRequireEvidence reports spec.recipe.requireEvidence, which rejects a
// resolved recipe that has no committed evidence pointer. The caller applies
// it after resolution. It does not change catalog matching.
func (c *Config) IsRequireEvidence() bool {
	if c == nil || c.internal == nil {
		return false
	}
	return c.internal.Recipe().IsRequireEvidence()
}

// BundleOptions derives Client.MakeBundle options from spec.bundle, as plain
// fields rather than a built *BundleConfig — so a caller (the CLI in
// particular) can read and override individual settings with its own flag
// precedence instead of reaching into an opaque built config.
//
// Nineteen flat fields project the bundler settings the section configures —
// deployment (deployer, repo, value overrides, dynamic values, vendoring, app
// name, Argo CD settings), scheduling (system/accelerated selectors and tolerations, DRA
// eviction label, workload gate and selector, node count, storage classes),
// and the two attestation flags the bundler itself reads (attest, certificate
// identity regexp). OIDCResolve carries what reaches the attester rather than
// the bundler: the Attest gate, DeviceFlow, FulcioURL, RekorURL, SigningKey,
// and the derived UseTUFSigningConfig.
//
// # What is deliberately NOT projected here
//
// RecipeInput, OutputTarget, OutputTargetRaw, ImageRefs, InsecureTLS and
// PlainHTTP are CALLER-side settings — which recipe to bundle, where to push
// the result, and how to reach that registry — not bundler settings, so they
// have no home on BundleOptions. BundleInputOptions carries them.
//
// # Zero values
//
// PromptWriter is also left nil, because config cannot carry an io.Writer. A
// nil writer is treated as io.Discard, so a derived DeviceFlow discards the
// verification URL and user code and the lazy attester then blocks until the
// context deadline on first Attest(). That fails closed — no wrong signature —
// but the caller must set OIDCResolve.PromptWriter to use device flow at all.
// Erroring here instead would break derive-don't-apply: a caller may well
// supply their own Attester and never reach the device flow.
//
// Attester, BinaryAttestation, OutputDir and Timeout are left at their zero
// values. None has a spec.bundle counterpart, and defaulting them here would
// hide which layer chose. A caller sets them after deriving, which is the
// same precedence the CLI applies to an explicitly-set flag.
//
// Returns an error when spec.bundle is present but malformed.
func (c *Config) BundleOptions() (BundleOptions, error) {
	if c == nil || c.internal == nil {
		return BundleOptions{}, nil
	}
	resolved, err := c.internal.Bundle().Resolve()
	if err != nil {
		// Already coded, and the message carries the spec path that failed.
		return BundleOptions{}, err
	}

	// Signing-mode exclusivity and the key's normal form are settled by
	// Resolve (config.resolveSigningKey), so every caller of it inherits them
	// rather than each derivation repeating the rule.
	return BundleOptions{
		Deployer:                   resolved.Deployer,
		Repo:                       resolved.Repo,
		ValueOverrides:             resolved.ValueOverrides,
		DynamicValues:              resolved.DynamicValues,
		SystemNodeSelector:         resolved.SystemNodeSelector,
		SystemNodeTolerations:      resolved.SystemNodeTolerations,
		AcceleratedNodeSelector:    resolved.AcceleratedNodeSelector,
		AcceleratedNodeTolerations: resolved.AcceleratedNodeTolerations,
		// Pointer field: nil means the document said nothing. bundlerConfig
		// leaves the bundler's NVIDIA-documented default in place rather than
		// overwriting it with a zero label; passing the pointer straight
		// through here preserves that distinction.
		DRAEvictionNodeLabel: resolved.DRAEvictionNodeLabel,
		WorkloadGate:         resolved.WorkloadGate,
		WorkloadSelector:     resolved.WorkloadSelector,
		Nodes:                resolved.Nodes,
		SizeMemory:           resolved.SizeMemory,
		StorageClass:         resolved.StorageClass,
		SharedStorageClass:   resolved.SharedStorageClass,
		RuntimeMetrics:       resolved.RuntimeMetrics,
		Attest:               resolved.Attest,
		CertIDRegexp:         resolved.CertIDRegexp,
		VendorCharts:         resolved.VendorCharts,
		AppName:              resolved.AppName,
		ArgoCD:               resolved.ArgoCD,
		OIDCResolve: OIDCResolveOptions{
			Attest:     resolved.Attest,
			DeviceFlow: resolved.OIDCDeviceFlow,
			FulcioURL:  resolved.FulcioURL,
			RekorURL:   resolved.RekorURL,
			SigningKey: resolved.SigningKey,
			// Mirrors the CLI's signingTargetFromFlags: with no explicit Rekor
			// URL, sign against the TUF-distributed signing config (Rekor v2,
			// #1650) rather than falling through transparencyForOptions to
			// NewRekorPolicy("") — public Rekor v1.
			//
			// Without this a config-driven SDK sign silently records to the
			// legacy log while the identical CLI invocation records to v2.
			// AttestationSpec carries no signing-config or TUF field, so
			// rekorURL is the only signal config can give: setting it is an
			// explicit v1 choice, and leaving it empty takes the same default
			// the CLI does.
			UseTUFSigningConfig: resolved.RekorURL == "",
		},
	}, nil
}

// BundleInputOptions carries the spec.bundle fields the CALLER consumes, not
// the bundler: which recipe to load, which image-refs file to write to, and
// where to push the finished bundle.
//
// Separate from BundleOptions on purpose. MakeBundle takes an already-resolved
// RecipeResult and does not push — the caller does, after it returns — so
// these on MakeBundle's parameter would be surface that nothing reads. The
// transport pair mirrors EvidenceOptions/SignOptions carrying
// PlainHTTP/InsecureTLS for the same "the caller reaches a registry,
// MakeBundle does not" reason.
type BundleInputOptions struct {
	RecipePath      string
	ImageRefsPath   string
	OutputTarget    *oci.Reference
	OutputTargetRaw string
	InsecureTLS     bool
	PlainHTTP       bool
}

// BundleInputOptions derives the caller-side spec.bundle settings: which
// recipe to bundle, which image-refs file to write to, where to push the
// finished bundle, and how to reach that registry. None of these reach
// MakeBundle — BundleOptions carries what the bundler itself reads.
//
// Returns the zero value for a nil Config or an absent spec.bundle, and an
// error when the section is present but malformed.
func (c *Config) BundleInputOptions() (BundleInputOptions, error) {
	if c == nil || c.internal == nil {
		return BundleInputOptions{}, nil
	}
	resolved, err := c.internal.Bundle().Resolve()
	if err != nil {
		// Already coded, and the message carries the spec path that failed.
		return BundleInputOptions{}, err
	}
	return BundleInputOptions{
		RecipePath:      resolved.RecipeInput,
		ImageRefsPath:   resolved.ImageRefs,
		OutputTarget:    resolved.OutputTarget,
		OutputTargetRaw: resolved.OutputTargetRaw,
		InsecureTLS:     resolved.InsecureTLS,
		PlainHTTP:       resolved.PlainHTTP,
	}, nil
}

// ValidateSettings carries settings from spec.validate.agent,
// spec.validate.execution and spec.validate.scale. Fields are exported so a
// caller derives, then overrides any of them before use — the same
// derive-don't-apply precedence the other derivations use.
//
// Not every field reaches Client.ValidateState. Image, JobName,
// ServiceAccountName and RequireGPU configure the live snapshot-capture
// agent's Kubernetes Job, and ValidateState has no option to accept them
// through — see options.go. They are carried here anyway so a caller (the
// CLI's parseValidateAgentConfig, in particular) can read spec.validate.agent
// with its own flag-over-config precedence instead of reaching for Unwrap().
// The remaining eleven fields (Namespace, ValidatorServiceAccountName,
// ImagePullSecrets, NodeSelector, Tolerations, Phases, SkipChecks, NoCluster,
// Cleanup, FailFast, Timeout) do reach ValidateState via a matching option.
// ScaleEnvironment and ScaleRunnerNodeSelector reach Client.ValidateScale
// instead, which is the only entry point that reads them.
type ValidateSettings struct {
	Namespace string

	// Image, JobName, ServiceAccountName and RequireGPU have no
	// ValidateState option — see the type godoc above. A caller feeds them
	// into its own agent/Job construction instead of ValidateState.
	Image              string
	ImagePullSecrets   []string
	JobName            string
	ServiceAccountName string
	NodeSelector       map[string]string
	Tolerations        []corev1.Toleration
	RequireGPU         bool
	Phases             []Phase

	// ValidatorServiceAccountName is
	// spec.validate.agent.validatorServiceAccountName verbatim. It reaches
	// ValidateState through WithValidatorServiceAccountName.
	ValidatorServiceAccountName string

	// SkipChecks is spec.validate.execution.skipChecks verbatim. It reaches
	// ValidateState through WithValidationSkipChecks.
	SkipChecks []string

	NoCluster bool

	// Cleanup is INVERTED against spec.validate.execution.noCleanup. The
	// config field says "do not clean up"; this says "clean up". Passing it
	// through straight would delete artifacts a post-mortem asked to keep.
	Cleanup bool

	// FailFast and Timeout stay pointers so "config said nothing" remains
	// distinct from an explicit false / 0s, letting the caller's own default
	// apply rather than being overridden by a zero value.
	FailFast *bool
	Timeout  *time.Duration

	// ScaleEnvironment is spec.validate.scale.environment and
	// ScaleRunnerNodeSelector is spec.validate.scale.runnerNodeSelector, both
	// verbatim. They reach the run through WithValidationScaleEnvironment and
	// WithValidationScaleRunnerNodeSelector, and the scale phase alone reads
	// them: every entry point taking ValidateOptions forwards both, so a
	// preflight is judged on the values the run it precedes will use.
	ScaleEnvironment        string
	ScaleRunnerNodeSelector map[string]string
}

// ValidateSettings derives settings from spec.validate.agent,
// spec.validate.execution and spec.validate.scale, as a plain value rather
// than an opaque option slice — so a caller (the CLI, in particular) can read
// and override individual fields with its own flag precedence instead of
// replaying a built option list.
//
// Seventeen settings project: namespace, image, image pull secrets, job name,
// service account name, validator service account name, node selector,
// tolerations, require-GPU, phases, skip checks, no-cluster, cleanup,
// fail-fast, timeout, scale environment and scale runner node selector. Only
// eleven of them reach Client.ValidateState — image, job name, service account
// name and require-GPU have no ValidateState counterpart and are carried
// purely for the caller's own agent/Job construction, and the two scale
// settings are read by Client.ValidateScale instead. See the ValidateSettings
// type godoc for which is which.
//
// # Where the rest of spec.validate goes
//
// The section is not served by this method alone, which the per-section table
// in docs/integrator/go-library.md records:
//
//   - FailOnError, StrictResults, RecipePath and SnapshotPath are consumed by
//     the CALLER, not by ValidateState, so a caller still needs them projected
//     to apply its own flag-over-config precedence — just not on this type.
//     ValidateInputOptions carries them.
//   - EvidenceAttestation configures the recipe-evidence bundle.
//     EvidenceAttestationOptions derives it; it is not folded in here because
//     it targets Client.EmitRecipeEvidence rather than ValidateState.
//   - EvidenceCNCF configures CNCF AI Conformance evidence.
//     CNCFEvidenceOptions derives it for Client.RenderCNCFEvidenceWithResult
//     after ValidateState, rather than for ValidateState itself.
//
// # Two mappings that are not pass-throughs
//
// NoCleanup is INVERTED: the config field says "do not clean up", the field
// says "clean up". Passing it straight through would delete artifacts a
// post-mortem asked to keep, silently and in either direction.
//
// Phases are cast, not re-parsed, because Validation().Resolve() already
// rejects an unknown entry and names the spec field — on the WrapConfig path
// too, since that check lives in Resolve rather than in the loader.
//
// # A zero value is not a safe default
//
// Cleanup: false is the opposite of the CLI's own default (clean up). A
// caller that cannot distinguish "no spec.validate at all" from "spec.validate
// is present but silent about cleanup" and always applies the returned value
// as-is will leave the cluster-admin ClusterRoleBinding and validator Jobs
// active on the plain, no-config invocation — silently, since nothing errors.
// This is the same hazard SnapshotAgentConfig documents for Privileged; see
// "# The bool" below for the signal that resolves it.
//
// # The bool
//
// The second return reports whether spec.validate is present — true when the
// section exists (even if silent about every field), false for a nil Config,
// a nil internal document, or a document that omits the section — mirroring
// SnapshotAgentConfig's bool exactly, including why it exists: a caller
// deriving unconditionally (before it knows whether --config was even given)
// otherwise cannot tell "the document made no validate decisions, supply your
// own defaults" from "the document decided every field, apply them as-is",
// and only one of those is safe to treat as-is.
//
// Returns an error when spec.validate is present but malformed.
func (c *Config) ValidateSettings() (ValidateSettings, bool, error) {
	// The section-presence check is load-bearing and cannot be replaced by a
	// nil check on the resolved value: Resolve() returns a NON-nil
	// ValidateResolved for an absent section (same contract as
	// SnapshotSpec.Resolve), so falling through would apply Cleanup: true to a
	// document that never opted into validate configuration at all. It is also
	// exactly the presence signal the second return value surfaces.
	if c == nil || c.internal == nil || c.internal.Validation() == nil {
		return ValidateSettings{}, false, nil
	}
	resolved, err := c.internal.Validation().Resolve()
	if err != nil {
		// Already coded, and the message carries the spec path that failed.
		return ValidateSettings{}, true, err
	}

	// Cast, don't re-parse: Validation().Resolve() rejects an unknown phase
	// before returning, on both the LoadConfig and WrapConfig paths.
	var phases []Phase
	if len(resolved.Phases) > 0 {
		phases = make([]Phase, len(resolved.Phases))
		for i, p := range resolved.Phases {
			phases[i] = Phase(p)
		}
	}

	return ValidateSettings{
		Namespace:                   resolved.Namespace,
		Image:                       resolved.Image,
		ImagePullSecrets:            resolved.ImagePullSecrets,
		JobName:                     resolved.JobName,
		ServiceAccountName:          resolved.ServiceAccountName,
		ValidatorServiceAccountName: resolved.ValidatorServiceAccountName,
		NodeSelector:                resolved.NodeSelector,
		Tolerations:                 resolved.Tolerations,
		RequireGPU:                  resolved.RequireGPU,
		Phases:                      phases,
		SkipChecks:                  resolved.SkipChecks,
		NoCluster:                   resolved.NoCluster,
		// Inverted on purpose. See the field godoc.
		Cleanup:  !resolved.NoCleanup,
		FailFast: resolved.FailFast,
		Timeout:  resolved.Timeout,
		// Scale-only; every other phase ignores both.
		ScaleEnvironment:        resolved.ScaleEnvironment,
		ScaleRunnerNodeSelector: resolved.ScaleRunnerNodeSelector,
	}, true, nil
}

// ValidateInputOptions carries the spec.validate fields the CALLER consumes
// rather than the validator: which recipe and snapshot to validate, whether a
// failed check should fail the caller, and whether strict results apply.
//
// Separate from ValidateSettings on purpose. ValidateState takes an
// already-resolved recipe and snapshot, and it reports check results without
// acting on them — so these four on ValidateSettings would be surface the
// validator never reads. The CLI needs them to apply flag-over-config
// precedence, which is why they are derived at all.
type ValidateInputOptions struct {
	RecipePath   string
	SnapshotPath string

	// FailOnError decides whether a failed check fails the CALLER. Pointer so
	// "config said nothing" stays distinct from an explicit false, letting the
	// caller's own default apply.
	FailOnError *bool

	// StrictResults asks the CALLER to apply StrictResultsError to the
	// combined report. Nil means config said nothing.
	StrictResults *bool
}

// ValidateInputOptions derives spec.validate.input,
// spec.validate.execution.failOnError and .strictResults — the four
// spec.validate fields a caller (not the validator) consumes, so a caller
// applying its own flag-over-config precedence does not need Unwrap() to read
// them.
//
// Returns the zero value for a nil Config or an absent spec.validate, and an
// error when the section is present but malformed.
func (c *Config) ValidateInputOptions() (ValidateInputOptions, error) {
	if c == nil || c.internal == nil {
		return ValidateInputOptions{}, nil
	}
	resolved, err := c.internal.Validation().Resolve()
	if err != nil {
		// Already coded, and the message carries the spec path that failed.
		return ValidateInputOptions{}, err
	}
	return ValidateInputOptions{
		RecipePath:    resolved.RecipePath,
		SnapshotPath:  resolved.SnapshotPath,
		FailOnError:   resolved.FailOnError,
		StrictResults: resolved.StrictResults,
	}, nil
}

// EvidenceAttestationOptions derives Client.EmitRecipeEvidence's options from
// spec.validate.evidence.attestation, and reports whether the document asked
// for a recipe-evidence bundle at all.
//
// Out is the enable gate, matching the spec field's own contract: an empty
// out leaves the path off even when bom/push/plainHTTP/insecureTLS are
// populated, so a half-filled section does not start emitting evidence. False
// therefore means "not configured", not "misconfigured" — a malformed section
// is an error instead. That is why this returns a bool rather than a
// zero-value EvidenceOptions: EmitRecipeEvidence rejects an empty OutDir with
// ErrCodeInvalidRequest, so a zero value alone could not tell a caller whether
// the document declined the bundle or fumbled it.
//
// Five fields project (out, bom, push, plainHTTP, insecureTLS). The rest of
// EvidenceOptions is deliberately caller-owned:
//
//   - Commit has no spec counterpart. It is stamped into the predicate as
//     aicrCommit, and it is a property of the running binary rather than of
//     the document. Set it after deriving.
//   - OIDCResolve is excluded by the spec itself: a keyless-signing identity
//     token is a short-lived secret and must not live in a version-controlled
//     file, and the signing mode it selects (a KMS SigningKey, private
//     Sigstore endpoints) is set per invocation. The caller resolves it at
//     sign time.
//   - Phases is the phases the run requested, which the evidence section
//     does not carry: spec.validate.execution.phases (ValidateSettings.Phases)
//     or the caller's own selection decides them. Set it after deriving.
//   - NoSign, Full and AllowMutableValidatorTags are command-line-only, for
//     the same reason FailOnError and IgnoreTLog are. All weaken the ARTIFACT:
//     NoSign pushes an unsigned bundle, Full ships unredacted payloads, and
//     AllowMutableValidatorTags attests a validator image by a tag that can
//     move. A checked-in file that can quietly turn off signing is a
//     supply-chain downgrade no reviewer would see in a diff, so adding spec
//     fields for them would close a "gap" that is actually a control.
//
// # Why plainHTTP and insecureTLS project anyway
//
// They weaken a run too, so the NoSign rule above is not "config may never
// weaken anything" — stated that broadly it would be contradicted by the two
// fields three lines into the return below. The line is the ARTIFACT versus
// the HOP.
//
// PlainHTTP and InsecureTLS configure the transport to a registry the same
// document already names in push. A document trusted to choose the push
// destination is trusted to describe how to reach it, which is why
// EvidenceOptions and SignOptions carry these at all while the bundler's own
// options do not — MakeBundle never reaches a registry.
//
// Neither field changes what the bundle attests or whether it is signed, and
// that is structural rather than a promise: both reach only the OCI transport,
// never SignStatement's Fulcio/Rekor call and never predicate or redaction
// construction.
//
// How the subject digest is pinned differs by path, and neither path reads it
// back from the weakened hop. Emit-and-push binds the digest computed locally
// while packaging, before any push begins. Signing an already-pushed artifact
// resolves the digest at pull time instead, but the pull is content-addressed
// and the materialized digest is checked for equality against the value the
// original packaging run recorded, failing closed on mismatch.
//
// So a tampered hop can corrupt or break the transfer; it cannot make the
// signature vouch for content that was never packaged.
//
// That is a narrower claim than "harmless". A committed plainHTTP or
// insecureTLS does weaken that hop, and it widens the threat model rather than
// just restating it: redirecting push needs a malicious document, whereas
// downgrading TLS on a destination the operator believes is protected only
// needs someone on the network path. It is accepted here because the
// destination is already the document's call. Treat it as a reviewable
// transport decision, not as evidence that excluding NoSign and Full is
// arbitrary.
//
// # spec.validate.evidence.cncf is projected separately
//
// The evidence section carries two kinds; this method covers one.
// CNCFEvidenceOptions covers the other — it is a separate method, not folded
// in here, because the two target different consumers: this one feeds
// Client.EmitRecipeEvidence, while CNCF AI Conformance evidence goes through
// Client.RenderCNCFEvidenceWithResult after the run.
//
// Returns (zero, false, nil) for a nil Config, an absent spec.validate, or an
// absent evidence.attestation. An empty out also returns ok=false, but unlike
// those three absent cases the other four fields (BOMPath, Push, PlainHTTP,
// InsecureTLS) still populate from the section — only OutDir stays empty.
// That split matters because out can come from elsewhere: the CLI's
// --emit-attestation flag can supply out itself while bom/push are
// configured (buildRecipeEvidenceConfig reads att.BOMPath/att.Push
// independently of att.OutDir). Zeroing the whole struct whenever out is
// empty would silently drop that half of the configuration on every run
// where out arrives some other way. Returns an error when the section is
// present but malformed.
func (c *Config) EvidenceAttestationOptions() (EvidenceOptions, bool, error) {
	if c == nil || c.internal == nil {
		return EvidenceOptions{}, false, nil
	}
	resolved, err := c.internal.Validation().Resolve()
	if err != nil {
		// Already coded, and the message carries the spec path that failed.
		return EvidenceOptions{}, false, err
	}
	if resolved == nil || resolved.EvidenceAttestation == nil {
		return EvidenceOptions{}, false, nil
	}
	att := resolved.EvidenceAttestation
	opts := EvidenceOptions{
		BOMPath:     att.BOM,
		Push:        att.Push,
		PlainHTTP:   att.PlainHTTP,
		InsecureTLS: att.InsecureTLS,
	}
	// The spec's own gate, not an extra one: EvidenceAttestationSpec.Out
	// documents that setting Out enables the path and an empty Out leaves it
	// off regardless of the other fields. The CLI applies the same rule in
	// buildRecipeEvidenceConfig, so honoring it here keeps a config-driven run
	// and a flag-driven run from diverging on the same document.
	//
	// The other four fields still populate above even in this branch: an
	// empty out here means "config didn't enable the path," not "config said
	// nothing about bom/push," and a caller resolving out from elsewhere
	// (e.g. a CLI flag) still needs them.
	if att.Out == "" {
		return opts, false, nil
	}
	opts.OutDir = att.Out
	return opts, true, nil
}

// CNCFEvidenceOptions carries spec.validate.evidence.cncf, the CNCF AI
// Conformance evidence settings (--evidence-dir / --cncf-submission). The
// CALLER reads it and applies its own flag precedence. Dir and CNCFSubmission
// require each other: a submission run executes ValidateState for the
// conformance phase and then renders the evidence into Dir with
// Client.RenderCNCFEvidenceWithResult, KubernetesVersion from the snapshot
// and NotApplicable carried into RenderCNCFEvidenceOptions, which is what
// aicr validate does. Dir without CNCFSubmission, or the reverse, is refused
// by the CLI; the Go caller applies the same rule.
type CNCFEvidenceOptions struct {
	// Dir is spec.validate.evidence.cncf.dir, the directory CNCF AI
	// Conformance evidence is written to.
	Dir string

	// CNCFSubmission is spec.validate.evidence.cncf.cncfSubmission: whether
	// the run writes CNCF AI Conformance submission evidence into Dir.
	CNCFSubmission bool

	// Features is always nil.
	//
	// Deprecated: spec.validate.evidence.cncf.features was removed with the
	// evidence collector script (#3602); a document that still sets it fails
	// to load. The field remains so the type keeps its shape.
	Features []string

	// NotApplicable is spec.validate.evidence.cncf.notApplicable: conditional
	// MUST requirements declared not applicable, keyed by upstream id with
	// the justification as value. It is RenderCNCFEvidenceOptions.NotApplicable.
	NotApplicable map[string]string

	// ConformanceVersion is spec.validate.evidence.cncf.conformanceVersion,
	// the checklist a submission certifies against instead of the cluster's
	// minor. It is CNCFSubmissionOptions.ConformanceVersion.
	ConformanceVersion string

	// Vendor is spec.validate.evidence.cncf.vendor, the PRODUCT.yaml
	// metadata of a submission; nil when unset. It is
	// CNCFSubmissionOptions.Vendor, and a submission run requires it.
	Vendor *CNCFVendor

	// Documented is spec.validate.evidence.cncf.documented: requirements
	// the run only observed, attested by public documentation. It is
	// RenderCNCFEvidenceOptions.Documented.
	Documented map[string]CNCFDocumentation
}

// CNCFEvidenceOptions derives spec.validate.evidence.cncf.
//
// Returns the zero value (never an error for an absent section) when the
// document has no spec.validate or no evidence.cncf block, and an error when
// spec.validate is present but malformed.
func (c *Config) CNCFEvidenceOptions() (CNCFEvidenceOptions, error) {
	if c == nil || c.internal == nil {
		return CNCFEvidenceOptions{}, nil
	}
	resolved, err := c.internal.Validation().Resolve()
	if err != nil {
		// Already coded, and the message carries the spec path that failed.
		return CNCFEvidenceOptions{}, err
	}
	if resolved.EvidenceCNCF == nil {
		return CNCFEvidenceOptions{}, nil
	}
	out := CNCFEvidenceOptions{
		Dir:                resolved.EvidenceCNCF.Dir,
		CNCFSubmission:     resolved.EvidenceCNCF.CNCFSubmission,
		NotApplicable:      resolved.EvidenceCNCF.NotApplicable,
		ConformanceVersion: resolved.EvidenceCNCF.ConformanceVersion,
	}
	if v := resolved.EvidenceCNCF.Vendor; v != nil {
		out.Vendor = &CNCFVendor{
			Name:              v.Name,
			PlatformName:      v.PlatformName,
			PlatformVersion:   v.PlatformVersion,
			Description:       v.Description,
			ContactEmail:      v.ContactEmail,
			WebsiteURL:        v.WebsiteURL,
			DocumentationURL:  v.DocumentationURL,
			RepoURL:           v.RepoURL,
			ProductLogoURL:    v.ProductLogoURL,
			K8sConformanceURL: v.K8sConformanceURL,
		}
	}
	if d := resolved.EvidenceCNCF.Documented; len(d) > 0 {
		out.Documented = make(map[string]CNCFDocumentation, len(d))
		for id, entry := range d {
			out.Documented[id] = CNCFDocumentation{Evidence: append([]string(nil), entry.Evidence...), Notes: entry.Notes}
		}
	}
	return out, nil
}

// SnapshotAgentConfig derives Client.CollectSnapshot's AgentConfig from
// spec.snapshot.
//
// These settings map onto the agent Job: namespace, image, image pull
// secrets, job name, service account, node selector, tolerations, require-GPU,
// runtime class, OS, max nodes per entry, resource requests and limits,
// timeout, cleanup and privileged.
//
// OS is parsed through the criteria registry rather than copied, matching what
// the CLI does with --os. That keeps undocumented values from reaching the
// agent, and it matters for exact matches: an unparsed "Talos" misses the
// agent's "talos" check and selects incompatible host mounts.
//
// AgentConfig's fields are exported, so a caller overrides any of them after
// deriving — the same derive-don't-apply precedence the other methods use, but
// without needing an options slice, because the type is a plain struct.
//
// # Three mappings that are not pass-throughs
//
// NoCleanup is INVERTED against Cleanup, the same shape spec.validate has.
//
// Privileged defaults to TRUE when config says nothing. The resolved field is
// a pointer precisely so "unset" stays distinct from an explicit false, and
// the CLI applies derefBoolOr(resolved.Privileged, true). Dereferencing a nil
// pointer to false here would silently drop privileges the collector needs,
// and the failure would surface as missing data rather than an error.
//
// Requests and Limits resolve as raw "name=quantity,..." strings — Resolve
// deliberately does not parse them — so they are parsed here and a malformed
// value is an error rather than a silently empty ResourceList.
//
// # What is deliberately NOT projected
//
// The whole spec.snapshot.output section is un-projected, and that is not an
// omission. Output describes DELIVERY; AgentConfig describes the collection
// Job, and the two are different concerns:
//
//   - output.format is applied at delivery. The Job always stages YAML in a
//     ConfigMap, so a format routed through AgentConfig would be silently
//     ignored (#2398).
//   - output.path and output.template are not AgentConfig.Output and
//     .TemplatePath. Per AgentConfig.Output's own godoc, any value that is not
//     a cm:// URI stages to an internal ConfigMap and delivery becomes the
//     caller's job. Projecting a file path there would look configured and
//     write nothing.
//
// Callers deliver with snapshotter.DeliverSnapshot, passing Snapshot.Raw.
//
// Kubeconfig, Debug, ClusterConfigPath, AKSGPUPoolsPath, GKEGPUPoolsPath,
// DiscoverNetwork, RunID and NameBase are left at their zero values. None has a spec.snapshot
// counterpart — they are per-invocation or caller-owned. NameBase in
// particular carries the "aicr" default prefix that lets an unset job name
// stay empty while deployed objects keep their released names, which is a
// decision the caller makes, not the document.
//
// Returns a zero-value AgentConfig (never nil) when the document has no
// spec.snapshot, and an error when the section is present but malformed.
//
// A zero value is not a working configuration: Privileged is false, which the
// collector generally needs true. That is deliberate. Defaults apply when the
// section EXISTS and is silent about a field; a document with no spec.snapshot
// at all made no snapshot decisions, so the facade does not invent them. A
// caller in that position supplies its own defaults, as the CLI does from its
// flag defaults.
//
// # The bool
//
// The second return reports whether spec.snapshot is present — true when the
// section exists (even if silent about every field), false for a nil Config,
// a nil internal document, or a document that omits the section. It exists
// for the same reason EvidenceAttestationOptions returns one: a caller
// deriving unconditionally (before it knows whether --config was even given)
// otherwise cannot tell "the document made no snapshot decisions, supply your
// own defaults" from "the document decided every field, apply them as-is" —
// both produce a populated *AgentConfig, and only one of them is safe to
// treat as-is. A caller that skips this bool and always applies the returned
// value silently drops privileges: an absent section returns
// Privileged: false, which the collector generally needs true.
func (c *Config) SnapshotAgentConfig() (*AgentConfig, bool, error) {
	// A zero-value AgentConfig rather than nil, so a caller that did not supply
	// a config (or supplied one without spec.snapshot) can derive
	// unconditionally and then set the caller-owned fields — matching the
	// "returns zero values" contract in the Config godoc.
	//
	// The section-presence check is load-bearing and cannot be replaced by a
	// nil check on the resolved value: Resolve() returns a NON-nil
	// SnapshotResolved for an absent section, so falling through would apply
	// the in-section defaults (Cleanup and Privileged both true) to a document
	// that never opted into snapshot configuration at all. It is also exactly
	// the presence signal the second return value surfaces.
	if c == nil || c.internal == nil || c.internal.Snapshot() == nil {
		return &AgentConfig{}, false, nil
	}
	resolved, err := c.internal.Snapshot().Resolve()
	if err != nil {
		// Already coded, and the message carries the spec path that failed.
		return nil, true, err
	}

	requests, err := snapshotter.ParseResourceList(resolved.Requests)
	if err != nil {
		return nil, true, errors.Wrap(errors.ErrCodeInvalidRequest,
			"invalid spec.snapshot.agent.requests", err)
	}
	limits, err := snapshotter.ParseResourceList(resolved.Limits)
	if err != nil {
		return nil, true, errors.Wrap(errors.ErrCodeInvalidRequest,
			"invalid spec.snapshot.agent.limits", err)
	}

	// The CLI parses --os through the criteria registry so only documented
	// values reach the agent and the in-pod collector factory, and so an
	// invalid value errors rather than traveling. Passing resolved.OS through
	// raw would skip both: "Talos" would miss the agent's exact "talos" match
	// and select incompatible host mounts.
	osValue := resolved.OS
	if osValue != "" {
		parsed, perr := recipe.NewCriteriaRegistry().ParseOS(osValue)
		if perr != nil {
			return nil, true, errors.Wrap(errors.ErrCodeInvalidRequest,
				"invalid spec.snapshot.agent.os", perr)
		}
		osValue = string(parsed)
	}

	cfg := &AgentConfig{
		Namespace:          resolved.Namespace,
		Image:              resolved.Image,
		ImagePullSecrets:   resolved.ImagePullSecrets,
		JobName:            resolved.JobName,
		ServiceAccountName: resolved.ServiceAccountName,
		NodeSelector:       resolved.NodeSelector,
		Tolerations:        resolved.Tolerations,
		RequireGPU:         resolved.RequireGPU,
		RuntimeClassName:   resolved.RuntimeClassName,
		OS:                 osValue,
		MaxNodesPerEntry:   resolved.MaxNodesPerEntry,
		Requests:           requests,
		Limits:             limits,
		// Inverted on purpose. See the godoc above.
		Cleanup: !resolved.NoCleanup,
		// Nil means config said nothing, and the collector's default is
		// privileged. See the godoc above.
		Privileged: resolved.Privileged == nil || *resolved.Privileged,
	}
	if resolved.Timeout != nil {
		cfg.Timeout = *resolved.Timeout
	}
	return cfg, true, nil
}

// SnapshotOutputOptions carries spec.snapshot.output — where and how a
// collected snapshot is written. Consumed by the caller performing delivery
// (snapshotter.DeliverSnapshot), not by Client.CollectSnapshot.
type SnapshotOutputOptions struct {
	// Path is spec.snapshot.output.path, the file the snapshot is written to.
	Path string

	// Format is spec.snapshot.output.format (yaml, json, or table), validated
	// by the loader.
	Format string

	// Template is spec.snapshot.output.template, a Go template rendered
	// instead of the structured formats. Requires Format yaml.
	Template string
}

// SnapshotOutputOptions derives snapshot DELIVERY settings from
// spec.snapshot.output.
//
// Deliberately separate from SnapshotAgentConfig. That method describes the
// collection Job and projects nothing from spec.snapshot.output, because output
// describes delivery and the Job always stages YAML in a ConfigMap — a format
// routed through AgentConfig would be silently ignored (#2398). These three
// fields are what a caller needs AFTER CollectSnapshot returns, to write the
// snapshot where the document asked.
//
// Returns the zero value (never an error for an absent section) when the
// document has no spec.snapshot or no output block.
func (c *Config) SnapshotOutputOptions() (SnapshotOutputOptions, error) {
	if c == nil || c.internal == nil || c.internal.Snapshot() == nil {
		return SnapshotOutputOptions{}, nil
	}
	resolved, err := c.internal.Snapshot().Resolve()
	if err != nil {
		// Already coded, and the message carries the spec path that failed.
		return SnapshotOutputOptions{}, err
	}
	return SnapshotOutputOptions{
		Path:     resolved.OutputPath,
		Format:   resolved.OutputFormat,
		Template: resolved.OutputTemplate,
	}, nil
}

// RecipeOutputOptions carries spec.recipe.output — where and in what format a
// generated recipe is written. Consumed by the caller after ResolveRecipe
// returns, not by the resolve itself.
type RecipeOutputOptions struct {
	// Path is spec.recipe.output.path. Empty when unset.
	Path string

	// Format is spec.recipe.output.format. Empty when unset, leaving the
	// caller's own default in place.
	Format string
}

// RecipeOutputOptions derives spec.recipe.output. Returns the zero value for a
// nil Config or an absent section — never an error, because the underlying
// accessors are nil-safe and perform no parsing.
func (c *Config) RecipeOutputOptions() RecipeOutputOptions {
	if c == nil || c.internal == nil {
		return RecipeOutputOptions{}
	}
	return RecipeOutputOptions{
		Path:   c.internal.Recipe().OutputPath(),
		Format: c.internal.Recipe().OutputFormat(),
	}
}

// RecipeArtifacts derives inventory choices without sharing mutable config slices.
func (c *Config) RecipeArtifacts() artifact.Options {
	if c == nil || c.internal == nil || c.internal.Spec.Recipe == nil || c.internal.Spec.Recipe.Artifacts == nil {
		return artifact.Options{}
	}
	result := *c.internal.Spec.Recipe.Artifacts
	result.AllowCatalogPins = append([]string(nil), result.AllowCatalogPins...)
	return result
}
