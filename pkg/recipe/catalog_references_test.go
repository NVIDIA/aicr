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

	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe/providertest"
)

// Paths the small catalog names. Each test removes or adds files around them.
const (
	smallValues      = "components/custom/values.yaml"
	smallManifest    = "components/custom/manifests/extra.yaml"
	smallHealthCheck = "checks/custom/health-check.yaml"
	smallUpgrades    = "components/custom/upgrades.yaml"
	smallSizing      = "components/custom/sizing.yaml"
)

const smallOverlayHeader = "apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: "

// smallCatalog returns a complete standalone catalog of one component whose
// registry entry names a manifest file, a health check, an upgrade record and
// a sizing file,
// a base recipe that names its values file, and one selectable leaf. "custom"
// is deliberately not the first registry entry.
func smallCatalog() map[string][]byte {
	return map[string][]byte{
		"registry.yaml": []byte("apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents:\n" +
			"  - name: unused\n    displayName: Unused\n    class: ops\n    helm:\n      defaultRepository: https://example.invalid/charts\n" +
			"      defaultChart: unused\n      defaultVersion: 1.0.0\n" +
			"  - name: custom\n    displayName: Custom\n    class: ops\n    helm:\n      defaultRepository: https://example.invalid/charts\n" +
			"      defaultChart: custom\n      defaultVersion: 1.2.3\n" +
			"    healthCheck:\n      assertFile: " + smallHealthCheck + "\n" +
			"    upgrades:\n      file: " + smallUpgrades + "\n" +
			"    sizing:\n      file: " + smallSizing + "\n" +
			"    manifestFiles:\n      - " + smallManifest + "\n"),
		"overlays/base.yaml": []byte(smallOverlayHeader + "base\nspec:\n" +
			"  componentRefs:\n    - name: custom\n      type: helm\n      valuesFile: " + smallValues + "\n"),
		"overlays/eks.yaml": []byte(smallOverlayHeader + "small-eks\nspec:\n  base: base\n  criteria:\n    service: eks\n"),
		smallValues:         []byte("marker: small\n"),
		smallManifest:       []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: extra\n"),
		smallHealthCheck:    []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: health\n"),
		smallUpgrades:       []byte("{}\n"),
		smallSizing:         []byte("{}\n"),
	}
}

// smallCatalogDir writes the small catalog, after edit has changed it.
func smallCatalogDir(t *testing.T, edit func(files map[string][]byte)) string {
	t.Helper()
	files := smallCatalog()
	if edit != nil {
		edit(files)
	}
	return providertest.WriteDir(t, files)
}

// catalogProvider serves dir over the embedded catalog, or alone.
func catalogProvider(t *testing.T, dir string, externalOnly bool) DataProvider {
	t.Helper()
	dp, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), ""),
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

// The one check against the real catalog: nothing the embedded catalog names
// is missing from it.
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

func TestMissingCatalogReferencesByKind(t *testing.T) {
	complete, err := MissingCatalogReferences(t.Context(), catalogProvider(t, smallCatalogDir(t, nil), true))
	if err != nil {
		t.Fatal(err)
	}
	if len(complete) != 0 {
		t.Fatalf("the complete small catalog reports %+v", complete)
	}

	tests := []struct {
		path string
		want CatalogReference
	}{
		{smallValues, CatalogReference{OwnerKind: CatalogOwnerBase, Component: "custom",
			Field: "spec.componentRefs[0].valuesFile", Kind: CatalogReferenceValuesFile}},
		{smallManifest, CatalogReference{OwnerKind: CatalogOwnerRegistry, Component: "custom",
			Field: "components[custom].manifestFiles[0]", Kind: CatalogReferenceManifestFile}},
		// Every resolved recipe fails without the health check.
		{smallHealthCheck, CatalogReference{OwnerKind: CatalogOwnerRegistry, Component: "custom",
			Field: "components[custom].healthCheck.assertFile", Kind: CatalogReferenceHealthCheck, Required: true}},
		{smallUpgrades, CatalogReference{OwnerKind: CatalogOwnerRegistry, Component: "custom",
			Field: "components[custom].upgrades.file", Kind: CatalogReferenceUpgradeRecord}},
		{smallSizing, CatalogReference{OwnerKind: CatalogOwnerRegistry, Component: "custom",
			Field: "components[custom].sizing.file", Kind: CatalogReferenceSizingFile}},
	}
	for _, tt := range tests {
		t.Run(tt.want.Kind, func(t *testing.T) {
			dir := smallCatalogDir(t, func(files map[string][]byte) { delete(files, tt.path) })
			missing, err := MissingCatalogReferences(t.Context(), catalogProvider(t, dir, true))
			if err != nil {
				t.Fatal(err)
			}
			tt.want.Path = tt.path
			if !slices.Equal(missing, []CatalogReference{tt.want}) {
				t.Fatalf("missing = %+v, want %+v", missing, tt.want)
			}
			message := missing[0].Problem().Error()
			for _, part := range []string{tt.want.Kind, tt.path, `"custom"`, "is not in the catalog"} {
				if !strings.Contains(message, part) {
					t.Errorf("problem %q lacks %q", message, part)
				}
			}
			errorstest.WantReportedCode(t, missing[0].Problem(), aicrerrors.ErrCodeInvalidRequest)
		})
	}
}

