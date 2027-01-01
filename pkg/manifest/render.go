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
	"slices"
	"strings"
	"text/template"
	"text/template/parse"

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
// that does not parse or exceeds its render budget. Input and rendered output
// are each bounded to MaxSpecFileBytes, and template invocations and nesting
// depth are bounded to MaxManifestRenderCalls and MaxManifestRenderDepth.
func Render(content []byte, input RenderInput) ([]byte, error) {
	if int64(len(content)) > defaults.MaxSpecFileBytes {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("manifest content exceeds limit of %d bytes", defaults.MaxSpecFileBytes))
	}

	funcs := helmFuncMap(input)
	tmpl, err := template.New("manifest").Option(templateOption(input)).Funcs(funcs).Parse(string(content))
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "failed to parse manifest template", err)
	}

	budget := newRenderBudget(0)
	instrumentTemplates(tmpl, budget)

	w := limitedWriter{limit: defaults.MaxSpecFileBytes}
	if err := tmpl.Execute(&w, newTemplateData(input)); err != nil {
		err = unwrapBudgetError(err)
		return nil, errors.Wrap(executeErrorCode(err), "failed to execute manifest template", err)
	}
	return []byte(w.buf.String()), nil
}

// RenderChart renders a chart's manifests together, as Helm's engine renders a
// chart's templates: every file, notes included, joins one template set in
// Helm's parse order, so a template can include or template a define from
// another file and a define repeated across files resolves as in Helm. Only
// the files Helm deploys are executed (see IsHelmPartial and IsHelmNotes);
// the result maps each of them to its output. Functions beyond Render's, such
// as tpl or required, are not provided and fail the render.
//
// Each input file, each rendered file, and each include output is bounded to
// MaxSpecFileBytes. A shared per-render budget caps total bytes written across
// the chart to MaxManifestChartRenderBytes, total template and include calls to
// MaxManifestRenderCalls, and combined template/include nesting depth to
// MaxManifestRenderDepth.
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

	budget := newRenderBudget(defaults.MaxManifestChartRenderBytes)
	funcs := helmFuncMap(input)
	root := template.New("").Option(templateOption(input))
	funcs["include"] = func(name string, data any) (string, error) {
		if err := budget.enter(); err != nil {
			return "", err
		}
		defer budget.leave()
		w := limitedWriter{limit: defaults.MaxSpecFileBytes, budget: budget}
		if err := root.ExecuteTemplate(&w, name, data); err != nil {
			return "", err
		}
		return w.buf.String(), nil
	}
	root.Funcs(funcs)
	for _, name := range names {
		if _, err := root.New(name).Parse(string(files[name])); err != nil {
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("failed to parse manifest template %s", name), err)
		}
	}
	instrumentTemplates(root, budget)

	data := newTemplateData(input)
	rendered := make(map[string][]byte, len(names))
	for _, name := range names {
		if IsHelmPartial(name) || IsHelmNotes(name) {
			continue
		}
		w := limitedWriter{limit: defaults.MaxSpecFileBytes, budget: budget}
		if err := root.ExecuteTemplate(&w, name, data); err != nil {
			err = unwrapBudgetError(err)
			return nil, errors.Wrap(executeErrorCode(err),
				fmt.Sprintf("failed to execute manifest template %s", name), err)
		}
		rendered[name] = []byte(w.buf.String())
	}
	return rendered, nil
}

// Internal function names registered on a template set only after all user
// templates have been parsed, so user templates cannot invoke them directly.
const (
	budgetEnterFunc = "_aicrEnterTemplate"
	budgetLeaveFunc = "_aicrLeaveTemplate"
)

// budgetError wraps a render-budget failure so Render and RenderChart surface
// it cleanly without exposing internal guard function names or repeating
// nested include frames.
type budgetError struct {
	err *errors.StructuredError
}

func (e *budgetError) Error() string { return e.err.Error() }

func (e *budgetError) Unwrap() error { return e.err }

func unwrapBudgetError(err error) error {
	if be, ok := stderrors.AsType[*budgetError](err); ok {
		return be.err
	}
	return err
}

// renderBudget bounds total template/include calls, combined nesting depth
// across template and include invocations, and (when maxBytes > 0) total
// output bytes across a chart render.
type renderBudget struct {
	calls        int
	depth        int
	bytesWritten int64
	maxBytes     int64
}

func newRenderBudget(maxBytes int64) *renderBudget {
	return &renderBudget{maxBytes: maxBytes}
}

func (b *renderBudget) enter() error {
	if b.calls >= defaults.MaxManifestRenderCalls {
		return &budgetError{errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("manifest render exceeds limit of %d template and include calls", defaults.MaxManifestRenderCalls))}
	}
	if b.depth >= defaults.MaxManifestRenderDepth {
		return &budgetError{errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("manifest render exceeds nesting depth limit of %d", defaults.MaxManifestRenderDepth))}
	}
	b.calls++
	b.depth++
	return nil
}

