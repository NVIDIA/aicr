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
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	bundleconfig "aicr.run/pkg/bundler/config"
	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/logging/loggingtest"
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
		{"a .. segment after a missing directory, toward the directory", catalog, root + "/absent/../catalog/recipe.yaml", false},
		{"a .. segment after a missing directory inside", catalog, catalog + "/absent/../recipe.yaml", false},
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
			// A directory that does not exist has no identity.
			dir, _ := os.Stat(tt.dir)
			if got := pathInsideDir(dir, tt.path); got != tt.want {
				t.Errorf("pathInsideDir(%q, %q) = %v, want %v", tt.dir, tt.path, got, tt.want)
			}
		})
	}
}

// captureOutputNotices records the deprecation notices and warnings logged
// until the test ends.
func captureOutputNotices(t *testing.T) (notices *[]deprecation.Notice, logs *loggingtest.Buffer) {
	t.Helper()
	logs = loggingtest.CaptureJSON(t, slog.LevelWarn)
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
				if len(*notices) != 0 || len(logs.Bytes()) != 0 {
					t.Fatalf("notices = %+v, logs = %q; want none", *notices, logs)
				}
				return
			}
			if len(*notices) != 1 || (*notices)[0] != outputInsideCatalogNotice {
				t.Fatalf("notices = %+v, want one %+v", *notices, outputInsideCatalogNotice)
			}
			var warning map[string]any
			if err := json.Unmarshal(logs.Bytes(), &warning); err != nil {
				t.Fatalf("want one warning record, got %q: %v", logs, err)
			}
			if warning["output"] != tt.path || warning["dataDir"] != dir {
				t.Errorf("warning output = %v, dataDir = %v; want %q and %q", warning["output"], warning["dataDir"], tt.path, dir)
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
			// checkOutputDir is the form MakeBundle gives an empty OutputDir.
			for name, check := range map[string]func(string) error{
				"CheckOutputPath": client.CheckOutputPath,
				"checkOutputDir":  client.checkOutputDir,
			} {
				notices, _ := captureOutputNotices(t)
				if err := check(""); err != nil {
					t.Fatal(err)
				}
				if len(*notices) != tt.warns {
					t.Fatalf("%s: notices = %+v, want %d", name, *notices, tt.warns)
				}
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

// symlinkedWorkingDirectory enters real through a symlink at link, so the
// working directory os.Getwd reports (link) and the one the filesystem
// resolves ".." from (real) have different parents.
func symlinkedWorkingDirectory(t *testing.T, real, link string) {
	t.Helper()
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	t.Chdir(link)
	if wd, err := os.Getwd(); err != nil || wd != link {
		t.Skipf("os.Getwd() = %q, %v; this platform does not report the symlinked path %q", wd, err, link)
	}
}

// TestCheckOutputPathCatalogFromSymlinkedWorkingDirectory pins that the
// catalog is the directory the provider opened. The provider resolves a
// relative source such as ".." through the filesystem, which a path made
// absolute by name does not match when the working directory was entered
// through a symlink.
func TestCheckOutputPathCatalogFromSymlinkedWorkingDirectory(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	catalog := filepath.Join(root, "catalog")
	if err = os.MkdirAll(catalog, 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(catalog, "registry.yaml"), []byte(providertest.EmptyRegistryYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	// From team/work, ".." is the catalog to the filesystem and team by name.
	symlinkedWorkingDirectory(t, filepath.Join(catalog, "work"), filepath.Join(root, "team", "work"))
	client, err := NewClientContext(t.Context(), WithRecipeSource(FilesystemSource("..")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	notices, _ := captureOutputNotices(t)
	if err = client.CheckOutputPath(filepath.Join("..", "generated.yaml")); err != nil {
		t.Fatal(err)
	}
	if len(*notices) != 1 {
		t.Fatalf("notices = %+v, want one: ../generated.yaml is written into the catalog", *notices)
	}
}

// TestMakeBundleChecksItsAbsoluteDirectory pins that a relative output
// directory is checked at the absolute path the bundler writes a split set
// to. From a working directory entered through a symlink, that path applies a
// leading ".." by name, which the filesystem would resolve elsewhere.
func TestMakeBundleChecksItsAbsoluteDirectory(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	catalog := filepath.Join(root, "catalog")
	if err = os.MkdirAll(catalog, 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(catalog, "registry.yaml"), []byte(providertest.EmptyRegistryYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	client, err := NewClientContext(t.Context(), WithRecipeSource(FilesystemSource(catalog)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	result, err := client.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks"})
	if err != nil {
		t.Fatal(err)
	}
	// From root/link, "../catalog" is the catalog by name, and
	// root/elsewhere/catalog, outside it, to the filesystem.
	symlinkedWorkingDirectory(t, filepath.Join(root, "elsewhere", "deep"), filepath.Join(root, "link"))

	notices, _ := captureOutputNotices(t)
	artifact, err := client.MakeBundle(t.Context(), result, BundleOptions{
		Config:    bundleconfig.NewConfig(bundleconfig.WithDeployer(bundleconfig.DeployerHelm), bundleconfig.WithSplit(true)),
		OutputDir: filepath.Join("..", "catalog", "set"),
	})
	if err != nil || artifact.HasErrors() {
		t.Fatalf("MakeBundle() = %+v, %v; want a split set through v1.x", artifact, err)
	}
	if _, err = os.Stat(filepath.Join(catalog, "set", "recipe.yaml")); err != nil {
		t.Fatalf("split set not written inside the catalog: %v", err)
	}
	if len(*notices) != 1 {
		t.Fatalf("notices = %+v, want one for a set written inside the catalog", *notices)
	}
}

// TestMakeBundleRefusesEarlierBundleInCatalog pins that a second argocd-helm
// run into the --data directory is refused, because the chart templates of the
// first are read as overlays. Only a run into the same output directory hears
// that an earlier bundle there can be the cause.
func TestMakeBundleRefusesEarlierBundleInCatalog(t *testing.T) {
	const pointer = "If it holds an earlier bundle, that bundle is read as part of the catalog"
	dir := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})
	open := func() *Client {
		client, err := NewClientContext(t.Context(), WithRecipeSource(FilesystemSource(dir)))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
	resolved, err := open().ResolveRecipe(t.Context(), RecipeRequest{Service: "eks"})
	if err != nil {
		t.Fatal(err)
	}
	// Each run opens the catalog again, as each aicr command does.
	run := func(output string) error {
		client := open()
		saved, adoptErr := client.AdoptRecipe(t.Context(), resolved.internal)
		if adoptErr != nil {
			t.Fatal(adoptErr)
		}
		_, bundleErr := client.MakeBundle(t.Context(), saved, BundleOptions{
			Config:    bundleconfig.NewConfig(bundleconfig.WithDeployer(bundleconfig.DeployerArgoCDHelm)),
			OutputDir: output,
		})
		return bundleErr
	}
	bundle := filepath.Join(dir, "bundle")
	if err = run(bundle); err != nil {
		t.Fatalf("first MakeBundle() = %v", err)
	}
	before := bundleFiles(t, bundle)
	other := filepath.Join(dir, "other")
	if err = os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name   string
		output string
		points bool
		warns  bool
	}{
		{"the same output directory", bundle, true, true},
		{"the same output directory by a relative path", "missing/../bundle", true, true},
		{"another directory in the catalog", other, false, true},
		{"a directory that holds the catalog", filepath.Dir(dir), false, false},
		{"outside the catalog", filepath.Join(t.TempDir(), "bundle"), false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Chdir(dir)
			notices, _ := captureOutputNotices(t)
			err := run(tt.output)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, `"bundle/templates/`)
			if got := strings.Contains(err.Error(), pointer); got != tt.points {
				t.Errorf("MakeBundle() = %v, names the earlier bundle = %v, want %v", err, got, tt.points)
			}
			if got := slices.Contains(*notices, outputInsideCatalogNotice); got != tt.warns {
				t.Errorf("notices = %+v, warned of the output directory = %v, want %v", *notices, got, tt.warns)
			}
			if !reflect.DeepEqual(bundleFiles(t, bundle), before) {
				t.Error("the refused run changed the earlier bundle")
			}
		})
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
// caller-named path checks the destination it writes to. The directory
// writers join names onto their directory, which applies ".." by name, so a
// missing segment before ".." collapses. SignCatalog creates the file it is
// given, and the filesystem cannot resolve such a path.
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
	separator := string(filepath.Separator)
	// Three spellings of an output named name: inside the catalog; inside it
	// once a missing segment and ".." collapse; and outside it once they do.
	inside := func(name string) string { return filepath.Join(dir, "out", name) }
	collapsesInside := func(name string) string {
		return filepath.Dir(dir) + separator + "missing" + separator + ".." + separator + filepath.Base(dir) + separator + name
	}
	collapsesOutside := func(name string) string {
		return dir + separator + "missing" + separator + ".." + separator + ".." + separator + name
	}

	// Only MakeBundle is given inputs it can finish with; the others need
	// only reach the check, which precedes their first write.
	writers := []struct {
		name string
		// lexical is whether the writer applies ".." by name.
		lexical bool
		write   func(t *testing.T, path string)
	}{
		{"MakeBundle", true, func(t *testing.T, path string) {
			artifact, bundleErr := client.MakeBundle(t.Context(), result, BundleOptions{
				Config:    bundleconfig.NewConfig(bundleconfig.WithDeployer(bundleconfig.DeployerHelm)),
				OutputDir: path,
			})
			if bundleErr != nil || artifact.HasErrors() {
				t.Fatalf("MakeBundle() = %+v, %v; want a bundle through v1.x", artifact, bundleErr)
			}
			// The bundle lands where the name-collapsed path says.
			if _, statErr := os.Stat(filepath.Join(filepath.Clean(path), "recipe.yaml")); statErr != nil {
				t.Fatalf("bundle not written at the cleaned path: %v", statErr)
			}
		}},
		{"SignCatalog", false, func(t *testing.T, path string) {
			// A signing key is rejected before any signing work starts.
			signed, signErr := client.SignCatalog(t.Context(), CatalogSignOptions{
				Output:      path,
				OIDCResolve: OIDCResolveOptions{SigningKey: "awskms:///rejected"},
			})
			if signErr == nil || signed != nil {
				t.Fatalf("SignCatalog() = %+v, %v; want the signing key rejected", signed, signErr)
			}
		}},
		{"WriteCNCFSubmission", true, func(t *testing.T, path string) {
			_, _ = client.WriteCNCFSubmission(t.Context(), &ctrf.Report{}, path, &Snapshot{}, result, CNCFSubmissionOptions{})
		}},
		{"RenderCNCFEvidenceWithResult", true, func(t *testing.T, path string) {
			_, _ = client.RenderCNCFEvidenceWithResult(t.Context(), &ctrf.Report{}, path, RenderCNCFEvidenceOptions{})
		}},
		{"EmitRecipeEvidenceWithResult", true, func(t *testing.T, path string) {
			_, _ = client.EmitRecipeEvidenceWithResult(t.Context(), result, &Snapshot{}, nil, EvidenceOptions{OutDir: path})
		}},
	}
	for _, writer := range writers {
		wantFor := func(lexical, raw int) int {
			if writer.lexical {
				return lexical
			}
			return raw
		}
		for _, tt := range []struct {
			name string
			path string
			want int
		}{
			{"inside", inside(writer.name), 1},
			{"collapses to inside", collapsesInside(writer.name), wantFor(1, 0)},
			{"collapses to outside", collapsesOutside(writer.name), 0},
		} {
			t.Run(writer.name+"/"+tt.name, func(t *testing.T) {
				notices, _ := captureOutputNotices(t)
				writer.write(t, tt.path)
				if len(*notices) != tt.want {
					t.Fatalf("notices = %+v, want %d for %s", *notices, tt.want, tt.path)
				}
				if tt.want == 1 && (*notices)[0] != outputInsideCatalogNotice {
					t.Fatalf("notice = %+v, want %+v", (*notices)[0], outputInsideCatalogNotice)
				}
			})
		}
	}
}
