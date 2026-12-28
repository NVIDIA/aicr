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
	"strconv"

	"aicr.run/pkg/constraints/expr"
	"aicr.run/pkg/validator/ctrf"
	v1 "aicr.run/pkg/validator/v1"
)

// evaluateConditions evaluates every declared pass condition against the
// observations, in declaration order, and returns one result each.
//
// Nothing here fails: an unevaluable condition is an unmet condition with a
// detail saying why. ADR-033 is explicit that missing data never satisfies a
// condition — an observation that recorded nothing is not an observation of
// zero — so each of the three ways data can be missing is reported as unmet
// rather than skipped:
//
//   - the observation was never declared, so nothing watched for it;
//   - the observation is incomplete, so what it counted is a lower bound;
//   - the field carries no value.
func evaluateConditions(conditions []v1.ScaleCondition, readings map[string]reading) []ctrf.ScaleConditionResult {
	if len(conditions) == 0 {
		return nil
	}
	out := make([]ctrf.ScaleConditionResult, 0, len(conditions))
	for _, c := range conditions {
		out = append(out, evaluateCondition(c, readings))
	}
	return out
}

func evaluateCondition(c v1.ScaleCondition, readings map[string]reading) ctrf.ScaleConditionResult {
	result := ctrf.ScaleConditionResult{Observation: c.Observation, Field: c.Field, Value: c.Value}
	read, declared := readings[c.Observation]
	if !declared {
		result.Detail = "the observation produced no reading"
		return result
	}
	if !read.complete {
		result.Detail = "the observation is incomplete and cannot support a pass"
		if read.detail != "" {
			result.Detail += ": " + read.detail
		}
		return result
	}
	value, ok := read.fields[c.Field]
	if !ok {
		result.Detail = "the observation reported no " + c.Field
		return result
	}
	parsed, err := expr.ParseConstraintExpression(c.Value)
	if err != nil {
		// The catalog rejects an unparseable value, so reaching this means
		// the entry bypassed ScaleEntry.Validate. Report it as unmet rather
		// than treating an unchecked comparison as satisfied.
		result.Detail = "the comparison could not be parsed: " + err.Error()
		return result
	}
	met, err := parsed.Evaluate(formatValue(value))
	if err != nil {
		result.Detail = "the comparison could not be evaluated: " + err.Error()
		return result
	}
	result.Met = met
	if !met {
		result.Detail = "observed " + formatValue(value)
	}
	return result
}

// formatValue renders an observed number for comparison. An integral value is
// written without a fractional part, because the comparison syntax reads
// "0" and "0.000000" differently in its version-like forms, and every counted
// field (restarts, OOM kills, transitions) is integral.
func formatValue(v float64) string {
	if v == float64(int64(v)) {
		return strconv.FormatInt(int64(v), 10)
	}
	return strconv.FormatFloat(v, 'f', 3, 64)
}
