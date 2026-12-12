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
	"io/fs"
	"slices"
	"strings"
	"testing"

	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

// overlayWithRefs is an overlay on the base whose one componentRef names
// files by path.
func overlayWithRefs(name, valuesFile, manifestFile string) string {
	return "apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: " + name + "\n" +
		"spec:\n  base: base\n  componentRefs:\n    - name: partner-operator\n" +
		"      valuesFile: " + valuesFile + "\n" +
		"      manifestFiles:\n        - " + manifestFile + "\n"
}

// TestComposedProviderServesNodeReferencedFiles pins that a file an overlay
// names by path (a valuesFile, a manifest) is served whatever its extension or
// directory, as a file a registry names is, and that two catalogs shipping it
// collide.
func TestComposedProviderServesNodeReferencedFiles(t *testing.T) {
	t.Parallel()

	partner := mapCatalog("./partner", false, map[string]string{
		"registry.yaml":           registryDoc("partner", "partner-operator"),
		"overlays/p-leaf.yaml":    overlayWithRefs("p-leaf", "./values/extra.yml", "manifests/extra.tmpl"),
		"values/extra.yml":        "extra: true\n",
		"manifests/extra.tmpl":    "kind: ConfigMap\n",
		"values/unreferenced.yml": "no: true\n",
	})
	p, err := NewComposedDataProvider(t.Context(), []CatalogInput{nvidiaCatalog(), partner})
	if err != nil {
		t.Fatalf("NewComposedDataProvider: %v", err)
	}
	for _, path := range []string{"values/extra.yml", "./values/extra.yml", "manifests/extra.tmpl"} {
		if _, readErr := p.ReadFile(t.Context(), path); readErr != nil {
			t.Errorf("ReadFile(%q): %v", path, readErr)
		}
		if got := p.CatalogOf(path); got != "partner" {
			t.Errorf("CatalogOf(%q) = %q, want partner", path, got)
		}
		if got := p.Source(path); got != sourceExternal {
			t.Errorf("Source(%q) = %q, want %q", path, got, sourceExternal)
		}
	}
	if _, readErr := p.ReadFile(t.Context(), "values/unreferenced.yml"); !isNotExist(readErr) {
		t.Errorf("ReadFile of an unreferenced non-yaml file err = %v, want fs.ErrNotExist", readErr)
	}
	if files := walkFiles(t, p); !slices.Contains(files, "values/extra.yml") || slices.Contains(files, "values/unreferenced.yml") {
		t.Errorf("walk = %v, want values/extra.yml and not values/unreferenced.yml", files)
	}

	t.Run("two catalogs shipping it collide", func(t *testing.T) {
		t.Parallel()
		other := mapCatalog("./other", false, map[string]string{
			"registry.yaml":    registryDoc("other"),
			"values/extra.yml": "other: true\n",
		})
		_, collideErr := NewComposedDataProvider(t.Context(), []CatalogInput{nvidiaCatalog(), partner, other})
		if collideErr == nil || !strings.Contains(collideErr.Error(), `file "values/extra.yml"`) {
			t.Fatalf("error = %v, want a collision on values/extra.yml", collideErr)
		}
		errorstest.WantReportedCode(t, collideErr, aicrerrors.ErrCodeInvalidRequest)
	})
}

// TestComposedProviderExactlyOneBase pins that a composition has one base: a
// second base fails even inside one catalog, and a composition with none fails
// at construction even when no overlay names the base.
func TestComposedProviderExactlyOneBase(t *testing.T) {
	t.Parallel()

	t.Run("two bases in one catalog", func(t *testing.T) {
		t.Parallel()
		in := mapCatalog("./x", false, map[string]string{
			"registry.yaml":             registryDoc("x"),
			"overlays/base.yaml":        overlayDoc("base", "", ""),
			"overlays/nested/base.yaml": overlayDoc("base", "", ""),
		})
		_, err := NewComposedDataProvider(t.Context(), []CatalogInput{in})
		if err == nil || !strings.Contains(err.Error(), "exactly one base") {
			t.Fatalf("error = %v, want the one-base rule", err)
		}
		for _, want := range []string{"overlays/base.yaml", "overlays/nested/base.yaml"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not name %s", err, want)
			}
		}
		errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
	})

	t.Run("a registry-only catalog", func(t *testing.T) {
		t.Parallel()
		in := mapCatalog("./x", false, map[string]string{"registry.yaml": registryDoc("x")})
		_, err := NewComposedDataProvider(t.Context(), []CatalogInput{in})
		if err == nil || !strings.Contains(err.Error(), "no composed catalog provides the base recipe") {
			t.Fatalf("error = %v, want the missing-base rejection", err)
		}
		errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
	})
}

