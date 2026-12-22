// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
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
	"bufio"
	"context"
	"errors"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// gitListTimeout bounds one `git ls-files` run.
const gitListTimeout = time.Minute

// imageReachingExcludes are the exclude entries of .grype.yaml that are not
// rooted with "./", which the image scans sharing that file apply as well.
var imageReachingExcludes = []string{"**/.terraform/**", "**/node_modules/**"}

// pathspecModeVars are the git environment variables that change how a
// pathspec is read. With GIT_LITERAL_PATHSPECS set, git takes ":(glob)x" as
// a file name and lists nothing.
var pathspecModeVars = []string{
	"GIT_LITERAL_PATHSPECS", "GIT_GLOB_PATHSPECS", "GIT_NOGLOB_PATHSPECS", "GIT_ICASE_PATHSPECS",
}

// TestScanExcludesRootBinaries fails when .gitignore ignores the binary of a
// main package by a literal name at the repository root and .grype.yaml does
// not exclude it. `make scan` runs `grype dir:.`, which catalogs ignored
// files too, so a stale build of such a binary fails the scan on the
// advisories of the Go that built it.
func TestScanExcludesRootBinaries(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	mains := mainPackageNames(t, root,
		gitListFiles(t, root, "--cached", "--others", "--exclude-standard"))
	excluded := grypeExcludes(t, filepath.Join(root, ".grype.yaml"))

	var checked []string
	for _, name := range rootIgnoredNames(t, filepath.Join(root, ".gitignore")) {
		if !mains[name] {
			continue
		}
		checked = append(checked, name)
		if !slices.Contains(excluded, "./"+name) {
			t.Errorf(".gitignore ignores the root binary %s, but .grype.yaml does not exclude it. "+
				"Add './%s' to its exclude list, or `make scan` fails on whatever advisories "+
				"a stale local build of it carries.", name, name)
		}
	}

	// Guards against a parse that silently finds nothing, which would pass
	// without having compared a single entry.
	if len(checked) == 0 {
		t.Fatal("no .gitignore root entry names a main package, so nothing was compared")
	}
	t.Logf("compared %d root binaries: %s", len(checked), strings.Join(checked, ", "))
}

// TestScanExcludesNoTrackedPath fails when an entry of .grype.yaml's exclude
// list hides a tracked or unignored file from `make scan`, when it is in a
// form this test does not translate to a git pathspec, or when it is a new
// entry that image scans would apply too.
func TestScanExcludesNoTrackedPath(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)
	entries := grypeExcludes(t, filepath.Join(root, ".grype.yaml"))
	if len(entries) == 0 {
		t.Fatal(".grype.yaml has no exclude entry, so nothing was compared")
	}

	// Guards against git reading the glob magic literally, which would leave
	// every listing below empty.
	if got := gitListFiles(t, root, "--cached", "--", ":(glob)**/[g]o.mod"); !slices.Contains(got, "go.mod") {
		t.Fatalf("the glob pathspec for go.mod listed %v, so git is not evaluating glob pathspecs", got)
	}

	for _, entry := range entries {
		if !strings.HasPrefix(entry, "./") && !slices.Contains(imageReachingExcludes, entry) {
			t.Errorf(".grype.yaml exclude entry %q is not rooted with './', so the image scans that "+
				"share .grype.yaml apply it too. Root it with './'.", entry)
			continue
		}
		specs, ok := excludePathspecs(entry)
		if !ok {
			t.Errorf(".grype.yaml exclude entry %q is in a form this test does not translate to a git "+
				"pathspec, so it cannot show that the entry hides no tracked file. Write it as "+
				"'./<path>' without braces, brackets or a trailing '/'.", entry)
			continue
		}
		args := append([]string{"--cached", "--others", "--exclude-standard", "--"}, specs...)
		if hidden := gitListFiles(t, root, args...); len(hidden) > 0 {
			t.Errorf(".grype.yaml excludes %s, which hides %s from the scan", entry, hidden[0])
		}
	}
}

// excludePathspecs returns the git glob pathspecs that together list every
// path the grype exclude entry hides in a scan of the repository root. A
// directory that matches hides everything beneath it, and grype matches the
// directory itself to a trailing "/**". It reports ok false for an entry not
// rooted with "./" or "**/", for a root with no path after it, and for an
// entry that git and grype read differently. Those are an entry with braces,
// one with a bracket expression, which grype lets match "/", and one with a
// trailing "/", which grype drops before matching.
func excludePathspecs(entry string) (specs []string, ok bool) {
	if strings.ContainsAny(entry, "{[") || strings.HasSuffix(entry, "/") {
		return nil, false
	}
	var spec string
	if rel, rooted := strings.CutPrefix(entry, "./"); rooted && rel != "" {
		spec = ":(glob)" + rel
	} else if rest, rooted := strings.CutPrefix(entry, "**/"); rooted && rest != "" {
		spec = ":(glob)" + entry
	} else {
		return nil, false
	}
	specs = []string{spec, spec + "/**"}
	if stem, trimmed := strings.CutSuffix(spec, "/**"); trimmed {
		specs = append(specs, stem)
	}
	return specs, true
}

// gitListFiles returns the repository-relative paths that `git ls-files`
// prints with args. It returns nil when git prints nothing.
func gitListFiles(t *testing.T, root string, args ...string) []string {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), gitListTimeout)
	defer cancel()

	// -z because a path may contain anything but NUL. The default listing
	// quotes such paths, which would not resolve as a filename.
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", root, "ls-files", "-z"}, args...)...)
	cmd.Env = slices.DeleteFunc(gitScanEnv(t), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return slices.Contains(pathspecModeVars, name)
	})
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		// Without stderr this reports only "exit status 128", which is the
		// same for a non-repository and a permission error.
		t.Fatalf("git ls-files in %s: %v (context: %v): %s",
			root, err, ctx.Err(), strings.TrimSpace(stderr.String()))
	}
	if len(out) == 0 {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
}

