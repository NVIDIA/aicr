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

// Command settings-routes decides which CI workflow groups a .settings.yaml
// change needs, from the routing table in .github/settings-routes.yaml.
//
// Usage:
//
//	settings-routes -base old.yaml -head new.yaml [-changed-files list.txt] [-github-output $GITHUB_OUTPUT]
//	settings-routes -check
//	settings-routes -replay <git-revision-range>
//
// Classification prints the selected groups and the reason for each changed
// key. With -github-output it also appends `all=<bool>` and `groups=<JSON
// array>` there. A change to the routing table or to this tool, named in
// -changed-files, selects every group.
//
// -check fails when a route pattern matches no key in .settings.yaml, which
// usually means a key was renamed under a route that no longer applies, and
// when a key in .settings.yaml has no route. Classification itself accepts a
// partial table: an unrouted changed key selects every group.
//
// -replay classifies every commit in the range that changed .settings.yaml,
// against its first parent, so a table edit can be checked against history
// before it is trusted.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"aicr.run/pkg/errors"
)

const (
	settingsPath = ".settings.yaml"
	tablePath    = ".github/settings-routes.yaml"
	toolDir      = "tools/settings-routes/"
	gitTimeout   = 30 * time.Second
	maxInput     = 1 << 20
)

func main() {
	var (
		table        = flag.String("table", tablePath, "routing table")
		base         = flag.String("base", "", "base .settings.yaml")
		head         = flag.String("head", "", "head .settings.yaml")
		changedFiles = flag.String("changed-files", "", "file listing the PR's changed paths, one per line")
		ghOutput     = flag.String("github-output", "", "append all= and groups= to this file")
		check        = flag.Bool("check", false, "fail when a route pattern matches no key in .settings.yaml or a key has no route")
		replay       = flag.String("replay", "", "classify each commit in this git revision range that changed .settings.yaml")
	)
	flag.Parse()

	if err := run(os.Stdout, *table, *base, *head, *changedFiles, *ghOutput, *check, *replay); err != nil {
		fmt.Fprintln(os.Stderr, "settings-routes:", err)
		os.Exit(1)
	}
}

func run(w io.Writer, tableFile, base, head, changedFiles, ghOutput string, check bool, replay string) error {
	t, err := loadTable(tableFile)
	if err != nil {
		return err
	}
	switch {
	case check:
		return runCheck(w, t)
	case replay != "":
		return runReplay(w, t, replay)
	case base == "" || head == "":
		return errors.New(errors.ErrCodeInvalidRequest, "need -base and -head, -check, or -replay")
	}

	baseData, err := readBounded(base)
	if err != nil {
		return err
	}
	headData, err := readBounded(head)
	if err != nil {
		return err
	}
	res, err := Classify(t, baseData, headData)
	if err != nil {
		return err
	}
	if changedFiles != "" {
		files, err := readLines(changedFiles)
		if err != nil {
			return err
		}
		applySelfChange(t, res, files)
	}
	printResult(w, res)
	if ghOutput != "" {
		return writeGitHubOutput(ghOutput, res)
	}
	return nil
}

// applySelfChange selects every group when a PR that changes .settings.yaml
// also edits the routing table or this tool, because the base table cannot
// vouch for a change to itself.
func applySelfChange(t *Table, res *Result, files []string) {
	for _, f := range files {
		if f == tablePath || strings.HasPrefix(f, toolDir) {
			res.All = true
			res.Groups = append([]string(nil), t.Groups...)
			slices.Sort(res.Groups)
			res.Reasons = append(res.Reasons, fmt.Sprintf("%s: routing changed, runs all", f))
		}
	}
}

func printResult(w io.Writer, res *Result) {
	for _, r := range res.Reasons {
		fmt.Fprintln(w, r)
	}
	fmt.Fprintf(w, "all=%t groups=%s\n", res.All, strings.Join(res.Groups, ","))
}

func writeGitHubOutput(path string, res *Result) (err error) {
	groups, err := json.Marshal(res.Groups)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "encode groups", err)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "open github output", err)
	}
	defer func() {
		if cerr := f.Close(); err == nil && cerr != nil {
			err = errors.Wrap(errors.ErrCodeInternal, "close github output", cerr)
		}
	}()
	if _, err = fmt.Fprintf(f, "all=%t\ngroups=%s\n", res.All, groups); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "write github output", err)
	}
	return nil
}

func runCheck(w io.Writer, t *Table) error {
	settings, err := readBounded(settingsPath)
	if err != nil {
		return err
	}
	dead, err := DeadPatterns(t, settings)
	if err != nil {
		return err
	}
	unmatched, err := Unmatched(t, settings)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "%d keys have no route and run every group when changed\n", len(unmatched))
	var problems []string
	if len(dead) > 0 {
		problems = append(problems, "route patterns match no key: "+strings.Join(dead, ", "))
	}
	// Classification would run everything for these, which is safe but is
	// exactly what TestRepoTable rejects; fail here too so authors see it.
	if len(unmatched) > 0 {
		problems = append(problems, "keys with no route: "+strings.Join(unmatched, ", "))
	}
	if len(problems) > 0 {
		return errors.New(errors.ErrCodeInvalidRequest, settingsPath+": "+strings.Join(problems, "; "))
	}
	return nil
}

