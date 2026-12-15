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

package main

import (
	"cmp"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/sets"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/recipe"
)

// chartPin is one chart version a component is deployed or surveyed at.
type chartPin struct {
	Repository, Chart, Version string
}

// newChartPin returns the pin of version of chart from repository, with
// repository's trailing slashes and chart's repository prefix removed, so two
// spellings that bom.DeclaredImages.ChartFor treats as one chart share a key.
func newChartPin(repository, chart, version string) chartPin {
	return chartPin{Repository: strings.TrimRight(repository, "/"), Chart: path.Base(chart), Version: version}
}

func (p chartPin) String() string {
	return fmt.Sprintf("%s %s@%s", p.Repository, p.Chart, p.Version)
}

// componentPins holds the chart pins of one component, each with what pins
// it. deployed holds the pins the registry and each leaf recipe deploy.
// surveyed holds the variant versions the BOM surveys at the registry
// repository and chart, with the overlays and mixins that pin them. The BOM
// also surveys the registry pin, which deployed holds. registryWithoutChart
// reports whether the registry deploys the component with no Helm chart.
type componentPins struct {
	deployed             map[chartPin]sets.Set[string]
	surveyed             map[chartPin]sets.Set[string]
	registryWithoutChart bool
}

// TestDeclaredImagesAnchored checks the images.yaml of each component that
// has one or is in declaredRequiredComponents against the chart pins AICR
// ships:
//   - Each chart pin the registry or a leaf recipe deploys must resolve to an
//     entry. A pin bump therefore fails until the file has an entry for the
//     new pin. The entry only has to parse. make bom-docs checks which
//     images a rendered list names and that each rendered pin pins its own
//     image, for each version it surveys. Re-reading the images the operator
//     launches at the new pin and the values paths their pins name, and
//     confirming that no pin path also sets a workload of another image, are
//     still done by hand.
//   - Each version the BOM surveys must resolve to an entry, so this test and
//     make bom-docs agree.
//   - Each entry must match one of those pins, so a stale entry fails.
//   - Each component in declaredRequiredComponents must keep its file.
//   - Each file must parse, so an entry with no launched images fails for a
//     component in bom.LaunchingComponents.
//   - A component whose registry entry deploys no Helm chart must have no
//     file, as make bom-docs requires.
//   - No file may have manifests entries, which neither make bom-docs nor
//     this test reads yet, whatever the component's registry entry.
func TestDeclaredImagesAnchored(t *testing.T) {
	ctx := t.Context()
	repoRoot := filepath.Join("..", "..")
	reg, err := loadRegistry(filepath.Join(repoRoot, "recipes", "registry.yaml"))
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	sources, err := loadRecipeSources(ctx, repoRoot)
	if err != nil {
		t.Fatalf("load recipe sources: %v", err)
	}
	variants, err := deriveVariants(reg, sources)
	if err != nil {
		t.Fatalf("derive BOM variants: %v", err)
	}
	dp := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	leaves, err := recipe.ResolveLeaves(ctx, recipe.ResolveLeavesOptions{Provider: dp, Version: "declared-images"})
	if err != nil {
		t.Fatalf("resolve leaf recipes: %v", err)
	}
	for _, leaf := range leaves {
		if leaf.Err != nil {
			t.Fatalf("resolve leaf recipe %s: %v", leaf.Entry.Name, leaf.Err)
		}
	}

	files, err := filepath.Glob(filepath.Join(repoRoot, "recipes", "components", "*", bom.DeclaredImagesFile))
	if err != nil {
		t.Fatalf("glob %s: %v", bom.DeclaredImagesFile, err)
	}
	names := declaredRequiredComponents.Clone()
	for _, f := range files {
		names.Insert(filepath.Base(filepath.Dir(f)))
	}

	byName := indexComponentsByName(reg.Components)
	for _, name := range sets.List(names) {
		d, _, err := loadDeclaredImages(repoRoot, name)
		if err != nil {
			t.Errorf("component %q: %v", name, err)
			continue
		}
		var c *component
		if rc, ok := byName[name]; ok {
			c = &rc
		}
		for _, problem := range declaredProblems(name, d, chartPins(name, c, variants, leaves)) {
			t.Error(problem)
		}
	}
}

