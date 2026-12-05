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

package recipe

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"

	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/header"
	"aicr.run/pkg/serializer"
)

// LoadFromFileWithProvider loads a recipe from the given path bound to an explicit DataProvider.
// Overlay inputs (kind: RecipeMetadata) are hydrated through a builder bound to
// dp (so external --data overlays resolve against dp, not the embedded
// default), and the returned result carries dp via its provider field. A nil
// dp falls back to the embedded catalog.
//
// Overlay hydration applies the declaration's default profile selection;
// use LoadFromFileWithProviderProfile to hydrate with an explicit
// name=value selection.
func LoadFromFileWithProvider(ctx context.Context, path, kubeconfig, version string, dp DataProvider) (*RecipeResult, error) {
	return LoadFromFileWithProviderProfile(ctx, path, kubeconfig, version, dp, "")
}

// LoadFromFileWithProviderProfile is LoadFromFileWithProvider with an
// explicit name=value profile selection (same semantics as
// `aicr recipe --profile`). The selection applies only to overlay inputs
// (kind: RecipeMetadata), which are hydrated through the builder with the
// selection; an empty profile keeps the declaration's default. A hydrated
// RecipeResult input already carries its selection baked into
// metadata.selectedProfile, so combining it with a non-empty profile is
// rejected as invalid.
func LoadFromFileWithProviderProfile(
	ctx context.Context,
	path, kubeconfig, version string,
	dp DataProvider,
	profile string,
) (*RecipeResult, error) {

	return loadFromFile(ctx, path, kubeconfig, version, dp, profile, false)
}

// LoadFromFileAsRecorded is LoadFromFileWithProviderProfile for callers that
// identify a hydrated recipe by its content, such as a digest compared with
// signed evidence. It leaves deprecated values in a hydrated recipe as the
// file records them. An overlay input is still resolved against the current
// catalog, since it records no resolved content.
func LoadFromFileAsRecorded(
	ctx context.Context,
	path, kubeconfig, version string,
	dp DataProvider,
	profile string,
) (*RecipeResult, error) {

	return loadFromFile(ctx, path, kubeconfig, version, dp, profile, true)
}

