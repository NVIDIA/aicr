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

package recipe

import (
	"fmt"
	"slices"
	"strings"

	"aicr.run/pkg/errors"
	"gopkg.in/yaml.v3"
)

// scaleChecksField is the only key validation.scale accepts.
const scaleChecksField = "checks"

// rejectScaleExtraFields fails when the raw recipe document declares any
// validation.scale key other than checks. Profile-bearing documents are also
// decoded strictly, but the default track decodes leniently and would drop
// the key without error, so the closed field set is checked on the raw bytes
// for every track. JSON is parsed by the YAML decoder, which reads it as a
// subset. The validation block sits under spec for RecipeMetadata and at the
// top level for RecipeResult.
func rejectScaleExtraFields(data []byte, overlay bool, source string) error {
	var doc struct {
		Validation *struct {
			Scale map[string]yaml.Node `yaml:"scale"`
		} `yaml:"validation"`
		Spec *struct {
			Validation *struct {
				Scale map[string]yaml.Node `yaml:"scale"`
			} `yaml:"validation"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("failed to inspect validation.scale in %s", source), err)
	}
	var scale map[string]yaml.Node
	switch {
	case overlay && doc.Spec != nil && doc.Spec.Validation != nil:
		scale = doc.Spec.Validation.Scale
	case !overlay && doc.Validation != nil:
		scale = doc.Validation.Scale
	}
	var extra []string
	for key := range scale {
		if key != scaleChecksField {
			extra = append(extra, key)
		}
	}
	if len(extra) == 0 {
		return nil
	}
	slices.Sort(extra)
	return errors.New(errors.ErrCodeInvalidRequest,
		fmt.Sprintf("validation.scale accepts only %q; unsupported field(s) in %s: %s",
			scaleChecksField, source, strings.Join(extra, ", ")))
}

// normalizeScale drops an effectively empty scale phase so a recipe that
// opted out with `checks: []` resolves, serializes and digests the same as one
// that never mentioned scale. The merged spec keeps the empty list until here
// so a child overlay still sees the clear.
func (r *RecipeResult) normalizeScale() {
	if r.Validation == nil || r.Validation.Scale == nil || len(r.Validation.Scale.Checks) > 0 {
		return
	}
	v := *r.Validation
	v.Scale = nil
	r.Validation = &v
}

// validateScaleStructure checks validation.scale.checks without a catalog:
// names are non-empty, trimmed and unique, and no name is also declared in
// another phase. Matching names to catalog entries needs the catalog and is
// done by the validator preflight.
func (r *RecipeResult) validateScaleStructure() error {
	if r == nil || r.Validation == nil || r.Validation.Scale == nil {
		return nil
	}
	other := map[string]string{}
	for phase, p := range map[string]*ValidationPhase{
		"readiness":   r.Validation.Readiness,
		"deployment":  r.Validation.Deployment,
		"performance": r.Validation.Performance,
		"conformance": r.Validation.Conformance,
	} {
		if p == nil {
			continue
		}
		for _, c := range p.Checks {
			other[c] = phase
		}
	}
	seen := make(map[string]bool, len(r.Validation.Scale.Checks))
	for i, name := range r.Validation.Scale.Checks {
		switch {
		case name == "" || strings.TrimSpace(name) != name:
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("validation.scale.checks[%d] must be a non-empty check name without surrounding whitespace", i))
		case seen[name]:
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("validation.scale.checks declares %q more than once", name))
		}
		seen[name] = true
		if phase, ok := other[name]; ok {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("validation.scale check %q is also declared in validation.%s; a check belongs to exactly one phase", name, phase))
		}
	}
	return nil
}
