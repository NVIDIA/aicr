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

package bundler

import (
	"bufio"
	"context"
	stderrors "errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"aicr.run/pkg/bundler/bundleinfo"
	"aicr.run/pkg/bundler/validations"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/header"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/serializer"
)

// wantWarningCodes is written out independently of warnings.go so that adding,
// renaming or removing a code shows up as a deliberate edit here too: shipped
// codes are part of the v1 compatibility policy.
var wantWarningCodes = []string{
	"DRA_EVICTION_LABEL_DERIVED",
	"DRA_EVICTION_LABEL_REQUIRED",
	"DRA_EVICTION_NOT_CONFIGURED",
	"GATEWAY_SOURCE_RANGES_ANY_SOURCE",
	"GATEWAY_SOURCE_RANGES_DEFAULTED",
	"GATEWAY_SOURCE_RANGES_IGNORED",
	"GATEWAY_SOURCE_RANGES_NOT_DEFAULTED",
	"GPU_ALLOCATION_POLICY_OVERRIDE_DEPRECATED",
	"GPU_DRIVER_INSTALLER_EXCLUDED",
	"HOST_MOFED_WITHOUT_NETWORK_OPERATOR",
	"MARIADB_OPERATOR_OWNERSHIP_UNVERIFIED",
	"NFD_NIC_LABEL_RULE_UNVERIFIED",
	"NFD_NIC_LABEL_WITHOUT_NETWORK_OPERATOR",
	"NODEWRIGHT_MONITOR_OMITTED",
	"NODEWRIGHT_SETUP_OS_UNPINNED",
	"NRI_MANAGEMENT_NAMESPACE_ORPHANED",
	"NVSENTINEL_DATASTORE_PREREQUISITES_UNVERIFIED",
	"NVSENTINEL_EXTERNAL_REMEDIATION_ROUTING",
	"NVSENTINEL_FILE_SERVER_STORAGE_CLASS_UNVERIFIED",
	"NVSENTINEL_NODE_VALIDATION_INCOMPLETE",
	"NVSENTINEL_POST_REMEDIATION_TEMPLATE_UNVERIFIED",
	"PEERMEM_READINESS_GATE_DISABLED",
	"PROMQL_SERIES_EMPTY",
	"RDMA_NAMESPACE_MODE_MISMATCH",
	"SLURM_ACCOUNTING_OVERRIDE_DEPRECATED",
	"SNAPSHOT_SHARED_STORAGE_CLASS_UNRESOLVED",
	"STORAGE_CLASS_UNRESOLVED",
	"TOOLKIT_HARDENING_EXCLUDED",
	"UPGRADE_GUIDANCE_UNAVAILABLE",
	"VALIDATION_WARNING",
}

var upperSnakeCode = regexp.MustCompile(`^[A-Z][A-Z0-9]*(_[A-Z0-9]+)*$`)

func catalogCodes() []string {
	codes := make([]string, 0, len(warningCatalog))
	for code := range warningCatalog {
		codes = append(codes, string(code))
	}
	sort.Strings(codes)
	return codes
}

// declaredWarningCodes parses warnings.go and returns the value of every
// warningCode constant.
func declaredWarningCodes(t *testing.T) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "warnings.go", nil, 0)
	if err != nil {
		t.Fatalf("parse warnings.go: %v", err)
	}
	var codes []string
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			if id, ok := vs.Type.(*ast.Ident); !ok || id.Name != "warningCode" {
				continue
			}
			for _, v := range vs.Values {
				lit, ok := v.(*ast.BasicLit)
				if !ok {
					t.Fatalf("warningCode constant with a non-literal value at %s", fset.Position(v.Pos()))
				}
				codes = append(codes, strings.Trim(lit.Value, `"`))
			}
		}
	}
	sort.Strings(codes)
	return codes
}

