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

package mirror

import (
	"context"
	stderrors "errors"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/Masterminds/semver/v3"
	"golang.org/x/sync/errgroup"
	"k8s.io/apimachinery/pkg/util/sets"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/component"
	"aicr.run/pkg/componentfiles"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/helm"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/validator/derive"
)

const logKeyComponent = "component"

var mirrorRenderFloor = semver.MustParse(defaults.MirrorDefaultKubeVersion)

// Option configures a Lister.
type Option func(*Lister)

// WithVersion sets the CLI version for metadata.
func WithVersion(v string) Option {
	return func(l *Lister) { l.version = v }
}

// WithValueOverrides sets component value overrides that affect which
// images appear in rendered charts.
func WithValueOverrides(overrides []config.ComponentPath) Option {
	return func(l *Lister) { l.valueOverrides = overrides }
}

// WithHelmRenderer sets a custom renderer (used in tests to inject
// canned YAML without requiring the helm binary).
func WithHelmRenderer(r helm.Renderer) Option {
	return func(l *Lister) { l.helmRenderer = r }
}

// Lister discovers container images and Helm charts from a recipe.
type Lister struct {
	version        string
	kubeVersion    string
	valueOverrides []config.ComponentPath
	helmRenderer   helm.Renderer
}

// WithKubeVersion sets the Kubernetes version passed to `helm template
// --kube-version`. If unset, defaults.MirrorDefaultKubeVersion is used.
func WithKubeVersion(v string) Option {
	return func(l *Lister) { l.kubeVersion = v }
}

// NewLister creates a Lister with the given options.
func NewLister(opts ...Option) *Lister {
	l := &Lister{}
	for _, opt := range opts {
		opt(l)
	}
	if l.kubeVersion == "" {
		l.kubeVersion = defaults.MirrorDefaultKubeVersion
	}
	if l.helmRenderer == nil {
		l.helmRenderer = helm.Default()
	}
	return l
}

// componentResult holds the discovery output for a single component.
type componentResult struct {
	index  int
	images ComponentImages
	chart  *ChartRef
}

// mirrorCandidate is the one effective component/value model shared by
// profile-lock validation and discovery. Profile-owned values are hydrated and
// overridden once, validated, then passed unchanged to Helm rendering so the
// two boundaries cannot disagree about alias precedence or overlapping paths.
type mirrorCandidate struct {
	refs          []recipe.ComponentRef
	overrides     map[string]map[string]string
	profileValues map[string]map[string]any
}

// componentValues returns the named component's profile values, which were
// already overridden and lock-validated, or else its recipe values with the
// mirror's value overrides applied. It returns an ErrCodeInternal error when
// the values do not load, and an ErrCodeInvalidRequest error when an override
// does not apply.
func (c *mirrorCandidate) componentValues(ctx context.Context, rec *recipe.RecipeResult, name string) (map[string]any, error) {
	if values, ok := c.profileValues[name]; ok {
		return values, nil
	}
	// The CLI root context carries no deadline, and a provider read that
	// blocks, such as a values file on a stalled network mount, would
	// otherwise hang discovery indefinitely.
	valCtx, cancel := context.WithTimeout(ctx, defaults.FileReadTimeout)
	values, err := rec.GetValuesForComponentWithContext(valCtx, name)
	cancel()
	// A values-load failure is deterministic and structural (a missing or
	// unreadable values file, or a provider-binding problem), not something a
	// retry fixes. Warning and continuing would skip rendering, so the
	// component would contribute zero images while Discover still succeeds,
	// and an air-gap relocation would omit them. Fail closed, matching the
	// bundler.
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			fmt.Sprintf("failed to load values for component %q", name))
	}
	if err := component.ApplyMapOverrides(values, c.overrides[name]); err != nil {
		return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			"failed to apply mirror value overrides", err,
			map[string]any{logKeyComponent: name})
	}
	return values, nil
}

