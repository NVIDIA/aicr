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
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe/providertest"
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
	if _, readErr := p.ReadFile(t.Context(), "values/unreferenced.yml"); readErr != nil {
		t.Errorf("ReadFile of a file only one catalog ships: %v", readErr)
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

// dirCatalogInput serves files from a directory catalog, as --with does.
func dirCatalogInput(t *testing.T, files map[string]string) CatalogInput {
	t.Helper()
	data := make(map[string][]byte, len(files))
	for name, content := range files {
		data[name] = []byte(content)
	}
	dir := providertest.WriteDir(t, data)
	dp, err := NewLayeredDataProvider(nil, LayeredProviderConfig{ExternalDir: dir, ExternalOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	return CatalogInput{Provider: dp, Label: dir}
}

// TestComposedProviderRenamedManifests pins that a manifest renamed with the
// accelerator is one file under both paths: a catalog shipping the earlier
// path serves a request for the current one, and two catalogs shipping either
// spelling collide.
func TestComposedProviderRenamedManifests(t *testing.T) {
	t.Parallel()

	renamed := RenamedManifests()
	earlier := slices.Sorted(maps.Keys(renamed))[0]
	current := renamed[earlier]

	partner := func() CatalogInput {
		return dirCatalogInput(t, map[string]string{
			"registry.yaml":      registryDoc("partner"),
			"overlays/base.yaml": overlayDoc("base", "", ""),
			earlier:              "partner: earlier\n",
		})
	}

	t.Run("the current path reads the earlier file", func(t *testing.T) {
		t.Parallel()
		p, err := NewComposedDataProvider(t.Context(), []CatalogInput{partner()})
		if err != nil {
			t.Fatalf("NewComposedDataProvider: %v", err)
		}
		data, err := p.ReadFile(t.Context(), current)
		if err != nil || string(data) != "partner: earlier\n" {
			t.Fatalf("ReadFile(%s) = %q, %v; want the partner's file", current, data, err)
		}
		if got := p.CatalogOf(current); got != "partner" {
			t.Errorf("CatalogOf(%s) = %q, want partner", current, got)
		}
	})

	t.Run("a peer shipping the current path collides", func(t *testing.T) {
		t.Parallel()
		peer := mapCatalog("./peer", false, map[string]string{
			"registry.yaml": registryDoc("peer"),
			current:         "peer: current\n",
		})
		_, err := NewComposedDataProvider(t.Context(), []CatalogInput{partner(), peer})
		if err == nil || !strings.Contains(err.Error(), "catalog collision") {
			t.Fatalf("error = %v, want a collision between the two spellings", err)
		}
		errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
	})
}

// TestComposedProviderValidatorCatalogHeader pins that the merged validator
// catalog takes its header from a catalog that has one, and writes none when
// no catalog does, since the loader checks the header whenever metadata is
// present.
func TestComposedProviderValidatorCatalogHeader(t *testing.T) {
	t.Parallel()

	headerless := "validators:\n  - name: acme-check\n"
	read := func(t *testing.T, inputs ...CatalogInput) map[string]any {
		t.Helper()
		p, err := NewComposedDataProvider(t.Context(), inputs)
		if err != nil {
			t.Fatalf("NewComposedDataProvider: %v", err)
		}
		data, err := p.ReadFile(t.Context(), catalogFileName)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := yaml.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}

	t.Run("a headerless catalog sorting first", func(t *testing.T) {
		t.Parallel()
		acme := mapCatalog("./acme", false, map[string]string{
			"registry.yaml": registryDoc("acme"),
			catalogFileName: headerless,
		})
		doc := read(t, nvidiaCatalog(), acme)
		if doc["apiVersion"] != "validator.nvidia.com/v1alpha1" || doc["kind"] != "ValidatorCatalog" {
			t.Errorf("header = %v/%v, want nvidia's", doc["apiVersion"], doc["kind"])
		}
	})

	t.Run("no catalog has a header", func(t *testing.T) {
		t.Parallel()
		acme := mapCatalog("./acme", false, map[string]string{
			"registry.yaml":      registryDoc("acme"),
			"overlays/base.yaml": overlayDoc("base", "", ""),
			catalogFileName:      headerless,
		})
		doc := read(t, acme)
		for _, key := range []string{"apiVersion", "kind", "metadata"} {
			if _, ok := doc[key]; ok {
				t.Errorf("merged catalog has %s = %v, want none", key, doc[key])
			}
		}
	})
}

// TestComposedProviderValidatorNamesAsStrings pins that validator names are
// compared the way the loader reads them, so `name: 404` and `name: "404"`
// collide.
func TestComposedProviderValidatorNamesAsStrings(t *testing.T) {
	t.Parallel()

	acme := mapCatalog("./acme", false, map[string]string{
		"registry.yaml": registryDoc("acme"),
		catalogFileName: "apiVersion: validator.nvidia.com/v1alpha1\nkind: ValidatorCatalog\nvalidators:\n  - name: 404\n",
	})
	beta := mapCatalog("./beta", false, map[string]string{
		"registry.yaml": registryDoc("beta"),
		catalogFileName: "apiVersion: validator.nvidia.com/v1alpha1\nkind: ValidatorCatalog\nvalidators:\n  - name: \"404\"\n",
	})
	_, err := NewComposedDataProvider(t.Context(), []CatalogInput{nvidiaCatalog(), acme, beta})
	if err == nil || !strings.Contains(err.Error(), `validator "404" is defined by both catalog "acme" and catalog "beta"`) {
		t.Fatalf("error = %v, want a collision on validator 404", err)
	}
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
}

// TestComposedProviderMergesScaleEntries pins that a composition serves the
// scale entries of every catalog, scalars as written, and fails closed when
// two catalogs define the same scale entry.
func TestComposedProviderMergesScaleEntries(t *testing.T) {
	t.Parallel()

	scaleDoc := func(name string) string {
		return "apiVersion: validator.nvidia.com/v1alpha1\nkind: ValidatorCatalog\nvalidators: []\nscale:\n" +
			"  - name: " + name + "\n    timeout: 30m\n    runner:\n      type: kube-burner\n      config:\n        mode: 0644\n" +
			"    disruptiveActions: []\n"
	}
	acme := mapCatalog("./acme", false, map[string]string{
		"registry.yaml": registryDoc("acme"),
		catalogFileName: scaleDoc("acme-churn"),
	})

	t.Run("served with scalars as written", func(t *testing.T) {
		t.Parallel()
		p, err := NewComposedDataProvider(t.Context(), []CatalogInput{nvidiaCatalog(), acme})
		if err != nil {
			t.Fatalf("NewComposedDataProvider: %v", err)
		}
		data, err := p.ReadFile(t.Context(), catalogFileName)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Scale []struct {
				Name   string `yaml:"name"`
				Runner struct {
					Config map[string]string `yaml:"config"`
				} `yaml:"runner"`
			} `yaml:"scale"`
		}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		if len(doc.Scale) != 1 || doc.Scale[0].Name != "acme-churn" || doc.Scale[0].Runner.Config["mode"] != "0644" {
			t.Errorf("scale = %+v, want acme-churn with runner.config.mode 0644", doc.Scale)
		}
	})

	t.Run("collision fails closed", func(t *testing.T) {
		t.Parallel()
		beta := mapCatalog("./beta", false, map[string]string{
			"registry.yaml": registryDoc("beta"),
			catalogFileName: scaleDoc("acme-churn"),
		})
		_, err := NewComposedDataProvider(t.Context(), []CatalogInput{nvidiaCatalog(), acme, beta})
		errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest,
			`scale entry "acme-churn" is defined by both catalog "acme" and catalog "beta"`)
	})
}

// TestComposedValidatorNamesKeepTheirSpelling pins that a validator name YAML
// would read as a number, such as 010, stays the string the loader reads.
func TestComposedValidatorNamesKeepTheirSpelling(t *testing.T) {
	t.Parallel()

	acme := mapCatalog("./acme", false, map[string]string{
		"registry.yaml": registryDoc("acme"),
		catalogFileName: "apiVersion: validator.nvidia.com/v1alpha1\nkind: ValidatorCatalog\nvalidators:\n  - name: 010\n",
	})
	p, err := NewComposedDataProvider(t.Context(), []CatalogInput{nvidiaCatalog(), acme})
	if err != nil {
		t.Fatalf("NewComposedDataProvider: %v", err)
	}
	data, err := p.ReadFile(t.Context(), catalogFileName)
	if err != nil {
		t.Fatal(err)
	}
	var typed struct {
		Validators []struct {
			Name string `yaml:"name"`
		} `yaml:"validators"`
	}
	if err := yaml.Unmarshal(data, &typed); err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(typed.Validators))
	for _, v := range typed.Validators {
		names = append(names, v.Name)
	}
	if !slices.Contains(names, "010") {
		t.Errorf("validator names = %v, want 010 kept as written", names)
	}
}

