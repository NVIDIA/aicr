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
	stderrors "errors"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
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

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestRead(t *testing.T) {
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
	if strings.Join(got, ",") != "opt/a.txt" {
		t.Errorf("Read() = %q, want [opt/a.txt]", got)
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
		{name: "path written twice keeps the first entry", entries: []tarEntry{reg("/d/a", "up"), reg("d/a", "low"), {name: "./d/a", link: "x", typ: tar.TypeSymlink}, dir("d/a")},
			want: map[string]string{"d/a": "up"}},
		{name: "directory over a file at the same path", entries: []tarEntry{dir("/d/a"), reg("d/a", "low")},
			want: map[string]string{}},
		{name: "directory entry", entries: []tarEntry{dir("d/sub/"), reg("d/a", "a")},
			want: map[string]string{"d/a": "a"}},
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
		{name: "directory entries count their paths", entries: []tarEntry{dir("d/aaaa"), dir("d/bbbb"), dir("d/cccc")},
			code: invalid, msg: `"d/cccc" brings the files over the total size limit`},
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
	srv := httptest.NewServer(ociregistry.New(ociregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	push := func(tag string, layers ...v1.Layer) {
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
	push("1", lower, upper)
	links := tarStream(t, tarEntry{name: "var/s/l.yaml", link: "a.yaml", typ: tar.TypeSymlink})
	linkLayer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(links)), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	push("2", lower, linkLayer)

	got, err := Files(t.Context(), host+"/op:1", []string{"var/s", "/var/i"})
	if err != nil {
		t.Fatalf("Files() error = %v", err)
	}
	want := map[string]string{"var/s/a.yaml": "upper", "var/s/b.yaml": "b", "var/i/k.yaml": "k"}
	if !maps.EqualFunc(got, want, sameString) {
		t.Errorf("Files() = %q, want %q", got, want)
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

func sameString(b []byte, s string) bool { return string(b) == s }
