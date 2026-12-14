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

package releasepolicy

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
)

const (
	scheduledNotifyPath = ".github/workflows/scheduled-run-failure-notify.yaml"
	mainRedNotifyPath   = ".github/workflows/main-red-notify.yaml"
)

// scheduledRunNotifyExempt lists, by workflow name, the scheduled workflows
// the notifier does not watch, each with the reason, saying which of its
// failures reach someone and how.
var scheduledRunNotifyExempt = map[string]string{
	"UAT Nightly Batch": "one failing cell fails the whole batch, so it often fails, and its main cells " +
		"report to the UAT Status Dashboard, which marks a lane with no nightly cell since 04:00 UTC as no-run, " +
		"so a batch that fails before it dispatches a cell, or never starts, leaves every such main lane no-run. " +
		"A cell from a batch dispatched on main since then still counts. The dashboard's own " +
		"scheduled run tries to send the digest when the run the batch started did not, and the notifier watches " +
		"that scheduled run. The dashboard reports only main cells. A failed release cell shows in the " +
		"aicr-uat-report skill only with --all-versions, and a rejected compatibility floor shows only as an " +
		"error annotation on the failed batch run, so nothing reports it",
}

// workflowInfo describes the workflow files under .github/workflows that
// share one name. file is the first of them, alsoNamed the rest, and
// scheduled is true when any of them runs on a schedule.
type workflowInfo struct {
	file      string
	alsoNamed []string
	scheduled bool
}

// workflowName returns the name GitHub gives the workflow in file. That is
// its name key, or its path when it has none.
func workflowName(doc map[string]any, file string) string {
	if name, ok := doc["name"].(string); ok && name != "" {
		return name
	}
	return ".github/workflows/" + file
}

// workflowsByName returns every workflow in .github/workflows keyed by the
// name GitHub gives it. A name several files share is kept, since it matters
// only when a notifier watches it or it runs on a schedule, which
// TestScheduledRunNotifyCoversEveryScheduledWorkflow checks.
func workflowsByName(t *testing.T) map[string]workflowInfo {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(repositoryRoot(t), ".github", "workflows"))
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]workflowInfo{}
	for _, entry := range entries {
		if ext := filepath.Ext(entry.Name()); ext != ".yaml" && ext != ".yml" {
			continue
		}
		doc := loadYAML(t, filepath.Join(".github", "workflows", entry.Name()))
		name := workflowName(doc, entry.Name())
		triggers, _ := doc["on"].(map[string]any)
		_, scheduled := triggers["schedule"]
		info := byName[name]
		if info.file == "" {
			info.file = entry.Name()
		} else {
			info.alsoNamed = append(info.alsoNamed, entry.Name())
		}
		info.scheduled = info.scheduled || scheduled
		byName[name] = info
	}
	return byName
}

// watchedPatterns returns the workflow_run workflows filter of the workflow at path.
func watchedPatterns(t *testing.T, path string) []string {
	t.Helper()
	trigger := mapValue(t, mapValue(t, loadYAML(t, path), "on"), "workflow_run")
	patterns := stringSlice(trigger["workflows"])
	if len(patterns) == 0 {
		t.Fatalf("%s watches no workflow", path)
	}
	return patterns
}

