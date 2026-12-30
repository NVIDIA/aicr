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
	"context"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/sets"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/componentfiles"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/fileformat"
	"aicr.run/pkg/manifest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
)

// bomSurvey is the manifestPin.by of the images make bom-docs surveys in a
// component's manifests directory, which can hold files no deployment selects.
const bomSurvey = "the BOM survey"

// leafValueRemedy ends the problem of a values deployment only a leaf recipe has.
const leafValueRemedy = "Deploy the value in values.yaml and the registry's operator version in the leaf, set both to " +
	"the leaf's, or teach make bom-docs and this test to survey the leaf's first"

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

// componentPins holds the chart pins and manifest deployments of one
// component, each with what deploys it. deployed holds the pins the registry
// and each leaf recipe deploy. surveyed holds the variant versions the BOM
// surveys at the registry repository and chart, with the overlays and mixins
// that pin them. The BOM also surveys the registry pin, which deployed holds.
// manifests holds the deployments with no Helm chart or Kustomize source, and
// the BOM survey of a registry entry with neither, keyed by the images their
// manifests deploy. values holds the deployments a values entry is looked up
// for. registryKustomize reports whether the registry deploys the component
// from a Kustomize source.
type componentPins struct {
	deployed          map[chartPin]sets.Set[string]
	surveyed          map[chartPin]sets.Set[string]
	manifests         map[string]*manifestPin
	values            []valuePin
	registryKustomize bool
}

// manifestPin is a sorted, de-duplicated set of the container images that
// manifests run, as manifestContainerImages returns them, with what deploys or
// surveys them.
type manifestPin struct {
	images []string
	by     sets.Set[string]
}

// valuePin is one deployment of a component with no Helm chart or Kustomize
// source, as bom.DeclaredImages.ValueFor looks it up. It holds the component's
// resolved values and the chart version of each Helm component deployed with
// it, by name, with what deploys it. surveyed reports whether it is the one the
// BOM surveys, which is the registry's.
type valuePin struct {
	values        map[string]any
	chartVersions map[string]string
	by            string
	surveyed      bool
}

// addManifestPin records in pins that by deploys or surveys manifests that
// hold images.
func addManifestPin(pins map[string]*manifestPin, images []string, by string) {
	images = sets.List(sets.New(images...))
	key := strings.Join(images, "\n")
	if pins[key] == nil {
		pins[key] = &manifestPin{images: images, by: sets.New[string]()}
	}
	pins[key].by.Insert(by)
}

// TestDeclaredImagesAnchored checks the images.yaml of each component that
// has one or is in declaredRequiredComponents against the chart pins and
// vendored manifests AICR ships:
//   - Each chart pin the registry or a leaf recipe deploys must resolve to an
//     entry. A pin bump therefore fails until the file has an entry for the
//     new pin. The entry only has to parse. make bom-docs checks which
//     images a rendered list names and, for each image value it extracts
//     from the render, that writing every rendered pin together sets that
//     value only to its own image's digest. "Declared Images" in
//     docs/contributor/component.md lists what stays a manual check.
//   - Each version the BOM surveys must resolve to an entry, so this test and
//     make bom-docs agree.
//   - The container images each manifest deployment of the registry or a
//     leaf recipe runs, rendered as manifestPins renders them, must resolve
//     to a manifests entry and render the same as Flux renders them. The
//     deployment must name its namespace, and its manifests must be .yaml or
//     .yml files under components/<name>/manifests, the files make bom-docs
//     surveys. A new tag or digest of a declared operator therefore fails
//     until the file has an entry for it. So does an operator from another
//     repository when no other entry matches. Beside another declared
//     operator it passes, and the old operator's entry fails as stale once
//     no deployment runs the old operator.
//     Re-reading the images an operator launches is still done by hand.
//   - For a registry entry with no chart or Kustomize source, the images of
//     the embedded manifests the BOM surveys must resolve too, so this test
//     and make bom-docs agree.
//   - For a file with values entries, each deployment of the registry or a
//     leaf recipe must resolve to an entry by the component's values and the
//     chart version of the operator component deployed with it, in place of the
//     two manifest checks above. A change of the value or a bump of the
//     operator therefore fails until the file has an entry for the new pair. An
//     entry that only a leaf recipe matches fails too, since make bom-docs
//     surveys only the registry's deployment.
//   - Each entry must match one of those pins or deployments, so a stale entry
//     fails. A manifests entry only the BOM survey matches is stale too, since
//     the survey also reads files no deployment selects. One a deployment
//     matches but the survey does not fails too, since make bom-docs lists
//     only what the survey matches.
//   - Each component in declaredRequiredComponents must keep its file.
//   - Each file must parse, so an entry with no launched images fails for a
//     component in bom.LaunchingComponents.
//   - A component whose registry entry deploys a Kustomize source must have
//     no file, and no manifests entry may have a template, as make bom-docs
//     requires.
//   - A component with manifests or values entries needs a registry entry,
//     since make bom-docs surveys only registry components.
//   - The operatorComponent of values entries must be a Helm component of the
//     registry.
//   - No item may have an enabledBy with a value yet, since aicr mirror list
//     does not read the key.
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
	driverTargets, err := loadCatalogDriverTargets(ctx, repoRoot)
	if err != nil {
		t.Fatalf("load driver targets: %v", err)
	}
	dp := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	recipeReg, err := recipe.GetComponentRegistryFor(dp)
	if err != nil {
		t.Fatalf("load component registry: %v", err)
	}
	leaves, err := anchorLeaves(ctx, dp)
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

	in := anchorInputs{repoRoot: repoRoot, dp: dp, byName: indexComponentsByName(reg.Components),
		registryConfig: recipeReg.Get, variants: variants, leaves: leaves, driverTargets: driverTargets}
	for _, name := range sets.List(names) {
		for _, problem := range componentProblems(ctx, in, name) {
			t.Error(problem)
		}
	}
}

// anchorLeaves returns the leaf recipes TestDeclaredImagesAnchored checks,
// each leaf resolved with its default profile and the leaves profileLeaves
// resolves.
func anchorLeaves(ctx context.Context, dp recipe.DataProvider) ([]recipe.ResolvedLeaf, error) {
	leaves, err := recipe.ResolveLeaves(ctx, recipe.ResolveLeavesOptions{Provider: dp, Version: "declared-images"})
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "resolve leaf recipes")
	}
	profiled, err := profileLeaves(ctx, dp)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "resolve profiled leaf recipes")
	}
	return append(leaves, profiled...), nil
}

// profileLeaves resolves each leaf recipe that declares or inherits an ADR-015
// profile once more for each value of that profile other than its default,
// since a value can change the values a component deploys with. Each leaf's
// name gains the profile selection it was resolved with.
func profileLeaves(ctx context.Context, dp recipe.DataProvider) ([]recipe.ResolvedLeaf, error) {
	store, err := recipe.LoadMetadataStoreFor(ctx, dp)
	if err != nil {
		return nil, err
	}
	entries, err := store.ListCatalogWithProfiles(ctx, nil)
	if err != nil {
		return nil, err
	}
	declaring := map[string]sets.Set[recipe.Criteria]{}
	for _, e := range entries {
		if !e.IsLeaf || e.Profile == nil {
			continue
		}
		for _, v := range e.Profile.Values {
			if v == e.Profile.Default {
				continue
			}
			selection := e.Profile.Name + "=" + v
			if declaring[selection] == nil {
				declaring[selection] = sets.New[recipe.Criteria]()
			}
			declaring[selection].Insert(*e.Criteria)
		}
	}
	var out []recipe.ResolvedLeaf
	for _, selection := range slices.Sorted(maps.Keys(declaring)) {
		criteria := declaring[selection]
		leaves, err := recipe.ResolveLeaves(ctx, recipe.ResolveLeavesOptions{Provider: dp, Version: "declared-images",
			ProfileForCriteria: func(c *recipe.Criteria) string {
				if criteria.Has(*c) {
					return selection
				}
				return ""
			}})
		if err != nil {
			return nil, err
		}
		for _, leaf := range leaves {
			if criteria.Has(*leaf.Entry.Criteria) {
				leaf.Entry.Name += " with profile " + selection
				out = append(out, leaf)
			}
		}
	}
	return out, nil
}

