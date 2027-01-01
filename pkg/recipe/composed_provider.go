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
	"log/slog"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/serializer"
	"gopkg.in/yaml.v3"
)

// NvidiaCatalogName is the declared name of the built-in catalog. The name is
// reserved: only the embedded catalog may declare it.
const NvidiaCatalogName = "nvidia"

// maxCatalogNameLength bounds a declared catalog name, the DNS-label limit.
const maxCatalogNameLength = 63

// catalogNamePattern is the grammar of metadata.name in registry.yaml: a
// lowercase DNS label. The names appear in errors today and in provenance
// later, so they are fixed now: one spelling per catalog (no "NVIDIA" next to
// "nvidia") and no "+", the separator of the composed registry's own name.
var catalogNamePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// catalogNameRule states catalogNamePattern and its length bound in errors.
const catalogNameRule = "a name must be a lowercase DNS label " +
	"(lowercase letters, digits and '-', starting and ending with a letter or digit, at most %d characters)"

// ValidateCatalogName returns ErrCodeInvalidRequest unless name is a lowercase
// DNS label. It does not reserve NvidiaCatalogName.
func ValidateCatalogName(name string) error {
	if len(name) > maxCatalogNameLength || !catalogNamePattern.MatchString(name) {
		return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
			fmt.Sprintf("invalid catalog name %q: "+catalogNameRule, name, maxCatalogNameLength))
	}
	return nil
}

// Node kinds the composition tracks. They name the documents the metadata
// store loads and appear in collision and dangling-edge errors.
const (
	nodeKindOverlay = "overlay"
	nodeKindMixin   = "mixin"
	nodeKindBase    = "base"
)

// CatalogInput is one catalog handed to NewComposedDataProvider.
type CatalogInput struct {
	// Provider serves the catalog's files. For a directory catalog this is a
	// LayeredDataProvider in external-only mode, which never reads the
	// embedded catalog.
	Provider DataProvider

	// Label says where the catalog came from (a directory path, "embedded").
	// It names the catalog in errors raised before its declared name is known.
	Label string

	// Embedded marks the built-in catalog, the only one allowed to declare
	// NvidiaCatalogName.
	Embedded bool
}

type composedCatalog struct {
	name     string
	label    string
	embedded bool
	provider DataProvider
	registry *ComponentRegistry
}

// ComposedDataProvider is the graph union of several named catalogs.
//
// Composition is by node identity, not by file path or load order: the
// catalogs are sorted by declared name, so the result is the same whatever
// order they are given in. Every collision fails closed at construction and
// names both catalogs:
//
//   - the same component name in two registry.yaml files
//   - the same validator name in two validators/catalog.yaml files
//   - the same overlay or mixin name in two catalogs
//   - the same file path in two catalogs
//   - a second base, or an overlay that extends a base no catalog provides
//
// Overlays and bases are recognized the way the metadata store loads them, by
// document, wherever the file sits. Only files a loader reads take part;
// registry.yaml and validators/catalog.yaml are served merged and every other
// catalog file from the one catalog that owns it. A ComposedDataProvider is
// immutable once built and, as a pointer, is a stable key for the per-provider
// caches (registryCache, the metadata store, the criteria registry).
//
// Source reports "embedded" for the built-in catalog and "external" for any
// other, the two values the rest of the package acts on (strict criteria,
// evidence). CatalogOf reports the declared catalog name.
type ComposedDataProvider struct {
	catalogs []composedCatalog // sorted by declared name
	owner    map[string]int    // file path -> index into catalogs
	// referenced holds the data-root paths the catalogs' registries name
	// (an assertFile, an upgrades file, a manifest). A loader reads them by
	// path whatever their extension or directory, so they take part like any
	// other catalog content.
	referenced map[string]bool
	// unclaimed records, for each file a walk found that is not catalog
	// content, the catalogs that ship it. A path an overlay, base or mixin
	// names by path (a valuesFile, a manifest) is claimed from it once the node
	// documents are read. A path only a later layer names, such as a --data
	// overlay or registry, is resolved from it when read: served from the one
	// catalog that ships it, and refused as a collision when several do.
	unclaimed map[string][]int

	registry       []byte
	validators     []byte
	hasValidators  bool
	validatorsSrc  string
	validatorsFrom string // the declared names of the catalogs that ship validators/catalog.yaml
	registrySrc    string
}

