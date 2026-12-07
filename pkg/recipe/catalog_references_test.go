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

package recipe

import (
	"context"
	stderrors "errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

// catalogCopy writes the embedded catalog to a directory the test may edit.
func catalogCopy(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, GetEmbeddedFS()); err != nil {
		t.Fatal(err)
	}
	return dir
}

// catalogProvider serves dir over the embedded catalog, or alone.
func catalogProvider(t *testing.T, dir string, externalOnly bool) DataProvider {
	t.Helper()
	dp, err := NewLayeredDataProvider(NewEmbeddedDataProvider(GetEmbeddedFS(), ""),
		LayeredProviderConfig{ExternalDir: dir, ExternalOnly: externalOnly})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		EvictCachedStore(dp)
		EvictCachedRegistry(dp)
		EvictCachedCriteriaRegistry(dp)
	})
	return dp
}

// writeTestMixin adds a mixin named name with one ref to the catalog in dir.
func writeTestMixin(t *testing.T, dir, name string, ref ComponentRef) {
	t.Helper()
	mix := RecipeMixin{Kind: RecipeMixinKind, APIVersion: "aicr.run/v1beta1"}
	mix.Metadata.Name = name
	mix.Spec.ComponentRefs = []ComponentRef{ref}
	content, err := yaml.Marshal(mix)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "mixins", name+".yaml"), content, 0o600); err != nil {
		t.Fatal(err)
	}
}

// embeddedReferences returns a path of each kind the embedded catalog names,
// with the document and component that name it.
func embeddedReferences(t *testing.T) map[string]CatalogReference {
	t.Helper()
	registry, err := GetComponentRegistryFor(defaultEmbeddedProvider)
	if err != nil {
		t.Fatal(err)
	}
	store, err := LoadMetadataStoreFor(t.Context(), defaultEmbeddedProvider)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]CatalogReference{}
	for i := range registry.Components {
		comp := &registry.Components[i]
		ref := CatalogReference{OwnerKind: CatalogOwnerRegistry, Component: comp.Name}
		if _, ok := found[CatalogReferenceHealthCheck]; !ok && comp.HealthCheck.AssertFile != "" {
			ref.Kind, ref.Path = CatalogReferenceHealthCheck, comp.HealthCheck.AssertFile
			found[ref.Kind] = ref
		}
		if _, ok := found[CatalogReferenceUpgradeRecord]; !ok && comp.Upgrades.File != "" {
			ref.Kind, ref.Path = CatalogReferenceUpgradeRecord, comp.Upgrades.File
			found[ref.Kind] = ref
		}
		if _, ok := found[CatalogReferenceManifestFile]; !ok && len(comp.ManifestFiles) > 0 {
			ref.Kind, ref.Path = CatalogReferenceManifestFile, comp.ManifestFiles[0]
			found[ref.Kind] = ref
		}
	}
	for _, ref := range store.Base.Spec.ComponentRefs {
		if ref.ValuesFile != "" {
			found[CatalogReferenceValuesFile] = CatalogReference{OwnerKind: CatalogOwnerBase, Component: ref.Name,
				Kind: CatalogReferenceValuesFile, Path: ref.ValuesFile}
			break
		}
	}
	for _, kind := range []string{CatalogReferenceValuesFile, CatalogReferenceManifestFile, CatalogReferenceHealthCheck, CatalogReferenceUpgradeRecord} {
		if _, ok := found[kind]; !ok {
			t.Fatalf("the embedded catalog names no %s, so this test would prove nothing for it", kind)
		}
	}
	return found
}

func TestMissingCatalogReferencesEmbeddedCatalog(t *testing.T) {
	for _, dp := range []DataProvider{nil, defaultEmbeddedProvider} {
		missing, err := MissingCatalogReferences(t.Context(), dp)
		if err != nil {
			t.Fatal(err)
		}
		for _, ref := range missing {
			t.Errorf("%s %q %s: %v", ref.OwnerKind, ref.Owner, ref.Field, ref.Problem())
		}
	}
}

