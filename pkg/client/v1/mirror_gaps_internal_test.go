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
	stderrors "errors"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/mirror"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
)

func TestMirrorInventoryIncompleteError(t *testing.T) {
	errWarned := errors.New(errors.ErrCodeUnavailable, "chart unreachable")
	errEnforced := errors.New(errors.ErrCodeNotFound, "manifest missing")
	inventory := func(gaps ...mirror.Gap) *MirrorInventory {
		list := &mirror.MirrorList{Components: []mirror.ComponentImages{{Component: "complete"}}}
		for _, gap := range gaps {
			list.Components = append(list.Components, mirror.ComponentImages{Component: "op", Gaps: []mirror.Gap{gap}})
		}
		return wrapMirrorList(list)
	}
	warned, enforced := mirror.Gap{Err: errWarned}, mirror.Gap{Err: errEnforced, Enforced: true}
	tests := []struct {
		name       string
		inventory  *MirrorInventory
		want       []error // what the default error wraps, no error when empty
		wantStrict []error // what the strict one wraps
	}{
		{"no gap", inventory(), nil, nil},
		{"gap that is not enforced", inventory(warned), nil, []error{errWarned}},
		{"enforced gap", inventory(enforced), []error{errEnforced}, []error{errEnforced}},
		{"both", inventory(warned, enforced), []error{errEnforced}, []error{errWarned, errEnforced}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for strict, want := range map[bool][]error{false: tt.want, true: tt.wantStrict} {
				err := tt.inventory.IncompleteError(strict)
				if len(want) == 0 {
					if err != nil {
						t.Errorf("IncompleteError(%t) = %v, want nil", strict, err)
					}
					continue
				}
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "the image list is incomplete")
				for _, cause := range []error{errWarned, errEnforced} {
					if got := stderrors.Is(err, cause); got != slices.Contains(want, cause) {
						t.Errorf("IncompleteError(%t) = %v, wraps %v = %t, want %t", strict, err, cause, got, !got)
					}
				}
			}
		})
	}

	var none *MirrorInventory
	errorstest.WantError(t, none.IncompleteError(false), errors.ErrCodeInvalidRequest, "nil")
}

// TestMirrorInventoryReturnsGaps checks that a gap is no error of the call,
// enforced or not, and reaches the inventory with its component named.
func TestMirrorInventoryReturnsGaps(t *testing.T) {
	const manifest = "components/op/manifests/op.yaml"
	rec := newRecipeResultForBundleTest(nil, []recipe.ComponentRef{
		{Name: "op", Type: recipe.ComponentTypeHelm, ManifestFiles: []string{manifest}},
		{Name: "kustomized", Type: recipe.ComponentTypeKustomize,
			Source: "https://github.com/example/op", Path: "deploy", Tag: "v1.0.0"},
	}, nil)
	rec.internal.BindDataProvider(providertest.NewMap(map[string][]byte{
		"registry.yaml": []byte(providertest.EmptyRegistryYAML),
	}))

	got, err := newClientForBundleTest(t).MirrorInventory(t.Context(), rec)
	if err != nil {
		t.Fatalf("MirrorInventory() error = %v", err)
	}
	for i, enforced := range []bool{true, false} {
		c := got.Components[i]
		if len(c.Gaps) != 1 || c.Gaps[0].Enforced != enforced || !strings.Contains(c.Gaps[0].Err.Error(), `component "`+c.Component+`"`) {
			t.Errorf("gaps of %s = %+v, want one with enforced = %t", c.Component, c.Gaps, enforced)
		}
	}
	errorstest.WantError(t, got.IncompleteError(false), errors.ErrCodeInvalidRequest, manifest)
}