// NewComposedDataProvider composes the given catalogs. Each must serve a
// registry.yaml that declares metadata.name; the built-in catalog declares
// NvidiaCatalogName and no other catalog may.
//
// Everything is validated eagerly, on ctx, so a bad composition fails here
// rather than on first read, and nothing is cached against a canceled context.
func NewComposedDataProvider(ctx context.Context, inputs []CatalogInput) (*ComposedDataProvider, error) {
	if len(inputs) == 0 {
		return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, "a catalog composition needs at least one catalog")
	}

	catalogs := make([]composedCatalog, 0, len(inputs))
	for i, in := range inputs {
		label := in.Label
		if label == "" {
			label = fmt.Sprintf("#%d", i+1)
		}
		if in.Provider == nil {
			return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
				fmt.Sprintf("catalog %s has no provider", label))
		}
		// Freeze directory inputs before even reading the catalog name. The
		// graph, ownership index and later reads must agree on the same bytes.
		if dir, ok := in.Provider.(*LayeredDataProvider); ok && dir.externalOnly {
			frozen, err := dir.captureForComposition(ctx)
			if err != nil {
				return nil, err
			}
			in.Provider = frozen
		}
		reg, err := readCatalogRegistry(ctx, in.Provider, label)
		if err != nil {
			return nil, err
		}
		name := reg.Metadata.Name
		switch {
		case name == "":
			return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
				fmt.Sprintf("catalog %s declares no metadata.name in %s; every catalog passed to --with must declare one", label, registryFileName))
		case ValidateCatalogName(name) != nil:
			return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
				fmt.Sprintf("catalog %s declares the name %q in %s; "+catalogNameRule,
					label, name, registryFileName, maxCatalogNameLength))
		case in.Embedded && name != NvidiaCatalogName:
			return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
				fmt.Sprintf("the built-in catalog declares name %q, want %q", name, NvidiaCatalogName))
		case !in.Embedded && name == NvidiaCatalogName:
			return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
				fmt.Sprintf("catalog %s declares the name %q, which is reserved for the built-in catalog", label, NvidiaCatalogName))
		}
		catalogs = append(catalogs, composedCatalog{
			name: name, label: label, embedded: in.Embedded, provider: in.Provider, registry: reg,
		})
	}

	// Sort by (name, label) so neither the contents nor the text of any error
	// depends on the order the catalogs were given in.
	sort.SliceStable(catalogs, func(i, j int) bool {
		if catalogs[i].name != catalogs[j].name {
			return catalogs[i].name < catalogs[j].name
		}
		return catalogs[i].label < catalogs[j].label
	})
	for i := 1; i < len(catalogs); i++ {
		if catalogs[i].name == catalogs[i-1].name {
			return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
				fmt.Sprintf("catalogs %s and %s both declare the name %q; names must be unique within a composition",
					catalogs[i-1].label, catalogs[i].label, catalogs[i].name))
		}
	}

	p := &ComposedDataProvider{
		catalogs:   catalogs,
		owner:      make(map[string]int),
		referenced: make(map[string]bool),
		unclaimed:  make(map[string][]int),
	}
	p.collectReferencedFiles()

	validatorCatalogs, err := p.indexFiles(ctx)
	if err != nil {
		return nil, err
	}
	hasBase, err := p.checkNodeNames(ctx)
	if err != nil {
		return nil, err
	}
	if err = p.mergeRegistries(); err != nil {
		return nil, err
	}
	if err = p.mergeValidatorCatalogs(ctx, validatorCatalogs); err != nil {
		return nil, err
	}
	// Checked last, so a collision is reported ahead of it. The metadata store
	// cannot resolve anything without a base, so a composition without one
	// fails here rather than later with a bare "base.yaml not found".
	if !hasBase {
		return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
			fmt.Sprintf("no composed catalog provides the base recipe (composed: %s); "+
				"add the catalog that supplies overlays/base.yaml, such as nvidia, with --with",
				strings.Join(p.Names(), ", ")))
	}

	names := p.Names()
	slog.Debug("composed catalogs", "catalogs", names, "files", len(p.owner))
	return p, nil
}

// ReadCatalogName returns the metadata.name the registry.yaml of provider
// declares, or "" when it declares none. A registry that cannot be read or is
// not a ComponentRegistry is ErrCodeInvalidRequest, unless the read failed with
// a code of its own. The name is returned as declared; ValidateCatalogName
// checks its grammar.
func ReadCatalogName(ctx context.Context, provider DataProvider) (string, error) {
	if provider == nil {
		return "", aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, "a catalog provider is required to read its name")
	}
	reg, err := readCatalogRegistry(ctx, provider, provider.Source(registryFileName))
	if err != nil {
		return "", err
	}
	return reg.Metadata.Name, nil
}

func readCatalogRegistry(ctx context.Context, dp DataProvider, label string) (*ComponentRegistry, error) {
	data, err := dp.ReadFile(ctx, registryFileName)
	if err != nil {
		return nil, aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInvalidRequest,
			fmt.Sprintf("failed to read %s from catalog %s", registryFileName, label))
	}
	var reg ComponentRegistry
	source := fmt.Sprintf("catalog %s %s", label, registryFileName)
	if parseErr := decodeOne(data, false, &reg, source); parseErr != nil {
		return nil, aicrerrors.PropagateOrWrap(parseErr, aicrerrors.ErrCodeInvalidRequest,
			fmt.Sprintf("failed to parse %s from catalog %s", registryFileName, label))
	}
	if headerErr := validateComponentRegistryHeader(&reg, source); headerErr != nil {
		return nil, headerErr
	}
	return &reg, nil
}

