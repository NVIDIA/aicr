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
	"time"

	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	v1 "aicr.run/pkg/validator/v1"
)

// Missing data never satisfies a condition (ADR-033): an observation that
// recorded nothing is not an observation of zero. Each of the three ways data
// can be missing must leave the condition unmet with a detail that says which.
func TestEvaluateConditions(t *testing.T) {
	tests := []struct {
		name       string
		condition  v1.ScaleCondition
		readings   map[string]reading
		wantMet    bool
		wantDetail string
	}{
		{
			name:      "a comparison that holds",
			condition: v1.ScaleCondition{Observation: "pods", Field: "restarts", Value: "== 0"},
			readings:  map[string]reading{"pods": {fields: map[string]float64{"restarts": 0}, complete: true}},
			wantMet:   true,
		},
		{
			name:       "a comparison that does not hold",
			condition:  v1.ScaleCondition{Observation: "pods", Field: "restarts", Value: "== 0"},
			readings:   map[string]reading{"pods": {fields: map[string]float64{"restarts": 3}, complete: true}},
			wantDetail: "observed 3",
		},
		{
			name:       "an observation nothing produced",
			condition:  v1.ScaleCondition{Observation: "pods", Field: "restarts", Value: "== 0"},
			readings:   map[string]reading{},
			wantDetail: "produced no reading",
		},
		{
			name:      "an observation that lost its watch history",
			condition: v1.ScaleCondition{Observation: "pods", Field: "restarts", Value: "== 0"},
			readings: map[string]reading{"pods": {
				fields:   map[string]float64{"restarts": 0},
				complete: false,
				detail:   "the pod watch closed before the scenario ended",
			}},
			wantDetail: "incomplete",
		},
		{
			name:       "a field the observation did not report",
			condition:  v1.ScaleCondition{Observation: "pods", Field: "oomKills", Value: "== 0"},
			readings:   map[string]reading{"pods": {fields: map[string]float64{"restarts": 0}, complete: true}},
			wantDetail: "reported no oomKills",
		},
		{
			name:       "a comparison the catalog should have rejected",
			condition:  v1.ScaleCondition{Observation: "pods", Field: "restarts", Value: "<<>> 0"},
			readings:   map[string]reading{"pods": {fields: map[string]float64{"restarts": 0}, complete: true}},
			wantDetail: "could not be",
		},
		{
			name:      "a bound that holds on a measured duration",
			condition: v1.ScaleCondition{Observation: "ready", Field: "readySeconds", Value: "<= 120"},
			readings: map[string]reading{"ready": {
				fields: map[string]float64{"readySeconds": 12.5}, complete: true,
			}},
			wantMet: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := evaluateConditions([]v1.ScaleCondition{tt.condition}, tt.readings)
			if len(got) != 1 {
				t.Fatalf("got %d results, want 1", len(got))
			}
			if got[0].Met != tt.wantMet {
				t.Errorf("met = %v (%s), want %v", got[0].Met, got[0].Detail, tt.wantMet)
			}
			if tt.wantDetail != "" && !strings.Contains(got[0].Detail, tt.wantDetail) {
				t.Errorf("detail = %q, want it to mention %q", got[0].Detail, tt.wantDetail)
			}
			if got[0].Observation != tt.condition.Observation || got[0].Field != tt.condition.Field {
				t.Errorf("result = %+v, want it to echo the declared condition", got[0])
			}
		})
	}
}

// A scenario that declares no condition has nothing to evaluate. It reports
// no condition results rather than an empty pass.
func TestEvaluateConditionsWithNoneDeclared(t *testing.T) {
	if got := evaluateConditions(nil, map[string]reading{}); got != nil {
		t.Errorf("results = %+v, want none", got)
	}
}

// The verdict names every unmet condition: the exit code alone says only
// that the scenario did not pass.
func TestUnmetConditionsError(t *testing.T) {
	readings := map[string]reading{"pods": {fields: map[string]float64{"restarts": 4}, complete: true}}
	results := evaluateConditions([]v1.ScaleCondition{
		{Observation: "pods", Field: "restarts", Value: "== 0"},
	}, readings)

	err := unmetConditionsError(results)
	errorstest.WantError(t, err, errors.ErrCodeInternal, "pods.restarts")

	if err := unmetConditionsError(evaluateConditions([]v1.ScaleCondition{
		{Observation: "pods", Field: "restarts", Value: ">= 0"},
	}, readings)); err != nil {
		t.Errorf("a met condition produced %v, want nil", err)
	}
}

// An integral observation compares as an integer, because the comparison
// syntax reads "0" and "0.000" differently in its version-like forms.
func TestFormatValue(t *testing.T) {
	tests := []struct {
		name  string
		given float64
		want  string
	}{
		{"a counted zero", 0, "0"},
		{"a counted value", 7, "7"},
		{"a measured duration", 12.5, "12.500"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := formatValue(tt.given); got != tt.want {
				t.Errorf("formatValue(%v) = %q, want %q", tt.given, got, tt.want)
			}
		})
	}
}

// Every field the catalog lets a condition read must be a field this runner
// reports, or the scenario is unpassable for a reason no message explains.
//
// The expected names are spelled out because scaleConditionFields in
// pkg/validator/v1/scale.go is unexported. That table is the contract and
// this is the runner's half of it: changing one without the other is what
// this test exists to catch.
func TestEveryCatalogConditionFieldIsReported(t *testing.T) {
	// An observer that saw a Ready transition reports every field; one that
	// saw none omits readySeconds on purpose, because missing data is not
	// zero and a condition reading it must stay unmet.
	observed := &podObserver{
		counters:  map[string]float64{"readySeconds": 3},
		readySeen: true,
		complete:  true,
		firstPod:  time.Now(),
	}
	podFields := observed.reading().fields
	runnerFields := map[string]float64{"value": 0}

	for _, tt := range []struct {
		kind     v1.ScaleObservationKind
		admitted []string
		reported map[string]float64
	}{
		{v1.ScaleObservationPodLifecycle,
			[]string{"restarts", "oomKills", "evictions", "failures"}, podFields},
		{v1.ScaleObservationReadyTransition,
			[]string{"readySeconds", "unreadySeconds", "transitions"}, podFields},
		{v1.ScaleObservationRunnerMeasurement, []string{"value"}, runnerFields},
	} {
		t.Run(string(tt.kind), func(t *testing.T) {
			for _, field := range tt.admitted {
				if _, ok := tt.reported[field]; !ok {
					t.Errorf("the catalog admits %s.%s, which this runner does not report", tt.kind, field)
				}
			}
		})
	}
}
