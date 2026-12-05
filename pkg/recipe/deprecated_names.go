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
)

// Overlay and recipe names lead with the accelerator value, so the rename of
// that value renamed every name built from it. The two functions below are
// the only translation between the spellings: CurrentRecipeName for names
// read from input written against an earlier release, EarlierRecipeName for
// records keyed before the rename that are not rewritten (signed evidence).

// CurrentRecipeName returns the current spelling of an overlay or recipe name
// and reports whether name used the earlier one.
func CurrentRecipeName(name string) (string, bool) {
	return swapNamePrefix(name, string(CriteriaAcceleratorVR200), string(CriteriaAcceleratorVeraRubinNVL72))
}

// EarlierRecipeName returns the spelling an overlay or recipe name had before
// the accelerator rename and reports whether name has one.
func EarlierRecipeName(name string) (string, bool) {
	return swapNamePrefix(name, string(CriteriaAcceleratorVeraRubinNVL72), string(CriteriaAcceleratorVR200))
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

// renamedCatalogFile returns the current path of a catalog file that is asked
// for by the path it had before it was renamed. Providers fall back to it
// when the earlier path is not there, so a reference that reaches a provider
// without having been rewritten (a mixin, an adopted recipe) still resolves.
func renamedCatalogFile(catalogPath string) (string, bool) {
	current, renamed := renamedManifests[path.Clean(filepath.ToSlash(catalogPath))]
	return current, renamed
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

// rewrittenName is one name loading rewrote: where it sits in its list, what
// it became, and what the file held.
type rewrittenName struct {
	index            int
	current, earlier string
}

// recordedManifests are the manifest references of one component that loading
// rewrote.
type recordedManifests struct {
	files, pre []rewrittenName
}

// recordedSpellings is what loading a recipe rewrote. Each name is recorded
// by its position, not by its value, because a file migrated only in part can
// hold one name in both spellings, even twice in one list, and restoring by
// value would also rewrite the occurrence that was current all along. It is
// never modified once attached to a recipe, so copies of the recipe share it.
type recordedSpellings struct {
	accelerator CriteriaAcceleratorType
	applied     []rewrittenName
	excluded    []rewrittenName
	warnings    []rewrittenName
	// manifests is keyed by component name.
	manifests map[string]recordedManifests
	// tunedAccelerator is set when the tuning component's accelerator
	// override held the earlier value.
	tunedAccelerator bool
}

// anyEarlier returns one rewritten spelling and its replacement, chosen in a
// fixed order so the notice that names it is stable.
func (rec *recordedSpellings) anyEarlier() (earlier, current string, found bool) {
	lists := make([][]rewrittenName, 0, 3+2*len(rec.manifests))
	lists = append(lists, rec.applied, rec.excluded, rec.warnings)
	for _, component := range slices.Sorted(maps.Keys(rec.manifests)) {
		lists = append(lists, rec.manifests[component].files, rec.manifests[component].pre)
	}
	for _, list := range lists {
		if len(list) > 0 {
			return list[0].earlier, list[0].current, true
		}
	}
	if rec.tunedAccelerator {
		return nodewrightCustomizationsComponent + " accelerator " + string(CriteriaAcceleratorVR200),
			string(CriteriaAcceleratorVeraRubinNVL72), true
	}
	return "", "", false
}

// rewriteNames rewrites, in place, each name for which current reports a
// replacement, and returns what it rewrote.
func rewriteNames(names []string, current func(string) (string, bool)) []rewrittenName {
	var rewritten []rewrittenName
	for i, name := range names {
		if replacement, renamed := current(name); renamed {
			names[i] = replacement
			rewritten = append(rewritten, rewrittenName{index: i, current: replacement, earlier: name})
		}
	}
	return rewritten
}

// restoreNames puts back the recorded spellings. An entry that no longer
// holds the name loading gave it was changed afterwards and is left as it is.
func restoreNames(names []string, rewritten []rewrittenName) {
	for _, r := range rewritten {
		if r.index < len(names) && names[r.index] == r.current {
			names[r.index] = r.earlier
		}
	}
}

func currentManifestPath(file string) (string, bool) {
	current, renamed := renamedManifests[file]
	return current, renamed
}

// tunedAcceleratorOverride returns the overrides of the tuning component that
// set its accelerator to want, or nil.
func tunedAcceleratorOverride(ref *ComponentRef, want CriteriaAcceleratorType) map[string]any {
	if ref.Name != nodewrightCustomizationsComponent {
		return nil
	}
	if accelerator, ok := ref.Overrides["accelerator"].(string); ok && normalizeCriteriaValue(accelerator) == string(want) {
		return ref.Overrides
	}
	return nil
}

// NormalizeDeprecated rewrites a recipe written by an earlier release to the
// current criteria values, overlay names, manifest paths and tuning
// accelerator. It returns one notice when it rewrote anything: the one for
// the criteria value when that was rewritten, otherwise one naming an earlier
// spelling it found, so a recipe migrated only in part is still announced.
//
// The spellings the recipe was recorded with stay available through
// AsRecorded.
func (r *RecipeResult) NormalizeDeprecated() (deprecation.Notice, bool) {
	if r == nil {
		return deprecation.Notice{}, false
	}
	var recorded recordedSpellings
	recorded.applied = rewriteNames(r.Metadata.AppliedOverlays, CurrentRecipeName)
	for i := range r.Metadata.ExcludedOverlays {
		name := r.Metadata.ExcludedOverlays[i].Name
		if current, renamed := CurrentRecipeName(name); renamed {
			r.Metadata.ExcludedOverlays[i].Name = current
			recorded.excluded = append(recorded.excluded, rewrittenName{index: i, current: current, earlier: name})
		}
	}
	for i := range r.Metadata.ConstraintWarnings {
		name := r.Metadata.ConstraintWarnings[i].Overlay
		if current, renamed := CurrentRecipeName(name); renamed {
			r.Metadata.ConstraintWarnings[i].Overlay = current
			recorded.warnings = append(recorded.warnings, rewrittenName{index: i, current: current, earlier: name})
		}
	}
	for i := range r.ComponentRefs {
		ref := &r.ComponentRefs[i]
		manifests := recordedManifests{
			files: rewriteNames(ref.ManifestFiles, currentManifestPath),
			pre:   rewriteNames(ref.PreManifestFiles, currentManifestPath),
		}
		if len(manifests.files) > 0 || len(manifests.pre) > 0 {
			if recorded.manifests == nil {
				recorded.manifests = make(map[string]recordedManifests)
			}
			recorded.manifests[ref.Name] = manifests
		}
		if overrides := tunedAcceleratorOverride(ref, CriteriaAcceleratorVR200); overrides != nil {
			overrides["accelerator"] = string(CriteriaAcceleratorVeraRubinNVL72)
			recorded.tunedAccelerator = true
		}
	}

	if r.Criteria != nil {
		recorded.accelerator = r.Criteria.Accelerator
	}
	notice, deprecated := r.Criteria.NormalizeDeprecated()
	if !deprecated {
		recorded.accelerator = ""
		earlier, current, found := recorded.anyEarlier()
		if !found {
			return deprecation.Notice{}, false
		}
		notice = deprecation.Notice{
			Subject:     fmt.Sprintf("%q in a recipe", earlier),
			Replacement: fmt.Sprintf("%q", current),
			RemovedIn:   legacyAcceleratorRemovedIn,
			Anchor:      legacyAcceleratorAnchor,
		}
	}
	r.recorded = &recorded
	return notice, true
}

// AsRecorded returns the recipe with the spellings the file it was loaded
// from recorded. Loading rewrites deprecated values so the recipe behaves
// like one resolved today, but a caller that identifies the recipe by its
// content, such as a digest or an attestation compared with signed evidence,
// needs the spellings the file holds.
//
// Only the rewritten spellings are restored, each at the position it was
// rewritten. Everything else, including a change made to the recipe after it
// was loaded, is as it stands in r. It returns r itself when loading rewrote
// nothing.
func (r *RecipeResult) AsRecorded() *RecipeResult {
	if r == nil || r.recorded == nil {
		return r
	}
	rec := r.recorded
	out := r.DeepCopy()
	out.recorded = nil
	if rec.accelerator != "" && out.Criteria != nil && out.Criteria.Accelerator == CriteriaAcceleratorVeraRubinNVL72 {
		out.Criteria.Accelerator = rec.accelerator
	}
	restoreNames(out.Metadata.AppliedOverlays, rec.applied)
	for _, r := range rec.excluded {
		if r.index < len(out.Metadata.ExcludedOverlays) && out.Metadata.ExcludedOverlays[r.index].Name == r.current {
			out.Metadata.ExcludedOverlays[r.index].Name = r.earlier
		}
	}
	for _, r := range rec.warnings {
		if r.index < len(out.Metadata.ConstraintWarnings) && out.Metadata.ConstraintWarnings[r.index].Overlay == r.current {
			out.Metadata.ConstraintWarnings[r.index].Overlay = r.earlier
		}
	}
	for i := range out.ComponentRefs {
		ref := &out.ComponentRefs[i]
		if manifests, rewritten := rec.manifests[ref.Name]; rewritten {
			restoreNames(ref.ManifestFiles, manifests.files)
			restoreNames(ref.PreManifestFiles, manifests.pre)
		}
		if rec.tunedAccelerator {
			if overrides := tunedAcceleratorOverride(ref, CriteriaAcceleratorVeraRubinNVL72); overrides != nil {
				overrides["accelerator"] = string(CriteriaAcceleratorVR200)
			}
		}
	}
	return out
}

// nodewrightCustomizationsComponent is the component whose accelerator
// override selects a tuning profile. An overlay or recipe written against an
// earlier release sets it to the earlier accelerator value.
const nodewrightCustomizationsComponent = "nodewright-customizations"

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
		accelerator, service, paired := strings.Cut(constraints[i].Value, "/")
		if !paired {
			continue
		}
		if notice, deprecated := DeprecatedAcceleratorNotice(accelerator); deprecated {
			constraints[i].Value = string(CriteriaAcceleratorVeraRubinNVL72) + "/" + service
			notice.Subject = benchmarkProfileConstraint + " " + notice.Subject + " in " + source
			deprecation.Warn(notice)
		}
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