func (b *renderBudget) leave() {
	if b.depth > 0 {
		b.depth--
	}
}

func (b *renderBudget) enterTemplate() (string, error) {
	if err := b.enter(); err != nil {
		return "", err
	}
	return "", nil
}

func (b *renderBudget) leaveTemplate() string {
	b.leave()
	return ""
}

func (b *renderBudget) addOutput(n int64) error {
	if b.maxBytes <= 0 {
		return nil
	}
	if n > b.maxBytes-b.bytesWritten {
		return &budgetError{errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("rendered chart output exceeds limit of %d bytes", b.maxBytes))}
	}
	b.bytesWritten += n
	return nil
}

// limitedWriter caps output written to a single manifest or include buffer
// and optionally charges a shared renderBudget for chart-wide totals.
type limitedWriter struct {
	buf    strings.Builder
	limit  int64
	budget *renderBudget
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	n := int64(len(p))
	if n > w.limit-int64(w.buf.Len()) {
		return 0, &budgetError{errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("rendered manifest output exceeds limit of %d bytes", w.limit))}
	}
	if w.budget != nil {
		if err := w.budget.addOutput(n); err != nil {
			return 0, err
		}
	}
	return w.buf.Write(p)
}

// instrumentTemplates wraps every {{ template }} (and {{ block }}) call site
// in root's parsed trees with budget enter/leave actions. The hook functions
// are registered after parsing so user templates cannot reference them.
func instrumentTemplates(root *template.Template, budget *renderBudget) {
	root.Funcs(template.FuncMap{
		budgetEnterFunc: budget.enterTemplate,
		budgetLeaveFunc: budget.leaveTemplate,
	})
	seen := make(map[*parse.Tree]struct{})
	for _, t := range root.Templates() {
		if t.Tree == nil || t.Root == nil {
			continue
		}
		if _, ok := seen[t.Tree]; ok {
			continue
		}
		seen[t.Tree] = struct{}{}
		instrumentList(t.Root)
	}
}

func instrumentList(list *parse.ListNode) {
	if list == nil {
		return
	}
	hasTemplate := false
	for _, node := range list.Nodes {
		if _, ok := node.(*parse.TemplateNode); ok {
			hasTemplate = true
			break
		}
	}
	if !hasTemplate {
		for _, node := range list.Nodes {
			instrumentNode(node)
		}
		return
	}
	out := make([]parse.Node, 0, len(list.Nodes)+2)
	for _, node := range list.Nodes {
		if tn, ok := node.(*parse.TemplateNode); ok {
			out = append(out,
				newCallAction(budgetEnterFunc, tn.Pos),
				tn,
				newCallAction(budgetLeaveFunc, tn.Pos),
			)
			continue
		}
		instrumentNode(node)
		out = append(out, node)
	}
	list.Nodes = out
}

func instrumentNode(node parse.Node) {
	switch n := node.(type) {
	case *parse.ListNode:
		instrumentList(n)
	case *parse.IfNode:
		instrumentList(n.List)
		instrumentList(n.ElseList)
	case *parse.RangeNode:
		instrumentList(n.List)
		instrumentList(n.ElseList)
	case *parse.WithNode:
		instrumentList(n.List)
		instrumentList(n.ElseList)
	}
}

func newCallAction(fnName string, pos parse.Pos) *parse.ActionNode {
	ident := parse.NewIdentifier(fnName).SetPos(pos)
	cmd := &parse.CommandNode{
		NodeType: parse.NodeCommand,
		Pos:      pos,
		Args:     []parse.Node{ident},
	}
	pipe := &parse.PipeNode{
		NodeType: parse.NodePipe,
		Pos:      pos,
		Cmds:     []*parse.CommandNode{cmd},
	}
	return &parse.ActionNode{
		NodeType: parse.NodeAction,
		Pos:      pos,
		Pipe:     pipe,
	}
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

// sprigFuncs holds Sprig's functions, which Helm's engine renders with.
var sprigFuncs = sprig.TxtFuncMap()

// helmToYaml is Helm's toYaml, which renders a value that does not marshal
// as an empty string.
func helmToYaml(v any) string {
	out, _ := sigsyaml.Marshal(v)
	return strings.TrimSuffix(string(out), "\n")
}

// helmFuncMap returns Helm-compatible template functions for manifest
// rendering, with the functions input's SprigDefault, SprigNindent and
// HelmToYaml select.
func helmFuncMap(input RenderInput) template.FuncMap {
	funcs := template.FuncMap{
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
	if input.SprigDefault {
		funcs["default"] = sprigFuncs["default"]
	}
	if input.SprigNindent {
		funcs["nindent"] = sprigFuncs["nindent"]
	}
	if input.HelmToYaml {
		funcs["toYaml"] = helmToYaml
	}
	return funcs
}
