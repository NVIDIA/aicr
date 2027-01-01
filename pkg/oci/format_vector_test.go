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

package oci_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"

	"github.com/opencontainers/go-digest"
	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"

	"aicr.run/pkg/oci"
)

// formatVectorDir holds the published vectors of the bundle artifact format,
// described in docs/integrator/oci-bundle-format.md.
const formatVectorDir = "testdata/bundle-format"

type formatVector struct {
	Version        string        `json:"version"`
	GoVersion      string        `json:"goVersion"`
	Files          []formatFile  `json:"files"`
	Entries        []formatEntry `json:"entries"`
	TarDigest      digest.Digest `json:"tarDigest"`
	LayerDigest    digest.Digest `json:"layerDigest"`
	LayerSize      int64         `json:"layerSize"`
	ManifestDigest digest.Digest `json:"manifestDigest"`
	ManifestSize   int64         `json:"manifestSize"`
	Catalog        formatCatalog `json:"catalog"`
}

// formatCatalog is the second manifest vector: the same tree packaged the way
// the recipe catalog publisher packages it.
type formatCatalog struct {
	Registry       string            `json:"registry"`
	Repository     string            `json:"repository"`
	Tag            string            `json:"tag"`
	Annotations    map[string]string `json:"annotations"`
	ManifestDigest digest.Digest     `json:"manifestDigest"`
	ManifestSize   int64             `json:"manifestSize"`
}

type formatFile struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
}

type formatEntry struct {
	Name string `json:"name"`
	Mode string `json:"mode"`
}

func TestBundleFormatVector(t *testing.T) {
	want := readVector(t)
	// The layer digest depends on the compressor, so name both releases when a
	// digest differs.
	if want.GoVersion == "" {
		t.Error("vector.json has no goVersion")
	}
	releases := fmt.Sprintf("vectors made with %s, test built with %s", want.GoVersion, runtime.Version())

	layoutDir := filepath.Join(t.TempDir(), "layout")
	ref, err := oci.ParseOutputTarget(oci.LayoutScheme + layoutDir + ":vector")
	if err != nil {
		t.Fatalf("ParseOutputTarget() error = %v", err)
	}
	result, err := oci.WriteLayout(t.Context(), oci.OutputConfig{
		SourceDir: writeVectorTree(t, want.Files),
		OutputDir: t.TempDir(),
		Reference: ref,
		Version:   want.Version,
	})
	if err != nil {
		t.Fatalf("WriteLayout() error = %v", err)
	}

	manifestBytes := readBlob(t, layoutDir, digest.Digest(result.Digest))
	var manifest ociv1.Manifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	if len(manifest.Layers) != 1 {
		t.Fatalf("manifest has %d layers, want 1", len(manifest.Layers))
	}
	layer := readBlob(t, layoutDir, manifest.Layers[0].Digest)

	gzipHeader := []byte{0x1f, 0x8b, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0x02, 0xff}
	if !bytes.HasPrefix(layer, gzipHeader) {
		t.Errorf("gzip header = % x, want % x", layer[:min(len(layer), len(gzipHeader))], gzipHeader)
	}
	tarBytes := gunzip(t, layer)
	if got := archiveEntries(t, tarBytes); !slices.Equal(got, want.Entries) {
		t.Errorf("archive entries = %v, want %v", got, want.Entries)
	}

	if got := digest.FromBytes(tarBytes); got != want.TarDigest {
		t.Errorf("tar digest = %q, want %q", got, want.TarDigest)
	}
	if got := manifest.Layers[0].Digest; got != want.LayerDigest {
		t.Errorf("layer digest = %q, want %q (%s)", got, want.LayerDigest, releases)
	}
	if got := int64(len(layer)); got != want.LayerSize {
		t.Errorf("layer size = %d, want %d", got, want.LayerSize)
	}
	wantManifest := bytes.TrimSuffix(readVectorFile(t, "manifest.json"), []byte("\n"))
	if !bytes.Equal(manifestBytes, wantManifest) {
		t.Errorf("manifest = %s\nwant %s", manifestBytes, wantManifest)
	}
	if got := digest.Digest(result.Digest); got != want.ManifestDigest {
		t.Errorf("manifest digest = %q, want %q", got, want.ManifestDigest)
	}
	if result.Size != want.ManifestSize {
		t.Errorf("manifest size = %d, want %d", result.Size, want.ManifestSize)
	}
}