// A catalog that does not load is an error, never an empty result, which
// would read as every reference resolving.
func TestMissingCatalogReferencesLoadError(t *testing.T) {
	for name, edit := range map[string]func(files map[string][]byte){
		"malformed registry": func(files map[string][]byte) { files["registry.yaml"] = []byte("components: [\n") },
		"malformed overlay":  func(files map[string][]byte) { files["overlays/eks.yaml"] = []byte("spec: [\n") },
	} {
		t.Run(name, func(t *testing.T) {
			missing, err := MissingCatalogReferences(t.Context(), catalogProvider(t, smallCatalogDir(t, edit), true))
			if err == nil {
				t.Fatal("error = nil, want the load error")
			}
			if missing != nil {
				t.Errorf("result = %+v, want none from a catalog that does not load", missing)
			}
		})
	}
}

// A layered catalog serves a path from either layer, and a standalone one
// only from its own directory.
func TestCatalogReferenceCheckResolvesEitherLayer(t *testing.T) {
	const embeddedOnly = "components/cert-manager/values.yaml"
	if _, err := defaultEmbeddedProvider.ReadFile(t.Context(), embeddedOnly); err != nil {
		t.Fatalf("the embedded catalog lacks %s, so this test would prove nothing: %v", embeddedOnly, err)
	}
	dir := smallCatalogDir(t, nil)
	refs := []ComponentRef{{Name: "custom", ValuesFile: embeddedOnly, ManifestFiles: []string{smallManifest}}}
	for _, tt := range []struct {
		name         string
		externalOnly bool
		want         []string
	}{
		{"layered", false, nil},
		{"standalone", true, []string{embeddedOnly}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			check := newCatalogReferenceCheck(t.Context(), catalogProvider(t, dir, tt.externalOnly).ReadFile)
			check.refs(CatalogOwnerOverlay, "leaf", refs)
			missing, err := check.result()
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, ref := range missing {
				got = append(got, ref.Path)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("missing %v, want %v", got, tt.want)
			}
		})
	}
}

// Every file field of a component ref is checked, in overlays and mixins,
// for disabled refs too, and each reference carries its location. None is
// Required: the document alone does not say a resolved recipe keeps the path.
func TestMissingCatalogReferencesComponentRefFields(t *testing.T) {
	dir := smallCatalogDir(t, func(files map[string][]byte) {
		files["overlays/leaf.yaml"] = []byte(smallOverlayHeader + "reference-test-overlay\nspec:\n  base: base\n" +
			"  componentRefs:\n    - name: custom\n      valuesFile: components/custom/absent-overlay-values.yaml\n")
		files["mixins/reference-test.yaml"] = []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMixin\nmetadata:\n  name: reference-test\nspec:\n" +
			"  componentRefs:\n    - name: custom\n      overrides:\n        enabled: false\n" +
			"      valuesFile: components/custom/absent-values.yaml\n" +
			"      preManifestFiles:\n        - " + smallManifest + "\n        - components/custom/absent-pre.yaml\n" +
			"      manifestFiles:\n        - components/custom/absent-manifest.yaml\n")
	})

	missing, err := MissingCatalogReferences(t.Context(), catalogProvider(t, dir, true))
	if err != nil {
		t.Fatal(err)
	}
	want := []CatalogReference{
		{OwnerKind: CatalogOwnerOverlay, Owner: "reference-test-overlay", Component: "custom", Kind: CatalogReferenceValuesFile,
			Field: "spec.componentRefs[0].valuesFile", Path: "components/custom/absent-overlay-values.yaml"},
		{OwnerKind: CatalogOwnerMixin, Owner: "reference-test", Component: "custom", Kind: CatalogReferenceValuesFile,
			Field: "spec.componentRefs[0].valuesFile", Path: "components/custom/absent-values.yaml"},
		{OwnerKind: CatalogOwnerMixin, Owner: "reference-test", Component: "custom", Kind: CatalogReferenceManifestFile,
			Field: "spec.componentRefs[0].preManifestFiles[1]", Path: "components/custom/absent-pre.yaml"},
		{OwnerKind: CatalogOwnerMixin, Owner: "reference-test", Component: "custom", Kind: CatalogReferenceManifestFile,
			Field: "spec.componentRefs[0].manifestFiles[0]", Path: "components/custom/absent-manifest.yaml"},
	}
	if !slices.Equal(missing, want) {
		t.Errorf("missing references:\n got %+v\nwant %+v", missing, want)
	}
}

// cancelingWalk cancels the caller's context when the catalog is walked, as
// the metadata store does while it loads.
type cancelingWalk struct {
	DataProvider
	cancel context.CancelFunc
}

