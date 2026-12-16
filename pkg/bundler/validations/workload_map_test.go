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

	"aicr.run/pkg/bundler/config"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
)

func TestCheckWorkloadMapKartaOwnership(t *testing.T) {
	both := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{Name: "workload-map"}, {Name: "runai-cluster"}}}
	tests := []struct {
		name      string
		result    *recipe.RecipeResult
		cfg       *config.Config
		wantError bool
	}{
		{name: "nil recipe"},
		{name: "standalone", result: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{Name: "workload-map"}}}},
		{name: "runai only", result: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{Name: "runai-cluster"}}}},
		{name: "both charts", result: both, wantError: true},
		{name: "runai disabled in recipe", result: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{
			{Name: "workload-map"}, {Name: "runai-cluster", Overrides: map[string]any{"enabled": false}},
		}}},
		{name: "standalone disabled in recipe", result: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{
			{Name: "workload-map", Overrides: map[string]any{"enabled": false}}, {Name: "runai-cluster"},
		}}},
		{name: "runai disabled by alias", result: both, cfg: config.NewConfig(config.WithValueOverrides(map[string]map[string]string{"runai": {"enabled": "false"}}))},
		{name: "standalone disabled by alias", result: both, cfg: config.NewConfig(config.WithValueOverrides(map[string]map[string]string{"workloadmap": {"enabled": "false"}}))},
		{name: "subset excludes runai", result: both, cfg: config.NewConfig(config.WithBundlers([]string{"workload-map"}))},
		{name: "subset excludes standalone", result: both, cfg: config.NewConfig(config.WithBundlers([]string{"runai-cluster"}))},
		{name: "subset includes both", result: both, cfg: config.NewConfig(config.WithBundlers([]string{"workload-map", "runai-cluster"})), wantError: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			check := Get("CheckWorkloadMapKartaOwnership")
			if check == nil {
				t.Fatal("ownership check not registered")
			}
			warnings, errs := check(context.Background(), "workload-map", tt.result, tt.cfg, nil)
			if len(warnings) != 0 {
				t.Fatalf("unexpected warnings: %v", warnings)
			}
			if tt.wantError {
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
