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

	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
	recipecat "aicr.run/pkg/recipe/catalog"
	"aicr.run/pkg/trustpolicy"
)

// CatalogArtifactVerification is the record of the check an OCI catalog
// passes before it is extracted: the manifest digest its signature covers, the
// content digest of what was extracted, the catalog rule and signer that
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

// CatalogArtifactVerification returns the record of the check this Client's
// OCISource catalog passed when the Client was constructed, and nil for any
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
