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

// Package ocisource provides an owned recipe.DataProvider backed by one
// immutable-digest-selected OCI recipe artifact.
package ocisource

import (
	"context"
	stderrors "errors"
	"io"
	"io/fs"
	"log/slog"
	"slices"
	"sync"
	"time"

	"aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/defaults"
	apperrors "aicr.run/pkg/errors"
	"aicr.run/pkg/oci"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/catalog"
	"aicr.run/pkg/trustpolicy"
)

const closedSource = "OCI recipe source (closed)"

// Config configures one OCI-backed recipe provider. PullOptions must identify
// the artifact with an immutable sha256 manifest digest.
type Config struct {
	PullOptions oci.RecipePullOptions
	// Policy is the caller's trust policy. With one, construction fails unless
	// catalog.VerifyArtifact admits the artifact; without one, the artifact
	// loads whatever the check finds. Either way, each warning in the record
	// is logged.
	Policy *trustpolicy.Policy
	// Reference names the artifact, as the caller gave it, in the record and
	// in messages. It is required.
	Reference string
}

// Provider owns one staged OCI recipe artifact and delegates recipe reads to
// a standard LayeredDataProvider. The pointer is deliberately the cache key
// exposed to recipe: pointer dynamic values are comparable, and each Provider
// therefore receives isolated metadata, component, and criteria caches.
type Provider struct {
	mu       sync.Mutex
	inflight sync.WaitGroup

	delegate     recipe.DataProvider
	artifact     stagedRecipeArtifact
	verification *catalog.ArtifactVerification
	closed       bool

	closeOnce sync.Once
	closeErr  error
}

type stagedRecipeArtifact interface {
	catalog.StagedArtifact
	Close() error
}

type dependencies struct {
	stage           func(context.Context, oci.RecipePullOptions) (stagedRecipeArtifact, error)
	newLayered      func(context.Context, *recipe.EmbeddedDataProvider, recipe.LayeredProviderConfig) (recipe.DataProvider, error)
	validateCatalog func(context.Context, recipe.DataProvider) error
	timeout         time.Duration
	// trustedRoot is the Sigstore trust root; nil is the public-good root.
	trustedRoot attestation.TrustedRootSource
}

var (
	_ recipe.DataProvider  = (*Provider)(nil)
	_ io.Closer            = (*Provider)(nil)
	_ stagedRecipeArtifact = (*oci.StagedRecipeArtifact)(nil)
)

// New stages one OCI artifact, checks who signed it and materializes it with
// catalog.VerifyArtifact, then validates and exposes it as an overlay over
// embedded. One shared operation deadline bounded by
// defaults.OCIRecipeConstructionTimeout covers every phase; nested low-level
// phase deadlines can only shorten it.
func New(
	ctx context.Context,
	embedded *recipe.EmbeddedDataProvider,
	config Config,
) (*Provider, error) {

	return newWithDependencies(ctx, embedded, config, defaultDependencies())
}

func defaultDependencies() dependencies {
	return dependencies{
		stage: func(
			ctx context.Context,
			opts oci.RecipePullOptions,
		) (stagedRecipeArtifact, error) {

			return oci.StageRecipeArtifact(ctx, opts)
		},
		newLayered: func(
			ctx context.Context,
			embedded *recipe.EmbeddedDataProvider,
			config recipe.LayeredProviderConfig,
		) (recipe.DataProvider, error) {

			return recipe.NewLayeredDataProvider(ctx, embedded, config)
		},
		validateCatalog: validateCatalog,
		timeout:         defaults.OCIRecipeConstructionTimeout,
	}
}

