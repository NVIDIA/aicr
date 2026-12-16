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
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"

	"aicr.run/pkg/constraints/expr"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/serializer"
)

// ScaleEntry defines one scale scenario in the validator catalog (ADR-033).
// Every field is a closed, typed vocabulary: a prerequisite, observation,
// condition, measurement or disruptive operation AICR has no code for is
// rejected at decode time rather than carried to a runner that would ignore
// it. Runner.Config and Workload.Config stay free-form because they are the
// runner's and the workload's own surface, and Load because how a runner
// applies load is runner-specific (ADR-033, "The scale check"). All three are
// still covered byte-for-byte by the definition digest (see scale_digest.go).
type ScaleEntry struct {
	// Name is the unique identifier a recipe lists in validation.scale.checks.
	Name string `json:"name" yaml:"name"`

	// Description is a human-readable description of the scenario.
	Description string `json:"description,omitempty" yaml:"description,omitempty"`

	// Timeout is the scenario's own deadline. It must be set.
	Timeout time.Duration `json:"timeout" yaml:"timeout"`

	// Runner selects the load runner and carries its configuration.
	Runner ScaleRunner `json:"runner" yaml:"runner"`

	// Workload names the recipe components the scenario depends on.
	Workload ScaleWorkload `json:"workload,omitempty" yaml:"workload,omitempty"`

	// DisruptiveActions declares every disruptive action the scenario takes.
	// The key is required: an empty list ([]) declares none, and an absent key
	// (nil) is rejected so a scenario cannot be silently undeclared.
	DisruptiveActions []DisruptiveAction `json:"disruptiveActions" yaml:"disruptiveActions"`

	// ObservationWindow is how long the run keeps watching after it has
	// issued its disruptive actions, before it reads the observations the
	// pass conditions are evaluated against.
	//
	// A disruptive action returns as soon as the apiserver accepts it. The
	// effect it exists to cause — a pod going away, a controller replacing
	// it, the replacement becoming Ready — happens afterwards, so a run that
	// read its observations immediately would evaluate a window that ends
	// before the first thing it meant to measure, and report a pass for a
	// cluster that demonstrated nothing. A scenario that declares actions
	// must therefore declare how long to watch for their effect.
	//
	// Required when DisruptiveActions is non-empty, rejected otherwise:
	// without actions there is nothing whose effect would arrive late, and a
	// window would only lengthen the run.
	ObservationWindow time.Duration `json:"observationWindow,omitempty" yaml:"observationWindow,omitempty"`

	// Prerequisites lists the conditions that must hold before the load starts.
	Prerequisites []ScalePrerequisite `json:"prerequisites,omitempty" yaml:"prerequisites,omitempty"`

	// Load describes how load is applied. Its shape belongs to the runner.
	Load map[string]any `json:"load,omitempty" yaml:"load,omitempty"`

	// Measurements lists the measured quantities, their units and who reports
	// them.
	Measurements []ScaleMeasurement `json:"measurements,omitempty" yaml:"measurements,omitempty"`

	// Observations lists the observations the run must record. PassConditions
	// reference them by Name.
	Observations []ScaleObservation `json:"observations,omitempty" yaml:"observations,omitempty"`

	// PassConditions lists the conditions that make the scenario pass. Every
	// condition reads a field of a declared observation.
	PassConditions []ScaleCondition `json:"passConditions,omitempty" yaml:"passConditions,omitempty"`
}

// ScaleRunner selects the runner of a scale scenario. The runner type is not a
// closed set in this package: which runners a build can actually execute is a
// property of the binary, answered by ScaleRunnerFor, so a catalog that parses
// here can still be rejected by a build that ships no such runner.
type ScaleRunner struct {
	// Type names the runner, for example "kube-burner".
	Type string `json:"type" yaml:"type"`

	// Config is runner-specific configuration, given inline.
	Config map[string]any `json:"config,omitempty" yaml:"config,omitempty"`

	// ConfigRef is a path to runner configuration inside the data directory
	// (`--data`), relative and without parent-directory segments. It is an
	// alternative to Config, never a companion: a scenario that set both would
	// leave which one the runner used unstated. The digest binds the content
	// actually read, so editing the file changes the scenario's identity
	// without touching the catalog; it binds this path too, because the path
	// is a field of the entry (ADR-033, "Scale evidence and signing").
	ConfigRef string `json:"configRef,omitempty" yaml:"configRef,omitempty"`
}