func TestWarningCatalog(t *testing.T) {
	declared := declaredWarningCodes(t)
	if !slices.Equal(declared, wantWarningCodes) {
		t.Errorf("declared warningCode constants = %v\nwant %v", declared, wantWarningCodes)
	}
	if got := catalogCodes(); !slices.Equal(got, wantWarningCodes) {
		t.Errorf("warningCatalog codes = %v\nwant %v", got, wantWarningCodes)
	}
	for code, desc := range warningCatalog {
		t.Run(string(code), func(t *testing.T) {
			if !upperSnakeCode.MatchString(string(code)) {
				t.Errorf("code %q is not UPPER_SNAKE", code)
			}
			if strings.TrimSpace(desc) == "" || strings.ContainsAny(desc, "\n\r") {
				t.Errorf("description %q must be one non-blank line", desc)
			}
			if strings.HasPrefix(desc, warningNotePrefix) {
				t.Errorf("description %q must not start with %q", desc, warningNotePrefix)
			}
			if got := sanitizeWarningText(desc); got != desc {
				t.Errorf("description changes when sanitized: %q -> %q", desc, got)
			}
		})
	}
}

// TestWarningCodesRoundTripStrictReader proves every code with a component,
// and a bundle-wide record without one, is accepted by the shipped strict
// reader.
func TestWarningCodesRoundTripStrictReader(t *testing.T) {
	all := make([]bundleinfo.Warning, 0, len(warningCatalog))
	for _, code := range catalogCodes() {
		all = append(all, bundleinfo.Warning{Code: code, Component: "gpu-operator", Message: warningCatalog[warningCode(code)]})
	}
	tests := []struct {
		name     string
		warnings []bundleinfo.Warning
	}{
		{name: "every code with a component", warnings: all},
		{name: "bundle-wide warning", warnings: []bundleinfo.Warning{
			{Code: string(warnUpgradeGuidanceUnavailable), Message: warningCatalog[warnUpgradeGuidanceUnavailable]},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			info := &bundleinfo.BundleInfo{
				Build:    bundleinfo.Build{Deployer: "helm", Recipe: bundleinfo.Recipe{Path: RecipeFileName, Digest: "sha256:" + strings.Repeat("0", 64)}},
				Layout:   bundleinfo.Layout{Entrypoint: "deploy.sh", Releases: []bundleinfo.Release{{Name: "gpu-operator", Component: "gpu-operator", Path: "001-gpu-operator"}}},
				Warnings: tt.warnings,
			}
			if _, err := bundleinfo.Write(context.Background(), dir, info); err != nil {
				t.Fatalf("Write: %v", err)
			}
			got, err := bundleinfo.Read(context.Background(), dir)
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			if !reflect.DeepEqual(got.Warnings, tt.warnings) {
				t.Errorf("round-tripped warnings = %+v, want %+v", got.Warnings, tt.warnings)
			}
		})
	}
}

// TestWarningEmittersUseCatalogConstants keeps the record honest: every
// warning is added through appendWarningText with a named constant, a code
// variable assigned one, or validationWarningCode, only that
// function touches the two index-aligned slices, and every cataloged code has
// a way to be emitted.
func TestWarningEmittersUseCatalogConstants(t *testing.T) {
	fset := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	used := map[string]bool{string(warnValidationWarning): true}
	for _, code := range builtInValidationCodes {
		used[string(code)] = true
	}
	constValue := map[string]string{}
	for code := range warningCatalog {
		constValue[warningConstName(t, string(code))] = string(code)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.FuncDecl:
				if node.Name.Name != "appendWarningText" && node.Body != nil {
					assertNoWarningSliceWrites(t, fset, node)
				}
			case *ast.AssignStmt:
				// A site that picks its code first passes it on as a variable
				// named code; count the constants it assigns.
				for i, lhs := range node.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && id.Name == "code" && i < len(node.Rhs) {
						if rhs, ok := node.Rhs[i].(*ast.Ident); ok {
							if value, ok := constValue[rhs.Name]; ok {
								used[value] = true
							}
						}
					}
				}
			case *ast.CallExpr:
				sel, ok := node.Fun.(*ast.SelectorExpr)
				if !ok || (sel.Sel.Name != "appendWarning" && sel.Sel.Name != "appendWarningText") || len(node.Args) == 0 {
					return true
				}
				switch arg := node.Args[0].(type) {
				case *ast.Ident:
					if value, ok := constValue[arg.Name]; ok {
						used[value] = true
					} else if arg.Name != "code" {
						t.Errorf("%s: %s code argument %s is not a warningCode constant", fset.Position(arg.Pos()), sel.Sel.Name, arg.Name)
					}
				case *ast.CallExpr:
					if fn, ok := arg.Fun.(*ast.Ident); !ok || fn.Name != "validationWarningCode" {
						t.Errorf("%s: %s code argument must be a warningCode constant", fset.Position(arg.Pos()), sel.Sel.Name)
					}
				default:
					t.Errorf("%s: %s code argument must be a warningCode constant", fset.Position(node.Args[0].Pos()), sel.Sel.Name)
				}
			}
			return true
		})
	}
	for _, code := range catalogCodes() {
		if !used[code] {
			t.Errorf("cataloged code %s is never emitted", code)
		}
	}
}

