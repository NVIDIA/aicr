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
	"math"
	"strconv"
	"strings"
	"testing"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestRender(t *testing.T) {
	tests := []struct {
		name    string
		content string
		input   RenderInput
		wantErr bool
		wantSub string // substring expected in output
	}{
		{
			name:    "valid template with values",
			content: "namespace: {{ .Release.Namespace }}",
			input:   RenderInput{ComponentName: "gpu-operator", Namespace: "gpu-operator", Values: map[string]any{"enabled": true}},
			wantSub: "namespace: gpu-operator",
		},
		{
			name:    "invalid template syntax",
			content: "{{ .Invalid {{ }}",
			input:   RenderInput{ComponentName: "test"},
			wantErr: true,
		},
		{
			name:    "chart data rendered",
			content: "chart: {{ .Chart.Name }}-{{ .Chart.Version }}",
			input:   RenderInput{ComponentName: "gpu-operator", ChartName: "gpu-operator", ChartVersion: "25.3.3"},
			wantSub: "chart: gpu-operator-25.3.3",
		},
		{
			name:    "nil values map",
			content: "svc: {{ .Release.Service }}",
			input:   RenderInput{ComponentName: "test-comp"},
			wantSub: "svc: Helm",
		},
		{
			name:    "replace and trunc in chart label",
			content: `helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}`,
			input:   RenderInput{ComponentName: "test", ChartName: "gpu-operator-pre", ChartVersion: "0.1.0+09d01b0b4d7d"},
			wantSub: "helm.sh/chart: gpu-operator-pre-0.1.0_09d01b0b4d7d",
		},
		{
			name:    "toYaml function",
			content: "config: {{ toYaml .Values.mycomp }}",
			input:   RenderInput{ComponentName: "mycomp", Values: map[string]any{"key": "value"}},
			wantSub: "key: value",
		},
		{
			name:    "default function",
			content: `ns: {{ default "fallback" .Release.Namespace }}`,
			input:   RenderInput{ComponentName: "test", Namespace: ""},
			wantSub: "ns: fallback",
		},
		{
			name: "renders deployment from template",
			content: `apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ index .Values "my-app" "name" }}
  namespace: {{ .Release.Namespace }}
`,
			input: RenderInput{
				ComponentName: "my-app",
				Namespace:     "test-ns",
				ChartName:     "my-chart",
				ChartVersion:  "1.0.0",
				Values:        map[string]any{"name": "controller"},
			},
			wantSub: "name: controller",
		},
		{
			name: "conditional template evaluates to empty",
			content: `{{- $app := index .Values "my-app" }}
{{- if $app.enabled }}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: conditional-deploy
{{- end }}
`,
			input: RenderInput{
				ComponentName: "my-app",
				Namespace:     "test-ns",
				Values:        map[string]any{"enabled": false},
			},
			wantSub: "", // output should be empty/whitespace
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := Render([]byte(tt.content), tt.input)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && tt.wantSub != "" {
				if !strings.Contains(string(result), tt.wantSub) {
					t.Errorf("output %q does not contain %q", string(result), tt.wantSub)
				}
			}
		})
	}
}

