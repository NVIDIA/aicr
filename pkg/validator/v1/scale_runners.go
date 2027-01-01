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

import "sort"

// ScaleRunnerKubeBurner is the runner type of the kube-burner load runner,
// the one runner ADR-033 starts with.
const ScaleRunnerKubeBurner = "kube-burner"

// ScaleRunnerSpec is what a build knows about one load runner.
type ScaleRunnerSpec struct {
	// Type is the runner type a scenario names in runner.type.
	Type string

	// Image is the validator image that carries the runner, before catalog
	// image resolution (catalog.ResolveImage) is applied to it. Keeping it in
	// Go rather than in catalog data is deliberate: a runner is executable
	// only if this binary ships code that can interpret its results, so
	// catalog data must not be able to introduce one.
	Image string

	// InterpretationVersion versions how this build turns the runner's output
	// into a result. It is recorded with every result so a later consumer can
	// tell which interpretation produced a verdict, and must be bumped
	// whenever that interpretation changes meaning.
	InterpretationVersion int
}

// scaleRunners is the dispatch table of runners this build can execute.
//
// The image it names is not published yet: the scale validator image is built
// and released separately, and until then a live scale run that reaches the
// Job stage would fail to pull it. Nothing in this release reaches that stage
// — the preflight is what consults this table, so an unknown runner type is
// rejected offline with ErrCodeInvalidRequest.
var scaleRunners = map[string]ScaleRunnerSpec{
	ScaleRunnerKubeBurner: {
		Type:                  ScaleRunnerKubeBurner,
		Image:                 "ghcr.io/nvidia/aicr-validators/scale:latest",
		InterpretationVersion: 1,
	},
}

// ScaleRunnerFor returns the runner spec for type t. ok is false for every
// type this build has no runner for, including a type a catalog decoded
// successfully: the catalog says what a scenario asks for, this table says
// what the binary can do.
func ScaleRunnerFor(t string) (spec ScaleRunnerSpec, ok bool) {
	spec, ok = scaleRunners[t]
	return spec, ok
}

// ScaleRunnerTypes returns the runner types this build can execute, sorted,
// for error messages and documentation.
func ScaleRunnerTypes() []string {
	types := make([]string, 0, len(scaleRunners))
	for t := range scaleRunners {
		types = append(types, t)
	}
	sort.Strings(types)
	return types
}
