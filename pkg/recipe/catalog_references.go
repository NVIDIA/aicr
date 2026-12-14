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
	"context"
	stderrors "errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	aicrerrors "aicr.run/pkg/errors"
)

// Kinds of catalog file another catalog file names by path.
const (
	CatalogReferenceValuesFile    = "values file"
	CatalogReferenceManifestFile  = "manifest file"
	CatalogReferenceHealthCheck   = "health check"
	CatalogReferenceUpgradeRecord = "upgrade record"
	CatalogReferenceSizingFile    = "sizing file"
)

// Kinds of catalog document that name other catalog files.
const (
	CatalogOwnerRegistry = "registry"
	CatalogOwnerBase     = "base"
	CatalogOwnerOverlay  = "overlay"
	CatalogOwnerMixin    = "mixin"
)

// CatalogReference is a path that a catalog document names and the catalog
// cannot serve.
type CatalogReference struct {
	// OwnerKind is the kind of document that names the path, one of the
	// CatalogOwner constants.
	OwnerKind string

	// Owner is the overlay or mixin name. It is empty for the registry and
	// the base recipe.
	Owner string

	// Component is the component whose registry entry or component ref
	// names the path.
	Component string

	// Field locates the reference in the document, for example
	// "spec.componentRefs[2].valuesFile". A registry entry is named by its
	// component, as in "components[kueue].manifestFiles[0]": a layered
	// catalog merges registries, so an index would not match the file.
	Field string

	// Required reports that catalog validation treats the missing file as
	// fatal whatever recipes the catalog resolves to. It is true for a
	// registry entry's health check, which static validation has always
	// failed on, although a recipe that skips health checks resolves
	// without one. It is false for every other reference, because the
	// document alone does not settle whether a recipe reads it: a later
	// layer can replace a ref's values file or disable the component, a
	// ref's own manifest list replaces the registry's, bundling only warns
	// about an unreadable upgrade record, and it reads a sizing file only
	// for a component the recipe enables. A caller that resolves recipes
	// can tell which of those paths a recipe reads.
	Required bool

	// Kind is what the path is expected to be, one of the CatalogReference
	// constants.
	Kind string

	// Path is the referenced path, relative to the catalog root.
	Path string

	// Err is nil when the catalog has no such file, and the read error when
	// the file could not be read for another reason.
	Err error
}

// Problem describes r as an error whose message names the missing or
// unreadable file, what it is, and the component that references it. A
// missing file is ErrCodeInvalidRequest. An unreadable one keeps the code of
// its read error, or ErrCodeInternal when that error carries none.
func (r CatalogReference) Problem() error {
	if r.Path == "" {
		return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
			fmt.Sprintf("%s entry of component %q is empty", r.Kind, r.Component))
	}
	if r.Err != nil {
		code := aicrerrors.ErrCodeInternal
		if se, ok := stderrors.AsType[*aicrerrors.StructuredError](r.Err); ok {
			code = se.Code
		}
		return aicrerrors.Wrap(code, fmt.Sprintf("%s %q of component %q cannot be read", r.Kind, r.Path, r.Component), r.Err)
	}
	return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
		fmt.Sprintf("%s %q of component %q is not in the catalog", r.Kind, r.Path, r.Component))
}

