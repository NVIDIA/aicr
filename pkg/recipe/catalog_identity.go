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
	"embed"
	stderrors "errors"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"aicr.run/pkg/artifact"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/digestform"
	"aicr.run/pkg/errors"
)

// Catalog modes recorded in CatalogIdentity.Mode: the embedded catalog alone,
// an external directory layered on the embedded catalog, or an external
// directory used without the embedded catalog.
const (
	CatalogModeEmbedded   = "embedded"
	CatalogModeLayered    = "layered"
	CatalogModeStandalone = "standalone"
)

// CatalogIdentity identifies the catalog a recipe was resolved from.
//
// Digest is ADR-031's baseCatalogDigest (see catalogDigest). It covers every
// regular file in the catalog, including files no recipe references, except
// artifact inventory and bindings documents that no other catalog file uses
// as data.
type CatalogIdentity struct {
	Mode   string `json:"mode" yaml:"mode"`
	Digest string `json:"digest" yaml:"digest"`
}

// Clone returns an independent copy, or nil for a nil identity.
func (c *CatalogIdentity) Clone() *CatalogIdentity {
	if c == nil {
		return nil
	}
	out := *c
	return &out
}

// validate checks a recorded identity: a known mode, a sha256 digest, and,
// when the recipe carries artifact provenance, the same digest as its
// baseCatalogDigest. A nil identity is valid. It checks the record's shape,
// not that it describes the catalog in use.
func (c *CatalogIdentity) validate(artifacts *artifact.Provenance) error {
	if c == nil {
		return nil
	}
	switch c.Mode {
	case CatalogModeEmbedded, CatalogModeLayered, CatalogModeStandalone:
	default:
		return errors.New(errors.ErrCodeInvalidRequest, "metadata.catalog.mode "+strconv.Quote(c.Mode)+
			" is not one of "+CatalogModeEmbedded+", "+CatalogModeLayered+" or "+CatalogModeStandalone)
	}
	if !digestform.IsSHA256(c.Digest) {
		return errors.New(errors.ErrCodeInvalidRequest, "metadata.catalog.digest "+strconv.Quote(c.Digest)+" is not a sha256 digest")
	}
	if artifacts != nil && artifacts.BaseCatalogDigest != c.Digest {
		return errors.New(errors.ErrCodeInvalidRequest,
			"metadata.catalog.digest does not match metadata.artifacts.baseCatalogDigest")
	}
	return nil
}

// CatalogIdentityStatus is how the catalog identity a recipe records compares
// with the catalog a provider serves: the provider cannot identify its catalog
// (unverified), the recipe records no identity (unrecorded), the two are equal
// (matched), both are embedded catalogs with different digests, as after an
// aicr upgrade (revised), or they differ in any other way (mismatched).
type CatalogIdentityStatus int

const (
	CatalogIdentityUnverified CatalogIdentityStatus = iota
	CatalogIdentityUnrecorded
	CatalogIdentityMatched
	CatalogIdentityRevised
	CatalogIdentityMismatched
)

// CatalogIdentityComparison is the result of CompareCatalogIdentity. Recorded
// is nil when the recipe records no identity, and Selected is nil when the
// provider cannot identify its catalog.
type CatalogIdentityComparison struct {
	Status   CatalogIdentityStatus
	Recorded *CatalogIdentity
	Selected *CatalogIdentity
}

// CompareCatalogIdentity compares the identity r records in metadata.catalog
// with the catalog provider serves. It reports the difference and leaves the
// decision to the caller.
func (r *RecipeResult) CompareCatalogIdentity(provider DataProvider) (CatalogIdentityComparison, error) {
	var out CatalogIdentityComparison
	if r == nil {
		return out, nil
	}
	out.Recorded = r.Metadata.Catalog.Clone()
	identified, ok := provider.(catalogIdentifier)
	if !ok {
		return out, nil
	}
	selected, err := identified.CatalogIdentity()
	if err != nil {
		return out, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to identify recipe catalog")
	}
	if selected == nil {
		return out, nil
	}
	out.Selected = selected
	switch {
	case out.Recorded == nil:
		out.Status = CatalogIdentityUnrecorded
	case *out.Recorded == *selected:
		out.Status = CatalogIdentityMatched
	case out.Recorded.Mode == CatalogModeEmbedded && selected.Mode == CatalogModeEmbedded:
		out.Status = CatalogIdentityRevised
	default:
		out.Status = CatalogIdentityMismatched
	}
	return out, nil
}

