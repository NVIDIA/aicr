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

package recipe_test

import (
	"context"
	"maps"
	"slices"
	"testing"

	"aicr.run/pkg/recipe"
)

// robustControllerComponents are the components the robust-controller
// conformance check can exercise. CheckRobustController in
// validators/conformance/robust_controller_check.go validates the first of
// these the recipe enables and skips with component-not-in-recipe otherwise.
// Keep the two lists in step.
var robustControllerComponents = []string{"kubeflow-trainer", "dynamo-platform"}

// robustControllerSkipOnlyLeaves are the leaves known to declare
// robust-controller without a component it validates. The -nim leaves carry
// the NIM operator, which the check has no path for; the v1.35 nim-eks CNCF
// submission evidences robust_controller through that operator by hand, so
// whether they drop the check or the check learns the NIM operator is open.
// The list may only shrink: an entry that stops violating fails the guard.
var robustControllerSkipOnlyLeaves = map[string]bool{
	"h100-eks-ubuntu-inference-nim":         true,
	"ocp-inference-nim":                     true,
	"rtx-pro-6000-eks-ubuntu-inference-nim": true,
}

// TestRobustControllerDeclaredOnlyWhereItCanRun requires every stock leaf
// that declares the robust-controller conformance check to enable a component
// the check can validate. Without one the check can only skip, so the leaf's
// declared conformance coverage overstates what runs (#4230). Conformance
// checks union with the parent overlay's, so the guard reads the resolved
// recipe rather than the leaf file.
func TestRobustControllerDeclaredOnlyWhereItCanRun(t *testing.T) {
	const check = "robust-controller"

	leaves, err := recipe.ResolveLeaves(context.Background(), recipe.ResolveLeavesOptions{Version: "robust-controller-coverage-guard"})
	if err != nil {
		t.Fatalf("ResolveLeaves: %v", err)
	}
	remaining := maps.Clone(robustControllerSkipOnlyLeaves)
	var declaring []string
	for _, leaf := range leaves {
		if leaf.Err != nil || leaf.Result == nil {
			continue // TestCatalogParityGolden reports resolution failures
		}
		v := leaf.Result.Validation
		if v == nil || v.Conformance == nil || !slices.Contains(v.Conformance.Checks, check) {
			continue
		}
		declaring = append(declaring, leaf.Entry.Name)
		runnable := slices.ContainsFunc(robustControllerComponents, func(name string) bool {
			ref := leaf.Result.GetComponentRef(name)
			return ref != nil && ref.IsEnabled()
		})
		switch known := robustControllerSkipOnlyLeaves[leaf.Entry.Name]; {
		case !runnable && !known:
			t.Errorf("%s declares conformance check %s but enables none of %v, so the check can only skip; drop the check or add a component it validates",
				leaf.Entry.Name, check, robustControllerComponents)
		case runnable && known:
			t.Errorf("%s now enables a component %s validates; remove it from robustControllerSkipOnlyLeaves", leaf.Entry.Name, check)
		}
		delete(remaining, leaf.Entry.Name)
	}
	for name := range remaining {
		t.Errorf("%s is in robustControllerSkipOnlyLeaves but no longer declares %s (or no longer resolves); remove the entry", name, check)
	}
	// The Kubeflow and Dynamo leaves declare the check; a guard that matches
	// none of them is reading the wrong field, not passing.
	if len(declaring) < 10 {
		t.Fatalf("guard matched %d leaves declaring %s %v, want at least 10; the check lookup is wrong", len(declaring), check, declaring)
	}
}
