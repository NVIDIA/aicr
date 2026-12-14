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

package main

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestGlobRegexp(t *testing.T) {
	tests := []struct {
		pattern, path string
		want          bool
	}{
		{"tools/common", "tools/common", true},
		{"tools/common", "tools/common/x", false},
		{"**.md", "README.md", true},
		{"**.md", "docs/a/b.md", true},
		{"docs/**", "docs/a/b.md", true},
		{"docs/**", "pkg/docs/a", false},
		{"*.go", "main.go", true},
		{"*.go", "pkg/main.go", false},
		{"pkg/bundler/**", "pkg/bundler/x/y.go", true},
		{"**/migrate.sql", "migrate.sql", true},
		{"**/migrate.sql", "db/v1/migrate.sql", true},
		{".settings.yaml", "xsettings.yaml", false},
	}
	for _, tt := range tests {
		t.Run(tt.pattern+"~"+tt.path, func(t *testing.T) {
			re, err := globRegexp(tt.pattern)
			if err != nil {
				t.Fatal(err)
			}
			if got := re.MatchString(tt.path); got != tt.want {
				t.Errorf("%q vs %q = %v, want %v", tt.pattern, tt.path, got, tt.want)
			}
		})
	}
	for _, p := range []string{"", "a?b", "a+", "[ab]"} {
		if _, err := globRegexp(p); err == nil {
			t.Errorf("globRegexp(%q) accepted unsupported syntax", p)
		}
	}
}

func TestDecide(t *testing.T) {
	tbl := mustTable(t)
	const base = "testing_tools:\n  gitea_image: g1\n  kind: k1\noperator:\n  aicr_e2e:\n    - image: i1\n"
	gitea := strings.Replace(base, "g1", "g2", 1)
	paths := []string{"pkg/operator/**", "!**.md", ".settings.yaml"}

	tests := []struct {
		name     string
		changed  []string
		groups   []string
		head     string
		wantRun  bool
		wantFull bool
		want     []string
	}{
		{"settings unchanged", []string{"pkg/operator/a.go"}, []string{"operator"}, base, true, true, nil},
		{"another path triggers", []string{settingsPath, "pkg/operator/a.go"}, []string{"operator"}, gitea, true, true, nil},
		{"negated path does not trigger", []string{settingsPath, "pkg/operator/README.md"}, []string{"operator"}, gitea, false, false, nil},
		{"unmatched other file", []string{settingsPath, "pkg/recipe/a.go"}, []string{"operator"}, gitea, false, false, nil},
		{"pin read by the workflow", []string{settingsPath}, []string{"kwok-git"}, gitea, true, false, []string{"kwok-git"}},
		{"pin read by another group", []string{settingsPath}, []string{"operator"}, gitea, false, false, nil},
		{"only the workflow's groups are reported", []string{settingsPath}, []string{"operator", "signing"},
			strings.Replace(base, "i1", "i2", 1), true, false, []string{"operator", "signing"}},
		{"unrouted pin runs all", []string{settingsPath}, []string{"operator"}, strings.Replace(base, "k1", "k2", 1), true, true, nil},
		{"routing table edit runs all", []string{settingsPath, tablePath}, []string{"operator"}, gitea, true, true, nil},
		{"route action edit runs all", []string{settingsPath, actionDir + "action.yml"}, []string{"operator"}, gitea, true, true, nil},
		{"no pin changed", []string{settingsPath}, []string{"operator"}, base + "# comment\n", false, false, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, err := Decide(tbl, tt.changed, paths, tt.groups, []byte(base), []byte(tt.head))
			if err != nil {
				t.Fatal(err)
			}
			want := tt.want
			if want == nil {
				want = []string{}
			}
			if d.Run != tt.wantRun || d.Full != tt.wantFull || !slices.Equal(d.Groups, want) {
				t.Errorf("got run=%v full=%v groups=%v (%s), want run=%v full=%v groups=%v",
					d.Run, d.Full, d.Groups, d.Reason, tt.wantRun, tt.wantFull, want)
			}
			if d.Reason == "" {
				t.Error("decision has no reason")
			}
		})
	}
}

