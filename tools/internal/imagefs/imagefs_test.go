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

package imagefs

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	stderrors "errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	ociregistry "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"k8s.io/apimachinery/pkg/util/sets"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestRead(t *testing.T) {
	anonymousAuth(t)
	srv := httptest.NewServer(ociregistry.New(ociregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	img, err := crane.Image(map[string][]byte{"opt/a.txt": []byte("a")})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := name.ParseReference(host + "/op:1")
	if err != nil {
		t.Fatal(err)
	}
	if err = remote.Write(ref, img, remote.WithContext(t.Context())); err != nil {
		t.Fatal(err)
	}
	names := func(r io.Reader) ([]string, error) {
		var out []string
		tr := tar.NewReader(r)
		for {
			hdr, nextErr := tr.Next()
			if stderrors.Is(nextErr, io.EOF) {
				return out, nil
			}
			if nextErr != nil {
				return nil, nextErr
			}
			out = append(out, hdr.Name)
		}
	}

	got, err := Read(t.Context(), host+"/op:1", names)
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if strings.Join(got, ",") != "/opt/a.txt" {
		t.Errorf("Read() = %q, want [/opt/a.txt]", got)
	}

	tests := []struct {
		name  string
		image string
		read  func(io.Reader) ([]string, error)
		code  errors.ErrorCode
	}{
		{"unknown tag", host + "/op:9", names, errors.ErrCodeUnavailable},
		{"malformed reference", "UPPER/Case:tag", names, errors.ErrCodeInvalidRequest},
		{"read error", host + "/op:1", func(io.Reader) ([]string, error) {
			return nil, errors.New(errors.ErrCodeConflict, "read failed")
		}, errors.ErrCodeConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Read(t.Context(), tt.image, tt.read)
			errorstest.WantReportedCode(t, err, tt.code)
		})
	}

	for _, tt := range []struct {
		name string
		read func(io.Reader) ([]string, error)
	}{
		{"canceled once read returns", names},
		{"canceled before read consumes the stream", func(io.Reader) ([]string, error) { return nil, nil }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			_, err := Read(ctx, host+"/op:1", func(r io.Reader) ([]string, error) {
				out, err := tt.read(r)
				cancel()
				return out, err
			})
			errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
		})
	}

	t.Run("lower layer fails after the upper layer", func(t *testing.T) {
		lower, err := crane.Layer(map[string][]byte{"opt/lower.txt": []byte("l")})
		if err != nil {
			t.Fatal(err)
		}
		upper, err := crane.Layer(map[string][]byte{"opt/upper.txt": []byte("u")})
		if err != nil {
			t.Fatal(err)
		}
		layered, err := mutate.AppendLayers(empty.Image, lower, upper)
		if err != nil {
			t.Fatal(err)
		}
		lowerDigest, err := lower.Digest()
		if err != nil {
			t.Fatal(err)
		}
		registry := ociregistry.New(ociregistry.Logger(log.New(io.Discard, "", 0)))
		failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/blobs/"+lowerDigest.String()) {
				http.Error(w, "blob unknown", http.StatusNotFound)
				return
			}
			registry.ServeHTTP(w, r)
		}))
		t.Cleanup(failing.Close)
		layeredRef, err := name.ParseReference(strings.TrimPrefix(failing.URL, "http://") + "/layered:1")
		if err != nil {
			t.Fatal(err)
		}
		if err = remote.Write(layeredRef, layered, remote.WithContext(t.Context())); err != nil {
			t.Fatal(err)
		}
		_, err = Read(t.Context(), layeredRef.String(), names)
		errorstest.WantReportedCode(t, err, errors.ErrCodeUnavailable)
	})
}

type tarEntry struct {
	name, body, link string
	typ              byte
}

func reg(name, body string) tarEntry { return tarEntry{name: name, body: body, typ: tar.TypeReg} }

