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

package aicr

import (
	"strings"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/outcome"
)

// StrictResultsError returns nil when the combined report passes strict
// results (ADR-034), ErrCodeInternal naming each failing phase when it does
// not (a report with no phases fails with a "run" entry), and
// ErrCodeInvalidRequest when report is nil or carries no outcome at
// results.environment.extra.outcome. Client.CombinedReport sets the outcome;
// Client.MergeReports does not.
//
// The ErrCodeInternal error's Context carries "findings", a string holding the
// failing phases, or the "run" entry, joined with "; ".
func StrictResultsError(report *ctrf.Report) error {
	var o *ctrf.Outcome
	if report != nil && report.Results.Environment != nil && report.Results.Environment.Extra != nil {
		o = report.Results.Environment.Extra.Outcome
	}
	findings, ok := outcome.StrictFindings(o)
	if !ok {
		return errors.New(errors.ErrCodeInvalidRequest,
			"report carries no outcome at results.environment.extra.outcome")
	}
	if len(findings) == 0 {
		return nil
	}
	failures := make([]string, len(findings))
	for i, f := range findings {
		failures[i] = f.String()
	}
	joined := strings.Join(failures, "; ")
	return errors.NewWithContext(errors.ErrCodeInternal,
		"validation failed under strict results: "+joined,
		map[string]any{"findings": joined})
}
