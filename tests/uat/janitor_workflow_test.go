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

package uat

import "testing"

const (
	janitorWorkflow = "uat-janitor.yaml"
	janitorDryRun   = "${{ (github.event_name == 'schedule' || inputs.enforce == true) && 'false' || 'true' }}"
)

// TestJanitorDryRunBinding pins which janitor runs delete: scheduled runs and
// a dispatch with enforce=true. The script reads only DRY_RUN, and
// tools/uat-janitor_test.sh sets it itself, so a lost clause would silently
// return scheduled runs to dry-run, and an inverted one would let a
// report-only dispatch delete clusters.
func TestJanitorDryRunBinding(t *testing.T) {
	doc := loadWorkflow(t, janitorWorkflow)
	var w struct {
		On struct {
			WorkflowDispatch struct {
				Inputs map[string]struct {
					Type    string `yaml:"type"`
					Default any    `yaml:"default"`
				} `yaml:"inputs"`
			} `yaml:"workflow_dispatch"`
		} `yaml:"on"`
		Env map[string]string `yaml:"env"`
	}
	if err := doc.Decode(&w); err != nil {
		t.Fatalf("decode %s: %v", janitorWorkflow, err)
	}
	if got := w.Env["DRY_RUN"]; got != janitorDryRun {
		t.Errorf("env.DRY_RUN = %q, want %q", got, janitorDryRun)
	}
	enforce, ok := w.On.WorkflowDispatch.Inputs["enforce"]
	if !ok {
		t.Fatalf("%s workflow_dispatch has no enforce input", janitorWorkflow)
	}
	if enforce.Type != "boolean" || enforce.Default != false {
		t.Errorf("enforce input = type %q default %v, want boolean default false", enforce.Type, enforce.Default)
	}
	// A job or step env that sets DRY_RUN would override the binding above.
	count := 0
	walkStringScalars(doc, func(s string) {
		if s == "DRY_RUN" {
			count++
		}
	})
	if count != 1 {
		t.Errorf("%s names DRY_RUN %d times, want only the workflow env binding", janitorWorkflow, count)
	}
}
