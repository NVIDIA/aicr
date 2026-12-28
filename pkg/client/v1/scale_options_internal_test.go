// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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
	"maps"
	"testing"

	"aicr.run/pkg/validator"
)

// TestScaleOptionsReachTheValidator pins the facade's only forwarding hop for
// the scale run options. Nothing downstream of the CLI can catch a selector
// that is dropped here: the run would place its disruptive runner wherever the
// scheduler likes while the caller believes it confined it. Routing the value
// into NodeSelector instead is the other half — the scale preflight rejects
// that field, so the swap turns a correct call into INVALID_REQUEST.
func TestScaleOptionsReachTheValidator(t *testing.T) {
	selector := map[string]string{"pool": "cpu"}
	v := validator.New(validateOptionsFromConfig(buildValidateConfig([]ValidateOption{
		WithValidationScaleRunnerNodeSelector(selector),
		WithValidationScaleEnvironment("lab-a"),
	}))...)

	if !maps.Equal(v.ScaleRunnerNodeSelector, selector) {
		t.Errorf("ScaleRunnerNodeSelector = %v, want %v", v.ScaleRunnerNodeSelector, selector)
	}
	if len(v.NodeSelector) > 0 {
		t.Errorf("NodeSelector = %v, want empty: the runner selector must not land on the validator's own", v.NodeSelector)
	}
	if v.ScaleEnvironment != "lab-a" {
		t.Errorf("ScaleEnvironment = %q, want %q", v.ScaleEnvironment, "lab-a")
	}
}