// Deleting a file the embedded catalog names is reported for each kind when
// the directory is the whole catalog, and not when the embedded layer still
// serves it.
func TestMissingCatalogReferencesByKind(t *testing.T) {
	for kind, want := range embeddedReferences(t) {
		t.Run(kind, func(t *testing.T) {
			dir := catalogCopy(t)
			if err := os.Remove(filepath.Join(dir, filepath.FromSlash(want.Path))); err != nil {
				t.Fatal(err)
			}

			layered, err := MissingCatalogReferences(t.Context(), catalogProvider(t, dir, false))
			if err != nil {
				t.Fatal(err)
			}
			if len(layered) != 0 {
				t.Errorf("layered catalog reports %+v, want the embedded layer to serve %s", layered, want.Path)
			}

			missing, err := MissingCatalogReferences(t.Context(), catalogProvider(t, dir, true))
			if err != nil {
				t.Fatal(err)
			}
			if len(missing) == 0 {
				t.Fatalf("external-only catalog reports nothing after deleting %s", want.Path)
			}
			reported := false
			for _, ref := range missing {
				if ref.Path != want.Path {
					t.Errorf("reported %s %q, want only %q", ref.Kind, ref.Path, want.Path)
				}
				if ref.Err != nil {
					t.Errorf("Err = %v, want none for a file the catalog lacks", ref.Err)
				}
				if ref.OwnerKind == want.OwnerKind && ref.Component == want.Component && ref.Kind == kind {
					reported = true
					// Resolution or bundling already fails without a values
					// file or a health check, and reads neither of the others.
					if wantRequired := kind == CatalogReferenceValuesFile || kind == CatalogReferenceHealthCheck; ref.Required != wantRequired {
						t.Errorf("Required = %v, want %v", ref.Required, wantRequired)
					}
					message := ref.Problem().Error()
					for _, part := range []string{kind, want.Path, want.Component, "is not in the catalog"} {
						if !strings.Contains(message, part) {
							t.Errorf("problem %q lacks %q", message, part)
						}
					}
					errorstest.WantReportedCode(t, ref.Problem(), aicrerrors.ErrCodeInvalidRequest)
				}
			}
			if !reported {
				t.Errorf("no reference from %s component %q among %+v", want.OwnerKind, want.Component, missing)
			}
		})
	}
}

// Every file field of a component ref is checked, in overlays and mixins,
// for disabled refs too, and each reference carries its location.
func TestMissingCatalogReferencesComponentRefFields(t *testing.T) {
	dir := catalogCopy(t)
	writeTestMixin(t, dir, "reference-test", ComponentRef{
		Name:             "cert-manager",
		Overrides:        map[string]any{componentEnabledOverrideKey: false},
		ValuesFile:       "components/cert-manager/absent-values.yaml",
		PreManifestFiles: []string{"components/cert-manager/values.yaml", "components/cert-manager/absent-pre.yaml"},
		ManifestFiles:    []string{"components/cert-manager/absent-manifest.yaml"},
	})
	overlay := "apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: reference-test-overlay\nspec:\n  base: base\n" +
		"  componentRefs:\n    - name: cert-manager\n      valuesFile: components/cert-manager/absent-overlay-values.yaml\n"
	if err := os.WriteFile(filepath.Join(dir, "overlays", "reference-test-overlay.yaml"), []byte(overlay), 0o600); err != nil {
		t.Fatal(err)
	}

	missing, err := MissingCatalogReferences(t.Context(), catalogProvider(t, dir, false))
	if err != nil {
		t.Fatal(err)
	}
	type reference struct {
		ownerKind, owner, field, kind, path string
		required                            bool
	}
	got := make([]reference, 0, len(missing))
	for _, ref := range missing {
		got = append(got, reference{ref.OwnerKind, ref.Owner, ref.Field, ref.Kind, ref.Path, ref.Required})
		if ref.Component != "cert-manager" {
			t.Errorf("component = %q, want cert-manager", ref.Component)
		}
	}
	want := []reference{
		// The overlay's ref is enabled, so bundling fails without its file.
		{CatalogOwnerOverlay, "reference-test-overlay", "spec.componentRefs[0].valuesFile", CatalogReferenceValuesFile, "components/cert-manager/absent-overlay-values.yaml", true},
		// The mixin's ref is disabled, so nothing reads its files.
		{CatalogOwnerMixin, "reference-test", "spec.componentRefs[0].valuesFile", CatalogReferenceValuesFile, "components/cert-manager/absent-values.yaml", false},
		{CatalogOwnerMixin, "reference-test", "spec.componentRefs[0].preManifestFiles[1]", CatalogReferenceManifestFile, "components/cert-manager/absent-pre.yaml", false},
		{CatalogOwnerMixin, "reference-test", "spec.componentRefs[0].manifestFiles[0]", CatalogReferenceManifestFile, "components/cert-manager/absent-manifest.yaml", false},
	}
	if !slices.Equal(got, want) {
		t.Errorf("missing references:\n got %+v\nwant %+v", got, want)
	}
}

