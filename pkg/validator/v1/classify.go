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
	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/outcome"
)

// ClassifyRun classifies a run that requested phases, in that order, against
// the checks validationInput declares. A phase with no entry in reports never
// started. An empty phases classifies nothing: the caller resolves defaults.
func ClassifyRun(validationInput *ValidationInput, phases []Phase, reports map[Phase]*ctrf.Report) *ctrf.Outcome {
	inputs := make([]outcome.PhaseInput, 0, len(phases))
	for _, p := range phases {
		inputs = append(inputs, outcome.PhaseInput{
			Phase:    string(p),
			Declared: DeclaredChecks(p, validationInput),
			Report:   reports[p],
		})
	}
	return outcome.Classify(inputs)
}
