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
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	bundleconfig "aicr.run/pkg/bundler/config"
	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/recipe/providertest"
	"aicr.run/pkg/validator/ctrf"
)

func TestPathInsideDir(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	catalog := filepath.Join(root, "catalog")
	for _, dir := range []string{filepath.Join(catalog, "sub"), filepath.Join(root, "other"), filepath.Join(root, "catalog-out")} {
		if err = os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	existing := filepath.Join(catalog, "sub", "recipe.yaml")
	if err = os.WriteFile(existing, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err = os.Symlink(catalog, link); err != nil {
		t.Fatal(err)
	}
	// Each symlink is named for where it is and where it leads. The dangling
	// ones point at paths that do not exist.
	links := map[string]string{
		filepath.Join(root, "sub-link"):             filepath.Join(catalog, "sub"),
		filepath.Join(catalog, "leaves"):            filepath.Join(root, "other"),
		filepath.Join(root, "dangling-file-in"):     filepath.Join(catalog, "new.yaml"),
		filepath.Join(root, "dangling-dir-in"):      filepath.Join(catalog, "new-dir"),
		filepath.Join(root, "dangling-relative-in"): filepath.Join("catalog", "new.yaml"),
		filepath.Join(root, "dangling-out"):         filepath.Join(root, "other", "new.yaml"),
		filepath.Join(root, "dangling-chain"):       filepath.Join(root, "dangling-file-in"),
		filepath.Join(root, "cycle-a"):              filepath.Join(root, "cycle-b"),
		filepath.Join(root, "cycle-b"):              filepath.Join(root, "cycle-a"),
	}
	for name, target := range links {
		if err = os.Symlink(target, name); err != nil {
			t.Fatal(err)
		}
	}
	subLink := filepath.Join(root, "sub-link")

	tests := []struct {
		name string
		dir  string
		path string
		want bool
	}{
		{"the directory itself", catalog, catalog, true},
		{"an existing directory below", catalog, filepath.Join(catalog, "sub"), true},
		{"an existing file below", catalog, existing, true},
		{"a missing file below", catalog, filepath.Join(catalog, "out", "bundle", "recipe.yaml"), true},
		{"a path through a symlink to the directory", catalog, filepath.Join(link, "recipe.yaml"), true},
		{"a path through a symlink to a directory below", catalog, filepath.Join(subLink, "recipe.yaml"), true},
		{"a missing path through a symlink to a directory below", catalog, filepath.Join(subLink, "out", "recipe.yaml"), true},
		{"a directory named through a symlink", link, filepath.Join(catalog, "recipe.yaml"), true},
		{"a .. segment after a symlink to a directory below", catalog, subLink + "/../recipe.yaml", true},
		{"a .. segment after a symlink that leaves", catalog, catalog + "/leaves/../recipe.yaml", false},
		{"a symlink to a missing file inside", catalog, filepath.Join(root, "dangling-file-in"), true},
		{"a path below a symlink to a missing directory inside", catalog, filepath.Join(root, "dangling-dir-in", "recipe.yaml"), true},
		{"a symlink with a relative target to a missing file inside", catalog, filepath.Join(root, "dangling-relative-in"), true},
		{"a symlink to a symlink to a missing file inside", catalog, filepath.Join(root, "dangling-chain"), true},
		{"a symlink to a missing file outside", catalog, filepath.Join(root, "dangling-out"), false},
		{"a symlink cycle", catalog, filepath.Join(root, "cycle-a", "recipe.yaml"), false},
		{"a path that leaves and re-enters", catalog, filepath.Join(root, "other", "..", "catalog", "x"), true},
		{"a sibling", catalog, filepath.Join(root, "other", "recipe.yaml"), false},
		{"a sibling sharing the name prefix", catalog, filepath.Join(root, "catalog-out", "recipe.yaml"), false},
		{"the parent", catalog, root, false},
		{"a path that leaves the directory", catalog, filepath.Join(catalog, "..", "other", "x"), false},
		{"a directory that does not exist", filepath.Join(root, "absent"), filepath.Join(root, "absent", "x"), false},
	}
	// A filesystem that resolves names regardless of case holds the output in
	// the directory under either spelling.
	upper := filepath.Join(root, "CATALOG")
	if upperInfo, statErr := os.Stat(upper); statErr == nil {
		if catalogInfo, _ := os.Stat(catalog); os.SameFile(upperInfo, catalogInfo) {
			tests = append(tests, struct {
				name string
				dir  string
				path string
				want bool
			}{"a differently cased spelling", catalog, filepath.Join(upper, "recipe.yaml"), true})
		}
	} else {
		t.Log("case-sensitive filesystem: the differently cased spelling is not tested")
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := pathInsideDir(tt.dir, tt.path); got != tt.want {
				t.Errorf("pathInsideDir(%q, %q) = %v, want %v", tt.dir, tt.path, got, tt.want)
			}
		})
	}
}