// isCatalogContent reports whether LoadMetadataStoreFor reads path by walking.
// It keeps every file under components/ and parses every other .yaml file.
// Files a registry names are read by path instead and are covered by
// carriesContent. A README.md or LICENSE that two catalogs both ship is neither,
// so it is never indexed, served or walked.
func isCatalogContent(path string) bool {
	return strings.Contains(path, "components/") || strings.HasSuffix(path, ".yaml")
}

// cleanCatalogPath is the form a catalog path is indexed and looked up in, so a
// reference written "./assert/x.yml" finds the file the walk reports as
// "assert/x.yml". A directory catalog resolves such a reference through the
// filesystem; the composition has to agree.
func cleanCatalogPath(ref string) string {
	return filepath.ToSlash(filepath.Clean(ref))
}

// carriesContent reports whether path is catalog content: a file the metadata
// store walks to, or one a registry refers to by path. Only such files can
// shadow one another.
func (p *ComposedDataProvider) carriesContent(path string) bool {
	return isCatalogContent(path) || p.referenced[path]
}

// collectReferencedFiles records the files the catalogs' registries name:
// healthCheck.assertFile, upgrades.file, sizing.file and manifestFiles. They are read
// through the provider by path, and nothing requires them to end in .yaml or
// sit under components/ (an assertFile may be checks/x/assert.yml). The set is
// the union over all catalogs, so a path one catalog names and another ships
// is still a collision rather than a file that silently belongs to one of them.
func (p *ComposedDataProvider) collectReferencedFiles() {
	add := func(ref string) {
		if ref != "" {
			p.referenced[cleanCatalogPath(ref)] = true
		}
	}
	for i := range p.catalogs {
		for j := range p.catalogs[i].registry.Components {
			c := &p.catalogs[i].registry.Components[j]
			add(c.HealthCheck.AssertFile)
			add(c.Upgrades.File)
			add(c.Sizing.File)
			for _, f := range c.ManifestFiles {
				add(f)
			}
		}
	}
}

// indexFiles records which catalog owns each catalog-content file and fails
// when two catalogs provide the same path. registry.yaml and
// validators/catalog.yaml are exempt: they are merged by node name instead.
// It returns the indexes of the catalogs that ship a validator catalog.
func (p *ComposedDataProvider) indexFiles(ctx context.Context) ([]int, error) {
	var validatorCatalogs []int
	for i := range p.catalogs {
		c := p.catalogs[i]
		walkErr := c.provider.WalkDir(ctx, "", func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			rel := filepath.ToSlash(path)
			switch rel {
			case registryFileName:
				return nil
			case catalogFileName:
				validatorCatalogs = append(validatorCatalogs, i)
				return nil
			}
			// An artifact inventory pins the catalog's charts by digest and
			// changes what it resolves to. Only a single --data catalog applies
			// one; a composition would resolve the registry pins instead and
			// say nothing, so it is refused.
			if rel == artifactInventoryPath {
				return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
					fmt.Sprintf("catalog %q ships %s, and an artifact inventory cannot be applied to a composition (--with); "+
						"use it as a single catalog with --data and --external-only", c.name, artifactInventoryPath))
			}
			if !p.carriesContent(rel) {
				p.unclaimed[rel] = append(p.unclaimed[rel], i)
				return nil
			}
			// The same catalog can already own rel through the other spelling
			// of a renamed manifest; its provider decides between the two.
			if prev, dup := p.owner[rel]; dup && prev != i {
				return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
					fmt.Sprintf("catalog collision: file %q is provided by both catalog %q and catalog %q",
						rel, p.catalogs[prev].name, c.name))
			}
			p.owner[rel] = i
			// A renamed manifest is one file under two paths: recipe
			// resolution asks for the current one, and a catalog written
			// before the rename ships the earlier one. Index both, so the
			// request reaches the catalog that ships it and a second catalog
			// shipping either spelling collides.
			if other, renamed := renamedCatalogFile(rel); renamed {
				if prev, dup := p.owner[other]; dup && prev != i {
					return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
						fmt.Sprintf("catalog collision: manifest %q (renamed from or to %q) is provided by both catalog %q and catalog %q",
							rel, other, p.catalogs[prev].name, c.name))
				}
				p.owner[other] = i
			}
			return nil
		})
		if walkErr != nil {
			return nil, aicrerrors.PropagateOrWrap(walkErr, aicrerrors.ErrCodeInvalidRequest,
				fmt.Sprintf("failed to scan catalog %q", c.name))
		}
	}
	return validatorCatalogs, nil
}

