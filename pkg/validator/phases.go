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

package validator

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
	v1 "aicr.run/pkg/validator/v1"
)

// Phase re-exports pkg/validator/v1.Phase so callers that work in the
// pkg/validator orchestration layer do not have to import the wire
// package directly.
type Phase = v1.Phase

// Re-exported phase constants from pkg/validator/v1.
const (
	PhaseDeployment  = v1.PhaseDeployment
	PhasePerformance = v1.PhasePerformance
	PhaseConformance = v1.PhaseConformance
	PhaseScale       = v1.PhaseScale
)

// PhaseOrder defines the execution order for ValidatePhases.
// All phases in it run by default; PhaseScale is not in it because it is
// explicit-only (ADR-033); set Validator.FailFast to stop after the
// first phase that reports StatusFailed.
//
// Order rationale: deployment (cheap install/health checks) → conformance
// → performance. Performance runs LAST because its inference-perf benchmark
// saturates every GPU on the node and the DynamoGraphDeployment teardown
// releases those DRA ResourceClaims asynchronously; running it before
// conformance starved conformance's GPU-needing checks (e.g. dra-support,
// whose 1-GPU test pod failed "cannot allocate all claims" on single-node
// clusters). Running performance last also keeps a flaky perf phase from
// blocking conformance under FailFast.
//
// Note: Readiness phase is NOT included. It remains in pkg/validator
// and uses inline constraint evaluation (no containers).
var PhaseOrder = []Phase{PhaseDeployment, PhaseConformance, PhasePerformance}

// DeclaredPhases returns the names of the phases of PhaseOrder that v
// configures, in PhaseOrder. Readiness and scale are not in PhaseOrder, so
// they are never returned. A nil v declares none. A phase of PhaseOrder that
// DeclaredPhases does not know counts as declared, so that a caller requiring
// evidence for every declared phase fails closed.
func DeclaredPhases(v *recipe.ValidationConfig) []string {
	if v == nil {
		return nil
	}
	var declared []string
	for _, p := range PhaseOrder {
		var configured bool
		switch p {
		case PhaseDeployment:
			configured = v.Deployment != nil
		case PhaseConformance:
			configured = v.Conformance != nil
		case PhasePerformance:
			configured = v.Performance != nil
		case PhaseScale:
			configured = v.Scale != nil
		default:
			configured = true
		}
		if configured {
			declared = append(declared, string(p))
		}
	}
	return declared
}

// PhaseAll is the wildcard string accepted by both the `aicr validate
// --phase` CLI flag and the spec.validate.execution.phases config field
// to mean "run every phase in PhaseOrder", never PhaseScale, which is
// explicit-only. It is not a Phase value — the CLI parser collapses it into a
// nil selection that ValidatePhases interprets as "run PhaseOrder."
const PhaseAll = "all"

// PhaseNames is the canonical user-facing vocabulary accepted by the
// --phase flag and spec.validate.execution.phases. The typed Phase
// constants in PhaseOrder, the explicit-only PhaseScale, and the PhaseAll
// wildcard. Single source of truth so the CLI parser and the config-load
// validator stay in sync when a phase is added or removed.
var PhaseNames = []string{
	string(PhaseDeployment),
	string(PhasePerformance),
	string(PhaseConformance),
	string(PhaseScale),
	PhaseAll,
}

// ParsePhase converts a user-facing phase name to its typed Phase value.
// Returns false for PhaseAll (the wildcard, which has no Phase value)
// and for unrecognized inputs. Callers that want to accept the wildcard
// handle it separately, typically by collapsing the whole selection to
// nil (= run PhaseOrder).
func ParsePhase(s string) (Phase, bool) {
	for _, p := range append([]Phase{PhaseScale}, PhaseOrder...) {
		if string(p) == s {
			return p, true
		}
	}
	return "", false
}

// UniquePhases returns phases without repeats, keeping each phase's first
// occurrence in order. It never modifies phases; nil stays nil.
func UniquePhases(phases []Phase) []Phase {
	if phases == nil {
		return nil
	}
	unique := make([]Phase, 0, len(phases))
	for _, p := range phases {
		if !slices.Contains(unique, p) {
			unique = append(unique, p)
		}
	}
	return unique
}

// ParsePhaseSelection parses a list of user-facing phase names (from the
// `--phase` CLI flag or the spec.validate.execution.phases config field)
// into typed Phase values. The PhaseAll wildcard collapses the whole
// selection to nil (= run every phase in PhaseOrder), matching the
// documented "Default: all phases" behavior. PhaseAll is exclusive:
// combining it with any specific phase is a hard error rather than silently
// treating the selection as wildcard, so a typo like `--phase deployment --phase all`
// does not mask the user's mistake.
//
// PhaseScale is explicit-only and exclusive: it never runs as part of the
// wildcard, and combining it with another phase is a hard error.
//
// Every entry is parsed before the wildcard collapse, so an invalid
// phase name surfaces an error even when "all" is also present.
func ParsePhaseSelection(phaseStrs []string) ([]Phase, error) {
	if len(phaseStrs) == 0 {
		return nil, nil
	}

	var (
		sawAll bool
		phases []Phase
	)
	for _, s := range phaseStrs {
		if s == PhaseAll {
			sawAll = true
			continue
		}
		p, ok := ParsePhase(s)
		if !ok {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("invalid phase %q: must be one of: %s",
					s, strings.Join(PhaseNames, ", ")))
		}
		phases = append(phases, p)
	}
	phases = UniquePhases(phases)

	if sawAll && len(phases) > 0 {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("phase %q cannot be combined with other phases", PhaseAll))
	}
	if err := requireScaleAlone(phases); err != nil {
		return nil, err
	}
	if sawAll {
		return nil, nil
	}
	return phases, nil
}

// requireScaleAlone rejects a selection that combines PhaseScale with another
// phase. Scale runs in its own invocation with its own preconditions; listing
// PhaseScale more than once is still scale alone.
func requireScaleAlone(phases []Phase) error {
	if slices.Contains(phases, PhaseScale) &&
		slices.ContainsFunc(phases, func(p Phase) bool { return p != PhaseScale }) {

		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("phase %q cannot be combined with other phases: run it as its own invocation", PhaseScale))
	}
	return nil
}

// WarnPhasesAgainstRecipe warns when a requested phase has no checks
// defined in the recipe. The phase will still run but produce 0 tests
// in the CTRF report. This is purely advisory — it emits slog warnings
// and never fails the run.
func WarnPhasesAgainstRecipe(phases []Phase, rec *recipe.RecipeResult) {
	if rec.Validation == nil {
		if len(phases) > 0 {
			slog.Warn("recipe has no validation section; requested phases will have no checks",
				"phases", phases)
		}
		return
	}

	if len(phases) == 0 {
		return
	}

	defined := make(map[Phase]bool)
	if rec.Validation.Deployment != nil && len(rec.Validation.Deployment.Checks) > 0 {
		defined[PhaseDeployment] = true
	}
	if rec.Validation.Performance != nil && len(rec.Validation.Performance.Checks) > 0 {
		defined[PhasePerformance] = true
	}
	if rec.Validation.Conformance != nil && len(rec.Validation.Conformance.Checks) > 0 {
		defined[PhaseConformance] = true
	}
	if rec.Validation.Scale != nil && len(rec.Validation.Scale.Checks) > 0 {
		defined[PhaseScale] = true
	}

	for _, p := range phases {
		if !defined[p] {
			slog.Warn("phase requested but no checks defined in recipe; phase will be empty",
				"phase", p)
		}
	}
}
