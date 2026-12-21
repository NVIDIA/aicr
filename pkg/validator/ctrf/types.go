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

// Package ctrf provides Go types and utilities for the Common Test Report Format (CTRF).
// See https://ctrf.io/ and https://github.com/ctrf-io/ctrf/blob/main/schema/ctrf.schema.json
package ctrf

const (
	// ReportFormatCTRF is the document format identifier.
	ReportFormatCTRF = "CTRF"

	// SpecVersion is the CTRF specification version implemented by this package.
	SpecVersion = "0.0.1"

	// StatusPassed indicates the test passed.
	StatusPassed = "passed"

	// StatusFailed indicates the test failed.
	StatusFailed = "failed"

	// StatusSkipped indicates the test was skipped.
	StatusSkipped = "skipped"

	// StatusPending indicates the test is pending execution.
	StatusPending = "pending"

	// StatusOther indicates an unexpected outcome (crash, OOM, timeout, etc.).
	StatusOther = "other"

	// ReservedLinePrefix begins every sentinel line prefix. A check that
	// relays another process's output must break every occurrence of it in
	// that output, at any offset, as validators.Run does.
	ReservedLinePrefix = "##AICR-"

	// ExtraLinePrefix marks a stdout line carrying one JSON object for
	// TestResult.Extra. pkg/validator/job.ExtractResult merges every such line,
	// a later value winning per key except ExtraKeyResultSchema, which comes
	// from the first such line that parses, and strips them from Stdout.
	//
	// The prefix lives here (not in validators/ or pkg/validator/job) because it
	// is the shared contract between the in-pod producer and the orchestrator
	// consumer, and both packages import ctrf.
	ExtraLinePrefix = "##AICR-EXTRA## "

	// ProvenanceLinePrefix marks a stdout line carrying one JSON
	// RuntimeProvenance record. Every such line is stripped from Stdout, and
	// the last valid one wins.
	ProvenanceLinePrefix = "##AICR-PROVENANCE## "

	// ImageLinePrefix marks a stdout line carrying one JSON PodImage record.
	// Every such line is stripped from Stdout. When the result's
	// ExtraKeyResultSchema stamp passes TrustsReportedImages and carries the
	// Job's ExtraKeyResultNonce, each valid one is appended to
	// TestResult.Images, up to defaults.ValidatorMaxImageRecords per result.
	// A log rotated past the stamp records none.
	ImageLinePrefix = "##AICR-IMAGE## "

	// PlatformLinePrefix marks a stdout line carrying, as one JSON string,
	// the os/arch the image's process runs as. Every such line is stripped
	// from Stdout. When the result's ExtraKeyResultSchema stamp passes
	// TrustsReportedImages and carries the Job's ExtraKeyResultNonce, the
	// lines are folded with PlatformLines. A log rotated past the stamp
	// records no platform. For the log of a pod a check launches,
	// ReportedPlatform reads only its first line.
	PlatformLinePrefix = "##AICR-PLATFORM## "

	// ScaleLinePrefix marks a stdout line carrying the Job's result nonce, a
	// space, and one JSON ScaleResult. Every such line is stripped from
	// Stdout, and the last one whose nonce is the Job's wins.
	//
	// The nonce is on the line itself, unlike the image and platform lines,
	// which the result stamp vouches for. A scale check relays the output of
	// the load generator it starts, so a stamp written once before the check
	// began cannot speak for a line that appears after it. The nonce reaches
	// the validator container and nothing outside the pod, and it is unset
	// before the check runs, so a process the check starts does not inherit
	// it — though it can still read it from the parent's /proc entry, which
	// is why this bounds the pod and not the processes within it.
	//
	// The orchestrator strips the fields it owns from the parsed record (see
	// ScaleResult) and bounds every list and string before keeping it, so a
	// pod can describe only what it observed.
	ScaleLinePrefix = "##AICR-SCALE## "
)