// catalogDocKind says how LoadMetadataStoreFor treats a catalog file: the node
// kind it can define, or "" when the store loads it as something else. The
// rules and their order mirror the store's walk (metadata_store.go), because a
// composition has to agree with the store about which files are nodes. Notably
// an overlay is any RecipeMetadata document at any path, not only one under
// overlays/, and any base.yaml whose path contains "overlays/" is the root of
// resolution, so a document outside overlays/ can shadow a built-in overlay or
// replace the base just as one inside it can.
func catalogDocKind(path string) string {
	filename := filepath.Base(path)
	switch {
	case path == artifactBindingsPath || path == artifactInventoryPath:
		return ""
	case strings.Contains(path, "checks/"):
		return ""
	case strings.HasPrefix(path, "mixins/"):
		if strings.HasSuffix(filename, ".yaml") {
			return nodeKindMixin
		}
		return ""
	case strings.Contains(path, "components/"):
		return ""
	case !strings.HasSuffix(filename, ".yaml"):
		return ""
	case filename == "data-v1.yaml" || filename == registryFileName:
		return ""
	case filename == "base.yaml" && strings.Contains(path, "overlays/"):
		return nodeKindBase
	default:
		return nodeKindOverlay
	}
}

// nodeDoc is the part of an overlay, base or mixin document the composition
// reads: its identity and its edges.
type nodeDoc struct {
	Kind       string `yaml:"kind"`
	APIVersion string `yaml:"apiVersion"`
	Metadata   struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec struct {
		Base   string   `yaml:"base"`
		Mixins []string `yaml:"mixins"`
	} `yaml:"spec"`
}

// nodeRefsDoc is the part of a node document that names catalog files. It is
// parsed apart from nodeDoc so a malformed componentRef cannot hide the node's
// identity from the collision checks; the metadata store reports it instead.
type nodeRefsDoc struct {
	Spec struct {
		ComponentRefs []nodeFileRef `yaml:"componentRefs"`
	} `yaml:"spec"`
}

// nodeFileRef is the part of a componentRef that names catalog files by path.
type nodeFileRef struct {
	ValuesFile       string   `yaml:"valuesFile"`
	ManifestFiles    []string `yaml:"manifestFiles"`
	PreManifestFiles []string `yaml:"preManifestFiles"`
}

// files returns the catalog paths the componentRef names, cleaned.
func (r *nodeFileRef) files() []string {
	var out []string
	add := func(ref string) {
		if ref != "" {
			out = append(out, cleanCatalogPath(ref))
		}
	}
	add(r.ValuesFile)
	for _, f := range r.ManifestFiles {
		add(f)
	}
	for _, f := range r.PreManifestFiles {
		add(f)
	}
	return out
}

// isNodeOf reports whether the document is a node of the given kind: a
// RecipeMixin for a mixin, a supported RecipeMetadata for an overlay or base.
// A document that is neither is left for the metadata store to report with its
// path, so the composition never fails on something the store would skip.
func (d *nodeDoc) isNodeOf(kind, path string) bool {
	if kind == nodeKindMixin {
		return d.Kind == RecipeMixinKind
	}
	hdr := RecipeMetadataHeader{Kind: d.Kind, APIVersion: d.APIVersion}
	isMetadata, _, err := classifyRecipeMetadataCatalogHeader(&hdr, path)
	return err == nil && isMetadata
}

