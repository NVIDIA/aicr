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

package verifier

import (
	"encoding/json"
	stderrors "errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/evidence/attestation"
)

// completePredicate returns a schema 1.2.0 predicate the gate accepts.
func completePredicate() *attestation.Predicate {
	vocabulary := 1
	return &attestation.Predicate{
		SchemaVersion:    "1.2.0",
		ResultVocabulary: &vocabulary,
		Run: &attestation.PredicateRun{
			Phases:  []attestation.Phase{attestation.PhaseDeployment},
			Verdict: "passed",
		},
		Phases: map[attestation.Phase]attestation.PhaseSummary{
			attestation.PhaseDeployment: {
				State:    "passed",
				Expected: &[]string{},
				Results:  &map[string]int{},
			},
		},
	}
}

// legacyPredicate returns a predicate with none of the schema 1.2.0 fields.
func legacyPredicate(version string) *attestation.Predicate {
	return &attestation.Predicate{
		SchemaVersion: version,
		Phases: map[attestation.Phase]attestation.PhaseSummary{
			attestation.PhaseDeployment: {Passed: 1},
		},
	}
}

func TestCheckPredicateSchema(t *testing.T) {
	complete := func(mutate func(*attestation.Predicate)) *attestation.Predicate {
		p := completePredicate()
		mutate(p)
		return p
	}
	version := func(v string) *attestation.Predicate {
		return complete(func(p *attestation.Predicate) { p.SchemaVersion = v })
	}
	entry := func(mutate func(*attestation.PhaseSummary)) *attestation.Predicate {
		return complete(func(p *attestation.Predicate) {
			s := p.Phases[attestation.PhaseDeployment]
			mutate(&s)
			p.Phases[attestation.PhaseDeployment] = s
		})
	}
	phases := func(list ...attestation.Phase) *attestation.Predicate {
		return complete(func(p *attestation.Predicate) { p.Run.Phases = list })
	}
	downgradeRun := legacyPredicate("1.1.0")
	downgradeRun.Run = completePredicate().Run
	downgradeState := legacyPredicate("1.1.0")
	downgradeState.Phases[attestation.PhaseDeployment] = attestation.PhaseSummary{State: "passed"}

	tests := []struct {
		name     string
		pred     *attestation.Predicate
		wantFull bool
		wantErr  []string // substrings; nil means accepted
	}{
		{name: "1.0.0", pred: legacyPredicate("1.0.0")},
		{name: "1.1.0", pred: legacyPredicate("1.1.0")},
		{name: "1.2.0 complete", pred: completePredicate(), wantFull: true},
		{name: "1.3.0 complete", pred: version("1.3.0"), wantFull: true},
		{name: "1.2.0 no requested phases", pred: phases([]attestation.Phase{}...), wantFull: true},
		{name: "empty version", pred: version(""), wantErr: []string{"schemaVersion"}},
		{name: "v prefix", pred: version("v1.2.0"), wantErr: []string{"schemaVersion"}},
		{name: "two parts", pred: version("1.2"), wantErr: []string{"schemaVersion"}},
		{name: "major 2", pred: version("2.0.0"), wantErr: []string{"schemaVersion"}},
		{name: "downgrade with run", pred: downgradeRun, wantErr: []string{"1.1.0"}},
		{name: "downgrade with phase state", pred: downgradeState, wantErr: []string{"1.1.0"}},
		{name: "nil vocabulary", pred: complete(func(p *attestation.Predicate) { p.ResultVocabulary = nil }),
			wantErr: []string{"resultVocabulary", "re-sign"}},
		{name: "unknown vocabulary", pred: complete(func(p *attestation.Predicate) { *p.ResultVocabulary = 2 }),
			wantErr: []string{"unknown resultVocabulary 2"}},
		{name: "nil run", pred: complete(func(p *attestation.Predicate) { p.Run = nil }),
			wantErr: []string{"1.2.0", "re-sign", "v1.6"}},
		{name: "nil run phases", pred: phases(), wantErr: []string{"run.phases"}},
		{name: "empty verdict", pred: complete(func(p *attestation.Predicate) { p.Run.Verdict = "" }),
			wantErr: []string{"run.verdict"}},
		{name: "duplicate phase", pred: phases(attestation.PhaseDeployment, attestation.PhaseDeployment),
			wantErr: []string{"more than once"}},
		{name: "unknown phase", pred: phases("scale"), wantErr: []string{"scale"}},
		{name: "empty state", pred: entry(func(s *attestation.PhaseSummary) { s.State = "" }),
			wantErr: []string{"state"}},
		{name: "nil expected", pred: entry(func(s *attestation.PhaseSummary) { s.Expected = nil }),
			wantErr: []string{"expected"}},
		{name: "nil results", pred: entry(func(s *attestation.PhaseSummary) { s.Results = nil }),
			wantErr: []string{"results"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			full, err := checkPredicateSchema(tt.pred)
			if full != tt.wantFull {
				t.Errorf("full = %v, want %v", full, tt.wantFull)
			}
			if tt.wantErr == nil {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if !stderrors.Is(err, errors.New(errors.ErrCodeInvalidRequest, "")) {
				t.Fatalf("error = %v, want %s", err, errors.ErrCodeInvalidRequest)
			}
			for _, want := range tt.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}

func TestVerifyRejectsStrippedRun(t *testing.T) {
	dir := emitBaselineBundle(t, "all-pass")
	path := filepath.Join(dir, attestation.StatementFilename)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var stmt map[string]any
	if err = json.Unmarshal(body, &stmt); err != nil {
		t.Fatal(err)
	}
	pred, ok := stmt["predicate"].(map[string]any)
	if !ok || pred["run"] == nil {
		t.Fatal("emitted statement carries no predicate.run to strip")
	}
	delete(pred, "run")
	if body, err = json.Marshal(stmt); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := Verify(t.Context(), VerifyOptions{Input: dir})
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if res.Exit != ExitInvalid {
		t.Errorf("exit = %d, want %d", res.Exit, ExitInvalid)
	}
	if res.FailureCause == nil || res.FailureCause.Class != CauseSchema {
		t.Errorf("failureCause = %+v, want class %s", res.FailureCause, CauseSchema)
	}
}
