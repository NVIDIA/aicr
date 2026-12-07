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
	"reflect"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/allocpolicy"
)

func mistralCriteria() *Criteria {
	return &Criteria{
		Service:     CriteriaServiceMistral,
		Accelerator: CriteriaAcceleratorGB300,
		OS:          CriteriaOSUbuntu,
		Intent:      CriteriaIntentTraining,
	}
}

func setComponentInstall(refs []ComponentRef, name string, install bool) []ComponentRef {
	out := make([]ComponentRef, len(refs))
	for i, ref := range refs {
		out[i] = ref
		if ref.Name != name {
			continue
		}
		overrides := make(map[string]any, len(ref.Overrides)+1)
		for k, v := range ref.Overrides {
			overrides[k] = v
		}
		overrides["install"] = install
		out[i].Overrides = overrides
	}
	return out
}

func TestMistralGPUStackProfile(t *testing.T) {
	t.Parallel()

	tests := []struct {
		selection      string
		wantValue      string
		wantAdvertiser string
		wantGPUStack   bool
	}{
		{selection: "", wantValue: "mistral-managed", wantAdvertiser: allocpolicy.AdvertiserExternal},
		{selection: "gpuStack=mistral-managed", wantValue: "mistral-managed", wantAdvertiser: allocpolicy.AdvertiserExternal},
		{selection: "gpuStack=operator-managed", wantValue: "operator-managed", wantGPUStack: true},
	}
	for _, tt := range tests {
		t.Run(tt.wantValue+"/"+tt.selection, func(t *testing.T) {
			t.Parallel()
			result, err := NewBuilder().BuildFromCriteriaWithProfile(t.Context(), mistralCriteria(), tt.selection)
			if err != nil {
				t.Fatalf("resolve Mistral recipe: %v", err)
			}
			selected := result.Metadata.SelectedProfile
			if selected == nil || selected.Name != "gpuStack" || selected.Value != tt.wantValue || selected.Advertiser != tt.wantAdvertiser {
				t.Fatalf("selected profile = %+v, want gpuStack=%s advertiser %q", selected, tt.wantValue, tt.wantAdvertiser)
			}
			for _, name := range []string{"gpu-operator", "prometheus-adapter"} {
				ref := result.GetComponentRef(name)
				if ref == nil {
					t.Fatalf("%s must stay in the recipe inventory", name)
				}
				if ref.IsEnabled() != tt.wantGPUStack {
					t.Errorf("%s enabled = %v, want %v", name, ref.IsEnabled(), tt.wantGPUStack)
				}
			}
			for _, name := range []string{"network-operator", "nfd"} {
				if ref := result.GetComponentRef(name); ref != nil && ref.IsEnabled() {
					t.Errorf("%s is Mistral's and must stay disabled", name)
				}
			}
			for _, name := range []string{"nvidia-dra-driver-gpu", "cert-manager", "nodewright-operator"} {
				if ref := result.GetComponentRef(name); ref == nil || !ref.IsEnabled() {
					t.Errorf("missing enabled %s", name)
				}
			}
			nvsentinel, err := result.GetValuesForComponentWithContext(t.Context(), "nvsentinel")
			if err != nil {
				t.Fatalf("hydrate nvsentinel: %v", err)
			}
			labeler, _ := nvsentinel["labeler"].(map[string]any)
			if got := labeler["assumeDriverInstalled"]; got != !tt.wantGPUStack {
				t.Errorf("nvsentinel labeler.assumeDriverInstalled = %v, want %v", got, !tt.wantGPUStack)
			}
			hasDeploymentOrder := slices.Contains(result.DeploymentOrder, "gpu-operator")
			if hasDeploymentOrder != tt.wantGPUStack {
				t.Errorf("gpu-operator in deploymentOrder = %v, want %v", hasDeploymentOrder, tt.wantGPUStack)
			}
			wantInstalledBy := "foreign"
			if tt.wantGPUStack {
				wantInstalledBy = "none || aicr"
			}
			hasInstalledBy := slices.ContainsFunc(result.Constraints, func(c Constraint) bool {
				return c.Name == "K8s.policy.installedBy" && c.Value == wantInstalledBy
			})
			if !hasInstalledBy {
				t.Errorf("missing constraint K8s.policy.installedBy = %q", wantInstalledBy)
			}
			for _, path := range []string{"GPU.hardware.driver-loaded", "K8s.policy.devicePlugin.enabled"} {
				has := slices.ContainsFunc(result.Constraints, func(c Constraint) bool { return c.Name == path && c.Value == "true" })
				if has == tt.wantGPUStack {
					t.Errorf("constraint %s present = %v, want %v", path, has, !tt.wantGPUStack)
				}
			}
			if err = result.PrepareAndValidateWithContext(t.Context()); err != nil {
				t.Fatalf("validate Mistral artifact: %v", err)
			}
			candidate := make(map[string]map[string]any)
			for _, ref := range result.ComponentRefs {
				if !ref.IsEnabled() {
					continue
				}
				values, valuesErr := result.GetValuesForComponentWithContext(t.Context(), ref.Name)
				if valuesErr != nil {
					t.Fatalf("hydrate %s: %v", ref.Name, valuesErr)
				}
				candidate[ref.Name] = values
			}
			if err = result.ValidateProfileLock(t.Context(), result.ComponentRefs, candidate, nil); err != nil {
				t.Fatalf("bundle that keeps the selected presence rejected: %v", err)
			}
			flipped := setComponentInstall(result.ComponentRefs, "gpu-operator", !tt.wantGPUStack)
			err = result.ValidateProfileLock(t.Context(), flipped, candidate, nil)
			if err == nil || !strings.Contains(err.Error(), "gpu-operator") {
				t.Fatalf("flipped gpu-operator presence error = %v, want presence rejection", err)
			}
		})
	}
}

