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
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"aicr.run/pkg/deprecation"
	aicrerrors "aicr.run/pkg/errors"
)

// Overlay and recipe names lead with the accelerator value, so the rename of
// that value renamed every name built from it. CurrentRecipeName is the only
// translation: it maps a name read from input written against an earlier
// release, or from a record keyed before the rename, to the current name.

// CurrentRecipeName returns the current spelling of an overlay or recipe name
// and reports whether name used the earlier one.
func CurrentRecipeName(name string) (string, bool) {
	return swapNamePrefix(name, string(CriteriaAcceleratorVR200), string(CriteriaAcceleratorVeraRubinNVL72))
}

// swapNamePrefix replaces a leading accelerator segment. The segment must be
// the whole name or end at a "-" so a longer value sharing the prefix is not
// rewritten.
func swapNamePrefix(name, from, to string) (string, bool) {
	rest, ok := strings.CutPrefix(name, from)
	if !ok || (rest != "" && !strings.HasPrefix(rest, "-")) {
		return name, false
	}
	return to + rest, true
}

// currentAccelerator returns the current spelling of an accelerator value.
func currentAccelerator(accelerator CriteriaAcceleratorType) CriteriaAcceleratorType {
	if _, deprecated := DeprecatedAcceleratorNotice(string(accelerator)); deprecated {
		return CriteriaAcceleratorVeraRubinNVL72
	}
	return accelerator
}

// currentCriteria returns criteria with any deprecated value rewritten. It
// returns criteria itself when there is nothing to rewrite and a rewritten
// copy otherwise, so a caller's value is never changed. The store's exported
// queries use it because a Go caller can reach them with criteria that never
// went through a Parse function.
func currentCriteria(criteria *Criteria) *Criteria {
	if criteria == nil {
		return nil
	}
	current := *criteria
	notice, deprecated := current.NormalizeDeprecated()
	if !deprecated {
		return criteria
	}
	deprecation.Warn(notice)
	return &current
}

// overlaysDir is the catalog directory that holds overlay files.
const overlaysDir = "overlays/"

// renamedManifests maps the catalog path a component manifest had while it
// was named for the earlier accelerator value to its current path.
var renamedManifests = map[string]string{
	"components/network-operator/manifests/nic-cluster-policy-nvke-vr200.yaml": "components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml",
	"components/sriov-ib-networks/manifests/nvke-vr200.yaml":                   "components/sriov-ib-networks/manifests/nvke-vera-rubin-nvl72.yaml",
}

// currentCatalogPath returns the path a catalog file named for the earlier
// accelerator value has now, and reports whether catalogPath is one.
func currentCatalogPath(catalogPath string) (string, bool) {
	if current, renamed := renamedManifests[catalogPath]; renamed {
		return current, true
	}
	return currentOverlayPath(catalogPath)
}

// renamedCatalogFile returns the other path of a renamed catalog file: the
// current path for the earlier one, and the earlier path for the current one.
// Providers fall back to it when the path asked for is not there. A reference
// that reaches a provider without having been rewritten (a mixin, an adopted
// recipe) then still resolves, and so does a current path asked of a catalog
// from an earlier release, which holds the file under its earlier name.
func renamedCatalogFile(catalogPath string) (string, bool) {
	clean := path.Clean(filepath.ToSlash(catalogPath))
	if current, renamed := renamedManifests[clean]; renamed {
		return current, true
	}
	for earlier, current := range renamedManifests {
		if current == clean {
			return earlier, true
		}
	}
	return "", false
}

// currentManifestPaths rewrites, in place, the manifest references a recipe
// or overlay written against an earlier release makes by their earlier paths.
// It returns the earlier paths it rewrote, keyed by their current path.
func currentManifestPaths(refs []ComponentRef) map[string]string {
	var rewritten map[string]string
	rewrite := func(files []string) {
		for j, file := range files {
			clean := cleanManifestPath(file)
			if current, renamed := renamedManifests[clean]; renamed {
				files[j] = current
				if rewritten == nil {
					rewritten = make(map[string]string)
				}
				rewritten[current] = file
			} else if earlierManifestPath(clean) != "" {
				// The current path written another way, such as with a
				// leading "./". Both spellings must end as one string,
				// or a merge of the two lists the manifest twice.
				files[j] = clean
			}
		}
	}
	for i := range refs {
		rewrite(refs[i].ManifestFiles)
		rewrite(refs[i].PreManifestFiles)
	}
	return rewritten
}

// currentOverlayPath returns the catalog path an overlay file named for the
// earlier accelerator value has now, and reports whether catalogPath is one.
func currentOverlayPath(catalogPath string) (string, bool) {
	if !strings.HasPrefix(catalogPath, overlaysDir) {
		return catalogPath, false
	}
	dir, file := path.Split(catalogPath)
	current, renamed := CurrentRecipeName(file)
	return dir + current, renamed
}