// workflowFilterRegexp compiles a workflow_run workflows filter pattern with
// GitHub's filter syntax. It reports an error and returns nil for a pattern
// that uses a negation or a character class, which no notifier needs.
func workflowFilterRegexp(t *testing.T, pattern string) *regexp.Regexp {
	t.Helper()
	runes := []rune(pattern)
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(runes); i++ {
		switch r := runes[i]; {
		case r == '\\' && i+1 < len(runes):
			i++
			b.WriteString(regexp.QuoteMeta(string(runes[i])))
		case r == '*' && i+1 < len(runes) && runes[i+1] == '*':
			i++
			b.WriteString(".*")
		case r == '*':
			b.WriteString("[^/]*")
		case r == '?', r == '+':
			b.WriteRune(r)
		case r == '[', r == '!' && i == 0:
			t.Errorf("filter pattern %q uses %q. Escape it with \\ to match it literally", pattern, r)
			return nil
		default:
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteString("$")
	compiled, err := regexp.Compile(b.String())
	if err != nil {
		t.Errorf("filter pattern %q is not valid: %v", pattern, err)
		return nil
	}
	return compiled
}

// literalFilter returns the workflow_run filter pattern that matches name and
// nothing else, with \ before each character the filter syntax gives a
// meaning: \ itself, * ? + [, and a leading !. A ] opens nothing once every
// [ is escaped.
func literalFilter(name string) string {
	var b strings.Builder
	for i, r := range name {
		if strings.ContainsRune(`\*?+[`, r) || (r == '!' && i == 0) {
			b.WriteRune('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// matchedNames returns the sorted names that pattern matches.
func matchedNames(t *testing.T, pattern string, byName map[string]workflowInfo) []string {
	t.Helper()
	compiled := workflowFilterRegexp(t, pattern)
	if compiled == nil {
		return nil
	}
	var names []string
	for name := range byName {
		if compiled.MatchString(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// watchedNames returns the set of workflow names the filter of the workflow
// at path matches.
func watchedNames(t *testing.T, path string, byName map[string]workflowInfo) map[string]bool {
	t.Helper()
	watched := map[string]bool{}
	for _, pattern := range watchedPatterns(t, path) {
		for _, name := range matchedNames(t, pattern, byName) {
			watched[name] = true
		}
	}
	return watched
}

// notifyStep returns the named step of the scheduled-run notifier's notify job.
func notifyStep(t *testing.T, name string) map[string]any {
	t.Helper()
	steps := sliceValue(t, mapValue(t, mapValue(t, loadYAML(t, scheduledNotifyPath), "jobs"), "notify"), "steps")
	index := stepIndex(steps, name)
	if index < 0 {
		t.Fatalf("%s job notify has no step %q", scheduledNotifyPath, name)
	}
	return steps[index].(map[string]any)
}

// decideEnvNames returns the workflow names listed one per line in the decide
// step's env variable key.
func decideEnvNames(t *testing.T, key string) []string {
	t.Helper()
	env := mapValue(t, notifyStep(t, "Decide whether to post"), "env")
	names, splitErr := splitNames(stringValue(t, env, key))
	if splitErr != nil {
		t.Fatalf("decide step env %s: %v", key, splitErr)
	}
	return names
}

// splitNames returns the names in value, one per line, as the decide step's
// `grep -qxF` reads them, skipping empty lines such as the one a YAML block
// scalar ends with. A line with surrounding whitespace would match no
// workflow there, so it is an error.
func splitNames(value string) ([]string, error) {
	var names []string
	for _, line := range strings.Split(value, "\n") {
		if line == "" {
			continue
		}
		if strings.TrimSpace(line) != line {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("line %q has surrounding whitespace, so grep -qxF matches no workflow name", line))
		}
		names = append(names, line)
	}
	return names, nil
}

func TestSplitNames(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		value   string
		want    []string
		wantErr bool
	}{
		{name: "block scalar", value: "Rekor Monitor\nRelease Re-Verification\n", want: []string{"Rekor Monitor", "Release Re-Verification"}},
		{name: "no trailing newline", value: "Rekor Monitor", want: []string{"Rekor Monitor"}},
		{name: "empty", value: ""},
		{name: "trailing space", value: "Rekor Monitor \n", wantErr: true},
		{name: "leading space", value: " Rekor Monitor\n", wantErr: true},
		{name: "trailing tab", value: "Rekor Monitor\t\n", wantErr: true},
		{name: "whitespace-only line", value: "Rekor Monitor\n  \n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, splitErr := splitNames(tt.value)
			if (splitErr != nil) != tt.wantErr {
				t.Fatalf("splitNames(%q) error = %v, wantErr %v", tt.value, splitErr, tt.wantErr)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("splitNames(%q) = %q, want %q", tt.value, got, tt.want)
			}
		})
	}
}

func TestWorkflowName(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		doc  map[string]any
		want string
	}{
		{name: "named", doc: map[string]any{"name": "BOM Refresh"}, want: "BOM Refresh"},
		{name: "no name key", doc: map[string]any{"on": "push"}, want: ".github/workflows/x.yaml"},
		{name: "empty name", doc: map[string]any{"name": ""}, want: ".github/workflows/x.yaml"},
		{name: "name not a string", doc: map[string]any{"name": 7}, want: ".github/workflows/x.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := workflowName(tt.doc, "x.yaml"); got != tt.want {
				t.Errorf("workflowName = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestWorkflowFilterRegexp(t *testing.T) {
	t.Parallel()
	tests := []struct {
		pattern string
		name    string
		want    bool
	}{
		{pattern: "BOM Refresh", name: "BOM Refresh", want: true},
		{pattern: "BOM Refresh", name: "BOM Refresh Two", want: false},
		{pattern: "Operator Nightly (main AICR)", name: "Operator Nightly (main AICR)", want: true},
		{pattern: `GPU Smoke Test (nvkind \+ L40G)`, name: "GPU Smoke Test (nvkind + L40G)", want: true},
		// Unescaped, + repeats the space before it, so the real name never matches.
		{pattern: "GPU Smoke Test (nvkind + L40G)", name: "GPU Smoke Test (nvkind + L40G)", want: false},
		{pattern: "GPU Smoke Test (nvkind + L40G)", name: "GPU Smoke Test (nvkind  L40G)", want: true},
		{pattern: "Build*", name: "Build Images", want: true},
		{pattern: "Build*", name: "Build/Images", want: false},
		{pattern: "Build**", name: "Build/Images", want: true},
		{pattern: "Re-?Verify", name: "ReVerify", want: true},
		{pattern: `Release Re\-Verification`, name: "Release Re-Verification", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.pattern+"/"+tt.name, func(t *testing.T) {
			t.Parallel()
			compiled := workflowFilterRegexp(t, tt.pattern)
			if compiled == nil {
				return
			}
			if got := compiled.MatchString(tt.name); got != tt.want {
				t.Errorf("%q matches %q = %v, want %v", tt.pattern, tt.name, got, tt.want)
			}
		})
	}
}

func TestLiteralFilter(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		want string
	}{
		{name: "BOM Refresh", want: "BOM Refresh"},
		{name: "GPU Smoke Test (nvkind + L40G)", want: `GPU Smoke Test (nvkind \+ L40G)`},
		{name: "Release Re-Verification", want: "Release Re-Verification"},
		{name: "Scan *.go? [beta]", want: `Scan \*.go\? \[beta]`},
		{name: "!Nightly", want: `\!Nightly`},
		{name: "Nightly!", want: "Nightly!"},
		{name: `Path\Scan`, want: `Path\\Scan`},
		{name: "Bob's Nightly Scan", want: "Bob's Nightly Scan"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := literalFilter(tt.name)
			if got != tt.want {
				t.Errorf("literalFilter(%q) = %q, want %q", tt.name, got, tt.want)
			}
			compiled := workflowFilterRegexp(t, got)
			if compiled == nil {
				return
			}
			if !compiled.MatchString(tt.name) {
				t.Errorf("%q does not match %q", got, tt.name)
			}
			if compiled.MatchString(tt.name + "x") {
				t.Errorf("%q also matches %q", got, tt.name+"x")
			}
		})
	}
}

// TestScheduledRunNotifyCoversEveryScheduledWorkflow checks that every
// scheduled workflow is watched by the notifier exactly once or exempt with a
// reason. Matching is by name, so a rename or a new scheduled workflow
// otherwise goes silent with no error anywhere.
func TestScheduledRunNotifyCoversEveryScheduledWorkflow(t *testing.T) {
	t.Parallel()
	byName := workflowsByName(t)

	watchCount := map[string]int{}
	for _, pattern := range watchedPatterns(t, scheduledNotifyPath) {
		names := matchedNames(t, pattern, byName)
		if len(names) != 1 {
			t.Errorf("scheduled-run-failure-notify.yaml watches %q, which matches %d workflow names %q. "+
				"Each entry must be one workflow's exact name, with \\ before any \\ + * ? [ or leading !", pattern, len(names), names)
			continue
		}
		// A glob that matches one workflow today keeps matching it after a
		// rename that should have failed this test.
		if want := literalFilter(names[0]); pattern != want {
			t.Errorf("scheduled-run-failure-notify.yaml watches %q, which matches %q but is not its exact name. "+
				"Write it as %q", pattern, names[0], want)
		}
		if !byName[names[0]].scheduled {
			t.Errorf("scheduled-run-failure-notify.yaml watches %q (%s), which has no schedule trigger", names[0], byName[names[0]].file)
		}
		watchCount[names[0]]++
	}

	for name, reason := range scheduledRunNotifyExempt {
		if strings.TrimSpace(reason) == "" {
			t.Errorf("the exemption for %q gives no reason", name)
		}
		if info, ok := byName[name]; !ok || !info.scheduled {
			t.Errorf("the exemption for %q names no scheduled workflow. Remove it or update the name", name)
		}
	}

	mainRed := watchedNames(t, mainRedNotifyPath, byName)
	postedByMainRed := decideEnvNames(t, "POSTED_BY_MAIN_RED")
	for name, info := range byName {
		if len(info.alsoNamed) > 0 && (info.scheduled || watchCount[name] > 0 || mainRed[name]) {
			t.Errorf("%s and %s are all named %q, so a workflow_run filter cannot tell them apart. Rename all but one",
				info.file, strings.Join(info.alsoNamed, ", "), name)
		}
		if !info.scheduled {
			continue
		}
		_, exempt := scheduledRunNotifyExempt[name]
		switch count := watchCount[name]; {
		case count == 0 && !exempt:
			t.Errorf("%s (%q) runs on a schedule, but nothing reports a failed run of it. "+
				"Add %q to the workflows list in %s, in single quotes with \\ before any \\ + * ? [ or leading ! "+
				"for the filter, and any ' doubled to '' for YAML, "+
				"or add it to scheduledRunNotifyExempt in "+
				"tests/releasepolicy/scheduled_run_notify_test.go with the reason its failures already reach someone",
				info.file, name, name, scheduledNotifyPath)
		case count > 0 && exempt:
			t.Errorf("%s (%q) is both watched and exempt. Remove one", info.file, name)
		case count > 1:
			t.Errorf("%s (%q) is watched by %d entries. List it once", info.file, name, count)
		}
		if count := watchCount[name]; count > 0 && mainRed[name] && !slices.Contains(postedByMainRed, name) {
			t.Errorf("%s (%q) is also watched by main-red-notify.yaml, so its failure would post twice. "+
				"Add it to POSTED_BY_MAIN_RED in %s", info.file, name, scheduledNotifyPath)
		}
	}
}

// TestScheduledRunNotifyQuietOnFailure checks that each workflow named in
// SELF_REPORTING or POSTED_BY_MAIN_RED is a watched scheduled workflow that is
// not exempt, since it still needs the notifier for a run that never starts or
// times out, and that main-red-notify.yaml watches each one in
// POSTED_BY_MAIN_RED and posts its scheduled failures on main.
func TestScheduledRunNotifyQuietOnFailure(t *testing.T) {
	t.Parallel()
	byName := workflowsByName(t)
	watched := watchedNames(t, scheduledNotifyPath, byName)
	mainRed := watchedNames(t, mainRedNotifyPath, byName)
	for _, key := range []string{"SELF_REPORTING", "POSTED_BY_MAIN_RED"} {
		names := decideEnvNames(t, key)
		if len(names) == 0 {
			t.Errorf("%s names no workflow", key)
		}
		for _, name := range names {
			if info, ok := byName[name]; !ok || !info.scheduled {
				t.Errorf("%s names %q, which is no scheduled workflow", key, name)
			}
			if !watched[name] {
				t.Errorf("%s names %q, which the workflows list does not watch", key, name)
			}
			if _, exempt := scheduledRunNotifyExempt[name]; exempt {
				t.Errorf("%s names %q, which is also exempt", key, name)
			}
			if key == "POSTED_BY_MAIN_RED" && !mainRed[name] {
				t.Errorf("POSTED_BY_MAIN_RED names %q, which main-red-notify.yaml does not watch, so its failure would post nowhere", name)
			}
		}
	}
	assertMainRedAdmitsScheduledFailure(t)
}

// assertMainRedAdmitsScheduledFailure checks that main-red-notify.yaml posts
// a scheduled run on main that failed, so a plain failure the notifier leaves
// to it still posts. Each conjunct of its job condition must be one this test
// knows a scheduled failure on main satisfies, so a new conjunct fails here
// until this test reads it.
func assertMainRedAdmitsScheduledFailure(t *testing.T) {
	t.Helper()
	doc := loadYAML(t, mainRedNotifyPath)
	trigger := mapValue(t, mapValue(t, doc, "on"), "workflow_run")
	if got := stringSlice(trigger["types"]); !slices.Contains(got, "completed") {
		t.Errorf("%s workflow_run types = %q, want completed among them", mainRedNotifyPath, got)
	}
	// GitHub drops a run its branch filters exclude before the job condition
	// is read. A literal main with no negation and no branches-ignore admits
	// main whatever else is listed.
	if ignored, ok := trigger["branches-ignore"]; ok {
		t.Errorf("%s workflow_run sets branches-ignore %v, want only branches, so main cannot be excluded", mainRedNotifyPath, ignored)
	}
	branches := stringSlice(trigger["branches"])
	if !slices.Contains(branches, "main") {
		t.Errorf("%s workflow_run branches = %q, want main among them", mainRedNotifyPath, branches)
	}
	for _, branch := range branches {
		if strings.HasPrefix(branch, "!") {
			t.Errorf("%s workflow_run branches has negation %q, which can exclude main", mainRedNotifyPath, branch)
		}
	}
	jobs := mapValue(t, doc, "jobs")
	if len(jobs) != 1 {
		t.Fatalf("%s has %d jobs, want only notify", mainRedNotifyPath, len(jobs))
	}
	notify := mapValue(t, jobs, "notify")
	steps := sliceValue(t, notify, "steps")
	for _, step := range steps {
		if condition, ok := step.(map[string]any)["if"]; ok {
			t.Errorf("%s step has if: %v, want every step to run when the job does", mainRedNotifyPath, condition)
		}
	}
	satisfied := map[string]bool{
		"github.event.workflow_run.conclusion == 'failure'": true,
		"github.event.workflow_run.head_branch == 'main'":   true,
	}
	const scheduled = "github.event.workflow_run.event == 'schedule'"
	for _, conjunct := range topLevelConjuncts(stringValue(t, notify, "if")) {
		if satisfied[conjunct] {
			continue
		}
		inner, grouped := strings.CutPrefix(conjunct, "(")
		inner, closed := strings.CutSuffix(inner, ")")
		if grouped && closed && !strings.ContainsAny(inner, "()") {
			disjuncts := strings.Split(inner, "||")
			for i := range disjuncts {
				disjuncts[i] = strings.TrimSpace(disjuncts[i])
			}
			if slices.Contains(disjuncts, scheduled) {
				continue
			}
		}
		t.Errorf("%s job condition has %q, which this test cannot tell admits a scheduled failure on main", mainRedNotifyPath, conjunct)
	}
}

// topLevelConjuncts splits an expression on the && operators outside
// parentheses and quotes, with each run of whitespace collapsed to one space.
// One ${{ }} around the whole expression is removed first, since GitHub
// evaluates a condition the same with or without it. Any other ${{ or }} is
// left in place, so the conjunct holding it matches nothing a caller expects.
func topLevelConjuncts(expression string) []string {
	expression = strings.TrimSpace(expression)
	if opened, ok := strings.CutPrefix(expression, "${{"); ok {
		if body, ok := strings.CutSuffix(opened, "}}"); ok && !strings.Contains(body, "${{") && !strings.Contains(body, "}}") {
			expression = body
		}
	}
	var parts []string
	depth, quoted, start := 0, false, 0
	for i := 0; i < len(expression); i++ {
		switch c := expression[i]; {
		case c == '\'':
			quoted = !quoted
		case quoted:
		case c == '(':
			depth++
		case c == ')':
			depth--
		case depth == 0 && strings.HasPrefix(expression[i:], "&&"):
			parts = append(parts, strings.Join(strings.Fields(expression[start:i]), " "))
			start = i + 2
			i++
		}
	}
	return append(parts, strings.Join(strings.Fields(expression[start:]), " "))
}

func TestTopLevelConjuncts(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		expression string
		want       []string
	}{
		{name: "bare", expression: "a == 'x' && (b || c)", want: []string{"a == 'x'", "(b || c)"}},
		{name: "wrapped", expression: "${{ a == 'x'\n  && (b || c) }}", want: []string{"a == 'x'", "(b || c)"}},
		{name: "wrapped with surrounding space", expression: "  ${{a && b}}\n", want: []string{"a", "b"}},
		{name: "and inside quotes", expression: "a == 'x && y' && b", want: []string{"a == 'x && y'", "b"}},
		{name: "two wrappers", expression: "${{ a }} && ${{ b }}", want: []string{"${{ a }}", "${{ b }}"}},
		{name: "unclosed wrapper", expression: "${{ a && b", want: []string{"${{ a", "b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := topLevelConjuncts(tt.expression); !slices.Equal(got, tt.want) {
				t.Errorf("topLevelConjuncts(%q) = %q, want %q", tt.expression, got, tt.want)
			}
		})
	}
}

// TestScheduledRunNotifyCondition checks that only a completed workflow run
// on main triggers the workflow, and that its only job, notify, admits only
// scheduled runs on main of this repository that did not do their job, and
// can only read.
func TestScheduledRunNotifyCondition(t *testing.T) {
	t.Parallel()
	doc := loadYAML(t, scheduledNotifyPath)
	if got := slices.Sorted(maps.Keys(mapValue(t, doc, "on"))); !slices.Equal(got, []string{"workflow_run"}) {
		t.Errorf("triggers = %q, want only workflow_run", got)
	}
	if got := slices.Sorted(maps.Keys(mapValue(t, doc, "jobs"))); !slices.Equal(got, []string{"notify"}) {
		t.Errorf("jobs = %q, want only notify", got)
	}
	// The decide step finds this notifier's run for a given run's first
	// attempt among the runs of this file, by the start of its run-name.
	if got, want := stringValue(t, doc, "run-name"),
		"Notify for run ${{ github.event.workflow_run.id }} attempt ${{ github.event.workflow_run.run_attempt }} of "; !strings.HasPrefix(got, want) {
		t.Errorf("run-name = %q, want it to start with %q", got, want)
	}
	// A receipt is the success of the post step or the held step, read by
	// name from the jobs of each attempt of the notifier run.
	script := stringValue(t, notifyStep(t, "Decide whether to post"), "run")
	for _, part := range []string{`--arg title "Notify for run $1 attempt 1 of "`, "actions/workflows/" + filepath.Base(scheduledNotifyPath) + "/runs?",
		"/attempts/${attempt}/jobs?",
		`.name == "Post to Slack"`, `.name == "Held by an earlier message"`, `.conclusion == "success"`} {
		if !strings.Contains(script, part) {
			t.Errorf("decide step lacks %q", part)
		}
	}
	assertPermissions(t, doc, map[string]string{})
	assertPermissions(t, mapValue(t, mapValue(t, doc, "jobs"), "notify"),
		map[string]string{"actions": "read", "checks": "read"})
	// TestScheduledRunNotifyDecision supplies these itself, so a lost or
	// changed binding would pass there. A lost RUN_ATTEMPT reads as a first
	// attempt, so a failed re-run would post.
	decideEnv := mapValue(t, notifyStep(t, "Decide whether to post"), "env")
	for name, want := range map[string]string{
		"GH_TOKEN":    "${{ github.token }}",
		"REPO":        "${{ github.repository }}",
		"RUN_ID":      "${{ github.event.workflow_run.id }}",
		"WORKFLOW_ID": "${{ github.event.workflow_run.workflow_id }}",
		"WORKFLOW":    "${{ github.event.workflow_run.name }}",
		"CONCLUSION":  "${{ github.event.workflow_run.conclusion }}",
		"CREATED_AT":  "${{ github.event.workflow_run.created_at }}",
		"UPDATED_AT":  "${{ github.event.workflow_run.updated_at }}",
		"RUN_ATTEMPT": "${{ github.event.workflow_run.run_attempt }}",
	} {
		if got, _ := decideEnv[name].(string); got != want {
			t.Errorf("decide step env %s = %q, want %q", name, got, want)
		}
	}
	// The post step's tests supply its env the same way. A wrong secret
	// name leaves SLACK_SERVICE empty, so the step fails without posting.
	postEnv := mapValue(t, notifyStep(t, "Post to Slack"), "env")
	for name, want := range map[string]string{
		"SLACK_SERVICE": "${{ secrets.SLACK_SERVICE }}",
		"WORKFLOW":      "${{ github.event.workflow_run.name }}",
		"CONCLUSION":    "${{ github.event.workflow_run.conclusion }}",
		"RUN_URL":       "${{ github.event.workflow_run.html_url }}",
		"DECIDED":       "${{ steps.decide.outcome }}",
		"DETAIL":        "${{ steps.decide.outputs.detail }}",
		"NOTE":          "${{ steps.decide.outputs.note }}",
	} {
		if got, _ := postEnv[name].(string); got != want {
			t.Errorf("post step env %s = %q, want %q", name, got, want)
		}
	}
	trigger := mapValue(t, mapValue(t, doc, "on"), "workflow_run")
	if got := stringSlice(trigger["types"]); !slices.Equal(got, []string{"completed"}) {
		t.Errorf("workflow_run types = %q, want [completed]", got)
	}
	if got := stringSlice(trigger["branches"]); !slices.Equal(got, []string{"main"}) {
		t.Errorf("workflow_run branches = %q, want [main]", got)
	}

	condition := stringValue(t, mapValue(t, mapValue(t, doc, "jobs"), "notify"), "if")
	want := []string{
		"github.repository == 'NVIDIA/aicr'",
		"github.event.workflow_run.event == 'schedule'",
		"github.event.workflow_run.head_branch == 'main'",
		"(github.event.workflow_run.conclusion == 'failure'" +
			" || github.event.workflow_run.conclusion == 'timed_out'" +
			" || github.event.workflow_run.conclusion == 'startup_failure'" +
			" || github.event.workflow_run.conclusion == 'cancelled')",
	}
	if got := topLevelConjuncts(condition); !slices.Equal(got, want) {
		t.Errorf("the notify condition must be exactly repository, event, branch and the four conclusions\n got %q\nwant %q", got, want)
	}

	post := stringValue(t, notifyStep(t, "Post to Slack"), "if")
	if want := "${{ !cancelled() && (steps.decide.outcome != 'success' || steps.decide.outputs.post == 'true') }}"; post != want {
		t.Errorf("the post step must also run when the decide step fails, so a broken lookup still posts. if = %q, want %q", post, want)
	}
	// A failed decide step must not fail a run whose fallback message Slack
	// accepted.
	if got, _ := notifyStep(t, "Decide whether to post")["continue-on-error"].(bool); !got {
		t.Error("the decide step must set continue-on-error: true, so the post step alone decides the job's conclusion")
	}
	// The held step runs only when the decide step held this run on an
	// earlier receipt, so its success passes that receipt on and nothing
	// else does.
	if got, want := stringValue(t, notifyStep(t, "Held by an earlier message"), "if"),
		"${{ steps.decide.outcome == 'success' && steps.decide.outputs.held == 'true' }}"; got != want {
		t.Errorf("the held step must run only when the decide step held this run. if = %q, want %q", got, want)
	}
	// A step placed before the decide step reads no decision, so the post
	// step would send the fallback for every run it watches.
	steps := sliceValue(t, mapValue(t, mapValue(t, doc, "jobs"), "notify"), "steps")
	decideIndex := stepIndex(steps, "Decide whether to post")
	// The later steps read it as steps.decide, which is empty under any
	// other id, so the post step would send the fallback.
	if got, _ := notifyStep(t, "Decide whether to post")["id"].(string); got != "decide" {
		t.Errorf("the decide step's id = %q, want decide", got)
	}
	for _, name := range []string{"Held by an earlier message", "Post to Slack"} {
		if index := stepIndex(steps, name); index <= decideIndex {
			t.Errorf("step %q is at index %d, want it after the decide step at %d", name, index, decideIndex)
		}
	}

	// The post step's curl retries can take about two minutes, so a hung
	// decide step must time out with that much of the job's time left.
	jobTimeout, _ := mapValue(t, mapValue(t, doc, "jobs"), "notify")["timeout-minutes"].(int)
	decideTimeout, _ := notifyStep(t, "Decide whether to post")["timeout-minutes"].(int)
	if decideTimeout <= 0 || jobTimeout-decideTimeout < 3 {
		t.Errorf("the decide step's timeout-minutes (%d) must be set and at least 3 below the job's (%d)", decideTimeout, jobTimeout)
	}
}

// TestScheduledRunNotifyJobLimitDocumented checks that the workflow file and
// the maintainer docs give the number of canceled jobs of a run the decide
// step reads.
func TestScheduledRunNotifyJobLimitDocumented(t *testing.T) {
	t.Parallel()
	script := stringValue(t, notifyStep(t, "Decide whether to post"), "run")
	match := regexp.MustCompile(`(?m)^max_cancelled_jobs=(\d+)$`).FindStringSubmatch(script)
	if match == nil {
		t.Fatal("the decide step sets no max_cancelled_jobs")
		return
	}
	for _, doc := range []struct{ path, want string }{
		{scheduledNotifyPath, "more than " + match[1] + " cancelled jobs"},
		{"docs/contributor/maintaining.md", "at most " + match[1] + " cancelled jobs"},
	} {
		// Comment markers and line breaks are dropped so a wrapped phrase
		// still matches.
		words := slices.DeleteFunc(strings.Fields(string(readFile(t, doc.path))), func(word string) bool {
			return word == "#"
		})
		if !strings.Contains(strings.Join(words, " "), doc.want) {
			t.Errorf("%s does not say %q, matching max_cancelled_jobs=%s", doc.path, doc.want, match[1])
		}
	}
}

// Recorded from scheduled runs of this repository.
const (
	annotationTimeout    = "The job has exceeded the maximum execution time of 1h0m0s"
	annotationCanceled   = "The operation was canceled."
	annotationSuperseded = "Canceling since a higher priority waiting request for GPU Smoke Test (nvkind + L40G)-schedule-refs/heads/main exists"
	annotationTaskCancel = "A task was canceled."
	annotationCacheWarn  = "Failed to restore: Server failed to authenticate the request. " +
		"Make sure the value of Authorization header is formed correctly including the signature."
)

// annotationsJSON renders failure-level annotations, plus one warning that the
// decision must ignore.
func annotationsJSON(t *testing.T, messages ...string) string {
	t.Helper()
	annotations := make([]map[string]string, 0, 1+len(messages))
	annotations = append(annotations, map[string]string{"annotation_level": "warning", "message": annotationCacheWarn})
	for _, message := range messages {
		annotations = append(annotations, map[string]string{"annotation_level": "failure", "message": message})
	}
	data, err := json.Marshal(annotations)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// workflowRun is one entry of a workflow runs list response.
type workflowRun struct {
	ID         int    `json:"id"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
	RunAttempt int    `json:"run_attempt"`
}

// runsJSON renders a workflow runs list response holding runs in the given
// order out of 1000, so more runs exist past the listed page, as they do for
// a workflow with a long history.
func runsJSON(t *testing.T, runs ...workflowRun) string {
	t.Helper()
	return runsPageJSON(t, 1000, runs...)
}

// notifierRunsJSON renders the list of the notifier's runs, one successful
// first attempt for each run id given, titled by the notifier's run-name.
func notifierRunsJSON(t *testing.T, ids ...int) string {
	t.Helper()
	runs := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		runs = append(runs, map[string]any{"id": 9000 + id, "conclusion": "success", "run_attempt": 1,
			"display_title": fmt.Sprintf("Notify for run %d attempt 1 of BOM Refresh", id)})
	}
	data, err := json.Marshal(map[string]any{"total_count": len(runs), "workflow_runs": runs})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// stepResult is a step of a notifier run's job and its conclusion.
type stepResult struct {
	name, conclusion string
}

// notifierJobsJSON renders a notifier run's jobs response, one job holding
// the steps given.
func notifierJobsJSON(t *testing.T, steps ...stepResult) string {
	t.Helper()
	rendered := make([]map[string]any, 0, len(steps))
	for _, step := range steps {
		rendered = append(rendered, map[string]any{"name": step.name, "status": "completed", "conclusion": step.conclusion})
	}
	data, err := json.Marshal(map[string]any{"total_count": 1,
		"jobs": []map[string]any{{"name": "notify", "conclusion": "success", "steps": rendered}}})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The steps of a notifier run that posted, one held by an earlier message,
// one that stayed quiet for another reason, and one whose post Slack did not
// accept.
var (
	notifierPosted = []stepResult{{"Decide whether to post", "success"},
		{"Held by an earlier message", "skipped"}, {"Post to Slack", "success"}}
	notifierHeld = []stepResult{{"Decide whether to post", "success"},
		{"Held by an earlier message", "success"}, {"Post to Slack", "skipped"}}
	notifierQuiet = []stepResult{{"Decide whether to post", "success"},
		{"Held by an earlier message", "skipped"}, {"Post to Slack", "skipped"}}
	notifierFailed = []stepResult{{"Decide whether to post", "success"},
		{"Held by an earlier message", "skipped"}, {"Post to Slack", "failure"}}
)

// listedRunIDs returns the ids of the runs in a runs.json or
// notifier-runs.json fixture, or none when it is not a runs list.
func listedRunIDs(fixture string) []int {
	var list struct {
		WorkflowRuns []struct {
			ID int `json:"id"`
		} `json:"workflow_runs"`
	}
	if json.Unmarshal([]byte(fixture), &list) != nil {
		return nil
	}
	ids := make([]int, 0, len(list.WorkflowRuns))
	for _, run := range list.WorkflowRuns {
		ids = append(ids, run.ID)
	}
	return ids
}

// runsPageJSON renders a workflow runs list response whose page holds runs in
// the given order out of total runs, with no total_count when total is
// negative. It renders an empty Status as completed, an empty Conclusion as
// null, as GitHub does for a run still in progress, and a zero RunAttempt
// as 1.
func runsPageJSON(t *testing.T, total int, runs ...workflowRun) string {
	t.Helper()
	rendered := make([]map[string]any, 0, len(runs))
	for _, run := range runs {
		if run.Status == "" {
			run.Status = "completed"
		}
		if run.RunAttempt == 0 {
			run.RunAttempt = 1
		}
		var conclusion any
		if run.Conclusion != "" {
			conclusion = run.Conclusion
		}
		rendered = append(rendered, map[string]any{"id": run.ID, "status": run.Status, "conclusion": conclusion,
			"created_at": run.CreatedAt, "updated_at": run.UpdatedAt, "run_attempt": run.RunAttempt})
	}
	response := map[string]any{"workflow_runs": rendered}
	if total >= 0 {
		response["total_count"] = total
	}
	data, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// fakeRunAnnotationsGH is a gh that answers only the exact requests the
// decide step must make, so a dropped filter, another attempt or a dropped
// --paginate becomes an API error. It logs each call to GH_CALLS and serves
// runs.json, jobs-<run id>.json, annotations-<job id>.json and, for the
// notifier's own runs, notifier-runs.json and
// notifier-jobs-<run id>-<attempt>.json from FIXTURES. A jobs request for one
// job gets only the first job of the fixture's first page. A request for one
// run gets run-<run id>.json, or that run's entry in runs.json when the case
// has no such fixture, since a run's state is the listed one unless it
// changed after the list was read. A missing fixture makes that one call
// fail.
const fakeRunAnnotationsGH = `echo "$*" >> "${GH_CALLS}"
args="$*"
case "${args}" in
  "api repos/NVIDIA/aicr/actions/workflows/7/runs?event=schedule&branch=main&per_page=30")
    cat "${FIXTURES}/runs.json" ;;
  "api --paginate repos/NVIDIA/aicr/actions/runs/"*"/attempts/1/jobs?per_page=100")
    id="${args##*/actions/runs/}"
    cat "${FIXTURES}/jobs-${id%%/*}.json" ;;
  "api repos/NVIDIA/aicr/actions/runs/"*"/attempts/1/jobs?per_page=1")
    id="${args##*/actions/runs/}"
    fixture="${FIXTURES}/jobs-${id%%/*}.json"
    [[ -f "${fixture}" ]] || exit 1
    head -n 1 "${fixture}" | jq -c 'if type == "object" and has("jobs") then .jobs |= .[:1] else . end' ;;
  "api --paginate repos/NVIDIA/aicr/check-runs/"*"/annotations?per_page=100")
    id="${args##*/check-runs/}"
    cat "${FIXTURES}/annotations-${id%%/*}.json" ;;
  "api --paginate repos/NVIDIA/aicr/actions/workflows/scheduled-run-failure-notify.yaml/runs?event=workflow_run&created=%3E%3D"*"&per_page=100")
    cat "${FIXTURES}/notifier-runs.json" ;;
  "api repos/NVIDIA/aicr/actions/runs/"*"/attempts/"*"/jobs?per_page=100")
    path="${args#api repos/NVIDIA/aicr/actions/runs/}"
    path="${path%/jobs?per_page=100}"
    [[ "${path}" =~ ^([0-9]+)/attempts/([0-9]+)$ ]] || { echo "unexpected gh call: ${args}" >&2; exit 64; }
    cat "${FIXTURES}/notifier-jobs-${BASH_REMATCH[1]}-${BASH_REMATCH[2]}.json" ;;
  "api repos/NVIDIA/aicr/actions/runs/"*)
    id="${args#api repos/NVIDIA/aicr/actions/runs/}"
    [[ "${id}" =~ ^[0-9]+$ ]] || { echo "unexpected gh call: ${args}" >&2; exit 64; }
    if [[ -f "${FIXTURES}/run-${id}.json" ]]; then
      cat "${FIXTURES}/run-${id}.json"
    else
      jq -ec --argjson id "${id}" '.workflow_runs[] | select(.id == $id)' "${FIXTURES}/runs.json"
    fi ;;
  *) echo "unexpected gh call: ${args}" >&2; exit 64 ;;