// ScaleWorkload describes the workload of a scale scenario.
type ScaleWorkload struct {
	// Components names the recipe componentRefs the scenario depends on. Each
	// must be present and enabled in the recipe.
	Components []string `json:"components,omitempty" yaml:"components,omitempty"`

	// Config is workload-specific configuration.
	Config map[string]any `json:"config,omitempty" yaml:"config,omitempty"`
}

// ScalePrerequisiteKind is what a scenario requires before its load starts.
type ScalePrerequisiteKind string

// The prerequisite kinds a scale scenario may declare. A kind outside this set
// is rejected: a prerequisite nothing evaluates is indistinguishable from one
// that always holds, and the difference decides whether a result means
// anything.
const (
	// ScalePrerequisiteComponentReady requires the named recipe component's
	// workload to be present and ready.
	ScalePrerequisiteComponentReady ScalePrerequisiteKind = "componentReady"

	// ScalePrerequisiteAPIGroupServed requires the API server to serve the
	// named API group.
	ScalePrerequisiteAPIGroupServed ScalePrerequisiteKind = "apiGroupServed"

	// ScalePrerequisiteSnapshot requires a cluster snapshot to be captured and
	// transported to the scenario. No release satisfies it yet: capture at
	// scale is blocked on https://github.com/NVIDIA/aicr/issues/3253, so the
	// scale preflight rejects a scenario that declares it. The kind exists so
	// such a scenario is refused by name rather than silently running without
	// the snapshot it asked for.
	ScalePrerequisiteSnapshot ScalePrerequisiteKind = "snapshot"
)

// ScalePrerequisite is one condition that must hold before a scenario's load
// starts.
type ScalePrerequisite struct {
	// Kind selects what is required.
	Kind ScalePrerequisiteKind `json:"kind" yaml:"kind"`

	// ComponentRef names the recipe component, for kind componentReady.
	ComponentRef string `json:"componentRef,omitempty" yaml:"componentRef,omitempty"`

	// APIGroup names the API group, for kind apiGroupServed. The core group
	// is written as the empty string, so the key is required for that kind
	// only in the sense that the kind rejects a ComponentRef.
	APIGroup string `json:"apiGroup,omitempty" yaml:"apiGroup,omitempty"`
}

// ScaleObservationKind is what a scenario observes while its load runs.
type ScaleObservationKind string

// The observation kinds a scale scenario may declare. Each needs a check that
// knows how to make it (ADR-033), so the set grows only with Go code.
const (
	// ScaleObservationPodLifecycle watches a component's pods for Ready
	// transitions, restarts, OOM kills and replacements, and tracks whether
	// the watch history stayed continuous.
	ScaleObservationPodLifecycle ScaleObservationKind = "podLifecycle"

	// ScaleObservationReadyTransition records the time from load start to a
	// component's Ready transition.
	ScaleObservationReadyTransition ScaleObservationKind = "readyTransition"

	// ScaleObservationRunnerMeasurement reads a quantity the load runner
	// reports itself, named by Measurement. Which names are meaningful is the
	// runner's own vocabulary, which is why the kind is not spelled after any
	// one runner.
	ScaleObservationRunnerMeasurement ScaleObservationKind = "runnerMeasurement"
)

// ScaleObservation is one observation a scenario records while its load runs.
type ScaleObservation struct {
	// Name identifies the observation within the scenario. PassConditions
	// reference it.
	Name string `json:"name" yaml:"name"`

	// Kind selects what is observed.
	Kind ScaleObservationKind `json:"kind" yaml:"kind"`

	// ComponentRef names the recipe component observed, for the kinds that
	// observe a component's pods.
	ComponentRef string `json:"componentRef,omitempty" yaml:"componentRef,omitempty"`

	// PodSelector narrows the observed pods within the component's namespace.
	PodSelector map[string]string `json:"podSelector,omitempty" yaml:"podSelector,omitempty"`

	// Measurement names the runner-reported quantity, for kind
	// runnerMeasurement.
	Measurement string `json:"measurement,omitempty" yaml:"measurement,omitempty"`
}