// Execution states of a scale scenario's validator container, as the
// orchestrator — never the pod — determines them.
const (
	// ScaleExecutionStarted means the container's own output carried the
	// Job's result nonce, which only the container could have read.
	ScaleExecutionStarted = "started"

	// ScaleExecutionNeverStarted means an uninterrupted observation of the
	// Job's pods saw none of them reach a running state.
	ScaleExecutionNeverStarted = "never-started"

	// ScaleExecutionUnknown means neither of the above was established. It is
	// the fail-safe state: a broken observation can never support
	// ScaleExecutionNeverStarted.
	ScaleExecutionUnknown = "unknown"
)

// Cleanup states of a scale scenario's generated load.
const (
	// ScaleCleanupClean means the inventory confirmed that nothing the run
	// created remains.
	ScaleCleanupClean = "clean"

	// ScaleCleanupResidue means objects the run created remain; Residue
	// samples them.
	ScaleCleanupResidue = "residue"

	// ScaleCleanupPending means deletion was still in progress when the
	// cleanup budget expired.
	ScaleCleanupPending = "pending"

	// ScaleCleanupUnreadable means the inventory read failed, so what remains
	// is unknown.
	ScaleCleanupUnreadable = "unreadable"
)

// ScaleRunnerIdentity names the load generator a scale scenario ran, from the
// pinned settings the orchestrator resolved — never from the pod.
type ScaleRunnerIdentity struct {
	// Type is the runner's closed-set type, such as "kube-burner".
	Type string `json:"type,omitempty"`
	// Version is the pinned runner version.
	Version string `json:"version,omitempty"`
	// SHA256 is the pinned runner artifact's digest, lowercase hex.
	SHA256 string `json:"sha256,omitempty"`
}

// ScaleWindow is the qualifying measurement window a scenario's observed load
// was sampled in. Both bounds are RFC 3339.
type ScaleWindow struct {
	// Start is when the window opened.
	Start string `json:"start"`
	// End is when it closed.
	End string `json:"end"`
}

// ScaleQuantity is one observed value, sampled at a single instant inside the
// qualifying window. Quantities from different instants are never combined
// into one tuple, so a peak one of them reached alone is never reported as a
// state the cluster was in.
type ScaleQuantity struct {
	// Name is the closed-set quantity name, such as "ready-nodes".
	Name string `json:"name"`
	// Unit is the quantity's unit, such as "nodes" or "pods".
	Unit string `json:"unit,omitempty"`
	// Value is the sampled value.
	Value float64 `json:"value"`
	// ObservedAt is the RFC 3339 instant it was sampled at.
	ObservedAt string `json:"observedAt,omitempty"`
}

// ScaleConditionResult is the evaluation of one declared pass condition.
// Missing data is not zero: an observation that produced no value leaves Met
// false with Detail saying so.
type ScaleConditionResult struct {
	// Observation names the observation the field was read from.
	Observation string `json:"observation"`
	// Field is the observation field compared.
	Field string `json:"field"`
	// Value is the declared comparison, in pkg/constraints syntax.
	Value string `json:"value"`
	// Met reports whether the comparison held.
	Met bool `json:"met"`
	// Detail explains an unmet or unevaluable condition.
	Detail string `json:"detail,omitempty"`
}