esac
`

// The run being decided is run 42, created at 10:00 and completed at 10:20
// UTC on 2026-06-30 unless a case says otherwise. Its canceled job is job 2.
// The scheduled run before it is run 41, whose canceled job is job 12.
const (
	decideRunCreated = "2026-06-30T10:00:00Z"
	decideRunUpdated = "2026-06-30T10:20:00Z"
	quietDetail      = "the scheduled run before it failed earlier today (UTC)"
	replacedDetail   = "a newer run replaced it, and a newer scheduled run was waiting"
	// tooManyJobsDetail is the detail of a run with more canceled jobs than
	// the decide step reads.
	tooManyJobsDetail = "more than 50 of its jobs were cancelled, and the notifier reads only 50"
)

// quietNote returns the note of a post whose run completed on the UTC date
// given, which is the date the one-per-day rule compares.
func quietNote(date string) string {
	return "If the next scheduled run also fails by the end of " + date +
		" (UTC), this message may stand for it, and it may not post. " +
		"This message stands for no later run if this run is re-run first or the notifier cannot confirm it."
}

// TestScheduledRunNotifyDecision runs the decide step against a fake gh. A
// canceled run posts unless an annotation positively shows that a newer run
// replaced it, no job timed out, a newer scheduled run was waiting, and the
// newest completed run among the ten newest listed before it exists and was
// not canceled, or unless it has no job at all and a newer scheduled run was
// waiting. A newer scheduled run was waiting when it was created before the
// canceled run completed.
// A run that would post stays quiet when the previous run, skipping one whose
// only attempt was canceled before any job was created, would have posted and
// completed the same UTC day, and it still posts when a lookup it needs fails.
func TestScheduledRunNotifyDecision(t *testing.T) {
	t.Parallel()
	step := notifyStep(t, "Decide whether to post")
	script := stringValue(t, step, "run")
	env := mapValue(t, step, "env")

	current := workflowRun{ID: 42, Conclusion: "failure", CreatedAt: decideRunCreated, UpdatedAt: decideRunUpdated}
	// newer was created while run 42 ran, so it was waiting when run 42 was
	// canceled. newerLater was created only after run 42 completed.
	newer := workflowRun{ID: 43, Status: "in_progress", CreatedAt: "2026-06-30T10:15:00Z", UpdatedAt: "2026-06-30T10:15:00Z"}
	newerLater := workflowRun{ID: 43, Status: "in_progress", CreatedAt: "2026-06-30T11:00:00Z", UpdatedAt: "2026-06-30T11:00:00Z"}
	prev := func(conclusion, updated string) workflowRun {
		return workflowRun{ID: 41, Conclusion: conclusion, CreatedAt: "2026-06-30T09:00:00Z", UpdatedAt: updated}
	}
	beforePrev := func(conclusion string) workflowRun {
		return workflowRun{ID: 40, Conclusion: conclusion, CreatedAt: "2026-06-30T08:00:00Z", UpdatedAt: "2026-06-30T08:20:00Z"}
	}
	const sameDay = "2026-06-30T09:20:00Z"
	// replacedByThis is when a previous run that this run replaced while it
	// waited completed, so a newer scheduled run was waiting for it and the
	// run before it decides whether it posted.
	const replacedByThis = "2026-06-30T10:00:30Z"
	prevDayBefore := func(conclusion string) workflowRun {
		return workflowRun{ID: 41, Conclusion: conclusion, CreatedAt: "2026-06-29T23:00:00Z", UpdatedAt: "2026-06-29T23:59:00Z"}
	}
	prevGood := runsJSON(t, newer, current, prev("success", sameDay), beforePrev("success"))
	prevFailedToday := runsJSON(t, newer, current, prev("failure", sameDay), beforePrev("success"))
	prevCancelledToday := runsJSON(t, newer, current, prev("cancelled", sameDay), beforePrev("success"))

	const cancelledJob = `{"total_count":3,"jobs":[{"id":1,"conclusion":"success"},{"id":2,"conclusion":"cancelled"},{"id":3,"conclusion":"skipped"}]}`
	const noJobs = `{"total_count":0,"jobs":[]}`
	prevCancelledJob := `{"total_count":1,"jobs":[{"id":12,"conclusion":"cancelled"}]}`

	// jobless returns n runs canceled before any job was created, numbered down
	// from 41 and created five minutes apart back from 08:55, and adds a jobs
	// fixture for each to fixtures.
	jobless := func(n int, fixtures map[string]string) []workflowRun {
		runs := make([]workflowRun, 0, n)
		for i := range n {
			id := 41 - i
			runs = append(runs, workflowRun{ID: id, Conclusion: "cancelled",
				CreatedAt: fmt.Sprintf("2026-06-30T08:%02d:00Z", 55-5*i), UpdatedAt: "2026-06-30T09:00:00Z"})
			fixtures[fmt.Sprintf("jobs-%d.json", id)] = noJobs
		}
		return runs
	}
	// fullPage is a full page of 30 runs out of 1000, newest first, as GitHub
	// lists them for a workflow with a long history. Run 41 was replaced the
	// same day after run 40 was canceled too, so run 41 posted, and 26 older
	// runs succeeded. Only the newest runs on it decide the answer.
	fullPage := map[string]string{"jobs-41.json": prevCancelledJob,
		"annotations-12.json": annotationsJSON(t, annotationSuperseded)}
	fullPageRuns := make([]workflowRun, 0, 30)
	fullPageRuns = append(fullPageRuns, newer, current, prev("cancelled", sameDay), beforePrev("cancelled"))
	for i := range 26 {
		created := fmt.Sprintf("2026-06-%02dT20:00:00Z", 29-i/2)
		if i%2 == 1 {
			created = fmt.Sprintf("2026-06-%02dT08:00:00Z", 29-i/2)
		}
		fullPageRuns = append(fullPageRuns, workflowRun{ID: 39 - i, Conclusion: "success", CreatedAt: created, UpdatedAt: created})
	}
	fullPage["runs.json"] = runsPageJSON(t, 1000, fullPageRuns...)
	// fullPageLate is the same page with runs 41 and 40 listed last, so the
	// runs that decide the answer are found only when the whole page is
	// sorted before it is cut to eleven.
	fullPageLate := map[string]string{"jobs-41.json": prevCancelledJob,
		"annotations-12.json": annotationsJSON(t, annotationSuperseded)}
	lateRuns := make([]workflowRun, 0, 30)
	lateRuns = append(lateRuns, newer, current)
	lateRuns = append(lateRuns, fullPageRuns[4:]...)
	lateRuns = append(lateRuns, prev("cancelled", sameDay), beforePrev("cancelled"))
	fullPageLate["runs.json"] = runsPageJSON(t, 1000, lateRuns...)
	// replacedTenth has nine runs canceled before any job was created, then
	// run 32, replaced the same day, as the tenth earlier run, and run 31,
	// which ended with conclusion as the eleventh. The listed page holds every
	// run when total is 13.
	replacedTenth := func(conclusion string, total int) map[string]string {
		fixtures := map[string]string{"jobs-32.json": prevCancelledJob,
			"annotations-12.json": annotationsJSON(t, annotationSuperseded)}
		fixtures["runs.json"] = runsPageJSON(t, total, append(append([]workflowRun{newer, current}, jobless(9, fixtures)...),
			workflowRun{ID: 32, Conclusion: "cancelled", CreatedAt: "2026-06-30T08:05:00Z", UpdatedAt: sameDay},
			workflowRun{ID: 31, Conclusion: conclusion, CreatedAt: "2026-06-30T07:00:00Z", UpdatedAt: "2026-06-30T07:20:00Z"})...)
		return fixtures
	}
	// Nine runs canceled before any job was created, then a failure the same
	// day as the tenth earlier run, which is the last the previous-run search
	// reads.
	failedTenth := map[string]string{}
	failedTenth["runs.json"] = runsJSON(t, append(append([]workflowRun{newer, current}, jobless(9, failedTenth)...),
		workflowRun{ID: 32, Conclusion: "failure", CreatedAt: "2026-06-30T08:05:00Z", UpdatedAt: sameDay})...)
	// successAfterInProgress renders n earlier runs still in progress, numbered
	// down from 41 and created five minutes apart back from 08:55, then a run
	// that succeeded, as the earlier run n+1.
	successAfterInProgress := func(n int) string {
		runs := make([]workflowRun, 0, n+3)
		runs = append(runs, newer, current)
		for i := range n {
			runs = append(runs, workflowRun{ID: 41 - i, Status: "in_progress",
				CreatedAt: fmt.Sprintf("2026-06-30T08:%02d:00Z", 55-5*i), UpdatedAt: "2026-06-30T09:00:00Z"})
		}
		runs = append(runs,
			workflowRun{ID: 31, Conclusion: "success", CreatedAt: "2026-06-30T08:00:00Z", UpdatedAt: "2026-06-30T08:20:00Z"})
		return runsJSON(t, runs...)
	}
	// Ten runs canceled before any job was created, then a failure the same
	// day as the eleventh earlier run, which is past the previous-run search.
	failedEleventh := map[string]string{}
	failedEleventh["runs.json"] = runsJSON(t, append(append([]workflowRun{newer, current}, jobless(10, failedEleventh)...),
		workflowRun{ID: 31, Conclusion: "failure", CreatedAt: "2026-06-30T08:00:00Z", UpdatedAt: sameDay})...)
	// cancelledJobs adds to fixtures n canceled jobs of run, numbered up from
	// first. Each was replaced by a newer run, except job timedOut, which
	// exceeded its timeout. A person's cancel of KWOK Cluster Validation's
	// nightly run, which has hundreds of jobs, can reach the limit, though no
	// watched workflow has more than 50 jobs that a newer run replaces.
	cancelledJobs := func(fixtures map[string]string, run, first, n, timedOut int) map[string]string {
		jobs := make([]map[string]any, 0, n)
		for id := first; id < first+n; id++ {
			jobs = append(jobs, map[string]any{"id": id, "conclusion": "cancelled"})
			message := annotationSuperseded
			if id == timedOut {
				message = annotationTimeout
			}
			fixtures[fmt.Sprintf("annotations-%d.json", id)] = annotationsJSON(t, message)
		}
		data, err := json.Marshal(map[string]any{"total_count": n, "jobs": jobs})
		if err != nil {
			t.Fatal(err)
		}
		fixtures[fmt.Sprintf("jobs-%d.json", run)] = string(data)
		return fixtures
	}
	// replacedJobs gives this run n canceled jobs, numbered up from 100, of
	// which job timedOut, if any, exceeded its timeout.
	replacedJobs := func(n, timedOut int) map[string]string {
		return cancelledJobs(map[string]string{"runs.json": prevGood}, 42, 100, n, timedOut)
	}

	tests := []struct {
		name       string
		workflow   string
		conclusion string
		attempt    string
		createdAt  string
		updatedAt  string
		fixtures   map[string]string
		wantPost   string
		wantDetail string
		// noNote marks a post the next scheduled run could judge differently,
		// so it carries no promise that the next failure stays quiet.
		noNote bool
		// noLookup marks a decision made without calling the API.
		noLookup bool
		// noNotifierRuns leaves notifier-runs.json out, so listing the
		// notifier's runs fails. When neither it nor the fixture is set, the
		// notifier succeeded for every run in runs.json.
		noNotifierRuns bool
		// noNotifierJobs leaves the notifier runs' jobs fixtures out, so
		// reading their steps fails. When neither it nor a fixture is set,
		// each listed notifier run posted.
		noNotifierJobs bool
		// notCalled lists API paths the decide step must not request.
		notCalled []string
		// wantCalls maps a part of a request to how many requests contain it.
		wantCalls map[string]int
		// wantOrder lists whole requests that must be made in this order.
		wantOrder []string
	}{
		{name: "failure, previous run good", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevGood}, wantPost: "true"},
		// The scan posts its own findings, but a failure before its Slack
		// step, such as a failed checkout, posts nothing, so its failure is
		// not left to it.
		{name: "image scan failure", workflow: "Weekly Image Vulnerability Scan", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevGood}, wantPost: "true"},
		{name: "startup failure", workflow: "BOM Refresh", conclusion: "startup_failure",
			fixtures: map[string]string{"runs.json": prevGood}, wantPost: "true"},
		{name: "timed out", workflow: "BOM Refresh", conclusion: "timed_out",
			fixtures: map[string]string{"runs.json": prevGood}, wantPost: "true"},
		{name: "self-reporting failure", workflow: "Rekor Monitor", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevGood},
			wantPost: "false", wantDetail: "Rekor Monitor reports its own failures", noLookup: true},
		{name: "self-reporting failure, lookup error", workflow: "Rekor Monitor", conclusion: "failure",
			wantPost: "false", wantDetail: "Rekor Monitor reports its own failures", noLookup: true},
		{name: "self-reporting startup failure", workflow: "Release Re-Verification", conclusion: "startup_failure",
			fixtures: map[string]string{"runs.json": prevGood}, wantPost: "true"},
		{name: "main-red failure", workflow: "Operator Nightly (main AICR)", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevGood},
			wantPost: "false", wantDetail: "main-red-notify.yaml posts its failures", noLookup: true},
		{name: "main-red timeout", workflow: "Operator Nightly (main AICR)", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood, "jobs-42.json": cancelledJob,
				"annotations-2.json": annotationsJSON(t, annotationTimeout, annotationCanceled)},
			wantPost: "true", wantDetail: "a job exceeded its timeout"},

		// Why a canceled run was canceled.
		{name: "timeout", workflow: "BOM Refresh", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood, "jobs-42.json": cancelledJob,
				"annotations-2.json": annotationsJSON(t, annotationTimeout, annotationCanceled)},
			wantPost: "true", wantDetail: "a job exceeded its timeout"},
		{name: "self-reporting timeout", workflow: "Rekor Monitor", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood, "jobs-42.json": cancelledJob,
				"annotations-2.json": annotationsJSON(t, annotationTimeout, annotationCanceled)},
			wantPost: "true", wantDetail: "a job exceeded its timeout"},
		{name: "superseded", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood, "jobs-42.json": cancelledJob,
				"annotations-2.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "false", wantDetail: replacedDetail},
		// A person's cancel records only the generic line, which cannot be told
		// apart from any other cancel, so it posts.
		{name: "manual", workflow: "BOM Refresh", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood, "jobs-42.json": cancelledJob,
				"annotations-2.json": annotationsJSON(t, annotationCanceled)},
			wantPost: "true", wantDetail: "the reason for the cancel was not recognized"},
		{name: "superseded with the generic line", workflow: "BOM Refresh", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood, "jobs-42.json": cancelledJob,
				"annotations-2.json": annotationsJSON(t, annotationCanceled, annotationSuperseded)},
			wantPost: "false", wantDetail: replacedDetail},
		{name: "timeout beside a superseded job", workflow: "BOM Refresh", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood,
				"jobs-42.json":       `{"total_count":2,"jobs":[{"id":2,"conclusion":"cancelled"},{"id":4,"conclusion":"cancelled"}]}`,
				"annotations-2.json": annotationsJSON(t, annotationSuperseded),
				"annotations-4.json": annotationsJSON(t, annotationTimeout)},
			wantPost: "true", wantDetail: "a job exceeded its timeout"},
		{name: "timeout on the second cancelled job", workflow: "BOM Refresh", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood,
				"jobs-42.json":       `{"jobs":[{"id":2,"conclusion":"cancelled"},{"id":4,"conclusion":"cancelled"}]}`,
				"annotations-2.json": annotationsJSON(t, annotationCanceled),
				"annotations-4.json": annotationsJSON(t, annotationTimeout)},
			wantPost: "true", wantDetail: "a job exceeded its timeout"},
		// A timeout outranks every other reason, so the jobs after it are not read.
		{name: "timeout on the first of many cancelled jobs", workflow: "KWOK Cluster Validation", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood,
				"jobs-42.json": `{"jobs":[{"id":2,"conclusion":"cancelled"},{"id":4,"conclusion":"cancelled"},` +
					`{"id":5,"conclusion":"cancelled"}]}`,
				"annotations-2.json": annotationsJSON(t, annotationTimeout, annotationCanceled)},
			wantPost: "true", wantDetail: "a job exceeded its timeout",
			notCalled: []string{"/check-runs/4/", "/check-runs/5/"}},
		// The annotations of at most 50 canceled jobs of a run are read, so the
		// step stays inside its time limit, and a run with more posts. The
		// answer rests only on the run's own jobs, so it is certain.
		{name: "replaced, with as many cancelled jobs as are read", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "cancelled",
			fixtures: replacedJobs(50, 0), wantPost: "false", wantDetail: replacedDetail,
			wantCalls: map[string]int{"/annotations?": 50}},
		{name: "replaced, with more cancelled jobs than are read", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "cancelled",
			fixtures: replacedJobs(51, 0), wantPost: "true", wantDetail: tooManyJobsDetail,
			wantCalls: map[string]int{"/annotations?": 50}},
		{name: "timeout on the last cancelled job read", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "cancelled",
			fixtures: replacedJobs(51, 149), wantPost: "true", wantDetail: "a job exceeded its timeout",
			wantCalls: map[string]int{"/annotations?": 50}},
		{name: "timeout on the first cancelled job not read", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "cancelled",
			fixtures: replacedJobs(51, 150), wantPost: "true", wantDetail: tooManyJobsDetail,
			wantCalls: map[string]int{"/annotations?": 50}},
		{name: "more cancelled jobs than are read, after a failure the same day", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "cancelled",
			fixtures: cancelledJobs(map[string]string{"runs.json": prevFailedToday}, 42, 100, 51, 0),
			wantPost: "false", wantDetail: quietDetail},
		// Apart from the one-per-day rule, the previous run's own notifier
		// posted on the same jobs, whichever run came before it.
		{name: "failed the same day after a run with more cancelled jobs than are read", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "failure",
			fixtures: cancelledJobs(map[string]string{"runs.json": prevCancelledToday}, 41, 200, 51, 0),
			wantPost: "false", wantDetail: quietDetail, wantCalls: map[string]int{"/annotations?": 50}},
		{name: "failed the same day after a run with more cancelled jobs than are read, the run before it completed after it", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "failure",
			fixtures: cancelledJobs(map[string]string{"runs.json": runsJSON(t, newer, current, prev("cancelled", sameDay),
				workflowRun{ID: 40, Conclusion: "cancelled", CreatedAt: "2026-06-30T08:00:00Z", UpdatedAt: "2026-06-30T09:30:00Z"})},
				41, 200, 51, 0),
			wantPost: "false", wantDetail: quietDetail},
		{name: "failed the same day after a run with more cancelled jobs than are read, after a re-run", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "failure",
			fixtures: cancelledJobs(map[string]string{"runs.json": runsJSON(t, newer, current, prev("cancelled", sameDay),
				workflowRun{ID: 40, Conclusion: "success", CreatedAt: "2026-06-30T08:00:00Z", UpdatedAt: "2026-06-30T08:20:00Z", RunAttempt: 2})},
				41, 200, 51, 0),
			wantPost: "false", wantDetail: quietDetail},
		// The answer rests on the run's own jobs alone, so the next scheduled
		// run reaches it too and the note holds.
		{name: "more cancelled jobs than are read, runs lookup error", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "cancelled",
			fixtures: cancelledJobs(map[string]string{}, 42, 100, 51, 0), wantPost: "true", wantDetail: tooManyJobsDetail},
		{name: "more cancelled jobs than are read, no newer scheduled run", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "cancelled",
			fixtures: cancelledJobs(map[string]string{"runs.json": runsJSON(t, current, prev("success", sameDay))}, 42, 100, 51, 0),
			wantPost: "true", wantDetail: tooManyJobsDetail},
		// The most annotation requests one decide step makes, 50 for each of
		// two runs.
		{name: "more cancelled jobs than are read, after another such run the same day", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "cancelled",
			fixtures: cancelledJobs(cancelledJobs(map[string]string{"runs.json": prevCancelledToday}, 41, 200, 51, 0), 42, 100, 51, 0),
			wantPost: "false", wantDetail: quietDetail, wantCalls: map[string]int{"/annotations?": 100}},
		{name: "timeout on the second page of annotations", workflow: "BOM Refresh", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood, "jobs-42.json": cancelledJob,
				"annotations-2.json": annotationsJSON(t) + "\n" + annotationsJSON(t, annotationTimeout)},
			wantPost: "true", wantDetail: "a job exceeded its timeout"},
		{name: "annotations API error on the second job", workflow: "BOM Refresh", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood,
				"jobs-42.json":       `{"jobs":[{"id":2,"conclusion":"cancelled"},{"id":4,"conclusion":"cancelled"}]}`,
				"annotations-2.json": annotationsJSON(t, annotationCanceled)},
			wantPost: "true", wantDetail: "the reason for the cancel could not be read", noNote: true},
		// gh api --paginate prints one JSON document per page.
		{name: "timeout on the second page of jobs", workflow: "BOM Refresh", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood,
				"jobs-42.json":       `{"jobs":[{"id":1,"conclusion":"success"}]}` + "\n" + `{"jobs":[{"id":2,"conclusion":"cancelled"}]}`,
				"annotations-2.json": annotationsJSON(t, annotationTimeout)},
			wantPost: "true", wantDetail: "a job exceeded its timeout"},
		{name: "no annotation", workflow: "BOM Refresh", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood, "jobs-42.json": cancelledJob,
				"annotations-2.json": annotationsJSON(t)},
			wantPost: "true", wantDetail: "no job recorded why it was cancelled"},
		{name: "no cancelled job", workflow: "BOM Refresh", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood, "jobs-42.json": `{"total_count":1,"jobs":[{"id":1,"conclusion":"success"}]}`},
			wantPost: "true", wantDetail: "no job recorded why it was cancelled"},
		// A run that waits behind another under workflow-level concurrency and is
		// replaced while it waits never gets a job or an annotation.
		{name: "cancelled before any job was created", workflow: "Rekor Monitor", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood, "jobs-42.json": noJobs},
			wantPost: "false", wantDetail: "it was cancelled before any job was created, and a newer scheduled run was waiting"},
		// A quiet run needs no previous run, so it reads no earlier run's jobs.
		{name: "cancelled before any job was created, after a cancelled run", workflow: "Rekor Monitor", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevCancelledToday, "jobs-42.json": noJobs},
			wantPost: "false", wantDetail: "it was cancelled before any job was created, and a newer scheduled run was waiting",
			notCalled: []string{"actions/runs/41/"}},
		{name: "cancelled before any job was created, no newer scheduled run", workflow: "Rekor Monitor", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": runsJSON(t, current, prev("success", sameDay)), "jobs-42.json": noJobs},
			wantPost: "true", wantDetail: "it was cancelled before any job was created, and no newer scheduled run was waiting", noNote: true},
		{name: "cancelled before any job was created, the only newer scheduled run created after it ended", workflow: "Rekor Monitor", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": runsJSON(t, newerLater, current, prev("success", sameDay)), "jobs-42.json": noJobs},
			wantPost: "true", wantDetail: "it was cancelled before any job was created, and no newer scheduled run was waiting", noNote: true},
		{name: "cancelled before any job was created, runs lookup error", workflow: "Rekor Monitor", conclusion: "cancelled",
			fixtures: map[string]string{"jobs-42.json": noJobs},
			wantPost: "true", wantDetail: "it was cancelled before any job was created, and the scheduled runs around it could not be listed",
			noNote: true},
		{name: "jobs response without jobs", workflow: "Rekor Monitor", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood, "jobs-42.json": `{"total_count":0}`},
			wantPost: "true", wantDetail: "the reason for the cancel could not be read", noNote: true},
		{name: "jobs only on the second page", workflow: "BOM Refresh", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood,
				"jobs-42.json":       noJobs + "\n" + `{"jobs":[{"id":2,"conclusion":"cancelled"}]}`,
				"annotations-2.json": annotationsJSON(t, annotationTimeout)},
			wantPost: "true", wantDetail: "a job exceeded its timeout"},
		{name: "unrecognized reason", workflow: "BOM Refresh", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood, "jobs-42.json": cancelledJob,
				"annotations-2.json": annotationsJSON(t, annotationTaskCancel)},
			wantPost: "true", wantDetail: "the reason for the cancel was not recognized"},
		{name: "jobs API error", workflow: "BOM Refresh", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood},
			wantPost: "true", wantDetail: "the reason for the cancel could not be read", noNote: true},
		{name: "annotations API error", workflow: "BOM Refresh", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood, "jobs-42.json": cancelledJob},
			wantPost: "true", wantDetail: "the reason for the cancel could not be read", noNote: true},
		{name: "jobs response not JSON", workflow: "BOM Refresh", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood, "jobs-42.json": "<html>"},
			wantPost: "true", wantDetail: "the reason for the cancel could not be read", noNote: true},
		{name: "annotations response not JSON", workflow: "BOM Refresh", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevGood, "jobs-42.json": cancelledJob, "annotations-2.json": "<html>"},
			wantPost: "true", wantDetail: "the reason for the cancel could not be read", noNote: true},

		// A replaced run stays quiet only when a newer scheduled run can report
		// in its place, and a chain of replaced runs still posts.
		{name: "superseded after a failure the day before", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prevDayBefore("failure")),
				"jobs-42.json": cancelledJob, "annotations-2.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "false", wantDetail: replacedDetail},
		{name: "superseded by a run that is not scheduled", workflow: "Weekly Image Vulnerability Scan", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": runsJSON(t, current, prev("success", sameDay)),
				"jobs-42.json": cancelledJob, "annotations-2.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "true", wantDetail: "a run that is not scheduled replaced it", noNote: true},
		// A scheduled run created only after this run was canceled was not
		// waiting, so a dispatched run in the same concurrency group replaced
		// this one, and nobody watches a dispatched run's result for it.
		{name: "superseded, the only newer scheduled run created after it ended", workflow: "Coverage Matrix Refresh", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": runsJSON(t, newerLater, current, prev("success", sameDay)),
				"jobs-42.json": cancelledJob, "annotations-2.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "true", wantDetail: "a run that is not scheduled replaced it", noNote: true},
		{name: "superseded, a newer scheduled run created as it ended", workflow: "Coverage Matrix Refresh", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": runsJSON(t,
				workflowRun{ID: 43, Status: "in_progress", CreatedAt: decideRunUpdated, UpdatedAt: decideRunUpdated},
				current, prev("success", sameDay)),
				"jobs-42.json": cancelledJob, "annotations-2.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "false", wantDetail: replacedDetail},
		{name: "superseded after a cancelled run", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prevDayBefore("cancelled")),
				"jobs-42.json": cancelledJob, "annotations-2.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "true", wantDetail: "a newer run replaced it, and the scheduled run before it was cancelled too", noNote: true},
		// The page lists an older success ahead of run 41, which was canceled.
		// Runs are read by creation time, so run 41 is the run before it.
		{name: "superseded after a cancelled run, listed after an older run", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current,
				workflowRun{ID: 39, Conclusion: "success", CreatedAt: "2026-06-29T09:00:00Z", UpdatedAt: "2026-06-29T09:20:00Z"},
				prevDayBefore("cancelled")),
				"jobs-42.json": cancelledJob, "annotations-2.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "true", wantDetail: "a newer run replaced it, and the scheduled run before it was cancelled too", noNote: true},
		// The cancel rules read the run before it even when that run has no
		// job.
		{name: "superseded after a run cancelled before any job was created", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prev("cancelled", sameDay), beforePrev("success")),
				"jobs-42.json": cancelledJob, "annotations-2.json": annotationsJSON(t, annotationSuperseded), "jobs-41.json": noJobs},
			wantPost: "true", wantDetail: "a newer run replaced it, and the scheduled run before it was cancelled too", noNote: true},
		{name: "superseded with no earlier run", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current),
				"jobs-42.json": cancelledJob, "annotations-2.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "true", wantDetail: "a newer run replaced it, and no earlier scheduled run was found", noNote: true},
		// The cancel rules read the ten newest earlier runs. An eleventh serves
		// only as the run before a previous run.
		{name: "superseded with only the tenth earlier run completed", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": successAfterInProgress(9),
				"jobs-42.json": cancelledJob, "annotations-2.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "false", wantDetail: replacedDetail},
		{name: "superseded with only the eleventh earlier run completed", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": successAfterInProgress(10),
				"jobs-42.json": cancelledJob, "annotations-2.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "true", wantDetail: "a newer run replaced it, and no earlier scheduled run was found", noNote: true},
		{name: "superseded, runs lookup error", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "cancelled",
			fixtures: map[string]string{"jobs-42.json": cancelledJob, "annotations-2.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "true", wantDetail: "a newer run replaced it, and the scheduled runs around it could not be listed", noNote: true},
		{name: "superseded twice, the first already posted today", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prev("cancelled", sameDay), beforePrev("cancelled")),
				"jobs-42.json": cancelledJob, "annotations-2.json": annotationsJSON(t, annotationSuperseded),
				"jobs-41.json": prevCancelledJob, "annotations-12.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "false", wantDetail: quietDetail},

		// A re-run attempt was started by a person.
		{name: "re-run attempt", workflow: "BOM Refresh", conclusion: "failure", attempt: "2",
			wantPost: "false", wantDetail: "it is re-run attempt 2, which a person started", noLookup: true},
		{name: "attempt not a number", workflow: "BOM Refresh", conclusion: "failure", attempt: "two",
			fixtures: map[string]string{"runs.json": prevGood}, wantPost: "true"},
		{name: "first attempt", workflow: "BOM Refresh", conclusion: "failure", attempt: "1",
			fixtures: map[string]string{"runs.json": prevGood}, wantPost: "true"},
		// The previous run's failed re-run posted nothing, so it does not stand
		// for today's message.
		{name: "previous run's latest attempt is a re-run", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, current,
				workflowRun{ID: 41, Conclusion: "failure", CreatedAt: "2026-06-29T10:00:00Z", UpdatedAt: sameDay, RunAttempt: 2})},
			wantPost: "true"},

		// One message per UTC day while it keeps failing.
		{name: "previous failed the same day", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevFailedToday},
			wantPost: "false", wantDetail: quietDetail,
			// A plain failure is judged without the run before it.
			notCalled: []string{"api repos/NVIDIA/aicr/actions/runs/40"},
			wantCalls: map[string]int{"/scheduled-run-failure-notify.yaml/runs?event=workflow_run&created=%3E%3D2026-06-30&per_page=100": 1}},
		// The previous run's message stands for today's only once the
		// notifier's run for it left a receipt.
		{name: "previous failed the same day, no notifier run for it", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevFailedToday, "notifier-runs.json": notifierRunsJSON(t)},
			wantPost: "true"},
		{name: "previous failed the same day, only other runs' notifier runs succeeded", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevFailedToday, "notifier-runs.json": notifierRunsJSON(t, 40, 410, 4)},
			wantPost: "true"},
		// The notifier run for the previous run succeeded without posting,
		// as it does when a run it read then was later deleted, so it holds
		// nothing.
		{name: "previous failed the same day, its notifier run stayed quiet", workflow: "BOM Refresh", conclusion: "failure",
			fixtures:  map[string]string{"runs.json": prevFailedToday, "notifier-jobs-9041-1.json": notifierJobsJSON(t, notifierQuiet...)},
			wantPost:  "true",
			wantCalls: map[string]int{"api repos/NVIDIA/aicr/actions/runs/9041/attempts/1/jobs?per_page=100": 1}},
		// The previous run was itself held on an earlier receipt, which
		// passes on to this one.
		{name: "previous failed the same day, its notifier run was held", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevFailedToday, "notifier-jobs-9041-1.json": notifierJobsJSON(t, notifierHeld...)},
			wantPost: "false", wantDetail: quietDetail},
		{name: "previous failed the same day, notifier jobs lookup error", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevFailedToday}, noNotifierJobs: true,
			wantPost: "true"},
		{name: "previous failed the same day, notifier jobs response not JSON", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevFailedToday, "notifier-jobs-9041-1.json": "<html>"},
			wantPost: "true"},
		{name: "previous failed the same day, notifier runs lookup error", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevFailedToday}, noNotifierRuns: true,
			wantPost: "true"},
		{name: "previous failed the same day, notifier runs response not JSON", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevFailedToday, "notifier-runs.json": "<html>"},
			wantPost: "true"},
		{name: "previous failed the same day, a notifier run has no title", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevFailedToday,
				"notifier-runs.json": `{"total_count":2,"workflow_runs":[{"id":1,"display_title":null},{"id":2,"run_attempt":1,"display_title":"Notify for run 41 attempt 1 of BOM Refresh"}]}`},
			wantPost: "false", wantDetail: quietDetail},
		// The previous run was re-run after this run listed it, and that
		// re-run's notifier succeeded without posting, which is no receipt.
		{name: "previous failed the same day, only its re-run's notifier run succeeded", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevFailedToday,
				"notifier-runs.json": `{"total_count":1,"workflow_runs":[{"id":2,"run_attempt":1,"display_title":"Notify for run 41 attempt 2 of BOM Refresh"}]}`},
			wantPost: "true"},
		// The previous run was re-run after this run listed it but before
		// this run found its receipt, so the listed attempt is stale.
		{name: "previous failed the same day, re-run after the runs were listed", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevFailedToday,
				"run-41.json": `{"id":41,"status":"in_progress","conclusion":null,"run_attempt":2}`},
			wantPost: "true",
			// A read of the attempt made before the receipt is found could miss
			// a re-run started between the two.
			wantOrder: []string{"api repos/NVIDIA/aicr/actions/runs/9041/attempts/1/jobs?per_page=100", "api repos/NVIDIA/aicr/actions/runs/41"}},
		{name: "previous failed the same day, its run cannot be read again", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevFailedToday, "run-41.json": "<html>"},
			wantPost: "true"},
		// The notifier run for the previous run's first attempt was itself
		// re-run, and that re-run of the notifier delivered the message.
		{name: "previous failed the same day, a re-run of its notifier run succeeded", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevFailedToday,
				"notifier-runs.json":     `{"total_count":1,"workflow_runs":[{"id":2,"run_attempt":2,"conclusion":"success","display_title":"Notify for run 41 attempt 1 of BOM Refresh"}]}`,
				"notifier-jobs-2-1.json": notifierJobsJSON(t, notifierFailed...),
				"notifier-jobs-2-2.json": notifierJobsJSON(t, notifierPosted...)},
			wantPost: "false", wantDetail: quietDetail},
		// The notifier run posted, and a person then re-ran it. The re-run's
		// result does not hide the first attempt's receipt.
		{name: "previous failed the same day, a re-run of its notifier run failed", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevFailedToday,
				"notifier-runs.json":     `{"total_count":1,"workflow_runs":[{"id":2,"run_attempt":2,"status":"completed","conclusion":"failure","display_title":"Notify for run 41 attempt 1 of BOM Refresh"}]}`,
				"notifier-jobs-2-2.json": notifierJobsJSON(t, notifierFailed...)},
			wantPost: "false", wantDetail: quietDetail},
		{name: "previous failed the same day, a re-run of its notifier run is in progress", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevFailedToday,
				"notifier-runs.json":     `{"total_count":1,"workflow_runs":[{"id":2,"run_attempt":2,"status":"in_progress","conclusion":null,"display_title":"Notify for run 41 attempt 1 of BOM Refresh"}]}`,
				"notifier-jobs-2-2.json": notifierJobsJSON(t, stepResult{"Decide whether to post", ""})},
			wantPost: "false", wantDetail: quietDetail},
		{name: "previous failed the same day, a notifier run has no attempt number", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevFailedToday,
				"notifier-runs.json": `{"total_count":1,"workflow_runs":[{"id":2,"display_title":"Notify for run 41 attempt 1 of BOM Refresh"}]}`},
			wantPost: "true"},
		// Whether this cancel would post or stay quiet, a message about the
		// previous run stands for it today.
		{name: "cancel reason unreadable after a failure the same day", workflow: "BOM Refresh", conclusion: "cancelled",
			fixtures: map[string]string{"runs.json": prevFailedToday},
			wantPost: "false", wantDetail: quietDetail},
		{name: "previous failed the day before", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, current, prevDayBefore("failure"))},
			wantPost: "true"},
		// This run was created on 2026-06-30 but completed on 2026-07-01, so a
		// failure that completed on 2026-06-30 was another day, and its note
		// names 2026-07-01.
		{name: "this run completed the day after the previous failure", workflow: "BOM Refresh", conclusion: "failure",
			createdAt: "2026-06-30T23:50:00Z", updatedAt: "2026-07-01T00:10:00Z",
			fixtures: map[string]string{"runs.json": runsJSON(t,
				workflowRun{ID: 42, Conclusion: "failure", CreatedAt: "2026-06-30T23:50:00Z", UpdatedAt: "2026-07-01T00:10:00Z"},
				workflowRun{ID: 41, Conclusion: "failure", CreatedAt: "2026-06-30T22:00:00Z", UpdatedAt: "2026-06-30T22:20:00Z"})},
			wantPost: "true"},
		// The previous run was created the day before and completed today, so
		// its completion is what counts.
		{name: "previous created the day before, completed today", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, current,
				workflowRun{ID: 41, Conclusion: "failure", CreatedAt: "2026-06-29T23:50:00Z", UpdatedAt: "2026-06-30T00:30:00Z"})},
			wantPost: "false", wantDetail: quietDetail,
			wantCalls: map[string]int{"/scheduled-run-failure-notify.yaml/runs?event=workflow_run&created=%3E%3D2026-06-30&per_page=100": 1}},
		// An old run's updated_at can move long after it completed, so only a
		// run created within two days counts.
		{name: "previous created just under two days before", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, current,
				workflowRun{ID: 41, Conclusion: "failure", CreatedAt: "2026-06-28T10:30:00Z", UpdatedAt: sameDay})},
			wantPost: "false", wantDetail: quietDetail},
		{name: "previous created three days before", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, current,
				workflowRun{ID: 41, Conclusion: "failure", CreatedAt: "2026-06-27T10:00:00Z", UpdatedAt: sameDay})},
			wantPost: "true"},
		{name: "previous still in progress is skipped", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, current,
				workflowRun{ID: 41, Status: "in_progress", CreatedAt: "2026-06-30T09:00:00Z", UpdatedAt: "2026-06-30T09:00:00Z"},
				beforePrev("failure"))},
			wantPost: "false", wantDetail: quietDetail},
		// Run 41 succeeded after run 40's failure and is being re-run. Its
		// first attempt ended run 40's failures, so run 40's message does not
		// stand for this one.
		{name: "previous re-run still in progress after a failure the same day", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, current,
				workflowRun{ID: 41, Status: "in_progress", CreatedAt: "2026-06-30T09:00:00Z", UpdatedAt: "2026-06-30T09:50:00Z", RunAttempt: 2},
				beforePrev("failure"))},
			wantPost: "true", notCalled: []string{"/actions/runs/9040/attempts/"}},
		{name: "previous re-run queued after a failure the same day", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, current,
				workflowRun{ID: 41, Status: "queued", CreatedAt: "2026-06-30T09:00:00Z", UpdatedAt: "2026-06-30T09:50:00Z", RunAttempt: 2},
				beforePrev("failure"))},
			wantPost: "true"},
		// A timeout posts whatever the run before it was, so run 40 is not
		// read again, and a failed read of it cannot matter.
		{name: "previous timed out the same day", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevCancelledToday,
				"jobs-41.json": prevCancelledJob, "annotations-12.json": annotationsJSON(t, annotationTimeout, annotationCanceled),
				"run-40.json": "<html>"},
			wantPost: "false", wantDetail: quietDetail, notCalled: []string{"api repos/NVIDIA/aicr/actions/runs/40"}},
		// Run 43 was created at 10:15, while run 41 waited behind this run,
		// and replaced it at 10:20, so run 41 posted nothing.
		{name: "previous replaced by a newer scheduled run the same day", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prev("cancelled", "2026-06-30T10:20:00Z"), beforePrev("success")),
				"jobs-41.json": prevCancelledJob, "annotations-12.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "true"},
		// No scheduled run was created while run 41 ran, so a dispatched run
		// replaced it, and run 41 posted. Its receipt stands for this run.
		{name: "previous replaced by a dispatched run the same day", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevCancelledToday,
				"jobs-41.json": prevCancelledJob, "annotations-12.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "false", wantDetail: quietDetail},
		// A run a dispatched run replaced posts whatever the run before it
		// was, so run 40 is neither read again nor needed to be confirmed.
		{name: "previous replaced by a dispatched run the same day, the run before it unreadable", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevCancelledToday,
				"jobs-41.json": prevCancelledJob, "annotations-12.json": annotationsJSON(t, annotationSuperseded),
				"run-40.json": "<html>"},
			wantPost: "false", wantDetail: quietDetail, notCalled: []string{"api repos/NVIDIA/aicr/actions/runs/40"}},
		{name: "previous replaced by a dispatched run the same day, the run before it re-run since", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prev("cancelled", sameDay),
				workflowRun{ID: 40, Conclusion: "success", CreatedAt: "2026-06-30T08:00:00Z", UpdatedAt: "2026-06-30T08:20:00Z", RunAttempt: 2}),
				"jobs-41.json": prevCancelledJob, "annotations-12.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "false", wantDetail: quietDetail},
		{name: "previous replaced by a dispatched run the same day, its notifier run stayed quiet", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevCancelledToday,
				"jobs-41.json": prevCancelledJob, "annotations-12.json": annotationsJSON(t, annotationSuperseded),
				"notifier-jobs-9041-1.json": notifierJobsJSON(t, notifierQuiet...)},
			wantPost: "true"},
		// This run is the newer scheduled run that replaced run 41, so run 41
		// posted nothing, though no scheduled run was created after this one.
		{name: "previous replaced by this run", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, current, prev("cancelled", "2026-06-30T10:00:30Z"), beforePrev("success")),
				"jobs-41.json": prevCancelledJob, "annotations-12.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "true"},
		// A timeout posts whatever the run before it was, so a run before it that
		// may exist past the listed page changes nothing. The replaced job is
		// listed first, since the jobs after one that timed out are not read.
		{name: "previous timed out beside a replaced job, no run before it on the listed page", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prev("cancelled", replacedByThis)),
				"jobs-41.json":        `{"total_count":2,"jobs":[{"id":12,"conclusion":"cancelled"},{"id":13,"conclusion":"cancelled"}]}`,
				"annotations-12.json": annotationsJSON(t, annotationSuperseded),
				"annotations-13.json": annotationsJSON(t, annotationTimeout)},
			wantPost: "false", wantDetail: quietDetail},
		// The same, with run 40 listed. It is not read again, so a failed
		// read of it cannot matter.
		{name: "previous timed out beside a replaced job, the run before it unreadable", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prev("cancelled", replacedByThis), beforePrev("success")),
				"jobs-41.json":        `{"total_count":2,"jobs":[{"id":12,"conclusion":"cancelled"},{"id":13,"conclusion":"cancelled"}]}`,
				"annotations-12.json": annotationsJSON(t, annotationSuperseded),
				"annotations-13.json": annotationsJSON(t, annotationTimeout),
				"run-40.json":         "<html>"},
			wantPost: "false", wantDetail: quietDetail, notCalled: []string{"api repos/NVIDIA/aicr/actions/runs/40"}},
		{name: "previous replaced after a cancelled run the same day", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prev("cancelled", replacedByThis), beforePrev("cancelled")),
				"jobs-41.json": prevCancelledJob, "annotations-12.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "false", wantDetail: quietDetail,
			wantOrder: []string{"api repos/NVIDIA/aicr/actions/runs/9041/attempts/1/jobs?per_page=100", "api repos/NVIDIA/aicr/actions/runs/40"}},
		// Run 40 was re-run after this run listed the runs, so the previous
		// run's notifier may have judged run 41 differently.
		{name: "previous replaced after a cancelled run the same day, the run before it re-run after the runs were listed",
			workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prev("cancelled", replacedByThis), beforePrev("cancelled")),
				"jobs-41.json": prevCancelledJob, "annotations-12.json": annotationsJSON(t, annotationSuperseded),
				"run-40.json": `{"id":40,"status":"in_progress","conclusion":null,"run_attempt":2}`},
			wantPost: "true"},
		{name: "previous replaced after a cancelled run the same day, the run before it cannot be read again",
			workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prev("cancelled", replacedByThis), beforePrev("cancelled")),
				"jobs-41.json": prevCancelledJob, "annotations-12.json": annotationsJSON(t, annotationSuperseded),
				"run-40.json": "<html>"},
			wantPost: "true"},
		// The previous run's own notifier saw run 40 as it was before this re-run
		// or this late completion, so its judgment cannot be rebuilt.
		{name: "previous replaced, the run before it re-run since", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prev("cancelled", replacedByThis),
				workflowRun{ID: 40, Conclusion: "cancelled", CreatedAt: "2026-06-30T08:00:00Z", UpdatedAt: "2026-06-30T09:10:00Z", RunAttempt: 2}),
				"jobs-41.json": prevCancelledJob, "annotations-12.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "true"},
		// Run 40 is being re-run, so the runs list skips it for completed runs,
		// but run 39 is not what the previous run's notifier saw.
		{name: "previous replaced, the run before it still being re-run", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prev("cancelled", replacedByThis),
				workflowRun{ID: 40, Status: "in_progress", CreatedAt: "2026-06-29T10:00:00Z", UpdatedAt: "2026-06-30T09:40:00Z", RunAttempt: 2},
				workflowRun{ID: 39, Conclusion: "cancelled", CreatedAt: "2026-06-28T10:00:00Z", UpdatedAt: "2026-06-28T10:20:00Z"}),
				"jobs-41.json": prevCancelledJob, "annotations-12.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "true"},
		// With no earlier run at all, the previous run's own notifier found none
		// either, so it posted.
		{name: "previous replaced, no run before it", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsPageJSON(t, 3, newer, current, prev("cancelled", replacedByThis)),
				"jobs-41.json": prevCancelledJob, "annotations-12.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "false", wantDetail: quietDetail},
		// More runs exist past the listed page, or the response does not say,
		// so the run before the previous one may exist, and the previous run's
		// notifier may have seen it.
		{name: "previous replaced, no run before it on the listed page", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prev("cancelled", replacedByThis)),
				"jobs-41.json": prevCancelledJob, "annotations-12.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "true"},
		{name: "previous replaced, no run before it and no total", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsPageJSON(t, -1, newer, current, prev("cancelled", replacedByThis)),
				"jobs-41.json": prevCancelledJob, "annotations-12.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "true"},
		{name: "previous replaced, the run before it completed after it", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prev("cancelled", replacedByThis),
				workflowRun{ID: 40, Conclusion: "cancelled", CreatedAt: "2026-06-30T08:00:00Z", UpdatedAt: "2026-06-30T10:05:00Z"}),
				"jobs-41.json": prevCancelledJob, "annotations-12.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "true"},
		{name: "previous cancelled before any job was created the same day", workflow: "Rekor Monitor", conclusion: "startup_failure",
			fixtures: map[string]string{"runs.json": prevCancelledToday, "jobs-41.json": noJobs},
			wantPost: "true"},
		// A run that outlives the schedule interval long enough that the next
		// scheduled run replaces the one waiting behind it leaves that one
		// canceled before any job was created, and it stands for nothing.
		{name: "failed the same day before a run cancelled before any job was created", workflow: "Rekor Monitor", conclusion: "startup_failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prev("cancelled", sameDay), beforePrev("cancelled")),
				"jobs-41.json": noJobs, "jobs-40.json": cancelledJob,
				"annotations-2.json": annotationsJSON(t, annotationTimeout, annotationCanceled)},
			wantPost: "false", wantDetail: quietDetail},
		{name: "failed the same day before a run whose jobs cannot be read", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prev("cancelled", sameDay), beforePrev("failure"))},
			wantPost: "true"},
		{name: "failed the same day before a run whose jobs response lacks the jobs key", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prev("cancelled", sameDay), beforePrev("failure")),
				"jobs-41.json": `{"total_count":0}`},
			wantPost: "true"},
		{name: "failed the same day before two runs cancelled before any job was created", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prev("cancelled", sameDay),
				workflowRun{ID: 40, Conclusion: "cancelled", CreatedAt: "2026-06-30T08:00:00Z", UpdatedAt: "2026-06-30T09:00:00Z"},
				workflowRun{ID: 39, Conclusion: "failure", CreatedAt: "2026-06-30T07:00:00Z", UpdatedAt: "2026-06-30T07:20:00Z"}),
				"jobs-41.json": noJobs, "jobs-40.json": noJobs},
			wantPost: "false", wantDetail: quietDetail,
			// Whether a run has a job needs one job, not every page.
			notCalled: []string{"--paginate repos/NVIDIA/aicr/actions/runs/41/", "--paginate repos/NVIDIA/aicr/actions/runs/40/"}},
		// Run 41 was re-run, and the re-run was canceled before any job was
		// created. Run 41 still stands as the previous run, and a re-run never
		// stands for the day's message.
		{name: "failed the same day before a re-run cancelled before any job was created", workflow: "UAT Janitor", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current,
				workflowRun{ID: 41, Conclusion: "cancelled", CreatedAt: "2026-06-30T09:00:00Z", UpdatedAt: "2026-06-30T09:40:00Z", RunAttempt: 2},
				beforePrev("failure")),
				"jobs-41.json": noJobs},
			wantPost: "true", notCalled: []string{"actions/runs/41/"}},
		// A canceled re-run is never looked up, whether or not it has a job.
		{name: "failed the same day after a cancelled re-run that has a job", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current,
				workflowRun{ID: 41, Conclusion: "cancelled", CreatedAt: "2026-06-30T09:00:00Z", UpdatedAt: "2026-06-30T09:40:00Z", RunAttempt: 2},
				beforePrev("success")),
				"jobs-41.json": prevCancelledJob, "annotations-12.json": annotationsJSON(t, annotationTimeout)},
			wantPost: "true", notCalled: []string{"actions/runs/41/"}},
		// Run 41, created at 09:00, was waiting when run 40 was replaced at
		// 09:00:30 while run 39 succeeded, so run 40 posted nothing, and run
		// 41, between this run and run 40, stands for nothing.
		{name: "failed the same day after a replaced run and a run cancelled before any job was created", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prev("cancelled", sameDay),
				workflowRun{ID: 40, Conclusion: "cancelled", CreatedAt: "2026-06-30T08:00:00Z", UpdatedAt: "2026-06-30T09:00:30Z"},
				workflowRun{ID: 39, Conclusion: "success", CreatedAt: "2026-06-30T07:00:00Z", UpdatedAt: "2026-06-30T07:20:00Z"}),
				"jobs-41.json": noJobs, "jobs-40.json": prevCancelledJob, "annotations-12.json": annotationsJSON(t, annotationSuperseded)},
			wantPost: "true"},
		{name: "failed the same day after a replaced run, on a full page", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: fullPage, wantPost: "false", wantDetail: quietDetail},
		{name: "failed the same day after a replaced run, listed last on a full page", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: fullPageLate, wantPost: "false", wantDetail: quietDetail},
		// The page lists an older success ahead of run 41, which failed the same
		// day. Runs are read by creation time, so run 41 is the previous run.
		{name: "previous failed the same day, listed after an older run", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current,
				workflowRun{ID: 39, Conclusion: "success", CreatedAt: "2026-06-29T09:00:00Z", UpdatedAt: "2026-06-29T09:20:00Z"},
				prev("failure", sameDay))},
			wantPost: "false", wantDetail: quietDetail},
		// Run 32 was replaced while run 31 succeeded, so it posted nothing.
		{name: "replaced the same day as the tenth earlier run", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: replacedTenth("success", 13), wantPost: "true"},
		// Run 32 was replaced after run 31 was canceled too, so it posted.
		{name: "replaced the same day as the tenth earlier run, after a cancelled run", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: replacedTenth("cancelled", 1000), wantPost: "false", wantDetail: quietDetail},
		{name: "failed the same day as the tenth earlier run", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: failedTenth, wantPost: "false", wantDetail: quietDetail},
		{name: "failed the same day as the eleventh earlier run", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: failedEleventh, wantPost: "true"},
		// Run 41 has a canceled job, but its annotations cannot be read.
		{name: "previous cancel reason unreadable", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": prevCancelledToday, "jobs-41.json": prevCancelledJob},
			wantPost: "true"},
		{name: "previous self-reporting failure", workflow: "Rekor Monitor", conclusion: "startup_failure",
			fixtures: map[string]string{"runs.json": prevFailedToday}, wantPost: "true"},
		{name: "previous startup failure, self-reporting", workflow: "Rekor Monitor", conclusion: "startup_failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, current, prev("startup_failure", sameDay))},
			wantPost: "false", wantDetail: quietDetail},
		{name: "no previous run", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current)}, wantPost: "true"},
		{name: "runs lookup error", workflow: "BOM Refresh", conclusion: "failure", wantPost: "true"},
		{name: "runs response not JSON", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": "<html>"}, wantPost: "true"},
		// Run 40 failed the same day and comes first, and run 43 failed later,
		// but the run before 42 is 41, which succeeded.
		{name: "previous run picked by creation time", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t,
				workflowRun{ID: 40, Conclusion: "failure", CreatedAt: "2026-06-30T08:00:00Z", UpdatedAt: "2026-06-30T08:20:00Z"},
				workflowRun{ID: 43, Conclusion: "failure", CreatedAt: "2026-06-30T11:00:00Z", UpdatedAt: "2026-06-30T11:20:00Z"},
				current, prev("success", sameDay))},
			wantPost: "true"},
		// The entry right after this run is run 40, which failed the same day,
		// but run 41 was created after it and succeeded.
		{name: "previous run not picked by position after this one", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, beforePrev("failure"), prev("success", sameDay))},
			wantPost: "true"},
		// Run 38 succeeded on a re-run today, so it was updated last, but run
		// 41 was created last and failed the same day after run 40 succeeded.
		{name: "previous run picked by creation time, not by update", workflow: "BOM Refresh", conclusion: "failure",
			fixtures: map[string]string{"runs.json": runsJSON(t, newer, current, prev("failure", sameDay), beforePrev("success"),
				workflowRun{ID: 38, Conclusion: "success", CreatedAt: "2026-06-29T08:00:00Z", UpdatedAt: "2026-06-30T09:40:00Z", RunAttempt: 2})},
			wantPost: "false", wantDetail: quietDetail},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			fixtures := filepath.Join(dir, "fixtures")
			if err := os.Mkdir(fixtures, 0o700); err != nil {
				t.Fatal(err)
			}
			files := map[string]string{}
			maps.Copy(files, tt.fixtures)
			if _, ok := files["notifier-runs.json"]; !ok && !tt.noNotifierRuns {
				files["notifier-runs.json"] = notifierRunsJSON(t, listedRunIDs(files["runs.json"])...)
			}
			for _, id := range listedRunIDs(files["notifier-runs.json"]) {
				file := fmt.Sprintf("notifier-jobs-%d-1.json", id)
				if _, ok := files[file]; !ok && !tt.noNotifierJobs {
					files[file] = notifierJobsJSON(t, notifierPosted...)
				}
			}
			for file, content := range files {
				if err := os.WriteFile(filepath.Join(fixtures, file), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			createdAt, updatedAt := decideRunCreated, decideRunUpdated
			if tt.createdAt != "" {
				createdAt, updatedAt = tt.createdAt, tt.updatedAt
			}
			calls := filepath.Join(dir, "gh-calls")
			outputs, log, err := runStep(t, script, dir,
				"PATH="+fakeBin(t, "gh", fakeRunAnnotationsGH),
				"GH_CALLS="+calls, "FIXTURES="+fixtures,
				// An empty attempt counts as the first, so most cases also cover that.
				"REPO=NVIDIA/aicr", "RUN_ID=42", "WORKFLOW_ID=7", "RUN_ATTEMPT="+tt.attempt,
				"CREATED_AT="+createdAt, "UPDATED_AT="+updatedAt,
				"WORKFLOW="+tt.workflow, "CONCLUSION="+tt.conclusion,
				"SELF_REPORTING="+stringValue(t, env, "SELF_REPORTING"),
				"POSTED_BY_MAIN_RED="+stringValue(t, env, "POSTED_BY_MAIN_RED"))
			if err != nil {
				t.Fatalf("decide step failed: %v\n%s", err, log)
			}
			wantNote := ""
			if tt.wantPost == "true" && !tt.noNote {
				wantNote = quietNote(updatedAt[:10])
			}
			if outputs["post"] != tt.wantPost || outputs["detail"] != tt.wantDetail || outputs["note"] != wantNote {
				t.Errorf("post=%q detail=%q note=%q, want post=%q detail=%q note=%q\n%s",
					outputs["post"], outputs["detail"], outputs["note"], tt.wantPost, tt.wantDetail, wantNote, log)
			}
			// Only a run held on an earlier receipt passes that receipt on.
			wantHeld := ""
			if tt.wantDetail == quietDetail {
				wantHeld = "true"
			}
			if outputs["held"] != wantHeld {
				t.Errorf("held=%q, want %q\n%s", outputs["held"], wantHeld, log)
			}
			if _, statErr := os.Stat(calls); tt.noLookup && statErr == nil {
				t.Errorf("called the GitHub API, want no call\n%s", log)
			}
			if len(tt.notCalled) > 0 {
				made := string(readFileAt(t, calls))
				for _, path := range tt.notCalled {
					if strings.Contains(made, path) {
						t.Errorf("requested %s, want no request\n%s", path, made)
					}
				}
			}
			for part, want := range tt.wantCalls {
				if got := strings.Count(string(readFileAt(t, calls)), part); got != want {
					t.Errorf("made %d requests containing %s, want %d", got, part, want)
				}
			}
			if len(tt.wantOrder) > 0 {
				made := strings.Split(strings.TrimSpace(string(readFileAt(t, calls))), "\n")
				next := 0
				for _, call := range made {
					if next < len(tt.wantOrder) && call == tt.wantOrder[next] {
						next++
					}
				}
				if next < len(tt.wantOrder) {
					t.Errorf("requests %q not made in that order\n%s", tt.wantOrder, strings.Join(made, "\n"))
				}
			}
		})
	}
}

// TestScheduledRunNotifyPayload runs the post step against a fake curl. The
// payload is built with jq and escapes Slack markup, so a workflow name or
// detail carrying JSON or Slack syntax still produces one plain message.
func TestScheduledRunNotifyPayload(t *testing.T) {
	t.Parallel()
	step := notifyStep(t, "Post to Slack")
	script := stringValue(t, step, "run")
	const runURL = "https://github.com/NVIDIA/aicr/actions/runs/1"
	note := quietNote("2026-06-30")
	tests := []struct {
		name       string
		workflow   string
		conclusion string
		decided    string
		detail     string
		note       string
		want       string
	}{
		{name: "failure", workflow: "BOM Refresh", conclusion: "failure", decided: "success",
			want: "Scheduled run of BOM Refresh failed (failure)\n" + runURL},
		{name: "with note", workflow: "BOM Refresh", conclusion: "failure", decided: "success", note: note,
			want: "Scheduled run of BOM Refresh failed (failure)\n" + runURL + "\n" + note},
		{name: "startup failure", workflow: "Rekor Monitor", conclusion: "startup_failure", decided: "success",
			want: "Scheduled run of Rekor Monitor failed (startup_failure)\n" + runURL},
		{name: "timed out", workflow: "BOM Refresh", conclusion: "timed_out", decided: "success",
			want: "Scheduled run of BOM Refresh failed (timed_out)\n" + runURL},
		{name: "timeout", workflow: "GPU Smoke Test (nvkind + L40G)", conclusion: "cancelled", decided: "success",
			detail: "a job exceeded its timeout", note: note,
			want: "Scheduled run of GPU Smoke Test (nvkind + L40G) failed (cancelled, a job exceeded its timeout)\n" +
				runURL + "\n" + note},
		{name: "unreadable reason", workflow: "BOM Refresh", conclusion: "cancelled", decided: "success",
			detail: "the reason for the cancel could not be read",
			want:   "Scheduled run of BOM Refresh failed (cancelled, the reason for the cancel could not be read)\n" + runURL},
		{name: "decide step failed", workflow: "BOM Refresh", conclusion: "cancelled", decided: "failure", note: note,
			want: "Scheduled run of BOM Refresh failed (cancelled, the notifier could not tell why the run ended)\n" + runURL},
		{name: "decide step failed on a failure", workflow: "BOM Refresh", conclusion: "failure", decided: "failure",
			want: "Scheduled run of BOM Refresh failed (failure, the notifier could not tell why the run ended)\n" + runURL},
		{name: "slack markup in detail", workflow: "BOM Refresh", conclusion: "cancelled", decided: "success",
			detail: "<!channel> R&D <https://example.com|job>",
			want: "Scheduled run of BOM Refresh failed (cancelled, &lt;!channel&gt; R&amp;D &lt;https://example.com|job&gt;)\n" +
				runURL},
		{name: "quotes", workflow: `Bob's "nightly" scan`, conclusion: "failure", decided: "success",
			want: `Scheduled run of Bob's "nightly" scan failed (failure)` + "\n" + runURL},
		{name: "newline and braces", workflow: "Scan\n{\"text\": \"forged\"}", conclusion: "failure", decided: "success",
			want: "Scheduled run of Scan\n{\"text\": \"forged\"} failed (failure)\n" + runURL},
		{name: "slack markup", workflow: "<!channel> R&D <https://example.com|scan>", conclusion: "failure", decided: "success",
			want: "Scheduled run of &lt;!channel&gt; R&amp;D &lt;https://example.com|scan&gt; failed (failure)\n" + runURL},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			posted := filepath.Join(dir, "posted")
			lastArg := filepath.Join(dir, "last-arg")
			headers := filepath.Join(dir, "headers")
			_, log, err := runStep(t, script, dir, "PATH="+fakeBin(t, "curl", fakeSlackCurl),
				"POSTED="+posted, "HEADERS="+headers, "LAST_ARG="+lastArg, "SLACK_SERVICE=T000/B000/XXXX",
				"SLACK_STATUS=200", "SLACK_BODY=ok", "SLACK_EXIT=0",
				"WORKFLOW="+tt.workflow, "CONCLUSION="+tt.conclusion, "RUN_URL="+runURL,
				"DECIDED="+tt.decided, "DETAIL="+tt.detail, "NOTE="+tt.note)
			if err != nil {
				t.Fatalf("post step failed: %v\n%s", err, log)
			}
			if got, want := string(readFileAt(t, lastArg)), "https://hooks.slack.com/services/T000/B000/XXXX"; got != want {
				t.Errorf("posted to %q, want %q", got, want)
			}
			// curl sends --data as a form without this header, and Slack takes
			// the message as JSON.
			sent := strings.Split(strings.TrimSpace(string(readFileAt(t, headers))), "\n")
			sentJSON := slices.ContainsFunc(sent, func(header string) bool {
				name, value, _ := strings.Cut(header, ":")
				return strings.EqualFold(name, "Content-Type") && strings.TrimSpace(value) == "application/json"
			})
			if !sentJSON {
				t.Errorf("sent headers %q, want Content-Type: application/json", sent)
			}
			var payload map[string]string
			data := readFileAt(t, posted)
			if err := json.Unmarshal(data, &payload); err != nil {
				t.Fatalf("posted invalid JSON %q: %v", data, err)
			}
			if len(payload) != 1 || payload["text"] != tt.want {
				t.Errorf("posted %q, want only text %q", data, tt.want)
			}
		})
	}

	dir := t.TempDir()
	lastArg := filepath.Join(dir, "last-arg")
	_, log, err := runStep(t, script, dir, "PATH="+fakeBin(t, "curl", fakeSlackCurl),
		"POSTED="+filepath.Join(dir, "posted"), "LAST_ARG="+lastArg, "SLACK_SERVICE=",
		"WORKFLOW=BOM Refresh", "CONCLUSION=failure", "RUN_URL="+runURL, "DECIDED=success", "DETAIL=", "NOTE=")
	if err == nil {
		t.Errorf("the post step must fail when SLACK_SERVICE is empty\n%s", log)
	}
	if _, statErr := os.Stat(lastArg); statErr == nil {
		t.Errorf("called curl with an empty SLACK_SERVICE, want no call\n%s", log)
	}
}

