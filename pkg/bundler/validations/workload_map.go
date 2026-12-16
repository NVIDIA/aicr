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
	"slices"

	"aicr.run/pkg/bundler/config"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
)

// CheckWorkloadMapKartaOwnership rejects two charts owning the shared Karta CRD.
// The standalone chart's CRD upgrade hook runs even with its operator disabled.
func CheckWorkloadMapKartaOwnership(_ context.Context, componentName string, result *recipe.RecipeResult, cfg *config.Config, conditions map[string][]string) ([]string, []error) {
	if result == nil || !checkConditions(result, conditions) {
		return nil, nil
	}
	for _, name := range []string{componentName, "runai-cluster"} {
		ref := result.GetComponentRef(name)
		if ref == nil || componentDisabled(ref, cfg, componentOverrideKeys(name, result.DataProvider())) {
			return nil, nil
		}
		if cfg != nil && len(cfg.Bundlers()) > 0 && !slices.Contains(cfg.Bundlers(), name) {
			return nil, nil
		}
	}
	return nil, []error{aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
		"workload-map and runai-cluster both install kartas.run.ai; omit workload-map when Run:ai already provides Karta until shared CRD ownership is supported")}
}
