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
// together with their paths.
const (
	maxFileBytes  = 16 << 20
	maxTotalBytes = 64 << 20
)

// Read calls read with the flattened filesystem of the linux/amd64 variant of
// image, as a tar stream, and returns its result. Each entry name gets one
// spelling before layers are merged, relative to the image root unless
// mutate.Extract would take that for a Windows path, so /a in an upper layer
// masks a in a lower one. An entry whose name leaves the root, a
// non-directory entry at the root, or a sparse file fails Read. A whiteout
// hides only the layers below it, whatever its order in its own layer. Link
// targets are made absolute, resolving to the same file, so a link masks the
// layers below it wherever it points. The fetch and read together are bounded
// by a timeout.
//
// A malformed reference is an ErrCodeInvalidRequest error, and a failed fetch,
// or a layer failure reported after read returns, an ErrCodeUnavailable one.
// An error from read, including a layer failure read sees, is returned
// unchanged.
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
	rc := mutate.Extract(relativeImage{Image: img, ctx: ctx})
	defer rc.Close() // read-only stream
	out, err := read(rc)
	if err != nil {
		return zero, err
	}
	// Extract writes the tar footer when a layer fails between entries, so a
	// reader that stops at the footer gets io.EOF instead of the error.
	if _, err = io.Copy(io.Discard, rc); err != nil {
		return zero, errors.WrapWithContext(errors.ErrCodeUnavailable, "extract image", err, errCtx)
	}
	return out, nil
}

// relativeImage is an image whose layers name their entries relative to the
// image root. mutate.Extract matches a whiteout or a replaced path by name, so
// a leading / would keep a layer from masking the same path below it.
type relativeImage struct {
	v1.Image
	ctx context.Context
}

func (i relativeImage) Layers() ([]v1.Layer, error) {
	layers, err := i.Image.Layers()
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeUnavailable, "list image layers", err)
	}
	out := make([]v1.Layer, len(layers))
	for n, l := range layers {
		out[n] = relativeLayer{Layer: l, ctx: i.ctx}
	}
	return out, nil
}

type relativeLayer struct {
	v1.Layer
	ctx context.Context
}

func (l relativeLayer) Uncompressed() (io.ReadCloser, error) {
	rc, err := l.Layer.Uncompressed()
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeUnavailable, "read layer", err)
	}
	pr, pw := io.Pipe()
	go func() {
		defer rc.Close() // read-only stream
		pw.CloseWithError(relativeNames(l.ctx, rc, pw))
	}()
	return pr, nil
}

// relativeNames copies the tar stream r to w with leading slashes stripped
// from each entry name and the result cleaned, unless mutate.Extract would
// then take it for a Windows path, each link target made absolute, the size
// of each entry with no body zeroed, global headers dropped, and whiteouts
// moved after the layer's other entries. It reads r to
// its end. A non-directory entry at the root, a sparse file, or a failed read
// or write is an ErrCodeUnavailable error, and a done ctx an ErrCodeCanceled
// or ErrCodeTimeout one.
func relativeNames(ctx context.Context, r io.Reader, w io.Writer) error {
	fail := func(msg string, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.WrapCtxErr(ctxErr, errors.ErrCodeTimeout, msg)
		}
		return errors.Wrap(errors.ErrCodeUnavailable, msg, err)
	}
	r = ctxReader{ctx: ctx, r: r}
	tr := tar.NewReader(r)
	tw := tar.NewWriter(w)
	var whiteouts []string
	deferred := sets.New[string]()
	for {
		hdr, err := tr.Next()
		if stderrors.Is(err, io.EOF) {
			// The layer checks its digest only once it is read to the end.
			if _, err = io.Copy(io.Discard, r); err == nil {
				for _, name := range whiteouts {
					if err = tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Format: tar.FormatPAX}); err != nil {
						break
					}
				}
			}
			if err == nil {
				err = tw.Close()
			}
			if err != nil {
				return fail("finish layer", err)
			}
			return nil
		}
		if err != nil {
			return fail("read layer", err)
		}
		// A global header describes no file. Passed on, it would fail the
		// root check below or be recorded by mutate.Extract as a file.
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		// Stripping before cleaning keeps /../x outside the root, so
		// mutate.Extract rejects it.
		hdr.Name = path.Clean(strings.TrimLeft(hdr.Name, "/"))
		if windowsLike(hdr.Name) {
			hdr.Name = "/" + hdr.Name
		}
		hdr.Format = tar.FormatPAX
		// mutate.Extract masks every later entry under a non-directory root.
		if hdr.Name == "." && hdr.Typeflag != tar.TypeDir {
			return errors.New(errors.ErrCodeUnavailable, "the image root is not a directory")
		}
		// tr yields a sparse file's holes without reading r, so copying one
		// would not be bounded by the layer, even where a layer above masks it.
		if isSparse(hdr) {
			return errors.New(errors.ErrCodeUnavailable, fmt.Sprintf("%q is a sparse file", hdr.Name))
		}
		// A whiteout hides only the layers below, but mutate.Extract also
		// skips a later entry at its path in the same layer.
		if strings.HasPrefix(path.Base(hdr.Name), ".wh.") {
			names := []string{hdr.Name}
			// The root holds both relative and windowsLike rooted names,
			// so an opaque root is marked in both spellings.
			if hdr.Name == ".wh..wh..opq" {
				names = append(names, "/.wh..wh..opq")
			}
			for _, name := range names {
				if !deferred.Has(name) {
					deferred.Insert(name)
					whiteouts = append(whiteouts, name)
				}
			}
			continue
		}
		// Links, devices, directories and FIFOs have no body whatever Size
		// says, and both io.CopyN below and mutate.Extract copy Size bytes.
		switch hdr.Typeflag {
		case tar.TypeSymlink, tar.TypeLink:
			// mutate.Extract drops a link whose relative target it judges to
			// leave the root, so the link would not mask the layers below.
			hdr.Linkname = linkTarget(hdr)
			fallthrough
		case tar.TypeChar, tar.TypeBlock, tar.TypeDir, tar.TypeFifo:
			hdr.Size = 0
		}
		if err = tw.WriteHeader(hdr); err == nil {
			_, err = io.CopyN(tw, tr, hdr.Size)
		}
		if err != nil {
			return fail(fmt.Sprintf("copy layer entry %q", hdr.Name), err)
		}
	}
}

