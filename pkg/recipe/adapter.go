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

// Package recipe provides recipe building and matching functionality.
package recipe

import (
	"bytes"
	"context"
	"embed"
	stderrors "errors"
	"fmt"
	"io/fs"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/fileformat"
	"aicr.run/pkg/serializer"
	"aicr.run/recipes"
	"gopkg.in/yaml.v3"
)

// GetEmbeddedFS returns the embedded data filesystem.
// This is used by the CLI to create layered data providers.
func GetEmbeddedFS() embed.FS {
	return recipes.FS
}

// GetManifestContent retrieves a manifest file from the embedded catalog
// (defaultEmbeddedProvider). Path should be relative to data directory (e.g.,
// "components/network-operator/manifests/talos-namespace.yaml").
//
// This entry point is preserved for back-compat with callers that have no
// RecipeResult-bound provider available. Internally derives a
// defaults.FileReadTimeout-bounded context so a hung backing store still
// returns instead of blocking the goroutine. Callers operating against a
// per-tenant Builder should prefer GetManifestContentWithProvider so the
// lookup honors the bound provider; callers that already hold a
// context.Context should use GetManifestContentWithContext.
func GetManifestContent(path string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaults.FileReadTimeout)
	defer cancel()
	return GetManifestContentWithContext(ctx, nil, path)
}

// GetManifestContentWithProvider reads a manifest file from the supplied
// DataProvider. A nil provider falls back to the package-level embedded-data
// singleton so callers that thread a possibly-nil RecipeResult.DataProvider()
// through can rely on the embedded fallback without an explicit nil check.
//
// Internally derives a defaults.FileReadTimeout-bounded context. Callers
// that already hold a context.Context should use
// GetManifestContentWithContext to honor their own deadline instead.
//
// Path should be relative to the data root (e.g.,
// "components/network-operator/manifests/talos-namespace.yaml").
func GetManifestContentWithProvider(dp DataProvider, path string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaults.FileReadTimeout)
	defer cancel()
	return GetManifestContentWithContext(ctx, dp, path)
}

// GetManifestContentWithContext reads a manifest file from the supplied
// DataProvider, honoring the caller's context for cancellation/timeout.
// A nil provider falls back to the embedded catalog (defaultEmbeddedProvider).
func GetManifestContentWithContext(ctx context.Context, dp DataProvider, path string) ([]byte, error) {
	if dp == nil {
		dp = defaultEmbeddedProvider
	}
	content, err := dp.ReadFile(ctx, path)
	if err != nil {
		if stderrors.Is(err, fs.ErrNotExist) {
			return nil, errors.Wrap(errors.ErrCodeNotFound, fmt.Sprintf("manifest file not found: %q", path), err)
		}
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, fmt.Sprintf("failed to read manifest file %q", path))
	}
	return content, nil
}

// RecipeInput is an interface that both Recipe and RecipeResult implement.
// This allows bundlers to work with either format during the transition period.
type RecipeInput interface {
	// GetComponentRef returns the component reference for a given component name.
	// Returns nil if the component is not found.
	GetComponentRef(name string) *ComponentRef

	// GetValuesForComponent returns the values map for a given component.
	// For Recipe, this extracts values from measurements.
	// For RecipeResult, this loads values from the component's valuesFile.
	GetValuesForComponent(name string) (map[string]any, error)

	// GetVersion returns the recipe version (CLI version that generated the recipe).
	// Returns empty string if version is not available.
	GetVersion() string

	// GetCriteria returns the criteria used to generate this recipe.
	// Returns nil if criteria is not available (e.g., for legacy Recipe format).
	GetCriteria() *Criteria
}

// Ensure Recipe implements RecipeInput
var _ RecipeInput = (*Recipe)(nil)

// GetComponentRef returns nil for Recipe (v1 format doesn't have components).
func (r *Recipe) GetComponentRef(name string) *ComponentRef {
	return nil
}

// GetValuesForComponent extracts values from measurements for Recipe.
// This maintains backward compatibility with the legacy measurements-based format.
func (r *Recipe) GetValuesForComponent(name string) (map[string]any, error) {
	// For legacy Recipe, values are embedded in measurements
	// This is a no-op - bundlers extract their own values from measurements
	return make(map[string]any), nil
}

// GetVersion returns the recipe version from metadata.
func (r *Recipe) GetVersion() string {
	if r.Metadata == nil {
		return ""
	}
	return r.Metadata["recipe-version"]
}

