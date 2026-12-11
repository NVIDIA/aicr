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
	"io/fs"
	"slices"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/helm/helmtest"
	"aicr.run/pkg/recipe"
)

const (
	declaredPath    = "components/op/images.yaml"
	declaredFixture = `component: op
charts:
  - repository: oci://example.com/charts
    chart: op
    sourceVersion: 1.0.0
    launched:
      - image: example.com/op/initc:1.0.0
        source: INIT_IMAGE env of the operator
      - image: example.com/op/proxy:1.0.0
        source: PROXY_IMAGE env of the operator
`
	secondRepoEntry = `  - repository: oci://mirror.example.com/charts
    chart: op
    sourceVersion: 1.0.0
    launched:
      - image: mirror.example.com/op/initc:1.0.0
        source: INIT_IMAGE env of the operator
`
	manifestsFixture = `component: op
manifests:
  - operatorImage: example.com/op/operator:1.0.0
    launched:
      - image: example.com/op/initc:1.0.0
        source: INIT_IMAGE env of the operator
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

func declaredHelmRef(source, version string) recipe.ComponentRef {
	return recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm,
		Source: source, Chart: "op", Version: version}
}

func TestDeclaredImages(t *testing.T) {
	canceled := func() context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}
	expired := func() context.Context {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		t.Cleanup(cancel)
		return ctx
	}
	failRead := func(context.Context, string) ([]byte, error) {
		return nil, errors.New(errors.ErrCodeUnavailable, "mount stalled")
	}
	ctxRead := func(ctx context.Context, _ string) ([]byte, error) {
		return nil, ctx.Err()
	}
	boundedRead := func(ctx context.Context, _ string) ([]byte, error) {
		deadline, ok := ctx.Deadline()
		if remaining := time.Until(deadline); !ok || remaining <= 0 || remaining > defaults.FileReadTimeout {
			return nil, errors.New(errors.ErrCodeInternal, "read is not bounded by defaults.FileReadTimeout")
		}
		return nil, fs.ErrNotExist
	}

	tests := []struct {
		name     string
		ctx      func() context.Context // context.Background when nil
		ref      recipe.ComponentRef
		file     string // images.yaml content, absent when empty
		read     func(context.Context, string) ([]byte, error)
		want     []string
		wantCode errors.ErrorCode // empty when no error is expected
		wantMsg  string
		wantWarn string // substring of the only warning, empty when none
	}{
		{
			name: "no images.yaml declares nothing",
			ref:  declaredHelmRef("oci://example.com/charts", "1.0.0"),
		},
		{
			name: "read is bounded by FileReadTimeout",
			ref:  declaredHelmRef("oci://example.com/charts", "1.0.0"),
			read: boundedRead,
		},
		{
			name: "entry for the deployed chart version",
			ref:  declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file: declaredFixture,
			want: []string{"example.com/op/initc:1.0.0", "example.com/op/proxy:1.0.0"},
		},
		{
			name: "source-only ref matches by component name",
			ref: recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm,
				Source: "oci://example.com/charts", Version: "1.0.0"},
			file: declaredFixture,
			want: []string{"example.com/op/initc:1.0.0", "example.com/op/proxy:1.0.0"},
		},
		{
			name: "chart relocated to another repository keeps its entry",
			ref:  declaredHelmRef("oci://registry.internal/charts", "1.0.0"),
			file: declaredFixture,
			want: []string{"example.com/op/initc:1.0.0", "example.com/op/proxy:1.0.0"},
		},
		{
			name:     "no entry for the deployed version warns and declares nothing",
			ref:      declaredHelmRef("oci://example.com/charts", "2.0.0"),
			file:     declaredFixture,
			wantWarn: `component "op": no entry for chart oci://example.com/charts op@2.0.0`,
		},
		{
			name:     "relocated chart declared under two other repositories warns",
			ref:      declaredHelmRef("oci://registry.internal/charts", "1.0.0"),
			file:     declaredFixture + secondRepoEntry,
			wantWarn: "matches 2 entries from other repositories. Add an entry for oci://registry.internal/charts",
		},
		{
			name: "manifest-only ref warns and declares nothing",
			ref: recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm,
				ManifestFiles: []string{"components/op/manifests/operator.yaml"}},
			file:     declaredFixture,
			wantWarn: `component "op" declares images in images.yaml but deploys no Helm chart`,
		},
		{
			name: "kustomize ref warns and declares nothing",
			ref: recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeKustomize,
				Source: "https://github.com/example/op", Path: "deploy", Tag: "v1.0.0"},
			file:     declaredFixture,
			wantWarn: "deploys no Helm chart",
		},
		{
			name:     "manifests entries on a Helm ref",
			ref:      declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file:     manifestsFixture,
			wantCode: errors.ErrCodeInvalidRequest,
			wantMsg:  `component "op" has manifests entries in images.yaml, which mirror list does not read yet`,
		},
		{
			name: "manifests entries on a kustomize ref",
			ref: recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeKustomize,
				Source: "https://github.com/example/op", Path: "deploy", Tag: "v1.0.0"},
			file:     manifestsFixture,
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "has manifests entries",
		},
		{
			name: "manifests entries on a manifest-only ref",
			ref: recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm,
				ManifestFiles: []string{"components/op/manifests/operator.yaml"}},
			file:     manifestsFixture,
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "has manifests entries",
		},
		{
			name:     "read failure warns and declares nothing",
			ref:      declaredHelmRef("oci://example.com/charts", "1.0.0"),
			read:     failRead,
			wantWarn: "declared images omitted: ",
		},
		{
			name:     "canceled context",
			ctx:      canceled,
			ref:      declaredHelmRef("oci://example.com/charts", "1.0.0"),
			read:     ctxRead,
			wantCode: errors.ErrCodeCanceled, wantMsg: "read " + declaredPath,
		},
		{
			name: "read that returns content after cancellation",
			ctx:  canceled,
			ref:  declaredHelmRef("oci://example.com/charts", "1.0.0"),
			read: func(context.Context, string) ([]byte, error) {
				return []byte(declaredFixture), nil
			},
			wantCode: errors.ErrCodeCanceled, wantMsg: "read " + declaredPath,
		},
		{
			name:     "expired deadline",
			ctx:      expired,
			ref:      declaredHelmRef("oci://example.com/charts", "1.0.0"),
			read:     ctxRead,
			wantCode: errors.ErrCodeTimeout, wantMsg: "read " + declaredPath,
		},
		{
			name:     "malformed file",
			ref:      declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file:     "component: op\nbogus: 1\n",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "parse declared images",
		},
		{
			name:     "malformed file fails before the chart check",
			ref:      recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm},
			file:     "component: op\n",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "declares no charts",
		},
		{
			name:     "name that leaves its directory",
			ref:      recipe.ComponentRef{Name: "x/../grove", Type: recipe.ComponentTypeHelm},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "not a single path segment",
		},
		{
			name:     "parent directory name",
			ref:      recipe.ComponentRef{Name: "..", Type: recipe.ComponentTypeHelm},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "not a single path segment",
		},
		{
			name:     "current directory name",
			ref:      recipe.ComponentRef{Name: ".", Type: recipe.ComponentTypeHelm},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "not a single path segment",
		},
		{
			name:     "backslash in name",
			ref:      recipe.ComponentRef{Name: `x\op`, Type: recipe.ComponentTypeHelm},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "not a single path segment",
		},
		{
			name:     "empty name",
			ref:      recipe.ComponentRef{Type: recipe.ComponentTypeHelm},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "not a single path segment",
		},
		{
			name:     "file names another component",
			ref:      declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file:     strings.Replace(declaredFixture, "component: op", "component: other", 1),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `of component "op" name component "other"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.ctx != nil {
				ctx = tt.ctx()
			}
			dp := &inMemoryDataProvider{files: map[string][]byte{}, readFile: tt.read}
			if tt.file != "" {
				dp.files[declaredPath] = []byte(tt.file)
			}
			ci := &ComponentImages{Component: "op"}

			got, err := declaredImages(ctx, dp, tt.ref, ci)
			if tt.wantCode != "" {
				errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("declaredImages() error = %v", err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("declaredImages() = %v, want %v", got, tt.want)
			}
			if tt.wantWarn == "" {
				if len(ci.Warnings) != 0 {
					t.Errorf("warnings = %q, want none", ci.Warnings)
				}
				return
			}
			if len(ci.Warnings) != 1 || !strings.Contains(ci.Warnings[0], tt.wantWarn) {
				t.Errorf("warnings = %q, want one containing %q", ci.Warnings, tt.wantWarn)
			}
		})
	}
}

func TestDiscover_DeclaredImages(t *testing.T) {
	tests := []struct {
		name     string
		version  string
		file     string // images.yaml content, absent when empty
		render   string // chart render, the default pod when empty
		readFail bool   // the images.yaml read fails with a non-not-found error
		want     []string
		wantCode errors.ErrorCode // empty when no error is expected
		wantMsg  string
		wantWarn string // substring of the component's only warning, empty when none
	}{
		{
			name:    "declared images join the rendered ones",
			version: "1.0.0",
			file:    declaredFixture,
			want: []string{"example.com/op/initc:1.0.0", "example.com/op/proxy:1.0.0",
				"example.com/op/rendered:1.0.0"},
		},
		{
			name:    "image the render already found is listed once",
			version: "1.0.0",
			file:    declaredFixture,
			render: defaultPod + `  - name: proxy
    image: example.com/op/proxy:1.0.0
`,
			want: []string{"example.com/op/initc:1.0.0", "example.com/op/proxy:1.0.0",
				"example.com/op/rendered:1.0.0"},
		},
		{
			name:    "no images.yaml lists only the render",
			version: "1.0.0",
			want:    []string{"example.com/op/rendered:1.0.0"},
		},
		{
			name:     "no entry for the deployed version keeps the rendered images",
			version:  "2.0.0",
			file:     declaredFixture,
			want:     []string{"example.com/op/rendered:1.0.0"},
			wantWarn: "op@2.0.0",
		},
		{
			name:     "read failure keeps the rendered images",
			version:  "1.0.0",
			readFail: true,
			want:     []string{"example.com/op/rendered:1.0.0"},
			wantWarn: "mount stalled",
		},
		{
			name:     "malformed file fails discovery",
			version:  "1.0.0",
			file:     "component: op\nbogus: 1\n",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "parse declared images",
		},
		{
			name:     "manifests entries on a Helm component fail discovery",
			version:  "1.0.0",
			file:     manifestsFixture,
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "has manifests entries",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dp := &inMemoryDataProvider{files: map[string][]byte{}}
			if tt.file != "" {
				dp.files[declaredPath] = []byte(tt.file)
			}
			if tt.readFail {
				files := dp.files
				dp.readFile = func(ctx context.Context, p string) ([]byte, error) {
					if p == declaredPath {
						return nil, errors.New(errors.ErrCodeUnavailable, "mount stalled")
					}
					return (&inMemoryDataProvider{files: files}).ReadFile(ctx, p)
				}
			}
			rec := &recipe.RecipeResult{
				APIVersion:    recipe.RecipeResultAPIVersion,
				ComponentRefs: []recipe.ComponentRef{declaredHelmRef("oci://example.com/charts", tt.version)},
			}
			rec.BindDataProvider(dp)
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
			if c := got.Components[0]; !slices.Equal(c.Images, tt.want) {
				t.Errorf("component images = %v, want %v", c.Images, tt.want)
			}
			warnings := got.Components[0].Warnings
			if tt.wantWarn == "" {
				if len(warnings) != 0 {
					t.Errorf("warnings = %q, want none", warnings)
				}
				return
			}
			if len(warnings) != 1 || !strings.Contains(warnings[0], tt.wantWarn) {
				t.Errorf("warnings = %q, want one containing %q", warnings, tt.wantWarn)
			}
		})
	}
}

func TestDiscover_RenderedOnlyEntryOfLaunchingComponentFails(t *testing.T) {
	dp := &inMemoryDataProvider{files: map[string][]byte{"components/grove/images.yaml": []byte(`component: grove
charts:
  - repository: oci://ghcr.io/ai-dynamo/grove
    chart: grove-charts
    sourceVersion: v0.1.0-alpha.17
    rendered: [{image: "ghcr.io/ai-dynamo/grove/grove-operator:v0.1.0-alpha.17", pins: [{tag: image.tag}]}]
`)}}
	rec := &recipe.RecipeResult{
		APIVersion: recipe.RecipeResultAPIVersion,
		ComponentRefs: []recipe.ComponentRef{{Name: "grove", Type: recipe.ComponentTypeHelm,
			Source: "oci://ghcr.io/ai-dynamo/grove", Chart: "grove-charts", Version: "v0.1.0-alpha.17"}},
	}
	rec.BindDataProvider(dp)
	renderer := &helmtest.MockRenderer{Rendered: map[string][]byte{"grove": []byte(defaultPod)}}

	_, err := NewLister(WithHelmRenderer(renderer)).Discover(context.Background(), rec)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "lists no launched images")
}