func tarStream(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Linkname: e.link, Typeflag: e.typ, Size: int64(len(e.body)), Mode: 0o644}
		if e.typ == tar.TypeXGlobalHeader {
			hdr = &tar.Header{Name: e.name, Typeflag: e.typ, PAXRecords: map[string]string{"comment": "x"}}
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// wantImageContext fails unless err carries image in its context.
func wantImageContext(t *testing.T, err error, image string) {
	t.Helper()
	se, ok := stderrors.AsType[*errors.StructuredError](err)
	if !ok || se.Context[imageContextKey] != image {
		t.Errorf("error %v does not carry image %q in its context", err, image)
	}
}

func TestFileFilter(t *testing.T) {
	dirs := []string{"d", "e"}
	invalid, unavailable := errors.ErrCodeInvalidRequest, errors.ErrCodeUnavailable
	dir := func(name string) tarEntry { return tarEntry{name: name, typ: tar.TypeDir} }
	tests := []struct {
		name    string
		dirs    []string // nil reads d and e
		entries []tarEntry
		keep    int // bytes of the stream to keep, or 0 for all of it
		want    map[string]string
		code    errors.ErrorCode
		msg     string
	}{
		{name: "files in two directories, at the caps", entries: []tarEntry{reg("d/a", "aaaa"), reg("e/b", "bbbb"), reg("x/big", "12345"), reg("a", "a"), reg("/b", "b")},
			want: map[string]string{"d/a": "aaaa", "e/b": "bbbb"}},
		{name: "file in a subdirectory", entries: []tarEntry{reg("d/a", "a"), reg("d/sub/c", "c")},
			want: map[string]string{"d/a": "a"}},
		{name: "sibling directory with the same prefix", entries: []tarEntry{reg("dd/a", "a"), reg("d-x/b", "b")},
			want: map[string]string{}},
		{name: "names with ./, a leading / and ..", dirs: []string{"./d", "../e", "/f/"}, entries: []tarEntry{reg("./d/a", "a"), reg("/e/b", "b"), reg("f/x/../c", "c")},
			want: map[string]string{"d/a": "a", "e/b": "b", "f/c": "c"}},
		{name: "links at a directory and above it", dirs: []string{"d", "a/b"}, entries: []tarEntry{{name: "d", link: "x", typ: tar.TypeSymlink}, {name: "a", link: "x", typ: tar.TypeSymlink}, reg("x/f", "f")},
			want: map[string]string{}},
		{name: "directory entry", entries: []tarEntry{dir("d/sub/"), reg("d/a", "a")},
			want: map[string]string{"d/a": "a"}},
		{name: "directory paths do not count toward the total", entries: []tarEntry{dir("d/aaaa"), dir("d/bbbb"), dir("d/cccc")},
			want: map[string]string{}},
		{name: "symlink under a directory", entries: []tarEntry{reg("d/a", "a"), {name: "d/l", link: "a", typ: tar.TypeSymlink}},
			code: invalid, msg: `"d/l" is not a regular file`},
		{name: "hard link under a directory", entries: []tarEntry{reg("d/a", "a"), {name: "e/h", link: "d/a", typ: tar.TypeLink}},
			code: invalid, msg: `"e/h" is not a regular file`},
		{name: "fifo under a directory", entries: []tarEntry{{name: "d/p", typ: tar.TypeFifo}},
			code: invalid, msg: `"d/p" is not a regular file`},
		{name: "symlink elsewhere", entries: []tarEntry{{name: "x/l", link: "/d/a", typ: tar.TypeSymlink}, reg("d/a", "a")},
			want: map[string]string{"d/a": "a"}},
		{name: "file over the cap, known from its header", entries: []tarEntry{reg("d/a", "aaaaa")}, keep: 514,
			code: invalid, msg: `"d/a" exceeds the file size limit`},
		{name: "total over the cap", entries: []tarEntry{reg("d/a", "aaaa"), reg("e/b", "bbbb"), reg("d/c", "c")},
			code: invalid, msg: `"d/c" brings the files over the total size limit`},
		{name: "empty files count their paths", entries: []tarEntry{reg("d/a", ""), reg("d/b", ""), reg("d/c", ""), reg("d/e", ""), reg("d/f", "")},
			code: invalid, msg: `"d/f" brings the files over the total size limit`},
		{name: "stream ends inside a header", entries: []tarEntry{reg("d/a", "a")}, keep: 100,
			code: unavailable, msg: "read image filesystem"},
		{name: "stream ends inside a file", entries: []tarEntry{reg("d/a", "aaaa")}, keep: 514,
			code: unavailable, msg: `read "d/a"`},
		{name: "directory with no files", dirs: []string{"none"}, entries: []tarEntry{reg("d/a", "a")},
			want: map[string]string{}},
		{name: "no directories", dirs: []string{}, code: invalid, msg: "no directories"},
		{name: "empty directory name", dirs: []string{"d", ""}, code: invalid, msg: `directory "" is empty or the image root`},
		{name: "directory that cleans to the root", dirs: []string{"d/.."}, code: invalid, msg: `directory "d/.." is empty or the image root`},
		{name: "slash names the root", dirs: []string{"/"}, code: invalid, msg: `directory "/" is empty or the image root`},
		{name: "dot names the root", dirs: []string{"."}, code: invalid, msg: `directory "." is empty or the image root`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stream := tarStream(t, tt.entries...)
			if tt.keep > 0 {
				stream = stream[:tt.keep]
			}
			if tt.dirs == nil {
				tt.dirs = dirs
			}
			f, err := newFileFilter(t.Context(), tt.dirs, map[string]any{imageContextKey: "img"})
			var got map[string][]byte
			if err == nil {
				if f.maxFile != 16<<20 || f.maxTotal != 64<<20 {
					t.Errorf("default caps = %d, %d, want 16 MiB, 64 MiB", f.maxFile, f.maxTotal)
				}
				f.maxFile, f.maxTotal = 4, 14
				got, err = f.read(bytes.NewReader(stream))
			}
			if tt.code != "" {
				errorstest.WantError(t, err, tt.code, tt.msg)
				wantImageContext(t, err, "img")
				return
			}
			if err != nil {
				t.Fatalf("read() error = %v", err)
			}
			if !maps.EqualFunc(got, tt.want, sameString) {
				t.Errorf("read() = %q, want %q", got, tt.want)
			}
		})
	}
}