// ScaleReplacement is what a run observed of the pods a disruptive action's
// target replaced after it was issued.
//
// Issuing is not disrupting. A restart patch returns when the apiserver
// accepts it, and nothing in that acceptance says the controller rolled a
// pod; without this a scenario could report a restart against a workload
// that replaced nothing and the record could not tell the two apart.
//
// Complete carries the ADR-033 continuity rule into the record. An
// observation that lost watch history, or one whose window was cut short by
// an interrupted run, saw an unknown number of replacements, and a reader
// must not take Count 0 from it as a replacement that did not happen.
type ScaleReplacement struct {
	// Count is how many replacement pods were observed within the
	// scenario's declared observation window. It is a lower bound on the
	// rollout even when Complete: a controller that replaces pods serially,
	// or one that does not act on the disruption at all, is still rolling
	// when the window closes. It is the full observed count, which PodUIDs
	// may only sample, and like the rest of this record it is the pod's
	// account rather than a figure the orchestrator checked.
	Count int `json:"count"`
	// PodUIDs samples the replacement pods, in the order they were first
	// seen, so the count can be checked against the cluster. It is bounded
	// at defaults.ScaleMaxReplacementPodUIDs.
	PodUIDs []string `json:"podUIDs,omitempty"`
	// ObservedAt is the RFC 3339 instant the first replacement was seen;
	// empty when none was.
	ObservedAt string `json:"observedAt,omitempty"`
	// Complete reports that the observation kept continuity for the whole
	// window it watched. It says nothing about whether the rollout finished
	// inside that window; see Count.
	Complete bool `json:"complete"`
	// Detail explains an incomplete observation.
	Detail string `json:"detail,omitempty"`
}

// ScaleActionResult records one declared disruptive action as issued, and
// what the run observed of its effect.
type ScaleActionResult struct {
	// Operation is the closed-set operation name.
	Operation string `json:"operation"`
	// Target is the resolved target the operation was issued against.
	Target string `json:"target,omitempty"`
	// IssuedAt is the RFC 3339 instant it was issued at.
	IssuedAt string `json:"issuedAt,omitempty"`
	// Replacement is what the run observed of the pods the action replaced.
	// Nil means nothing watched for one — the action failed to issue, or its
	// target's pods could not be watched — and is deliberately distinct from
	// a record with Count 0, which is an observation of no replacement.
	Replacement *ScaleReplacement `json:"replacement,omitempty"`
}

// Clone returns a deep copy of a. The replacement pointer and its UID list
// are reallocated, so the copy shares no mutable state with a.
func (a ScaleActionResult) Clone() ScaleActionResult {
	if a.Replacement == nil {
		return a
	}
	replacement := *a.Replacement
	replacement.PodUIDs = append([]string(nil), a.Replacement.PodUIDs...)
	a.Replacement = &replacement
	return a
}

// ScaleResult is the typed outcome of one scale scenario, carried on the
// scenario's TestResult. It follows the RuntimeProvenance precedent: a typed
// field rather than unrestricted Extra, so each part has a declared shape and
// a declared owner.
//
// Ownership is the load-bearing distinction. DefinitionDigest, Runner,
// InterpretationVersion and Execution are ORCHESTRATOR-OWNED: the parser
// strips them from any pod-supplied record, and the orchestrator sets them
// where it runs the scenario, which is not this package. A
// pod that could stamp its own digest or declare its own execution state
// could vouch for a run that never happened, which is exactly what the
// execution classification exists to establish independently. Every other
// field is the pod's own observation, bounded on parse.
type ScaleResult struct {
	// DefinitionDigest binds the result to the scenario definition the
	// orchestrator resolved, "sha256:<lowercase hex>" as
	// v1.ScaleDefinitionDigest returns it. Orchestrator-owned.
	DefinitionDigest string `json:"definitionDigest,omitempty"`

	// Runner identifies the pinned load generator. Orchestrator-owned.
	Runner ScaleRunnerIdentity `json:"runner,omitzero"`

	// InterpretationVersion is the version of the rules by which the
	// conditions were interpreted. Orchestrator-owned.
	InterpretationVersion int `json:"interpretationVersion,omitempty"`

	// Execution is one of the ScaleExecution* states. Orchestrator-owned.
	Execution string `json:"execution,omitempty"`

	// Window is the qualifying measurement window; nil when none qualified.
	Window *ScaleWindow `json:"window,omitempty"`

	// ObservedLoad holds the sampled quantities; absent when not observed.
	ObservedLoad []ScaleQuantity `json:"observedLoad,omitempty"`

	// Conditions holds one entry per declared pass condition.
	Conditions []ScaleConditionResult `json:"conditions,omitempty"`

	// Actions holds one entry per declared disruptive action issued.
	Actions []ScaleActionResult `json:"actions,omitempty"`

	// Cleanup is one of the ScaleCleanup* states.
	Cleanup string `json:"cleanup,omitempty"`

	// Residue samples the objects the run created that still remain. It is
	// bounded at defaults.ScaleMaxResidueEntries.
	Residue []string `json:"residue,omitempty"`
}

