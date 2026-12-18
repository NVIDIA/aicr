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

package validations

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"strings"
	"testing"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/recipe"
)

func warnWith(messages ...string) ValidationFunc {
	return func(context.Context, string, *recipe.RecipeResult, *config.Config, map[string][]string) ([]string, []error) {
		return messages, nil
	}
}

func TestRunValidationsFindings(t *testing.T) {
	const fn = "TestFindingsCheck"
	Register(fn, warnWith("first", "second"))

	tests := []struct {
		name     string
		severity string
		message  string
		want     []Finding
	}{
		{
			name:     "warning severity keeps each finding with its origin",
			severity: "warning",
			message:  "Fix it.",
			want: []Finding{
				{Component: "comp", Function: fn, Message: "first. Fix it."},
				{Component: "comp", Function: fn, Message: "second. Fix it."},
			},
		},
		{
			name:     "empty severity is a warning",
			severity: "",
			want: []Finding{
				{Component: "comp", Function: fn, Message: "first"},
				{Component: "comp", Function: fn, Message: "second"},
			},
		},
		{name: "info severity reports no findings", severity: "info", want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			configs := []recipe.ComponentValidationConfig{{Function: fn, Severity: tt.severity, Message: tt.message}}
			got, errs := runValidations(context.Background(), "comp", configs, nil, nil)
			if len(errs) != 0 {
				t.Fatalf("errors = %v", errs)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("findings = %+v\nwant %+v", got, tt.want)
			}
			warnings, _ := RunValidations(context.Background(), "comp", configs, nil, nil)
			if !reflect.DeepEqual(warnings, findingMessages(got)) {
				t.Errorf("RunValidations warnings = %q, want the finding messages %q", warnings, findingMessages(got))
			}
		})
	}
}

// TestFindingBuiltInFollowsRegistration checks a finding is marked built-in by
// how its function was registered, not by its name: a Register()ed function
// that replaces a built-in is not the built-in.
func TestFindingBuiltInFollowsRegistration(t *testing.T) {
	const fn = "TestFindingsProvenanceCheck"
	configs := []recipe.ComponentValidationConfig{{Function: fn, Severity: "warning"}}

	register(fn, warnWith("w"), true)
	got, _ := runValidations(context.Background(), "comp", configs, nil, nil)
	if len(got) != 1 || !got[0].BuiltIn {
		t.Fatalf("built-in registration: findings = %+v, want one BuiltIn finding", got)
	}

	Register(fn, warnWith("w"))
	got, _ = runValidations(context.Background(), "comp", configs, nil, nil)
	if len(got) != 1 || got[0].BuiltIn {
		t.Fatalf("after Register() replaced it: findings = %+v, want one finding that is not BuiltIn", got)
	}
}

// TestStockChecksRegisterAsBuiltIn checks every function checks.go registers
// through registerCheck is marked built-in.
func TestStockChecksRegisterAsBuiltIn(t *testing.T) {
	names := registerCheckNames(t)
	if len(names) == 0 {
		t.Fatal("found no registerCheck calls in checks.go")
	}
	for _, name := range names {
		fn, builtIn := lookup(name)
		if fn == nil || !builtIn {
			t.Errorf("%s: registered = %v, built-in = %v; want both", name, fn != nil, builtIn)
		}
	}
}

func registerCheckNames(t *testing.T) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), "checks.go", nil, 0)
	if err != nil {
		t.Fatalf("parse checks.go: %v", err)
	}
	var names []string
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "registerCheck" && len(call.Args) == 2 {
			if lit, ok := call.Args[0].(*ast.BasicLit); ok {
				names = append(names, strings.Trim(lit.Value, `"`))
			}
		}
		return true
	})
	return names
}

func TestRunComponentValidationFindingsNilRecipe(t *testing.T) {
	got, err := RunComponentValidationFindings(context.Background(), nil, nil)
	if got != nil || err != nil {
		t.Errorf("RunComponentValidationFindings(nil) = %v, %v; want nil, nil", got, err)
	}
	warnings, err := RunComponentValidations(context.Background(), nil, nil)
	if warnings != nil || err != nil {
		t.Errorf("RunComponentValidations(nil) = %v, %v; want nil, nil", warnings, err)
	}
}
