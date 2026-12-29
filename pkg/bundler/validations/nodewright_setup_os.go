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
	"fmt"
	"log/slog"
	"slices"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/constraints/expr"
	"aicr.run/pkg/recipe"
)

// nodewrightTuningManifest runs the nvidia-setup packages on EKS and AKS. On
// EKS their kernel catalog has an entry for Ubuntu 24.04 only.
const nodewrightTuningManifest = "components/nodewright-customizations/manifests/tuning.yaml"

// nodewrightSetupOSConstraints are the recipe constraints that pin the OS
// nvidia-setup supports on EKS.
var nodewrightSetupOSConstraints = map[string]string{
	"OS.release.ID":         "ubuntu",
	"OS.release.VERSION_ID": "24.04",
}

// CheckNodewrightSetupOS reports a component that deploys
// nodewrightTuningManifest from a recipe that does not pin Ubuntu 24.04. The
// recipe then also accepts nodes on which the setup packages fail. The registry
// scopes it to EKS and wires it as a warning, because the bundler cannot tell
// which OS the nodes run.
func CheckNodewrightSetupOS(_ context.Context, componentName string, recipeResult *recipe.RecipeResult, bundlerConfig *config.Config, conditions map[string][]string) ([]string, []error) {
	if recipeResult == nil || !checkConditions(recipeResult, conditions) {
		return nil, nil
	}
	ref := recipeResult.GetComponentRef(componentName)
	if ref == nil || !slices.Contains(ref.ManifestFiles, nodewrightTuningManifest) {
		return nil, nil
	}
	if componentDisabled(ref, bundlerConfig, componentOverrideKeys(componentName, recipeResult.DataProvider())) {
		return nil, nil
	}
	if pinsNodewrightSetupOS(recipeResult.Constraints) {
		return nil, nil
	}

	msg := fmt.Sprintf("%s runs nvidia-setup, which supports only Ubuntu 24.04 on EKS, "+
		"but the recipe does not require that OS", componentName)
	slog.Warn(msg, logKeyComponent, componentName, "conditions", conditions)
	return []string{msg}, nil
}

// pinsNodewrightSetupOS reports whether constraints require exactly the OS in
// nodewrightSetupOSConstraints. A range such as ">= 24.04" does not.
func pinsNodewrightSetupOS(constraints []recipe.Constraint) bool {
	for name, want := range nodewrightSetupOSConstraints {
		if !slices.ContainsFunc(constraints, func(c recipe.Constraint) bool {
			return c.Name == name && requiresExactly(c.Value, want)
		}) {

			return false
		}
	}
	return true
}

// requiresExactly reports whether a constraint value is want alone, with or
// without an equality operator.
func requiresExactly(value, want string) bool {
	parsed, err := expr.ParseConstraintExpression(value)
	if err != nil {
		return false
	}
	return parsed.Value == want && (parsed.Operator == expr.OperatorExact || parsed.Operator == expr.OperatorEQ)
}