// CurrentManifestPaths returns files with every manifest named by its earlier
// path replaced by its current one, except the earlier paths in keep. A
// current path written another way, such as with a leading "./", is returned
// in its canonical form, so the two spellings compare as equal. The input is
// not modified.
func CurrentManifestPaths(files []string, keep map[string]bool) []string {
	if files == nil {
		return nil
	}
	out := make([]string, len(files))
	for i, file := range files {
		out[i] = file
		clean := cleanManifestPath(file)
		if current, renamed := renamedManifests[clean]; renamed && !keep[clean] {
			out[i] = current
		} else if earlierManifestPath(clean) != "" {
			out[i] = clean
		}
	}
	return out
}

// currentRegistryManifests returns a copy of the manifests a registry entry
// lists by default for component, with any named by its earlier path
// renamed, each listed once. A site's registry written against an earlier
// release would otherwise put the earlier path into a recipe resolved now.
// It warns once per path it renamed.
func currentRegistryManifests(component string, files []string) []string {
	out, earlier := renamedRegistryManifests(files)
	for _, file := range earlier {
		deprecation.Warn(overlayNameNotice("manifest path", file, renamedManifests[cleanManifestPath(file)],
			"the registry entry for "+component))
	}
	return out
}

// renamedRegistryManifests returns files in the current spellings, each
// listed once, and the entries that named a manifest by its earlier path.
// An entry that only writes the current path another way is not one of them.
func renamedRegistryManifests(files []string) (out, earlier []string) {
	renamed := CurrentManifestPaths(files, nil)
	out = make([]string, 0, len(renamed))
	for i, file := range files {
		if _, wasEarlier := renamedManifests[cleanManifestPath(file)]; wasEarlier {
			earlier = append(earlier, file)
		}
		// An entry that lists the manifest by both paths lists one file
		// here, however either is written. Where the site has a second
		// file at the current path, the recipe is refused before this is
		// reached.
		if !listsManifest([]ComponentRef{{ManifestFiles: out}}, cleanManifestPath(renamed[i])) {
			out = append(out, renamed[i])
		}
	}
	return out, earlier
}

// earlierManifestPath returns the path a renamed manifest had before, given
// its current path, or "" when current is not one.
func earlierManifestPath(current string) string {
	for earlier, renamed := range renamedManifests {
		if renamed == current {
			return earlier
		}
	}
	return ""
}

// RenamedManifests returns the current catalog path of every renamed
// component manifest, keyed by its earlier path.
func RenamedManifests() map[string]string {
	return maps.Clone(renamedManifests)
}

// earlierOverlayPath returns the catalog path an overlay file named for the
// current accelerator value had before the rename, and reports whether
// catalogPath is one.
func earlierOverlayPath(catalogPath string) (string, bool) {
	if !strings.HasPrefix(catalogPath, overlaysDir) {
		return catalogPath, false
	}
	dir, file := path.Split(catalogPath)
	earlier, renamed := swapNamePrefix(file, string(CriteriaAcceleratorVeraRubinNVL72), string(CriteriaAcceleratorVR200))
	return dir + earlier, renamed
}

// currentBenchmarkProfile returns an "accelerator/service" benchmark profile
// with the earlier accelerator value replaced.
func currentBenchmarkProfile(value string) (string, bool) {
	accelerator, service, paired := strings.Cut(value, "/")
	if !paired {
		return value, false
	}
	if _, deprecated := DeprecatedAcceleratorNotice(accelerator); !deprecated {
		return value, false
	}
	return string(CriteriaAcceleratorVeraRubinNVL72) + "/" + service, true
}

// phasesOf returns the validation phases that are set.
func phasesOf(validation *ValidationConfig) []*ValidationPhase {
	if validation == nil {
		return nil
	}
	var phases []*ValidationPhase
	for _, phase := range []*ValidationPhase{validation.Readiness, validation.Deployment, validation.Performance, validation.Conformance} {
		if phase != nil {
			phases = append(phases, phase)
		}
	}
	return phases
}