// IdentifyCatalog returns the identity of the catalog dp serves, the one a
// recipe resolved from it records in metadata.catalog. It is nil when dp
// cannot identify its catalog, as for a --data directory that was not
// captured.
func IdentifyCatalog(dp DataProvider) (*CatalogIdentity, error) {
	identified, ok := dp.(catalogIdentifier)
	if !ok {
		return nil, nil //nolint:nilnil // nil, nil is the documented "cannot identify" result
	}
	identity, err := identified.CatalogIdentity()
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to identify recipe catalog")
	}
	return identity, nil
}

// catalogIdentifier is implemented by providers whose catalog bytes are fixed
// for their lifetime, so an identity computed once describes every read.
type catalogIdentifier interface {
	CatalogIdentity() (*CatalogIdentity, error)
}

// computeCatalogIdentity derives the identity from captured layers. files is
// the merged view consumers read; it decides which artifact documents count
// as catalog data.
func computeCatalogIdentity(embedded, external, files map[string][]byte) (*CatalogIdentity, error) {
	digest, err := catalogDigest(embedded, external, artifactExcludedFiles(files))
	if err != nil {
		return nil, err
	}
	return &CatalogIdentity{Mode: catalogMode(embedded, external), Digest: digest}, nil
}

// catalogDigest is ADR-031's baseCatalogDigest: a digest of the embedded file
// list's digest and the external file list, each without the excluded paths.
// Recipe catalog identity and artifact provenance both use it.
func catalogDigest(embedded, external map[string][]byte, excluded map[string]bool) (string, error) {
	embeddedDigest, err := canonicalArtifactDigest(artifactFileList(embedded, excluded))
	if err != nil {
		return "", err
	}
	return canonicalArtifactDigest(map[string]any{"embedded": embeddedDigest, "external": artifactFileList(external, excluded)})
}

func catalogMode(embedded, external map[string][]byte) string {
	switch {
	case len(external) == 0:
		return CatalogModeEmbedded
	case len(embedded) == 0:
		return CatalogModeStandalone
	default:
		return CatalogModeLayered
	}
}

// embeddedIdentity caches the identity of one embedded filesystem and prefix.
// Embedded bytes cannot change within a process, so the first result holds for
// every provider over them, unless it timed out: the next caller computes it
// again.
type embeddedIdentity struct {
	mu       sync.Mutex
	done     bool
	identity *CatalogIdentity
	err      error
}

type embeddedIdentityKey struct {
	fs     embed.FS
	prefix string
}

// embeddedIdentities maps an embeddedIdentityKey to its *embeddedIdentity. It is
// process-wide because every Client builds its own EmbeddedDataProvider, and
// hashing the whole embedded catalog per provider is costly.
var embeddedIdentities sync.Map

// embeddedLayer is an embedded catalog captured once per process for every
// CatalogSnapshot layered on it. files is never modified after capture.
// references lists, per file, the artifact document paths it uses as data.
type embeddedLayer struct {
	mu         sync.Mutex
	done       bool
	files      map[string][]byte
	references map[string][]string
}

// embeddedLayers maps an embeddedIdentityKey to its *embeddedLayer. Each Client
// over a --data catalog captures a snapshot, and re-reading and re-parsing the
// whole embedded catalog per Client is costly.
var embeddedLayers sync.Map

// capturedLayer returns the embedded catalog's files and, per file, the
// artifact document paths it references. A failed capture is not cached.
func (p *EmbeddedDataProvider) capturedLayer(ctx context.Context) (map[string][]byte, map[string][]string, error) {
	entry, _ := embeddedLayers.LoadOrStore(embeddedIdentityKey{fs: p.fs, prefix: p.prefix}, &embeddedLayer{})
	layer := entry.(*embeddedLayer) //nolint:forcetypeassert,errcheck // embeddedLayers holds only *embeddedLayer
	layer.mu.Lock()
	defer layer.mu.Unlock()
	if !layer.done {
		files, err := captureArtifactFiles(ctx, p, nil)
		if err != nil {
			return nil, nil, err
		}
		references := map[string][]string{}
		for name, data := range files {
			if name == artifactBindingsPath || name == artifactInventoryPath {
				continue
			}
			candidates := map[string]bool{artifactBindingsPath: true, artifactInventoryPath: true}
			removeArtifactReferences(candidates, data)
			for _, candidate := range []string{artifactBindingsPath, artifactInventoryPath} {
				if !candidates[candidate] {
					references[name] = append(references[name], candidate)
				}
			}
		}
		layer.files, layer.references, layer.done = files, references, true
	}
	return layer.files, layer.references, nil
}

