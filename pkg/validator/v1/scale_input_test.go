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
	"fmt"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

// scaleScenarioInput builds the carried scenario for the valid entry, with
// the digest its own definition produces.
func scaleScenarioInput(t *testing.T, mutate func(*ScaleDefinition)) ScaleScenarioInput {
	t.Helper()
	entry := validScaleEntry()
	entry.Load = map[string]any{"iterations": 10, "qps": 20}
	def := NewScaleDefinition(entry, "qps: 20\n", []ResolvedScaleTarget{{
		Operation: ScaleOperationRestart, ComponentRef: "nfd",
		Namespace: "nfd-ns", Kind: ScaleTargetDeployment, Name: "nfd-master",
	}})
	digest, err := ScaleDefinitionDigest(def)
	if err != nil {
		t.Fatalf("ScaleDefinitionDigest() = %v", err)
	}
	if mutate != nil {
		mutate(&def)
	}
	return ScaleScenarioInput{Name: entry.Name, Definition: def, DefinitionDigest: digest}
}

func scenarioInput(t *testing.T, version int, scenarios ...ScaleScenarioInput) *ValidationInput {
	t.Helper()
	in := NewValidationInput()
	in.InputVersion = version
	in.Catalog = &CatalogInputs{ScaleScenarios: scenarios}
	return in
}

func TestRequireScaleScenario(t *testing.T) {
	carried := scaleScenarioInput(t, nil)
	tests := []struct {
		name  string
		input *ValidationInput
		want  string
	}{
		{"carried scenario", scenarioInput(t, ScaleScenarioInputVersion, carried), ""},
		{"nil input", nil, "has version 0 and a scale scenario needs version"},
		{"input below the scenario version", scenarioInput(t, ScaleScenarioInputVersion-1, carried),
			fmt.Sprintf("has version %d and a scale scenario needs version %d",
				ScaleScenarioInputVersion-1, ScaleScenarioInputVersion)},
		{"no catalog inputs at all", func() *ValidationInput {
			in := NewValidationInput()
			in.InputVersion = ScaleScenarioInputVersion
			return in
		}(), "carries no scale scenario"},
		{"another scenario's definition", scenarioInput(t, ScaleScenarioInputVersion, ScaleScenarioInput{
			Name: "other", Definition: carried.Definition, DefinitionDigest: carried.DefinitionDigest,
		}), "carries no scale scenario"},
		{"definition changed in transit", scenarioInput(t, ScaleScenarioInputVersion,
			scaleScenarioInput(t, func(d *ScaleDefinition) {
				d.Targets[0].Name = "something-else"
			})), "the definition changed between resolution and this Job"},
		{"runner config changed in transit", scenarioInput(t, ScaleScenarioInputVersion,
			scaleScenarioInput(t, func(d *ScaleDefinition) {
				d.RunnerConfig = "qps: 2000\n"
			})), "the definition changed between resolution and this Job"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			def, err := RequireScaleScenario(tt.input, carried.Name)
			if tt.want == "" {
				if err != nil {
					t.Fatalf("RequireScaleScenario() = %v, want the carried definition", err)
				}
				if def.Entry.Name != carried.Name {
					t.Errorf("definition is for %q, want %q", def.Entry.Name, carried.Name)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
		})
	}
}

// The digest check is only worth having if the definition survives the
// transport intact: the input is marshaled into a ConfigMap and read back in
// the pod, and a field that does not round-trip would reject every scenario.
func TestScaleScenarioSurvivesTheValidationInputRoundTrip(t *testing.T) {
	carried := scaleScenarioInput(t, nil)
	in := scenarioInput(t, ScaleScenarioInputVersion, carried)
	in.Catalog.ScaleScenarios[0].Definition.Entry.ObservationWindow = 2 * time.Minute
	in.Catalog.ScaleScenarios[0].Definition.Entry.DisruptiveActions = []DisruptiveAction{
		{Operation: ScaleOperationRestart, Target: "component:nfd/Deployment/nfd-master"},
	}
	digest, err := ScaleDefinitionDigest(in.Catalog.ScaleScenarios[0].Definition)
	if err != nil {
		t.Fatalf("ScaleDefinitionDigest() = %v", err)
	}
	in.Catalog.ScaleScenarios[0].DefinitionDigest = digest

	raw, err := yaml.Marshal(in)
	if err != nil {
		t.Fatalf("yaml.Marshal() = %v", err)
	}
	var decoded ValidationInput
	if unmarshalErr := yaml.Unmarshal(raw, &decoded); unmarshalErr != nil {
		t.Fatalf("yaml.Unmarshal() = %v", unmarshalErr)
	}
	def, err := RequireScaleScenario(&decoded, carried.Name)
	if err != nil {
		t.Fatalf("RequireScaleScenario() after a round trip = %v", err)
	}
	if def.Entry.Timeout != validScaleEntry().Timeout {
		t.Errorf("timeout = %s, want %s", def.Entry.Timeout, validScaleEntry().Timeout)
	}
	if def.Entry.ObservationWindow != 2*time.Minute {
		t.Errorf("observationWindow = %s, want 2m", def.Entry.ObservationWindow)
	}
}

// Nothing but a scale run carries scenarios, so the field must stay out of
// every other run's input rather than appear as an empty list.
func TestScaleScenariosAreOmittedWhenThereAreNone(t *testing.T) {
	in := NewValidationInput()
	in.Catalog = &CatalogInputs{KubeflowTrainerVersion: "1.0.0"}
	raw, err := yaml.Marshal(in)
	if err != nil {
		t.Fatalf("yaml.Marshal() = %v", err)
	}
	if got := string(raw); strings.Contains(got, "scaleScenarios:") {
		t.Errorf("input carries a scaleScenarios key with no scenarios:\n%s", got)
	}
	if got := in.ScaleScenarios(); got != nil {
		t.Errorf("ScaleScenarios() = %v, want nil", got)
	}
	var nilInput *ValidationInput
	if got := nilInput.ScaleScenarios(); got != nil {
		t.Errorf("ScaleScenarios() on a nil input = %v, want nil", got)
	}
}