// linkTarget returns the target of the link hdr as an absolute path that
// resolves to the same file. A symlink's relative target is prefixed with the
// link's directory and keeps every component, since a .. after another
// symlink resolves against that symlink's target. A hard link's target names
// an entry from the root. An empty or absolute target is returned unchanged.
func linkTarget(hdr *tar.Header) string {
	target := hdr.Linkname
	if target == "" || path.IsAbs(target) {
		return target
	}
	if dir := path.Dir(hdr.Name); hdr.Typeflag == tar.TypeSymlink && dir != "." {
		target = dir + "/" + target
	}
	return "/" + target
}

// windowsLike reports whether mutate.Extract would reject the relative name
// only as a Windows path, because it starts with a backslash or a drive such
// as c:, and would accept it with a leading slash. Every ancestor of such a
// name starts the same way, so it gets the same spelling. A name that leaves
// the root once Extract reads a backslash as a separator is not windowsLike,
// so Extract still rejects it. A whiteout is judged by the path it removes.
func windowsLike(name string) bool {
	if clean := path.Clean(strings.ReplaceAll(name, `\`, "/")); clean == ".." || strings.HasPrefix(clean, "../") {
		return false
	}
	target := path.Join(path.Dir(name), strings.TrimPrefix(path.Base(name), ".wh."))
	return strings.HasPrefix(target, `\`) ||
		len(target) >= 2 && target[1] == ':' && ('a' <= target[0] && target[0] <= 'z' || 'A' <= target[0] && target[0] <= 'Z')
}

// isSparse reports whether hdr is a GNU sparse file, in the old format or in
// PAX records.
func isSparse(hdr *tar.Header) bool {
	if hdr.Typeflag == tar.TypeGNUSparse {
		return true
	}
	for key := range hdr.PAXRecords {
		if strings.HasPrefix(key, "GNU.sparse.") {
			return true
		}
	}
	return false
}

// ctxReader fails every read once ctx is done.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// Files returns the regular files directly under each of dirs in the
// linux/amd64 variant of image, keyed by cleaned path relative to the image
// root, such as var/run/ko/a.yaml. Names in dirs and in the image are both
// read relative to the root, so ./a, /a and a name one directory. A name in
// dirs resolves .. against the root, and an image entry that would leave the
// root fails Read. A directory with no files adds nothing to the result.
// Where layers hold the same path, the entry comes from the topmost one.
// Files follows no links, so a directory reached through a link holds no
// files.
//
// The timeout and errors are as for Read, plus an ErrCodeInvalidRequest error
// when:
//   - dirs is empty, or a name in it is empty or cleans to the image root;
//   - an entry directly under one of dirs is neither a regular file nor a
//     directory, such as a link;
//   - a file directly under dirs exceeds 16 MiB, or those files and their
//     paths together exceed 64 MiB.
//
// A filesystem that fails while it is read is an ErrCodeUnavailable error,
// or an ErrCodeCanceled or ErrCodeTimeout one when ctx is done or the tar
// stream fails with a context error. A layer failure reported after the tar
// stream ends is returned by Read as ErrCodeUnavailable, even at Read's own
// timeout.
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
		if !f.dirs.Has(path.Dir(file)) || hdr.Typeflag == tar.TypeDir {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			return nil, f.invalid("%q is not a regular file", file)
		}
		if hdr.Size > f.maxFile {
			return nil, f.invalid("%q exceeds the file size limit", file)
		}
		if total += int64(len(file)) + hdr.Size; total > f.maxTotal {
			return nil, f.invalid("%q brings the files over the total size limit", file)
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

// cleanPath returns name cleaned and relative to the image root, with ..
// resolved against the root, or "" when name is empty or cleans to the root.
func cleanPath(name string) string {
	return strings.TrimPrefix(path.Clean("/"+name), "/")
}