func newWithDependencies(
	ctx context.Context,
	embedded *recipe.EmbeddedDataProvider,
	config Config,
	deps dependencies,
) (*Provider, error) {

	if ctx == nil {
		return nil, apperrors.New(apperrors.ErrCodeInvalidRequest,
			"context is required for OCI recipe source construction")
	}
	if embedded == nil {
		return nil, apperrors.New(apperrors.ErrCodeInvalidRequest,
			"embedded recipe data provider is required")
	}
	if err := validateDependencies(deps); err != nil {
		return nil, err
	}
	if config.Reference == "" {
		return nil, apperrors.New(apperrors.ErrCodeInvalidRequest,
			"OCI recipe source reference is required")
	}
	repository, err := catalog.CanonicalRepository(config.PullOptions.Repository)
	if err != nil {
		return nil, err
	}

	operationCtx, cancel := context.WithTimeout(ctx, deps.timeout)
	defer cancel()

	artifact, stageErr := deps.stage(operationCtx, config.PullOptions)
	if stageErr != nil {
		return nil, joinArtifactCleanup(stageErr, artifact)
	}
	if artifact == nil {
		return nil, apperrors.New(apperrors.ErrCodeInternal,
			"OCI recipe staging returned an incomplete artifact")
	}
	if contextErr := operationContextError(operationCtx); contextErr != nil {
		return nil, joinArtifactCleanup(contextErr, artifact)
	}

	materialized, verification, verifyErr := catalog.VerifyArtifact(operationCtx, artifact, catalog.ArtifactOptions{
		Reference:   config.Reference,
		Repository:  repository,
		Policy:      config.Policy,
		Enforce:     config.Policy != nil,
		TrustedRoot: deps.trustedRoot,
	})
	if verifyErr != nil {
		return nil, joinArtifactCleanup(verifyErr, artifact)
	}
	if contextErr := operationContextError(operationCtx); contextErr != nil {
		return nil, joinArtifactCleanup(contextErr, artifact)
	}
	if materialized == "" {
		return nil, joinArtifactCleanup(
			apperrors.New(apperrors.ErrCodeInternal,
				"OCI recipe materialization returned an empty directory"), artifact)
	}

	delegate, layeredErr := deps.newLayered(operationCtx, embedded, recipe.LayeredProviderConfig{
		ExternalDir:   materialized,
		MaxFileSize:   defaults.MaxOCIRecipeFileBytes,
		AllowSymlinks: false,
	})
	if layeredErr != nil {
		return nil, joinArtifactCleanup(
			apperrors.PropagateOrWrap(layeredErr, apperrors.ErrCodeInvalidRequest,
				"invalid materialized OCI recipe catalog"), artifact)
	}
	if delegate == nil {
		return nil, joinArtifactCleanup(
			apperrors.New(apperrors.ErrCodeInternal,
				"layered OCI recipe data provider is incomplete"), artifact)
	}

	provider := &Provider{delegate: delegate, artifact: artifact, verification: verification}
	if validationErr := deps.validateCatalog(operationCtx, provider); validationErr != nil {
		primary := operationContextError(operationCtx)
		if primary == nil {
			primary = apperrors.PropagateOrWrap(validationErr, apperrors.ErrCodeInvalidRequest,
				"invalid materialized OCI recipe catalog")
		}
		return nil, stderrors.Join(primary, provider.Close())
	}
	if err := operationContextError(operationCtx); err != nil {
		return nil, stderrors.Join(err, provider.Close())
	}
	for _, warning := range verification.Warnings {
		slog.Warn(warning)
	}
	return provider, nil
}

func validateDependencies(deps dependencies) error {
	if deps.stage == nil || deps.newLayered == nil || deps.validateCatalog == nil {
		return apperrors.New(apperrors.ErrCodeInternal,
			"OCI recipe source constructor dependencies are incomplete")
	}
	if deps.timeout <= 0 {
		return apperrors.New(apperrors.ErrCodeInternal,
			"OCI recipe source construction timeout must be positive")
	}
	return nil
}

func validateCatalog(ctx context.Context, provider recipe.DataProvider) error {
	// Force the layered provider's special registry merge before activation.
	// This rejects malformed external registry YAML in addition to the required
	// file check performed by NewLayeredDataProvider.
	if _, err := provider.ReadFile(ctx, recipe.RegistryFileName); err != nil {
		return apperrors.PropagateOrWrap(err, apperrors.ErrCodeInvalidRequest,
			"invalid OCI recipe component registry")
	}
	if _, err := recipe.LoadMetadataStoreFor(ctx, provider); err != nil {
		return apperrors.PropagateOrWrap(err, apperrors.ErrCodeInvalidRequest,
			"invalid OCI recipe metadata catalog")
	}
	return nil
}

func operationContextError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		if stderrors.Is(err, context.Canceled) {
			return apperrors.Wrap(apperrors.ErrCodeCanceled,
				"OCI recipe source construction canceled", err)
		}
		return apperrors.Wrap(apperrors.ErrCodeTimeout,
			"OCI recipe source construction timed out", err)
	}
	return nil
}

