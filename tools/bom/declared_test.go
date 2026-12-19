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

package main

import (
	"cmp"
	"context"
	stderrors "errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/fileformat"
	"aicr.run/pkg/helm"
	"aicr.run/pkg/helm/helmtest"
	"aicr.run/pkg/manifest"
)

// declaredFixture returns an images.yaml naming component name.
func declaredFixture(name string) string {
	return fmt.Sprintf(`component: %s
charts:
  - repository: https://charts.example.com
    chart: example/op
    sourceVersion: 1.0.0
    launched:
      - image: example.com/op/initc:1.0.0
        source: INIT_IMAGE env of the operator
      - image: example.com/op/proxy:1.0.0
        source: compiled-in default
  - repository: https://charts.example.com
    chart: example/op
    sourceVersion: 2.0.0
    launched:
      - image: example.com/op/initc:2.0.0
        source: INIT_IMAGE env of the operator
  - repository: oci://mirror.example.com/charts
    chart: op
    sourceVersion: 0.9.0
    launched:
      - image: mirror.example.com/op/initc:0.9.0
        source: INIT_IMAGE env of the operator
`, name)
}

const declaredEnabledByFixture = `component: op
charts:
  - repository: https://charts.example.com
    chart: example/op
    sourceVersion: 1.0.0
    launched:
      - image: example.com/op/initc:1.0.0
        source: INIT_IMAGE env of the operator
      - image: example.com/op/agent:1.0.0
        enabledBy: agent.enabled
        source: AGENT_IMAGE env of the operator
`

// declaredTree returns a recipes tree whose component op has content as its
// images.yaml, or no images.yaml when content is empty.
func declaredTree(t *testing.T, content string) string {
	t.Helper()
	if content == "" {
		return writeRecipeTree(t, nil)
	}
	return writeRecipeTree(t, map[string]string{"components/op/images.yaml": content})
}

// declaredManifestsFixture is an images.yaml of component op with manifest
// entries for two operator images.
const declaredManifestsFixture = `component: op
manifests:
  - operatorImage: example.com/op/operator:1.0.0
    launched:
      - image: docker.io/library/alpine:3.10
        source: compiled-in default
  - operatorImage: example.com/op/helper:1.0.0
    launched:
      - image: example.com/op/helper-init:1.0.0
        source: HELPER_INIT_IMAGE env
`

func helmOp() component {
	return component{Name: "op", Helm: helmCfg{DefaultRepository: "https://charts.example.com",
		DefaultChart: "example/op", DefaultVersion: "1.0.0"}}
}