// TestLayeredOverHeaderlessComposition pins that a --data validator catalog
// layered over a composition whose catalogs have no header writes none either.
func TestLayeredOverHeaderlessComposition(t *testing.T) {
	t.Parallel()

	acme := mapCatalog("./acme", false, map[string]string{
		"registry.yaml":      registryDoc("acme"),
		"overlays/base.yaml": overlayDoc("base", "", ""),
		catalogFileName:      "validators:\n  - name: acme-check\n",
	})
	composed, err := NewComposedDataProvider(t.Context(), []CatalogInput{acme})
	if err != nil {
		t.Fatalf("NewComposedDataProvider: %v", err)
	}
	override := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": []byte(providertest.EmptyRegistryYAML),
		catalogFileName: []byte("validators:\n  - name: override-check\n"),
	})
	layered, err := NewLayeredDataProviderOver(composed, LayeredProviderConfig{ExternalDir: override})
	if err != nil {
		t.Fatal(err)
	}
	data, err := layered.ReadFile(t.Context(), catalogFileName)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"apiVersion", "kind", "metadata"} {
		if _, ok := doc[key]; ok {
			t.Errorf("merged catalog has %s = %v, want none", key, doc[key])
		}
	}
}

// TestLayeredValidatorOverrideMatchesNumericNames pins that a --data validator
// replaces a base validator of the same name however either spells a name YAML
// reads as a number, as the typed loader treats them as one name.
func TestLayeredValidatorOverrideMatchesNumericNames(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct{ base, override string }{
		{`404`, `"404"`}, {`"404"`, `"404"`}, {`"404"`, `404`}, {`404`, `404`},
	} {
		t.Run(tc.base+" over "+tc.override, func(t *testing.T) {
			t.Parallel()
			acme := mapCatalog("./acme", false, map[string]string{
				"registry.yaml":      registryDoc("acme"),
				"overlays/base.yaml": overlayDoc("base", "", ""),
				catalogFileName:      "validators:\n  - name: " + tc.base + "\n    image: base\n",
			})
			composed, err := NewComposedDataProvider(t.Context(), []CatalogInput{acme})
			if err != nil {
				t.Fatalf("NewComposedDataProvider: %v", err)
			}
			override := providertest.WriteDir(t, map[string][]byte{
				"registry.yaml": []byte(providertest.EmptyRegistryYAML),
				catalogFileName: []byte("validators:\n  - name: " + tc.override + "\n    image: override\n"),
			})
			layered, err := NewLayeredDataProviderOver(composed, LayeredProviderConfig{ExternalDir: override})
			if err != nil {
				t.Fatal(err)
			}
			data, err := layered.ReadFile(t.Context(), catalogFileName)
			if err != nil {
				t.Fatal(err)
			}
			var doc struct {
				Validators []struct {
					Name  string `yaml:"name"`
					Image string `yaml:"image"`
				} `yaml:"validators"`
			}
			if err := yaml.Unmarshal(data, &doc); err != nil {
				t.Fatal(err)
			}
			if len(doc.Validators) != 1 || doc.Validators[0].Name != "404" || doc.Validators[0].Image != "override" {
				t.Errorf("validators = %+v, want one 404 from the override", doc.Validators)
			}
		})
	}
}