// TestRenderSprigDefault checks that default keeps an explicit false, zero or
// empty collection unless RenderInput.SprigDefault is set, and then returns
// the fallback for exactly the values Sprig's default treats as empty.
func TestRenderSprigDefault(t *testing.T) {
	var nilMap map[string]any
	var nilPointer *int
	one := 1
	tests := []struct {
		name      string
		value     any
		absent    bool
		want      string
		wantSprig string
		// opaque marks a value that cannot be printed, or prints as an
		// address, and is reported as set or <nil>.
		opaque bool
	}{
		{name: "absent", absent: true, want: "fallback", wantSprig: "fallback"},
		{name: "nil", value: nil, want: "fallback", wantSprig: "fallback"},
		{name: "empty string", value: "", want: "fallback", wantSprig: "fallback"},
		{name: "false", value: false, want: "false", wantSprig: "fallback"},
		{name: "zero int", value: 0, want: "0", wantSprig: "fallback"},
		{name: "zero int8", value: int8(0), want: "0", wantSprig: "fallback"},
		{name: "zero int16", value: int16(0), want: "0", wantSprig: "fallback"},
		{name: "zero int32", value: int32(0), want: "0", wantSprig: "fallback"},
		{name: "zero int64", value: int64(0), want: "0", wantSprig: "fallback"},
		{name: "zero uint", value: uint(0), want: "0", wantSprig: "fallback"},
		{name: "zero uint8", value: uint8(0), want: "0", wantSprig: "fallback"},
		{name: "zero uint16", value: uint16(0), want: "0", wantSprig: "fallback"},
		{name: "zero uint32", value: uint32(0), want: "0", wantSprig: "fallback"},
		{name: "zero uint64", value: uint64(0), want: "0", wantSprig: "fallback"},
		{name: "zero uintptr", value: uintptr(0), want: "0", wantSprig: "fallback"},
		{name: "zero float32", value: float32(0), want: "0", wantSprig: "fallback"},
		{name: "zero float64", value: 0.0, want: "0", wantSprig: "fallback"},
		{name: "zero complex64", value: complex64(0), want: "(0+0i)", wantSprig: "fallback"},
		{name: "zero complex128", value: complex(0, 0), want: "(0+0i)", wantSprig: "fallback"},
		{name: "empty list", value: []any{}, want: "[]", wantSprig: "fallback"},
		{name: "nil list", value: []any(nil), want: "[]", wantSprig: "fallback"},
		{name: "empty array", value: [0]int{}, want: "[]", wantSprig: "fallback"},
		{name: "empty map", value: map[string]any{}, want: "map[]", wantSprig: "fallback"},
		{name: "nil map", value: nilMap, want: "map[]", wantSprig: "fallback"},
		{name: "nil pointer", value: nilPointer, opaque: true, want: "<nil>", wantSprig: "fallback"},
		{name: "nil func", value: (func())(nil), opaque: true, want: "<nil>", wantSprig: "fallback"},
		{name: "nil chan", value: (chan int)(nil), opaque: true, want: "<nil>", wantSprig: "fallback"},

		{name: "string", value: "set", want: "set", wantSprig: "set"},
		{name: "true", value: true, want: "true", wantSprig: "true"},
		{name: "int", value: 2, want: "2", wantSprig: "2"},
		{name: "negative int", value: -1, want: "-1", wantSprig: "-1"},
		{name: "uint", value: uint(2), want: "2", wantSprig: "2"},
		{name: "float", value: 0.5, want: "0.5", wantSprig: "0.5"},
		{name: "not a number", value: math.NaN(), want: "NaN", wantSprig: "NaN"},
		{name: "list", value: []any{"a"}, want: "[a]", wantSprig: "[a]"},
		{name: "array", value: [1]int{0}, want: "[0]", wantSprig: "[0]"},
		{name: "map", value: map[string]any{"a": "b"}, want: "map[a:b]", wantSprig: "map[a:b]"},
		{name: "struct", value: struct{}{}, want: "{}", wantSprig: "{}"},
		{name: "pointer", value: &one, opaque: true, want: "set", wantSprig: "set"},
		{name: "chan", value: make(chan int), opaque: true, want: "set", wantSprig: "set"},
	}
	const (
		printed = `{{ default "fallback" (index .Values "app").value }}`
		opaque  = `{{ $d := default "fallback" (index .Values "app").value }}` +
			`{{ if eq (printf "%T" $d) "string" }}{{ $d }}{{ else if $d }}set{{ else }}<nil>{{ end }}`
	)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values := map[string]any{}
			if !tt.absent {
				values["value"] = tt.value
			}
			content := printed
			if tt.opaque {
				content = opaque
			}
			for _, mode := range []struct {
				sprig bool
				want  string
			}{{false, tt.want}, {true, tt.wantSprig}} {
				got, err := Render([]byte(content), RenderInput{ComponentName: "app", Values: values, SprigDefault: mode.sprig})
				if err != nil {
					t.Fatalf("Render(SprigDefault=%v) error = %v", mode.sprig, err)
				}
				if string(got) != mode.want {
					t.Errorf("Render(SprigDefault=%v) = %q, want %q", mode.sprig, got, mode.want)
				}
			}
		})
	}
}

// TestRenderSprigDefaultArguments checks that, under SprigDefault, default
// takes a lone fallback and ignores values after the first, as Sprig's does,
// and that without it default takes exactly two arguments.
func TestRenderSprigDefaultArguments(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{"no value", `{{ default "fallback" }}`, "fallback"},
		{"second value ignored after an empty first", `{{ default "fallback" 0 7 }}`, "fallback"},
		{"second value ignored after a set first", `{{ default "fallback" 3 0 }}`, "3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Render([]byte(tt.content), RenderInput{ComponentName: "app", SprigDefault: true})
			if err != nil {
				t.Fatalf("Render(SprigDefault=true) error = %v", err)
			}
			if string(got) != tt.want {
				t.Errorf("Render(SprigDefault=true) = %q, want %q", got, tt.want)
			}
			_, err = Render([]byte(tt.content), RenderInput{ComponentName: "app"})
			if err == nil || !strings.Contains(err.Error(), "wrong number of args for default") {
				t.Errorf("Render(SprigDefault=false) error = %v, want a wrong-number-of-args error", err)
			}
		})
	}
}