// MissingCatalogReferences reads every values file, manifest file, health
// check, upgrade record and sizing file that the catalog of dp names by path, and returns
// the references the catalog cannot serve. It covers the component registry
// and the component refs of the base recipe, every overlay and every mixin,
// whether or not a ref is enabled. A layered catalog serves a path from
// either layer. CatalogReference.Required marks the references catalog
// validation treats as fatal on their own. An empty entry in a manifest list
// is reported too; an empty values file or other single path is no
// reference.
//
// The result is ordered by document, then by position within it. An empty
// result means every reference resolves.
//
// Errors:
//   - the registry or metadata store load error, when the catalog itself
//     does not load.
//   - ErrCodeCanceled or ErrCodeTimeout when ctx ends first.
func MissingCatalogReferences(ctx context.Context, dp DataProvider) ([]CatalogReference, error) {
	if dp == nil {
		dp = defaultEmbeddedProvider
	}
	if err := ctx.Err(); err != nil {
		return nil, aicrerrors.WrapCtxErr(err, aicrerrors.ErrCodeTimeout, "catalog reference check interrupted")
	}
	registry, err := GetComponentRegistryFor(dp)
	if err != nil {
		return nil, loadFailure(ctx, err, "failed to load component registry")
	}
	store, err := LoadMetadataStoreFor(ctx, dp)
	if err != nil {
		return nil, loadFailure(ctx, err, "failed to load recipe catalog")
	}
	return missingCatalogReferences(ctx, dp, registry, store)
}

// UnreadCatalogReferences checks the references of dp's catalog and splits
// the ones the catalog cannot serve. fatal holds the required references and
// those a recipe reads when bundled or queried: the recipe each overlay
// resolves to for its own criteria, and the base recipe a request that names
// no overlay criteria resolves to. Bundling reads the values, manifests and
// sizing file of each enabled component; a query also hydrates the values file of each
// component a recipe keeps disabled. That is stricter than catalog
// validation, which counts only what bundling reads and reports a disabled
// component's missing values file as info. advisory holds the rest, which no
// recipe resolved this way reads.
//
// It builds those recipes, as catalog validation does, whether or not a
// reference is missing. A build
// that fails, for example on a values file a default profile hydrates that
// is missing or malformed, fails the check. A failed build stops before it
// records what it reads, so every missing values file and manifest is then
// fatal too, and the error names each of them and each failed build. The
// advisory references are still returned with that error, so a caller can
// report them.
//
// Errors are those of MissingCatalogReferences, and ErrCodeInvalidRequest
// naming every failed build and fatal reference when a build fails.
func UnreadCatalogReferences(ctx context.Context, dp DataProvider) (fatal, advisory []CatalogReference, err error) {
	if dp == nil {
		dp = defaultEmbeddedProvider
	}
	missing, err := MissingCatalogReferences(ctx, dp)
	if err != nil {
		return nil, nil, err
	}
	store, err := LoadMetadataStoreFor(ctx, dp)
	if err != nil {
		return nil, nil, loadFailure(ctx, err, "failed to load recipe catalog")
	}
	registry, err := GetComponentRegistryFor(dp)
	if err != nil {
		return nil, nil, loadFailure(ctx, err, "failed to load component registry")
	}
	var resolved staticReferences
	var unbuilt []string
	for _, name := range sortedNames(store.Overlays) {
		criteria := store.Overlays[name].Spec.Criteria
		if criteria == nil {
			continue
		}
		// Normalize a copy: the store and its overlays are shared with
		// concurrent recipe resolution.
		own := *criteria
		result, buildErr := store.BuildRecipeResult(ctx, own.FillUnsetWithAny())
		if buildErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, nil, aicrerrors.WrapCtxErr(ctxErr, aicrerrors.ErrCodeTimeout, "catalog reference check interrupted")
			}
			unbuilt = append(unbuilt, fmt.Sprintf("overlay %q does not resolve for its own criteria: %v", name, buildErr))
			continue
		}
		resolved.recordQueried(result, registry)
	}
	// A request that names no criteria resolves the base recipe, which a
	// catalog of only a base serves without any overlay.
	if store.Base != nil {
		result, buildErr := store.BuildRecipeResult(ctx, NewCriteria())
		switch {
		case buildErr == nil:
			resolved.recordQueried(result, registry)
		case ctx.Err() != nil:
			return nil, nil, aicrerrors.WrapCtxErr(ctx.Err(), aicrerrors.ErrCodeTimeout, "catalog reference check interrupted")
		default:
			unbuilt = append(unbuilt, fmt.Sprintf("the recipe for unspecified criteria does not resolve: %v", buildErr))
		}
	}
	// A build the context ended reads nothing, which would pass a fatal
	// reference as advisory.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, nil, aicrerrors.WrapCtxErr(ctxErr, aicrerrors.ErrCodeTimeout, "catalog reference check interrupted")
	}
	for _, ref := range missing {
		readable := ref.Kind == CatalogReferenceValuesFile || ref.Kind == CatalogReferenceManifestFile
		if ref.Required || resolved.read[readKey(ref.Path)] || (len(unbuilt) > 0 && readable) {
			fatal = append(fatal, ref)
		} else {
			advisory = append(advisory, ref)
		}
	}
	if len(unbuilt) == 0 {
		return fatal, advisory, nil
	}
	causes := make([]string, 0, len(fatal)+len(unbuilt))
	for _, ref := range fatal {
		causes = append(causes, fmt.Sprintf("%s (%s): %v", ref.Path, ref.Field, ref.Problem()))
	}
	causes = append(causes, unbuilt...)
	return nil, advisory, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
		"catalog cannot serve its recipes: "+strings.Join(causes, "; "))
}

