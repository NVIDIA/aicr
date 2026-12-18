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
	"time"

	"aicr.run/pkg/errors"
)

// ScaleEntry defines one scale scenario in the validator catalog (ADR-033).
// Name, Timeout, Workload.Components and DisruptiveActions drive the contract
// checks; the remaining fields are versioned scenario data this release
// carries without interpreting.
type ScaleEntry struct {
	// Name is the unique identifier a recipe lists in validation.scale.checks.
	Name string `json:"name" yaml:"name"`

	// Description is a human-readable description of the scenario.
	Description string `json:"description,omitempty" yaml:"description,omitempty"`

	// Timeout is the scenario's own deadline. It must be set.
	Timeout time.Duration `json:"timeout" yaml:"timeout"`

	// Runner selects the load runner and carries its configuration.
	Runner ScaleRunner `json:"runner" yaml:"runner"`

	// Workload names the recipe components the scenario depends on.
	Workload ScaleWorkload `json:"workload,omitempty" yaml:"workload,omitempty"`

	// DisruptiveActions declares every disruptive action the scenario takes.
	// The key is required: an empty list ([]) declares none, and an absent key
	// (nil) is rejected so a scenario cannot be silently undeclared.
	DisruptiveActions []DisruptiveAction `json:"disruptiveActions" yaml:"disruptiveActions"`

	// Prerequisites lists the conditions that must hold before the load starts.
	Prerequisites []string `json:"prerequisites,omitempty" yaml:"prerequisites,omitempty"`

	// Load describes how load is applied.
	Load map[string]any `json:"load,omitempty" yaml:"load,omitempty"`

	// Measurements lists the measured quantities and their units.
	Measurements []ScaleMeasurement `json:"measurements,omitempty" yaml:"measurements,omitempty"`

	// Observations lists the observations the run must record.
	Observations []string `json:"observations,omitempty" yaml:"observations,omitempty"`

	// PassConditions lists the conditions that make the scenario pass.
	PassConditions []string `json:"passConditions,omitempty" yaml:"passConditions,omitempty"`
}

// ScaleRunner selects the runner of a scale scenario.
type ScaleRunner struct {
	// Type names the runner, for example "kube-burner".
	Type string `json:"type" yaml:"type"`

	// Config is runner-specific configuration.
	Config map[string]any `json:"config,omitempty" yaml:"config,omitempty"`
}

// ScaleWorkload describes the workload of a scale scenario.
type ScaleWorkload struct {
	// Components names the recipe componentRefs the scenario depends on. Each
	// must be present and enabled in the recipe.
	Components []string `json:"components,omitempty" yaml:"components,omitempty"`

	// Config is workload-specific configuration.
	Config map[string]any `json:"config,omitempty" yaml:"config,omitempty"`
}

// DisruptiveAction is one operation a scale scenario performs on a target.
type DisruptiveAction struct {
	// Operation is what the action does, for example "cordon".
	Operation string `json:"operation" yaml:"operation"`

	// Target is what the action does it to.
	Target string `json:"target" yaml:"target"`
}

// ScaleMeasurement is a measured quantity of a scale scenario.
type ScaleMeasurement struct {
	Name string `json:"name" yaml:"name"`
	Unit string `json:"unit" yaml:"unit"`
}

// Validate reports every structural defect of e: a missing name, deadline,
// runner type or disruption declaration, an incomplete action, or a blank or
// repeated component name. It needs no recipe and no catalog.
func (e ScaleEntry) Validate() error {
	var problems []string
	switch {
	case strings.TrimSpace(e.Name) == "":
		problems = append(problems, "name is required")
	case strings.TrimSpace(e.Name) != e.Name:
		// A recipe's validation.scale.checks must be trimmed, so a padded
		// name could never be selected.
		problems = append(problems, "name must not have surrounding whitespace")
	}
	if e.Timeout <= 0 {
		problems = append(problems, "timeout is required and must be positive")
	}
	if strings.TrimSpace(e.Runner.Type) == "" {
		problems = append(problems, "runner.type is required")
	}
	if e.DisruptiveActions == nil {
		problems = append(problems, "disruptiveActions is required (use [] for none)")
	}
	for i, a := range e.DisruptiveActions {
		if strings.TrimSpace(a.Operation) == "" {
			problems = append(problems, fmt.Sprintf("disruptiveActions[%d]: operation is required", i))
		}
		if strings.TrimSpace(a.Target) == "" {
			problems = append(problems, fmt.Sprintf("disruptiveActions[%d]: target is required", i))
		}
	}
	seen := make(map[string]bool, len(e.Workload.Components))
	for i, c := range e.Workload.Components {
		switch {
		case strings.TrimSpace(c) == "":
			problems = append(problems, fmt.Sprintf("workload.components[%d] must be non-empty", i))
		case seen[c]:
			problems = append(problems, fmt.Sprintf("workload.components lists %q more than once", c))
		}
		seen[c] = true
	}
	if len(problems) == 0 {
		return nil
	}
	return errors.New(errors.ErrCodeInvalidRequest,
		fmt.Sprintf("scale entry %q: %s", e.Name, strings.Join(problems, "; ")))
}

// ScaleChecks returns the scale entries a recipe selects, in the order the
// recipe lists them. Names that match no entry are skipped; surface them with
// UnmatchedScaleChecks.
func (c *ValidatorCatalog) ScaleChecks(validationInput *ValidationInput) []ScaleEntry {
	if c == nil {
		return nil
	}
	byName := make(map[string]ScaleEntry, len(c.Scale))
	for _, e := range c.Scale {
		byName[e.Name] = e
	}
	var selected []ScaleEntry
	seen := make(map[string]bool)
	for _, name := range checksForPhase(PhaseScale, validationInput) {
		if e, ok := byName[name]; ok && !seen[name] {
			seen[name] = true
			selected = append(selected, e)
		}
	}
	return selected
}

// UnmatchedScaleChecks returns the scale checks a recipe declares that match
// no scale entry. OtherPhase is set when the name is a validator under another
// phase, a likely misplacement rather than a typo.
func (c *ValidatorCatalog) UnmatchedScaleChecks(validationInput *ValidationInput) []UnmatchedCheck {
	if c == nil {
		return nil
	}
	declared := checksForPhase(PhaseScale, validationInput)
	if len(declared) == 0 {
		return nil
	}
	scale := make(map[string]bool, len(c.Scale))
	for _, e := range c.Scale {
		scale[e.Name] = true
	}
	otherPhase := make(map[string]Phase, len(c.Validators))
	for _, v := range c.Validators {
		if _, ok := otherPhase[v.Name]; !ok {
			otherPhase[v.Name] = Phase(v.Phase)
		}
	}
	var unmatched []UnmatchedCheck
	seen := make(map[string]bool, len(declared))
	for _, name := range declared {
		if scale[name] || seen[name] {
			continue
		}
		seen[name] = true
		unmatched = append(unmatched, UnmatchedCheck{Name: name, Phase: PhaseScale, OtherPhase: otherPhase[name]})
	}
	return unmatched
}
