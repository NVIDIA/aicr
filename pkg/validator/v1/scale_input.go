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

	"aicr.run/pkg/errors"
)

// ScaleScenarioInputVersion is the first ValidationInputVersion whose input
// carries scale scenarios. A scale image reads it rather than
// ValidationInputVersion so that a later bump, made for some other check's
// inputs, does not retroactively reject an orchestrator that did carry the
// scenario.
const ScaleScenarioInputVersion = 4

// ScaleScenarioInput is one selected scale scenario as the orchestrator
// resolved it, carried to that scenario's own validator Job.
//
// The definition travels in full, not by reference: the pod is what creates
// objects and restarts workloads, and the catalog it would otherwise re-read
// is the one built into its image, which the selected catalog can differ
// from. DefinitionDigest travels with it so the pod can confirm that what
// arrived is what was resolved, and so the digest the orchestrator stamps on
// the result describes the definition the pod actually ran.
type ScaleScenarioInput struct {
	// Name is the scale check's name, the value of AICR_SCALE_SCENARIO on
	// the Job that runs it.
	Name string `json:"name" yaml:"name"`

	// Definition is the effective definition: the catalog entry, the runner
	// configuration content read for it, and the resolved disruptive targets.
	Definition ScaleDefinition `json:"definition" yaml:"definition"`

	// DefinitionDigest is ScaleDefinitionDigest(Definition), as the
	// orchestrator computed it before the input was written.
	DefinitionDigest string `json:"definitionDigest" yaml:"definitionDigest"`
}

// ScaleScenarios returns the scenarios the input carries, nil-safe.
func (i *ValidationInput) ScaleScenarios() []ScaleScenarioInput {
	if i == nil || i.Catalog == nil {
		return nil
	}
	return i.Catalog.ScaleScenarios
}

// RequireScaleScenario returns the definition of the named scale scenario
// from vi, and fails closed on everything else.
//
// The digest is re-derived from the definition that arrived and compared with
// the one the orchestrator recorded beside it, rather than trusted. The two
// disagree only if the definition changed on the way in, and the pod is about
// to create objects and restart workloads on the strength of it — so a
// mismatch is refused rather than reported, and the result's digest therefore
// never describes something other than what ran.
//
// Errors:
//   - ErrCodeInvalidRequest when the input predates ScaleScenarioInputVersion,
//     carries no scenario of that name, or carries one whose digest does not
//     re-derive.
//   - ErrCodeInternal when the definition cannot be serialized to digest.
func RequireScaleScenario(vi *ValidationInput, name string) (ScaleDefinition, error) {
	written := 0
	if vi != nil {
		written = vi.InputVersion
	}
	if written < ScaleScenarioInputVersion {
		return ScaleDefinition{}, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"the validation input has version %d and a scale scenario needs version %d, which carries the scenarios "+
				"the caller resolved: run this image with an aicr release that sends scale scenarios to the validator Jobs",
			written, ScaleScenarioInputVersion))
	}
	for _, s := range vi.ScaleScenarios() {
		if s.Name != name {
			continue
		}
		digest, err := ScaleDefinitionDigest(s.Definition)
		if err != nil {
			return ScaleDefinition{}, err
		}
		if digest != s.DefinitionDigest {
			return ScaleDefinition{}, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"scale scenario %q arrived with digest %s but its definition digests to %s: "+
					"the definition changed between resolution and this Job", name, s.DefinitionDigest, digest))
		}
		return s.Definition, nil
	}
	return ScaleDefinition{}, errors.New(errors.ErrCodeInvalidRequest,
		"the validation input carries no scale scenario "+name+": the caller resolves every selected scenario "+
			"into the input before the Jobs run")
}
