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

package validations

import (
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/recipe"
)

const nodewrightCustomizationsName = "nodewright-customizations"

func TestCheckNodewrightSetupOS(t *testing.T) {
	const gkeManifest = "components/nodewright-customizations/manifests/tuning-gke.yaml"
	eks := map[string][]string{"service": {"eks"}}
	osPin := func(id, version string) []recipe.Constraint {
		return []recipe.Constraint{
			{Name: "K8s.server.version", Value: ">= 1.33"},
			{Name: "OS.release.ID", Value: id},
			{Name: "OS.release.VERSION_ID", Value: version},
		}
	}
	disabled := func(key string) *config.Config {
		return config.NewConfig(config.WithValueOverrides(map[string]map[string]string{key: {"enabled": "false"}}))
	}

	tests := []struct {
		name        string
		service     recipe.CriteriaServiceType
		manifest    string
		overrides   map[string]any
		constraints []recipe.Constraint
		config      *config.Config
		want        bool
	}{
		{name: "no OS constraint", config: config.NewConfig(), want: true},
		{name: "no OS constraint, SDK path without a config", config: nil, want: true},
		{name: "Ubuntu 24.04", constraints: osPin("ubuntu", "24.04")},
		{name: "Ubuntu 24.04 with the equality operator", constraints: osPin("== ubuntu", "== 24.04")},
		{name: "Ubuntu 24.04 with the single equals alias", constraints: osPin("= ubuntu", "= 24.04")},
		{name: "every release but Ubuntu 24.04", constraints: osPin("ubuntu", "!= 24.04"), want: true},
		{name: "Ubuntu 24.04 or another release", constraints: osPin("ubuntu", "24.04 || 22.04"), want: true},
		{name: "Ubuntu 22.04", constraints: osPin("ubuntu", "22.04"), want: true},
		{name: "Ubuntu range", constraints: osPin("ubuntu", ">= 24.04"), want: true},
		{name: "Amazon Linux", constraints: osPin("amzn", "2023"), want: true},
		{name: "another OS with the Ubuntu release number", constraints: osPin("amzn", "24.04"), want: true},
		{name: "unparsable release", constraints: osPin("ubuntu", "!24.04"), want: true},
		{name: "values under each other's names", constraints: osPin("24.04", "ubuntu"), want: true},
		{name: "Ubuntu without a release", constraints: []recipe.Constraint{{Name: "OS.release.ID", Value: "ubuntu"}}, want: true},
		{name: "disabled by the recipe", overrides: map[string]any{"enabled": false}},
		{name: "disabled by --set", config: disabled(nodewrightCustomizationsName)},
		{name: "disabled by --set with an alias", config: disabled("nodewrightcustomizations")},
		{name: "another manifest", manifest: gkeManifest},
		{name: "another service", service: recipe.CriteriaServiceAKS},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service, manifest := tt.service, tt.manifest
			if service == "" {
				service = recipe.CriteriaServiceEKS
			}
			if manifest == "" {
				manifest = nodewrightTuningManifest
			}
			result := &recipe.RecipeResult{
				Criteria:    &recipe.Criteria{Service: service},
				Constraints: tt.constraints,
				ComponentRefs: []recipe.ComponentRef{{
					Name:          nodewrightCustomizationsName,
					ManifestFiles: []string{manifest},
					Overrides:     tt.overrides,
				}},
			}
			warnings, errs := CheckNodewrightSetupOS(t.Context(), nodewrightCustomizationsName, result, tt.config, eks)
			if len(errs) > 0 {
				t.Fatalf("errors = %v, want none", errs)
			}
			if got := len(warnings) == 1; got != tt.want || len(warnings) > 1 {
				t.Errorf("warnings = %q, want a warning: %v", warnings, tt.want)
			}
		})
	}

	if warnings, errs := CheckNodewrightSetupOS(t.Context(), nodewrightCustomizationsName, nil, nil, eks); warnings != nil || errs != nil {
		t.Errorf("nil recipe: warnings = %q, errors = %v, want none", warnings, errs)
	}
}