// cancelOnRead calls cancel on every Read, then reads from r.
type cancelOnRead struct {
	cancel func()
	r      io.Reader
}

func (c cancelOnRead) Read(p []byte) (int, error) {
	c.cancel()
	return c.r.Read(p)
}

func TestFileFilterContext(t *testing.T) {
	stream := tarStream(t, reg("d/a", "aaaa")) // header, body and trailer blocks of 512 bytes
	boom := stderrors.New("boom")
	tests := []struct {
		name   string
		expire bool // the context's deadline passes before the walk
		stream func(cancel func()) io.Reader
		code   errors.ErrorCode
		msg    string
	}{
		{"canceled before the walk stops it at the first entry", false, func(cancel func()) io.Reader {
			cancel()
			return bytes.NewReader(tarStream(t, reg("d/a", "a"), tarEntry{name: "d/l", link: "a", typ: tar.TypeSymlink}))
		}, errors.ErrCodeCanceled, "read image filesystem"},
		{"deadline passed before the walk", true, func(func()) io.Reader { return bytes.NewReader(stream) }, errors.ErrCodeTimeout, "read image filesystem"},
		{"canceled inside a file", false, func(cancel func()) io.Reader {
			return io.MultiReader(bytes.NewReader(stream[:512]), cancelOnRead{cancel, iotest.ErrReader(boom)})
		}, errors.ErrCodeCanceled, `read "d/a"`},
		{"canceled before a clean end", false, func(cancel func()) io.Reader {
			return io.MultiReader(bytes.NewReader(stream[:1024]), cancelOnRead{cancel, bytes.NewReader(stream[1024:])})
		}, errors.ErrCodeCanceled, "read image filesystem"},
		{"stream hit a deadline", false, func(func()) io.Reader { return iotest.ErrReader(context.DeadlineExceeded) }, errors.ErrCodeTimeout, "read image filesystem"},
		{"stream canceled", false, func(func()) io.Reader { return iotest.ErrReader(context.Canceled) }, errors.ErrCodeCanceled, "read image filesystem"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deadline := time.Now().Add(time.Hour)
			if tt.expire {
				deadline = time.Now().Add(-time.Second)
			}
			ctx, cancel := context.WithDeadline(t.Context(), deadline)
			defer cancel()
			f, err := newFileFilter(ctx, []string{"d"}, map[string]any{imageContextKey: "img"})
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.read(tt.stream(cancel))
			errorstest.WantError(t, err, tt.code, tt.msg)
			wantImageContext(t, err, "img")
		})
	}
}