// captureOutputNotices records the deprecation notices and warnings logged
// until the test ends.
func captureOutputNotices(t *testing.T) (notices *[]deprecation.Notice, logs *bytes.Buffer) {
	t.Helper()
	logs = &bytes.Buffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	notices = &[]deprecation.Notice{}
	t.Cleanup(func() { warnDeprecation = deprecation.Warn })
	warnDeprecation = func(n deprecation.Notice) { *notices = append(*notices, n) }
	return notices, logs
}

func TestCheckOutputPath(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})
	layered, err := NewClientContext(t.Context(), WithRecipeSource(FilesystemSource(dir)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = layered.Close() })
	standalone, err := NewClientContext(t.Context(), WithRecipeSource(ExternalFilesystemSource(dir)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = standalone.Close() })
	embedded, err := NewClientContext(t.Context(), WithRecipeSource(EmbeddedSource()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = embedded.Close() })
	inside := filepath.Join(dir, "out", "recipe.yaml")
	outside := filepath.Join(t.TempDir(), "recipe.yaml")

	tests := []struct {
		name   string
		client *Client
		path   string
		warns  bool
	}{
		{"layered catalog, output inside", layered, inside, true},
		{"layered catalog, the directory itself", layered, dir, true},
		{"standalone catalog, output inside", standalone, inside, true},
		{"layered catalog, output outside", layered, outside, false},
		{"embedded catalog", embedded, inside, false},
		{"nil client", nil, inside, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			notices, logs := captureOutputNotices(t)
			if err := tt.client.CheckOutputPath(tt.path); err != nil {
				t.Fatalf("CheckOutputPath(%q) = %v, want nil through v1.x", tt.path, err)
			}
			if !tt.warns {
				if len(*notices) != 0 || logs.Len() != 0 {
					t.Fatalf("notices = %+v, logs = %q; want none", *notices, logs)
				}
				return
			}
			if len(*notices) != 1 || (*notices)[0] != outputInsideCatalogNotice {
				t.Fatalf("notices = %+v, want one %+v", *notices, outputInsideCatalogNotice)
			}
			if !strings.Contains(logs.String(), tt.path) || !strings.Contains(logs.String(), dir) {
				t.Errorf("warning %q names neither the output %q nor the directory %q", logs, tt.path, dir)
			}
		})
	}
}

func TestCheckOutputPathEmptyNamesWorkingDirectory(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})
	client, err := NewClientContext(t.Context(), WithRecipeSource(FilesystemSource(dir)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	for _, tt := range []struct {
		name  string
		cwd   string
		warns int
	}{
		{"working directory inside", dir, 1},
		{"working directory outside", t.TempDir(), 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(tt.cwd)
			notices, _ := captureOutputNotices(t)
			if err := client.CheckOutputPath(""); err != nil {
				t.Fatal(err)
			}
			if len(*notices) != tt.warns {
				t.Fatalf("notices = %+v, want %d", *notices, tt.warns)
			}
		})
	}
}

