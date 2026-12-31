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

package architecture

import (
	"context"
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"strings"
	"testing"
)

const yamlPackage = "gopkg.in/yaml.v3"

// Reasons for an entry of directYAMLReads. A function with a notSwitched read
// takes a null value for text.
const (
	keyRead     = "key read"
	tagChecked  = "tag checked beside the text"
	anchorName  = "anchor name in an error"
	notSwitched = "value read, not yet switched"
)

// directYAMLReads holds the functions that may read the Value of a yaml.Node,
// keyed by package and function, with the number of reads in each. Remove an
// entry once its function reads through yamlalias.Text.
var directYAMLReads = map[string]struct {
	reads  int
	reason string
}{
	"pkg/yamlalias.Text": {1, "the accessor"},

	"pkg/artifact.strictNode":                                 {6, tagChecked},
	"pkg/bom.containerFieldsOf":                               {1, keyRead},
	"pkg/bom.imageReferenceFromMapping":                       {6, keyRead},
	"pkg/bom.mappingValue":                                    {1, keyRead},
	"pkg/bom.repeatsKey":                                      {1, keyRead},
	"pkg/bom.walkForImages":                                   {4, keyRead + ", " + anchorName},
	"pkg/bom.walkMappingValues":                               {2, keyRead},
	"pkg/bundler/deployer/localformat.findMappingValueNode":   {1, keyRead},
	"pkg/bundler/deployer/localformat.stripHooksFromDocument": {3, keyRead + ", " + notSwitched + ", so a null helm.sh/hook is kept as a phase named null"},
	"pkg/client/v1.sameYAMLMapping":                           {3, keyRead},
	"pkg/client/v1.sameYAMLNode":                              {2, tagChecked},
	"pkg/evidence/canonical.canonicalize":                     {2, keyRead},
	"pkg/evidence/canonical.stripMetadataKeys":                {2, keyRead},
	"pkg/manifest.resolveGluedMarker":                         {2, keyRead},
	"pkg/recipe.ExcludedOverlay.UnmarshalYAML":                {1, tagChecked},
	"pkg/recipe.validateProfileExcludedOverlayYAML":           {3, keyRead},
	"pkg/serializer.sortYAMLNode":                             {2, keyRead},
	"pkg/uatbroker.mappingValue":                              {1, keyRead},
	"tools/bom.probeContainer":                                {3, keyRead + ", " + notSwitched},
	"tools/bom.probeEnv":                                      {1, keyRead},
	"tools/bom.probeNode":                                     {1, keyRead},
	"tools/registry-inventory.walkScalarNodes":                {2, keyRead + ", " + notSwitched},
	"tools/registry-inventory.walkScalars":                    {2, anchorName},
	"tools/settings-routes.flatten":                           {2, keyRead + ", " + tagChecked},
}

// TestYAMLScalarReads fails when code under pkg, tools or cmd reads the Value of
// a yaml.Node itself, which gives a YAML null as the text "null" and an alias as
// its anchor's name.
//
// It does not see a read in a package that does not import yaml.v3 itself, in a
// test file, or in a file the build constraints of this platform leave out. Nor
// does it see a key read that becomes a value read, since the count stays.
func TestYAMLScalarReads(t *testing.T) {
	t.Parallel()

	found := make(map[string][]string)
	for path, lp := range loadForAnalysis(t, yamlImporters(t)...) {
		for _, file := range lp.Files {
			for _, decl := range file.Decls {
				name := strings.TrimPrefix(path, "aicr.run/") + "." + declName(decl)
				for _, pos := range yamlValueReads(lp, decl) {
					found[name] = append(found[name], lp.Fset.Position(pos).String())
				}
			}
		}
	}

	for name, at := range found {
		if want := directYAMLReads[name].reads; len(at) != want {
			t.Errorf("%s reads the Value of a yaml.Node %d times, want %d. Read a value through yamlalias.Text, "+
				"or correct directYAMLReads for a mapping key.\n\t%s", name, len(at), want, strings.Join(at, "\n\t"))
		}
	}
	for name := range directYAMLReads {
		if len(found[name]) == 0 {
			t.Errorf("%s no longer reads the Value of a yaml.Node. Remove it from directYAMLReads.", name)
		}
	}
}

// yamlImporters returns the packages of pkg, tools and cmd that import yaml.v3.
func yamlImporters(t *testing.T) []string {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), goListTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "go", "list", "-f",
		`{{range .Imports}}{{if eq . "`+yamlPackage+`"}}{{$.ImportPath}}{{end}}{{end}}`,
		"./pkg/...", "./tools/...", "./cmd/...")
	cmd.Dir = repoRoot(t)
	cmd.Stderr = os.Stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("list the packages that import %s: %v", yamlPackage, err)
	}
	return strings.Fields(string(output))
}

// declName returns the name of function decl, after the name of its receiver's
// type when it is a method, or "var" for any other declaration.
func declName(decl ast.Decl) string {
	fn, ok := decl.(*ast.FuncDecl)
	if !ok {
		return "var"
	}
	if fn.Recv == nil {
		return fn.Name.Name
	}
	return strings.TrimPrefix(types.ExprString(fn.Recv.List[0].Type), "*") + "." + fn.Name.Name
}

// yamlValueReads returns the position of each read of the Value of a yaml.Node
// in decl.
func yamlValueReads(lp loadedPackage, decl ast.Decl) []token.Pos {
	var reads []token.Pos
	written := make(map[ast.Expr]bool)
	ast.Inspect(decl, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			if n.Tok == token.ASSIGN {
				for _, left := range n.Lhs {
					written[left] = true
				}
			}
		case *ast.SelectorExpr:
			sel := lp.Info.Selections[n]
			if sel != nil && !written[n] && sel.Obj().Name() == "Value" && sel.Obj().Pkg().Path() == yamlPackage {
				reads = append(reads, n.Sel.Pos())
			}
		}
		return true
	})
	return reads
}