// scriptedProvider fails chosen paths and counts reads.
type scriptedProvider struct {
	DataProvider
	fail  map[string]error
	reads map[string]int
	after func(path string)
}

func (p *scriptedProvider) ReadFile(ctx context.Context, path string) ([]byte, error) {
	p.reads[path]++
	if p.after != nil {
		defer p.after(path)
	}
	if err, ok := p.fail[path]; ok {
		return nil, err
	}
	return p.DataProvider.ReadFile(ctx, path)
}

func TestCatalogReferenceCheckReadOutcomes(t *testing.T) {
	denied := aicrerrors.New(aicrerrors.ErrCodeUnavailable, "permission denied")
	provider := &scriptedProvider{DataProvider: defaultEmbeddedProvider, reads: map[string]int{}, fail: map[string]error{
		"absent-stdlib.yaml":     fs.ErrNotExist,
		"absent-structured.yaml": aicrerrors.New(aicrerrors.ErrCodeNotFound, "no such file"),
		"unreadable.yaml":        denied,
		"uncoded.yaml":           stderrors.New("input/output error"),
	}}
	check := newCatalogReferenceCheck(t.Context(), provider.ReadFile)
	refs := []ComponentRef{
		{Name: "a", ValuesFile: "absent-stdlib.yaml"},
		{Name: "b", ValuesFile: "absent-structured.yaml"},
		{Name: "c", ValuesFile: "unreadable.yaml"},
		{Name: "d", ValuesFile: "registry.yaml"},
		{Name: "e"},
		{Name: "f", ValuesFile: "unreadable.yaml", ManifestFiles: []string{"absent-stdlib.yaml"}},
		{Name: "g", ValuesFile: "uncoded.yaml"},
	}
	check.refs(CatalogOwnerOverlay, "leaf", refs)

	missing, err := check.result()
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(missing))
	for _, ref := range missing {
		got = append(got, ref.Component+" "+ref.Path)
		// A missing file is the catalog author's error. An unreadable one
		// keeps the classification of its read failure.
		wantCode, wantCause := aicrerrors.ErrCodeInvalidRequest, ""
		switch ref.Path {
		case "unreadable.yaml":
			wantCode, wantCause = aicrerrors.ErrCodeUnavailable, "permission denied"
		case "uncoded.yaml":
			wantCode, wantCause = aicrerrors.ErrCodeInternal, "input/output error"
		}
		unreadable := wantCause != ""
		if (ref.Err != nil) != unreadable {
			t.Errorf("%s: Err = %v, want an error only for an unreadable file", ref.Path, ref.Err)
		}
		errorstest.WantReportedCode(t, ref.Problem(), wantCode)
		message := ref.Problem().Error()
		if unreadable != strings.Contains(message, "cannot be read") || !strings.Contains(message, wantCause) {
			t.Errorf("%s: problem %q does not match the read outcome", ref.Path, message)
		}
	}
	want := []string{"a absent-stdlib.yaml", "b absent-structured.yaml", "c unreadable.yaml", "f unreadable.yaml", "f absent-stdlib.yaml", "g uncoded.yaml"}
	if !slices.Equal(got, want) {
		t.Errorf("reported %v, want %v", got, want)
	}
	for path, count := range provider.reads {
		if count != 1 {
			t.Errorf("%s was read %d times, want once", path, count)
		}
	}
	if len(provider.reads) != 5 {
		t.Errorf("read %d paths, want 5: an empty path is no reference", len(provider.reads))
	}
}