// GetCriteria returns nil for Recipe (v1 format doesn't have criteria).
func (r *Recipe) GetCriteria() *Criteria {
	return nil
}

// Ensure RecipeResult implements RecipeInput
var _ RecipeInput = (*RecipeResult)(nil)

// GetVersion returns the recipe version from metadata.
func (r *RecipeResult) GetVersion() string {
	return r.Metadata.Version
}

// GetCriteria returns the criteria used to generate this recipe result.
func (r *RecipeResult) GetCriteria() *Criteria {
	return r.Criteria
}

// GetComponentRef returns the component reference for a given component name.
func (r *RecipeResult) GetComponentRef(name string) *ComponentRef {
	for i := range r.ComponentRefs {
		if r.ComponentRefs[i].Name == name {
			return &r.ComponentRefs[i]
		}
	}
	return nil
}

// GetValuesForComponent loads values from the component's valuesFile and inline overrides.
//
// Internally derives a defaults.FileReadTimeout-bounded context so a hung
// backing store still returns instead of blocking the goroutine. Callers
// that already hold a context.Context should use
// GetValuesForComponentWithContext to honor their own deadline.
func (r *RecipeResult) GetValuesForComponent(name string) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaults.FileReadTimeout)
	defer cancel()
	return r.GetValuesForComponentWithContext(ctx, name)
}

// GetValuesForComponentWithContext loads values from the component's
// valuesFile and inline overrides, honoring the caller's context for
// cancellation/timeout.
//
// Merge order: base values → ValuesFile → Overrides (highest precedence).
// This supports three patterns:
//  1. ValuesFile only: Traditional separate file approach
//  2. Overrides only: Fully self-contained recipe with inline overrides
//  3. ValuesFile + Overrides: Hybrid - reusable base with recipe-specific tweaks
//
// File lookups route through the DataProvider bound to this result (set when
// the result was built by a Builder via WithDataProvider). When no provider
// is bound, lookups fall back to the package-level embedded-data singleton.
//
// On a result returned by WithResolvedValues, a component present in the
// pinned snapshot is served from that snapshot instead — no provider read.
func (r *RecipeResult) GetValuesForComponentWithContext(ctx context.Context, name string) (map[string]any, error) {
	ref := r.GetComponentRef(name)
	if ref == nil {
		return nil, errors.New(errors.ErrCodeNotFound, fmt.Sprintf("component %q not found in recipe", name))
	}

	// A pinned snapshot short-circuits the provider read so every consumer
	// within one operation observes the same values. Hand back a deep copy:
	// callers own (and some mutate) the returned map — the bundler's
	// coherence gate layers --set overrides onto it — and a shared map would
	// leak those mutations into the snapshot and into every later reader.
	if values, pinned := r.resolvedValues[name]; pinned {
		if err := ctx.Err(); err != nil {
			return nil, errors.WrapCtxErr(err, errors.ErrCodeTimeout,
				fmt.Sprintf("context canceled before reading values for %q", name))
		}
		return serializer.DeepCopyAnyMap(values), nil
	}

	// Prefer the result-bound provider (per-tenant isolation); resolveComponentValues
	// falls back to the embedded-data singleton when it is nil (e.g. the result was
	// decoded from a recipe file before BindDataProvider was called).
	return resolveComponentValues(ctx, r.provider, ref)
}

// WithResolvedValues returns a shallow copy of r whose
// GetValuesForComponent / GetValuesForComponentWithContext serve the supplied
// pre-resolved maps instead of re-reading them through the DataProvider.
// Components absent from values keep the normal provider-backed path.
//
// # Why
//
// A DataProvider is not required to be stable: LayeredDataProvider re-reads
// external `--data` files on every call. An operation that resolves a
// component's values twice — once to validate, once to emit — can therefore
// validate one set of values and emit a different set, so a mutation landing
// between the two reads slips past the gate (issue #1873 item A). Pinning the
// snapshot makes the whole operation read-once: the values a gate examines
// are, by construction, the values the operation emits.
//
// # Semantics
//
// The copy shares r's slices, maps, and bound DataProvider — it is a
// read-only view for the duration of one operation, not an independent
// recipe. Do not mutate either side while the view is in use; use DeepCopy
// when independent state is needed. Returns nil for a nil receiver, and r
// unchanged when values is empty.
func (r *RecipeResult) WithResolvedValues(values map[string]map[string]any) *RecipeResult {
	if r == nil {
		return nil
	}
	if len(values) == 0 {
		return r
	}
	pinned := *r
	pinned.resolvedValues = values
	return &pinned
}

