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

package attestation

import (
	"context"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/serializer"
)

// ComputeRecipeDigest loads a recipe or overlay from path (auto-hydrating
// overlays through the recipe builder, the same path aicr validate -r
// takes) and returns the V4 canonical subject digest, the value that
// aicr validate --emit-attestation stamps into predicate.recipe.digest for
// newly produced evidence. The digest is a pure function of recipe
// content. metadata.version (the calling binary's own version) and
// metadata.catalog (the catalog identity) are excluded, so the same overlay
// resolves to the same digest regardless of which aicr binary or catalog
// computed it (see SubjectDigestV4). For a recipe without metadata.catalog
// the V4 digest equals the V3 digest, so a v3 pointer recorded before
// catalog identity existed still matches it.
//
// kubeconfig is consulted only when path is a cm://namespace/name URI.
// version is the running aicr version threaded into the recipe builder
// (still recorded in the recipe's metadata.version for provenance, just
// excluded from what gets hashed). dp is the DataProvider used to resolve
// recipe references (overlays, component values). Pass nil to fall back to
// the embedded provider when no external data source is configured.
func ComputeRecipeDigest(ctx context.Context, dp recipe.DataProvider, path, kubeconfig, version string) (string, error) {
	return ComputeRecipeDigestWithProfile(ctx, dp, path, kubeconfig, version, "")
}

// ComputeRecipeDigestWithProfile is ComputeRecipeDigest with an explicit
// name=value profile selection (same semantics as `aicr recipe --profile`).
// The selection applies only when path is an overlay: hydration then
// selects that profile value instead of the declaration's default. A
// hydrated RecipeResult input carries its own metadata.selectedProfile, so
// combining it with a non-empty profile is rejected as invalid. An empty
// profile behaves exactly like ComputeRecipeDigest.
func ComputeRecipeDigestWithProfile(
	ctx context.Context,
	dp recipe.DataProvider,
	path, kubeconfig, version, profile string,
) (string, error) {

	if path == "" {
		return "", errors.New(errors.ErrCodeInvalidRequest, "recipe path is required")
	}

	rec, err := recipe.LoadFromFileWithProviderProfile(ctx, path, kubeconfig, version, dp, profile)
	if err != nil {
		return "", err
	}

	// As recorded: a recipe written by an earlier release must keep the
	// digest its evidence was signed over.
	recipeYAML, err := serializer.MarshalYAMLDeterministic(rec.AsRecorded())
	if err != nil {
		return "", errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to marshal recipe for digest")
	}

	return SubjectDigestV4(recipeYAML)
}