func warningConstName(t *testing.T, code string) string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "warnings.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || len(vs.Values) != 1 {
				continue
			}
			if lit, ok := vs.Values[0].(*ast.BasicLit); ok && strings.Trim(lit.Value, `"`) == code {
				return vs.Names[0].Name
			}
		}
	}
	t.Fatalf("no constant declares %s", code)
	return ""
}

func assertNoWarningSliceWrites(t *testing.T, fset *token.FileSet, fn *ast.FuncDecl) {
	t.Helper()
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		assign, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for _, lhs := range assign.Lhs {
			sel, ok := lhs.(*ast.SelectorExpr)
			if ok && (sel.Sel.Name == "warnings" || sel.Sel.Name == "warningRecords") {
				if x, ok := sel.X.(*ast.Ident); ok && x.Name == "r" {
					t.Errorf("%s: %s writes r.%s directly; add warnings through appendWarning so the console line and the record stay aligned",
						fset.Position(assign.Pos()), fn.Name.Name, sel.Sel.Name)
				}
			}
		}
		return true
	})
}

// TestBundleWarningCodesDocumented keeps the docs table in step with the
// catalog. It fails when the section is missing, so it cannot pass vacuously.
func TestBundleWarningCodesDocumented(t *testing.T) {
	path := filepath.Join("..", "..", "docs", "user", "bundling.md")
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()

	const heading = "### Bundle warning codes"
	rows := map[string][]string{}
	headings := 0
	inSection := false
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "#") {
			if strings.TrimSpace(line) == heading {
				headings++
				inSection = true
				continue
			}
			inSection = false
		}
		if !inSection || !strings.HasPrefix(line, "| `") {
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		code := strings.Trim(cells[0], "`")
		if _, dup := rows[code]; dup {
			t.Errorf("%s documents %s twice", path, code)
		}
		rows[code] = cells
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if headings != 1 {
		t.Fatalf("%s has %d %q headings, want 1", path, headings, heading)
	}
	documented := make([]string, 0, len(rows))
	for code, cells := range rows {
		documented = append(documented, code)
		if len(cells) != 4 {
			t.Errorf("%s row for %s has %d cells, want 4 (Code | Component | Meaning and remedy | Added in)", path, code, len(cells))
			continue
		}
		for i, cell := range cells[1:] {
			if cell == "" {
				t.Errorf("%s row for %s has an empty cell %d", path, code, i+2)
			}
		}
	}
	sort.Strings(documented)
	if !slices.Equal(documented, catalogCodes()) {
		t.Errorf("%s documents codes %v\nthe catalog has %v", path, documented, catalogCodes())
	}
}

