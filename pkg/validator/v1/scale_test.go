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

package v1

import (
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
)

func validScaleEntry() ScaleEntry {
	return ScaleEntry{
		Name:              "alpha",
		Timeout:           30 * time.Minute,
		Runner:            ScaleRunner{Type: "kube-burner"},
		DisruptiveActions: []DisruptiveAction{},
	}
}

func TestScaleEntryValidate(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*ScaleEntry)
		want   string
	}{
		{"valid", func(*ScaleEntry) {}, ""},
		{"valid fully populated", func(e *ScaleEntry) {
			e.DisruptiveActions = []DisruptiveAction{{Operation: ScaleOperationRestart, Target: "component:nfd/Deployment/nfd-master"}}
			e.ObservationWindow = 2 * time.Minute
			e.Prerequisites = []ScalePrerequisite{
				{Kind: ScalePrerequisiteComponentReady, ComponentRef: "nfd"},
				{Kind: ScalePrerequisiteAPIGroupServed, APIGroup: "nfd.k8s-sigs.io"},
			}
			e.Observations = []ScaleObservation{
				{Name: "nfd-pods", Kind: ScaleObservationPodLifecycle, ComponentRef: "nfd", PodSelector: map[string]string{"app": "nfd"}},
				{Name: "latency", Kind: ScaleObservationRunnerMeasurement, Measurement: "podLatency.P99"},
			}
			e.PassConditions = []ScaleCondition{
				{Observation: "nfd-pods", Field: "oomKills", Value: "== 0"},
				{Observation: "latency", Field: "value", Value: "<= 5000"},
			}
			e.Measurements = []ScaleMeasurement{
				{Name: "nodes", Unit: "count", Source: ScaleMeasurementFromObservation},
				{Name: "podLatencyP99", Unit: "ms", Source: ScaleMeasurementFromRunner},
			}
			e.Runner.Config = map[string]any{"qps": 20}
		}, ""},
		{"missing name", func(e *ScaleEntry) { e.Name = " " }, "name is required"},
		{"padded name", func(e *ScaleEntry) { e.Name = " " + e.Name + " " }, "surrounding whitespace"},
		{"missing timeout", func(e *ScaleEntry) { e.Timeout = 0 }, "timeout is required"},
		{"missing runner type", func(e *ScaleEntry) { e.Runner.Type = "" }, "runner.type is required"},
		{"missing disruption declaration", func(e *ScaleEntry) { e.DisruptiveActions = nil }, "disruptiveActions is required"},
		{"an action with no observation window", func(e *ScaleEntry) {
			e.DisruptiveActions = []DisruptiveAction{{Operation: ScaleOperationRestart, Target: "component:nfd/Deployment/nfd-master"}}
		}, "observationWindow is required and must be positive"},
		{"an observation window with no action", func(e *ScaleEntry) {
			e.ObservationWindow = 2 * time.Minute
		}, "declares no disruptive action to observe the effect of"},
		{"an observation window longer than the scenario", func(e *ScaleEntry) {
			e.DisruptiveActions = []DisruptiveAction{{Operation: ScaleOperationRestart, Target: "component:nfd/Deployment/nfd-master"}}
			e.ObservationWindow = e.Timeout + time.Second
		}, "leaves nothing of the scenario's own timeout"},
		{"an observation window that is the whole scenario", func(e *ScaleEntry) {
			e.DisruptiveActions = []DisruptiveAction{{Operation: ScaleOperationRestart, Target: "component:nfd/Deployment/nfd-master"}}
			e.ObservationWindow = e.Timeout
		}, "leaves nothing of the scenario's own timeout"},
		{"action without operation", func(e *ScaleEntry) {
			e.DisruptiveActions = []DisruptiveAction{{Target: "component:nfd/Deployment/nfd-master"}}
		}, "disruptiveActions[0]: operation is required"},
		{"action without target", func(e *ScaleEntry) {
			e.DisruptiveActions = []DisruptiveAction{{Operation: ScaleOperationRestart}}
		}, "disruptiveActions[0]: target is required"},
		{"blank operation", func(e *ScaleEntry) {
			e.DisruptiveActions = []DisruptiveAction{{Operation: "  ", Target: "component:nfd/Deployment/nfd-master"}}
		}, "operation is required"},
		{"unknown operation", func(e *ScaleEntry) {
			e.DisruptiveActions = []DisruptiveAction{{Operation: "cordon", Target: "component:nfd/Deployment/nfd-master"}}
		}, `operation "cordon" must be one of: restart`},
		{"free-form target", func(e *ScaleEntry) {
			e.DisruptiveActions = []DisruptiveAction{{Operation: ScaleOperationRestart, Target: "node"}}
		}, `must start with "component:"`},
		{"target with an unknown kind", func(e *ScaleEntry) {
			e.DisruptiveActions = []DisruptiveAction{{Operation: ScaleOperationRestart, Target: "component:nfd/Job/nfd-master"}}
		}, "kind \"Job\" must be one of"},
		{"blank component", func(e *ScaleEntry) { e.Workload.Components = []string{""} }, "workload.components[0]"},
		{"duplicate component", func(e *ScaleEntry) { e.Workload.Components = []string{"a", "a"} }, "more than once"},

		{"unknown prerequisite kind", func(e *ScaleEntry) {
			e.Prerequisites = []ScalePrerequisite{{Kind: "gpusPresent"}}
		}, `kind "gpusPresent" must be one of`},
		{"componentReady without a componentRef", func(e *ScaleEntry) {
			e.Prerequisites = []ScalePrerequisite{{Kind: ScalePrerequisiteComponentReady}}
		}, "requires a componentRef"},
		{"componentReady with an apiGroup", func(e *ScaleEntry) {
			e.Prerequisites = []ScalePrerequisite{{Kind: ScalePrerequisiteComponentReady, ComponentRef: "nfd", APIGroup: "x"}}
		}, "does not take an apiGroup"},
		{"apiGroupServed with a componentRef", func(e *ScaleEntry) {
			e.Prerequisites = []ScalePrerequisite{{Kind: ScalePrerequisiteAPIGroupServed, ComponentRef: "nfd"}}
		}, "does not take a componentRef"},
		{"apiGroupServed with a misspelled apiGroup", func(e *ScaleEntry) {
			e.Prerequisites = []ScalePrerequisite{{Kind: ScalePrerequisiteAPIGroupServed, APIGroup: "Nfd.k8s-sigs.io"}}
		}, "requires an apiGroup that is a lowercase RFC 1123 subdomain"},
		{"apiGroupServed with a well-formed apiGroup", func(e *ScaleEntry) {
			e.Prerequisites = []ScalePrerequisite{{Kind: ScalePrerequisiteAPIGroupServed, APIGroup: "nfd.k8s-sigs.io"}}
		}, ""},
		{"apiGroupServed with no apiGroup names the core group", func(e *ScaleEntry) {
			e.Prerequisites = []ScalePrerequisite{{Kind: ScalePrerequisiteAPIGroupServed}}
		}, ""},
		{"snapshot prerequisite parses", func(e *ScaleEntry) {
			e.Prerequisites = []ScalePrerequisite{{Kind: ScalePrerequisiteSnapshot}}
		}, ""},

		{"observation without a name", func(e *ScaleEntry) {
			e.Observations = []ScaleObservation{{Kind: ScaleObservationPodLifecycle, ComponentRef: "nfd"}}
		}, "observations[0]: name is required"},
		{"duplicate observation name", func(e *ScaleEntry) {
			e.Observations = []ScaleObservation{
				{Name: "o", Kind: ScaleObservationPodLifecycle, ComponentRef: "nfd"},
				{Name: "o", Kind: ScaleObservationReadyTransition, ComponentRef: "nfd"},
			}
		}, `duplicate name "o"`},
		{"unknown observation kind", func(e *ScaleEntry) {
			e.Observations = []ScaleObservation{{Name: "o", Kind: "cpuUsage"}}
		}, `kind "cpuUsage" must be one of`},
		{"podLifecycle without a componentRef", func(e *ScaleEntry) {
			e.Observations = []ScaleObservation{{Name: "o", Kind: ScaleObservationPodLifecycle}}
		}, "requires a componentRef"},
		{"runnerMeasurement without a measurement", func(e *ScaleEntry) {
			e.Observations = []ScaleObservation{{Name: "o", Kind: ScaleObservationRunnerMeasurement}}
		}, "requires a measurement"},
		{"runnerMeasurement with a componentRef", func(e *ScaleEntry) {
			e.Observations = []ScaleObservation{{Name: "o", Kind: ScaleObservationRunnerMeasurement, Measurement: "m", ComponentRef: "nfd"}}
		}, "takes neither a componentRef nor a podSelector"},
		{"blank podSelector value", func(e *ScaleEntry) {
			e.Observations = []ScaleObservation{{Name: "o", Kind: ScaleObservationPodLifecycle, ComponentRef: "nfd",
				PodSelector: map[string]string{"app": " "}}}
		}, "blank key or value"},

		{"podLifecycle with a measurement", func(e *ScaleEntry) {
			e.Observations = []ScaleObservation{{Name: "o", Kind: ScaleObservationPodLifecycle, ComponentRef: "nfd",
				Measurement: "m"}}
		}, "does not take a measurement"},
		{"podSelector key that is not a label key", func(e *ScaleEntry) {
			e.Observations = []ScaleObservation{{Name: "o", Kind: ScaleObservationPodLifecycle, ComponentRef: "nfd",
				PodSelector: map[string]string{"app/x/y": "nfd"}}}
		}, "is not a valid label key"},
		{"podSelector value that is not a label value", func(e *ScaleEntry) {
			e.Observations = []ScaleObservation{{Name: "o", Kind: ScaleObservationPodLifecycle, ComponentRef: "nfd",
				PodSelector: map[string]string{"app": "a value with spaces"}}}
		}, "is not a valid label value"},
		{"snapshot prerequisite with a componentRef", func(e *ScaleEntry) {
			e.Prerequisites = []ScalePrerequisite{{Kind: ScalePrerequisiteSnapshot, ComponentRef: "nfd"}}
		}, "takes neither a componentRef nor an apiGroup"},

		{"condition without an observation", func(e *ScaleEntry) {
			e.PassConditions = []ScaleCondition{{Field: "f", Value: "== 0"}}
		}, "passConditions[0]: observation is required"},
		{"condition on a field the observation does not report", func(e *ScaleEntry) {
			e.Observations = []ScaleObservation{{Name: "o", Kind: ScaleObservationPodLifecycle, ComponentRef: "nfd"}}
			e.PassConditions = []ScaleCondition{{Observation: "o", Field: "oomKils", Value: "== 0"}}
		}, `field "oomKils" is not reported by observation "o"`},
		{"condition on a field of another kind", func(e *ScaleEntry) {
			e.Observations = []ScaleObservation{{Name: "o", Kind: ScaleObservationRunnerMeasurement, Measurement: "m"}}
			e.PassConditions = []ScaleCondition{{Observation: "o", Field: "restarts", Value: "== 0"}}
		}, "of kind runnerMeasurement"},
		{"condition on a field the observation does report", func(e *ScaleEntry) {
			e.Observations = []ScaleObservation{{Name: "o", Kind: ScaleObservationPodLifecycle, ComponentRef: "nfd"}}
			e.PassConditions = []ScaleCondition{{Observation: "o", Field: "oomKills", Value: "== 0"}}
		}, ""},

		{"too many disruptive actions", func(e *ScaleEntry) {
			e.DisruptiveActions = make([]DisruptiveAction, defaults.ScaleMaxDisruptiveActions+1)
			for i := range e.DisruptiveActions {
				e.DisruptiveActions[i] = DisruptiveAction{
					Operation: ScaleOperationRestart,
					Target:    fmt.Sprintf("component:nfd/Deployment/nfd-%d", i),
				}
			}
		}, "above the limit of"},
		{"the most disruptive actions allowed", func(e *ScaleEntry) {
			e.ObservationWindow = 2 * time.Minute
			e.DisruptiveActions = make([]DisruptiveAction, defaults.ScaleMaxDisruptiveActions)
			for i := range e.DisruptiveActions {
				e.DisruptiveActions[i] = DisruptiveAction{
					Operation: ScaleOperationRestart,
					Target:    fmt.Sprintf("component:nfd/Deployment/nfd-%d", i),
				}
			}
		}, ""},
		{"repeated disruptive action", func(e *ScaleEntry) {
			a := DisruptiveAction{Operation: ScaleOperationRestart, Target: "component:nfd/Deployment/nfd-master"}
			e.DisruptiveActions = []DisruptiveAction{a, a}
		}, "disruptiveActions[1] repeats disruptiveActions[0]"},
		{"the same target under different operations is not a repeat", func(e *ScaleEntry) {
			e.ObservationWindow = 2 * time.Minute
			e.DisruptiveActions = []DisruptiveAction{
				{Operation: ScaleOperationRestart, Target: "component:nfd/Deployment/nfd-master"},
				{Operation: ScaleOperationRestart, Target: "component:nfd/Deployment/nfd-worker"},
			}
		}, ""},

		{"configRef with surrounding whitespace", func(e *ScaleEntry) {
			e.Runner.ConfigRef = "scale/runner.yaml "
		}, "must not have surrounding whitespace"},
		{"workload component that is not a subdomain", func(e *ScaleEntry) {
			e.Workload.Components = []string{"NFD"}
		}, "must be a lowercase RFC 1123 subdomain"},
		// Four 63-character labels joined by dots: every label is legal, so
		// only the whole-name bound can reject it. A single long label would
		// be caught by the pattern instead and leave the bound untested.
		{"target name above the length bound", func(e *ScaleEntry) {
			label := strings.Repeat("a", 63)
			name := label + "." + label + "." + label + "." + label
			if len(name) <= defaults.ScaleMaxNameLength {
				panic("fixture no longer exceeds ScaleMaxNameLength")
			}
			e.DisruptiveActions = []DisruptiveAction{{
				Operation: ScaleOperationRestart,
				Target:    "component:nfd/Deployment/" + name,
			}}
		}, "is not a lowercase RFC 1123 subdomain"},
		{"a 63-character label is legal", func(e *ScaleEntry) {
			e.ObservationWindow = 2 * time.Minute
			e.DisruptiveActions = []DisruptiveAction{{
				Operation: ScaleOperationRestart,
				Target:    "component:nfd/Deployment/" + strings.Repeat("a", 63),
			}}
		}, ""},
		{"a 64-character label is not", func(e *ScaleEntry) {
			e.DisruptiveActions = []DisruptiveAction{{
				Operation: ScaleOperationRestart,
				Target:    "component:nfd/Deployment/" + strings.Repeat("a", 64),
			}}
		}, "is not a lowercase RFC 1123 subdomain"},
		{"target name with consecutive dots", func(e *ScaleEntry) {
			e.DisruptiveActions = []DisruptiveAction{{
				Operation: ScaleOperationRestart,
				Target:    "component:nfd/Deployment/nfd..master",
			}}
		}, "is not a lowercase RFC 1123 subdomain"},

		{"condition naming an undeclared observation", func(e *ScaleEntry) {
			e.PassConditions = []ScaleCondition{{Observation: "ghost", Field: "f", Value: "== 0"}}
		}, `observation "ghost" is not declared`},
		{"condition without a field", func(e *ScaleEntry) {
			e.Observations = []ScaleObservation{{Name: "o", Kind: ScaleObservationPodLifecycle, ComponentRef: "nfd"}}
			e.PassConditions = []ScaleCondition{{Observation: "o", Value: "== 0"}}
		}, "passConditions[0]: field is required"},
		{"condition without a value", func(e *ScaleEntry) {
			e.Observations = []ScaleObservation{{Name: "o", Kind: ScaleObservationPodLifecycle, ComponentRef: "nfd"}}
			e.PassConditions = []ScaleCondition{{Observation: "o", Field: "f"}}
		}, "passConditions[0]: value is required"},

		{"measurement without a unit", func(e *ScaleEntry) {
			e.Measurements = []ScaleMeasurement{{Name: "nodes", Source: ScaleMeasurementFromObservation}}
		}, "measurements[0]: unit is required"},
		{"measurement without a source", func(e *ScaleEntry) {
			e.Measurements = []ScaleMeasurement{{Name: "nodes", Unit: "count"}}
		}, `source "" must be one of`},
		{"duplicate measurement name", func(e *ScaleEntry) {
			e.Measurements = []ScaleMeasurement{
				{Name: "nodes", Unit: "count", Source: ScaleMeasurementFromRunner},
				{Name: "nodes", Unit: "count", Source: ScaleMeasurementFromRunner},
			}
		}, `duplicate name "nodes"`},

		{"configRef and config together", func(e *ScaleEntry) {
			e.Runner.Config = map[string]any{"qps": 1}
			e.Runner.ConfigRef = "scale/config.yaml"
		}, "mutually exclusive"},
		{"configRef escaping the data directory", func(e *ScaleEntry) {
			e.Runner.ConfigRef = "../secrets.yaml"
		}, "must be a clean relative path"},
		{"absolute configRef", func(e *ScaleEntry) {
			e.Runner.ConfigRef = "/etc/passwd"
		}, "must be a clean relative path"},
		{"unclean configRef", func(e *ScaleEntry) {
			e.Runner.ConfigRef = "scale/./config.yaml"
		}, "must be a clean relative path"},
		{"configRef that merely contains dots", func(e *ScaleEntry) {
			e.Runner.ConfigRef = "scale/config..bak.yaml"
		}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := validScaleEntry()
			tt.mutate(&e)
			err := e.Validate()
			if tt.want == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
		})
	}
}