func TestReadDeclaredImages(t *testing.T) {
	tests := []struct {
		name      string
		root      func(t *testing.T) string
		comp      component
		version   string
		manifests []string // images the component's manifests deploy
		want      []string
		wantCode  errors.ErrorCode // empty when no error is expected
		wantMsg   string
	}{
		{
			name:    "helm entry at the surveyed version",
			root:    func(t *testing.T) string { return declaredTree(t, declaredFixture("op")) },
			comp:    helmOp(),
			version: "1.0.0",
			want:    []string{"example.com/op/initc:1.0.0", "example.com/op/proxy:1.0.0"},
		},
		{
			name:     "variant version declared only for another publisher fails",
			root:     func(t *testing.T) string { return declaredTree(t, declaredFixture("op")) },
			comp:     helmOp(),
			version:  "0.9.0",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "no entry for chart https://charts.example.com op@0.9.0",
		},
		{
			name: "variant version from an undeclared repository uses the only entry",
			root: func(t *testing.T) string { return declaredTree(t, declaredFixture("op")) },
			comp: component{Name: "op", Helm: helmCfg{DefaultRepository: "oci://registry.internal/charts",
				DefaultChart: "op", DefaultVersion: "0.9.0"}},
			version: "0.9.0",
			want:    []string{"mirror.example.com/op/initc:0.9.0"},
		},
		{
			name:     "helm version with no entry",
			root:     func(t *testing.T) string { return declaredTree(t, declaredFixture("op")) },
			comp:     helmOp(),
			version:  "3.0.0",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `component "op": no entry for chart https://charts.example.com op@3.0.0`,
		},
		{
			name:      "manifest-only component with a matching entry",
			root:      func(t *testing.T) string { return declaredTree(t, declaredManifestsFixture) },
			comp:      component{Name: "op"},
			manifests: []string{"example.com/op/operator:1.0.0", "example.com/op/sidecar:1.0.0"},
			want:      []string{"docker.io/library/alpine:3.10"},
		},
		{
			name:      "manifest-only component deploying both declared operators",
			root:      func(t *testing.T) string { return declaredTree(t, declaredManifestsFixture) },
			comp:      component{Name: "op"},
			manifests: []string{"example.com/op/helper:1.0.0", "example.com/op/operator:1.0.0"},
			want:      []string{"docker.io/library/alpine:3.10", "example.com/op/helper-init:1.0.0"},
		},
		{
			name:      "manifest-only component deploying another operator version",
			root:      func(t *testing.T) string { return declaredTree(t, declaredManifestsFixture) },
			comp:      component{Name: "op"},
			manifests: []string{"example.com/op/operator:2.0.0"},
			wantCode:  errors.ErrCodeInvalidRequest,
			wantMsg:   `component "op": no entry for operator image example.com/op/operator:2.0.0, which its manifests deploy`,
		},
		{
			name:      "manifest-only component with no matching entry",
			root:      func(t *testing.T) string { return declaredTree(t, declaredManifestsFixture) },
			comp:      component{Name: "op"},
			manifests: []string{"example.com/other:1.0.0"},
			wantCode:  errors.ErrCodeInvalidRequest,
			wantMsg: `component "op": no entry for an operator image among the images its manifests deploy, ` +
				`["example.com/other:1.0.0"]`,
		},
		{
			name:      "manifest-only component with only chart entries",
			root:      func(t *testing.T) string { return declaredTree(t, declaredFixture("op")) },
			comp:      component{Name: "op"},
			manifests: []string{"example.com/op/operator:1.0.0"},
			wantCode:  errors.ErrCodeInvalidRequest,
			wantMsg:   `component "op": no entry for an operator image among the images its manifests deploy`,
		},
		{
			name:      "helm component with only manifest entries",
			root:      func(t *testing.T) string { return declaredTree(t, declaredManifestsFixture) },
			comp:      helmOp(),
			version:   "1.0.0",
			manifests: []string{"example.com/op/operator:1.0.0"},
			wantCode:  errors.ErrCodeInvalidRequest,
			wantMsg:   `component "op": no entry for chart https://charts.example.com op@1.0.0`,
		},
		{
			name: "manifest-only component with a template on a manifests entry",
			root: func(t *testing.T) string {
				return declaredTree(t, declaredManifestsFixture+
					"  - operatorImage: example.com/op/other:1.0.0\n"+
					"    launched: [{image: example.com/op/x:1.0.0, template: '{{env \"X\"}}', source: env}]\n")
			},
			comp:      component{Name: "op"},
			manifests: []string{"example.com/op/operator:1.0.0"},
			wantCode:  errors.ErrCodeInvalidRequest,
			wantMsg: `component "op": launched image example.com/op/x:1.0.0 of the recipes/components/op/images.yaml ` +
				"entry for operator image example.com/op/other:1.0.0 has a template, which nothing resolves",
		},
		{
			name:    "helm component with an enabledBy image",
			root:    func(t *testing.T) string { return declaredTree(t, declaredEnabledByFixture) },
			comp:    helmOp(),
			version: "1.0.0",
			want:    []string{"example.com/op/initc:1.0.0", "example.com/op/agent:1.0.0"},
		},
		{
			name: "enabledBy the values set to a string",
			root: func(t *testing.T) string {
				return writeRecipeTree(t, map[string]string{"components/op/images.yaml": declaredEnabledByFixture,
					"components/op/values.yaml": "agent: {enabled: \"true\"}\n"})
			},
			comp:     helmOp(),
			version:  "1.0.0",
			wantCode: errors.ErrCodeInvalidRequest,
			wantMsg: `component "op": the enabledBy of launched image example.com/op/agent:1.0.0 in ` +
				"recipes/components/op/images.yaml cannot be read from recipes/components/op/values.yaml: " +
				`[INVALID_REQUEST] enabledBy "agent.enabled" is a string in the values`,
		},
		{
			name: "values that do not parse beside an enabledBy image",
			root: func(t *testing.T) string {
				return writeRecipeTree(t, map[string]string{"components/op/images.yaml": declaredEnabledByFixture,
					"components/op/values.yaml": "a: [b"})
			},
			comp:     helmOp(),
			version:  "1.0.0",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "parse components/op/values.yaml",
		},
		{
			name: "values whose second document sets the gate to a string",
			root: func(t *testing.T) string {
				return writeRecipeTree(t, map[string]string{"components/op/images.yaml": declaredEnabledByFixture,
					"components/op/values.yaml": "agent: {enabled: false}\n---\nagent: {enabled: \"true\"}\n"})
			},
			comp:     helmOp(),
			version:  "1.0.0",
			wantCode: errors.ErrCodeInvalidRequest,
			wantMsg:  "components/op/values.yaml holds more than one YAML document",
		},
		{
			name: "values that end with an empty document",
			root: func(t *testing.T) string {
				return writeRecipeTree(t, map[string]string{"components/op/images.yaml": declaredEnabledByFixture,
					"components/op/values.yaml": "agent: {enabled: false}\n---\n"})
			},
			comp:     helmOp(),
			version:  "1.0.0",
			wantCode: errors.ErrCodeInvalidRequest,
			wantMsg:  "components/op/values.yaml holds more than one YAML document",
		},
		{
			name: "values whose second document does not parse",
			root: func(t *testing.T) string {
				return writeRecipeTree(t, map[string]string{"components/op/images.yaml": declaredEnabledByFixture,
					"components/op/values.yaml": "agent: {enabled: false}\n---\na: [b"})
			},
			comp:     helmOp(),
			version:  "1.0.0",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "parse components/op/values.yaml",
		},
		{
			name: "values that hold only a comment beside an enabledBy image",
			root: func(t *testing.T) string {
				return writeRecipeTree(t, map[string]string{"components/op/images.yaml": declaredEnabledByFixture,
					"components/op/values.yaml": "# no values\n"})
			},
			comp:    helmOp(),
			version: "1.0.0",
			want:    []string{"example.com/op/initc:1.0.0", "example.com/op/agent:1.0.0"},
		},
		{
			name: "values with one document after a marker beside an enabledBy image",
			root: func(t *testing.T) string {
				return writeRecipeTree(t, map[string]string{"components/op/images.yaml": declaredEnabledByFixture,
					"components/op/values.yaml": "---\nagent: {enabled: false}\n"})
			},
			comp:    helmOp(),
			version: "1.0.0",
			want:    []string{"example.com/op/initc:1.0.0", "example.com/op/agent:1.0.0"},
		},
		{
			name: "values that do not parse with no enabledBy image",
			root: func(t *testing.T) string {
				return writeRecipeTree(t, map[string]string{"components/op/images.yaml": declaredFixture("op"),
					"components/op/values.yaml": "a: [b"})
			},
			comp:    helmOp(),
			version: "1.0.0",
			want:    []string{"example.com/op/initc:1.0.0", "example.com/op/proxy:1.0.0"},
		},
		{
			name: "enabledBy on a rendered image of another entry",
			root: func(t *testing.T) string {
				return declaredTree(t, declaredFixture("op")+`  - repository: https://charts.example.com
    chart: example/op
    sourceVersion: 3.0.0
    rendered: [{image: "example.com/op/cache:3.0.0", enabledBy: cache.enabled, pins: [{tag: cache.image.tag}]}]
`)
			},
			comp:     helmOp(),
			version:  "1.0.0",
			wantCode: errors.ErrCodeInvalidRequest,
			wantMsg: `component "op" gates rendered image example.com/op/cache:3.0.0 with enabledBy in ` +
				`recipes/components/op/images.yaml, which the rendered pin check of make bom-docs does not read yet`,
		},
		{
			name:     "kustomize component with an enabledBy image reports the Kustomize source first",
			root:     func(t *testing.T) string { return declaredTree(t, declaredEnabledByFixture) },
			comp:     component{Name: "op", Kustomize: kustCfg{DefaultSource: "https://github.com/example/op"}},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "which does not support a Kustomize source",
		},
		{
			name:     "kustomize component with a file",
			root:     func(t *testing.T) string { return declaredTree(t, declaredFixture("op")) },
			comp:     component{Name: "op", Kustomize: kustCfg{DefaultSource: "https://github.com/example/op"}},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "which does not support a Kustomize source",
		},
		{
			name:    "absent file",
			root:    func(t *testing.T) string { return declaredTree(t, "") },
			comp:    helmOp(),
			version: "1.0.0",
		},
		{
			name: "absent file of a required component",
			root: func(t *testing.T) string { return declaredTree(t, "") },
			comp: component{Name: "grove", Helm: helmCfg{DefaultRepository: "oci://ghcr.io/ai-dynamo/grove",
				DefaultChart: "grove-charts", DefaultVersion: "v0.1.0-alpha.17"}},
			version:  "v0.1.0-alpha.17",
			wantCode: errors.ErrCodeNotFound, wantMsg: `component "grove" has no recipes/components/grove/images.yaml`,
		},
		{
			name: "entry with rendered images only",
			root: func(t *testing.T) string {
				return declaredTree(t, `component: op
charts:
  - repository: https://charts.example.com
    chart: example/op
    sourceVersion: 1.0.0
    rendered: [{image: "example.com/op/operator:1.0.0", pins: [{tag: image.tag}]}]
`)
			},
			comp:    helmOp(),
			version: "1.0.0",
		},
		{
			name: "required component entry with launched images",
			root: func(t *testing.T) string {
				return writeRecipeTree(t, map[string]string{"components/grove/images.yaml": `component: grove
charts:
  - repository: oci://ghcr.io/ai-dynamo/grove
    chart: grove-charts
    sourceVersion: v0.1.0-alpha.17
    launched: [{image: "ghcr.io/ai-dynamo/grove/grove-initc:v0.1.0-alpha.17", source: env}]
`})
			},
			comp: component{Name: "grove", Helm: helmCfg{DefaultRepository: "oci://ghcr.io/ai-dynamo/grove",
				DefaultChart: "grove-charts", DefaultVersion: "v0.1.0-alpha.17"}},
			version: "v0.1.0-alpha.17",
			want:    []string{"ghcr.io/ai-dynamo/grove/grove-initc:v0.1.0-alpha.17"},
		},
		{
			name: "required component entry with no launched images",
			root: func(t *testing.T) string {
				return writeRecipeTree(t, map[string]string{"components/grove/images.yaml": `component: grove
charts:
  - repository: oci://ghcr.io/ai-dynamo/grove
    chart: grove-charts
    sourceVersion: v0.1.0-alpha.17
    rendered: [{image: "ghcr.io/ai-dynamo/grove/grove-operator:v0.1.0-alpha.17", pins: [{tag: image.tag}]}]
`})
			},
			comp: component{Name: "grove", Helm: helmCfg{DefaultRepository: "oci://ghcr.io/ai-dynamo/grove",
				DefaultChart: "grove-charts", DefaultVersion: "v0.1.0-alpha.17"}},
			version:  "v0.1.0-alpha.17",
			wantCode: errors.ErrCodeInvalidRequest,
			wantMsg: `chart oci://ghcr.io/ai-dynamo/grove grove-charts@v0.1.0-alpha.17 lists no launched images, ` +
				`which every entry of a component in LaunchingComponents needs`,
		},
		{
			name:    "absent recipes root",
			root:    func(t *testing.T) string { return t.TempDir() },
			comp:    helmOp(),
			version: "1.0.0",
		},
		{
			name: "recipes root is a file",
			root: func(t *testing.T) string {
				root := t.TempDir()
				if err := os.WriteFile(filepath.Join(root, "recipes"), nil, 0o600); err != nil {
					t.Fatalf("write: %v", err)
				}
				return root
			},
			comp:     helmOp(),
			version:  "1.0.0",
			wantCode: errors.ErrCodeInternal, wantMsg: "open recipes root",
		},
		{
			name: "file is a directory",
			root: func(t *testing.T) string {
				root := writeRecipeTree(t, nil)
				if err := os.MkdirAll(filepath.Join(root, "recipes", "components", "op", "images.yaml"), 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				return root
			},
			comp:     helmOp(),
			version:  "1.0.0",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "non-regular file",
		},
		{
			name:     "file names another component",
			root:     func(t *testing.T) string { return declaredTree(t, declaredFixture("other")) },
			comp:     helmOp(),
			version:  "1.0.0",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `of component "op" name component "other"`,
		},
		{
			name:     "malformed file",
			root:     func(t *testing.T) string { return declaredTree(t, "component: op\nbogus: true\n") },
			comp:     helmOp(),
			version:  "1.0.0",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "parse declared images",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readDeclaredImages(tt.root(t), tt.comp, tt.version, func() ([]string, error) {
				if tt.comp.kind() != kindManifest {
					t.Error("manifestImages called for a component that is not a manifest component")
				}
				return tt.manifests, nil
			})
			if tt.wantCode != "" {
				errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("readDeclaredImages() error = %v", err)
			}
			var refs []string
			for _, d := range got {
				refs = append(refs, d.Image)
			}
			if !slices.Equal(refs, tt.want) {
				t.Errorf("readDeclaredImages() = %v, want %v", refs, tt.want)
			}
		})
	}
}