// Discover takes a loaded RecipeResult and returns a MirrorList by
// rendering each component's chart and extracting images.
//
// Manifest, component-values and images.yaml reads route through the recipe's
// bound DataProvider (rec.DataProvider()), so a recipe built against a `--data`
// overlay sees overlay-provided manifests, values and declared images
// consistently. When the
// recipe carries no bound provider, reads fall back to the package-global
// embedded provider inside recipe.GetManifestContentWithContext.
//
// Each component also contributes the images its images.yaml declares for the
// chart version it deploys, such as images its operator launches at run time.
// An image with a template is listed at the reference the template resolves to
// in the chart render, so it follows value overrides. One with no template, or
// whose template does not resolve, is listed at the reference the file names,
// the latter with a warning. An images.yaml that is unreadable, has no entry
// for that version, matches several entries from other repositories, or has
// charts entries on a component that deploys no external Helm chart is a
// warning on the component, except that a missing or ambiguous entry is not
// when no entry lists launched images. A malformed one, or a read that is
// canceled or times out, is a fatal error.
//
// A component that deploys neither a chart nor a Kustomize source, and whose
// images.yaml has manifests entries, contributes the container images its
// manifests run, rendered with its values as componentfiles.ContainerImages
// renders them, and the launched images of each entry whose operator image is
// one of them. A render that runs no container runs no operator, so it adds
// no launched image. An operator image no entry names is one the user put in
// place of a declared one. It is listed with no launched image and, since the
// images it launches are unknown, a warning on the component. There is no
// warning when it comes from another repository path and another declared
// operator still runs.
// For such a component, a manifest that cannot be read or that ContainerImages
// refuses, a templated launched image, and a container image that is not a
// valid reference are fatal errors that name the component, as are manifests
// entries on a component that deploys a chart or Kustomize source.
//
// A component whose values cannot be hydrated is a fatal error, not a warning.
// The returned MirrorList is a completeness claim, the full set of images an
// operator relocates into a disconnected registry, and a component that fails
// to hydrate renders nothing, so it would contribute zero images to an
// otherwise successful result. Transient, per-component conditions (a failed
// helm template, an unreadable manifest of a component with no manifests
// entries) remain warnings on the affected ComponentImages. Deterministic
// value-resolution failures do not.
func (l *Lister) Discover(ctx context.Context, rec *recipe.RecipeResult) (*MirrorList, error) {
	if rec == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "recipe is required")
	}
	validated := *rec
	validated.ComponentRefs = append([]recipe.ComponentRef(nil), rec.ComponentRefs...)
	if err := validated.PrepareAndValidateWithContext(ctx); err != nil {
		return nil, err
	}
	rec = &validated

	// Build override lookup: component → path → value.
	overrideLookup := buildOverrideLookup(l.valueOverrides)
	candidate, err := prepareMirrorCandidate(ctx, rec, overrideLookup)
	if err != nil {
		return nil, err
	}

	var (
		mu      sync.Mutex
		results = make([]componentResult, 0, len(candidate.refs))
	)

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(defaults.MirrorDiscoveryConcurrency)

	driverTarget, driverNotes := DriverTargetForRecipe(rec)

	for i, compRef := range candidate.refs {
		g.Go(func() error {
			found, findErr := l.DiscoverComponent(gctx, rec, compRef,
				func(valuesCtx context.Context) (map[string]any, error) {
					return candidate.componentValues(valuesCtx, rec, compRef.Name)
				}, driverTarget, driverNotes)
			if findErr != nil {
				return findErr
			}

			mu.Lock()
			results = append(results, componentResult{
				index:  i,
				images: found.Images,
				chart:  found.Chart,
			})
			mu.Unlock()

			return nil
		})
	}

	if err := g.Wait(); err != nil {
		if _, coded := stderrors.AsType[*errors.StructuredError](err); !coded && ctx.Err() != nil {
			return nil, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "component discovery failed")
		}
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "component discovery failed")
	}

	// Sort results by original deployment order.
	sortByIndex(results)

	// Assemble MirrorList.
	ml := &MirrorList{
		Components: make([]ComponentImages, 0, len(results)),
		Charts:     make([]ChartRef, 0),
		Metadata: MirrorListMetadata{
			RecipeVersion: l.version,
		},
	}

	if rec.Criteria != nil {
		ml.Metadata.Criteria = rec.Criteria.String()
	}

	var globalImages []string
	for _, r := range results {
		ml.Components = append(ml.Components, r.images)
		globalImages = append(globalImages, r.images.Images...)
		if r.chart != nil {
			ml.Charts = append(ml.Charts, *r.chart)
		}
	}
	slices.Sort(globalImages)
	ml.Images = slices.Compact(globalImages)

	return ml, nil
}