func joinArtifactCleanup(primary error, artifact stagedRecipeArtifact) error {
	if artifact == nil {
		return primary
	}
	cleanupErr := artifact.Close()
	if cleanupErr == nil {
		return primary
	}
	return stderrors.Join(primary, apperrors.PropagateOrWrap(
		cleanupErr, apperrors.ErrCodeInternal,
		"failed to clean up staged OCI recipe artifact"))
}

func (p *Provider) beginIO() (recipe.DataProvider, error) {
	if p == nil {
		return nil, providerUnavailableError()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.delegate == nil {
		return nil, providerUnavailableError()
	}
	p.inflight.Add(1)
	return p.delegate, nil
}

// ReadFile delegates to the standard layered provider while the owned
// materialization is open.
func (p *Provider) ReadFile(ctx context.Context, path string) ([]byte, error) {
	delegate, err := p.beginIO()
	if err != nil {
		return nil, err
	}
	defer p.inflight.Done()
	return delegate.ReadFile(ctx, path)
}

// WalkDir delegates to the standard layered provider while the owned
// materialization is open. The provider mutex is not held across callbacks;
// Close coordinates with the in-flight registration instead.
func (p *Provider) WalkDir(ctx context.Context, root string, fn fs.WalkDirFunc) error {
	delegate, err := p.beginIO()
	if err != nil {
		return err
	}
	defer p.inflight.Done()
	return delegate.WalkDir(ctx, root, fn)
}

// Source delegates provenance to the layered provider while open and returns
// a stable description after the materialized workspace has been closed.
func (p *Provider) Source(path string) string {
	if p == nil {
		return closedSource
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.delegate == nil {
		return closedSource
	}
	return p.delegate.Source(path)
}

// ExternalFiles returns the paths the artifact supplied, as the layered
// provider lists them, so checks that depend on what the site ships see an
// OCI catalog as they see a directory. It is empty once closed.
func (p *Provider) ExternalFiles() []string {
	delegate, err := p.beginIO()
	if err != nil {
		return nil
	}
	defer p.inflight.Done()
	if lister, ok := delegate.(interface{ ExternalFiles() []string }); ok {
		return lister.ExternalFiles()
	}
	return nil
}

// ReadFileLayers returns the embedded catalog's copy and the artifact's copy of
// a component file, as recipe.ReadFileLayers describes, while the owned
// materialization is open.
func (p *Provider) ReadFileLayers(ctx context.Context, name string) (recipe.FileLayers, error) {
	delegate, err := p.beginIO()
	if err != nil {
		return recipe.FileLayers{}, err
	}
	defer p.inflight.Done()
	return recipe.ReadFileLayers(ctx, delegate, name)
}

// ArtifactVerification returns a copy of the record of the check construction
// ran: who signed the artifact, what was extracted, and the warnings logged.
func (p *Provider) ArtifactVerification() *catalog.ArtifactVerification {
	if p == nil || p.verification == nil {
		return nil
	}
	v := *p.verification
	v.Warnings = slices.Clone(v.Warnings)
	if v.RekorLogIndex != nil {
		index := *v.RekorLogIndex
		v.RekorLogIndex = &index
	}
	return &v
}

// Close drains in-flight recipe reads and walks, evicts every cache keyed by
// this Provider, and releases only the private artifact child it owns. The
// checked result is cached for safe concurrent, idempotent use.
func (p *Provider) Close() error {
	if p == nil {
		return nil
	}
	p.closeOnce.Do(func() {
		p.mu.Lock()
		p.closed = true
		p.mu.Unlock()

		p.inflight.Wait()
		recipe.EvictCachedStore(p)
		recipe.EvictCachedRegistry(p)
		recipe.EvictCachedCriteriaRegistry(p)

		p.mu.Lock()
		artifact := p.artifact
		p.artifact = nil
		p.delegate = nil
		p.mu.Unlock()
		if artifact != nil {
			p.closeErr = apperrors.PropagateOrWrap(artifact.Close(),
				apperrors.ErrCodeInternal, "failed to close OCI recipe source")
		}
	})
	return p.closeErr
}

func providerUnavailableError() error {
	return apperrors.New(apperrors.ErrCodeUnavailable,
		"OCI recipe data provider is closed")
}
