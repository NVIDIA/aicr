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

package v1

import (
	"context"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"gopkg.in/yaml.v3"
)

func TestCheckPoolValidationSupported(t *testing.T) {
	type testCase struct {
		name   string
		ref    recipe.ComponentRef
		reject bool
	}
	tests := make([]testCase, 0, 16)
	tests = append(tests, []testCase{
		{"legacy", recipe.ComponentRef{Name: "gpu-operator"}, false},
		{"legacy selected driver", recipe.ComponentRef{Name: "gpu-operator", ManifestFiles: []string{"components/gpu-operator/manifests/nvidia-driver.yaml"}}, false},
		{"unrelated custom value", recipe.ComponentRef{Name: "custom-chart", Overrides: map[string]any{"poolConfiguration": true}}, false},
		{"empty declaration", recipe.ComponentRef{Name: "gpu-operator", Overrides: map[string]any{"poolConfiguration": map[string]any{}}}, true},
		{"null declaration", recipe.ComponentRef{Name: "network-operator", Overrides: map[string]any{"poolConfiguration": nil}}, true},
		{"malformed declaration", recipe.ComponentRef{Name: "rdma-modules", Overrides: map[string]any{"poolConfiguration": false}}, true},
		{"one pool", recipe.ComponentRef{Name: "sriov-ib-networks", Overrides: map[string]any{"poolConfiguration": map[string]any{"pools": []any{map[string]any{"name": "one"}}}}}, true},
		{"disabled pool consumer", recipe.ComponentRef{Name: "gpu-operator", Overrides: map[string]any{"poolConfiguration": map[string]any{}, "enabled": false}}, true},
	}...)
	for _, name := range []string{
		"components/gpu-operator/manifests/nvke-pool-drivers.yaml",
		"components/network-operator/manifests/nic-cluster-policy-nvke-pools.yaml",
		"components/rdma-modules/manifests/nvke-pools.yaml",
		"components/sriov-ib-networks/manifests/nvke-pools.yaml",
	} {
		tests = append(tests, testCase{name, recipe.ComponentRef{Name: "legacy-experiment", ManifestFiles: []string{name}}, true})
		tests = append(tests, testCase{"pre/" + name, recipe.ComponentRef{Name: "legacy-experiment", PreManifestFiles: []string{name}, ValuesFile: "pool-values.yaml"}, true})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{tt.ref}}
			data, err := yaml.Marshal(original)
			if err != nil {
				t.Fatal(err)
			}
			var saved recipe.RecipeResult
			if err = yaml.Unmarshal(data, &saved); err != nil {
				t.Fatal(err)
			}
			err = CheckPoolValidationSupported(t.Context(), saved.ComponentRefs)
			if !tt.reject {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatal("pool mode was accepted for validation")
			}
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			if !strings.Contains(err.Error(), "multi-pool validation is not yet supported") {
				t.Fatal(err)
			}
			input, err := ToValidationInputWithContext(t.Context(), &saved)
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			if input != nil {
				t.Fatal("unsupported recipe produced a validation input")
			}
		})
	}
	//nolint:staticcheck // SA1012: nil context is the invalid input under test.
	if err := CheckPoolValidationSupported(nil, nil); err == nil {
		t.Fatal("nil context accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := CheckPoolValidationSupported(ctx, []recipe.ComponentRef{{Name: "gpu-operator"}}); err == nil {
		t.Fatal("canceled context accepted")
	}
}

func TestTypedPoolValidationGuardWithoutRenderMarkers(t *testing.T) {
	rec := &recipe.RecipeResult{Configuration: &recipe.RecipeConfiguration{Pools: &recipe.PoolConfiguration{}}}
	if err := CheckPoolValidationSupported(t.Context(), nil, rec.Configuration); err == nil {
		t.Fatal("typed pools bypassed validation guard")
	}
	input := ToValidationInput(rec)
	if input.PoolConfiguration == nil {
		t.Fatal("direct conversion dropped pool declaration")
	}
	if _, err := ToValidationInputWithContext(t.Context(), rec); err == nil {
		t.Fatal("context conversion accepted pools")
	}
}