func scaleInput(checks ...string) *ValidationInput {
	in := NewValidationInput()
	in.Config.Scale = &recipe.ScalePhase{Checks: checks}
	return in
}

func TestChecksForPhaseScale(t *testing.T) {
	if got := checksForPhase(PhaseScale, scaleInput("a", "b")); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Errorf("checksForPhase(scale) = %v, want [a b]", got)
	}
	if got := checksForPhase(PhaseScale, NewValidationInput()); got != nil {
		t.Errorf("checksForPhase(scale) without opt-in = %v, want nil", got)
	}
}

func TestUnmatchedScaleChecks(t *testing.T) {
	cat := &ValidatorCatalog{
		Validators: []ValidatorEntry{{Name: "dep-check", Phase: "deployment"}},
		Scale:      []ScaleEntry{{Name: "alpha"}},
	}
	tests := []struct {
		name   string
		checks []string
		want   []UnmatchedCheck
	}{
		{"all match", []string{"alpha"}, nil},
		{"unknown", []string{"typo"}, []UnmatchedCheck{{Name: "typo", Phase: PhaseScale}}},
		{"another phase", []string{"dep-check"}, []UnmatchedCheck{{Name: "dep-check", Phase: PhaseScale, OtherPhase: PhaseDeployment}}},
		{"deduplicated", []string{"typo", "typo"}, []UnmatchedCheck{{Name: "typo", Phase: PhaseScale}}},
		{"none declared", nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := cat.UnmatchedScaleChecks(scaleInput(tt.checks...)); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("UnmatchedScaleChecks() = %+v, want %+v", got, tt.want)
			}
		})
	}
	var nilCat *ValidatorCatalog
	if got := nilCat.UnmatchedScaleChecks(scaleInput("x")); got != nil {
		t.Errorf("nil catalog = %v, want nil", got)
	}
}