// snapshotExcludedFiles is artifactExcludedFiles(files) for a snapshot: files
// still carrying their embedded bytes (no origin recorded) use the embedded
// layer's precomputed references instead of being parsed again.
func snapshotExcludedFiles(files map[string][]byte, origins map[string]string, embeddedReferences map[string][]string) map[string]bool {
	excluded := map[string]bool{artifactBindingsPath: true, artifactInventoryPath: true}
	for name, data := range files {
		if name == artifactBindingsPath || name == artifactInventoryPath {
			continue
		}
		if _, layered := origins[name]; !layered && embeddedReferences != nil {
			for _, reference := range embeddedReferences[name] {
				delete(excluded, reference)
			}
			continue
		}
		removeArtifactReferences(excluded, data)
	}
	return excluded
}

// CatalogIdentity returns the identity of the embedded catalog, computed under
// its own bounded context.
func (p *EmbeddedDataProvider) CatalogIdentity() (*CatalogIdentity, error) {
	entry, _ := embeddedIdentities.LoadOrStore(embeddedIdentityKey{fs: p.fs, prefix: p.prefix}, &embeddedIdentity{})
	cached := entry.(*embeddedIdentity) //nolint:forcetypeassert,errcheck // embeddedIdentities holds only *embeddedIdentity
	cached.mu.Lock()
	defer cached.mu.Unlock()
	if !cached.done {
		identity, err := p.computeIdentity()
		if err != nil && isTransientLoadError(err) {
			return nil, err
		}
		cached.identity, cached.err, cached.done = identity, err, true
	}
	return cached.identity.Clone(), cached.err
}

// embeddedIdentityTimeout bounds one embedded identity computation.
var embeddedIdentityTimeout = defaults.FileReadTimeout

func (p *EmbeddedDataProvider) computeIdentity() (*CatalogIdentity, error) {
	ctx, cancel := context.WithTimeout(context.Background(), embeddedIdentityTimeout)
	defer cancel()
	files, err := captureArtifactFiles(ctx, p, nil)
	if err != nil {
		return nil, err
	}
	return computeCatalogIdentity(files, map[string][]byte{}, files)
}

// CatalogIdentity returns the identity of the catalog the artifact inventory
// was composed over, before any binding was applied.
func (p *ArtifactProvider) CatalogIdentity() (*CatalogIdentity, error) { //nolint:unparam // catalogIdentifier: the embedded provider's identity can fail
	return &CatalogIdentity{Mode: catalogMode(p.embedded, p.external), Digest: p.provenance.BaseCatalogDigest}, nil
}

// CatalogSnapshot serves a layered or standalone catalog from bytes captured
// once, so every read during its lifetime sees the catalog its identity
// describes. Edits to the external directory after capture are not seen.
type CatalogSnapshot struct {
	files    map[string][]byte
	origins  map[string]string
	embedded map[string][]byte
	external map[string][]byte
	execBits map[string]fs.FileMode
	identity *CatalogIdentity
}

// catalogCaptureTimeout bounds one NewCatalogSnapshot capture.
var catalogCaptureTimeout = defaults.FileReadTimeout

// errorReasonKey is the structured-error context key naming a refusal reason.
const errorReasonKey = "reason"

// catalogNotCapturedReason marks a capture refused for what the external
// directory holds, as opposed to a directory that changed after it was opened
// or a caller's context that ended.
const catalogNotCapturedReason = "catalog-not-captured"