func TestCatalogReferenceCheckHonorsContext(t *testing.T) {
	t.Run("canceled before the check", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		missing, err := MissingCatalogReferences(ctx, defaultEmbeddedProvider)
		errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)
		if missing != nil {
			t.Errorf("result = %+v, want none from an interrupted check", missing)
		}
	})
	t.Run("canceled before the catalog loads", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := MissingCatalogReferences(ctx, catalogProvider(t, catalogCopy(t), false))
		errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)
	})
	t.Run("canceled during the check", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		provider := &scriptedProvider{DataProvider: defaultEmbeddedProvider, reads: map[string]int{},
			fail: map[string]error{"first.yaml": fs.ErrNotExist}, after: func(string) { cancel() }}
		check := newCatalogReferenceCheck(ctx, provider.ReadFile)
		check.refs(CatalogOwnerOverlay, "leaf", []ComponentRef{
			{Name: "a", ValuesFile: "first.yaml"}, {Name: "b", ValuesFile: "second.yaml"},
		})

		missing, err := check.result()
		errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)
		if missing != nil {
			t.Errorf("result = %+v, want none from an interrupted check", missing)
		}
		if provider.reads["second.yaml"] != 0 {
			t.Error("the check kept reading after its context ended")
		}
	})
}

// referenceDiagnostics returns the diagnostics whose message names path.
func referenceDiagnostics(diagnostics []StaticDiagnostic, path string) []StaticDiagnostic {
	var out []StaticDiagnostic
	for _, d := range diagnostics {
		if strings.Contains(d.Message, `"`+path+`"`) {
			out = append(out, d)
		}
	}
	return out
}

