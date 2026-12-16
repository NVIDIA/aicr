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

package ctrf

import (
	"encoding/json"
	"strings"
	"testing"
)

func sampleScaleResult() *ScaleResult {
	return &ScaleResult{
		DefinitionDigest:      "abc123",
		Runner:                ScaleRunnerIdentity{Type: "kube-burner", Version: "v1.2.3", SHA256: "deadbeef"},
		InterpretationVersion: 1,
		Execution:             ScaleExecutionStarted,
		Window:                &ScaleWindow{Start: "2026-01-01T00:00:00Z", End: "2026-01-01T00:05:00Z"},
		ObservedLoad:          []ScaleQuantity{{Name: "ready-nodes", Unit: "nodes", Value: 300}},
		Conditions:            []ScaleConditionResult{{Observation: "podLifecycle", Field: "restarts", Value: "== 0", Met: true}},
		Actions: []ScaleActionResult{{Operation: "delete-pod", Target: "ns/pod-a",
			Replacement: &ScaleReplacement{Count: 2, PodUIDs: []string{"uid-a", "uid-b"}, Complete: true}}},
		Cleanup: ScaleCleanupResidue,
		Residue: []string{"ns/aicr-scale-0000"},
	}
}

// TestScaleResultCloneIsDeep pins that a clone shares no mutable state with
// its source: a later mutation of either must not be visible in the other.
func TestScaleResultCloneIsDeep(t *testing.T) {
	src := sampleScaleResult()
	got := src.Clone()

	if got == src {
		t.Fatal("Clone returned the same pointer")
	}
	if got.Window == src.Window {
		t.Error("Clone aliased Window")
	}

	src.Window.Start = "mutated"
	src.ObservedLoad[0].Name = "mutated"
	src.Conditions[0].Field = "mutated"
	src.Actions[0].Operation = "mutated"
	src.Actions[0].Replacement.Count = 99
	src.Actions[0].Replacement.PodUIDs[0] = "mutated"
	src.Residue[0] = "mutated"

	want := sampleScaleResult()
	if got.Window.Start != want.Window.Start {
		t.Errorf("Window.Start = %q, want %q", got.Window.Start, want.Window.Start)
	}
	if got.ObservedLoad[0].Name != want.ObservedLoad[0].Name {
		t.Errorf("ObservedLoad[0].Name = %q, want %q", got.ObservedLoad[0].Name, want.ObservedLoad[0].Name)
	}
	if got.Conditions[0].Field != want.Conditions[0].Field {
		t.Errorf("Conditions[0].Field = %q, want %q", got.Conditions[0].Field, want.Conditions[0].Field)
	}
	if got.Actions[0].Operation != want.Actions[0].Operation {
		t.Errorf("Actions[0].Operation = %q, want %q", got.Actions[0].Operation, want.Actions[0].Operation)
	}
	if got.Residue[0] != want.Residue[0] {
		t.Errorf("Residue[0] = %q, want %q", got.Residue[0], want.Residue[0])
	}
	// The replacement hangs off the action by pointer, so a shallow copy of
	// the action slice would leave both records naming the same one.
	if got.Actions[0].Replacement == src.Actions[0].Replacement {
		t.Error("Clone aliased Actions[0].Replacement")
	}
	if got.Actions[0].Replacement.Count != want.Actions[0].Replacement.Count {
		t.Errorf("Actions[0].Replacement.Count = %d, want %d",
			got.Actions[0].Replacement.Count, want.Actions[0].Replacement.Count)
	}
	if got.Actions[0].Replacement.PodUIDs[0] != want.Actions[0].Replacement.PodUIDs[0] {
		t.Errorf("Actions[0].Replacement.PodUIDs[0] = %q, want %q",
			got.Actions[0].Replacement.PodUIDs[0], want.Actions[0].Replacement.PodUIDs[0])
	}
}

// A nil replacement is how a record says nothing watched for one, which must
// survive a clone as nil rather than become an empty observation.
func TestScaleActionResultCloneKeepsNoObservationNil(t *testing.T) {
	got := ScaleActionResult{Operation: "restart", Target: "ns/Deployment/a"}.Clone()
	if got.Replacement != nil {
		t.Errorf("Replacement = %+v, want nil", got.Replacement)
	}
}