// earlierSpelling returns the first spelling from an earlier release the
// recipe carries outside its criteria, with its replacement, looking in a
// fixed order so the notice that names it is stable.
func (r *RecipeResult) earlierSpelling() (earlier, current string, found bool) {
	for _, name := range r.Metadata.AppliedOverlays {
		if current, renamed := CurrentRecipeName(name); renamed {
			return name, current, true
		}
	}
	for i := range r.Metadata.ExcludedOverlays {
		if current, renamed := CurrentRecipeName(r.Metadata.ExcludedOverlays[i].Name); renamed {
			return r.Metadata.ExcludedOverlays[i].Name, current, true
		}
	}
	for i := range r.Metadata.ConstraintWarnings {
		if current, renamed := CurrentRecipeName(r.Metadata.ConstraintWarnings[i].Overlay); renamed {
			return r.Metadata.ConstraintWarnings[i].Overlay, current, true
		}
	}
	for i := range r.ComponentRefs {
		ref := &r.ComponentRefs[i]
		for _, files := range [][]string{ref.ManifestFiles, ref.PreManifestFiles} {
			for _, file := range files {
				if current, renamed := renamedManifests[cleanManifestPath(file)]; renamed {
					return file, current, true
				}
			}
		}
		if ref.Name == nodewrightCustomizationsComponent {
			if accelerator, ok := ref.Overrides["accelerator"].(string); ok {
				if _, deprecated := DeprecatedAcceleratorNotice(accelerator); deprecated {
					return nodewrightCustomizationsComponent + " accelerator " + normalizeCriteriaValue(accelerator),
						string(CriteriaAcceleratorVeraRubinNVL72), true
				}
			}
		}
	}
	for _, phase := range phasesOf(r.Validation) {
		for i := range phase.Constraints {
			if phase.Constraints[i].Name != benchmarkProfileConstraint {
				continue
			}
			if current, rewritten := currentBenchmarkProfile(phase.Constraints[i].Value); rewritten {
				return phase.Constraints[i].Value, current, true
			}
		}
	}
	return "", "", false
}

// DeprecatedNotice reports whether a recipe carries a spelling from an
// earlier release, and returns the notice owed for it. It does not change
// the recipe.
//
// A hydrated recipe is an artifact: it is bundled, validated and attested as
// it was written, and its digest identifies exactly that content. So a recipe
// written by an earlier release is not rewritten when it is loaded. It keeps
// working because the places that read these values accept both spellings:
// the allowlist and registry-condition comparisons, the catalog providers for
// a renamed manifest, the bundler for the tuning accelerator, and the
// validators for the accelerator and the benchmark profile.
func (r *RecipeResult) DeprecatedNotice() (deprecation.Notice, bool) {
	if r == nil {
		return deprecation.Notice{}, false
	}
	if r.Criteria != nil {
		if notice, deprecated := DeprecatedAcceleratorNotice(string(r.Criteria.Accelerator)); deprecated {
			return notice, true
		}
	}
	earlier, current, found := r.earlierSpelling()
	if !found {
		return deprecation.Notice{}, false
	}
	return deprecation.Notice{
		Subject:     fmt.Sprintf("%q in a recipe", earlier),
		Replacement: fmt.Sprintf("%q", current),
		RemovedIn:   legacyAcceleratorRemovedIn,
		Anchor:      legacyAcceleratorAnchor,
	}, true
}

// NormalizeDeprecated rewrites, in place, the spellings from an earlier
// release that a recipe carries, and reports whether it rewrote any.
// DeprecatedNotice gives the notice owed for them.
//
// It is for a recipe used as the source of a new resolution, such as the
// prior recipe of an identity inheritance, whose values flow into a recipe
// AICR emits. A recipe that is consumed as it is must not be rewritten; see
// DeprecatedNotice.
func (r *RecipeResult) NormalizeDeprecated() bool {
	if _, deprecated := r.DeprecatedNotice(); !deprecated {
		return false
	}
	r.Criteria.NormalizeDeprecated()
	for i, name := range r.Metadata.AppliedOverlays {
		r.Metadata.AppliedOverlays[i], _ = CurrentRecipeName(name)
	}
	for i := range r.Metadata.ExcludedOverlays {
		r.Metadata.ExcludedOverlays[i].Name, _ = CurrentRecipeName(r.Metadata.ExcludedOverlays[i].Name)
	}
	for i := range r.Metadata.ConstraintWarnings {
		r.Metadata.ConstraintWarnings[i].Overlay, _ = CurrentRecipeName(r.Metadata.ConstraintWarnings[i].Overlay)
	}
	for i := range r.ComponentRefs {
		ref := &r.ComponentRefs[i]
		ref.ManifestFiles = CurrentManifestPaths(ref.ManifestFiles, nil)
		ref.PreManifestFiles = CurrentManifestPaths(ref.PreManifestFiles, nil)
		if ref.Name == nodewrightCustomizationsComponent {
			if accelerator, ok := ref.Overrides["accelerator"].(string); ok {
				if _, earlier := DeprecatedAcceleratorNotice(accelerator); earlier {
					ref.Overrides["accelerator"] = string(CriteriaAcceleratorVeraRubinNVL72)
				}
			}
		}
	}
	for _, phase := range phasesOf(r.Validation) {
		for i := range phase.Constraints {
			if phase.Constraints[i].Name == benchmarkProfileConstraint {
				phase.Constraints[i].Value, _ = currentBenchmarkProfile(phase.Constraints[i].Value)
			}
		}
	}
	return true
}

