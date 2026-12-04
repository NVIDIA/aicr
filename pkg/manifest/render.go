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

// Package manifest provides Helm-compatible template rendering for manifest files.
// Both the bundler and validator use this package to render Go-templated manifests
// that use .Values, .Release, .Chart, and Helm functions (toYaml, nindent, etc.).
package manifest

import (
	stderrors "errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"text/template"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/serializer"
)

// RenderInput provides the data needed to render a manifest template.
type RenderInput struct {
	// ComponentName is the component identifier, used as the Values map key.
	ComponentName string
	// Namespace is the release namespace (.Release.Namespace).
	Namespace string
	// ChartName is the chart name (.Chart.Name).
	ChartName string
	// ChartVersion is the normalized chart version without 'v' prefix (.Chart.Version).
	ChartVersion string
	// Values is the component values map, accessible as .Values[ComponentName].
	Values map[string]any
	// SprigDefault makes the default function return its fallback for false,
	// zero, and an empty list or map, as Helm's does. A caller that predicts
	// what Helm will render sets it; one whose output is the manifest does
	// not, so that an explicit false or zero is kept.
	SprigDefault bool
}

// templateData provides Helm-compatible template data for rendering manifests.
type templateData struct {
	Values  map[string]any
	Release releaseData
	Chart   chartData
}

type releaseData struct {
	Namespace string
	Service   string
}

type chartData struct {
	Name    string
	Version string
}

// Render renders manifest content as a Go template with Helm-compatible data
// and functions. Templates can use .Values, .Release, .Chart, and functions
// like toYaml, nindent, toString, default, and fail. A template that calls
// fail returns ErrCodeInvalidRequest, which IsFail tells apart from a template
// that does not parse. Bounded to MaxSpecFileBytes as a defense-in-depth
// check; callers reading from disk/network should already enforce the same
// limit at the source.
func Render(content []byte, input RenderInput) ([]byte, error) {
	if int64(len(content)) > defaults.MaxSpecFileBytes {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("manifest content exceeds limit of %d bytes", defaults.MaxSpecFileBytes))
	}

	funcs := helmFuncMap()
	if input.SprigDefault {
		funcs["default"] = sprigDefault
	}
	tmpl, err := template.New("manifest").Funcs(funcs).Parse(string(content))
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "failed to parse manifest template", err)
	}

	data := templateData{
		Values: map[string]any{input.ComponentName: input.Values},
		Release: releaseData{
			Namespace: input.Namespace,
			Service:   "Helm",
		},
		Chart: chartData{
			Name:    input.ChartName,
			Version: input.ChartVersion,
		},
	}

	var buf strings.Builder
	if err := tmpl.Execute(&buf, data); err != nil {
		code := errors.ErrCodeInternal
		if stderrors.Is(err, errors.New(errors.ErrCodeInvalidRequest, "")) {
			code = errors.ErrCodeInvalidRequest
		}
		return nil, errors.Wrap(code, "failed to execute manifest template", err)
	}
	return []byte(buf.String()), nil
}

// failError is what a template's call to fail returns.
type failError struct {
	err *errors.StructuredError
}

func (e *failError) Error() string { return e.err.Error() }

func (e *failError) Unwrap() error { return e.err }

// IsFail reports whether err comes from a template's own call to fail, as
// opposed to a template Render could not parse or execute, which may use a
// Helm feature Render does not provide.
func IsFail(err error) bool {
	_, ok := stderrors.AsType[*failError](err)
	return ok
}

// sprigDefault returns def when no value is given or the value is empty by
// the rule of Sprig's default, which Helm uses: nil, false, zero, or an empty
// string, list or map.
func sprigDefault(def any, given ...any) any {
	if len(given) == 0 || sprigEmpty(given[0]) {
		return def
	}
	return given[0]
}

// sprigEmpty mirrors Sprig's empty.
func sprigEmpty(v any) bool {
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Array, reflect.Slice, reflect.Map, reflect.String:
		return rv.Len() == 0
	case reflect.Bool:
		return !rv.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return rv.Int() == 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return rv.Uint() == 0
	case reflect.Float32, reflect.Float64:
		return rv.Float() == 0
	case reflect.Complex64, reflect.Complex128:
		return rv.Complex() == 0
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Pointer, reflect.UnsafePointer:
		return rv.IsNil()
	case reflect.Struct:
		// Never empty, as in Sprig.
	}
	return false
}

// helmFuncMap returns Helm-compatible template functions for manifest rendering.
func helmFuncMap() template.FuncMap {
	return template.FuncMap{
		"toYaml": func(v any) string {
			out, err := serializer.MarshalYAMLDeterministic(v)
			if err != nil {
				// Surface marshal failures to operators; silently returning
				// "" produces a blank manifest field that is hard to debug.
				slog.Error("toYaml marshal failed in manifest template",
					"error", err)
				return ""
			}
			return strings.TrimSuffix(string(out), "\n")
		},
		"nindent": func(indent int, s string) string {
			pad := strings.Repeat(" ", indent)
			lines := strings.Split(s, "\n")
			for i, line := range lines {
				if line != "" {
					lines[i] = pad + line
				}
			}
			return "\n" + strings.Join(lines, "\n")
		},
		"fail": func(msg string) (string, error) {
			return "", &failError{errors.New(errors.ErrCodeInvalidRequest, msg)}
		},
		"toString": func(v any) string {
			return fmt.Sprintf("%v", v)
		},
		"default": func(def, val any) any {
			if val == nil {
				return def
			}
			if s, ok := val.(string); ok && s == "" {
				return def
			}
			return val
		},
		"replace": func(old, new, src string) string {
			return strings.ReplaceAll(src, old, new)
		},
		"trunc": func(c int, s string) string {
			if c < 0 {
				if -c >= len(s) {
					return s
				}
				return s[len(s)+c:]
			}
			if c >= len(s) {
				return s
			}
			return s[:c]
		},
		"trimSuffix": func(suffix, s string) string {
			return strings.TrimSuffix(s, suffix)
		},
		"quote": func(vals ...any) string {
			out := make([]string, 0, len(vals))
			for _, v := range vals {
				if v != nil {
					out = append(out, fmt.Sprintf("%q", fmt.Sprintf("%v", v)))
				}
			}
			return strings.Join(out, " ")
		},
	}
}
