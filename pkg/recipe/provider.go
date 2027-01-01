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
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/deprecation"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/fileformat"
	"aicr.run/pkg/yamlalias"
	"gopkg.in/yaml.v3"
)

// readExternalFile streams a file under baseDir through io.LimitReader
// against maxBytes. Callers pass the configured per-provider limit
// (LayeredProviderConfig.MaxFileSize) so a smaller-than-default cap
// still applies under TOCTOU swaps.
//
// Path handling is defense-in-depth:
//
//   - filepath.IsLocal(relPath) rejects absolute paths, parent-directory
//     refs (..), and (on Windows) reserved device names. It also acts
//     as a path-injection sanitizer for static analysis, so callers can
//     pass relPath values derived from external data without tripping
//     go/path-injection. The check sits in openExternalFile, beside the
//     opens it guards: CodeQL does not carry a guard made here into the
//     closure the read runs in.
//   - When allowSymlinks is false (the default), os.OpenRoot confines
//     all opens to baseDir at the syscall level. If a regular file gets
//     swapped to a symlink between walk-time validation and the read,
//     Root.Open will refuse to follow it — preventing a post-validation
//     symlink escape that plain os.Open would silently honor.
//   - When allowSymlinks is true the caller has explicitly opted into
//     symlink resolution at walk time, so the read falls back to plain
//     os.Open with a containment check on the resolved target so a
//     symlink whose target points outside baseDir is still rejected.
//
// The walk-time MaxFileSize check on LayeredDataProvider is best-effort;
// a TOCTOU window or network-mount swap can substitute a much larger
// file between walk and read, so the read-time bound is the
// authoritative guard.
//
// Once ctx ends, readExternalFile returns ctx's error, classified by
// aicrerrors.WrapCtxErr, even if the read has also finished. Go cannot
// interrupt an open, stat or read on a regular file, so a read stuck on
// a hung mount keeps its goroutine until the syscall returns. Only the
// caller is released.
func readExternalFile(ctx context.Context, baseDir, relPath string, maxBytes int64, allowSymlinks bool) ([]byte, error) {
	return readExternalFileWith(ctx, relPath, maxBytes, func() (io.ReadCloser, error) {
		return openExternalReader(baseDir, relPath, allowSymlinks)
	})
}

// externalResult is the outcome of one bounded call on external data.
type externalResult[T any] struct {
	value T
	err   error
}

// awaitExternal runs call in its own goroutine and returns its result, or
// ended(ctx.Err()) once ctx ends, as readExternalFile describes.
func awaitExternal[T any](ctx context.Context, call func() (T, error), ended func(error) error) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, ended(err)
	}
	// Buffered so the worker can deliver its result and exit after the
	// caller has stopped waiting.
	results := make(chan externalResult[T], 1)
	go func() {
		value, err := call()
		results <- externalResult[T]{value: value, err: err}
	}()
	select {
	case <-ctx.Done():
		return zero, ended(ctx.Err())
	case res := <-results:
		if err := ctx.Err(); err != nil {
			return zero, ended(err)
		}
		return res.value, res.err
	}
}

// readExternalFileWith is readExternalFile for the file that open opens.
// name identifies the file in errors.
func readExternalFileWith(ctx context.Context, name string, maxBytes int64, open func() (io.ReadCloser, error)) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = defaults.MaxExternalDataFileBytes
	}
	return awaitExternal(ctx, func() ([]byte, error) {
		return readBoundedExternalFile(open, name, maxBytes)
	}, func(err error) error {
		return externalReadEnded(err, name)
	})
}

// StatExternal returns stat(name), bounded by ctx as readExternalFile bounds a
// read. stat is os.Stat or os.Lstat.
func StatExternal(ctx context.Context, name string, stat func(string) (fs.FileInfo, error)) (fs.FileInfo, error) {
	return awaitExternal(ctx, func() (fs.FileInfo, error) {
		return stat(name)
	}, func(err error) error {
		return externalCheckEnded(err, name)
	})
}

// externalCheckEnded returns the error for a check of the external path name
// whose context ended with err.
func externalCheckEnded(err error, name string) error {
	return aicrerrors.WrapCtxErr(err, aicrerrors.ErrCodeTimeout,
		fmt.Sprintf("context ended before external path %q was checked", name))
}

// readBoundedExternalFile reads at most maxBytes of the file that open
// opens. It returns an ErrCodeInvalidRequest error when the file is larger
// than maxBytes.
func readBoundedExternalFile(open func() (io.ReadCloser, error), name string, maxBytes int64) ([]byte, error) {
	f, err := open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
			fmt.Sprintf("external data file %q exceeds %d-byte limit", name, maxBytes))
	}
	return data, nil
}

// externalReadEnded returns the error for a read of name whose context
// ended with err.
func externalReadEnded(err error, name string) error {
	return aicrerrors.WrapCtxErr(err, aicrerrors.ErrCodeTimeout,
		fmt.Sprintf("context ended before external data file %q was read", name))
}

// openExternalReader is openExternalFile returning an io.ReadCloser.
func openExternalReader(baseDir, relPath string, allowSymlinks bool) (io.ReadCloser, error) {
	f, err := openExternalFile(baseDir, relPath, allowSymlinks)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// openExternalFile opens relPath under baseDir using the path-confinement
// strategy appropriate to the provider's symlink policy. See readExternalFile
// for the rationale. It returns an ErrCodeInvalidRequest error when relPath
// is not local or not a regular file.
func openExternalFile(baseDir, relPath string, allowSymlinks bool) (*os.File, error) {
	if !filepath.IsLocal(relPath) {
		return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
			fmt.Sprintf("external data path %q is not local to base directory", relPath))
	}
	if !allowSymlinks {
		root, err := os.OpenRoot(baseDir)
		if err != nil {
			return nil, aicrerrors.Wrap(aicrerrors.ErrCodeInternal,
				fmt.Sprintf("failed to open base directory %q", baseDir), err)
		}
		defer func() { _ = root.Close() }()
		info, err := root.Stat(relPath)
		if err != nil {
			return nil, err
		}
		if err := requireRegularExternalFile(relPath, info); err != nil {
			return nil, err
		}
		return root.Open(relPath)
	}
	// AllowSymlinks=true: caller opted into symlinks at walk time, but the
	// resolved target must still be contained in baseDir. Resolve both
	// sides through EvalSymlinks so the comparison is robust on platforms
	// where the temp/data root itself is a symlink (e.g., macOS's
	// /var/folders -> /private/var/folders).
	absBase, err := filepath.Abs(baseDir)
	if err != nil {
		return nil, aicrerrors.Wrap(aicrerrors.ErrCodeInternal,
			fmt.Sprintf("failed to resolve base directory %q", baseDir), err)
	}
	canonicalBase, err := filepath.EvalSymlinks(absBase)
	if err != nil {
		return nil, aicrerrors.Wrap(aicrerrors.ErrCodeInternal,
			fmt.Sprintf("failed to canonicalize base directory %q", baseDir), err)
	}
	fullPath := filepath.Join(canonicalBase, relPath)
	resolved, err := filepath.EvalSymlinks(fullPath)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(resolved, canonicalBase+string(filepath.Separator)) && resolved != canonicalBase {
		return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
			fmt.Sprintf("external data path %q resolves outside base directory", relPath))
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return nil, err
	}
	if err := requireRegularExternalFile(relPath, info); err != nil {
		return nil, err
	}
	return os.Open(resolved) //nolint:gosec // resolved is verified to be within canonicalBase above
}