// Clone returns a deep copy of s, or nil for a nil receiver. Every slice is
// reallocated and every pointer replaced -- the window, and each action's
// observed replacement -- so the copy shares no mutable state with s.
func (s *ScaleResult) Clone() *ScaleResult {
	if s == nil {
		return nil
	}
	out := *s
	if s.Window != nil {
		w := *s.Window
		out.Window = &w
	}
	out.ObservedLoad = append([]ScaleQuantity(nil), s.ObservedLoad...)
	out.Conditions = append([]ScaleConditionResult(nil), s.Conditions...)
	out.Actions = append([]ScaleActionResult(nil), s.Actions...)
	for i := range out.Actions {
		out.Actions[i] = out.Actions[i].Clone()
	}
	out.Residue = append([]string(nil), s.Residue...)
	return &out
}

// RuntimeProvenance is the bounded, digest-bound evidence carrier for a
// benchmark runtime DERIVED from an artifact the recipe ships (#2297). It binds
// the result to the exact templates compared without shipping them: content
// identities of the normalized shipped and applied worker PodTemplateSpecs,
// the paths at which they differ, and the inventory of shipped paths carried
// into the applied runtime unchanged — an inherited field is equal on both
// sides and therefore invisible to a diff, so the inventory is what proves the
// wiring was measured rather than re-injected.
//
// Paths are template KEYS (dotted, named-list elements addressed as [name]),
// never values: no network name, node name, or env value appears. Names the
// operator authors — list element names, and keys of user-keyed maps such as
// labels, annotations, nodeSelector and resource limits — are collapsed by
// pkg/evidence/redact in minimal evidence unless they are on its exact
// allowlists (the shipped runtime's fabric env names and vendor keys). This
// is an AICR extension alongside the CTRF `extra` object; it is absent for
// every result that did not derive a runtime.
type RuntimeProvenance struct {
	// ShippedDigest is sha256 (lowercase hex) of the normalized worker template
	// read from the deployed artifact.
	ShippedDigest string `json:"shippedDigest"`
	// DerivedDigest is sha256 (lowercase hex) of the normalized worker template
	// as applied for the measurement — scheduling stamped.
	DerivedDigest string `json:"derivedDigest"`
	// OverriddenPaths are the paths at which the applied template differs from
	// the shipped one (benchmark-owned overrides plus stamped scheduling).
	OverriddenPaths []string `json:"overriddenPaths,omitempty"`
	// InheritedPaths are the shipped template's leaf paths carried unchanged.
	InheritedPaths []string `json:"inheritedPaths,omitempty"`
}

// IsFailingStatus reports whether a check or phase status must block progress
// — i.e., fail a readiness gate or trip cross-phase fail-fast.
//
// Both StatusFailed and StatusOther are blocking. StatusOther means the check
// could not be executed to a verdict (crash, OOM, timeout, or a Job that
// reached a terminal Failed state with no inspectable pod). For a gate, an
// inconclusive outcome must fail closed: treating it as non-blocking lets a
// not-yet-ready cluster masquerade as passing. StatusSkipped stays
// non-blocking (a legitimately inapplicable check, e.g. no GPU nodes present).
func IsFailingStatus(status string) bool {
	return status == StatusFailed || status == StatusOther
}

// Report is the top-level CTRF document.
type Report struct {
	// ReportFormat is the document format identifier. Always "CTRF".
	ReportFormat string `json:"reportFormat"`

	// SpecVersion is the CTRF specification version in SemVer format.
	SpecVersion string `json:"specVersion"`

	// Timestamp is the report generation time in RFC 3339 format.
	Timestamp string `json:"timestamp"`

	// GeneratedBy is the tool or system that produced this document.
	GeneratedBy string `json:"generatedBy"`

	// Results contains the test execution results.
	Results Results `json:"results"`
}

