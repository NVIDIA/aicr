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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// main-red-notify.yaml pages on a failed push run on main. GitHub drops a run
// its branch filters exclude before the job condition is read, and a step
// condition can skip the post, so both are checked with the job condition.
// The condition must be exactly these conjuncts, so a new one fails here until
// this test reads it.
func TestMainRedNotifyPagesPushFailureOnMain(t *testing.T) {
	t.Parallel()
	doc := loadYAML(t, mainRedNotifyPath)
	trigger := mapValue(t, mapValue(t, doc, "on"), "workflow_run")
	if got := stringSlice(trigger["types"]); !slices.Contains(got, "completed") {
		t.Errorf("workflow_run types = %q, want completed among them", got)
	}
	if ignored, ok := trigger["branches-ignore"]; ok {
		t.Errorf("workflow_run sets branches-ignore %v, want only branches, so main cannot be excluded", ignored)
	}
	branches := stringSlice(trigger["branches"])
	if !slices.Contains(branches, "main") {
		t.Errorf("workflow_run branches = %q, want main among them", branches)
	}
	for _, branch := range branches {
		if strings.HasPrefix(branch, "!") {
			t.Errorf("workflow_run branches has negation %q, which can exclude main", branch)
		}
	}
	jobs := mapValue(t, doc, "jobs")
	if len(jobs) != 1 {
		t.Fatalf("%d jobs, want only notify", len(jobs))
	}
	notify := mapValue(t, jobs, "notify")
	for _, step := range sliceValue(t, notify, "steps") {
		if condition, ok := step.(map[string]any)["if"]; ok {
			t.Errorf("step has if: %v, want every step to run when the job does", condition)
		}
	}
	want := []string{
		"github.event.workflow_run.conclusion == 'failure'",
		"github.event.workflow_run.event == 'push'",
		"github.event.workflow_run.head_branch == 'main'",
	}
	if got := topLevelConjuncts(stringValue(t, notify, "if")); !slices.Equal(got, want) {
		t.Errorf("job condition conjuncts = %q, want %q", got, want)
	}
}

// main-red-notify.yaml finds the workflows it watches by name, so a renamed
// workflow stops paging with no error anywhere, and a watched workflow that
// runs on a schedule pages only when the notify condition admits that event.
func TestMainRedNotifyWatchesNamedWorkflows(t *testing.T) {
	t.Parallel()
	notify := loadYAML(t, ".github/workflows/main-red-notify.yaml")
	watched := stringSlice(mapValue(t, mapValue(t, notify, "on"), "workflow_run")["workflows"])
	if len(watched) == 0 {
		t.Fatal("main-red-notify.yaml watches no workflow")
	}
	condition := stringValue(t, mapValue(t, mapValue(t, notify, "jobs"), "notify"), "if")

	entries, err := os.ReadDir(filepath.Join(repositoryRoot(t), ".github", "workflows"))
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]map[string]any{}
	for _, entry := range entries {
		if ext := filepath.Ext(entry.Name()); ext != ".yaml" && ext != ".yml" {
			continue
		}
		doc := loadYAML(t, filepath.Join(".github", "workflows", entry.Name()))
		if name, ok := doc["name"].(string); ok {
			byName[name] = doc
		}
	}
	for _, name := range watched {
		doc, ok := byName[name]
		if !ok {
			t.Errorf("main-red-notify.yaml watches %q, which no workflow is named", name)
			continue
		}
		triggers, _ := doc["on"].(map[string]any)
		if _, scheduled := triggers["schedule"]; scheduled && !strings.Contains(condition, "event == 'schedule'") {
			t.Errorf("%q runs on a schedule, but main-red-notify.yaml pages on no schedule event: %s", name, condition)
		}
	}
}