// TestRenderHelmFunctions checks that SprigNindent and HelmToYaml each make a
// function render as Helm's does.
func TestRenderHelmFunctions(t *testing.T) {
	const nindent, toYaml = `{{ nindent 2 (index .Values "app").value }}`, `{{ toYaml (index .Values "app").value }}`
	long := strings.Repeat("a", 44) + " " + strings.Repeat("b", 70) + " c"
	tests := []struct {
		name     string
		content  string
		helm     RenderInput
		value    any
		want     string
		wantHelm string
	}{
		{"nindent of an empty line and trailing newline", nindent, RenderInput{SprigNindent: true},
			"a\n\nb\n", "\n  a\n\n  b\n", "\n  a\n  \n  b\n  "},
		{"toYaml of a list under a key", toYaml, RenderInput{HelmToYaml: true},
			map[string]any{"a": []any{"x"}}, "a:\n  - x", "a:\n- x"},
		{"toYaml of a long string", toYaml, RenderInput{HelmToYaml: true},
			long, long, strings.Repeat("a", 44) + " " + strings.Repeat("b", 70) + "\n  c"},
		{"toYaml of a float that is a whole number of a million or more", toYaml, RenderInput{HelmToYaml: true},
			1e6, "1e+06", "1000000"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, mode := range []struct {
				input RenderInput
				want  string
			}{{RenderInput{}, tt.want}, {tt.helm, tt.wantHelm}} {
				mode.input.ComponentName, mode.input.Values = "app", map[string]any{"value": tt.value}
				got, err := Render([]byte(tt.content), mode.input)
				if err != nil {
					t.Fatalf("Render(%+v) error = %v", mode.input, err)
				}
				if string(got) != mode.want {
					t.Errorf("Render(%+v) = %q, want %q", mode.input, got, mode.want)
				}
			}
		})
	}
}

func TestHelmFuncMapFunctions(t *testing.T) {
	funcs := helmFuncMap(RenderInput{})

	t.Run("toYaml", func(t *testing.T) {
		fn := funcs["toYaml"].(func(any) string)

		got := fn(map[string]string{"key": "value"})
		if !strings.Contains(got, "key: value") {
			t.Errorf("toYaml(map) = %q, want to contain 'key: value'", got)
		}
	})

	t.Run("nindent", func(t *testing.T) {
		fn := funcs["nindent"].(func(int, string) string)

		got := fn(4, "line1\nline2")
		if !strings.Contains(got, "    line1") {
			t.Errorf("nindent(4, ...) = %q, want to contain '    line1'", got)
		}
	})

	t.Run("toString", func(t *testing.T) {
		fn := funcs["toString"].(func(any) string)

		if got := fn(42); got != "42" {
			t.Errorf("toString(42) = %q, want %q", got, "42")
		}
		if got := fn(true); got != "true" {
			t.Errorf("toString(true) = %q, want %q", got, "true")
		}
	})

	t.Run("default", func(t *testing.T) {
		fn := funcs["default"].(func(any, any) any)

		if got := fn("fallback", nil); got != "fallback" {
			t.Errorf("default('fallback', nil) = %v, want 'fallback'", got)
		}
		if got := fn("fallback", ""); got != "fallback" {
			t.Errorf("default('fallback', '') = %v, want 'fallback'", got)
		}
		if got := fn("fallback", "actual"); got != "actual" {
			t.Errorf("default('fallback', 'actual') = %v, want 'actual'", got)
		}
	})

	t.Run("replace", func(t *testing.T) {
		fn := funcs["replace"].(func(string, string, string) string)

		if got := fn("+", "_", "1.0.0+build"); got != "1.0.0_build" {
			t.Errorf("replace('+', '_', '1.0.0+build') = %q, want %q", got, "1.0.0_build")
		}
		if got := fn("a", "b", "aaa"); got != "bbb" {
			t.Errorf("replace('a', 'b', 'aaa') = %q, want %q", got, "bbb")
		}
		if got := fn("x", "y", "no match"); got != "no match" {
			t.Errorf("replace('x', 'y', 'no match') = %q, want %q", got, "no match")
		}
	})

	t.Run("quote", func(t *testing.T) {
		fn := funcs["quote"].(func(...any) string)

		tests := []struct {
			name string
			in   []any
			want string
		}{
			{"single string", []any{"hello"}, `"hello"`},
			{"multiple values", []any{"a", "b"}, `"a" "b"`},
			{"integer", []any{42}, `"42"`},
			{"nil skipped", []any{"a", nil, "b"}, `"a" "b"`},
			{"empty input", []any{}, ""},
			{"bool", []any{true}, `"true"`},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				if got := fn(tt.in...); got != tt.want {
					t.Errorf("quote(%v) = %q, want %q", tt.in, got, tt.want)
				}
			})
		}
	})

	t.Run("trunc", func(t *testing.T) {
		fn := funcs["trunc"].(func(int, string) string)

		if got := fn(5, "hello world"); got != "hello" {
			t.Errorf("trunc(5, 'hello world') = %q, want %q", got, "hello")
		}
		if got := fn(63, "short"); got != "short" {
			t.Errorf("trunc(63, 'short') = %q, want %q", got, "short")
		}
		if got := fn(0, "test"); got != "" {
			t.Errorf("trunc(0, 'test') = %q, want %q", got, "")
		}
		// Sprig semantics: negative c returns last |c| chars.
		if got := fn(-1, "test"); got != "t" {
			t.Errorf("trunc(-1, 'test') = %q, want %q", got, "t")
		}
		if got := fn(-5, "hello world"); got != "world" {
			t.Errorf("trunc(-5, 'hello world') = %q, want %q", got, "world")
		}
		if got := fn(-20, "short"); got != "short" {
			t.Errorf("trunc(-20, 'short') = %q, want %q", got, "short")
		}
	})
}

