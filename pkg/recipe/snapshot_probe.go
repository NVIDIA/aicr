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
	"maps"
	"slices"
)

// snapshotProbe checks whether criteria the caller did not state would survive
// the constraint filtering of the current resolve, so that a coverage error
// suggests only criteria the snapshot passes. It selects overlays and
// evaluates constraints as BuildRecipeResultWithEvaluatorAndProfile does, but
// merges nothing.
type snapshotProbe struct {
	store     *MetadataStore
	evaluator ConstraintEvaluatorFunc
	selection string
	results   map[Criteria]probeResult
}

type probeResult struct {
	viable bool
	probeFailure
}

// probeFailure holds why criteria are not viable: the constraints that exclude
// the recipes they need, constraints that could not be evaluated, and recipes that do not
// offer the selected profile value.
type probeFailure struct {
	warnings   []ConstraintWarning
	evaluation []error
	profile    []error
}

func (f *probeFailure) add(other probeFailure) {
	f.warnings = append(f.warnings, other.warnings...)
	f.evaluation = append(f.evaluation, other.evaluation...)
	f.profile = append(f.profile, other.profile...)
}

func newSnapshotProbe(store *MetadataStore, evaluator ConstraintEvaluatorFunc, selection string) *snapshotProbe {
	return &snapshotProbe{
		store:     store,
		evaluator: evaluator,
		selection: selection,
		results:   map[Criteria]probeResult{},
	}
}

// viableTuples returns the minimal completions for dimName=want that the
// snapshot passes, and why the others are not viable. Candidates are filtered
// before they are minimized, because a larger completion can pass where its
// subset fails.
func (p *snapshotProbe) viableTuples(criteria *Criteria, dimName, want string) ([]map[string]string, probeFailure) {
	viable := []map[string]string{}
	var failure probeFailure
	for _, tuple := range p.store.completionCandidatesFor(criteria, dimName, want) {
		if len(tuple) == 0 {
			continue
		}
		if result := p.check(criteria, tuple); result.viable {
			viable = append(viable, tuple)
		} else {
			failure.add(result.probeFailure)
		}
	}
	return minimalTuples(viable), failure
}

// filterStrictGaps drops the values the snapshot fails from each gap.
func (p *snapshotProbe) filterStrictGaps(criteria *Criteria, gaps []strictGap) []strictGap {
	out := make([]strictGap, 0, len(gaps))
	for _, gap := range gaps {
		filtered := strictGap{dimension: gap.dimension, validValues: []string{}}
		for _, value := range gap.validValues {
			result := p.check(criteria, map[string]string{gap.dimension: value})
			if result.viable {
				filtered.validValues = append(filtered.validValues, value)
				continue
			}
			filtered.excludedValues = append(filtered.excludedValues, value)
			filtered.reasons.add(result.probeFailure)
		}
		out = append(out, filtered)
	}
	return out
}

// check reports whether the snapshot leaves criteria plus added as well
// covered as the catalog alone does. Comparing against the catalog, rather
// than requiring full coverage, keeps a completion that settles one dimension
// while another still needs its own.
func (p *snapshotProbe) check(criteria *Criteria, added map[string]string) probeResult {
	probed := *criteria
	for name, value := range added {
		setCriteriaDimension(&probed, name, value)
	}
	if result, ok := p.results[probed]; ok {
		return result
	}
	result := p.evaluate(&probed)
	p.results[probed] = result
	return result
}

