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
	"context"
	stderrors "errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/validator/catalog"
	"aicr.run/pkg/validator/ctrf"
	v1 "aicr.run/pkg/validator/v1"
)

// scaleSnapshotPrerequisiteIssue is the tracking issue for capturing a
// snapshot at scale. Until it is fixed, a scenario that declares a snapshot
// prerequisite is rejected rather than run without the snapshot it asked for
// (ADR-033, "The scale check").
const scaleSnapshotPrerequisiteIssue = "https://github.com/NVIDIA/aicr/issues/3253"

// scaleScenario is one selected scale scenario after offline resolution: the
// catalog entry, the runner this build would execute it with, its effective
// definition (entry, runner configuration content and resolved targets) and
// that definition's digest.
type scaleScenario struct {
	entry      v1.ScaleEntry
	runner     v1.ScaleRunnerSpec
	image      string
	definition v1.ScaleDefinition
	digest     string
	// size is the length of the definition's deterministic serialization, the
	// bytes a run would have to carry into the cluster for this scenario.
	size int
}

// PreflightScale resolves the scale contract against the validator catalog
// without touching a cluster: the recipe must opt in, every check must name a
// scale catalog entry, a live run must record its environment, and each
// selected entry must be well formed, name a
// runner this build ships, reference enabled recipe components, resolve every
// disruptive target, declare no prerequisite this release cannot satisfy, fit
// the operation budget and fit the ConfigMap a run transports it in. It is the
// guard ValidatePhases and ValidatePhase run first for the scale phase, exposed
// so a caller that does cluster work of its own can reject before it starts.
func (v *Validator) PreflightScale(ctx context.Context, validationInput *v1.ValidationInput) error {
	cat, err := catalog.LoadWithDataProvider(ctx, v.dataProvider, v.Version, v.Commit)
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to load validator catalog")
	}
	_, err = v.resolveScaleScenarios(ctx, cat, validationInput)
	return err
}

// validateScale runs the scale phase for ValidatePhases and ValidatePhase.
// The scale phase stands apart from the others all the way down: it evaluates
// no readiness constraints, derives no catalog inputs, mounts no snapshot, and
// runs one Job per scenario rather than one per catalog entry. It resolves its
// contract offline first, and only a run that resolves completely reaches a
// cluster.
func (v *Validator) validateScale(ctx context.Context, validationInput *v1.ValidationInput) ([]*PhaseResult, error) {
	cat, err := catalog.LoadWithDataProvider(ctx, v.dataProvider, v.Version, v.Commit)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to load validator catalog")
	}
	scenarios, err := v.resolveScaleScenarios(ctx, cat, validationInput)
	if err != nil {
		return nil, err
	}
	v.announceScenarios(scenarios)
	if !v.NoCluster {
		result, runErr := v.runScale(ctx, scenarios, validationInput)
		if result == nil {
			return nil, runErr
		}
		return []*PhaseResult{result}, runErr
	}
	builder := ctrf.NewBuilder("aicr", v.Version, string(PhaseScale))
	builder.SetEnvironment(v.scaleEnvironment())
	for _, s := range scenarios {
		builder.AddSkippedWithExtra(s.entry.Name, string(PhaseScale),
			"skipped - no-cluster mode (definition digest "+s.digest+")",
			map[string]string{ctrf.ExtraKeySkipReason: ctrf.SkipReasonNoCluster})
	}
	return []*PhaseResult{{Phase: PhaseScale, Status: ctrf.StatusSkipped, Report: builder.Build()}}, nil
}

// scaleEnvironment returns the CTRF environment a scale report carries: the
// trimmed ScaleEnvironment. Nil when there is none, which only a
// --no-cluster run can reach, so an empty testEnvironment never appears in a
// report that holds a measured result.
func (v *Validator) scaleEnvironment() *ctrf.Environment {
	environment := strings.TrimSpace(v.ScaleEnvironment)
	if environment == "" {
		return nil
	}
	return &ctrf.Environment{TestEnvironment: environment}
}