// TestComposedProviderRejectsArtifactInventory pins that a directory catalog
// shipping an artifact inventory is refused in a composition, which would
// otherwise resolve the registry pins and ignore the inventory.
func TestComposedProviderRejectsArtifactInventory(t *testing.T) {
	t.Parallel()

	inventory := dirCatalogInput(t, map[string]string{
		"registry.yaml":       registryDoc("inv"),
		"overlays/base.yaml":  overlayDoc("base", "", ""),
		artifactInventoryPath: "apiVersion: aicr.run/v1beta1\nkind: ArtifactInventory\n",
	})
	_, err := NewComposedDataProvider(t.Context(), []CatalogInput{inventory})
	if err == nil || !strings.Contains(err.Error(), "artifact inventory cannot be applied to a composition") {
		t.Fatalf("error = %v, want the inventory rejection", err)
	}
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
}

// TestComposedProviderReservesBaseName pins that no overlay but the base
// recipe may be named "base", where resolution stops.
func TestComposedProviderReservesBaseName(t *testing.T) {
	t.Parallel()

	partner := mapCatalog("./partner", false, map[string]string{
		"registry.yaml":           registryDoc("partner"),
		"overlays/extension.yaml": overlayDoc("base", "nv-leaf", "partner-service"),
	})
	_, err := NewComposedDataProvider(t.Context(), []CatalogInput{nvidiaCatalog(), partner})
	if err == nil || !strings.Contains(err.Error(), "reserved for the base recipe") {
		t.Fatalf("error = %v, want the reserved-name rejection", err)
	}
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
}