const opDeployment = `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: op
spec:
  template:
    spec:
      containers:
      - name: op
        image: example.com/op/operator:1.0.0
      - name: dup
        image: example.com/op/initc:1.0.0
`

func TestSurveyComponentMergesDeclaredImages(t *testing.T) {
	root := declaredTree(t, declaredFixture("op"))
	tests := []struct {
		name     string
		skipHelm bool
		want     []string
	}{
		{name: "declared merged with the render, sorted and deduplicated", want: []string{
			"example.com/op/initc:1.0.0", "example.com/op/operator:1.0.0", "example.com/op/proxy:1.0.0"}},
		{name: "declared images without a render", skipHelm: true, want: []string{
			"example.com/op/initc:1.0.0", "example.com/op/proxy:1.0.0"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &helmtest.MockRenderer{Rendered: map[string][]byte{"op": []byte(opDeployment)}}
			res, err := surveyComponent(context.Background(), root, helmOp(), r, tt.skipHelm, catalogDriverTargets{})
			if err != nil {
				t.Fatalf("surveyComponent() error = %v", err)
			}
			if !slices.Equal(res.Images, tt.want) {
				t.Errorf("images = %v, want %v", res.Images, tt.want)
			}
		})
	}
}

const (
	templatedDeclared = `component: op
charts:
  - repository: https://charts.example.com
    chart: example/op
    sourceVersion: 1.0.0
    launched:
      - image: example.com/op/initc:1.0.0
        template: '{{env "INIT_IMAGE"}}'
        source: INIT_IMAGE env of the operator
  - repository: https://charts.example.com
    chart: example/op
    sourceVersion: 2.0.0
    launched:
      - image: example.com/op/initc:2.0.0
        template: '{{env "INIT_IMAGE"}}'
        source: INIT_IMAGE env of the operator
`
	initEnv       = "        env: [{name: INIT_IMAGE, value: example.com/op/initc:1.0.0}]\n"
	readsManifest = "reads a value from a component manifest, which aicr mirror list does not read"
)

