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
	"io/fs"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/recipe"
)

// knativeServingKubeMinor is the oldest Kubernetes minor the Serving release
// in recipes/components/knative-serving/values.yaml starts on. Serving checks
// the cluster version when it starts and exits below this (see "Enabling
// Knative Serving" in docs/user/component-catalog.md). Re-read it with every
// knative-operator bump.
const knativeServingKubeMinor = 34

// TestKnativeAdoptingOverlaysClearServingK8sFloor asserts every overlay that
// declares knative-serving also declares a Kubernetes floor Serving can start
// on. The floor has to sit on the adopting overlay itself: constraints merge
// by name with the later overlay winning, and the H100 inference bases admit
// 1.32, so an adopting overlay without its own floor validates clean against
// a cluster where the Serving controller exits.
func TestKnativeAdoptingOverlaysClearServingK8sFloor(t *testing.T) {
	t.Parallel()

	efs := recipe.GetEmbeddedFS()

	var checked int
	err := fs.WalkDir(efs, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".yaml") || !strings.Contains(path, "overlays/") {
			return nil
		}
		raw, readErr := efs.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		var metadata recipe.RecipeMetadata
		if decodeErr := yaml.Unmarshal(raw, &metadata); decodeErr != nil {
			t.Errorf("%s: could not decode recipe metadata: %v", path, decodeErr)
			return nil
		}
		adopts := false
		for i := range metadata.Spec.ComponentRefs {
			ref := &metadata.Spec.ComponentRefs[i]
			if ref.Name == "knative-serving" && ref.IsEnabled() {
				adopts = true
			}
		}
		if !adopts {
			return nil
		}
		checked++

		decls, declErr := collectK8sFloorDeclarations(path, raw)
		if declErr != nil {
			t.Errorf("%s: could not decode recipe metadata: %v", path, declErr)
			return nil
		}
		var floors []k8sFloorDeclaration
		for _, decl := range decls {
			if decl.location == "spec.constraints" {
				floors = append(floors, decl)
			}
		}
		if len(floors) == 0 {
			t.Errorf("%s declares knative-serving but no spec.constraints %s; "+
				"the floor it inherits may admit a cluster Serving exits on",
				path, k8sServerVersionConstraint)
			return nil
		}
		for _, decl := range floors {
			if proveErr := proveExpressionClearsFloor(decl.value, knativeServingKubeMinor); proveErr != nil {
				t.Errorf("%s declares %s %q, which does not clear Knative Serving's 1.%d floor: %v",
					path, k8sServerVersionConstraint, decl.value, knativeServingKubeMinor, proveErr)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking embedded recipes: %v", err)
	}

	// Fail closed on a vacuous pass: if nothing matched, the guard is inert.
	if checked == 0 {
		t.Fatal("no overlay declares knative-serving, so this guard is vacuous. " +
			"Either the component was renamed or it left every stock overlay.")
	}
}