// RenamedManifestNamedTwice returns an error when the recipe names one
// renamed manifest by both its earlier and its current path. The release that
// wrote such a recipe read them as two files, the stock one and a site's own,
// and they are now one, so anything produced from it would drop one of the
// two without saying so.
func (r *RecipeResult) RenamedManifestNamedTwice() error {
	if r == nil {
		return nil
	}
	return renamedManifestNamedTwice(r.ComponentRefs, "the recipe")
}

// renamedManifestNamedTwice is RenamedManifestNamedTwice for the component
// references of source, a recipe, an overlay or a mixin.
func renamedManifestNamedTwice(refs []ComponentRef, source string) error {
	named := make(map[string]bool)
	for _, ref := range refs {
		for _, file := range ref.ManifestFiles {
			named[cleanManifestPath(file)] = true
		}
		for _, file := range ref.PreManifestFiles {
			named[cleanManifestPath(file)] = true
		}
	}
	for _, earlier := range slices.Sorted(maps.Keys(renamedManifests)) {
		if current := renamedManifests[earlier]; named[earlier] && named[current] {
			return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, fmt.Sprintf(
				"%s names %s and %s, which are one manifest under its earlier and its current name; "+
					"give your own manifest a different file name and update the reference",
				source, earlier, current))
		}
	}
	return nil
}

// renamedManifestRefs records, for one catalog file, the renamed manifests
// it listed, by their current paths, and which file each listing meant when
// it was written. The stock manifest and a site's own file had two paths
// before the rename and share one now.
type renamedManifestRefs struct {
	// stock: the stock manifest, each entry being its current path and the
	// component that lists it, joined by stockListingSep. An embedded file
	// lists it by either path, an external one by the earlier path.
	stock []string
	// site: a file of the external directory, which an external file listed
	// by the path that is now the stock manifest's.
	site []string
}

// stockListingSep joins a manifest path and a component name in
// renamedManifestRefs.stock. It occurs in neither.
const stockListingSep = "\x00"

// classifyRenamedManifests returns the renamed manifests refs lists, read as
// the file at source wrote them, before any path is rewritten. It returns an
// error when refs lists one manifest by both paths.
func classifyRenamedManifests(refs []ComponentRef, source string, external bool) (renamedManifestRefs, error) {
	if err := renamedManifestNamedTwice(refs, source); err != nil {
		return renamedManifestRefs{}, err
	}
	return listedRenamedManifests(refs, external), nil
}

// listedRenamedManifests is classifyRenamedManifests without the error: refs
// that list one manifest by both paths list the stock manifest and a site's
// own file.
func listedRenamedManifests(refs []ComponentRef, external bool) renamedManifestRefs {
	var listed renamedManifestRefs
	for _, earlier := range slices.Sorted(maps.Keys(renamedManifests)) {
		current := renamedManifests[earlier]
		for _, ref := range refs {
			one := []ComponentRef{ref}
			if listsManifest(one, earlier) || (!external && listsManifest(one, current)) {
				listed.stock = append(listed.stock, current+stockListingSep+ref.Name)
			}
		}
		if external && listsManifest(refs, current) {
			listed.site = append(listed.site, current)
		}
	}
	return listed
}

// classifyRenamedManifests is the package function of that name, and also
// remembers the external files that list a site's own file at a renamed
// manifest's current path.
func (s *MetadataStore) classifyRenamedManifests(refs []ComponentRef, source string, external bool) (renamedManifestRefs, error) {
	listed, err := classifyRenamedManifests(refs, source, external)
	for _, current := range listed.site {
		if s.siteManifests == nil {
			s.siteManifests = make(map[string]string)
		}
		s.siteManifests[current] = source
	}
	return listed, err
}

// takenManifestPaths returns the current paths of the renamed manifests the
// site took for files of its own, each with what lists the site's file.
//
// Before the rename a stock manifest and such a file had two paths. They
// share one now, so a listing of the stock manifest would read the site's
// file. The site took a path when the external directory supplies a file
// there and an external catalog file, or an entry of an external registry,
// lists it. A file nothing in the site's catalog lists replaces the stock
// manifest, which is what a file at a stock path is for.
func (s *MetadataStore) takenManifestPaths() (map[string]string, error) {
	listed := map[string]string{}
	lister, ok := s.provider.(interface{ ExternalFiles() []string })
	if !ok {
		return listed, nil
	}
	external := lister.ExternalFiles()
	maps.Copy(listed, s.siteManifests)
	registry, err := GetComponentRegistryFor(s.provider)
	if err != nil {
		return nil, err
	}
	for i := range registry.Components {
		config := &registry.Components[i]
		defaults := listedRenamedManifests(
			[]ComponentRef{{Name: config.Name, ManifestFiles: config.ManifestFiles}}, siteRegistryEntry(config))
		for _, current := range defaults.site {
			listed[current] = "the registry entry for " + config.Name
		}
	}
	maps.DeleteFunc(listed, func(current, _ string) bool { return !slices.Contains(external, current) })
	return listed, nil
}