// TestValidatorEntriesKeepTheirScalars pins that merging validator catalogs
// writes each entry back as written: an unquoted 0644 argument or 010
// environment value stays the string the loader reads, not 420 or 8.
func TestValidatorEntriesKeepTheirScalars(t *testing.T) {
	t.Parallel()

	catalogYAML := "apiVersion: validator.nvidia.com/v1alpha1\nkind: ValidatorCatalog\nvalidators:\n" +
		"  - name: site-check\n    args: [--mode, 0644]\n    env:\n      - name: SITE_ID\n        value: 010\n"
	acme := mapCatalog("./acme", false, map[string]string{
		"registry.yaml": registryDoc("acme"),
		catalogFileName: catalogYAML,
	})
	composed, err := NewComposedDataProvider(t.Context(), []CatalogInput{nvidiaCatalog(), acme})
	if err != nil {
		t.Fatalf("NewComposedDataProvider: %v", err)
	}
	override := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": []byte(providertest.EmptyRegistryYAML),
		catalogFileName: []byte("validators:\n  - name: other\n    args: [0755]\n"),
	})
	layered, err := NewLayeredDataProviderOver(composed, LayeredProviderConfig{ExternalDir: override})
	if err != nil {
		t.Fatal(err)
	}

	type entry struct {
		Name string   `yaml:"name"`
		Args []string `yaml:"args"`
		Env  []struct {
			Name  string `yaml:"name"`
			Value string `yaml:"value"`
		} `yaml:"env"`
	}
	for name, dp := range map[string]DataProvider{"composition": composed, "--data over it": layered} {
		data, readErr := dp.ReadFile(t.Context(), catalogFileName)
		if readErr != nil {
			t.Fatal(readErr)
		}
		var doc struct {
			Validators []entry `yaml:"validators"`
		}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		for _, v := range doc.Validators {
			switch v.Name {
			case "site-check":
				if !slices.Equal(v.Args, []string{"--mode", "0644"}) || len(v.Env) != 1 || v.Env[0].Value != "010" {
					t.Errorf("%s: site-check = %+v, want args [--mode 0644] and SITE_ID=010", name, v)
				}
			case "other":
				if !slices.Equal(v.Args, []string{"0755"}) {
					t.Errorf("%s: other args = %v, want [0755]", name, v.Args)
				}
			}
		}
	}
}

