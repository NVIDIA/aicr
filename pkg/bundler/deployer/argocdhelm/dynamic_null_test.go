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

package argocdhelm

import (
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/bundler/deployer/localformat/localformattest"
	"aicr.run/pkg/helm/helmtest"
)

func TestSplitDynamicValuesKeepsOnlyNulls(t *testing.T) {
	g := driverOwnershipGenerator("gpu-operator")
	g.ComponentValues["gpu-operator"] = map[string]any{
		"plain": map[string]any{"size": 1},
		"list":  []any{map[string]any{"size": nil}},
		"queue": map[string]any{"size": 2, "storage": nil},
	}
	g.DynamicValues = map[string][]string{"gpu-operator": {"plain", "list", "queue"}}
	static, _, _ := g.splitDynamicValues("gpu-operator")
	if want := map[string]any{"queue": map[string]any{"storage": nil}}; !reflect.DeepEqual(static, want) {
		t.Errorf("static = %v, want %v", static, want)
	}
}

// TestGenerateKeepsValuesOfSuffixNamedComponent covers a component whose name
// is that of a component with a dynamic path plus "-post", the suffix of the
// folder a mixed component adds.
func TestGenerateKeepsValuesOfSuffixNamedComponent(t *testing.T) {
	g := driverOwnershipGenerator("gpu-operator")
	post := g.RecipeResult.ComponentRefs[0]
	post.Name = "gpu-operator-post"
	g.RecipeResult.ComponentRefs = append(g.RecipeResult.ComponentRefs, post)
	g.RecipeResult.DeploymentOrder = []string{"gpu-operator", post.Name}
	g.ComponentValues[post.Name] = map[string]any{"own": "kept"}
	g.DynamicValues = map[string][]string{"gpu-operator": {"queue"}}
	g.VendorCharts = true
	g.Puller = localformattest.StubPuller{}
	dir := t.TempDir()
	if _, err := g.Generate(t.Context(), dir); err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	if got := readBundleFile(t, dir, "002-gpu-operator-post/values.yaml"); !strings.Contains(string(got), "own: kept") {
		t.Errorf("values.yaml does not hold the component's own values:\n%s", got)
	}
}

// TestHelmTemplate_NullAtDynamicPath checks the values a child Application
// gets when the recipe sets a dynamic path to null.
func TestHelmTemplate_NullAtDynamicPath(t *testing.T) {
	helmtest.RequireBinary(t)

	generate := func(t *testing.T, vendor bool) string {
		t.Helper()
		g := driverOwnershipGenerator("gpu-operator")
		g.ComponentValues["gpu-operator"] = map[string]any{"queue": map[string]any{"size": 2, "storage": nil}}
		g.DynamicValues = map[string][]string{"gpu-operator": {"queue.storage"}}
		g.VendorCharts = vendor
		g.Puller = localformattest.StubPuller{}
		dir := t.TempDir()
		if _, err := g.Generate(t.Context(), dir); err != nil {
			t.Fatalf("Generate() error = %v", err)
		}
		return dir
	}
	helmSource := func(t *testing.T, dir string, args ...string) map[string]any {
		t.Helper()
		out, err := renderBundle(t, dir, args...)
		if err != nil {
			t.Fatalf("helm template error = %v\n%s", err, out)
		}
		return mapAt(t, renderedApplication(t, []byte(out), "gpu-operator"), "spec", "source", "helm")
	}
	parse := func(t *testing.T, text string) map[string]any {
		t.Helper()
		var values map[string]any
		if err := yaml.Unmarshal([]byte(text), &values); err != nil {
			t.Fatalf("parse values: %v\n%s", err, text)
		}
		return values
	}
	setString := []string{"--set", "gpuoperator.queue.storage=disk"}

	plainDir := generate(t, false)
	for _, tt := range []struct {
		name string
		args []string
		want any
	}{
		{name: "no install value", want: nil},
		{name: "string", args: setString, want: "disk"},
		{name: "map", args: []string{"--set", "gpuoperator.queue.storage.class=fast"}, want: map[string]any{"class": "fast"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			text, _ := helmSource(t, plainDir, tt.args...)["values"].(string)
			want := map[string]any{"queue": map[string]any{"size": 2, "storage": tt.want}}
			if got := parse(t, text); !reflect.DeepEqual(got, want) {
				t.Errorf("helm.values = %v, want %v", got, want)
			}
		})
	}

	// Argo CD gives Helm the files in valueFiles first, then values.
	t.Run("vendored", func(t *testing.T) {
		dir := generate(t, true)
		source := helmSource(t, dir, setString...)
		if got, want := source["valueFiles"], []any{"values.yaml"}; !reflect.DeepEqual(got, want) {
			t.Errorf("helm.valueFiles = %v, want %v", got, want)
		}
		file := parse(t, string(readBundleFile(t, dir, "001-gpu-operator/values.yaml")))
		if want := map[string]any{"gpu-operator": map[string]any{"queue": map[string]any{"size": 2, "storage": nil}}}; !reflect.DeepEqual(file, want) {
			t.Errorf("values.yaml = %v, want %v", file, want)
		}
		text, _ := source["values"].(string)
		if got, want := parse(t, text), (map[string]any{"gpu-operator": map[string]any{"queue": map[string]any{"storage": "disk"}}}); !reflect.DeepEqual(got, want) {
			t.Errorf("helm.values = %v, want %v", got, want)
		}
	})
}