func TestRenderFail(t *testing.T) {
	tests := []struct {
		name     string
		content  string
		wantCode errors.ErrorCode
		wantSub  string
		wantFail bool
	}{
		{
			name:     "fail reports an invalid request",
			content:  `{{ if not .Values.app.limit }}{{ fail "app.limit is required" }}{{ end }}`,
			wantCode: errors.ErrCodeInvalidRequest,
			wantSub:  "app.limit is required",
			wantFail: true,
		},
		{
			name:     "other execution errors stay internal",
			content:  `{{ template "missing" }}`,
			wantCode: errors.ErrCodeInternal,
		},
		{
			name:     "a template that does not parse is not a fail",
			content:  `{{ required "app.limit" .Values.app.limit }}`,
			wantCode: errors.ErrCodeInvalidRequest,
			wantSub:  "failed to parse manifest template",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Render([]byte(tt.content), RenderInput{ComponentName: "app", Values: map[string]any{}})
			if err == nil {
				t.Fatal("expected an error")
			}
			errorstest.WantReportedCode(t, err, tt.wantCode)
			if !strings.Contains(err.Error(), tt.wantSub) {
				t.Errorf("error %q does not contain %q", err.Error(), tt.wantSub)
			}
			if got := IsFail(err); got != tt.wantFail {
				t.Errorf("IsFail() = %v, want %v", got, tt.wantFail)
			}
			if wrapped := errors.Wrap(errors.ErrCodeInvalidRequest, "render", err); IsFail(wrapped) != tt.wantFail {
				t.Errorf("IsFail() of the wrapped error = %v, want %v", !tt.wantFail, tt.wantFail)
			}
		})
	}
	if IsFail(nil) {
		t.Error("IsFail(nil) = true, want false")
	}
}

func TestRenderHelmMissingKey(t *testing.T) {
	const tmpl = `{{ default "fallback" .Values.c.missing.image }}`
	tests := []struct {
		name     string
		helm     bool
		want     string
		wantCode errors.ErrorCode
	}{
		{name: "missing key reads as no value", want: "fallback"},
		{name: "field of a missing key fails, as in Helm", helm: true, wantCode: errors.ErrCodeInternal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := RenderInput{ComponentName: "c", Values: map[string]any{}, HelmMissingKey: tt.helm}
			got, err := Render([]byte(tmpl), input)
			chart, chartErr := RenderChart(map[string][]byte{"c/templates/a.yaml": []byte(tmpl)}, input)
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				errorstest.WantReportedCode(t, chartErr, tt.wantCode)
				return
			}
			if err != nil || chartErr != nil {
				t.Fatalf("Render() error = %v, RenderChart() error = %v", err, chartErr)
			}
			if string(got) != tt.want || string(chart["c/templates/a.yaml"]) != tt.want {
				t.Errorf("Render() = %q, RenderChart() = %q, want %q", got, chart["c/templates/a.yaml"], tt.want)
			}
		})
	}
}

