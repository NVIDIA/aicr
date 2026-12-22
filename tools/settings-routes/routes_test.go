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
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const testTable = `
groups: [mirror, kwok-git, signing]
routes:
  - keys: [testing_tools.gitea_image]
    groups: [kwok-git]
  - keys: [mirror.**]
    groups: [mirror]
  - keys: [mirror.images.*.image]
    groups: [signing]
  - keys: [linting.**]
    groups: []
`

func mustTable(t *testing.T) *Table {
	t.Helper()
	tbl, err := ParseTable([]byte(testTable))
	if err != nil {
		t.Fatalf("ParseTable: %v", err)
	}
	return tbl
}

func TestMatchKey(t *testing.T) {
	tests := []struct {
		pattern, key string
		want         bool
	}{
		{"a.b", "a.b", true},
		{"a.b", "a.b.c", false},
		{"a.b.c", "a.b", false},
		{"a.*", "a.b", true},
		{"a.*", "a.b.c", false},
		{"a.**", "a.b.c", true},
		{"a.**", "a", false},
		{"a.*.c", "a.0.c", true},
		{"a.*.c", "a.0.d", false},
	}
	for _, tt := range tests {
		t.Run(tt.pattern+"~"+tt.key, func(t *testing.T) {
			if got := matchKey(tt.pattern, tt.key); got != tt.want {
				t.Errorf("matchKey(%q, %q) = %v, want %v", tt.pattern, tt.key, got, tt.want)
			}
		})
	}
}

func TestParseTableRejects(t *testing.T) {
	tests := []struct {
		name, src string
	}{
		{"no groups", "routes: []"},
		{"repeated group", "groups: [a, a]"},
		{"empty group name", "groups: [\"\"]"},
		{"undeclared group", "groups: [a]\nroutes:\n  - keys: [x]\n    groups: [b]"},
		{"route without keys", "groups: [a]\nroutes:\n  - groups: [a]"},
		{"empty segment", "groups: [a]\nroutes:\n  - keys: [x..y]\n    groups: [a]"},
		{"inner double star", "groups: [a]\nroutes:\n  - keys: [x.**.y]\n    groups: [a]"},
		{"second document", "groups: [a]\n---\ngroups: [b]"},
		{"malformed second document", "groups: [a]\n---\ngroups: ["},
		{"omitted groups", "groups: [a]\nroutes:\n  - keys: [x]"},
		{"null groups", "groups: [a]\nroutes:\n  - keys: [x]\n    groups:"},
		{"unknown field", "groups: [a]\nroute: []"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParseTable([]byte(tt.src)); err == nil {
				t.Errorf("ParseTable accepted %q", tt.src)
			}
		})
	}
}

