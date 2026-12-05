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
	"path"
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

// currentManifestPaths rewrites, in place, the manifest references a recipe
// or overlay written against an earlier release makes by their earlier paths.
// It returns the first earlier path it rewrote, or "" when there was none.
func currentManifestPaths(refs []ComponentRef) string {
	first := ""
	for i := range refs {
		for j, file := range refs[i].ManifestFiles {
			if current, renamed := renamedManifests[file]; renamed {
				refs[i].ManifestFiles[j] = current
				if first == "" {
					first = file
				}
			}
		}
	}
	return first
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

// NormalizeDeprecated rewrites a recipe written by an earlier release to the
// current criteria values, overlay names and manifest paths. It returns one
// notice when it rewrote anything: the one for the criteria value when that
// was rewritten, otherwise one naming the first earlier spelling it found, so
// a recipe migrated only in part is still announced.
//
// The recipe as it was recorded stays available through AsRecorded.
func (r *RecipeResult) NormalizeDeprecated() (deprecation.Notice, bool) {
	if r == nil {
		return deprecation.Notice{}, false
	}
	recorded := r.DeepCopy()

	earlier := ""
	note := func(spelling string) {
		if earlier == "" {
			earlier = spelling
		}
	}
	for i, name := range r.Metadata.AppliedOverlays {
		if current, renamed := CurrentRecipeName(name); renamed {
			r.Metadata.AppliedOverlays[i] = current
			note(name)
		}
	}
	for i := range r.Metadata.ExcludedOverlays {
		name := r.Metadata.ExcludedOverlays[i].Name
		if current, renamed := CurrentRecipeName(name); renamed {
			r.Metadata.ExcludedOverlays[i].Name = current
			note(name)
		}
	}
	if file := currentManifestPaths(r.ComponentRefs); file != "" {
		note(file)
	}

	notice, deprecated := r.Criteria.NormalizeDeprecated()
	if !deprecated && earlier == "" {
		return deprecation.Notice{}, false
	}
	r.recorded = recorded
	if !deprecated {
		notice = deprecation.Notice{
			Subject:     fmt.Sprintf("%q in a recipe", earlier),
			Replacement: fmt.Sprintf("the %q spelling", string(CriteriaAcceleratorVeraRubinNVL72)),
			RemovedIn:   legacyAcceleratorRemovedIn,
			Anchor:      legacyAcceleratorAnchor,
		}
	}
	return notice, true
}

// AsRecorded returns the recipe as the file it was loaded from recorded it.
// Loading rewrites deprecated values so the recipe behaves like one resolved
// today, but a caller that identifies the recipe by its content, such as a
// digest or an attestation compared with signed evidence, needs the values
// the file holds. It returns r itself when loading rewrote nothing.
func (r *RecipeResult) AsRecorded() *RecipeResult {
	if r != nil && r.recorded != nil {
		return r.recorded
	}
	return r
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
	currentManifestPaths(md.Spec.ComponentRefs)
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
