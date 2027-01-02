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
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/bundler/deployer"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/helm"
	"aicr.run/pkg/helm/helmtest"
	"aicr.run/pkg/manifest"
	"aicr.run/pkg/recipe"
)

const (
	// nullValuesComponent is a registry component, because argocd-helm refuses
	// any other name. Its chart here is a stand-in.
	nullValuesComponent = "cert-manager"
	nullValuesTimeout   = 30 * time.Second
)

// TestNullValuesReachTheChart checks, for every deployer, that a null in a
// component's values removes the chart default it names.
//
// Helm 4 ignores such a null in a wrapper chart's own defaults, and kubectl
// apply drops one from any object it applies client-side.
func TestNullValuesReachTheChart(t *testing.T) {
	helmtest.RequireBinary(t)

	archive := chartArchive(t, nullValuesComponent, map[string]string{
		"values.yaml": "queue:\n  size: 1\n  storage: chart-default\n",
		"templates/queue.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: queue\n" +
			"data:\n  queue: {{ toJson .Values.queue | quote }}\n",
	})
	const wantQueue = `queue: "{\"size\":2}"`

	const gitRepo, ociRepo = "https://github.com/example/bundles.git", "oci://registry.example/bundles"
	type testCase struct {
		name string
		deployerCase
		repo    string
		vendor  bool
		dynamic map[string][]string
	}
	var tests []testCase
	for _, dc := range allDeployerCases() {
		tests = append(tests, testCase{dc.name, dc, gitRepo, false, nil})
		// HelmOp mode refuses vendored charts.
		if dc.name != "fleet-"+config.FleetModeHelmOp {
			tests = append(tests, testCase{dc.name + "-vendored", dc, gitRepo, true, nil})
		}
		if dc.deployer == config.DeployerArgoCD {
			tests = append(tests,
				testCase{dc.name + "-oci", dc, ociRepo, false, nil},
				testCase{dc.name + "-oci-vendored", dc, ociRepo, true, nil})
		}
	}
	for _, tt := range tests {
		// The argocd deployer refuses --dynamic.
		if tt.deployer != config.DeployerArgoCD {
			tt.name += "-dynamic"
			tt.dynamic = map[string][]string{nullValuesComponent: {"queue"}}
			tests = append(tests, tt)
		}
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.configFor(config.WithRepoURL(tt.repo), config.WithVendorCharts(tt.vendor), config.WithDynamicValues(tt.dynamic))
			dir := t.TempDir()
			output := generateNullValues(t, cfg, archive, dir)

			objects := bundleObjects(t, dir)
			if tt.deployer == config.DeployerArgoCDHelm {
				objects = readObjects(t, "helm template", runHelmTemplate(t, dir, "--set", "repoURL="+tt.repo))
			}
			for _, object := range objects {
				if hasNull(object.content) && !appliedServerSide(t, dir, output, object) {
					t.Errorf("%s %s holds a null that kubectl apply drops", object.file, object.kind())
				}
			}

			chart := filepath.Join(dir, output.Releases[0].Path)
			if _, err := os.Stat(filepath.Join(chart, "Chart.yaml")); stderrors.Is(err, fs.ErrNotExist) {
				chart = filepath.Join(t.TempDir(), "chart.tgz")
				writeTestFile(t, chart, archive, 0o600)
			} else if err != nil {
				t.Fatal(err)
			}
			var args []string
			for _, file := range helmValuesFiles(t, tt.deployer, dir, output, objects) {
				args = append(args, "-f", file)
			}
			if got := string(runHelmTemplate(t, chart, args...)); !strings.Contains(got, wantQueue) {
				t.Errorf("helm template %v rendered\n%s\nwant %s", args, got, wantQueue)
			}
		})
	}
}

