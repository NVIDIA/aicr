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

package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/mirror"
	"aicr.run/pkg/recipe/providertest"
)

// mirrorOverrideCatalog returns the arguments that select a catalog whose
// component op takes its containers from a list value and its sidecar's image
// from an object value, and a recipe that deploys it.
func mirrorOverrideCatalog(t *testing.T) []string {
	t.Helper()
	dir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": []byte("apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents:\n" +
			"  - name: op\n    displayName: Op\n    valueOverrideKeys: [opalias]\n    helm:\n      defaultNamespace: op-system\n"),
		"components/op/images.yaml": []byte("component: op\nmanifests:\n" +
			"  - operatorImage: example.com/op/operator:1.0.0\n" +
			"    launched: [{image: example.com/op/initc:1.0.0, source: INIT_IMAGE env}]\n" +
			"  - operatorImage: example.com/op/operator:2.0.0\n" +
			"    launched: [{image: example.com/op/initc:2.0.0, source: INIT_IMAGE env}]\n"),
		"components/op/manifests/operator.yaml": []byte(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: op
spec:
  template:
    spec:
      containers:
      - name: sidecar
        image: '{{ .Values.op.sidecar.repository }}:{{ .Values.op.sidecar.tag }}'
{{- range .Values.op.containers }}
      - name: {{ .name }}
        image: {{ .image }}
{{- end }}
`),
	})
	recipeDir := providertest.WriteDir(t, map[string][]byte{"recipe.yaml": []byte(`apiVersion: aicr.run/v1
kind: RecipeResult
componentRefs:
  - name: op
    type: Helm
    namespace: op-system
    manifestFiles: [components/op/manifests/operator.yaml]
    overrides:
      containers: [{name: op, image: "example.com/op/operator:1.0.0"}]
      sidecar: {repository: example.com/op/sidecar, tag: 1.0.0}
`)})
	return []string{"--recipe", filepath.Join(recipeDir, "recipe.yaml"), "--data", dir, "--external-only"}
}

// mirrorListImages runs aicr mirror list with args and returns the images it lists.
func mirrorListImages(t *testing.T, args ...string) ([]string, error) {
	t.Helper()
	var out bytes.Buffer
	root := newRootCmd()
	root.Writer = &out
	if err := root.Run(t.Context(), append([]string{"aicr", "mirror", "list", "--format", "json"}, args...)); err != nil {
		return nil, err
	}
	var list mirror.MirrorList
	if err := json.Unmarshal(out.Bytes(), &list); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, out.String())
	}
	return list.Images, nil
}

// bundledImages runs aicr bundle with args and returns the container images of
// the manifests in the bundle.
func bundledImages(t *testing.T, args ...string) []string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "bundle")
	if err := newRootCmd().Run(t.Context(), append([]string{"aicr", "bundle", "--output", dir}, args...)); err != nil {
		t.Fatalf("aicr bundle: %v", err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "*-op", "templates", "*.yaml"))
	if err != nil || len(files) != 1 {
		t.Fatalf("manifests of op in the bundle = %v, %v, want one", files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	images, err := bom.ExtractImagesFromYAML(data)
	if err != nil {
		t.Fatal(err)
	}
	return images
}

// TestMirrorListTypedOverridesMatchBundle checks that aicr mirror list lists the
// images a bundle built with the same list and object overrides deploys, with
// the images declared for the operator it runs.
func TestMirrorListTypedOverridesMatchBundle(t *testing.T) {
	catalog := mirrorOverrideCatalog(t)
	valueDir := providertest.WriteDir(t, map[string][]byte{
		"containers.yaml": []byte("- name: op\n  image: example.com/op/operator:2.0.0\n")})
	const (
		operator2 = "example.com/op/operator:2.0.0"
		initc2    = "example.com/op/initc:2.0.0"
	)
	tests := []struct {
		name     string
		args     []string
		bundled  []string
		declared string
	}{
		{"a JSON list that replaces and a JSON scalar that wins over --set",
			[]string{"--set-json", `op:containers=[{"name":"op","image":"` + operator2 + `"}]`,
				"--set-json", `op:sidecar.tag="3.0.0"`, "--set", "op:sidecar.tag=2.0.0"},
			[]string{operator2, "example.com/op/sidecar:3.0.0"}, initc2},
		{"a file and a JSON object that merges, under an alias",
			[]string{"--set-file", "opalias:containers=" + filepath.Join(valueDir, "containers.yaml"), "--set-json", `opalias:sidecar={"tag":"2.0.0"}`},
			[]string{operator2, "example.com/op/sidecar:2.0.0"}, initc2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := append(slices.Clone(catalog), tt.args...)
			if got := bundledImages(t, args...); !slices.Equal(got, tt.bundled) {
				t.Errorf("bundled images = %v, want %v", got, tt.bundled)
			}
			got, err := mirrorListImages(t, args...)
			if err != nil {
				t.Fatalf("aicr mirror list: %v", err)
			}
			if want := slices.Sorted(slices.Values(append(slices.Clone(tt.bundled), tt.declared))); !slices.Equal(got, want) {
				t.Errorf("listed images = %v, want %v", got, want)
			}
		})
	}
}

// TestMirrorListSetSplitsOnCommas checks that a comma separates two --set
// overrides of aicr mirror list.
func TestMirrorListSetSplitsOnCommas(t *testing.T) {
	got, err := mirrorListImages(t, append(mirrorOverrideCatalog(t),
		"--set", "op:sidecar.repository=example.com/op/other,op:sidecar.tag=2.0.0")...)
	if err != nil {
		t.Fatalf("aicr mirror list: %v", err)
	}
	if want := "example.com/op/other:2.0.0"; !slices.Contains(got, want) {
		t.Errorf("listed images = %v, want them to hold %s", got, want)
	}
}

func TestMirrorListRejectsTypedEnabled(t *testing.T) {
	_, err := mirrorListImages(t, append(mirrorOverrideCatalog(t), "--set-json", "op:enabled=false")...)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "must be set with --set")
}