// ComponentDiscovery is what DiscoverComponent finds for one component.
type ComponentDiscovery struct {
	// Images is the component's images, with the warnings and uses found
	// for them.
	Images ComponentImages
	// Chart is the component's external Helm chart, or nil when it has none.
	Chart *ChartRef
	// Renders holds one element, the component's chart rendered with its
	// values. It is empty when the component has no external Helm chart or
	// the render failed. A render can hold secrets.
	Renders [][]byte
}

// DiscoverComponent returns the images and Helm chart of compRef, with the
// chart render it read them from, as Discover lists them for that component.
// It reads compRef's manifest files and images.yaml through rec's
// DataProvider. componentValues returns the values to render compRef's chart
// or manifests with, and is called only when compRef is a Helm component with
// an external chart, or deploys neither a chart nor a Kustomize source and has
// an images.yaml with manifests entries. The Lister's value overrides do not
// apply here, so those values must already carry any override. driverTarget
// and driverNotes are the ones DriverTargetForRecipe returns for rec.
//
// rec must have passed PrepareAndValidateWithContext, compRef must be an
// enabled component of rec, and the values componentValues returns must have
// passed rec's artifact and profile lock checks. DiscoverComponent checks none
// of these.
//
// When gctx has ended, DiscoverComponent returns gctx's error unwrapped. It
// returns an error from componentValues as componentValues returns it, and an
// ErrCodeInvalidRequest error when the chart render or a manifest file holds
// an invalid structured image descriptor or a YAML alias inside the node it
// refers to. Its other warnings and errors are the ones Discover describes
// for a component.
func (l *Lister) DiscoverComponent(
	gctx context.Context,
	rec *recipe.RecipeResult,
	compRef recipe.ComponentRef,
	componentValues func(context.Context) (map[string]any, error),
	driverTarget bom.DriverTarget,
	driverNotes []string,
) (*ComponentDiscovery, error) {

	// Bail early if context is already canceled.
	if gctx.Err() != nil {
		return nil, gctx.Err()
	}

	ci := ComponentImages{
		Component: compRef.Name,
		Type:      strings.ToLower(string(compRef.Type)),
	}

	var (
		allImages []string
		renders   [][]byte
	)

	// Helm components with an external chart: render it and extract
	// images. Manifest-only refs (neither chart nor source) have no
	// chart to render — their images come from the manifest scan
	// below, so invoking Helm with a fabricated chart name would only
	// produce a spurious warning.
	if compRef.Type == recipe.ComponentTypeHelm && compRef.HasExternalChart() {
		values, valErr := componentValues(gctx)
		if valErr != nil {
			return nil, valErr
		}

		// Source-only refs omit the chart name; EffectiveChart
		// applies the same component-name fallback the deployers
		// use, so the mirror inventory matches what deploys.
		rendered, renderErr := l.helmRenderer.Render(gctx, helm.ChartInput{
			Name:        compRef.Name,
			Chart:       compRef.EffectiveChart(),
			Repository:  compRef.Source,
			Version:     compRef.Version,
			Namespace:   compRef.Namespace,
			Values:      values,
			KubeVersion: l.kubeVersion,
			APIVersions: defaults.MirrorExtraAPIVersions,
		})
		if renderErr != nil {
			// Context cancellation is fatal — propagate it.
			if gctx.Err() != nil {
				return nil, gctx.Err()
			}
			slog.Warn("helm template failed for component",
				logKeyComponent, compRef.Name, "error", renderErr)
			ci.Warnings = append(ci.Warnings,
				fmt.Sprintf("helm template failed: %v", renderErr))
		} else {
			renders = append(renders, rendered)
			set, extractErr := bom.ExtractImageSetFromYAML(rendered,
				warnPastAliasLimit(gctx, logKeyComponent, compRef.Name))
			if extractErr != nil {
				if gctx.Err() != nil {
					return nil, gctx.Err()
				}
				if refusal := extractionRefusal(extractErr); refusal != "" {
					return nil, errors.WrapWithContext(
						errors.ErrCodeInvalidRequest,
						fmt.Sprintf(
							"%s in component %q",
							refusal,
							compRef.Name,
						),
						extractErr,
						map[string]any{"component": compRef.Name},
					)
				}
				slog.Warn("image extraction failed",
					logKeyComponent, compRef.Name, "error", extractErr)
				ci.Warnings = append(ci.Warnings,
					fmt.Sprintf("image extraction failed: %v", extractErr))
			} else {
				allImages = append(allImages, set.Images...)
				ci.addUses(SourceChart, set.Images, set.Usage)
				drivers := qualifyDrivers(set.Drivers, driverTarget, driverNotes, compRef.Name, &ci)
				ci.addUses(SourceDriver, drivers, nil)
				allImages = append(allImages, drivers...)
			}
		}
	}

	// Both types: scan ManifestFiles and PreManifestFiles. Use the
	// recipe-bound DataProvider so `--data` overlays that shadow an
	// embedded manifest path are honored. A nil provider falls back to
	// embedded inside GetManifestContentWithContext.
	if gctx.Err() != nil {
		return nil, gctx.Err()
	}
	dp := rec.DataProvider()
	declaredFile, declaredReadErr, fileErr := readDeclaredImages(gctx, dp, compRef.Name)
	if fileErr != nil {
		return nil, fileErr
	}
	// The container images a manifest-only component's rendered manifests run
	// choose its manifests entries. For such a component every file must
	// read, and each is kept with its role for that render.
	keyed := declaredFile != nil && len(declaredFile.Manifests) > 0 && deployedType(compRef) == bom.TypeManifest
	files, roles := map[string][]byte{}, []sets.Set[string]{sets.New[string](), sets.New[string]()}
	manifestSets := [][]string{
		compRef.ManifestFiles,
		compRef.PreManifestFiles,
	}
	for i, paths := range manifestSets {
		for _, mPath := range paths {
			if err := gctx.Err(); err != nil {
				return nil, err
			}
			content, readErr := recipe.GetManifestContentWithContext(gctx, dp, mPath)
			if readErr != nil {
				if gctx.Err() != nil {
					return nil, gctx.Err()
				}
				if keyed {
					code := errors.ErrCodeInternal
					if se, ok := stderrors.AsType[*errors.StructuredError](readErr); ok {
						code = se.Code
					}
					return nil, errors.Wrap(code, fmt.Sprintf(
						"component %q has manifests entries in %s, and its manifest %s does not read",
						compRef.Name, bom.DeclaredImagesFile, mPath), readErr)
				}
				slog.Warn("failed to read manifest",
					logKeyComponent, compRef.Name, "path", mPath, "error", readErr)
				ci.Warnings = append(ci.Warnings,
					fmt.Sprintf("manifest read failed %s: %v", mPath, readErr))
				continue
			}
			if keyed {
				key := path.Clean(mPath)
				files[key] = content
				roles[i].Insert(key)
			}
			var manifestErr error
			allImages, manifestErr = extractManifestImages(
				gctx, content, allImages, &ci, compRef.Name, mPath, driverTarget, driverNotes,
			)
			if manifestErr != nil {
				return nil, manifestErr
			}
		}
	}

	var manifestImages []string
	if keyed {
		values, valErr := componentValues(gctx)
		if valErr != nil {
			return nil, valErr
		}
		var imagesErr error
		manifestImages, imagesErr = componentfiles.ContainerImages(compRef.Name,
			derive.ComponentRenderInput(compRef, values), files, roles[0], roles[1])
		if imagesErr != nil {
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"component %q has manifests entries in %s, and the container images its manifests run do not read",
				compRef.Name, bom.DeclaredImagesFile), imagesErr)
		}
		// An image the scan of the files as written found keeps only the uses
		// it recorded, which name its document and pull policy.
		ci.addUses(SourceManifest, slices.DeleteFunc(slices.Clone(manifestImages),
			func(i string) bool { return len(ci.Uses[i]) > 0 }), nil)
		allImages = append(allImages, manifestImages...)
	}
	declared, declaredErr := declaredImages(compRef, declaredFile, declaredReadErr, manifestImages, renders, &ci)
	if declaredErr != nil {
		return nil, declaredErr
	}
	ci.addUses(SourceDeclared, declared, nil)
	allImages = append(allImages, declared...)

	slices.Sort(allImages)
	ci.Images = slices.Compact(allImages)

	// Build ChartRef for Helm components. A source-only ref has an
	// external chart whose name falls back to the component name
	// (matching the deployers); a ref with neither chart nor source
	// is manifest-only and has no chart to mirror.
	var chartRef *ChartRef
	if compRef.Type == recipe.ComponentTypeHelm && compRef.HasExternalChart() {
		chartRef = &ChartRef{
			Name:       compRef.Name,
			Repository: compRef.Source,
			Chart:      compRef.EffectiveChart(),
			Version:    compRef.Version,
			Namespace:  compRef.Namespace,
		}
	}

	return &ComponentDiscovery{
		Images:  ci,
		Chart:   chartRef,
		Renders: renders,
	}, nil
}

