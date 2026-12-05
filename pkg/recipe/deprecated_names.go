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

// recordedNames holds, for one list of names, what loading rewrote. It maps a
// current name to one entry per occurrence of that name in the list, in list
// order: the earlier spelling the file held, or "" for an occurrence that was
// already current.
//
// Recording by occurrence, and neither by value nor by position, is what lets
// a recipe be restored exactly. A file migrated only in part can hold one
// name in both spellings, even twice in one list, so restoring by value would
// rewrite an occurrence that was current all along. A caller can insert or
// reorder entries after loading, so restoring by position would miss the
// entry that moved.
type recordedNames map[string][]string

// rewriteNames rewrites, in place, each name for which current reports a
// replacement, and returns what it rewrote, or nil when it rewrote nothing.
func rewriteNames(names []string, current func(string) (string, bool)) recordedNames {
	occurrences := make(recordedNames)
	rewrote := make(map[string]bool)
	for i, name := range names {
		replacement, renamed := current(name)
		if !renamed {
			occurrences[name] = append(occurrences[name], "")
			continue
		}
		names[i] = replacement
		occurrences[replacement] = append(occurrences[replacement], name)
		rewrote[replacement] = true
	}
	for name := range occurrences {
		if !rewrote[name] {
			delete(occurrences, name)
		}
	}
	if len(occurrences) == 0 {
		return nil
	}
	return occurrences
}

// restore puts the recorded spellings back into names. The k-th occurrence of
// a name gets what the k-th occurrence held when the list was loaded; an
// occurrence beyond those recorded was added afterwards and is left alone.
func (rec recordedNames) restore(names []string) {
	if len(rec) == 0 {
		return
	}
	seen := make(map[string]int, len(rec))
	for i, name := range names {
		occurrences, recorded := rec[name]
		if !recorded {
			continue
		}
		k := seen[name]
		seen[name]++
		if k < len(occurrences) && occurrences[k] != "" {
			names[i] = occurrences[k]
		}
	}
}

// first returns one rewritten spelling and its replacement, chosen in a fixed
// order.
func (rec recordedNames) first() (earlier, current string, found bool) {
	for _, name := range slices.Sorted(maps.Keys(rec)) {
		for _, recordedName := range rec[name] {
			if recordedName != "" {
				return recordedName, name, true
			}
		}
	}
	return "", "", false
}

// recordedManifests are the manifest references of one component that loading
// rewrote.
type recordedManifests struct {
	files, pre recordedNames
}

// recordedSpellings is what loading a recipe rewrote. It is never modified
// once attached to a recipe, so copies of the recipe share it.
type recordedSpellings struct {
	accelerator CriteriaAcceleratorType
	applied     recordedNames
	excluded    recordedNames
	warnings    recordedNames
	// manifests is keyed by component name.
	manifests map[string]recordedManifests
	// tunedAccelerator is the tuning component's accelerator override as
	// the file held it, kept verbatim because the file may pad or case it;
	// tunedSet reports that it was rewritten.
	tunedAccelerator string
	tunedSet         bool
	// benchmarks holds, per validation phase, the benchmark profile values
	// as the file held them, one per occurrence.
	benchmarks map[string]recordedNames
}

// keeping returns rec with every place it did not rewrite taken from prior,
// the record of an earlier pass over the same recipe. A recipe can be
// normalized more than once: a caller that loads it, sets its accelerator
// again and adopts it. The second pass finds the names already current, and
// must not lose what the first pass recorded about them.
func (rec *recordedSpellings) keeping(prior *recordedSpellings) *recordedSpellings {
	if prior == nil {
		return rec
	}
	merged := *rec
	if merged.accelerator == "" {
		merged.accelerator = prior.accelerator
	}
	merged.applied = merged.applied.over(prior.applied)
	merged.excluded = merged.excluded.over(prior.excluded)
	merged.warnings = merged.warnings.over(prior.warnings)
	if !merged.tunedSet {
		merged.tunedAccelerator, merged.tunedSet = prior.tunedAccelerator, prior.tunedSet
	}
	if len(prior.manifests) > 0 {
		manifests := maps.Clone(prior.manifests)
		for component, now := range merged.manifests {
			earlier := manifests[component]
			manifests[component] = recordedManifests{
				files: now.files.over(earlier.files),
				pre:   now.pre.over(earlier.pre),
			}
		}
		merged.manifests = manifests
	}
	if len(prior.benchmarks) > 0 {
		benchmarks := maps.Clone(prior.benchmarks)
		for phase, now := range merged.benchmarks {
			benchmarks[phase] = now.over(benchmarks[phase])
		}
		merged.benchmarks = benchmarks
	}
	return &merged
}