func runReplay(w io.Writer, t *Table, revRange string) error {
	// --no-show-signature: with log.showSignature set, git prints signature
	// lines on stdout before each signed commit.
	out, err := git("log", "--no-show-signature", "--first-parent", "--format=%H %s", revRange, "--", settingsPath)
	if err != nil {
		return err
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		sha, subject, _ := strings.Cut(sc.Text(), " ")
		added, err := addedIn(sha)
		if err != nil {
			return err
		}
		present, err := inTree(sha)
		if err != nil {
			return err
		}
		switch {
		case added:
			// Still validate the new file, as classification would.
			blob, gerr := git("show", sha+":"+settingsPath)
			if gerr != nil {
				return gerr
			}
			if _, lerr := Leaves(blob); lerr != nil {
				return errors.Wrap(errors.ErrCodeInvalidRequest, "classify "+sha, lerr)
			}
			fmt.Fprintf(w, "%.10s all=true groups=%s  %s\n    %s: added, runs all\n",
				sha, strings.Join(t.Groups, ","), subject, settingsPath)
			continue
		case !present:
			fmt.Fprintf(w, "%.10s all=true groups=%s  %s\n    %s: deleted, runs all\n",
				sha, strings.Join(t.Groups, ","), subject, settingsPath)
			continue
		}
		base, err := git("show", sha+"^:"+settingsPath)
		if err != nil {
			return err
		}
		head, err := git("show", sha+":"+settingsPath)
		if err != nil {
			return err
		}
		res, err := Classify(t, base, head)
		if err != nil {
			return errors.Wrap(errors.ErrCodeInternal, "classify "+sha, err)
		}
		// -z keeps non-ASCII paths unquoted, so the self-change prefix match works.
		files, err := git("diff-tree", "-z", "--no-commit-id", "--name-only", "-r", sha+"^", sha)
		if err != nil {
			return err
		}
		var paths []string
		for _, p := range strings.Split(string(files), "\x00") {
			if p != "" {
				paths = append(paths, p)
			}
		}
		applySelfChange(t, res, paths)
		fmt.Fprintf(w, "%.10s all=%t groups=%s  %s\n", sha, res.All, strings.Join(res.Groups, ","), subject)
		for _, r := range res.Reasons {
			fmt.Fprintln(w, "    "+r)
		}
	}
	if err := sc.Err(); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "read git log", err)
	}
	return nil
}

// addedIn reports whether commit sha created .settings.yaml, so replay has no
// base to diff. Missing history is an error, not an addition: in a shallow
// clone a commit's parent may be absent even though the file existed there.
func addedIn(sha string) (bool, error) {
	parents, err := git("rev-list", "--parents", "-n", "1", sha)
	if err != nil {
		return false, err
	}
	fields := strings.Fields(string(parents))
	if len(fields) < 2 {
		shallow, serr := git("rev-parse", "--is-shallow-repository")
		if serr != nil {
			return false, serr
		}
		if strings.TrimSpace(string(shallow)) == "true" {
			return false, errors.New(errors.ErrCodeUnavailable,
				fmt.Sprintf("%.10s has no parent in this shallow clone; fetch more history to replay it", sha))
		}
		return true, nil
	}
	tree, err := git("ls-tree", "--name-only", fields[1], "--", settingsPath)
	if err != nil {
		return false, errors.Wrap(errors.ErrCodeUnavailable,
			fmt.Sprintf("parent of %.10s is not available; fetch more history to replay it", sha), err)
	}
	return strings.TrimSpace(string(tree)) == "", nil
}

// inTree reports whether commit sha has .settings.yaml.
func inTree(sha string) (bool, error) {
	tree, err := git("ls-tree", "--name-only", sha, "--", settingsPath)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(tree)) != "", nil
}

func git(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", args...).Output()
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "git "+strings.Join(args, " "), err)
	}
	return out, nil
}

func loadTable(path string) (*Table, error) {
	data, err := readBounded(path)
	if err != nil {
		return nil, err
	}
	return ParseTable(data)
}

func readBounded(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		code := errors.ErrCodeInternal
		if stderrors.Is(err, fs.ErrNotExist) {
			code = errors.ErrCodeNotFound
		}
		return nil, errors.Wrap(code, "open "+path, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxInput+1))
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "read "+path, err)
	}
	if len(data) > maxInput {
		return nil, errors.New(errors.ErrCodeInvalidRequest, path+" exceeds the input limit")
	}
	return data, nil
}

func readLines(path string) ([]string, error) {
	data, err := readBounded(path)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range strings.Split(string(data), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out, nil
}
