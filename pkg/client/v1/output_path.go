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
	"log/slog"
	"os"
	"path/filepath"

	"aicr.run/pkg/deprecation"
)

// outputInsideCatalogNotice announces that writing generated output inside
// the --data directory, which adds files to the catalog a recipe's identity
// covers, stops being accepted.
var outputInsideCatalogNotice = deprecation.Notice{
	Subject:     "writing output inside the --data directory",
	Replacement: "an output path outside the --data directory",
	RemovedIn:   "v2.0.0",
	Anchor:      "outputs-written-inside-the---data-directory",
}

// CheckOutputPath checks a path this Client's caller is about to write
// generated output to, such as a recipe file or a bundle directory, against
// the directory of a FilesystemSource or ExternalFilesystemSource. Output
// written inside that directory becomes part of the catalog, so the identity
// a recipe records (metadata.catalog) no longer matches the next read of it.
//
// The Client's own writers (MakeBundle, WriteCNCFSubmission, the
// RenderCNCFEvidence methods and the EmitRecipeEvidence methods) call it for
// their output directory. Call it before writing any other output derived
// from this Client, such as a serialized recipe.
//
// Through v1.x a path inside the directory logs a warning and a deprecation
// notice, and CheckOutputPath returns nil. From v2.0.0 it returns
// ErrCodeInvalidRequest. A Client with another source has no such directory
// and accepts every path. An empty path names the working directory.
//
//nolint:unparam // the error result is the v2.0.0 contract; v1.x only warns.
func (c *Client) CheckOutputPath(path string) error {
	if c == nil || !pathInsideDir(c.source.path, path) {
		return nil
	}
	slog.Warn("output path is inside the --data directory; files written there join the catalog and change its recorded identity",
		"output", path, "dataDir", c.source.path)
	warnDeprecation(outputInsideCatalogNotice)
	return nil
}

// pathInsideDir reports whether path is dir or lies below it. path need not
// exist. Its longest existing prefix has its symlinks resolved, and each
// ancestor is compared with dir by file identity rather than by name, so a
// symlinked or differently cased spelling of dir is recognized. A ".."
// segment is resolved before symlinks, and a symlink whose target does not
// exist is not followed. An empty dir, or one that cannot be read, contains
// nothing.
func pathInsideDir(dir, path string) bool {
	root, err := os.Stat(dir)
	if err != nil {
		return false
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	existing := abs
	for {
		if _, lstatErr := os.Lstat(existing); lstatErr == nil {
			break
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return false
		}
		existing = parent
	}
	if resolved, evalErr := filepath.EvalSymlinks(existing); evalErr == nil {
		existing = resolved
	}
	for {
		if info, statErr := os.Stat(existing); statErr == nil && os.SameFile(root, info) {
			return true
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			return false
		}
		existing = parent
	}
}