// requireRegularExternalFile returns an ErrCodeInvalidRequest error unless
// info, the stat of relPath, describes a regular file. Opening a FIFO blocks
// until a writer appears, which no context can interrupt.
func requireRegularExternalFile(relPath string, info os.FileInfo) error {
	if info.Mode().IsRegular() {
		return nil
	}
	return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
		fmt.Sprintf("external data path %q is not a regular file", relPath))
}

// DataProvider abstracts access to recipe data files.
// This allows layering external directories over embedded data.
//
// Implementations must be comparable per the Go language spec: per-provider
// caches (the metadata store, component registry, and criteria registry) key
// by interface value via sync.Map, which panics at runtime if the dynamic
// type is non-comparable (e.g., a struct containing a slice, map, or func
// field). The safe and idiomatic shape is methods on a pointer receiver, as
// the in-tree EmbeddedDataProvider / LayeredDataProvider do.
//
// ReadFile and WalkDir accept a context.Context. The in-tree
// LayeredDataProvider's ReadFile returns once ctx ends, even while an
// external read is blocked, for example on a stalled NFS or sshfs mount.
// The blocked syscall cannot be interrupted, so it keeps a goroutine until
// it returns. A caller that finds another caller's merge of the registry
// or validator catalog in flight waits for that merge, which the other
// caller's context bounds. WalkDir stops waiting for external filesystem
// calls when ctx ends, but always lets a running callback finish. Embedded
// walks check ctx between entries.
// Source is pure metadata and is not context-aware.
type DataProvider interface {
	// ReadFile reads a file by path (relative to data directory). Returns
	// the context's error if it is canceled before the read completes.
	ReadFile(ctx context.Context, path string) ([]byte, error)

	// WalkDir walks the directory tree rooted at root. Returns the
	// context's error if it is canceled mid-walk.
	WalkDir(ctx context.Context, root string, fn fs.WalkDirFunc) error

	// Source returns a description of where data came from (for debugging).
	Source(path string) string
}

// EmbeddedDataProvider wraps an embed.FS to implement DataProvider.
type EmbeddedDataProvider struct {
	fs     embed.FS
	prefix string // e.g., "data" to strip from paths
}

// NewEmbeddedDataProvider creates a provider from an embedded filesystem.
func NewEmbeddedDataProvider(efs embed.FS, prefix string) *EmbeddedDataProvider {
	return &EmbeddedDataProvider{
		fs:     efs,
		prefix: prefix,
	}
}

// ReadFile reads a file from the embedded filesystem.
func (p *EmbeddedDataProvider) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, aicrerrors.Wrap(aicrerrors.ErrCodeTimeout, fmt.Sprintf("context canceled before reading %q", path), err)
	}
	fullPath := filepath.ToSlash(filepath.Clean(filepath.Join(p.prefix, path)))
	slog.Debug("reading file from embedded provider", "path", path, "fullPath", fullPath)
	data, err := p.fs.ReadFile(fullPath)
	if err != nil {
		if current, renamed := renamedCatalogFile(path); renamed {
			return p.fs.ReadFile(filepath.ToSlash(filepath.Clean(filepath.Join(p.prefix, current))))
		}
	}
	return data, err
}

// WalkDir walks the embedded filesystem.
func (p *EmbeddedDataProvider) WalkDir(ctx context.Context, root string, fn fs.WalkDirFunc) error {
	fullRoot := filepath.ToSlash(filepath.Clean(filepath.Join(p.prefix, root)))
	if fullRoot == "" || fullRoot == "." {
		fullRoot = "." // embed.FS expects "." for root
	}
	slog.Debug("walking embedded filesystem", "root", root, "fullRoot", fullRoot)
	return fs.WalkDir(p.fs, fullRoot, func(path string, d fs.DirEntry, err error) error {
		// Honor caller cancellation between entries — embed.FS reads
		// can't hang but a slow callback (e.g. one that does its own
		// I/O) still benefits from short-circuiting on cancel.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return aicrerrors.WrapCtxErr(ctxErr, aicrerrors.ErrCodeTimeout, "context ended during embedded walk")
		}
		// Strip the prefix before passing to callback
		var relPath string
		normalizedPrefix := filepath.ToSlash(p.prefix)
		if normalizedPrefix == "" || normalizedPrefix == "." {
			relPath = path
		} else {
			relPath = strings.TrimPrefix(path, normalizedPrefix+"/")
			if relPath == normalizedPrefix {
				relPath = ""
			}
		}
		decision := fn(relPath, d, err)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return aicrerrors.WrapCtxErr(ctxErr, aicrerrors.ErrCodeTimeout, "context ended during embedded walk")
		}
		return decision
	})
}

// Source returns "embedded" for all paths.
func (p *EmbeddedDataProvider) Source(path string) string {
	return sourceEmbedded
}

// LayeredDataProvider overlays an external directory on top of embedded data.
// For registryFileName: merges external components with embedded (external takes precedence).
// An external overlay replaces the embedded one at the same path, unless it carries
// only a profile declaration. That patch adds values to the embedded overlay's profile.
// For all other files: external completely replaces embedded if present.
// ExternalOnly disables all embedded reads and merges.
type LayeredDataProvider struct {
	externalOnly bool
	// embedded is the base the external directory is layered over: the
	// embedded catalog for --data, or a ComposedDataProvider for --with
	// plus --data. Nil only when externalOnly is set.
	embedded    DataProvider
	externalDir string

	// maxFileSize bounds read-time loads against the same limit the walk-time
	// check uses, so a TOCTOU swap on a network mount cannot bypass a
	// configured smaller-than-default cap.
	maxFileSize int64

	// allowSymlinks mirrors LayeredProviderConfig.AllowSymlinks so the
	// read-time helper can pick between os.OpenRoot (strict, no symlinks)
	// and a containment-checked EvalSymlinks path (caller opted in).
	allowSymlinks bool

	mergedRegistry mergeCache
	mergedCatalog  mergeCache

	// Track which files came from external (for debugging)
	externalFiles map[string]bool
	// A composition retains each directory separately. The override still
	// merges over the union, and only its own raw files go into a bundle.
	captured         map[string][]byte
	modes            map[string]fs.FileMode
	capturedRegistry string

	// earlierPaths maps one path of a renamed file to the other path, for
	// a file the external directory ships under only that other path.
	earlierPaths map[string]string

	// patchedOverlays holds the overlay paths whose external file was a profile
	// patch, recorded by ReadFile so Source can report their embedded origin.
	patchedOverlays sync.Map
}