func TestVerifyTemplates(t *testing.T) {
	c := helmOp()
	const (
		render       = opDeployment + initEnv
		manifestPath = "components/op/manifests/m.yaml"
		// templatedEnv is a manifest whose INIT_IMAGE the component's values set.
		templatedEnv = opDeployment + "        env: [{name: INIT_IMAGE, value: {{ .Values.op.initImage }}}]\n"
		// gatedEnv is a manifest whose INIT_IMAGE renders only when extra is on.
		gatedEnv = opDeployment + "        {{- if .Values.op.extra }}\n" + initEnv + "        {{- end }}\n"
		initFlag = opDeployment + "        args: [--init-image=example.com/op/initc:1.0.0]\n"
		initPod  = "kind: Pod\nspec:\n  initContainers: [{name: init, image: example.com/op/operator:1.0.0, " +
			"env: [{name: INIT_IMAGE, value: example.com/op/initc:1.0.0}]}]\n"
	)
	initc := []bom.DeclaredImage{{Image: "example.com/op/initc:1.0.0", Template: `{{env "INIT_IMAGE"}}`}}
	tests := []struct {
		name     string
		declared []bom.DeclaredImage
		chart    string
		manifest string // rendered from manifestPath when set
		values   string // the component's values.yaml when set
		wantMsg  string // empty when no error is expected
	}{
		{name: "no templates", declared: []bom.DeclaredImage{{Image: "a:1"}}, chart: "a: [b"},
		{name: "template matches", declared: []bom.DeclaredImage{
			{Image: "example.com/op/initc:1.0.0", Template: `{{env "INIT_IMAGE"}}`},
			{Image: "example.com/op/x:1.0.0", Template: `example.com/op/x:{{imageTag "op"}}`},
		}, chart: render},
		{name: "template resolved from a manifest", declared: initc, manifest: render, wantMsg: readsManifest},
		{name: "fallback that matches image while a manifest sets the env", declared: []bom.DeclaredImage{
			{Image: "example.com/op/initc:1.0.0", Template: `{{envOr "INIT_IMAGE" "example.com/op/initc:1.0.0"}}`},
		}, chart: opDeployment, manifest: render, wantMsg: readsManifest},
		{name: "env the chart and a manifest both set", declared: initc, chart: render, manifest: render,
			wantMsg: `component "op": images.yaml template depends on the component's manifests at chart version 1.0.0: ` +
				"template of example.com/op/initc:1.0.0 " + readsManifest},
		{name: "init container env the chart and a manifest both set", declared: initc, chart: initPod, manifest: initPod,
			wantMsg: readsManifest},
		{name: "flag the chart and a manifest both set", declared: []bom.DeclaredImage{
			{Image: "example.com/op/initc:1.0.0", Template: `{{arg "--init-image"}}`},
		}, chart: initFlag, manifest: initFlag, wantMsg: readsManifest},
		{name: "image tag the chart and a manifest both set", declared: []bom.DeclaredImage{
			{Image: "example.com/op/x:1.0.0", Template: `example.com/op/x:{{imageTag "op"}}`},
		}, chart: opDeployment, manifest: opDeployment, wantMsg: readsManifest},
		{name: "env an aliased manifest container sets", declared: initc, chart: render, manifest: "kind: Pod\n" +
			"base: &c {name: op, image: example.com/op/operator:1.0.0, " +
			"env: [{name: INIT_IMAGE, value: example.com/op/initc:1.0.0}]}\nspec:\n  containers: [*c]\n",
			wantMsg: readsManifest},
		{name: "env entry a manifest merges in", declared: initc, chart: render, manifest: "kind: Pod\n" +
			"base: &e {name: INIT_IMAGE, value: example.com/op/initc:1.0.0}\n" +
			"spec:\n  containers: [{name: op, image: example.com/op/operator:1.0.0, env: [{<<: *e}]}]\n",
			wantMsg: readsManifest},
		{name: "env a manifest container merges in", declared: initc, chart: render, manifest: "kind: Pod\n" +
			"base: &c {image: example.com/op/operator:1.0.0, env: [{name: INIT_IMAGE, value: example.com/op/initc:1.0.0}]}\n" +
			"spec:\n  containers: [{<<: [*c], name: op}]\n",
			wantMsg: readsManifest},
		{name: "manifest container that merges itself", declared: initc, chart: render, manifest: "kind: Pod\n" +
			"spec:\n  containers: [&c {name: other, image: example.com/op/other:1.0.0, <<: *c}]\n"},
		{name: "manifest the base values gate off", declared: initc, chart: render,
			manifest: "{{- if .Values.op.extra }}" + render + "{{- end }}\n"},
		{name: "branch a manifest value selects", declared: []bom.DeclaredImage{{Image: "example.com/op/initc:1.0.0",
			Template: `{{if envOr "USE_INIT" ""}}example.com/op/initc:1.0.0{{else}}example.com/op/other:1.0.0{{end}}`}},
			chart: opDeployment, manifest: opDeployment + "        env: [{name: USE_INIT, value: \"true\"}]\n",
			wantMsg: readsManifest},
		{name: "manifest container the template does not read", declared: initc, chart: render,
			manifest: opDeployment + "        env: [{name: OTHER, value: x}]\n"},
		{name: "manifest rendered with null values", declared: initc, chart: render,
			manifest: opDeployment + "        env: [{name: OTHER, value: x}]\n", values: "~\n"},
		{name: "manifest rendered with the component's values", declared: initc, manifest: templatedEnv,
			values: "initImage: example.com/op/initc:1.0.0\n", wantMsg: readsManifest},
		{name: "manifest value the base values leave off", declared: initc, manifest: gatedEnv,
			wantMsg: "the render sets no env INIT_IMAGE"},
		{name: "manifest value the base values turn on", declared: initc, manifest: gatedEnv, values: "extra: true\n",
			wantMsg: readsManifest},
		{name: "manifest that does not render", declared: initc, manifest: `{{ fail "boom" }}`,
			wantMsg: "render " + manifestPath},
		{name: "values that do not parse", declared: initc, manifest: render, values: "a: [b",
			wantMsg: "parse components/op/values.yaml"},
		{name: "template resolves elsewhere", declared: []bom.DeclaredImage{
			{Image: "example.com/op/initc:1.0.1", Template: `{{env "INIT_IMAGE"}}`},
		}, chart: render, wantMsg: `component "op": images.yaml template does not match the render of ` +
			"chart version 1.0.0: template of example.com/op/initc:1.0.1 resolves to example.com/op/initc:1.0.0"},
		{name: "template does not resolve", declared: []bom.DeclaredImage{
			{Image: "example.com/op/initc:1.0.0", Template: `{{env "MISSING"}}`},
		}, chart: render, wantMsg: "sets no env MISSING"},
		{name: "every mismatch reported", declared: []bom.DeclaredImage{
			{Image: "example.com/op/initc:1.0.0", Template: `{{env "MISSING"}}`},
			{Image: "example.com/op/x:1.0.0", Template: `example.com/op/y:{{imageTag "op"}}`},
		}, chart: render, wantMsg: "sets no env MISSING; template of example.com/op/x:1.0.0 resolves to " +
			"example.com/op/y:1.0.0"},
		{name: "unparseable render", declared: initc, chart: "a: [b", wantMsg: "decode yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string]string{}
			if tt.values != "" {
				files["components/op/values.yaml"] = tt.values
			}
			var manifests map[string][]byte
			if tt.manifest != "" {
				manifests = map[string][]byte{manifestPath: []byte(tt.manifest)}
			}
			err := verifyTemplates(context.Background(), writeRecipeTree(t, files), c, &helmtest.MockRenderer{},
				tt.declared, []byte(tt.chart), manifests)
			if tt.wantMsg == "" {
				if err != nil {
					t.Fatalf("verifyTemplates() error = %v", err)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
		})
	}
}

func TestVerifyTemplatesRendersManifestsWithChartMetadata(t *testing.T) {
	c := component{Name: "op", Helm: helmCfg{DefaultRepository: "https://charts.example.com",
		DefaultChart: "example/op-chart", DefaultVersion: "v1.2.0", DefaultNamespace: "op-system"}}
	manifest := opDeployment + "        env: [{name: INIT_IMAGE, value: " +
		"'example.com/{{ .Release.Namespace }}/{{ .Chart.Name }}:{{ .Chart.Version }}'}]\n"
	declared := []bom.DeclaredImage{{Image: "example.com/op-system/op-chart:1.2.0", Template: `{{env "INIT_IMAGE"}}`}}
	manifests := map[string][]byte{"components/op/manifests/m.yaml": []byte(manifest)}
	// A render without the chart metadata resolves to another reference,
	// which fails with a mismatch before the manifest read is reported.
	err := verifyTemplates(context.Background(), writeRecipeTree(t, nil), c, &helmtest.MockRenderer{}, declared, nil,
		manifests)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, readsManifest)
}

// envPod returns a Pod document whose one container, named name and running
// example.com/op/<name>-operator:1.0.0, sets env to the value image.
func envPod(name, env, image string) string {
	return fmt.Sprintf("---\nkind: Pod\nspec:\n  containers: [{name: %s, image: example.com/op/%s-operator:1.0.0, "+
		"env: [{name: %s, value: %s}]}]\n", name, name, env, image)
}

// gateRenderer renders opDeployment followed by the documents gates holds for
// each gate the inline values turn on, as bom.GateOn reads them, and records
// the inline values, values file and chart version of each render. errs holds
// the error of a render that turns a gate on.
type gateRenderer struct {
	gates       map[string]string
	errs        map[string]error
	values      []map[string]any
	valuesPaths []string
	versions    []string
}

func (g *gateRenderer) Render(_ context.Context, in helm.ChartInput) ([]byte, error) {
	g.values = append(g.values, in.Values)
	g.valuesPaths = append(g.valuesPaths, in.ValuesPath)
	g.versions = append(g.versions, in.Version)
	out := opDeployment
	for _, gate := range slices.Sorted(maps.Keys(g.gates)) {
		on, err := bom.GateOn(&gate, in.Values)
		if err != nil {
			return nil, err
		}
		if !on {
			continue
		}
		if err := g.errs[gate]; err != nil {
			return nil, err
		}
		out += g.gates[gate]
	}
	return []byte(out), nil
}

