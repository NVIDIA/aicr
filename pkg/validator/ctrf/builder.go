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

package ctrf

import (
	"maps"
	"time"
)

// ValidatorResult is the outcome of running a single validator container.
// Populated by the job package after extracting exit code, termination message,
// and stdout from the completed pod.
type ValidatorResult struct {
	// Name is the validator name from the catalog entry.
	Name string

	// Phase is the validation phase from the catalog entry.
	Phase string

	// ExitCode is the container exit code. -1 indicates the container never ran.
	ExitCode int32

	// TerminationMsg is the content of /dev/termination-log.
	TerminationMsg string

	// Stdout contains the standard output lines from the container.
	Stdout []string

	// Extra is the merged payload of the container's ExtraLinePrefix lines,
	// copied into TestResult.Extra.
	Extra map[string]string

	// RuntimeProvenance is the derived-runtime evidence carrier parsed from the
	// container's ProvenanceLinePrefix sentinel line; nil when none was emitted.
	RuntimeProvenance *RuntimeProvenance

	// Scale is the scale scenario outcome parsed from the container's
	// ScaleLinePrefix sentinel line, with the orchestrator-owned fields
	// stripped; nil when none was emitted. Stripped is all that happens
	// here: the orchestrator sets them where it runs the scenario, so a
	// record this package hands on carries them empty.
	Scale *ScaleResult

	// Images lists the validator image and the images the check reports
	// (see TestResult.Images).
	Images []PodImage

	// FromContainer reports that ExitCode is the validator container's own
	// exit code. It is false for an outcome the orchestrator derived from
	// Job or pod state, such as a Job stopped at its deadline whose pod is
	// gone. It is not copied into the report.
	FromContainer bool

	// InputVersion is the ValidationInput version the validator image reads,
	// from its result-contract stamp. Zero when the stamp carries none or is
	// not the runner's own. It is not copied into the report.
	InputVersion int

	// Duration is the wall-clock execution time.
	Duration time.Duration

	// StartTime is when the container started.
	StartTime time.Time

	// CompletionTime is when the container finished.
	CompletionTime time.Time
}

// CTRFStatus maps the exit code to a CTRF status string.
func (r *ValidatorResult) CTRFStatus() string {
	return ExitCodeToCTRFStatus(r.ExitCode)
}

// ExitCodeToCTRFStatus maps a container exit code to a CTRF status string.
func ExitCodeToCTRFStatus(code int32) string {
	switch code {
	case 0:
		return StatusPassed
	case 1:
		return StatusFailed
	case 2:
		return StatusSkipped
	default:
		return StatusOther
	}
}

// MergeReports combines multiple CTRF reports into a single report.
// It aggregates test results, summaries, and picks the earliest timestamp.
func MergeReports(toolName, toolVersion string, reports []*Report) *Report {
	if len(reports) == 1 && reports[0] != nil { //nolint:gosec // Index is safe: len==1 guarantees bounds
		return reports[0] //nolint:gosec // Index is safe: len==1 guarantees bounds
	}

	merged := &Report{
		ReportFormat: ReportFormatCTRF,
		SpecVersion:  SpecVersion,
		GeneratedBy:  toolName,
		Results: Results{
			Tool: Tool{Name: toolName, Version: toolVersion},
		},
	}

	for _, r := range reports {
		if r == nil {
			continue
		}
		merged.Results.Tests = append(merged.Results.Tests, r.Results.Tests...)
		merged.Results.Summary.Tests += r.Results.Summary.Tests
		merged.Results.Summary.Passed += r.Results.Summary.Passed
		merged.Results.Summary.Failed += r.Results.Summary.Failed
		merged.Results.Summary.Skipped += r.Results.Summary.Skipped
		merged.Results.Summary.Pending += r.Results.Summary.Pending
		merged.Results.Summary.Other += r.Results.Summary.Other

		if merged.Results.Summary.Start == 0 || r.Results.Summary.Start < merged.Results.Summary.Start {
			merged.Results.Summary.Start = r.Results.Summary.Start
		}
		if r.Results.Summary.Stop > merged.Results.Summary.Stop {
			merged.Results.Summary.Stop = r.Results.Summary.Stop
		}
		if merged.Timestamp == "" {
			merged.Timestamp = r.Timestamp
		}
		if r.Results.Environment != nil {
			merged.Results.Environment = r.Results.Environment
		}
	}

	if merged.Timestamp == "" {
		merged.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}

	return merged
}

// Builder accumulates test results and produces a CTRF Report.
type Builder struct {
	tool  Tool
	phase string
	env   *Environment
	tests []TestResult
	start time.Time
}

// NewBuilder creates a builder for a single phase's CTRF report.
func NewBuilder(toolName, toolVersion, phase string) *Builder {
	return &Builder{
		tool: Tool{
			Name:    toolName,
			Version: toolVersion,
		},
		phase: phase,
		tests: []TestResult{},
		start: time.Now(),
	}
}

// SetEnvironment sets the optional environment metadata for the report.
func (b *Builder) SetEnvironment(env *Environment) {
	b.env = env
}