// checkNodeNames validates the overlay, base and mixin nodes of the
// composition:
//
//   - two catalogs may not define an overlay, or a mixin, under the same
//     metadata.name, wherever the files sit, because resolution looks nodes up
//     by name and one would silently shadow the other
//   - two catalogs may not both supply the base, because the store keeps one
//     and the later file would silently replace the other
//   - every spec.base and spec.mixins edge must reach a node some catalog
//     defines; a dangling edge names the missing node and the catalog and file
//     that referenced it, which is how a partner overlay that extends an
//     nvidia overlay fails when nvidia is left out
//   - an overlay that extends the base (spec.base empty or "base") needs a
//     base to exist, so a composition without nvidia fails here, naming the
//     overlay, rather than later with a bare "base.yaml not found"
func (p *ComposedDataProvider) checkNodeNames(ctx context.Context) (bool, error) {
	type nodeKey struct{ kind, name string }
	type nodeOwner struct {
		catalog int
		path    string
	}
	type edge struct {
		catalog    int
		path       string
		targetKind string // nodeKindOverlay or nodeKindMixin
		target     string
	}

	paths := make([]string, 0, len(p.owner))
	for path := range p.owner {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	seen := make(map[nodeKey]nodeOwner)
	var (
		base     *nodeOwner
		rootRefs []nodeOwner
		edges    []edge
		nodeRefs []string
	)
	for _, path := range paths {
		kind := catalogDocKind(path)
		if kind == "" {
			continue
		}
		idx := p.owner[path]
		data, err := p.catalogs[idx].provider.ReadFile(ctx, path)
		if err != nil {
			return false, aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInvalidRequest,
				fmt.Sprintf("failed to read %s from catalog %q", path, p.catalogs[idx].name))
		}
		var doc nodeDoc
		// A file that does not parse is reported by the metadata store with
		// its path; this check only looks at identities and edges.
		if yaml.Unmarshal(data, &doc) != nil || !doc.isNodeOf(kind, path) {
			continue
		}

		var refsDoc nodeRefsDoc
		if yaml.Unmarshal(data, &refsDoc) == nil {
			for j := range refsDoc.Spec.ComponentRefs {
				nodeRefs = append(nodeRefs, refsDoc.Spec.ComponentRefs[j].files()...)
			}
		}

		if kind == nodeKindBase {
			// The store keeps one base and a later file silently replaces it,
			// so a second base fails even when one catalog ships both.
			if base != nil {
				return false, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
					fmt.Sprintf("catalog collision: the base recipe is provided by both catalog %q (%s) and catalog %q (%s); "+
						"a composition has exactly one base",
						p.catalogs[base.catalog].name, base.path, p.catalogs[idx].name, path))
			}
			base = &nodeOwner{catalog: idx, path: path}
			continue
		}

		if doc.Metadata.Name == "" {
			continue
		}
		// Overlay names and bases are compared under their current spelling,
		// as the metadata store renames an earlier one before loading it.
		// Otherwise an overlay named with the earlier spelling would pass here
		// and then replace the other catalog's overlay in the store.
		name, base := doc.Metadata.Name, doc.Spec.Base
		if kind == nodeKindOverlay {
			name, _ = CurrentRecipeName(name)
			base, _ = CurrentRecipeName(base)
		}
		// "base" names the root of resolution, where the resolver stops, so an
		// overlay claiming it would be dropped from every recipe it belongs to.
		if kind == nodeKindOverlay && name == baseRecipeName {
			return false, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
				fmt.Sprintf("catalog %q: %s declares the overlay name %q, which is reserved for the base recipe (overlays/base.yaml)",
					p.catalogs[idx].name, path, baseRecipeName))
		}
		key := nodeKey{kind: kind, name: name}
		if prev, dup := seen[key]; dup {
			if prev.catalog != idx {
				return false, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
					fmt.Sprintf("catalog collision: %s %q is defined by both catalog %q (%s) and catalog %q (%s)",
						kind, name, p.catalogs[prev.catalog].name, prev.path, p.catalogs[idx].name, path))
			}
		} else {
			seen[key] = nodeOwner{catalog: idx, path: path}
		}
		if kind != nodeKindOverlay {
			continue
		}
		if base == "" || base == baseRecipeName {
			rootRefs = append(rootRefs, nodeOwner{catalog: idx, path: path})
		} else {
			edges = append(edges, edge{catalog: idx, path: path, targetKind: nodeKindOverlay, target: base})
		}
		for _, mixin := range doc.Spec.Mixins {
			edges = append(edges, edge{catalog: idx, path: path, targetKind: nodeKindMixin, target: mixin})
		}
	}

	for _, e := range edges {
		if _, ok := seen[nodeKey{kind: e.targetKind, name: e.target}]; ok {
			continue
		}
		return false, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
			fmt.Sprintf("catalog %q: %s references %s %q, which no composed catalog defines (composed: %s); "+
				"add the catalog that provides it with --with",
				p.catalogs[e.catalog].name, e.path, e.targetKind, e.target, strings.Join(p.Names(), ", ")))
	}
	if base == nil && len(rootRefs) > 0 {
		ref := rootRefs[0]
		return false, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
			fmt.Sprintf("catalog %q: %s extends the base recipe, which no composed catalog provides (composed: %s); "+
				"add the catalog that supplies overlays/base.yaml, such as nvidia, with --with",
				p.catalogs[ref.catalog].name, ref.path, strings.Join(p.Names(), ", ")))
	}
	return base != nil, p.claimNodeReferences(nodeRefs)
}

// claimNodeReferences makes the files an overlay, base or mixin names by path
// (a componentRef's valuesFile, manifestFiles or preManifestFiles) catalog
// content, whatever their extension or directory, as collectReferencedFiles
// does for the files a registry names. A path two catalogs ship is a
// collision. A path no catalog ships is left for the reader to report.
func (p *ComposedDataProvider) claimNodeReferences(refs []string) error {
	sort.Strings(refs)
	for _, ref := range refs {
		owners, ok := p.unclaimed[ref]
		if !ok {
			continue
		}
		if len(owners) > 1 {
			return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
				fmt.Sprintf("catalog collision: file %q is provided by both catalog %q and catalog %q",
					ref, p.catalogs[owners[0]].name, p.catalogs[owners[1]].name))
		}
		p.owner[ref] = owners[0]
		p.referenced[ref] = true
		delete(p.unclaimed, ref)
	}
	return nil
}

