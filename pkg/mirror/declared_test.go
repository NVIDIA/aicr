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

package mirror

import (
	"context"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/helm/helmtest"
	"aicr.run/pkg/recipe"
)

const (
	declaredPath    = "components/op/images.yaml"
	declaredOpImage = "example.com/op/operator:v1"
	declaredFixture = `component: op
charts:
  - repository: oci://example.com/charts
    chart: op
    sourceVersion: 1.0.0
    launched:
      - image: example.com/op/initc:1.0.0
        source: INIT_IMAGE env of the operator
    rendered:
      - image: example.com/op/extra:1.0.0
        enabledBy: extra.enabled
        source: rendered only when extra.enabled is true
manifests:
  - operatorImage: example.com/op/operator:v1
    launched:
      - image: docker.io/library/alpine:3.10
        source: compiled-in default
`
	valuesPath    = "components/op/values.yaml"
	valuesFixture = `component: op
values:
  - path: version
    value: "1.23.0"
    launched:
      - image: example.com/op/serving:1.23.0
        source: release manifest
  - path: version
    value: "1.22.0"
    launched:
      - image: example.com/op/serving:1.22.0
        source: release manifest
`
	templatedFixture = `component: op
charts:
  - repository: oci://example.com/charts
    chart: op
    sourceVersion: 1.0.0
    launched:
      - image: example.com/op/initc:1.0.0
        template: '{{env "INIT_IMAGE"}}'
        source: INIT_IMAGE env of the operator
      - image: example.com/op/agent:1.0.0
        template: '{{env "AGENT_REPO"}}:{{imageTag "op"}}'
        source: AGENT_REPO env of the operator, tagged with the operator tag
`
	defaultPod = `apiVersion: v1
kind: Pod
metadata:
  name: op
spec:
  containers:
  - name: op
    image: example.com/op/rendered:1.0.0
`
)

