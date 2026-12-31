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
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/helm"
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
	renderedOnlyFixture = `component: op
charts:
  - repository: oci://example.com/charts
    chart: op
    sourceVersion: 1.0.0
    rendered:
      - image: example.com/op/rendered:1.0.0
        pins:
          - tag: image.tag
`
	renderedOnlySecondRepoEntry = `  - repository: oci://mirror.example.com/charts
    chart: op
    sourceVersion: 1.0.0
    rendered:
      - image: mirror.example.com/op/rendered:1.0.0
        pins:
          - tag: image.tag
`
	launchedOtherVersionEntry = `  - repository: oci://example.com/charts
    chart: op
    sourceVersion: 1.1.0
    launched:
      - image: example.com/op/initc:1.1.0
        source: INIT_IMAGE env of the operator
`
	manifestsFixture = `component: op
manifests:
  - operatorImage: example.com/op/operator:1.0.0
    launched:
      - image: example.com/op/initc:1.0.0
        source: INIT_IMAGE env of the operator
`
	gatedFixture = `component: op
charts:
  - repository: oci://example.com/charts
    chart: op
    sourceVersion: 1.0.0
    launched:
      - image: example.com/op/initc:1.0.0
        source: INIT_IMAGE env of the operator
      - image: example.com/op/agent:1.0.0
        enabledBy: agent.enabled
        source: AGENT_IMAGE env of the operator
    rendered:
      - image: example.com/op/cache:1.0.0
        enabledBy: cache.enabled
        pins: [{tag: cache.image.tag}]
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

// templated returns declaredFixture with initc and proxy as the templates of
// its two images, with no template where one is empty.
func templated(initc, proxy string) string {
	out := declaredFixture
	for _, t := range []struct{ image, template string }{
		{"example.com/op/initc:1.0.0", initc}, {"example.com/op/proxy:1.0.0", proxy},
	} {
		if t.template != "" {
			out = strings.Replace(out, "image: "+t.image+"\n",
				"image: "+t.image+"\n        template: '"+t.template+"'\n", 1)
		}
	}
	return out
}

// operatorPod returns defaultPod with its container setting each NAME=value
// in env.
func operatorPod(env ...string) string {
	var b strings.Builder
	b.WriteString(defaultPod + "    env:\n")
	for _, e := range env {
		name, value, _ := strings.Cut(e, "=")
		fmt.Fprintf(&b, "    - name: %s\n      value: %q\n", name, value)
	}
	return b.String()
}

// valuesRenderer renders operatorPod with INIT_REGISTRY set to the chart's
// initRegistry value.
type valuesRenderer struct{}

func (valuesRenderer) Render(_ context.Context, in helm.ChartInput) ([]byte, error) {
	return []byte(operatorPod(fmt.Sprintf("INIT_REGISTRY=%v", in.Values["initRegistry"]))), nil
}

const (
	initcTemplate = `{{env "INIT_REGISTRY"}}/op/initc:1.0.0`
	proxyTemplate = `{{env "PROXY_REGISTRY"}}/op/proxy:1.0.0`
)

// canceledContext returns a context that is already canceled.
func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// readCtxErr fails a read with the error of ctx.
func readCtxErr(ctx context.Context, _ string) ([]byte, error) {
	return nil, ctx.Err()
}

func TestReadDeclaredImages(t *testing.T) {
	expired := func() context.Context {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		t.Cleanup(cancel)
		return ctx
	}
	boundedRead := func(ctx context.Context, _ string) ([]byte, error) {
		deadline, ok := ctx.Deadline()
		if remaining := time.Until(deadline); !ok || remaining <= 0 || remaining > defaults.FileReadTimeout {
			return nil, errors.New(errors.ErrCodeInternal, "read is not bounded by defaults.FileReadTimeout")
		}
		return []byte(declaredFixture), nil
	}

	tests := []struct {
		name     string
		ctx      func() context.Context // context.Background when nil
		comp     string
		file     string // images.yaml of op, absent when empty
		read     func(context.Context, string) ([]byte, error)
		wantNil  bool
		wantCode errors.ErrorCode // empty when no error is expected
		wantMsg  string
	}{
		{name: "file", comp: "op", file: declaredFixture},
		{name: "no file", comp: "op", wantNil: true},
		{name: "read is bounded by FileReadTimeout", comp: "op", read: boundedRead},
		{name: "read failure keeps the provider's code", comp: "op",
			read: func(context.Context, string) ([]byte, error) {
				return nil, errors.New(errors.ErrCodeInvalidRequest, "file too large")
			},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "[INVALID_REQUEST] file too large"},
		{name: "read failure without a code is internal", comp: "op",
			read: func(context.Context, string) ([]byte, error) {
				return nil, fs.ErrPermission
			},
			wantCode: errors.ErrCodeInternal,
			wantMsg:  fmt.Sprintf("failed to read manifest file %q: permission denied", declaredPath)},
		{name: "canceled context", ctx: canceledContext, comp: "op", read: readCtxErr,
			wantCode: errors.ErrCodeCanceled, wantMsg: "read " + declaredPath},
		{name: "read that returns content after cancellation", ctx: canceledContext, comp: "op",
			read: func(context.Context, string) ([]byte, error) {
				return []byte(declaredFixture), nil
			},
			wantCode: errors.ErrCodeCanceled, wantMsg: "read " + declaredPath},
		{name: "expired deadline", ctx: expired, comp: "op", read: readCtxErr,
			wantCode: errors.ErrCodeTimeout, wantMsg: "read " + declaredPath},
		{name: "malformed file", comp: "op", file: "component: op\nbogus: 1\n",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "parse declared images"},
		{name: "file names another component", comp: "op",
			file:     strings.Replace(declaredFixture, "component: op", "component: other", 1),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `of component "op" name component "other"`},
		{name: "name that leaves its directory", comp: "x/../grove",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "not a single path segment"},
		{name: "parent directory name", comp: "..",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "not a single path segment"},
		{name: "current directory name", comp: ".",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "not a single path segment"},
		{name: "backslash in name", comp: `x\op`,
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "not a single path segment"},
		{name: "empty name",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "not a single path segment"},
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

			got, err := ReadDeclaredImages(ctx, dp, tt.comp)
			if tt.wantCode != "" {
				errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("ReadDeclaredImages() error = %v", err)
			}
			if (got == nil) != tt.wantNil {
				t.Fatalf("ReadDeclaredImages() = %+v, want nil %v", got, tt.wantNil)
			}
			if got != nil && (got.Component != "op" || len(got.Charts) != 1) {
				t.Errorf("ReadDeclaredImages() = %+v, want the one charts entry of op", got)
			}
		})
	}
}

func TestDeclaredImages(t *testing.T) {
	failRead := func(context.Context, string) ([]byte, error) {
		return nil, errors.New(errors.ErrCodeUnavailable, "mount stalled")
	}

	gatedTemplated := strings.Replace(gatedFixture, "enabledBy: agent.enabled\n",
		"enabledBy: agent.enabled\n        template: '{{env \"AGENT_REGISTRY\"}}/op/agent:1.0.0'\n", 1)

	tests := []struct {
		name     string
		ctx      func() context.Context // context.Background when nil
		ref      recipe.ComponentRef
		file     string // images.yaml content, absent when empty
		read     func(context.Context, string) ([]byte, error)
		values   map[string]any
		renders  []string
		want     []string
		wantCode errors.ErrorCode // empty when no error is expected
		wantMsg  string
		// wantWarns holds, for each warning in order, substrings it contains.
		wantWarns [][]string
	}{
		{
			name: "no images.yaml declares nothing",
			ref:  declaredHelmRef("oci://example.com/charts", "1.0.0"),
		},
		{
			name: "entry for the deployed chart version, with no template and no render",
			ref:  declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file: declaredFixture,
			want: []string{"example.com/op/initc:1.0.0", "example.com/op/proxy:1.0.0"},
		},
		{
			name:    "template resolves to another reference",
			ref:     declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file:    templated(initcTemplate, proxyTemplate),
			renders: []string{operatorPod("INIT_REGISTRY=registry.internal", "PROXY_REGISTRY=registry.internal")},
			want:    []string{"registry.internal/op/initc:1.0.0", "registry.internal/op/proxy:1.0.0"},
		},
		{
			name:    "template resolves to its image",
			ref:     declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file:    templated(initcTemplate, proxyTemplate),
			renders: []string{operatorPod("INIT_REGISTRY=example.com", "PROXY_REGISTRY=example.com")},
			want:    []string{"example.com/op/initc:1.0.0", "example.com/op/proxy:1.0.0"},
		},
		{
			name:    "templated image beside an untemplated one",
			ref:     declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file:    templated(initcTemplate, ""),
			renders: []string{operatorPod("INIT_REGISTRY=registry.internal", "PROXY_REGISTRY=registry.internal")},
			want:    []string{"registry.internal/op/initc:1.0.0", "example.com/op/proxy:1.0.0"},
		},
		{
			name:    "env the render does not set lists that image at its default and resolves the other",
			ref:     declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file:    templated(initcTemplate, proxyTemplate),
			renders: []string{operatorPod("PROXY_REGISTRY=registry.internal")},
			want:    []string{"example.com/op/initc:1.0.0", "registry.internal/op/proxy:1.0.0"},
			wantWarns: [][]string{{"declared image example.com/op/initc:1.0.0 listed at its default reference: ",
				"the render sets no env INIT_REGISTRY"}},
		},
		{
			name:    "two templates that do not resolve warn once each",
			ref:     declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file:    templated(initcTemplate, proxyTemplate),
			renders: []string{defaultPod},
			want:    []string{"example.com/op/initc:1.0.0", "example.com/op/proxy:1.0.0"},
			wantWarns: [][]string{
				{"declared image example.com/op/initc:1.0.0 listed at its default reference: ", "env INIT_REGISTRY"},
				{"declared image example.com/op/proxy:1.0.0 listed at its default reference: ", "env PROXY_REGISTRY"},
			},
		},
		{
			name:    "templates resolve across several rendered documents",
			ref:     declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file:    templated(initcTemplate, proxyTemplate),
			renders: []string{operatorPod("INIT_REGISTRY=registry.internal"), operatorPod("PROXY_REGISTRY=registry.other")},
			want:    []string{"registry.internal/op/initc:1.0.0", "registry.other/op/proxy:1.0.0"},
		},
		{
			name: "env the render sets to two values",
			ref:  declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file: templated(initcTemplate, ""),
			renders: []string{operatorPod("INIT_REGISTRY=registry.internal") + "---\n" +
				operatorPod("INIT_REGISTRY=registry.other")},
			want: []string{"example.com/op/initc:1.0.0", "example.com/op/proxy:1.0.0"},
			wantWarns: [][]string{{"declared image example.com/op/initc:1.0.0 listed at its default reference: ",
				"the render sets env INIT_REGISTRY to 2 values"}},
		},
		{
			name:    "template that yields an invalid reference",
			ref:     declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file:    templated(initcTemplate, ""),
			renders: []string{operatorPod("INIT_REGISTRY=Not A Registry")},
			want:    []string{"example.com/op/initc:1.0.0", "example.com/op/proxy:1.0.0"},
			wantWarns: [][]string{{"declared image example.com/op/initc:1.0.0 listed at its default reference: ",
				`yields "Not A Registry/op/initc:1.0.0"`}},
		},
		{
			name:    "reference with neither tag nor digest is listed as latest",
			ref:     declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file:    templated(`{{env "INIT_REGISTRY"}}/op/initc`, ""),
			renders: []string{operatorPod("INIT_REGISTRY=registry.internal")},
			want:    []string{"registry.internal/op/initc:latest", "example.com/op/proxy:1.0.0"},
		},
		{
			name: "no render lists every templated image at its default with one warning",
			ref:  declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file: templated(initcTemplate, proxyTemplate),
			want: []string{"example.com/op/initc:1.0.0", "example.com/op/proxy:1.0.0"},
			wantWarns: [][]string{{"declared images listed at their default references: ",
				"no chart render to resolve their templates against"}},
		},
		{
			name:      "render that does not decode lists every templated image at its default with one warning",
			ref:       declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file:      templated(initcTemplate, proxyTemplate),
			renders:   []string{"a: [\n"},
			want:      []string{"example.com/op/initc:1.0.0", "example.com/op/proxy:1.0.0"},
			wantWarns: [][]string{{"declared images listed at their default references: ", "index the chart render"}},
		},
		{
			name:    "file with no template does not index the render",
			ref:     declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file:    declaredFixture,
			renders: []string{"a: [\n"},
			want:    []string{"example.com/op/initc:1.0.0", "example.com/op/proxy:1.0.0"},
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
			name:      "no entry for the deployed version warns and declares nothing",
			ref:       declaredHelmRef("oci://example.com/charts", "2.0.0"),
			file:      declaredFixture,
			wantWarns: [][]string{{`component "op": no entry for chart oci://example.com/charts op@2.0.0`}},
		},
		{
			name: "no entry for the deployed version of a file with only rendered images declares nothing silently",
			ref:  declaredHelmRef("oci://example.com/charts", "2.0.0"),
			file: renderedOnlyFixture,
		},
		{
			name: "entry for the deployed version with only rendered images declares nothing",
			ref:  declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file: renderedOnlyFixture,
		},
		{
			name: "relocated chart declared with only rendered images under two other repositories declares nothing silently",
			ref:  declaredHelmRef("oci://registry.internal/charts", "1.0.0"),
			file: renderedOnlyFixture + renderedOnlySecondRepoEntry,
		},
		{
			name:      "no entry for the deployed version warns when another version's entry lists launched images",
			ref:       declaredHelmRef("oci://example.com/charts", "2.0.0"),
			file:      renderedOnlyFixture + launchedOtherVersionEntry,
			wantWarns: [][]string{{"declared images omitted: ", "op@2.0.0"}},
		},
		{
			name:      "relocated chart declared under two other repositories warns",
			ref:       declaredHelmRef("oci://registry.internal/charts", "1.0.0"),
			file:      declaredFixture + secondRepoEntry,
			wantWarns: [][]string{{"matches 2 entries from other repositories. Add an entry for oci://registry.internal/charts"}},
		},
		{
			name: "manifest-only ref warns and declares nothing",
			ref: recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm,
				ManifestFiles: []string{"components/op/manifests/operator.yaml"}},
			file:      declaredFixture,
			wantWarns: [][]string{{`component "op" declares images in images.yaml but deploys no Helm chart`}},
		},
		{
			name: "kustomize ref warns and declares nothing",
			ref: recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeKustomize,
				Source: "https://github.com/example/op", Path: "deploy", Tag: "v1.0.0"},
			file:      declaredFixture,
			wantWarns: [][]string{{"deploys no Helm chart"}},
		},
		{
			name:     "manifests entries on a Helm ref",
			ref:      declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file:     manifestsFixture,
			wantCode: errors.ErrCodeInvalidRequest,
			wantMsg: `declared images of component "op": manifests entries do not apply to a component that ` +
				`deploys chart oci://example.com/charts op@1.0.0`,
		},
		{
			name: "manifests entries on a kustomize ref",
			ref: recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeKustomize,
				Source: "https://github.com/example/op", Path: "deploy", Tag: "v1.0.0"},
			file:     manifestsFixture,
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "does not support a Kustomize source",
		},
		{
			name: "values entries",
			ref:  recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm},
			file: `component: op
values:
  - {path: version, value: "1", operatorComponent: o, sourceVersion: "1", operators: [{container: m, image: "op:1", launched: []}]}
`,
			wantCode: errors.ErrCodeInvalidRequest,
			wantMsg:  `component "op" has values entries in images.yaml, which mirror list does not read yet`,
		},
		{
			name: "operator blocks in an entry the ref does not deploy",
			ref:  declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file: renderedOnlyFixture + `  - repository: oci://example.com/charts
    chart: op
    sourceVersion: 1.1.0
    operators: [{container: op, image: "registry.internal/op:custom", launched: []}]
`,
			wantCode: errors.ErrCodeInvalidRequest,
			wantMsg: `component "op" has operator blocks in images.yaml, which mirror list does not read yet, so it cannot ` +
				`list the images they launch`,
		},
		{
			name: "operator blocks on a ref with no external chart",
			ref:  recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm},
			file: `component: op
charts:
  - {repository: r, chart: c, sourceVersion: "1", operators: [{container: m, image: "op:1", launched: []}]}
`,
			wantCode: errors.ErrCodeInvalidRequest,
			wantMsg:  `component "op" has operator blocks in images.yaml`,
		},
		{
			name:    "enabledBy the values turn on resolves the template",
			ref:     declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file:    gatedTemplated,
			values:  map[string]any{"agent": map[string]any{"enabled": true}},
			renders: []string{operatorPod("AGENT_REGISTRY=registry.internal")},
			want:    []string{"example.com/op/initc:1.0.0", "registry.internal/op/agent:1.0.0"},
		},
		{
			name:    "enabledBy the values turn off leaves the image out and does not resolve its template",
			ref:     declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file:    gatedTemplated,
			values:  map[string]any{"agent": map[string]any{"enabled": false}},
			renders: []string{defaultPod},
			want:    []string{"example.com/op/initc:1.0.0"},
		},
		{
			name:   "enabledBy the values do not set lists the image",
			ref:    declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file:   gatedFixture,
			values: map[string]any{"agent": map[string]any{"replicas": 1}},
			want:   []string{"example.com/op/initc:1.0.0", "example.com/op/agent:1.0.0"},
		},
		{
			name:    "enabledBy the values do not set is named when the template does not resolve",
			ref:     declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file:    gatedTemplated,
			renders: []string{defaultPod},
			want:    []string{"example.com/op/initc:1.0.0", "example.com/op/agent:1.0.0"},
			wantWarns: [][]string{{"declared image example.com/op/agent:1.0.0, which agent.enabled turns on, " +
				"listed at its default reference: ", "the render sets no env AGENT_REGISTRY"}},
		},
		{
			name:   "enabledBy the values set to a string lists the image with a warning",
			ref:    declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file:   gatedFixture,
			values: map[string]any{"agent": map[string]any{"enabled": "false"}},
			want:   []string{"example.com/op/initc:1.0.0", "example.com/op/agent:1.0.0"},
			wantWarns: [][]string{{"declared image example.com/op/agent:1.0.0 listed, since its enabledBy does not turn it off: ",
				`enabledBy "agent.enabled" is a string in the values`}},
		},
		{
			name:   "enabledBy under a value that is not a map lists the image with a warning",
			ref:    declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file:   gatedFixture,
			values: map[string]any{"agent": nil},
			want:   []string{"example.com/op/initc:1.0.0", "example.com/op/agent:1.0.0"},
			wantWarns: [][]string{{"declared image example.com/op/agent:1.0.0 listed, since its enabledBy does not turn it off: ",
				`enabledBy "agent.enabled" cannot be read from the values`}},
		},
		{
			name: "bare enabledBy lists the image as ungated",
			ref:  declaredHelmRef("oci://example.com/charts", "1.0.0"),
			file: strings.Replace(gatedFixture, "enabledBy: agent.enabled", "enabledBy:", 1),
			want: []string{"example.com/op/initc:1.0.0", "example.com/op/agent:1.0.0"},
		},
		{
			name:      "read failure warns and declares nothing",
			ref:       declaredHelmRef("oci://example.com/charts", "1.0.0"),
			read:      failRead,
			wantWarns: [][]string{{"declared images omitted: " + errors.New(errors.ErrCodeUnavailable, "mount stalled").Error()}},
		},
		{
			name: "read failure with an invalid request code warns and declares nothing",
			ref:  declaredHelmRef("oci://example.com/charts", "1.0.0"),
			read: func(context.Context, string) ([]byte, error) {
				return nil, errors.New(errors.ErrCodeInvalidRequest, "file too large")
			},
			wantWarns: [][]string{{"declared images omitted: " + errors.New(errors.ErrCodeInvalidRequest, "file too large").Error()}},
		},
		{
			name:     "canceled context",
			ctx:      canceledContext,
			ref:      declaredHelmRef("oci://example.com/charts", "1.0.0"),
			read:     readCtxErr,
			wantCode: errors.ErrCodeCanceled, wantMsg: "read " + declaredPath,
		},
		{
			name:     "malformed file fails before the chart check",
			ref:      recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm},
			file:     "component: op\n",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "declares no charts",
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
			var renders [][]byte
			for _, r := range tt.renders {
				renders = append(renders, []byte(r))
			}

			d, readErr, err := readDeclaredImages(ctx, dp, tt.ref.Name)
			var got []string
			if err == nil {
				got, err = declaredImages(tt.ref, d, readErr, nil, tt.values, renders, ci)
			}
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
			if len(ci.Warnings) != len(tt.wantWarns) {
				t.Fatalf("warnings = %q, want %d containing %q", ci.Warnings, len(tt.wantWarns), tt.wantWarns)
			}
			for i, subs := range tt.wantWarns {
				for _, s := range subs {
					if !strings.Contains(ci.Warnings[i], s) {
						t.Errorf("warning %d = %q, want it to contain %q", i, ci.Warnings[i], s)
					}
				}
			}
		})
	}
}