// mainPackageNames returns the names of the binaries that `go build` writes
// for the main packages among files, which are their directory names. A
// file excluded by a build constraint still counts, which can only add names.
func mainPackageNames(t *testing.T, root string, files []string) map[string]bool {
	t.Helper()

	fset := token.NewFileSet()
	names := make(map[string]bool)
	for _, rel := range files {
		// `go build` ignores _test.go files.
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") ||
			slices.ContainsFunc(strings.Split(path.Dir(rel), "/"), ignoredByGo) {

			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(root, rel), nil, parser.PackageClauseOnly)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			// Tracked, but deleted or replaced in the worktree and not yet staged.
			continue
		}
		if err != nil {
			t.Fatalf("parse package clause of %s: %v", rel, err)
		}
		if f.Name.Name == "main" {
			names[path.Base(path.Dir(rel))] = true
		}
	}
	if len(names) == 0 {
		t.Fatal("git ls-files yielded no main package")
	}
	return names
}

// ignoredByGo reports whether the go command skips a directory named dir
// when it matches package patterns.
func ignoredByGo(dir string) bool {
	if dir == "." {
		return false
	}
	return dir == "testdata" || strings.HasPrefix(dir, ".") || strings.HasPrefix(dir, "_")
}

// grypeExcludes returns the exclude list of the grype config at file.
func grypeExcludes(t *testing.T, file string) []string {
	t.Helper()

	data, err := os.ReadFile(file) //nolint:gosec // fixed repository path
	if err != nil {
		t.Fatalf("read %s: %v", file, err)
	}
	var cfg struct {
		Exclude []string `yaml:"exclude"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}
	return cfg.Exclude
}

// rootIgnoredNames returns the literal names that the .gitignore at file
// ignores at the repository root, as parseRootIgnoredNames reads them.
func rootIgnoredNames(t *testing.T, file string) []string {
	t.Helper()

	f, err := os.Open(file) //nolint:gosec // fixed repository path
	if err != nil {
		t.Fatalf("open %s: %v", file, err)
	}
	defer f.Close()
	return parseRootIgnoredNames(t, f)
}

// parseRootIgnoredNames returns the literal names that the .gitignore
// content r ignores at the repository root, such as "bom" for both "/bom"
// and "bom". Comments, negations, patterns with wildcards or escapes,
// directory-only patterns and nested paths are left out. Like git, it drops
// trailing spaces and keeps leading ones.
func parseRootIgnoredNames(t *testing.T, r io.Reader) []string {
	t.Helper()

	var names []string
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), " ")
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, "!") {
			continue
		}
		name := strings.TrimPrefix(line, "/")
		if name == "" || strings.ContainsAny(name, `/*?[\`) {
			continue
		}
		names = append(names, name)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read .gitignore content: %v", err)
	}
	return names
}

func TestParseRootIgnoredNames(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		"# comment",
		"/bom",
		"cleanup",
		"/health  ",
		"  /leading",
		"!/aicr",
		"bin/",
		"/bundle/",
		"tools/cleanup/cleanup",
		"/validators/*/performance",
		"*.test",
		"/aicr_*.tar.gz",
		`\#*\#`,
		"",
	}, "\n")
	got := parseRootIgnoredNames(t, strings.NewReader(content))
	if want := []string{"bom", "cleanup", "health"}; !slices.Equal(got, want) {
		t.Errorf("parseRootIgnoredNames = %v, want %v", got, want)
	}
}

func TestExcludePathspecs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		entry  string
		want   []string
		wantOK bool
	}{
		{"./bom", []string{":(glob)bom", ":(glob)bom/**"}, true},
		{"./bin/**", []string{":(glob)bin/**", ":(glob)bin/**/**", ":(glob)bin"}, true},
		{"./tools/*", []string{":(glob)tools/*", ":(glob)tools/*/**"}, true},
		{"**/node_modules/**", []string{
			":(glob)**/node_modules/**", ":(glob)**/node_modules/**/**", ":(glob)**/node_modules",
		}, true},
		{"./{a,b}", nil, false},
		{"./[i]nstall", nil, false},
		{"./tools[/]mdx", nil, false},
		{"./[[:alpha:]]nstall", nil, false},
		{"./go.mod/", nil, false},
		{"./**/go.mod/", nil, false},
		{"*/bom", nil, false},
		{"/performance", nil, false},
		{"performance", nil, false},
		{"./", nil, false},
		{"**/", nil, false},
	}
	for _, tt := range tests {
		got, ok := excludePathspecs(tt.entry)
		if !slices.Equal(got, tt.want) || ok != tt.wantOK {
			t.Errorf("excludePathspecs(%q) = %q, %v, want %q, %v", tt.entry, got, ok, tt.want, tt.wantOK)
		}
	}
}

func TestIgnoredByGo(t *testing.T) {
	t.Parallel()
	tests := []struct {
		dir  string
		want bool
	}{
		{".", false},
		{"tools", false},
		{"testdata", true},
		{".github", true},
		{"_scratch", true},
	}
	for _, tt := range tests {
		if got := ignoredByGo(tt.dir); got != tt.want {
			t.Errorf("ignoredByGo(%q) = %v, want %v", tt.dir, got, tt.want)
		}
	}
}