// chartPins returns the chart pins of the named component that the registry
// or a leaf recipe deploys, and the variant versions of it that the BOM
// surveys. c is its registry entry, or nil when the registry has none.
func chartPins(name string, c *component, variants []bom.VariantResult, leaves []recipe.ResolvedLeaf) componentPins {
	pins := componentPins{deployed: map[chartPin]sets.Set[string]{}, surveyed: map[chartPin]sets.Set[string]{}}
	add := func(m map[chartPin]sets.Set[string], p chartPin, by ...string) {
		if m[p] == nil {
			m[p] = sets.New[string]()
		}
		m[p].Insert(by...)
	}
	switch {
	case c == nil:
	case c.kind() != kindHelm:
		pins.registryWithoutChart = true
	default:
		add(pins.deployed, newChartPin(c.Helm.DefaultRepository, c.effectiveChart(), c.Helm.DefaultVersion), "the registry")
		for _, v := range variants {
			if v.Name == name {
				add(pins.surveyed, newChartPin(c.Helm.DefaultRepository, c.effectiveChart(), v.Version), v.Sources...)
			}
		}
	}
	for _, leaf := range leaves {
		for _, ref := range leaf.Result.ComponentRefs {
			if ref.Name == name && ref.IsEnabled() && ref.HasExternalChart() {
				add(pins.deployed, newChartPin(ref.Source, ref.EffectiveChart(), ref.Version), "leaf recipe "+leaf.Entry.Name)
			}
		}
	}
	return pins
}

// declaredProblems returns the pins in pins that d, the images.yaml of the
// named component, has no entry for, and the entries of d that match none of
// them. Each pin is looked up with bom.DeclaredImages.ChartFor, as make
// bom-docs looks it up. A surveyed pin that is also deployed is reported once,
// as deployed. A nil d is a missing file, which is a problem, since only a
// component in declaredRequiredComponents is checked without one. A file with
// manifests entries is the only problem reported for it, whatever its pins
// and registry entry. So is any other file with an image that has enabledBy,
// and any other file on a component the registry deploys with no Helm chart.
// make bom-docs rejects all three outright for a component in the registry.
func declaredProblems(name string, d *bom.DeclaredImages, pins componentPins) []string {
	if d == nil {
		return []string{missingDeclaredImages(name).Error()}
	}
	if len(d.Manifests) > 0 {
		return []string{declaredManifests(name).Error()}
	}
	if err := declaredEnabledBy(name, d); err != nil {
		return []string{err.Error()}
	}
	if pins.registryWithoutChart {
		return []string{declaredWithoutChart(name).Error()}
	}
	var problems []string
	used := sets.New[*bom.DeclaredChart]()
	for _, p := range sortedPins(pins.deployed) {
		entry, err := d.ChartFor(p.Repository, p.Chart, p.Version)
		if err != nil {
			problems = append(problems, fmt.Sprintf("chart %s, deployed by %s: %v",
				p, strings.Join(sets.List(pins.deployed[p]), ", "), err))
			continue
		}
		used.Insert(entry)
	}
	for _, p := range sortedPins(pins.surveyed) {
		if _, deployed := pins.deployed[p]; deployed {
			continue
		}
		entry, err := d.ChartFor(p.Repository, p.Chart, p.Version)
		if err != nil {
			problems = append(problems, fmt.Sprintf("the BOM surveys chart %s, pinned by %s, which make bom-docs "+
				"cannot resolve: %v", p, strings.Join(sets.List(pins.surveyed[p]), ", "), err))
			continue
		}
		used.Insert(entry)
	}
	for i := range d.Charts {
		if c := &d.Charts[i]; !used.Has(c) {
			problems = append(problems, fmt.Sprintf("the recipes/components/%s/%s entry for chart %s, which "+
				"neither the registry nor a leaf recipe deploys and the BOM does not survey, is stale. Delete it",
				name, bom.DeclaredImagesFile, newChartPin(c.Repository, c.Chart, c.SourceVersion)))
		}
	}
	return problems
}

func sortedPins(m map[chartPin]sets.Set[string]) []chartPin {
	return slices.SortedFunc(maps.Keys(m), func(a, b chartPin) int {
		return cmp.Or(cmp.Compare(a.Repository, b.Repository), cmp.Compare(a.Chart, b.Chart),
			cmp.Compare(a.Version, b.Version))
	})
}