// over returns the names recorded by a later pass laid over those of an
// earlier one. A name the later pass rewrote takes its record; every other
// name keeps the record it had.
func (rec recordedNames) over(prior recordedNames) recordedNames {
	if len(prior) == 0 {
		return rec
	}
	merged := maps.Clone(prior)
	maps.Copy(merged, rec)
	return merged
}

// anyEarlier returns one rewritten spelling and its replacement, chosen in a
// fixed order so the notice that names it is stable.
func (rec *recordedSpellings) anyEarlier() (earlier, current string, found bool) {
	lists := make([]recordedNames, 0, 3+2*len(rec.manifests)+len(rec.benchmarks))
	lists = append(lists, rec.applied, rec.excluded, rec.warnings)
	for _, component := range slices.Sorted(maps.Keys(rec.manifests)) {
		lists = append(lists, rec.manifests[component].files, rec.manifests[component].pre)
	}
	for _, phase := range slices.Sorted(maps.Keys(rec.benchmarks)) {
		lists = append(lists, rec.benchmarks[phase])
	}
	for _, list := range lists {
		if earlier, current, found = list.first(); found {
			// A constraint warning is keyed by overlay and constraint.
			current, _, _ = strings.Cut(current, warningKeySeparator)
			return earlier, current, true
		}
	}
	if rec.tunedSet {
		return nodewrightCustomizationsComponent + " accelerator " + string(CriteriaAcceleratorVR200),
			string(CriteriaAcceleratorVeraRubinNVL72), true
	}
	return "", "", false
}