// extractManifestImages appends the images extracted from content, the
// manifest file at mPath, to the accumulator. General parse failures are
// recorded as warnings, as are driver images whose tag cannot be resolved for
// the recipe's node OS. An invalid structured image descriptor or a YAML alias
// inside the node it refers to is returned as an error so discovery cannot
// succeed with a known-incomplete image set.
func extractManifestImages(
	ctx context.Context,
	content []byte,
	acc []string,
	ci *ComponentImages,
	compName, mPath string,
	driverTarget bom.DriverTarget,
	driverNotes []string,
) ([]string, error) {

	set, extractErr := bom.ExtractImageSetFromYAML(content,
		warnPastAliasLimit(ctx, logKeyComponent, compName, "path", mPath))
	if extractErr != nil {
		if ctx.Err() != nil {
			return acc, ctx.Err()
		}
		if refusal := extractionRefusal(extractErr); refusal != "" {
			return acc, errors.WrapWithContext(
				errors.ErrCodeInvalidRequest,
				fmt.Sprintf(
					"%s in component %q manifest %q",
					refusal,
					compName,
					mPath,
				),
				extractErr,
				map[string]any{"component": compName, "manifest": mPath},
			)
		}
		// The warning's record carries ctx, discovery's context.
		slog.WarnContext(ctx, "manifest image extraction failed",
			"component", compName, "path", mPath, "error", extractErr)
		ci.Warnings = append(ci.Warnings,
			fmt.Sprintf("manifest image extraction failed %s: %v", mPath, extractErr))
		return acc, nil
	}
	acc = append(acc, set.Images...)
	ci.addUses(SourceManifest, set.Images, set.Usage)
	drivers := qualifyDrivers(set.Drivers, driverTarget, driverNotes, compName, ci)
	ci.addUses(SourceDriver, drivers, nil)
	return append(acc, drivers...), nil
}