// mergeRegistries unions the components of every catalog and serializes the
// result as the composition's registry.yaml.
func (p *ComposedDataProvider) mergeRegistries() error {
	var components []ComponentConfig
	componentOwner := make(map[string]int)
	type keyClaim struct {
		catalog   int
		component string
	}
	// keyOwner maps each override key (a component name or one of its
	// valueOverrideKeys) to the component that claims it. GetByOverrideKey
	// returns the first match, so a key two catalogs claim would route to
	// whichever catalog sorts first.
	keyOwner := make(map[string]keyClaim)
	names := make([]string, 0, len(p.catalogs))
	for i := range p.catalogs {
		c := p.catalogs[i]
		names = append(names, c.name)
		for j := range c.registry.Components {
			comp := c.registry.Components[j]
			if prev, dup := componentOwner[comp.Name]; dup {
				return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
					fmt.Sprintf("catalog collision: component %q is defined by both catalog %q and catalog %q",
						comp.Name, p.catalogs[prev].name, c.name))
			}
			componentOwner[comp.Name] = i
			for _, key := range append([]string{comp.Name}, comp.ValueOverrideKeys...) {
				prev, claimed := keyOwner[key]
				if claimed && prev.catalog != i {
					return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
						fmt.Sprintf("catalog collision: override key %q is claimed by component %q in catalog %q and component %q in catalog %q",
							key, prev.component, p.catalogs[prev.catalog].name, comp.Name, c.name))
				}
				if !claimed {
					keyOwner[key] = keyClaim{catalog: i, component: comp.Name}
				}
			}
			components = append(components, comp)
		}
	}
	first := p.catalogs[0].registry
	data, err := serializer.MarshalYAMLDeterministic(&ComponentRegistry{
		APIVersion: first.APIVersion,
		Kind:       first.Kind,
		Metadata:   RegistryMetadata{Name: strings.Join(names, "+")},
		Components: components,
	})
	if err != nil {
		return aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInternal, "failed to serialize composed "+registryFileName)
	}
	p.registry = data
	all := make([]int, len(p.catalogs))
	for i := range all {
		all[i] = i
	}
	p.registrySrc = p.sourceOf(all)
	return nil
}

// mergeValidatorCatalogs unions the validators and scale entries of the
// catalogs that ship a validators/catalog.yaml. A composition where none does
// serves none.
func (p *ComposedDataProvider) mergeValidatorCatalogs(ctx context.Context, indexes []int) error {
	if len(indexes) == 0 {
		return nil
	}
	merged := &catalogForMerge{}
	headerFrom := ""
	validatorOwner := make(map[string]int)
	scaleOwner := make(map[string]int)
	for _, idx := range indexes {
		c := p.catalogs[idx]
		data, err := c.provider.ReadFile(ctx, catalogFileName)
		if err != nil {
			return aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInvalidRequest,
				fmt.Sprintf("failed to read %s from catalog %q", catalogFileName, c.name))
		}
		var cat catalogForMerge
		if unmarshalErr := yaml.Unmarshal(data, &cat); unmarshalErr != nil {
			return aicrerrors.Wrap(aicrerrors.ErrCodeInvalidRequest,
				fmt.Sprintf("failed to parse %s from catalog %q", catalogFileName, c.name), unmarshalErr)
		}
		WarnMultiDocumentCatalog(data, fmt.Sprintf("%s from catalog %q", catalogFileName, c.name))
		// The validator loader requires apiVersion and kind only when the
		// document carries metadata, so a catalog without a header is valid.
		// The header comes from the first catalog that has one; a catalog
		// without one contributes its validators only.
		hasHeader := cat.APIVersion != "" || cat.Kind != "" || cat.Metadata != nil
		switch {
		case hasHeader && headerFrom == "":
			merged.APIVersion, merged.Kind, merged.Metadata = cat.APIVersion, cat.Kind, cat.Metadata
			headerFrom = c.name
		case cat.APIVersion != "" && cat.APIVersion != merged.APIVersion:
			slog.Warn("catalog has a different validator catalog API version",
				"catalog", c.name, "version", cat.APIVersion, "expected", merged.APIVersion, "header_from", headerFrom)
		}
		// validatorEntry decodes each name as the loader reads it, a string.
		for _, v := range cat.Validators {
			name := v.name
			if name != "" {
				if prev, dup := validatorOwner[name]; dup {
					return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
						fmt.Sprintf("catalog collision: validator %q is defined by both catalog %q and catalog %q",
							name, p.catalogs[prev].name, c.name))
				}
				validatorOwner[name] = idx
			}
			merged.Validators = append(merged.Validators, v)
		}
		// A scale name that is also a validator name is rejected by the
		// validator catalog loader, which sees the merged document.
		for _, e := range cat.Scale {
			if name := e.name; name != "" {
				if prev, dup := scaleOwner[name]; dup {
					return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
						fmt.Sprintf("catalog collision: scale entry %q is defined by both catalog %q and catalog %q",
							name, p.catalogs[prev].name, c.name))
				}
				scaleOwner[name] = idx
			}
			merged.Scale = append(merged.Scale, e)
		}
	}
	// The merged bytes feed the catalog digest, so the map-valued validators
	// are serialized with sorted keys.
	data, err := serializer.MarshalYAMLDeterministic(merged)
	if err != nil {
		return aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInternal, "failed to serialize composed "+catalogFileName)
	}
	p.validators = data
	p.hasValidators = true
	p.validatorsSrc = p.sourceOf(indexes)
	shipping := make([]string, 0, len(indexes))
	for _, i := range indexes {
		shipping = append(shipping, p.catalogs[i].name)
	}
	p.validatorsFrom = strings.Join(shipping, " + ")
	return nil
}

