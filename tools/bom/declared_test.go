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
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/bom"
	pkgcomponent "aicr.run/pkg/component"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/helm"
	"aicr.run/pkg/helm/helmtest"
)

const declaredFixture = `component: %s
charts:
  - repository: https://charts.example.com
    chart: example/op
    sourceVersion: 1.0.0
    launched:
      - image: example.com/op/initc:1.0.0
        source: INIT_IMAGE env of the operator
    rendered:
      - image: example.com/op/extra:1.0.0
        enabledBy: extra.enabled
        source: rendered only when extra.enabled is true
  - repository: oci://mirror.example.com/charts
    chart: op
    sourceVersion: 0.9.0
    launched:
      - image: mirror.example.com/op/initc:0.9.0
        source: INIT_IMAGE env of the operator
manifests:
  - operatorImage: example.com/op/operator:v1
    launched:
      - image: docker.io/library/alpine:3.10
        source: compiled-in default
`

const valuesDeclared = `component: op
values:
  - path: version
    value: "1.2.0"
    launched:
      - image: example.com/op/serving:1.2.0
        source: release manifest
`

// declaredTree returns a recipes tree whose component name has content as its
// images.yaml, or no images.yaml when content is empty.
func declaredTree(t *testing.T, name, content string) string {
	t.Helper()
	if content == "" {
		return writeRecipeTree(t, nil)
	}
	return writeRecipeTree(t, map[string]string{"components/" + name + "/images.yaml": content})
}