func TestAnchorLeaves(t *testing.T) {
	dp := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	leaves, err := anchorLeaves(t.Context(), dp)
	if err != nil {
		t.Fatalf("anchorLeaves() error = %v", err)
	}
	profiled, err := profileLeaves(t.Context(), dp)
	if err != nil {
		t.Fatalf("profileLeaves() error = %v", err)
	}
	names := sets.New[string]()
	for _, leaf := range leaves {
		names.Insert(leaf.Entry.Name)
	}
	for _, leaf := range profiled {
		if !names.Has(leaf.Entry.Name) {
			t.Errorf("anchorLeaves() omits %s", leaf.Entry.Name)
		}
	}
	if len(leaves) <= len(profiled) {
		t.Errorf("anchorLeaves() returned %d leaves, no more than the %d profileLeaves resolves", len(leaves), len(profiled))
	}
}

func TestAnchorLeavesKeepsTheResolveCode(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := anchorLeaves(ctx, recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), ""))
	errorstest.WantReportedCode(t, err, errors.ErrCodeTimeout)
}

func TestProfileLeaves(t *testing.T) {
	dp := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	leaves, err := profileLeaves(t.Context(), dp)
	if err != nil {
		t.Fatalf("profileLeaves() error = %v", err)
	}
	if len(leaves) == 0 {
		t.Fatal("profileLeaves() resolved no leaf, but the catalog declares profiles with more than one value")
	}
	for _, leaf := range leaves {
		if leaf.Err != nil {
			t.Errorf("leaf %s: %v", leaf.Entry.Name, leaf.Err)
			continue
		}
		selected := leaf.Result.Metadata.SelectedProfile
		if selected == nil {
			t.Errorf("leaf %s resolved with no selected profile", leaf.Entry.Name)
			continue
		}
		if want := " with profile " + selected.Name + "=" + selected.Value; !strings.HasSuffix(leaf.Entry.Name, want) {
			t.Errorf("leaf %s resolved with profile %s=%s", leaf.Entry.Name, selected.Name, selected.Value)
		}
	}
}

// anchorInputs holds what componentProblems reads besides a component's name:
// the repository root, the recipe data, the registry in the BOM's form and as
// recipe.ComponentConfig, the BOM variants, the resolved leaf recipes, and the
// driver targets the BOM survey qualifies driver images for.
type anchorInputs struct {
	repoRoot       string
	dp             recipe.DataProvider
	byName         map[string]component
	registryConfig func(name string) *recipe.ComponentConfig
	variants       []bom.VariantResult
	leaves         []recipe.ResolvedLeaf
	driverTargets  catalogDriverTargets
}

// componentProblems returns the problems TestDeclaredImagesAnchored reports
// for the named component: those of declaredProblems against its chart pins,
// its manifest deployments and, for a registry entry with no chart or
// Kustomize source, the BOM survey of its manifests directory, each warning
// of that survey, and an error that stops the check. A file with values entries
// is checked against the deployments valuePins returns, and not against the
// images its manifests run. A file with manifests or values entries on a
// component with no registry entry is also a problem, since make bom-docs never
// surveys it. So is an operatorComponent that is not a Helm component of the
// registry, which stops the check.
func componentProblems(ctx context.Context, in anchorInputs, name string) []string {
	d, _, err := loadDeclaredImages(in.repoRoot, name)
	if err != nil {
		return []string{fmt.Sprintf("component %q: %v", name, err)}
	}
	var problems []string
	var c *component
	if rc, ok := in.byName[name]; ok {
		c = &rc
	}
	hasValues := d != nil && len(d.Values) > 0
	if c == nil && d != nil && len(d.Manifests)+len(d.Values) > 0 {
		kind := "manifests"
		if hasValues {
			kind = "values"
		}
		problems = append(problems, fmt.Sprintf("component %q has %s entries in recipes/components/%s/%s "+
			"but no recipes/registry.yaml entry, and make bom-docs surveys only registry components, so its "+
			"operator's launched images would miss the BOM. Add a registry entry with no Helm chart or Kustomize "+
			"source", name, kind, name, bom.DeclaredImagesFile))
	}
	pins := chartPins(name, c, in.variants, in.leaves)
	if hasValues {
		operator := in.byName[d.Values[0].OperatorComponent]
		if operator.kind() != kindHelm {
			return append(problems, fmt.Sprintf("component %q has values entries in recipes/components/%s/%s with "+
				"operatorComponent %q, which is not a Helm component of recipes/registry.yaml. Name the component "+
				"whose chart deploys the operator", name, name, bom.DeclaredImagesFile, d.Values[0].OperatorComponent))
		}
		pins.values, err = valuePins(ctx, in, c, name)
	} else {
		pins.manifests, err = manifestPins(ctx, in.dp, in.repoRoot, c, in.registryConfig(name), in.leaves, name)
	}
	if err != nil {
		return append(problems, fmt.Sprintf("component %q: %v", name, err))
	}
	if c != nil && c.kind() == kindManifest {
		_, warnings, files, surveyErr := embeddedManifestImages(in.repoRoot, name, in.driverTargets)
		if surveyErr != nil {
			return append(problems, fmt.Sprintf("component %q: %v", name, surveyErr))
		}
		for _, w := range warnings {
			problems = append(problems, fmt.Sprintf(
				"component %q: the BOM survey of its manifests warns, so make bom-docs fails: %s", name, w))
		}
		if !hasValues {
			surveyed, containerErr := manifestContainerImages(in.repoRoot, *c, files)
			if containerErr != nil {
				return append(problems, fmt.Sprintf("component %q: %v", name, containerErr))
			}
			addManifestPin(pins.manifests, surveyed, bomSurvey)
		}
	}
	return append(problems, declaredProblems(name, d, pins)...)
}

// valuePins returns the deployments of the named component with no Helm chart or
// Kustomize source: that of c, its registry entry in the BOM's form, when
// non-nil, and that of each leaf recipe that enables it. The registry's
// deployment has the component's values.yaml under in.repoRoot and the
// registry's chart pins, and counts even when the entry names no manifests,
// since make bom-docs surveys it all the same. A leaf's has the values the
// bundler resolves for it and the pins of the Helm components the leaf enables.
// It returns the errors of loadBaseValues, and an error when a leaf deploys the
// component from a Kustomize source or a leaf's values cannot be resolved.
func valuePins(ctx context.Context, in anchorInputs, c *component, name string) ([]valuePin, error) {
	var pins []valuePin
	if c != nil && c.kind() == kindManifest {
		values, err := loadBaseValues(in.repoRoot, name)
		if err != nil {
			return nil, err
		}
		versions := map[string]string{}
		for _, other := range in.byName {
			if other.kind() == kindHelm {
				versions[other.Name] = other.Helm.DefaultVersion
			}
		}
		by := fmt.Sprintf("the registry, whose value components/%s/values.yaml must set", name)
		pins = append(pins, valuePin{values: values, chartVersions: versions, by: by, surveyed: true})
	}
	for _, leaf := range in.leaves {
		versions := map[string]string{}
		var deployed *recipe.ComponentRef
		for i := range leaf.Result.ComponentRefs {
			ref := &leaf.Result.ComponentRefs[i]
			switch {
			case !ref.IsEnabled():
			case ref.HasExternalChart():
				versions[ref.Name] = ref.Version
			case ref.Name == name && ref.IsManifestOnlyHelm():
				deployed = ref
			case ref.Name == name:
				return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
					"leaf recipe %s deploys it from a Kustomize source, which no values entry describes", leaf.Entry.Name))
			}
		}
		if deployed == nil {
			continue
		}
		values, err := recipe.GetComponentValuesWithContext(ctx, in.dp, deployed)
		if err != nil {
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest,
				fmt.Sprintf("resolve the values of leaf recipe %s", leaf.Entry.Name))
		}
		pins = append(pins, valuePin{values: values, chartVersions: versions, by: "leaf recipe " + leaf.Entry.Name})
	}
	return pins, nil
}

