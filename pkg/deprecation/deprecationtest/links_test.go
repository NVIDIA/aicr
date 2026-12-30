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

package deprecationtest_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"aicr.run/pkg/deprecation/deprecationtest"
)

// unread stands for a value that the scan cannot read.
const unread = "?"

// link is a link to docs/user/deprecations.md in Go source.
type link struct {
	pos       string
	anchor    string
	removedIn string // only a notice has one
	isNotice  bool
}

// TestDeprecationLinks checks every link that scanLinks finds in this module
// against the docs/user/deprecations.md entry it names.
func TestDeprecationLinks(t *testing.T) {
	for _, problem := range checkLinks(t, os.DirFS(filepath.Join("..", "..", "..")), deprecationtest.Entries(t)) {
		t.Error(problem)
	}
}

// checkLinks returns what is wrong with the links that scanLinks finds in
// fsys, given entries as deprecationtest.Entries returns them. A notice with no
// Anchor links to the page itself, so it has no entry to agree with.
func checkLinks(t *testing.T, fsys fs.FS, entries map[string]string) []string {
	t.Helper()
	links := scanLinks(t, fsys)
	if !slices.ContainsFunc(links, func(l link) bool { return l.isNotice }) {
		return []string{"found no deprecation.Notice"}
	}
	var problems []string
	for _, l := range links {
		release, ok := entries[l.anchor]
		if release == "not" { // the entry says "not scheduled"
			release = ""
		}
		switch {
		case l.anchor == unread || l.removedIn == unread:
			problems = append(problems, fmt.Sprintf("%s: read anchor %q and release %q, where %q is a value this test "+
				"cannot read. Import package deprecation under its own name. Set the fields of a Notice by name. Write any "+
				"other link as deprecation.DocsURL + \"#\" + anchor, in parentheses inside a longer string. Each value must "+
				"be a string literal, or a constant that the same package declares as one, on its own, at its top level",
				l.pos, l.anchor, l.removedIn, unread))
		case l.isNotice && l.anchor == "":
		case !ok:
			problems = append(problems, fmt.Sprintf("%s: no deprecations.md heading has anchor %q. "+
				"Add the entry or correct the anchor", l.pos, l.anchor))
		case l.isNotice && l.removedIn != release:
			problems = append(problems, fmt.Sprintf("%s: the notice gives release %q, but its deprecations.md entry %q "+
				"gives %q. Make them agree", l.pos, l.removedIn, l.anchor, release))
		}
	}
	return problems
}

// scanLinks returns the deprecation.Notice literals and the other uses of
// deprecation.DocsURL in the non-test Go files of the module at the root of
// fsys, and an unread link for each import of package deprecation under another
// name. It leaves out the zero value deprecation.Notice{}. It does not see a
// notice or a link built in package deprecation itself, a page URL written out
// in a string, a notice built through another named type or by assigning to its
// fields, or an element of a slice or map that names neither its type nor its
// Anchor.
func scanLinks(t *testing.T, fsys fs.FS) []link {
	t.Helper()
	fset := token.NewFileSet()
	files := map[string][]*ast.File{} // by directory
	err := fs.WalkDir(fsys, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		ignored := strings.ContainsAny(d.Name()[:1], "._") || d.Name() == "testdata" // as the go command does
		if d.IsDir() {
			if _, statErr := fs.Stat(fsys, path.Join(name, "go.mod")); statErr == nil || ignored {
				return fs.SkipDir
			}
			return nil
		}
		if ignored || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		src, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		file, err := parser.ParseFile(fset, name, src, 0)
		files[path.Dir(name)] = append(files[path.Dir(name)], file)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	var links []link
	for _, dir := range slices.Sorted(maps.Keys(files)) {
		constants := topLevelConstants(files[dir])
		for _, file := range files[dir] {
			for _, spec := range file.Imports {
				if spec.Path.Value == `"aicr.run/pkg/deprecation"` && spec.Name != nil {
					links = append(links, link{pos: fset.Position(spec.Pos()).String(), anchor: unread})
				}
			}
			ast.Inspect(file, func(n ast.Node) bool {
				expr, ok := n.(ast.Expr)
				if !ok {
					return true
				}
				found := link{pos: fset.Position(expr.Pos()).String(), anchor: unread}
				text := types.ExprString(expr)
				if lit, ok := expr.(*ast.CompositeLit); ok {
					if !isNotice(lit) {
						return true
					}
					found.isNotice = true
					if _, named := lit.Elts[0].(*ast.KeyValueExpr); named {
						found.anchor = stringValue(field(lit, "Anchor"), constants)
						found.removedIn = stringValue(field(lit, "RemovedIn"), constants)
					}
				} else if text != "deprecation.DocsURL" && !strings.HasPrefix(text, "deprecation.DocsURL + ") {
					return true
				} else if join, ok := expr.(*ast.BinaryExpr); ok && types.ExprString(join.X) == `deprecation.DocsURL + "#"` {
					found.anchor = stringValue(join.Y, constants)
				}
				links = append(links, found)
				return found.isNotice
			})
		}
	}
	return links
}

// isNotice reports whether lit is a deprecation.Notice other than its zero
// value. An element of a slice or map may leave the type out, and is known by
// its Anchor.
func isNotice(lit *ast.CompositeLit) bool {
	if lit.Type == nil {
		return field(lit, "Anchor") != nil
	}
	return types.ExprString(lit.Type) == "deprecation.Notice" && len(lit.Elts) > 0
}

// field returns the value lit sets the named field to, or nil.
func field(lit *ast.CompositeLit, name string) ast.Expr {
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok && types.ExprString(kv.Key) == name {
			return kv.Value
		}
	}
	return nil
}