func TestDiscover_DeclaredImages(t *testing.T) {
	helmRef := func(version string, overrides map[string]any) recipe.ComponentRef {
		return recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm,
			Source: "oci://example.com/charts", Chart: "op", Version: version, Overrides: overrides}
	}
	const manifestPath = "components/op/manifests/operator.yaml"
	manifest := []byte(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: op
spec:
  template:
    spec:
      containers:
      - name: op
        image: ` + declaredOpImage + "\n")

	tests := []struct {
		name     string
		ref      recipe.ComponentRef
		files    map[string]string
		render   string // chart render, the default pod when empty
		want     []string
		wantCode errors.ErrorCode // empty when no error is expected
		wantMsg  string
		wantWarn string // substring of the component's warning, empty when none
	}{
		{
			name:  "chart version entry, gate off",
			ref:   helmRef("1.0.0", nil),
			files: map[string]string{declaredPath: declaredFixture},
			want:  []string{"example.com/op/initc:1.0.0", "example.com/op/rendered:1.0.0"},
		},
		{
			name:  "chart version entry, gate on",
			ref:   helmRef("1.0.0", map[string]any{"extra": map[string]any{"enabled": true}}),
			files: map[string]string{declaredPath: declaredFixture},
			want: []string{"example.com/op/extra:1.0.0", "example.com/op/initc:1.0.0",
				"example.com/op/rendered:1.0.0"},
		},
		{
			name:  "gate set to false",
			ref:   helmRef("1.0.0", map[string]any{"extra": map[string]any{"enabled": false}}),
			files: map[string]string{declaredPath: declaredFixture},
			want:  []string{"example.com/op/initc:1.0.0", "example.com/op/rendered:1.0.0"},
		},
		{
			name:  "gate set to null",
			ref:   helmRef("1.0.0", map[string]any{"extra": map[string]any{"enabled": nil}}),
			files: map[string]string{declaredPath: declaredFixture},
			want: []string{"example.com/op/extra:1.0.0", "example.com/op/initc:1.0.0",
				"example.com/op/rendered:1.0.0"},
		},
		{
			name: "gate parent set to null",
			ref: recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm,
				Source: "oci://example.com/charts", Chart: "op", Version: "1.0.0", ValuesFile: valuesPath},
			files: map[string]string{declaredPath: declaredFixture, valuesPath: "extra: null\n"},
			want: []string{"example.com/op/extra:1.0.0", "example.com/op/initc:1.0.0",
				"example.com/op/rendered:1.0.0"},
		},
		{
			name:  "gate parent set to a non-map",
			ref:   helmRef("1.0.0", map[string]any{"extra": "on"}),
			files: map[string]string{declaredPath: declaredFixture},
			want: []string{"example.com/op/extra:1.0.0", "example.com/op/initc:1.0.0",
				"example.com/op/rendered:1.0.0"},
		},
		{
			name:  "gate parent unset",
			ref:   helmRef("1.0.0", map[string]any{"other": map[string]any{"enabled": true}}),
			files: map[string]string{declaredPath: declaredFixture},
			want:  []string{"example.com/op/initc:1.0.0", "example.com/op/rendered:1.0.0"},
		},
		{
			name:  "gate set to a non-boolean",
			ref:   helmRef("1.0.0", map[string]any{"extra": map[string]any{"enabled": "True"}}),
			files: map[string]string{declaredPath: declaredFixture},
			want: []string{"example.com/op/extra:1.0.0", "example.com/op/initc:1.0.0",
				"example.com/op/rendered:1.0.0"},
		},
		{
			name:     "pin with no entry warns and declares nothing",
			ref:      helmRef("2.0.0", nil),
			files:    map[string]string{declaredPath: declaredFixture},
			want:     []string{"example.com/op/rendered:1.0.0"},
			wantWarn: `component "op": no entry for chart oci://example.com/charts op@2.0.0`,
		},
		{
			name: "chart relocated to another repository keeps its entry",
			ref: recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm,
				Source: "oci://registry.internal/charts", Chart: "op", Version: "1.0.0"},
			files: map[string]string{declaredPath: declaredFixture},
			want:  []string{"example.com/op/initc:1.0.0", "example.com/op/rendered:1.0.0"},
		},
		{
			name: "relocated chart declared under two other repositories warns",
			ref: recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm,
				Source: "oci://registry.internal/charts", Chart: "op", Version: "1.0.0"},
			files: map[string]string{declaredPath: strings.Replace(declaredFixture, "manifests:", `  - repository: oci://mirror.example.com/charts
    chart: op
    sourceVersion: 1.0.0
    launched:
      - image: mirror.example.com/op/initc:1.0.0
        source: INIT_IMAGE env of the operator
manifests:`, 1)},
			want:     []string{"example.com/op/rendered:1.0.0"},
			wantWarn: "matches 2 entries from other repositories. Add an entry for oci://registry.internal/charts",
		},
		{
			name: "manifest-only ref matched by its operator image",
			ref: recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm,
				ManifestFiles: []string{manifestPath}},
			files: map[string]string{declaredPath: declaredFixture, manifestPath: string(manifest)},
			want:  []string{"docker.io/library/alpine:3.10", declaredOpImage},
		},
		{
			name: "manifest-only ref with another operator image",
			ref: recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm,
				ManifestFiles: []string{manifestPath}},
			files: map[string]string{declaredPath: declaredFixture,
				manifestPath: strings.ReplaceAll(string(manifest), ":v1", ":v2")},
			want:     []string{"example.com/op/operator:v2"},
			wantWarn: `component "op": no entry for an operator image`,
		},
		{
			name: "values entry selected by the component's values",
			ref: recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm,
				ValuesFile: valuesPath, ManifestFiles: []string{manifestPath}},
			files: map[string]string{declaredPath: valuesFixture, valuesPath: "version: \"1.23.0\"\n",
				manifestPath: string(manifest)},
			want: []string{declaredOpImage, "example.com/op/serving:1.23.0"},
		},
		{
			name: "values entry selected after an override",
			ref: recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm, ValuesFile: valuesPath,
				ManifestFiles: []string{manifestPath}, Overrides: map[string]any{"version": "1.22.0"}},
			files: map[string]string{declaredPath: valuesFixture, valuesPath: "version: \"1.23.0\"\n",
				manifestPath: string(manifest)},
			want: []string{declaredOpImage, "example.com/op/serving:1.22.0"},
		},
		{
			name: "value with no entry warns",
			ref: recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm, ValuesFile: valuesPath,
				ManifestFiles: []string{manifestPath}, Overrides: map[string]any{"version": "1.21.0"}},
			files: map[string]string{declaredPath: valuesFixture, valuesPath: "version: \"1.23.0\"\n",
				manifestPath: string(manifest)},
			want:     []string{declaredOpImage},
			wantWarn: `component "op": no entry for value version=1.21.0`,
		},
		{
			name:  "chart and values entries both apply",
			ref:   helmRef("1.0.0", map[string]any{"version": "1.23.0"}),
			files: map[string]string{declaredPath: declaredFixture + strings.TrimPrefix(valuesFixture, "component: op\n")},
			want: []string{"example.com/op/initc:1.0.0", "example.com/op/rendered:1.0.0",
				"example.com/op/serving:1.23.0"},
		},
		{
			name:  "templates resolve to the overridden render",
			ref:   helmRef("1.0.0", nil),
			files: map[string]string{declaredPath: templatedFixture},
			render: `apiVersion: v1
kind: Pod
spec:
  containers:
  - name: op
    image: registry.internal/op/rendered:2.0.0
    env:
    - name: INIT_IMAGE
      value: registry.internal/op/initc:2.0.0
    - name: AGENT_REPO
      value: registry.internal/op/agent
`,
			want: []string{"registry.internal/op/agent:2.0.0", "registry.internal/op/initc:2.0.0",
				"registry.internal/op/rendered:2.0.0"},
		},
		{
			name: "template resolved from a manifest",
			ref: recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm,
				ManifestFiles: []string{manifestPath}},
			files: map[string]string{
				declaredPath: `component: op
manifests:
  - operatorImage: example.com/op/operator:v1
    launched:
      - image: example.com/op/initc:v1
        template: 'example.com/op/initc:{{imageTag "op"}}'
        source: init container tagged with the operator tag
`,
				manifestPath: string(manifest)},
			want: []string{"example.com/op/initc:v1", declaredOpImage},
		},
		{
			name:     "template that does not resolve lists the literal and warns",
			ref:      helmRef("1.0.0", nil),
			files:    map[string]string{declaredPath: templatedFixture},
			want:     []string{"example.com/op/agent:1.0.0", "example.com/op/initc:1.0.0", "example.com/op/rendered:1.0.0"},
			wantWarn: "declared image example.com/op/initc:1.0.0 listed at its default reference",
		},
		{
			name: "unreadable operator manifest warns",
			ref: recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm,
				ManifestFiles: []string{manifestPath}},
			files:    map[string]string{declaredPath: declaredFixture},
			want:     []string{},
			wantWarn: "declared images omitted",
		},
		{
			name:  "no images.yaml declares nothing",
			ref:   helmRef("1.0.0", nil),
			files: map[string]string{},
			want:  []string{"example.com/op/rendered:1.0.0"},
		},
		{
			name:     "file names another component",
			ref:      helmRef("1.0.0", nil),
			files:    map[string]string{declaredPath: strings.Replace(declaredFixture, "component: op", "component: other", 1)},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `of component "op" name component "other"`,
		},
		{
			name:     "malformed file",
			ref:      helmRef("1.0.0", nil),
			files:    map[string]string{declaredPath: "component: op\nbogus: 1\n"},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "parse declared images",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string][]byte{}
			for p, c := range tt.files {
				files[p] = []byte(c)
			}
			rec := &recipe.RecipeResult{
				APIVersion:    recipe.RecipeResultAPIVersion,
				ComponentRefs: []recipe.ComponentRef{tt.ref},
			}
			rec.BindDataProvider(&inMemoryDataProvider{files: files})
			render := tt.render
			if render == "" {
				render = defaultPod
			}
			renderer := &helmtest.MockRenderer{Rendered: map[string][]byte{"op": []byte(render)}}

			got, err := NewLister(WithHelmRenderer(renderer)).Discover(context.Background(), rec)
			if tt.wantCode != "" {
				errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("Discover() error = %v", err)
			}
			if !slices.Equal(got.Images, tt.want) {
				t.Errorf("images = %v, want %v", got.Images, tt.want)
			}
			warnings := strings.Join(got.Components[0].Warnings, "\n")
			if tt.wantWarn == "" && warnings != "" {
				t.Errorf("warnings = %q, want none", warnings)
			}
			if !strings.Contains(warnings, tt.wantWarn) {
				t.Errorf("warnings = %q, want one containing %q", warnings, tt.wantWarn)
			}
		})
	}
}