func TestClassify(t *testing.T) {
	tbl := mustTable(t)
	const base = `
testing_tools:
  gitea_image: gitea:1
  kind: v1
mirror:
  images:
    - version: v1
      image: img:1
linting:
  yamllint: "1.0"
`
	tests := []struct {
		name      string
		head      string
		wantAll   bool
		wantGroup []string
	}{
		{"no change", base, false, []string{}},
		{"routed key", strings.Replace(base, "gitea:1", "gitea:2", 1), false, []string{"kwok-git"}},
		{"key read by no routed workflow", strings.Replace(base, `"1.0"`, `"1.1"`, 1), false, []string{}},
		{"union of overlapping routes", strings.Replace(base, "img:1", "img:2", 1), false, []string{"mirror", "signing"}},
		{"unrouted key runs all", strings.Replace(base, "kind: v1", "kind: v2", 1), true, []string{"kwok-git", "mirror", "signing"}},
		{"deleted key runs all", strings.Replace(base, "  gitea_image: gitea:1\n", "", 1), true, []string{"kwok-git", "mirror", "signing"}},
		{"added routed key", base + "  yamlfmt: \"2\"\n", false, []string{}},
		{"added unrouted key runs all", base + "quality:\n  coverage: 80\n", true, []string{"kwok-git", "mirror", "signing"}},
		{"added empty section runs all", base + "quality: {}\n", true, []string{"kwok-git", "mirror", "signing"}},
		{"type change is a change", strings.Replace(base, `"1.0"`, `1.0`, 1), false, []string{}},
		// The same entries keyed "0" instead of listed: the shape changed, so
		// every old key is deleted and everything runs.
		{"list becomes a map", strings.Replace(base, "    - version: v1\n      image: img:1\n",
			"    \"0\":\n      version: v1\n      image: img:1\n", 1), true, []string{"kwok-git", "mirror", "signing"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := Classify(tbl, []byte(base), []byte(tt.head))
			if err != nil {
				t.Fatalf("Classify: %v", err)
			}
			if res.All != tt.wantAll || !slices.Equal(res.Groups, tt.wantGroup) {
				t.Errorf("got all=%v groups=%v, want all=%v groups=%v (reasons %v)",
					res.All, res.Groups, tt.wantAll, tt.wantGroup, res.Reasons)
			}
			if tt.head != base && len(res.Reasons) == 0 {
				t.Errorf("a change produced no reason")
			}
		})
	}
}

func TestClassifyRejectsMalformed(t *testing.T) {
	tbl := mustTable(t)
	for name, head := range map[string]string{
		"second document":  "a: 1\n---\na: 2\n",
		"bad second doc":   "a: 1\n---\na: [\n",
		"duplicate key":    "a: 1\na: 2\n",
		"nested duplicate": "a:\n  b: 1\n  b: 1\n",
		"dotted key":       "a: 1\na.b: 1\n",
		"bracketed key":    "a:\n  \"[0]\": 1\n",
		"alias cycle":      "a: &x [*x]\n",
		"alias expansion":  aliasBomb(),
		"too many empties": "a:\n" + strings.Repeat("  - []\n", maxLeaves+1),
		"empty-map bomb":   strings.Replace(aliasBomb(), "[x]", "{}", 1),
		// An empty root key would overwrite testing_tools.gitea_image. An
		// alias or merge key would hide the key a YAML reader resolves.
		"empty root key": "testing_tools:\n  gitea_image: g2\n\"\":\n  testing_tools:\n    gitea_image: g1\n",
		"alias key":      "x: &k testing_tools\n*k : 1\n",
		"merge key":      "base: &b\n  gitea_image: g1\ntesting_tools:\n  <<: *b\n",
		"complex key":    "? [a]\n: 1\n",
	} {
		if _, err := Classify(tbl, []byte("a: 1\n"), []byte(head)); err == nil {
			t.Errorf("Classify accepted a head with a %s", name)
		}
	}
	if _, err := Classify(tbl, []byte("a: [1"), []byte("a: 1")); err == nil {
		t.Error("Classify accepted a malformed base")
	}
	if _, err := Classify(tbl, []byte("a: 1"), []byte("a: [1")); err == nil {
		t.Error("Classify accepted a malformed head")
	}
}

func TestApplySelfChange(t *testing.T) {
	tbl := mustTable(t)
	tests := []struct {
		name    string
		files   []string
		wantAll bool
	}{
		{"unrelated files", []string{".settings.yaml", "pkg/mirror/x.go"}, false},
		{"routing table", []string{tablePath}, true},
		{"the tool", []string{toolDir + "routes.go"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := &Result{Groups: []string{}}
			applySelfChange(tbl, res, tt.files)
			if res.All != tt.wantAll {
				t.Errorf("all = %v, want %v", res.All, tt.wantAll)
			}
			if tt.wantAll && len(res.Groups) != len(tbl.Groups) {
				t.Errorf("groups = %v, want every group", res.Groups)
			}
		})
	}
}