// extractionRefusal names the refusal in err, an error from
// bom.ExtractImageSetFromYAML, that fails discovery: an invalid structured
// image descriptor, a YAML alias inside the node it refers to, or YAML aliases
// past defaults.ImageWalkAliasNodeLimit nodes, which reach discovery only
// without warnPastAliasLimit. It returns "" for an error that is only a
// warning.
func extractionRefusal(err error) string {
	switch {
	case bom.IsInvalidStructuredImageDescriptor(err):
		return "invalid structured image descriptor"
	case bom.IsYAMLAliasCycle(err):
		return "cyclic YAML alias"
	case bom.IsYAMLAliasLimitExceeded(err):
		return "runaway YAML aliases"
	}
	return ""
}

// aliasLimitNotice announces that discovery stops reading a chart render or
// manifest whose YAML aliases lead the image walk past
// defaults.ImageWalkAliasNodeLimit nodes.
var aliasLimitNotice = deprecation.Notice{
	Subject: fmt.Sprintf("a chart render or manifest whose YAML aliases lead to more than %d nodes",
		defaults.ImageWalkAliasNodeLimit),
	Replacement: "the content a repeated alias stands for, or a manifest split into separate manifest files",
	RemovedIn:   "v2.0.0",
	Anchor:      "yaml-aliases-that-lead-to-more-than-100000-nodes-in-a-chart-render-or-manifest",
}