func (p *cancelingWalk) WalkDir(ctx context.Context, root string, fn fs.WalkDirFunc) error {
	p.cancel()
	return p.DataProvider.WalkDir(ctx, root, fn)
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
	absent := map[string]error{"first.yaml": fs.ErrNotExist, "second.yaml": fs.ErrNotExist}
	interrupted := func(t *testing.T, check *catalogReferenceCheck) {
		t.Helper()
		missing, err := check.result()
		errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)
		if missing != nil {
			t.Errorf("result = %+v, want none from an interrupted check", missing)
		}
	}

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
		_, err := MissingCatalogReferences(ctx, catalogProvider(t, smallCatalogDir(t, nil), true))
		errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)
	})
	t.Run("canceled while the catalog loads", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		provider := &cancelingWalk{DataProvider: catalogProvider(t, smallCatalogDir(t, nil), true), cancel: cancel}
		t.Cleanup(func() {
			EvictCachedStore(provider)
			EvictCachedRegistry(provider)
			EvictCachedCriteriaRegistry(provider)
		})
		missing, err := MissingCatalogReferences(ctx, provider)
		errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)
		if missing != nil {
			t.Errorf("result = %+v, want none from an interrupted check", missing)
		}
	})
	t.Run("canceled during a read", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		provider := &scriptedProvider{DataProvider: defaultEmbeddedProvider, reads: map[string]int{},
			fail: absent, after: func(string) { cancel() }}
		check := newCatalogReferenceCheck(ctx, provider.ReadFile)
		check.refs(CatalogOwnerOverlay, "leaf", []ComponentRef{
			{Name: "a", ValuesFile: "first.yaml"}, {Name: "b", ValuesFile: "second.yaml"},
		})
		interrupted(t, check)
		if provider.reads["second.yaml"] != 0 {
			t.Error("the check kept reading after its context ended")
		}
	})
	// A path two fields share is read once. The second use must still see
	// that the context ended in between.
	t.Run("canceled before a cached outcome is used", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		provider := &scriptedProvider{DataProvider: defaultEmbeddedProvider, reads: map[string]int{}, fail: absent}
		check := newCatalogReferenceCheck(ctx, provider.ReadFile)
		check.refs(CatalogOwnerOverlay, "leaf", []ComponentRef{{Name: "a", ValuesFile: "first.yaml"}})
		cancel()
		check.refs(CatalogOwnerOverlay, "leaf", []ComponentRef{{Name: "b", ValuesFile: "first.yaml"}})
		if len(check.missing) != 1 {
			t.Errorf("recorded %d references, want the one made before the context ended", len(check.missing))
		}
		interrupted(t, check)
	})
	t.Run("canceled after the last reference", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		provider := &scriptedProvider{DataProvider: defaultEmbeddedProvider, reads: map[string]int{}, fail: absent}
		check := newCatalogReferenceCheck(ctx, provider.ReadFile)
		check.refs(CatalogOwnerOverlay, "leaf", []ComponentRef{{Name: "a", ValuesFile: "first.yaml"}})
		cancel()
		interrupted(t, check)
	})
}

// smallOverlay returns an overlay document with one ref to "custom".
func smallOverlay(name, base, criteria, ref string) []byte {
	doc := smallOverlayHeader + name + "\nspec:\n  base: " + base + "\n"
	if criteria != "" {
		doc += "  criteria:\n    service: " + criteria + "\n"
	}
	return []byte(doc + "  componentRefs:\n    - name: custom\n" + ref)
}

const absentValues = "components/custom/absent-values.yaml"

// A manifest renamed by #4217, by its earlier and its current path.
const (
	earlierManifest = "components/sriov-ib-networks/manifests/nvke-vr200.yaml"
	currentManifest = "components/sriov-ib-networks/manifests/nvke-vera-rubin-nvl72.yaml"
)

// wantReference is one expected diagnostic for a missing file.
func wantReference(file, field, severity, kind, path string) StaticDiagnostic {
	return StaticDiagnostic{File: file, Field: field, Severity: severity,
		Message: "[INVALID_REQUEST] " + kind + ` "` + path + `" of component "custom" is not in the catalog`}
}

