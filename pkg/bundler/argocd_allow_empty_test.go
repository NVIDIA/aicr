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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/recipe"
)

// TestArgoCDAllowEmpty bundles stock recipes for both Argo CD deployers with a
// component's only resource on and off. Turning it off leaves the component's
// chart empty, and Argo CD prunes the live resource only when that Application
// allows it. The emptied Application must stay in the bundle: child
// Applications have no finalizer by default, so dropping one orphans its
// resource. Every other Application must keep the guard.
func TestArgoCDAllowEmpty(t *testing.T) {
	const (
		tuning    = "nodewright-customizations"
		installer = "gcp-driver-installer"
		monitor   = "nktp-post"
	)
	resolve := func(c recipe.Criteria, profile string) *recipe.RecipeResult {
		t.Helper()
		result, err := recipe.NewBuilder().BuildFromCriteriaWithProfile(t.Context(), &c, profile)
		if err != nil {
			t.Fatalf("build recipe %+v profile %q: %v", c, profile, err)
		}
		return result
	}
	gke := recipe.Criteria{
		Service: recipe.CriteriaServiceGKE, Accelerator: recipe.CriteriaAcceleratorH100,
		Intent: recipe.CriteriaIntentTraining, OS: recipe.CriteriaOSCOS,
	}
	ubuntu := func(service recipe.CriteriaServiceType, accelerator recipe.CriteriaAcceleratorType) *recipe.RecipeResult {
		return resolve(recipe.Criteria{
			Service: service, Accelerator: accelerator,
			Intent: recipe.CriteriaIntentTraining, OS: recipe.CriteriaOSUbuntu,
		}, "")
	}
	gkeDefault := resolve(gke, "")
	gkeInstaller := resolve(gke, "gpuStack=bundle-installer")
	gkeDRA := resolve(gke, "gpuStack=dra")
	eksH100 := ubuntu(recipe.CriteriaServiceEKS, recipe.CriteriaAcceleratorH100)
	genericGB300 := ubuntu(recipe.CriteriaServiceGeneric, recipe.CriteriaAcceleratorGB300)
	eksRTX := ubuntu(recipe.CriteriaServiceEKS, recipe.CriteriaAcceleratorRTXPro6000)
	dynamoGB200 := resolve(recipe.Criteria{
		Service: recipe.CriteriaServiceGKE, Accelerator: recipe.CriteriaAcceleratorGB200,
		Intent: recipe.CriteriaIntentInference, OS: recipe.CriteriaOSCOS,
		Platform: recipe.CriteriaPlatformDynamo,
	}, "")

	off := func(component, path string) config.Option {
		return config.WithValueOverrides(map[string]map[string]string{component: {path: "false"}})
	}
	tuningOff := off(tuning, "tuningEnabled")
	dynamoA4xOff := off("dynamo-platform", "a4xStorageClass.create")

	tests := []struct {
		name   string
		recipe *recipe.RecipeResult
		opts   []config.Option
		// empty and nonEmpty name the charts this case turns off and on.
		// empty lists every Application that may set allowEmpty.
		empty, nonEmpty []string
	}{
		{"gke tuning on, driver installer off", gkeDefault, nil, []string{installer}, []string{tuning, monitor}},
		{"gke tuning off, driver installer off", gkeDefault, []config.Option{tuningOff}, []string{installer, tuning}, []string{monitor}},
		{"gke bundle-installer", gkeInstaller, nil, nil, []string{installer, tuning, monitor}},
		{"gke bundle-installer tuning off", gkeInstaller, []config.Option{tuningOff}, []string{tuning}, []string{installer, monitor}},
		{"gke dra", gkeDRA, nil, nil, []string{installer, tuning, monitor}},
		{"tuning-gb300 on", genericGB300, nil, nil, []string{tuning, monitor}},
		{"tuning-gb300 off", genericGB300, []config.Option{tuningOff}, []string{tuning}, []string{monitor}},
		{"tuning-generic on", eksRTX, nil, nil, []string{tuning, monitor}},
		{"tuning-generic off", eksRTX, []config.Option{tuningOff}, []string{tuning}, []string{monitor}},
		{"shared tuning keeps its setup package", eksH100, []config.Option{tuningOff}, nil, []string{tuning, monitor}},
		{"nodewright monitor off", eksH100,
			[]config.Option{off(nktpComponentName, nodewrightMonitorKey+".enabled")}, []string{monitor}, []string{tuning}},
		{"nodewright disabled", eksH100,
			[]config.Option{off(nodewrightOperatorComponentName, config.ComponentEnabledKey)}, []string{monitor}, nil},
		{"dynamo-platform a4x storage class off", dynamoGB200,
			[]config.Option{dynamoA4xOff}, []string{"dynamo-platform-post", installer}, nil},
	}
	for _, deployer := range []config.DeployerType{config.DeployerArgoCD, config.DeployerArgoCDHelm} {
		for _, tt := range tests {
			t.Run(string(deployer)+"/"+tt.name, func(t *testing.T) {
				b, err := New(WithConfig(config.NewConfig(append(slices.Clone(tt.opts), config.WithDeployer(deployer))...)))
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				dir := t.TempDir()
				if _, err = b.Make(t.Context(), tt.recipe, dir); err != nil {
					t.Fatalf("Make: %v", err)
				}
				folders, err := filepath.Glob(filepath.Join(dir, "[0-9][0-9][0-9]-*"))
				if err != nil {
					t.Fatalf("glob: %v", err)
				}
				rendered := make(map[string]bool, len(folders))
				var allowed []string
				for _, folder := range folders {
					name := filepath.Base(folder)[len("NNN-"):]
					manifests, err := filepath.Glob(filepath.Join(folder, "templates", "*.yaml"))
					if err != nil {
						t.Fatalf("glob: %v", err)
					}
					rendered[name] = len(manifests) > 0

					path := filepath.Join(folder, "application.yaml")
					if deployer == config.DeployerArgoCDHelm {
						path = filepath.Join(dir, "templates", name+".yaml")
					}
					app, err := os.ReadFile(path)
					if err != nil {
						t.Fatalf("read Application: %v", err)
					}
					if strings.Contains(string(app), "allowEmpty: true") {
						allowed = append(allowed, name)
					}
				}
				for want, names := range map[bool][]string{false: tt.empty, true: tt.nonEmpty} {
					for _, name := range names {
						if got, ok := rendered[name]; !ok || got != want {
							t.Errorf("%s: in bundle = %v, renders resources = %v, want %v", name, ok, got, want)
						}
					}
				}
				slices.Sort(allowed)
				if !slices.Equal(allowed, tt.empty) {
					t.Errorf("Applications with allowEmpty = %v of %d, want %v", allowed, len(folders), tt.empty)
				}
			})
		}
	}
}
