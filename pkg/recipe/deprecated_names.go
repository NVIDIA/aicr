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
	if _, deprecated := current.NormalizeDeprecated(); !deprecated {
		return criteria
	}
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

// recordedSpellings is what loading a recipe rewrote: the accelerator value
// the file held, and the earlier overlay names and manifest paths keyed by
// the current ones that replaced them. It is never modified once attached to
// a recipe, so copies of the recipe share it.
type recordedSpellings struct {
	accelerator CriteriaAcceleratorType
	names       map[string]string
}

// NormalizeDeprecated rewrites a recipe written by an earlier release to the
// current criteria values, overlay names and manifest paths. It returns one
// notice when it rewrote anything: the one for the criteria value when that
// was rewritten, otherwise one naming an earlier spelling it found, so a
// recipe migrated only in part is still announced.
//
// The spellings the recipe was recorded with stay available through
// AsRecorded.
func (r *RecipeResult) NormalizeDeprecated() (deprecation.Notice, bool) {
	if r == nil {
		return deprecation.Notice{}, false
	}
	names := currentManifestPaths(r.ComponentRefs)
	rename := func(name string) string {
		current, renamed := CurrentRecipeName(name)
		if renamed {
			if names == nil {
				names = make(map[string]string)
			}
			names[current] = name
		}
		return current
	}
	for i, name := range r.Metadata.AppliedOverlays {
		r.Metadata.AppliedOverlays[i] = rename(name)
	}
	for i := range r.Metadata.ExcludedOverlays {
		r.Metadata.ExcludedOverlays[i].Name = rename(r.Metadata.ExcludedOverlays[i].Name)
	}
	for i := range r.Metadata.ConstraintWarnings {
		r.Metadata.ConstraintWarnings[i].Overlay = rename(r.Metadata.ConstraintWarnings[i].Overlay)
	}

	recorded := recordedSpellings{names: names}
	if r.Criteria != nil {
		recorded.accelerator = r.Criteria.Accelerator
	}
	notice, deprecated := r.Criteria.NormalizeDeprecated()
	if !deprecated {
		recorded.accelerator = ""
		if len(names) == 0 {
			return deprecation.Notice{}, false
		}
		current := slices.Min(slices.Collect(maps.Keys(names)))
		notice = deprecation.Notice{
			Subject:     fmt.Sprintf("%q in a recipe", names[current]),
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
// Only the rewritten spellings are restored. Everything else, including a
// change made to the recipe after it was loaded, is as it stands in r. It
// returns r itself when loading rewrote nothing.
func (r *RecipeResult) AsRecorded() *RecipeResult {
	if r == nil || r.recorded == nil {
		return r
	}
	rec := r.recorded
	earlier := func(name string) string {
		if recordedName, rewritten := rec.names[name]; rewritten {
			return recordedName
		}
		return name
	}
	out := r.DeepCopy()
	out.recorded = nil
	if rec.accelerator != "" && out.Criteria != nil && out.Criteria.Accelerator == CriteriaAcceleratorVeraRubinNVL72 {
		out.Criteria.Accelerator = rec.accelerator
	}
	for i, name := range out.Metadata.AppliedOverlays {
		out.Metadata.AppliedOverlays[i] = earlier(name)
	}
	for i := range out.Metadata.ExcludedOverlays {
		out.Metadata.ExcludedOverlays[i].Name = earlier(out.Metadata.ExcludedOverlays[i].Name)
	}
	for i := range out.Metadata.ConstraintWarnings {
		out.Metadata.ConstraintWarnings[i].Overlay = earlier(out.Metadata.ConstraintWarnings[i].Overlay)
	}
	for i := range out.ComponentRefs {
		for j, file := range out.ComponentRefs[i].ManifestFiles {
			out.ComponentRefs[i].ManifestFiles[j] = earlier(file)
		}
		for j, file := range out.ComponentRefs[i].PreManifestFiles {
			out.ComponentRefs[i].PreManifestFiles[j] = earlier(file)
		}
	}
	return out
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
	manifests := currentManifestPaths(md.Spec.ComponentRefs)
	for _, current := range slices.Sorted(maps.Keys(manifests)) {
		deprecation.Warn(overlayNameNotice("manifest path", manifests[current], current, source))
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