func TestVerifyTemplatesGated(t *testing.T) {
	agentGate, cacheGate := "agent.enabled", "cache.enabled"
	item := func(name, env string, gate *string) bom.DeclaredImage {
		return bom.DeclaredImage{Image: "example.com/op/" + name + ":1.0.0", Template: `{{env "` + env + `"}}`,
			EnabledBy: gate}
	}
	agent := item("agent", "AGENT_IMAGE", &agentGate)
	sidecar := item("sidecar", "SIDECAR_IMAGE", &agentGate)
	cache := item("cache", "CACHE_IMAGE", &cacheGate)
	operator := bom.DeclaredImage{Image: "example.com/op/operator:1.0.0", Template: `example.com/op/operator:{{imageTag "op"}}`}
	agentPod := envPod("agent", "AGENT_IMAGE", "example.com/op/agent:1.0.0")
	onAgent := map[string]any{"agent": map[string]any{"enabled": true}}
	onCache := map[string]any{"cache": map[string]any{"enabled": true}}
	tests := []struct {
		name     string
		declared []bom.DeclaredImage
		manifest string // rendered from components/op/manifests/m.yaml when set
		values   string // the component's values.yaml when set
		errs     map[string]error
		canceled bool             // the context ends before verifyTemplates runs
		want     []map[string]any // the inline values of each render
		wantCode errors.ErrorCode
		wantMsg  string // empty when no error is expected
	}{
		{name: "template that resolves only with its gate on", declared: []bom.DeclaredImage{agent},
			want: []map[string]any{onAgent}},
		{name: "template that does not resolve with its gate on",
			declared: []bom.DeclaredImage{item("agent", "MISSING", &agentGate)}, want: []map[string]any{onAgent},
			wantMsg: `component "op": images.yaml template does not match the render of chart version 1.0.0 with ` +
				"agent.enabled on: [INVALID_REQUEST] resolve template of example.com/op/agent:1.0.0"},
		{name: "two images on one gate share a render", declared: []bom.DeclaredImage{agent, sidecar},
			want: []map[string]any{onAgent}},
		{name: "images on two gates render each gate alone", declared: []bom.DeclaredImage{cache, agent},
			want: []map[string]any{onAgent, onCache}},
		{name: "gated and ungated images in one entry", declared: []bom.DeclaredImage{agent, operator},
			want: []map[string]any{onAgent}},
		{name: "ungated image resolves against the render with no gate on",
			declared: []bom.DeclaredImage{agent, item("agent", "AGENT_IMAGE", nil)},
			wantMsg: "does not match the render of chart version 1.0.0: [INVALID_REQUEST] resolve template of " +
				"example.com/op/agent:1.0.0"},
		{name: "manifests rendered with the gate on", declared: []bom.DeclaredImage{agent},
			manifest: "{{- if .Values.op.agent.enabled }}" + agentPod + "{{- end }}\n", want: []map[string]any{onAgent},
			wantMsg: "template depends on the component's manifests at chart version 1.0.0 with agent.enabled on"},
		{name: "chart that does not render with the gate on", declared: []bom.DeclaredImage{agent, sidecar},
			errs: map[string]error{agentGate: stderrors.New("boom")}, want: []map[string]any{onAgent},
			wantMsg: `component "op": chart version 1.0.0 does not render with agent.enabled on, the enabledBy of ` +
				"example.com/op/agent:1.0.0, example.com/op/sidecar:1.0.0 in recipes/components/op/images.yaml: boom"},
		{name: "render with the gate on that times out", declared: []bom.DeclaredImage{agent},
			errs: map[string]error{agentGate: errors.New(errors.ErrCodeTimeout, "slow")}, want: []map[string]any{onAgent},
			wantCode: errors.ErrCodeTimeout, wantMsg: `component "op": render with agent.enabled on: [TIMEOUT] slow`},
		{name: "render with the gate on that is canceled", declared: []bom.DeclaredImage{agent},
			errs: map[string]error{agentGate: errors.New(errors.ErrCodeCanceled, "stopped")}, want: []map[string]any{onAgent},
			wantCode: errors.ErrCodeCanceled, wantMsg: `component "op": render with agent.enabled on: [CANCELED] stopped`},
		{name: "render with the gate on after the context ends", declared: []bom.DeclaredImage{agent}, canceled: true,
			want: []map[string]any{onAgent}, wantCode: errors.ErrCodeCanceled,
			wantMsg: `component "op": render with agent.enabled on`},
		{name: "gated image with no template", declared: []bom.DeclaredImage{{Image: "example.com/op/agent:1.0.0",
			EnabledBy: &agentGate}}},
		{name: "manifests rendered with the gate on over null values", declared: []bom.DeclaredImage{agent},
			manifest: "{{- if .Values.op.agent.enabled }}" + agentPod + "{{- end }}\n", values: "~\n",
			want: []map[string]any{onAgent}, wantMsg: readsManifest},
		{name: "render with the gate on over the component values", declared: []bom.DeclaredImage{agent},
			values: "agent: {enabled: false, replicas: 2}\n", want: []map[string]any{onAgent}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var manifests map[string][]byte
			if tt.manifest != "" {
				manifests = map[string][]byte{"components/op/manifests/m.yaml": []byte(tt.manifest)}
			}
			files := map[string]string{}
			if tt.values != "" {
				files["components/op/values.yaml"] = tt.values
			}
			root := writeRecipeTree(t, files)
			// Each render reads the component's values.yaml under the inline
			// values, so the gate on keeps the rest of the component values.
			wantPath := ""
			if tt.values != "" {
				wantPath = filepath.Join(root, "recipes", "components", "op", "values.yaml")
			}
			r := &gateRenderer{gates: map[string]string{
				agentGate: agentPod + envPod("sidecar", "SIDECAR_IMAGE", "example.com/op/sidecar:1.0.0"),
				cacheGate: envPod("cache", "CACHE_IMAGE", "example.com/op/cache:1.0.0"),
			}, errs: tt.errs}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.canceled {
				cancel()
			}
			err := verifyTemplates(ctx, root, helmOp(), r, tt.declared, []byte(opDeployment), manifests)
			switch {
			case tt.wantMsg == "" && err != nil:
				t.Fatalf("verifyTemplates() error = %v", err)
			case tt.wantMsg != "":
				errorstest.WantError(t, err, cmp.Or(tt.wantCode, errors.ErrCodeInvalidRequest), tt.wantMsg)
			}
			if !reflect.DeepEqual(r.values, tt.want) {
				t.Errorf("renders with values %v, want %v", r.values, tt.want)
			}
			for i, p := range r.valuesPaths {
				if p != wantPath {
					t.Errorf("render %d reads values file %q, want %q", i, p, wantPath)
				}
			}
		})
	}
}

func TestSurveyComponentListsGatedImage(t *testing.T) {
	root := declaredTree(t, `component: op
charts:
  - repository: https://charts.example.com
    chart: example/op
    sourceVersion: 1.0.0
    launched:
      - image: example.com/op/agent:1.0.0
        template: '{{env "AGENT_IMAGE"}}'
        enabledBy: agent.enabled
        source: AGENT_IMAGE env of the agent operator
  - repository: https://charts.example.com
    chart: example/op
    sourceVersion: 2.0.0
    launched:
      - image: example.com/op/agent:1.0.0
        template: '{{env "AGENT_IMAGE"}}'
        enabledBy: agent.enabled
        source: AGENT_IMAGE env of the agent operator
`)
	onAgent := map[string]any{"agent": map[string]any{"enabled": true}}
	tests := []struct {
		name     string
		skipHelm bool
		variant  string // version surveyed as a variant, empty for the registry pin
		want     []string
		renders  []map[string]any // the inline values of each render
		versions []string         // the chart version of each render
	}{
		{name: "rendered with the gate on", want: []string{"example.com/op/agent:1.0.0",
			"example.com/op/initc:1.0.0", "example.com/op/operator:1.0.0"},
			renders: []map[string]any{nil, onAgent}, versions: []string{"1.0.0", "1.0.0"}},
		{name: "variant rendered with the gate on", variant: "2.0.0", want: []string{"example.com/op/agent:1.0.0",
			"example.com/op/initc:1.0.0", "example.com/op/operator:1.0.0"},
			renders: []map[string]any{nil, onAgent}, versions: []string{"2.0.0", "2.0.0"}},
		{name: "without a render", skipHelm: true, want: []string{"example.com/op/agent:1.0.0"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &gateRenderer{gates: map[string]string{
				"agent.enabled": envPod("agent", "AGENT_IMAGE", "example.com/op/agent:1.0.0")}}
			var images []string
			if tt.variant != "" {
				v, err := surveyVariant(context.Background(), root, bom.VariantResult{Name: "op", Version: tt.variant},
					helmOp(), r, tt.skipHelm, catalogDriverTargets{})
				if err != nil {
					t.Fatalf("surveyVariant() error = %v", err)
				}
				images = v.Images
			} else {
				res, err := surveyComponent(context.Background(), root, helmOp(), r, tt.skipHelm, catalogDriverTargets{})
				if err != nil {
					t.Fatalf("surveyComponent() error = %v", err)
				}
				images = res.Images
			}
			if !slices.Equal(images, tt.want) {
				t.Errorf("images = %v, want %v", images, tt.want)
			}
			if !reflect.DeepEqual(r.values, tt.renders) {
				t.Errorf("renders with values %v, want %v", r.values, tt.renders)
			}
			if !slices.Equal(r.versions, tt.versions) {
				t.Errorf("renders at versions %v, want %v", r.versions, tt.versions)
			}
		})
	}
}

