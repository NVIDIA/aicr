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
	"cmp"
	"context"
	stderrors "errors"
	"fmt"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/oci"
	"aicr.run/pkg/recipe"
	recipecat "aicr.run/pkg/recipe/catalog"
	"aicr.run/pkg/recipe/ocisource"
	"aicr.run/pkg/trustpolicy"
)

// CatalogArtifactVerification is the record of the check run on an OCI
// catalog before it is extracted: the manifest digest its signature covers,
// the content digest of what was extracted, the catalog rule and signer that
// admitted it, and, when nothing did, the warnings that say why.
//
// Deliberate transparent alias of pkg/recipe/catalog.ArtifactVerification, a
// flat, read-only record that tools/catalog-release reports too, so the SDK
// and the tool cannot disagree about what was checked.
type CatalogArtifactVerification = recipecat.ArtifactVerification

// catalogArtifactRecorder is the OCI source's provider, which keeps the record
// of the check it ran when it was built.
type catalogArtifactRecorder interface {
	ArtifactVerification() *recipecat.ArtifactVerification
}

var _ catalogArtifactRecorder = (*ocisource.Provider)(nil)

// CatalogArtifactVerification returns the record of the check run on this
// Client's OCISource catalog when the Client was constructed, and nil for any
// other source. Without WithTrustPolicy, Admitted is false for a catalog that
// loaded only because nothing enforced the check, and Warnings says why.
func (c *Client) CatalogArtifactVerification() *CatalogArtifactVerification {
	if c == nil || c.catalogArtifact == nil {
		return nil
	}
	return c.catalogArtifact.ArtifactVerification()
}

// buildSource builds the Client's data provider, under the WithTrustPolicy
// document when one was given, and keeps an OCI source's check record.
func (c *Client) buildSource(ctx context.Context, deps clientDependencies) (recipe.DataProvider, error) {
	var policy *trustpolicy.Policy
	if c.trustPolicyPath != nil {
		if *c.trustPolicyPath == "" {
			return nil, errors.New(errors.ErrCodeInvalidRequest, "WithTrustPolicy requires a policy file path")
		}
		loaded, err := trustpolicy.Load(ctx, *c.trustPolicyPath)
		if err != nil {
			return nil, err
		}
		policy = loaded
		c.trustPolicyDigest = loaded.ContentDigest()
	}
	dp, err := buildDataProvider(ctx, c.source, c.ociSource, policy, deps)
	if err != nil {
		return nil, err
	}
	if recorder, ok := dp.(catalogArtifactRecorder); ok {
		c.catalogArtifact = recorder
	}
	return dp, nil
}

// stagedCatalogArtifact is the part of *oci.StagedRecipeArtifact
// VerifyCatalogArtifact uses. Close removes everything staged and extracted.
type stagedCatalogArtifact interface {
	recipecat.StagedArtifact
	Close() error
}

var _ stagedCatalogArtifact = (*oci.StagedRecipeArtifact)(nil)

// stageCatalogArtifact is the default clientDependencies.stageCatalog. It
// never returns a typed nil artifact.
func stageCatalogArtifact(ctx context.Context, opts oci.RecipePullOptions) (stagedCatalogArtifact, error) {
	staged, err := oci.StageRecipeArtifact(ctx, opts)
	if err != nil {
		return nil, err
	}
	return staged, nil
}

// verifyCatalogRef pulls the artifact ref names, checks it with
// recipecat.VerifyArtifact, and removes what it pulled whatever the outcome.
func (c *Client) verifyCatalogRef(ctx context.Context, ref string, pin catalogPin,
	policy *trustpolicy.Policy) (v *CatalogArtifactVerification, err error) {

	if c.deps == nil || c.deps.stageCatalog == nil {
		return nil, errors.New(errors.ErrCodeInternal, "OCI catalog staging is unavailable")
	}
	pull := oci.RecipePullOptions{Repository: pin.repository, Selector: pin.selector}
	if c.ociSource.tempDir != nil {
		pull.TempDir = *c.ociSource.tempDir
	}
	staged, err := c.deps.stageCatalog(ctx, pull)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeUnavailable, "stage catalog "+ref)
	}
	if staged == nil {
		return nil, errors.New(errors.ErrCodeInternal, "OCI catalog staging returned no artifact")
	}
	defer func() {
		if closeErr := staged.Close(); closeErr != nil {
			v = nil
			err = stderrors.Join(err, errors.PropagateOrWrap(closeErr, errors.ErrCodeInternal,
				"remove the staged catalog "+ref))
		}
	}()

	_, v, err = recipecat.VerifyArtifact(ctx, staged, recipecat.ArtifactOptions{
		Reference:   ref,
		Repository:  pin.repository,
		Policy:      policy,
		Enforce:     true,
		TrustedRoot: c.deps.catalogTrustedRoot,
	})
	if err != nil {
		return nil, err
	}
	return v, nil
}

// verifyCatalogDir admits the catalog directory dir only under the policy's
// dir rule that pins its content digest and allows its metadata.name.
func verifyCatalogDir(ctx context.Context, dir string, policy *trustpolicy.Policy) (*CatalogArtifactVerification, error) {
	// One capture serves both the digest the rule pins and the name it
	// allows, so the two describe the same bytes. Read alone, a tree with no
	// registry.yaml cannot take the embedded catalog's name.
	snapshot, err := recipecat.CaptureDir(ctx, dir)
	if err != nil {
		return nil, err
	}
	v, _, err := admitCapturedDir(ctx, dir, snapshot, policy)
	return v, err
}

// admitCapturedDir admits snapshot, the catalog directory dir captured alone,
// only under the policy's dir rule that pins its content digest and allows its
// metadata.name, and also returns that rule, a pointer into
// policy.Spec.Catalogs.
func admitCapturedDir(ctx context.Context, dir string, snapshot *recipe.CatalogSnapshot,
	policy *trustpolicy.Policy) (*CatalogArtifactVerification, *trustpolicy.CatalogRule, error) {

	identity, err := snapshot.CatalogIdentity()
	if err != nil {
		return nil, nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "identify the catalog at "+dir)
	}
	content := identity.Digest
	rule, err := policy.CatalogRuleForDigest(content)
	if stderrors.Is(err, errors.New(errors.ErrCodeNotFound, "")) {
		return nil, nil, errors.New(errors.ErrCodeUnauthorized, fmt.Sprintf(
			"no catalog rule admits catalog directory %s: evidence trust policy %s has no dir rule whose "+
				"match.digest is its content digest %s. To fix: check that the directory holds the catalog you "+
				"expect, then pin that digest in the match.digest of a dir catalog rule",
			dir, cmp.Or(policy.Metadata.Name, "(unnamed)"), content))
	}
	if err != nil {
		return nil, nil, err
	}

	name, err := recipe.ReadCatalogName(ctx, snapshot)
	if err != nil {
		return nil, nil, err
	}
	if name != rule.Match.Name {
		declared := "no metadata.name"
		if name != "" {
			declared = fmt.Sprintf("metadata.name %q", name)
		}
		return nil, nil, errors.New(errors.ErrCodeUnauthorized, fmt.Sprintf(
			"catalog directory %s declares %s in %s, and catalog rule %s admits only %q",
			dir, declared, recipe.RegistryFileName, rule, rule.Match.Name))
	}
	return &CatalogArtifactVerification{
		Reference:     dir,
		ContentDigest: content,
		CatalogName:   name,
		Admitted:      true,
		Rule:          rule.String(),
	}, rule, nil
}
