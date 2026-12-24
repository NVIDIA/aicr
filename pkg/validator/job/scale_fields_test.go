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

package job

import (
	"reflect"
	"slices"
	"testing"

	"aicr.run/pkg/validator/ctrf"
)

// orchestratorOwnedScaleFields are the ScaleResult fields a pod may not set:
// sanitizeScaleResult clears each one, because the orchestrator stamps it
// from what it knows rather than from what the pod claims.
var orchestratorOwnedScaleFields = []string{
	"DefinitionDigest",
	"Runner",
	"InterpretationVersion",
	"Execution",
}

// podOwnedScaleFields are the fields a pod legitimately reports. They are
// bounded and clamped rather than cleared.
var podOwnedScaleFields = []string{
	"Window",
	"ObservedLoad",
	"Conditions",
	"Actions",
	"Cleanup",
	"Residue",
}

// TestEveryScaleResultFieldIsClassified fails when ScaleResult gains a field
// that neither list names. The sanitizer is a denylist — it clears four
// fields by name and lets the rest through — so a field added later is
// pod-settable by default, and a field the orchestrator owns would be
// published carrying whatever the pod claimed, into a report ADR-033 signs.
// Clone has the same shape of exposure: a slice or pointer added later is
// shallow-copied and aliases the caller's memory. Neither failure makes an
// existing test red, so this one stands in for both.
func TestEveryScaleResultFieldIsClassified(t *testing.T) {
	typ := reflect.TypeFor[ctrf.ScaleResult]()
	for i := range typ.NumField() {
		name := typ.Field(i).Name
		owned := slices.Contains(orchestratorOwnedScaleFields, name)
		pod := slices.Contains(podOwnedScaleFields, name)
		switch {
		case owned && pod:
			t.Errorf("field %q is in both lists; it is one or the other", name)
		case !owned && !pod:
			t.Errorf("field %q is new: add it to orchestratorOwnedScaleFields and clear it in "+
				"sanitizeScaleResult, or to podOwnedScaleFields and bound it there and in Clone", name)
		}
	}
}

// TestSanitizeClearsEveryOrchestratorOwnedField reads the classification
// above rather than restating it, so the two cannot drift.
func TestSanitizeClearsEveryOrchestratorOwnedField(t *testing.T) {
	claimed := &ctrf.ScaleResult{
		DefinitionDigest:      "sha256:forged",
		Runner:                ctrf.ScaleRunnerIdentity{Type: "kube-burner", Version: "99", SHA256: "forged"},
		InterpretationVersion: 99,
		Execution:             ctrf.ScaleExecutionStarted,
	}
	got := reflect.ValueOf(sanitizeScaleResult(claimed)).Elem()
	for _, name := range orchestratorOwnedScaleFields {
		field := got.FieldByName(name)
		if !field.IsValid() {
			t.Errorf("no field %q on ScaleResult; the classification is stale", name)
			continue
		}
		if !field.IsZero() {
			t.Errorf("field %q survived sanitization as %v; a pod must not set it", name, field.Interface())
		}
	}
}