// ScaleCondition is one condition that must hold for a scenario to pass.
// Missing data never satisfies one: an observation that recorded nothing is
// not an observation of zero (ADR-033).
type ScaleCondition struct {
	// Observation names a declared ScaleObservation.
	Observation string `json:"observation" yaml:"observation"`

	// Field names the field of that observation the condition reads.
	Field string `json:"field" yaml:"field"`

	// Value is a pkg/constraints comparison expression, for example ">= 1" or
	// "== 0".
	Value string `json:"value" yaml:"value"`
}

// ScaleMeasurementSource says who reports a measured quantity.
type ScaleMeasurementSource string

// The sources a measurement may come from. A configured target that nothing
// reported is not a measured count (ADR-033), so the source is recorded with
// the quantity rather than inferred from it.
const (
	// ScaleMeasurementFromObservation is reported by one of the scenario's
	// own observations.
	ScaleMeasurementFromObservation ScaleMeasurementSource = "observation"

	// ScaleMeasurementFromRunner is reported by the load runner.
	ScaleMeasurementFromRunner ScaleMeasurementSource = "runner"
)

// ScaleMeasurement is a measured quantity of a scale scenario.
type ScaleMeasurement struct {
	Name   string                 `json:"name" yaml:"name"`
	Unit   string                 `json:"unit" yaml:"unit"`
	Source ScaleMeasurementSource `json:"source" yaml:"source"`
}

// ScaleOperation is what a disruptive action does.
type ScaleOperation string

// ScaleOperationRestart rolls a workload's pods, the one disruptive operation
// AICR executes. It is AICR's own check that performs it, never the load
// runner.
const ScaleOperationRestart ScaleOperation = "restart"

// ScaleTargetKind is the workload kind a disruptive action targets.
type ScaleTargetKind string

// The workload kinds a disruptive action may target: the three that own pods
// and accept a rollout restart.
const (
	ScaleTargetDeployment  ScaleTargetKind = "Deployment"
	ScaleTargetStatefulSet ScaleTargetKind = "StatefulSet"
	ScaleTargetDaemonSet   ScaleTargetKind = "DaemonSet"
)

// DisruptiveAction is one operation a scale scenario performs on a target.
type DisruptiveAction struct {
	// Operation is what the action does. Only ScaleOperationRestart is
	// executable in this release.
	Operation ScaleOperation `json:"operation" yaml:"operation"`

	// Target is what the action does it to, in the grammar
	// "component:<componentRef>/<Kind>/<name>" (see ParseScaleTarget). The
	// namespace is not written here: it is resolved from the recipe's
	// componentRefs, so a scenario cannot name a namespace the recipe does
	// not deploy into.
	Target string `json:"target" yaml:"target"`
}

// ScaleTarget is a parsed DisruptiveAction target. Namespace is deliberately
// absent: parsing is offline and recipe-free, and the namespace comes from the
// recipe (see ResolvedScaleTarget).
type ScaleTarget struct {
	ComponentRef string
	Kind         ScaleTargetKind
	Name         string
}

// scaleTargetPrefix is the only target domain this release understands.
// Spelling it out leaves room for other domains (a node, say) to be added as
// their own prefix, each with its own resolution rules.
const scaleTargetPrefix = "component:"

// scaleNamePattern matches a Kubernetes object name and a recipe
// componentRef: a lowercase RFC 1123 subdomain, written as the API server
// defines it — dot-separated labels, each starting and ending alphanumeric
// and at most 63 characters. Both are compared literally against recipe and
// cluster data, so anything else could never resolve. scaleName adds the
// whole-name length bound the pattern cannot express.
var scaleNamePattern = regexp.MustCompile(
	`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?(\.[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?)*$`)

// scaleName reports whether name is usable as a componentRef or object name:
// the pattern above, within the length the API server accepts. Rejecting an
// over-long name offline keeps it from failing at the first cluster call,
// after the preflight has already announced the scenario.
func scaleName(name string) bool {
	return len(name) <= defaults.ScaleMaxNameLength && scaleNamePattern.MatchString(name)
}

// scaleTargetKinds is the closed set of targetable workload kinds.
var scaleTargetKinds = map[ScaleTargetKind]bool{
	ScaleTargetDeployment:  true,
	ScaleTargetStatefulSet: true,
	ScaleTargetDaemonSet:   true,
}

// scaleOperations is the closed set of executable disruptive operations.
var scaleOperations = map[ScaleOperation]bool{ScaleOperationRestart: true}

