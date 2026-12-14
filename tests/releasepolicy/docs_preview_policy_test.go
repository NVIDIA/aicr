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
	"fmt"
	"strings"
	"testing"
)

// fern-docs-preview-comment.yml builds a preview only for pull requests whose
// branch lives in this repository, with the Fern CLI version it installed. A
// workflow_run workflow runs from the default branch, so no pull request
// exercises its job condition, and no lint reads the step environment.
func TestDocsPreviewBuildsOnlyForRepositoryBranches(t *testing.T) {
	t.Parallel()
	workflow := loadYAML(t, ".github/workflows/fern-docs-preview-comment.yml")
	job := mapValue(t, mapValue(t, workflow, "jobs"), "preview")

	condition := strings.Join(strings.Fields(stringValue(t, job, "if")), " ")
	for _, clause := range []string{
		"github.event.workflow_run.conclusion == 'success'",
		"github.event.workflow_run.event == 'pull_request'",
		"github.event.workflow_run.head_repository.full_name == github.repository",
	} {
		if !strings.Contains(condition, clause) {
			t.Errorf("preview job condition lacks %q: %s", clause, condition)
		}
	}
	if strings.Contains(condition, "||") {
		t.Errorf("preview job condition has an alternative, so its clauses no longer all apply: %s", condition)
	}

	generates := 0
	for _, raw := range sliceValue(t, job, "steps") {
		step, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("preview job step must be a map, got %T", raw)
		}
		run, _ := step["run"].(string)
		if !strings.Contains(run, "fern generate") {
			continue
		}
		generates++
		env, _ := step["env"].(map[string]any)
		if got := fmt.Sprint(env["FERN_NO_VERSION_REDIRECTION"]); got != "true" {
			t.Errorf("step %q runs fern generate with FERN_NO_VERSION_REDIRECTION=%s, want true",
				step["name"], got)
		}
	}
	if generates == 0 {
		t.Error("preview job has no step that runs fern generate")
	}
}