// scaleEnvironmentProblem reports why ScaleEnvironment cannot be recorded,
// and "" when it can.
//
// A live run must name the cluster it measured: a scale claim is about a
// particular cluster, and a result that does not say which one is not
// evidence of anything. A --no-cluster run produces no result, so it may omit
// it — but a value it does give is held to the same rules, so a run that
// rehearses offline and then runs for real is not rejected the second time
// for a string the first accepted.
//
// ASSUMED, NOT SETTLED (plan Q2): that --no-cluster may omit it.
func (v *Validator) scaleEnvironmentProblem() string {
	environment := strings.TrimSpace(v.ScaleEnvironment)
	switch {
	case environment == "" && v.NoCluster:
		return ""
	case environment == "":
		return "a live scale run must record the environment it ran against, and none was given " +
			"(aicr validate --environment, spec.validate.scale.environment, or validator.WithScaleEnvironment)"
	case len(environment) > defaults.ScaleEnvironmentMaxBytes:
		return fmt.Sprintf("the recorded environment is %d bytes, above the %d-byte limit; it names a cluster, "+
			"it does not describe one", len(environment), defaults.ScaleEnvironmentMaxBytes)
	case strings.ContainsAny(environment, "\n\r"):
		return "the recorded environment must be a single line"
	case strings.IndexFunc(environment, func(r rune) bool { return !unicode.IsGraphic(r) && r != ' ' }) >= 0:
		// It is rendered into an operator's terminal and into Markdown
		// reports, where a control byte rewrites the lines around it.
		return "the recorded environment must contain no control characters"
	}
	return ""
}

// scaleSkipChecksUnsupported is the verdict on a skip list for the scale
// phase, shared by PreflightSkipChecks and the scale preflight so both reject
// the same selection the same way.
func scaleSkipChecksUnsupported() error {
	return errors.New(errors.ErrCodeInvalidRequest,
		"skipChecks is not supported with the scale phase; remove the scenario from validation.scale.checks instead")
}