func TestReadDeclaredImages(t *testing.T) {
	helmComp := func(name string) component {
		return component{Name: name, Helm: helmCfg{DefaultRepository: "https://charts.example.com",
			DefaultChart: "example/op", DefaultVersion: "1.0.0"}}
	}
	fixture := func(name string) string { return strings.ReplaceAll(declaredFixture, "%s", name) }

	tests := []struct {
		name     string
		root     func(t *testing.T) string
		comp     component
		version  string
		rendered []string
		want     []string
		wantCode errors.ErrorCode // empty when no error is expected
		wantMsg  string
	}{
		{
			name: "helm entry at the surveyed version, gated images included",
			root: func(t *testing.T) string { return declaredTree(t, "op", fixture("op")) },
			comp: helmComp("op"), version: "1.0.0",
			want: []string{"example.com/op/initc:1.0.0", "example.com/op/extra:1.0.0"},
		},
		{
			name: "variant version declared only for another publisher fails",
			root: func(t *testing.T) string { return declaredTree(t, "op", fixture("op")) },
			comp: helmComp("op"), version: "0.9.0",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "no entry for chart https://charts.example.com op@0.9.0",
		},
		{
			name: "variant version from an undeclared repository uses the only entry",
			root: func(t *testing.T) string { return declaredTree(t, "op", fixture("op")) },
			comp: component{Name: "op", Helm: helmCfg{DefaultRepository: "oci://registry.internal/charts",
				DefaultChart: "op", DefaultVersion: "0.9.0"}}, version: "0.9.0",
			want: []string{"mirror.example.com/op/initc:0.9.0"},
		},
		{
			name: "helm version with no entry",
			root: func(t *testing.T) string { return declaredTree(t, "op", fixture("op")) },
			comp: helmComp("op"), version: "2.0.0",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `component "op": no entry for chart https://charts.example.com op@2.0.0`,
		},
		{
			name: "manifest entry by operator image",
			root: func(t *testing.T) string { return declaredTree(t, "op", fixture("op")) },
			comp: component{Name: "op"}, rendered: []string{"example.com/op/operator:v1"},
			want: []string{"docker.io/library/alpine:3.10"},
		},
		{
			name: "manifest with a different operator image",
			root: func(t *testing.T) string { return declaredTree(t, "op", fixture("op")) },
			comp: component{Name: "op"}, rendered: []string{"example.com/op/operator:v2"},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `component "op": no entry for an operator image`,
		},
		{
			name: "absent file for an optional component",
			root: func(t *testing.T) string { return declaredTree(t, "op", "") },
			comp: helmComp("op"), version: "1.0.0",
		},
		{
			name: "absent recipes root for an optional component",
			root: func(t *testing.T) string { return t.TempDir() },
			comp: helmComp("op"), version: "1.0.0",
		},
		{
			name: "absent file for a required component",
			root: func(t *testing.T) string { return declaredTree(t, "grove", "") },
			comp: helmComp("grove"), version: "1.0.0",
			wantCode: errors.ErrCodeNotFound, wantMsg: "required for this component",
		},
		{
			name: "absent recipes root for a required component",
			root: func(t *testing.T) string { return t.TempDir() },
			comp: helmComp("grove"), version: "1.0.0",
			wantCode: errors.ErrCodeNotFound, wantMsg: "required for this component",
		},
		{
			name: "file names another component",
			root: func(t *testing.T) string { return declaredTree(t, "op", fixture("other")) },
			comp: helmComp("op"), version: "1.0.0",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `of component "op" name component "other"`,
		},
		{
			name: "malformed file",
			root: func(t *testing.T) string { return declaredTree(t, "op", "component: op\nbogus: true\n") },
			comp: helmComp("op"), version: "1.0.0",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "parse declared images",
		},
		{
			name: "values entry selected by values.yaml",
			root: func(t *testing.T) string {
				return writeRecipeTree(t, map[string]string{"components/op/images.yaml": valuesDeclared,
					"components/op/values.yaml": "version: \"1.2.0\"\n"})
			},
			comp: component{Name: "op"},
			want: []string{"example.com/op/serving:1.2.0"},
		},
		{
			name:     "values entry with no values.yaml",
			root:     func(t *testing.T) string { return declaredTree(t, "op", valuesDeclared) },
			comp:     component{Name: "op"},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "values entries key on version",
		},
		{
			name: "value with no entry",
			root: func(t *testing.T) string {
				return writeRecipeTree(t, map[string]string{"components/op/images.yaml": valuesDeclared,
					"components/op/values.yaml": "version: \"1.3.0\"\n"})
			},
			comp:     component{Name: "op"},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "no entry for value version=1.3.0",
		},
		{
			name: "malformed values.yaml",
			root: func(t *testing.T) string {
				return writeRecipeTree(t, map[string]string{"components/op/images.yaml": valuesDeclared,
					"components/op/values.yaml": "version: [\n"})
			},
			comp:     component{Name: "op"},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "parse components/op/values.yaml",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readDeclaredImages(tt.root(t), tt.comp, tt.version, tt.rendered)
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

// gatedRenderer renders base, followed by gated[path] for each path the
// render's inline values set to true.
type gatedRenderer struct {
	base   string
	gated  map[string]string
	errs   map[string]error
	inputs []helm.ChartInput
}

func (g *gatedRenderer) Render(_ context.Context, in helm.ChartInput) ([]byte, error) {
	g.inputs = append(g.inputs, in)
	out := g.base
	for p, extra := range g.gated {
		if v, _ := pkgcomponent.GetValueByPath(in.Values, p); v != true {
			continue
		}
		if err := g.errs[p]; err != nil {
			return nil, err
		}
		out += extra
	}
	return []byte(out), nil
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
	root := declaredTree(t, "op", strings.ReplaceAll(declaredFixture, "%s", "op"))
	r := &gatedRenderer{base: opDeployment, gated: map[string]string{
		"extra.enabled": "        env: [{name: EXTRA_IMAGE, value: example.com/op/extra:1.0.0}]\n",
	}}
	c := component{Name: "op", Helm: helmCfg{DefaultRepository: "https://charts.example.com",
		DefaultChart: "example/op", DefaultVersion: "1.0.0"}}

	res, err := surveyComponent(context.Background(), root, c, r, false, catalogDriverTargets{})
	if err != nil {
		t.Fatalf("surveyComponent() error = %v", err)
	}
	want := []string{"example.com/op/extra:1.0.0", "example.com/op/initc:1.0.0", "example.com/op/operator:1.0.0"}
	if !slices.Equal(res.Images, want) {
		t.Errorf("images = %v, want %v (declared merged, sorted, deduplicated)", res.Images, want)
	}
	if len(r.inputs) != 2 {
		t.Fatalf("renders = %+v, want the default render and one with extra.enabled=true", r.inputs)
	}
	if v, _ := pkgcomponent.GetValueByPath(r.inputs[1].Values, "extra.enabled"); v != true {
		t.Errorf("second render values = %v, want extra.enabled=true", r.inputs[1].Values)
	}
}

func TestContainsRef(t *testing.T) {
	tests := []struct {
		data string
		ref  string
		want bool
	}{
		{"image: nats:2.10", "nats:2.10", true},
		{"image: docker.io/library/nats:2.10\n", "nats:2.10", true},
		{`value: "nats:2.10"`, "nats:2.10", true},
		{"image: nats:2.10.1", "nats:2.10", false},
		{"image: nats:2.10@sha256:abc", "nats:2.10", false},
		{"image: mynats:2.10", "nats:2.10", false},
		{"image: quay.io/x/nats:2.10", "nats:2.10", false},
		{"image: docker.io/bitnami/nats:2.10", "nats:2.10", false},
		{"image: docker.io/nats:2.10", "nats:2.10", true},
		{"image: example.com/op/a:1.0", "example.com/op/a:1.0", true},
		{"image: other.io/example.com/op/a:1.0", "example.com/op/a:1.0", false},
		{"image: nats:2.10.1 nats:2.10", "nats:2.10", true},
		{"image: nats:2.10", "docker.io/library/nats:2.10", true},
		{"image: nats:2.10", "docker.io/nats:2.10", true},
		{"image: nats:2.10.1", "docker.io/library/nats:2.10", false},
		{"image: quay.io/x/nats:2.10", "docker.io/library/nats:2.10", false},
		{"", "nats:2.10", false},
		{"image: ünats:2.10", "nats:2.10", true},
		{"image: nats", "nats:latest", true},
		{"image: docker.io/library/nats:latest", "nats", true},
		{"image: nats", "nats:2.10", false},
		{"image: quay.io/x/nats", "nats:latest", false},
	}
	for _, tt := range tests {
		if got := containsRef([]byte(tt.data), tt.ref); got != tt.want {
			t.Errorf("containsRef(%q, %q) = %v, want %v", tt.data, tt.ref, got, tt.want)
		}
	}
}

func TestVerifyEnabledBy(t *testing.T) {
	c := component{Name: "op", Helm: helmCfg{DefaultRepository: "https://charts.example.com",
		DefaultChart: "example/op", DefaultVersion: "1.0.0"}}
	declared := []bom.DeclaredImage{
		{Image: "example.com/op/initc:1.0.0"},
		{Image: "example.com/op/a:1.0.0", EnabledBy: "a.enabled"},
		{Image: "example.com/op/b:1.0.0", EnabledBy: "b.enabled"},
	}
	const (
		a = "\n---\nenv:\n- name: A_IMAGE\n  value: example.com/op/a:1.0.0"
		b = "\n---\nenv:\n- name: B_IMAGE\n  value: example.com/op/b:1.0.0"
	)

	tests := []struct {
		name         string
		base         string
		gated        map[string]string
		errs         map[string]error
		wantWarnings int
		wantMsg      string // empty when no error is expected
	}{
		{name: "each gate renders its images", gated: map[string]string{"a.enabled": a, "b.enabled": b}},
		{
			name: "gated image missing from its render", gated: map[string]string{"a.enabled": a, "b.enabled": a},
			wantMsg: "example.com/op/b:1.0.0 does not render with b.enabled=true",
		},
		{
			name: "gated image in the default render", base: a, gated: map[string]string{"a.enabled": a, "b.enabled": b},
			wantMsg: "example.com/op/a:1.0.0 renders without a.enabled=true",
		},
		{
			name: "longer tag does not match", gated: map[string]string{"a.enabled": a + ".1", "b.enabled": b},
			wantMsg: "example.com/op/a:1.0.0 does not render with a.enabled=true",
		},
		{
			name: "default render with a longer tag does not match", base: a + "-rc1",
			gated: map[string]string{"a.enabled": a, "b.enabled": b},
		},
		{
			name: "reference in a default render comment does not match", base: "\n# example.com/op/a:1.0.0",
			gated: map[string]string{"a.enabled": a, "b.enabled": b},
		},
		{
			name:    "reference in a gated render comment does not match",
			gated:   map[string]string{"a.enabled": "\n# example.com/op/a:1.0.0", "b.enabled": b},
			wantMsg: "example.com/op/a:1.0.0 does not render with a.enabled=true",
		},
		{
			name: "unparseable default render fails", base: "\n---\nkey: [unclosed",
			gated:   map[string]string{"a.enabled": a, "b.enabled": b},
			wantMsg: "parse default render",
		},
		{
			name: "unparseable gated render fails", gated: map[string]string{"a.enabled": "\n---\nkey: [unclosed", "b.enabled": b},
			wantMsg: "parse render with a.enabled=true",
		},
		{
			name: "failed gated render is a warning", gated: map[string]string{"a.enabled": a, "b.enabled": b},
			errs: map[string]error{"b.enabled": errors.New(errors.ErrCodeUnavailable, "chart fetch failed")}, wantWarnings: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &gatedRenderer{base: opDeployment + tt.base, gated: tt.gated, errs: tt.errs}
			warnings, err := verifyEnabledBy(context.Background(), t.TempDir(), c, r, declared, []byte(r.base), nil)
			if len(warnings) != tt.wantWarnings {
				t.Errorf("warnings = %q, want %d", warnings, tt.wantWarnings)
			}
			if tt.wantMsg == "" {
				if err != nil {
					t.Fatalf("verifyEnabledBy() error = %v", err)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
		})
	}
}

func TestVerifyTemplates(t *testing.T) {
	c := component{Name: "op"}
	const render = opDeployment + "        env: [{name: INIT_IMAGE, value: example.com/op/initc:1.0.0}]\n"
	tests := []struct {
		name     string
		declared []bom.DeclaredImage
		renders  []string
		wantMsg  string // empty when no error is expected
	}{
		{name: "no templates", declared: []bom.DeclaredImage{{Image: "a:1"}}, renders: []string{"a: [b"}},
		{name: "template matches", declared: []bom.DeclaredImage{
			{Image: "example.com/op/initc:1.0.0", Template: `{{env "INIT_IMAGE"}}`},
			{Image: "example.com/op/x:1.0.0", Template: `example.com/op/x:{{imageTag "op"}}`},
		}, renders: []string{render}},
		{name: "template resolved from a manifest", declared: []bom.DeclaredImage{
			{Image: "example.com/op/initc:1.0.0", Template: `{{env "INIT_IMAGE"}}`},
		}, renders: []string{"", render}},
		{name: "gated template left to verifyEnabledBy", declared: []bom.DeclaredImage{
			{Image: "example.com/op/g:1.0.0", EnabledBy: "g.enabled", Template: `{{env "G_IMAGE"}}`},
		}, renders: []string{render}},
		{name: "template resolves elsewhere", declared: []bom.DeclaredImage{
			{Image: "example.com/op/initc:1.0.1", Template: `{{env "INIT_IMAGE"}}`},
		}, renders: []string{render}, wantMsg: "template of example.com/op/initc:1.0.1 resolves to example.com/op/initc:1.0.0"},
		{name: "template does not resolve", declared: []bom.DeclaredImage{
			{Image: "example.com/op/initc:1.0.0", Template: `{{env "MISSING"}}`},
		}, renders: []string{render}, wantMsg: "sets no env MISSING"},
		{name: "unparseable render", declared: []bom.DeclaredImage{
			{Image: "example.com/op/initc:1.0.0", Template: `{{env "INIT_IMAGE"}}`},
		}, renders: []string{"a: [b"}, wantMsg: "decode yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			renders := make([][]byte, 0, len(tt.renders))
			for _, r := range tt.renders {
				renders = append(renders, []byte(r))
			}
			err := verifyTemplates(c, tt.declared, renders)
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

func TestVerifyEnabledByTemplate(t *testing.T) {
	c := component{Name: "op", Helm: helmCfg{DefaultRepository: "https://charts.example.com",
		DefaultChart: "example/op", DefaultVersion: "1.0.0"}}
	gated := map[string]string{"g.enabled": "        env: [{name: G_IMAGE, value: example.com/op/g:1.0.0}]\n"}
	const manifest = `apiVersion: v1
kind: Pod
spec:
  containers:
    - name: m
      image: example.com/op/m:1.0.0
      env: [{name: M_IMAGE, value: example.com/op/g:1.0.0}]
`
	tests := []struct {
		name      string
		image     string
		template  string
		manifests [][]byte
		wantMsg   string // empty when no error is expected
	}{
		{name: "matches the gated render", template: `{{env "G_IMAGE"}}`},
		{name: "resolves from a manifest", template: `{{env "M_IMAGE"}}`, manifests: [][]byte{[]byte(manifest)}},
		{name: "literal absent from the gated render", image: "example.com/op/g:1.0.0-latest",
			template: `{{env "G_IMAGE"}}-latest`},
		{name: "resolves in the default render", image: "example.com/op/x:1.0.0",
			template: `example.com/op/x:{{imageTag "op"}}`, wantMsg: "example.com/op/x:1.0.0 renders without g.enabled=true"},
		{name: "resolves elsewhere", template: `{{env "G_IMAGE"}}-rc1`,
			wantMsg: "render with g.enabled=true: template of example.com/op/g:1.0.0 resolves to example.com/op/g:1.0.0-rc1"},
		{name: "does not resolve", template: `{{env "OTHER"}}`,
			wantMsg: "the render sets no env OTHER"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			image := tt.image
			if image == "" {
				image = "example.com/op/g:1.0.0"
			}
			declared := []bom.DeclaredImage{{Image: image, EnabledBy: "g.enabled", Template: tt.template}}
			r := &gatedRenderer{base: opDeployment, gated: gated}
			_, err := verifyEnabledBy(context.Background(), t.TempDir(), c, r, declared, []byte(opDeployment), tt.manifests)
			if tt.wantMsg == "" {
				if err != nil {
					t.Fatalf("verifyEnabledBy() error = %v", err)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
		})
	}
}

func TestSurveyVariantDeclaredImages(t *testing.T) {
	root := declaredTree(t, "op", `component: op
charts:
  - repository: https://charts.example.com
    chart: example/op
    sourceVersion: 2.0.0
    launched:
      - image: example.com/op/initc:2.0.0
        source: INIT_IMAGE env of the operator
`)
	op := component{Name: "op", Helm: helmCfg{DefaultRepository: "https://charts.example.com",
		DefaultChart: "example/op", DefaultVersion: "1.0.0"}}
	r := &helmtest.MockRenderer{}

	got, err := surveyVariant(context.Background(), root,
		bom.VariantResult{Name: "op", Version: "2.0.0", Sources: []string{"aks"}}, op, r, false, catalogDriverTargets{})
	if err != nil {
		t.Fatalf("surveyVariant() error = %v", err)
	}
	if want := []string{"example.com/op/initc:2.0.0"}; !slices.Equal(got.Images, want) {
		t.Errorf("variant images = %v, want %v, the entry at the variant version", got.Images, want)
	}

	_, err = surveyVariant(context.Background(), root,
		bom.VariantResult{Name: "op", Version: "3.0.0", Sources: []string{"aks"}}, op, r, false, catalogDriverTargets{})
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "no entry for chart https://charts.example.com op@3.0.0")
}