func TestFiles(t *testing.T) {
	anonymousAuth(t)
	srv := httptest.NewServer(ociregistry.New(ociregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	push := func(t *testing.T, tag string, layers ...v1.Layer) {
		t.Helper()
		img, err := mutate.AppendLayers(empty.Image, layers...)
		if err != nil {
			t.Fatal(err)
		}
		if err = crane.Push(img, host+"/op:"+tag, crane.WithContext(t.Context())); err != nil {
			t.Fatal(err)
		}
	}
	lower, err := crane.Layer(map[string][]byte{"var/s/a.yaml": []byte("lower"), "var/s/b.yaml": []byte("b")})
	if err != nil {
		t.Fatal(err)
	}
	upper, err := crane.Layer(map[string][]byte{
		"var/s/a.yaml": []byte("upper"), "var/i/k.yaml": []byte("k"),
		"var/s/sub/c.yaml": []byte("c"), "var/x.yaml": []byte("x"),
	})
	if err != nil {
		t.Fatal(err)
	}
	push(t, "1", lower, upper)
	push(t, "2", lower, tarLayer(t, tarEntry{name: "var/s/l.yaml", link: "a.yaml", typ: tar.TypeSymlink}))
	push(t, "3", lower, tarLayer(t, reg("/../x/a", "a")))
	push(t, "4", lower, tarLayer(t, tarEntry{name: "var/s/a.yaml", link: "../../../x", typ: tar.TypeSymlink}))
	push(t, "5", lower, tarLayer(t, tarEntry{name: "var/s/h", link: "var/s/b.yaml", typ: tar.TypeLink}))
	push(t, "6", lower, tarLayer(t, tarEntry{name: "/", link: "x", typ: tar.TypeSymlink}))
	push(t, "7", streamLayer(t, gnuSparse(t, "var/s/sparse", 4)), tarLayer(t, reg("var/s/.wh.sparse", "")))
	push(t, "esc1", lower, tarLayer(t, reg("../d/a\\b", "x")))
	push(t, "esc2", lower, tarLayer(t, reg("d\\..\\..\\x", "x")))
	push(t, "esc3", lower, tarLayer(t, reg("c:\\..\\..\\x", "x")))
	push(t, "esc4", lower, tarLayer(t, tarEntry{name: "..", link: "x", typ: tar.TypeSymlink}))
	push(t, "esc5", lower, tarLayer(t, reg("a/../..", "x")))

	got, err := Files(t.Context(), host+"/op:1", []string{"var/s", "/var/i"})
	if err != nil {
		t.Fatalf("Files() error = %v", err)
	}
	want := map[string]string{"var/s/a.yaml": "upper", "var/s/b.yaml": "b", "var/i/k.yaml": "k"}
	if !maps.EqualFunc(got, want, sameString) {
		t.Errorf("Files() = %q, want %q", got, want)
	}

	slashed := tarLayer(t, reg("/var/s/a.yaml", "lower"), reg("/var/s/b.yaml", "b"))
	linked := tarLayer(t, tarEntry{name: "var/s/l", link: "a.yaml", typ: tar.TypeSymlink}, reg("var/s/b.yaml", "b"))
	shadowedLink := tarLayer(t, tarEntry{name: "var/s", typ: tar.TypeDir}, tarEntry{name: "var/s", link: "x", typ: tar.TypeSymlink}, reg("var/s/b.yaml", "b"))
	symlink := func(name, target string) tarEntry { return tarEntry{name: name, link: target, typ: tar.TypeSymlink} }
	onlyB := map[string]string{"var/s/b.yaml": "b"}
	replaced := map[string]string{"var/s/a.yaml": "upper", "var/s/b.yaml": "b"}
	masks := []struct {
		name  string
		lower v1.Layer
		upper tarEntry
		want  map[string]string
	}{
		{"file over a file, with a leading /", lower, reg("/var/s/a.yaml", "upper"), replaced},
		{"file over a file spelled with a leading /", slashed, reg("var/s/a.yaml", "upper"), replaced},
		{"symlink over the directory", lower, symlink("var/s", "x"), map[string]string{}},
		{"symlink over the directory, with a leading /", lower, symlink("/var/s", "x"), map[string]string{}},
		{"symlink over a directory spelled with a leading /", slashed, symlink("var/s", "x"), map[string]string{}},
		{"escaping symlink over the directory", lower, symlink("var/s", "../../x"), map[string]string{}},
		{"escaping symlink over the directory, with a leading /", lower, symlink("/var/s", "../../x"), map[string]string{}},
		{"escaping hard link over the directory", lower, tarEntry{name: "var/s", link: "../../x", typ: tar.TypeLink}, map[string]string{}},
		{"link named like a whiteout", lower, symlink("var/s/.wh..opq", "x"), map[string]string{"var/s/a.yaml": "lower", "var/s/b.yaml": "b"}},
		{"link after a directory at the same path in one layer", shadowedLink, reg("x/y", ""), onlyB},
		{"global header named after the root", lower, tarEntry{name: "/", typ: tar.TypeXGlobalHeader}, map[string]string{"var/s/a.yaml": "lower", "var/s/b.yaml": "b"}},
		{"whiteout", lower, reg("var/s/.wh.a.yaml", ""), onlyB},
		{"whiteout with a leading /", lower, reg("/var/s/.wh.a.yaml", ""), onlyB},
		{"whiteout through ..", lower, reg("/var/x/../s/.wh.a.yaml", ""), onlyB},
		{"directory over a file, with a leading /", lower, tarEntry{name: "/var/s/a.yaml", typ: tar.TypeDir}, onlyB},
		{"whiteout over a file spelled with a leading /", slashed, reg("var/s/.wh.a.yaml", ""), onlyB},
		{"whiteout over a link", linked, reg("var/s/.wh.l", ""), onlyB},
		{"directory whiteout with a leading /", lower, reg("/var/.wh.s", ""), map[string]string{}},
		{"opaque directory", lower, reg("var/s/.wh..wh..opq", ""), map[string]string{}},
		{"opaque directory with a leading /", lower, reg("/var/s/.wh..wh..opq", ""), map[string]string{}},
		{"opaque root with a leading /", lower, reg("/.wh..wh..opq", ""), map[string]string{}},
	}
	wantFiles := func(t *testing.T, tag string, want map[string]string, layers ...v1.Layer) {
		t.Helper()
		push(t, tag, layers...)
		got, err := Files(t.Context(), host+"/op:"+tag, []string{"var/s"})
		if err != nil {
			t.Fatalf("Files() error = %v", err)
		}
		if !maps.EqualFunc(got, want, sameString) {
			t.Errorf("Files() = %q, want %q", got, want)
		}
	}
	for n, tt := range masks {
		t.Run(tt.name, func(t *testing.T) {
			wantFiles(t, fmt.Sprintf("mask%d", n), tt.want, tt.lower, tarLayer(t, tt.upper))
		})
	}
	// A whiteout hides only the layers below it, so a file it shares a layer
	// with survives in either order.
	for n, tt := range []struct {
		name  string
		upper []tarEntry
	}{
		{"whiteout before a replacement", []tarEntry{reg("var/s/.wh.a.yaml", ""), reg("var/s/a.yaml", "upper")}},
		{"whiteout with a leading / before a replacement", []tarEntry{reg("/var/s/.wh.a.yaml", ""), reg("var/s/a.yaml", "upper")}},
		{"replacement before a whiteout with a leading /", []tarEntry{reg("var/s/a.yaml", "upper"), reg("/var/s/.wh.a.yaml", "")}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wantFiles(t, fmt.Sprintf("same%d", n), replaced, lower, tarLayer(t, tt.upper...))
		})
	}
	// A non-directory hides the paths below it in the layers below, even when
	// a layer above recreates its path as a directory.
	recreated := tarLayer(t, tarEntry{name: "/var/s/", typ: tar.TypeDir}, reg("/var/s/c.yaml", "c"))
	for n, tt := range []struct {
		name   string
		middle tarEntry
		want   map[string]string
	}{
		{"directory recreated over a symlink", symlink("var/s", "x"), map[string]string{"var/s/c.yaml": "c"}},
		{"directory recreated over a file", reg("var/s", "f"), map[string]string{"var/s/c.yaml": "c"}},
		{"directory over a directory", tarEntry{name: "var/s", typ: tar.TypeDir}, map[string]string{"var/s/a.yaml": "lower", "var/s/b.yaml": "b", "var/s/c.yaml": "c"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wantFiles(t, fmt.Sprintf("recreated%d", n), tt.want, lower, tarLayer(t, tt.middle), recreated)
		})
	}
	// mutate.Extract keeps the first entry at a path in a layer.
	t.Run("link after a directory at the same path, under a recreated directory", func(t *testing.T) {
		wantFiles(t, "shadowed", map[string]string{"var/s/a.yaml": "lower", "var/s/b.yaml": "b", "var/s/c.yaml": "c"},
			lower, tarLayer(t, tarEntry{name: "var/s", typ: tar.TypeDir}, symlink("var/s", "x")), recreated)
	})

	// mutate.Extract rejects a relative name it takes for a Windows path.
	t.Run("names that look like Windows paths", func(t *testing.T) {
		push(t, "win", tarLayer(t, reg("/c:/a", "a"), reg("/c:/b", "b"), reg("/a\\b/c", "c"), reg("/\\w/f", "f"), reg("/d\\..\\c:/g", "g"), reg("/e/d\\..\\..\\..\\h", "h")),
			tarLayer(t, reg("c:/.wh.a", "")))
		got, err := Files(t.Context(), host+"/op:win", []string{"c:", "/a\\b", "\\w", "d\\..\\c:", "e"})
		if err != nil {
			t.Fatalf("Files() error = %v", err)
		}
		want := map[string]string{"c:/b": "b", "a\\b/c": "c", "\\w/f": "f", "d\\..\\c:/g": "g", "e/d\\..\\..\\..\\h": "h"}
		if !maps.EqualFunc(got, want, sameString) {
			t.Errorf("Files() = %q, want %q", got, want)
		}
	})
	// A parent mask and its children must get the same spelling.
	for n, tt := range []struct {
		name  string
		lower []tarEntry
		upper []tarEntry
		dirs  []string
		want  map[string]string
	}{
		{"symlink over a directory whose file name holds a backslash", []tarEntry{reg("d/a\\b", "x")}, []tarEntry{symlink("d", "x")}, []string{"d"},
			map[string]string{}},
		{"opaque directory over a file name that holds a backslash", []tarEntry{reg("/d/a\\b", "x")}, []tarEntry{reg("/d/.wh..wh..opq", "")}, []string{"d"},
			map[string]string{}},
		{"opaque root over drive and plain names", []tarEntry{reg("/c:/a", "a"), reg("/\\w/f", "f"), reg("var/s/a.yaml", "x")},
			[]tarEntry{reg("/.wh..wh..opq", ""), reg("c:/b", "b"), reg("var/s/b.yaml", "b")}, []string{"c:", "\\w", "var/s"},
			map[string]string{"c:/b": "b", "var/s/b.yaml": "b"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tag := fmt.Sprintf("winmask%d", n)
			push(t, tag, tarLayer(t, tt.lower...), tarLayer(t, tt.upper...))
			got, err := Files(t.Context(), host+"/op:"+tag, tt.dirs)
			if err != nil {
				t.Fatalf("Files() error = %v", err)
			}
			if !maps.EqualFunc(got, tt.want, sameString) {
				t.Errorf("Files() = %q, want %q", got, tt.want)
			}
		})
	}

	// A fetch from closed fails with ErrCodeUnavailable, so the "no
	// directories" case passes only when dirs are checked before the fetch.
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	tests := []struct {
		name  string
		image string
		dirs  []string
		code  errors.ErrorCode
		msg   string
	}{
		{"unknown tag", host + "/op:9", []string{"var/s"}, errors.ErrCodeUnavailable, "fetch image"},
		{"malformed reference", "UPPER/Case:tag", []string{"var/s"}, errors.ErrCodeInvalidRequest, "parse image reference"},
		{"link in a layer", host + "/op:2", []string{"var/s"}, errors.ErrCodeInvalidRequest, `"var/s/l.yaml" is not a regular file`},
		{"entry that leaves the root", host + "/op:3", []string{"var/s"}, errors.ErrCodeUnavailable, "unsafe tar path"},
		{"escaping link in a layer", host + "/op:4", []string{"var/s"}, errors.ErrCodeInvalidRequest, `"var/s/a.yaml" is not a regular file`},
		{"hard link in a layer", host + "/op:5", []string{"var/s"}, errors.ErrCodeInvalidRequest, `"var/s/h" is not a regular file`},
		{"root that is not a directory", host + "/op:6", []string{"var/s"}, errors.ErrCodeUnavailable, "the image root is not a directory"},
		{"sparse file masked by a layer above", host + "/op:7", []string{"var/s"}, errors.ErrCodeUnavailable, `"/var/s/sparse" is a sparse file`},
		{"name with a backslash that leaves the root", host + "/op:esc1", []string{"var/s"}, errors.ErrCodeUnavailable, "unsafe tar path"},
		{"backslash traversal that leaves the root", host + "/op:esc2", []string{"var/s"}, errors.ErrCodeUnavailable, "unsafe tar path"},
		{"drive name that leaves the root", host + "/op:esc3", []string{"var/s"}, errors.ErrCodeUnavailable, "unsafe tar path"},
		{"symlink named ..", host + "/op:esc4", []string{"var/s"}, errors.ErrCodeUnavailable, "unsafe tar path"},
		{"name that cleans to ..", host + "/op:esc5", []string{"var/s"}, errors.ErrCodeUnavailable, "unsafe tar path"},
		{"no directories", strings.TrimPrefix(closed.URL, "http://") + "/op:1", nil, errors.ErrCodeInvalidRequest, "no directories"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Files(t.Context(), tt.image, tt.dirs)
			errorstest.WantError(t, err, tt.code, tt.msg)
			wantImageContext(t, err, tt.image)
		})
	}
}