// Catalog validation reports a reference the catalog cannot serve on the
// document that names it.
func TestValidateStaticCatalogReportsMissingReferences(t *testing.T) {
	refs := embeddedReferences(t)
	registryField := func(kind, suffix string) string {
		return "components[" + refs[kind].Component + "]" + suffix
	}
	tests := []struct {
		kind         string
		wantFile     string
		wantField    string // a prefix when it ends in "["
		wantSeverity string
	}{
		{CatalogReferenceValuesFile, "overlays/base.yaml", "spec.componentRefs[", "error"},
		// Nothing rejects a catalog for these two today, so they are reported
		// without failing validation.
		{CatalogReferenceManifestFile, "registry.yaml", registryField(CatalogReferenceManifestFile, ".manifestFiles[0]"), "info"},
		{CatalogReferenceUpgradeRecord, "registry.yaml", registryField(CatalogReferenceUpgradeRecord, ".upgrades.file"), "info"},
		// The registry check already reads the health check to inspect it.
		{CatalogReferenceHealthCheck, "registry.yaml", "components.healthCheck.assertFile", "error"},
	}
	for _, tt := range tests {
		t.Run(tt.kind, func(t *testing.T) {
			path := refs[tt.kind].Path
			dir := catalogCopy(t)
			if err := os.Remove(filepath.Join(dir, filepath.FromSlash(path))); err != nil {
				t.Fatal(err)
			}

			layered, err := ValidateStatic(t.Context(), "", dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := referenceDiagnostics(layered, path); len(got) != 0 {
				t.Errorf("layered catalog reports %+v, want the embedded layer to serve %s", got, path)
			}

			diagnostics, err := ValidateStaticDirectory(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			matched := 0
			for _, d := range referenceDiagnostics(diagnostics, path) {
				if d.File != tt.wantFile || !strings.HasPrefix(d.Field, tt.wantField) {
					continue
				}
				matched++
				if d.Severity != tt.wantSeverity {
					t.Errorf("severity = %q, want %q", d.Severity, tt.wantSeverity)
				}
			}
			all := referenceDiagnostics(diagnostics, path)
			if matched != 1 {
				t.Errorf("%d diagnostics on %s %s for %s, want one; all: %+v", matched, tt.wantFile, tt.wantField, path, all)
			}
			onFile := 0
			for _, d := range all {
				if d.File == tt.wantFile {
					onFile++
				}
			}
			if tt.wantFile == "registry.yaml" && onFile != 1 {
				t.Errorf("%d diagnostics on registry.yaml for %s, want one", onFile, path)
			}
		})
	}

	t.Run("overlay and mixin", func(t *testing.T) {
		dir := catalogCopy(t)
		writeTestMixin(t, dir, "reference-test", ComponentRef{Name: "cert-manager", ValuesFile: "components/cert-manager/absent-values.yaml"})
		overlay := "apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: reference-test-overlay\nspec:\n  base: base\n" +
			"  componentRefs:\n    - name: cert-manager\n      manifestFiles:\n        - components/cert-manager/absent-manifest.yaml\n"
		if err := os.WriteFile(filepath.Join(dir, "overlays", "nested-reference-test.yaml"), []byte(overlay), 0o600); err != nil {
			t.Fatal(err)
		}
		diagnostics, err := ValidateStatic(t.Context(), "", dir)
		if err != nil {
			t.Fatal(err)
		}
		want := []StaticDiagnostic{
			{File: "overlays/nested-reference-test.yaml", Field: "spec.componentRefs[0].manifestFiles[0]", Severity: "error",
				Message: `[INVALID_REQUEST] manifest file "components/cert-manager/absent-manifest.yaml" of component "cert-manager" is not in the catalog`},
			{File: "mixins/reference-test.yaml", Field: "spec.componentRefs[0].valuesFile", Severity: "error",
				Message: `[INVALID_REQUEST] values file "components/cert-manager/absent-values.yaml" of component "cert-manager" is not in the catalog`},
		}
		if !slices.Equal(diagnostics, want) {
			t.Errorf("diagnostics:\n got %+v\nwant %+v", diagnostics, want)
		}
	})
}

// Validating one file reports the references that file makes.
func TestValidateStaticFileReportsMissingReferences(t *testing.T) {
	const absent = "components/cert-manager/absent-values.yaml"
	mixin := "apiVersion: aicr.run/v1beta1\nkind: RecipeMixin\nmetadata:\n  name: reference-test\nspec:\n" +
		"  componentRefs:\n    - name: cert-manager\n      valuesFile: " + absent + "\n"
	overlay := "apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: reference-test-overlay\nspec:\n  base: base\n" +
		"  componentRefs:\n    - name: cert-manager\n      valuesFile: " + absent + "\n"

	inputs := map[string]struct{ file, content string }{
		"mixin":   {"mixins/reference-test.yaml", mixin},
		"overlay": {"overlays/reference-test-overlay.yaml", overlay},
	}
	for name, input := range inputs {
		t.Run(name, func(t *testing.T) {
			data := catalogCopy(t)
			path := filepath.Join(data, filepath.FromSlash(input.file))
			if err := os.WriteFile(path, []byte(input.content), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, dataDir := range []string{"", data} {
				diagnostics, err := ValidateStatic(t.Context(), path, dataDir)
				if err != nil {
					t.Fatal(err)
				}
				want := []StaticDiagnostic{{File: path, Field: "spec.componentRefs[0].valuesFile", Severity: "error",
					Message: `[INVALID_REQUEST] values file "` + absent + `" of component "cert-manager" is not in the catalog`}}
				if !slices.Equal(diagnostics, want) {
					t.Errorf("--data %q: diagnostics %+v, want %+v", dataDir, diagnostics, want)
				}
			}
			// The same file is clean once the --data directory supplies the path.
			target := filepath.Join(data, filepath.FromSlash(absent))
			if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(target, []byte("installCRDs: true\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			diagnostics, err := ValidateStatic(t.Context(), path, data)
			if err != nil {
				t.Fatal(err)
			}
			if len(diagnostics) != 0 {
				t.Errorf("diagnostics %+v, want none once the directory has the file", diagnostics)
			}
		})
	}

	t.Run("registry", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, RegistryFileName)
		content := `apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: example
    displayName: Example
    class: ops
    upgrades:
      file: components/example/upgrades.yaml
    manifestFiles:
      - components/example/manifests/extra.yaml
`
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		diagnostics, err := ValidateStatic(t.Context(), path, "")
		if err != nil {
			t.Fatal(err)
		}
		want := []StaticDiagnostic{
			{File: path, Field: "components[example].manifestFiles[0]", Severity: "info",
				Message: `[INVALID_REQUEST] manifest file "components/example/manifests/extra.yaml" of component "example" is not in the catalog`},
			{File: path, Field: "components[example].upgrades.file", Severity: "info",
				Message: `[INVALID_REQUEST] upgrade record "components/example/upgrades.yaml" of component "example" is not in the catalog`},
		}
		if !slices.Equal(diagnostics, want) {
			t.Errorf("diagnostics:\n got %+v\nwant %+v", diagnostics, want)
		}

		// A registry validated on its own finds the files next to it.
		for _, name := range []string{"components/example/upgrades.yaml", "components/example/manifests/extra.yaml"} {
			target := filepath.Join(dir, filepath.FromSlash(name))
			if err = os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(target, []byte("{}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		diagnostics, err = ValidateStatic(t.Context(), path, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(diagnostics) != 0 {
			t.Errorf("diagnostics %+v, want none once the files sit next to the registry", diagnostics)
		}
	})
}

// A layered catalog merges the user's registry into the embedded one, so a
// registry diagnostic names its component and not a position, and a reference
// nothing reads today does not fail validation.
func TestValidateStaticLayeredRegistryReference(t *testing.T) {
	dir := t.TempDir()
	registry := `apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: reference-test
    displayName: Reference Test
    class: ops
    upgrades:
      file: components/reference-test/upgrades.yaml
    manifestFiles:
      - components/reference-test/manifests/extra.yaml
`
	if err := os.WriteFile(filepath.Join(dir, RegistryFileName), []byte(registry), 0o600); err != nil {
		t.Fatal(err)
	}
	diagnostics, err := ValidateStatic(t.Context(), "", dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []StaticDiagnostic{
		{File: "registry.yaml", Field: "components[reference-test].manifestFiles[0]", Severity: "info",
			Message: `[INVALID_REQUEST] manifest file "components/reference-test/manifests/extra.yaml" of component "reference-test" is not in the catalog`},
		{File: "registry.yaml", Field: "components[reference-test].upgrades.file", Severity: "info",
			Message: `[INVALID_REQUEST] upgrade record "components/reference-test/upgrades.yaml" of component "reference-test" is not in the catalog`},
	}
	if !slices.Equal(diagnostics, want) {
		t.Errorf("diagnostics:\n got %+v\nwant %+v", diagnostics, want)
	}
}

// A disabled ref's files are never read, so a missing one is reported
// without failing validation, for a catalog and for a single file.
func TestValidateStaticDisabledRefReference(t *testing.T) {
	const absent = "components/cert-manager/absent-values.yaml"
	dir := catalogCopy(t)
	writeTestMixin(t, dir, "reference-test", ComponentRef{Name: "cert-manager", ValuesFile: absent,
		Overrides: map[string]any{componentEnabledOverrideKey: false}})
	want := StaticDiagnostic{Field: "spec.componentRefs[0].valuesFile", Severity: "info",
		Message: `[INVALID_REQUEST] values file "` + absent + `" of component "cert-manager" is not in the catalog`}

	path := filepath.Join(dir, "mixins", "reference-test.yaml")
	for name, run := range map[string]struct {
		file     string
		validate func() ([]StaticDiagnostic, error)
	}{
		"catalog": {"mixins/reference-test.yaml", func() ([]StaticDiagnostic, error) { return ValidateStatic(t.Context(), "", dir) }},
		"file":    {path, func() ([]StaticDiagnostic, error) { return ValidateStatic(t.Context(), path, dir) }},
	} {
		t.Run(name, func(t *testing.T) {
			diagnostics, err := run.validate()
			if err != nil {
				t.Fatal(err)
			}
			want.File = run.file
			if !slices.Equal(diagnostics, []StaticDiagnostic{want}) {
				t.Errorf("diagnostics %+v, want %+v", diagnostics, want)
			}
		})
	}
}
