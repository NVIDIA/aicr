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
	"log/slog"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/logging/loggingtest"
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

// Both OKE manifests read rdmaCni.enabled. The Network Operator chart does
// not. In particular, the manifest that installs the plugin renders nothing
// at the default (false), but changing its gate at install time is still lost.
func TestMake_MixedDynamicManifestValues(t *testing.T) {
	const (
		cni = "components/network-operator/manifests/rdma-cni-oke-gb300.yaml"
		net = "components/network-operator/manifests/rdma-net-oke-gb300.yaml"
	)
	dp := recipe.NewEmbeddedDataProvider(recipes.FS, "")
	registry, err := recipe.GetComponentRegistryFor(dp)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		deployer config.DeployerType
		file     string
		path     string
	}{
		{config.DeployerHelm, cni, "rdmaCni.enabled"},
		{config.DeployerHelmfile, net, "rdmaCni"},
		{config.DeployerTerraform, cni, "rdmaCni.enabled"},
		{config.DeployerFleet, net, "rdmaCni.enabled"},
		{config.DeployerArgoCDHelm, net, "rdmaCni.enabled"},
		{config.DeployerFlux, net, "rdmaCni.enabled"},
	} {
		t.Run(string(tt.deployer), func(t *testing.T) {
			ref := recipe.ComponentRef{Name: networkOperatorComponentName,
				ValuesFile: "components/network-operator/values-oke-gb300.yaml", ManifestFiles: []string{tt.file}}
			ref.ApplyRegistryDefaults(registry.Get(ref.Name))
			rec := &recipe.RecipeResult{
				APIVersion: recipe.RecipeResultAPIVersion, Kind: "Recipe",
				ComponentRefs: []recipe.ComponentRef{ref}, DeploymentOrder: []string{ref.Name},
			}
			rec.BindDataProvider(dp)
			out, err := makeBundle(t, rec, config.WithDeployer(tt.deployer),
				config.WithDynamicValues(map[string][]string{"networkoperator": {tt.path}}))
			if tt.deployer == config.DeployerFlux {
				if err != nil {
					t.Fatal(err)
				}
				for _, dir := range []string{ref.Name, ref.Name + "-post"} {
					values := readBundleFile(t, out, dir+"/configmap-values.yaml")
					release := readBundleFile(t, out, dir+"/helmrelease.yaml")
					if !strings.Contains(values, "rdmaCni:") || !strings.Contains(values, "enabled: false") ||
						!strings.Contains(release, "valuesFrom:") || !strings.Contains(release, "name: "+dir+"-values") {

						t.Errorf("expected %s to read rdmaCni.enabled from its ConfigMap:\n%s\n%s", dir, values, release)
					}
				}
				return
			}
			if err == nil {
				t.Fatal("Make accepted an install-time change to a value used only by a rendered manifest")
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, `--dynamic is not supported for component "network-operator"`)
			for _, want := range []string{tt.path, tt.file, "--set", "bundle time"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %v, want it to contain %q", err, want)
				}
			}
		})
	}
}

// The Grove chart creates the account and its attached manifest binds it.
// The chart must still receive an install-time change to the name.
func TestMake_MixedDynamicSharedValue(t *testing.T) {
	dp := recipe.NewEmbeddedDataProvider(recipes.FS, "")
	registry, err := recipe.GetComponentRegistryFor(dp)
	if err != nil {
		t.Fatal(err)
	}
	ref := recipe.ComponentRef{Name: "grove", Overrides: map[string]any{
		"serviceAccount": map[string]any{"name": "grove-test-account"},
	}}
	ref.ApplyRegistryDefaults(registry.Get(ref.Name))
	rec := &recipe.RecipeResult{
		APIVersion: recipe.RecipeResultAPIVersion, Kind: "Recipe",
		ComponentRefs: []recipe.ComponentRef{ref}, DeploymentOrder: []string{ref.Name},
	}
	rec.BindDataProvider(dp)
	out, err := makeBundle(t, rec, config.WithDynamicValues(map[string][]string{"grove": {"serviceAccount.name"}}))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"001-grove/cluster-values.yaml", "002-grove-post/templates/operator-finalizers-rbac.yaml"} {
		if content := readBundleFile(t, out, file); !strings.Contains(content, "name: grove-test-account") {
			t.Errorf("%s does not contain the shared name: %s", file, content)
		}
	}
}