// resolveScaleScenarios aggregates every contract defect into one
// ErrCodeInvalidRequest and, when there is none, returns the selected
// scenarios fully resolved. Everything it does is offline: no cluster call is
// made, and none may be made before it returns, so an oversized, unresolvable
// or unrunnable scenario is rejected before a Job could exist.
func (v *Validator) resolveScaleScenarios(
	ctx context.Context,
	cat *catalog.ValidatorCatalog,
	validationInput *v1.ValidationInput,
) ([]scaleScenario, error) {

	if len(v.SkipChecks) > 0 {
		return nil, scaleSkipChecksUnsupported()
	}
	if len(declaredScaleChecks(validationInput)) == 0 {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"recipe declares no validation.scale.checks; scale checks are an explicit opt-in")
	}

	var problems []string
	if problem := v.scaleEnvironmentProblem(); problem != "" {
		problems = append(problems, problem)
	}
	if problem := v1.ScaleRunnerNodeSelectorProblem(v.ScaleRunnerNodeSelector); problem != "" {
		problems = append(problems, problem)
	}
	// The validator node selector is refused rather than ignored. A scale Job
	// plan carries none, so accepting it would place a disruptive runner
	// wherever the scheduler liked while the caller believed it had confined
	// it. The CLI rejects the flag; this is the same rule for every other
	// caller, and it keeps a wrong option from reading as a right one.
	//
	// Tolerations get no such check, and cannot: New defaults them to
	// tolerate-all, so a non-empty value does not say the caller set one.
	// They reach no scale pod either way (BuildScaleJobPlan carries none).
	if len(v.NodeSelector) > 0 {
		problems = append(problems, "a scale run does not take the validator node selector: "+
			"use the scale runner node selector, which places the runner pod alone")
	}
	// Rejected here as well as in the CLI, so the SDK says the same thing.
	// A bundle only feeds the secondary-network-attachment check, which no
	// scale run reaches, and an option that fails loudly on one surface and
	// is dropped on the other is the asymmetry the check above exists to
	// avoid.
	if strings.TrimSpace(v.bundleDir) != "" {
		problems = append(problems, "a scale run does not take a bundle: it only feeds the "+
			"secondary-network-attachment check, which the scale phase never runs")
	}
	for _, u := range cat.UnmatchedScaleChecks(validationInput) {
		if u.OtherPhase != "" {
			problems = append(problems, fmt.Sprintf(
				"declared scale check %q matches no scale entry in the catalog (found under phase: %s)", u.Name, u.OtherPhase))
			continue
		}
		problems = append(problems, fmt.Sprintf("declared scale check %q matches no scale entry in the catalog", u.Name))
	}
	for _, name := range v1.DuplicateChecks(PhaseScale, validationInput) {
		problems = append(problems, fmt.Sprintf("declared scale check %q is declared more than once", name))
	}

	refs := make(map[string]recipe.ComponentRef)
	for _, ref := range validationInput.GetComponentRefs() {
		refs[ref.Name] = ref
	}

	var scenarios []scaleScenario
	total := 0
	for _, entry := range cat.ScaleChecks(validationInput) {
		if err := entry.Validate(); err != nil {
			problems = append(problems, err.Error())
			continue
		}
		scenario, entryProblems, err := v.resolveScaleScenario(ctx, entry, refs)
		if err != nil {
			return nil, err
		}
		if len(entryProblems) > 0 {
			problems = append(problems, entryProblems...)
			continue
		}
		total += scenario.size
		scenarios = append(scenarios, scenario)
	}
	// Two check names whose hashes collide derive the same load namespace and
	// the same ownership label, so one scenario's load would be created into
	// the other's namespace and deleted under it mid-run. The collision is
	// deterministic and silent, so it is rejected at selection instead.
	byHash := make(map[string]string, len(scenarios))
	for _, s := range scenarios {
		hash := v1.ScaleCheckHash(s.entry.Name)
		if first, clash := byHash[hash]; clash {
			problems = append(problems, fmt.Sprintf(
				"scale checks %q and %q derive the same load namespace (check hash %s); rename one",
				first, s.entry.Name, hash))
			continue
		}
		byHash[hash] = s.entry.Name
	}
	// Scenarios run one at a time because each measures a cluster the others
	// are not acting on. Cleanup between them is what makes the sequence
	// serial: without it, scenario two applies its load and issues its
	// disruptions against a cluster still carrying scenario one's load and
	// whatever its disruption left half-restarted, and reports the result as
	// an ordinary verdict. A scale claim measured through another scenario's
	// load is not the claim it says it is, so the selection is refused
	// rather than reported with a caveat. One scenario has nothing to
	// contaminate it, so --no-cleanup still serves the run an operator
	// disables cleanup to inspect.
	if !v.Cleanup && !v.NoCluster && len(scenarios) > 1 {
		problems = append(problems, fmt.Sprintf(
			"%d scale scenarios were selected with cleanup disabled; each one after the first would be "+
				"measured on a cluster still holding the load of those before it, so select one or leave "+
				"cleanup enabled", len(scenarios)))
	}
	// Measured on what will actually be written, not on the definitions
	// alone: they travel nested inside the validation input, each under a
	// name and a digest, beside everything else the input carries. Summing
	// the definitions passes a selection the ConfigMap then refuses — and
	// that refusal lands inside prepareCluster, after the namespace, the
	// service account and the cluster-admin binding already exist. This is
	// the check that promises nothing is created first.
	// Stamped as ensureDataConfigMaps stamps it, so the bytes measured here
	// are the bytes written there rather than those bytes less a line.
	written := withScaleScenarioInputs(validationInput, scenarios)
	if written != nil {
		written.InputVersion = v1.ValidationInputVersion
	}
	if raw, marshalErr := yaml.Marshal(written); marshalErr != nil {
		problems = append(problems, "selected scale scenarios could not be serialized: "+marshalErr.Error())
	} else if len(raw) > defaults.ConfigMapMaxBytes {
		problems = append(problems, fmt.Sprintf(
			"the validation input carrying the selected scale scenarios is %d bytes (the scenarios themselves %d), "+
				"above the %d-byte ConfigMap limit a run transports them in; select fewer scenarios or shrink "+
				"their load, runner config or referenced runner config",
			len(raw), total, defaults.ConfigMapMaxBytes))
	}

	if len(problems) > 0 {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"scale validation does not match the validator catalog:\n  - "+strings.Join(problems, "\n  - "))
	}
	return scenarios, nil
}