// TestFilesVerifiesLayers serves a layer blob with one byte changed that only
// reading the layer to its end finds. A changed gzip trailer fails the gzip
// check, and a changed gzip header time only the layer digest.
func TestFilesVerifiesLayers(t *testing.T) {
	anonymousAuth(t)
	layer, err := crane.Layer(map[string][]byte{"d/a": []byte("a")})
	if err != nil {
		t.Fatal(err)
	}
	digest, err := layer.Digest()
	if err != nil {
		t.Fatal(err)
	}
	rc, err := layer.Compressed()
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close() // read-only stream
	blob, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	// The upper layer replaces every lower file, so the lower layer adds
	// nothing to the result and must still be verified.
	upper, err := crane.Layer(map[string][]byte{"d/a": []byte("upper")})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name   string
		layers []v1.Layer
		offset int
		cause  string
	}{
		{"gzip trailer", []v1.Layer{layer}, len(blob) - 1, "gzip: invalid checksum"},
		{"gzip header time", []v1.Layer{layer}, 4, "error verifying sha256 checksum"},
		{"lower layer under a valid upper layer", []v1.Layer{layer, upper}, 4, "error verifying sha256 checksum"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			changed := slices.Clone(blob)
			changed[tt.offset] ^= 0xff
			registry := ociregistry.New(ociregistry.Logger(log.New(io.Discard, "", 0)))
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/blobs/"+digest.String()) {
					_, _ = w.Write(changed)
					return
				}
				registry.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)
			img, err := mutate.AppendLayers(empty.Image, tt.layers...)
			if err != nil {
				t.Fatal(err)
			}
			image := strings.TrimPrefix(srv.URL, "http://") + "/op:1"
			if err = crane.Push(img, image, crane.WithContext(t.Context())); err != nil {
				t.Fatal(err)
			}
			_, err = Files(t.Context(), image, []string{"d"})
			errorstest.WantError(t, err, errors.ErrCodeUnavailable, "extract image")
			if err != nil && !strings.Contains(err.Error(), tt.cause) {
				t.Errorf("error = %v, want its cause to contain %q", err, tt.cause)
			}
		})
	}
}

