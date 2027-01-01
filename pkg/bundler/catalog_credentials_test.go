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

package bundler

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aicr.run/pkg/artifact"
	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/fileformat"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
)

const (
	catalogRegistryHeader = "apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents:\n" +
		"  - name: unused\n    displayName: Unused\n"
	catalogOverlay = "apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: other\n" +
		"spec:\n  base: base\n  criteria:\n    service: gke\n  componentRefs:\n    - name: unused\n"
	catalogSecretURL = "https://zuser:ZFAKESECRET@private.example.com/charts"
)

// makeCatalogBundle bundles a gpu-operator recipe with provider into a new
// directory and returns the parent of its parent and the error of Make.
func makeCatalogBundle(t *testing.T, provider recipe.DataProvider, opts ...config.Option) (string, error) {
	t.Helper()
	b, err := New(WithConfig(config.NewConfig(opts...)))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rr := closedWorldRecipeResult()
	if captured, ok := provider.(*recipe.ArtifactProvider); ok {
		rr.APIVersion = "aicr.run/v1beta2"
		rr.Metadata.Artifacts = captured.ArtifactProvenance()
	}
	rr.BindDataProvider(provider)
	root := t.TempDir()
	_, err = b.Make(t.Context(), rr, filepath.Join(root, "parent", "out"))
	return root, err
}

// wantCatalogRefusal checks that err refuses the catalog, names each of wants
// and shows no part of catalogSecretURL, and that nothing is left in root.
func wantCatalogRefusal(t *testing.T, root string, err error, wants ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("Make() succeeded, want the catalog refused")
	}
	for _, want := range wants {
		errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, want)
	}
	for _, secret := range []string{"ZFAKE", "zuser", "private.example.com"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("Make() = %v, which shows %q", err, secret)
		}
	}
	if entries, readErr := os.ReadDir(root); readErr != nil || len(entries) != 0 {
		t.Errorf("the refused run left %v (err %v)", entries, readErr)
	}
}

func TestMake_RefusesCatalogOnEveryCopyPath(t *testing.T) {
	directory := func(t *testing.T, files map[string][]byte) recipe.DataProvider {
		return dataDirProvider(t, providertest.WriteDir(t, files))
	}
	paths := []struct {
		name     string
		provider func(*testing.T, map[string][]byte) recipe.DataProvider
		opts     []config.Option
	}{
		{name: "directory", provider: directory},
		{name: "split", provider: directory, opts: []config.Option{config.WithSplit(true)}},
		{name: "captured", provider: func(t *testing.T, files map[string][]byte) recipe.DataProvider {
			snapshot, err := recipe.NewCatalogSnapshot(t.Context(), dataDirProvider(t, providertest.WriteDir(t, files)))
			if err != nil {
				t.Fatal(err)
			}
			return snapshot
		}},
		{name: "artifact inventory", provider: func(t *testing.T, files map[string][]byte) recipe.DataProvider {
			files["artifacts/bindings.yaml"] = []byte("apiVersion: aicr.run/v1beta1\nkind: ArtifactBindings\n" +
				"charts: {}\nimages: {}\nignoredArtifacts:\n  notes: {reason: release notes}\n")
			files["artifacts/inventory.yaml"] = []byte("apiVersion: aicr.run/v1beta1\nkind: ArtifactInventory\n" +
				"artifacts:\n- name: notes\n  type: other\n  reference: oci://example.test/notes\n  version: v1\n" +
				"  manifestDigest: sha256:" + strings.Repeat("a", 64) + "\n")
			captured, err := recipe.ComposeArtifacts(t.Context(), dataDirProvider(t, providertest.WriteDir(t, files)),
				artifact.Options{AllowCatalogPins: []string{"gpu-operator"}})
			if err != nil {
				t.Fatal(err)
			}
			return captured
		}},
	}
	catalogs := []struct {
		name, file, data string
		wants            []string
	}{
		{"credential", recipe.RegistryFileName,
			catalogRegistryHeader + "    helm:\n      defaultRepository: " + catalogSecretURL + "\n",
			[]string{`helm.defaultRepository of component "unused" in "registry.yaml"`}},
		{"syntax error", "overlays/other.yaml",
			catalogOverlay + "      source: " + catalogSecretURL + "\n  bad: [\n", []string{"does not decode", `"overlays/other.yaml"`}},
		{"second document", "overlays/other.yaml",
			catalogOverlay + "---\n" + catalogOverlay,
			[]string{"does not decode", `"overlays/other.yaml"`}},
	}
	for _, path := range paths {
		for _, catalog := range catalogs {
			t.Run(path.name+"/"+catalog.name, func(t *testing.T) {
				files := map[string][]byte{recipe.RegistryFileName: []byte(providertest.EmptyRegistryYAML)}
				files[catalog.file] = []byte(catalog.data)
				root, err := makeCatalogBundle(t, path.provider(t, files), path.opts...)
				wantCatalogRefusal(t, root, err, catalog.wants...)
			})
		}
	}
}