// announceScenarios prints what the run resolved, before it does any cluster
// work. Only a run announces a scenario: PreflightScale resolves the same
// scenarios to reject a bad one and stays silent, so a caller that preflights
// and then runs does not print the list twice.
//
// ADR-033 requires the operator to see the resolved targets before the first
// Job, and the declaration describes intended writes without restricting them,
// so printing them is the only warning there is.
func (v *Validator) announceScenarios(scenarios []scaleScenario) {
	if !v.NoCluster {
		// The block below is what ADR-033 requires an operator to see before
		// the first Job: on a live run these namespaces and workloads are
		// writes that are about to happen, so say so above them rather than
		// leaving the list to read as a rehearsal.
		slog.Warn("a live scale run executes the scenarios below, disrupting the workloads they name",
			"scenarios", len(scenarios), "environment", strings.TrimSpace(v.ScaleEnvironment))
	}
	for _, s := range scenarios {
		s.log()
	}
}

// resolveScaleScenario resolves one well-formed entry. It returns the
// scenario's contract problems in problems (which the caller aggregates) and
// reserves err for failures that are not the scenario's fault, such as a
// serialization failure.
func (v *Validator) resolveScaleScenario(
	ctx context.Context,
	entry v1.ScaleEntry,
	refs map[string]recipe.ComponentRef,
) (scaleScenario, []string, error) {

	var problems []string
	if envelope := v1.ScaleCheckEnvelope(entry.Timeout); envelope >= defaults.ValidationOperationTimeout ||
		envelope >= defaults.ValidationSweepMinAge {

		problems = append(problems, fmt.Sprintf(
			"scale check %q: per-check envelope %s (timeout %s) must stay strictly below the operation budget %s and the sweep age floor %s",
			entry.Name, envelope, entry.Timeout, defaults.ValidationOperationTimeout, defaults.ValidationSweepMinAge))
	}
	for _, name := range entry.Workload.Components {
		problems = append(problems, componentRefProblem(entry.Name, "references component", name, refs, false)...)
	}
	for i, o := range entry.Observations {
		if o.ComponentRef == "" {
			continue
		}
		// Watching a component's pods needs the same resolved namespace a
		// disruptive target does. Unresolved, the observation records nothing
		// and its pass conditions are unsatisfiable — an offline defect that
		// would otherwise surface only after the disruption had run.
		what := fmt.Sprintf("observations[%d] observes component", i)
		problems = append(problems, componentRefProblem(entry.Name, what, o.ComponentRef, refs, true)...)
	}

	if problem := v1.ScaleJobNameProblem(entry.Name); problem != "" {
		problems = append(problems, fmt.Sprintf("scale check %q: %s", entry.Name, problem))
	}

	runner, ok := v1.ScaleRunnerFor(entry.Runner.Type)
	if !ok {
		problems = append(problems, fmt.Sprintf(
			"scale check %q: no runner for type %q in this build (known runners: %s)",
			entry.Name, entry.Runner.Type, strings.Join(v1.ScaleRunnerTypes(), ", ")))
	}

	problems = append(problems, scalePrerequisiteProblems(entry, refs)...)

	targets, targetProblems := resolveScaleTargets(entry, refs)
	problems = append(problems, targetProblems...)

	runnerConfig, configProblems, err := v.readRunnerConfig(ctx, entry)
	if err != nil {
		return scaleScenario{}, nil, err
	}
	problems = append(problems, configProblems...)

	if len(problems) > 0 {
		return scaleScenario{}, problems, nil
	}

	definition := v1.NewScaleDefinition(entry, runnerConfig, targets)
	raw, err := v1.ScaleDefinitionBytes(definition)
	if err != nil {
		return scaleScenario{}, nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			fmt.Sprintf("failed to serialize scale check %q", entry.Name))
	}
	if len(raw) > defaults.ConfigMapMaxBytes {
		return scaleScenario{}, []string{fmt.Sprintf(
			"scale check %q: effective definition is %d bytes, above the %d-byte ConfigMap limit a run transports it in",
			entry.Name, len(raw), defaults.ConfigMapMaxBytes)}, nil
	}
	digest, err := v1.ScaleDefinitionDigest(definition)
	if err != nil {
		return scaleScenario{}, nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			fmt.Sprintf("failed to digest scale check %q", entry.Name))
	}
	return scaleScenario{
		entry:      entry,
		runner:     runner,
		image:      catalog.ResolveImage(runner.Image, v.Version, v.Commit),
		definition: definition,
		digest:     digest,
		size:       len(raw),
	}, nil, nil
}