// renamedManifestCollision returns an error when the recipe being resolved
// lists a stock manifest whose current path the site took for a file of its
// own; see takenManifestPaths. The stock manifest would go missing without a
// word.
//
// overlays names the overlays that survived selection. merged is the recipe's
// component references before registry defaults are filled in: a component
// that lists no manifest takes the registry's, which is a listing too.
//
// Only a recipe with a stock listing is refused. A site that lists its own
// file with no stock listing in the recipe gets what it got before.
func (s *MetadataStore) renamedManifestCollision(overlays []string, merged []ComponentRef) error {
	taken, err := s.takenManifestPaths()
	if err != nil || len(taken) == 0 {
		return err
	}
	type listing struct {
		from string
		refs renamedManifestRefs
	}
	listings := []listing{{baseRecipeName, s.Base.renamedManifests}}
	var mixins []string
	for _, name := range overlays {
		if overlay, found := s.Overlays[name]; found {
			listings = append(listings, listing{name, overlay.renamedManifests})
			mixins = append(mixins, overlay.Spec.Mixins...)
		}
	}
	for _, name := range mixins {
		if mixin, found := s.Mixins[name]; found {
			listings = append(listings, listing{"mixin " + name, mixin.renamedManifests})
		}
	}
	registry, err := GetComponentRegistryFor(s.provider)
	if err != nil {
		return err
	}
	var deployed []ComponentRef
	for _, ref := range merged {
		config := registry.Get(ref.Name)
		if config == nil || len(ref.ManifestFiles) > 0 || !ref.IsEnabled() {
			continue
		}
		// An entry that lists one manifest by both paths is refused only
		// when the recipe takes its default and the site has a file of its
		// own at that manifest's current path: then the two paths were two
		// files. Otherwise they are one file, listed once.
		from := "the registry entry for " + ref.Name
		entry := []ComponentRef{{Name: config.Name, ManifestFiles: config.ManifestFiles}}
		for _, current := range slices.Sorted(maps.Keys(taken)) {
			if earlier := earlierManifestPath(current); listsManifest(entry, earlier) && listsManifest(entry, current) {
				return renamedManifestNamedTwice(
					[]ComponentRef{{ManifestFiles: []string{earlier, current}}}, from)
			}
		}
		listings = append(listings, listing{from, listedRenamedManifests(entry, siteRegistryEntry(config))})
		ref.ManifestFiles = CurrentManifestPaths(config.ManifestFiles, nil)
		deployed = append(deployed, ref)
	}
	// A stock listing counts only when the recipe deploys it: the component
	// that lists it is in the merged recipe, enabled, and still lists the
	// manifest. A disabled component deploys nothing, whatever it lists.
	for _, ref := range merged {
		if ref.IsEnabled() {
			deployed = append(deployed, ref)
		}
	}
	for _, current := range slices.Sorted(maps.Keys(taken)) {
		for _, ref := range deployed {
			if !listsManifest([]ComponentRef{ref}, current) {
				continue
			}
			for _, l := range listings {
				if slices.Contains(l.refs.stock, current+stockListingSep+ref.Name) {
					return takenManifestError(l.from, current, taken[current])
				}
			}
		}
	}
	return nil
}

// siteRegistryEntry reports whether a registry entry's manifest defaults were
// written by the site. A layered registry is one merged document, so the
// entry is compared with the embedded registry's: defaults the embedded
// entry does not carry came from the site.
func siteRegistryEntry(config *ComponentConfig) bool {
	stock, err := GetComponentRegistryFor(defaultEmbeddedProvider)
	if err != nil {
		return true
	}
	embedded := stock.Get(config.Name)
	return embedded == nil || !slices.Equal(embedded.ManifestFiles, config.ManifestFiles)
}

// takenManifestError is the error for a listing of a stock manifest whose
// path the site took.
func takenManifestError(stock, current, site string) error {
	return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, fmt.Sprintf(
		"%s lists the stock manifest %s, and %s lists a file of the data directory at the same path, "+
			"so that file would replace the stock manifest; "+
			"give your own manifest a different file name and update the reference",
		stock, current, site))
}

