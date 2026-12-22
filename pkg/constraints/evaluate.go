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

// Package constraints provides constraint parsing, extraction, and evaluation
// utilities for comparing recipe constraints against snapshot measurements.
package constraints

import (
	stderrors "errors"
	"fmt"

	"strings"

	"aicr.run/pkg/collector/topology"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/measurement"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/snapshotter"
)

// EvalResult represents the result of evaluating a single constraint.
type EvalResult struct {
	// Passed indicates if the constraint was satisfied.
	Passed bool

	// Actual is the actual value extracted from the snapshot.
	Actual string

	// Error contains the error if evaluation failed.
	Error error
}

// evalPhase is the stage at which a constraint is evaluated, recipe
// generation or the validate readiness pre-flight.
type evalPhase int

const (
	phaseGeneration evalPhase = iota
	phaseReadiness
)

// Evaluate evaluates a single constraint against a snapshot.
// Used by the recipe package to filter overlays based on constraint
// evaluation during snapshot-based recipe generation.
func Evaluate(constraint recipe.Constraint, snap *snapshotter.Snapshot) EvalResult {
	return evaluate(constraint, snap, phaseGeneration)
}

// EvaluateReadiness is Evaluate for the validate readiness pre-flight, which
// runs after deployment. It differs only for GPUNodesLabelConstraintName on a
// service with no pre-deployment GPU-node universe label, where it identifies
// GPU nodes by the GPU Operator's nvidia.com/gpu.present=true instead of
// failing closed.
func EvaluateReadiness(constraint recipe.Constraint, snap *snapshotter.Snapshot) EvalResult {
	return evaluate(constraint, snap, phaseReadiness)
}

func evaluate(constraint recipe.Constraint, snap *snapshotter.Snapshot, phase evalPhase) EvalResult {
	// The node-set form dispatches by exact name before the scalar path: its
	// value is a label selector, not the operator grammar, and its name is a
	// virtual path no snapshot producer emits directly.
	if constraint.Name == GPUNodesLabelConstraintName {
		return evaluateGPUNodesLabel(constraint.Value, snap, phase)
	}

	result := EvalResult{}

	path, err := ParseConstraintPath(constraint.Name)
	if err != nil {
		result.Error = errors.Wrap(errors.ErrCodeInvalidRequest, "invalid constraint path", err)
		return result
	}

	// Path.Extract takes the measurement slice, so the nil-snapshot guard that
	// used to live inside ExtractValue has to be re-acquired here — otherwise
	// snap.Measurements panics (issue #1783).
	//
	// Its placement is load-bearing: it MUST stay below the node-set dispatch
	// above. evaluateGPUNodesLabel handles a nil snapshot itself, via
	// findTopologySubtypes, and reports ErrCodeNotFound; the scalar path reports
	// ErrCodeInvalidRequest. evaluateOverlayConstraints branches on exactly
	// that distinction — NotFound is graceful exclusion, anything else fails
	// resolution closed — so hoisting one guard to the top of Evaluate would
	// silently turn an excluded overlay into a failed resolve.
	if snap == nil {
		result.Error = errors.New(errors.ErrCodeInvalidRequest, "snapshot is nil")
		return result
	}

	// A collapsed NodeTopology label key (issue #3253) is present on the
	// cluster but summarized, so it has no data entry and no per-value item.
	// Reading it as NotFound would be graceful exclusion, which fails open;
	// report it as an invalid request so resolution fails closed instead.
	if key, collapsed := collapsedTopologyLabel(path, snap); collapsed {
		result.Error = errors.NewWithContext(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("NodeTopology label key %q was collapsed because it has more distinct values than the collector's bound; "+
				"constraints cannot be evaluated on a collapsed key", key),
			map[string]any{"constraint": constraint.Name, "key": key})
		return result
	}

	actual, err := path.Extract(snap.Measurements)
	if err != nil {
		// Only a missing reading is NotFound. An item predicate that matches
		// several entries is ErrCodeConflict, a recipe authoring error that
		// must keep its code so it fails closed instead of excluding the
		// overlay.
		if stderrors.Is(err, errors.New(errors.ErrCodeNotFound, "")) {
			result.Error = errors.Wrap(errors.ErrCodeNotFound, "value not found in snapshot", err)
		} else {
			result.Error = errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to extract value from snapshot")
		}
		return result
	}
	result.Actual = actual

	parsed, err := ParseCompoundConstraint(constraint.Value)
	if err != nil {
		result.Error = errors.Wrap(errors.ErrCodeInvalidRequest, "invalid constraint expression", err)
		return result
	}

	passed, err := parsed.Evaluate(actual)
	if err != nil {
		// Evaluate's own errors already carry a structured code — e.g.
		// ErrCodeInvalidRequest for an unparseable version value — which
		// downstream fail-closed handling preserves (issue #1542, design
		// 5.2). Wrapping with ErrCodeInternal here would clobber it.
		result.Error = errors.PropagateOrWrap(err, errors.ErrCodeInternal, "evaluation failed")
		return result
	}

	result.Passed = passed
	return result
}

// collapsedTopologyLabel reports whether a scalar constraint path addresses a
// collapsed NodeTopology label key, either directly (NodeTopology.label.<key>)
// or through an item selector that names or indexes a collapsed item.
func collapsedTopologyLabel(path *measurement.Path, snap *snapshotter.Snapshot) (string, bool) {
	if path == nil || path.Type != measurement.TypeNodeTopology || path.Subtype != "label" {
		return "", false
	}
	var st *measurement.Subtype
	for _, m := range snap.Measurements {
		if m != nil && m.Type == measurement.TypeNodeTopology {
			st = m.GetSubtype("label")
			break
		}
	}
	collapsed := topology.CollapsedLabelKeys(st)
	if len(collapsed) == 0 {
		return "", false
	}
	if _, _, _, hasSelector := path.ItemSelector(); !hasSelector {
		if collapsed[path.Key] {
			return path.Key, true
		}
		// Legacy folded keys are "<key>.<value>"; a collapsed key has no data
		// entry. Fail closed on "<key>." prefixes unless a literal label with
		// that exact name has its own entry in st.Data.
		if _, literalExists := st.Data[path.Key]; !literalExists {
			best := ""
			for k := range collapsed {
				if strings.HasPrefix(path.Key, k+".") && len(k) > len(best) {
					best = k
				}
			}
			if best != "" {
				return best, true
			}
		}
		return "", false
	}
	index, predKey, predValue, _ := path.ItemSelector()
	if index != nil {
		if topology.IsCollapsedLabelItem(st, *index) {
			return st.Items[*index].Context["key"], true
		}
		return "", false
	}
	if predKey == "key" && collapsed[predValue] {
		return predValue, true
	}
	return "", false
}