func TestDeadPatternsAndUnmatched(t *testing.T) {
	tbl := mustTable(t)
	settings := []byte("testing_tools:\n  gitea_image: g\n  kind: k\n")
	dead, err := DeadPatterns(tbl, settings)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"linting.**", "mirror.**", "mirror.images.*.image"}; !slices.Equal(dead, want) {
		t.Errorf("DeadPatterns = %v, want %v", dead, want)
	}
	unmatched, err := Unmatched(tbl, settings)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"testing_tools.kind"}; !slices.Equal(unmatched, want) {
		t.Errorf("Unmatched = %v, want %v", unmatched, want)
	}
}

func TestWriteGitHubOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "out")
	// GITHUB_OUTPUT is shared by the job's steps, so earlier lines must stay.
	if err := os.WriteFile(path, []byte("prior=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := appendGitHubOutput(path, map[string]any{"all": false, "groups": []string{"kwok-git"}}, []string{"all", "groups"}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "prior=1\nall=false\ngroups=[\"kwok-git\"]\n"; string(got) != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func readRepoFile(t *testing.T, rel string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return data
}

// TestRepoTable checks the committed table against the committed settings: it
// parses, every pattern still names a key, and every key has a route.
func TestRepoTable(t *testing.T) {
	tbl, err := ParseTable(readRepoFile(t, tablePath))
	if err != nil {
		t.Fatalf("ParseTable(%s): %v", tablePath, err)
	}
	settings := readRepoFile(t, settingsPath)
	dead, err := DeadPatterns(tbl, settings)
	if err != nil {
		t.Fatal(err)
	}
	if len(dead) > 0 {
		t.Errorf("route patterns in %s match no key in %s; update or remove them: %v", tablePath, settingsPath, dead)
	}
	unmatched, err := Unmatched(tbl, settings)
	if err != nil {
		t.Fatal(err)
	}
	if len(unmatched) > 0 {
		t.Errorf("keys in %s have no route in %s; add each to the route of the workflows that read it, or to a groups: [] route: %v",
			settingsPath, tablePath, unmatched)
	}
}

// TestRepoTableAcceptance replays the two .settings.yaml changes from #4274
// that motivated routing (#4281).
func TestRepoTableAcceptance(t *testing.T) {
	tbl, err := ParseTable(readRepoFile(t, tablePath))
	if err != nil {
		t.Fatal(err)
	}
	base, err := os.ReadFile(filepath.Join("testdata", "pr4274-base.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, head string
		want       []string
	}{
		// 0462e038f: only the Gitea pin moved. The Git-backed KWOK cells must
		// run; the other KWOK cells need not.
		{"gitea only", "pr4274-gitea-head.yaml", []string{"kwok-git"}},
		// d930457ec moved the Argo CD chart, its Redis image and the Gitea
		// pin together, so it selects the readiness regression and the Argo CD
		// and Git-backed KWOK cells.
		{"argo cd chart", "pr4274-argocd-head.yaml", []string{"argocd-readiness", "kwok-argocd", "kwok-git"}},
	}
	t.Run("new pin in a routed section runs all", func(t *testing.T) {
		// A map wildcard such as testing.component_test.* would route this
		// key to no group; a pin nobody has routed must run everything.
		head := strings.Replace(string(base), "  component_test:\n", "  component_test:\n    new_tool_version: v1\n", 1)
		if head == string(base) {
			t.Fatal("fixture no longer has a testing.component_test section")
		}
		res, err := Classify(tbl, base, []byte(head))
		if err != nil {
			t.Fatal(err)
		}
		if !res.All {
			t.Errorf("a new pin selected groups=%v, want every group", res.Groups)
		}
	})
	t.Run("argo cd chart alone", func(t *testing.T) {
		// The Redis pin also selects kwok-argocd. Isolate the chart to
		// verify the KWOK and readiness routes independently of Redis.
		head := strings.Replace(string(base), "argocd_chart: '9.7.1'", "argocd_chart: '10.20.6'", 1)
		if head == string(base) {
			t.Fatal("fixture no longer pins argocd_chart '9.7.1'")
		}
		res, err := Classify(tbl, base, []byte(head))
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"argocd-readiness", "kwok-argocd"}; res.All || !slices.Equal(res.Groups, want) {
			t.Errorf("got all=%v groups=%v, want groups=%v", res.All, res.Groups, want)
		}
	})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			head, err := os.ReadFile(filepath.Join("testdata", tt.head))
			if err != nil {
				t.Fatal(err)
			}
			res, err := Classify(tbl, base, head)
			if err != nil {
				t.Fatal(err)
			}
			if res.All || !slices.Equal(res.Groups, tt.want) {
				t.Errorf("got all=%v groups=%v, want groups=%v (reasons %v)", res.All, res.Groups, tt.want, res.Reasons)
			}
		})
	}
}