func TestRenderChart(t *testing.T) {
	const define = `{{- define "x.cm" }}kind: ConfigMap
namespace: {{ .Release.Namespace }}{{ end }}`
	input := RenderInput{ComponentName: "c", Namespace: "ns", Values: map[string]any{"on": true}}
	tests := []struct {
		name     string
		files    map[string]string
		want     map[string]string
		wantCode errors.ErrorCode
	}{
		{
			name: "include and template reach another file's define",
			files: map[string]string{
				"t/_helpers.tpl": define,
				"t/a.yaml":       `{{ include "x.cm" . }}`,
				"t/b.yaml":       `{{ template "x.cm" . }}`,
			},
			want: map[string]string{
				"t/a.yaml": "kind: ConfigMap\nnamespace: ns",
				"t/b.yaml": "kind: ConfigMap\nnamespace: ns",
			},
		},
		{
			name: "values steer a branch; partials and notes are not output",
			files: map[string]string{
				"t/_helpers.tpl": define,
				"t/NOTES.txt":    `{{ fail "notes are not rendered" }}`,
				"t/on.yaml":      `{{ if .Values.c.on }}{{ include "x.cm" . }}{{ end }}`,
				"t/off.yaml":     `{{ if not .Values.c.on }}{{ include "x.cm" . }}{{ end }}`,
			},
			want: map[string]string{
				"t/on.yaml":  "kind: ConfigMap\nnamespace: ns",
				"t/off.yaml": "",
			},
		},
		{
			name: "notes join the template set but are not output",
			files: map[string]string{
				"t/NOTES.txt": define,
				"t/a.yaml":    `{{ include "x.cm" . }}`,
			},
			want: map[string]string{"t/a.yaml": "kind: ConfigMap\nnamespace: ns"},
		},
		{
			name: "a repeated define resolves in Helm's parse order",
			files: map[string]string{
				"t/_a.tpl":      `{{ define "x.v" }}a{{ end }}`,
				"t/_b.tpl":      `{{ define "x.v" }}b{{ end }}`,
				"t/deep/_c.tpl": `{{ define "x.w" }}deep{{ end }}`,
				"t/_d.tpl":      `{{ define "x.w" }}shallow{{ end }}`,
				"t/v.yaml":      `{{ include "x.v" . }} {{ include "x.w" . }}`,
			},
			want: map[string]string{"t/v.yaml": "a shallow"},
		},
		{
			name:     "an include cycle fails",
			files:    map[string]string{"t/_loop.tpl": `{{ define "x.loop" }}{{ include "x.loop" . }}{{ end }}`, "t/a.yaml": `{{ include "x.loop" . }}`},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "missing define fails",
			files:    map[string]string{"t/a.yaml": `{{ include "x.missing" . }}`},
			wantCode: errors.ErrCodeInternal,
		},
		{
			name:     "function Render lacks fails to parse",
			files:    map[string]string{"t/a.yaml": `{{ required "x" .Values }}`},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "fail is reported as invalid request",
			files:    map[string]string{"t/a.yaml": `{{ fail "no" }}`},
			wantCode: errors.ErrCodeInvalidRequest,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := make(map[string][]byte, len(tt.files))
			for name, content := range tt.files {
				files[name] = []byte(content)
			}
			got, err := RenderChart(files, input)
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				return
			}
			if err != nil {
				t.Fatalf("RenderChart: %v", err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("rendered %d files, want %d: %v", len(got), len(tt.want), got)
			}
			for name, want := range tt.want {
				if string(got[name]) != want {
					t.Errorf("%s = %q, want %q", name, got[name], want)
				}
			}
		})
	}
}

func TestRenderChartRejectsOversizedFile(t *testing.T) {
	big := []byte(strings.Repeat("a", int(defaults.MaxSpecFileBytes)+1))
	_, err := RenderChart(map[string][]byte{"t/a.yaml": big}, RenderInput{})
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
}