// LayeredProviderConfig configures the layered data provider.
type LayeredProviderConfig struct {
	// ExternalOnly disables embedded fallback and merging for complete catalogs.
	ExternalOnly bool

	// ExternalDir is the path to the external data directory.
	ExternalDir string

	// MaxFileSize is the maximum allowed file size in bytes (default: 10MB).
	MaxFileSize int64

	// AllowSymlinks allows symlinks in the external directory (default: false).
	AllowSymlinks bool
}

const (
	// CatalogSourceEmbedded is the Source value for overlays shipped with the
	// binary (built-in OSS recipes).
	CatalogSourceEmbedded = "embedded"

	// CatalogSourceExternal is the Source value for overlays loaded from an
	// external --data directory.
	CatalogSourceExternal = "external"

	// sourceEmbedded is the internal alias kept for backward compatibility
	// within this package.
	sourceEmbedded = CatalogSourceEmbedded

	// sourceExternal is the internal alias kept for backward compatibility
	// within this package.
	sourceExternal = CatalogSourceExternal

	// sourceMerged is the source name for files merged from both embedded and external.
	sourceMerged = "merged (" + sourceEmbedded + " + " + sourceExternal + ")"

	// RegistryFileName is the name of the component registry file.
	RegistryFileName = "registry.yaml"

	// CatalogFileName is the name of the validator catalog file.
	CatalogFileName = "validators/catalog.yaml"

	registryFileName = RegistryFileName
	catalogFileName  = CatalogFileName
)

// NewLayeredDataProvider creates a provider that layers external data over embedded.
// The caller stops waiting for filesystem operations when ctx ends.
// Returns an error if:
// - External directory doesn't exist
// - External directory doesn't contain registryFileName
// - Path traversal is detected
// - File size exceeds limits
func NewLayeredDataProvider(ctx context.Context, embedded *EmbeddedDataProvider, config LayeredProviderConfig) (*LayeredDataProvider, error) {
	// Keep a nil *EmbeddedDataProvider a nil interface, not a non-nil
	// interface holding a nil pointer.
	var base DataProvider
	if embedded != nil {
		base = embedded
	}
	return NewLayeredDataProviderOver(ctx, base, config)
}

// NewLayeredDataProviderOver layers the external directory in config over
// base, which is any DataProvider (the embedded catalog, or a composition of
// catalogs). The external directory is the last override layer: it wins over
// base file by file, exactly as it does over the embedded catalog.
//
// base may be nil only when config.ExternalOnly is set; without it, a nil base
// is rejected here with ErrCodeInvalidRequest rather than panicking on the first
// read that falls through to it.
func NewLayeredDataProviderOver(ctx context.Context, base DataProvider, config LayeredProviderConfig) (*LayeredDataProvider, error) {
	return newLayeredDataProviderOver(ctx, base, config, filepath.WalkDir)
}

type externalWalkFunc func(string, fs.WalkDirFunc) error

func newLayeredDataProviderOver(ctx context.Context, base DataProvider, config LayeredProviderConfig, walk externalWalkFunc) (*LayeredDataProvider, error) {
	slog.Debug("creating layered data provider",
		"external_dir", config.ExternalDir,
		"max_file_size", config.MaxFileSize,
		"allow_symlinks", config.AllowSymlinks)

	if config.ExternalOnly && config.ExternalDir == "" {
		return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, "external-only catalog requires an external data directory")
	}
	if config.ExternalOnly {
		base = nil
	} else if base == nil {
		return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
			"a base catalog is required unless the catalog is external-only")
	}

	if config.MaxFileSize == 0 {
		// Single source of truth: same constant readExternalFile uses
		// when its caller passes a non-positive maxBytes, so direct
		// helper callers and provider-backed reads cannot drift.
		config.MaxFileSize = defaults.MaxExternalDataFileBytes
	}

	// Validate external directory exists
	slog.Debug("validating external directory")
	info, err := StatExternal(ctx, config.ExternalDir, os.Stat)
	if err != nil {
		if isTransientLoadError(err) {
			return nil, err
		}
		return nil, aicrerrors.Wrap(aicrerrors.ErrCodeNotFound,
			fmt.Sprintf("external data directory not found: %s", config.ExternalDir), err)
	}
	if !info.IsDir() {
		return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
			fmt.Sprintf("external data path is not a directory: %s", config.ExternalDir))
	}

	// Validate registryFileName exists in external directory
	registryPath := filepath.Join(config.ExternalDir, registryFileName)
	slog.Debug("checking for required registry file", "path", registryPath)
	if _, statErr := StatExternal(ctx, registryPath, os.Stat); statErr != nil {
		if isTransientLoadError(statErr) {
			return nil, statErr
		}
		return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
			fmt.Sprintf("%s is required in external data directory: %s", registryFileName, config.ExternalDir))
	}
	slog.Debug("registry file found", "path", registryPath)

	// Validate external directory for security issues
	slog.Debug("scanning external directory for security issues")
	externalFiles, err := awaitExternal(ctx, func() (map[string]bool, error) {
		return scanExternalDir(ctx, config, walk)
	}, func(err error) error {
		return externalCheckEnded(err, config.ExternalDir)
	})
	if err != nil {
		return nil, err
	}

	slog.Info("layered data provider initialized",
		"external_dir", config.ExternalDir,
		"external_files", len(externalFiles))

	// Log all external files at debug level for troubleshooting
	for path := range externalFiles {
		slog.Debug("external file registered", "path", path)
	}
	// A renamed manifest can be asked for by either path, and the external
	// directory can ship it under either. A request for the path it does
	// not ship reads the one it does, so the external copy wins over the
	// embedded one whichever spelling is used. Shipping both is refused:
	// the two paths name one manifest, and which file a recipe got would
	// depend on the spelling it happened to carry.
	earlierPaths := make(map[string]string)
	for earlier, current := range renamedManifests {
		switch {
		case externalFiles[earlier] && externalFiles[current]:
			return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, fmt.Sprintf(
				"external data directory ships %s and %s, one manifest under its earlier and its current name; keep one of them",
				earlier, current))
		case externalFiles[earlier]:
			earlierPaths[current] = earlier
		case externalFiles[current]:
			earlierPaths[earlier] = current
		}
	}

	p := &LayeredDataProvider{
		externalOnly:  config.ExternalOnly,
		embedded:      base,
		externalDir:   config.ExternalDir,
		maxFileSize:   config.MaxFileSize,
		allowSymlinks: config.AllowSymlinks,
		externalFiles: externalFiles,
		earlierPaths:  earlierPaths,
	}
	if IsComposedCatalog(base) {
		p, err = p.captureForComposition(ctx)
		if err != nil {
			return nil, err
		}
	}
	if err = p.checkRenamedFiles(ctx, true); err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, externalCheckEnded(err, config.ExternalDir)
	}
	return p, nil
}