func TestRun(t *testing.T) {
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
	lintBase := write("lint-base.yaml", "linting:\n  yamllint: \"1\"\n")
	lintHead := write("lint-head.yaml", "linting:\n  yamllint: \"2\"\n")
	unrelated := write("unrelated.txt", ".settings.yaml\npkg/mirror/x.go\n")
	self := write("self.txt", ".settings.yaml\n"+tablePath+"\n")

	tests := []struct {
		name, base, head, changed, wantOut string
		wantErr                            bool
	}{
		{"routed change", base, head, "", "all=false\ngroups=[\"kwok-git\"]\n", false},
		{"unrelated changed files", base, head, unrelated, "all=false\ngroups=[\"kwok-git\"]\n", false},
		{"routing table changed", base, head, self, "all=true\ngroups=[\"kwok-git\",\"mirror\",\"signing\"]\n", false},
		// Workflows test groups with fromJSON, so no group is [], never null.
		{"no group selected", lintBase, lintHead, "", "all=false\ngroups=[]\n", false},
		{"missing changed-files list", base, head, filepath.Join(dir, "absent"), "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "gh")
			var w strings.Builder
			err := run(&w, options{table: table, base: tt.base, head: tt.head, changedFiles: tt.changed, ghOutput: out})
			if (err != nil) != tt.wantErr {
				t.Fatalf("run error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			got, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tt.wantOut {
				t.Errorf("github output = %q, want %q", got, tt.wantOut)
			}
			if !strings.Contains(w.String(), "all=") {
				t.Errorf("stdout lacks the summary line: %q", w.String())
			}
		})
	}

	t.Run("needs base and head", func(t *testing.T) {
		if err := run(io.Discard, options{table: table, base: base}); err == nil {
			t.Error("run accepted a missing -head")
		}
	})
	t.Run("missing table", func(t *testing.T) {
		if err := run(io.Discard, options{table: filepath.Join(dir, "absent"), base: base, head: head}); err == nil {
			t.Error("run accepted a missing table")
		}
	})
	t.Run("oversized input", func(t *testing.T) {
		big := write("big.yaml", "a: "+strings.Repeat("x", maxInput)+"\n")
		if err := run(io.Discard, options{table: table, base: big, head: head}); err == nil {
			t.Error("run accepted an input over the limit")
		}
	})
}

