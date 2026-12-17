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
	"context"
	stderrors "errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/sets"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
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
			name:     "helm component with an enabledBy image",
			root:     func(t *testing.T) string { return declaredTree(t, declaredEnabledByFixture) },
			comp:     helmOp(),
			version:  "1.0.0",
			wantCode: errors.ErrCodeInvalidRequest,
			wantMsg: `component "op" gates image example.com/op/agent:1.0.0 with enabledBy in ` +
				`recipes/components/op/images.yaml, which neither make bom-docs nor TestDeclaredImagesAnchored reads yet`,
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
			err := verifyTemplates(writeRecipeTree(t, files), c, tt.declared, []byte(tt.chart), manifests)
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
	err := verifyTemplates(writeRecipeTree(t, nil), c, declared, nil, manifests)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, readsManifest)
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
			wantMsg: "components/op/manifests/op.yaml reads .Chart.Version, which Flux renders differently"},
		{name: "define of the name a file renders as, which reads the chart version and a value-only call names",
			file: declaredManifestsFixture,
			manifest: "{{ define \"manifest\" }}# {{ .Chart.Version }}{{ if false }}{{ template \"manifest\" .Values.op }}" +
				"{{ end }}\n" + fmt.Sprintf(opManifest, "1.0.0") + "{{ end }}",
			wantMsg: "components/op/manifests/op.yaml reads .Chart.Version, which Flux renders differently"},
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