// writeSubchartFixture writes, under dir, a local chart op whose subchart
// agent, on only when agent.enabled is true, runs a container that sets
// AGENT_IMAGE to agent.image, example.com/op/default:1.0.0 by default.
func writeSubchartFixture(t *testing.T, dir string) {
	t.Helper()
	files := map[string]string{
		"op/Chart.yaml": "apiVersion: v2\nname: op\nversion: 1.0.0\n" +
			"dependencies: [{name: agent, version: 1.0.0, condition: agent.enabled}]\n",
		"op/values.yaml":                     "agent: {enabled: false}\n",
		"op/templates/deployment.yaml":       strings.TrimPrefix(opDeployment, "\n"),
		"op/charts/agent/Chart.yaml":         "apiVersion: v2\nname: agent\nversion: 1.0.0\n",
		"op/charts/agent/values.yaml":        "image: example.com/op/default:1.0.0\n",
		"op/charts/agent/templates/pod.yaml": strings.TrimPrefix(envPod("agent", "AGENT_IMAGE", "'{{ .Values.image }}'"), "---\n"),
	}
	for rel, content := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
}

func TestVerifyTemplatesGatedSubchart(t *testing.T) {
	helmtest.RequireBinary(t)
	gate := "agent.enabled"
	values := map[string]string{"components/op/values.yaml": "agent: {enabled: false, image: example.com/op/agent:1.0.0}\n"}
	tests := []struct {
		name    string
		gate    *string
		values  map[string]string // the recipes tree around the component's values.yaml
		wantMsg string            // empty when no error is expected
	}{
		{name: "image gated on the subchart", gate: &gate, values: values},
		{name: "image with no gate", values: values,
			wantMsg: "does not match the render of chart version 1.0.0: [INVALID_REQUEST] " +
				"resolve template of example.com/op/agent:1.0.0"},
		{name: "image gated on the subchart with no component values", gate: &gate,
			wantMsg: "with agent.enabled on: template of example.com/op/agent:1.0.0 resolves to " +
				"example.com/op/default:1.0.0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			charts := t.TempDir()
			writeSubchartFixture(t, charts)
			// The renderer reads a chart with no repository from the working
			// directory.
			t.Chdir(charts)
			c := component{Name: "op", Helm: helmCfg{DefaultChart: "op", DefaultVersion: "1.0.0"}}
			root := writeRecipeTree(t, tt.values)
			ctx, cancel := context.WithTimeout(context.Background(), defaults.HelmTemplateTimeout)
			defer cancel()
			r := helm.Default()
			defaultRender, warnings := renderHelmComponent(ctx, root, c, r)
			if len(warnings) > 0 {
				t.Fatalf("render the fixture chart: %v", warnings)
			}
			declared := []bom.DeclaredImage{{Image: "example.com/op/agent:1.0.0", Template: `{{env "AGENT_IMAGE"}}`,
				EnabledBy: tt.gate}}
			err := verifyTemplates(ctx, root, c, r, declared, defaultRender, nil)
			if tt.wantMsg == "" {
				if err != nil {
					t.Fatalf("verifyTemplates() error = %v", err)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
		})
	}
}

func TestSurveyComponentVerifiesTemplates(t *testing.T) {
	tests := []struct {
		name        string
		render      string
		renderErr   error
		manifest    string
		skipHelm    bool
		variant     string // version surveyed as a variant, empty for the registry pin
		wantWarning bool
		wantMsg     string // empty when no error is expected
	}{
		{name: "template resolves in the render", render: opDeployment + initEnv},
		{name: "template read from a manifest", render: opDeployment, manifest: opDeployment + initEnv,
			wantMsg: readsManifest},
		{name: "template read from a manifest when the chart renders nothing", manifest: opDeployment + initEnv,
			wantMsg: readsManifest},
		{name: "checked when the chart renders nothing", wantMsg: "the render sets no env INIT_IMAGE"},
		{name: "template does not resolve", render: opDeployment,
			wantMsg: "the render sets no env INIT_IMAGE"},
		{name: "variant resolves to the registry pin's image", render: opDeployment + initEnv, variant: "2.0.0",
			wantMsg: "chart version 2.0.0: template of example.com/op/initc:2.0.0 resolves to example.com/op/initc:1.0.0"},
		{name: "not checked without a render", render: opDeployment, skipHelm: true},
		{name: "not checked when the render fails", renderErr: stderrors.New("pull failed"), wantWarning: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string]string{"components/op/images.yaml": templatedDeclared}
			if tt.manifest != "" {
				files["components/op/manifests/op.yaml"] = tt.manifest
			}
			root := writeRecipeTree(t, files)
			r := &helmtest.MockRenderer{Rendered: map[string][]byte{"op": []byte(tt.render)}}
			if tt.renderErr != nil {
				r.Errs = map[string]error{"op": tt.renderErr}
			}
			var (
				warnings []string
				err      error
			)
			if tt.variant != "" {
				var v bom.VariantResult
				v, err = surveyVariant(context.Background(), root, bom.VariantResult{Name: "op", Version: tt.variant},
					helmOp(), r, tt.skipHelm, catalogDriverTargets{})
				warnings = v.Warnings
			} else {
				var res bom.ComponentResult
				res, err = surveyComponent(context.Background(), root, helmOp(), r, tt.skipHelm, catalogDriverTargets{})
				warnings = res.Warnings
			}
			if tt.wantMsg != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("survey error = %v", err)
			}
			if got := len(warnings) > 0; got != tt.wantWarning {
				t.Errorf("warnings = %q, want any: %v", warnings, tt.wantWarning)
			}
		})
	}
}

const opManifest = `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: op
spec:
  template:
    spec:
      containers:
      - name: op
        image: example.com/op/operator:%s
`