// RenamedManifestCollision returns an error when the recipe, saved by an
// earlier release, lists a stock manifest by its earlier path while the
// catalog it is bound to took the manifest's current path for a file of its
// own. Read in the current spellings, the recipe would get the site's file
// in place of the stock manifest. A recipe that lists the current path was
// resolved by a release that knows the rename, which checked it then.
func (r *RecipeResult) RenamedManifestCollision(ctx context.Context) error {
	if r == nil || r.provider == nil {
		return nil
	}
	var deployed []ComponentRef
	for _, ref := range r.ComponentRefs {
		if ref.IsEnabled() {
			deployed = append(deployed, ref)
		}
	}
	return takenStockManifest(ctx, r.provider, deployed)
}

// takenStockManifest returns the error for the first of refs that lists a
// stock manifest by its earlier path while the catalog of provider took the
// manifest's current path.
func takenStockManifest(ctx context.Context, provider DataProvider, refs []ComponentRef) error {
	var listed []string
	for _, earlier := range slices.Sorted(maps.Keys(renamedManifests)) {
		if listsManifest(refs, earlier) {
			listed = append(listed, renamedManifests[earlier])
		}
	}
	if _, lists := provider.(interface{ ExternalFiles() []string }); len(listed) == 0 || !lists {
		return nil
	}
	store, err := LoadMetadataStoreFor(ctx, provider)
	if err != nil {
		return err
	}
	taken, err := store.takenManifestPaths()
	if err != nil {
		return err
	}
	for _, current := range listed {
		if site, isTaken := taken[current]; isTaken {
			return takenManifestError("the recipe", current, site)
		}
	}
	return nil
}

// NoteTakenStockManifests records, for a recipe about to be read in the
// current spellings as the source of an identity inheritance, which of its
// components would hand on a stock manifest whose path the catalog of
// provider took. It must run before NormalizeDeprecated, which rewrites the
// paths that tell. Whether a component is enabled is not settled until the
// inheritance is applied, so the finding is kept for TakenStockManifest.
func (r *RecipeResult) NoteTakenStockManifests(ctx context.Context, provider DataProvider) {
	if r == nil || provider == nil {
		return
	}
	for _, ref := range r.ComponentRefs {
		if err := takenStockManifest(ctx, provider, []ComponentRef{ref}); err != nil {
			if r.takenStockManifests == nil {
				r.takenStockManifests = make(map[string]error)
			}
			r.takenStockManifests[ref.Name] = err
		}
	}
}

// TakenStockManifest returns the error NoteTakenStockManifests recorded for
// the component ref names, when ref, a component of the recipe the
// inheritance produced, deploys a renamed manifest: it is enabled and lists
// one. A component the target dropped, disabled, or moved to a deployment
// type that takes no manifest list from the source deploys none.
func (r *RecipeResult) TakenStockManifest(ref ComponentRef) error {
	if r == nil || !ref.IsEnabled() {
		return nil
	}
	for earlier, current := range renamedManifests {
		if listsManifest([]ComponentRef{ref}, earlier) || listsManifest([]ComponentRef{ref}, current) {
			return r.takenStockManifests[ref.Name]
		}
	}
	return nil
}

// listsManifest reports whether any of refs lists file as a manifest. A
// reference is compared as the catalog reads it, so "./x" lists "x".
func listsManifest(refs []ComponentRef, file string) bool {
	lists := func(listed string) bool { return cleanManifestPath(listed) == file }
	for _, ref := range refs {
		if slices.ContainsFunc(ref.ManifestFiles, lists) || slices.ContainsFunc(ref.PreManifestFiles, lists) {
			return true
		}
	}
	return false
}

// cleanManifestPath returns a manifest reference as the catalog providers
// read it: slash-separated and cleaned.
func cleanManifestPath(file string) string {
	return path.Clean(filepath.ToSlash(file))
}

// InCurrentSpellings returns the recipe as AICR writes it now. It is r itself
// when r carries no spelling from an earlier release, and otherwise a copy,
// bound to the same catalog, with those spellings replaced. r is not changed,
// so its digest still identifies the file it was loaded from.
//
// It is for what AICR produces from a saved recipe: a bundle and the answer
// to a query carry only the current spellings.
func (r *RecipeResult) InCurrentSpellings() *RecipeResult {
	if _, deprecated := r.DeprecatedNotice(); !deprecated {
		return r
	}
	current := r.DeepCopy()
	current.provider = r.provider
	current.owner = r.owner
	current.resolvedValues = r.resolvedValues
	current.declaredComponents = r.declaredComponents
	current.NormalizeDeprecated()
	return current
}

// nodewrightCustomizationsComponent is the component whose accelerator
// override selects a tuning profile. An overlay or recipe written against an
// earlier release sets it to the earlier accelerator value.
const nodewrightCustomizationsComponent = "nodewright-customizations"