// TestStockWarningValidationsHaveCodes walks the embedded registry with the
// severity routing RunValidations uses. It checks structure only: no
// validation runs, and no component's verdict is asserted.
func TestStockWarningValidationsHaveCodes(t *testing.T) {
	reg, err := recipe.GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry: %v", err)
	}
	routed := map[string]bool{}
	for _, name := range reg.Names() {
		for _, v := range reg.Get(name).GetValidations() {
			switch strings.ToLower(v.Severity) {
			case "error", "info":
				continue
			}
			routed[v.Function] = true
			if _, ok := builtInValidationCodes[v.Function]; !ok {
				t.Errorf("component %s runs %s at severity %q but it has no code in builtInValidationCodes",
					name, v.Function, v.Severity)
			}
		}
	}
	if len(routed) == 0 {
		t.Fatal("no stock validation is routed to warnings; this test proves nothing")
	}
	builtIns := builtInCheckNames(t)
	seen := map[warningCode]string{}
	for fn, code := range builtInValidationCodes {
		if code == warnValidationWarning {
			t.Errorf("%s maps to the fallback code", fn)
		}
		if other, dup := seen[code]; dup {
			t.Errorf("%s and %s share code %s", fn, other, code)
		}
		seen[code] = fn
		if !slices.Contains(builtIns, fn) {
			t.Errorf("builtInValidationCodes names %s, which checks.go does not register as a built-in", fn)
		}
		if !routed[fn] {
			t.Errorf("builtInValidationCodes names %s, which no stock entry runs at warning severity", fn)
		}
	}
}

// builtInCheckNames lists the functions the validations package registers
// through registerCheck, which is what marks a finding built-in.
func builtInCheckNames(t *testing.T) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), filepath.Join("validations", "checks.go"), nil, 0)
	if err != nil {
		t.Fatalf("parse validations/checks.go: %v", err)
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
	if len(names) == 0 {
		t.Fatal("found no registerCheck calls in validations/checks.go")
	}
	return names
}

func TestRecordValidationFindings(t *testing.T) {
	builtIns := []struct {
		function string
		code     warningCode
	}{
		{"CheckHostMofedWithoutNetworkOperator", warnHostMofedWithoutNetworkOperator},
		{"CheckNodewrightSetupOS", warnNodewrightSetupOSUnpinned},
		{"CheckRDMANamespaceModeCoherent", warnRDMANamespaceModeMismatch},
		{"CheckNVSentinelExternalRemediationCoherent", warnNVSentinelExternalRemediationRouting},
		{"CheckNVSentinelFileServerStorageClass", warnNVSentinelFileServerStorageClassUnverified},
		{"CheckNVSentinelNodeValidationCoherent", warnNVSentinelNodeValidationIncomplete},
		{"CheckNVSentinelPostRemediationValidationCoherent", warnNVSentinelPostRemediationTemplateUnverified},
		{"CheckNVSentinelDatastorePrerequisites", warnNVSentinelDatastorePrerequisitesUnverified},
		{"CheckSnapshotSharedStorageClass", warnSnapshotSharedStorageClassUnresolved},
		{"CheckMariaDBOperatorOwnershipCoherence", warnMariaDBOperatorOwnershipUnverified},
	}
	findings := make([]validations.Finding, 0, len(builtIns)+1)
	want := make([]recordWant, 0, len(builtIns)+1)
	for i, b := range builtIns {
		component := fmt.Sprintf("component-%d", i)
		findings = append(findings, validations.Finding{Component: component, Function: b.function, BuiltIn: true, Message: b.function + " finding"})
		want = append(want, recordWant{code: b.code, component: component})
	}
	findings = append(findings, validations.Finding{Component: "custom", Function: "CheckHostMofedWithoutNetworkOperator", BuiltIn: false, Message: "data-dir check"})
	want = append(want, recordWant{code: warnValidationWarning, component: "custom"})
	if len(builtIns) != len(builtInValidationCodes) {
		t.Fatalf("table covers %d built-in validations, builtInValidationCodes has %d", len(builtIns), len(builtInValidationCodes))
	}

	r := &bundleRun{DefaultBundler: &DefaultBundler{}}
	r.recordValidationFindings(findings)
	wantRecordedWarnings(t, r, want...)
}