// TestComposedProviderValidatorCatalogCredit pins that CatalogOf credits the
// merged validator catalog only to the catalogs that ship one.
func TestComposedProviderValidatorCatalogCredit(t *testing.T) {
	t.Parallel()

	partner := mapCatalog("./partner", false, map[string]string{
		"registry.yaml":              registryDoc("partner"),
		"overlays/partner-leaf.yaml": overlayDoc("partner-leaf", "nv-leaf", "partner-service"),
	})
	p, err := NewComposedDataProvider(t.Context(), []CatalogInput{nvidiaCatalog(), partner})
	if err != nil {
		t.Fatalf("NewComposedDataProvider: %v", err)
	}
	if got := p.CatalogOf(catalogFileName); got != "nvidia" {
		t.Errorf("CatalogOf(%s) = %q, want nvidia", catalogFileName, got)
	}
	if got := p.CatalogOf(registryFileName); got != "nvidia + partner" {
		t.Errorf("CatalogOf(%s) = %q, want nvidia + partner", registryFileName, got)
	}
}

// TestComposedProviderReadFileReturnsCopies pins that a caller editing the
// bytes of a merged document cannot change what the next reader sees.
func TestComposedProviderReadFileReturnsCopies(t *testing.T) {
	t.Parallel()

	p, err := NewComposedDataProvider(t.Context(), []CatalogInput{nvidiaCatalog(), partnerCatalog()})
	if err != nil {
		t.Fatalf("NewComposedDataProvider: %v", err)
	}
	for _, path := range []string{registryFileName, catalogFileName} {
		first, readErr := p.ReadFile(t.Context(), path)
		if readErr != nil {
			t.Fatalf("ReadFile(%s): %v", path, readErr)
		}
		want := string(first)
		for i := range first {
			first[i] = 'x'
		}
		second, readErr := p.ReadFile(t.Context(), path)
		if readErr != nil {
			t.Fatalf("ReadFile(%s): %v", path, readErr)
		}
		if string(second) != want {
			t.Errorf("ReadFile(%s) after the caller edited its copy = %q, want %q", path, second, want)
		}
	}
}