// buildDoublingTemplates builds a chain of helper definitions a0..aN where a0
// renders leaf and each aK invokes a(K-1) twice using op ("template" or
// "include").
func buildDoublingTemplates(depth int, op, leaf string) string {
	var b strings.Builder
	b.WriteString(`{{- define "a0" }}`)
	b.WriteString(leaf)
	b.WriteString(`{{ end -}}`)
	for i := 1; i <= depth; i++ {
		cur := strconv.Itoa(i)
		prev := strconv.Itoa(i - 1)
		b.WriteString(`{{- define "a` + cur + `" }}{{ ` + op + ` "a` + prev + `" . }}{{ ` + op + ` "a` + prev + `" . }}{{ end -}}`)
	}
	return b.String()
}

func assertBudgetError(t *testing.T, err error, wantSub string) {
	t.Helper()
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, wantSub)
	if err == nil {
		return
	}
	if IsFail(err) {
		t.Errorf("IsFail(over-budget err) = true, want false: %v", err)
	}
	if strings.Contains(err.Error(), budgetEnterFunc) || strings.Contains(err.Error(), budgetLeaveFunc) {
		t.Errorf("error %q leaks internal budget hook name", err.Error())
	}
}

func TestRenderBudget(t *testing.T) {
	chunk1K := strings.Repeat("x", 1024)

	t.Run("output exact limit succeeds", func(t *testing.T) {
		// 2^10 * 1024 = 1 MiB exact (2047 template calls, under call budget).
		tmpl := buildDoublingTemplates(10, "template", chunk1K) + `{{ template "a10" . }}`
		got, err := Render([]byte(tmpl), RenderInput{})
		if err != nil {
			t.Fatalf("Render at exact MaxSpecFileBytes error = %v", err)
		}
		if int64(len(got)) != defaults.MaxSpecFileBytes {
			t.Errorf("len(output) = %d, want %d", len(got), defaults.MaxSpecFileBytes)
		}
	})

	t.Run("output exceeding limit fails", func(t *testing.T) {
		tmpl := buildDoublingTemplates(10, "template", chunk1K) + `{{ template "a10" . }}x`
		_, err := Render([]byte(tmpl), RenderInput{})
		assertBudgetError(t, err, "rendered manifest output exceeds limit")
	})

	t.Run("depth-30 output bomb stops before OOM", func(t *testing.T) {
		tmpl := buildDoublingTemplates(30, "template", chunk1K) + `{{ template "a30" . }}`
		_, err := Render([]byte(tmpl), RenderInput{})
		assertBudgetError(t, err, "rendered manifest output exceeds limit")
	})

	t.Run("call budget exact boundary succeeds and +1 fails", func(t *testing.T) {
		tmpl := `{{- define "leaf" }}{{ end }}{{ range .Values.app.items }}{{ template "leaf" . }}{{ end -}}`
		if _, err := Render([]byte(tmpl), RenderInput{
			ComponentName: "app",
			Values:        map[string]any{"items": make([]int, defaults.MaxManifestRenderCalls)},
		}); err != nil {
			t.Fatalf("Render at exact MaxManifestRenderCalls error = %v", err)
		}
		_, err := Render([]byte(tmpl), RenderInput{
			ComponentName: "app",
			Values:        map[string]any{"items": make([]int, defaults.MaxManifestRenderCalls+1)},
		})
		assertBudgetError(t, err, "template and include calls")
	})

	t.Run("depth-30 zero-output template fan-out exceeds call budget", func(t *testing.T) {
		tmpl := buildDoublingTemplates(30, "template", "") + `{{ template "a30" . }}`
		_, err := Render([]byte(tmpl), RenderInput{})
		assertBudgetError(t, err, "template and include calls")
	})

	t.Run("depth exact boundary succeeds and +1 fails", func(t *testing.T) {
		tmpl := `{{- define "r" }}{{ if . }}{{ template "r" (slice . 1) }}{{ end }}{{ end -}}` +
			`{{- template "r" .Values.app.steps -}}`
		// Outer template call is depth 1; MaxManifestRenderDepth-1 recursive calls reach exact limit.
		if _, err := Render([]byte(tmpl), RenderInput{
			ComponentName: "app",
			Values:        map[string]any{"steps": make([]int, defaults.MaxManifestRenderDepth-1)},
		}); err != nil {
			t.Fatalf("Render at exact MaxManifestRenderDepth error = %v", err)
		}
		_, err := Render([]byte(tmpl), RenderInput{
			ComponentName: "app",
			Values:        map[string]any{"steps": make([]int, defaults.MaxManifestRenderDepth)},
		})
		assertBudgetError(t, err, "nesting depth limit")
	})

	t.Run("unbounded template self-recursion stops at depth budget", func(t *testing.T) {
		tmpl := `{{- define "loop" }}{{ template "loop" . }}{{ end }}{{ template "loop" . }}`
		_, err := Render([]byte(tmpl), RenderInput{})
		assertBudgetError(t, err, "nesting depth limit")
	})

	t.Run("nested control branches instrument template calls", func(t *testing.T) {
		// Exercises else-if, with, and range-else branches.
		tmpl := buildDoublingTemplates(20, "template", "") +
			`{{- if false }}{{ else if true }}{{ with .Values.app }}{{ range .empty }}{{ else }}{{ template "a20" . }}{{ end }}{{ end }}{{ end -}}`
		_, err := Render([]byte(tmpl), RenderInput{
			ComponentName: "app",
			Values:        map[string]any{"empty": []int{}},
		})
		assertBudgetError(t, err, "template and include calls")
	})

	t.Run("template pipeline variable declaration persists", func(t *testing.T) {
		tmpl := `{{- define "noop" }}{{ end -}}` +
			`{{- template "noop" $v := .Values.app.name -}}` +
			`{{- $v -}}`
		got, err := Render([]byte(tmpl), RenderInput{
			ComponentName: "app",
			Values:        map[string]any{"name": "persisted"},
		})
		if err != nil {
			t.Fatalf("Render() error = %v", err)
		}
		if string(got) != "persisted" {
			t.Errorf("Render() = %q, want %q", got, "persisted")
		}
	})

	t.Run("block action counts toward call budget", func(t *testing.T) {
		tmpl := buildDoublingTemplates(20, "template", "") + `{{ block "entry" . }}{{ template "a20" . }}{{ end }}`
		_, err := Render([]byte(tmpl), RenderInput{})
		assertBudgetError(t, err, "template and include calls")
	})

	t.Run("internal budget hook names cannot be called by user templates", func(t *testing.T) {
		for _, fn := range []string{budgetEnterFunc, budgetLeaveFunc} {
			_, err := Render([]byte("{{ "+fn+" }}"), RenderInput{})
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "failed to parse manifest template")
		}
	})
}

