// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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
	stderrors "errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"aicr.run/pkg/bundler"
	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
)

// outputInsideCatalogNotice announces that writing generated output inside
// the --data directory, which adds files to the catalog a recipe's identity
// covers, stops being accepted.
var outputInsideCatalogNotice = deprecation.Notice{
	Subject:     "writing output inside the --data directory",
	Replacement: "an output path outside the --data directory",
	RemovedIn:   catalogRemovalRelease,
	Anchor:      "outputs-written-inside-the---data-directory",
}

// CheckOutputPath checks a path this Client's caller is about to write
// generated output to, such as a recipe file or a bundle directory, against
// the directory of a FilesystemSource or ExternalFilesystemSource. Output
// written inside that directory becomes part of the catalog, so the identity
// a recipe records (metadata.catalog) no longer matches the next read of it.
//
// The Client's own writers (MakeBundle, SignCatalog, WriteCNCFSubmission,
// CollectCNCFEvidence, the RenderCNCFEvidence methods and the
// EmitRecipeEvidence methods) call it for their output path. Call it before writing any other output derived from
// this Client, such as a serialized recipe.
//
// path is resolved as the filesystem resolves it, which follows a symlink
// before applying a ".." segment after it. Pass the path in the form the
// write uses: a writer that cleans the path first, as filepath.Abs, Clean and
// Join do, must pass the cleaned path.
//
// Through v1.x a path inside the directory logs a warning and a deprecation
// notice, and CheckOutputPath returns nil. From v2.0.0 it returns
// ErrCodeInvalidRequest. A Client with another source has no such directory
// and accepts every path. An empty path names the working directory.
//
// The directory is the one the Client opened when it was built. A directory
// that later replaces it at the same path is a different directory, and a
// path inside that one is not reported.
//
//nolint:unparam // the error result is the v2.0.0 contract; v1.x only warns.
func (c *Client) CheckOutputPath(path string) error {
	if c == nil || !pathInsideDir(c.catalogDir, path) {
		return nil
	}
	slog.Warn("output path is inside the --data directory; files written there join the catalog and change its recorded identity",
		"output", path, "dataDir", c.source.path)
	warnDeprecation(outputInsideCatalogNotice)
	return nil
}

// checkOutputDir is CheckOutputPath for a directory this Client's writers
// fill. They make the directory absolute or join file names onto it, which
// applies its ".." segments by name before the filesystem sees them, so the
// check is given the same absolute path.
func (c *Client) checkOutputDir(dir string) error {
	return c.CheckOutputPath(absoluteOutputDir(dir))
}

// absoluteOutputDir returns dir as an absolute path, or cleaned if the working
// directory is not known.
func absoluteOutputDir(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return filepath.Clean(dir)
	}
	return abs
}

// pointToEarlierBundle adds to err, when it refuses a catalog for a file that
// does not decode and that file lies in the output directory dir inside the
// catalog, that an earlier bundle there is read as part of the catalog. It
// returns any other err unchanged.
func (c *Client) pointToEarlierBundle(err error, dir string) error {
	dir = absoluteOutputDir(dir)
	refusal, ok := stderrors.AsType[*errors.StructuredError](err)
	if !ok || !pathInsideDir(c.catalogDir, dir) {
		return err
	}
	output, statErr := os.Stat(dir)
	files, _ := refusal.Context[bundler.UnreadableFilesContextKey].([]string)
	inOutput := func(name string) bool {
		return pathInsideDir(output, filepath.Join(c.catalogPath, name))
	}
	if statErr != nil || !slices.ContainsFunc(files, inOutput) {
		return err
	}
	return errors.NewWithContext(refusal.Code, refusal.Message+". The output directory of this run is inside the --data "+
		"directory. If it holds an earlier bundle, that bundle is read as part of the catalog. Remove it or move it out of "+
		"the --data directory, and write the new one outside that directory", refusal.Context)
}

// maxOutputPathLinks bounds the symlinks with missing targets that
// pathInsideDir follows, so a cycle of them ends.
const maxOutputPathLinks = 40

// pathInsideDir reports whether a write to path lands in the directory dir
// identifies, or below it.
// path need not exist. It is resolved as the filesystem would resolve it:
// symlinks are followed before a ".." segment is applied, and a symlink whose
// target does not exist yet is followed to that target. Each ancestor is then
// compared with dir by file identity rather than by name, so a symlinked or
// differently cased spelling of dir is recognized. A nil dir contains
// nothing.
func pathInsideDir(dir os.FileInfo, path string) bool {
	if dir == nil {
		return false
	}
	if !filepath.IsAbs(path) {
		wd, wdErr := os.Getwd()
		if wdErr != nil {
			return false
		}
		// Not filepath.Join: it would apply ".." before symlinks resolve.
		path = wd + string(filepath.Separator) + path
	}
	for range maxOutputPathLinks {
		existing := path
		for {
			if _, lstatErr := os.Lstat(existing); lstatErr == nil {
				break
			}
			parent := lexicalParent(existing)
			// A ".." below a missing directory cannot be resolved, so a
			// write to this path fails.
			if parent == existing || filepath.Base(existing) == ".." {
				return false
			}
			existing = parent
		}
		resolved, evalErr := filepath.EvalSymlinks(existing)
		if evalErr != nil {
			// existing is a symlink whose target is missing. A write
			// through it lands at or below the target, and nothing
			// below a missing target exists, so continue from the target.
			target, readErr := os.Readlink(existing)
			if readErr != nil {
				return false
			}
			if !filepath.IsAbs(target) {
				target = lexicalParent(existing) + string(filepath.Separator) + target
			}
			path = target
			continue
		}
		for {
			if info, statErr := os.Stat(resolved); statErr == nil && os.SameFile(dir, info) {
				return true
			}
			parent := filepath.Dir(resolved)
			if parent == resolved {
				return false
			}
			resolved = parent
		}
	}
	return false
}

// lexicalParent returns path without its last segment, leaving any ".."
// segments in place for the filesystem to resolve. The root is its own
// parent.
func lexicalParent(path string) string {
	trimmed := strings.TrimRight(path, string(filepath.Separator))
	i := strings.LastIndexByte(trimmed, filepath.Separator)
	if i <= 0 {
		return string(filepath.Separator)
	}
	return trimmed[:i]
}