// fakeSlackCurl is a curl that writes its --data value to POSTED, each -H
// header to a line of HEADERS and its last argument, the URL, to LAST_ARG. It
// answers with the body SLACK_BODY and the status SLACK_STATUS, then exits
// with SLACK_EXIT, as real curl can after writing a response it did not finish
// receiving. Every caller sets all three so the developer's environment
// cannot. The body goes to the -o file, or stdout without one, and the status
// to stdout when -w '%{http_code}' is given. It fails on any other -w format,
// for which real curl would write something other than the status. It answers
// every request with that one response, so it fails on an option that follows
// redirects, which real curl would follow to another response.
const fakeSlackCurl = `out=/dev/stdout
write_out=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --location|--location-trusted|-L*|-[!-]*L*)
      echo "curl must not follow redirects, got $1" >&2
      exit 2 ;;
  esac
  [[ "$1" == --data ]] && printf '%s' "$2" > "${POSTED}"
  [[ "$1" == -H ]] && printf '%s\n' "$2" >> "${HEADERS}"
  [[ "$1" == -o ]] && out="$2"
  if [[ "$1" == -w && "$2" != '%{http_code}' ]]; then
    echo "fake curl supports only -w '%{http_code}', got $2" >&2
    exit 2
  fi
  [[ "$1" == -w ]] && write_out="$2"
  [[ $# -eq 1 ]] && printf '%s' "$1" > "${LAST_ARG}"
  shift
done
printf '%s' "${SLACK_BODY}" > "${out}"
if [[ -n "${write_out}" ]]; then
  printf '%s' "${SLACK_STATUS}"
fi
exit "${SLACK_EXIT}"`