// sourceOf classifies a merged file by the catalogs that contribute to it.
func (p *ComposedDataProvider) sourceOf(indexes []int) string {
	var hasEmbedded, hasExternal bool
	for _, i := range indexes {
		if p.catalogs[i].embedded {
			hasEmbedded = true
		} else {
			hasExternal = true
		}
	}
	switch {
	case hasEmbedded && hasExternal:
		return sourceMerged
	case hasEmbedded:
		return sourceEmbedded
	default:
		return sourceExternal
	}
}

// ComposesExternalCatalogs reports whether dp is a composition that includes a
// catalog other than the built-in one, or a --data layer over a composition
// or another layer. Capturing a directory for consistent reads does not give
// the bundle a copy of each catalog or an identity for the composition.
func ComposesExternalCatalogs(dp DataProvider) bool {
	switch p := dp.(type) {
	case *ComposedDataProvider:
		for i := range p.catalogs {
			if !p.catalogs[i].embedded {
				return true
			}
		}
	case *LayeredDataProvider:
		switch p.embedded.(type) {
		case *ComposedDataProvider, *LayeredDataProvider:
			return true
		}
	}
	return false
}

// IsComposedCatalog reports whether dp is a composition of catalogs (--with),
// or a --data directory layered over one. Such a catalog has no captured
// identity: the identity a recipe records (metadata.catalog) describes one
// embedded catalog, or one --data directory over it.
func IsComposedCatalog(dp DataProvider) bool {
	switch p := dp.(type) {
	case *ComposedDataProvider:
		return true
	case *LayeredDataProvider:
		return IsComposedCatalog(p.embedded)
	}
	return false
}

// Names returns the declared names of the composed catalogs, sorted.
func (p *ComposedDataProvider) Names() []string {
	names := make([]string, len(p.catalogs))
	for i := range p.catalogs {
		names[i] = p.catalogs[i].name
	}
	return names
}

// CatalogOf returns the declared name of the catalog that owns path, or the
// names of the contributing catalogs joined with " + " for a merged file. It
// returns "" for a path no catalog provides.
func (p *ComposedDataProvider) CatalogOf(path string) string {
	rel := cleanCatalogPath(path)
	switch rel {
	case registryFileName:
		return strings.Join(p.Names(), " + ")
	case catalogFileName:
		return p.validatorsFrom
	}
	if i, err := p.ownerOf(rel); err == nil {
		return p.catalogs[i].name
	}
	return ""
}

// ownerOf returns the catalog that serves rel: the owner recorded at
// construction, or the one catalog shipping a file nothing named then. A file
// several catalogs ship is a collision, reported when it is first asked for.
func (p *ComposedDataProvider) ownerOf(rel string) (int, error) {
	if i, ok := p.owner[rel]; ok {
		return i, nil
	}
	switch owners := p.unclaimed[rel]; len(owners) {
	case 0:
		return 0, &fs.PathError{Op: "open", Path: rel, Err: fs.ErrNotExist}
	case 1:
		return owners[0], nil
	default:
		return 0, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
			fmt.Sprintf("catalog collision: file %q is provided by both catalog %q and catalog %q",
				rel, p.catalogs[owners[0]].name, p.catalogs[owners[1]].name))
	}
}

// ReadFile reads path from the catalog that owns it. registry.yaml and
// validators/catalog.yaml are the merged documents.
func (p *ComposedDataProvider) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, aicrerrors.Wrap(aicrerrors.ErrCodeTimeout, fmt.Sprintf("context canceled before reading %q", path), err)
	}
	rel := cleanCatalogPath(path)
	switch rel {
	case registryFileName:
		// The merged documents are copied so a caller that edits the bytes
		// cannot change what the next reader sees.
		return bytes.Clone(p.registry), nil
	case catalogFileName:
		if !p.hasValidators {
			return nil, &fs.PathError{Op: "open", Path: rel, Err: fs.ErrNotExist}
		}
		return bytes.Clone(p.validators), nil
	}
	i, err := p.ownerOf(rel)
	if err != nil {
		return nil, err
	}
	slog.Debug("reading file from composed provider", "path", rel, "catalog", p.catalogs[i].name)
	return p.catalogs[i].provider.ReadFile(ctx, rel)
}

