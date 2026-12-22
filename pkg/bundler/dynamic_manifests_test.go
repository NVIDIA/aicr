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
	"context"
	stderrors "errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
	"aicr.run/recipes"
)

const (
	dynamicManifestsEntries = "component: op\nmanifests:\n  - operatorImage: example.com/op/operator:1.0.0\n" +
		"    launched: [{image: example.com/op/initc:1.0.0, source: INIT_IMAGE env}]\n"
	dynamicChartsEntries = "component: op\ncharts:\n  - repository: https://charts.example.com\n    chart: op\n" +
		"    sourceVersion: 1.0.0\n    launched: [{image: example.com/op/initc:1.0.0, source: INIT_IMAGE env}]\n"
)

// readErrorProvider fails every read with err.
type readErrorProvider struct{ err error }

func (p readErrorProvider) ReadFile(context.Context, string) ([]byte, error) { return nil, p.err }

func (p readErrorProvider) WalkDir(context.Context, string, fs.WalkDirFunc) error { return p.err }

func (readErrorProvider) Source(path string) string { return "read-error:" + path }

func TestRejectFluxDynamicManifestOperator(t *testing.T) {
	manifestOnly := recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm, Namespace: "op-system",
		ManifestFiles: []string{"components/op/manifests/operator.yaml"}}
	withChart := manifestOnly
	withChart.Source = "https://charts.example.com"
	dynamic := map[string][]string{"op": {"nodeSelector", "image", "image"}}
	first := manifestOnly
	first.Name = "first"
	first.ManifestFiles = []string{"components/first/manifests/operator.yaml"}
	firstWithChart := first
	firstWithChart.Source = "https://charts.example.com"
	bothDynamic := map[string][]string{"first": {"image"}, "op": {"image"}}
	plainReadErr := stderrors.New("simulated read failure")

	tests := []struct {
		name     string
		canceled bool
		expired  bool
		first    *recipe.ComponentRef // a ref ahead of ref, in recipe order
		ref      recipe.ComponentRef
		file     string // images.yaml content, absent when empty
		readErr  error  // fails every read when set
		deployer config.DeployerType
		dynamic  map[string][]string
		wantCode errors.ErrorCode // empty when no error is expected
		wantMsg  string
	}{
		{name: "manifests entries of a manifest-only component under Flux", ref: manifestOnly,
			file: dynamicManifestsEntries, deployer: config.DeployerFlux, dynamic: dynamic,
			wantCode: errors.ErrCodeInvalidRequest,
			wantMsg: `--dynamic is not supported for component "op" (paths: image, nodeSelector) with deployer ` +
				`"flux". Its images.yaml has manifests entries`},
		{name: "first ref with no dynamic path", first: &first, ref: manifestOnly,
			file: dynamicManifestsEntries, deployer: config.DeployerFlux, dynamic: dynamic,
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `--dynamic is not supported for component "op"`},
		{name: "first ref with a chart", first: &firstWithChart, ref: manifestOnly,
			file: dynamicManifestsEntries, deployer: config.DeployerFlux, dynamic: bothDynamic,
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `--dynamic is not supported for component "op"`},
		{name: "first ref with no images.yaml", first: &first, ref: manifestOnly,
			file: dynamicManifestsEntries, deployer: config.DeployerFlux, dynamic: bothDynamic,
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `--dynamic is not supported for component "op"`},
		{name: "another deployer", ref: manifestOnly, file: dynamicManifestsEntries,
			deployer: config.DeployerHelm, dynamic: dynamic},
		{name: "component with a chart", ref: withChart, file: dynamicManifestsEntries,
			deployer: config.DeployerFlux, dynamic: dynamic},
		{name: "no images.yaml", ref: manifestOnly, deployer: config.DeployerFlux, dynamic: dynamic},
		{name: "file with no manifests entries", ref: manifestOnly, file: dynamicChartsEntries,
			deployer: config.DeployerFlux, dynamic: dynamic},
		{name: "dynamic path on another component", ref: manifestOnly, file: dynamicManifestsEntries,
			deployer: config.DeployerFlux, dynamic: map[string][]string{"other": {"image"}}},
		{name: "images.yaml that cannot be read", ref: manifestOnly, readErr: plainReadErr,
			deployer: config.DeployerFlux, dynamic: dynamic,
			wantCode: errors.ErrCodeInternal,
			wantMsg:  fmt.Sprintf("failed to read manifest file %q", "components/op/images.yaml")},
		{name: "read failure keeps the provider's code", ref: manifestOnly,
			readErr:  errors.New(errors.ErrCodeUnavailable, "catalog offline"),
			deployer: config.DeployerFlux, dynamic: dynamic,
			wantCode: errors.ErrCodeUnavailable, wantMsg: "catalog offline"},
		{name: "another deployer leaves images.yaml unread", ref: manifestOnly, readErr: plainReadErr,
			deployer: config.DeployerHelm, dynamic: dynamic},
		{name: "component with a chart leaves images.yaml unread", ref: withChart, readErr: plainReadErr,
			deployer: config.DeployerFlux, dynamic: dynamic},
		{name: "dynamic path on another component leaves images.yaml unread", ref: manifestOnly, readErr: plainReadErr,
			deployer: config.DeployerFlux, dynamic: map[string][]string{"other": {"image"}}},
		{name: "invalid images.yaml", ref: manifestOnly, file: "component: op\nbogus: 1\n",
			deployer: config.DeployerFlux, dynamic: dynamic,
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "parse declared images"},
		{name: "canceled context", canceled: true, ref: manifestOnly, file: dynamicManifestsEntries,
			deployer: config.DeployerFlux, dynamic: dynamic,
			wantCode: errors.ErrCodeCanceled, wantMsg: "read components/op/images.yaml"},
		{name: "expired context", expired: true, ref: manifestOnly, file: dynamicManifestsEntries,
			deployer: config.DeployerFlux, dynamic: dynamic,
			wantCode: errors.ErrCodeTimeout, wantMsg: "read components/op/images.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			if tt.canceled {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			if tt.expired {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer cancel()
			}
			var dp recipe.DataProvider = readErrorProvider{tt.readErr}
			if tt.readErr == nil {
				files := map[string][]byte{}
				if tt.file != "" {
					files["components/op/images.yaml"] = []byte(tt.file)
				}
				dp = providertest.NewMap(files)
			}
			rec := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{tt.ref}}
			if tt.first != nil {
				rec.ComponentRefs = []recipe.ComponentRef{*tt.first, tt.ref}
			}
			rec.BindDataProvider(dp)
			err := rejectFluxDynamicManifestOperator(ctx, rec, tt.deployer, tt.dynamic)
			if tt.wantCode == "" {
				if err != nil {
					t.Fatalf("rejectFluxDynamicManifestOperator() error = %v", err)
				}
				return
			}
			errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
			if strings.HasPrefix(tt.wantMsg, "--dynamic is not supported") {
				se, ok := stderrors.AsType[*errors.StructuredError](err)
				if !ok {
					t.Fatalf("error %v is not a StructuredError", err)
				}
				if got := se.Context[errCtxKeyComponent]; got != tt.ref.Name {
					t.Errorf("error context %s = %v, want %q", errCtxKeyComponent, got, tt.ref.Name)
				}
			}
		})
	}
}

