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
	stderrors "errors"
	"slices"
	"strings"
	"testing"

	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

// TestBuildRecipeResultWithEvaluator_InheritedConstraints covers issue #4813:
// a leaf is excluded when the snapshot fails a constraint it only inherits.
func TestBuildRecipeResultWithEvaluator_InheritedConstraints(t *testing.T) {
	const (
		parent = "eks-training"
		leaf   = "h100-eks-training"
	)
	newStore := func(leafConstraints ...Constraint) *MetadataStore {
		base := &RecipeMetadata{}
		base.Metadata.Name = testRecipeBase
		base.Spec.Constraints = []Constraint{
			{Name: testK8sVersionConstant, Value: ">= 1.33"},
			{Name: "OS.release.ID", Value: "ubuntu"},
		}

		parentOverlay := &RecipeMetadata{}
		parentOverlay.Metadata.Name = parent
		parentOverlay.Spec.Criteria = &Criteria{Service: CriteriaServiceEKS, Intent: CriteriaIntentTraining}
		parentOverlay.Spec.Constraints = []Constraint{{Name: testK8sVersionConstant, Value: ">= 1.34"}}

		leafOverlay := &RecipeMetadata{}
		leafOverlay.Metadata.Name = leaf
		leafOverlay.Spec.Base = parent
		leafOverlay.Spec.Criteria = &Criteria{
			Service:     CriteriaServiceEKS,
			Accelerator: CriteriaAcceleratorH100,
			Intent:      CriteriaIntentTraining,
		}
		leafOverlay.Spec.Constraints = leafConstraints

		return &MetadataStore{
			Base:     base,
			Overlays: map[string]*RecipeMetadata{parent: parentOverlay, leaf: leafOverlay},
		}
	}

	tests := []struct {
		name            string
		leafConstraints []Constraint
		unmet           Constraint
		wantSource      string // overlay that declares the failed constraint; empty when the leaf resolves
	}{
		{
			name:       "inherited from the parent",
			unmet:      Constraint{Name: testK8sVersionConstant, Value: ">= 1.34"},
			wantSource: parent,
		},
		{
			name:       "inherited from base",
			unmet:      Constraint{Name: "OS.release.ID", Value: "ubuntu"},
			wantSource: testRecipeBase,
		},
		{
			name:            "inherited beside a constraint of its own",
			leafConstraints: []Constraint{{Name: testK8sVersionConstant, Value: ">= 1.35"}},
			unmet:           Constraint{Name: "OS.release.ID", Value: "ubuntu"},
			wantSource:      testRecipeBase,
		},
		{
			name:  "base value the parent overrides",
			unmet: Constraint{Name: testK8sVersionConstant, Value: ">= 1.33"},
		},
		{
			name:            "parent value the leaf overrides",
			leafConstraints: []Constraint{{Name: testK8sVersionConstant, Value: ">= 1.35"}},
			unmet:           Constraint{Name: testK8sVersionConstant, Value: ">= 1.34"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			evaluator := func(c Constraint) ConstraintEvalResult {
				if c.Name == tt.unmet.Name && c.Value == tt.unmet.Value {
					return ConstraintEvalResult{Actual: "unmet"}
				}
				return ConstraintEvalResult{Passed: true, Actual: "ok"}
			}
			_, err := newStore(tt.leafConstraints...).BuildRecipeResultWithEvaluator(t.Context(), &Criteria{
				Service:     CriteriaServiceEKS,
				Accelerator: CriteriaAcceleratorH100,
				Intent:      CriteriaIntentTraining,
			}, evaluator)

			if tt.wantSource == "" {
				if err != nil {
					t.Fatalf("BuildRecipeResultWithEvaluator() error = %v, want nil", err)
				}
				return
			}
			errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
			var se *aicrerrors.StructuredError
			if !stderrors.As(err, &se) {
				t.Fatalf("error = %v, want a StructuredError", err)
			}
			excluded, _ := se.Context["excludedOverlays"].([]ExcludedOverlay)
			if len(excluded) != 1 || excluded[0].Name != leaf || excluded[0].Reason != ExcludedOverlayReasonConstraintFailed {
				t.Errorf("excludedOverlays = %v, want only %s with reason %s", excluded, leaf, ExcludedOverlayReasonConstraintFailed)
			}
			warnings, _ := se.Context["constraintWarnings"].([]ConstraintWarning)
			if len(warnings) != 1 || warnings[0].Overlay != leaf ||
				warnings[0].Constraint != tt.unmet.Name || warnings[0].Expected != tt.unmet.Value {

				t.Fatalf("constraintWarnings = %+v, want only %s %s on %s", warnings, tt.unmet.Name, tt.unmet.Value, leaf)
			}
			if want := "inherited from " + tt.wantSource; !strings.Contains(warnings[0].Reason, want) {
				t.Errorf("reason = %q, want it to contain %q", warnings[0].Reason, want)
			}
		})
	}
}