// AddResult converts a ValidatorResult to a CTRF TestResult and appends it.
func (b *Builder) AddResult(r *ValidatorResult) {
	tr := TestResult{
		Name:     r.Name,
		Status:   r.CTRFStatus(),
		Duration: int(r.Duration.Milliseconds()),
		Suite:    []string{r.Phase},
	}

	if r.TerminationMsg != "" {
		tr.Message = r.TerminationMsg
	}

	if len(r.Stdout) > 0 {
		tr.Stdout = r.Stdout
	}

	if len(r.Extra) > 0 {
		// Defensive copy: r.Extra is caller-owned mutable state, so aliasing it
		// would let a later mutation of ValidatorResult.Extra alter the built
		// report after AddResult returns.
		tr.Extra = make(map[string]string, len(r.Extra))
		maps.Copy(tr.Extra, r.Extra)
	}
	if r.RuntimeProvenance != nil {
		// Same defensive copy: the slices are caller-owned.
		p := *r.RuntimeProvenance
		p.OverriddenPaths = append([]string(nil), p.OverriddenPaths...)
		p.InheritedPaths = append([]string(nil), p.InheritedPaths...)
		tr.RuntimeProvenance = &p
	}
	if r.Scale != nil {
		// Same defensive copy: every slice and the Window pointer are
		// caller-owned.
		tr.Scale = r.Scale.Clone()
	}
	if len(r.Images) > 0 {
		tr.Images = append([]PodImage(nil), r.Images...)
	}

	b.tests = append(b.tests, tr)
}

// AppendMessage appends msg to the Message of the last result recorded for
// the validator name in phase, separated by "; ", or sets it when empty. It
// carries what happened after a result was recorded, such as a failed
// cleanup. It does nothing when no such result exists, and does not change
// the result's status.
func (b *Builder) AppendMessage(name, phase, msg string) {
	for i := len(b.tests) - 1; i >= 0; i-- {
		tr := &b.tests[i]
		if tr.Name != name || len(tr.Suite) != 1 || tr.Suite[0] != phase {
			continue
		}
		if tr.Message == "" {
			tr.Message = msg
		} else {
			tr.Message += "; " + msg
		}
		return
	}
}

// SetScaleCleanup records, on the last result of the validator name in phase,
// what became of the load its scenario created: a ctrf.ScaleCleanup* state
// and the objects that remain.
//
// It is a counterpart to AppendMessage and exists for the same reason: the
// orchestrator learns this only after the result was recorded, because the
// inventory is taken once the pod is gone, and AddResult deep-copies the
// scale record rather than aliasing the caller's. It creates the record when
// the pod emitted none — a scenario whose pod never wrote a sentinel still
// has cleanup to report — and does nothing when no such result exists. It
// never changes the result's status: what a run left behind is not a verdict
// on the claim.
func (b *Builder) SetScaleCleanup(name, phase, cleanup string, residue []string) {
	b.EditScaleRecord(name, phase, func(record *ScaleResult) {
		record.Cleanup = cleanup
		record.Residue = append([]string(nil), residue...)
	})
}

// EditScaleRecord runs edit on the scale record of the last result of the
// validator name in phase, creating the record when the pod emitted none and
// doing nothing when no such result exists.
//
// It is how the orchestrator writes what only it knows -- the definition
// digest it resolved, the runner it chose, what it observed of the pod's
// execution, and what it later found of the load -- onto a record AddResult
// has already deep-copied out of the caller's reach.
//
// The pointer edit receives is the builder's own, valid for the call alone:
// edit may change the record but must not retain the pointer.
func (b *Builder) EditScaleRecord(name, phase string, edit func(*ScaleResult)) {
	for i := len(b.tests) - 1; i >= 0; i-- {
		tr := &b.tests[i]
		if tr.Name != name || len(tr.Suite) != 1 || tr.Suite[0] != phase {
			continue
		}
		if tr.Scale == nil {
			tr.Scale = &ScaleResult{}
		}
		edit(tr.Scale)
		return
	}
}

// AddSkipped appends a skipped entry for a validator that was not executed.
func (b *Builder) AddSkipped(name, phase, reason string) {
	b.AddSkippedWithExtra(name, phase, reason, nil)
}

// AddSkippedWithExtra is AddSkipped with a structured Extra map attached.
//
// The human reason goes in Message, which the default (minimal) redaction
// policy blanks unconditionally, so a reason that must reach a signed evidence
// bundle also has to ride Extra, the only per-test channel redaction preserves,
// and only for keys and values on pkg/evidence/redact's fail-closed allowlist.
// Pass a low-cardinality enum code or count, never free-form text.
func (b *Builder) AddSkippedWithExtra(name, phase, reason string, extra map[string]string) {
	tr := TestResult{
		Name:    name,
		Status:  StatusSkipped,
		Suite:   []string{phase},
		Message: reason,
	}
	if len(extra) > 0 {
		// Defensive copy for the same reason AddResult makes one: the caller
		// keeps ownership of the map it passed in.
		tr.Extra = make(map[string]string, len(extra))
		maps.Copy(tr.Extra, extra)
	}
	b.tests = append(b.tests, tr)
}

// Build produces the final CTRF Report with computed summary.
func (b *Builder) Build() *Report {
	now := time.Now()
	summary := Summary{
		Tests: len(b.tests),
		Start: b.start.UnixMilli(),
		Stop:  now.UnixMilli(),
	}

	for _, t := range b.tests {
		switch t.Status {
		case StatusPassed:
			summary.Passed++
		case StatusFailed:
			summary.Failed++
		case StatusSkipped:
			summary.Skipped++
		case StatusPending:
			summary.Pending++
		case StatusOther:
			summary.Other++
		}
	}

	return &Report{
		ReportFormat: ReportFormatCTRF,
		SpecVersion:  SpecVersion,
		Timestamp:    now.UTC().Format(time.RFC3339),
		GeneratedBy:  b.tool.Name,
		Results: Results{
			Tool:        b.tool,
			Summary:     summary,
			Tests:       b.tests,
			Environment: b.env,
		},
	}
}