func TestSurveyComponentDeclaredManifestImages(t *testing.T) {
	tests := []struct {
		name     string
		file     string // images.yaml content, absent when empty
		operator string // tag of the operator image the manifest deploys
		manifest string // the whole operator manifest, in place of opManifest at operator, when set
		values   string // the component's values.yaml, absent when empty
		want     []string
		wantMsg  string // substring of the ErrCodeInvalidRequest error, empty when none
	}{
		{name: "entry for the deployed operator image", file: declaredManifestsFixture, operator: "1.0.0",
			want: []string{"docker.io/library/alpine:3.10", "example.com/op/operator:1.0.0"}},
		{name: "another tag of the declared operator", file: declaredManifestsFixture, operator: "2.0.0",
			wantMsg: "no entry for operator image example.com/op/operator:2.0.0, which its manifests deploy"},
		{name: "only chart entries", file: declaredFixture("op"), operator: "1.0.0",
			wantMsg: `no entry for an operator image among the images its manifests deploy, ` +
				`["example.com/op/operator:1.0.0"]`},
		{name: "operator moved to another repository, its old reference kept in a ConfigMap",
			file: declaredManifestsFixture,
			manifest: strings.Replace(fmt.Sprintf(opManifest, "2.0.0"), "example.com/op/operator", "example.com/new/operator", 1) +
				"---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\ndata:\n  image: example.com/op/operator:1.0.0\n",
			wantMsg: `no entry for an operator image among the images its manifests deploy, ` +
				`["example.com/new/operator:2.0.0"]`},
		{name: "untagged spelling of the declared operator in another container",
			file: "component: op\nmanifests:\n  - operatorImage: docker.io/acme/operator:1.0.0\n" +
				"    launched: [{image: docker.io/library/alpine:3.10, source: flag}]\n",
			manifest: "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: op\nspec:\n  template:\n    spec:\n" +
				"      containers:\n      - {name: op, image: docker.io/acme/operator:1.0.0}\n" +
				"      - {name: shadow, image: acme/operator}\n",
			wantMsg: "no entry for operator image acme/operator, which its manifests deploy"},
		{name: "operator image a value supplies, an older one in a branch the values turn off",
			file: declaredManifestsFixture, values: "image: example.com/op/operator:1.0.0\n",
			manifest: "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: op\nspec:\n  template:\n    spec:\n" +
				"      containers:\n{{- if .Values.op.legacy }}\n      - name: op\n" +
				"        image: example.com/op/operator:0.9.0\n{{- else }}\n      - name: op\n" +
				"        image: {{ .Values.op.image }}\n{{- end }}\n",
			want: []string{"docker.io/library/alpine:3.10", "example.com/op/operator:0.9.0", "example.com/op/operator:1.0.0"}},
		{name: "render that still holds a template directive", file: declaredManifestsFixture,
			manifest: "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: op\nspec:\n  template:\n    spec:\n" +
				"      containers:\n      - {name: op, image: example.com/op/operator:1.0.0}\n" +
				"      - {name: helper, image: 'example.com/op/{{ \"{{\" }} .Values.tag {{ \"}}\" }}'}\n",
			wantMsg: "components/op/manifests/op.yaml renders a template directive"},
		{name: "manifest that does not render, with no images.yaml", manifest: "{{ fail \"boom\" }}\n"},
		{name: "operator image from a value the values.yaml leaves unset", file: declaredManifestsFixture,
			manifest: "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: op\nspec:\n  template:\n    spec:\n" +
				"      containers: [{name: op, image: '{{ .Values.op.image }}'}]\n",
			wantMsg: "the Deployment container op has no image"},
		{name: "manifests that run no container", file: declaredManifestsFixture,
			manifest: "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: op\ndata: {a: b}\n",
			wantMsg:  "its manifests run no container, so no manifests entry can match them"},
		{name: "operator image built from the chart name, which Flux renders the same for a primary manifest",
			file: "component: op\nmanifests:\n  - operatorImage: example.com/op/op:1.0.0\n" +
				"    launched: [{image: docker.io/library/alpine:3.10, source: flag}]\n",
			manifest: "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: op\nspec:\n  template:\n    spec:\n" +
				"      containers: [{name: op, image: 'example.com/op/{{ .Chart.Name }}:1.0.0'}]\n",
			want: []string{"docker.io/library/alpine:3.10", "example.com/op/op:1.0.0"}},
		{name: "operator image tagged with the chart version", file: declaredManifestsFixture,
			manifest: "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: op\nspec:\n  template:\n    spec:\n" +
				"      containers: [{name: op, image: 'example.com/op/operator:{{ .Chart.Version }}'}]\n",
			wantMsg: "components/op/manifests/op.yaml uses .Chart.Version in a template action"},
		{name: "manifest that carries a hook annotation", file: declaredManifestsFixture,
			manifest: "apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: op\n  annotations: {helm.sh/hook: post-instlal}\n" +
				"spec:\n  template:\n    spec:\n      containers: [{name: op, image: example.com/op/operator:1.0.0}]\n",
			wantMsg: "components/op/manifests/op.yaml mentions helm.sh/hook"},
		{name: "manifest that carries a hook annotation on a list", file: declaredManifestsFixture,
			manifest: "apiVersion: v1\nkind: List\nmetadata:\n  Annotations: {helm.sh/hook: pre-delete}\nitems:\n" +
				"- apiVersion: apps/v1\n  kind: Deployment\n  metadata: {name: op}\n  spec:\n    template:\n      spec:\n" +
				"        containers: [{name: op, image: example.com/op/operator:1.0.0}]\n",
			wantMsg: "components/op/manifests/op.yaml mentions helm.sh/hook"},
		{name: "manifest that carries a hook annotation under an escaped key", file: declaredManifestsFixture,
			manifest: "apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: op\n  annotations: {\"helm.sh\\u002fhook\": pre-delete}\n" +
				"spec:\n  template:\n    spec:\n      containers: [{name: op, image: example.com/op/operator:1.0.0}]\n",
			wantMsg: "components/op/manifests/op.yaml mentions helm.sh/hook"},
		{name: "manifest that does not render", file: declaredManifestsFixture, manifest: "{{ fail \"boom\" }}\n",
			wantMsg: "render components/op/manifests/op.yaml"},
		{name: "values that do not parse", file: declaredManifestsFixture, values: "a: [b\n",
			manifest: fmt.Sprintf(opManifest, "1.0.0"), wantMsg: "values.yaml"},
		{name: "manifest that does not decode", file: declaredManifestsFixture, manifest: "a: [b\n",
			wantMsg: "extract container images from components/op/manifests/op.yaml"},
		{name: "another tag of the declared operator outside a container", file: declaredManifestsFixture,
			manifest: fmt.Sprintf(opManifest, "1.0.0") +
				"---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\ndata:\n  image: example.com/op/operator:0.9.0\n",
			want: []string{"docker.io/library/alpine:3.10", "example.com/op/operator:0.9.0", "example.com/op/operator:1.0.0"}},
	}
	for _, tt := range tests {
		for _, skipHelm := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, skipHelm=%v", tt.name, skipHelm), func(t *testing.T) {
				manifest := tt.manifest
				if manifest == "" {
					manifest = fmt.Sprintf(opManifest, tt.operator)
				}
				files := map[string]string{
					"components/op/manifests/op.yaml":  manifest,
					"components/op/manifests/README":   "not YAML",
					"components/op/manifests/crd.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\n",
				}
				if tt.file != "" {
					files["components/op/images.yaml"] = tt.file
				}
				if tt.values != "" {
					files["components/op/values.yaml"] = tt.values
				}
				root := writeRecipeTree(t, files)
				res, err := surveyComponent(context.Background(), root, component{Name: "op"}, &helmtest.MockRenderer{},
					skipHelm, catalogDriverTargets{})
				if tt.wantMsg != "" {
					errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
					return
				}
				if err != nil {
					t.Fatalf("surveyComponent() error = %v", err)
				}
				if !slices.Equal(res.Images, tt.want) {
					t.Errorf("images = %v, want %v", res.Images, tt.want)
				}
			})
		}
	}
}

func TestSurveyVariantDeclaredImages(t *testing.T) {
	root := declaredTree(t, declaredFixture("op"))
	r := &helmtest.MockRenderer{}

	got, err := surveyVariant(context.Background(), root,
		bom.VariantResult{Name: "op", Version: "2.0.0", Sources: []string{"aks"}}, helmOp(), r, false, catalogDriverTargets{})
	if err != nil {
		t.Fatalf("surveyVariant() error = %v", err)
	}
	if want := []string{"example.com/op/initc:2.0.0"}; !slices.Equal(got.Images, want) {
		t.Errorf("variant images = %v, want %v, the entry at the variant version", got.Images, want)
	}

	_, err = surveyVariant(context.Background(), root,
		bom.VariantResult{Name: "op", Version: "3.0.0", Sources: []string{"aks"}}, helmOp(), r, false, catalogDriverTargets{})
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "no entry for chart https://charts.example.com op@3.0.0")
}

