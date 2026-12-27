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
// ReadObjects reads a rendered manifest into its objects, as Kubernetes clients
// read it, and ContainerImages lists the images their containers run.
// TemplateShape reports a template's structure from its parse tree,
// for checks that compare it with a reviewed one.
package manifest

import (
	stderrors "errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"text/template"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/serializer"
	"github.com/Masterminds/sprig/v3"
	sigsyaml "sigs.k8s.io/yaml"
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
	// SprigNindent makes nindent indent every line, an empty one too, as
	// Helm's does. A caller that predicts what Helm will render sets it.
	SprigNindent bool
	// HelmToYaml makes toYaml marshal as Helm's does, through JSON, which
	// changes list indentation, long-string folding and how a float that is
	// a whole number prints. A caller that predicts what Helm will render
	// sets it.
	HelmToYaml bool
	// HelmMissingKey reads a missing map key as Helm's engine does, with
	// missingkey=zero, so a field read through a missing key fails the render
	// as it fails Helm's.
	HelmMissingKey bool
}

// templateOption returns the text/template option input selects.
func templateOption(input RenderInput) string {
	if input.HelmMissingKey {
		return "missingkey=zero"
	}
	return "missingkey=default"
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
	if input.SprigNindent {
		funcs["nindent"] = sprigNindent
	}
	if input.HelmToYaml {
		funcs["toYaml"] = helmToYaml
	}
	tmpl, err := template.New("manifest").Option(templateOption(input)).Funcs(funcs).Parse(string(content))
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "failed to parse manifest template", err)
	}

	var buf strings.Builder
	if err := tmpl.Execute(&buf, newTemplateData(input)); err != nil {
		return nil, errors.Wrap(executeErrorCode(err), "failed to execute manifest template", err)
	}
	return []byte(buf.String()), nil
}

// maxIncludeDepth bounds how often one template may be included within
// itself, as Helm's engine does (recursionMaxNums), so a cycle of includes
// fails the render as it fails in Helm. It does not bound the stack: each
// include starts a fresh execution, so a chart that recurses through
// template between includes can still exhaust it, as it does in Helm.
const maxIncludeDepth = 1000

// RenderChart renders a chart's manifests together, as Helm's engine renders a
// chart's templates: every file, notes included, joins one template set in
// Helm's parse order, so a template can include or template a define from
// another file and a define repeated across files resolves as in Helm. Only
// the files Helm deploys are executed (see IsHelmPartial and IsHelmNotes);
// the result maps each of them to its output. Functions beyond Render's, such
// as tpl or required, are not provided and fail the render.
func RenderChart(files map[string][]byte, input RenderInput) (map[string][]byte, error) {
	names := make([]string, 0, len(files))
	for name, content := range files {
		if int64(len(content)) > defaults.MaxSpecFileBytes {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("manifest %s exceeds limit of %d bytes", name, defaults.MaxSpecFileBytes))
		}
		names = append(names, name)
	}
	// Helm parses deeper paths first and, at one depth, names in descending
	// order; a later define of a name replaces an earlier one.
	slices.SortFunc(names, func(a, b string) int {
		if da, db := strings.Count(a, "/"), strings.Count(b, "/"); da != db {
			return db - da
		}
		return strings.Compare(b, a)
	})

	funcs := helmFuncMap()
	if input.SprigDefault {
		funcs["default"] = sprigDefault
	}
	if input.SprigNindent {
		funcs["nindent"] = sprigNindent
	}
	if input.HelmToYaml {
		funcs["toYaml"] = helmToYaml
	}
	root := template.New("").Option(templateOption(input))
	included := make(map[string]int)
	funcs["include"] = func(name string, data any) (string, error) {
		if included[name] > maxIncludeDepth {
			return "", errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("template %s includes itself more than %d deep", name, maxIncludeDepth))
		}
		included[name]++
		defer func() { included[name]-- }()
		var buf strings.Builder
		if err := root.ExecuteTemplate(&buf, name, data); err != nil {
			return "", err
		}
		return buf.String(), nil
	}
	root.Funcs(funcs)
	for _, name := range names {
		if _, err := root.New(name).Parse(string(files[name])); err != nil {
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("failed to parse manifest template %s", name), err)
		}
	}

	data := newTemplateData(input)
	rendered := make(map[string][]byte, len(names))
	for _, name := range names {
		if IsHelmPartial(name) || IsHelmNotes(name) {
			continue
		}
		var buf strings.Builder
		if err := root.ExecuteTemplate(&buf, name, data); err != nil {
			return nil, errors.Wrap(executeErrorCode(err),
				fmt.Sprintf("failed to execute manifest template %s", name), err)
		}
		rendered[name] = []byte(buf.String())
	}
	return rendered, nil
}

// IsHelmPartial reports whether Helm treats the file as a partial (a base name
// starting with "_"), which it renders but never deploys. With IsHelmNotes it
// is the rule pkg/validator/v1 applies (#4254); change both together.
func IsHelmPartial(name string) bool {
	return strings.HasPrefix(name[strings.LastIndex(name, "/")+1:], "_")
}

// IsHelmNotes reports whether Helm treats the file as notes (a name ending in
// NOTES.txt), which it never deploys.
func IsHelmNotes(name string) bool {
	return strings.HasSuffix(name, "NOTES.txt")
}

func newTemplateData(input RenderInput) templateData {
	return templateData{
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
}

func executeErrorCode(err error) errors.ErrorCode {
	if stderrors.Is(err, errors.New(errors.ErrCodeInvalidRequest, "")) {
		return errors.ErrCodeInvalidRequest
	}
	return errors.ErrCodeInternal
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

// sprigNindent is Sprig's nindent, which Helm's engine renders with.
var sprigNindent = sprig.TxtFuncMap()["nindent"]

// helmToYaml is Helm's toYaml, which renders a value that does not marshal
// as an empty string.
func helmToYaml(v any) string {
	out, _ := sigsyaml.Marshal(v)
	return strings.TrimSuffix(string(out), "\n")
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
