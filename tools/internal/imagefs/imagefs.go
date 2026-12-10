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

// Package imagefs reads the filesystem of a container image from its registry.
package imagefs

import (
	"archive/tar"
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"k8s.io/apimachinery/pkg/util/sets"

	"aicr.run/pkg/errors"
)

const (
	readTimeout     = 10 * time.Minute
	imageContextKey = "image"
)

// maxFileBytes caps one file Files returns, and maxTotalBytes those files
// together with the paths of the entries directly under the directories read.
const (
	maxFileBytes  = 16 << 20
	maxTotalBytes = 64 << 20
)

// Read calls read with the flattened filesystem of the linux/amd64 variant of
// image, as a tar stream, and returns its result. The fetch and read together
// are bounded by a timeout. A malformed reference is an ErrCodeInvalidRequest
// error, and a failed fetch, or a layer that fails after read returns, an
// ErrCodeUnavailable one. An error from read, including a layer failure read
// sees, is returned unchanged.
func Read[T any](ctx context.Context, image string, read func(io.Reader) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()

	var zero T
	errCtx := map[string]any{imageContextKey: image}
	ref, err := name.ParseReference(image)
	if err != nil {
		return zero, errors.WrapWithContext(errors.ErrCodeInvalidRequest, "parse image reference", err, errCtx)
	}
	img, err := remote.Image(ref,
		remote.WithContext(ctx),
		remote.WithAuthFromKeychain(authn.DefaultKeychain),
		remote.WithPlatform(v1.Platform{OS: "linux", Architecture: "amd64"}))
	if err != nil {
		return zero, errors.WrapWithContext(errors.ErrCodeUnavailable, "fetch image", err, errCtx)
	}
	rc := mutate.Extract(img)
	defer rc.Close() // read-only stream
	out, err := read(rc)
	if err != nil {
		return zero, err
	}
	// Extract ends the tar stream before it reports a failed layer, so a
	// reader that stops at the tar footer sees only the layers before it.
	if _, err = io.Copy(io.Discard, rc); err != nil {
		return zero, errors.WrapWithContext(errors.ErrCodeUnavailable, "extract image", err, errCtx)
	}
	return out, nil
}

// Files returns the regular files directly under each of dirs in the
// linux/amd64 variant of image, keyed by cleaned path relative to the image
// root, such as var/run/ko/a.yaml. Paths in dirs and in the image are cleaned
// the same way, so ./a, /a and a name one directory. A directory with no files
// adds nothing to the result. Where layers hold the same path, the entry comes
// from the topmost one. Files follows no links. A directory reached through a
// link holds no files, and Read can omit a relative link whose target leaves
// the image root, so Files does not always report one under dirs.
//
// The timeout and errors are as for Read, plus an ErrCodeInvalidRequest error
// when:
//   - dirs is empty, or a name in it is empty or cleans to the image root;
//   - an entry directly under one of dirs is neither a regular file nor a
//     directory, such as a link;
//   - a file directly under dirs exceeds 16 MiB, or those files and the paths
//     of the entries directly under dirs together exceed 64 MiB.
//
// A filesystem that fails while it is read is an ErrCodeUnavailable error,
// or an ErrCodeCanceled or ErrCodeTimeout one when ctx is done or the tar
// stream fails with a context error. A layer that fails after the stream ends
// is reported by Read, as ErrCodeUnavailable even at Read's own timeout.
func Files(ctx context.Context, image string, dirs []string) (map[string][]byte, error) {
	f, err := newFileFilter(ctx, dirs, map[string]any{imageContextKey: image})
	if err != nil {
		return nil, err
	}
	return Read(ctx, image, f.read)
}

// fileFilter selects the regular files directly under dirs from a tar stream.
type fileFilter struct {
	ctx      context.Context
	dirs     sets.Set[string]
	maxFile  int64
	maxTotal int64
	errCtx   map[string]any
}

func newFileFilter(ctx context.Context, dirs []string, errCtx map[string]any) (*fileFilter, error) {
	if len(dirs) == 0 {
		return nil, errors.NewWithContext(errors.ErrCodeInvalidRequest, "no directories to read", errCtx)
	}
	f := &fileFilter{ctx: ctx, dirs: sets.New[string](), maxFile: maxFileBytes, maxTotal: maxTotalBytes, errCtx: errCtx}
	for _, d := range dirs {
		clean := cleanPath(d)
		if clean == "" {
			return nil, f.invalid("directory %q is empty or the image root", d)
		}
		f.dirs.Insert(clean)
	}
	return f, nil
}

func (f *fileFilter) read(r io.Reader) (map[string][]byte, error) {
	files := map[string][]byte{}
	seen := sets.New[string]()
	var total int64
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if stderrors.Is(err, io.EOF) && f.ctx.Err() == nil {
			return files, nil
		}
		if err != nil || f.ctx.Err() != nil {
			return nil, f.failed("read image filesystem", err)
		}
		file := cleanPath(hdr.Name)
		// mutate.Extract writes the topmost layer's entry first but keeps a
		// leading /, so /d/a and d/a can both reach here.
		if !f.dirs.Has(path.Dir(file)) || seen.Has(file) {
			continue
		}
		seen.Insert(file)
		size := int64(len(file))
		if hdr.Typeflag != tar.TypeDir {
			if hdr.Typeflag != tar.TypeReg {
				return nil, f.invalid("%q is not a regular file", file)
			}
			if hdr.Size > f.maxFile {
				return nil, f.invalid("%q exceeds the file size limit", file)
			}
			size += hdr.Size
		}
		if total += size; total > f.maxTotal {
			return nil, f.invalid("%q brings the files over the total size limit", file)
		}
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		// tr yields at most hdr.Size bytes, which is within f.maxFile.
		data, err := io.ReadAll(tr)
		if err != nil {
			return nil, f.failed(fmt.Sprintf("read %q", file), err)
		}
		files[file] = data
	}
}

// failed returns the error for a stream that failed with err while reading
// what, or that stopped because f.ctx is done.
func (f *fileFilter) failed(what string, err error) error {
	if ctxErr := f.ctx.Err(); ctxErr != nil {
		err = ctxErr
	}
	if stderrors.Is(err, context.Canceled) || stderrors.Is(err, context.DeadlineExceeded) {
		return errors.WrapCtxErrWithContext(err, errors.ErrCodeTimeout, what, f.errCtx)
	}
	return errors.WrapWithContext(errors.ErrCodeUnavailable, what, err, f.errCtx)
}

func (f *fileFilter) invalid(format string, args ...any) error {
	return errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(format, args...), f.errCtx)
}

// cleanPath returns name cleaned and relative to the image root, or "" when
// name is empty or cleans to the root.
func cleanPath(name string) string {
	return strings.TrimPrefix(path.Clean("/"+name), "/")
}