// ScaleTargetKinds returns the targetable workload kinds, sorted, for error
// messages and documentation.
func ScaleTargetKinds() []string {
	return []string{string(ScaleTargetDaemonSet), string(ScaleTargetDeployment), string(ScaleTargetStatefulSet)}
}

// ScaleOperations returns the executable disruptive operations, sorted.
func ScaleOperations() []string {
	return []string{string(ScaleOperationRestart)}
}

// ParseScaleTarget parses a DisruptiveAction target written as
// "component:<componentRef>/<Kind>/<name>". It needs no recipe and no cluster:
// it decides only that the target names one workload unambiguously. Resolving
// the component to a namespace is the preflight's job.
func ParseScaleTarget(target string) (ScaleTarget, error) {
	rest, ok := strings.CutPrefix(target, scaleTargetPrefix)
	if !ok {
		return ScaleTarget{}, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"target %q must start with %q", target, scaleTargetPrefix))
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 3 {
		return ScaleTarget{}, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"target %q must be %s<componentRef>/<Kind>/<name>", target, scaleTargetPrefix))
	}
	t := ScaleTarget{ComponentRef: parts[0], Kind: ScaleTargetKind(parts[1]), Name: parts[2]}
	if !scaleName(t.ComponentRef) {
		return ScaleTarget{}, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"target %q: componentRef %q is not a lowercase RFC 1123 subdomain", target, t.ComponentRef))
	}
	if !scaleTargetKinds[t.Kind] {
		return ScaleTarget{}, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"target %q: kind %q must be one of: %s", target, t.Kind, strings.Join(ScaleTargetKinds(), ", ")))
	}
	if !scaleName(t.Name) {
		return ScaleTarget{}, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"target %q: name %q is not a lowercase RFC 1123 subdomain", target, t.Name))
	}
	return t, nil
}

// Validate reports every structural defect of e: a missing name, deadline or
// runner type, a missing disruption declaration, an action with an unknown
// operation or an unparseable target, a prerequisite, observation, condition
// or measurement outside the closed vocabulary, a condition that references no
// declared observation, a runner configuration given twice or by an escaping
// path, or a blank or repeated component name. It needs no recipe and no
// catalog, so the catalog loader and the validator preflight apply exactly the
// same rules.
func (e ScaleEntry) Validate() error {
	var problems []string
	switch {
	case strings.TrimSpace(e.Name) == "":
		problems = append(problems, "name is required")
	case strings.TrimSpace(e.Name) != e.Name:
		// A recipe's validation.scale.checks must be trimmed, so a padded
		// name could never be selected.
		problems = append(problems, "name must not have surrounding whitespace")
	}
	if e.Timeout <= 0 {
		problems = append(problems, "timeout is required and must be positive")
	}
	problems = append(problems, e.windowProblems()...)
	problems = append(problems, e.runnerProblems()...)
	problems = append(problems, e.actionProblems()...)
	problems = append(problems, e.prerequisiteProblems()...)
	observations := e.observationKinds()
	problems = append(problems, e.observationProblems()...)
	problems = append(problems, e.conditionProblems(observations)...)
	problems = append(problems, e.measurementProblems()...)
	problems = append(problems, e.componentProblems()...)

	if len(problems) == 0 {
		return nil
	}
	return errors.New(errors.ErrCodeInvalidRequest,
		fmt.Sprintf("scale entry %q: %s", e.Name, strings.Join(problems, "; ")))
}

// windowProblems checks the observation window against the actions it exists
// for. The window is what makes a disruption measurable, so a scenario that
// disrupts without one is not under-specified but wrong: it would report a
// verdict about an effect it could not have seen.
func (e ScaleEntry) windowProblems() []string {
	var problems []string
	switch {
	case len(e.DisruptiveActions) == 0 && e.ObservationWindow != 0:
		problems = append(problems,
			"observationWindow is set but the scenario declares no disruptive action to observe the effect of")
	case len(e.DisruptiveActions) > 0 && e.ObservationWindow <= 0:
		problems = append(problems,
			"observationWindow is required and must be positive when the scenario declares a disruptive action")
	case e.ObservationWindow >= e.Timeout:
		// Equal is rejected, not only longer. The window starts once the
		// load is in and the actions are issued, so a window given the
		// whole timeout cannot run its course however fast the cluster is.
		// Nothing here can know how long the load will take, so this rules
		// out the one case that is impossible by arithmetic rather than
		// promising the rest will fit.
		problems = append(problems, fmt.Sprintf(
			"observationWindow %s leaves nothing of the scenario's own timeout %s to reach it in",
			e.ObservationWindow, e.Timeout))
	}
	return problems
}