func currentManifestPath(file string) (string, bool) {
	current, renamed := renamedManifests[file]
	return current, renamed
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

// validationPhases returns the phases of a validation config by name.
func validationPhases(validation *ValidationConfig) map[string]*ValidationPhase {
	if validation == nil {
		return nil
	}
	return map[string]*ValidationPhase{
		"readiness":   validation.Readiness,
		"deployment":  validation.Deployment,
		"performance": validation.Performance,
		"conformance": validation.Conformance,
	}
}

// benchmarkProfileValues returns pointers to the values of the benchmark
// profile constraints of a phase, in order.
func benchmarkProfileValues(phase *ValidationPhase) []*string {
	if phase == nil {
		return nil
	}
	var values []*string
	for i := range phase.Constraints {
		if phase.Constraints[i].Name == benchmarkProfileConstraint {
			values = append(values, &phase.Constraints[i].Value)
		}
	}
	return values
}

// tunedAcceleratorOverride returns the overrides of the tuning component when
// they set its accelerator to want, compared the way criteria values are.
func tunedAcceleratorOverride(ref *ComponentRef, want CriteriaAcceleratorType) map[string]any {
	if ref.Name != nodewrightCustomizationsComponent {
		return nil
	}
	if accelerator, ok := ref.Overrides["accelerator"].(string); ok && normalizeCriteriaValue(accelerator) == string(want) {
		return ref.Overrides
	}
	return nil
}

// names views a list of structs as a list of the names they carry, so the
// same rewrite and restore serve plain name lists and struct lists alike.
func namesOf[T any](items []T, name func(*T) *string) []string {
	out := make([]string, len(items))
	for i := range items {
		out[i] = *name(&items[i])
	}
	return out
}

func setNames[T any](items []T, name func(*T) *string, names []string) {
	for i := range items {
		*name(&items[i]) = names[i]
	}
}

func excludedOverlayName(e *ExcludedOverlay) *string { return &e.Name }

// warningKeySeparator joins the parts of the key a constraint warning is
// recorded under.
const warningKeySeparator = "\x00"

// warningKey identifies a constraint warning by the overlay it is about, in
// its current spelling, the constraint that failed and the value it
// expected. Two warnings for one overlay differ in at least one of the last
// two, so a caller that reorders or removes warnings after loading still
// gets each remaining one back as the file held it.
func warningKey(overlay string, warning *ConstraintWarning) string {
	return overlay + warningKeySeparator + warning.Constraint + warningKeySeparator + warning.Expected
}

// rewriteWarnings rewrites, in place, the overlay name of each constraint
// warning that uses an earlier spelling, and returns what it rewrote keyed by
// warningKey.
func rewriteWarnings(warnings []ConstraintWarning) recordedNames {
	occurrences := make(recordedNames)
	rewrote := make(map[string]bool)
	for i := range warnings {
		current, renamed := CurrentRecipeName(warnings[i].Overlay)
		key := warningKey(current, &warnings[i])
		if !renamed {
			occurrences[key] = append(occurrences[key], "")
			continue
		}
		occurrences[key] = append(occurrences[key], warnings[i].Overlay)
		rewrote[key] = true
		warnings[i].Overlay = current
	}
	for key := range occurrences {
		if !rewrote[key] {
			delete(occurrences, key)
		}
	}
	if len(occurrences) == 0 {
		return nil
	}
	return occurrences
}

// restoreWarnings puts the recorded overlay names back into warnings.
func restoreWarnings(warnings []ConstraintWarning, rec recordedNames) {
	if len(rec) == 0 {
		return
	}
	seen := make(map[string]int, len(rec))
	for i := range warnings {
		key := warningKey(warnings[i].Overlay, &warnings[i])
		occurrences, recorded := rec[key]
		if !recorded {
			continue
		}
		k := seen[key]
		seen[key]++
		if k < len(occurrences) && occurrences[k] != "" {
			warnings[i].Overlay = occurrences[k]
		}
	}
}

// NormalizeDeprecated rewrites a recipe written by an earlier release to the
// current criteria values, overlay names, manifest paths, tuning accelerator
// and benchmark profile. It returns one notice when it rewrote anything: the
// one for the criteria value when that was rewritten, otherwise one naming an
// earlier spelling it found, so a recipe migrated only in part is still
// announced.
//
// The spellings the recipe was recorded with stay available through
// AsRecorded.
func (r *RecipeResult) NormalizeDeprecated() (deprecation.Notice, bool) {
	if r == nil {
		return deprecation.Notice{}, false
	}
	var recorded recordedSpellings
	recorded.applied = rewriteNames(r.Metadata.AppliedOverlays, CurrentRecipeName)

	excluded := namesOf(r.Metadata.ExcludedOverlays, excludedOverlayName)
	recorded.excluded = rewriteNames(excluded, CurrentRecipeName)
	setNames(r.Metadata.ExcludedOverlays, excludedOverlayName, excluded)

	recorded.warnings = rewriteWarnings(r.Metadata.ConstraintWarnings)

	for i := range r.ComponentRefs {
		ref := &r.ComponentRefs[i]
		manifests := recordedManifests{
			files: rewriteNames(ref.ManifestFiles, currentManifestPath),
			pre:   rewriteNames(ref.PreManifestFiles, currentManifestPath),
		}
		if manifests.files != nil || manifests.pre != nil {
			if recorded.manifests == nil {
				recorded.manifests = make(map[string]recordedManifests)
			}
			recorded.manifests[ref.Name] = manifests
		}
		if overrides := tunedAcceleratorOverride(ref, CriteriaAcceleratorVR200); overrides != nil && !recorded.tunedSet {
			recorded.tunedAccelerator, _ = overrides["accelerator"].(string)
			recorded.tunedSet = true
			overrides["accelerator"] = string(CriteriaAcceleratorVeraRubinNVL72)
		}
	}

	for name, phase := range validationPhases(r.Validation) {
		pointers := benchmarkProfileValues(phase)
		values := make([]string, len(pointers))
		for i, pointer := range pointers {
			values[i] = *pointer
		}
		if rewritten := rewriteNames(values, currentBenchmarkProfile); rewritten != nil {
			for i, pointer := range pointers {
				*pointer = values[i]
			}
			if recorded.benchmarks == nil {
				recorded.benchmarks = make(map[string]recordedNames)
			}
			recorded.benchmarks[name] = rewritten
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
	r.recorded = recorded.keeping(r.recorded)
	return notice, true
}

// AsRecorded returns the recipe with the spellings the file it was loaded
// from recorded. Loading rewrites deprecated values so the recipe behaves
// like one resolved today, but a caller that identifies the recipe by its
// content, such as a digest or an attestation compared with signed evidence,
// needs the spellings the file holds.
//
// Only the rewritten spellings are restored, each to the occurrence that held
// it. Everything else, including a change made to the recipe after it was
// loaded, is as it stands in r. It returns r itself when loading rewrote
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
	rec.applied.restore(out.Metadata.AppliedOverlays)

	excluded := namesOf(out.Metadata.ExcludedOverlays, excludedOverlayName)
	rec.excluded.restore(excluded)
	setNames(out.Metadata.ExcludedOverlays, excludedOverlayName, excluded)

	restoreWarnings(out.Metadata.ConstraintWarnings, rec.warnings)

	tunedRestored := false
	for i := range out.ComponentRefs {
		ref := &out.ComponentRefs[i]
		if manifests, rewritten := rec.manifests[ref.Name]; rewritten {
			manifests.files.restore(ref.ManifestFiles)
			manifests.pre.restore(ref.PreManifestFiles)
		}
		// Restore only the exact string loading wrote. A value a caller
		// set afterwards, even one that reads as the same accelerator, is
		// an edit and stays.
		if rec.tunedSet && !tunedRestored && ref.Name == nodewrightCustomizationsComponent &&
			ref.Overrides["accelerator"] == string(CriteriaAcceleratorVeraRubinNVL72) {

			ref.Overrides["accelerator"] = rec.tunedAccelerator
			tunedRestored = true
		}
	}
	for name, phase := range validationPhases(out.Validation) {
		rewritten, ok := rec.benchmarks[name]
		if !ok {
			continue
		}
		pointers := benchmarkProfileValues(phase)
		values := make([]string, len(pointers))
		for i, pointer := range pointers {
			values[i] = *pointer
		}
		rewritten.restore(values)
		for i, pointer := range pointers {
			*pointer = values[i]
		}
	}
	return out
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
// which is the current value. ResolveTunedAccelerator then turns the value
// into the one that is deployed.
func CanonicalTunedAccelerator(component string, values map[string]any) {
	if component != nodewrightCustomizationsComponent {
		return
	}
	accelerator, ok := values["accelerator"].(string)
	if !ok {
		return
	}
	if notice, deprecated := DeprecatedAcceleratorNotice(accelerator); deprecated {
		values["accelerator"] = string(CriteriaAcceleratorVeraRubinNVL72)
		notice.Subject = nodewrightCustomizationsComponent + " " + notice.Subject + " in a value override"
		deprecation.Warn(notice)
	}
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
		// A reference that named one manifest by both paths now names it
		// twice, and would hand a caller the same object twice.
		if len(manifests) > 0 {
			refs[i].ManifestFiles = withoutRepeats(refs[i].ManifestFiles, manifests)
			refs[i].PreManifestFiles = withoutRepeats(refs[i].PreManifestFiles, manifests)
		}
		normalizeTunedAcceleratorOverride(refs[i].Name, refs[i].Overrides, source)
	}
}

// withoutRepeats drops the later occurrences of the paths in rewritten, the
// ones a rewrite can have made repeat. Other repeats are left as they were.
func withoutRepeats(files []string, rewritten map[string]string) []string {
	seen := make(map[string]bool, len(rewritten))
	out := files[:0]
	for _, file := range files {
		if _, wasRewritten := rewritten[file]; wasRewritten {
			if seen[file] {
				continue
			}
			seen[file] = true
		}
		out = append(out, file)
	}
	return out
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
