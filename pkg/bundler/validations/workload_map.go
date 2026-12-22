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
	"path"

	"aicr.run/pkg/bundler/config"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
)

// CheckWorkloadMapKartaOwnership rejects the known charts that share the Karta CRD.
// The standalone chart's CRD upgrade hook runs even with its operator disabled.
func CheckWorkloadMapKartaOwnership(_ context.Context, _ string, result *recipe.RecipeResult, cfg *config.Config, conditions map[string][]string) ([]string, []error) {
	if result == nil || !checkConditions(result, conditions) {
		return nil, nil
	}
	declared := declaredUnionView(result)
	// Match the embedded catalog's chart names across mirrors. Inventory
	// bindings can also change the chart name while keeping the same archive.
	registry, err := recipe.GetComponentRegistry()
	if err != nil {
		return nil, []error{aicrerrors.PropagateOrWrap(err, aicrerrors.ErrCodeInternal, "load catalog chart identities for Karta ownership")}
	}
	for _, name := range []string{"workload-map", "runai-cluster"} {
		ref := declared.GetComponentRef(name)
		if ref == nil || !ref.HasExternalChart() {
			return nil, nil
		}
		known := recipe.ComponentRef{Name: name}
		known.ApplyRegistryDefaults(registry.Get(name))
		if path.Base(ref.EffectiveChart()) != known.EffectiveChart() && !hasAppliedKartaChartBinding(declared, name) {
			return nil, nil
		}
		if componentDisabled(ref, cfg, componentOverrideKeys(name, declared.DataProvider())) {
			return nil, nil
		}
	}
	return nil, []error{aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
		"workload-map and runai-cluster both install kartas.run.ai; omit workload-map when Run:ai already provides Karta until shared CRD ownership is supported")}
}

func hasAppliedKartaChartBinding(result *recipe.RecipeResult, component string) bool {
	provenance := result.Metadata.Artifacts
	if provenance == nil {
		return false
	}
	for _, applied := range provenance.Applied {
		if applied.Chart != nil && applied.Chart.Component == component {
			return true
		}
	}
	return false
}