func TestValidationWarningCode(t *testing.T) {
	tests := []struct {
		name    string
		finding validations.Finding
		want    warningCode
	}{
		{"mapped built-in", validations.Finding{Function: "CheckHostMofedWithoutNetworkOperator", BuiltIn: true}, warnHostMofedWithoutNetworkOperator},
		{"replaced built-in", validations.Finding{Function: "CheckHostMofedWithoutNetworkOperator", BuiltIn: false}, warnValidationWarning},
		{"unmapped built-in", validations.Finding{Function: "CheckWorkloadSelectorMissing", BuiltIn: true}, warnValidationWarning},
		{"custom function", validations.Finding{Function: "MyCheck"}, warnValidationWarning},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := validationWarningCode(tt.finding); got != tt.want {
				t.Errorf("validationWarningCode() = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestSanitizeWarningText(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "plain text", "plain text"},
		{"punctuation kept", `a — "b" \ c: d \n`, `a — "b" \ c: d \n`},
		{"newline, return, tab", "a\nb\rc\td", `a\nb\rc\td`},
		{"C0 and C1 controls", "a\x00b\x1bc\x7fd\u0085e", `a\x00b\x1bc\x7fd\x85e`},
		{"format characters", "a\u200bb\u202ec\ufeffd", `a\u200bb\u202ec\ufeffd`},
		{"supplementary format character", "a\U000E0001b", `a\U000e0001b`},
		{"invalid UTF-8", "a\xffb", "a\uFFFDb"},
		{"surrounding whitespace trimmed before escaping", "  msg\n", "msg"},
		{"long text not truncated", strings.Repeat("x", 200*1024), strings.Repeat("x", 200*1024)},
		{"empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sanitizeWarningText(tt.in); got != tt.want {
				t.Errorf("sanitizeWarningText(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestRecordWarnings(t *testing.T) {
	desc := func(c warningCode) string { return warningCatalog[c] }
	w := func(code warningCode, component, message string) bundleinfo.Warning {
		return bundleinfo.Warning{Code: string(code), Component: component, Message: message}
	}
	tests := []struct {
		name string
		in   []bundleinfo.Warning
		want []bundleinfo.Warning
	}{
		{name: "nil", in: nil, want: nil},
		{name: "empty", in: []bundleinfo.Warning{}, want: nil},
		{
			name: "one prefix stripped",
			in:   []bundleinfo.Warning{w(warnPromQLSeriesEmpty, "s", "Warning: Warning: x")},
			want: []bundleinfo.Warning{w(warnPromQLSeriesEmpty, "s", "Warning: x")},
		},
		{
			name: "blank message falls back to the description",
			in:   []bundleinfo.Warning{w(warnPromQLSeriesEmpty, "s", "Warning:   ")},
			want: []bundleinfo.Warning{w(warnPromQLSeriesEmpty, "s", desc(warnPromQLSeriesEmpty))},
		},
		{
			name: "fallback code always uses the description",
			in:   []bundleinfo.Warning{w(warnValidationWarning, "c", "run-specific /tmp/x123 detail")},
			want: []bundleinfo.Warning{w(warnValidationWarning, "c", desc(warnValidationWarning))},
		},
		{
			name: "sorted by code, component, message; exact duplicates dropped",
			in: []bundleinfo.Warning{
				w(warnStorageClassUnresolved, "b", "path y"),
				w(warnDRAEvictionNotConfigured, "dra", "m"),
				w(warnStorageClassUnresolved, "a", "path z"),
				w(warnStorageClassUnresolved, "b", "path x"),
				w(warnDRAEvictionNotConfigured, "dra", "m"),
			},
			want: []bundleinfo.Warning{
				w(warnDRAEvictionNotConfigured, "dra", "m"),
				w(warnStorageClassUnresolved, "a", "path z"),
				w(warnStorageClassUnresolved, "b", "path x"),
				w(warnStorageClassUnresolved, "b", "path y"),
			},
		},
		{
			name: "same code and component, different messages, both kept",
			in:   []bundleinfo.Warning{w(warnStorageClassUnresolved, "c", "p1"), w(warnStorageClassUnresolved, "c", "p2")},
			want: []bundleinfo.Warning{w(warnStorageClassUnresolved, "c", "p1"), w(warnStorageClassUnresolved, "c", "p2")},
		},
		{
			name: "component sanitized and blank component omitted",
			in:   []bundleinfo.Warning{w(warnPromQLSeriesEmpty, "  ", "m"), w(warnPromQLSeriesEmpty, "a\nb", "m")},
			want: []bundleinfo.Warning{w(warnPromQLSeriesEmpty, "", "m"), w(warnPromQLSeriesEmpty, `a\nb`, "m")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var before []bundleinfo.Warning
			if tt.in != nil {
				before = slices.Clone(tt.in)
			}
			got := recordWarnings(tt.in)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("recordWarnings() = %+v\nwant %+v", got, tt.want)
			}
			if !reflect.DeepEqual(tt.in, before) {
				t.Errorf("recordWarnings modified its input: %+v, was %+v", tt.in, before)
			}
		})
	}
}

func TestWithRecordedWarnings(t *testing.T) {
	base := func(releases int, nameLen int) *bundleinfo.BundleInfo {
		info := &bundleinfo.BundleInfo{
			Build:  bundleinfo.Build{Deployer: "helm", Recipe: bundleinfo.Recipe{Path: RecipeFileName, Digest: "sha256:0"}},
			Layout: bundleinfo.Layout{Entrypoint: "deploy.sh"},
		}
		for i := 0; i < releases; i++ {
			name := strings.Repeat("r", nameLen)
			info.Layout.Releases = append(info.Layout.Releases, bundleinfo.Release{Name: name, Component: name, Path: name})
		}
		return info
	}
	one := []bundleinfo.Warning{{Code: string(warnPromQLSeriesEmpty), Message: "m"}}
	huge := []bundleinfo.Warning{{Code: string(warnPromQLSeriesEmpty), Message: strings.Repeat("x", int(defaults.MaxBundleInfoBytes))}}

	tests := []struct {
		name     string
		info     *bundleinfo.BundleInfo
		warnings []bundleinfo.Warning
		want     []bundleinfo.Warning
	}{
		{name: "no warnings", info: base(1, 8), warnings: nil, want: nil},
		{name: "fits", info: base(1, 8), warnings: one, want: one},
		{name: "warnings alone push it over the limit", info: base(1, 8), warnings: huge, want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.info.Warnings = []bundleinfo.Warning{{Code: "STALE", Message: "stale"}}
			withRecordedWarnings(tt.info, tt.warnings)
			if !reflect.DeepEqual(tt.info.Warnings, tt.want) {
				t.Errorf("Warnings = %v, want %v", tt.info.Warnings, tt.want)
			}
			if _, err := bundleinfo.Write(context.Background(), t.TempDir(), tt.info); err != nil {
				t.Errorf("Write after withRecordedWarnings: %v", err)
			}
		})
	}
}

// TestWithRecordedWarningsCountsTheHeader requires the size check to count
// both the apiVersion and the kind that bundleinfo.Write adds: the fixture is
// one byte over the limit with both and fits without either one, so dropping
// either from the check lets warnings through that the write then rejects.
func TestWithRecordedWarningsCountsTheHeader(t *testing.T) {
	newInfo := func() *bundleinfo.BundleInfo {
		return &bundleinfo.BundleInfo{
			Build:  bundleinfo.Build{Deployer: "helm", Recipe: bundleinfo.Recipe{Path: RecipeFileName, Digest: "sha256:0"}},
			Layout: bundleinfo.Layout{Entrypoint: "deploy.sh"},
		}
	}
	size := func(messageLen int, apiVersion, kind bool) int64 {
		info := newInfo()
		info.Warnings = []bundleinfo.Warning{{Code: string(warnPromQLSeriesEmpty), Message: strings.Repeat("x", messageLen)}}
		if apiVersion {
			info.APIVersion = header.StableGroupVersion
		}
		if kind {
			info.Kind = string(header.KindBundleInfo)
		}
		data, err := serializer.MarshalYAMLDeterministic(info)
		if err != nil {
			t.Fatal(err)
		}
		return int64(len(data))
	}
	const probe = 1024
	messageLen := probe + int(defaults.MaxBundleInfoBytes+1-size(probe, true, true))
	if got := size(messageLen, true, true); got != defaults.MaxBundleInfoBytes+1 {
		t.Fatalf("fixture: record with apiVersion and kind = %d bytes, want exactly %d", got, defaults.MaxBundleInfoBytes+1)
	}
	for _, c := range []struct {
		name             string
		apiVersion, kind bool
	}{{"without apiVersion", false, true}, {"without kind", true, false}} {
		if got := size(messageLen, c.apiVersion, c.kind); got > defaults.MaxBundleInfoBytes {
			t.Fatalf("fixture: record %s = %d bytes, want at most %d", c.name, got, defaults.MaxBundleInfoBytes)
		}
	}

	info := newInfo()
	withRecordedWarnings(info, []bundleinfo.Warning{{Code: string(warnPromQLSeriesEmpty), Message: strings.Repeat("x", messageLen)}})
	if info.Warnings != nil {
		t.Errorf("Warnings recorded (%d) for a record that exceeds the limit once apiVersion and kind are added", len(info.Warnings))
	}
	if _, err := bundleinfo.Write(context.Background(), t.TempDir(), info); err != nil {
		t.Errorf("Write after withRecordedWarnings: %v", err)
	}
}

// TestRecordWarningsEscapesControlAndBidiCharacters requires recorded text to
// go through sanitizeWarningText, not a plain trim: control and bidi
// characters in a message or component are escaped, never written.
func TestRecordWarningsEscapesControlAndBidiCharacters(t *testing.T) {
	got := recordWarnings([]bundleinfo.Warning{{
		Code:      string(warnPromQLSeriesEmpty),
		Component: "comp\u202e\x1b",
		Message:   " no series\x1b[31m\u202eevil\u200b\n ",
	}})
	want := []bundleinfo.Warning{{
		Code:      string(warnPromQLSeriesEmpty),
		Component: `comp\u202e\x1b`,
		Message:   `no series\x1b[31m\u202eevil\u200b`,
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("recordWarnings() = %+v, want %+v", got, want)
	}
}

func TestAppendWarningKeepsConsoleTextAndAlignment(t *testing.T) {
	r := &bundleRun{DefaultBundler: &DefaultBundler{}}
	r.appendWarning(warnPromQLSeriesEmpty, "srv", "no series")
	r.appendWarning(warnStorageClassUnresolved, "c", "Warning: already prefixed")
	r.appendWarningText(warnUpgradeGuidanceUnavailable, "", "stable text", "stable text: error detail")

	wantConsole := []string{
		"Warning: no series",
		"Warning: already prefixed",
		"Warning: stable text: error detail",
	}
	wantRecords := []bundleinfo.Warning{
		{Code: string(warnPromQLSeriesEmpty), Component: "srv", Message: "no series"},
		{Code: string(warnStorageClassUnresolved), Component: "c", Message: "Warning: already prefixed"},
		{Code: string(warnUpgradeGuidanceUnavailable), Message: "stable text"},
	}
	if !slices.Equal(r.warnings, wantConsole) {
		t.Errorf("warnings = %q, want %q", r.warnings, wantConsole)
	}
	if !reflect.DeepEqual(r.warningRecords, wantRecords) {
		t.Errorf("warningRecords = %+v, want %+v", r.warningRecords, wantRecords)
	}
}

// recordWant is one warning a test expects a run to record. An empty message
// means the record repeats its console warning without the Warning: prefix.
type recordWant struct {
	code      warningCode
	component string
	message   string
}

// wantRecordedWarnings fails t unless r recorded exactly want, in order, each
// record carrying its code and component and aligned with its console line.
func wantRecordedWarnings(t *testing.T, r *bundleRun, want ...recordWant) {
	t.Helper()
	if len(r.warningRecords) != len(want) || len(r.warnings) != len(want) {
		t.Fatalf("recorded %d warnings for %d console warnings, want %d: %+v", len(r.warningRecords), len(r.warnings), len(want), r.warningRecords)
	}
	for i, w := range want {
		got := r.warningRecords[i]
		if got.Code != string(w.code) || got.Component != w.component {
			t.Errorf("record %d = {%s %q}, want {%s %q}", i, got.Code, got.Component, w.code, w.component)
		}
		wantMessage := w.message
		if wantMessage == "" {
			wantMessage = strings.TrimPrefix(r.warnings[i], warningNotePrefix)
		}
		if got.Message != wantMessage {
			t.Errorf("record %d message = %q, want %q", i, got.Message, wantMessage)
		}
	}
}

// wantRecordFor fails t unless every console warning containing substr is
// recorded under code and component, aligned with its console line.
func wantRecordFor(t *testing.T, r *bundleRun, substr string, code warningCode, component string) {
	t.Helper()
	if len(r.warningRecords) != len(r.warnings) {
		t.Fatalf("recorded %d warnings for %d console warnings", len(r.warningRecords), len(r.warnings))
	}
	found := false
	for i, w := range r.warnings {
		if !strings.Contains(w, substr) {
			continue
		}
		found = true
		got := r.warningRecords[i]
		if got.Code != string(code) || got.Component != component {
			t.Errorf("record for %q = {%s %q}, want {%s %q}", substr, got.Code, got.Component, code, component)
		}
		if want := strings.TrimPrefix(w, warningNotePrefix); got.Message != want {
			t.Errorf("record message = %q, want %q", got.Message, want)
		}
	}
	if !found {
		t.Fatalf("no console warning contains %q: %v", substr, r.warnings)
	}
}

// checkRecordedWarnings holds a rendered bundle's record to its console notes:
// warnings are recorded exactly when the console shows some, never more of
// them, only cataloged codes, and each stock message unchanged by
// sanitizing, except where a code's record text differs by design. The stock render golden calls it for every leaf.
func checkRecordedWarnings(ctx context.Context, t *testing.T, notes []string, dir string) {
	t.Helper()
	info, err := bundleinfo.Read(ctx, dir)
	if err != nil {
		t.Errorf("read %s: %v", bundleinfo.FileName, err)
		return
	}
	var console []string
	for _, n := range notes {
		if strings.HasPrefix(n, warningNotePrefix) {
			console = append(console, strings.TrimPrefix(n, warningNotePrefix))
		}
	}
	if len(console) == 0 && len(info.Warnings) != 0 {
		t.Errorf("record carries %d warnings for a run without warnings", len(info.Warnings))
	}
	if len(console) != 0 && len(info.Warnings) == 0 {
		t.Errorf("run printed %d warnings but the record carries none", len(console))
	}
	distinct := map[string]bool{}
	for _, c := range console {
		distinct[c] = true
	}
	if len(info.Warnings) != len(distinct) {
		t.Errorf("record carries %d warnings for %d distinct console warnings", len(info.Warnings), len(distinct))
	}
	matched := map[string]bool{}
	for _, w := range info.Warnings {
		code := warningCode(w.Code)
		if _, ok := warningCatalog[code]; !ok {
			t.Errorf("record carries uncataloged code %s", w.Code)
			continue
		}
		if code == warnValidationWarning {
			t.Errorf("a stock check reported %s; give it its own code in builtInValidationCodes", code)
		}
		// These codes' record text deliberately differs from the console.
		if slices.Contains([]warningCode{warnValidationWarning, warnUpgradeGuidanceUnavailable, warnToolkitHardeningExcluded}, code) {
			continue
		}
		if !distinct[w.Message] {
			t.Errorf("record message for %s is not the console text unchanged: %q", w.Code, w.Message)
			continue
		}
		if matched[w.Message] {
			t.Errorf("console warning %q is recorded more than once", w.Message)
		}
		matched[w.Message] = true
	}
}

func TestUpgradeGuidanceUnavailableWarningKeepsErrorOutOfRecord(t *testing.T) {
	record, console := upgradeGuidanceUnavailableWarning(stderrors.New("open /tmp/run-8f3a/upgrades.yaml: no such file"))
	if strings.Contains(record, "run-8f3a") || strings.Contains(record, "no such file") {
		t.Errorf("record message carries the error text: %q", record)
	}
	if !strings.HasPrefix(console, record) || !strings.Contains(console, "no such file") {
		t.Errorf("console message = %q, want the record text followed by the error", console)
	}
	again, _ := upgradeGuidanceUnavailableWarning(stderrors.New("a different error"))
	if again != record {
		t.Errorf("record message varies with the error: %q vs %q", again, record)
	}
}
