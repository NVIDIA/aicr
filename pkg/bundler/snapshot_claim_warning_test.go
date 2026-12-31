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

package bundler

import (
	"strings"
	"testing"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
)

// TestMake_SnapshotClaimWarningReadsBundledValues: the checkpoint-claim
// warning judges the values the bundle emits, so a valid sequence of value
// flags never fails the bundle, and --shared-storage-class, --set and
// --set-json count exactly as the bundler applied them.
func TestMake_SnapshotClaimWarningReadsBundledValues(t *testing.T) {
	const snapshot = "snapshot"
	set := func(path, value string) config.Option {
		return config.WithValueOverrides(map[string]map[string]string{snapshot: {path: value}})
	}
	setJSON := func(paths ...config.TypedComponentPath) config.Option {
		return config.WithValueOverridesTypedPaths(paths)
	}

	tests := []struct {
		name        string
		opts        []config.Option
		wantWarning bool
	}{
		{name: "no class warns", wantWarning: true},
		{name: "a --set-json null after a --set into the same map", opts: []config.Option{
			set("operator.nodeSelector.pool", "system"),
			setJSON(config.TypedComponentPath{Component: snapshot, Path: "operator.nodeSelector", Value: nil}),
		}, wantWarning: true},
		{name: "--shared-storage-class names one", opts: []config.Option{config.WithSharedStorageClass("rwx")}},
		{name: "--set names one", opts: []config.Option{set("storage.pvc.storageClass", "rwx")}},
		{name: "--set-json clears the shared class", opts: []config.Option{
			config.WithSharedStorageClass("rwx"),
			setJSON(config.TypedComponentPath{Component: snapshot, Path: "storage.pvc.storageClass", Value: ""}),
		}, wantWarning: true},
		{name: "an existing claim by --set", opts: []config.Option{set("storage.pvc.create", "false")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := snapshotClaimWarned(t, snapshotRecipe(), tt.opts...); got != tt.wantWarning {
				t.Errorf("claim warning = %v, want %v", got, tt.wantWarning)
			}
		})
	}
}

// A --data registry that redefines snapshot without sharedStorageClassPaths
// keeps --shared-storage-class out of the bundle, so the claim still warns.
func TestMake_SnapshotClaimWarningDataRegistryWithoutSharedPaths(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{recipe.RegistryFileName: []byte(`apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: snapshot
    displayName: Snapshot
    class: ops
    helm:
      defaultRepository: oci://ghcr.io/ai-dynamo/snapshot
      defaultChart: snapshot
      defaultVersion: "0.2.0"
      defaultNamespace: snapshot
    validations:
      - function: CheckSnapshotSharedStorageClass
        severity: warning
`)})
	layered, err := recipe.NewLayeredDataProvider(t.Context(), recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "."),
		recipe.LayeredProviderConfig{ExternalDir: dir})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	rr := snapshotRecipe()
	rr.BindDataProvider(layered)
	if !snapshotClaimWarned(t, rr, config.WithSharedStorageClass("rwx")) {
		t.Error("claim warning = false, want true: the registry gives --shared-storage-class no path")
	}
}

func snapshotRecipe() *recipe.RecipeResult {
	return &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		Criteria:   closedWorldRecipeResult().Criteria,
		ComponentRefs: []recipe.ComponentRef{{
			Name:       "snapshot",
			Namespace:  "snapshot",
			Chart:      "snapshot",
			Type:       "helm",
			Source:     "oci://ghcr.io/ai-dynamo/snapshot",
			Version:    "0.2.0",
			ValuesFile: "components/snapshot/values.yaml",
		}},
		DeploymentOrder: []string{"snapshot"},
	}
}

// snapshotClaimWarned bundles rr and reports whether the deployment notes
// carry the checkpoint-claim warning.
func snapshotClaimWarned(t *testing.T, rr *recipe.RecipeResult, opts ...config.Option) bool {
	t.Helper()
	b, err := New(WithConfig(config.NewConfig(opts...)))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	out, err := b.Make(t.Context(), rr, t.TempDir())
	if err != nil {
		t.Fatalf("Make() error = %v", err)
	}
	for _, note := range out.Deployment.Notes {
		if strings.Contains(note, "the checkpoint store is a ReadWriteMany claim with no StorageClass") {
			return true
		}
	}
	return false
}