func TestScaleResultCloneNil(t *testing.T) {
	var s *ScaleResult
	if got := s.Clone(); got != nil {
		t.Errorf("Clone() = %+v, want nil", got)
	}
}

// TestAddResultCopiesScale pins that the builder stores a copy, so mutating
// the ValidatorResult after AddResult cannot alter the built report.
func TestAddResultCopiesScale(t *testing.T) {
	src := sampleScaleResult()
	b := NewBuilder("aicr", "v0", testPhase)
	b.AddResult(&ValidatorResult{Name: "scale-a", Phase: testPhase, Scale: src})

	report := b.Build()
	if len(report.Results.Tests) != 1 {
		t.Fatalf("tests = %d, want 1", len(report.Results.Tests))
	}
	stored := report.Results.Tests[0].Scale
	if stored == nil {
		t.Fatal("TestResult.Scale = nil, want the carried record")
	}
	if stored == src {
		t.Error("AddResult aliased the ValidatorResult's record")
	}

	src.Residue[0] = "mutated"
	src.ObservedLoad[0].Value = 99
	src.Window.End = "mutated"
	// The replacement is the only pointer inside Actions, so it is the one
	// a shallow slice copy would leave aliased.
	src.Actions[0].Replacement.Count = 99
	src.Actions[0].Replacement.PodUIDs[0] = "mutated"
	if stored.Residue[0] == "mutated" || stored.ObservedLoad[0].Value == 99 || stored.Window.End == "mutated" {
		t.Errorf("stored record followed a later mutation: %+v", stored)
	}
	if got := stored.Actions[0].Replacement; got.Count == 99 || got.PodUIDs[0] == "mutated" {
		t.Errorf("stored replacement followed a later mutation: %+v", got)
	}
}

// TestScaleResultOmitsEmptyRunner pins that a record with no runner identity
// renders no runner object. Runner is a value, so only the `omitzero` tag
// keeps an unset one out of the document.
func TestScaleResultOmitsEmptyRunner(t *testing.T) {
	data, err := json.Marshal(&ScaleResult{Cleanup: ScaleCleanupClean})
	if err != nil {
		t.Fatalf("marshal scale result: %v", err)
	}
	if strings.Contains(string(data), `"runner"`) {
		t.Errorf("scale result carries an empty runner object: %s", data)
	}

	withRunner, err := json.Marshal(&ScaleResult{Runner: ScaleRunnerIdentity{Type: "kube-burner"}})
	if err != nil {
		t.Fatalf("marshal scale result: %v", err)
	}
	if !strings.Contains(string(withRunner), `"runner"`) {
		t.Errorf("scale result dropped a set runner: %s", withRunner)
	}
}

// TestAddResultWithoutScaleOmitsField pins that a non-scale result carries no
// scale object at all, so the field never appears in a rendered report for
// the phases that do not produce one.
func TestAddResultWithoutScaleOmitsField(t *testing.T) {
	b := NewBuilder("aicr", "v0", testPhase)
	b.AddResult(&ValidatorResult{Name: "plain", Phase: testPhase})

	data, err := json.Marshal(b.Build())
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	if strings.Contains(string(data), `"scale"`) {
		t.Errorf("report carries a scale object for a non-scale result: %s", data)
	}
}

// SetScaleCleanup exists because AddResult deep-copies the scale record: the
// orchestrator learns what the load left behind only after the result was
// recorded, once the pod is gone and the inventory can be taken.
func TestSetScaleCleanup(t *testing.T) {
	const phase = "scale"
	tests := []struct {
		name     string
		record   *ScaleResult
		target   string
		wantSet  bool
		wantKept string
	}{
		{"on a result that carries a record", sampleScaleResult(), "scenario", true, ""},
		{"on a result the pod reported none on", nil, "scenario", true, ""},
		{"on no such result", sampleScaleResult(), "another-scenario", false, ScaleCleanupResidue},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := NewBuilder("aicr", "test", phase)
			b.AddResult(&ValidatorResult{Name: "scenario", Phase: phase, Scale: tt.record})

			b.SetScaleCleanup(tt.target, phase, ScaleCleanupPending, []string{"aicr-scale-a-0001"})

			got := b.Build().Results.Tests[0].Scale
			if !tt.wantSet {
				if got == nil || got.Cleanup != tt.wantKept {
					t.Fatalf("cleanup = %+v, want the untouched %q", got, tt.wantKept)
				}
				return
			}
			if got == nil {
				t.Fatal("no scale record was created")
			}
			if got.Cleanup != ScaleCleanupPending {
				t.Errorf("cleanup = %q, want %q", got.Cleanup, ScaleCleanupPending)
			}
			if len(got.Residue) != 1 || got.Residue[0] != "aicr-scale-a-0001" {
				t.Errorf("residue = %v, want the one namespace", got.Residue)
			}
		})
	}
}