// Results holds the tool metadata, summary, test entries, and environment.
type Results struct {
	// Tool identifies the testing tool or framework.
	Tool Tool `json:"tool"`

	// Summary provides aggregated statistics for the test run.
	Summary Summary `json:"summary"`

	// Tests is the list of individual test case results.
	Tests []TestResult `json:"tests"`

	// Environment describes the execution environment.
	Environment *Environment `json:"environment,omitempty"`
}

// Tool identifies the testing tool that produced the results.
type Tool struct {
	// Name is the name of the testing tool.
	Name string `json:"name"`

	// Version is the version of the testing tool.
	Version string `json:"version,omitempty"`
}

// Summary provides aggregated statistics and timing for a test run.
type Summary struct {
	// Tests is the total number of tests executed.
	Tests int `json:"tests"`

	// Passed is the count of tests with status "passed".
	Passed int `json:"passed"`

	// Failed is the count of tests with status "failed".
	Failed int `json:"failed"`

	// Skipped is the count of tests with status "skipped".
	Skipped int `json:"skipped"`

	// Pending is the count of tests with status "pending".
	Pending int `json:"pending"`

	// Other is the count of tests with status "other".
	Other int `json:"other"`

	// Start is the run start time in milliseconds since Unix epoch.
	Start int64 `json:"start"`

	// Stop is the run end time in milliseconds since Unix epoch.
	Stop int64 `json:"stop"`
}

// TestResult represents an individual test case result. Message and Stdout
// are free-form text that minimal evidence redaction strips, while Extra is
// the low-cardinality outcome data it keeps.
type TestResult struct {
	// Name is the name or title of the test case.
	Name string `json:"name"`

	// Status is the final outcome of the test case.
	// One of: "passed", "failed", "skipped", "pending", "other".
	Status string `json:"status"`

	// Duration is the test execution time in milliseconds.
	Duration int `json:"duration"`

	// Suite is the suite hierarchy from top-level to immediate parent.
	Suite []string `json:"suite,omitempty"`

	// Message is the error or failure message (e.g., from termination log).
	Message string `json:"message,omitempty"`

	// Stdout contains standard output lines from test execution.
	Stdout []string `json:"stdout,omitempty"`

	// Extra holds low-cardinality outcome data, mirroring the CTRF spec's
	// extra object. Each value must be one of:
	//   - a count ("2")
	//   - a number rounded to one decimal place ("305.4", "+1.8")
	//   - "true" or "false"
	//   - a "v"-prefixed numeric version ("v25.3.0", "v25.3.0-rc.1")
	//   - a closed-set code ("no-gpu-nodes")
	//
	// Never node names, IPs, hostnames, digests of cluster-specific content,
	// or other operator-identifying text. Keys are the validators.ExtraKey*
	// constants.
	Extra map[string]string `json:"extra,omitempty"`

	// RuntimeProvenance binds a derived-runtime measurement to the templates it
	// compared (see RuntimeProvenance). It survives minimal redaction after the
	// shape and key-collapsing rules in pkg/evidence/redact; nil otherwise.
	RuntimeProvenance *RuntimeProvenance `json:"runtimeProvenance,omitempty"`

	// Images lists the validator container's image, then each image the
	// check reports with validators.EmitImage (see PodImage). Other pods a
	// check launches are not listed. It is empty for a test that never had
	// a validator Job, such as a check skipped before its Job was created or
	// one whose Job failed to deploy. A record with no digest can name the
	// planned image of a pod that never started or could not be read.
	Images []PodImage `json:"images,omitempty"`

	// Scale is the typed outcome of a scale scenario (see ScaleResult); nil
	// for every result that is not one.
	Scale *ScaleResult `json:"scale,omitempty"`
}