// tunedAccelerators maps an AICR accelerator value to the name
// nodewright-packages publishes its nvidia-tuned profile under, where the two
// differ.
var tunedAccelerators = map[CriteriaAcceleratorType]string{
	CriteriaAcceleratorVeraRubinNVL72: string(CriteriaAcceleratorVR200),
}

// ResolveTunedAccelerator rewrites, in the resolved values of component, the
// accelerator handed to the nodewright tuning manifests to the profile name
// nvidia-tuned knows. nvidia-tuned builds its profile directory from this
// value and exits when the directory is missing.
//
// It is applied to values on their way out of AICR, to a renderer, a bundle
// or a caller, and not in the embedded manifest, so a manifest a site
// supplies through --data receives the same value. The recipe itself keeps
// the AICR value. Other components and other values are left alone.
func ResolveTunedAccelerator(component string, values map[string]any) {
	if component != nodewrightCustomizationsComponent {
		return
	}
	accelerator, ok := values["accelerator"].(string)
	if !ok {
		return
	}
	// Read the way a criteria value is, so a padded or differently cased
	// value from a values file comes out the same from every interface.
	normalized := CriteriaAcceleratorType(normalizeCriteriaValue(accelerator))
	if tuned, differs := tunedAccelerators[normalized]; differs {
		values["accelerator"] = tuned
		return
	}
	if _, deprecated := DeprecatedAcceleratorNotice(accelerator); deprecated {
		// Already the profile name; hand it out in its plain form.
		values["accelerator"] = string(normalized)
	}
}

// CanonicalTunedAccelerator rewrites, in the resolved values of component, a
// tuning accelerator given in the earlier spelling to the current AICR value.
// A value override such as --set can still carry the earlier spelling, and
// the profile locks compare against what the recipe and its profile declare,
// which ValidateProfileLock reads in the current spelling too.
// ResolveTunedAccelerator then turns the value into the one that is deployed.
//
// declared is the recipe's own reference to the component. It warns unless
// declared holds the earlier spelling itself: a saved recipe is announced
// when it loads, and the value then did not come from an override.
func CanonicalTunedAccelerator(component string, values map[string]any, declared *ComponentRef) {
	notice, rewritten := canonicalTunedAccelerator(component, values)
	if !rewritten {
		return
	}
	if declared != nil {
		if own, ok := declared.Overrides["accelerator"].(string); ok {
			if _, earlier := DeprecatedAcceleratorNotice(own); earlier {
				return
			}
		}
	}
	notice.Subject = nodewrightCustomizationsComponent + " " + notice.Subject
	deprecation.Warn(notice)
}

// canonicalTunedAccelerator is CanonicalTunedAccelerator without the warning.
// It returns the notice for the spelling it replaced.
func canonicalTunedAccelerator(component string, values map[string]any) (deprecation.Notice, bool) {
	if component != nodewrightCustomizationsComponent {
		return deprecation.Notice{}, false
	}
	accelerator, ok := values["accelerator"].(string)
	if !ok {
		return deprecation.Notice{}, false
	}
	notice, deprecated := DeprecatedAcceleratorNotice(accelerator)
	if deprecated {
		values["accelerator"] = string(CriteriaAcceleratorVeraRubinNVL72)
	}
	return notice, deprecated
}

// withCurrentTunedAccelerator returns values with a tuning accelerator given
// in the earlier spelling replaced. It returns values itself when there is
// nothing to replace and a shallow copy otherwise, so a caller's values are
// never changed.
func withCurrentTunedAccelerator(component string, values map[string]any) map[string]any {
	if component != nodewrightCustomizationsComponent {
		return values
	}
	accelerator, ok := values["accelerator"].(string)
	if !ok {
		return values
	}
	if _, deprecated := DeprecatedAcceleratorNotice(accelerator); !deprecated {
		return values
	}
	current := maps.Clone(values)
	current["accelerator"] = string(CriteriaAcceleratorVeraRubinNVL72)
	return current
}

// DeprecatedTunedOverride returns the notice owed when value overrides, keyed
// by component name or override alias as --set and the REST set parameter
// give them, set the tuning accelerator in its earlier spelling. The aliases
// come from the component registry bound to provider, so every key the
// bundler accepts for the component is recognized.
func DeprecatedTunedOverride(overrides map[string]map[string]string, provider DataProvider) (deprecation.Notice, bool) {
	keys := []string{nodewrightCustomizationsComponent}
	if registry, err := GetComponentRegistryFor(provider); err == nil {
		if component := registry.Get(nodewrightCustomizationsComponent); component != nil {
			keys = append(keys, component.ValueOverrideKeys...)
		}
	}
	for _, key := range keys {
		if notice, deprecated := DeprecatedAcceleratorNotice(overrides[key]["accelerator"]); deprecated {
			notice.Subject = nodewrightCustomizationsComponent + " " + notice.Subject + " in a value override"
			return notice, true
		}
	}
	return deprecation.Notice{}, false
}