// TestScheduledRunNotifySlackAcceptance checks that the post step succeeds
// only when Slack accepts the message. The next run reads this step's
// success as the message's delivery.
func TestScheduledRunNotifySlackAcceptance(t *testing.T) {
	t.Parallel()
	script := stringValue(t, notifyStep(t, "Post to Slack"), "run")
	tests := []struct {
		name    string
		status  string
		body    string
		exit    string
		wantErr bool
	}{
		{name: "accepted", status: "200", body: "ok"},
		// curl can write the status and the body and still fail, as on a
		// transfer cut short.
		{name: "accepted, then the transfer failed", status: "200", body: "ok", exit: "18", wantErr: true},
		{name: "accepted, body with a newline", status: "200", body: "ok\n"},
		{name: "redirect", status: "302", body: "", wantErr: true},
		{name: "redirect with body ok", status: "302", body: "ok", wantErr: true},
		{name: "moved permanently", status: "301", body: "", wantErr: true},
		{name: "rejected payload", status: "400", body: "invalid_payload", wantErr: true},
		{name: "no such webhook", status: "404", body: "no_service", wantErr: true},
		{name: "200 with another body", status: "200", body: "<html>", wantErr: true},
		{name: "200 with no body", status: "200", body: "", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			_, log, err := runStep(t, script, dir, "PATH="+fakeBin(t, "curl", fakeSlackCurl),
				"POSTED="+filepath.Join(dir, "posted"), "HEADERS="+filepath.Join(dir, "headers"),
				"LAST_ARG="+filepath.Join(dir, "last-arg"), "SLACK_SERVICE=T000/B000/XXXX",
				"SLACK_STATUS="+tt.status, "SLACK_BODY="+tt.body, "SLACK_EXIT="+cmp.Or(tt.exit, "0"),
				"WORKFLOW=BOM Refresh", "CONCLUSION=failure", "RUN_URL=https://github.com/NVIDIA/aicr/actions/runs/1",
				"DECIDED=success", "DETAIL=", "NOTE=")
			if (err != nil) != tt.wantErr {
				t.Errorf("post step error = %v, wantErr %v\n%s", err, tt.wantErr, log)
			}
		})
	}
}