func TestChartRead(t *testing.T) {
	tests := []struct {
		name string
		data string
		want string // empty when chartRead finds no read it rejects
	}{
		{name: "chart name", data: "image: example.com/{{ .Chart.Name }}:1\n"},
		{name: "helper an include passes a value, which reads that value",
			data: "{{ define \"op.tag\" }}{{ .Chart.Version }}{{ end }}tag: {{ include \"op.tag\" .Values.op }}\n"},
		{name: "root passed to an included helper that reads only the chart name",
			data: "{{ define \"op.labels\" }}app: {{ .Chart.Name }}{{ end }}{{ include \"op.labels\" . }}\n"},
		{name: "root passed to an included helper that reads the chart version",
			data: "{{ define \"op.tag\" }}{{ .Chart.Version }}{{ end }}{{ template \"op.tag\" .Values.op }}" +
				"tag: {{ include \"op.tag\" . }}\n", want: ".Chart.Version"},
		{name: "include in an if pipeline that passes a value",
			data: "{{ define \"op.on\" }}{{ .Chart.Version }}{{ end }}{{ if include \"op.on\" .Values.op }}x: 1{{ end }}\n"},
		{name: "include in a template argument that passes a value",
			data: "{{ define \"op.tag\" }}{{ .Chart.Version }}{{ end }}{{ define \"op.wrap\" }}{{ . }}{{ end }}" +
				"tag: {{ template \"op.wrap\" (include \"op.tag\" .Values.op) }}\n"},
		{name: "include whose name is computed, passed the root, which can run any named template",
			data: "{{ define \"op.tag\" }}{{ .Chart.Version }}{{ end }}{{ template \"op.tag\" .Values.op }}" +
				"tag: {{ include (print \"op.tag\") $ }}\n", want: ".Chart.Version"},
		{name: "include fed by a pipeline, whose data counts as the root",
			data: "{{ define \"op.tag\" }}{{ .Chart.Version }}{{ end }}{{ template \"op.tag\" .Values.op }}" +
				"tag: {{ .Values.op | include \"op.tag\" }}\n", want: ".Chart.Version"},
		{name: "no chart", data: "image: {{ .Values.op.image }}\n"},
		{name: "chart version", data: "tag: {{ .Chart.Version }}\n", want: ".Chart.Version"},
		{name: "root chart version", data: "tag: {{ $.Chart.Version }}\n", want: "$.Chart.Version"},
		{name: "whole chart through a variable", data: "{{ $c := .Chart }}tag: {{ $c.Version }}\n", want: ".Chart"},
		{name: "chart by index from the root", data: "tag: {{ index . \"Chart\" }}\n", want: "."},
		{name: "index of a values map with a Chart key", data: "{{ with .Values.op }}{{ index . \"Chart\" }}{{ end }}\n"},
		{name: "root bound to a variable", data: "{{ $root := . }}tag: {{ $root.Chart.Version }}\n", want: "."},
		{name: "values key named Chart through a variable", data: "{{ $v := .Values.op }}tag: {{ $v.Chart.Version }}\n"},
		{name: "values key named Chart through a parenthesized pipeline",
			data: "tag: {{ (.Values.op).Chart.Version }}\n"},
		{name: "chart name from a parenthesized root", data: "tag: {{ ($).Chart.Name }}{{ (.).Chart.Name }}\n"},
		{name: "chart version of a parenthesized pipeline that yields the root",
			data: "tag: {{ (default . .Values.op.x).Chart.Version }}\n", want: "."},
		{name: "root bound inside parentheses", data: "{{ ($r := .) }}tag: {{ $r.Chart.Version }}\n", want: "."},
		{name: "parenthesized dot inside a with body", data: "{{ with .Values.op }}{{ (.).Chart.Version }}{{ end }}\n"},
		{name: "chart version from a parenthesized dot", data: "tag: {{ (.).Chart.Version }}\n", want: "(.).Chart.Version"},
		{name: "chart version from a parenthesized root", data: "tag: {{ ($).Chart.Version }}\n", want: "($).Chart.Version"},
		{name: "root printed", data: "{{ toYaml . }}\n", want: "."},
		{name: "root variable printed", data: "{{ with .Values.op }}{{ toYaml $ }}{{ end }}\n", want: "$"},
		{name: "values key named Chart inside with and range", data: "{{ with .Values.op }}{{ .Chart.Version }}{{ end }}" +
			"{{ range .Values.list }}{{ .Chart.Version }}{{ end }}\n"},
		{name: "chart version inside with of the root", data: "{{ with . }}{{ .Chart.Version }}{{ end }}\n", want: "."},
		{name: "dot inside with and range", data: "{{ with .Values.op }}{{ toYaml . }}{{ end }}" +
			"{{ range .Values.list }}{{ . }}{{ end }}\n"},
		{name: "root passed to a named template", data: "{{ define \"x\" }}a{{ end }}{{ template \"x\" . }}" +
			"{{ template \"x\" $ }}\n"},
		{name: "chart version in a helper named after its file, which the root reaches",
			data: "{{ define \"m.yaml\" }}{{ .Chart.Version }}{{ end }}tag: {{ template \"m.yaml\" . }}\n",
			want: ".Chart.Version"},
		{name: "parenthesized root passed to a named template", data: "{{ define \"x\" }}{{ .Chart.Name }}{{ end }}" +
			"{{ template \"x\" (.) }}{{ template \"x\" ($) }}\n"},
		{name: "root bound to a variable in a template call", data: "{{ define \"x\" }}a{{ end }}" +
			"{{ template \"x\" $r := . }}{{ toYaml $r }}\n", want: "."},
		{name: "root variable bound in a template call", data: "{{ define \"x\" }}a{{ end }}" +
			"{{ template \"x\" $r := $ }}{{ toYaml $r }}\n", want: "$"},
		{name: "chart version inside a branch", data: "{{ if .Values.op.on }}{{ with .Values.op }}{{ else }}" +
			"{{ .Chart.Version }}{{ end }}{{ end }}\n", want: ".Chart.Version"},
		{name: "chart version in a define", data: "{{ define \"v\" }}{{ .Chart.Version }}{{ end }}\n",
			want: ".Chart.Version"},
		{name: "named template that gets a value", data: "{{ define \"op.image\" }}{{ . }}{{ end }}" +
			"image: {{ template \"op.image\" .Values.op.image }}\n"},
		{name: "values key named Chart in a named template that gets values",
			data: "{{ define \"v\" }}{{ .Chart.Version }}{{ $.Chart.Version }}{{ end }}{{ template \"v\" .Values.op }}\n"},
		{name: "chart version in a named template that gets the root",
			data: "{{ define \"v\" }}{{ .Chart.Version }}{{ end }}{{ template \"v\" $ }}\n", want: ".Chart.Version"},
		{name: "named template that gets a value from one call and the root from another",
			data: "{{ define \"v\" }}{{ .Chart.Version }}{{ end }}{{ template \"v\" .Values.op }}" +
				"{{ template \"v\" . }}\n", want: ".Chart.Version"},
		{name: "root passed on by a named template that gets the root",
			data: "{{ define \"w\" }}{{ .Chart.Version }}{{ end }}{{ define \"v\" }}{{ template \"w\" . }}{{ end }}" +
				"{{ template \"v\" . }}\n", want: ".Chart.Version"},
		{name: "dot passed on by a named template that gets a value",
			data: "{{ define \"w\" }}{{ .Chart.Version }}{{ end }}{{ define \"v\" }}{{ template \"w\" . }}{{ end }}" +
				"{{ template \"v\" .Values.op }}\n"},
		{name: "root passed to a named template from inside a with body",
			data: "{{ define \"v\" }}{{ .Chart.Version }}{{ end }}{{ with .Values.op }}{{ template \"v\" $ }}{{ end }}\n",
			want: ".Chart.Version"},
		{name: "root passed to a named template inside an else",
			data: "{{ define \"v\" }}{{ .Chart.Version }}{{ end }}{{ if .Values.on }}a{{ else }}{{ template \"v\" . }}{{ end }}\n",
			want: ".Chart.Version"},
		{name: "root passed to a named template inside an if",
			data: "{{ define \"v\" }}{{ .Chart.Version }}{{ end }}{{ if .Values.on }}{{ template \"v\" . }}{{ end }}\n",
			want: ".Chart.Version"},
		{name: "root passed to a named template inside a range else",
			data: "{{ define \"v\" }}{{ .Chart.Version }}{{ end }}{{ range .Values.list }}a{{ else }}" +
				"{{ template \"v\" . }}{{ end }}\n", want: ".Chart.Version"},
		{name: "root passed to a named template inside a with else",
			data: "{{ define \"v\" }}{{ .Chart.Version }}{{ end }}{{ with .Values.op }}a{{ else }}" +
				"{{ template \"v\" . }}{{ end }}\n", want: ".Chart.Version"},
		{name: "dot passed to a named template from inside a range body",
			data: "{{ define \"v\" }}{{ .Chart.Version }}{{ end }}{{ range .Values.list }}{{ template \"v\" . }}{{ end }}\n"},
		{name: "chart read in a range pipeline", data: "{{ range $k, $v := .Chart }}{{ $k }}{{ end }}\n", want: ".Chart"},
		{name: "values field of the root variable", data: "image: {{ $.Values.op.image }}\n"},
		{name: "release used as a value", data: "{{ toString .Release }}\n", want: ".Release"},
		{name: "release from the root variable used as a value", data: "{{ toYaml $.Release }}\n",
			want: "$.Release"},
		{name: "release namespace", data: "namespace: {{ .Release.Namespace }}\n"},
		{name: "dot passed to a named template from inside a with body",
			data: "{{ define \"v\" }}{{ .Chart.Version }}{{ end }}{{ with .Values.op }}{{ template \"v\" . }}{{ end }}\n"},
		{name: "values key named Chart", data: "tag: {{ .Values.op.Chart.Version }}\n"},
		{name: "template that does not parse", data: "{{ if }}\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, got := chartRead(map[string][]byte{"m.yaml": []byte(tt.data)}, nil); got != tt.want {
				t.Errorf("chartRead() = %q, want %q", got, tt.want)
			}
		})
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