// scanExternalDir owns its index until the entire scan succeeds. A blocked
// syscall may outlive the caller, but no partial index escapes the worker.
func scanExternalDir(ctx context.Context, config LayeredProviderConfig, walk externalWalkFunc) (map[string]bool, error) {
	externalFiles := make(map[string]bool)
	err := walk(config.ExternalDir, func(path string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			return aicrerrors.Wrap(aicrerrors.ErrCodeInternal, "failed to walk external directory", err)
		}
		if d.IsDir() {
			return nil
		}

		// Get relative path
		relPath, relErr := filepath.Rel(config.ExternalDir, path)
		if relErr != nil {
			return aicrerrors.Wrap(aicrerrors.ErrCodeInternal, "failed to get relative path", relErr)
		}

		// Reject any path that escapes the external root or contains
		// reserved segments. filepath.IsLocal is the canonical check (rejects
		// absolute paths, drive letters, ".." segments, and reserved names)
		// and avoids the false positives a substring scan for ".." produces
		// on benign names like "foo..bak".
		if !filepath.IsLocal(relPath) {
			return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
				fmt.Sprintf("path traversal or non-local path detected: %s", relPath))
		}

		// Check for symlinks
		if !config.AllowSymlinks {
			info, lstatErr := os.Lstat(path)
			if lstatErr != nil {
				return aicrerrors.Wrap(aicrerrors.ErrCodeInternal, "failed to stat file", lstatErr)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
					fmt.Sprintf("symlinks not allowed: %s", relPath))
			}
		}

		// Check file size
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		info, statErr := d.Info()
		if statErr != nil {
			return aicrerrors.Wrap(aicrerrors.ErrCodeInternal, "failed to get file info", statErr)
		}
		if info.Size() > config.MaxFileSize {
			return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
				fmt.Sprintf("file too large (%d bytes, max %d): %s", info.Size(), config.MaxFileSize, relPath))
		}

		externalFiles[filepath.ToSlash(relPath)] = true
		slog.Debug("discovered external file",
			"path", relPath,
			"size", info.Size())
		return nil
	})
	if err != nil {
		return nil, aicrerrors.Wrap(aicrerrors.ErrCodeInternal, "external directory validation failed", err)
	}
	return externalFiles, nil
}

// Check the bytes this provider serves. A partner directory is opened before
// composition, so its snapshot needs a fresh check without repeating notices.
func (p *LayeredDataProvider) checkRenamedFiles(ctx context.Context, warn bool) error {
	for _, path := range slices.Sorted(maps.Keys(p.externalFiles)) {
		current, renamed := currentCatalogPath(path)
		if !renamed {
			continue
		}
		if _, overlay := currentOverlayPath(path); overlay && p.externalFiles[current] {
			if err := p.sameOverlayUnderBothNames(ctx, path, current); err != nil {
				return err
			}
		}
		// A file still at the path it had before the accelerator rename keeps
		// replacing the renamed embedded file. Say so: nothing in the file
		// itself may use an earlier spelling, and at the removal it would stop
		// replacing anything without a word.
		if warn {
			warnDeprecated(overlayNameNotice("file", path, current, "the external data directory"))
		}
	}
	return nil
}

// sameOverlayUnderBothNames returns an error when the two files, which
// differ only in the accelerator's spelling, define one overlay. They are
// then one overlay shipped under both names of its file, and loading would
// keep one and drop the other unseen. It is checked where the directory is
// opened, by what the files declare, so that every consumer gets the same
// answer, including one that never loads the overlays, such as bundling a
// saved recipe. Two different overlays in such a pair are a site's own
// naming, and so is a pair in which one file is not an overlay. A file that
// cannot be read or parsed is left to the catalog load. A read that misses
// defaults.FileReadTimeout returns its timeout error, since the pair is then
// unchecked.
func (p *LayeredDataProvider) sameOverlayUnderBothNames(ctx context.Context, earlier, current string) error {
	ctx, cancel := context.WithTimeout(ctx, defaults.FileReadTimeout)
	defer cancel()
	declared := func(path string) (string, error) {
		data, err := p.readExternal(ctx, path)
		if err != nil {
			if isTransientLoadError(err) {
				return "", err
			}
			return "", nil
		}
		// Only an overlay: any other document kept under overlays/, such as
		// a ConfigMap an overlay refers to, may share its name.
		var header RecipeMetadataHeader
		if yaml.Unmarshal(data, &header) != nil || header.Kind != RecipeMetadataKind {
			return "", nil
		}
		name, _ := CurrentRecipeName(header.Metadata.Name)
		return name, nil
	}
	name, err := declared(earlier)
	if err != nil || name == "" {
		return err
	}
	currentName, err := declared(current)
	if err != nil || name != currentName {
		return err
	}
	return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, fmt.Sprintf(
		"external data directory ships %s and %s, which both define overlay %q, one under its earlier file name; keep one of them",
		earlier, current, name))
}

// ExternalFiles returns a sorted list of file paths that came from the external
// data directory. Paths are relative to the external directory root.
func (p *LayeredDataProvider) ExternalFiles() []string {
	files := make([]string, 0, len(p.externalFiles))
	for path := range p.externalFiles {
		files = append(files, path)
	}
	sort.Strings(files)
	return files
}

// captureForComposition keeps the original catalog paths and raw bytes. A
// CatalogSnapshot would merge the override with the built-in catalog and
// assign a single identity to a composition that has none.
func (p *LayeredDataProvider) captureForComposition(parent context.Context) (*LayeredDataProvider, error) {
	if p.captured != nil {
		return p, nil
	}
	ctx, cancel := context.WithTimeout(parent, catalogCaptureTimeout)
	defer cancel()
	frozen, err := p.captureDirectory(ctx)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		err = captureFailure(parent, ctx, err)
		if !IsCatalogNotCaptured(err) {
			return nil, err
		}
		slog.Warn("composed catalog directory not captured; later file changes will be visible to this client", "directory", p.externalDir, "reason", err)
		return p, nil
	}

	if p.externalOnly {
		if err := frozen.checkRenamedFiles(parent, false); err != nil {
			return nil, err
		}
	}
	return frozen, nil
}