// warnPastAliasLimit returns the option with which discovery reads a chart
// render or manifest past defaults.ImageWalkAliasNodeLimit through v1.x, until
// ctx ends. It logs a warning with attrs for each such document, and
// aliasLimitNotice once per process.
func warnPastAliasLimit(ctx context.Context, attrs ...any) bom.ExtractOption {
	return bom.WithAliasLimitWarning(ctx, func(err error) {
		slog.Warn("YAML aliases pass the image walk's limit, reading them in full",
			append(attrs, "error", err)...)
		warnDeprecated(aliasLimitNotice)
	})
}

// buildOverrideLookup converts a slice of ComponentPath overrides into
// a nested map keyed by component name → path → value.
func buildOverrideLookup(overrides []config.ComponentPath) map[string]map[string]string {
	lookup := make(map[string]map[string]string)
	for _, cp := range overrides {
		if !cp.HasValue() {
			continue
		}
		if lookup[cp.Component] == nil {
			lookup[cp.Component] = make(map[string]string)
		}
		lookup[cp.Component][cp.Path] = *cp.Value
	}
	return lookup
}

// effectiveOverridesForComponent resolves overrides supplied under the
// canonical component name and every registry alias. It matches bundler
// precedence: the canonical name wins a same-path collision, followed by
// aliases in registry order. A registry failure is fatal whenever overrides
// are present: otherwise a valid registry-only alias could be silently
// discarded and mirror would inventory a different candidate than requested.
func effectiveOverridesForComponent(
	lookup map[string]map[string]string,
	ref recipe.ComponentRef,
	provider recipe.DataProvider,
) (map[string]string, error) {

	keys := []string{ref.Name}
	registry, err := recipe.GetComponentRegistryFor(provider)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			"failed to resolve component aliases for mirror overrides")
	}
	if registry != nil {
		if cfg := registry.Get(ref.Name); cfg != nil {
			keys = append(keys, cfg.ValueOverrideKeys...)
		}
	}
	merged := make(map[string]string)
	for _, key := range slices.Backward(keys) {
		if overrides, ok := lookup[key]; ok {
			maps.Copy(merged, overrides)
		}
	}
	return merged, nil
}