// TestBundleFormatCatalogVector pins the manifest of a recipe catalog, whose
// version range holds characters that the manifest JSON escapes.
func TestBundleFormatCatalogVector(t *testing.T) {
	want := readVector(t)
	result, err := oci.Package(t.Context(), oci.PackageOptions{
		SourceDir:   writeVectorTree(t, want.Files),
		OutputDir:   t.TempDir(),
		Registry:    want.Catalog.Registry,
		Repository:  want.Catalog.Repository,
		Tag:         want.Catalog.Tag,
		Annotations: want.Catalog.Annotations,
	})
	if err != nil {
		t.Fatalf("Package() error = %v", err)
	}

	manifestBytes := readBlob(t, result.StorePath, digest.Digest(result.Digest))
	wantManifest := bytes.TrimSuffix(readVectorFile(t, "catalog-manifest.json"), []byte("\n"))
	if !bytes.Equal(manifestBytes, wantManifest) {
		t.Errorf("manifest = %s\nwant %s", manifestBytes, wantManifest)
	}
	if got := digest.Digest(result.Digest); got != want.Catalog.ManifestDigest {
		t.Errorf("manifest digest = %q, want %q", got, want.Catalog.ManifestDigest)
	}
	if result.Size != want.Catalog.ManifestSize {
		t.Errorf("manifest size = %d, want %d", result.Size, want.Catalog.ManifestSize)
	}
}

func readVector(t *testing.T) formatVector {
	t.Helper()
	var vector formatVector
	if err := json.Unmarshal(readVectorFile(t, "vector.json"), &vector); err != nil {
		t.Fatalf("decode vector.json: %v", err)
	}
	return vector
}

func readVectorFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(formatVectorDir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return data
}

// writeVectorTree copies the vector tree and sets every file mode explicitly,
// because a checkout keeps only the executable bit and applies the umask.
func writeVectorTree(t *testing.T, files []formatFile) string {
	t.Helper()
	root := t.TempDir()
	for _, f := range files {
		mode, err := strconv.ParseUint(f.Mode, 8, 32)
		if err != nil {
			t.Fatalf("mode of %s: %v", f.Path, err)
		}
		target := filepath.Join(root, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatalf("create parent of %s: %v", f.Path, err)
		}
		if err := os.WriteFile(target, readVectorFile(t, "tree/"+f.Path), 0o600); err != nil {
			t.Fatalf("write %s: %v", f.Path, err)
		}
		if err := os.Chmod(target, fs.FileMode(mode)); err != nil {
			t.Fatalf("chmod %s: %v", f.Path, err)
		}
	}
	return root
}

func readBlob(t *testing.T, layoutDir string, d digest.Digest) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(layoutDir, "blobs", d.Algorithm().String(), d.Encoded()))
	if err != nil {
		t.Fatalf("read blob %s: %v", d, err)
	}
	return data
}

func gunzip(t *testing.T, data []byte) []byte {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("open gzip: %v", err)
	}
	out, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read gzip: %v", err)
	}
	return out
}

// archiveEntries lists the entries in archive order and checks the header
// fields that are the same for every entry.
func archiveEntries(t *testing.T, data []byte) []formatEntry {
	t.Helper()
	var entries []formatEntry
	reader := tar.NewReader(bytes.NewReader(data))
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return entries
		}
		if err != nil {
			t.Fatalf("read archive: %v", err)
		}
		if header.Uid != 0 || header.Gid != 0 || header.Uname != "" || header.Gname != "" ||
			header.ModTime.Unix() != 0 || header.Format != tar.FormatUSTAR {

			t.Errorf("header of %s = uid %d gid %d uname %q gname %q mtime %d format %v",
				header.Name, header.Uid, header.Gid, header.Uname, header.Gname,
				header.ModTime.Unix(), header.Format)
		}
		entries = append(entries, formatEntry{Name: header.Name, Mode: fmt.Sprintf("%04o", header.Mode)})
	}
}