// TestWithoutGatedOffJudgesEachItem covers one image that two items name.
func TestWithoutGatedOffJudgesEachItem(t *testing.T) {
	off := bom.DeclaredImage{Image: "example.com/op/agent:1.0.0", EnabledBy: new("a.enabled")}
	on := bom.DeclaredImage{Image: "example.com/op/agent:1.0.0", EnabledBy: new("b.enabled")}
	values := map[string]any{"a": map[string]any{"enabled": false}, "b": map[string]any{"enabled": true}}

	got := withoutGatedOff(&ComponentImages{}, "op", []bom.DeclaredImage{off, on}, values)
	if want := []bom.DeclaredImage{on}; !reflect.DeepEqual(got, want) {
		t.Errorf("withoutGatedOff() = %+v, want %+v", got, want)
	}
}

func TestDiscover_DeclaredImages(t *testing.T) {
	tests := []struct {
		name       string
		version    string
		file       string // images.yaml content, absent when empty
		render     string // chart render, the default pod when empty
		renderFail bool   // the chart fails to render
		readFail   bool   // the images.yaml read fails with a non-not-found error
		manifest   string // a manifest the component also deploys, absent when empty
		override   string // a --set override, rendered by valuesRenderer when set
		want       []string
		wantCode   errors.ErrorCode // empty when no error is expected
		wantMsg    string
		wantWarns  []string // substring of each of the component's warnings, in order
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
			name:    "templated image follows the render",
			version: "1.0.0",
			file:    templated(initcTemplate, ""),
			render:  operatorPod("INIT_REGISTRY=registry.internal"),
			want: []string{"example.com/op/proxy:1.0.0", "example.com/op/rendered:1.0.0",
				"registry.internal/op/initc:1.0.0"},
		},
		{
			name:    "resolved reference the render also names is listed once",
			version: "1.0.0",
			file:    templated(initcTemplate, ""),
			render: operatorPod("INIT_REGISTRY=registry.internal") + `  - name: initc
    image: registry.internal/op/initc:1.0.0
`,
			want: []string{"example.com/op/proxy:1.0.0", "example.com/op/rendered:1.0.0",
				"registry.internal/op/initc:1.0.0"},
		},
		{
			name:       "chart that fails to render lists templated images at their defaults",
			version:    "1.0.0",
			file:       templated(initcTemplate, proxyTemplate),
			renderFail: true,
			want:       []string{"example.com/op/initc:1.0.0", "example.com/op/proxy:1.0.0"},
			wantWarns: []string{"helm template failed: ",
				"declared images listed at their default references: "},
		},
		{
			name:       "chart that fails to render warns only once for untemplated images",
			version:    "1.0.0",
			file:       declaredFixture,
			renderFail: true,
			want:       []string{"example.com/op/initc:1.0.0", "example.com/op/proxy:1.0.0"},
			wantWarns:  []string{"helm template failed: "},
		},
		{
			name:    "two templates the render does not resolve warn once each",
			version: "1.0.0",
			file:    templated(initcTemplate, proxyTemplate),
			want: []string{"example.com/op/initc:1.0.0", "example.com/op/proxy:1.0.0",
				"example.com/op/rendered:1.0.0"},
			wantWarns: []string{"declared image example.com/op/initc:1.0.0 listed at its default reference: ",
				"declared image example.com/op/proxy:1.0.0 listed at its default reference: "},
		},
		{
			name:      "chart render that does not decode lists templated images at their defaults",
			version:   "1.0.0",
			file:      templated(initcTemplate, proxyTemplate),
			render:    "a: [\n",
			want:      []string{"example.com/op/initc:1.0.0", "example.com/op/proxy:1.0.0"},
			wantWarns: []string{"image extraction failed: ", "index the chart render"},
		},
		{
			name:     "templated image follows a value override",
			version:  "1.0.0",
			file:     templated(initcTemplate, ""),
			override: "op:initRegistry=registry.internal",
			want: []string{"example.com/op/proxy:1.0.0", "example.com/op/rendered:1.0.0",
				"registry.internal/op/initc:1.0.0"},
		},
		{
			name:     "manifests are not read to resolve a template",
			version:  "1.0.0",
			file:     templated(initcTemplate, ""),
			render:   operatorPod("INIT_REGISTRY=registry.internal"),
			manifest: "{{- if .Values.enabled }}\n" + operatorPod("INIT_REGISTRY=registry.manifest") + "{{- end }}\n",
			want: []string{"example.com/op/proxy:1.0.0", "example.com/op/rendered:1.0.0",
				"registry.internal/op/initc:1.0.0"},
		},
		{
			name:    "no images.yaml lists only the render",
			version: "1.0.0",
			want:    []string{"example.com/op/rendered:1.0.0"},
		},
		{
			name:      "no entry for the deployed version keeps the rendered images",
			version:   "2.0.0",
			file:      declaredFixture,
			want:      []string{"example.com/op/rendered:1.0.0"},
			wantWarns: []string{"op@2.0.0"},
		},
		{
			name:    "no entry for the deployed version of a file with only rendered images keeps the render with no warning",
			version: "2.0.0",
			file:    renderedOnlyFixture,
			want:    []string{"example.com/op/rendered:1.0.0"},
		},
		{
			name:      "read failure keeps the rendered images",
			version:   "1.0.0",
			readFail:  true,
			want:      []string{"example.com/op/rendered:1.0.0"},
			wantWarns: []string{"mount stalled"},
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
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "manifests entries do not apply to a component that deploys chart",
		},
		{
			name:     "value override that turns enabledBy off leaves the image out",
			version:  "1.0.0",
			file:     gatedFixture,
			override: "op:agent.enabled=false",
			want:     []string{"example.com/op/initc:1.0.0", "example.com/op/rendered:1.0.0"},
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
			ref := declaredHelmRef("oci://example.com/charts", tt.version)
			if tt.manifest != "" {
				ref.ManifestFiles = []string{"components/op/manifests/op.yaml"}
				dp.files[ref.ManifestFiles[0]] = []byte(tt.manifest)
			}
			rec := &recipe.RecipeResult{
				APIVersion:    recipe.RecipeResultAPIVersion,
				ComponentRefs: []recipe.ComponentRef{ref},
			}
			rec.BindDataProvider(dp)
			render := tt.render
			if render == "" {
				render = defaultPod
			}
			mock := &helmtest.MockRenderer{Rendered: map[string][]byte{"op": []byte(render)}}
			if tt.renderFail {
				mock.Errs = map[string]error{"op": errors.New(errors.ErrCodeUnavailable, "chart unreachable")}
			}
			opts := []Option{WithHelmRenderer(mock)}
			if tt.override != "" {
				dp.files["registry.yaml"] = []byte("apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents: []\n")
				opts = []Option{WithHelmRenderer(valuesRenderer{}),
					WithValueOverridesForTest(t, []config.ComponentPath{mustParseOverride(t, tt.override)})}
			}

			got, err := NewLister(opts...).Discover(context.Background(), rec)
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
			if len(warnings) != len(tt.wantWarns) {
				t.Fatalf("warnings = %q, want %d containing %q", warnings, len(tt.wantWarns), tt.wantWarns)
			}
			for i, w := range tt.wantWarns {
				if !strings.Contains(warnings[i], w) {
					t.Errorf("warning %d = %q, want it to contain %q", i, warnings[i], w)
				}
			}
		})
	}
}

