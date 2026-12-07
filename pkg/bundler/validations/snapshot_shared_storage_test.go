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
	"strings"
	"testing"

	"aicr.run/pkg/bundler/config"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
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
	dynamic := func(path string) config.Option {
		return config.WithDynamicValues(map[string][]string{snapshot: {path}})
	}
	shared := config.WithSharedStorageClass("rwx")
	warning := "--shared-storage-class <class>"
	noClass := "the checkpoint store is a ReadWriteMany claim with no StorageClass"
	createDeferred := "storage.pvc.create is deferred to install time with --dynamic"

	tests := []struct {
		name        string
		rr          *recipe.RecipeResult
		opts        []config.Option
		nilConfig   bool
		wantWarning bool
		warnText    string
		wantErr     string
		wantCode    aicrerrors.ErrorCode
	}{
		{name: "nil recipe"},
		{name: "no snapshot component", rr: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{Name: "gpu-operator"}}}},
		{name: "no class warns", rr: result(nil), wantWarning: true,
			warnText: "--set snapshot:storage.pvc.create=false --set snapshot:storage.pvc.name=<claim>"},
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
		{name: "--dynamic class", rr: result(nil), opts: []config.Option{dynamic(snapshotPVCClassPath)}},
		{name: "--dynamic create warns as if true", rr: result(nil), opts: []config.Option{dynamic(snapshotPVCCreatePath)},
			wantWarning: true, warnText: createDeferred},
		{name: "--dynamic create overrides an existing claim", rr: result(pvc(map[string]any{"create": false})),
			opts: []config.Option{dynamic(snapshotPVCCreatePath)}, wantWarning: true, warnText: createDeferred},
		{name: "--dynamic under create still warns", rr: result(nil), opts: []config.Option{dynamic(snapshotPVCCreatePath + ".x")},
			wantWarning: true, warnText: noClass},
		{name: "--dynamic under create keeps an existing claim", rr: result(pvc(map[string]any{"create": false})),
			opts: []config.Option{dynamic(snapshotPVCCreatePath + ".x")}},
		{name: "--dynamic under the class still warns", rr: result(nil), opts: []config.Option{dynamic(snapshotPVCClassPath + ".x")},
			wantWarning: true, warnText: noClass},
		{name: "--dynamic parent of the class", rr: result(nil), opts: []config.Option{dynamic("storage.pvc")}},
		{name: "--dynamic grandparent of the class", rr: result(nil), opts: []config.Option{dynamic("storage")}},
		{name: "--dynamic sibling still warns", rr: result(nil), opts: []config.Option{dynamic("storage.pvc.size")}, wantWarning: true},
		{name: "nil config, no class warns", rr: result(nil), nilConfig: true, wantWarning: true},
		{name: "nil config, values name one", rr: result(pvc(map[string]any{"storageClass": "rwx"})), nilConfig: true},
		{name: "unresolvable values", rr: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{
			Name: snapshot, ValuesFile: "components/snapshot/does-not-exist.yaml"}}},
			wantErr: "components/snapshot/does-not-exist.yaml"},
		{name: "--dynamic does not hide unresolvable values", rr: &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{
			Name: snapshot, ValuesFile: "components/snapshot/does-not-exist.yaml"}}},
			opts: []config.Option{dynamic(snapshotPVCClassPath)}, wantErr: "components/snapshot/does-not-exist.yaml"},
		{name: "--set that cannot be applied", rr: result(pvc(map[string]any{"create": true})),
			opts: []config.Option{set(snapshotPVCCreatePath+".nested", "1")}, wantErr: "failed to apply --set overrides",
			wantCode: aicrerrors.ErrCodeInvalidRequest},
		{name: "--set-json that cannot be applied", rr: result(pvc(map[string]any{"create": true})),
			opts:     []config.Option{typed(snapshotPVCCreatePath+".nested", true)},
			wantErr:  "failed to apply --set-json/--set-file overrides",
			wantCode: aicrerrors.ErrCodeInvalidRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := config.NewConfig(tt.opts...)
			if tt.nilConfig {
				cfg = nil
			}
			warnings, errs := CheckSnapshotSharedStorageClass(t.Context(), snapshot, tt.rr, cfg, nil)
			if tt.wantErr != "" {
				if len(errs) != 1 || !strings.Contains(errs[0].Error(), tt.wantErr) {
					t.Fatalf("errors = %v, want one containing %q", errs, tt.wantErr)
				}
				if tt.wantCode != "" {
					errorstest.WantReportedCode(t, errs[0], tt.wantCode)
				}
				if len(warnings) > 0 {
					t.Errorf("warnings = %v, want none with an error", warnings)
				}
				return
			}
			if len(errs) > 0 {
				t.Fatalf("errors = %v, want none", errs)
			}
			wantWarnings := []string(nil)
			if tt.wantWarning {
				wantWarnings = []string{warning}
			}
			assertDatastoreFindings(t, "warning", warnings, wantWarnings)
			if tt.warnText != "" {
				assertDatastoreFindings(t, "warning", warnings, []string{tt.warnText})
			}
		})
	}
}

// A --data registry that redefines snapshot without sharedStorageClassPaths
// keeps --shared-storage-class out of the bundle, so the class it names does
// not count.
func TestCheckSnapshotSharedStorageClass_DataRegistryWithoutSharedPaths(t *testing.T) {
	t.Parallel()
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
`)})
	layered, err := recipe.NewLayeredDataProvider(recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "."),
		recipe.LayeredProviderConfig{ExternalDir: dir})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	rr := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{Name: "snapshot"}}}
	rr.BindDataProvider(layered)
	warnings, errs := CheckSnapshotSharedStorageClass(t.Context(), "snapshot", rr,
		config.NewConfig(config.WithSharedStorageClass("rwx")), nil)
	if len(errs) > 0 {
		t.Fatalf("errors = %v, want none", errs)
	}
	assertDatastoreFindings(t, "warning", warnings, []string{"--shared-storage-class <class>"})
}
