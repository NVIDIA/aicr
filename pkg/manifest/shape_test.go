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
	"slices"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestTemplateShape(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		body        string
		nodes       []string
		rootLines   []string
		controlText []string
		wantErr     string
	}{
		{name: "no template", body: "a: 1\nimage: x:v1", rootLines: []string{"a: 1", "image: x:v1"}},
		{name: "if with else", body: "{{- if .X }}\na\n{{- else }}\nb\n{{- end }}\nimage: x:v1",
			nodes: []string{"if .X", "else", "end"}, rootLines: []string{"image: x:v1"}, controlText: []string{"\na", "\nb"}},
		{name: "range and with", body: "{{ range .L }}{{ . }}{{ end }}\n{{ with .W }}w{{ end }}\nc",
			nodes: []string{"range .L", "{{.}}", "end", "with .W", "end"}, rootLines: []string{"c"}, controlText: []string{"w"}},
		{name: "else if chain", body: "{{ if .A }}a{{ else if .B }}b{{ end }}",
			nodes: []string{"if .A", "else", "if .B", "end", "end"}, controlText: []string{"a", "b"}},
		{name: "comments are not shape", body: "{{/* image: old */}}\na", rootLines: []string{"", "a"}},
		{name: "an action splits its line", body: "image: {{ .X }}\nb", nodes: []string{"{{.X}}"}, rootLines: []string{"b"}},
		{name: "template call", body: `{{ template "x" . }}`, nodes: []string{`{{template "x" .}}`}},
		{name: "named template", body: `{{ define "x" }}a{{ end }}b`, wantErr: "defines a named template"},
		{name: "named template replacing the empty root", body: `{{ define "m.yaml" }}image: a:v1{{ end }}`, wantErr: "m.yaml defines a named template"},
		{name: "empty named template named like the root", body: "{{ define \"m.yaml\" }}{{ end }}image: a:v1", wantErr: "m.yaml defines a named template"},
		{name: "escaped NUL in a define named like the tree", body: `{{ define "m.yaml\x00" }}image: a:v1{{ end }}`, wantErr: "m.yaml defines a named template"},
		{name: "parse error names the template", body: "a\n{{ if }}", wantErr: "m.yaml"},
		{name: "end with no open branch", body: "{{ end }}", wantErr: "parse manifest template"},
		{name: "branch left open", body: "{{ if .X }}a", wantErr: "parse manifest template"},
		{name: "NUL byte", body: "a\x00b", wantErr: "NUL byte"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := TemplateShape("m.yaml", []byte(tt.body))
			if tt.wantErr != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
				return
			}
			if err != nil {
				t.Fatalf("TemplateShape: %v", err)
			}
			if !slices.Equal(got.Nodes, tt.nodes) {
				t.Errorf("Nodes = %q, want %q", got.Nodes, tt.nodes)
			}
			if !slices.Equal(got.RootLines, tt.rootLines) {
				t.Errorf("RootLines = %q, want %q", got.RootLines, tt.rootLines)
			}
			if !slices.Equal(got.ControlText, tt.controlText) {
				t.Errorf("ControlText = %q, want %q", got.ControlText, tt.controlText)
			}
		})
	}
}