// readRunnerConfig reads the content of entry.Runner.ConfigRef through the
// run's data provider, so a `--data` overlay supplies it the same way it
// supplies the catalog. The content, not the path, is what the digest binds
// and what a run would carry, so it is bounded here: a file above the
// ConfigMap limit is rejected before anything is created.
func (v *Validator) readRunnerConfig(ctx context.Context, entry v1.ScaleEntry) (string, []string, error) {
	ref := entry.Runner.ConfigRef
	if ref == "" {
		return "", nil, nil
	}
	readCtx, cancel := context.WithTimeout(ctx, defaults.FileReadTimeout)
	defer cancel()

	dp := v.dataProvider
	if dp == nil {
		dp = recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	}
	data, err := dp.ReadFile(readCtx, ref)
	if err != nil {
		// A dead context is not an authoring defect, and must not be reported
		// as one: a caller that aborted the run, or a data directory too slow
		// to read inside FileReadTimeout, says nothing about the scenario.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", nil, errors.WrapCtxErr(ctxErr, errors.ErrCodeTimeout,
				fmt.Sprintf("interrupted while reading runner config %q of scale check %q", ref, entry.Name))
		}
		if stderrors.Is(readCtx.Err(), context.DeadlineExceeded) {
			return "", nil, errors.Wrap(errors.ErrCodeTimeout, fmt.Sprintf(
				"reading runner config %q of scale check %q exceeded %s", ref, entry.Name, defaults.FileReadTimeout), err)
		}
		// A provider that rejects the request itself — a file above the
		// external-data size limit, a path that is not a regular file — has
		// judged the reference, so it stays an authoring defect and joins the
		// aggregation below. Anything else, such as a mount returning EIO or
		// EACCES, says nothing about the scenario: reporting that as a
		// contract defect tells the operator to edit a correct recipe, and
		// tells a caller that retries infrastructure errors not to retry.
		authoring := stderrors.Is(err, fs.ErrNotExist) ||
			stderrors.Is(err, errors.New(errors.ErrCodeInvalidRequest, ""))
		if !authoring {
			return "", nil, errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf(
				"failed to read runner config %q of scale check %q", ref, entry.Name), err)
		}
		return "", []string{fmt.Sprintf(
			"scale check %q: runner.configRef %q could not be read from the data directory: %v", entry.Name, ref, err)}, nil
	}
	if len(data) > defaults.ConfigMapMaxBytes {
		return "", []string{fmt.Sprintf(
			"scale check %q: runner.configRef %q is %d bytes, above the %d-byte ConfigMap limit a run transports it in",
			entry.Name, ref, len(data), defaults.ConfigMapMaxBytes)}, nil
	}
	return string(data), nil, nil
}

// scalePrerequisiteProblems rejects the prerequisites this release cannot
// satisfy and checks the ones it can against the recipe.
func scalePrerequisiteProblems(entry v1.ScaleEntry, refs map[string]recipe.ComponentRef) []string {
	var problems []string
	for _, p := range entry.Prerequisites {
		switch p.Kind {
		case v1.ScalePrerequisiteSnapshot:
			problems = append(problems, fmt.Sprintf(
				"scale check %q declares a %s prerequisite, which no release satisfies yet: "+
					"capture at scale is blocked on %s. A scale scenario must be snapshot-free.",
				entry.Name, p.Kind, scaleSnapshotPrerequisiteIssue))
		case v1.ScalePrerequisiteComponentReady:
			// needNamespace, like the observation and target sites: readiness
			// is read from the component's workload, and a runner with no
			// namespace to look in cannot tell "not ready" from "nowhere to
			// look". Unresolved here it would surface as a runtime skip,
			// which is reserved for prerequisites a cluster genuinely does
			// not meet — not for a recipe that never said where to look.
			problems = append(problems,
				componentRefProblem(entry.Name, "declares a componentReady prerequisite on component", p.ComponentRef, refs, true)...)
		case v1.ScalePrerequisiteAPIGroupServed:
			// Nothing to resolve offline: whether the API group is served is
			// the scenario's own runtime prerequisite. A runner that finds it
			// unmet reports the scenario skipped with the reason, not failed
			// (ADR-033 Q4): the claim was never evaluated, and a cluster that
			// does not serve the group has not disproved it.
		default:
			// ScaleEntry.Validate rejects a kind outside the set before a
			// scenario reaches here, so this is unreachable today. It is an
			// arm rather than an omission because the protection is in
			// another package: a kind added there and forgotten here would
			// otherwise be resolved as if it had no offline requirement,
			// which is the fail-open direction.
			problems = append(problems, fmt.Sprintf(
				"scale check %q declares prerequisite kind %q, which this build's preflight does not resolve",
				entry.Name, p.Kind))
		}
	}
	return problems
}