func TestMake_RefusesCatalogCredentialInEachField(t *testing.T) {
	const (
		tokenURL = "https://private.example.com/charts?token=ZFAKESECRET"
		mixin    = "apiVersion: aicr.run/v1beta1\nkind: RecipeMixin\nmetadata:\n  name: other\n" +
			"spec:\n  componentRefs:\n    - name: unused\n"
		saved = "apiVersion: aicr.run/v1beta2\nkind: RecipeResult\ncomponentRefs:\n  - name: unused\n"
	)
	tests := []struct {
		name      string
		file      string
		data      string
		field     string
		component string
	}{
		{"registry chart repository with a query", "registry.yaml",
			catalogRegistryHeader + "    helm:\n      defaultRepository: " + tokenURL + "\n", "helm.defaultRepository", "unused"},
		{"registry chart", "registry.yaml",
			catalogRegistryHeader + "    helm:\n      defaultChart: " + catalogSecretURL + "/a\n", "helm.defaultChart", "unused"},
		{"registry Kustomize source", "registry.yaml",
			catalogRegistryHeader + "    kustomize:\n      defaultSource: " + catalogSecretURL + "\n",
			"kustomize.defaultSource", "unused"},
		{"registry entry of a component the recipe uses", "registry.yaml",
			strings.ReplaceAll(catalogRegistryHeader, "unused", "gpu-operator") +
				"    helm:\n      defaultRepository: " + catalogSecretURL + "\n", "helm.defaultRepository", "gpu-operator"},
		{"overlay source", "overlays/site/other.yaml",
			catalogOverlay + "      source: " + catalogSecretURL + "\n", "source", "unused"},
		{"overlay chart", "overlays/other.yaml",
			catalogOverlay + "      chart: " + catalogSecretURL + "/a\n", "chart", "unused"},
		{"mixin source", "mixins/other.yaml", mixin + "      source: " + catalogSecretURL + "\n", "source", "unused"},
		{"saved recipe source", "saved/recipe.yml", saved + "    source: " + catalogSecretURL + "\n", "source", "unused"},
		{"saved recipe in JSON", "saved/recipe.JSON",
			`{"kind": "RecipeResult", "componentRefs": [{"name": "unused", "source": "` + catalogSecretURL + `"}]}`,
			"source", "unused"},
		{"JSON recipe with a repeated key", "saved/recipe.json",
			`{"componentRefs": [{"name": "unused", "type": "Helm", "type": "Helm", "source": "` + catalogSecretURL + `"}]}`,
			"source", "unused"},
		{"JSON recipe with escaped slashes", "saved/recipe.json",
			`{"componentRefs": [{"name": "unused", "source": "` + strings.ReplaceAll(catalogSecretURL, "/", `\/`) + `"}]}`,
			"source", "unused"},
		{"JSON recipe with a key in another case", "saved/recipe.json",
			`{"componentRefs": [{"name": "unused", "Source": "` + catalogSecretURL + `"}]}`, "source", "unused"},
		{"second document of a saved recipe", "saved/recipe.yaml",
			saved + "---\n" + saved + "    source: " + catalogSecretURL + "\n", "source", "unused"},
		{"beside a field that does not decode", "saved/recipe.yaml",
			saved + "    source: " + catalogSecretURL + "\n    manifestFiles: 7\n", "source", "unused"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string][]byte{recipe.RegistryFileName: []byte(providertest.EmptyRegistryYAML)}
			files[tt.file] = []byte(tt.data)
			root, err := makeCatalogBundle(t, dataDirProvider(t, providertest.WriteDir(t, files)))
			wantCatalogRefusal(t, root, err, tt.field+` of component "`+tt.component+`" in "`+tt.file+`"`)
		})
	}
}

