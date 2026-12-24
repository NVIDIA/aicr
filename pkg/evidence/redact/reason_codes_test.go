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

package redact

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"

	"aicr.run/pkg/validator/ctrf"
)

// TestRedactKeepsEveryOrchestratorReasonCode reads the codes from source, so a
// code added to pkg/validator/ctrf without a redaction allowlist entry fails.
func TestRedactKeepsEveryOrchestratorReasonCode(t *testing.T) {
	const path = "../../validator/ctrf/extra_keys.go"
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	keys := map[string]string{
		"SkipReason": ctrf.ExtraKeySkipReason,
		"FailReason": ctrf.ExtraKeyFailReason,
	}
	found := map[string]int{}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, name := range vs.Names {
				for prefix, key := range keys {
					if !strings.HasPrefix(name.Name, prefix) {
						continue
					}
					if i >= len(vs.Values) {
						t.Fatalf("%s has no value of its own", name.Name)
					}
					lit, ok := vs.Values[i].(*ast.BasicLit)
					if !ok {
						t.Fatalf("%s is not a string literal", name.Name)
					}
					code, uerr := strconv.Unquote(lit.Value)
					if uerr != nil {
						t.Fatalf("%s: %v", name.Name, uerr)
					}
					found[prefix]++
					out, _ := CTRF(&ctrf.Report{Results: ctrf.Results{Tests: []ctrf.TestResult{
						{Name: "t", Extra: map[string]string{key: code}},
					}}})
					if got := out.Results.Tests[0].Extra[key]; got != code {
						t.Errorf("%s: %s=%q dropped by redaction (got %q)", name.Name, key, code, got)
					}
				}
			}
		}
	}
	for prefix := range keys {
		if found[prefix] == 0 {
			t.Errorf("no %s* constants found in %s", prefix, path)
		}
	}
}
