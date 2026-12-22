// SPDX-License-Identifier: Apache-2.0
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
	"context"
	"testing"

	"aicr.run/pkg/artifact"
	"aicr.run/pkg/bundler/config"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
)

func TestCheckWorkloadMapKartaOwnership(t *testing.T) {
	registry, err := recipe.GetComponentRegistry()
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	workloadMap := recipe.ComponentRef{Name: "workload-map"}
	workloadMap.ApplyRegistryDefaults(registry.Get(workloadMap.Name))
	runai := recipe.ComponentRef{Name: "runai-cluster"}
	runai.ApplyRegistryDefaults(registry.Get(runai.Name))
	disabledWorkloadMap, disabledRunai := workloadMap, runai
	disabledWorkloadMap.Overrides = map[string]any{"enabled": false}
	disabledRunai.Overrides = map[string]any{"enabled": false}
	unrelatedWorkloadMap := workloadMap
	unrelatedWorkloadMap.Chart = "unrelated-chart"
	bothOwnersRecipe := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{workloadMap, runai}}
	// Subset bundles filter the output refs, but keep both owners declared.
	workloadMapSubset := (&recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{
		workloadMap,
	}}).WithDeclaredComponents(bothOwnersRecipe.ComponentRefs)
	runaiSubset := (&recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{
		runai,
	}}).WithDeclaredComponents(bothOwnersRecipe.ComponentRefs)
	tests := []struct {
		name         string
		recipeResult *recipe.RecipeResult
		bundleConfig *config.Config
		wantConflict bool
	}{
		{name: "skip missing recipe"},
		{
			name:         "allow recipe declaring only workload-map",
			recipeResult: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{workloadMap}},
		},
		{
			name:         "allow recipe declaring only runai-cluster",
			recipeResult: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{runai}},
		},
		{
			name:         "reject recipe declaring both owners enabled",
			recipeResult: bothOwnersRecipe,
			wantConflict: true,
		},
		{
			name: "allow unrelated workload-map chart with an image binding and a Run:ai chart binding",
			recipeResult: &recipe.RecipeResult{
				ComponentRefs: []recipe.ComponentRef{unrelatedWorkloadMap, runai},
				Metadata: recipe.RecipeResultMetadata{Artifacts: &artifact.Provenance{Applied: []artifact.Applied{
					{Image: &artifact.Image{Targets: []artifact.Target{{Component: workloadMap.Name}}}},
					{Chart: &artifact.Chart{Component: runai.Name}},
				}}},
			},
		},
		{
			name: "allow both declared when runai-cluster is disabled in recipe",
			recipeResult: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{
				workloadMap, disabledRunai,
			}},
		},
		{
			name: "allow both declared when workload-map is disabled in recipe",
			recipeResult: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{
				disabledWorkloadMap, runai,
			}},
		},
		{
			name:         "allow both declared when runai alias disables runai-cluster",
			recipeResult: bothOwnersRecipe,
			bundleConfig: config.NewConfig(config.WithValueOverrides(map[string]map[string]string{"runai": {"enabled": "false"}})),
		},
		{
			name:         "allow both declared when workloadmap alias disables workload-map",
			recipeResult: bothOwnersRecipe,
			bundleConfig: config.NewConfig(config.WithValueOverrides(map[string]map[string]string{"workloadmap": {"enabled": "false"}})),
		},
		{
			name:         "workload-map-only bundle rejects both owners declared in recipe",
			recipeResult: workloadMapSubset,
			bundleConfig: config.NewConfig(config.WithBundlers([]string{"workload-map"})),
			wantConflict: true,
		},
		{
			name:         "runai-only bundle rejects both owners declared in recipe",
			recipeResult: runaiSubset,
			bundleConfig: config.NewConfig(config.WithBundlers([]string{"runai-cluster"})),
			wantConflict: true,
		},
		{
			name:         "allow workload-map-only bundle when runai alias disables runai-cluster",
			recipeResult: workloadMapSubset,
			bundleConfig: config.NewConfig(config.WithBundlers([]string{"workload-map"}), config.WithValueOverrides(map[string]map[string]string{"runai": {"enabled": "false"}})),
		},
		{
			name:         "allow runai-only bundle when workloadmap alias disables workload-map",
			recipeResult: runaiSubset,
			bundleConfig: config.NewConfig(config.WithBundlers([]string{"runai-cluster"}), config.WithValueOverrides(map[string]map[string]string{"workloadmap": {"enabled": "false"}})),
		},
		{
			name:         "reject bundle selecting both enabled owners",
			recipeResult: bothOwnersRecipe,
			bundleConfig: config.NewConfig(config.WithBundlers([]string{"workload-map", "runai-cluster"})),
			wantConflict: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			check := Get("CheckWorkloadMapKartaOwnership")
			if check == nil {
				t.Fatal("ownership check not registered")
			}
			componentName := "workload-map"
			if tt.recipeResult != nil {
				componentName = tt.recipeResult.ComponentRefs[0].Name
			}
			warnings, errs := check(context.Background(), componentName, tt.recipeResult, tt.bundleConfig, nil)
			if len(warnings) != 0 {
				t.Fatalf("unexpected warnings: %v", warnings)
			}
			if tt.wantConflict {
				if len(errs) != 1 {
					t.Fatalf("errors = %v, want one ownership error", errs)
				}
				errorstest.WantReportedCode(t, errs[0], aicrerrors.ErrCodeInvalidRequest)
			} else if len(errs) != 0 {
				t.Fatalf("unexpected errors: %v", errs)
			}
		})
	}
}