// TestComposedWalkDirMissingRootInDirectoryCatalogs pins that a walk rooted
// at a directory no catalog has reports it missing even when every catalog is
// a directory, which skips a missing root without a callback.
func TestComposedWalkDirMissingRootInDirectoryCatalogs(t *testing.T) {
	t.Parallel()

	a := dirCatalogInput(t, map[string]string{
		"registry.yaml":      registryDoc("alpha"),
		"overlays/base.yaml": overlayDoc("base", "", ""),
	})
	b := dirCatalogInput(t, map[string]string{"registry.yaml": registryDoc("beta")})
	p, err := NewComposedDataProvider(t.Context(), []CatalogInput{a, b})
	if err != nil {
		t.Fatalf("NewComposedDataProvider: %v", err)
	}
	var reported error
	walkErr := p.WalkDir(t.Context(), "nowhere", func(_ string, _ fs.DirEntry, entryErr error) error {
		reported = entryErr
		return entryErr
	})
	if !isNotExist(reported) || !isNotExist(walkErr) {
		t.Errorf("callback err = %v, walk err = %v, want fs.ErrNotExist for both", reported, walkErr)
	}
}

// TestValidatorEntriesExpandAliases pins that validator entries stand alone
// once merged: an alias the merge moves ahead of its anchor still reads, and
// a name written as an alias is the name used for collisions and overrides.
func TestValidatorEntriesExpandAliases(t *testing.T) {
	t.Parallel()

	type entry struct {
		Name  string `yaml:"name"`
		Image string `yaml:"image"`
	}
	readEntries := func(t *testing.T, dp DataProvider) []entry {
		t.Helper()
		data, err := dp.ReadFile(t.Context(), catalogFileName)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Validators []entry `yaml:"validators"`
		}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			t.Fatalf("merged catalog does not parse: %v\n%s", err, data)
		}
		return doc.Validators
	}
	base := func() *ComposedDataProvider {
		acme := mapCatalog("./acme", false, map[string]string{
			"registry.yaml":      registryDoc("acme"),
			"overlays/base.yaml": overlayDoc("base", "", ""),
			catalogFileName:      "validators:\n  - name: b-check\n    image: base-b\n  - name: c-check\n    image: base-c\n",
		})
		p, err := NewComposedDataProvider(t.Context(), []CatalogInput{acme})
		if err != nil {
			t.Fatalf("NewComposedDataProvider: %v", err)
		}
		return p
	}

	t.Run("an override that moves an alias ahead of its anchor", func(t *testing.T) {
		t.Parallel()
		override := providertest.WriteDir(t, map[string][]byte{
			"registry.yaml": []byte(providertest.EmptyRegistryYAML),
			catalogFileName: []byte("validators:\n  - name: a-new\n    image: &img shared:v1\n  - name: b-check\n    image: *img\n"),
		})
		layered, err := NewLayeredDataProviderOver(base(), LayeredProviderConfig{ExternalDir: override})
		if err != nil {
			t.Fatal(err)
		}
		images := map[string]string{}
		for _, v := range readEntries(t, layered) {
			images[v.Name] = v.Image
		}
		if images["b-check"] != "shared:v1" || images["a-new"] != "shared:v1" || images["c-check"] != "base-c" {
			t.Errorf("images = %v, want b-check and a-new shared:v1, c-check base-c", images)
		}
	})

	t.Run("a name written as an alias overrides", func(t *testing.T) {
		t.Parallel()
		override := providertest.WriteDir(t, map[string][]byte{
			"registry.yaml": []byte(providertest.EmptyRegistryYAML),
			catalogFileName: []byte("validators:\n  - args: [&dispatch b-check]\n    name: *dispatch\n    image: override-b\n"),
		})
		layered, err := NewLayeredDataProviderOver(base(), LayeredProviderConfig{ExternalDir: override})
		if err != nil {
			t.Fatal(err)
		}
		got := readEntries(t, layered)
		if len(got) != 2 || got[0].Name != "b-check" || got[0].Image != "override-b" {
			t.Errorf("validators = %+v, want b-check replaced by the override", got)
		}
	})

	t.Run("a name written as an alias collides", func(t *testing.T) {
		t.Parallel()
		peer := mapCatalog("./peer", false, map[string]string{
			"registry.yaml": registryDoc("peer"),
			catalogFileName: "validators:\n  - args: [&dispatch nv-check]\n    name: *dispatch\n",
		})
		_, err := NewComposedDataProvider(t.Context(), []CatalogInput{nvidiaCatalog(), peer})
		if err == nil || !strings.Contains(err.Error(), `validator "nv-check" is defined by both`) {
			t.Fatalf("error = %v, want a collision on nv-check", err)
		}
	})

	t.Run("an alias bomb fails", func(t *testing.T) {
		t.Parallel()
		var b strings.Builder
		b.WriteString("x0: &x0 [a, a, a, a, a, a, a, a, a, a]\n")
		for i := 1; i <= 8; i++ {
			fmt.Fprintf(&b, "x%d: &x%d [*x%d, *x%d, *x%d, *x%d, *x%d, *x%d, *x%d, *x%d, *x%d, *x%d]\n", i, i, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1, i-1)
		}
		b.WriteString("validators:\n  - name: bomb\n    args: *x8\n")
		peer := mapCatalog("./peer", false, map[string]string{
			"registry.yaml": registryDoc("peer"),
			catalogFileName: b.String(),
		})
		_, err := NewComposedDataProvider(t.Context(), []CatalogInput{nvidiaCatalog(), peer})
		if err == nil || !strings.Contains(err.Error(), "YAML nodes") {
			t.Fatalf("error = %v, want the expansion bound", err)
		}
	})
}

