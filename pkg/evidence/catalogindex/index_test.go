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

package catalogindex

import (
	"bytes"
	"context"
	stderrors "errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

var (
	digestA = "sha256:" + strings.Repeat("a", 64)
	digestB = "sha256:" + strings.Repeat("b", 64)
	digestC = "sha256:" + strings.Repeat("c", 64)
)

func entry(recipeDigest, catalog, bundleDigest string) Entry {
	return Entry{
		Recipe:        "h100-eks-training",
		RecipeDigest:  recipeDigest,
		Catalog:       catalog,
		CatalogDigest: digestC,
		Bundle:        BundleRef{OCI: "oci://ghcr.io/example/evidence:v1", Digest: bundleDigest},
	}
}

func document() string {
	return `kind: EvidenceIndex
apiVersion: aicr.run/v1beta1
metadata:
  name: example
spec:
  entries:
    - recipe: h100-eks-training
      recipeDigest: ` + digestA + `
      catalog: partner-x
      catalogDigest: ` + digestC + `
      bundle:
        oci: oci://ghcr.io/example/evidence:v1
        digest: ` + digestB + `
    - recipe: h100-eks-inference
      recipeDigest: ` + digestB + `
      catalog: partner-x
      bundle:
        oci: ghcr.io/example/evidence
        digest: ` + digestA + "\n"
}

func TestReadIndex(t *testing.T) {
	valid := document()
	head, _, _ := strings.Cut(valid, "  entries:")
	jsonForm := `{"kind": "EvidenceIndex", "apiVersion": "aicr.run/v1beta1", "metadata": {"name": "example"},
  "spec": {"entries": [{"recipe": "r", "recipeDigest": "` + digestA + `", "catalog": "partner-x",
    "bundle": {"oci": "ghcr.io/example/evidence", "digest": "` + digestB + `"}}]}}`
	replace := func(old, repl string) string { return strings.Replace(valid, old, repl, 1) }
	name := func(n string) string { return replace("name: example", "name: '"+n+"'") }
	catalog := func(n string) string { return replace("catalog: partner-x", "catalog: '"+n+"'") }
	const e0 = "spec.entries[0]."
	firstEntry := valid[strings.Index(valid, "    - recipe: h100-eks-training"):strings.Index(valid, "    - recipe: h100-eks-inference")]

	// A want of "" expects success with that many entries.
	tests := []struct {
		name, input, want string
		entries           int
	}{
		{"two entries", valid, "", 2},
		{"JSON", jsonForm, "", 1},
		{"no entries", head + "  entries: []\n", "", 0},
		{"same key, another bundle", valid + strings.Replace(firstEntry, "digest: "+digestB, "digest: "+digestC, 1), "", 3},
		{"name at the limit", name(strings.Repeat("a", 63)), "", 2},

		{"wrong kind", replace("kind: EvidenceIndex", "kind: RecipeResult"), `kind "RecipeResult"`, 0},
		{"empty kind", replace("kind: EvidenceIndex", `kind: ""`), `kind ""`, 0},
		{"wrong apiVersion", replace("aicr.run/v1beta1", "aicr.run/v1"), `apiVersion "aicr.run/v1"`, 0},
		{"empty apiVersion", replace("aicr.run/v1beta1", `""`), `apiVersion ""`, 0},
		{"retired apiVersion", replace("aicr.run/v1beta1", "aicr.run/v1alpha2"), "was retired in", 0},
		{"kind is checked before fields", replace("kind: EvidenceIndex", "kind: Other") + "extra: 1\n", `kind "Other"`, 0},
		{"unknown field", valid + "extra: 1\n", "extra", 0},
		{"repeated key", strings.Replace(jsonForm, `"recipe": "r",`, `"recipe": "r", "recipe": "s",`, 1),
			"spec.entries[0].recipe: is repeated", 0},
		{"case-folded key", strings.Replace(jsonForm, `"recipe": "r",`, `"recipe": "r", "Recipe": "s",`, 1),
			`spec.entries[0].Recipe: differs from "recipe" only in case`, 0},
		{"two documents", valid + "---\n" + valid, "decode evidence index i: an index must be one document", 0},
		{"JSON then a second value", jsonForm + "{}", "decode evidence index i: an index must be one document", 0},

		{"empty name", name(""), "metadata.name", 0},
		{"name uppercase", name("Example"), "metadata.name", 0},
		{"name leading hyphen", name("-x"), "metadata.name", 0},
		{"name too long", name(strings.Repeat("a", 64)), "metadata.name", 0},
		{"catalog empty", catalog(""), e0 + "catalog", 0},
		{"catalog uppercase", catalog("Partner"), e0 + "catalog", 0},
		{"catalog too long", catalog(strings.Repeat("a", 64)), e0 + "catalog", 0},
		{"catalog nvidia", catalog("nvidia"), e0 + "catalog: \"nvidia\"", 0},
		{"recipeDigest empty", replace("recipeDigest: "+digestA, `recipeDigest: ""`), e0 + "recipeDigest", 0},
		{"recipeDigest uppercase", replace("recipeDigest: "+digestA, "recipeDigest: sha256:"+strings.Repeat("A", 64)),
			e0 + "recipeDigest", 0},
		{"recipeDigest short", replace("recipeDigest: "+digestA, "recipeDigest: sha256:ab"), e0 + "recipeDigest", 0},
		{"catalogDigest malformed", replace("catalogDigest: "+digestC, "catalogDigest: abc"), e0 + "catalogDigest", 0},
		{"bundle.digest empty", replace("digest: "+digestB, `digest: ""`), e0 + "bundle.digest", 0},
		{"bundle.digest long", replace("digest: "+digestB, "digest: "+digestB+"a"), e0 + "bundle.digest", 0},
		{"bundle.oci empty", replace("oci: oci://ghcr.io/example/evidence:v1", `oci: ""`), e0 + "bundle.oci", 0},
		{"bundle.oci scheme only", replace("oci: oci://ghcr.io/example/evidence:v1", "oci: 'oci://'"), e0 + "bundle.oci", 0},
		{"bundle.oci with digest", replace("evidence:v1", "evidence@"+digestB), e0 + "bundle.oci", 0},
		{"bundle.oci blank", replace("oci: oci://ghcr.io/example/evidence:v1", "oci: ' '"), e0 + "bundle.oci", 0},
		{"bundle.oci not a reference", replace("oci://ghcr.io/example/evidence:v1", "'Not A Ref'"), e0 + "bundle.oci", 0},
		{"bundle.oci uppercase repository", replace("example/evidence:v1", "Example/evidence:v1"), e0 + "bundle.oci", 0},
		{"duplicate", valid + firstEntry, "spec.entries[2].bundle.digest", 0},

		{"over the cap", valid + "#" + strings.Repeat("x", 2<<20), "exceeds", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			x, err := Read(t.Context(), "i", strings.NewReader(tt.input))
			if tt.want != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
				if err != nil && !strings.Contains(err.Error(), "evidence index i") {
					t.Errorf("error %q does not name the index", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Read() error = %v", err)
			}
			if len(x.Spec.Entries) != tt.entries {
				t.Errorf("entries = %d, want %d", len(x.Spec.Entries), tt.entries)
			}
		})
	}
}

// TestParseBundleOCIWithholdsCredential checks that a refused bundle.oci that
// can carry a credential is not repeated, and that a valid one with a digest is.
func TestParseBundleOCIWithholdsCredential(t *testing.T) {
	const withheld = `"(not shown because it can carry a credential)" is not an OCI reference`
	for ref, want := range map[string]string{
		"https://zuser:ZFAKESECRET@host.example/evidence":      withheld,
		"oci://host.example/ORG/evidence:v1?token=ZFAKESECRET": withheld,
		"host.example/evidence@" + digestB:                     `"host.example/evidence@` + digestB + `" must not carry a digest`,
	} {
		named, err := ParseBundleOCI(ref)
		errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, want)
		if named != nil {
			t.Errorf("ParseBundleOCI(%q) = %v, want no reference", ref, named)
		}
		if err != nil && strings.Contains(err.Error(), "ZFAKESECRET") {
			t.Errorf("ParseBundleOCI(%q) error %q holds the credential", ref, err)
		}
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "index.yaml")
	if err := os.WriteFile(path, []byte(document()), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	link := filepath.Join(dir, "link.yaml")
	if err := os.Symlink(path, link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	big := filepath.Join(dir, "big.yaml")
	if err := os.WriteFile(big, bytes.Repeat([]byte("#"), 2<<20), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	x, err := Load(t.Context(), link)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if x.Metadata.Name != "example" || len(x.Spec.Entries) != 2 {
		t.Errorf("index = %+v", x)
	}

	_, err = Load(t.Context(), big)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "exceeds")
	if defaults.MaxEvidenceIndexBytes != 1<<20 {
		t.Errorf("MaxEvidenceIndexBytes = %d", defaults.MaxEvidenceIndexBytes)
	}

	missing := filepath.Join(dir, "absent.yaml")
	_, err = Load(t.Context(), missing)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, missing)
	if !stderrors.Is(err, fs.ErrNotExist) {
		t.Errorf("Load() error = %v, want it to wrap fs.ErrNotExist", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = Load(ctx, path)
	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
	_, err = Read(ctx, "i", strings.NewReader(document()))
	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
}

func TestLookup(t *testing.T) {
	x := New("example")
	for _, e := range []Entry{
		entry(digestA, "partner-x", digestC),
		entry(digestB, "partner-x", digestA),
		entry(digestA, "partner-x", digestB),
	} {
		if err := x.Add(e); err != nil {
			t.Fatalf("Add() error = %v", err)
		}
	}
	tests := []struct {
		name, recipeDigest, catalog string
		want                        []string
	}{
		{"index order", digestA, "partner-x", []string{digestC, digestB}},
		{"another catalog", digestA, "partner-y", nil},
		{"another digest", digestC, "partner-x", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, e := range x.Lookup(tt.recipeDigest, tt.catalog) {
				got = append(got, e.Bundle.Digest)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("Lookup() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAdd(t *testing.T) {
	x := New("example")
	if x.Kind != Kind || x.APIVersion != APIVersion || x.Metadata.Name != "example" {
		t.Fatalf("New() = %+v", x)
	}
	if err := x.Add(entry(digestA, "partner-x", digestB)); err != nil {
		t.Fatalf("Add() error = %v", err)
	}
	other := entry(digestA, "partner-x", digestB)
	other.Bundle.OCI = "ghcr.io/example/other"
	errorstest.WantError(t, x.Add(other), errors.ErrCodeConflict, "spec.entries[1].bundle.digest")
	errorstest.WantError(t, x.Add(entry(digestA, "nvidia", digestC)),
		errors.ErrCodeInvalidRequest, "spec.entries[1].catalog")
	if len(x.Spec.Entries) != 1 {
		t.Errorf("entries = %d, want 1 after refusals", len(x.Spec.Entries))
	}
}

func TestWriteDeterministicAtomic(t *testing.T) {
	entries := []Entry{
		entry(digestB, "partner-x", digestA),
		entry(digestA, "partner-y", digestA),
		entry(digestA, "partner-x", digestB),
		entry(digestA, "partner-x", digestA),
	}
	build := func(t *testing.T, in []Entry) *Index {
		t.Helper()
		x := New("example")
		for _, e := range in {
			if err := x.Add(e); err != nil {
				t.Fatalf("Add() error = %v", err)
			}
		}
		return x
	}
	write := func(t *testing.T, x *Index, path string) []byte {
		t.Helper()
		if err := x.Write(t.Context(), path); err != nil {
			t.Fatalf("Write() error = %v", err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		return data
	}
	assertOnly := func(t *testing.T, dir, name string) {
		t.Helper()
		files, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		if len(files) != 1 || files[0].Name() != name {
			t.Errorf("directory holds %v, want only %s", files, name)
		}
	}

	t.Run("order independent and sorted", func(t *testing.T) {
		dir := t.TempDir()
		reversed := slices.Clone(entries)
		slices.Reverse(reversed)
		x := build(t, entries)
		first := write(t, x, filepath.Join(dir, "index.yaml"))
		second := write(t, build(t, reversed), filepath.Join(t.TempDir(), "index.yaml"))
		if !bytes.Equal(first, second) {
			t.Errorf("writes differ:\n%s\n%s", first, second)
		}
		assertOnly(t, dir, "index.yaml")
		if x.Spec.Entries[0] != entries[0] {
			t.Error("Write() reordered the index in memory")
		}
		got, err := Load(t.Context(), filepath.Join(dir, "index.yaml"))
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		want := []Entry{entries[3], entries[2], entries[1], entries[0]}
		if !slices.Equal(got.Spec.Entries, want) {
			t.Errorf("entries = %+v, want %+v", got.Spec.Entries, want)
		}
	})

	t.Run("file mode", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "index.yaml")
		write(t, build(t, entries), path)
		for _, want := range []os.FileMode{0o644, 0o640} {
			if err := os.Chmod(path, want); err != nil {
				t.Fatalf("Chmod: %v", err)
			}
			write(t, build(t, entries[:1]), path)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatalf("Stat: %v", err)
			}
			if info.Mode().Perm() != want {
				t.Errorf("mode = %v, want %v", info.Mode().Perm(), want)
			}
		}
	})

	t.Run("read-only directory", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory permissions")
		}
		dir := t.TempDir()
		path := filepath.Join(dir, "index.yaml")
		before := write(t, build(t, entries[:1]), path)
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatalf("Chmod: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

		errorstest.WantReportedCode(t, build(t, entries).Write(t.Context(), path), errors.ErrCodeInternal)
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if !bytes.Equal(before, after) {
			t.Errorf("file changed:\n%s", after)
		}
		assertOnly(t, dir, "index.yaml")
	})

	// Fails at the rename, after the temp file exists, whoever runs the test.
	t.Run("rename failure removes the temp file", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "index.yaml")
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatalf("Mkdir: %v", err)
		}
		errorstest.WantReportedCode(t, build(t, entries).Write(t.Context(), path), errors.ErrCodeInternal)
		assertOnly(t, dir, "index.yaml")
	})

	t.Run("refusals leave the file alone", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "index.yaml")
		before := write(t, build(t, entries), path)

		invalid := build(t, entries)
		invalid.Spec.Entries[0].Catalog = "nvidia"
		errorstest.WantError(t, invalid.Write(t.Context(), path), errors.ErrCodeInvalidRequest, "spec.entries[0].catalog")

		oversized := build(t, entries)
		oversized.Spec.Entries[0].Recipe = strings.Repeat("a", 2<<20)
		errorstest.WantError(t, oversized.Write(t.Context(), path), errors.ErrCodeInvalidRequest, "exceeds")

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		errorstest.WantReportedCode(t, build(t, entries[:1]).Write(ctx, path), errors.ErrCodeCanceled)

		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if !bytes.Equal(before, after) {
			t.Errorf("file changed:\n%s", after)
		}
		assertOnly(t, dir, "index.yaml")
	})
}