// The residue list is copied, not aliased, for the same reason AddResult
// copies: the caller owns the slice it passed and may reuse it for the next
// scenario.
func TestSetScaleCleanupCopiesTheResidue(t *testing.T) {
	b := NewBuilder("aicr", "test", "scale")
	b.AddResult(&ValidatorResult{Name: "scenario", Phase: "scale"})
	residue := []string{"aicr-scale-a-0001"}

	b.SetScaleCleanup("scenario", "scale", ScaleCleanupResidue, residue)
	residue[0] = "mutated"

	if got := b.Build().Results.Tests[0].Scale.Residue; got[0] != "aicr-scale-a-0001" {
		t.Errorf("residue = %v, want the value at the time of the call", got)
	}
}

// A cleanup state never changes a verdict: what a run left behind is a fact
// about the cluster, not a judgement on the claim.
func TestSetScaleCleanupLeavesTheStatus(t *testing.T) {
	b := NewBuilder("aicr", "test", "scale")
	b.AddResult(&ValidatorResult{Name: "scenario", Phase: "scale", ExitCode: 0})

	b.SetScaleCleanup("scenario", "scale", ScaleCleanupUnreadable, nil)

	if status := b.Build().Results.Tests[0].Status; status != StatusPassed {
		t.Errorf("status = %q, want %q", status, StatusPassed)
	}
}

// EditScaleRecord is how a caller changes one field without restating the
// rest. SetScaleCleanup replaces the residue by design; an edit that means
// only "nobody read this" must not discard the names the pod did report.
func TestEditScaleRecordLeavesTheFieldsItDoesNotSet(t *testing.T) {
	b := NewBuilder("aicr", "test", "scale")
	b.AddResult(&ValidatorResult{Name: "scenario", Phase: "scale", Scale: &ScaleResult{
		Cleanup: ScaleCleanupResidue,
		Residue: []string{"aicr-scale-a-0001"},
	}})

	b.EditScaleRecord("scenario", "scale", func(record *ScaleResult) {
		record.Cleanup = ScaleCleanupUnreadable
	})

	got := b.Build().Results.Tests[0].Scale
	if got.Cleanup != ScaleCleanupUnreadable {
		t.Errorf("cleanup = %q, want %q", got.Cleanup, ScaleCleanupUnreadable)
	}
	if len(got.Residue) != 1 || got.Residue[0] != "aicr-scale-a-0001" {
		t.Errorf("residue = %v, want the names the pod reported", got.Residue)
	}
}

// Count and Complete are deliberately not omitempty, and a tidy-up that adds
// it would be a silent change of meaning. An absent complete reads as
// unstated where the record means false, and an absent count as "not
// observed" where the record means an observed zero -- which is the whole
// distinction between a nil replacement and one with Count 0.
func TestScaleReplacementKeepsItsZeroValues(t *testing.T) {
	encoded, err := json.Marshal(ScaleActionResult{
		Operation: "restart", Replacement: &ScaleReplacement{},
	})
	if err != nil {
		t.Fatalf("Marshal() = %v", err)
	}
	for _, want := range []string{`"count":0`, `"complete":false`} {
		if !strings.Contains(string(encoded), want) {
			t.Errorf("encoded = %s, want it to carry %s", encoded, want)
		}
	}
	// The rest stay omitempty: an absent sample, instant or detail says
	// nothing a reader would misread as a value.
	for _, absent := range []string{"podUIDs", "observedAt", "detail"} {
		if strings.Contains(string(encoded), absent) {
			t.Errorf("encoded = %s, want %q omitted when empty", encoded, absent)
		}
	}
}
