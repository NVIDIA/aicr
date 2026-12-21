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

package mirror

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/helm/helmtest"
	"aicr.run/pkg/recipe"
)

// Discovery keeps where each image came from, so an assessment can tell a
// controller from a hook. mirror list's own output does not change.
func TestDiscoverRecordsImageUses(t *testing.T) {
	rec := &recipe.RecipeResult{
		APIVersion: recipe.RecipeResultAPIVersion,
		ComponentRefs: []recipe.ComponentRef{{
			Name: "gpu-operator", Type: recipe.ComponentTypeHelm,
			Source: "oci://ghcr.io/nvidia", Chart: "gpu-operator", Version: "v25.3.0",
		}},
	}
	renderer := &helmtest.MockRenderer{Rendered: map[string][]byte{"gpu-operator": []byte(`
apiVersion: apps/v1
kind: Deployment
metadata:
  name: controller
spec:
  template:
    spec:
      containers:
      - name: manager
        image: ghcr.io/example/operator:v1
---
apiVersion: batch/v1
kind: Job
metadata:
  name: cleanup
  annotations:
    helm.sh/hook: pre-delete
spec:
  template:
    spec:
      containers:
      - name: kubectl
        image: docker.io/alpine/kubectl:1.36.2
`)}}
	list, err := NewLister(WithHelmRenderer(renderer)).Discover(t.Context(), rec)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	ci := list.Components[0]
	for img, want := range map[string]ImageUse{
		"ghcr.io/example/operator:v1":     {Source: SourceChart, ImageUse: bom.ImageUse{Kind: "Deployment", Name: "controller"}},
		"docker.io/alpine/kubectl:1.36.2": {Source: SourceChart, ImageUse: bom.ImageUse{Kind: "Job", Name: "cleanup", Hook: "pre-delete"}},
	} {
		if !slices.Contains(ci.Uses[img], want) {
			t.Errorf("uses of %s = %+v, want %+v among them", img, ci.Uses[img], want)
		}
	}
	for _, img := range ci.Images {
		if len(ci.Uses[img]) == 0 {
			t.Errorf("image %s has no recorded use", img)
		}
	}
	blob, err := json.Marshal(list)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(blob), "Deployment") {
		t.Errorf("mirror list output now carries uses: %s", blob)
	}
}