// manifestPins returns the manifest deployments of the named component: that
// of cfg, its registry entry, when non-nil, and that of each leaf recipe that
// enables it, each with no Helm chart or Kustomize source and at least one
// manifestFiles or preManifestFiles entry, keyed by the container images its
// manifests run as componentfiles.ContainerImages renders them, with the deployment's
// own namespace and Flux check. The registry's deployment renders with the
// component's values.yaml under repoRoot, as make bom-docs does, and a leaf's
// with the values the bundler resolves for it, so none when it names no
// valuesFile or overrides. A deployment whose manifests run no workload
// container is left out. c is its registry entry in the BOM's form, or nil when
// the registry has none. It returns an error when:
//   - a deployment renders and the component's values.yaml cannot be loaded,
//     as loadBaseValues reports;
//   - a manifest is not a .yaml or .yml file under components/<name>/manifests,
//     the files make bom-docs surveys;
//   - a manifest cannot be read;
//   - a leaf's values cannot be resolved;
//   - componentfiles.ContainerImages fails, as for a deployment that names no namespace.
func manifestPins(
	ctx context.Context,
	dp recipe.DataProvider,
	repoRoot string,
	c *component,
	cfg *recipe.ComponentConfig,
	leaves []recipe.ResolvedLeaf,
	name string,
) (map[string]*manifestPin, error) {

	comp := component{Name: name}
	if c != nil {
		comp = *c
	}
	// base is loaded by the first deployment that renders, so a values.yaml
	// only a chart deployment ships with does not stop its chart pins' checks.
	var base *manifest.RenderInput
	pins := map[string]*manifestPin{}
	// add records ref's deployment, rendered with values, or with the base
	// values when values is nil.
	add := func(ref recipe.ComponentRef, by string, values map[string]any) error {
		if ref.HasExternalChart() || ref.Type == recipe.ComponentTypeKustomize ||
			len(ref.ManifestFiles)+len(ref.PreManifestFiles) == 0 {

			return nil
		}
		contents := map[string][]byte{}
		primary, pre := sets.New[string](), sets.New[string]()
		for _, list := range []struct {
			paths []string
			role  sets.Set[string]
		}{{ref.ManifestFiles, primary}, {ref.PreManifestFiles, pre}} {
			for _, p := range list.paths {
				clean := path.Clean(p)
				if dir := "components/" + name + "/manifests/"; !strings.HasPrefix(clean, dir) || !fileformat.IsYAML(clean) {
					return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("%s deploys manifest %s of component "+
						"%q, which is not a .yaml or .yml file under %s, the only files make bom-docs surveys, so its "+
						"operator's launched images would miss the BOM. Move or rename it", by, p, name, dir))
				}
				data, err := recipe.GetManifestContentWithContext(ctx, dp, clean)
				if err != nil {
					return err
				}
				contents[clean] = data
				list.role.Insert(clean)
			}
		}
		if base == nil {
			b, err := manifestRenderInput(repoRoot, comp)
			if err != nil {
				return err
			}
			base = &b
		}
		input := *base
		if values != nil {
			input.Values = values
		}
		if ref.Namespace != "" {
			input.Namespace = ref.Namespace
		}
		images, err := componentfiles.ContainerImages(name, input, contents, primary, pre)
		if err != nil {
			return err
		}
		// Manifests that run no workload container run no operator, so no
		// entry can match them and none needs to. An empty BOM survey still
		// fails.
		if len(images) > 0 {
			addManifestPin(pins, images, by)
		}
		return nil
	}
	if cfg != nil {
		ref := recipe.ComponentRef{Name: name}
		ref.ApplyRegistryDefaults(cfg)
		if err := add(ref, "the registry", nil); err != nil {
			return nil, err
		}
	}
	for _, leaf := range leaves {
		for _, ref := range leaf.Result.ComponentRefs {
			if ref.Name != name || !ref.IsEnabled() {
				continue
			}
			values, err := recipe.GetComponentValuesWithContext(ctx, dp, &ref)
			if err != nil {
				return nil, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest,
					fmt.Sprintf("resolve the values of leaf recipe %s", leaf.Entry.Name))
			}
			if err := add(ref, "leaf recipe "+leaf.Entry.Name, values); err != nil {
				return nil, err
			}
		}
	}
	return pins, nil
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
	pins.registryKustomize = c != nil && c.kind() == kindKustomize
	if c != nil && c.kind() == kindHelm {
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

// declaredProblems returns the pins and deployments in pins that d, the
// images.yaml of the named component, has no entry for, and the entries of d
// that match none of them. A manifests entry that only the BOM survey matches
// is reported, and so is one a deployment matches that a resolved BOM survey
// does not, since make bom-docs would omit its launched images. Each pin and
// manifest deployment is looked up with bom.DeclaredImages.ChartFor or
// bom.DeclaredImages.ManifestsFor, as make bom-docs looks it up, and each
// values deployment with bom.DeclaredImages.ValueFor. Values deployments that
// need the same missing entry are reported once. A values entry that only a
// leaf recipe matches is reported when the registry's lookup resolves. A
// surveyed pin that is also deployed is reported once, as deployed. A nil d is
// a missing file, which is a problem, since only a component in
// declaredRequiredComponents is checked without one. A file on a component the
// registry deploys from a Kustomize source is the only problem reported for it,
// since make bom-docs rejects the file outright. So is any other file with a
// rendered image that has enabledBy, which make bom-docs rejects too. A file
// with a launched image that has enabledBy is a problem, since aicr mirror list
// fails on it. A template on a manifests entry is a problem, as make bom-docs
// reports it.
func declaredProblems(name string, d *bom.DeclaredImages, pins componentPins) []string {
	if d == nil {
		return []string{missingDeclaredImages(name).Error()}
	}
	if pins.registryKustomize {
		_, err := d.LaunchedFor(bom.DeployedComponent{Type: kindKustomize})
		return []string{err.Error()}
	}
	if err := renderedEnabledBy(name, d); err != nil {
		return []string{err.Error()}
	}
	var problems []string
	if image, gated := d.GatedImage(); gated {
		problems = append(problems, fmt.Sprintf("component %q gates image %s with enabledBy in "+
			"recipes/components/%s/%s, which aicr mirror list does not read yet, so it fails for every recipe "+
			"that deploys the component", name, image, name, bom.DeclaredImagesFile))
	}
	if err := manifestTemplate(name, d); err != nil {
		problems = append(problems, err.Error())
	}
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
	deployedManifests, surveyedManifests := sets.New[*bom.DeclaredManifest](), sets.New[*bom.DeclaredManifest]()
	// unresolved holds the images of each deployment whose lookup failed. An
	// entry for one of them still runs, so it is not stale.
	unresolved := sets.New[string]()
	// surveyed reports whether a BOM survey resolved, the only case in which
	// an entry it misses is one make bom-docs omits rather than one it fails on.
	surveyed := false
	for _, key := range slices.Sorted(maps.Keys(pins.manifests)) {
		p := pins.manifests[key]
		entries, err := d.ManifestsFor(p.images)
		if err != nil {
			problems = append(problems, fmt.Sprintf("manifests of %s: %v", strings.Join(sets.List(p.by), ", "), err))
			if p.by.Clone().Delete(bomSurvey).Len() > 0 {
				unresolved.Insert(p.images...)
			}
			continue
		}
		surveyed = surveyed || p.by.Has(bomSurvey)
		if p.by.Clone().Delete(bomSurvey).Len() > 0 {
			deployedManifests.Insert(entries...)
		}
		if p.by.Has(bomSurvey) {
			surveyedManifests.Insert(entries...)
		}
	}
	for i := range d.Manifests {
		m := &d.Manifests[i]
		switch {
		case deployedManifests.Has(m) && (surveyedManifests.Has(m) || !surveyed):
		case deployedManifests.Has(m):
			problems = append(problems, fmt.Sprintf("the recipes/components/%s/%s entry for operator image %s matches "+
				"a deployment, such as one in a leaf recipe's namespace, that the BOM survey of components/%s/manifests "+
				"does not match, so make bom-docs omits its launched images", name, bom.DeclaredImagesFile,
				m.OperatorImage, name))
		case unresolved.Has(m.OperatorImage):
		case surveyedManifests.Has(m):
			problems = append(problems, fmt.Sprintf("the recipes/components/%s/%s entry for operator image %s matches "+
				"only manifests in components/%s/manifests that neither the registry nor a leaf recipe deploys, so it "+
				"is stale. If an operator from another repository replaced it, add an entry for that operator's image "+
				"first. Then delete it, with the manifests nothing deploys",
				name, bom.DeclaredImagesFile, m.OperatorImage, name))
		default:
			problems = append(problems, fmt.Sprintf("the recipes/components/%s/%s entry for operator image %s, which "+
				"no manifest that the registry, a leaf recipe or the BOM survey reads deploys, is stale. If an operator "+
				"from another repository replaced it, add an entry for that operator's image first. Then delete it",
				name, bom.DeclaredImagesFile, m.OperatorImage))
		}
	}
	usedValues := sets.New[*bom.DeclaredValue]()
	var surveyedValue *bom.DeclaredValue       // nil without a BOM survey that resolves to an entry
	unmatched := map[string]sets.Set[string]{} // what deploys, by lookup error
	for _, p := range pins.values {
		entry, err := d.ValueFor(p.values, p.chartVersions)
		if err != nil {
			unmatched[err.Error()] = unmatched[err.Error()].Union(sets.New(p.by))
			continue
		}
		usedValues.Insert(entry)
		if p.surveyed {
			surveyedValue = entry
		}
	}
	for _, msg := range slices.Sorted(maps.Keys(unmatched)) {
		problem := fmt.Sprintf("values of %s: %s", strings.Join(sets.List(unmatched[msg]), ", "), msg)
		if surveyedValue != nil {
			problem += ". An entry for it would still fail, since the BOM survey matches another. " + leafValueRemedy
		}
		problems = append(problems, problem)
	}
	for i := range d.Values {
		v := &d.Values[i]
		entry := fmt.Sprintf("the recipes/components/%s/%s entry for %q at %s with %s@%s",
			name, bom.DeclaredImagesFile, v.Value, v.Path, v.OperatorComponent, v.SourceVersion)
		switch {
		case !usedValues.Has(v):
			problems = append(problems, entry+", which neither the registry nor a leaf recipe deploys, is stale. Delete it")
		case surveyedValue != nil && v != surveyedValue:
			problems = append(problems, entry+" matches a leaf recipe's deployment that the BOM survey, of the component's "+
				"values.yaml and the registry's chart versions, does not match, so make bom-docs would omit its launched "+
				"images. "+leafValueRemedy)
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
	parse := func(content string) *bom.DeclaredImages {
		t.Helper()
		d, err := bom.ParseDeclaredImages("op", []byte(content))
		if err != nil {
			t.Fatalf("ParseDeclaredImages() error = %v", err)
		}
		return d
	}
	charts := parse(`component: op
charts:
  - repository: oci://example.com/charts
    chart: op
    sourceVersion: 1.0.0
    launched: [{image: "example.com/op/initc:1.0.0", source: env}]
  - repository: oci://example.com/charts
    chart: op
    sourceVersion: 0.9.0
    launched: [{image: "example.com/op/initc:0.9.0", source: env}]
`)
	gated := parse(`component: op
charts:
  - repository: oci://example.com/charts
    chart: op
    sourceVersion: 1.0.0
    launched: [{image: "example.com/op/initc:1.0.0", source: env}]
  - repository: oci://example.com/charts
    chart: op
    sourceVersion: 0.9.0
    rendered: [{image: "example.com/op/cache:0.9.0", enabledBy: cache.enabled, pins: [{tag: cache.image.tag}]}]
`)
	gatedLaunched := parse(`component: op
charts:
  - repository: oci://example.com/charts
    chart: op
    sourceVersion: 1.0.0
    launched: [{image: "example.com/op/initc:1.0.0", source: env}]
  - repository: oci://example.com/charts
    chart: op
    sourceVersion: 0.9.0
    launched: [{image: "example.com/op/agent:0.9.0", enabledBy: agent.enabled, source: env}]
`)
	manifestsFile := parse(`component: op
manifests:
  - operatorImage: example.com/op/operator:v1
    launched: [{image: "docker.io/library/alpine:3.10", source: compiled-in default}]
  - operatorImage: example.com/op/helper:v1
    launched: [{image: "example.com/op/helper-init:v1", source: env}]
`)
	templated := parse(`component: op
manifests:
  - operatorImage: example.com/op/operator:v1
    launched: [{image: "docker.io/library/alpine:3.10", template: '{{arg "--init-image"}}', source: flag}]
`)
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
	both := []string{"example.com/op/helper:v1", "example.com/op/operator:v1"}
	allManifests := []manifestPin{{images: both, by: sets.New("the registry", "leaf recipe a")}}

	tests := []struct {
		name          string
		missing       bool
		manifestsFile bool // the file has the manifests entries, not the charts entries
		kustomize     bool // the registry deploys the component from a Kustomize source
		templated     bool // the file has a manifests entry with a template
		gated         bool // the file has a rendered image with enabledBy
		gatedLaunched bool // the file has a launched image with enabledBy
		deployed      map[chartPin][]string
		surveyed      map[chartPin][]string
		manifests     []manifestPin
		want          []string // substrings, one per problem, in order
	}{
		{name: "every pin has an entry and every entry a pin",
			deployed: map[chartPin][]string{current: {"the registry", "leaf recipe a"}, mirrored: {"leaf recipe m"}},
			surveyed: map[chartPin][]string{previous: {"overlay-b"}}},
		{name: "every manifest deployment has an entry and every entry a deployment", manifestsFile: true,
			manifests: allManifests},
		{name: "each manifest entry matched by a different deployment", manifestsFile: true,
			manifests: []manifestPin{
				{images: []string{"example.com/op/operator:v1", "example.com/op/sidecar:v3"}, by: sets.New("leaf recipe a")},
				{images: []string{"example.com/op/helper:v1"}, by: sets.New("leaf recipe b")},
			}},
		{name: "manifests deploying another operator version", manifestsFile: true,
			manifests: []manifestPin{
				{images: both, by: sets.New("the registry")},
				{images: []string{"example.com/op/operator:v2"}, by: sets.New("leaf recipe c", "leaf recipe b")},
			},
			want: []string{"manifests of leaf recipe b, leaf recipe c: [INVALID_REQUEST] declared images of " +
				`component "op": no entry for operator image example.com/op/operator:v2, which its manifests deploy`}},
		{name: "deployment that keeps one declared operator and moves the other", manifestsFile: true,
			manifests: []manifestPin{
				{images: []string{"example.com/op/helper:v1", "example.com/op/operator:v2"}, by: sets.New("the registry")},
			},
			want: []string{"manifests of the registry: [INVALID_REQUEST] declared images of component " +
				`"op": no entry for operator image example.com/op/operator:v2`,
				"the recipes/components/op/images.yaml entry for operator image example.com/op/operator:v1, which " +
					"no manifest that the registry, a leaf recipe or the BOM survey reads deploys, is stale"}},
		{name: "deployment that fails its lookup and keeps an operator only the BOM survey resolves", manifestsFile: true,
			manifests: []manifestPin{
				{images: []string{"example.com/op/helper:v1"}, by: sets.New(bomSurvey)},
				{images: []string{"example.com/op/helper:v1", "example.com/op/operator:v2"}, by: sets.New("leaf recipe b")},
			},
			want: []string{"manifests of leaf recipe b: [INVALID_REQUEST] declared images of component " +
				`"op": no entry for operator image example.com/op/operator:v2`,
				"the recipes/components/op/images.yaml entry for operator image example.com/op/operator:v1, which " +
					"no manifest that the registry, a leaf recipe or the BOM survey reads deploys, is stale"}},
		{name: "manifests deploying no declared operator", manifestsFile: true,
			manifests: []manifestPin{
				{images: both, by: sets.New("the registry")},
				{images: []string{"example.com/other:1"}, by: sets.New("leaf recipe b")},
			},
			want: []string{"manifests of leaf recipe b: [INVALID_REQUEST] declared images of component " +
				`"op": no entry for an operator image among the images its manifests deploy, ["example.com/other:1"]`}},
		{name: "stale manifest entry", manifestsFile: true,
			manifests: []manifestPin{{images: []string{"example.com/op/operator:v1"}, by: sets.New("the registry")}},
			want: []string{"the recipes/components/op/images.yaml entry for operator image example.com/op/helper:v1, " +
				"which no manifest that the registry, a leaf recipe or the BOM survey reads deploys, is stale. If an " +
				"operator from another repository replaced it, add an entry for that operator's image first"}},
		{name: "entry only the BOM survey matches", manifestsFile: true,
			manifests: []manifestPin{
				{images: []string{"example.com/op/operator:v1"}, by: sets.New("the registry")},
				{images: both, by: sets.New(bomSurvey)},
			},
			want: []string{"the recipes/components/op/images.yaml entry for operator image example.com/op/helper:v1 " +
				"matches only manifests in components/op/manifests that neither the registry nor a leaf recipe deploys"}},
		{name: "entry a leaf deployment matches but the BOM survey does not", manifestsFile: true,
			manifests: []manifestPin{
				{images: []string{"example.com/op/operator:v1"}, by: sets.New("the registry", bomSurvey)},
				{images: []string{"example.com/op/helper:v1"}, by: sets.New("leaf recipe b")},
			},
			want: []string{"the recipes/components/op/images.yaml entry for operator image example.com/op/helper:v1 " +
				"matches a deployment, such as one in a leaf recipe's namespace, that the BOM survey"}},
		{name: "BOM survey of the manifests a deployment selects", manifestsFile: true,
			manifests: []manifestPin{{images: both, by: sets.New("the registry", bomSurvey)}}},
		{name: "BOM survey that resolves to no entry", manifestsFile: true,
			manifests: []manifestPin{
				{images: both, by: sets.New("the registry")},
				{images: []string{"example.com/op/helper:v1", "example.com/op/operator:v2"}, by: sets.New(bomSurvey)},
			},
			want: []string{"manifests of the BOM survey: [INVALID_REQUEST] declared images of component " +
				`"op": no entry for operator image example.com/op/operator:v2`}},
		{name: "BOM survey that resolves to no entry and holds an entry no deployment runs", manifestsFile: true,
			manifests: []manifestPin{
				{images: []string{"example.com/op/operator:v1"}, by: sets.New("the registry")},
				{images: []string{"example.com/op/helper:v1", "example.com/op/operator:v2"}, by: sets.New(bomSurvey)},
			},
			want: []string{"manifests of the BOM survey: [INVALID_REQUEST] declared images of component " +
				`"op": no entry for operator image example.com/op/operator:v2`,
				"the recipes/components/op/images.yaml entry for operator image example.com/op/helper:v1, which " +
					"no manifest that the registry, a leaf recipe or the BOM survey reads deploys, is stale"}},
		{name: "chart entries of a component with no deployment",
			want: []string{"entry for chart oci://example.com/charts op@1.0.0", "entry for chart oci://example.com/charts op@0.9.0"}},
		{name: "manifest entries of a component with no deployment", manifestsFile: true,
			want: []string{"entry for operator image example.com/op/operator:v1", "entry for operator image example.com/op/helper:v1"}},
		{name: "manifest deployment of a component whose file has charts entries",
			deployed:  map[chartPin][]string{current: {"the registry"}, previous: {"leaf recipe a"}},
			manifests: []manifestPin{{images: both, by: sets.New("leaf recipe b")}},
			want: []string{"manifests of leaf recipe b: [INVALID_REQUEST] declared images of component " +
				`"op": charts entries do not apply to a component that deploys manifests and no chart`}},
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
		{name: "file on a component the registry deploys from a Kustomize source", kustomize: true,
			deployed: map[chartPin][]string{current: {"leaf recipe a"}, previous: {"leaf recipe b"}},
			want:     []string{`component "op" declares images in images.yaml, which does not support a Kustomize source`}},
		{name: "template on a manifests entry", templated: true,
			manifests: []manifestPin{{images: []string{"example.com/op/operator:v1"}, by: sets.New("the registry")}},
			want: []string{`component "op": launched image docker.io/library/alpine:3.10 of the ` +
				"recipes/components/op/images.yaml entry for operator image example.com/op/operator:v1 has a template"}},
		{name: "enabledBy on a component the registry deploys from a Kustomize source", gated: true, kustomize: true,
			want: []string{`component "op" declares images in images.yaml, which does not support a Kustomize source`}},
		{name: "enabledBy on a rendered image of a component whose pins all have an entry", gated: true,
			deployed: map[chartPin][]string{current: {"the registry"}, bumped: {"leaf recipe c"}},
			surveyed: map[chartPin][]string{previous: {"overlay-b"}},
			want: []string{`component "op" gates rendered image example.com/op/cache:0.9.0 with enabledBy in ` +
				`recipes/components/op/images.yaml, which the rendered pin check of make bom-docs does not read yet`}},
		{name: "enabledBy on a launched image beside a pin with no entry", gatedLaunched: true,
			deployed: map[chartPin][]string{current: {"the registry"}, bumped: {"leaf recipe c"}},
			surveyed: map[chartPin][]string{previous: {"overlay-b"}},
			want: []string{`component "op" gates image example.com/op/agent:0.9.0 with enabledBy in ` +
				"recipes/components/op/images.yaml, which aicr mirror list does not read yet, so it fails for every " +
				"recipe that deploys the component", "deployed by leaf recipe c"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := charts
			if tt.manifestsFile {
				file = manifestsFile
			}
			if tt.templated {
				file = templated
			}
			if tt.gated {
				file = gated
			}
			if tt.gatedLaunched {
				file = gatedLaunched
			}
			if tt.missing {
				file = nil
			}
			manifests := map[string]*manifestPin{}
			for _, m := range tt.manifests {
				manifests[strings.Join(m.images, "\n")] = &m
			}
			got := declaredProblems("op", file, componentPins{deployed: pinned(tt.deployed), surveyed: pinned(tt.surveyed),
				manifests: manifests, registryKustomize: tt.kustomize})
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
	kustomized := component{Name: "op", Kustomize: kustCfg{DefaultSource: "https://github.com/example/op"}}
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
		name      string
		c         *component
		deployed  map[chartPin][]string
		surveyed  map[chartPin][]string
		kustomize bool
	}{
		{name: "registry and leaf spellings of one chart share a pin", c: &op,
			deployed: map[chartPin][]string{current: {"leaf recipe a", "the registry"}, bumped: {"leaf recipe b"}},
			surveyed: map[chartPin][]string{bumped: {"overlay-b"}}},
		{name: "component missing from the registry keeps its leaf pins",
			deployed: map[chartPin][]string{current: {"leaf recipe a"}, bumped: {"leaf recipe b"}},
			surveyed: map[chartPin][]string{}},
		{name: "registry entry with no Helm chart", c: &manifestOnly,
			deployed: map[chartPin][]string{current: {"leaf recipe a"}, bumped: {"leaf recipe b"}},
			surveyed: map[chartPin][]string{}},
		{name: "registry entry with a Kustomize source", c: &kustomized, kustomize: true,
			deployed: map[chartPin][]string{current: {"leaf recipe a"}, bumped: {"leaf recipe b"}},
			surveyed: map[chartPin][]string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := chartPins("op", tt.c, variants, leaves)
			if got.registryKustomize != tt.kustomize {
				t.Errorf("registryKustomize = %v, want %v", got.registryKustomize, tt.kustomize)
			}
			if !maps.EqualFunc(pinLists(got.deployed), tt.deployed, slices.Equal) {
				t.Errorf("deployed = %v, want %v", pinLists(got.deployed), tt.deployed)
			}
			if !maps.EqualFunc(pinLists(got.surveyed), tt.surveyed, slices.Equal) {
				t.Errorf("surveyed = %v, want %v", pinLists(got.surveyed), tt.surveyed)
			}
		})
	}
}

func TestManifestPins(t *testing.T) {
	deployment := func(image string) []byte {
		return fmt.Appendf(nil, "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: op\nspec:\n  template:\n    spec:\n"+
			"      containers:\n      - name: c\n        image: %s\n", image)
	}
	dp := providertest.NewMap(map[string][]byte{
		"components/op/manifests/operator.yaml": deployment("example.com/op/operator:v1"),
		"components/op/manifests/helper.yaml":   deployment("example.com/op/helper:v1"),
		"components/op/manifests/next.yaml":     deployment("example.com/op/operator:v2"),
		"components/op/manifests/crd.yaml":      []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\n"),
		"components/op/manifests/chart-checked.yaml": append([]byte("{{ if ne .Chart.Name \"op\" }}{{ fail \"wrong chart\" }}{{ end }}\n"),
			deployment("example.com/op/operator:v1")...),
		"components/op/manifests/chart-named.yaml": deployment("example.com/op/{{ .Chart.Name }}:v1"),
		"components/op/manifests/namespaced.yaml":  deployment("example.com/{{ .Release.Namespace }}/operator:v1"),
		"components/op/values.yaml":                []byte("image: example.com/new/operator:v2\n"),
		"components/op/manifests/values-set.yaml": deployment("'{{ if .Values }}example.com/op/operator:v1" +
			"{{ else }}example.com/op/other:v1{{ end }}'"),
		"components/op/manifests/templated.yaml": []byte("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: op\nspec:\n  template:\n" +
			"    spec:\n      containers:\n{{- if .Values.op.legacy }}\n      - name: c\n" +
			"        image: example.com/op/operator:v1\n{{- else }}\n      - name: c\n" +
			"        image: {{ .Values.op.image }}\n{{- end }}\n"),
	})
	root := writeRecipeTree(t, map[string]string{"components/op/values.yaml": "image: example.com/new/operator:v2\n"})
	cfg := &recipe.ComponentConfig{Name: "op", Helm: recipe.HelmConfig{DefaultNamespace: "op-system"},
		ManifestFiles: []string{"components/op/manifests/operator.yaml", "components/op/manifests/crd.yaml"}}
	manifestRef := func(files, pre []string, overrides map[string]any) recipe.ComponentRef {
		return recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm, Namespace: "op-system",
			ManifestFiles: files, PreManifestFiles: pre, Overrides: overrides}
	}
	noNamespace := func(files ...string) recipe.ComponentRef {
		ref := manifestRef(files, nil, nil)
		ref.Namespace = ""
		return ref
	}
	valuesRef := func(valuesFile string, files ...string) recipe.ComponentRef {
		ref := manifestRef(files, nil, nil)
		ref.ValuesFile = valuesFile
		return ref
	}
	leaf := func(name string, refs ...recipe.ComponentRef) recipe.ResolvedLeaf {
		return recipe.ResolvedLeaf{Entry: recipe.CatalogEntry{Name: name},
			Result: &recipe.RecipeResult{ComponentRefs: refs}}
	}
	leaves := []recipe.ResolvedLeaf{
		leaf("a", manifestRef([]string{"components/op/manifests/crd.yaml", "components/op/manifests/operator.yaml"}, nil, nil)),
		leaf("b", manifestRef([]string{"components/op/manifests/next.yaml"},
			[]string{"components/op/manifests/helper.yaml"}, nil)),
		leaf("off", manifestRef([]string{"components/op/manifests/next.yaml"}, nil, map[string]any{"enabled": false})),
		leaf("chart", recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm, Source: "https://charts.example.com",
			ManifestFiles: []string{"components/op/manifests/next.yaml"}}),
		leaf("kustomize", recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeKustomize,
			Source: "https://github.com/example/op", ManifestFiles: []string{"components/op/manifests/next.yaml"}}),
		leaf("other", recipe.ComponentRef{Name: "other", ManifestFiles: []string{"components/op/manifests/next.yaml"}}),
	}

	tests := []struct {
		name     string
		cfg      *recipe.ComponentConfig
		leaves   []recipe.ResolvedLeaf
		want     map[string][]string // by, keyed by the images joined with spaces
		wantCode errors.ErrorCode    // empty when no error is expected
		wantMsg  string              // substring of the error, when wantCode is set
	}{
		{name: "registry and leaf deployments of the same images share a pin", cfg: cfg, leaves: leaves,
			want: map[string][]string{
				"example.com/op/operator:v1":                          {"leaf recipe a", "the registry"},
				"example.com/op/helper:v1 example.com/op/operator:v2": {"leaf recipe b"},
			}},
		{name: "component missing from the registry keeps its leaf deployments", leaves: leaves[:1],
			want: map[string][]string{"example.com/op/operator:v1": {"leaf recipe a"}}},
		{name: "manifest outside the component's manifests directory", leaves: []recipe.ResolvedLeaf{
			leaf("m", manifestRef([]string{"components/shared/manifests/operator.yaml"}, nil, nil))},
			wantCode: errors.ErrCodeInvalidRequest},
		{name: "manifest that is not a YAML file", leaves: []recipe.ResolvedLeaf{
			leaf("j", manifestRef([]string{"components/op/manifests/operator.json"}, nil, nil))},
			wantCode: errors.ErrCodeInvalidRequest},
		{name: "leaf whose valuesFile is missing", leaves: []recipe.ResolvedLeaf{
			leaf("mv", valuesRef("components/op/values-missing.yaml", "components/op/manifests/operator.yaml"))},
			wantCode: errors.ErrCodeInternal},
		{name: "manifest path that leaves the manifests directory", leaves: []recipe.ResolvedLeaf{
			leaf("m", manifestRef([]string{"components/op/manifests/../../shared/operator.yaml"}, nil, nil))},
			wantCode: errors.ErrCodeInvalidRequest},
		{name: "primary manifest that checks its chart name", leaves: []recipe.ResolvedLeaf{
			leaf("c", manifestRef([]string{"components/op/manifests/chart-checked.yaml"}, nil, nil))},
			want: map[string][]string{"example.com/op/operator:v1": {"leaf recipe c"}}},
		{name: "pre-manifest image built from the chart name, which Flux renders as <name>-pre", leaves: []recipe.ResolvedLeaf{
			leaf("p", manifestRef([]string{"components/op/manifests/operator.yaml"},
				[]string{"components/op/manifests/chart-named.yaml"}, nil))},
			wantCode: errors.ErrCodeInvalidRequest},
		{name: "image rendered with the leaf's own namespace", leaves: []recipe.ResolvedLeaf{
			leaf("n", recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm, Namespace: "team-a",
				ManifestFiles: []string{"components/op/manifests/namespaced.yaml"}})},
			want: map[string][]string{"example.com/team-a/operator:v1": {"leaf recipe n"}}},
		{name: "image in a branch the values turn off, and one a value supplies", leaves: []recipe.ResolvedLeaf{
			leaf("t", valuesRef("components/op/values.yaml", "components/op/manifests/templated.yaml"))},
			want: map[string][]string{"example.com/new/operator:v2": {"leaf recipe t"}}},
		{name: "leaf that names no valuesFile renders with no values", leaves: []recipe.ResolvedLeaf{
			leaf("n", manifestRef([]string{"components/op/manifests/operator.yaml"}, nil, nil))},
			want: map[string][]string{"example.com/op/operator:v1": {"leaf recipe n"}}},
		{name: "image chosen by whether .Values is set, which it is under Flux for a leaf with no values",
			leaves: []recipe.ResolvedLeaf{leaf("v", manifestRef([]string{"components/op/manifests/values-set.yaml"}, nil, nil))},
			want:   map[string][]string{"example.com/op/operator:v1": {"leaf recipe v"}}},
		{name: "image chosen by whether .Values is set, for a leaf with values",
			leaves: []recipe.ResolvedLeaf{leaf("w", valuesRef("components/op/values.yaml",
				"components/op/manifests/values-set.yaml"))},
			want: map[string][]string{"example.com/op/operator:v1": {"leaf recipe w"}}},
		{name: "deployment that names no namespace, whose image could depend on the one Flux picks",
			leaves:   []recipe.ResolvedLeaf{leaf("s", noNamespace("components/op/manifests/operator.yaml"))},
			wantCode: errors.ErrCodeInvalidRequest},
		{name: "uncleaned manifest path", leaves: []recipe.ResolvedLeaf{
			leaf("u", manifestRef([]string{"./components/op/manifests/operator.yaml"}, nil, nil))},
			want: map[string][]string{"example.com/op/operator:v1": {"leaf recipe u"}}},
		{name: "Helm registry entry is not a manifest deployment",
			cfg:  &recipe.ComponentConfig{Name: "op", Helm: recipe.HelmConfig{DefaultRepository: "https://charts.example.com"}},
			want: map[string][]string{}},
		{name: "registry entry whose manifests a leaf recipe supplies is not a deployment",
			cfg: &recipe.ComponentConfig{Name: "op"}, leaves: leaves[:1],
			want: map[string][]string{"example.com/op/operator:v1": {"leaf recipe a"}}},
		{name: "leaf ref whose manifests run no container is not a deployment", leaves: []recipe.ResolvedLeaf{
			leaf("cm", manifestRef([]string{"components/op/manifests/crd.yaml"}, nil, nil))},
			want: map[string][]string{}},
		{name: "leaf ref with no manifests is not a deployment", leaves: []recipe.ResolvedLeaf{
			leaf("empty", manifestRef(nil, nil, nil))},
			want: map[string][]string{}},
		{name: "missing manifest", leaves: []recipe.ResolvedLeaf{
			leaf("m", manifestRef([]string{"components/op/manifests/missing.yaml"}, nil, nil))},
			wantCode: errors.ErrCodeNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := manifestPins(t.Context(), dp, root, nil, tt.cfg, tt.leaves, "op")
			if tt.wantCode != "" {
				errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("manifestPins() error = %v", err)
			}
			by := map[string][]string{}
			for key, p := range got {
				if key != strings.Join(p.images, "\n") {
					t.Errorf("key %q does not join images %q", key, p.images)
				}
				by[strings.Join(p.images, " ")] = sets.List(p.by)
			}
			if !maps.EqualFunc(by, tt.want, slices.Equal) {
				t.Errorf("manifestPins() = %v, want %v", by, tt.want)
			}
		})
	}
}