func (p *LayeredDataProvider) captureDirectory(ctx context.Context) (*LayeredDataProvider, error) {
	insensitive, err := probeCatalogDirectory(ctx, p)
	if err != nil {
		return nil, err
	}
	// Bundles copy only the outer --data layer, so --with needs no execute bits.
	var modes map[string]fs.FileMode
	if !p.externalOnly {
		modes = make(map[string]fs.FileMode)
	}
	files, err := captureExternalLayer(ctx, p, modes)
	if err != nil {
		return nil, err
	}
	// The path index must describe the directory we captured.
	if !maps.EqualFunc(files, p.externalFiles, func(_ []byte, indexed bool) bool { return indexed }) {
		return nil, aicrerrors.New(aicrerrors.ErrCodeConflict, "catalog directory changed during capture: "+p.externalDir)
	}
	registryPath, err := capturedRegistryPath(files, insensitive)
	if err != nil {
		return nil, err
	}
	if insensitive {
		if actual, found := foldedName(files, artifactInventoryPath); found && actual != artifactInventoryPath {
			return nil, caseInsensitiveRefusal("composed override has a differently cased " + artifactInventoryPath)
		}
	}
	// A files-only capture omits empty directories and cannot report ENOTDIR.
	// Resolve the default inventory once while the override is still live.
	if !p.externalOnly && !p.externalFiles[artifactInventoryPath] {
		present, lookupErr := externalInventoryPresent(ctx, p.externalDir)
		if lookupErr != nil {
			return nil, lookupErr
		}
		if present {
			return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, artifactInventoryPath+" must be a regular file at capture")
		}
	}
	// Leave the input provider and its merge caches untouched.
	return &LayeredDataProvider{
		externalOnly: p.externalOnly, embedded: p.embedded, externalDir: p.externalDir,
		maxFileSize: p.maxFileSize, allowSymlinks: p.allowSymlinks,
		externalFiles: p.externalFiles, earlierPaths: p.earlierPaths,
		captured: files, modes: modes, capturedRegistry: registryPath,
	}, nil
}

func (p *LayeredDataProvider) readExternal(ctx context.Context, name string) ([]byte, error) {
	if p.captured == nil {
		return readExternalFile(ctx, p.externalDir, name, p.maxFileSize, p.allowSymlinks)
	}
	if err := ctx.Err(); err != nil {
		return nil, externalReadEnded(err, name)
	}
	if name == registryFileName {
		name = p.capturedRegistry
	}
	data, ok := p.captured[name]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return bytes.Clone(data), nil
}

// ExternalFileExecBits returns the execute bits for a file in ExternalFiles
// from the same directory capture as ReadExternalFile, or from the live layer.
func (p *LayeredDataProvider) ExternalFileExecBits(ctx context.Context, name string) (fs.FileMode, error) {
	name = filepath.ToSlash(name)
	if !p.externalFiles[name] {
		return 0, &fs.PathError{Op: "stat", Path: name, Err: fs.ErrNotExist}
	}
	if p.captured != nil {
		return p.modes[name].Perm() & 0o111, nil
	}
	info, err := StatExternal(ctx, filepath.Join(p.externalDir, filepath.FromSlash(name)), os.Stat)
	if err != nil {
		return 0, err
	}
	return info.Mode().Perm() & 0o111, nil
}

// ExternalDir returns the path to the external data directory.
func (p *LayeredDataProvider) ExternalDir() string {
	return p.externalDir
}

// ReadExternalFile returns the unmerged content of relPath, one of
// ExternalFiles, from the external data directory. It reads under the same
// size limit and symlink policy as ReadFile.
func (p *LayeredDataProvider) ReadExternalFile(ctx context.Context, relPath string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, aicrerrors.WrapCtxErr(err, aicrerrors.ErrCodeTimeout, fmt.Sprintf("context ended before reading %q", relPath))
	}
	lookupPath := filepath.ToSlash(relPath)
	if !p.externalFiles[lookupPath] {
		return nil, aicrerrors.New(aicrerrors.ErrCodeNotFound, fmt.Sprintf("external data file %q not found", relPath))
	}
	data, err := p.readExternal(ctx, lookupPath)
	if err != nil {
		return nil, aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInternal, fmt.Sprintf("failed to read external file %s", relPath))
	}
	return data, nil
}

// ReadFile reads a file, checking external directory first.
// For registryFileName, returns merged content.
// For an overlay that carries only a profile declaration, returns the embedded overlay
// with those values added to its profile. For other files, external completely
// replaces embedded.
func (p *LayeredDataProvider) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, aicrerrors.WrapCtxErr(err, aicrerrors.ErrCodeTimeout, fmt.Sprintf("context ended before reading %q", path))
	}
	slog.Debug("reading file from layered provider", "path", path)

	// Cleaned first: the alias map is keyed by catalog paths, and a request
	// such as "./x" must find the entry for "x".
	lookupPath := cleanManifestPath(path)
	if earlier, renamed := p.earlierPaths[lookupPath]; renamed {
		lookupPath = earlier
	}
	if p.externalOnly {
		data, err := p.readExternal(ctx, lookupPath)
		if err != nil {
			return nil, aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInvalidRequest, fmt.Sprintf("failed to read external catalog file %q", lookupPath))
		}
		return data, nil
	}

	// Special handling for registry file - merge instead of replace
	if lookupPath == registryFileName {
		slog.Debug("reading merged registry file")
		return p.getMergedRegistry(ctx)
	}

	// Special handling for catalog file - merge instead of replace (when external exists)
	if lookupPath == catalogFileName && p.externalFiles[catalogFileName] {
		slog.Debug("reading merged catalog file")
		return p.getMergedCatalog(ctx)
	}

	// Check external directory first
	if p.externalFiles[lookupPath] {
		data, err := p.readExternal(ctx, lookupPath)
		if err != nil {
			return nil, aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInternal, fmt.Sprintf("failed to read external file %s", path))
		}
		patched := false
		if isOverlay, _ := filepath.Match("overlays/*.yaml", lookupPath); isOverlay {
			if embeddedData, embErr := p.embedded.ReadFile(ctx, lookupPath); embErr == nil {
				merged, isPatch, patchErr := patchOverlayProfile(lookupPath, embeddedData, data)
				if patchErr != nil {
					return nil, patchErr
				}
				if isPatch {
					patched = true
					slog.Info("external overlay extends the embedded profile", "path", lookupPath)
					data = merged
				}
			}
		}
		if patched {
			p.patchedOverlays.Store(lookupPath, struct{}{})
			if path != lookupPath {
				p.patchedOverlays.Store(path, struct{}{})
			}
		} else {
			p.patchedOverlays.Delete(lookupPath)
			if path != lookupPath {
				p.patchedOverlays.Delete(path)
			}
		}
		slog.Debug("read from external data directory", "path", path)
		return data, nil
	}

	// Fall back to embedded
	slog.Debug("falling back to embedded data", "path", path)
	return p.embedded.ReadFile(ctx, lookupPath)
}

// walkExternal leaves filesystem calls to a worker but runs fn synchronously
// on the caller. The worker waits for each decision (including SkipDir and
// SkipAll) before advancing. Closing resume releases it even if fn panics.
func walkExternal(ctx context.Context, root string, walk externalWalkFunc, fn fs.WalkDirFunc) error {
	type visit struct {
		path  string
		entry fs.DirEntry
		err   error
	}
	visits := make(chan visit)
	resume := make(chan error)
	defer close(resume)
	var walkErr error
	go func() {
		defer close(visits)
		walkErr = walk(root, func(path string, d fs.DirEntry, err error) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case visits <- visit{path, d, err}:
				decision, ok := <-resume
				if !ok {
					return fs.SkipAll
				}
				return decision
			}
		})
	}()
	for {
		select {
		case <-ctx.Done():
			return externalCheckEnded(ctx.Err(), root)
		case v, ok := <-visits:
			if err := ctx.Err(); err != nil {
				return externalCheckEnded(err, root)
			}
			if !ok {
				return walkErr
			}
			decision := fn(v.path, v.entry, v.err)
			if err := ctx.Err(); err != nil {
				return externalCheckEnded(err, root)
			}
			resume <- decision
		}
	}
}