// Catalog validation fails for a missing file only when a recipe it resolved
// reads that file, which is when bundling the recipe fails. Any other missing
// file is reported without failing.
func TestValidateStaticCatalogReportsMissingReferences(t *testing.T) {
	tests := []struct {
		name string
		edit func(files map[string][]byte)
		want []StaticDiagnostic
	}{
		{name: "complete catalog"},
		{
			name: "values file only the base recipe reads",
			edit: func(files map[string][]byte) {
				delete(files, "overlays/eks.yaml")
				delete(files, smallValues)
			},
			want: []StaticDiagnostic{wantReference("overlays/base.yaml", "spec.componentRefs[0].valuesFile", "error", CatalogReferenceValuesFile, smallValues)},
		},
		{
			name: "values file the leaf inherits from the base",
			edit: func(files map[string][]byte) { delete(files, smallValues) },
			want: []StaticDiagnostic{wantReference("overlays/base.yaml", "spec.componentRefs[0].valuesFile", "error", CatalogReferenceValuesFile, smallValues)},
		},
		{
			name: "registry manifest the leaf inherits",
			edit: func(files map[string][]byte) { delete(files, smallManifest) },
			want: []StaticDiagnostic{wantReference("registry.yaml", "components[custom].manifestFiles[0]", "error", CatalogReferenceManifestFile, smallManifest)},
		},
		{
			// The leaf's own manifest list replaces the registry's, so no
			// resolved recipe reads the registry's file.
			name: "registry manifest every recipe replaces",
			edit: func(files map[string][]byte) {
				delete(files, smallManifest)
				files["components/custom/manifests/own.yaml"] = []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: own\n")
				files["overlays/base.yaml"] = []byte(smallOverlayHeader + "base\nspec:\n  componentRefs:\n    - name: custom\n      type: helm\n" +
					"      valuesFile: " + smallValues + "\n      manifestFiles:\n        - components/custom/manifests/own.yaml\n")
			},
			want: []StaticDiagnostic{wantReference("registry.yaml", "components[custom].manifestFiles[0]", "info", CatalogReferenceManifestFile, smallManifest)},
		},
		{
			name: "upgrade record",
			edit: func(files map[string][]byte) { delete(files, smallUpgrades) },
			want: []StaticDiagnostic{wantReference("registry.yaml", "components[custom].upgrades.file", "info", CatalogReferenceUpgradeRecord, smallUpgrades)},
		},
		{
			// An argocd-helm bundle of the leaf loads the sizing file.
			name: "sizing file of a component the leaf enables",
			edit: func(files map[string][]byte) { delete(files, smallSizing) },
			want: []StaticDiagnostic{wantReference("registry.yaml", "components[custom].sizing.file", "error", CatalogReferenceSizingFile, smallSizing)},
		},
		{
			// The base recipe resolves too, so the base disables it.
			name: "sizing file of a component every recipe disables",
			edit: func(files map[string][]byte) {
				delete(files, smallSizing)
				files["overlays/base.yaml"] = []byte(smallOverlayHeader + "base\nspec:\n" +
					"  componentRefs:\n    - name: custom\n      type: helm\n      valuesFile: " + smallValues + "\n      overrides:\n        enabled: false\n")
			},
			want: []StaticDiagnostic{wantReference("registry.yaml", "components[custom].sizing.file", "info", CatalogReferenceSizingFile, smallSizing)},
		},
		{
			// A parent no query selects names a missing file, and its only
			// selectable child replaces it: the catalog resolves and bundles.
			name: "parent reference every child replaces",
			edit: func(files map[string][]byte) {
				files["components/custom/new.yaml"] = []byte("marker: new\n")
				files["overlays/parent.yaml"] = smallOverlay("parent", "base", "", "      valuesFile: "+absentValues+"\n")
				files["overlays/child.yaml"] = smallOverlay("child", "parent", "gke", "      valuesFile: components/custom/new.yaml\n")
			},
			want: []StaticDiagnostic{wantReference("overlays/parent.yaml", "spec.componentRefs[0].valuesFile", "info", CatalogReferenceValuesFile, absentValues)},
		},
		{
			name: "leaf that keeps its parent's missing file",
			edit: func(files map[string][]byte) {
				files["overlays/parent.yaml"] = smallOverlay("parent", "base", "", "      valuesFile: "+absentValues+"\n")
				files["overlays/child.yaml"] = smallOverlay("child", "parent", "gke", "      overrides:\n        marker: child\n")
			},
			want: []StaticDiagnostic{wantReference("overlays/parent.yaml", "spec.componentRefs[0].valuesFile", "error", CatalogReferenceValuesFile, absentValues)},
		},
		{
			name: "pre-manifest file a leaf reads",
			edit: func(files map[string][]byte) {
				files["overlays/pre.yaml"] = smallOverlay("pre", "base", "gke", "      preManifestFiles:\n        - components/custom/absent-pre.yaml\n")
			},
			want: []StaticDiagnostic{wantReference("overlays/pre.yaml", "spec.componentRefs[0].preManifestFiles[0]", "error",
				CatalogReferenceManifestFile, "components/custom/absent-pre.yaml")},
		},
		{
			// The registry keeps the path as written, and a resolved recipe
			// names the manifest by its current path, which bundling reads.
			name: "registry manifest named by its earlier path",
			edit: func(files map[string][]byte) {
				delete(files, smallManifest)
				files["registry.yaml"] = []byte(strings.Replace(string(files["registry.yaml"]), smallManifest, earlierManifest, 1))
			},
			want: []StaticDiagnostic{wantReference("registry.yaml", "components[custom].manifestFiles[0]", "error",
				CatalogReferenceManifestFile, earlierManifest)},
		},
		{
			// Resolution writes a renamed manifest's current path in its
			// canonical form, without the "./".
			name: "registry manifest named by its current path with a leading ./",
			edit: func(files map[string][]byte) {
				delete(files, smallManifest)
				files["registry.yaml"] = []byte(strings.Replace(string(files["registry.yaml"]), smallManifest, "./"+currentManifest, 1))
			},
			want: []StaticDiagnostic{wantReference("registry.yaml", "components[custom].manifestFiles[0]", "error",
				CatalogReferenceManifestFile, "./"+currentManifest)},
		},
		{
			// Loading an overlay already rewrites the path, with a deprecation
			// warning, so the diagnostic names the current one.
			name: "overlay manifest named by its earlier path",
			edit: func(files map[string][]byte) {
				files["overlays/base.yaml"] = []byte(smallOverlayHeader + "base\nspec:\n  componentRefs:\n    - name: custom\n      type: helm\n" +
					"      valuesFile: " + smallValues + "\n      manifestFiles:\n        - " + earlierManifest + "\n")
			},
			want: []StaticDiagnostic{wantReference("overlays/base.yaml", "spec.componentRefs[0].manifestFiles[0]", "error",
				CatalogReferenceManifestFile, currentManifest)},
		},
		{
			name: "earlier manifest path the catalog has under its current name",
			edit: func(files map[string][]byte) {
				files[currentManifest] = []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: renamed\n")
				files["overlays/base.yaml"] = []byte(smallOverlayHeader + "base\nspec:\n  componentRefs:\n    - name: custom\n      type: helm\n" +
					"      valuesFile: " + smallValues + "\n      manifestFiles:\n        - " + earlierManifest + "\n")
			},
		},
		{
			name: "current manifest path the catalog has under its earlier name",
			edit: func(files map[string][]byte) {
				files[earlierManifest] = []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: renamed\n")
				files["overlays/base.yaml"] = []byte(smallOverlayHeader + "base\nspec:\n  componentRefs:\n    - name: custom\n      type: helm\n" +
					"      valuesFile: " + smallValues + "\n      manifestFiles:\n        - " + currentManifest + "\n")
			},
		},
		{
			// Bundling resolves values for every component, whatever its
			// type, so a Kustomize component's missing values file fails it.
			name: "values file of a Kustomize component",
			edit: func(files map[string][]byte) {
				files["overlays/kustomize.yaml"] = []byte(smallOverlayHeader + "kustomize\nspec:\n  base: base\n  criteria:\n    service: gke\n" +
					"  componentRefs:\n    - name: unused\n      type: Kustomize\n      path: deploy\n      valuesFile: " + absentValues + "\n")
			},
			want: []StaticDiagnostic{{File: "overlays/kustomize.yaml", Field: "spec.componentRefs[0].valuesFile", Severity: "error",
				Message: `[INVALID_REQUEST] values file "` + absentValues + `" of component "unused" is not in the catalog`}},
		},
		{
			// A resolved recipe keeps a path as written, so "./" must not
			// hide that the recipe reads it.
			name: "paths a leaf reads written with a leading ./",
			edit: func(files map[string][]byte) {
				files["registry.yaml"] = []byte(strings.Replace(string(files["registry.yaml"]), "      - "+smallManifest, "      - ./"+smallManifest, 1))
				delete(files, smallManifest)
				files["overlays/dotted.yaml"] = smallOverlay("dotted", "base", "gke",
					"      valuesFile: ./"+absentValues+"\n      preManifestFiles:\n        - ./components/custom/absent-pre.yaml\n")
			},
			// The registry is reported after the overlays it is checked
			// against.
			want: []StaticDiagnostic{
				wantReference("overlays/dotted.yaml", "spec.componentRefs[0].valuesFile", "error", CatalogReferenceValuesFile, "./"+absentValues),
				wantReference("overlays/dotted.yaml", "spec.componentRefs[0].preManifestFiles[0]", "error",
					CatalogReferenceManifestFile, "./components/custom/absent-pre.yaml"),
				wantReference("registry.yaml", "components[custom].manifestFiles[0]", "error", CatalogReferenceManifestFile, "./"+smallManifest),
			},
		},
		{
			name: "empty registry manifest entry a leaf inherits",
			edit: func(files map[string][]byte) {
				files["registry.yaml"] = []byte(strings.Replace(string(files["registry.yaml"]), "      - "+smallManifest+"\n",
					"      - "+smallManifest+"\n      - \"\"\n", 1))
			},
			want: []StaticDiagnostic{{File: "registry.yaml", Field: "components[custom].manifestFiles[1]", Severity: "error",
				Message: `[INVALID_REQUEST] manifest file entry of component "custom" is empty`}},
		},
		{
			name: "empty manifest and pre-manifest entries a leaf reads",
			edit: func(files map[string][]byte) {
				files["overlays/empty.yaml"] = smallOverlay("empty", "base", "gke",
					"      preManifestFiles:\n        - \"\"\n      manifestFiles:\n        - \"\"\n")
			},
			want: []StaticDiagnostic{
				{File: "overlays/empty.yaml", Field: "spec.componentRefs[0].preManifestFiles[0]", Severity: "error",
					Message: `[INVALID_REQUEST] manifest file entry of component "custom" is empty`},
				{File: "overlays/empty.yaml", Field: "spec.componentRefs[0].manifestFiles[0]", Severity: "error",
					Message: `[INVALID_REQUEST] manifest file entry of component "custom" is empty`},
			},
		},
		{
			// The resolved leaf also has a ref with no values file, which
			// must not count as reading the empty entry's path.
			name: "empty manifest entry no recipe reads",
			edit: func(files map[string][]byte) {
				files["overlays/eks.yaml"] = []byte(smallOverlayHeader + "small-eks\nspec:\n  base: base\n  criteria:\n    service: eks\n" +
					"  componentRefs:\n    - name: unused\n      type: helm\n")
				files["mixins/reference-test.yaml"] = []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMixin\nmetadata:\n  name: reference-test\nspec:\n" +
					"  componentRefs:\n    - name: custom\n      manifestFiles:\n        - \"\"\n")
			},
			want: []StaticDiagnostic{{File: "mixins/reference-test.yaml", Field: "spec.componentRefs[0].manifestFiles[0]", Severity: "info",
				Message: `[INVALID_REQUEST] manifest file entry of component "custom" is empty`}},
		},
		{
			name: "leaf whose component is disabled",
			edit: func(files map[string][]byte) {
				files["overlays/off.yaml"] = smallOverlay("off", "base", "gke", "      valuesFile: "+absentValues+"\n      overrides:\n        enabled: false\n")
			},
			want: []StaticDiagnostic{wantReference("overlays/off.yaml", "spec.componentRefs[0].valuesFile", "info", CatalogReferenceValuesFile, absentValues)},
		},
		{
			name: "mixin no recipe uses",
			edit: func(files map[string][]byte) {
				files["mixins/reference-test.yaml"] = []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMixin\nmetadata:\n  name: reference-test\nspec:\n" +
					"  componentRefs:\n    - name: custom\n      manifestFiles:\n        - components/custom/absent-manifest.yaml\n")
			},
			want: []StaticDiagnostic{wantReference("mixins/reference-test.yaml", "spec.componentRefs[0].manifestFiles[0]", "info",
				CatalogReferenceManifestFile, "components/custom/absent-manifest.yaml")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			diagnostics, err := ValidateStaticDirectory(t.Context(), smallCatalogDir(t, tt.edit))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(diagnostics, tt.want) {
				t.Errorf("diagnostics:\n got %+v\nwant %+v", diagnostics, tt.want)
			}
		})
	}

	// The registry check already reads the health check to inspect it, so a
	// missing one is reported once on the registry, in its existing form.
	t.Run("health check", func(t *testing.T) {
		diagnostics, err := ValidateStaticDirectory(t.Context(), smallCatalogDir(t, func(files map[string][]byte) { delete(files, smallHealthCheck) }))
		if err != nil {
			t.Fatal(err)
		}
		var onRegistry []StaticDiagnostic
		for _, d := range diagnostics {
			if d.File == "registry.yaml" {
				onRegistry = append(onRegistry, d)
			}
		}
		if len(onRegistry) != 1 || onRegistry[0].Field != "components.healthCheck.assertFile" || onRegistry[0].Severity != "error" ||
			!strings.Contains(onRegistry[0].Message, smallHealthCheck) {

			t.Errorf("registry diagnostics = %+v, want one error for the health check", onRegistry)
		}
	})
}