// topLevelConstants returns the declarations of the constants at the top level
// of files, by name.
func topLevelConstants(files []*ast.File) map[string]*ast.ValueSpec {
	constants := map[string]*ast.ValueSpec{}
	for _, file := range files {
		for _, decl := range file.Decls {
			if group, ok := decl.(*ast.GenDecl); ok && group.Tok == token.CONST {
				for _, spec := range group.Specs {
					for _, name := range spec.(*ast.ValueSpec).Names {
						constants[name.Name] = spec.(*ast.ValueSpec)
					}
				}
			}
		}
	}
	return constants
}

// stringValue returns the value of a string literal, or of a name that
// constants declares as one. It returns "" for nil, and unread for any other
// expression.
func stringValue(expr ast.Expr, constants map[string]*ast.ValueSpec) string {
	switch expr := expr.(type) {
	case nil:
		return ""
	case *ast.Ident:
		spec := constants[expr.Name]
		if spec == nil || expr.Obj != nil && expr.Obj.Decl != spec { // a local name shadows the constant
			return unread
		}
		if len(spec.Values) == 1 {
			return stringValue(spec.Values[0], nil)
		}
	case *ast.BasicLit:
		if expr.Kind == token.STRING {
			value, _ := strconv.Unquote(expr.Value) // the parser accepted the literal
			return value
		}
	}
	return unread
}

func TestCheckLinks(t *testing.T) {
	const (
		head     = "package p\n"
		good     = head + `var n = deprecation.Notice{Subject: "s", RemovedIn: "v2", Anchor: "a"}`
		bad      = head + `var n = deprecation.Notice{Subject: "s", RemovedIn: "v2", Anchor: "gone"}`
		noAnchor = `read anchor "?"`
	)
	tests := []struct {
		name string
		src  string
		want string // follows the position in the one problem
	}{
		{"no such heading", `var s = "see " + (deprecation.DocsURL + "#" + "gone")`,
			`no deprecations.md heading has anchor "gone"`},
		{"another release", `var n = deprecation.Notice{RemovedIn: "v3", Anchor: anchor}`, `the notice gives release "v3"`},
		{"a release its entry lacks", `var n = deprecation.Notice{RemovedIn: "v2", Anchor: "open"}`,
			`the notice gives release "v2"`},
		{"an element with no release", `var n = notices{{Anchor: "a"}}`, `the notice gives release ""`},
		{"a value that is not a constant", `var n = deprecation.Notice{RemovedIn: "v2", Anchor: slug("a")}`, noAnchor},
		{"a release that is not a constant", `var n = deprecation.Notice{RemovedIn: next()}`,
			`read anchor "" and release "?"`},
		{"a name another package declares", `var n = deprecation.Notice{RemovedIn: "v2", Anchor: elsewhere}`, noAnchor},
		{"a constant declared with another",
			`const x, y = "v2", "a"; var n = deprecation.Notice{RemovedIn: "v2", Anchor: y}`, noAnchor},
		{"a parameter that shadows a constant",
			`func f(anchor string) any { return deprecation.Notice{RemovedIn: "v2", Anchor: anchor} }`, noAnchor},
		{"fields without names", `var n = deprecation.Notice{"s", "r", "v2", "a", d, s}`, noAnchor},
		{"a URL with a suffix on its anchor", `var s = deprecation.DocsURL + "#" + "a" + "-1"`, noAnchor},
		{"a URL in a field of a notice",
			`var n = deprecation.Notice{Subject: deprecation.DocsURL, RemovedIn: "v2", Anchor: "a"}`, noAnchor},
		{"a renamed import", `import d "aicr.run/pkg/deprecation"`, noAnchor},
	}
	entries := map[string]string{"a": "v2", "open": "not"}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := checkLinks(t, fstest.MapFS{
				"p/p.go":          {Data: []byte(head + tt.src)},
				"p/c.go":          {Data: []byte("package p\nconst anchor = \"a\"")},
				"q/q.go":          {Data: []byte(good + "\nconst elsewhere = \"a\"")},
				"p/testdata/p.go": {Data: []byte(bad)},
				"p/.#p.go":        {Data: []byte("not Go")},
				"_hidden/p.go":    {Data: []byte(bad)},
				"q/open.go":       {Data: []byte(head + `var n = deprecation.Notice{Subject: "s", Anchor: "open"}`)},
				"q/page.go":       {Data: []byte(head + `var n = deprecation.Notice{Subject: "s", RemovedIn: "v2"}`)},
				"nested/go.mod":   {},
				"nested/p/p.go":   {Data: []byte(bad)},
			}, entries)
			if len(got) != 1 || !strings.HasPrefix(got[0], "p/p.go:2:") || !strings.Contains(got[0], ": "+tt.want) {
				t.Errorf("checkLinks() = %q, want one problem at p/p.go:2 that says %s", got, tt.want)
			}
		})
	}
	if got := checkLinks(t, fstest.MapFS{"p/p.go": {Data: []byte(head)}}, entries); len(got) != 1 {
		t.Errorf("checkLinks() = %q for source with no notice, want one problem", got)
	}
}