// Environment describes the execution environment and build context.
type Environment struct {
	// AppName is the name of the application under test.
	AppName string `json:"appName,omitempty"`

	// AppVersion is the version of the application under test.
	AppVersion string `json:"appVersion,omitempty"`

	// TestEnvironment is the logical test environment (e.g., "eks-h100-training").
	TestEnvironment string `json:"testEnvironment,omitempty"`

	// Extra holds AICR's additions to the environment, mirroring the CTRF
	// spec's extra object.
	Extra *EnvironmentExtra `json:"extra,omitempty"`
}

// EnvironmentExtra is AICR's extension of the CTRF environment.
type EnvironmentExtra struct {
	// Catalog identifies the recipe catalog the caller selected: the catalog
	// the validator catalog was loaded from, and the one the caller derives
	// check inputs from. A check that reads the catalog built into its image
	// does not use it. With an artifact inventory it is the catalog before
	// bindings are applied, as in a recipe's metadata.catalog. Nil when that
	// catalog records no identity.
	Catalog *CatalogIdentity `json:"catalog,omitempty"`

	// Artifacts identifies the artifact inventory and bindings composed over
	// Catalog, as in a recipe's metadata.artifacts. Nil when no artifact
	// inventory is active.
	Artifacts *ArtifactComposition `json:"artifacts,omitempty"`

	// Outcome is the run's classified outcome (ADR-034), computed by
	// pkg/validator/outcome. Nil in a report nothing classified.
	Outcome *Outcome `json:"outcome,omitempty"`
}

// WithOutcome returns a copy of r whose results.environment.extra.outcome is
// o. r, its Environment and its Extra are not modified. A nil r returns nil.
func WithOutcome(r *Report, o *Outcome) *Report {
	if r == nil {
		return nil
	}
	report := *r
	var env Environment
	if report.Results.Environment != nil {
		env = *report.Results.Environment
	}
	var extra EnvironmentExtra
	if env.Extra != nil {
		extra = *env.Extra
	}
	extra.Outcome = o
	env.Extra = &extra
	report.Results.Environment = &env
	return &report
}

// Outcome is a run's classified outcome: a result word for every declared
// check, a state for every requested phase, and the run's verdict, under the
// classifier rules of ResultVocabulary.
type Outcome struct {
	ResultVocabulary int            `json:"resultVocabulary"`
	Verdict          string         `json:"verdict"`
	Phases           []PhaseOutcome `json:"phases"`
}

// PhaseOutcome is one requested phase's state and its checks' result words,
// declared checks first in declared order, then unexpected results in report
// order. Interrupted is set when the phase's report carries the orchestrator's
// synthetic interrupted entry (outcome.InterruptedTestName).
type PhaseOutcome struct {
	Phase       string         `json:"phase"`
	State       string         `json:"state"`
	Interrupted bool           `json:"interrupted,omitempty"`
	Checks      []CheckOutcome `json:"checks"`
}

// CheckOutcome is one check's result word and the reason code that decided
// it, if any.
type CheckOutcome struct {
	Name   string `json:"name"`
	Result string `json:"result"`
	Reason string `json:"reason,omitempty"`
}

// ArtifactComposition mirrors the inventoryDigest and bindingsDigest of
// artifact.Provenance, the value a recipe records as metadata.artifacts.
type ArtifactComposition struct {
	// InventoryDigest is "sha256:" followed by the hex digest of the
	// inventory file's bytes.
	InventoryDigest string `json:"inventoryDigest"`

	// BindingsDigest is "sha256:" followed by the hex digest of the
	// canonical bindings.
	BindingsDigest string `json:"bindingsDigest"`
}

// CatalogIdentity mirrors recipe.CatalogIdentity, the value a recipe records
// as metadata.catalog.
type CatalogIdentity struct {
	// Mode is "embedded", "layered" or "standalone".
	Mode string `json:"mode"`

	// Digest is "sha256:" followed by the hex digest of the catalog's files.
	Digest string `json:"digest"`
}