// IsCatalogNotCaptured reports whether err is NewCatalogSnapshot refusing the
// external directory for its contents: more files or bytes than the artifact
// catalog limits allow, a file that is not a regular file, a file it is not
// permitted to read, or more than it can read within catalogCaptureTimeout,
// and an external-only catalog on a case-insensitive filesystem (see
// IsCatalogCaseInsensitive). Any other read error is not a refusal. Such a
// directory still loads through its LayeredDataProvider. That fallback is
// deprecated for removal in v2.0.0, except for a refusal that is also
// IsCatalogCaseInsensitive.
func IsCatalogNotCaptured(err error) bool {
	var structured *errors.StructuredError
	return stderrors.As(err, &structured) && structured.Context[errorReasonKey] == catalogNotCapturedReason
}

// IsCatalogCaseInsensitive reports whether err is NewCatalogSnapshot declining
// a catalog on a case-insensitive filesystem: an external-only catalog, or a
// layered one holding a differently cased artifacts/inventory.yaml. Such a
// catalog is also IsCatalogNotCaptured; it is not deprecated.
func IsCatalogCaseInsensitive(err error) bool {
	var structured *errors.StructuredError
	return stderrors.As(err, &structured) && structured.Context["caseInsensitive"] == true
}

// refusedForContents reports whether a capture failed for what the directory
// holds: an artifact catalog limit or a non-regular file (reason
// artifact-invalid), a file or directory it may not read, or more than it can
// read before its own budget, ctx, expires. Any other failure, such as the
// directory disappearing, is not a reason to load it uncaptured.
func refusedForContents(ctx context.Context, err error) bool {
	if stderrors.Is(ctx.Err(), context.DeadlineExceeded) || stderrors.Is(err, fs.ErrPermission) {
		return true
	}
	var structured *errors.StructuredError
	for target := err; stderrors.As(target, &structured); target = structured.Cause {
		if structured.Context[errorReasonKey] == "artifact-invalid" {
			return true
		}
	}
	return false
}

// NewCatalogSnapshot captures the catalog behind a layered provider: the
// embedded layer unless the provider is external-only, and the external
// directory. The capture is bounded by the artifact catalog limits; a
// directory refused for its contents reports IsCatalogNotCaptured.
//
// It is for catalogs without an active artifact inventory, which
// ComposeArtifacts captures instead. The captured files are checked again,
// because the directory can change after the provider was built: the capture
// must hold the external registry.yaml and no artifact inventory.
func NewCatalogSnapshot(parent context.Context, layered *LayeredDataProvider) (*CatalogSnapshot, error) {
	ctx, cancel := context.WithTimeout(parent, catalogCaptureTimeout)
	defer cancel()
	if parentErr := parent.Err(); parentErr != nil {
		return nil, errors.WrapCtxErr(parentErr, errors.ErrCodeTimeout, "capture recipe catalog")
	}
	caseInsensitive, probeErr := probeCatalogDirectory(ctx, layered)
	if probeErr != nil {
		return nil, captureFailure(parent, ctx, probeErr)
	}
	modes := map[string]fs.FileMode{}
	embedded := map[string][]byte{}
	var embeddedReferences map[string][]string
	var external map[string][]byte
	var err error
	if !layered.externalOnly {
		base, ok := layered.embedded.(*EmbeddedDataProvider)
		if !ok {
			// A composition is not the embedded layer; capturing it as one
			// would record partner catalogs as built in.
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				"a catalog composed with --with cannot be captured: its base layer is not the built-in catalog")
		}
		embedded, embeddedReferences, err = base.capturedLayer(ctx)
	}
	if err == nil {
		external, err = captureExternalLayer(ctx, layered, modes)
	}
	if err != nil {
		return nil, captureFailure(parent, ctx, err)
	}
	afterCatalogCapture()
	// On a case-insensitive filesystem LayeredDataProvider read registry.yaml
	// from disk, so a differently cased name resolved; merge it the same way.
	// The identity and the bundle's data/ copy keep the captured spelling.
	registryPath, err := capturedRegistryPath(external, caseInsensitive)
	if err != nil {
		return nil, err
	}
	mergeInput := external
	if registryPath != registryFileName {
		mergeInput = maps.Clone(external)
		mergeInput[registryFileName] = external[registryPath]
		delete(mergeInput, registryPath)
	}
	if _, ok := external[artifactInventoryPath]; ok {
		return nil, errors.New(errors.ErrCodeConflict,
			"external catalog gained "+artifactInventoryPath+" after the catalog was opened; run the command again")
	}
	// The filesystem resolves a differently cased inventory path as the
	// inventory, so the activation check would have found one present at
	// startup. One seen here appeared after that check; a reload would
	// activate it. Load such a catalog uncaptured.
	if caseInsensitive {
		if _, found := foldedName(external, artifactInventoryPath); found {
			return nil, caseInsensitiveRefusal("external catalog on a case-insensitive filesystem holds a differently cased " +
				artifactInventoryPath + " and is not captured")
		}
	}
	origins := map[string]string{}
	files, err := mergeCapturedCatalog(embedded, mergeInput, origins)
	if err != nil {
		return nil, err
	}
	digest, err := catalogDigest(embedded, external, snapshotExcludedFiles(files, origins, embeddedReferences))
	if err != nil {
		return nil, err
	}
	// The capture is complete only if it finished within both deadlines.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, captureFailure(parent, ctx, errors.WrapCtxErr(ctxErr, errors.ErrCodeTimeout, "capture recipe catalog"))
	}
	identity := &CatalogIdentity{Mode: catalogMode(embedded, external), Digest: digest}
	execBits := map[string]fs.FileMode{}
	for name, mode := range modes {
		if bits := mode.Perm() & 0o111; bits != 0 {
			execBits[name] = bits
		}
	}
	return &CatalogSnapshot{files: files, origins: origins, embedded: embedded, external: external, execBits: execBits, identity: identity}, nil
}