// TestMake_FluxDynamicManifestOperator bundles through Make, which every CLI,
// REST and Go SDK bundle request reaches.
func TestMake_FluxDynamicManifestOperator(t *testing.T) {
	const name = "kubeflow-training-operator"
	tests := []struct {
		name    string
		images  string // images.yaml of the component, absent when empty
		wantMsg string // empty when the bundle is expected to build
	}{
		{name: "manifests entries are refused",
			images: "component: " + name + "\nmanifests:\n" +
				"  - operatorImage: ghcr.io/kubeflow/training-v1/training-operator:v1\n" +
				"    launched: [{image: docker.io/library/alpine:3.10, source: init container default}]\n",
			wantMsg: `--dynamic is not supported for component "kubeflow-training-operator" (paths: systemNodeSelector) ` +
				`with deployer "flux"`},
		{name: "no images.yaml keeps the dynamic values ConfigMap"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string][]byte{recipe.RegistryFileName: []byte(providertest.EmptyRegistryYAML)}
			if tt.images != "" {
				files["components/"+name+"/images.yaml"] = []byte(tt.images)
			}
			layered, err := recipe.NewLayeredDataProvider(recipe.NewEmbeddedDataProvider(recipes.FS, ""),
				recipe.LayeredProviderConfig{ExternalDir: providertest.WriteDir(t, files)})
			if err != nil {
				t.Fatalf("NewLayeredDataProvider() error = %v", err)
			}
			rec := &recipe.RecipeResult{
				APIVersion: recipe.RecipeResultAPIVersion,
				Kind:       "Recipe",
				ComponentRefs: []recipe.ComponentRef{{Name: name, Type: recipe.ComponentTypeHelm, Namespace: "kubeflow",
					ManifestFiles: []string{"components/" + name + "/manifests/training-operator.yaml"}}},
				DeploymentOrder: []string{name},
			}
			rec.BindDataProvider(layered)
			b, err := New(WithConfig(config.NewConfig(config.WithDeployer(config.DeployerFlux),
				config.WithDynamicValues(map[string][]string{"kubeflowtrainingoperator": {"systemNodeSelector"}}))))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			out := t.TempDir()
			_, err = b.Make(t.Context(), rec, out)
			if tt.wantMsg != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("Make() error = %v", err)
			}
			var configMaps []string
			walkErr := filepath.WalkDir(out, func(p string, d fs.DirEntry, err error) error {
				if err == nil && !d.IsDir() && d.Name() == "configmap-values.yaml" {
					configMaps = append(configMaps, p)
				}
				return err
			})
			if walkErr != nil {
				t.Fatalf("walk bundle: %v", walkErr)
			}
			if len(configMaps) != 1 || !strings.Contains(configMaps[0], name) {
				t.Errorf("configmap-values.yaml files = %q, want one for %s", configMaps, name)
			}
		})
	}
}