func (e ScaleEntry) runnerProblems() []string {
	var problems []string
	if strings.TrimSpace(e.Runner.Type) == "" {
		problems = append(problems, "runner.type is required")
	}
	if e.Runner.ConfigRef == "" {
		return problems
	}
	if len(e.Runner.Config) > 0 {
		problems = append(problems, "runner.config and runner.configRef are mutually exclusive")
	}
	ref := e.Runner.ConfigRef
	if strings.TrimSpace(ref) != ref {
		// Same rule as Name: one spelling only. A padded path reads as the
		// unpadded one and resolves as neither.
		problems = append(problems, "runner.configRef must not have surrounding whitespace")
		return problems
	}
	// filepath.IsLocal rejects absolute paths, parent-directory escapes and
	// (on Windows) reserved names; requiring the cleaned form in addition
	// keeps one path spelling per file, so the digest cannot differ between
	// two scenarios that read the same bytes.
	if !filepath.IsLocal(ref) || filepath.Clean(ref) != ref {
		problems = append(problems, fmt.Sprintf(
			"runner.configRef %q must be a clean relative path inside the data directory", ref))
	}
	return problems
}

func (e ScaleEntry) actionProblems() []string {
	var problems []string
	if e.DisruptiveActions == nil {
		problems = append(problems, "disruptiveActions is required (use [] for none)")
	}
	if len(e.DisruptiveActions) > defaults.ScaleMaxDisruptiveActions {
		problems = append(problems, fmt.Sprintf(
			"disruptiveActions declares %d actions, above the limit of %d",
			len(e.DisruptiveActions), defaults.ScaleMaxDisruptiveActions))
	}
	// A repeated action is rejected rather than performed twice: repetition
	// is not how a scenario asks for N disruptions, and two identical entries
	// are far more often a copy-paste defect than an intent.
	seenAction := make(map[string]int, len(e.DisruptiveActions))
	for i, a := range e.DisruptiveActions {
		_, targetErr := ParseScaleTarget(a.Target)
		wellFormed := scaleOperations[a.Operation] && strings.TrimSpace(a.Target) != "" && targetErr == nil
		key := string(a.Operation) + "\x00" + a.Target
		if first, dup := seenAction[key]; dup && wellFormed {
			problems = append(problems, fmt.Sprintf(
				"disruptiveActions[%d] repeats disruptiveActions[%d]: %s on %q", i, first, a.Operation, a.Target))
		} else if wellFormed {
			// A malformed action is already reported for what it is; calling
			// two of them repeats of each other says nothing further.
			seenAction[key] = i
		}
		switch {
		case strings.TrimSpace(string(a.Operation)) == "":
			problems = append(problems, fmt.Sprintf("disruptiveActions[%d]: operation is required", i))
		case !scaleOperations[a.Operation]:
			problems = append(problems, fmt.Sprintf(
				"disruptiveActions[%d]: operation %q must be one of: %s",
				i, a.Operation, strings.Join(ScaleOperations(), ", ")))
		}
		if strings.TrimSpace(a.Target) == "" {
			problems = append(problems, fmt.Sprintf("disruptiveActions[%d]: target is required", i))
			continue
		}
		if targetErr != nil {
			problems = append(problems, fmt.Sprintf("disruptiveActions[%d]: %s", i, targetErr.Error()))
		}
	}
	return problems
}