func loadFromFile(
	ctx context.Context,
	path, kubeconfig, version string,
	dp DataProvider,
	profile string,
	asRecorded bool,
) (*RecipeResult, error) {

	// Validate the selection's wire form up front so a malformed --profile
	// fails with the profile-core error before any file I/O results are
	// misattributed to it.
	selection, err := ParseProfileSelection(profile)
	if err != nil {
		return nil, err
	}
	sourceData, sourceFormat, err := serializer.ReadFileBytesWithKubeconfigContext(
		ctx, path, kubeconfig,
	)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			fmt.Sprintf("failed to load recipe from %q", path))
	}
	// Decode the header alone first, so a document of another kind whose
	// fields collide with RecipeResult's (a RecipeSummary's validation list,
	// for example) is reported by kind rather than as a type mismatch.
	headerReader, err := serializer.NewReader(sourceFormat, bytes.NewReader(sourceData))
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest,
			fmt.Sprintf("failed to create recipe reader for %q", path))
	}
	var sourceHeader struct {
		Kind string `json:"kind" yaml:"kind"`
	}
	if deserializeErr := headerReader.Deserialize(&sourceHeader); deserializeErr != nil {
		return nil, errors.PropagateOrWrap(deserializeErr, errors.ErrCodeInvalidRequest,
			fmt.Sprintf("failed to load recipe from %q", path))
	}

	// Reject a wrong kind before the version gate. A RecipeMixin or
	// ComponentRegistry handed to --recipe carries a perfectly valid
	// apiVersion for its own track, so gating on version first would answer a
	// question the user did not ask ("v1beta1 is unsupported") and hide the one
	// they need ("this is not a RecipeResult"). RecipeMetadata is exempt: it is
	// a legitimate input that auto-hydrates below.
	if kind := sourceHeader.Kind; kind != "" && kind != RecipeResultKind && kind != RecipeMetadataKind {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("recipe file has kind %q, but %q is required; "+
				"run \"aicr recipe\" to generate a hydrated RecipeResult first",
				kind, RecipeResultKind))
	}

	sourceReader, err := serializer.NewReader(sourceFormat, bytes.NewReader(sourceData))
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest,
			fmt.Sprintf("failed to create recipe reader for %q", path))
	}
	var source RecipeResult
	if deserializeErr := sourceReader.Deserialize(&source); deserializeErr != nil {
		return nil, errors.PropagateOrWrap(deserializeErr, errors.ErrCodeInvalidRequest,
			fmt.Sprintf("failed to load recipe from %q", path))
	}
	rec := &source

	// Capture the apiVersion declared in the source file before any overlay
	// hydration reassigns rec; otherwise an unsupported apiVersion on a
	// RecipeMetadata overlay input would slip past the gate below (the
	// hydrated RecipeResult always carries a supported version).
	inputAPIVersion := rec.APIVersion

	// Reject an artifact stamped with an apiVersion this build does not
	// understand before an overlay can trigger provider-backed hydration.
	// The accepted set is selected by wire kind/schema track. Since ADR-022 N+2
	// an empty value is rejected on every track, so this path and the catalog
	// scanner agree by construction rather than by matching special cases.
	if versionErr := validateRecipeInputAPIVersion(path, rec.Kind, inputAPIVersion); versionErr != nil {
		return nil, versionErr
	}
	// Users often pass overlay files directly; auto-hydrate so they don't need
	// a separate "aicr recipe" step before consuming the recipe.
	if rec.Kind == RecipeMetadataKind {
		slog.Info("input is a RecipeMetadata overlay; auto-hydrating via recipe builder",
			"file", path)

		var readerOpts []serializer.ReaderOption
		if header.IsSupportedProfileAPIVersion(inputAPIVersion) {
			readerOpts = append(readerOpts, serializer.WithStrict())
		}
		overlayReader, parseErr := serializer.NewReader(
			sourceFormat, bytes.NewReader(sourceData), readerOpts...,
		)
		if parseErr != nil {
			return nil, errors.PropagateOrWrap(parseErr, errors.ErrCodeInvalidRequest,
				fmt.Sprintf("failed to create overlay reader for %q", path))
		}
		var overlay RecipeMetadata
		if parseErr := overlayReader.Deserialize(&overlay); parseErr != nil {
			return nil, errors.PropagateOrWrap(parseErr, errors.ErrCodeInvalidRequest,
				fmt.Sprintf("failed to parse overlay from %q", path))
		}
		normalizeDeprecatedOverlay(&overlay, path)
		if profileErr := ValidateRecipeMetadataProfile(&overlay); profileErr != nil {
			return nil, profileErr
		}

		if overlay.Spec.Criteria == nil {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("overlay %q has no criteria; only leaf overlays (with spec.criteria) "+
					"can be used directly — run \"aicr recipe\" with explicit criteria instead",
					path))
		}

		// Bind the builder to dp when supplied so the overlay resolves
		// against the caller's provider; the hydrated result inherits dp
		// via the metadata store (finalizeRecipeResult threads it through).
		// A nil dp omits the option, so the builder falls back to the
		// embedded catalog.
		opts := []Option{WithVersion(version)}
		if dp != nil {
			opts = append(opts, WithDataProvider(dp))
		}
		builder := NewBuilder(opts...)
		criteria := *overlay.Spec.Criteria
		criteria.FillUnsetWithAny()
		rec, err = builder.BuildFromCriteriaWithProfile(ctx, &criteria, profile)
		if err != nil {
			return nil, err
		}
		if profileErr := ensureDirectOverlayProfileApplied(ctx, path, &overlay, rec, dp, selection); profileErr != nil {
			return nil, profileErr
		}
		if mixinErr := ensureDirectOverlayMixinsApplied(ctx, path, &overlay, rec, dp); mixinErr != nil {
			return nil, mixinErr
		}

		slog.Info("overlay hydrated successfully",
			"appliedOverlays", rec.Metadata.AppliedOverlays)
	} else {
		if profile != "" {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("recipe file %q is a hydrated RecipeResult whose profile selection "+
					"is already baked into metadata.selectedProfile; a profile selection applies "+
					"only to overlay inputs", path))
		}
		if header.IsSupportedProfileAPIVersion(inputAPIVersion) {
			rec, err = DecodeRecipeResult(sourceData, sourceFormat)
			if err != nil {
				return nil, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest,
					fmt.Sprintf("failed to strictly decode profile recipe from %q", path))
			}
		}
		if !asRecorded {
			if notice, deprecated := rec.NormalizeDeprecated(); deprecated {
				notice.Subject += " in " + path
				deprecation.Warn(notice)
			}
		}
		if err := CheckArtifactInputs(rec.Metadata.Artifacts, dp); err != nil {
			return nil, err
		}
		if dp != nil {
			// Already-hydrated RecipeResult: the builder never runs, so bind the
			// caller's provider directly so downstream value/manifest reads route
			// through dp rather than the embedded default.
			rec.provider = dp
		}
	}

	// The strict profile artifact version requires its discriminator. Empty
	// kind remains allowed only for legacy RecipeResult files that predate it.
	if rec.Kind == "" && header.IsSupportedProfileAPIVersion(inputAPIVersion) {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("recipe file apiVersion %q requires kind %q",
				inputAPIVersion, RecipeResultKind))
	}
	if rec.Kind != "" && rec.Kind != RecipeResultKind {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("recipe file has kind %q, but %q is required; "+
				"run \"aicr recipe\" to generate a hydrated RecipeResult first",
				rec.Kind, RecipeResultKind))
	}

	// Back-fill missing types from the registry (this boundary does not run
	// ApplyRegistryDefaults), canonicalize case, then reject incoherent refs. A
	// hydrated RecipeResult read from disk bypasses finalizeRecipeResult, so
	// without this a hand-authored recipe with e.g. a Helm ref carrying a
	// Kustomize tag/path would reach the bundler/attestation unchecked, and a
	// lowercase type would deploy inconsistently — while a type-less registry
	// ref (valid before #1584) must still resolve, not be rejected. See #1584.
	if err := rec.prepareAndValidateWithSource(ctx, path); err != nil {
		return nil, err
	}

	return rec, nil
}