func prepareMirrorCandidate(
	ctx context.Context,
	rec *recipe.RecipeResult,
	overrideLookup map[string]map[string]string,
) (*mirrorCandidate, error) {

	candidate := &mirrorCandidate{
		refs:          make([]recipe.ComponentRef, 0, len(rec.ComponentRefs)),
		overrides:     make(map[string]map[string]string, len(rec.ComponentRefs)),
		profileValues: make(map[string]map[string]any),
	}
	// The effective lock set includes the recomputed #1327 closure when
	// the profile owns advertisement, so mirror preparation hydrates and
	// guards closure-locked components exactly like declared ones.
	owned := rec.EffectiveLockSet()
	if notice, deprecated := recipe.DeprecatedTunedOverride(overrideLookup, rec.DataProvider()); deprecated {
		warnDeprecated(notice)
	}
	for _, ref := range rec.ComponentRefs {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, errors.Wrap(
				errors.ErrCodeTimeout, "mirror candidate preparation canceled", ctxErr)
		}
		var overrides map[string]string
		if len(overrideLookup) > 0 {
			var err error
			overrides, err = effectiveOverridesForComponent(
				overrideLookup, ref, rec.DataProvider(),
			)
			if err != nil {
				return nil, err
			}
		}
		if raw, exists := overrides[config.ComponentEnabledKey]; exists {
			enabled, parseErr := strconv.ParseBool(raw)
			if parseErr != nil {
				return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
					"invalid --set enabled value", parseErr,
					map[string]any{logKeyComponent: ref.Name, "value": raw})
			}
			delete(overrides, config.ComponentEnabledKey)
			if enabled && !ref.IsEnabled() {
				return nil, errors.New(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("component %q is disabled by the recipe and cannot be re-enabled with --set",
						ref.Name))
			}
			if !enabled {
				continue
			}
		}
		if !ref.IsEnabled() {
			continue
		}

		candidate.refs = append(candidate.refs, ref)
		candidate.overrides[ref.Name] = overrides
		if _, profileOwned := owned[ref.Name]; !profileOwned && rec.Metadata.Artifacts == nil {
			continue
		}

		values, valueErr := candidate.componentValues(ctx, rec, ref.Name)
		if valueErr != nil {
			return nil, valueErr
		}
		candidate.profileValues[ref.Name] = values
	}
	if err := rec.ValidateArtifactLock(ctx, candidate.refs, candidate.profileValues, nil); err != nil {
		return nil, err
	}
	if err := rec.ValidateProfileLock(ctx, candidate.refs, candidate.profileValues, nil); err != nil {
		return nil, err
	}
	return candidate, nil
}

// sortByIndex sorts componentResult slices by their original index
// (deployment order).
func sortByIndex(results []componentResult) {
	slices.SortFunc(results, func(a, b componentResult) int {
		return a.index - b.index
	})
}

// k8sConstraintName is the recipe constraint name for the Kubernetes
// server version (e.g., ">= 1.32.4").
const k8sConstraintName = "K8s.server.version"

// KubeVersionFromConstraints extracts a concrete Kubernetes version from
// the recipe's K8s.server.version constraint. The constraint value is
// typically a semver range like ">= 1.32.4"; this function extracts the
// version digits so it can be passed to `helm template --kube-version`.
// Returns defaults.MirrorDefaultKubeVersion if no valid constraint is found
// or the extracted version is below the render-safe floor.
func KubeVersionFromConstraints(constraints []recipe.Constraint) string {
	for _, c := range constraints {
		if c.Name == k8sConstraintName {
			kubeVersion := extractVersion(c.Value)
			parsedVersion, err := semver.NewVersion(kubeVersion)
			if err != nil {
				return defaults.MirrorDefaultKubeVersion
			}
			if parsedVersion.LessThan(mirrorRenderFloor) {
				return defaults.MirrorDefaultKubeVersion
			}
			return kubeVersion
		}
	}
	return defaults.MirrorDefaultKubeVersion
}

// extractVersion extracts the first semver-like version (major.minor or
// major.minor.patch) from a constraint expression like ">= 1.32.4".
func extractVersion(expr string) string {
	// Strip comparison operators and whitespace.
	s := strings.TrimLeft(expr, "><=!~ ")
	// Take the first word (handles "1.32.4 <2.0" ranges).
	if idx := strings.IndexByte(s, ' '); idx >= 0 {
		s = s[:idx]
	}
	// Strip any leading 'v' prefix.
	s = strings.TrimPrefix(s, "v")
	if s == "" {
		return defaults.MirrorDefaultKubeVersion
	}
	return s
}

// warnDeprecated is deprecation.Warn, a variable so tests can observe each
// notice.
var warnDeprecated = deprecation.Warn