func TestManifestPinsLoadsValuesOnlyToRender(t *testing.T) {
	dp := providertest.NewMap(map[string][]byte{
		"components/op/manifests/operator.yaml": []byte("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: op\n" +
			"spec:\n  template:\n    spec:\n      containers: [{name: op, image: example.com/op/operator:v1}]\n"),
	})
	root := writeRecipeTree(t, map[string]string{"components/op/values.yaml": "image: [unclosed\n"})
	leaf := func(ref recipe.ComponentRef) []recipe.ResolvedLeaf {
		return []recipe.ResolvedLeaf{{Entry: recipe.CatalogEntry{Name: "l"},
			Result: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{ref}}}}
	}
	chart := recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm, Source: "https://charts.example.com",
		Namespace: "op-system", ManifestFiles: []string{"components/op/manifests/operator.yaml"}}
	pins, err := manifestPins(t.Context(), dp, root, nil, nil, leaf(chart), "op")
	if err != nil || len(pins) != 0 {
		t.Fatalf("manifestPins() of a chart deployment = %v, %v, want no pins and no error", pins, err)
	}
	manifests := chart
	manifests.Source = ""
	_, err = manifestPins(t.Context(), dp, root, nil, nil, leaf(manifests), "op")
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "parse components/op/values.yaml")
}