// walkDirectory visits only the external layer. An absent root in this
// layer still lets the base supply that subtree.
func (p *LayeredDataProvider) walkDirectory(ctx context.Context, root string, fn fs.WalkDirFunc) error {
	if p.captured != nil {
		return walkCapturedFiles(ctx, p.captured, filepath.ToSlash(root), func(name string, d fs.DirEntry, err error) error {
			if stderrors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return fn(name, d, err)
		})
	}
	externalRoot := filepath.Join(p.externalDir, root)
	if _, err := StatExternal(ctx, externalRoot, os.Stat); err != nil {
		if isTransientLoadError(err) {
			return err
		}
		return nil
	}
	return walkExternal(ctx, externalRoot, filepath.WalkDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return aicrerrors.Wrap(aicrerrors.ErrCodeInternal, "failed to walk external directory", err)
		}
		rel, err := filepath.Rel(p.externalDir, path)
		if err != nil {
			return aicrerrors.Wrap(aicrerrors.ErrCodeInternal, "failed to compute relative path", err)
		}
		return fn(filepath.ToSlash(rel), d, nil)
	})
}

// WalkDir walks both embedded and external directories.
// External files take precedence over embedded files.
func (p *LayeredDataProvider) WalkDir(ctx context.Context, root string, fn fs.WalkDirFunc) error {
	if err := ctx.Err(); err != nil {
		return aicrerrors.WrapCtxErr(err, aicrerrors.ErrCodeTimeout, fmt.Sprintf("context ended before walking %q", root))
	}
	slog.Debug("walking layered data directory", "root", root)

	// Track files we've visited (to avoid duplicates)
	visited := make(map[string]bool)

	// fs.SkipAll ends the whole walk. The external walk consumes it, so it is
	// recorded here to keep the walk from continuing into the base.
	stopped := false

	visit := func(slashRelPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		visited[slashRelPath] = true
		// An external file named for the earlier accelerator value
		// replaced the embedded file of that name. The embedded file
		// has since been renamed, so shadow its current path too.
		if current, renamed := currentCatalogPath(slashRelPath); renamed {
			visited[current] = true
		}
		slog.Debug("visiting external file", "path", slashRelPath, "isDir", d.IsDir())
		fnErr := fn(slashRelPath, d, nil)
		if stderrors.Is(fnErr, fs.SkipAll) {
			stopped = true
		}
		return fnErr
	}
	if err := p.walkDirectory(ctx, root, visit); err != nil {
		return aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInternal, "failed to walk external directory tree")
	}

	if p.externalOnly || stopped {
		return nil
	}

	slog.Debug("walking embedded directory", "root", root)

	// Walk embedded, skipping already-visited paths
	return p.embedded.WalkDir(ctx, root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return aicrerrors.Wrap(aicrerrors.ErrCodeInternal, "failed to walk embedded directory", err)
		}
		if visited[path] {
			slog.Debug("skipping embedded file (external takes precedence)", "path", path)
			return nil // Skip, external takes precedence
		}
		slog.Debug("visiting embedded file", "path", path, "isDir", d.IsDir())
		return fn(path, d, err)
	})
}

// Source returns "external" or "embedded" depending on where the file comes from.
func (p *LayeredDataProvider) Source(path string) string {
	if p.externalOnly {
		return sourceExternal
	}
	normalizedPath := filepath.ToSlash(path)
	if earlier, renamed := p.earlierPaths[normalizedPath]; renamed {
		normalizedPath = earlier
	}
	var source string
	// The catalog loader reads a file before asking for its source, so ReadFile
	// has already recorded whether the file was a profile patch.
	_, patched := p.patchedOverlays.Load(normalizedPath)
	if !patched {
		_, patched = p.patchedOverlays.Load(path)
	}
	switch {
	case normalizedPath == registryFileName:
		// Always merged: registry.yaml is required in external dir (enforced by constructor).
		source = sourceMerged
	case normalizedPath == catalogFileName && p.externalFiles[catalogFileName]:
		// Merged only when external catalog exists (catalog is optional).
		source = sourceMerged
	case p.externalFiles[normalizedPath] && patched:
		// A profile patch adds values to a base overlay whose criteria and
		// identity stay the base's, so it keeps the base's provenance.
		source = p.baseSource(path)
	case p.externalFiles[normalizedPath] && !patched:
		source = sourceExternal
	default:
		// A file the external directory does not own keeps the provenance
		// its base reports.
		source = p.baseSource(path)
	}
	slog.Debug("resolved file source", "path", path, "source", source)
	return source
}

// baseSource reports where a path the external directory does not own comes
// from. The base is the embedded catalog, which always answers "embedded", or
// a composition of catalogs, whose answer tells the built-in catalog from a
// partner one. Reporting "embedded" for everything the override does not own
// would let adding --data change how a partner overlay is validated.
func (p *LayeredDataProvider) baseSource(path string) string {
	if p.embedded == nil {
		return sourceEmbedded
	}
	return p.embedded.Source(path)
}

// fileReader is a minimal interface for reading a file by path.
type fileReader interface {
	ReadFile(ctx context.Context, path string) ([]byte, error)
}

// mergeEmbeddedAndExternal loads a YAML file from both embedded and external
// sources, unmarshals each into type T, validates the external bytes and value
// when a validator is supplied, merges them, and serializes the result back to
// YAML bytes. Validation deliberately precedes merge so an embedded header cannot
// erase an unsupported external one.
//
// baseOptional says the base may legitimately lack the file: a composition of
// catalogs that ships no validators/catalog.yaml serves none, and an external
// one layered over it must still load. A missing file then merges as an empty
// base. Any other read failure is still an error.
func mergeEmbeddedAndExternal[T any](
	ctx context.Context,
	embedded fileReader, readExternal func(context.Context, string) ([]byte, error),
	fileName string, baseOptional bool, validateExternal func(data []byte, external *T) error,
	merge func(embedded, external *T) *T,
) ([]byte, error) {

	kind := filepath.Base(fileName)
	slog.Debug("merging files", "file", kind)

	// Load embedded
	embeddedData, err := embedded.ReadFile(ctx, fileName)
	missingBase := baseOptional && stderrors.Is(err, fs.ErrNotExist)
	if err != nil && !missingBase {
		// A canceled or timed-out read from the base keeps its code.
		return nil, aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInternal, "failed to read embedded "+kind)
	}

	var embeddedVal T
	if !missingBase {
		if unmarshalErr := yaml.Unmarshal(embeddedData, &embeddedVal); unmarshalErr != nil {
			return nil, aicrerrors.Wrap(aicrerrors.ErrCodeInternal, "failed to parse embedded "+kind, unmarshalErr)
		}
	}

	// Load external
	externalData, err := readExternal(ctx, fileName)
	if err != nil {
		return nil, aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInternal, "failed to read external "+kind)
	}

	var externalVal T
	if unmarshalErr := yaml.Unmarshal(externalData, &externalVal); unmarshalErr != nil {
		return nil, aicrerrors.Wrap(aicrerrors.ErrCodeInternal, "failed to parse external "+kind, unmarshalErr)
	}
	if validateExternal != nil {
		if validateErr := validateExternal(externalData, &externalVal); validateErr != nil {
			return nil, validateErr
		}
	}

	// Merge: external overrides embedded
	merged := merge(&embeddedVal, &externalVal)

	// Serialize merged result
	data, marshalErr := yaml.Marshal(merged)
	if marshalErr != nil {
		return nil, aicrerrors.Wrap(aicrerrors.ErrCodeInternal, "failed to serialize merged "+kind, marshalErr)
	}

	return data, nil
}