func TestMixedDynamicManifestScope(t *testing.T) {
	dp := recipe.NewEmbeddedDataProvider(recipes.FS, "")
	registry, err := recipe.GetComponentRegistryFor(dp)
	if err != nil {
		t.Fatal(err)
	}
	ref := recipe.ComponentRef{Name: nktpComponentName, ManifestFiles: []string{nodewrightMonitorManifestPath}}
	ref.ApplyRegistryDefaults(registry.Get(ref.Name))
	const key = "nodewrightServiceMonitor.enabled"
	pre := recipe.ComponentRef{Name: "slinky-slurm", PreManifestFiles: []string{"components/slinky-slurm/manifests/enroot-config.yaml"}}
	pre.ApplyRegistryDefaults(registry.Get(pre.Name))
	gateway := recipe.ComponentRef{Name: "agentgateway", ManifestFiles: []string{"components/agentgateway/manifests/inference-gateway.yaml"}}
	gateway.ApplyRegistryDefaults(registry.Get(gateway.Name))
	other := ref
	other.Version = "9.9.9"
	absent := ref
	absent.ManifestFiles = []string{"other.yaml"}
	trainer := recipe.ComponentRef{Name: "kubeflow-trainer", Version: "2.2.1",
		ManifestFiles: []string{"components/kubeflow-trainer/manifests/torch-distributed-cluster-training-runtime.yaml"}}
	trainer.ApplyRegistryDefaults(registry.Get(trainer.Name))
	nvke := recipe.ComponentRef{Name: networkOperatorComponentName, Version: "26.10.0",
		ManifestFiles: []string{"components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml"}}
	nvke.ApplyRegistryDefaults(registry.Get(nvke.Name))
	otherSource := trainer
	otherSource.Source = "https://charts.example.com"
	otherFile := trainer
	otherFile.ManifestFiles = []string{"components/kubeflow-trainer/manifests/torch-distributed-rdma-cluster-training-runtime.yaml"}
	vendored := config.NewConfig(config.WithDeployer(config.DeployerArgoCDHelm), config.WithVendorCharts(true))
	helmOp := config.NewConfig(config.WithDeployer(config.DeployerFleet), config.WithFleetMode(config.FleetModeHelmOp))
	helm := config.NewConfig()
	for _, tt := range []struct {
		name    string
		ref     recipe.ComponentRef
		cfg     *config.Config
		path    string
		wantErr bool
	}{
		{"selected post", ref, helm, key, true},
		{"selected pre", pre, helm, "enroot.env.NCCL_DEBUG", true},
		{"site-specific entry", pre, helm, "enroot.env.NCCL_DEBUG_SUBSYS", true},
		{"different map", pre, helm, "enroot.envExtra.NCCL_DEBUG", false},
		{"list used by manifest", gateway, helm, "allowedSourceRanges", true},
		{"shared with gateway chart", gateway, helm, "nodeSelector", false},
		{"vendored Argo CD parent", ref, vendored, "nktp." + key, true},
		{"unrelated sibling", ref, helm, key + "Extra", false},
		{"undeclared parent", ref, helm, "nodewrightServiceMonitor", false},
		{"different pin", other, helm, key, false},
		{"GB300 EKS Trainer", trainer, helm, "acceleratedTolerations", true},
		{"Vera Rubin NVKE", nvke, helm, "nicConfigurationOperator.configurationDaemon.resources.requests.memory", true},
		{"same version at another source", otherSource, helm, "acceleratedTolerations", false},
		{"file checked only at another version", otherFile, helm, "acceleratedTolerations", false},
		{"different file", absent, helm, key, false},
		{"HelmOp omits the monitor", ref, helmOp, key, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{tt.ref}}
			rec.BindDataProvider(dp)
			err := rejectMixedDynamicManifestValues(rec, tt.cfg, map[string][]string{tt.ref.Name: {"unknown", tt.path}}, nil)
			if tt.wantErr {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "at bundle time with --set")
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestMixedDynamicManifestWarnings(t *testing.T) {
	dp := recipe.NewEmbeddedDataProvider(recipes.FS, "")
	registry, err := recipe.GetComponentRegistryFor(dp)
	if err != nil {
		t.Fatal(err)
	}
	ref := recipe.ComponentRef{Name: "gpu-operator", ManifestFiles: []string{"components/gpu-operator/manifests/nvidia-driver.yaml"}}
	ref.ApplyRegistryDefaults(registry.Get(ref.Name))
	const key = "nvidiaDriver.version"
	for _, tt := range []struct {
		name         string
		path         string
		extra        []any
		templatePath string
		wantWarning  bool
	}{
		{"parent of chart read", "driver", nil, "", false},
		{"child of chart read", "driver.startupProbe.timeoutSeconds", nil, "", false},
		{"unknown key", "nvidiaDriver.custom", nil, "", true},
		{"user template", key, []any{"{{ .Values.nvidiaDriver.version }}"}, "", true},
		{"install-time template", key, nil, "extraObjects", true},
		{"wrapped template", key, nil, "gpu-operator.extraObjects", true},
		{"whole subchart", key, nil, "gpu-operator", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{ref}}
			rec.BindDataProvider(dp)
			dynamic := map[string][]string{ref.Name: {tt.path, tt.path}}
			cfg := config.NewConfig()
			if tt.templatePath != "" {
				cfg = config.NewConfig(config.WithDeployer(config.DeployerArgoCDHelm), config.WithVendorCharts(true))
				dynamic[ref.Name] = append(dynamic[ref.Name], tt.templatePath)
			}
			values := map[string]map[string]any{ref.Name: {"extraObjects": tt.extra}}
			logs := loggingtest.CaptureText(t, slog.LevelWarn)
			if err := rejectMixedDynamicManifestValues(rec, cfg, dynamic, values); err != nil {
				t.Fatal(err)
			}
			got := logs.String()
			if tt.wantWarning {
				if strings.Count(got, "level=WARN") != 1 || !strings.Contains(got, ref.Name) || !strings.Contains(got, tt.path) {
					t.Errorf("expected one warning for %s:%s, got %q", ref.Name, tt.path, got)
				}
			} else if got != "" {
				t.Errorf("unexpected warning for shared path %s: %s", tt.path, got)
			}
		})
	}
}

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
	tests := []struct {
		name      string
		component string
		namespace string
		manifest  string
		wantMsg   string // empty when the bundle is expected to build
	}{
		{name: "manifests entries are refused",
			component: "kubeflow-training-operator", namespace: "kubeflow", manifest: "training-operator.yaml",
			wantMsg: `--dynamic is not supported for component "kubeflow-training-operator" ` +
				`(paths: systemNodeSelector) with deployer "flux"`},
		// mpi-operator launches no image of its own, so it has no images.yaml.
		{name: "no images.yaml keeps the dynamic values ConfigMap",
			component: "mpi-operator", namespace: "mpi-operator", manifest: "mpi-operator.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &recipe.RecipeResult{
				APIVersion: recipe.RecipeResultAPIVersion,
				Kind:       "Recipe",
				ComponentRefs: []recipe.ComponentRef{{Name: tt.component, Type: recipe.ComponentTypeHelm, Namespace: tt.namespace,
					ManifestFiles: []string{"components/" + tt.component + "/manifests/" + tt.manifest}}},
				DeploymentOrder: []string{tt.component},
			}
			rec.BindDataProvider(recipe.NewEmbeddedDataProvider(recipes.FS, ""))
			out, err := makeBundle(t, rec, config.WithDeployer(config.DeployerFlux),
				config.WithDynamicValues(map[string][]string{tt.component: {"systemNodeSelector"}}))
			if tt.wantMsg != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("Make() error = %v", err)
			}
			// Flux writes each ConfigMap in a folder at the bundle root.
			configMaps, err := fs.Glob(os.DirFS(out), "*/configmap-values.yaml")
			if err != nil {
				t.Fatalf("glob bundle: %v", err)
			}
			if want := []string{tt.component + "/configmap-values.yaml"}; !slices.Equal(configMaps, want) {
				t.Errorf("configmap-values.yaml files = %q, want %q", configMaps, want)
			}
		})
	}
}