func (e ScaleEntry) prerequisiteProblems() []string {
	var problems []string
	for i, p := range e.Prerequisites {
		switch p.Kind {
		case ScalePrerequisiteComponentReady:
			if !scaleName(p.ComponentRef) {
				problems = append(problems, fmt.Sprintf(
					"prerequisites[%d]: kind %s requires a componentRef that is a lowercase RFC 1123 subdomain", i, p.Kind))
			}
			if p.APIGroup != "" {
				problems = append(problems, fmt.Sprintf("prerequisites[%d]: kind %s does not take an apiGroup", i, p.Kind))
			}
		case ScalePrerequisiteAPIGroupServed:
			if p.ComponentRef != "" {
				problems = append(problems, fmt.Sprintf("prerequisites[%d]: kind %s does not take a componentRef", i, p.Kind))
			}
			// Nothing resolves an API group offline, and a prerequisite a
			// cluster does not meet makes the scenario skipped rather than
			// failed, so a misspelled group would read as a cluster that
			// lacks it instead of as the typo it is. Empty stays legal: it
			// names the core group.
			if p.APIGroup != "" && !scaleName(p.APIGroup) {
				problems = append(problems, fmt.Sprintf(
					"prerequisites[%d]: kind %s requires an apiGroup that is a lowercase RFC 1123 subdomain", i, p.Kind))
			}
		case ScalePrerequisiteSnapshot:
			if p.ComponentRef != "" || p.APIGroup != "" {
				problems = append(problems, fmt.Sprintf(
					"prerequisites[%d]: kind %s takes neither a componentRef nor an apiGroup", i, p.Kind))
			}
		default:
			problems = append(problems, fmt.Sprintf(
				"prerequisites[%d]: kind %q must be one of: %s",
				i, p.Kind, strings.Join(ScalePrerequisiteKinds(), ", ")))
		}
	}
	return problems
}

// observationKinds maps each declared observation name to its kind,
// including observations whose declaration is otherwise defective, so a
// condition is reported against the observation it actually names rather
// than twice.
func (e ScaleEntry) observationKinds() map[string]ScaleObservationKind {
	kinds := make(map[string]ScaleObservationKind, len(e.Observations))
	for _, o := range e.Observations {
		if o.Name != "" {
			kinds[o.Name] = o.Kind
		}
	}
	return kinds
}

// scaleConditionFields is the field each observation kind reports, and so the
// closed set a pass condition may read from it. A field outside the set can
// never carry data, and ADR-033 holds that missing data never satisfies a
// condition: without this check a typo makes a scenario silently unpassable
// rather than rejected.
//
// PROVISIONAL: the field names are the ones the runner is specified to report
// and have no in-tree producer yet. The runner PR owns reconciling the two,
// and either side moving is a catalog-visible change.
var scaleConditionFields = map[ScaleObservationKind]map[string]bool{
	ScaleObservationPodLifecycle:      {"restarts": true, "oomKills": true, "evictions": true, "failures": true},
	ScaleObservationReadyTransition:   {"readySeconds": true, "unreadySeconds": true, "transitions": true},
	ScaleObservationRunnerMeasurement: {"value": true},
}

// scaleConditionFieldsFor returns the fields a condition may read from an
// observation of the given kind, sorted, for error messages.
func scaleConditionFieldsFor(kind ScaleObservationKind) []string {
	fields := make([]string, 0, len(scaleConditionFields[kind]))
	for f := range scaleConditionFields[kind] {
		fields = append(fields, f)
	}
	sort.Strings(fields)
	return fields
}

func (e ScaleEntry) observationProblems() []string {
	var problems []string
	seen := make(map[string]bool, len(e.Observations))
	for i, o := range e.Observations {
		switch {
		case strings.TrimSpace(o.Name) == "":
			problems = append(problems, fmt.Sprintf("observations[%d]: name is required", i))
		case seen[o.Name]:
			problems = append(problems, fmt.Sprintf("observations[%d]: duplicate name %q", i, o.Name))
		}
		seen[o.Name] = true

		switch o.Kind {
		case ScaleObservationPodLifecycle, ScaleObservationReadyTransition:
			if !scaleName(o.ComponentRef) {
				problems = append(problems, fmt.Sprintf(
					"observations[%d]: kind %s requires a componentRef that is a lowercase RFC 1123 subdomain", i, o.Kind))
			}
			if o.Measurement != "" {
				problems = append(problems, fmt.Sprintf("observations[%d]: kind %s does not take a measurement", i, o.Kind))
			}
		case ScaleObservationRunnerMeasurement:
			if strings.TrimSpace(o.Measurement) == "" {
				problems = append(problems, fmt.Sprintf("observations[%d]: kind %s requires a measurement", i, o.Kind))
			}
			if o.ComponentRef != "" || len(o.PodSelector) > 0 {
				problems = append(problems, fmt.Sprintf(
					"observations[%d]: kind %s takes neither a componentRef nor a podSelector", i, o.Kind))
			}
		default:
			problems = append(problems, fmt.Sprintf(
				"observations[%d]: kind %q must be one of: %s",
				i, o.Kind, strings.Join(ScaleObservationKinds(), ", ")))
		}
		for _, k := range slices.Sorted(maps.Keys(o.PodSelector)) {
			// An empty value is legal to Kubernetes but never intended here,
			// and it is the shape a half-written selector takes; keep
			// rejecting it before the syntax checks below.
			if strings.TrimSpace(k) == "" || strings.TrimSpace(o.PodSelector[k]) == "" {
				problems = append(problems, fmt.Sprintf(
					"observations[%d]: podSelector has a blank key or value", i))
				continue
			}
			// The selector is handed to a List call; an illegal key or value
			// is rejected by the API server at run time, after prerequisites
			// and possibly after the disruption has already happened.
			if errs := validation.IsQualifiedName(k); len(errs) > 0 {
				problems = append(problems, fmt.Sprintf(
					"observations[%d]: podSelector key %q is not a valid label key: %s", i, k, strings.Join(errs, "; ")))
			}
			if errs := validation.IsValidLabelValue(o.PodSelector[k]); len(errs) > 0 {
				problems = append(problems, fmt.Sprintf(
					"observations[%d]: podSelector value for %q is not a valid label value: %s",
					i, k, strings.Join(errs, "; ")))
			}
		}
	}
	return problems
}