func TestTemplateRead(t *testing.T) {
	tests := []struct {
		name string
		data string
		want string // empty when templateRead accepts data
	}{
		{name: "chart name, release namespace and service", data: "a: {{ .Chart.Name }}\nb: {{ $.Chart.Name }}\n" +
			"c: {{ .Release.Namespace }}\nd: {{ .Release.Service }}\n"},
		{name: "values read through a variable, toYaml and nindent", data: "{{- $vals := index .Values \"op\" }}\n" +
			"{{- if $vals.nodeSelector }}\n  {{- toYaml $vals.nodeSelector | nindent 8 }}\n{{- end }}\n"},
		{name: "values key named Chart", data: "tag: {{ .Values.op.Chart.Version }}\n"},
		{name: "values key that starts like a method", data: "a: {{ .Values.op.Tables }}\n"},
		{name: "words outside an action", data: "spec:\n  template:\n    # include .Chart.Version and $ .\n"},
		{name: "words inside a string literal", data: "a: {{ \"include .Chart.Version $ . }}\" }}\n"},
		{name: "comment with an apostrophe", data: "{{- /* the chart's .Chart.Version */}}\na: {{ .Values.a }}\n"},
		{name: "number with a point", data: "a: {{ 1.5 }}\n"},
		{name: "comment that names a read", data: "{{/* .Chart.Version */}}\n"},
		{name: "comment that does not close, which the render rejects", data: "{{/* .Chart.Version\n"},
		{name: "include", data: "a: {{ include \"op.tag\" .Values }}\n", want: "include"},
		{name: "printf", data: "a: {{ printf \"%T\" .Values }}\n", want: "printf"},
		{name: "printf as a pipeline stage", data: "a: {{ .Values.x|printf \"%v\" }}\n", want: "printf"},
		{name: "printf in parentheses", data: "a: {{ (printf \"%#v\" .Values) }}\n", want: "printf"},
		{name: "method of the values type", data: "a: {{ if .Values.AsMap }}b{{ end }}\n", want: ".AsMap"},
		{name: "method through a variable", data: "{{ $v := .Values }}a: {{ $v.YAML }}\n", want: ".YAML"},
		{name: "method Encode", data: "a: {{ .Values.Encode }}\n", want: ".Encode"},
		{name: "method PathValue", data: "a: {{ $.Values.PathValue \"op.tag\" }}\n", want: ".PathValue"},
		{name: "method Table", data: "a: {{ .Values.Table \"op\" }}\n", want: ".Table"},
		{name: "template", data: "a: {{ template \"op.tag\" .Values }}\n", want: "template"},
		{name: "define", data: "{{ define \"op.tag\" }}v1{{ end }}\n", want: "define"},
		{name: "block", data: "{{ block \"op.tag\" .Values }}v1{{ end }}\n", want: "block"},
		{name: "chart version", data: "tag: {{ .Chart.Version }}\n", want: ".Chart.Version"},
		{name: "chart version from $", data: "tag: {{ $.Chart.Version }}\n", want: "$.Chart.Version"},
		{name: "chart version after the chart name", data: "a: {{ print \"%s-%s\" .Chart.Name .Chart.Version }}\n",
			want: ".Chart.Version"},
		{name: "whole chart", data: "{{ $c := .Chart }}\n", want: ".Chart"},
		{name: "release name", data: "a: {{ .Release.Name }}\n", want: ".Release.Name"},
		{name: "whole release", data: "a: {{ toString .Release }}\n", want: ".Release"},
		{name: "root as a value", data: "a: {{ toYaml . }}\n", want: "."},
		{name: "bare dot", data: "a: {{.}}\n", want: "."},
		{name: "root by index", data: "a: {{ index . \"Chart\" }}\n", want: "."},
		{name: "root in parentheses", data: "a: {{ (.).Chart }}\n", want: "."},
		{name: "root bound to a variable", data: "{{ $r := . }}\n", want: "."},
		{name: "$ as a value", data: "a: {{ index $ \"Chart\" }}\n", want: "$"},
		{name: "dot a with body rebinds", data: "{{ with .Values.op }}{{ toYaml . }}{{ end }}\n", want: "."},
		{name: "read after a string that holds closing braces", data: "a: {{ print \"}}%s\" .Chart.Version }}\n",
			want: ".Chart.Version"},
		{name: "read after a string with an escaped quote and closing braces",
			data: "a: {{ print \"\\\"}}%s\" .Chart.Version }}\n", want: ".Chart.Version"},
		{name: "read after a raw string that holds closing braces",
			data: "a: {{ print `}}\n%s` .Chart.Version }}\n", want: ".Chart.Version"},
		{name: "read after a comment with an apostrophe",
			data: "{{- /* the chart's */}}\na: {{ .Chart.Version }}\n", want: ".Chart.Version"},
		{name: "read on the line of a comment with an apostrophe",
			data: "{{- /* the chart's */}} a: {{ .Chart.Version }}\n", want: ".Chart.Version"},
		{name: "read after a quote a newline ends", data: "a: {{ '\n .Chart.Version }}\n", want: ".Chart.Version"},
		{name: "action that does not close", data: "a: {{ .Chart.Version\n", want: ".Chart.Version"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := templateRead([]byte(tt.data)); got != tt.want {
				t.Errorf("templateRead() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestTemplateReadAcceptsKubeflowTrainingOperator(t *testing.T) {
	var files []string
	err := filepath.WalkDir(filepath.Join("..", "..", "recipes", "components", "kubeflow-training-operator",
		"manifests"), func(path string, d fs.DirEntry, werr error) error {
		if werr == nil && !d.IsDir() && fileformat.IsYAML(path) {
			files = append(files, path)
		}
		return werr
	})
	if err != nil || len(files) == 0 {
		t.Fatalf("walk kubeflow-training-operator manifests = %v, %v", files, err)
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("ReadFile(%s) error = %v", f, err)
		}
		if got := templateRead(data); got != "" {
			t.Errorf("templateRead(%s) = %q, want it accepted", f, got)
		}
	}
}

func TestCompareFluxRender(t *testing.T) {
	const name, p = "op", "operator.yaml"
	const differ = "the container images of " + p + " differ when rendered as Flux renders it"
	base := manifest.RenderInput{ComponentName: name, Namespace: "op-system", ChartName: name,
		ChartVersion: "1.0.0", Values: map[string]any{}}
	pod := func(containers string) string {
		return "kind: Pod\nmetadata:\n  name: op\nspec:\n  containers:\n  - " + containers + "\n"
	}
	tests := []struct {
		name    string
		data    string
		values  map[string]any
		wantMsg string // substring of the error, when one is expected
	}{
		{name: "image the chart version does not set", data: pod("{name: op, image: example.com/op/operator:1.0.0}")},
		{name: "image tagged with the chart version",
			data: pod("{name: op, image: \"example.com/op/operator:{{ .Chart.Version }}\"}"), wantMsg: differ},
		{name: "quoted merge key tagged !, which both read as a string key",
			data: pod("{name: op, image: example.com/op/operator:1.0.0, ! \"<<\": {image: example.com/op/other:1.0.0}}")},
		{name: "workload with no metadata.name, which Flux's post-renderer does not read",
			data:    "kind: Pod\nspec:\n  containers: [{name: op, image: example.com/op/operator:1.0.0}]\n",
			wantMsg: p + " does not read as Flux's post-renderer reads it"},
		{name: "typed list whose items name no kind, which Flux's post-renderer does not read",
			data: "apiVersion: v1\nkind: PodList\nitems:\n- metadata: {name: op}\n" +
				"  spec: {containers: [{name: op, image: example.com/op/operator:1.0.0}]}\n",
			wantMsg: p + " does not read as Flux's post-renderer reads it: missing kind"},
		{name: "unset optional key, which both renders print as nothing",
			data: pod("{name: op, image: \"example.com/op/operator:1.0.0{{ .Values.op.suffix }}\"}"), values: map[string]any{"tag": "1.0.0"}},
		{name: "small whole number, which prints the same as a float64",
			data: pod("{name: op, image: \"example.com/op/operator:1.{{ .Values.op.minor }}\"}"), values: map[string]any{"minor": 7}},
		{name: "large whole number, which Flux passes as a float64 that prints in exponent form",
			data:   pod("{name: op, image: \"example.com/op/operator:{{ .Values.op.tag }}\"}"),
			values: map[string]any{"tag": 20240101}, wantMsg: differ},
		{name: "number compared with an int, which Flux passes as a float64 that eq rejects",
			data:   pod("{name: op, image: \"example.com/op/operator:{{ if eq .Values.op.mode 2 }}2{{ else }}1{{ end }}\"}"),
			values: map[string]any{"mode": 2}, wantMsg: "render the manifests of component op as Flux renders them"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := []byte(tt.data)
			local := base
			if tt.values != nil {
				local.Values = tt.values
			}
			rendered, err := manifest.Render(data, local)
			if err != nil {
				t.Fatalf("Render() error = %v", err)
			}
			images, err := renderedContainerImages(p, rendered)
			if err != nil || len(images) != 1 {
				t.Fatalf("renderedContainerImages() = %v, %v, want one image", images, err)
			}
			input, err := fluxRenderInput(local, name)
			if err != nil {
				t.Fatalf("fluxRenderInput() error = %v", err)
			}
			err = compareFluxRender(name, name, map[string][]byte{fluxTemplateName(name, p): data},
				input, map[string][]string{p: images})
			if tt.wantMsg == "" {
				if err != nil {
					t.Fatalf("compareFluxRender() error = %v", err)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
		})
	}
}

func TestRenderedContainerImagesDirective(t *testing.T) {
	_, err := renderedContainerImages("m.yaml", []byte("image: {{ .Values.op.image\n"))
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "m.yaml renders a template directive")
}