// resolveScaleTargets resolves every declared disruptive action against the
// recipe, in declaration order. A target whose component is missing, disabled
// or has no resolved namespace is a problem, not a target resolved to an empty
// namespace: an action is printed and performed on a namespace the recipe
// named, or it is refused.
func resolveScaleTargets(entry v1.ScaleEntry, refs map[string]recipe.ComponentRef) ([]v1.ResolvedScaleTarget, []string) {
	var (
		resolved []v1.ResolvedScaleTarget
		problems []string
	)
	for i, action := range entry.DisruptiveActions {
		target, err := v1.ParseScaleTarget(action.Target)
		if err != nil {
			// Validate already rejected an unparseable target; reaching here
			// would mean the two disagreed, so report rather than skip.
			problems = append(problems, fmt.Sprintf("scale check %q: disruptiveActions[%d]: %v", entry.Name, i, err))
			continue
		}
		what := fmt.Sprintf("disruptiveActions[%d] targets component", i)
		if refProblems := componentRefProblem(entry.Name, what, target.ComponentRef, refs, true); len(refProblems) > 0 {
			problems = append(problems, refProblems...)
			continue
		}
		resolved = append(resolved, v1.ResolvedScaleTarget{
			Operation:    action.Operation,
			ComponentRef: target.ComponentRef,
			Namespace:    refs[target.ComponentRef].Namespace,
			Kind:         target.Kind,
			Name:         target.Name,
		})
	}
	return resolved, problems
}

// componentRefProblem reports why name is not a component the scenario may
// rely on. needNamespace additionally requires the recipe to have resolved a
// namespace for it, which a disruptive target needs and a plain reference
// does not.
func componentRefProblem(
	check, what, name string,
	refs map[string]recipe.ComponentRef,
	needNamespace bool,
) []string {

	ref, found := refs[name]
	switch {
	case !found:
		return []string{fmt.Sprintf(
			"scale check %q %s %q which is not in the recipe's componentRefs", check, what, name)}
	case !ref.IsEnabled():
		return []string{fmt.Sprintf(
			"scale check %q %s %q which is disabled (overrides.enabled or overrides.install is false)", check, what, name)}
	case needNamespace && ref.Namespace == "":
		return []string{fmt.Sprintf(
			"scale check %q %s %q which has no resolved namespace", check, what, name)}
	}
	return nil
}

// log prints the scenario's resolved identity and every disruptive action it
// would perform, before any cluster work. An action with no resolved target is
// impossible by construction, so an empty list is reported as the explicit
// "declares no disruptive actions" rather than as silence.
func (s scaleScenario) log() {
	slog.Info("scale scenario selected",
		"check", s.entry.Name,
		"definitionDigest", s.digest,
		"runner", s.runner.Type,
		"runnerImage", s.image,
		"interpretationVersion", s.runner.InterpretationVersion,
		"timeout", s.entry.Timeout,
		"disruptiveActions", len(s.definition.Targets))
	if len(s.definition.Targets) == 0 {
		slog.Info("scale scenario declares no disruptive actions", "check", s.entry.Name)
		return
	}
	// How long the run watches after it disrupts is part of what someone
	// deciding whether to run this on their cluster needs to see: it is
	// time the scenario spends with the disruption in place.
	slog.Info("scale scenario observation window",
		"check", s.entry.Name, "window", s.entry.ObservationWindow)
	for _, t := range s.definition.Targets {
		slog.Info("scale scenario disruptive action",
			"check", s.entry.Name,
			"operation", t.Operation,
			"componentRef", t.ComponentRef,
			"namespace", t.Namespace,
			"kind", t.Kind,
			"name", t.Name)
	}
}

func declaredScaleChecks(validationInput *v1.ValidationInput) []string {
	if validationInput == nil || validationInput.Config.Scale == nil {
		return nil
	}
	return validationInput.Config.Scale.Checks
}
