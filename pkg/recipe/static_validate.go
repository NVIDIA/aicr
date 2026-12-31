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
	stderrors "errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"aicr.run/pkg/artifact"
	"aicr.run/pkg/chainsaw/validation"
	"aicr.run/pkg/defaults"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/fileformat"
	"gopkg.in/yaml.v3"
)

// StaticDiagnostic describes a problem found in an authoring artifact.
type StaticDiagnostic struct {
	File     string `json:"file"`
	Field    string `json:"field"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
}

// ValidateStatic validates an authoring file or, when path is empty, the
// effective catalog. dataDir layers external data over the embedded catalog.
// Validation does not contact a cluster.
func ValidateStatic(ctx context.Context, path, dataDir string) ([]StaticDiagnostic, error) {
	return validateStatic(ctx, path, dataDir, false)
}

// ValidateStaticWithArtifacts includes inventory accounting and active-target checks.
func ValidateStaticWithArtifacts(ctx context.Context, path, dataDir string, options artifact.Options) ([]StaticDiagnostic, error) {
	return validateStatic(ctx, path, dataDir, false, options)
}

// ValidateStaticDirectory validates a complete catalog without embedded fallback.
func ValidateStaticDirectory(ctx context.Context, dataDir string) ([]StaticDiagnostic, error) {
	return ValidateStaticExternal(ctx, "", dataDir)
}

// ValidateStaticExternal validates a file or complete external catalog without
// embedded fallback. An empty path selects the complete catalog.
func ValidateStaticExternal(ctx context.Context, path, dataDir string) ([]StaticDiagnostic, error) {
	if dataDir == "" {
		return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, "catalog directory is required")
	}
	return validateStatic(ctx, path, dataDir, true)
}

// ValidateStaticDirectoryWithArtifacts checks an external-only artifact catalog.
func ValidateStaticDirectoryWithArtifacts(ctx context.Context, dataDir string, options artifact.Options) ([]StaticDiagnostic, error) {
	return ValidateStaticExternalWithArtifacts(ctx, "", dataDir, options)
}

// ValidateStaticExternalWithArtifacts checks a file or complete external artifact catalog.
func ValidateStaticExternalWithArtifacts(ctx context.Context, path, dataDir string, options artifact.Options) ([]StaticDiagnostic, error) {
	if dataDir == "" {
		return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, "catalog directory is required")
	}
	return validateStatic(ctx, path, dataDir, true, options)
}

func validateStatic(ctx context.Context, path, dataDir string, externalOnly bool, choices ...artifact.Options) (diagnostics []StaticDiagnostic, resultErr error) {
	var options artifact.Options
	if len(choices) > 1 {
		return nil, artifact.Invalid("artifact-invalid", "at most one artifact options value is accepted")
	}
	if len(choices) == 1 {
		options = choices[0]
	}
	ctx, cancel := context.WithTimeout(ctx, defaults.StaticValidationTimeout)
	defer cancel()
	defer func() {
		if err := ctx.Err(); err != nil {
			diagnostics = nil
			resultErr = aicrerrors.WrapCtxErr(err, aicrerrors.ErrCodeTimeout, "static validation canceled")
		}
	}()
	dp := defaultEmbeddedProvider
	if dataDir != "" {
		layered, err := NewLayeredDataProvider(ctx, NewEmbeddedDataProvider(GetEmbeddedFS(), ""), LayeredProviderConfig{ExternalDir: dataDir, ExternalOnly: externalOnly})
		if err != nil {
			return nil, aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInvalidRequest, "invalid catalog")
		}
		dp = layered
		defer EvictCachedStore(dp)
		defer EvictCachedRegistry(dp)
		defer EvictCachedCriteriaRegistry(dp)
	}
	add := func(file, field string, err error) {
		diagnostics = append(diagnostics, staticDiagnostic(file, field, err))
	}
	var (
		data []byte
		hdr  RecipeMetadataHeader
	)
	if path != "" {
		input, err := readStaticInput(ctx, path)
		if err != nil {
			return nil, err
		}
		data, err = mergeStaticProfilePatch(ctx, path, dataDir, input, externalOnly)
		if err != nil {
			add(path, "spec.profile", err)
			return diagnostics, nil
		}
		if err := yaml.Unmarshal(data, &hdr); err != nil {
			add(path, "", err)
			return diagnostics, nil
		}
		if hdr.Kind == artifact.InventoryKind || hdr.Kind == artifact.BindingsKind {
			diagnostics = append(diagnostics, validateStaticArtifactDocument(ctx, dp, path, dataDir, options, hdr.Kind, data))
			return diagnostics, nil
		}
		if dataDir != "" || options.Inventory != "" {
			composed, err := staticArtifactProvider(ctx, dp, options)
			if err != nil {
				add("artifacts", "", err)
				return diagnostics, nil
			}
			dp = composed
			defer EvictCachedStore(dp)
			defer EvictCachedRegistry(dp)
			defer EvictCachedCriteriaRegistry(dp)
		}

		if hdr.Kind == ComponentRegistryKind {
			var reg ComponentRegistry
			if err := decodeStaticYAML(data, &reg); err != nil {
				add(path, "", err)
				return diagnostics, nil
			}
			check := validateStaticRegistry(ctx, &reg, dp, path, dataDir == "", add)
			(&staticReferences{}).report(check, func(CatalogReference) string { return path }, add)
			return diagnostics, nil
		}
		if hdr.Kind != RecipeMetadataKind && hdr.Kind != RecipeMixinKind {
			add(path, "kind", aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, fmt.Sprintf("unsupported kind %q", hdr.Kind)))
			return diagnostics, nil
		}
	}
	if path == "" && dataDir != "" && !validateStaticExternalRegistry(ctx, dataDir, add) {
		return diagnostics, nil
	}
	if path == "" {
		composed, err := staticArtifactProvider(ctx, dp, options)
		if err != nil {
			add("artifacts", "", err)
			return diagnostics, nil
		}
		dp = composed
		defer EvictCachedStore(dp)
		defer EvictCachedRegistry(dp)
		defer EvictCachedCriteriaRegistry(dp)
	}
	resultErr = validateStaticCatalogInput(ctx, dp, path, dataDir, data, hdr, add)
	return diagnostics, resultErr
}

func validateStaticArtifactDocument(ctx context.Context, dp DataProvider, path, dataDir string, options artifact.Options, kind string, data []byte) StaticDiagnostic {
	var err error
	if kind == artifact.InventoryKind {
		_, err = artifact.ParseInventory(data)
	} else {
		_, err = artifact.ParseBindings(data)
	}
	message := "Artifact schema validation passed; accounting and target checks require catalog validation."
	if err == nil && (dataDir != "" || options.Inventory != "") {
		err = validateStaticArtifactInput(ctx, dp, options, kind, data)
		message = "Artifact schema and catalog checks passed; selected-recipe coverage remains a resolve-time check."
	}
	if err != nil {
		return staticDiagnostic(path, "", err)
	}
	return StaticDiagnostic{File: path, Severity: "info", Message: message}
}

func validateStaticCatalogInput(ctx context.Context, dp DataProvider, path, dataDir string, data []byte, hdr RecipeMetadataHeader, add func(string, string, error)) error {
	// Opened here, on the provider artifact composition has settled on, so
	// every overlay this run resolves shares one hydration read of each
	// assertFile.
	defer beginAssertFileScope(dp)()
	registry, err := GetComponentRegistryFor(dp)
	if err != nil {
		add("registry.yaml", "components", err)
		return nil
	}
	resolved := &staticReferences{}
	if path == "" {
		// Reported last, once the overlays below have been resolved: a
		// registry manifest is an error only when a resolved recipe reads it.
		check := validateStaticRegistry(ctx, registry, dp, "registry.yaml", false, add)
		defer resolved.report(check, func(CatalogReference) string { return "registry.yaml" }, add)
	}
	var sources map[string]string
	if path == "" {
		var walkErr error
		sources, walkErr = staticOverlaySources(ctx, dp, add)
		if walkErr != nil {
			add("overlays", "catalog", walkErr)
			return nil
		}
	}
	store, err := LoadMetadataStoreFor(ctx, dp)
	if err != nil {
		add(dataDir, "catalog", err)
		return nil
	}
	copyStore := *store
	copyStore.Overlays = maps.Clone(store.Overlays)
	copyStore.Mixins = maps.Clone(store.Mixins)
	store = &copyStore
	if path != "" {
		if nameErr := validateStaticOverlayName(ctx, dp, path, dataDir, hdr); nameErr != nil {
			add(path, "metadata.name", nameErr)
			return nil
		}
		validateStaticAuthoringFile(ctx, dp, path, data, hdr, store, registry, resolved, add)
		return nil
	}
	if err := validateStaticCatalog(ctx, store, registry, sources, resolved, add); err != nil {
		return err
	}
	check := newCatalogReferenceCheck(ctx, dp.ReadFile)
	check.store(store)
	resolved.report(check, func(ref CatalogReference) string {
		switch ref.OwnerKind {
		case CatalogOwnerOverlay:
			if source := sources[ref.Owner]; source != "" {
				return source
			}
			return ref.Owner
		case CatalogOwnerMixin:
			return "mixins/" + ref.Owner + ".yaml"
		default:
			return "overlays/base.yaml"
		}
	}, add)
	return nil
}

func readStaticInput(ctx context.Context, path string) ([]byte, error) {
	data, err := readExternalFileWith(ctx, path, defaults.MaxExternalDataFileBytes, func() (io.ReadCloser, error) {
		return openStaticInput(path)
	})
	if err != nil {
		return nil, aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInternal, "failed to read validation input")
	}
	return data, nil
}

// openStaticInput opens a validation input as given, following symlinks and
// accepting pipes such as /dev/stdin.
func openStaticInput(path string) (io.ReadCloser, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, aicrerrors.Wrap(aicrerrors.ErrCodeInvalidRequest, "failed to open validation input", err)
	}
	return f, nil
}

func mergeStaticProfilePatch(ctx context.Context, path, dataDir string, data []byte, externalOnly bool) ([]byte, error) {
	if externalOnly || dataDir == "" {
		return data, nil
	}
	inputPath, err := filepath.Abs(path)
	if err != nil {
		return nil, aicrerrors.Wrap(aicrerrors.ErrCodeInvalidRequest, "failed to resolve validation input path", err)
	}
	catalogPath, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, aicrerrors.Wrap(aicrerrors.ErrCodeInvalidRequest, "failed to resolve catalog path", err)
	}
	rel, err := filepath.Rel(catalogPath, inputPath)
	if err != nil {
		return nil, aicrerrors.Wrap(aicrerrors.ErrCodeInvalidRequest, "failed to resolve input catalog path", err)
	}
	lookupPath := filepath.ToSlash(rel)
	if isOverlay, _ := filepath.Match("overlays/*.yaml", lookupPath); !isOverlay {
		return data, nil
	}
	embedded, err := defaultEmbeddedProvider.ReadFile(ctx, lookupPath)
	if err != nil {
		return data, nil
	}
	merged, _, err := patchOverlayProfile(lookupPath, embedded, data)
	return merged, err
}

func staticDiagnostic(file, field string, err error) StaticDiagnostic {
	for cause := err; cause != nil; cause = stderrors.Unwrap(cause) {
		var se *aicrerrors.StructuredError
		if stderrors.As(cause, &se) {
			if value, ok := se.Context["file"].(string); ok && value != "" {
				file = value
			}
			if value, ok := se.Context["location"].(string); ok && value != "" {
				field = value
			}
		}
	}
	severity := "error"
	if _, advisory := stderrors.AsType[staticAdvisory](err); advisory {
		severity = "info"
	}
	return StaticDiagnostic{File: file, Field: field, Severity: severity, Message: err.Error()}
}

func validateStaticExternalRegistry(ctx context.Context, dataDir string, add func(string, string, error)) bool {
	raw, err := readExternalFile(ctx, dataDir, RegistryFileName, defaults.MaxExternalDataFileBytes, false)
	if err != nil {
		add(filepath.Join(dataDir, RegistryFileName), "components", err)
		return false
	}
	var external ComponentRegistry
	if err := decodeStaticYAML(raw, &external); err != nil {
		add(filepath.Join(dataDir, RegistryFileName), "components", err)
		return false
	}
	seen := make(map[string]bool)
	for _, comp := range external.Components {
		if seen[comp.Name] {
			add(filepath.Join(dataDir, RegistryFileName), "components.name", aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, fmt.Sprintf("duplicate component name %q", comp.Name)))
		}
		seen[comp.Name] = true
	}
	return true
}

func staticOverlaySources(ctx context.Context, dp DataProvider, add func(string, string, error)) (map[string]string, error) {
	sources := make(map[string]string)
	seen := make(map[string]string)
	walkErr := dp.WalkDir(ctx, "overlays", func(name string, entry fs.DirEntry, entryErr error) error {
		if entryErr != nil {
			return aicrerrors.PropagateOrWrap(entryErr, aicrerrors.ErrCodeInvalidRequest, "failed to walk overlay source")
		}
		if entry.IsDir() || !strings.HasSuffix(name, ".yaml") {
			return nil
		}
		content, readErr := dp.ReadFile(ctx, name)
		if readErr != nil {
			return aicrerrors.PropagateOrWrap(readErr, aicrerrors.ErrCodeInvalidRequest, "failed to read overlay source")
		}
		var h RecipeMetadataHeader
		if decodeErr := yaml.Unmarshal(content, &h); decodeErr != nil {
			return aicrerrors.WrapWithContext(aicrerrors.ErrCodeInvalidRequest, "invalid overlay header", decodeErr,
				map[string]any{"file": name})
		}
		if h.Kind != RecipeMetadataKind {
			return nil
		}
		var overlay RecipeMetadata
		if decodeErr := decodeStaticYAML(content, &overlay); decodeErr != nil {
			add(name, "spec", decodeErr)
		}
		if h.Metadata.Name == "" {
			return nil
		}
		// Compared by the name the overlay loads under: one written with
		// an earlier name collides with the current one when the catalog
		// loads, so it has to collide here too.
		loadedName, _ := CurrentRecipeName(h.Metadata.Name)
		if prior, ok := seen[loadedName]; ok {
			add(name, "metadata.name", aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, fmt.Sprintf("duplicate overlay name %q also declared in %s", loadedName, prior)))
		}
		seen[loadedName] = name
		sources[loadedName] = name
		return nil
	})
	if walkErr != nil {
		return nil, aicrerrors.PropagateOrWrap(walkErr, aicrerrors.ErrCodeInvalidRequest, "failed to read overlay sources")
	}
	return sources, nil
}

func validateStaticOverlayName(ctx context.Context, dp DataProvider, path, dataDir string, hdr RecipeMetadataHeader) error {
	if dataDir == "" || hdr.Kind != RecipeMetadataKind || hdr.Metadata.Name == "" {
		return nil
	}
	inputPath, err := filepath.Abs(path)
	if err != nil {
		return aicrerrors.Wrap(aicrerrors.ErrCodeInvalidRequest, "failed to resolve validation input path", err)
	}
	inputPath, err = filepath.EvalSymlinks(inputPath)
	if err != nil {
		return aicrerrors.Wrap(aicrerrors.ErrCodeInvalidRequest, "failed to resolve validation input symlinks", err)
	}
	// The current catalog path of the input, when it is a file of dataDir
	// named for the earlier accelerator value; empty otherwise.
	var inputCurrentPath string
	if root, rootErr := filepath.Abs(dataDir); rootErr == nil {
		if resolved, resolveErr := filepath.EvalSymlinks(root); resolveErr == nil {
			root = resolved
		}
		if rel, relErr := filepath.Rel(root, inputPath); relErr == nil {
			if current, renamed := currentOverlayPath(filepath.ToSlash(rel)); renamed {
				inputCurrentPath = current
			}
		}
	}
	walkErr := dp.WalkDir(ctx, "overlays", func(name string, entry fs.DirEntry, entryErr error) error {
		if entryErr != nil {
			return aicrerrors.PropagateOrWrap(entryErr, aicrerrors.ErrCodeInvalidRequest, "failed to walk overlay source")
		}
		if err := ctx.Err(); err != nil {
			return aicrerrors.WrapCtxErr(err, aicrerrors.ErrCodeTimeout, "checking overlay names")
		}
		if entry.IsDir() || !strings.HasSuffix(name, ".yaml") {
			return nil
		}
		sourcePath, err := filepath.Abs(filepath.Join(dataDir, name))
		if err != nil {
			return aicrerrors.Wrap(aicrerrors.ErrCodeInvalidRequest, "failed to resolve overlay source path", err)
		}
		resolvedPath, resolveErr := filepath.EvalSymlinks(sourcePath)
		if resolveErr == nil {
			sourcePath = resolvedPath
		} else if !stderrors.Is(resolveErr, fs.ErrNotExist) {
			return aicrerrors.Wrap(aicrerrors.ErrCodeInvalidRequest, "failed to resolve overlay source symlinks", resolveErr)
		}

		if sourcePath == inputPath {
			return nil
		}
		// A captured catalog lists an overlay file named for the earlier
		// accelerator value under its current path, where the directory
		// has no file. That entry is the input, not a second overlay.
		if stderrors.Is(resolveErr, fs.ErrNotExist) && name == inputCurrentPath {
			return nil
		}
		content, err := dp.ReadFile(ctx, name)
		if err != nil {
			return aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInvalidRequest, "failed to read overlay source")
		}
		var source RecipeMetadataHeader
		if err := yaml.Unmarshal(content, &source); err != nil {
			return aicrerrors.WrapWithContext(aicrerrors.ErrCodeInvalidRequest, "invalid overlay header", err,
				map[string]any{"file": name})
		}
		sourceName, _ := CurrentRecipeName(source.Metadata.Name)
		candidateName, _ := CurrentRecipeName(hdr.Metadata.Name)
		if source.Kind == RecipeMetadataKind && sourceName == candidateName {
			return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
				fmt.Sprintf("duplicate overlay name %q also declared in %s", candidateName, name))
		}
		return nil
	})
	return aicrerrors.PropagateOrWrap(walkErr, aicrerrors.ErrCodeInvalidRequest, "failed to check overlay names")
}

func validateStaticAuthoringFile(ctx context.Context, dp DataProvider, path string, data []byte, hdr RecipeMetadataHeader, store *MetadataStore, registry *ComponentRegistry, resolved *staticReferences, add func(string, string, error)) {
	if hdr.Kind == RecipeMixinKind {
		var mix RecipeMixin
		if err := decodeStaticYAML(data, &mix); err != nil {
			add(path, "spec", err)
			return
		}
		if mix.Metadata.Name == "" {
			add(path, "metadata.name", aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, "metadata.name is required"))
		}
		if err := validateRecipeMixinCatalogHeader(mix.Kind, mix.APIVersion, path); err != nil {
			add(path, "apiVersion", err)
		}
		if err := validateAuthoredComponentRefs(mix.Spec.ComponentRefs, path); err != nil {
			add(path, "spec.componentRefs", err)
		}
		if err := validateConstraintPaths(mix.Spec.Constraints, path, locSpecConstraints); err != nil {
			add(path, locSpecConstraints, err)
		}
		validateStaticMixin(path, &mix, registry, add)
		check := newCatalogReferenceCheck(ctx, dp.ReadFile)
		check.refs(CatalogOwnerMixin, mix.Metadata.Name, mix.Spec.ComponentRefs)
		resolved.report(check, func(CatalogReference) string { return path }, add)
		return
	}
	var overlay RecipeMetadata
	if err := decodeStaticYAML(data, &overlay); err != nil {
		add(path, "spec", err)
		return
	}
	if err := validateAuthoredComponentRefs(overlay.Spec.ComponentRefs, path); err != nil {
		add(path, "spec.componentRefs", err)
	}
	normalizeDeprecatedOverlay(&overlay, path)
	if _, _, err := classifyRecipeMetadataCatalogHeader(&hdr, path); err != nil {
		add(path, "apiVersion", err)
	}
	if err := ValidateRecipeMetadataProfile(&overlay); err != nil {
		add(path, "spec.profile", err)
	}
	if err := validateSpecConstraintPaths(&overlay.Spec, path); err != nil {
		add(path, "spec.constraints", err)
	}
	if err := (&RecipeResult{Validation: overlay.Spec.Validation}).validateScaleStructure(); err != nil {
		add(path, "spec.validation.scale", err)
	}
	if overlay.Metadata.Name == "" {
		add(path, "metadata.name", aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, "metadata.name is required"))
		return
	}
	store.Overlays[overlay.Metadata.Name] = &overlay
	validateStaticOverlay(ctx, store, &overlay, registry, path, resolved, add)
	check := newCatalogReferenceCheck(ctx, dp.ReadFile)
	check.refs(CatalogOwnerOverlay, overlay.Metadata.Name, overlay.Spec.ComponentRefs)
	resolved.report(check, func(CatalogReference) string { return path }, add)
}

// staticReferences decides which unresolved references fail validation. A
// document's own component ref does not say whether a recipe keeps its path:
// a later layer can replace a values file or disable the component. So a
// path is an error only when a recipe this validation resolved reads it,
// which is when bundling that recipe fails. The recipes are the ones each
// overlay resolves to for its own criteria; a file that only a profile
// value's recipe reads is reported without failing.
type staticReferences struct {
	// read holds the values, manifest and sizing files of every enabled
	// component in the recipes resolved so far.
	read map[string]bool
}

// record adds the files that bundling result reads. A sizing file counts
// for every enabled component whose registry entry names one: a bundle
// that sizes memory loads it, and an argocd-helm bundle of an upstream
// chart that is not vendored loads it on every build.
func (s *staticReferences) record(result *RecipeResult, registry *ComponentRegistry) {
	if s.read == nil {
		s.read = map[string]bool{}
	}
	for i := range result.ComponentRefs {
		ref := &result.ComponentRefs[i]
		if !ref.IsEnabled() {
			continue
		}
		if ref.ValuesFile != "" {
			s.read[readKey(ref.ValuesFile)] = true
		}
		for _, name := range ref.PreManifestFiles {
			s.read[readKey(name)] = true
		}
		for _, name := range ref.ManifestFiles {
			s.read[readKey(name)] = true
		}
		if comp := registry.Get(ref.Name); comp != nil && comp.Sizing.File != "" {
			s.read[readKey(comp.Sizing.File)] = true
		}
	}
}

// recordQueried adds the values files a query of result reads on top of what
// bundling it reads: a query hydrates the values of every component the
// recipe keeps, a disabled one included. Catalog validation does not use it,
// since it checks what bundling reads; a server, which also answers queries,
// does.
func (s *staticReferences) recordQueried(result *RecipeResult, registry *ComponentRegistry) {
	s.record(result, registry)
	for i := range result.ComponentRefs {
		if file := result.ComponentRefs[i].ValuesFile; file != "" {
			s.read[readKey(file)] = true
		}
	}
}

// readKey is the form in which record and report compare a path. A resolved
// recipe names a renamed manifest by its current path, whichever path the
// document wrote, and either path can carry a leading "./".
func readKey(file string) string {
	clean := cleanManifestPath(file)
	if current, renamed := renamedManifests[clean]; renamed {
		return current
	}
	return clean
}

// report adds a diagnostic for each reference check could not resolve, on
// the file that fileOf names for it: an error when the reference is required
// or a resolved recipe reads its path, and an info diagnostic otherwise. A
// check the context interrupted reports nothing: validateStatic returns the
// context error.
func (s *staticReferences) report(check *catalogReferenceCheck, fileOf func(CatalogReference) string, add func(string, string, error)) {
	missing, err := check.result()
	if err != nil {
		return
	}
	for _, ref := range missing {
		problem := ref.Problem()
		if !ref.Required && !s.read[readKey(ref.Path)] {
			problem = staticAdvisory{problem}
		}
		add(fileOf(ref), ref.Field, problem)
	}
}

// staticAdvisory marks a problem that static validation reports without
// failing: nothing that resolves or bundles a recipe rejects the catalog for
// it today.
type staticAdvisory struct{ error }

func (a staticAdvisory) Unwrap() error { return a.error }

func validateStaticCatalog(ctx context.Context, store *MetadataStore, registry *ComponentRegistry, sources map[string]string, resolved *staticReferences, add func(string, string, error)) error {
	names := make([]string, 0, len(store.Overlays))
	for name := range store.Overlays {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return aicrerrors.WrapCtxErr(err, aicrerrors.ErrCodeTimeout, "static validation canceled")
		}
		source := sources[name]
		if source == "" {
			source = name
		}
		validateStaticOverlay(ctx, store, store.Overlays[name], registry, source, resolved, add)
	}
	mixinNames := make([]string, 0, len(store.Mixins))
	for name := range store.Mixins {
		mixinNames = append(mixinNames, name)
	}
	sort.Strings(mixinNames)
	for _, name := range mixinNames {
		validateStaticMixin("mixins/"+name+".yaml", store.Mixins[name], registry, add)
	}
	if store.Base != nil {
		validateStaticRefs("overlays/base.yaml", store.Base.Spec.ComponentRefs, registry, add)
		// A request that names no criteria resolves the base recipe, which a
		// catalog of only a base serves without any overlay.
		result, err := store.BuildRecipeResult(ctx, NewCriteria())
		switch {
		case err == nil:
			resolved.record(result, registry)
		case ctx.Err() != nil:
			return aicrerrors.WrapCtxErr(ctx.Err(), aicrerrors.ErrCodeTimeout, "static validation canceled")
		default:
			add("overlays/base.yaml", "spec", err)
		}
	}
	return nil
}

const locSpecRequiredComponents = "spec.requiredComponents"

// validateStaticMixin checks a mixin's componentRefs and requiredComponents
// against the registry.
func validateStaticMixin(file string, mix *RecipeMixin, registry *ComponentRegistry, add func(string, string, error)) {
	validateStaticMixinRefs(file, mix.Spec.ComponentRefs, registry, add)
	seen := make(map[string]bool, len(mix.Spec.RequiredComponents))
	for _, name := range mix.Spec.RequiredComponents {
		switch {
		case name == "":
			add(file, locSpecRequiredComponents, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, "required component name is empty"))
		case seen[name]:
			add(file, locSpecRequiredComponents, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, fmt.Sprintf("required component %q is listed more than once", name)))
		case registry.Get(name) == nil:
			add(file, locSpecRequiredComponents, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, fmt.Sprintf("unknown component %q", name)))
		}
		seen[name] = true
	}
}

func validateStaticMixinRefs(file string, refs []ComponentRef, registry *ComponentRegistry, add func(string, string, error)) {
	validateStaticRefs(file, refs, registry, add)
	resolved := slices.Clone(refs)
	canonicalizeComponentTypes(resolved)
	for i := range resolved {
		ref := &resolved[i]
		if !ref.IsEnabled() || registry.Get(ref.Name) == nil {
			continue
		}
		ref.ApplyRegistryDefaults(registry.Get(ref.Name))
		if problem := ref.coherenceProblem(); problem != "" {
			add(file, fmt.Sprintf("spec.componentRefs[%d]", i), aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, problem))
		}
	}
}

func validateStaticRefs(file string, refs []ComponentRef, registry *ComponentRegistry, add func(string, string, error)) {
	if err := validateRefNames(refs); err != nil {
		add(file, "spec.componentRefs", err)
	}
	for _, ref := range refs {
		if registry.Get(ref.Name) == nil {
			add(file, "spec.componentRefs", aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, fmt.Sprintf("unknown component %q", ref.Name)))
		}
	}
}

func validateStaticOverlay(ctx context.Context, store *MetadataStore, overlay *RecipeMetadata, registry *ComponentRegistry, file string, resolved *staticReferences, add func(string, string, error)) {
	validateStaticRefs(file, overlay.Spec.ComponentRefs, registry, add)
	if overlay.Spec.Profile != nil {
		values := make([]string, 0, len(overlay.Spec.Profile.Values))
		for name := range overlay.Spec.Profile.Values {
			values = append(values, name)
		}
		sort.Strings(values)
		for _, name := range values {
			for _, ref := range overlay.Spec.Profile.Values[name].ComponentRefs {
				if registry.Get(ref.Name) == nil {
					add(file, "spec.profile.values."+name+".componentRefs", aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, fmt.Sprintf("unknown component %q", ref.Name)))
				}
			}
		}
	}

	if _, err := store.resolveInheritanceChain(overlay.Metadata.Name); err != nil {
		add(file, "spec.base", err)
		return
	}
	for _, name := range overlay.Spec.Mixins {
		if _, ok := store.Mixins[name]; !ok {
			add(file, "spec.mixins", aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, fmt.Sprintf("mixin %q not found", name)))
		}
	}
	if overlay.Spec.Criteria != nil {
		criteria := *overlay.Spec.Criteria
		normalizedCriteria := criteria.FillUnsetWithAny()
		effective, err := store.resolveProfileDeclaration(store.FindMatchingOverlays(normalizedCriteria))
		if err != nil {
			add(file, "spec.profile", err)
			return
		}
		if effective != nil {
			profile := effective.Declaration
			names := make([]string, 0, len(profile.Values))
			for name := range profile.Values {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				selection := profile.Name + "=" + name
				if _, buildErr := store.BuildRecipeResultWithProfile(ctx, normalizedCriteria, selection); buildErr != nil {
					add(file, "spec.profile.values."+name, buildErr)
				}
			}
		}
		result, err := store.BuildRecipeResult(ctx, normalizedCriteria)
		if err != nil {
			add(file, "spec.criteria", err)
		} else {
			resolved.record(result, registry)
			found := false
			for _, name := range result.Metadata.AppliedOverlays {
				if name == overlay.Metadata.Name {
					found = true
					break
				}
			}
			if !found {
				add(file, "spec.criteria", aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, fmt.Sprintf("overlay %q was not applied for its declared criteria", overlay.Metadata.Name)))
			}
		}
	}
}

// validateStaticRegistry reports problems in registry and returns the check
// of its manifest files, upgrade records and sizing files, for the caller to
// report.
func validateStaticRegistry(ctx context.Context, registry *ComponentRegistry, dp DataProvider, file string, local bool, add func(string, string, error)) *catalogReferenceCheck {
	if err := validateComponentRegistryHeader(registry, file); err != nil {
		add(file, "apiVersion", err)
	}
	for _, err := range registry.Validate() {
		add(file, "components", err)
	}
	// A registry file validated on its own names files next to it; the
	// catalog serves the rest.
	read := dp.ReadFile
	if local {
		read = func(ctx context.Context, name string) ([]byte, error) {
			content, err := readExternalFile(ctx, filepath.Dir(file), name, defaults.MaxExternalDataFileBytes, false)
			if stderrors.Is(err, os.ErrNotExist) {
				return dp.ReadFile(ctx, name)
			}
			return content, err
		}
	}
	check := newCatalogReferenceCheck(ctx, read)
	check.registry(registry, CatalogReferenceManifestFile, CatalogReferenceUpgradeRecord, CatalogReferenceSizingFile)
	for _, comp := range registry.Components {
		if err := validateComponentClass(&comp); err != nil {
			add(file, "components.class", err)
		}
		if err := validateHelmDefaultDigest(&comp); err != nil {
			add(file, "components.helm.defaultDigest", err)
		}
		if comp.GetType() == ComponentTypeKustomize && len(comp.ManifestFiles) > 0 {
			add(file, "components.manifestFiles", aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
				fmt.Sprintf("component %q is Kustomize but declares manifestFiles", comp.Name)))
		}
		if comp.Name == ReservedDeployerKey || slices.Contains(comp.ValueOverrideKeys, ReservedDeployerKey) {
			add(file, "components.name", aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, fmt.Sprintf("component %q uses reserved deployer name or override key", comp.Name)))
		}
		if comp.Helm.DefaultChart != "" && comp.Helm.DefaultVersion == "" {
			add(file, "components.helm.defaultVersion", aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, fmt.Sprintf("component %q requires a chart version", comp.Name)))
		}
		if comp.HealthCheck.AssertFile == "" {
			continue
		}
		var content []byte
		var err error
		if local {
			content, err = readExternalFile(ctx, filepath.Dir(file), comp.HealthCheck.AssertFile, defaults.MaxExternalDataFileBytes, false)
		}
		if !local || stderrors.Is(err, os.ErrNotExist) {
			content, err = dp.ReadFile(ctx, comp.HealthCheck.AssertFile)
		}
		if err != nil {
			add(file, "components.healthCheck.assertFile", err)
			continue
		}
		if validation.IsChainsawTest(string(content)) {
			if err := validation.ValidateTestReadOnly(comp.Name, string(content)); err != nil {
				add(file, "components.healthCheck.assertFile", err)
			}
		}
	}
	return check
}

func decodeStaticYAML(data []byte, target any) error {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	switch found, err := fileformat.DecodeOne(decoder, target, new(any)); found {
	case fileformat.NoDocument, fileformat.BadDocument:
		return aicrerrors.Wrap(aicrerrors.ErrCodeInvalidRequest, "invalid YAML", err)
	case fileformat.BadExtraDocument:
		return aicrerrors.Wrap(aicrerrors.ErrCodeInvalidRequest, "invalid trailing YAML", err)
	case fileformat.ExtraDocument:
		return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, "multiple YAML documents are not supported")
	case fileformat.OneDocument:
	}
	return nil
}
