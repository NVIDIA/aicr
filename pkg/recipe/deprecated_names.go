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
			if current, renamed := renamedManifests[file]; renamed {
				files[j] = current
				if rewritten == nil {
					rewritten = make(map[string]string)
				}
				rewritten[current] = file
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
// path replaced by its current one, except the earlier paths in keep. The
// input is not modified.
func CurrentManifestPaths(files []string, keep map[string]bool) []string {
	if files == nil {
		return nil
	}
	out := make([]string, len(files))
	for i, file := range files {
		out[i] = file
		if current, renamed := renamedManifests[file]; renamed && !keep[file] {
			out[i] = current
		}
	}
	return out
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
				if current, renamed := renamedManifests[file]; renamed {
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
			named[file] = true
		}
		for _, file := range ref.PreManifestFiles {
			named[file] = true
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

// siteManifestAtRenamedPath returns an error when a site overlay adds a file
// of its own at the path a stock manifest was renamed to.
//
// Before the rename the stock manifest and such a file had two paths, and an
// overlay that listed the site's file on top of the stock overlay it extends
// got both. They now share a path: the site's file replaces the stock one,
// and the two references merge into one. The sign of it is an external
// overlay that lists a renamed manifest's current path, which an overlay it
// extends already lists, while the external directory supplies the file. A
// site that means to replace the stock manifest has no need to list it again.
func (s *MetadataStore) siteManifestAtRenamedPath(provider DataProvider, overlayPaths map[string]string) error {
	lister, ok := provider.(interface{ ExternalFiles() []string })
	if !ok {
		return nil
	}
	external := lister.ExternalFiles()
	for _, earlier := range slices.Sorted(maps.Keys(renamedManifests)) {
		current := renamedManifests[earlier]
		if !slices.Contains(external, current) {
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(s.Overlays)) {
			overlay := s.Overlays[name]
			if s.OverlaySources[name] != CatalogSourceExternal || !listsManifest(overlay.Spec.ComponentRefs, current) {
				continue
			}
			ancestor := overlay.Spec.Base
			for range len(s.Overlays) {
				extended, found := s.Overlays[ancestor]
				if !found {
					break
				}
				if listsManifest(extended.Spec.ComponentRefs, current) {
					return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, fmt.Sprintf(
						"%s lists %s, which %s, an overlay it extends, already lists, and the data directory "+
							"supplies that file, so it replaces the stock manifest and is not added to it; "+
							"give your own manifest a different file name and update the reference, "+
							"or drop the reference to replace the stock manifest",
						overlayPaths[name], current, ancestor))
				}
				ancestor = extended.Spec.Base
			}
		}
	}
	return nil
}

// listsManifest reports whether any of refs lists file as a manifest.
func listsManifest(refs []ComponentRef, file string) bool {
	for _, ref := range refs {
		if slices.Contains(ref.ManifestFiles, file) || slices.Contains(ref.PreManifestFiles, file) {
			return true
		}
	}
	return false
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