// failAfter fails any write that would take the total written past n bytes.
type failAfter struct{ n int }

func (w *failAfter) Write(p []byte) (int, error) {
	if len(p) > w.n {
		return 0, stderrors.New("write failed")
	}
	w.n -= len(p)
	return len(p), nil
}

func TestRootedNames(t *testing.T) {
	long := strings.Repeat("p", 120) + "/f"
	// Both fit USTAR as written, and the rewritten target does not.
	longDir, longTarget := strings.Repeat("q", 60), strings.Repeat("r", 50)
	symlink := func(name, target string) tarEntry { return tarEntry{name: name, link: target, typ: tar.TypeSymlink} }
	stream := tarStream(t, reg("/d/a", "aaaa"), reg("/d/.wh.gone", ""), reg("d/.wh.gone", ""), tarEntry{name: "/", typ: tar.TypeDir}, reg("./x", "x"), reg("/"+long, "f"),
		symlink("/d/l", "a"), symlink("/d/up", "../../x"), symlink("/d/abs", "/../y"), symlink("/d/t", "s/../value"), symlink("/d/e", ""),
		symlink(longDir+"/l", longTarget), reg("c:/x", "x"), reg("/a\\b", "y"), reg("/\\lead", "z"), reg("/.wh.c:", ""), reg("/.wh.\\gone", ""),
		tarEntry{name: "/e/h", link: "d/a", typ: tar.TypeLink}, tarEntry{name: "/", typ: tar.TypeXGlobalHeader}, symlink("/bin", "usr/bin"))
	var out bytes.Buffer
	upperDirNames := []string{"/d/a", "/bin", "/d/x"}
	upperDirs := sets.New(upperDirNames...)
	if err := rootedNames(t.Context(), bytes.NewReader(stream), &out, upperDirs); err != nil {
		t.Fatalf("rootedNames() error = %v", err)
	}
	if want := sets.New("/d/a", "/bin", "/d/x", "/"); !upperDirs.Equal(want) {
		t.Errorf("upperDirs = %q, want %q", sets.List(upperDirs), sets.List(want))
	}
	outLen := out.Len()
	var got []string
	tr := tar.NewReader(&out)
	for {
		hdr, err := tr.Next()
		if stderrors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Linkname != "" {
			got = append(got, hdr.Name+"->"+hdr.Linkname)
			continue
		}
		got = append(got, hdr.Name+"="+string(body))
	}
	opq := func(name string) string { return name + "/.wh..wh..opq=" }
	want := []string{"/d/a=aaaa", "/=", "/x=x", "/" + long + "=f", "/d/l->/d/a", "/d/up->/d/../../x", "/d/abs->/../y", "/d/t->/d/s/../value", "/d/e=",
		"/" + longDir + "/l->/" + longDir + "/" + longTarget, "/c:/x=x", "/a\\b=y", "/\\lead=z", "/e/h->/d/a", "/bin->/usr/bin",
		opq("/d/a"), "/d/.wh.gone=", "/.wh.c:=", "/.wh.\\gone=", opq("/bin")}
	if !slices.Equal(got, want) {
		t.Errorf("entries = %q, want %q", got, want)
	}

	t.Run("header-only entries with a size", func(t *testing.T) {
		var in, out bytes.Buffer
		tw := tar.NewWriter(&in)
		for _, hdr := range []*tar.Header{
			{Name: "d/", Typeflag: tar.TypeDir, Size: 4096, Mode: 0o755},
			{Name: "d/l", Linkname: "../../x", Typeflag: tar.TypeSymlink, Size: 7, Mode: 0o777},
			{Name: "d/p", Typeflag: tar.TypeFifo, Size: 7, Mode: 0o644},
			{Name: "d/c", Typeflag: tar.TypeChar, Size: 7, Mode: 0o644},
			{Name: "d/b", Typeflag: tar.TypeBlock, Size: 7, Mode: 0o644},
		} {
			if err := tw.WriteHeader(hdr); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := rootedNames(t.Context(), &in, &out, sets.New[string]()); err != nil {
			t.Fatalf("rootedNames() error = %v", err)
		}
		tr := tar.NewReader(&out)
		entries := 0
		for {
			hdr, err := tr.Next()
			if stderrors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			entries++
			if hdr.Size != 0 {
				t.Errorf("%s size = %d, want 0", hdr.Name, hdr.Size)
			}
		}
		if entries != 5 {
			t.Errorf("entries = %d, want 5", entries)
		}
	})
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, cancelExpired := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelExpired()
	midCopy, cancelMidCopy := context.WithCancel(t.Context())
	defer cancelMidCopy()
	midDrain, cancelMidDrain := context.WithCancel(t.Context())
	defer cancelMidDrain()
	tests := []struct {
		name string
		ctx  context.Context
		r    io.Reader
		w    io.Writer
		code errors.ErrorCode
		msg  string
	}{
		{"canceled", canceled, bytes.NewReader(stream), io.Discard, errors.ErrCodeCanceled, "read layer"},
		{"deadline passed", expired, bytes.NewReader(stream), io.Discard, errors.ErrCodeTimeout, "read layer"},
		{"canceled inside an entry", midCopy, io.MultiReader(bytes.NewReader(stream[:512]), cancelOnRead{cancelMidCopy, iotest.OneByteReader(bytes.NewReader(stream[512:]))}),
			io.Discard, errors.ErrCodeCanceled, `copy layer entry "/d/a"`},
		{"stream ends inside a header", t.Context(), bytes.NewReader(stream[:100]), io.Discard, errors.ErrCodeUnavailable, "read layer"},
		{"layer fails after its footer", t.Context(), io.MultiReader(bytes.NewReader(stream), iotest.ErrReader(stderrors.New("bad digest"))),
			io.Discard, errors.ErrCodeUnavailable, "finish layer"},
		{"canceled after the footer", midDrain, io.MultiReader(bytes.NewReader(stream), cancelOnRead{cancelMidDrain, bytes.NewReader([]byte("trailing"))}),
			io.Discard, errors.ErrCodeCanceled, "finish layer"},
		{"symlink at the root", t.Context(), bytes.NewReader(tarStream(t, symlink("/", "x"))), io.Discard, errors.ErrCodeUnavailable, "the image root is not a directory"},
		{"regular file at the root", t.Context(), bytes.NewReader(tarStream(t, reg(".", "x"))), io.Discard, errors.ErrCodeUnavailable, "the image root is not a directory"},
		{"hard link at the root", t.Context(), bytes.NewReader(tarStream(t, tarEntry{name: "/", link: "x", typ: tar.TypeLink})), io.Discard,
			errors.ErrCodeUnavailable, "the image root is not a directory"},
		{"old GNU sparse entry", t.Context(), bytes.NewReader(gnuSparse(t, "/d/s", 4)), io.Discard, errors.ErrCodeUnavailable, `"/d/s" is a sparse file`},
		{"sparse entry named like a whiteout", t.Context(), bytes.NewReader(gnuSparse(t, "/d/.wh.a", 4)), io.Discard, errors.ErrCodeUnavailable, `"/d/.wh.a" is a sparse file`},
		{"PAX sparse entry", t.Context(), bytes.NewReader(paxSparse(t, "/d/p")), io.Discard, errors.ErrCodeUnavailable, `"/d/p" is a sparse file`},
		{"header write fails", t.Context(), bytes.NewReader(stream), &failAfter{0}, errors.ErrCodeUnavailable, `copy layer entry "/d/a"`},
		{"body write fails", t.Context(), bytes.NewReader(stream), &failAfter{512}, errors.ErrCodeUnavailable, `copy layer entry "/d/a"`},
		{"whiteout write fails", t.Context(), bytes.NewReader(stream), &failAfter{outLen - 1536}, errors.ErrCodeUnavailable, "finish layer"},
		{"footer write fails", t.Context(), bytes.NewReader(stream), &failAfter{outLen - 1024}, errors.ErrCodeUnavailable, "finish layer"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errorstest.WantError(t, rootedNames(tt.ctx, tt.r, tt.w, sets.New(upperDirNames...)), tt.code, tt.msg)
		})
	}
}