// validateRecipeInputAPIVersion gates a directly supplied recipe input by wire
// kind.
//
// RecipeMetadata is a catalog kind wherever it arrives from, so it is held to
// the same fail-closed authoring gate the catalog scanner applies in
// classifyRecipeMetadataCatalogHeader — including rejecting an empty value.
// ADR-022 §8 requires that for in-scope catalog kinds, and §3's "existing
// tolerances remain" clause does not reach a document the catalog path already
// rejects; the two paths disagreeing on the same bytes was the fail-open seam
// in #2421.
//
// An empty value is rejected on every track. It was tolerated for RecipeResult
// inputs, which genuinely predate the apiVersion field; ADR-022 §3 retired that
// tolerance at Release N+2 (#2417).
func validateRecipeInputAPIVersion(path, kind, apiVersion string) error {
	if kind == RecipeMetadataKind {
		if header.IsSupportedAuthoringAPIVersion(apiVersion) ||
			header.IsSupportedProfileAPIVersion(apiVersion) {

			return nil
		}
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("recipe metadata file %q has apiVersion %q%s, which this aicr build does not support (expected %q or %q); "+
				"update the catalog header for this aicr release",
				path, apiVersion, header.RetirementNote(apiVersion),
				header.GroupVersionV1Beta1, header.GroupVersionV1Beta2))
	}

	if header.IsSupportedRecipeResultAPIVersion(apiVersion) {
		return nil
	}
	return errors.New(errors.ErrCodeInvalidRequest,
		fmt.Sprintf("recipe file %q has apiVersion %q%s, which this aicr build does not support (expected %q or %q); "+
			"regenerate the recipe with a matching aicr version",
			path, apiVersion, header.RetirementNoteWithAbsent(apiVersion),
			header.GroupVersionV1, header.GroupVersionV1Beta2))
}

// ensureDirectOverlayMixinsApplied rejects a directly-passed overlay whose
// spec.mixins did not reach the hydrated recipe. Hydration rebuilds from
// spec.criteria alone and never reads spec.mixins, so a mixin composes only
// when the overlay itself is in the active catalog.
//
// This fails closed rather than warning, matching
// ensureDirectOverlayProfileApplied below: once the discarded content is known,
// returning success ships an artifact missing values the caller asked for, and
// SDK and HTTP callers cannot act on a log line.
func ensureDirectOverlayMixinsApplied(
	ctx context.Context,
	path string,
	overlay *RecipeMetadata,
	rec *RecipeResult,
	dp DataProvider,
) error {

	if overlay == nil || len(overlay.Spec.Mixins) == 0 {
		return nil
	}
	missing, err := unappliedDirectOverlayMixins(ctx, path, overlay, rec, dp)
	if err != nil {
		return err
	}
	if len(missing) == 0 {
		return nil
	}
	return errors.New(errors.ErrCodeInvalidRequest,
		fmt.Sprintf("mixins %v declared by directly loaded overlay %q were not applied; only "+
			"spec.criteria is read from a directly loaded file, so a mixin composes only when its "+
			"overlay is in the active catalog — place the overlay at <dir>/overlays/ and pass "+
			"--data <dir> before loading it directly", missing, path))
}

