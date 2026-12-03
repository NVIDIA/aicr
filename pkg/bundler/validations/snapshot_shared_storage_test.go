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
	"testing"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/recipe"
)

func TestCheckSnapshotSharedStorageClass(t *testing.T) {
	t.Parallel()

	const snapshot = "snapshot"
	result := func(overrides map[string]any) *recipe.RecipeResult {
		return &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{Name: snapshot, Overrides: overrides}}}
	}
	pvc := func(fields map[string]any) map[string]any {
		return map[string]any{"storage": map[string]any{"pvc": fields}}
	}
	set := func(path, value string) config.Option {
		return config.WithValueOverrides(map[string]map[string]string{snapshot: {path: value}})
	}
	typed := func(path string, value any) config.Option {
		return config.WithValueOverridesTypedPaths([]config.TypedComponentPath{{Component: snapshot, Path: path, Value: value}})
	}
	shared := config.WithSharedStorageClass("rwx")
	warning := "--shared-storage-class <class>"

	tests := []struct {
		name        string
		rr          *recipe.RecipeResult
		opts        []config.Option
		wantWarning bool
	}{
		{name: "nil recipe"},
		{name: "no snapshot component", rr: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{Name: "gpu-operator"}}}},
		{name: "no class warns", rr: result(nil), wantWarning: true},
		{name: "snapshot disabled", rr: result(nil), opts: []config.Option{set("enabled", "false")}},
		{name: "--shared-storage-class names one", rr: result(nil), opts: []config.Option{shared}},
		{name: "values name one", rr: result(pvc(map[string]any{"storageClass": "rwx"}))},
		{name: "--set names one", rr: result(nil), opts: []config.Option{set(snapshotPVCClassPath, "rwx")}},
		{name: "an empty class in values warns", rr: result(pvc(map[string]any{"storageClass": " "})), wantWarning: true},
		{name: "an empty --set beats --shared-storage-class", rr: result(nil),
			opts: []config.Option{shared, set(snapshotPVCClassPath, "")}, wantWarning: true},
		{name: "--set-json clears the injected class", rr: result(nil),
			opts: []config.Option{shared, typed(snapshotPVCClassPath, "")}, wantWarning: true},
		{name: "an existing claim needs no class", rr: result(pvc(map[string]any{"create": false}))},
		{name: "an existing claim by --set", rr: result(nil), opts: []config.Option{set(snapshotPVCCreatePath, "false")}},
		{name: "create true still warns", rr: result(pvc(map[string]any{"create": true})), wantWarning: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			warnings, errs := CheckSnapshotSharedStorageClass(t.Context(), snapshot, tt.rr, config.NewConfig(tt.opts...), nil)
			if len(errs) > 0 {
				t.Fatalf("errors = %v, want none", errs)
			}
			wantWarnings := []string(nil)
			if tt.wantWarning {
				wantWarnings = []string{warning}
			}
			assertDatastoreFindings(t, "warning", warnings, wantWarnings)
		})
	}
}