// WithDeclaredComponents returns a shallow copy of r carrying refs as the
// recipe's pre-filter component union, retrievable via
// DeclaredComponentRefs. The bundler sets it on the view it hands to
// component validations: ComponentRefs stays FILTERED (it drives which
// components' checks run and what the bundle renders), while
// cross-component gates read the union so a component excluded from the
// output — recipe-disabled, --set-disabled, or dropped by the bundlers
// filter — still serves as evidence about the platform. Same
// one-operation shallow-copy semantics as WithResolvedValues.
func (r *RecipeResult) WithDeclaredComponents(refs []ComponentRef) *RecipeResult {
	if r == nil {
		return nil
	}
	if len(refs) == 0 {
		return r
	}
	view := *r
	view.declaredComponents = refs
	return &view
}

// DeclaredComponentRefs returns the recipe's pre-filter component union
// when one was attached via WithDeclaredComponents, and ComponentRefs
// otherwise. Callers must treat the result as read-only.
func (r *RecipeResult) DeclaredComponentRefs() []ComponentRef {
	if r == nil {
		return nil
	}
	if r.declaredComponents != nil {
		return r.declaredComponents
	}
	return r.ComponentRefs
}

// HasDeclaredComponents reports whether a pre-filter component union was
// attached via WithDeclaredComponents — the explicit presence bit, so
// consumers do not have to infer attachment from slice lengths.
func (r *RecipeResult) HasDeclaredComponents() bool {
	return r != nil && r.declaredComponents != nil
}

// GetComponentValues resolves the effective Helm values for a single
// ComponentRef (base values.yaml → ValuesFile → inline Overrides) using the
// package-global embedded DataProvider. It mirrors GetManifestContent for
// callers that hold a bare ComponentRef detached from any RecipeResult-bound
// provider — notably the deployment validator, which renders a component's
// manifests exactly as the bundler would so value-gated resources drop out of
// the render (see #1844). Callers that still hold a RecipeResult should prefer
// RecipeResult.GetValuesForComponent so an external --data overlay provider is
// honored.
//
// Internally derives a defaults.FileReadTimeout-bounded context; callers that
// already hold a context.Context should use GetComponentValuesWithContext.
func GetComponentValues(ref *ComponentRef) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaults.FileReadTimeout)
	defer cancel()
	return GetComponentValuesWithContext(ctx, nil, ref)
}

// GetComponentValuesWithContext resolves the effective Helm values for ref via
// the supplied DataProvider (nil falls back to the embedded-data singleton),
// honoring the caller's context for cancellation/timeout.
func GetComponentValuesWithContext(ctx context.Context, dp DataProvider, ref *ComponentRef) (map[string]any, error) {
	if ref == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "component ref is nil")
	}
	return resolveComponentValues(ctx, dp, ref)
}

// BaseValuesFile returns the DataProvider path of componentName's base values
// file.
func BaseValuesFile(componentName string) string {
	return fmt.Sprintf("components/%s/values.yaml", componentName)
}

const multiDocumentValuesRemovedIn = "v2.0.0"

// multiDocumentValuesNotice announces that a values file at path that holds
// more than one YAML document is refused from v2.0.0. Its Subject names path
// as providers clean it, so each such file is warned about once however a
// reference spells it.
func multiDocumentValuesNotice(path string) deprecation.Notice {
	return deprecation.Notice{
		Subject:     fmt.Sprintf("reading only the first YAML document of values file %q", cleanManifestPath(path)),
		Replacement: "one YAML document per values file",
		RemovedIn:   multiDocumentValuesRemovedIn,
		Anchor:      "values-files-with-more-than-one-yaml-document",
	}
}