// TestValidatorNamesFromMergeKeys pins that a validator named through a YAML
// merge key (<<) is named as the typed loader names it, including an entry
// whose own name overrides the merged one.
func TestValidatorNamesFromMergeKeys(t *testing.T) {
	t.Parallel()

	shared := "validators:\n" +
		"  - <<: &health\n      name: operator-health\n      phase: deployment\n      image: example.invalid/deployment:v1\n    args: [operator-health]\n" +
		"  - <<: *health\n    name: site-resources\n    args: [expected-resources]\n"

	t.Run("a --data override replaces by the merged name", func(t *testing.T) {
		t.Parallel()
		acme := mapCatalog("./acme", false, map[string]string{
			"registry.yaml":      registryDoc("acme"),
			"overlays/base.yaml": overlayDoc("base", "", ""),
			catalogFileName:      "validators:\n  - name: operator-health\n    image: base\n",
		})
		composed, err := NewComposedDataProvider(t.Context(), []CatalogInput{acme})
		if err != nil {
			t.Fatalf("NewComposedDataProvider: %v", err)
		}
		override := providertest.WriteDir(t, map[string][]byte{
			"registry.yaml": []byte(providertest.EmptyRegistryYAML),
			catalogFileName: []byte(shared),
		})
		layered, err := NewLayeredDataProviderOver(composed, LayeredProviderConfig{ExternalDir: override})
		if err != nil {
			t.Fatal(err)
		}
		data, err := layered.ReadFile(t.Context(), catalogFileName)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Validators []struct {
				Name  string `yaml:"name"`
				Image string `yaml:"image"`
			} `yaml:"validators"`
		}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			t.Fatalf("merged catalog does not parse: %v", err)
		}
		names := make([]string, 0, len(doc.Validators))
		for _, v := range doc.Validators {
			names = append(names, v.Name)
		}
		if !slices.Equal(names, []string{"operator-health", "site-resources"}) || doc.Validators[0].Image != "example.invalid/deployment:v1" {
			t.Errorf("validators = %+v, want operator-health replaced and site-resources added", doc.Validators)
		}
	})

	t.Run("a merged name collides", func(t *testing.T) {
		t.Parallel()
		nvidia := mapCatalog("embedded", true, map[string]string{
			"registry.yaml":      registryDoc("nvidia"),
			"overlays/base.yaml": overlayDoc("base", "", ""),
			catalogFileName:      validatorsDoc("operator-health"),
		})
		peer := mapCatalog("./peer", false, map[string]string{
			"registry.yaml": registryDoc("peer"),
			catalogFileName: shared,
		})
		_, err := NewComposedDataProvider(t.Context(), []CatalogInput{nvidia, peer})
		if err == nil || !strings.Contains(err.Error(), `validator "operator-health" is defined by both`) {
			t.Fatalf("error = %v, want a collision on operator-health", err)
		}
	})
}