// Validating one file reports the references that file makes. An overlay
// with criteria is resolved, so a file its recipe reads is an error.
func TestValidateStaticFileReportsMissingReferences(t *testing.T) {
	ref := "      valuesFile: " + absentValues + "\n"
	mixin := []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMixin\nmetadata:\n  name: reference-test\nspec:\n" +
		"  componentRefs:\n    - name: custom\n" + ref)
	tests := []struct {
		name, file, severity string
		content              []byte
	}{
		{"selectable overlay", "overlays/leaf.yaml", "error", smallOverlay("leaf", "base", "gke", ref)},
		{"overlay no query selects", "overlays/parent.yaml", "info", smallOverlay("parent", "base", "", ref)},
		{"mixin", "mixins/reference-test.yaml", "info", mixin},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := smallCatalogDir(t, func(files map[string][]byte) { files[tt.file] = tt.content })
			path := filepath.Join(dir, filepath.FromSlash(tt.file))
			diagnostics, err := ValidateStaticExternal(t.Context(), path, dir)
			if err != nil {
				t.Fatal(err)
			}
			want := []StaticDiagnostic{wantReference(path, "spec.componentRefs[0].valuesFile", tt.severity, CatalogReferenceValuesFile, absentValues)}
			if !slices.Equal(diagnostics, want) {
				t.Errorf("diagnostics %+v, want %+v", diagnostics, want)
			}

			// The same file is clean once the directory supplies the path.
			target := filepath.Join(dir, filepath.FromSlash(absentValues))
			if err = os.WriteFile(target, []byte("marker: added\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			diagnostics, err = ValidateStaticExternal(t.Context(), path, dir)
			if err != nil {
				t.Fatal(err)
			}
			if len(diagnostics) != 0 {
				t.Errorf("diagnostics %+v, want none once the directory has the file", diagnostics)
			}
		})
	}

	// One file's own references are checked, not the ones it inherits.
	t.Run("selectable overlay that inherits a missing file", func(t *testing.T) {
		dir := smallCatalogDir(t, func(files map[string][]byte) {
			delete(files, smallValues)
			files["overlays/leaf.yaml"] = smallOverlay("leaf", "base", "gke", "      overrides:\n        marker: leaf\n")
		})
		diagnostics, err := ValidateStaticExternal(t.Context(), filepath.Join(dir, "overlays", "leaf.yaml"), dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(diagnostics) != 0 {
			t.Errorf("diagnostics %+v, want none: the missing file is the base's reference", diagnostics)
		}
	})

	// Without --data the references resolve against the embedded catalog.
	t.Run("overlay without a data directory", func(t *testing.T) {
		const absent = "components/cert-manager/absent-values.yaml"
		path := filepath.Join(t.TempDir(), "input.yaml")
		content := smallOverlayHeader + "reference-test-overlay\nspec:\n  base: base\n" +
			"  componentRefs:\n    - name: cert-manager\n      valuesFile: " + absent + "\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		diagnostics, err := ValidateStatic(t.Context(), path, "")
		if err != nil {
			t.Fatal(err)
		}
		want := []StaticDiagnostic{{File: path, Field: "spec.componentRefs[0].valuesFile", Severity: "info",
			Message: `[INVALID_REQUEST] values file "` + absent + `" of component "cert-manager" is not in the catalog`}}
		if !slices.Equal(diagnostics, want) {
			t.Errorf("diagnostics %+v, want %+v", diagnostics, want)
		}
	})

	t.Run("registry", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, RegistryFileName)
		content := `apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: custom
    displayName: Custom
    class: ops
    upgrades:
      file: ` + smallUpgrades + `
    sizing:
      file: ` + smallSizing + `
    manifestFiles:
      - ` + smallManifest + `
`
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		diagnostics, err := ValidateStatic(t.Context(), path, "")
		if err != nil {
			t.Fatal(err)
		}
		// No recipe is resolved for a registry file on its own.
		want := []StaticDiagnostic{
			wantReference(path, "components[custom].manifestFiles[0]", "info", CatalogReferenceManifestFile, smallManifest),
			wantReference(path, "components[custom].upgrades.file", "info", CatalogReferenceUpgradeRecord, smallUpgrades),
			wantReference(path, "components[custom].sizing.file", "info", CatalogReferenceSizingFile, smallSizing),
		}
		if !slices.Equal(diagnostics, want) {
			t.Errorf("diagnostics:\n got %+v\nwant %+v", diagnostics, want)
		}

		// A registry validated on its own finds the files next to it.
		for _, name := range []string{smallUpgrades, smallSizing, smallManifest} {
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

	// A file not next to the registry resolves against the catalog.
	t.Run("registry naming files only the catalog serves", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), RegistryFileName)
		content := `apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: custom
    displayName: Custom
    class: ops
    upgrades:
      file: components/agentgateway/upgrades.yaml
    manifestFiles:
      - components/gcp-driver-installer/manifests/nvidia-driver-installer.yaml
`
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		diagnostics, err := ValidateStatic(t.Context(), path, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(diagnostics) != 0 {
			t.Errorf("diagnostics %+v, want none: the embedded catalog serves both files", diagnostics)
		}
	})
}

