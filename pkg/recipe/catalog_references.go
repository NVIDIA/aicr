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

	aicrerrors "aicr.run/pkg/errors"
)

// Kinds of catalog file another catalog file names by path.
const (
	CatalogReferenceValuesFile    = "values file"
	CatalogReferenceManifestFile  = "manifest file"
	CatalogReferenceHealthCheck   = "health check"
	CatalogReferenceUpgradeRecord = "upgrade record"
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

	// Required reports that resolving or bundling a recipe already fails
	// without the file: an enabled component ref's values file or manifest
	// file, and a registry entry's health check. It is false for a path
	// those steps never read or only warn about: a disabled ref's files, a
	// registry entry's manifest files, which a ref's own list replaces, and
	// an upgrade record.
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
// check and upgrade record that the catalog of dp names by path, and returns
// the references the catalog cannot serve. It covers the component registry
// and the component refs of the base recipe, every overlay and every mixin,
// whether or not a ref is enabled. A layered catalog serves a path from
// either layer. CatalogReference.Required tells a caller which of them
// already fail recipe resolution or bundling.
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
		return nil, aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInvalidRequest, "failed to load component registry")
	}
	store, err := LoadMetadataStoreFor(ctx, dp)
	if err != nil {
		return nil, aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInvalidRequest, "failed to load recipe catalog")
	}
	return missingCatalogReferences(ctx, dp, registry, store)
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

// add records ref when its path cannot be read. An empty path is no
// reference. Once the context ends, add records nothing and result reports
// the context error.
func (c *catalogReferenceCheck) add(ref CatalogReference) {
	if ref.Path == "" || c.err != nil {
		return
	}
	outcome, known := c.seen[ref.Path]
	if !known {
		_, readErr := c.read(c.ctx, ref.Path)
		if ctxErr := c.ctx.Err(); ctxErr != nil {
			c.err = aicrerrors.WrapCtxErr(ctxErr, aicrerrors.ErrCodeTimeout, "catalog reference check interrupted")
			return
		}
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

func (c *catalogReferenceCheck) result() ([]CatalogReference, error) {
	if c.err != nil {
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

// registry checks the manifest files, health check and upgrade record of
// every registry entry. Naming kinds limits the check to them.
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
				c.add(ref)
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
	}
}

// refs checks the values file and manifest files of each component ref.
func (c *catalogReferenceCheck) refs(ownerKind, owner string, refs []ComponentRef) {
	for i := range refs {
		ref := CatalogReference{OwnerKind: ownerKind, Owner: owner, Component: refs[i].Name, Required: refs[i].IsEnabled()}
		location := fmt.Sprintf("spec.componentRefs[%d]", i)
		ref.Kind, ref.Path, ref.Field = CatalogReferenceValuesFile, refs[i].ValuesFile, location+".valuesFile"
		c.add(ref)
		ref.Kind = CatalogReferenceManifestFile
		for j, path := range refs[i].PreManifestFiles {
			ref.Path, ref.Field = path, fmt.Sprintf("%s.preManifestFiles[%d]", location, j)
			c.add(ref)
		}
		for j, path := range refs[i].ManifestFiles {
			ref.Path, ref.Field = path, fmt.Sprintf("%s.manifestFiles[%d]", location, j)
			c.add(ref)
		}
	}
}