// ParseValuesFile returns the values set by data, the content of the
// component values file at path. For an empty file, a file of comments only or
// a null document it returns a non-nil empty map. It returns an
// ErrCodeInternal error naming path when the first YAML document does not
// decode as a mapping, the code the Go SDK documents for a values failure.
// When data holds more than one document, counting an empty one after a
// trailing marker or one that does not parse, it returns the first document's
// values and warns that the file is refused from v2.0.0.
func ParseValuesFile(path string, data []byte) (map[string]any, error) {
	var values map[string]any
	switch found, err := fileformat.DecodeOne(yaml.NewDecoder(bytes.NewReader(data)), &values, new(any)); found {
	case fileformat.BadDocument:
		return nil, errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf("failed to parse values file %q", path), err)
	case fileformat.ExtraDocument, fileformat.BadExtraDocument:
		warnDeprecated(multiDocumentValuesNotice(path))
	case fileformat.NoDocument, fileformat.OneDocument:
	}
	if values == nil {
		values = map[string]any{}
	}
	return values, nil
}

// resolveComponentValues merges a ComponentRef's values in precedence order
// (base values.yaml → ValuesFile → inline Overrides). A nil provider falls back
// to the embedded-data singleton. Shared by RecipeResult.GetValuesForComponent
// (result-bound provider) and GetComponentValues (bare-ref, embedded provider).
func resolveComponentValues(ctx context.Context, provider DataProvider, ref *ComponentRef) (map[string]any, error) {
	// Start with empty result
	result := make(map[string]any)

	// If no valuesFile and no overrides, return empty map without touching the
	// provider (the common case for manifest-only components).
	if ref.ValuesFile == "" && len(ref.Overrides) == 0 {
		return result, nil
	}

	if provider == nil {
		provider = defaultEmbeddedProvider
	}

	// Step 1: Load base and/or overlay values from files (if ValuesFile specified)
	if ref.ValuesFile != "" {
		// Determine if this is an overlay values file (not the base values.yaml)
		baseValuesFile := BaseValuesFile(ref.Name)
		isOverlay := ref.ValuesFile != baseValuesFile

		if isOverlay {
			// Load base values first
			baseData, err := provider.ReadFile(ctx, baseValuesFile)
			switch {
			case isNotFoundReadError(err):
				// A component need not have base values, so the overlay stands alone.
			case err != nil:
				return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, fmt.Sprintf("failed to read base values file %q", baseValuesFile))
			default:
				if result, err = ParseValuesFile(baseValuesFile, baseData); err != nil {
					return nil, err
				}
			}

			// Load overlay values
			overlayData, err := provider.ReadFile(ctx, ref.ValuesFile)
			if err != nil {
				return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, fmt.Sprintf("failed to read overlay values file %q", ref.ValuesFile))
			}

			overlayValues, err := ParseValuesFile(ref.ValuesFile, overlayData)
			if err != nil {
				return nil, err
			}

			// Merge overlay into base (overlay takes precedence over base)
			mergeValues(result, overlayValues)
		} else {
			// Just load the base values file
			data, err := provider.ReadFile(ctx, ref.ValuesFile)
			if err != nil {
				return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, fmt.Sprintf("failed to read values file %q", ref.ValuesFile))
			}

			if result, err = ParseValuesFile(ref.ValuesFile, data); err != nil {
				return nil, err
			}
		}
	}

	// Step 2: Apply inline overrides (highest precedence)
	if len(ref.Overrides) > 0 {
		mergeValues(result, ref.Overrides)
	}

	return result, nil
}

// mergeValues recursively merges src into dst.
// For maps, it recursively merges nested keys.
// For other types, src values override dst values.
// A nil value in src deletes the key from dst (explicit null override).
//
// Non-map values (scalars, slices, nested maps when dst lacks a peer map)
// are deep-copied via deepCopyAny so that mutation of dst never aliases
// back into src. Without this, []any values from a cached overlay would
// be shared with the caller's result, and a downstream --set or dynamic
// injection mutating an index of the slice would corrupt the cache.
func mergeValues(dst, src map[string]any) {
	for key, srcVal := range src {
		if srcVal == nil {
			delete(dst, key)
			continue
		}
		if srcMap, srcOK := srcVal.(map[string]any); srcOK {
			if dstMap, dstOK := dst[key].(map[string]any); dstOK {
				mergeValues(dstMap, srcMap)
				continue
			}
			dst[key] = serializer.DeepCopyAnyMap(srcMap)
			continue
		}
		dst[key] = serializer.DeepCopyAny(srcVal)
	}
}

// hasComponentRefs checks if the input is a RecipeResult with component references.
func hasComponentRefs(input RecipeInput) bool {
	_, ok := input.(*RecipeResult)
	return ok
}
