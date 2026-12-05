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
	"slices"
	"strings"
	"testing"
)

// earlierAccelerator is the deprecated input spelling under test.
const earlierAccelerator = "vr200"

func TestParseAcceleratorAcceptsEarlierValue(t *testing.T) {
	reg := NewCriteriaRegistry()
	tests := []struct {
		name    string
		input   string
		want    CriteriaAcceleratorType
		wantErr bool
	}{
		{"current value", "vera-rubin-nvl72", CriteriaAcceleratorVeraRubinNVL72, false},
		{"earlier value", earlierAccelerator, CriteriaAcceleratorVeraRubinNVL72, false},
		{"earlier value, mixed case and padding", " VR200 ", CriteriaAcceleratorVeraRubinNVL72, false},
		{"a longer value sharing the prefix is not an alias", "vr2000", CriteriaAcceleratorAny, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := reg.ParseAccelerator(tt.input)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseAccelerator(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("ParseAccelerator(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

// The earlier value is accepted but never listed: help text, completion and
// the generated schemas all read these lists.
func TestEarlierAcceleratorIsNotListed(t *testing.T) {
	if slices.Contains(GetCriteriaAcceleratorTypes(), earlierAccelerator) {
		t.Errorf("GetCriteriaAcceleratorTypes lists %q", earlierAccelerator)
	}
	store, err := LoadMetadataStoreFor(context.Background(), nil)
	if err != nil {
		t.Fatalf("LoadMetadataStoreFor: %v", err)
	}
	if len(store.Overlays) == 0 {
		t.Fatal("embedded catalog is empty; the checks below would pass vacuously")
	}
	if got := GetCriteriaRegistryFor(nil).AllAcceleratorTypes(); slices.Contains(got, earlierAccelerator) {
		t.Errorf("AllAcceleratorTypes lists %q: %v", earlierAccelerator, got)
	}
	for name, overlay := range store.Overlays {
		if _, renamed := CurrentRecipeName(name); renamed {
			t.Errorf("embedded overlay %q still carries the earlier name", name)
		}
		if overlay.Spec.Criteria != nil && string(overlay.Spec.Criteria.Accelerator) == earlierAccelerator {
			t.Errorf("embedded overlay %q still carries the earlier accelerator", name)
		}
	}
}

func TestRecipeNameSpellings(t *testing.T) {
	tests := []struct {
		name        string
		earlier     string
		current     string
		wantRenamed bool
	}{
		{"leaf overlay", "vr200-rke2-ubuntu-training", "vera-rubin-nvl72-rke2-ubuntu-training", true},
		{"dashboard segment", "vr200-ubuntu", "vera-rubin-nvl72-ubuntu", true},
		{"accelerator alone", "vr200", "vera-rubin-nvl72", true},
		{"another accelerator", "gb200-eks-ubuntu-training", "gb200-eks-ubuntu-training", false},
		{"prefix of a longer value", "vr2000-rke2", "vr2000-rke2", false},
		{"not a leading segment", "rke2-vr200", "rke2-vr200", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, renamed := CurrentRecipeName(tt.earlier)
			if got != tt.current || renamed != tt.wantRenamed {
				t.Errorf("CurrentRecipeName(%q) = %q, %v; want %q, %v",
					tt.earlier, got, renamed, tt.current, tt.wantRenamed)
			}
			if !tt.wantRenamed {
				return
			}
			back, ok := EarlierRecipeName(tt.current)
			if back != tt.earlier || !ok {
				t.Errorf("EarlierRecipeName(%q) = %q, %v; want %q, true", tt.current, back, ok, tt.earlier)
			}
		})
	}
}

// An overlay written against an earlier release names the accelerator and
// its parent by the earlier spellings. It must join the store under the
// current ones, or it would neither match a query nor find its base.
func TestNormalizeDeprecatedOverlay(t *testing.T) {
	overlay := &RecipeMetadata{}
	overlay.Metadata.Name = "vr200-rke2-ubuntu-training-custom"
	overlay.Spec.Base = "vr200-rke2-ubuntu-training"
	overlay.Spec.Criteria = &Criteria{Service: CriteriaServiceRKE2, Accelerator: earlierAccelerator}

	normalizeDeprecatedOverlay(overlay, "custom.yaml")

	if got, want := overlay.Metadata.Name, "vera-rubin-nvl72-rke2-ubuntu-training-custom"; got != want {
		t.Errorf("metadata.name = %q, want %q", got, want)
	}
	if got, want := overlay.Spec.Base, "vera-rubin-nvl72-rke2-ubuntu-training"; got != want {
		t.Errorf("spec.base = %q, want %q", got, want)
	}
	if got := overlay.Spec.Criteria.Accelerator; got != CriteriaAcceleratorVeraRubinNVL72 {
		t.Errorf("criteria.accelerator = %q, want %q", got, CriteriaAcceleratorVeraRubinNVL72)
	}

	untouched := &RecipeMetadata{}
	untouched.Metadata.Name = "gb200-eks-ubuntu-training"
	untouched.Spec.Base = "eks"
	untouched.Spec.Criteria = &Criteria{Accelerator: CriteriaAcceleratorGB200}
	normalizeDeprecatedOverlay(untouched, "other.yaml")
	if untouched.Metadata.Name != "gb200-eks-ubuntu-training" || untouched.Spec.Base != "eks" ||
		untouched.Spec.Criteria.Accelerator != CriteriaAcceleratorGB200 {

		t.Errorf("an overlay with current names was rewritten: %+v", untouched)
	}
	normalizeDeprecatedOverlay(nil, "nil.yaml")
}

// A request spelled with the earlier value resolves the same recipe as the
// current value, and nothing in the result carries the earlier spelling.
func TestEarlierAcceleratorResolvesCurrentRecipe(t *testing.T) {
	reg := NewCriteriaRegistry()
	resolve := func(t *testing.T, accelerator string) *RecipeResult {
		t.Helper()
		parsed, err := reg.ParseAccelerator(accelerator)
		if err != nil {
			t.Fatalf("ParseAccelerator(%q): %v", accelerator, err)
		}
		criteria := NewCriteria()
		criteria.Service = CriteriaServiceRKE2
		criteria.Accelerator = parsed
		criteria.OS = CriteriaOSUbuntu
		criteria.Intent = CriteriaIntentTraining
		result, err := NewBuilder().BuildFromCriteria(context.Background(), criteria)
		if err != nil {
			t.Fatalf("BuildFromCriteria(%q): %v", accelerator, err)
		}
		return result
	}

	current := resolve(t, "vera-rubin-nvl72")
	earlier := resolve(t, earlierAccelerator)

	leaf := "vera-rubin-nvl72-rke2-ubuntu-training"
	if !slices.Contains(current.Metadata.AppliedOverlays, leaf) {
		t.Fatalf("current value applied %v, want it to include %q", current.Metadata.AppliedOverlays, leaf)
	}
	if !slices.Equal(earlier.Metadata.AppliedOverlays, current.Metadata.AppliedOverlays) {
		t.Errorf("earlier value applied %v, current value applied %v",
			earlier.Metadata.AppliedOverlays, current.Metadata.AppliedOverlays)
	}
	if earlier.Criteria.Accelerator != CriteriaAcceleratorVeraRubinNVL72 {
		t.Errorf("result criteria.accelerator = %q, want %q",
			earlier.Criteria.Accelerator, CriteriaAcceleratorVeraRubinNVL72)
	}
	for _, name := range earlier.Metadata.AppliedOverlays {
		if strings.HasPrefix(name, earlierAccelerator) {
			t.Errorf("result names overlay %q by the earlier spelling", name)
		}
	}
}

func TestCriteriaNormalizeDeprecated(t *testing.T) {
	var nilCriteria *Criteria
	if _, deprecated := nilCriteria.NormalizeDeprecated(); deprecated {
		t.Error("nil criteria reported a deprecated value")
	}

	current := &Criteria{Accelerator: CriteriaAcceleratorH100}
	if _, deprecated := current.NormalizeDeprecated(); deprecated || current.Accelerator != CriteriaAcceleratorH100 {
		t.Errorf("current value was rewritten: %q, deprecated=%v", current.Accelerator, deprecated)
	}

	earlier := &Criteria{Accelerator: earlierAccelerator}
	notice, deprecated := earlier.NormalizeDeprecated()
	if !deprecated || earlier.Accelerator != CriteriaAcceleratorVeraRubinNVL72 {
		t.Fatalf("earlier value not rewritten: %q, deprecated=%v", earlier.Accelerator, deprecated)
	}
	if notice.RemovedIn != "v2.0.0" || !strings.Contains(notice.Replacement, "vera-rubin-nvl72") ||
		notice.Anchor != legacyAcceleratorAnchor {

		t.Errorf("notice = %+v, want removal in v2.0.0 naming the replacement and the docs entry", notice)
	}
}