func TestDiscover_ManifestsEntries(t *testing.T) {
	const (
		manifestPath = "components/op/manifests/operator.yaml"
		prePath      = "components/op/manifests/pre.yaml"
		operator1    = "example.com/op/operator:1.0.0"
		configMap    = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: op\n"
	)
	deployment := func(image string) string {
		return "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: op\nspec:\n  template:\n    spec:\n" +
			"      containers:\n      - name: op\n        image: " + image + "\n"
	}
	twoEntries := manifestsFixture + `  - operatorImage: example.com/op/operator:2.0.0
    launched:
      - image: example.com/op/initc:2.0.0
        source: INIT_IMAGE env of the operator
`
	tests := []struct {
		name     string
		file     string // images.yaml content, manifestsFixture when empty
		manifest string // content of manifestPath
		pre      string // content of prePath, a pre-manifest, absent when empty
		override string // a --set override
		refPath  string // the manifest path the ref names, manifestPath when empty
		readFail bool   // the read of manifestPath fails
		want     []string
		// wantBareUse holds the images with a manifest use that names no document.
		wantBareUse []string
		wantWarn    bool             // that its declared images are omitted
		wantMsg     string           // substring of the error, none when empty
		wantCode    errors.ErrorCode // of that error, ErrCodeInvalidRequest when empty
	}{
		{name: "entry for the operator the manifests run", manifest: deployment(operator1),
			want: []string{"example.com/op/initc:1.0.0", operator1}},
		{name: "values that change the operator image choose its entry", file: twoEntries,
			manifest: deployment("'{{ .Values.op.image }}'"), override: "op:image=example.com/op/operator:2.0.0",
			want: []string{"example.com/op/initc:2.0.0", "example.com/op/operator:2.0.0"}},
		{name: "values that set an invalid operator image", manifest: deployment("'{{ .Values.op.image }}'"),
			override: "op:image=example.com/op/operator:1.0.0@sha256:bad",
			wantMsg:  `runs container image "example.com/op/operator:1.0.0@sha256:bad": `},
		{name: "invalid image beside a declared operator",
			manifest: deployment(operator1) + "      - name: second\n        image: example.com/op/sidecar:1.0.0@sha256:bad\n",
			wantMsg:  `runs container image "example.com/op/sidecar:1.0.0@sha256:bad": `},
		{name: "values that replace one of two declared operators", file: twoEntries, wantWarn: true,
			manifest: deployment("'{{ .Values.op.image }}'") + "      - name: second\n        image: example.com/op/operator:2.0.0\n",
			override: "op:image=example.com/op/operator:9.0.0",
			want: []string{"example.com/op/initc:2.0.0", "example.com/op/operator:2.0.0",
				"example.com/op/operator:9.0.0"}},
		{name: "container image with no tag",
			manifest:    deployment(operator1) + "      - name: sidecar\n        image: op/sidecar\n",
			want:        []string{"example.com/op/initc:1.0.0", operator1, "op/sidecar"},
			wantBareUse: []string{"op/sidecar"}},
		{name: "manifests that run no container", manifest: configMap},
		{name: "manifest path that is not clean", manifest: deployment(operator1),
			refPath: "components/op/manifests/./operator.yaml", want: []string{"example.com/op/initc:1.0.0", operator1}},
		{name: "template on a launched image", manifest: deployment(operator1),
			file: strings.Replace(manifestsFixture, "        source:",
				"        template: '{{env \"INIT_IMAGE\"}}'\n        source:", 1),
			wantMsg: "has a template, which nothing resolves for a manifests entry"},
		{name: "manifest that does not read", manifest: deployment(operator1), readFail: true,
			wantMsg: "its manifest " + manifestPath + " does not read", wantCode: errors.ErrCodeUnavailable},
		{name: "pre-manifest that runs another operator as Flux renders it", manifest: configMap,
			pre:     deployment("example.com/{{ .Chart.Name }}/operator:1.0.0"),
			wantMsg: "differ when rendered as Flux renders it, in the op-pre chart"},
		{name: "component the mirror list does not deploy", manifest: deployment("example.com/other/operator:1.0.0"),
			override: "op:enabled=false"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := cmp.Or(tt.file, manifestsFixture)
			dp := &inMemoryDataProvider{files: map[string][]byte{
				declaredPath:    []byte(file),
				manifestPath:    []byte(tt.manifest),
				"registry.yaml": []byte("apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents: []\n"),
			}}
			refPath := cmp.Or(tt.refPath, manifestPath)
			dp.files[refPath] = []byte(tt.manifest)
			ref := recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm, Namespace: "op-system",
				ManifestFiles: []string{refPath}, Overrides: map[string]any{"image": operator1}}
			if tt.pre != "" {
				ref.PreManifestFiles = []string{prePath}
				dp.files[prePath] = []byte(tt.pre)
			}
			if tt.readFail {
				files := dp.files
				dp.readFile = func(ctx context.Context, p string) ([]byte, error) {
					if p == manifestPath {
						return nil, errors.New(errors.ErrCodeUnavailable, "mount stalled")
					}
					return (&inMemoryDataProvider{files: files}).ReadFile(ctx, p)
				}
			}
			rec := &recipe.RecipeResult{
				APIVersion:    recipe.RecipeResultAPIVersion,
				ComponentRefs: []recipe.ComponentRef{ref},
			}
			rec.BindDataProvider(dp)
			var opts []Option
			if tt.override != "" {
				opts = append(opts, WithValueOverridesForTest(t, []config.ComponentPath{mustParseOverride(t, tt.override)}))
			}

			got, err := NewLister(opts...).Discover(context.Background(), rec)
			if tt.wantMsg != "" {
				code := cmp.Or(tt.wantCode, errors.ErrCodeInvalidRequest)
				errorstest.WantError(t, err, code, tt.wantMsg)
				errorstest.WantError(t, err, code, `component "op"`)
				return
			}
			if err != nil {
				t.Fatalf("Discover() error = %v", err)
			}
			if !slices.Equal(got.Images, tt.want) {
				t.Errorf("images = %v, want %v", got.Images, tt.want)
			}
			var bareUse []string
			for _, c := range got.Components {
				if tt.wantWarn {
					if len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], "declared images omitted") {
						t.Errorf("warnings = %v, want one that declared images are omitted", c.Warnings)
					}
				} else if len(c.Warnings) > 0 {
					t.Errorf("warnings = %v, want none", c.Warnings)
				}
				for _, img := range slices.Sorted(maps.Keys(c.Uses)) {
					if slices.Contains(c.Uses[img], ImageUse{Source: SourceManifest}) {
						bareUse = append(bareUse, img)
					}
				}
			}
			if !slices.Equal(bareUse, tt.wantBareUse) {
				t.Errorf("images with a manifest use that names no document = %v, want %v", bareUse, tt.wantBareUse)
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