func TestDeclaredImages_ReadErrors(t *testing.T) {
	ref := recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm,
		Source: "oci://example.com/charts", Chart: "op", Version: "1.0.0"}

	t.Run("provider failure warns", func(t *testing.T) {
		ci := &ComponentImages{Component: "op"}
		read := func(context.Context, string) ([]byte, error) {
			return nil, errors.New(errors.ErrCodeUnavailable, "mount stalled")
		}
		got, err := declaredImages(context.Background(), &inMemoryDataProvider{readFile: read}, ref, nil, nil, nil, ci)
		if err != nil || len(got) != 0 {
			t.Fatalf("declaredImages() = %v, %v, want no images and no error", got, err)
		}
		if len(ci.Warnings) != 1 || !strings.Contains(ci.Warnings[0], "mount stalled") {
			t.Errorf("warnings = %q, want one naming the read failure", ci.Warnings)
		}
	})

	tests := []struct {
		name     string
		ctx      func() context.Context
		read     func(context.Context, string) ([]byte, error)
		wantCode errors.ErrorCode
	}{
		{
			name: "canceled context",
			ctx: func() context.Context {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx
			},
			read: func(ctx context.Context, _ string) ([]byte, error) {
				return nil, ctx.Err()
			},
			wantCode: errors.ErrCodeCanceled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := declaredImages(tt.ctx(), &inMemoryDataProvider{readFile: tt.read}, ref, nil, nil, nil, &ComponentImages{})
			errorstest.WantError(t, err, tt.wantCode, "")
		})
	}
}
