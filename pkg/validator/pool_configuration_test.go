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

package validator

import (
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	v1 "aicr.run/pkg/validator/v1"
)

func TestPoolConfigurationRejectedBeforeValidation(t *testing.T) {
	input := v1.ToValidationInput(&recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{
		{Name: "gpu-operator", Overrides: map[string]any{"poolConfiguration": map[string]any{}}},
	}})
	for _, offline := range []bool{false, true} {
		v := New(WithNoCluster(offline))
		results, err := v.ValidatePhases(t.Context(), []Phase{PhasePerformance}, input, nil)
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		if results != nil {
			t.Fatal("unsupported recipe produced phase results")
		}
		result, err := v.ValidatePhase(t.Context(), PhaseConformance, input, nil)
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		if result != nil {
			t.Fatal("unsupported recipe produced a phase result")
		}
	}
}