// TestBuildRecipeResultWithEvaluator_OverriddenByAnotherOverlay covers an
// overlay that inherits a constraint another matching overlay overrides: only
// the value the composed recipe carries decides.
func TestBuildRecipeResultWithEvaluator_OverriddenByAnotherOverlay(t *testing.T) {
	const (
		site    = "onprem-site"
		generic = "h100-any"
	)
	base := &RecipeMetadata{}
	base.Metadata.Name = testRecipeBase
	base.Spec.Constraints = []Constraint{{Name: testK8sVersionConstant, Value: ">= 1.33"}}

	siteParent := &RecipeMetadata{}
	siteParent.Metadata.Name = "onprem"
	siteParent.Spec.Constraints = []Constraint{{Name: "OS.release.ID", Value: "ubuntu"}}

	siteOverlay := &RecipeMetadata{}
	siteOverlay.Metadata.Name = site
	siteOverlay.Spec.Base = "onprem"
	siteOverlay.Spec.Criteria = &Criteria{Service: "onprem"}
	siteOverlay.Spec.Constraints = []Constraint{{Name: testK8sVersionConstant, Value: ">= 1.31"}}
	siteOverlay.Spec.Mixins = []string{"site-gate"}

	siteMixin := &RecipeMixin{Kind: RecipeMixinKind, APIVersion: RecipeMetadataAPIVersion}
	siteMixin.Metadata.Name = "site-gate"
	siteMixin.Spec.Constraints = []Constraint{{Name: "OS.sysctl.gate", Value: "open"}}

	genericOverlay := &RecipeMetadata{}
	genericOverlay.Metadata.Name = generic
	genericOverlay.Spec.Criteria = &Criteria{Accelerator: CriteriaAcceleratorH100}

	store := &MetadataStore{
		Base:     base,
		Overlays: map[string]*RecipeMetadata{"onprem": siteParent, site: siteOverlay, generic: genericOverlay},
		Mixins:   map[string]*RecipeMixin{"site-gate": siteMixin},
	}

	tests := []struct {
		name         string
		unmet        []string
		wantExcluded []string
	}{
		{
			name:  "overridden value is not checked",
			unmet: []string{">= 1.33"},
		},
		{
			name:         "checked again when the override fails its own constraint",
			unmet:        []string{">= 1.33", ">= 1.31"},
			wantExcluded: []string{generic, site},
		},
		{
			name:         "checked again when the override fails an inherited constraint",
			unmet:        []string{">= 1.33", "ubuntu"},
			wantExcluded: []string{generic, site},
		},
		{
			name:         "checked again when the override fails a mixin constraint",
			unmet:        []string{">= 1.33", "open"},
			wantExcluded: []string{generic, site},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := store.BuildRecipeResultWithEvaluator(t.Context(),
				&Criteria{Service: "onprem", Accelerator: CriteriaAcceleratorH100},
				func(c Constraint) ConstraintEvalResult {
					return ConstraintEvalResult{Passed: !slices.Contains(tt.unmet, c.Value), Actual: "actual"}
				})
			if len(tt.wantExcluded) == 0 {
				if err != nil {
					t.Fatalf("BuildRecipeResultWithEvaluator() error = %v, want nil", err)
				}
				if !slices.Contains(result.Metadata.AppliedOverlays, generic) {
					t.Errorf("appliedOverlays = %v, want %s in it", result.Metadata.AppliedOverlays, generic)
				}
				return
			}
			errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
			var se *aicrerrors.StructuredError
			if !stderrors.As(err, &se) {
				t.Fatalf("error = %v, want a StructuredError", err)
			}
			overlays, _ := se.Context["excludedOverlays"].([]ExcludedOverlay)
			var excluded []string
			for _, o := range overlays {
				excluded = append(excluded, o.Name)
			}
			slices.Sort(excluded)
			if !slices.Equal(excluded, tt.wantExcluded) {
				t.Errorf("excluded = %v, want %v", excluded, tt.wantExcluded)
			}
		})
	}
}

