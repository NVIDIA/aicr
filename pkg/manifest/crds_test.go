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

package manifest

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestCRDNames(t *testing.T) {
	crd := func(name string) string {
		return "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: " + name + "\n"
	}
	tests := []struct {
		name     string
		rendered string
		want     []string
		wantCode errors.ErrorCode
	}{
		{name: "nothing rendered"},
		{name: "no CRD", rendered: "kind: ConfigMap\nmetadata:\n  name: a\n"},
		{
			name:     "CRDs among other objects, in order",
			rendered: crd("b.example.io") + "---\nkind: ConfigMap\nmetadata:\n  name: a\n---\n" + crd("a.example.io"),
			want:     []string{"b.example.io", "a.example.io"},
		},
		{
			name:     "a CRD inside a List",
			rendered: "apiVersion: v1\nkind: List\nitems:\n- " + strings.ReplaceAll(strings.TrimSuffix(crd("l.example.io"), "\n"), "\n", "\n  ") + "\n",
			want:     []string{"l.example.io"},
		},
		{
			// The local bundle formats re-emit each document, which drops
			// the directive a plain read fails on.
			name:     "a %YAML directive",
			rendered: "%YAML 1.1\n---\n" + crd("directive.example.io"),
			want:     []string{"directive.example.io"},
		},
		{
			// Helm strips every "<no value>" an unset key renders as.
			name:     "a name built from an unset key",
			rendered: crd("<no value>widgets.example.io"),
			want:     []string{"widgets.example.io"},
		},
		{
			name:     "a CRD without a name",
			rendered: "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata: {}\n",
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "a CRD whose name is not a string",
			rendered: "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: [a]\n",
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{name: "a document that does not parse", rendered: "kind: [unclosed\n", wantCode: errors.ErrCodeInternal},
		{
			// Helm starts a document at the marker and installs the CRD, but
			// the reader fails on text glued to it, so the release reads as
			// not checked rather than as clean.
			name:     "a \"---\" glued to the first key",
			rendered: "---" + crd("g.example.io"),
			wantCode: errors.ErrCodeInternal,
		},
		{
			name:     "a top-level key glued to a \"---\"",
			rendered: crd("g.example.io") + "---foo: bar\n",
			wantCode: errors.ErrCodeInternal,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := CRDNames([]byte(tt.rendered))
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				return
			}
			if err != nil {
				t.Fatalf("CRDNames() error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("CRDNames() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestStaticCRDNames reads the CRDs of the files that render to themselves:
// those Helm deploys with no template action. The others depend on a render.
func TestStaticCRDNames(t *testing.T) {
	crd := func(name string) []byte {
		return []byte("apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: " +
			name + "\n")
	}
	files := map[string][]byte{
		"c/templates/static.yaml":    crd("static.example.io"),
		"c/templates/templated.yaml": []byte("{{ required \"x\" .Values.x }}\n" + string(crd("templated.example.io"))),
		"c/templates/_partial.yaml":  crd("partial.example.io"),
		// Valid YAML whatever the values, but a template action all the same.
		"c/templates/labelled.yaml": append(crd("labelled.example.io"), []byte("  labels:\n    v: \"{{ .Values.v }}\"\n")...),
		"c/templates/NOTES.txt":     crd("notes.example.io"),
		"c/templates/broken.yaml":   []byte("kind: CustomResourceDefinition\nmetadata: {name: [unclosed\n"),
		"c/templates/listed.yaml": []byte("apiVersion: v1\nkind: List\nitems:\n" +
			"- apiVersion: apiextensions.k8s.io/v1\n  kind: CustomResourceDefinition\n  metadata:\n    name: listed.example.io\n"),
	}
	order := []string{"c/templates/listed.yaml", "c/templates/templated.yaml", "c/templates/labelled.yaml", "c/templates/_partial.yaml",
		"c/templates/NOTES.txt", "c/templates/broken.yaml", "c/templates/absent.yaml", "c/templates/static.yaml"}

	got := StaticCRDNames(order, files)
	if want := []string{"listed.example.io", "static.example.io"}; !reflect.DeepEqual(got, want) {
		t.Errorf("StaticCRDNames() = %v, want %v", got, want)
	}
}

func TestStaticFiles(t *testing.T) {
	t.Parallel()

	const crds = "a/crds.yaml"
	tests := []struct {
		name     string
		files    map[string]string
		static   []string
		complete bool
	}{
		{name: "no files", complete: true},
		{name: "plain file", files: map[string]string{crds: "kind: ConfigMap\n"}, static: []string{crds}, complete: true},
		{name: "templated file", files: map[string]string{crds: "kind: ConfigMap\n", "a/b.yaml": "kind: {{ .Values.kind }}\n"},
			static: []string{crds}},
		{name: "templated partial and notes", files: map[string]string{crds: "kind: ConfigMap\n",
			"x/_helpers.tpl": "{{ define \"n\" }}{{ end }}", "x/NOTES.txt": "{{ .Release.Name }}"},
			static: []string{crds}, complete: true},
		{name: "partial that replaces a file", files: map[string]string{crds: "kind: ConfigMap\n",
			"a/_helpers.tpl": "{{- define \"chart/templates/a/crds.yaml\" }}{{ end }}"}},
		{name: "partial that only names a file", files: map[string]string{crds: "kind: ConfigMap\n",
			"a/_helpers.tpl": "{{/* for a/crds.yaml */}}"}, static: []string{crds}, complete: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			files := map[string][]byte{}
			for name, content := range tt.files {
				files[name] = []byte(content)
			}
			static, complete := StaticFiles(files)
			if got := slices.Sorted(maps.Keys(static)); !slices.Equal(got, tt.static) || complete != tt.complete {
				t.Errorf("StaticFiles() = %v, %t, want %v, %t", got, complete, tt.static, tt.complete)
			}
		})
	}
}