func TestMistralProfileQualification(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		profile     string
		driver      string
		plugin      string
		installedBy string
		wantErr     string
	}{
		{name: "provider stack ready", driver: "true", plugin: "true", installedBy: "foreign"},
		{name: "no Mistral GPU Operator", driver: "true", installedBy: "none", wantErr: "K8s.policy.devicePlugin.enabled"},
		{name: "driver not loaded", driver: "false", plugin: "true", installedBy: "foreign", wantErr: "GPU.hardware.driver-loaded"},
		{name: "GPU Operator installed by AICR", driver: "true", plugin: "true", installedBy: "aicr", wantErr: "K8s.policy.installedBy"},
		{name: "operator-managed on a fresh cluster", profile: "gpuStack=operator-managed", installedBy: "none"},
		{name: "operator-managed after AICR installs", profile: "gpuStack=operator-managed", driver: "true", plugin: "true", installedBy: "aicr"},
		{name: "operator-managed over Mistral's GPU Operator", profile: "gpuStack=operator-managed", driver: "true", plugin: "true", installedBy: "foreign", wantErr: "K8s.policy.installedBy"},
		{name: "operator-managed without a ClusterPolicy listing", profile: "gpuStack=operator-managed", installedBy: "unknown", wantErr: "K8s.policy.installedBy"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			evaluate := func(c Constraint) ConstraintEvalResult {
				actual := c.Value
				switch c.Name {
				case "GPU.hardware.driver-loaded":
					actual = tt.driver
				case "K8s.policy.devicePlugin.enabled":
					actual = tt.plugin
				case "K8s.policy.installedBy":
					return ConstraintEvalResult{Passed: slices.Contains(strings.Split(c.Value, " || "), tt.installedBy), Actual: tt.installedBy}
				}
				return ConstraintEvalResult{Passed: actual == c.Value, Actual: actual}
			}
			_, err := NewBuilder().BuildFromCriteriaWithEvaluatorAndProfile(t.Context(), mistralCriteria(), evaluate, tt.profile)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("resolve rejected: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("resolve error = %v, want rejection naming %s", err, tt.wantErr)
			}
		})
	}
}