func (p *snapshotProbe) evaluate(criteria *Criteria) probeResult {
	s := p.store
	matching := s.FindMatchingOverlays(criteria)
	before, err := s.resolveProfileDeclaration(matching)
	if err != nil {
		// A catalog defect, which no snapshot changes.
		return probeResult{viable: true}
	}
	var declaration *ProfileDeclaration
	if before != nil {
		declaration = before.Declaration
	}
	_, profileValue, err := selectProfileValue(declaration, p.selection)
	if err != nil {
		return probeResult{probeFailure: probeFailure{profile: []error{err}}}
	}

	type exclusion struct {
		chain    []string
		warnings []ConstraintWarning
	}
	var exclusions []exclusion
	var surviving []*RecipeMetadata
	var matchedNames, survivingNames []string
	for _, overlay := range matching {
		chain := s.inheritanceChainNames(overlay)
		matchedNames = append(matchedNames, chain...)
		passed, failed, evalErr := s.evaluateOverlayConstraints(s.withMixinConstraints(overlay, chain), p.evaluator)
		if evalErr != nil {
			// Resolution fails closed on this error, so the criteria cannot
			// resolve either.
			return probeResult{probeFailure: probeFailure{evaluation: []error{evalErr}}}
		}
		if !passed {
			exclusions = append(exclusions, exclusion{chain, failed})
			continue
		}
		surviving = append(surviving, overlay)
		survivingNames = append(survivingNames, chain...)
	}

	// Find everything the exclusions cost before returning, so that the failure
	// names the constraints of each recipe responsible and of no other.
	viable := true
	var failure probeFailure
	blame := func(responsible func(chain []string) bool) {
		viable = false
		for _, e := range exclusions {
			if responsible(e.chain) {
				failure.warnings = append(failure.warnings, e.warnings...)
			}
		}
	}

	uncoveredByCatalog := s.uncoveredDimensions(criteria, matchedNames)
	for _, dim := range s.uncoveredDimensions(criteria, survivingNames) {
		if !slices.Contains(uncoveredByCatalog, dim) {
			blame(func(chain []string) bool { return !slices.Contains(s.uncoveredDimensions(criteria, chain), dim) })
		}
	}
	// A demand for a strict dimension is no obstacle when the catalog makes it
	// too, unless the snapshot fails every value that would answer it.
	if gaps := s.strictDimensionGaps(criteria, survivingNames); len(gaps) > 0 {
		if len(s.strictDimensionGaps(criteria, matchedNames)) == 0 {
			blame(func(chain []string) bool { return s.jointlyCarriesAllStated(criteria, chain) })
		}
		for _, gap := range p.filterStrictGaps(criteria, gaps) {
			if len(gap.validValues) == 0 {
				// The recipe behind the demand is a candidate completion too,
				// and reports its own constraints.
				viable = false
			}
		}
	}
	if before != nil {
		after, afterErr := s.resolveProfileDeclaration(surviving)
		if afterErr != nil || ensureProfileDeclarationSurvived(before, after, nil, nil, nil) != nil {
			blame(func(chain []string) bool { return slices.Contains(chain, before.Source) })
		}
	}
	if !viable || before == nil {
		return probeResult{viable: viable, probeFailure: failure}
	}

	gate := &RecipeMetadata{}
	gate.Spec.Constraints = profileValue.Constraints
	passed, failed, err := s.evaluateOverlayConstraints(gate, p.evaluator)
	if err != nil {
		return probeResult{probeFailure: probeFailure{evaluation: []error{err}}}
	}
	return probeResult{viable: passed, probeFailure: probeFailure{warnings: failed}}
}

// withMixinConstraints returns overlay with the constraints its chain's mixins
// contribute added to its own.
func (s *MetadataStore) withMixinConstraints(overlay *RecipeMetadata, chain []string) *RecipeMetadata {
	mixins := map[string]struct{}{}
	for _, name := range chain {
		if meta, ok := s.GetRecipeByName(name); ok {
			for _, mixin := range meta.Spec.Mixins {
				mixins[mixin] = struct{}{}
			}
		}
	}
	out := *overlay
	out.Spec.Constraints = slices.Clone(overlay.Spec.Constraints)
	for _, name := range slices.Sorted(maps.Keys(mixins)) {
		if mixin, ok := s.Mixins[name]; ok {
			out.Spec.Constraints = append(out.Spec.Constraints, mixin.Spec.Constraints...)
		}
	}
	return &out
}