func TestDeclaredProblems(t *testing.T) {
	d, err := bom.ParseDeclaredImages("op", []byte(`component: op
charts:
  - repository: oci://example.com/charts
    chart: op
    sourceVersion: 1.0.0
    launched: [{image: "example.com/op/initc:1.0.0", source: env}]
  - repository: oci://example.com/charts
    chart: op
    sourceVersion: 0.9.0
    launched: [{image: "example.com/op/initc:0.9.0", source: env}]
`))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	gated, err := bom.ParseDeclaredImages("op", []byte(`component: op
charts:
  - repository: oci://example.com/charts
    chart: op
    sourceVersion: 1.0.0
    launched: [{image: "example.com/op/initc:1.0.0", source: env}]
  - repository: oci://example.com/charts
    chart: op
    sourceVersion: 0.9.0
    rendered: [{image: "example.com/op/cache:0.9.0", enabledBy: cache.enabled, pins: [{tag: cache.image.tag}]}]
`))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	manifests, err := bom.ParseDeclaredImages("op", []byte(`component: op
manifests:
  - operatorImage: example.com/op/operator:1.0.0
    launched: [{image: "example.com/op/initc:1.0.0", source: env}]
`))
	if err != nil {
		t.Fatalf("ParseDeclaredImages() error = %v", err)
	}
	current := chartPin{Repository: "oci://example.com/charts", Chart: "op", Version: "1.0.0"}
	previous := chartPin{Repository: "oci://example.com/charts", Chart: "op", Version: "0.9.0"}
	bumped := chartPin{Repository: "oci://example.com/charts", Chart: "op", Version: "2.0.0"}
	mirrored := chartPin{Repository: "oci://mirror.example.com/charts", Chart: "op", Version: "1.0.0"}
	pinned := func(m map[chartPin][]string) map[chartPin]sets.Set[string] {
		out := map[chartPin]sets.Set[string]{}
		for p, by := range m {
			out[p] = sets.New(by...)
		}
		return out
	}

	tests := []struct {
		name         string
		missing      bool
		manifests    bool // the file has manifests entries only
		gated        bool // the file has a rendered image with enabledBy
		withoutChart bool
		deployed     map[chartPin][]string
		surveyed     map[chartPin][]string
		want         []string // substrings, one per problem, in order
	}{
		{name: "every pin has an entry and every entry a pin",
			deployed: map[chartPin][]string{current: {"the registry", "leaf recipe a"}, mirrored: {"leaf recipe m"}},
			surveyed: map[chartPin][]string{previous: {"overlay-b"}}},
		{name: "deployed pin with no entry",
			deployed: map[chartPin][]string{current: {"the registry"}, previous: {"leaf recipe a"}, bumped: {"leaf recipe b"}},
			want: []string{`chart oci://example.com/charts op@2.0.0, deployed by leaf recipe b: [INVALID_REQUEST] ` +
				`declared images of component "op": no entry for chart oci://example.com/charts op@2.0.0`}},
		{name: "surveyed version with no entry",
			deployed: map[chartPin][]string{current: {"the registry"}, previous: {"leaf recipe a"}},
			surveyed: map[chartPin][]string{bumped: {"mixin-c", "overlay-b"}},
			want: []string{"the BOM surveys chart oci://example.com/charts op@2.0.0, pinned by mixin-c, overlay-b, " +
				"which make bom-docs cannot resolve"}},
		{name: "surveyed version a leaf recipe deploys is reported once",
			deployed: map[chartPin][]string{current: {"the registry"}, previous: {"leaf recipe a"}, bumped: {"leaf recipe b"}},
			surveyed: map[chartPin][]string{bumped: {"overlay-b"}},
			want:     []string{"chart oci://example.com/charts op@2.0.0, deployed by leaf recipe b"}},
		{name: "stale entry",
			deployed: map[chartPin][]string{current: {"the registry"}},
			want: []string{"the recipes/components/op/images.yaml entry for chart oci://example.com/charts op@0.9.0, " +
				"which neither the registry nor a leaf recipe deploys and the BOM does not survey, is stale. Delete it"}},
		{name: "required component with no file", missing: true,
			deployed: map[chartPin][]string{current: {"the registry"}},
			want:     []string{`component "op" has no recipes/components/op/images.yaml`}},
		{name: "file on a component the registry deploys with no Helm chart", withoutChart: true,
			deployed: map[chartPin][]string{current: {"leaf recipe a"}},
			want:     []string{`component "op" declares images in images.yaml but deploys no Helm chart`}},
		{name: "manifests entries on a component with no pins", manifests: true,
			want: []string{`component "op" has manifests entries in recipes/components/op/images.yaml`}},
		{name: "manifests entries on a component with a deployed pin", manifests: true,
			deployed: map[chartPin][]string{current: {"the registry"}},
			want:     []string{"which neither make bom-docs nor TestDeclaredImagesAnchored reads yet"}},
		{name: "manifests entries on a component the registry deploys with no Helm chart", manifests: true,
			withoutChart: true,
			want:         []string{`component "op" has manifests entries in recipes/components/op/images.yaml`}},
		{name: "enabledBy on a component whose pins all have an entry", gated: true,
			deployed: map[chartPin][]string{current: {"the registry"}},
			surveyed: map[chartPin][]string{previous: {"overlay-b"}},
			want: []string{`component "op" gates image example.com/op/cache:0.9.0 with enabledBy in ` +
				`recipes/components/op/images.yaml, which neither make bom-docs nor TestDeclaredImagesAnchored reads yet`}},
		{name: "enabledBy on a component the registry deploys with no Helm chart", gated: true, withoutChart: true,
			want: []string{`component "op" gates image example.com/op/cache:0.9.0 with enabledBy`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := d
			if tt.missing {
				file = nil
			}
			if tt.manifests {
				file = manifests
			}
			if tt.gated {
				file = gated
			}
			got := declaredProblems("op", file, componentPins{deployed: pinned(tt.deployed), surveyed: pinned(tt.surveyed),
				registryWithoutChart: tt.withoutChart})
			if len(got) != len(tt.want) {
				t.Fatalf("declaredProblems() = %q, want %d problems containing %q", got, len(tt.want), tt.want)
			}
			for i, want := range tt.want {
				if !strings.Contains(got[i], want) {
					t.Errorf("declaredProblems()[%d] = %q, want it to contain %q", i, got[i], want)
				}
			}
		})
	}
}