// gnuSparse returns a tar stream holding one old GNU sparse entry of size
// bytes that is all hole, which archive/tar cannot write.
func gnuSparse(t *testing.T, name string, size uint64) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeGNUSparse, Mode: 0o644, Format: tar.FormatGNU}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	blk := buf.Bytes()[:512]
	realSize := blk[483:495] // GNU realsize field, base-256 encoded
	clear(realSize)
	realSize[0] = 0x80
	binary.BigEndian.PutUint64(realSize[4:], size)
	copy(blk[148:156], "        ")
	var sum int
	for _, b := range blk {
		sum += int(b)
	}
	copy(blk[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return buf.Bytes()
}

// paxSparse returns a tar stream holding one PAX 0.1 sparse entry of 4 bytes
// that is all hole. archive/tar drops GNU.sparse records when it writes, so it
// writes GNX.sparse ones and renames them.
func paxSparse(t *testing.T, name string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	records := map[string]string{"GNX.sparse.major": "0", "GNX.sparse.minor": "1", "GNX.sparse.numblocks": "0", "GNX.sparse.size": "4"}
	if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, PAXRecords: records}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return bytes.ReplaceAll(buf.Bytes(), []byte("GNX.sparse."), []byte("GNU.sparse."))
}

type layersFail struct{ v1.Image }