// caseInsensitiveRefusal declines a catalog whose name resolution on a
// case-insensitive filesystem a snapshot cannot reproduce. It is both
// IsCatalogNotCaptured and IsCatalogCaseInsensitive.
func caseInsensitiveRefusal(message string) error {
	return errors.NewWithContext(errors.ErrCodeInvalidRequest, message,
		map[string]any{errorReasonKey: catalogNotCapturedReason, "caseInsensitive": true})
}

// An external-only directory may resolve a reference using a different
// spelling on disk. In-memory lookups cannot preserve that behavior.
func probeCatalogDirectory(ctx context.Context, layered *LayeredDataProvider) (bool, error) {
	dir := layered.externalDir
	probe := caseInsensitiveDirectory
	caseInsensitive, err := awaitExternal(ctx, func() (bool, error) {
		return probe(dir), nil
	}, func(err error) error {
		return externalCheckEnded(err, dir)
	})
	if err != nil {
		return false, err
	}
	if layered.externalOnly && caseInsensitive {
		return false, caseInsensitiveRefusal("external-only catalog on a case-insensitive filesystem is not captured")
	}
	return caseInsensitive, nil
}

// captureFailure classifies a failed or late capture: the caller's context
// ending reports CANCELED or TIMEOUT, and a refusal for the directory's
// contents, including the capture's own budget expiring, is marked
// IsCatalogNotCaptured.
func captureFailure(parent, ctx context.Context, err error) error {
	if parentErr := parent.Err(); parentErr != nil {
		return errors.WrapCtxErr(parentErr, errors.ErrCodeTimeout, "capture recipe catalog")
	}
	if !refusedForContents(ctx, err) {
		return err
	}
	return errors.WrapWithContext(errors.ErrCodeInvalidRequest, "external catalog cannot be captured", err,
		map[string]any{errorReasonKey: catalogNotCapturedReason})
}

// afterCatalogCapture runs once a capture's reads succeed. Tests replace it to
// end a context during post-read processing.
var afterCatalogCapture = func() {}

// caseInsensitiveDirectory reports whether dir resolves names regardless of
// case, by looking up its registry.yaml with the case swapped.
var caseInsensitiveDirectory = func(dir string) bool {
	original, originalErr := os.Lstat(filepath.Join(dir, registryFileName))
	variant, variantErr := os.Lstat(filepath.Join(dir, swapCase(registryFileName)))
	return originalErr == nil && variantErr == nil && os.SameFile(original, variant)
}

// SetCaseInsensitiveDirectoryForTesting replaces the probe NewCatalogSnapshot
// uses to detect a case-insensitive --data directory and returns a function
// that restores it. Tests use it so capture behaves the same on every host
// filesystem.
func SetCaseInsensitiveDirectoryForTesting(probe func(dir string) bool) (restore func()) {
	saved := caseInsensitiveDirectory
	caseInsensitiveDirectory = probe
	return func() { caseInsensitiveDirectory = saved }
}