// TestBuildRecipeResultWithEvaluator_SameValueFromAnotherChain covers two
// chains that declare the same value: only the overlay that inherits it from
// the recipe that supplied it is excluded.
func TestBuildRecipeResultWithEvaluator_SameValueFromAnotherChain(t *testing.T) {
	overlay := func(name, base string, criteria *Criteria, k8s string) *RecipeMetadata {
		o := &RecipeMetadata{}
		o.Metadata.Name = name
		o.Spec.Base = base
		o.Spec.Criteria = criteria
		if k8s != "" {
			o.Spec.Constraints = []Constraint{{Name: testK8sVersionConstant, Value: k8s}}
		}
		return o
	}
	onprem := &Criteria{Service: "onprem"}
	store := &MetadataStore{
		Base: overlay(testRecipeBase, "", nil, ">= 1.33"),
		Overlays: map[string]*RecipeMetadata{
			"h100-any":      overlay("h100-any", "", &Criteria{Accelerator: CriteriaAcceleratorH100}, ""),
			"onprem-a":      overlay("onprem-a", "", onprem, ">= 1.31"),
			"onprem-parent": overlay("onprem-parent", "", nil, ">= 1.33"),
			"onprem-z":      overlay("onprem-z", "onprem-parent", onprem, ""),
		},
	}

	result, err := store.BuildRecipeResultWithEvaluator(t.Context(),
		&Criteria{Service: "onprem", Accelerator: CriteriaAcceleratorH100},
		func(c Constraint) ConstraintEvalResult {
			return ConstraintEvalResult{Passed: c.Value != ">= 1.33", Actual: "1.32"}
		})
	if err != nil {
		t.Fatalf("BuildRecipeResultWithEvaluator() error = %v, want nil", err)
	}
	excluded := result.Metadata.ExcludedOverlays
	if len(excluded) != 1 || excluded[0].Name != "onprem-z" {
		t.Errorf("excludedOverlays = %v, want only onprem-z", excluded)
	}
	if len(result.Constraints) != 1 || result.Constraints[0].Value != ">= 1.31" {
		t.Errorf("constraints = %v, want only >= 1.31", result.Constraints)
	}
}

// TestEveryRecipeConstraintIsEvaluated resolves each overlay's own criteria
// and requires that every constraint in the result was checked against the
// snapshot. One that was not lets a cluster that fails it get the recipe.
func TestEveryRecipeConstraintIsEvaluated(t *testing.T) {
	store, err := loadMetadataStore(t.Context())
	if err != nil {
		t.Fatalf("loadMetadataStore: %v", err)
	}
	for name, overlay := range store.Overlays {
		if overlay.Spec.Criteria == nil {
			continue
		}
		t.Run(name, func(t *testing.T) {
			evaluated := map[string]bool{}
			result, err := store.BuildRecipeResultWithEvaluator(t.Context(), overlay.Spec.Criteria,
				func(c Constraint) ConstraintEvalResult {
					evaluated[c.Name+" "+c.Value] = true
					return ConstraintEvalResult{Passed: true, Actual: "ok"}
				})
			if err != nil {
				t.Fatalf("BuildRecipeResultWithEvaluator: %v", err)
			}
			if len(result.Constraints) == 0 {
				t.Fatal("recipe has no constraints, so this checks nothing")
			}
			for _, c := range result.Constraints {
				if !evaluated[c.Name+" "+c.Value] {
					t.Errorf("constraint %s %s is in the recipe but was never evaluated", c.Name, c.Value)
				}
			}
		})
	}
}