// pinLists returns m with each set of pinners as a sorted list.
func pinLists(m map[chartPin]sets.Set[string]) map[chartPin][]string {
	out := make(map[chartPin][]string, len(m))
	for p, by := range m {
		out[p] = sets.List(by)
	}
	return out
}

func TestComponentProblems(t *testing.T) {
	deployment := func(image string) string {
		return "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: op\nspec:\n  template:\n    spec:\n" +
			"      containers:\n      - name: c\n        image: " + image + "\n"
	}
	entry := func(operator string) string {
		return "  - operatorImage: " + operator + "\n    launched: [{image: docker.io/library/alpine:3.10, source: flag}]\n"
	}
	registered := &component{Name: "op"}
	deploys := &recipe.ComponentConfig{Name: "op", Helm: recipe.HelmConfig{DefaultNamespace: "op-system"},
		ManifestFiles: []string{"components/op/manifests/operator.yaml"}}
	operator := component{Name: "operator", Helm: helmCfg{DefaultRepository: "https://charts.example.com", DefaultVersion: "v2.0.0"}}
	operand := component{Name: "op", Helm: operator.Helm}
	// The bare . is a form componentfiles.ContainerImages refuses.
	resource := "{{- $v := index .Values \"op\" }}\nkind: Operand\nspec:\n  version: \"{{ $v.version }}\"\n" +
		"  {{- with $v.config }}\n  config:\n    {{- toYaml . | nindent 4 }}\n  {{- end }}\n"
	valueEntry := func(value, version string) string {
		return "  - path: version\n    value: \"" + value + "\"\n    operatorComponent: operator\n    sourceVersion: " + version +
			"\n    launched: [{image: docker.io/library/alpine:3.10, source: operator image}]\n"
	}
	const base = "version: \"1.0\"\n"
	valueFiles := func(values string, entries ...string) map[string]string {
		return map[string]string{
			"components/op/images.yaml":             "component: op\nvalues:\n" + strings.Join(entries, ""),
			"components/op/values.yaml":             values,
			"components/op/values-next.yaml":        "version: \"1.2\"\n",
			"components/op/manifests/operator.yaml": resource,
		}
	}
	valueLeaf := func(name, valuesFile, operatorVersion string, overrides map[string]any) recipe.ResolvedLeaf {
		return recipe.ResolvedLeaf{Entry: recipe.CatalogEntry{Name: name}, Result: &recipe.RecipeResult{
			ComponentRefs: []recipe.ComponentRef{
				{Name: "op", Type: recipe.ComponentTypeHelm, ValuesFile: "components/op/" + valuesFile, Overrides: overrides,
					ManifestFiles: []string{"components/op/manifests/operator.yaml"}},
				{Name: "operator", Type: recipe.ComponentTypeHelm, Source: "https://charts.example.com", Version: operatorVersion,
					Overrides: map[string]any{"enabled": operatorVersion != ""}},
			}}}
	}
	next := map[string]any{"version": "1.1"}

	tests := []struct {
		name   string
		files  map[string]string // recipes tree
		c      *component        // registry entry in the BOM's form, nil when absent
		others []component       // the registry's other entries in the BOM's form
		cfg    *recipe.ComponentConfig
		leaves []recipe.ResolvedLeaf
		want   []string // substrings, one per problem, in order
	}{
		{name: "manifests entry the registry deployment matches", c: registered, cfg: deploys,
			files: map[string]string{
				"components/op/images.yaml":             "component: op\nmanifests:\n" + entry("example.com/op/operator:v1"),
				"components/op/manifests/operator.yaml": deployment("example.com/op/operator:v1"),
			},
			want: []string{}},
		{name: "survey file that does not parse", c: registered, cfg: deploys,
			files: map[string]string{
				"components/op/images.yaml":             "component: op\nmanifests:\n" + entry("example.com/op/operator:v1"),
				"components/op/manifests/operator.yaml": deployment("example.com/op/operator:v1"),
				"components/op/manifests/bad.yaml":      "a: [b\n",
			},
			want: []string{"the BOM survey of its manifests warns, so make bom-docs fails",
				"extract container images from components/op/manifests/bad.yaml"}},
		{name: "charts-only file of a component with no registry entry",
			files: map[string]string{"components/op/images.yaml": "component: op\ncharts:\n" +
				"  - repository: https://charts.example.com\n    chart: op\n    sourceVersion: 1.0.0\n" +
				"    launched: [{image: docker.io/library/alpine:3.10, source: flag}]\n"},
			leaves: []recipe.ResolvedLeaf{{Entry: recipe.CatalogEntry{Name: "l"}, Result: &recipe.RecipeResult{
				ComponentRefs: []recipe.ComponentRef{{Name: "op", Type: recipe.ComponentTypeHelm,
					Source: "https://charts.example.com", Chart: "op", Version: "1.0.0"}}}}},
			want: []string{}},
		{name: "entry only the BOM survey matches", c: registered, cfg: deploys,
			files: map[string]string{
				"components/op/images.yaml": "component: op\nmanifests:\n" + entry("example.com/op/operator:v1") +
					entry("example.com/op/helper:v1"),
				"components/op/manifests/operator.yaml":   deployment("example.com/op/operator:v1"),
				"components/op/manifests/unselected.yaml": deployment("example.com/op/helper:v1"),
			},
			want: []string{"entry for operator image example.com/op/helper:v1 matches only manifests in " +
				"components/op/manifests that neither the registry nor a leaf recipe deploys"}},
		{name: "leaf manifest outside the component's manifests directory", c: registered,
			files: map[string]string{
				"components/op/images.yaml":                 "component: op\nmanifests:\n" + entry("example.com/op/operator:v1"),
				"components/shared/manifests/operator.yaml": deployment("example.com/op/operator:v1"),
			},
			leaves: []recipe.ResolvedLeaf{{Entry: recipe.CatalogEntry{Name: "l"}, Result: &recipe.RecipeResult{
				ComponentRefs: []recipe.ComponentRef{{Name: "op", Type: recipe.ComponentTypeHelm,
					ManifestFiles: []string{"components/shared/manifests/operator.yaml"}}}}}},
			want: []string{`component "op": [INVALID_REQUEST] leaf recipe l deploys manifest ` +
				"components/shared/manifests/operator.yaml of component \"op\", which is not a .yaml or .yml file " +
				"under components/op/manifests/"}},
		{name: "invalid image descriptor in the surveyed manifests", c: registered, cfg: deploys,
			files: map[string]string{
				"components/op/images.yaml":             "component: op\nmanifests:\n" + entry("example.com/op/operator:v1"),
				"components/op/manifests/operator.yaml": deployment("example.com/op/operator:v1"),
				"components/op/manifests/bad.yaml":      "kind: Pod\nspec:\n  image: {repository: \"\", tag: \"1.0\"}\n",
			},
			want: []string{`component "op": [INVALID_REQUEST] invalid structured image descriptor in ` +
				`component "op" manifest`}},
		{name: "leaf manifest deployment of an undeclared operator tag",
			files: map[string]string{
				"components/op/images.yaml":         "component: op\nmanifests:\n" + entry("example.com/op/operator:v1"),
				"components/op/manifests/leaf.yaml": deployment("example.com/op/operator:v2"),
			},
			leaves: []recipe.ResolvedLeaf{{Entry: recipe.CatalogEntry{Name: "l"}, Result: &recipe.RecipeResult{
				ComponentRefs: []recipe.ComponentRef{{Name: "op", Type: recipe.ComponentTypeHelm, Namespace: "op-system",
					ManifestFiles: []string{"components/op/manifests/leaf.yaml"}}}}}},
			want: []string{`"op" has manifests entries in recipes/components/op/images.yaml but no recipes/registry.yaml entry`,
				`manifests of leaf recipe l: [INVALID_REQUEST] declared images of component ` +
					`"op": no entry for operator image example.com/op/operator:v2`,
				"entry for operator image example.com/op/operator:v1, which no manifest"}},
		{name: "values entry that the registry and a leaf recipe match", c: registered, others: []component{operator},
			files: valueFiles(base, valueEntry("1.0", "v2.0.0")),
			leaves: []recipe.ResolvedLeaf{
				valueLeaf("a", "values.yaml", "v2.0.0", nil),
				valueLeaf("off", "values.yaml", "v2.0.0", map[string]any{"enabled": false, "version": "9.9"}),
			},
			want: []string{}},
		{name: "values entries that only a leaf's override, valuesFile or operator pin matches",
			c: registered, others: []component{operator},
			files: valueFiles(base, valueEntry("1.0", "v2.0.0"), valueEntry("1.1", "v2.0.0"), valueEntry("1.2", "v2.0.0"),
				valueEntry("1.0", "v2.1.0")),
			leaves: []recipe.ResolvedLeaf{
				valueLeaf("a", "values.yaml", "v2.0.0", next),
				valueLeaf("b", "values-next.yaml", "v2.0.0", nil),
				valueLeaf("c", "values.yaml", "v2.1.0", nil),
			},
			want: []string{
				`entry for "1.1" at version with operator@v2.0.0 matches a leaf recipe's deployment that the BOM survey`,
				`entry for "1.2" at version with operator@v2.0.0 matches a leaf recipe's deployment that the BOM survey`,
				`entry for "1.0" at version with operator@v2.1.0 matches a leaf recipe's deployment that the BOM survey`}},
		{name: "values entry only a leaf recipe matches, with no value at path in values.yaml", c: registered,
			others: []component{operator}, files: valueFiles("other: x\n", valueEntry("1.1", "v2.0.0")),
			leaves: []recipe.ResolvedLeaf{valueLeaf("a", "values.yaml", "v2.0.0", next)},
			want: []string{"values of the registry, whose value components/op/values.yaml must set: [INVALID_REQUEST] " +
				`declared images of component "op": no entry for a missing or non-scalar value at version`}},
		{name: "values entries and a values.yaml that does not parse", c: registered, others: []component{operator},
			files: valueFiles("version: [\n", valueEntry("1.0", "v2.0.0")),
			want:  []string{`component "op": [INVALID_REQUEST] parse components/op/values.yaml`}},
		{name: "values entries of a component the registry deploys from a chart", c: &operand, others: []component{operator},
			files: valueFiles(base, valueEntry("1.0", "v2.0.0")),
			want: []string{"values entries do not apply to a component that deploys chart",
				`entry for "1.0" at version with operator@v2.0.0, which neither the registry nor a leaf recipe deploys, is stale`}},
		{name: "value and operator version with no values entry", c: registered, others: []component{operator},
			files:  valueFiles(base, valueEntry("1.0", "v2.0.0")),
			leaves: []recipe.ResolvedLeaf{valueLeaf("b", "values.yaml", "v2.0.0", next), valueLeaf("a", "values.yaml", "v2.0.0", next)},
			want: []string{`values of leaf recipe a, leaf recipe b: [INVALID_REQUEST] declared images of component "op": ` +
				`no entry for "1.1" at version, deployed with operator@v2.0.0. Add a values entry for that value and operator ` +
				"version, and re-read the images the operator launches for them. An entry for it would still fail"}},
		{name: "stale values entry", c: registered, others: []component{operator},
			files: valueFiles(base, valueEntry("1.0", "v2.0.0"), valueEntry("0.9", "v2.0.0")),
			want: []string{`the recipes/components/op/images.yaml entry for "0.9" at version with operator@v2.0.0, which ` +
				"neither the registry nor a leaf recipe deploys, is stale. Delete it"}},
		{name: "operatorComponent that is not a Helm component of the registry", c: registered,
			others: []component{{Name: "operator"}},
			files:  valueFiles(base, valueEntry("1.0", "v2.0.0")),
			want: []string{`component "op" has values entries in recipes/components/op/images.yaml with operatorComponent ` +
				`"operator", which is not a Helm component of recipes/registry.yaml`}},
		{name: "leaf recipe that disables the operatorComponent", c: registered, others: []component{operator},
			files:  valueFiles(base, valueEntry("1.0", "v2.0.0")),
			leaves: []recipe.ResolvedLeaf{valueLeaf("a", "values.yaml", "", nil)},
			want: []string{`values of leaf recipe a: [INVALID_REQUEST] declared images of component "op": ` +
				`no entry for "1.0" at version, deployed with no operator chart`}},
		{name: "values entries and a leaf recipe that deploys a Kustomize source", c: registered, others: []component{operator},
			files: valueFiles(base, valueEntry("1.0", "v2.0.0")),
			leaves: []recipe.ResolvedLeaf{{Entry: recipe.CatalogEntry{Name: "k"}, Result: &recipe.RecipeResult{
				ComponentRefs: []recipe.ComponentRef{{Name: "op", Type: recipe.ComponentTypeKustomize,
					Source: "https://example.com/op", Path: "deploy", Tag: "v1"}}}}},
			want: []string{`component "op": [INVALID_REQUEST] leaf recipe k deploys it from a Kustomize source`}},
		{name: "values entries of a component with no registry entry", others: []component{operator},
			files:  valueFiles(base, valueEntry("1.0", "v2.0.0")),
			leaves: []recipe.ResolvedLeaf{valueLeaf("a", "values.yaml", "v2.0.0", nil)},
			want: []string{`component "op" has values entries in recipes/components/op/images.yaml but no ` +
				"recipes/registry.yaml entry, and make bom-docs surveys only registry components"}},
		{name: "values entries and a leaf recipe whose valuesFile is missing", c: registered, others: []component{operator},
			files:  valueFiles(base, valueEntry("1.0", "v2.0.0")),
			leaves: []recipe.ResolvedLeaf{valueLeaf("a", "values-missing.yaml", "v2.0.0", nil)},
			want:   []string{`component "op": [INTERNAL] failed to read overlay values file "components/op/values-missing.yaml"`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			contents := map[string][]byte{}
			for p, data := range tt.files {
				contents[p] = []byte(data)
			}
			byName := indexComponentsByName(tt.others)
			if tt.c != nil {
				byName["op"] = *tt.c
			}
			in := anchorInputs{repoRoot: writeRecipeTree(t, tt.files), dp: providertest.NewMap(contents),
				byName:         byName,
				registryConfig: func(string) *recipe.ComponentConfig { return tt.cfg },
				leaves:         tt.leaves}
			got := componentProblems(t.Context(), in, "op")
			if len(got) != len(tt.want) {
				t.Fatalf("componentProblems() = %q, want %d problems containing %q", got, len(tt.want), tt.want)
			}
			for i, want := range tt.want {
				if !strings.Contains(got[i], want) {
					t.Errorf("componentProblems()[%d] = %q, want it to contain %q", i, got[i], want)
				}
			}
		})
	}
}