// loadFailure classifies a catalog load error. A load the context ended
// reports the context's own code, since loaders report any context error as
// a timeout; any other keeps the code the loader gave it.
func loadFailure(ctx context.Context, err error, message string) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return aicrerrors.WrapCtxErr(ctxErr, aicrerrors.ErrCodeTimeout, "catalog reference check interrupted")
	}
	return aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInvalidRequest, message)
}

// missingCatalogReferences is MissingCatalogReferences over a registry and a
// store the caller already holds.
func missingCatalogReferences(ctx context.Context, dp DataProvider, registry *ComponentRegistry, store *MetadataStore) ([]CatalogReference, error) {
	check := newCatalogReferenceCheck(ctx, dp.ReadFile)
	check.registry(registry)
	check.store(store)
	return check.result()
}

func sortedNames[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// catalogReferenceCheck collects the references a catalog cannot serve. Each
// path is read once, however many documents name it.
type catalogReferenceCheck struct {
	ctx     context.Context //nolint:containedctx // one check runs within one call
	read    func(context.Context, string) ([]byte, error)
	missing []CatalogReference
	seen    map[string]catalogReadOutcome
	err     error
}

// catalogReadOutcome is what reading one referenced path returned.
type catalogReadOutcome struct {
	absent bool  // the catalog has no such file
	err    error // any other read failure
}

func newCatalogReferenceCheck(ctx context.Context, read func(context.Context, string) ([]byte, error)) *catalogReferenceCheck {
	return &catalogReferenceCheck{ctx: ctx, read: read, seen: map[string]catalogReadOutcome{}}
}

// interrupted reports whether the context has ended, and records its error
// the first time it has.
func (c *catalogReferenceCheck) interrupted() bool {
	if c.err == nil {
		if ctxErr := c.ctx.Err(); ctxErr != nil {
			c.err = aicrerrors.WrapCtxErr(ctxErr, aicrerrors.ErrCodeTimeout, "catalog reference check interrupted")
		}
	}
	return c.err != nil
}

// add records ref when its path cannot be read. An empty path is no
// reference. Once the context ends, add records nothing and result reports
// the context error.
func (c *catalogReferenceCheck) add(ref CatalogReference) {
	if ref.Path == "" || c.interrupted() {
		return
	}
	outcome, known := c.seen[ref.Path]
	if !known {
		_, readErr := c.read(c.ctx, ref.Path)
		switch {
		case readErr == nil:
		case isNotFoundReadError(readErr):
			outcome.absent = true
		default:
			outcome.err = readErr
		}
		c.seen[ref.Path] = outcome
	}
	if !outcome.absent && outcome.err == nil {
		return
	}
	ref.Err = outcome.err
	c.missing = append(c.missing, ref)
}

// addListed is add for an entry of a list of paths. An empty entry is
// recorded as missing without a read: a list names each entry on purpose,
// and a reader of the list rejects an empty one. result drops what was
// recorded once the context has ended.
func (c *catalogReferenceCheck) addListed(ref CatalogReference) {
	if ref.Path != "" {
		c.add(ref)
		return
	}
	c.missing = append(c.missing, ref)
}

// result returns the references the check could not resolve, or the context
// error when the context ended before result was called.
func (c *catalogReferenceCheck) result() ([]CatalogReference, error) {
	if c.interrupted() {
		return nil, c.err
	}
	return c.missing, nil
}

// store checks the component refs of the base recipe, every overlay and
// every mixin, in that order and by name within each.
func (c *catalogReferenceCheck) store(store *MetadataStore) {
	if store.Base != nil {
		c.refs(CatalogOwnerBase, "", store.Base.Spec.ComponentRefs)
	}
	for _, name := range sortedNames(store.Overlays) {
		c.refs(CatalogOwnerOverlay, name, store.Overlays[name].Spec.ComponentRefs)
	}
	for _, name := range sortedNames(store.Mixins) {
		c.refs(CatalogOwnerMixin, name, store.Mixins[name].Spec.ComponentRefs)
	}
}

// registry checks the manifest files, health check, upgrade record and
// sizing file of every registry entry. Naming kinds limits the check to them.
func (c *catalogReferenceCheck) registry(registry *ComponentRegistry, kinds ...string) {
	wanted := func(kind string) bool { return len(kinds) == 0 || slices.Contains(kinds, kind) }
	for i := range registry.Components {
		comp := &registry.Components[i]
		ref := CatalogReference{OwnerKind: CatalogOwnerRegistry, Component: comp.Name}
		entry := "components[" + comp.Name + "]"
		if wanted(CatalogReferenceManifestFile) {
			ref.Kind, ref.Required = CatalogReferenceManifestFile, false
			for j, path := range comp.ManifestFiles {
				ref.Path, ref.Field = path, fmt.Sprintf("%s.manifestFiles[%d]", entry, j)
				c.addListed(ref)
			}
		}
		if wanted(CatalogReferenceHealthCheck) {
			ref.Kind, ref.Path, ref.Required = CatalogReferenceHealthCheck, comp.HealthCheck.AssertFile, true
			ref.Field = entry + ".healthCheck.assertFile"
			c.add(ref)
		}
		if wanted(CatalogReferenceUpgradeRecord) {
			ref.Kind, ref.Path, ref.Required = CatalogReferenceUpgradeRecord, comp.Upgrades.File, false
			ref.Field = entry + ".upgrades.file"
			c.add(ref)
		}
		if wanted(CatalogReferenceSizingFile) {
			ref.Kind, ref.Path, ref.Required = CatalogReferenceSizingFile, comp.Sizing.File, false
			ref.Field = entry + ".sizing.file"
			c.add(ref)
		}
	}
}

// refs checks the values file and manifest files of each component ref.
func (c *catalogReferenceCheck) refs(ownerKind, owner string, refs []ComponentRef) {
	for i := range refs {
		component := &refs[i]
		ref := CatalogReference{OwnerKind: ownerKind, Owner: owner, Component: component.Name}
		location := fmt.Sprintf("spec.componentRefs[%d]", i)
		ref.Kind, ref.Path, ref.Field = CatalogReferenceValuesFile, component.ValuesFile, location+".valuesFile"
		c.add(ref)
		ref.Kind = CatalogReferenceManifestFile
		for j, path := range component.PreManifestFiles {
			ref.Path, ref.Field = path, fmt.Sprintf("%s.preManifestFiles[%d]", location, j)
			c.addListed(ref)
		}
		for j, path := range component.ManifestFiles {
			ref.Path, ref.Field = path, fmt.Sprintf("%s.manifestFiles[%d]", location, j)
			c.addListed(ref)
		}
	}
}
