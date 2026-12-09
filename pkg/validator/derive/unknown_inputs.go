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

package derive

import (
	"fmt"
	"slices"
	"text/template/parse"

	"aicr.run/pkg/errors"
)

// textOnlyFuncs are the template functions that only turn their arguments
// into text. An unknown input may reach the output through them: the Flux
// renders under two probe values that differ in their first character and
// their length, so any of these transforms of the input renders differently
// under the two and the comparison reports it.
var textOnlyFuncs = []string{"printf", "print", "println", "replace", "trunc", "trimSuffix", "quote", "toString", "toYaml", "nindent"}

// unknownInputUse names the first use of an input in content that validation
// cannot know, other than as printed text: in a condition, a range, a
// variable, a template call, or a function that is not in textOnlyFuncs. Such
// a use can decide what the manifest renders, for instance an object emitted
// only under some chart version, so no number of probe renders can tell which
// networks the deployment carries. unknown lists the inputs as field paths
// from the template's root, such as {"Chart", "Version"}. It returns "" when
// content uses none of them that way.
func unknownInputUse(content []byte, unknown [][]string) (string, error) {
	tree := parse.New("manifest")
	tree.Mode = parse.SkipFuncCheck
	trees := map[string]*parse.Tree{}
	if _, err := tree.Parse(string(content), "", "", trees); err != nil {
		return "", errors.Wrap(errors.ErrCodeInternal, "failed to parse manifest template", err)
	}
	w := &unknownInputWalker{unknown: unknown}
	for name, t := range trees {
		if t.Root == nil {
			continue
		}
		// The main template's dot and $ start as the render data, and $
		// stays it; a defined template's are whatever its caller passes,
		// which a call is already checked for.
		w.dollarRoot = name == "manifest"
		w.walk(t.Root, w.dollarRoot)
		if w.found != "" {
			break
		}
	}
	return w.found, nil
}

type unknownInputWalker struct {
	unknown [][]string
	found   string
	// dollarRoot reports whether $ is the render data in the tree walked.
	dollarRoot bool
}

// walk visits node. root reports whether dot is the render data.
func (w *unknownInputWalker) walk(node parse.Node, root bool) {
	if w.found != "" || node == nil {
		return
	}
	switch n := node.(type) {
	case *parse.ListNode:
		if n == nil {
			return
		}
		for _, c := range n.Nodes {
			w.walk(c, root)
		}
	case *parse.ActionNode:
		w.pipe(n.Pipe, root, false, "an action")
	case *parse.IfNode:
		w.pipe(n.Pipe, root, true, "an if condition")
		w.walk(n.List, root)
		w.walk(n.ElseList, root)
	case *parse.WithNode:
		w.pipe(n.Pipe, root, true, "a with")
		w.walk(n.List, root && isBareDot(n.Pipe))
		w.walk(n.ElseList, root)
	case *parse.RangeNode:
		w.pipe(n.Pipe, root, true, "a range")
		w.walk(n.List, false)
		w.walk(n.ElseList, root)
	case *parse.TemplateNode:
		w.pipe(n.Pipe, root, true, "a template call")
	}
}

// pipe records a use of an unknown input in p. control reports a pipeline
// whose value decides what renders rather than being printed.
func (w *unknownInputWalker) pipe(p *parse.PipeNode, root, control bool, where string) {
	if p == nil || w.found != "" {
		return
	}
	input := w.mentions(p, root)
	if input == "" {
		return
	}
	switch {
	case control:
		w.found = fmt.Sprintf("%s in %s", input, where)
	case len(p.Decl) > 0:
		w.found = fmt.Sprintf("%s assigned to a variable", input)
	default:
		if fn := firstOtherFunc(p); fn != "" {
			w.found = fmt.Sprintf("%s passed to %s", input, fn)
		}
	}
}

// mentions returns the unknown input p reads, at any depth, or "".
func (w *unknownInputWalker) mentions(p *parse.PipeNode, root bool) string {
	for _, cmd := range p.Cmds {
		for _, arg := range cmd.Args {
			if input := w.argMentions(arg, root); input != "" {
				return input
			}
		}
	}
	return ""
}

func (w *unknownInputWalker) argMentions(arg parse.Node, root bool) string {
	switch a := arg.(type) {
	case *parse.DotNode:
		if root {
			return "the whole render data (.)"
		}
	case *parse.FieldNode:
		if root {
			return w.match(a.Ident)
		}
	case *parse.VariableNode:
		if w.dollarRoot && len(a.Ident) > 0 && a.Ident[0] == "$" {
			if len(a.Ident) == 1 {
				return "the whole render data ($)"
			}
			return w.match(a.Ident[1:])
		}
	case *parse.ChainNode:
		if p, ok := a.Node.(*parse.PipeNode); ok {
			return w.mentions(p, root)
		}
		return w.argMentions(a.Node, root)
	case *parse.PipeNode:
		return w.mentions(a, root)
	}
	return ""
}

// match returns the unknown input path reads: the input itself, a field of
// it, or an object that holds it, such as .Chart for .Chart.Version.
func (w *unknownInputWalker) match(path []string) string {
	for _, input := range w.unknown {
		n := min(len(path), len(input))
		if slices.Equal(path[:n], input[:n]) {
			return "." + joinPath(input)
		}
	}
	return ""
}

func joinPath(path []string) string {
	out := ""
	for i, p := range path {
		if i > 0 {
			out += "."
		}
		out += p
	}
	return out
}

// firstOtherFunc returns the first function p calls, at any depth, that is
// not in textOnlyFuncs.
func firstOtherFunc(p *parse.PipeNode) string {
	for _, cmd := range p.Cmds {
		for i, arg := range cmd.Args {
			switch a := arg.(type) {
			case *parse.IdentifierNode:
				if i == 0 && !slices.Contains(textOnlyFuncs, a.Ident) {
					return a.Ident
				}
			case *parse.PipeNode:
				if fn := firstOtherFunc(a); fn != "" {
					return fn
				}
			case *parse.ChainNode:
				if inner, ok := a.Node.(*parse.PipeNode); ok {
					if fn := firstOtherFunc(inner); fn != "" {
						return fn
					}
				}
			}
		}
	}
	return ""
}

// isBareDot reports whether p is just dot, so a with over it keeps the
// render data as dot.
func isBareDot(p *parse.PipeNode) bool {
	if p == nil || len(p.Cmds) != 1 || len(p.Cmds[0].Args) != 1 {
		return false
	}
	_, ok := p.Cmds[0].Args[0].(*parse.DotNode)
	return ok
}