// TestMistralEmittedRecipeReloads fails when a bundle's emitted recipe, which
// keeps the gated-off references with install: false, no longer validates, or
// when a recipe that lost a gated reference still does.
func TestMistralEmittedRecipeReloads(t *testing.T) {
	t.Parallel()
	result, err := NewBuilder().BuildFromCriteriaWithProfile(t.Context(), mistralCriteria(), "gpuStack=mistral-managed")
	if err != nil {
		t.Fatalf("resolve Mistral recipe: %v", err)
	}
	emitted := *result
	emitted.ComponentRefs = nil
	for i := range result.ComponentRefs {
		ref := result.ComponentRefs[i]
		if ref.IsEnabled() || result.ProfileGatedOff(&ref) {
			emitted.ComponentRefs = append(emitted.ComponentRefs, ref)
		}
	}
	if ref := emitted.GetComponentRef("gpu-operator"); ref == nil || !emitted.ProfileGatedOff(ref) {
		t.Fatal("fixture: gpu-operator should stay in the recipe, gated off under mistral-managed")
	}
	if err := emitted.ValidateProfileValuesWithContext(t.Context()); err != nil {
		t.Fatalf("emitted recipe does not reload: %v", err)
	}

	// Absence cannot be checked against the selected value, so it fails.
	dropped := emitted
	dropped.ComponentRefs = nil
	for _, ref := range emitted.ComponentRefs {
		if ref.Name != "gpu-operator" {
			dropped.ComponentRefs = append(dropped.ComponentRefs, ref)
		}
	}
	if err := dropped.ValidateProfileValuesWithContext(t.Context()); err == nil {
		t.Fatal("a recipe without the gated gpu-operator reference must fail")
	}
}

// TestMistralOperatorManagedMirrorsGenericGB300 fails when the GPU Operator
// values, node tuning or performance validation of operator-managed Mistral
// diverge from the generic GB300 leaf they are copied from. The ownership
// label and the profile's install gate are the only GPU Operator differences.
func TestMistralOperatorManagedMirrorsGenericGB300(t *testing.T) {
	t.Parallel()
	generic, err := NewBuilder().BuildFromCriteriaWithProfile(t.Context(), &Criteria{
		Service: CriteriaServiceGeneric, Accelerator: CriteriaAcceleratorGB300,
		OS: CriteriaOSUbuntu, Intent: CriteriaIntentTraining,
	}, "")
	if err != nil {
		t.Fatalf("resolve generic GB300 recipe: %v", err)
	}
	mistral, err := NewBuilder().BuildFromCriteriaWithProfile(t.Context(), mistralCriteria(), "gpuStack=operator-managed")
	if err != nil {
		t.Fatalf("resolve Mistral recipe: %v", err)
	}
	values := func(r *RecipeResult, component string) map[string]any {
		t.Helper()
		v, valuesErr := r.GetValuesForComponentWithContext(t.Context(), component)
		if valuesErr != nil {
			t.Fatalf("hydrate %s: %v", component, valuesErr)
		}
		return v
	}

	got := values(mistral, "gpu-operator")
	operator, _ := got["operator"].(map[string]any)
	labels, _ := operator["labels"].(map[string]any)
	if labels["aicr.run/installed-by"] != "aicr" {
		t.Errorf("gpu-operator operator.labels = %v, want aicr.run/installed-by: aicr", labels)
	}
	delete(labels, "aicr.run/installed-by")
	if len(labels) == 0 {
		delete(operator, "labels")
	}
	delete(got, "install")
	if want := values(generic, "gpu-operator"); !reflect.DeepEqual(got, want) {
		t.Errorf("gpu-operator values diverge from the generic GB300 leaf:\nmistral: %v\ngeneric: %v", got, want)
	}

	const tuning = "nodewright-customizations"
	if got, want := values(mistral, tuning), values(generic, tuning); !reflect.DeepEqual(got, want) {
		t.Errorf("%s values diverge from the generic GB300 leaf:\nmistral: %v\ngeneric: %v", tuning, got, want)
	}
	if got, want := mistral.GetComponentRef(tuning).ManifestFiles, generic.GetComponentRef(tuning).ManifestFiles; !slices.Equal(got, want) {
		t.Errorf("%s manifests = %v, want the generic GB300 leaf's %v", tuning, got, want)
	}

	if mistral.Validation == nil || generic.Validation == nil {
		t.Fatalf("validation: mistral %v, generic %v", mistral.Validation, generic.Validation)
	}
	if got, want := mistral.Validation.Performance, generic.Validation.Performance; !reflect.DeepEqual(got, want) {
		t.Errorf("performance validation = %+v, want the generic GB300 leaf's %+v", got, want)
	}
}