func swapCase(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsUpper(r) {
			return unicode.ToLower(r)
		}
		return unicode.ToUpper(r)
	}, name)
}

// capturedRegistryPath resolves the required file without renaming the raw
// directory entries used for walking, bundling and catalog identity.
func capturedRegistryPath(files map[string][]byte, insensitive bool) (string, error) {
	if _, ok := files[registryFileName]; ok {
		return registryFileName, nil
	}
	if insensitive {
		if actual, found := foldedName(files, registryFileName); found {
			return actual, nil
		}
	}
	return "", errors.New(errors.ErrCodeInvalidRequest,
		"external catalog has no "+registryFileName+" at capture; it was removed after the catalog was opened")
}

// foldedName returns the one key of files equal to name ignoring case.
func foldedName(files map[string][]byte, name string) (string, bool) {
	match, found := "", false
	for candidate := range files {
		if strings.EqualFold(candidate, name) {
			if found {
				return "", false
			}
			match, found = candidate, true
		}
	}
	return match, found
}

// ReadFile returns a copy of a captured file.
func (s *CatalogSnapshot) ReadFile(ctx context.Context, name string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, errors.WrapCtxErr(err, errors.ErrCodeTimeout, "read captured catalog")
	}
	clean := path.Clean(filepath.ToSlash(name))
	data, ok := s.files[clean]
	if !ok {
		if current, renamed := renamedCatalogFile(name); renamed {
			data, ok = s.files[current]
		}
	}
	// Capture lists a site file under overlays/ that is named for the
	// earlier accelerator value under its current path. A reference that
	// still uses the path the site gave it reads the same file.
	if !ok {
		if current, renamed := currentOverlayPath(clean); renamed {
			data, ok = s.files[current]
		}
	}
	if !ok {
		missing := &fs.PathError{Op: "read", Path: name, Err: fs.ErrNotExist}
		if len(s.embedded) == 0 {
			// Matches LayeredDataProvider in external-only mode.
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "failed to read external catalog file "+name, missing)
		}
		return nil, missing
	}
	return bytes.Clone(data), nil
}

// WalkDir walks the captured files.
func (s *CatalogSnapshot) WalkDir(ctx context.Context, root string, fn fs.WalkDirFunc) error {
	return walkCapturedFiles(ctx, s.files, root, fn)
}

// Source reports where a captured file came from, as LayeredDataProvider.Source does.
func (s *CatalogSnapshot) Source(name string) string {
	clean := path.Clean(filepath.ToSlash(name))
	if source, ok := s.origins[clean]; ok {
		return source
	}
	// A file the site still ships under the path it had before the
	// accelerator rename is listed under its current path, and is read by
	// either. Its origin follows the same alias.
	if current, renamed := currentCatalogPath(clean); renamed {
		if source, ok := s.origins[current]; ok {
			return source
		}
	}
	return sourceEmbedded
}

// CatalogIdentity returns the identity computed at capture.
func (s *CatalogSnapshot) CatalogIdentity() (*CatalogIdentity, error) {
	return s.identity.Clone(), nil
}

// ExternalFiles returns the sorted paths captured from the external directory.
func (s *CatalogSnapshot) ExternalFiles() []string {
	names := make([]string, 0, len(s.external))
	for name := range s.external {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// ReadExternalFile returns a copy of the unmerged captured bytes of an
// external file.
func (s *CatalogSnapshot) ReadExternalFile(ctx context.Context, name string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, errors.WrapCtxErr(err, errors.ErrCodeTimeout, "read captured external file")
	}
	data, ok := s.external[path.Clean(filepath.ToSlash(name))]
	if !ok {
		return nil, errors.New(errors.ErrCodeNotFound, "external data file "+name+" not found")
	}
	return bytes.Clone(data), nil
}

// ExternalFileExecBits returns the execute bits an external file had when it
// was captured.
func (s *CatalogSnapshot) ExternalFileExecBits(name string) fs.FileMode {
	return s.execBits[path.Clean(filepath.ToSlash(name))]
}
