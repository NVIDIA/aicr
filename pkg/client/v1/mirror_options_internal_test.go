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

package aicr

import (
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
)

// Option forwarding is tested here, inside the package, because the honest
// alternative is not available: asserting it end-to-end would require running
// discovery, which renders every component's Helm chart and needs the network.
//
// This matters more than typical option plumbing. Both options change the
// discovered set — overrides can disable a sub-component and drop its images,
// and the Kubernetes version changes how charts branch — so an option that
// silently did nothing would produce a plausible inventory that mirrors the
// wrong artifacts. The failure is silent by construction, which is exactly the
// case worth pinning.

func TestMirrorInventoryOptions_AreApplied(t *testing.T) {
	overrides := []MirrorValueOverride{{Component: "gpuoperator", Path: "driver.enabled"}}

	settings := &mirrorInventoryOptions{}
	for _, opt := range []MirrorInventoryOption{
		WithMirrorKubeVersion("1.31.0"),
		WithMirrorValueOverrides(overrides),
	} {
		opt(settings)
	}

	if settings.kubeVersion != "1.31.0" {
		t.Errorf("kubeVersion = %q, want %q; charts branch on it, so an ignored "+
			"value discovers a different image set than the cluster pulls",
			settings.kubeVersion, "1.31.0")
	}
	if len(settings.valueOverrides) != 1 ||
		settings.valueOverrides[0].Component != "gpuoperator" {

		t.Errorf("valueOverrides = %+v, want the supplied override; an ignored "+
			"override mirrors images for components the caller disabled",
			settings.valueOverrides)
	}
}

// TestMirrorValueOverride_ProjectsOntoTheBundlerShape pins the boundary
// conversion.
//
// The facade type exists so pkg/bundler/config stays out of the frozen SDK
// surface; that only holds if the projection carries every field. A dropped
// Value would silently turn a --set override into a --dynamic one, which
// changes the discovered image set rather than erroring.
func TestMirrorValueOverride_ProjectsOntoTheBundlerShape(t *testing.T) {
	value := "false"
	got := toInternalOverrides([]MirrorValueOverride{
		{Component: "gpuoperator", Path: "driver.enabled", Value: &value},
		{Component: "nfd", Path: "worker.enabled"},
	})

	if len(got) != 2 {
		t.Fatalf("converted %d overrides, want 2", len(got))
	}
	if got[0].Component != "gpuoperator" || got[0].Path != "driver.enabled" {
		t.Errorf("first override = %+v, want the supplied component and path", got[0])
	}
	if got[0].Value == nil || *got[0].Value != "false" {
		t.Errorf("first override Value = %v, want %q; dropping it turns a set "+
			"override into a dynamic one and changes the discovered images",
			got[0].Value, "false")
	}
	if got[1].Value != nil {
		t.Errorf("second override Value = %v, want nil preserved as dynamic",
			got[1].Value)
	}

	if toInternalOverrides(nil) != nil {
		t.Error("nil overrides should project to nil, not an empty slice")
	}
}

// TestMirrorInventoryOptions_NilOptionIsSkipped pins the nil-entry guard.
func TestMirrorInventoryOptions_NilOptionIsSkipped(t *testing.T) {
	settings := &mirrorInventoryOptions{}
	for _, opt := range []MirrorInventoryOption{nil, WithMirrorKubeVersion("1.30.0"), nil} {
		if opt != nil {
			opt(settings)
		}
	}
	if settings.kubeVersion != "1.30.0" {
		t.Errorf("kubeVersion = %q, want the non-nil option to still apply",
			settings.kubeVersion)
	}
}

func TestMirrorInventory_RejectsOverrideThatDoesNotApply(t *testing.T) {
	rec := newRecipeResultForBundleTest(nil, []recipe.ComponentRef{{
		Name:      "gpu-operator",
		Type:      recipe.ComponentTypeHelm,
		Source:    "https://helm.ngc.nvidia.com/nvidia",
		Chart:     "gpu-operator",
		Version:   "v25.3.0",
		Overrides: map[string]any{"driver": "not-a-map"},
	}}, nil)

	value := "false"
	got, err := newClientForBundleTest(t).MirrorInventory(t.Context(), rec, WithMirrorValueOverrides(
		[]MirrorValueOverride{{Component: "gpuoperator", Path: "driver.enabled", Value: &value}}))
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "failed to apply --set value overrides")
	if got != nil {
		t.Errorf("inventory = %+v, want nil on error", got)
	}
}

func TestMirrorInventory_OverrideAliasRegistryFailureIsFatal(t *testing.T) {
	rec := newRecipeResultForBundleTest(nil, []recipe.ComponentRef{{
		Name:    "network-operator",
		Type:    recipe.ComponentTypeHelm,
		Source:  "https://helm.ngc.nvidia.com/nvidia",
		Chart:   "network-operator",
		Version: "v25.7.0",
	}}, nil)
	rec.internal.BindDataProvider(providertest.NewMap(map[string][]byte{
		"registry.yaml": []byte("components: ["),
	}))

	value := "true"
	_, err := newClientForBundleTest(t).MirrorInventory(t.Context(), rec, WithMirrorValueOverrides(
		[]MirrorValueOverride{{Component: "networkoperator", Path: "feature.enabled", Value: &value}}))
	if err == nil {
		t.Fatal("MirrorInventory() error = nil, want registry failure")
	}
	if !strings.Contains(err.Error(), "failed to parse registry.yaml") {
		t.Fatalf("MirrorInventory() error = %v, want registry parse failure", err)
	}
}

func TestMirrorInventory_RegistryFailureWithoutOverridesIsNotFatal(t *testing.T) {
	rec := newRecipeResultForBundleTest(nil, []recipe.ComponentRef{{
		Name:      "network-operator",
		Type:      recipe.ComponentTypeHelm,
		Overrides: map[string]any{"enabled": false},
	}}, nil)
	rec.internal.BindDataProvider(providertest.NewMap(map[string][]byte{
		"registry.yaml": []byte("components: ["),
	}))

	if _, err := newClientForBundleTest(t).MirrorInventory(t.Context(), rec); err != nil {
		t.Fatalf("MirrorInventory() error = %v, want nil without overrides", err)
	}
}

func TestMirrorInventory_AnnouncesEarlierTunedAccelerator(t *testing.T) {
	tests := []struct {
		name    string
		value   string
		notices int
	}{
		{"the earlier value", "vr200", 1},
		{"the current value", "vera-rubin-nvl72", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			notices, _ := captureOutputNotices(t)
			_, err := newClientForBundleTest(t).MirrorInventory(t.Context(), configMapRecipe("nodewright-customizations"),
				WithMirrorValueOverrides([]MirrorValueOverride{
					{Component: "nodewright-customizations", Path: "accelerator", Value: &tt.value}}))
			if err != nil {
				t.Fatalf("MirrorInventory: %v", err)
			}
			if len(*notices) != tt.notices {
				t.Fatalf("notices = %+v, want %d", *notices, tt.notices)
			}
			if tt.notices == 1 && !strings.Contains((*notices)[0].Message(), "vera-rubin-nvl72") {
				t.Errorf("the notice %q does not name the replacement", (*notices)[0].Message())
			}
		})
	}
}