// A missing file fails the startup check only when a recipe resolved for an
// overlay's own criteria reads it, or when it is a required health check.
func TestUnreadCatalogReferences(t *testing.T) {
	// defaultProfile gives the selectable overlay a default profile that
	// hydrates custom's values while the recipe builds.
	defaultProfile := func(files map[string][]byte) {
		files["overlays/eks.yaml"] = []byte(strings.Replace(smallOverlayHeader, "v1beta1", "v1beta2", 1) +
			"small-eks\nspec:\n  base: base\n  criteria:\n    service: eks\n" +
			"  profile:\n    name: tier\n    description: Tier\n    default: a\n    values:\n      a:\n" +
			"        componentRefs:\n          - name: custom\n            overrides:\n              marker: p\n")
	}
	tests := []struct {
		name         string
		edit         func(files map[string][]byte)
		wantFatal    []string
		wantAdvisory []string
		// wantErrNames, when set, expects the check to fail with an
		// INVALID_REQUEST naming each of these.
		wantErrNames []string
	}{
		{name: "complete catalog"},
		{
			// A query hydrates a disabled component's values, so a server
			// reads the file although no bundle installs the component.
			name: "values file of a disabled component",
			edit: func(files map[string][]byte) {
				files["overlays/base.yaml"] = []byte(smallOverlayHeader + "base\nspec:\n" +
					"  componentRefs:\n    - name: custom\n      type: helm\n      valuesFile: " + smallValues + "\n      overrides:\n        install: false\n")
				delete(files, smallValues)
			},
			wantFatal: []string{smallValues},
		},
		{
			// A request without criteria resolves the base recipe, the only
			// one a catalog of just a base serves.
			name: "values file only the base recipe reads",
			edit: func(files map[string][]byte) {
				delete(files, "overlays/eks.yaml")
				delete(files, smallValues)
			},
			wantFatal: []string{smallValues},
		},
		{
			name:      "values file a recipe reads",
			edit:      func(files map[string][]byte) { delete(files, smallValues) },
			wantFatal: []string{smallValues},
		},
		{
			name:      "manifest a recipe reads",
			edit:      func(files map[string][]byte) { delete(files, smallManifest) },
			wantFatal: []string{smallManifest},
		},
		{
			name:      "sizing file of a component a recipe enables",
			edit:      func(files map[string][]byte) { delete(files, smallSizing) },
			wantFatal: []string{smallSizing},
		},
		{
			// The build reads the health check, so it fails too.
			name:         "health check",
			edit:         func(files map[string][]byte) { delete(files, smallHealthCheck) },
			wantErrNames: []string{smallHealthCheck, `overlay "small-eks"`},
		},
		{
			name: "values file a default profile reads",
			edit: func(files map[string][]byte) {
				defaultProfile(files)
				delete(files, smallValues)
			},
			wantErrNames: []string{smallValues, `overlay "small-eks"`},
		},
		{
			// A failed build stops before it records what it reads, so a
			// missing values file is named with the health check.
			name: "health check and values file a default profile reads",
			edit: func(files map[string][]byte) {
				defaultProfile(files)
				delete(files, smallHealthCheck)
				delete(files, smallValues)
			},
			wantErrNames: []string{smallHealthCheck, smallValues + " (", `overlay "small-eks"`},
		},
		{
			// Nothing is missing; the build fails on the values it parses.
			name: "malformed values file a default profile reads",
			edit: func(files map[string][]byte) {
				defaultProfile(files)
				files[smallValues] = []byte("marker: [unclosed\n")
			},
			wantErrNames: []string{`overlay "small-eks"`, smallValues},
		},
		{
			// A failed build must not hide the references no recipe reads.
			name: "upgrade record with a failed build",
			edit: func(files map[string][]byte) {
				defaultProfile(files)
				files[smallValues] = []byte("marker: [unclosed\n")
				delete(files, smallUpgrades)
			},
			wantErrNames: []string{`overlay "small-eks"`},
			wantAdvisory: []string{smallUpgrades},
		},
		{
			name:         "upgrade record",
			edit:         func(files map[string][]byte) { delete(files, smallUpgrades) },
			wantAdvisory: []string{smallUpgrades},
		},
		{
			name: "values file of an overlay without criteria",
			edit: func(files map[string][]byte) {
				files["overlays/unselected.yaml"] = smallOverlay("unselected", "base", "", "      valuesFile: "+absentValues+"\n")
			},
			wantAdvisory: []string{absentValues},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dp := catalogProvider(t, smallCatalogDir(t, tt.edit), true)
			fatal, advisory, err := UnreadCatalogReferences(t.Context(), dp)
			if tt.wantErrNames != nil {
				if err == nil {
					t.Fatalf("UnreadCatalogReferences() = %v, %v, nil; want an error", referencePaths(fatal), referencePaths(advisory))
				}
				errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
				for _, name := range tt.wantErrNames {
					if !strings.Contains(err.Error(), name) {
						t.Errorf("error %q does not name %s", err, name)
					}
				}
				if got := referencePaths(advisory); !slices.Equal(got, tt.wantAdvisory) {
					t.Errorf("advisory with the error = %v, want %v", got, tt.wantAdvisory)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := referencePaths(fatal); !slices.Equal(got, tt.wantFatal) {
				t.Errorf("fatal = %v, want %v", got, tt.wantFatal)
			}
			if got := referencePaths(advisory); !slices.Equal(got, tt.wantAdvisory) {
				t.Errorf("advisory = %v, want %v", got, tt.wantAdvisory)
			}
		})
	}

	t.Run("embedded catalog", func(t *testing.T) {
		fatal, advisory, err := UnreadCatalogReferences(t.Context(), nil)
		if err != nil || len(fatal) != 0 || len(advisory) != 0 {
			t.Fatalf("UnreadCatalogReferences(embedded) = %v, %v, %v; want nothing", fatal, advisory, err)
		}
	})

	// A context that ends while recipes resolve must not pass a fatal
	// reference as advisory.
	t.Run("canceled", func(t *testing.T) {
		dp := catalogProvider(t, smallCatalogDir(t, func(files map[string][]byte) { delete(files, smallValues) }), true)
		if _, err := MissingCatalogReferences(t.Context(), dp); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		fatal, advisory, err := UnreadCatalogReferences(ctx, dp)
		if err == nil {
			t.Fatalf("UnreadCatalogReferences(canceled) = %v, %v, nil; want an error", fatal, advisory)
		}
		errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)
	})
}