// mergeCache holds one merged file for the lifetime of a LayeredDataProvider.
// The first successful merge, or the first deterministic failure (a missing
// or malformed file), is cached. A context cancellation or deadline is not:
// it belongs to the caller whose context ended, so the next caller merges
// again with its own context.
type mergeCache struct {
	mu   sync.Mutex
	done bool
	data []byte
	err  error
}

// get returns the cached result, or runs merge and caches its result unless
// the error is transient. Concurrent callers wait for the merge in flight.
func (c *mergeCache) get(merge func() ([]byte, error)) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done {
		return c.data, c.err
	}
	data, err := merge()
	if err != nil && isTransientLoadError(err) {
		return nil, err
	}
	c.data, c.err, c.done = data, err, true
	return data, err
}

// getMergedRegistry returns the merged registryFileName content.
// External registry components are merged with embedded, with external
// taking precedence.
func (p *LayeredDataProvider) getMergedRegistry(ctx context.Context) ([]byte, error) {
	return p.mergedRegistry.get(func() ([]byte, error) {
		return mergeEmbeddedAndExternal(
			ctx, p.embedded, p.readExternal, registryFileName, false,
			func(data []byte, registry *ComponentRegistry) error {
				const source = "external " + registryFileName
				if err := decodeOne(data, false, new(yaml.Node), source); err != nil {
					return aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInvalidRequest, "failed to parse "+source)
				}
				return validateComponentRegistryHeader(registry, source)
			},
			mergeRegistries,
		)
	})
}

// mergeByName merges two slices by a name key. Items from external override
// embedded items with the same name. New items from external are appended.
// Embedded order is preserved.
func mergeByName[T any](embedded, external []T, getName func(T) string) []T {
	result := make([]T, 0, len(embedded))

	extByName := make(map[string]T, len(external))
	for _, item := range external {
		if name := getName(item); name != "" {
			extByName[name] = item
		}
	}

	addedNames := make(map[string]bool, len(embedded))
	for _, item := range embedded {
		name := getName(item)
		if ext, found := extByName[name]; found {
			result = append(result, ext)
			slog.Debug("item overridden from external", "name", name)
		} else {
			result = append(result, item)
			slog.Debug("item retained from embedded", "name", name)
		}
		addedNames[name] = true
	}

	for _, item := range external {
		if name := getName(item); !addedNames[name] {
			result = append(result, item)
			slog.Debug("item added from external", "name", name)
		}
	}

	return result
}

// mergeRegistries merges external registry into embedded.
// Components with the same name are replaced by external version.
// New components from external are added.
func mergeRegistries(embedded, external *ComponentRegistry) *ComponentRegistry {
	slog.Debug("starting registry merge",
		"embedded_count", len(embedded.Components),
		"external_count", len(external.Components))

	// An external entry replaces the embedded one wholesale, so a replacement
	// that omits class lands in core even when the embedded component is
	// not. Under --split that moves the component between bundles (ADR-018),
	// so say so where the replacement happens.
	embeddedClass := make(map[string]ComponentClass, len(embedded.Components))
	for _, c := range embedded.Components {
		embeddedClass[c.Name] = c.GetClass()
	}
	for _, c := range external.Components {
		if was, found := embeddedClass[c.Name]; found && c.Class == "" && was != ComponentClassCore {
			slog.Warn("external registry entry replaces an embedded component without declaring class; it defaults to core",
				"component", c.Name, "embeddedClass", was, "effectiveClass", ComponentClassCore)
		}
	}

	merged := &ComponentRegistry{
		APIVersion: embedded.APIVersion,
		Kind:       embedded.Kind,
		Metadata:   embedded.Metadata,
		Components: mergeByName(embedded.Components, external.Components,
			func(c ComponentConfig) string { return c.Name }),
	}
	keepReplacedGatewayDeclarations(embedded, merged)
	return merged
}

// keepReplacedGatewayDeclarations gives an external entry that replaces an
// embedded inference gateway, and declares none itself, the embedded
// declaration. Such an entry was written before registry entries carried
// one, when agentgateway was recognized by its name; without the declaration
// the inference-gateway check would skip a gateway the recipe ships. Through
// v1.x it is kept and warns; v2.0.0 reads the entry as it is written.
func keepReplacedGatewayDeclarations(embedded, merged *ComponentRegistry) {
	declared := make(map[string]*InferenceGatewayConfig)
	for i := range embedded.Components {
		if embedded.Components[i].InferenceGateway != nil {
			declared[embedded.Components[i].Name] = embedded.Components[i].InferenceGateway
		}
	}
	for i := range merged.Components {
		c := &merged.Components[i]
		embeddedDeclaration, found := declared[c.Name]
		if !found || c.InferenceGateway != nil {
			continue
		}
		c.InferenceGateway = embeddedDeclaration.clone()
		slog.Warn("external registry entry replaces an embedded inference gateway without declaring inferenceGateway; "+
			"the embedded declaration is kept", "component", c.Name)
		warnDeprecated(deprecation.Notice{
			Subject:     "a --data registry entry that replaces an inference gateway without declaring inferenceGateway",
			Replacement: "an inferenceGateway block on the entry",
			RemovedIn:   inferenceGatewayOverrideRemovedIn,
			Anchor:      inferenceGatewayOverrideAnchor,
		})
	}
}

// catalogForMerge is a minimal representation for catalog merge operations.
// Uses generic map types to avoid importing pkg/validator/catalog (which would
// create a circular dependency). All validator entry fields are preserved through
// the map[string]any round-trip.
// catalogForMerge omits an absent header when serialized: the validator
// loader checks apiVersion and kind whenever metadata is present, so writing an
// empty metadata for headerless catalogs would make a valid merge fail it.
type catalogForMerge struct {
	APIVersion string           `yaml:"apiVersion,omitempty"`
	Kind       string           `yaml:"kind,omitempty"`
	Metadata   map[string]any   `yaml:"metadata,omitempty"`
	Validators []validatorEntry `yaml:"validators"`
	// Scale entries are merged like validators and kept as nodes for the
	// same reason.
	Scale []validatorEntry `yaml:"scale,omitempty"`
}