// generateNullValues writes a bundle to dir whose one component sets a chart
// default to null.
func generateNullValues(t *testing.T, cfg *config.Config, archive []byte, dir string) *deployer.Output {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), nullValuesTimeout)
	defer cancel()

	b, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	rr := &recipe.RecipeResult{
		ComponentRefs: []recipe.ComponentRef{{
			Name: nullValuesComponent, Namespace: nullValuesComponent, Type: recipe.ComponentTypeHelm,
			Source: "https://charts.example", Chart: nullValuesComponent, Version: "1.0.0",
		}},
		DeploymentOrder: []string{nullValuesComponent},
	}
	values := map[string]map[string]any{
		nullValuesComponent: {"queue": map[string]any{"size": 2, "storage": nil}},
	}
	d, err := b.buildDeployer(ctx, rr, values, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	puller := reflect.ValueOf(d).Elem().FieldByName("Puller")
	if !puller.IsValid() {
		t.Fatalf("%T has no Puller", d)
	}
	puller.Set(reflect.ValueOf(splitCRDPuller{nullValuesComponent: archive}))
	output, err := d.Generate(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	return output
}

// bundleObject is one Kubernetes object of a bundle. file is where it was
// read, relative to the bundle's root for an object in a file.
type bundleObject struct {
	file    string
	content map[string]any
}

func (o bundleObject) kind() string {
	kind, _ := o.content["kind"].(string)
	return kind
}

// bundleObjects returns the Kubernetes objects in dir's YAML files, leaving out
// those of a Helm chart's templates.
func bundleObjects(t *testing.T, dir string) []bundleObject {
	t.Helper()
	var out []bundleObject
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == "templates" {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(path) != ".yaml" {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains("\n"+string(data), "\nkind: ") {
			out = append(out, readObjects(t, rel, data)...)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// readObjects returns the objects in data, the content of file.
func readObjects(t *testing.T, file string, data []byte) []bundleObject {
	t.Helper()
	contents, err := manifest.ReadObjects(data)
	if err != nil {
		t.Fatalf("%s: %v", file, err)
	}
	out := make([]bundleObject, 0, len(contents))
	for _, content := range contents {
		out = append(out, bundleObject{file: file, content: content})
	}
	return out
}

func hasNull(v any) bool {
	switch v := v.(type) {
	case nil:
		return true
	case map[string]any:
		for _, item := range v {
			if hasNull(item) {
				return true
			}
		}
	case []any:
		for _, item := range v {
			if hasNull(item) {
				return true
			}
		}
	}
	return false
}

// kubectlApply matches a kubectl apply command and captures its arguments.
var kubectlApply = regexp.MustCompile(`kubectl apply (.*)`)

// appliedServerSide reports whether everything that applies object does so
// server-side, by the bundle's README and by the steps the CLI prints. Both
// must name the object's file, unless the object is a HelmRelease.
func appliedServerSide(t *testing.T, dir string, output *deployer.Output, object bundleObject) bool {
	t.Helper()
	readme := string(readBundleValues(t, dir, "README.md"))
	for _, text := range []string{readme, strings.Join(output.DeploymentSteps, "\n")} {
		named := false
		for _, command := range kubectlApply.FindAllStringSubmatch(text, -1) {
			target := command[1][strings.LastIndex(command[1], " ")+1:]
			names := filepath.Base(target) == filepath.Base(object.file)
			if !names && filepath.Ext(target) == ".yaml" {
				continue
			}
			if !strings.Contains(command[1], "--server-side") {
				return false
			}
			named = named || names
		}
		// Flux's kustomize-controller applies a HelmRelease from Git, always
		// server-side.
		if !named && object.kind() != "HelmRelease" {
			return false
		}
	}
	return true
}

// helmValuesFiles returns the values files dt gives Helm for the component.
// Values the bundle inlines in an object are written to a file first.
func helmValuesFiles(t *testing.T, dt config.DeployerType, dir string, output *deployer.Output, objects []bundleObject) []string {
	t.Helper()
	release := output.Releases[0]
	var names []string // relative to the release's folder
	match := func(file, pattern string) {
		for _, found := range regexp.MustCompile(pattern).FindAllStringSubmatch(string(readBundleValues(t, dir, file)), -1) {
			names = append(names, found[1])
		}
	}
	list := func(files any) {
		items, _ := files.([]any)
		for _, item := range items {
			name, _ := item.(string)
			names = append(names, strings.TrimPrefix(name, "$values/"+release.Path+"/"))
		}
	}

	var inline []any
	switch dt {
	case config.DeployerHelm:
		match(filepath.Join(release.Path, "install.sh"), `-f (\S+\.yaml)`)
	case config.DeployerHelmfile, config.DeployerTerraform:
		match(output.Entrypoint, `/`+release.Path+`/([\w-]+\.yaml)`)
	case config.DeployerFlux:
		// The HelmRelease's own values win over those it takes from ConfigMaps.
		release := findObject(t, objects, "HelmRelease")
		sources, _ := dig(release, "spec", "valuesFrom").([]any)
		for _, source := range sources {
			ref, _ := source.(map[string]any)
			for _, object := range objects {
				if object.kind() == "ConfigMap" && dig(object.content, "metadata", "name") == ref["name"] {
					inline = append(inline, dig(object.content, "data", "values.yaml"))
				}
			}
		}
		inline = append(inline, dig(release, "spec", "values"))
	case config.DeployerFleet:
		if release.Manifest == output.Entrypoint {
			inline = append(inline, dig(findObject(t, objects, "HelmOp"), "spec", "helm", "values"))
			break
		}
		var fleetYAML map[string]any
		if err := yaml.Unmarshal(readBundleValues(t, dir, release.Manifest), &fleetYAML); err != nil {
			t.Fatal(err)
		}
		list(dig(fleetYAML, "helm", "valuesFiles"))
	case config.DeployerArgoCD, config.DeployerArgoCDHelm:
		app := findObject(t, objects, "Application")
		source, _ := dig(app, "spec", "source").(map[string]any)
		if sources, _ := dig(app, "spec", "sources").([]any); len(sources) > 0 {
			source, _ = sources[0].(map[string]any)
		}
		list(dig(source, "helm", "valueFiles"))
		// Argo CD ignores values when valuesObject is set.
		if object := dig(source, "helm", "valuesObject"); object != nil {
			inline = append(inline, object)
		} else {
			inline = append(inline, dig(source, "helm", "values"))
		}
	default:
		t.Fatalf("no reader for the values of deployer %q", dt)
	}

	out := make([]string, 0, len(names)+len(inline))
	for _, name := range names {
		out = append(out, filepath.Join(dir, release.Path, name))
	}
	for _, values := range inline {
		if values == nil {
			continue
		}
		text, isText := values.(string)
		data := []byte(text)
		if !isText {
			var err error
			if data, err = yaml.Marshal(values); err != nil {
				t.Fatal(err)
			}
		}
		file := filepath.Join(t.TempDir(), "inline.yaml")
		writeTestFile(t, file, data, 0o600)
		out = append(out, file)
	}
	return out
}

// findObject returns the object of the given kind named for the component.
func findObject(t *testing.T, objects []bundleObject, kind string) map[string]any {
	t.Helper()
	for _, object := range objects {
		name, _ := dig(object.content, "metadata", "name").(string)
		if object.kind() == kind && strings.HasSuffix(name, nullValuesComponent) {
			return object.content
		}
	}
	t.Fatalf("no %s for %s", kind, nullValuesComponent)
	return nil
}

func runHelmTemplate(t *testing.T, chart string, args ...string) []byte {
	t.Helper()
	out, err := helm.Run(t.Context(), nullValuesTimeout, defaults.HelmTemplateOutputLimit,
		append([]string{"template", "test", chart}, args...)...)
	if err != nil {
		t.Fatalf("helm template %s %v: %v", chart, args, err)
	}
	return out
}