func TestMake_RefusalNamesEveryCatalogEntry(t *testing.T) {
	root, err := makeCatalogBundle(t, dataDirProvider(t, providertest.WriteDir(t, map[string][]byte{
		recipe.RegistryFileName: []byte(catalogRegistryHeader + "    helm:\n      defaultRepository: " + catalogSecretURL +
			"\n      defaultChart: " + catalogSecretURL + "/a\n"),
		"overlays/other.yaml": []byte(catalogOverlay + "      source: " + catalogSecretURL + "\n"),
	})))
	wantCatalogRefusal(t, root, err, `source of component "unused" in "overlays/other.yaml", `+
		`helm.defaultRepository of component "unused" in "registry.yaml", helm.defaultChart of component "unused" in "registry.yaml"`)
}

func TestRefuseCatalogCredentialsReadFailure(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{recipe.RegistryFileName: []byte(providertest.EmptyRegistryYAML)})
	provider := dataDirProvider(t, dir)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	errorstest.WantReportedCode(t, RefuseCatalogCredentials(canceled, provider), errors.ErrCodeCanceled)
	if err := os.Remove(filepath.Join(dir, recipe.RegistryFileName)); err != nil {
		t.Fatal(err)
	}
	if err := RefuseCatalogCredentials(t.Context(), provider); err == nil {
		t.Error("RefuseCatalogCredentials() accepted a catalog with a file it could not read")
	}
}

// TestMake_CopiesCatalogWithoutURLCredential checks that a plain ssh login is
// accepted, and that files the catalog loader does not read as an overlay or a
// mixin are copied as they are, a credential in the values file included.
func TestMake_CopiesCatalogWithoutURLCredential(t *testing.T) {
	files := map[string][]byte{
		recipe.RegistryFileName: []byte(catalogRegistryHeader +
			"    kustomize:\n      defaultSource: git@git.example.com:org/repo\n      defaultPath: deploy\n"),
		"components/x/manifests/a.yaml": []byte("{{- if .Values.on }}\nsource: " + catalogSecretURL + "\n{{- end }}\n"),
		"components/x/values.yaml":      []byte("source: " + catalogSecretURL + "\n"),
	}
	root, err := makeCatalogBundle(t, dataDirProvider(t, providertest.WriteDir(t, files)))
	if err != nil {
		t.Fatalf("Make() = %v", err)
	}
	for name, want := range files {
		if got, readErr := os.ReadFile(filepath.Join(root, "parent", "out", "data", name)); readErr != nil || string(got) != string(want) {
			t.Errorf("data/%s = %q, %v; want %q", name, got, readErr, want)
		}
	}
}

func TestEmbeddedCatalogIsNotRefused(t *testing.T) {
	provider := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	checked := 0
	err := provider.WalkDir(t.Context(), "", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !fileformat.IsYAMLOrJSON(path) {
			return err
		}
		data, err := provider.ReadFile(t.Context(), path)
		if err != nil {
			return err
		}
		checked++
		if found := catalogCredentialFields(data); len(found) != 0 || recipe.UnreadableCatalogDocument(path, data) {
			t.Errorf("the bundler refuses %s, with credential fields %v", path, found)
		}
		return nil
	})
	if err != nil || checked == 0 {
		t.Fatalf("checked %d files, error %v", checked, err)
	}
}