// benchmarkProfileConstraint is the performance constraint whose value names
// an "accelerator/service" pair.
const benchmarkProfileConstraint = "nccl-benchmark-profile"

// normalizeDeprecatedComponentRefs rewrites the component references of an
// overlay or mixin decoded from source: manifests named by their earlier
// paths, and the tuning accelerator set to the earlier value. It warns once
// per rewritten item. The bundler turns the accelerator back into the profile
// name the tuning package publishes, so the deployed value is unchanged.
func normalizeDeprecatedComponentRefs(refs []ComponentRef, source string) {
	manifests := currentManifestPaths(refs)
	for _, current := range slices.Sorted(maps.Keys(manifests)) {
		deprecation.Warn(overlayNameNotice("manifest path", manifests[current], current, source))
	}
	for i := range refs {
		normalizeTunedAcceleratorOverride(refs[i].Name, refs[i].Overrides, source)
	}
}

// normalizeTunedAcceleratorOverride rewrites the tuning component's
// accelerator override from the earlier value, warning when it does.
func normalizeTunedAcceleratorOverride(component string, overrides map[string]any, source string) {
	if component != nodewrightCustomizationsComponent {
		return
	}
	accelerator, ok := overrides["accelerator"].(string)
	if !ok {
		return
	}
	if notice, deprecated := DeprecatedAcceleratorNotice(accelerator); deprecated {
		overrides["accelerator"] = string(CriteriaAcceleratorVeraRubinNVL72)
		notice.Subject = nodewrightCustomizationsComponent + " " + notice.Subject + " in " + source
		deprecation.Warn(notice)
	}
}

// normalizeBenchmarkProfiles rewrites an "accelerator/service" benchmark
// profile that names the earlier accelerator value, warning when it does.
func normalizeBenchmarkProfiles(constraints []Constraint, source string) {
	for i := range constraints {
		if constraints[i].Name != benchmarkProfileConstraint {
			continue
		}
		current, rewritten := currentBenchmarkProfile(constraints[i].Value)
		if !rewritten {
			continue
		}
		deprecation.Warn(overlayNameNotice(benchmarkProfileConstraint, constraints[i].Value, current, source))
		constraints[i].Value = current
	}
}

// normalizeDeprecatedOverlay rewrites an overlay decoded from source to the
// current accelerator value and overlay names, warning once per rewritten
// field. It runs before the overlay joins a store, so matching, inheritance,
// and the criteria registry only ever see the current spellings. It reports
// whether it rewrote metadata.name, which is the key the overlay is stored
// under.
func normalizeDeprecatedOverlay(md *RecipeMetadata, source string) bool {
	if md == nil {
		return false
	}
	if notice, deprecated := md.Spec.Criteria.NormalizeDeprecated(); deprecated {
		notice.Subject += " in " + source
		deprecation.Warn(notice)
	}
	normalizeDeprecatedComponentRefs(md.Spec.ComponentRefs, source)
	if md.Spec.Profile != nil {
		for _, name := range slices.Sorted(maps.Keys(md.Spec.Profile.Values)) {
			for _, ref := range md.Spec.Profile.Values[name].ComponentRefs {
				normalizeTunedAcceleratorOverride(ref.Name, ref.Overrides, source)
			}
		}
	}
	if validation := md.Spec.Validation; validation != nil {
		for _, phase := range []*ValidationPhase{validation.Readiness, validation.Deployment, validation.Performance, validation.Conformance} {
			if phase != nil {
				normalizeBenchmarkProfiles(phase.Constraints, source)
			}
		}
	}
	current, nameRewritten := CurrentRecipeName(md.Metadata.Name)
	if nameRewritten {
		deprecation.Warn(overlayNameNotice("metadata.name", md.Metadata.Name, current, source))
		md.Metadata.Name = current
	}
	if current, renamed := CurrentRecipeName(md.Spec.Base); renamed {
		deprecation.Warn(overlayNameNotice("spec.base", md.Spec.Base, current, source))
		md.Spec.Base = current
	}
	return nameRewritten
}

func overlayNameNotice(field, earlier, current, source string) deprecation.Notice {
	return deprecation.Notice{
		Subject:     fmt.Sprintf("%s %q in %s", field, earlier, source),
		Replacement: fmt.Sprintf("%q", current),
		RemovedIn:   legacyAcceleratorRemovedIn,
		Anchor:      legacyAcceleratorAnchor,
	}
}