func (e ScaleEntry) conditionProblems(observations map[string]ScaleObservationKind) []string {
	var problems []string
	for i, c := range e.PassConditions {
		kind, declared := observations[c.Observation]
		switch {
		case strings.TrimSpace(c.Observation) == "":
			problems = append(problems, fmt.Sprintf("passConditions[%d]: observation is required", i))
		case !declared:
			problems = append(problems, fmt.Sprintf(
				"passConditions[%d]: observation %q is not declared in observations", i, c.Observation))
		}
		switch {
		case strings.TrimSpace(c.Field) == "":
			problems = append(problems, fmt.Sprintf("passConditions[%d]: field is required", i))
		case declared && scaleConditionFields[kind] != nil && !scaleConditionFields[kind][c.Field]:
			// Only checked once the observation resolves to a known kind: an
			// undeclared observation or an unknown kind is already reported,
			// and guessing a vocabulary for it would report it twice.
			problems = append(problems, fmt.Sprintf(
				"passConditions[%d]: field %q is not reported by observation %q of kind %s (one of: %s)",
				i, c.Field, c.Observation, kind, strings.Join(scaleConditionFieldsFor(kind), ", ")))
		}
		if strings.TrimSpace(c.Value) == "" {
			problems = append(problems, fmt.Sprintf("passConditions[%d]: value is required", i))
			continue
		}
		if _, err := expr.ParseConstraintExpression(c.Value); err != nil {
			problems = append(problems, fmt.Sprintf("passConditions[%d]: value %q: %v", i, c.Value, err))
		}
	}
	return problems
}

func (e ScaleEntry) measurementProblems() []string {
	var problems []string
	seen := make(map[string]bool, len(e.Measurements))
	for i, m := range e.Measurements {
		switch {
		case strings.TrimSpace(m.Name) == "":
			problems = append(problems, fmt.Sprintf("measurements[%d]: name is required", i))
		case seen[m.Name]:
			problems = append(problems, fmt.Sprintf("measurements[%d]: duplicate name %q", i, m.Name))
		}
		seen[m.Name] = true
		if strings.TrimSpace(m.Unit) == "" {
			problems = append(problems, fmt.Sprintf("measurements[%d]: unit is required", i))
		}
		if m.Source != ScaleMeasurementFromObservation && m.Source != ScaleMeasurementFromRunner {
			problems = append(problems, fmt.Sprintf(
				"measurements[%d]: source %q must be one of: %s",
				i, m.Source, strings.Join(ScaleMeasurementSources(), ", ")))
		}
	}
	return problems
}

func (e ScaleEntry) componentProblems() []string {
	var problems []string
	seen := make(map[string]bool, len(e.Workload.Components))
	for i, c := range e.Workload.Components {
		switch {
		case strings.TrimSpace(c) == "":
			problems = append(problems, fmt.Sprintf("workload.components[%d] must be non-empty", i))
		case !scaleName(c):
			problems = append(problems, fmt.Sprintf(
				"workload.components[%d] %q must be a lowercase RFC 1123 subdomain", i, c))
		case seen[c]:
			problems = append(problems, fmt.Sprintf("workload.components lists %q more than once", c))
		}
		seen[c] = true
	}
	return problems
}