func (layersFail) Layers() ([]v1.Layer, error) { return nil, stderrors.New("no layers") }

func TestRootedImageLayersError(t *testing.T) {
	_, err := rootedImage{Image: layersFail{}, ctx: t.Context()}.Layers()
	errorstest.WantError(t, err, errors.ErrCodeUnavailable, "list image layers")
}

// TestRootedImageContext reads a layer of an image whose context is done.
func TestRootedImageContext(t *testing.T) {
	img, err := mutate.AppendLayers(empty.Image, tarLayer(t, reg("d/a", "a")))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	layers, err := rootedImage{Image: img, ctx: ctx}.Layers()
	if err != nil {
		t.Fatal(err)
	}
	rc, err := layers[0].Uncompressed()
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close() // read-only stream
	_, err = io.ReadAll(rc)
	errorstest.WantError(t, err, errors.ErrCodeCanceled, "read layer")
}

// anonymousAuth points authn.DefaultKeychain at empty config directories, so
// a test reaches its registry without the host's credential helpers.
func anonymousAuth(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "DOCKER_CONFIG", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR"} {
		t.Setenv(key, dir)
	}
	t.Setenv("REGISTRY_AUTH_FILE", filepath.Join(dir, "auth.json"))
}

// tarLayer returns a layer holding entries.
func tarLayer(t *testing.T, entries ...tarEntry) v1.Layer {
	t.Helper()
	return streamLayer(t, tarStream(t, entries...))
}

// streamLayer returns a layer holding the tar stream b.
func streamLayer(t *testing.T, b []byte) v1.Layer {
	t.Helper()
	l, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil })
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func sameString(b []byte, s string) bool { return string(b) == s }