// TestCheckOutputPathKeepsCatalogAcrossChdir pins that a Client built from a
// relative directory still recognizes it after the working directory changes.
func TestCheckOutputPathKeepsCatalogAcrossChdir(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})
	t.Chdir(filepath.Dir(dir))
	client, err := NewClientContext(t.Context(), WithRecipeSource(FilesystemSource(filepath.Base(dir))))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	t.Chdir(t.TempDir())
	notices, _ := captureOutputNotices(t)
	if err := client.CheckOutputPath(filepath.Join(dir, "recipe.yaml")); err != nil {
		t.Fatal(err)
	}
	if len(*notices) != 1 {
		t.Fatalf("notices = %+v, want one after the working directory changed", *notices)
	}
}

// TestSignCatalogWithoutOutputIsNotChecked pins that an empty Output, which
// writes no file, is not read as the working directory.
func TestSignCatalogWithoutOutputIsNotChecked(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})
	client, err := NewClientContext(t.Context(), WithRecipeSource(FilesystemSource(dir)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	t.Chdir(dir)
	notices, _ := captureOutputNotices(t)
	// A signing key is rejected before any signing work starts.
	result, err := client.SignCatalog(t.Context(), CatalogSignOptions{OIDCResolve: OIDCResolveOptions{SigningKey: "awskms:///rejected"}})
	if err == nil || result != nil {
		t.Fatalf("SignCatalog() = %+v, %v; want the signing key rejected", result, err)
	}
	if len(*notices) != 0 {
		t.Fatalf("notices = %+v, want none", *notices)
	}
}

// TestClientWritersCheckOutputPath pins that each Client method writing to a
// caller-named directory checks it against the --data directory.
func TestClientWritersCheckOutputPath(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})
	client, err := NewClientContext(t.Context(), WithRecipeSource(FilesystemSource(dir)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	result, err := client.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks"})
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")

	// Only MakeBundle is given inputs it can finish with; the others need
	// only reach the check, which precedes their first write.
	tests := []struct {
		name  string
		write func(t *testing.T)
	}{
		{"MakeBundle", func(t *testing.T) {
			artifact, bundleErr := client.MakeBundle(t.Context(), result, BundleOptions{
				Config:    bundleconfig.NewConfig(bundleconfig.WithDeployer(bundleconfig.DeployerHelm)),
				OutputDir: filepath.Join(out, "bundle"),
			})
			if bundleErr != nil || artifact.HasErrors() {
				t.Fatalf("MakeBundle() = %+v, %v; want a bundle through v1.x", artifact, bundleErr)
			}
		}},
		{"SignCatalog", func(t *testing.T) {
			// A signing key is rejected before any signing work starts.
			signed, signErr := client.SignCatalog(t.Context(), CatalogSignOptions{
				Output:      filepath.Join(out, "catalog.sigstore.json"),
				OIDCResolve: OIDCResolveOptions{SigningKey: "awskms:///rejected"},
			})
			if signErr == nil || signed != nil {
				t.Fatalf("SignCatalog() = %+v, %v; want the signing key rejected", signed, signErr)
			}
		}},
		{"WriteCNCFSubmission", func(t *testing.T) {
			_, _ = client.WriteCNCFSubmission(t.Context(), &ctrf.Report{}, filepath.Join(out, "submission"),
				&Snapshot{}, result, CNCFSubmissionOptions{})
		}},
		{"RenderCNCFEvidenceWithResult", func(t *testing.T) {
			_, _ = client.RenderCNCFEvidenceWithResult(t.Context(), &ctrf.Report{}, filepath.Join(out, "evidence"),
				RenderCNCFEvidenceOptions{})
		}},
		{"EmitRecipeEvidenceWithResult", func(t *testing.T) {
			_, _ = client.EmitRecipeEvidenceWithResult(t.Context(), result, &Snapshot{}, nil,
				EvidenceOptions{OutDir: filepath.Join(out, "attestation")})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			notices, _ := captureOutputNotices(t)
			tt.write(t)
			if len(*notices) != 1 || (*notices)[0] != outputInsideCatalogNotice {
				t.Fatalf("notices = %+v, want one %+v", *notices, outputInsideCatalogNotice)
			}
		})
	}
}