func TestChartPins(t *testing.T) {
	op := component{Name: "op", Helm: helmCfg{DefaultRepository: "https://charts.example.com/",
		DefaultChart: "example/op", DefaultVersion: "1.0.0"}}
	manifestOnly := component{Name: "op"}
	variants := []bom.VariantResult{
		{Name: "op", Version: "2.0.0", Sources: []string{"overlay-b"}},
		{Name: "other", Version: "9.0.0", Sources: []string{"overlay-o"}},
	}
	ref := func(name, version string, overrides map[string]any) recipe.ComponentRef {
		return recipe.ComponentRef{Name: name, Type: recipe.ComponentTypeHelm, Source: "https://charts.example.com",
			Chart: "op", Version: version, Overrides: overrides}
	}
	leaves := []recipe.ResolvedLeaf{
		{Entry: recipe.CatalogEntry{Name: "a"}, Result: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{
			ref("op", "1.0.0", nil), ref("other", "1.0.0", nil)}}},
		{Entry: recipe.CatalogEntry{Name: "b"}, Result: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{
			ref("op", "2.0.0", nil)}}},
		{Entry: recipe.CatalogEntry{Name: "off"}, Result: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{
			ref("op", "3.0.0", map[string]any{"enabled": false})}}},
		{Entry: recipe.CatalogEntry{Name: "manifests"}, Result: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{
			{Name: "op", Type: recipe.ComponentTypeHelm}}}},
	}
	current := chartPin{Repository: "https://charts.example.com", Chart: "op", Version: "1.0.0"}
	bumped := chartPin{Repository: "https://charts.example.com", Chart: "op", Version: "2.0.0"}

	tests := []struct {
		name         string
		c            *component
		deployed     map[chartPin][]string
		surveyed     map[chartPin][]string
		withoutChart bool
	}{
		{name: "registry and leaf spellings of one chart share a pin", c: &op,
			deployed: map[chartPin][]string{current: {"leaf recipe a", "the registry"}, bumped: {"leaf recipe b"}},
			surveyed: map[chartPin][]string{bumped: {"overlay-b"}}},
		{name: "component missing from the registry keeps its leaf pins",
			deployed: map[chartPin][]string{current: {"leaf recipe a"}, bumped: {"leaf recipe b"}},
			surveyed: map[chartPin][]string{}},
		{name: "registry entry with no Helm chart", c: &manifestOnly, withoutChart: true,
			deployed: map[chartPin][]string{current: {"leaf recipe a"}, bumped: {"leaf recipe b"}},
			surveyed: map[chartPin][]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := chartPins("op", tt.c, variants, leaves)
			if !maps.EqualFunc(pinLists(got.deployed), tt.deployed, slices.Equal) {
				t.Errorf("deployed = %v, want %v", pinLists(got.deployed), tt.deployed)
			}
			if !maps.EqualFunc(pinLists(got.surveyed), tt.surveyed, slices.Equal) {
				t.Errorf("surveyed = %v, want %v", pinLists(got.surveyed), tt.surveyed)
			}
			if got.registryWithoutChart != tt.withoutChart {
				t.Errorf("registryWithoutChart = %v, want %v", got.registryWithoutChart, tt.withoutChart)
			}
		})
	}
}

// pinLists returns m with each set of pinners as a sorted list.
func pinLists(m map[chartPin]sets.Set[string]) map[chartPin][]string {
	out := make(map[chartPin][]string, len(m))
	for p, by := range m {
		out[p] = sets.List(by)
	}
	return out
}