func TestScaleChecksSelection(t *testing.T) {
	cat := &ValidatorCatalog{Scale: []ScaleEntry{{Name: "alpha"}, {Name: "beta"}, {Name: "gamma"}}}
	got := cat.ScaleChecks(scaleInput("gamma", "alpha", "gamma", "missing"))
	names := make([]string, 0, len(got))
	for _, e := range got {
		names = append(names, e.Name)
	}
	if want := []string{"gamma", "alpha"}; !reflect.DeepEqual(names, want) {
		t.Errorf("ScaleChecks() = %v, want %v (recipe order, deduplicated, unknown skipped)", names, want)
	}
	var nilCat *ValidatorCatalog
	if nilCat.ScaleChecks(scaleInput("a")) != nil {
		t.Error("nil catalog must select nothing")
	}
}

func TestScaleCheckEnvelope(t *testing.T) {
	const overhead = 9*time.Minute + 5*time.Second
	tests := []struct {
		name    string
		timeout time.Duration
		want    time.Duration
		fits    bool
	}{
		{"default timeout", 0, defaults.ValidatorDefaultTimeout + overhead, true},
		{"30m", 30 * time.Minute, 30*time.Minute + overhead, true},
		{"65m53s", 65*time.Minute + 53*time.Second, 74*time.Minute + 58*time.Second, true},
		{"65m54s is the largest that fits", 65*time.Minute + 54*time.Second, 74*time.Minute + 59*time.Second, true},
		{"65m55s reaches the budget", 65*time.Minute + 55*time.Second, 75 * time.Minute, false},
		{"65m56s", 65*time.Minute + 56*time.Second, 75*time.Minute + time.Second, false},
		{"largest timeout whose sum is representable", math.MaxInt64 - overhead, math.MaxInt64, false},
		{"timeout one past the representable sum", math.MaxInt64 - overhead + 1, math.MaxInt64, false},
		{"2562047h40m", 2562047*time.Hour + 40*time.Minute, math.MaxInt64, false},
		{"near the largest duration", time.Duration(math.MaxInt64 - int64(time.Minute)), math.MaxInt64, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ScaleCheckEnvelope(tt.timeout)
			if got != tt.want {
				t.Errorf("ScaleCheckEnvelope(%v) = %v, want %v", tt.timeout, got, tt.want)
			}
			fits := got < defaults.ValidationOperationTimeout && got < defaults.ValidationSweepMinAge
			if fits != tt.fits {
				t.Errorf("envelope %v fits = %v, want %v", got, fits, tt.fits)
			}
		})
	}

	// The embedded-catalog tests bound every validator by this same sum.
	d := 12 * time.Minute
	formula := WaitEnvelopeFor(d) + defaults.K8sCleanupTimeout + defaults.K8sPodTerminationWaitTimeout +
		defaults.ValidatorWorkloadNamespaceCleanupTimeout
	if got := ScaleCheckEnvelope(d); got != formula {
		t.Errorf("ScaleCheckEnvelope = %v, want the catalog-test formula %v", got, formula)
	}
}

