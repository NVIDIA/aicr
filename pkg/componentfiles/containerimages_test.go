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

package componentfiles

import (
	"cmp"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"k8s.io/apimachinery/pkg/util/sets"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/fileformat"
	"aicr.run/pkg/manifest"
)

// deployment returns a Deployment named op whose container c runs image.
func deployment(image string) string {
	return fmt.Sprintf("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: op\nspec:\n  template:\n    spec:\n"+
		"      containers:\n      - name: c\n        image: %s\n", image)
}

func TestContainerImages(t *testing.T) {
	const (
		operator = "components/op/manifests/operator.yaml"
		file     = "components/op/manifests/m.yaml"
	)
	tests := []struct {
		name    string
		file    string         // content of file
		role    string         // "primary" file alone, "partial" file alone as _m.yaml, "unknown" file beside a primary path files lacks, "pre" file beside operator, "" file alone with no Flux check
		at      string         // path of file, its own when empty
		values  map[string]any // the input's values, an empty map when nil
		want    []string
		wantMsg string // substring of the ErrCodeInvalidRequest error, none when empty
	}{
		{name: "image outside a container", file: deployment("example.com/new/operator:v2") +
			"---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\ndata:\n  image: example.com/op/operator:v1\n",
			want: []string{"example.com/new/operator:v2"}},
		{name: "container-less pre-manifest that fails in the chart Flux packages", role: "pre",
			file:    "{{ if ne .Chart.Name \"op\" }}{{ fail \"wrong chart\" }}{{ end }}\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\n",
			wantMsg: "render the manifests of component op as Flux renders them"},
		{name: "container-less pre-manifest that renders invalid YAML in the chart Flux packages", role: "pre",
			file:    "{{ if ne .Chart.Name \"op\" }}a: [b{{ end }}\n",
			wantMsg: "re-encode " + file + " as Flux renders it"},
		{name: "pre-manifest whose image renders empty only in the chart Flux packages", role: "pre",
			file:    deployment("'{{ if eq .Chart.Name \"op\" }}example.com/op/operator:v1{{ end }}'"),
			wantMsg: "extract container images from " + file},
		{name: "pre-manifest that names no object only in the chart Flux packages", role: "pre",
			file: "apiVersion: v1\nkind: ConfigMap\nmetadata:\n" +
				"{{- if eq .Chart.Name \"op\" }}\n  name: c\n{{- else }}\n  labels: {a: b}\n{{- end }}\n",
			wantMsg: file + " does not read as Flux's post-renderer reads it"},
		{name: "pre-manifest that carries a hook annotation only in the chart Flux packages", role: "pre",
			file: "apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: j\n" +
				"{{- if ne .Chart.Name \"op\" }}\n  annotations: {helm.sh/hook: post-instlal}\n{{- end }}\n" +
				"spec:\n  template:\n    spec:\n      containers: [{name: c, image: example.com/op/operator:v1}]\n",
			wantMsg: file + " mentions helm.sh/hook"},
		{name: "workload in a file Flux treats as a Helm partial", role: "partial",
			file:    deployment("example.com/op/operator:v1"),
			wantMsg: "differ when rendered as Flux renders it"},
		{name: "operator image chosen by an explicit false that Helm's default replaces", role: "primary",
			file: deployment("'{{ if (default true .Values.op.useNew) }}example.com/op/new:v1{{ else }}" +
				"example.com/op/operator:v1{{ end }}'"),
			values: map[string]any{"useNew": false}, wantMsg: "differ when rendered as Flux renders it"},
		{name: "operator image chosen by an empty line Helm's nindent indents", role: "primary",
			file: deployment("'{{ if eq (nindent 2 .Values.op.note) \"\\n  a\\n  \\n  b\" }}example.com/op/new:v1{{ else }}" +
				"example.com/op/operator:v1{{ end }}'"),
			values: map[string]any{"note": "a\n\nb"}, wantMsg: "differ when rendered as Flux renders it"},
		{name: "operator tag a float value gives, which Helm's toYaml prints whole", role: "primary",
			file:   deployment("'example.com/op/operator:{{ toYaml .Values.op.tag }}'"),
			values: map[string]any{"tag": 1e6}, wantMsg: "differ when rendered as Flux renders it"},
		{name: "manifest that defines a named template", wantMsg: "m.yaml uses define in a template action",
			file: "{{- define \"op.image\" }}example.com/op/operator:v1{{ end }}\n" + deployment("{{ template \"op.image\" }}")},
		{name: "operator image tagged with the chart version", file: deployment("'example.com/op/operator:{{ .Chart.Version }}'"),
			wantMsg: "m.yaml uses .Chart.Version in a template action"},
		{name: "escaped directive the local-format deployers write out as one",
			file: deployment(`"\u007b\u007b .Values.op.image }}"`), wantMsg: "m.yaml renders a template directive"},
		{name: "render that still holds a template directive",
			file:    deployment(`'example.com/op/{{ "{{" }} .Values.tag {{ "}}" }}'`),
			wantMsg: "m.yaml renders a template directive"},
		{name: "operator image that renders empty", file: deployment("'{{ if false }}example.com/op/operator:v1{{ end }}'"),
			wantMsg: "the Deployment container c has no image"},
		{name: "operator image from a value the values leave unset", file: deployment("'{{ .Values.op.image }}'"),
			wantMsg: "the Deployment container c has no image"},
		{name: "values key a deployment with no values lacks, which Flux sets to an empty map", role: "primary",
			file: deployment("'{{ if .Values.op.legacy }}example.com/op/operator:v1{{ else }}example.com/op/operator:v1{{ end }}'"),
			want: []string{"example.com/op/operator:v1"}},
		{name: "field of a values key a deployment with no values lacks, which Helm fails to render under Flux",
			role: "primary", file: "{{- if .Values.op.legacy.on }}\n# legacy\n{{- end }}\n" + deployment("example.com/op/operator:v1"),
			wantMsg: "render the manifests of component op as Flux renders them"},
		{name: "hook annotation", wantMsg: "m.yaml mentions helm.sh/hook",
			file: "apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: op\n  annotations: {helm.sh/hook: post-instlal}\n" +
				"spec:\n  template:\n    spec:\n      containers: [{name: op, image: example.com/op/operator:1.0.0}]\n"},
		{name: "hook annotation on a list", wantMsg: "m.yaml mentions helm.sh/hook",
			file: "apiVersion: v1\nkind: List\nmetadata:\n  Annotations: {helm.sh/hook: pre-delete}\nitems:\n" +
				"- apiVersion: apps/v1\n  kind: Deployment\n  metadata: {name: op}\n  spec:\n    template:\n      spec:\n" +
				"        containers: [{name: op, image: example.com/op/operator:1.0.0}]\n"},
		{name: "hook annotation under an escaped key", wantMsg: "m.yaml mentions helm.sh/hook",
			file: "apiVersion: batch/v1\nkind: Job\nmetadata:\n  name: op\n  annotations: {\"helm.sh\\u002fhook\": pre-delete}\n" +
				"spec:\n  template:\n    spec:\n      containers: [{name: op, image: example.com/op/operator:1.0.0}]\n"},
		{name: "manifest that does not decode", file: "a: [b\n", wantMsg: "extract container images from " + file},
		{name: "manifest path that is not clean", role: "primary", at: "components/op/manifests/./m.yaml",
			file: deployment("example.com/op/operator:v1"), wantMsg: "manifests/./m.yaml is not a clean relative path"},
		{name: "manifest path that is not clean with no Flux check", at: "components/op/manifests/./m.yaml",
			file: deployment("example.com/op/operator:v1"), wantMsg: "manifests/./m.yaml is not a clean relative path"},
		{name: "rooted manifest path", role: "primary", at: "/components/op/manifests/m.yaml",
			file: deployment("example.com/op/operator:v1"), wantMsg: "/m.yaml is not a clean relative path"},
		{name: "deployment that names a manifest files lacks", role: "unknown", file: deployment("example.com/op/operator:v1"),
			wantMsg: "names " + operator + ", which is not among its manifest files"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values := tt.values
			if values == nil {
				values = map[string]any{}
			}
			input := manifest.RenderInput{ComponentName: "op", Namespace: "op-system", ChartName: "op",
				ChartVersion: "0.1.0", Values: values}
			p := cmp.Or(tt.at, file)
			if tt.role == "partial" {
				p = "components/op/manifests/_m.yaml"
			}
			files := map[string][]byte{p: []byte(tt.file)}
			var primary, pre sets.Set[string]
			switch tt.role {
			case "primary", "partial":
				primary = sets.New(p)
			case "unknown":
				primary = sets.New(p, operator)
			case "pre":
				files[operator] = []byte(deployment("example.com/op/operator:v1"))
				primary, pre = sets.New(operator), sets.New(p)
			}
			got, err := ContainerImages("op", input, files, primary, pre)
			if tt.wantMsg != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("ContainerImages() error = %v", err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("ContainerImages() = %v, want %v", got, tt.want)
			}
		})
	}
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

func TestFluxRenderInputValuesNotJSON(t *testing.T) {
	_, err := fluxRenderInput(manifest.RenderInput{ComponentName: "op", Values: map[string]any{"ratio": math.NaN()}}, "op")
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "do not read as helm-controller reads them")
}

func TestRenderedContainerImagesDirective(t *testing.T) {
	_, err := renderedContainerImages("m.yaml", []byte("image: {{ .Values.op.image\n"))
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "m.yaml renders a template directive")
}