func TestDecideRejects(t *testing.T) {
	tbl := mustTable(t)
	y := []byte("a: 1\n")
	changed := []string{settingsPath}
	if _, err := Decide(tbl, changed, nil, nil, y, y); err == nil {
		t.Error("accepted a workflow with no groups")
	}
	if _, err := Decide(tbl, changed, nil, []string{"nope"}, y, y); err == nil {
		t.Error("accepted an undeclared group")
	}
	if _, err := Decide(tbl, []string{settingsPath, "x"}, []string{"a?"}, []string{"operator"}, y, y); err == nil {
		t.Error("accepted an unsupported path pattern")
	}
}

// TestDecideMixedChange is acceptance test 3 of #4281: a PR that moves the
// Gitea pin and changes operator code runs Operator E2E (its paths match)
// and the Git-backed KWOK cells (the pin), and nothing else in KWOK.
func TestDecideMixedChange(t *testing.T) {
	tbl, err := ParseTable(readRepoFile(t, tablePath))
	if err != nil {
		t.Fatal(err)
	}
	base, err := os.ReadFile(filepath.Join("testdata", "pr4274-base.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	head, err := os.ReadFile(filepath.Join("testdata", "pr4274-gitea-head.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	changed := []string{settingsPath, "pkg/operator/engine/argocd/application.go"}

	op, err := Decide(tbl, changed, []string{"pkg/operator/**", settingsPath}, []string{"operator"}, base, head)
	if err != nil {
		t.Fatal(err)
	}
	if !op.Run || !op.Full {
		t.Errorf("operator: run=%v full=%v (%s), want a full run", op.Run, op.Full, op.Reason)
	}

	kwokGroups := []string{"kwok", "kwok-git", "kwok-argocd", "kwok-flux"}
	kw, err := Decide(tbl, changed, []string{"kwok/**", "recipes/**", settingsPath}, kwokGroups, base, head)
	if err != nil {
		t.Fatal(err)
	}
	if !kw.Run || kw.Full || !slices.Equal(kw.Groups, []string{"kwok-git"}) {
		t.Errorf("kwok: run=%v full=%v groups=%v (%s), want only kwok-git", kw.Run, kw.Full, kw.Groups, kw.Reason)
	}

	nv, err := Decide(tbl, changed, []string{"recipes/components/nvsentinel/**", settingsPath}, []string{"nvsentinel"}, base, head)
	if err != nil {
		t.Fatal(err)
	}
	if nv.Run {
		t.Errorf("nvsentinel: run=true (%s), want skipped", nv.Reason)
	}
}

func TestRunDecide(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	table := write("table.yaml", testTable)
	base := write("base.yaml", "testing_tools:\n  gitea_image: g1\n")
	head := write("head.yaml", "testing_tools:\n  gitea_image: g2\n")
	changed := write("changed.txt", settingsPath+"\n")
	paths := write("paths.txt", "pkg/operator/**\n"+settingsPath+"\n")
	out := filepath.Join(dir, "gh")

	var w strings.Builder
	o := options{table: table, base: base, head: head, changedFiles: changed, ghOutput: out,
		decide: true, workflowPaths: paths, workflowGroups: "operator, kwok-git"}
	if err := run(&w, o); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if want := "run=true\nfull=false\ngroups=[\"kwok-git\"]\n"; string(got) != want {
		t.Errorf("github output = %q, want %q", got, want)
	}

	o.workflowPaths = ""
	if err := run(&w, o); err == nil {
		t.Error("-decide accepted a missing -workflow-paths")
	}
}

// TestRunDecideKeepsNameBytes guards file names read from -changed-files: a
// trailing space makes "x.md " fall outside the !**.md exclusion, so the
// workflow's own paths trigger a full run.
func TestRunDecideKeepsNameBytes(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	o := options{
		table:          write("table.yaml", testTable),
		base:           write("base.yaml", "testing_tools:\n  gitea_image: g1\n"),
		head:           write("head.yaml", "testing_tools:\n  gitea_image: g2\n"),
		changedFiles:   write("changed.txt", settingsPath+"\nkwok/notes.md \n"),
		workflowPaths:  write("paths.txt", "kwok/**\n!**.md\n"+settingsPath+"\n"),
		workflowGroups: "operator",
		ghOutput:       filepath.Join(dir, "gh"),
		decide:         true,
	}
	if err := run(io.Discard, o); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(o.ghOutput)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(got), "run=true\nfull=true\n") {
		t.Errorf("github output = %q, want a full run", got)
	}
}