func TestToValidationInputCopiesScale(t *testing.T) {
	rec := &recipe.RecipeResult{Validation: &recipe.ValidationConfig{Scale: &recipe.ScalePhase{Checks: []string{"alpha"}}}}
	in := ToValidationInput(rec)
	if in.Config.Scale == nil || !reflect.DeepEqual(in.Config.Scale.Checks, []string{"alpha"}) {
		t.Fatalf("Config.Scale = %+v, want checks [alpha]", in.Config.Scale)
	}
	in.Config.Scale.Checks[0] = "mutated"
	if rec.Validation.Scale.Checks[0] != "alpha" {
		t.Error("ToValidationInput aliased the recipe's scale checks")
	}
}

func TestValidationInputWithoutScaleSerializesNoScaleKey(t *testing.T) {
	in := ToValidationInput(&recipe.RecipeResult{Validation: &recipe.ValidationConfig{
		Deployment: &recipe.ValidationPhase{Checks: []string{"x"}},
	}})
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if strings.Contains(string(data), "scale") {
		t.Errorf("a recipe without scale serialized a scale key into the validator Job input: %s", data)
	}
}

// TestEveryObservationKindDeclaresItsFields closes the silence the condition
// vocabulary exists to remove. conditionProblems skips the field check when a
// kind has no entry, so a fourth kind added without one would accept any
// field name and make a typo unpassable rather than rejected.
func TestEveryObservationKindDeclaresItsFields(t *testing.T) {
	for _, name := range ScaleObservationKinds() {
		kind := ScaleObservationKind(name)
		if len(scaleConditionFields[kind]) == 0 {
			t.Errorf("observation kind %q declares no condition fields; a condition on it would go unchecked", kind)
		}
	}
	if len(scaleConditionFields) != len(ScaleObservationKinds()) {
		t.Errorf("scaleConditionFields has %d kinds, ScaleObservationKinds() has %d; one lists a kind the other does not",
			len(scaleConditionFields), len(ScaleObservationKinds()))
	}
}