const (
	externalValidatorCatalog      = "external " + catalogFileName
	multiDocumentCatalogRemovedIn = "v2.0.0"
)

// multiDocumentCatalogNotice announces that source, a validator catalog with
// more than one YAML document, is refused from v2.0.0.
func multiDocumentCatalogNotice(source string) deprecation.Notice {
	return deprecation.Notice{
		Subject:     "reading only the first YAML document of " + source,
		Replacement: "one YAML document per validator catalog",
		RemovedIn:   multiDocumentCatalogRemovedIn,
		Anchor:      "validator-catalogs-with-more-than-one-yaml-document",
	}
}

// WarnMultiDocumentCatalog warns when data, the content of the validator
// catalog source, holds more than one YAML document, counting an empty one
// after a trailing marker or one that does not parse.
func WarnMultiDocumentCatalog(data []byte, source string) {
	found, _ := fileformat.DecodeOne(yaml.NewDecoder(bytes.NewReader(data)), new(yaml.Node), new(any))
	if found == fileformat.ExtraDocument || found == fileformat.BadExtraDocument {
		warnDeprecated(multiDocumentCatalogNotice(source))
	}
}

// validatorEntry is one validator as its catalog wrote it. Merging replaces
// whole entries by name and never edits one, so each is kept as its YAML node
// and written back unchanged: a generic map would reread an unquoted scalar
// such as 0644 or 010 as a number and write 420 or 8 into a Job's arguments
// or environment. The name is read the way the typed validator loader reads
// it, as the scalar's text, so `name: 404` and `name: "404"` are one validator.
type validatorEntry struct {
	name string
	node *yaml.Node
}

func (v *validatorEntry) UnmarshalYAML(node *yaml.Node) error {
	// Aliases are expanded so the entry stands alone: merging reorders and
	// replaces entries, which would otherwise put an alias before its anchor,
	// or leave a name written as an alias unread.
	guard := yamlalias.New(yamlalias.WithMaxDepth(maxYAMLExpandDepth), yamlalias.WithMaxNodes(maxYAMLExpandNodes))
	resolved, err := expandYAMLAliases(node, guard)
	if err != nil {
		return err
	}
	// The name is decoded the way the typed loader decodes it, so a merge
	// key (<<) and a name that overrides a merged one resolve the same way.
	// A name that is not a string is left empty for the loader to report.
	var named struct {
		Name string `yaml:"name"`
	}
	if decodeErr := resolved.Decode(&named); decodeErr != nil {
		named.Name = ""
	}
	*v = validatorEntry{name: named.Name, node: resolved}
	return nil
}

// Alias expansion is bounded in depth and in the nodes it creates, so a cycle
// or an alias bomb fails instead of exhausting the stack or memory.
const (
	maxYAMLExpandDepth = 100
	maxYAMLExpandNodes = 100000
)

// expandYAMLAliases returns a copy of node with every alias replaced by a copy
// of the node it names and every anchor dropped. Scalars keep their tag and
// style, so their values read back exactly as written.
func expandYAMLAliases(node *yaml.Node, guard *yamlalias.Guard) (*yaml.Node, error) {
	switch guard.Enter() {
	case yamlalias.TooDeep:
		return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
			fmt.Sprintf("validator catalog nests deeper than %d levels once its YAML aliases are expanded", maxYAMLExpandDepth))
	case yamlalias.TooManyNodes:
		return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
			fmt.Sprintf("validator catalog entry expands to more than %d YAML nodes once its aliases are expanded", maxYAMLExpandNodes))
	case yamlalias.Within:
	}
	defer guard.Leave()
	if node.Kind == yaml.AliasNode {
		if node.Alias == nil {
			return nil, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, "validator catalog has a YAML alias with no anchor")
		}
		return expandYAMLAliases(node.Alias, guard)
	}
	out := *node
	out.Anchor = ""
	if len(node.Content) > 0 {
		out.Content = make([]*yaml.Node, len(node.Content))
		for i, child := range node.Content {
			expanded, err := expandYAMLAliases(child, guard)
			if err != nil {
				return nil, err
			}
			out.Content[i] = expanded
		}
	}
	return &out, nil
}

// MarshalYAML writes the entry back as it was read.
//
//nolint:unparam // the (any, error) shape is yaml.Marshaler's fixed contract
func (v validatorEntry) MarshalYAML() (any, error) {
	return v.node, nil
}

// getMergedCatalog returns the merged catalogFileName content.
// External catalog validators are merged with embedded, with external
// taking precedence by name.
func (p *LayeredDataProvider) getMergedCatalog(ctx context.Context) ([]byte, error) {
	return p.mergedCatalog.get(func() ([]byte, error) {
		return mergeEmbeddedAndExternal(
			ctx, p.embedded, p.readExternal, catalogFileName, true,
			func(data []byte, _ *catalogForMerge) error {
				WarnMultiDocumentCatalog(data, externalValidatorCatalog)
				return nil
			},
			mergeCatalogs,
		)
	})
}

// mergeCatalogs merges external catalog into embedded.
// Validators and scale entries with the same name are replaced by the
// external version. New entries from external are added.
func mergeCatalogs(embedded, external *catalogForMerge) *catalogForMerge {
	slog.Debug("starting catalog merge",
		"embedded_count", len(embedded.Validators),
		"external_count", len(external.Validators))

	// ValidatorCatalog uses a separate API domain and is explicitly outside
	// ADR-022. Preserve its existing advisory mismatch behavior until that
	// schema defines its own compatibility policy.
	if embedded.APIVersion != "" && external.APIVersion != "" && external.APIVersion != embedded.APIVersion {
		slog.Warn("external catalog has different API version",
			"embedded", embedded.APIVersion,
			"external", external.APIVersion)
	}

	merged := &catalogForMerge{
		APIVersion: embedded.APIVersion,
		Kind:       embedded.Kind,
		Metadata:   embedded.Metadata,
		Validators: mergeByName(embedded.Validators, external.Validators,
			func(v validatorEntry) string { return v.name }),
		Scale: mergeByName(embedded.Scale, external.Scale,
			func(v validatorEntry) string { return v.name }),
	}
	if embedded.APIVersion == "" && embedded.Kind == "" {
		// The base shipped no validator catalog, so the external one supplies
		// the document header.
		merged.APIVersion, merged.Kind, merged.Metadata = external.APIVersion, external.Kind, external.Metadata
	}
	return merged
}

// defaultEmbeddedProvider is the singleton embedded-data provider used as the
// nil-fallback by per-provider cache entry points (LoadMetadataStoreFor,
// GetComponentRegistryFor, GetCriteriaRegistryFor, GetManifestContentWithProvider).
// A fresh *EmbeddedDataProvider per nil-call would change the cache key on every
// access, defeating storeCache / registryCache and causing unbounded growth on
// the default path. Holding a single instance gives the cache a stable key.
var defaultEmbeddedProvider DataProvider = NewEmbeddedDataProvider(GetEmbeddedFS(), "")