// WalkDir walks the union of the catalogs. Each file is visited once and each
// directory is visited once, from the first catalog (by declared name) that
// has it. A callback that returns fs.SkipDir for a directory skips that
// directory in every catalog.
func (p *ComposedDataProvider) WalkDir(ctx context.Context, root string, fn fs.WalkDirFunc) error {
	if err := ctx.Err(); err != nil {
		return aicrerrors.Wrap(aicrerrors.ErrCodeTimeout, fmt.Sprintf("context canceled before walking %q", root), err)
	}
	seen := make(map[string]bool)
	var skipped []string
	// A root one catalog lacks is that catalog's absence, not the walk's: the
	// others are still walked, and the missing root is reported only when no
	// catalog has it.
	cleanRoot := cleanCatalogPath(root)
	var rootMissing error
	rootFound := false
	// fs.SkipAll ends the whole walk, not just one catalog's. Each child walk
	// consumes the sentinel and returns nil, so it is recorded here and every
	// later callback and catalog is cut short.
	stopped := false
	for i := range p.catalogs {
		err := p.catalogs[i].provider.WalkDir(ctx, root, func(path string, d fs.DirEntry, err error) error {
			if stopped {
				return fs.SkipAll
			}
			if err != nil && cleanCatalogPath(path) == cleanRoot && stderrors.Is(err, fs.ErrNotExist) {
				rootMissing = err
				return nil
			}
			if err == nil && cleanCatalogPath(path) == cleanRoot {
				rootFound = true
			}
			if err != nil {
				fnErr := fn(path, d, err)
				if stderrors.Is(fnErr, fs.SkipAll) {
					stopped = true
				}
				return fnErr
			}
			if composedUnderSkipped(skipped, path) {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if !d.IsDir() && !p.servesFile(path) {
				return nil
			}
			if seen[path] {
				return nil
			}
			seen[path] = true
			fnErr := fn(path, d, nil)
			switch {
			case stderrors.Is(fnErr, fs.SkipAll):
				stopped = true
			case d.IsDir() && stderrors.Is(fnErr, fs.SkipDir):
				skipped = append(skipped, path)
			}
			return fnErr
		})
		if err != nil {
			return err
		}
		if stopped {
			return nil
		}
	}
	if !rootFound {
		// A directory catalog skips a root it lacks without a callback, so
		// the absence is reported here when no catalog has the root.
		if rootMissing == nil {
			rootMissing = &fs.PathError{Op: "lstat", Path: root, Err: fs.ErrNotExist}
		}
		fnErr := fn(root, nil, rootMissing)
		if fnErr != nil && !stderrors.Is(fnErr, fs.SkipDir) && !stderrors.Is(fnErr, fs.SkipAll) {
			return fnErr
		}
	}
	return nil
}

// servesFile reports whether the composition serves path: the two merged
// documents and catalog content. Other files, such as a README.md, are
// neither read nor walked.
func (p *ComposedDataProvider) servesFile(path string) bool {
	rel := filepath.ToSlash(path)
	return rel == registryFileName || rel == catalogFileName || p.carriesContent(rel)
}

func composedUnderSkipped(skipped []string, path string) bool {
	for _, s := range skipped {
		if path == s || strings.HasPrefix(path, s+"/") {
			return true
		}
	}
	return false
}

// Source reports "embedded" for files the built-in catalog provides and
// "external" for files any other catalog provides, the two values the rest of
// the package acts on. A merged file reports the merged value. Use CatalogOf
// for the declared catalog name.
func (p *ComposedDataProvider) Source(path string) string {
	rel := cleanCatalogPath(path)
	switch rel {
	case registryFileName:
		return p.registrySrc
	case catalogFileName:
		if p.hasValidators {
			return p.validatorsSrc
		}
	}
	if i, err := p.ownerOf(rel); err == nil && !p.catalogs[i].embedded {
		return sourceExternal
	}
	if len(p.unclaimed[rel]) > 1 {
		// Shipped by several catalogs; never report it as built in.
		return sourceExternal
	}
	return sourceEmbedded
}

// Close closes every composed provider that holds resources, such as a
// materialized OCI catalog.
func (p *ComposedDataProvider) Close() error {
	var errs []error
	for i := range p.catalogs {
		if closer, ok := p.catalogs[i].provider.(io.Closer); ok {
			if err := closer.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return stderrors.Join(errs...)
}
