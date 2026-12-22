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
	"strings"
	"text/template/parse"

	"aicr.run/pkg/errors"
)

// Shape.Nodes entries that close or divide a control node.
const (
	ShapeElse = "else"
	ShapeEnd  = "end"
)

// Shape is the structure of a manifest template, read from its parse tree
// rather than its text, for a check that compares it with a reviewed one.
type Shape struct {
	// Nodes is every node other than text and comments, in source order: an
	// action as it prints, a control keyword with its pipeline (`if .X`),
	// ShapeElse, or ShapeEnd. Trim markers are not part of it.
	Nodes []string
	// RootLines is each whole line of text outside any control node. A line
	// that an action splits is left out, since no single text node holds it.
	RootLines []string
	// ControlText is the text of each text node inside a control node. It does
	// not record which node or branch holds the text, so moving text from one
	// branch to another leaves the shape unchanged.
	ControlText []string
}

// TemplateShape parses data, the template named name (a file path, say), as a
// Go template without checking that the functions it calls are defined, and
// returns its shape. It returns an ErrCodeInvalidRequest error naming name
// when data holds a NUL byte, does not parse, or defines a named template,
// whose body the shape would not show where it is used.
func TemplateShape(name string, data []byte) (*Shape, error) {
	fields := map[string]interface{}{"template": name}
	if strings.ContainsRune(string(data), 0) {
		return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			"manifest template "+name+" holds a NUL byte", nil, fields)
	}
	// The parser merges an empty define named like the tree into it, leaving
	// the set looking define-free. The tree's name ends in a NUL, which data
	// can spell only as an escape inside a define name; the set check below
	// still catches that define unless it is empty, when it adds no text.
	tree := parse.New(name + "\x00")
	tree.Mode = parse.ParseComments | parse.SkipFuncCheck
	set := map[string]*parse.Tree{}
	if _, err := tree.Parse(string(data), "", "", set); err != nil {
		return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			"parse manifest template "+name+": "+strings.ReplaceAll(err.Error(), "\x00", ""), nil, fields)
	}
	if len(set) != 1 || set[tree.Name] != tree {
		return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			"manifest template "+name+" defines a named template", nil, fields)
	}
	s := &Shape{}
	var root strings.Builder
	var walk func(n parse.Node, inControl bool)
	walk = func(n parse.Node, inControl bool) {
		var branch *parse.BranchNode
		keyword := ""
		switch n := n.(type) {
		case *parse.ListNode:
			for _, c := range n.Nodes {
				walk(c, inControl)
			}
			return
		case *parse.TextNode:
			if inControl {
				s.ControlText = append(s.ControlText, string(n.Text))
			} else {
				root.Write(n.Text)
			}
			return
		case *parse.CommentNode:
			return
		case *parse.IfNode:
			branch, keyword = &n.BranchNode, "if"
		case *parse.RangeNode:
			branch, keyword = &n.BranchNode, "range"
		case *parse.WithNode:
			branch, keyword = &n.BranchNode, "with"
		}
		// data holds no NUL, so NUL marks where an action splits the root text.
		root.WriteByte(0)
		if branch == nil {
			s.Nodes = append(s.Nodes, n.String())
			return
		}
		s.Nodes = append(s.Nodes, keyword+" "+branch.Pipe.String())
		walk(branch.List, true)
		if branch.ElseList != nil {
			s.Nodes = append(s.Nodes, ShapeElse)
			walk(branch.ElseList, true)
		}
		s.Nodes = append(s.Nodes, ShapeEnd)
	}
	walk(tree.Root, false)
	for _, line := range strings.Split(root.String(), "\n") {
		if !strings.ContainsRune(line, 0) {
			s.RootLines = append(s.RootLines, line)
		}
	}
	return s, nil
}