// unappliedDirectOverlayMixins returns the mixins the direct overlay declares
// that no applied catalog overlay contributed.
//
// A shared metadata.name is not evidence that the file's mixins composed: a
// copy of a catalog overlay keeps the name and criteria, so the catalog twin
// resolves under that name while the copy's edited mixin list is ignored.
// Comparing against the mixins the applied chain actually declares is what
// separates a real drop from a mixin some other chain member already supplies.
func unappliedDirectOverlayMixins(
	ctx context.Context,
	path string,
	overlay *RecipeMetadata,
	rec *RecipeResult,
	dp DataProvider,
) ([]string, error) {

	if rec == nil {
		return slices.Clone(overlay.Spec.Mixins), nil
	}
	store, err := LoadMetadataStoreFor(ctx, dp)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			fmt.Sprintf("failed to verify mixins declared by directly loaded overlay %q", path))
	}
	// The root base is deliberately not consulted: initBaseMergedSpec seeds the
	// merged spec with its constraints, componentRefs and validation but not
	// its mixins, so a mixin declared there never composes and must not count
	// as applied.
	composed := make(map[string]bool)
	for _, name := range rec.Metadata.AppliedOverlays {
		if applied, ok := store.Overlays[name]; ok && applied != nil {
			for _, mixin := range applied.Spec.Mixins {
				composed[mixin] = true
			}
		}
	}
	var missing []string
	for _, mixin := range overlay.Spec.Mixins {
		if !composed[mixin] {
			missing = append(missing, mixin)
		}
	}
	return missing, nil
}

func ensureDirectOverlayProfileApplied(
	ctx context.Context,
	path string,
	overlay *RecipeMetadata,
	result *RecipeResult,
	dp DataProvider,
	selection *ProfileSelection,
) error {

	if overlay == nil || overlay.Spec.Profile == nil {
		return nil
	}

	store, err := LoadMetadataStoreFor(ctx, dp)
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			fmt.Sprintf("failed to verify profile declaration from directly loaded overlay %q", path))
	}
	var selected *SelectedProfile
	var effective *effectiveProfileDeclaration
	if result != nil {
		selected = result.Metadata.SelectedProfile
		effective, err = store.resolveAppliedProfileDeclaration(result.Metadata.AppliedOverlays)
		if err != nil {
			return errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest,
				fmt.Sprintf("failed to resolve the profile applied for directly loaded overlay %q", path))
		}
	}
	declarationMatches := false
	if effective != nil {
		declarationMatches, err = profileDeclarationsEqual(effective.Declaration, overlay.Spec.Profile)
		if err != nil {
			return err
		}
	}
	// The expected recorded value is the declaration's default, unless the
	// caller supplied an explicit selection — then the hydrated result must
	// carry exactly that value.
	expectedValue := overlay.Spec.Profile.Default
	if selection != nil {
		expectedValue = selection.Value
	}
	if !declarationMatches ||
		selected == nil ||
		selected.Name != overlay.Spec.Profile.Name ||
		selected.Value != expectedValue {

		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("profile declaration from directly loaded overlay %q was not applied; "+
				"add a structurally matching declaration to the active catalog before loading it directly", path))
	}
	return nil
}

func profileDeclarationsEqual(first, second *ProfileDeclaration) (bool, error) {
	firstJSON, err := json.Marshal(first)
	if err != nil {
		return false, errors.Wrap(
			errors.ErrCodeInternal, "failed to canonicalize resolved profile declaration", err)
	}
	secondJSON, err := json.Marshal(second)
	if err != nil {
		return false, errors.Wrap(
			errors.ErrCodeInternal, "failed to canonicalize directly loaded profile declaration", err)
	}
	return bytes.Equal(firstJSON, secondJSON), nil
}