// TestComposedProviderServesFilesALaterLayerNames pins that a file only a
// --data layer names, outside what the composition indexes, is served from the
// one catalog that ships it, and is a collision when several do.
func TestComposedProviderServesFilesALaterLayerNames(t *testing.T) {
	t.Parallel()

	partner := func(name string) CatalogInput {
		return mapCatalog("./"+name, false, map[string]string{
			"registry.yaml":  registryDoc(name),
			"presets/ha.yml": "replicaCount: 3\n",
		})
	}
	layer := func(t *testing.T, peers ...CatalogInput) *LayeredDataProvider {
		t.Helper()
		composed, err := NewComposedDataProvider(t.Context(), append([]CatalogInput{nvidiaCatalog()}, peers...))
		if err != nil {
			t.Fatalf("NewComposedDataProvider: %v", err)
		}
		override := providertest.WriteDir(t, map[string][]byte{
			"registry.yaml":     []byte(providertest.EmptyRegistryYAML),
			"overlays/ovr.yaml": []byte(overlayWithRefs("ovr", "presets/ha.yml", "components/gpu/vals.yml")),
		})
		layered, err := NewLayeredDataProviderOver(composed, LayeredProviderConfig{ExternalDir: override})
		if err != nil {
			t.Fatal(err)
		}
		return layered
	}

	t.Run("one catalog ships it", func(t *testing.T) {
		t.Parallel()
		dp := layer(t, partner("partner"))
		data, err := dp.ReadFile(t.Context(), "presets/ha.yml")
		if err != nil || string(data) != "replicaCount: 3\n" {
			t.Fatalf("ReadFile = %q, %v; want the partner's file", data, err)
		}
		if got := dp.Source("presets/ha.yml"); got != sourceExternal {
			t.Errorf("Source = %q, want %q", got, sourceExternal)
		}
	})

	t.Run("two catalogs ship it", func(t *testing.T) {
		t.Parallel()
		dp := layer(t, partner("alpha"), partner("beta"))
		_, err := dp.ReadFile(t.Context(), "presets/ha.yml")
		if err == nil || !strings.Contains(err.Error(), `catalog collision: file "presets/ha.yml"`) {
			t.Fatalf("error = %v, want a collision on presets/ha.yml", err)
		}
		errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
		if got := dp.Source("presets/ha.yml"); got != sourceExternal {
			t.Errorf("Source = %q, want %q", got, sourceExternal)
		}
	})
}

// TestComponentValuesReportCollisionCode pins that a file two composed
// catalogs ship is reported to every reader as the collision it is,
// INVALID_REQUEST, not re-coded as an internal error.
func TestComponentValuesReportCollisionCode(t *testing.T) {
	t.Parallel()

	peer := func(name string) CatalogInput {
		return mapCatalog("./"+name, false, map[string]string{
			"registry.yaml":      registryDoc(name),
			"presets/ha.yml":     "replicaCount: 3\n",
			"presets/extra.tmpl": "kind: ConfigMap\n",
		})
	}
	composed, err := NewComposedDataProvider(t.Context(), []CatalogInput{nvidiaCatalog(), peer("alpha"), peer("beta")})
	if err != nil {
		t.Fatalf("NewComposedDataProvider: %v", err)
	}

	tests := []struct {
		name string
		read func() error
	}{
		{"values", func() error {
			ref := ComponentRef{Name: "gpu-operator", ValuesFile: "presets/ha.yml"}
			_, err := GetComponentValuesWithContext(t.Context(), composed, &ref)
			return err
		}},
		{"manifest", func() error {
			_, err := GetManifestContentWithContext(t.Context(), composed, "presets/extra.tmpl")
			return err
		}},
		{"query hydration", func() error {
			result := &RecipeResult{ComponentRefs: []ComponentRef{{Name: "gpu-operator", ValuesFile: "presets/ha.yml"}}}
			result.BindDataProvider(composed)
			_, err := HydrateResultWithContext(t.Context(), result)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.read()
			if err == nil || !strings.Contains(err.Error(), "catalog collision") {
				t.Fatalf("error = %v, want the collision", err)
			}
			errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
		})
	}
}