// TestComposedWalkDirRootInOneCatalog pins that a walk rooted at a directory
// only some catalogs have visits it in those catalogs, and reports it missing
// only when no catalog has it.
func TestComposedWalkDirRootInOneCatalog(t *testing.T) {
	t.Parallel()

	partner := mapCatalog("./partner", false, map[string]string{
		"registry.yaml":                registryDoc("partner"),
		"overlays/partner-leaf.yaml":   overlayDoc("partner-leaf", "nv-leaf", "partner-service"),
		"partner-assets/extra.yaml":    "a: 1\n",
		"partner-assets/sub/more.yaml": "b: 2\n",
	})
	p, err := NewComposedDataProvider(t.Context(), []CatalogInput{nvidiaCatalog(), partner})
	if err != nil {
		t.Fatalf("NewComposedDataProvider: %v", err)
	}

	var files []string
	walkErr := p.WalkDir(t.Context(), "partner-assets", func(path string, d fs.DirEntry, entryErr error) error {
		if entryErr != nil {
			return entryErr
		}
		if !d.IsDir() {
			files = append(files, path)
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("WalkDir(partner-assets): %v", walkErr)
	}
	if want := []string{"partner-assets/extra.yaml", "partner-assets/sub/more.yaml"}; !slices.Equal(files, want) {
		t.Errorf("walk = %v, want %v", files, want)
	}

	var reported error
	walkErr = p.WalkDir(t.Context(), "nowhere", func(_ string, _ fs.DirEntry, entryErr error) error {
		reported = entryErr
		return entryErr
	})
	if !isNotExist(reported) || !isNotExist(walkErr) {
		t.Errorf("WalkDir(nowhere): callback err = %v, walk err = %v, want fs.ErrNotExist for both", reported, walkErr)
	}
}

// canceledReader fails every read with a canceled context.
type canceledReader struct{}

func (canceledReader) ReadFile(_ context.Context, _ string) ([]byte, error) {
	return nil, aicrerrors.New(aicrerrors.ErrCodeCanceled, "read canceled")
}

// TestMergeKeepsBaseReadCode pins that a classified failure reading the base
// keeps its code instead of being reported as an internal error.
func TestMergeKeepsBaseReadCode(t *testing.T) {
	t.Parallel()

	_, err := mergeEmbeddedAndExternal(t.Context(), canceledReader{}, t.TempDir(), 1<<20, false,
		registryFileName, false, nil, mergeRegistries)
	if err == nil {
		t.Fatal("expected the base read failure")
	}
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)
}

// TestComposedProviderComparesCurrentOverlayNames pins that overlay names and
// bases are compared under their current spelling, as the metadata store loads
// them: an overlay under an earlier name collides with the overlay it would
// replace, and an earlier-name base reaches the overlay it now names.
func TestComposedProviderComparesCurrentOverlayNames(t *testing.T) {
	t.Parallel()

	nvidia := mapCatalog("embedded", true, map[string]string{
		"registry.yaml":      registryDoc("nvidia"),
		"overlays/base.yaml": overlayDoc("base", "", ""),
		"overlays/x.yaml":    overlayDoc("vera-rubin-nvl72-x", "base", "nv-service"),
	})

	t.Run("an earlier name collides", func(t *testing.T) {
		t.Parallel()
		partner := mapCatalog("./partner", false, map[string]string{
			"registry.yaml":        registryDoc("partner"),
			"overlays/p-leaf.yaml": overlayDoc("vr200-x", "base", "partner-service"),
		})
		_, err := NewComposedDataProvider(t.Context(), []CatalogInput{nvidia, partner})
		if err == nil || !strings.Contains(err.Error(), `overlay "vera-rubin-nvl72-x" is defined by both`) {
			t.Fatalf("error = %v, want a collision on vera-rubin-nvl72-x", err)
		}
		errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
	})

	t.Run("an earlier-name base resolves", func(t *testing.T) {
		t.Parallel()
		partner := mapCatalog("./partner", false, map[string]string{
			"registry.yaml":        registryDoc("partner"),
			"overlays/p-leaf.yaml": overlayDoc("p-leaf", "vr200-x", "partner-service"),
		})
		if _, err := NewComposedDataProvider(t.Context(), []CatalogInput{nvidia, partner}); err != nil {
			t.Fatalf("NewComposedDataProvider: %v", err)
		}
	})
}

// TestComposedProviderOverrideKeyCollision pins that two catalogs may not
// claim the same override key, a component name or a valueOverrideKeys alias,
// since the lookup would route it to whichever catalog sorts first.
func TestComposedProviderOverrideKeyCollision(t *testing.T) {
	t.Parallel()

	registry := func(name, component, keys string) string {
		return "apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\nmetadata:\n  name: " + name +
			"\ncomponents:\n  - name: " + component + "\n    valueOverrideKeys: [" + keys + "]\n"
	}
	catalog := func(name, component, keys string) CatalogInput {
		files := map[string]string{"registry.yaml": registry(name, component, keys)}
		if name == "nvidia" {
			files["overlays/base.yaml"] = overlayDoc("base", "", "")
		}
		return mapCatalog("./"+name, name == "nvidia", files)
	}

	cases := map[string]CatalogInput{
		"an alias another catalog uses":           catalog("acme", "acme-op", "gpuoperator"),
		"an alias that is another component name": catalog("acme", "acme-op", "gpu-operator"),
		"a name that is another catalog's alias":  catalog("acme", "gpuoperator", "acmeop"),
	}
	for name, partner := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			_, err := NewComposedDataProvider(t.Context(), []CatalogInput{catalog("nvidia", "gpu-operator", "gpuoperator"), partner})
			if err == nil || !strings.Contains(err.Error(), "catalog collision: override key") {
				t.Fatalf("error = %v, want an override-key collision", err)
			}
			errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
		})
	}

	t.Run("distinct keys compose", func(t *testing.T) {
		t.Parallel()
		if _, err := NewComposedDataProvider(t.Context(), []CatalogInput{
			catalog("nvidia", "gpu-operator", "gpuoperator"), catalog("acme", "acme-op", "acmeop"),
		}); err != nil {
			t.Fatalf("NewComposedDataProvider: %v", err)
		}
	})
}