func TestChartReadAcrossFiles(t *testing.T) {
	const helpers = "{{ define \"op.tag\" }}{{ .Chart.Version }}{{ end }}"
	const redefine = "{{ define \"op/templates/b.yaml\" }}{{ .Chart.Version }}{{ end }}" +
		"# {{ template \"op/templates/b.yaml\" .Values.op }}\n"
	tests := []struct {
		name          string
		files         map[string]string
		fileTemplates []string
		wantPath      string
		want          string
	}{
		{name: "define that replaces a file a value-only call also names",
			files:         map[string]string{"a.yaml": redefine, "b.yaml": "tag: v1\n"},
			fileTemplates: []string{"op/templates/a.yaml", "op/templates/b.yaml"},
			wantPath:      "a.yaml", want: ".Chart.Version"},
		{name: "define of the name Render runs a file as, which a value-only call also names",
			files: map[string]string{"a.yaml": "{{ define \"manifest\" }}{{ .Chart.Version }}{{ end }}",
				"b.yaml": "{{ if false }}{{ template \"manifest\" .Values.op }}{{ end }}tag: v1\n"},
			fileTemplates: []string{"manifest"},
			wantPath:      "a.yaml", want: ".Chart.Version"},
		{name: "same define when no file runs under its name",
			files: map[string]string{"a.yaml": redefine, "b.yaml": "tag: v1\n"}},
		{name: "template another file passes the root",
			files:    map[string]string{"a.yaml": "tag: {{ template \"op.tag\" . }}\n", "b.yaml": helpers},
			wantPath: "b.yaml", want: ".Chart.Version"},
		{name: "template another file passes a value",
			files: map[string]string{"a.yaml": "tag: {{ template \"op.tag\" .Values.op }}\n", "b.yaml": helpers}},
		{name: "template no file calls, which Helm can run as a file",
			files:    map[string]string{"a.yaml": "tag: v1\n", "b.yaml": helpers},
			wantPath: "b.yaml", want: ".Chart.Version"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string][]byte{}
			for p, data := range tt.files {
				files[p] = []byte(data)
			}
			if path, got := chartRead(files, sets.New(tt.fileTemplates...)); path != tt.wantPath || got != tt.want {
				t.Errorf("chartRead() = %q, %q, want %q, %q", path, got, tt.wantPath, tt.want)
			}
		})
	}
}