// ScalePrerequisiteKinds returns the declarable prerequisite kinds, sorted.
func ScalePrerequisiteKinds() []string {
	return []string{
		string(ScalePrerequisiteAPIGroupServed),
		string(ScalePrerequisiteComponentReady),
		string(ScalePrerequisiteSnapshot),
	}
}

// ScaleObservationKinds returns the declarable observation kinds, sorted.
func ScaleObservationKinds() []string {
	return []string{
		string(ScaleObservationPodLifecycle),
		string(ScaleObservationReadyTransition),
		string(ScaleObservationRunnerMeasurement),
	}
}

// ScaleMeasurementSources returns the declarable measurement sources, sorted.
func ScaleMeasurementSources() []string {
	return []string{string(ScaleMeasurementFromObservation), string(ScaleMeasurementFromRunner)}
}

// ScaleChecks returns the scale entries a recipe selects, in the order the
// recipe lists them. Names that match no entry are skipped; surface them with
// UnmatchedScaleChecks.
func (c *ValidatorCatalog) ScaleChecks(validationInput *ValidationInput) []ScaleEntry {
	if c == nil {
		return nil
	}
	byName := make(map[string]ScaleEntry, len(c.Scale))
	for _, e := range c.Scale {
		byName[e.Name] = e
	}
	var selected []ScaleEntry
	seen := make(map[string]bool)
	for _, name := range checksForPhase(PhaseScale, validationInput) {
		if e, ok := byName[name]; ok && !seen[name] {
			seen[name] = true
			selected = append(selected, e.clone())
		}
	}
	return selected
}

// clone returns a copy that shares no mutable state with the loaded catalog.
// A selected entry is handed to the preflight and, in time, to a runner; a
// caller that wrote into one of the free-form maps would otherwise change
// what a later ScaleChecks returns, and with it the definition digest.
func (e ScaleEntry) clone() ScaleEntry {
	out := e
	out.Load = cloneFreeForm(e.Load)
	out.Runner.Config = cloneFreeForm(e.Runner.Config)
	out.Workload.Config = cloneFreeForm(e.Workload.Config)
	out.Workload.Components = slices.Clone(e.Workload.Components)
	out.Prerequisites = slices.Clone(e.Prerequisites)
	out.Measurements = slices.Clone(e.Measurements)
	out.PassConditions = slices.Clone(e.PassConditions)
	out.DisruptiveActions = slices.Clone(e.DisruptiveActions)
	out.Observations = slices.Clone(e.Observations)
	for i := range out.Observations {
		out.Observations[i].PodSelector = maps.Clone(e.Observations[i].PodSelector)
	}
	return out
}

// cloneFreeForm deep-copies one of the runner-owned or workload-owned maps,
// preserving nil: an absent map and an empty one serialize alike today, and
// keeping them distinct costs nothing.
func cloneFreeForm(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	return serializer.DeepCopyAnyMap(m)
}

// UnmatchedScaleChecks returns the scale checks a recipe declares that match
// no scale entry. OtherPhase is set when the name is a validator under another
// phase, a likely misplacement rather than a typo.
func (c *ValidatorCatalog) UnmatchedScaleChecks(validationInput *ValidationInput) []UnmatchedCheck {
	if c == nil {
		return nil
	}
	declared := checksForPhase(PhaseScale, validationInput)
	if len(declared) == 0 {
		return nil
	}
	scale := make(map[string]bool, len(c.Scale))
	for _, e := range c.Scale {
		scale[e.Name] = true
	}
	otherPhase := make(map[string]Phase, len(c.Validators))
	for _, v := range c.Validators {
		if _, ok := otherPhase[v.Name]; !ok {
			otherPhase[v.Name] = Phase(v.Phase)
		}
	}
	var unmatched []UnmatchedCheck
	seen := make(map[string]bool, len(declared))
	for _, name := range declared {
		if scale[name] || seen[name] {
			continue
		}
		seen[name] = true
		unmatched = append(unmatched, UnmatchedCheck{Name: name, Phase: PhaseScale, OtherPhase: otherPhase[name]})
	}
	return unmatched
}