// cancelingIdentity ends a context when a recipe build identifies its
// catalog, and fails the build.
type cancelingIdentity struct {
	DataProvider
	cancel context.CancelFunc
}

func (p *cancelingIdentity) CatalogIdentity() (*CatalogIdentity, error) { //nolint:unparam // the provider identity interface returns an identity
	p.cancel()
	return nil, aicrerrors.New(aicrerrors.ErrCodeInternal, "identity unavailable")
}

// A context that ends while recipes resolve fails the check, so a reference
// no completed build recorded is never reported as advisory.
func TestUnreadCatalogReferencesCanceledDuringBuild(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	inner := catalogProvider(t, smallCatalogDir(t, func(files map[string][]byte) { delete(files, smallValues) }), true)
	dp := &cancelingIdentity{DataProvider: inner, cancel: cancel}
	t.Cleanup(func() {
		EvictCachedStore(dp)
		EvictCachedRegistry(dp)
		EvictCachedCriteriaRegistry(dp)
	})
	fatal, advisory, err := UnreadCatalogReferences(ctx, dp)
	if err == nil {
		t.Fatalf("UnreadCatalogReferences() = %v, %v, nil; want an error", referencePaths(fatal), referencePaths(advisory))
	}
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)
}

func referencePaths(refs []CatalogReference) []string {
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		out = append(out, ref.Path)
	}
	return out
}