func TestRenderChartBudget(t *testing.T) {
	chunk1K := strings.Repeat("x", 1024)

	t.Run("multi-file chart above single-file limit but within chart limit succeeds", func(t *testing.T) {
		// Mirrors real multi-CRD charts (e.g. kubeflow-training-operator ~1.2 MiB across 6 files).
		chunk600K := strings.Repeat("a", 600*1024)
		files := map[string][]byte{
			"c/templates/a.yaml": []byte(chunk600K),
			"c/templates/b.yaml": []byte(chunk600K),
		}
		got, err := RenderChart(files, RenderInput{})
		if err != nil {
			t.Fatalf("RenderChart() error = %v", err)
		}
		if len(got["c/templates/a.yaml"]) != len(chunk600K) || len(got["c/templates/b.yaml"]) != len(chunk600K) {
			t.Errorf("unexpected rendered lengths: a=%d, b=%d", len(got["c/templates/a.yaml"]), len(got["c/templates/b.yaml"]))
		}
	})

	t.Run("single file output exceeding per-manifest limit fails", func(t *testing.T) {
		chunk512K := strings.Repeat("x", 512*1024)
		files := map[string][]byte{
			"c/templates/_helpers.tpl": []byte(`{{- define "half" }}` + chunk512K + `{{ end -}}`),
			"c/templates/a.yaml":       []byte(`{{ include "half" . }}{{ include "half" . }}x`),
		}
		_, err := RenderChart(files, RenderInput{})
		assertBudgetError(t, err, "rendered manifest output exceeds limit")
	})

	t.Run("depth-30 include output bomb stops before OOM", func(t *testing.T) {
		files := map[string][]byte{
			"c/templates/_helpers.tpl": []byte(buildDoublingTemplates(30, "include", chunk1K)),
			"c/templates/a.yaml":       []byte(`{{ include "a30" . }}`),
		}
		_, err := RenderChart(files, RenderInput{})
		assertBudgetError(t, err, "output exceeds limit")
	})

	t.Run("discarded include outputs exceed chart total byte limit", func(t *testing.T) {
		chunk100K := strings.Repeat("z", 100*1024)
		// 180 calls * 100 KiB = 18 MiB (> MaxManifestChartRenderBytes = 16 MiB), 0 bytes final output.
		files := map[string][]byte{
			"c/templates/_helpers.tpl": []byte(`{{- define "big" }}` + chunk100K + `{{ end -}}`),
			"c/templates/a.yaml":       []byte(`{{- range .Values.app.items }}{{ $_ := include "big" $ }}{{ end -}}`),
		}
		_, err := RenderChart(files, RenderInput{
			ComponentName: "app",
			Values:        map[string]any{"items": make([]int, 180)},
		})
		assertBudgetError(t, err, "rendered chart output exceeds limit")
	})

	t.Run("many deployed files exceed chart total byte limit", func(t *testing.T) {
		chunk900K := strings.Repeat("y", 900*1024)
		// 20 files * 900 KiB = 18 MiB (> MaxManifestChartRenderBytes = 16 MiB).
		files := make(map[string][]byte, 20)
		for i := range 20 {
			files["c/templates/f"+strconv.Itoa(i)+".yaml"] = []byte(chunk900K)
		}
		_, err := RenderChart(files, RenderInput{})
		assertBudgetError(t, err, "rendered chart output exceeds limit")
	})

	t.Run("depth-30 zero-output include fan-out exceeds call budget", func(t *testing.T) {
		files := map[string][]byte{
			"c/templates/_helpers.tpl": []byte(buildDoublingTemplates(30, "include", "")),
			"c/templates/a.yaml":       []byte(`{{ include "a30" . }}`),
		}
		_, err := RenderChart(files, RenderInput{})
		assertBudgetError(t, err, "template and include calls")
	})

	t.Run("call budget spans across multiple deployed files", func(t *testing.T) {
		halfPlus := defaults.MaxManifestRenderCalls/2 + 1
		files := map[string][]byte{
			"c/templates/_helpers.tpl": []byte(`{{- define "leaf" }}{{ end -}}`),
			"c/templates/a.yaml":       []byte(`{{- range .Values.app.items }}{{ include "leaf" $ }}{{ end -}}`),
			"c/templates/b.yaml":       []byte(`{{- range .Values.app.items }}{{ template "leaf" $ }}{{ end -}}`),
		}
		_, err := RenderChart(files, RenderInput{
			ComponentName: "app",
			Values:        map[string]any{"items": make([]int, halfPlus)},
		})
		assertBudgetError(t, err, "template and include calls")
	})

	t.Run("unbounded cross-include template recursion stops before stack overflow", func(t *testing.T) {
		// Each cycle recurses 200 template frames before self-including. Because
		// include resets text/template's per-execution depth guard, this would
		// overflow the stack before a per-name include bound of 1000 stopped it.
		var helpers strings.Builder
		helpers.WriteString(`{{- define "hop0" }}{{ include "hop199" . }}{{ end -}}`)
		for i := 1; i < 200; i++ {
			cur := strconv.Itoa(i)
			prev := strconv.Itoa(i - 1)
			helpers.WriteString(`{{- define "hop` + cur + `" }}{{ template "hop` + prev + `" . }}{{ end -}}`)
		}
		files := map[string][]byte{
			"c/templates/_helpers.tpl": []byte(helpers.String()),
			"c/templates/a.yaml":       []byte(`{{ include "hop199" . }}`),
		}
		_, err := RenderChart(files, RenderInput{})
		assertBudgetError(t, err, "nesting depth limit")
	})

	t.Run("internal budget hook names cannot be called by chart templates", func(t *testing.T) {
		for _, fn := range []string{budgetEnterFunc, budgetLeaveFunc} {
			_, err := RenderChart(map[string][]byte{"c/templates/a.yaml": []byte("{{ " + fn + " }}")}, RenderInput{})
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "failed to parse manifest template")
		}
	})
}

func TestHelmUndeployedFiles(t *testing.T) {
	tests := []struct {
		name    string
		partial bool
		notes   bool
	}{
		{"nic-cluster-policy.yaml", false, false},
		{"components/network-operator/manifests/nic-cluster-policy-aks.yaml", false, false},
		{"_helpers.tpl", true, false},
		{"components/x/manifests/_nic-cluster-policy.yaml", true, false},
		{"components/x/_dir/nic-cluster-policy.yaml", false, false},
		{"components/x/manifests/NOTES.txt", false, true},
		{"components/x/manifests/custom-NOTES.txt", false, true},
		{"components/x/manifests/notes.txt", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsHelmPartial(tt.name); got != tt.partial {
				t.Errorf("IsHelmPartial(%q) = %v, want %v", tt.name, got, tt.partial)
			}
			if got := IsHelmNotes(tt.name); got != tt.notes {
				t.Errorf("IsHelmNotes(%q) = %v, want %v", tt.name, got, tt.notes)
			}
		})
	}
}