// TestNodewrightSetupOSWarningOnStockRecipes resolves the EKS and AKS recipes and
// runs the validations the registry declares, so it also covers the registry
// entry. The AKS ones deploy the same manifest without an OS pin, and only the
// entry's service condition keeps the check off them.
func TestNodewrightSetupOSWarningOnStockRecipes(t *testing.T) {
	const function = "CheckNodewrightSetupOS"
	tests := []struct {
		service     recipe.CriteriaServiceType
		accelerator recipe.CriteriaAcceleratorType
		intent      recipe.CriteriaIntentType
		os          recipe.CriteriaOSType
		want        bool
	}{
		{recipe.CriteriaServiceEKS, recipe.CriteriaAcceleratorA100, recipe.CriteriaIntentTraining, "", true},
		{recipe.CriteriaServiceEKS, recipe.CriteriaAcceleratorH100, recipe.CriteriaIntentTraining, "", true},
		{recipe.CriteriaServiceEKS, recipe.CriteriaAcceleratorH200, recipe.CriteriaIntentTraining, "", true},
		{recipe.CriteriaServiceEKS, recipe.CriteriaAcceleratorGB200, recipe.CriteriaIntentTraining, "", true},
		{recipe.CriteriaServiceEKS, recipe.CriteriaAcceleratorGB300, recipe.CriteriaIntentTraining, "", true},
		{recipe.CriteriaServiceEKS, recipe.CriteriaAcceleratorH100, recipe.CriteriaIntentInference, "", true},
		{recipe.CriteriaServiceEKS, recipe.CriteriaAcceleratorH200, recipe.CriteriaIntentInference, "", true},
		{recipe.CriteriaServiceEKS, recipe.CriteriaAcceleratorGB200, recipe.CriteriaIntentInference, "", true},
		{recipe.CriteriaServiceEKS, recipe.CriteriaAcceleratorGB300, recipe.CriteriaIntentInference, "", true},
		{recipe.CriteriaServiceEKS, recipe.CriteriaAcceleratorA100, recipe.CriteriaIntentTraining, recipe.CriteriaOSUbuntu, false},
		{recipe.CriteriaServiceEKS, recipe.CriteriaAcceleratorH100, recipe.CriteriaIntentTraining, recipe.CriteriaOSUbuntu, false},
		{recipe.CriteriaServiceEKS, recipe.CriteriaAcceleratorH200, recipe.CriteriaIntentTraining, recipe.CriteriaOSUbuntu, false},
		{recipe.CriteriaServiceEKS, recipe.CriteriaAcceleratorGB200, recipe.CriteriaIntentTraining, recipe.CriteriaOSUbuntu, false},
		{recipe.CriteriaServiceEKS, recipe.CriteriaAcceleratorGB300, recipe.CriteriaIntentTraining, recipe.CriteriaOSUbuntu, false},
		{recipe.CriteriaServiceEKS, recipe.CriteriaAcceleratorH100, recipe.CriteriaIntentInference, recipe.CriteriaOSUbuntu, false},
		{recipe.CriteriaServiceEKS, recipe.CriteriaAcceleratorH100, recipe.CriteriaIntentInference, recipe.CriteriaOSAmazonLinux, false},
		{recipe.CriteriaServiceAKS, recipe.CriteriaAcceleratorA100, recipe.CriteriaIntentTraining, "", false},
		{recipe.CriteriaServiceAKS, recipe.CriteriaAcceleratorH100, recipe.CriteriaIntentTraining, "", false},
		{recipe.CriteriaServiceAKS, recipe.CriteriaAcceleratorH100, recipe.CriteriaIntentInference, "", false},
	}
	builder := recipe.NewBuilder()
	for _, tt := range tests {
		name := strings.Join([]string{string(tt.service), string(tt.accelerator), string(tt.intent), "os=" + string(tt.os)}, "-")
		t.Run(name, func(t *testing.T) {
			criteria := recipe.NewCriteria()
			criteria.Service, criteria.Accelerator, criteria.Intent = tt.service, tt.accelerator, tt.intent
			if tt.os != "" {
				criteria.OS = tt.os
			}
			result, err := builder.BuildFromCriteria(t.Context(), criteria)
			if err != nil {
				t.Fatalf("BuildFromCriteria: %v", err)
			}
			// Without the manifest, no warning would prove nothing.
			if tt.os != recipe.CriteriaOSAmazonLinux {
				ref := result.GetComponentRef(nodewrightCustomizationsName)
				if ref == nil || !ref.IsEnabled() || !slices.Contains(ref.ManifestFiles, nodewrightTuningManifest) {
					t.Fatalf("%s does not deploy %s: %+v", nodewrightCustomizationsName, nodewrightTuningManifest, ref)
				}
			}
			// Other components' checks can block on bundle-time input this
			// test does not give, so run this component's alone.
			registry, err := recipe.GetComponentRegistryFor(result.DataProvider())
			if err != nil {
				t.Fatalf("GetComponentRegistryFor: %v", err)
			}
			findings, _ := runValidations(t.Context(), nodewrightCustomizationsName,
				registry.Get(nodewrightCustomizationsName).GetValidations(), result, config.NewConfig())
			got := false
			for _, f := range findings {
				if f.Function == function {
					got = true
					if !f.BuiltIn || !strings.Contains(f.Message, "--os ubuntu") {
						t.Errorf("finding = %+v, want a built-in finding that names the remedy", f)
					}
				}
			}
			if got != tt.want {
				t.Errorf("warned = %v, want %v (findings: %+v)", got, tt.want, findings)
			}
		})
	}
}