func TestRunCheck(t *testing.T) {
	t.Chdir(filepath.Join("..", ".."))
	var w strings.Builder
	if err := run(&w, options{table: tablePath, check: true}); err != nil {
		t.Fatalf("-check on the committed table: %v", err)
	}
	if !strings.Contains(w.String(), "0 keys have no route") {
		t.Errorf("unexpected -check output: %q", w.String())
	}

	partial := filepath.Join(t.TempDir(), "partial.yaml")
	if err := os.WriteFile(partial, []byte("groups: [a]\nroutes:\n  - keys: [linting.yamllint]\n    groups: [a]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(io.Discard, options{table: partial, check: true}); err == nil || !strings.Contains(err.Error(), "keys with no route") {
		t.Errorf("-check on a table missing routes: err = %v, want a no-route error", err)
	}

	stale := filepath.Join(t.TempDir(), "stale.yaml")
	if err := os.WriteFile(stale, []byte("groups: [a]\nroutes:\n  - keys: [no_such.key]\n    groups: [a]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The fixture also leaves every real key unrouted, so a bare error would
	// pass even if -check stopped reporting stale patterns.
	err := run(io.Discard, options{table: stale, check: true})
	if err == nil || !strings.Contains(err.Error(), "route patterns match no key: no_such.key") {
		t.Errorf("-check on a stale pattern: err = %v, want it to name no_such.key", err)
	}
}

func TestRunReplay(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	table := filepath.Join(t.TempDir(), "table.yaml")
	if err := os.WriteFile(table, []byte(testTable), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	t.Chdir(repo)
	gitT := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", slices.Concat([]string{"-c", "user.name=test", "-c", "user.email=test@example.com",
			"-c", "commit.gpgsign=false"}, args)...)
		// A contributor's global config (tag.gpgSign, hooks) must not leak in.
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	commit := func(body, msg string) {
		t.Helper()
		if err := os.WriteFile(settingsPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		gitT("add", settingsPath)
		gitT("commit", "-q", "-m", msg)
	}
	gitT("init", "-q")
	commit("testing_tools:\n  gitea_image: g1\n  kind: k1\n", "add settings")
	commit("testing_tools:\n  gitea_image: g2\n  kind: k1\n", "bump gitea")
	commit("testing_tools:\n  gitea_image: g2\n  kind: k2\n", "bump kind")
	// A tool edit under a non-ASCII name still counts as a routing change.
	if err := os.MkdirAll(toolDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(toolDir+"café.go", []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitT("add", toolDir)
	commit("testing_tools:\n  gitea_image: g3\n  kind: k2\n", "bump gitea with a tool edit")
	gitT("tag", "before-removal")
	gitT("rm", "-q", settingsPath)
	gitT("commit", "-q", "-m", "remove settings")
	// Re-adding has a parent, unlike the root commit that first added it.
	commit("testing_tools:\n  gitea_image: g3\n  kind: k2\n", "re-add settings")

	var w strings.Builder
	if err := run(&w, options{table: table, replay: "HEAD"}); err != nil {
		t.Fatalf("replay: %v", err)
	}
	out := w.String()
	for _, want := range []string{
		"all=true groups=kwok-git,mirror,signing  bump kind",
		"all=false groups=kwok-git  bump gitea",
		"all=true groups=mirror,kwok-git,signing  add settings",
		".settings.yaml: added, runs all",
		"all=true groups=kwok-git,mirror,signing  bump gitea with a tool edit",
		"all=true groups=mirror,kwok-git,signing  remove settings",
		".settings.yaml: deleted, runs all",
		"all=true groups=mirror,kwok-git,signing  re-add settings\n    .settings.yaml: added, runs all",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("replay output lacks %q:\n%s", want, out)
		}
	}

	// An added file is validated like any classified head.
	bad := filepath.Join(t.TempDir(), "bad")
	gitT("init", "-q", bad)
	t.Chdir(bad)
	commit("a: 1\n---\na: 2\n", "add two documents")
	if err := run(io.Discard, options{table: table, replay: "HEAD"}); err == nil {
		t.Error("replay accepted an added .settings.yaml with two documents")
	}
	t.Chdir(repo)

	// In a depth-one clone the head commit has no parent, but the file
	// existed before it: replay must fail rather than report an addition.
	shallow := filepath.Join(t.TempDir(), "shallow")
	gitT("clone", "-q", "--depth", "1", "--branch", "before-removal", "file://"+repo, shallow)
	t.Chdir(shallow)
	err := run(io.Discard, options{table: table, replay: "HEAD"})
	if err == nil || !strings.Contains(err.Error(), "shallow clone") {
		t.Errorf("replay in a shallow clone: err = %v, want a shallow-clone error", err)
	}
}

// TestRunReplaySignedHistory replays SSH-signed commits with
// log.showSignature set, which makes git log print signature lines on stdout
// unless replay passes --no-show-signature.
func TestRunReplaySignedHistory(t *testing.T) {
	for _, bin := range []string{"git", "ssh-keygen"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}
	table := filepath.Join(t.TempDir(), "table.yaml")
	if err := os.WriteFile(table, []byte(testTable), 0o600); err != nil {
		t.Fatal(err)
	}
	keys := t.TempDir()
	key := filepath.Join(keys, "key")
	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v\n%s", err, out)
	}
	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	allowed := filepath.Join(keys, "allowed_signers")
	if err := os.WriteFile(allowed, append([]byte("test@example.com "), pub...), 0o600); err != nil {
		t.Fatal(err)
	}

	// Applies to replay's own git calls too, as a contributor's config would.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	config := [][2]string{
		{"user.name", "test"},
		{"user.email", "test@example.com"},
		{"gpg.format", "ssh"},
		{"user.signingkey", key},
		{"gpg.ssh.allowedSignersFile", allowed},
		{"commit.gpgsign", "true"},
		{"log.showSignature", "true"},
	}
	t.Setenv("GIT_CONFIG_COUNT", fmt.Sprint(len(config)))
	for i, kv := range config {
		t.Setenv(fmt.Sprintf("GIT_CONFIG_KEY_%d", i), kv[0])
		t.Setenv(fmt.Sprintf("GIT_CONFIG_VALUE_%d", i), kv[1])
	}

	t.Chdir(t.TempDir())
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	for _, c := range []struct{ body, msg string }{
		{"testing_tools:\n  gitea_image: g1\n", "add settings"},
		{"testing_tools:\n  gitea_image: g2\n", "bump gitea"},
	} {
		if err := os.WriteFile(settingsPath, []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", settingsPath)
		git("commit", "-q", "-m", c.msg)
	}

	var w strings.Builder
	if err := run(&w, options{table: table, replay: "HEAD"}); err != nil {
		t.Fatalf("replay of signed history: %v", err)
	}
	if !strings.Contains(w.String(), "all=false groups=kwok-git  bump gitea") {
		t.Errorf("replay output lacks the gitea bump:\n%s", w.String())
	}
}

// aliasBomb returns a small document whose aliases expand to 8^7 leaves.
func aliasBomb() string {
	var b strings.Builder
	b.WriteString("a0: &a0 [x]\n")
	for i := 1; i <= 7; i++ {
		fmt.Fprintf(&b, "a%d: &a%d [", i, i)
		for j := 0; j < 8; j++ {
			if j > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "*a%d", i-1)
		}
		b.WriteString("]\n")
	}
	return b.String()
}

func TestLeavesAllowsExactlyMaxLeaves(t *testing.T) {
	doc := "a:\n" + strings.Repeat("  - []\n", maxLeaves)
	leaves, err := Leaves([]byte(doc))
	if err != nil {
		t.Fatalf("Leaves rejected exactly %d keys: %v", maxLeaves, err)
	}
	if len(leaves) != maxLeaves {
		t.Errorf("got %d keys, want %d", len(leaves), maxLeaves)
	}
}

// TestLeavesReusedAnchor checks that an anchor referenced twice, side by side,
// is not mistaken for a cycle.
func TestLeavesReusedAnchor(t *testing.T) {
	leaves, err := Leaves([]byte("a: &x {k: 1}\nb: *x\nc: *x\n"))
	if err != nil {
		t.Fatalf("Leaves rejected a reused anchor: %v", err)
	}
	for _, k := range []string{"a.k", "b.k", "c.k"} {
		if _, ok := leaves[k]; !ok {
			t.Errorf("leaves lack %s: %v", k, leaves)
		}
	}
}
