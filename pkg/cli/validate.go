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

package cli

import (
	"bufio"
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/urfave/cli/v3"
	corev1 "k8s.io/api/core/v1"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/defaults"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/serializer"
	"aicr.run/pkg/snapshotter"
	"aicr.run/pkg/validator"
	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/labels"
	v1 "aicr.run/pkg/validator/v1"
)

// validateNameBase is the prefix applied to the live-capture snapshot
// agent's Job/ServiceAccount/RBAC names when --job-name / --service-account-name
// are left unset, distinguishing `aicr validate`'s agent resources from
// `aicr snapshot`'s (which use the package-level "aicr" base). RunID is
// always appended, so the deployed names are run-scoped regardless of
// whether this base is used.
//
// It doubles as --job-name's declared Value: default so the released v1
// help output is unchanged. That default is never read as a value — see
// explicitStringFlagOrConfig — which is why the constant, not the flag,
// is what actually supplies the prefix.
const validateNameBase = "aicr-validate"

// validateAgentConfig holds parsed agent configuration for validate command.
type validateAgentConfig struct {
	kubeconfig         string
	namespace          string
	image              string
	imagePullSecrets   []string
	jobName            string
	serviceAccountName string
	nodeSelector       map[string]string
	tolerations        []corev1.Toleration
	timeout            time.Duration
	cleanup            bool
	debug              bool
	requireGPU         bool
	aksGPUPoolsPath    string
	gkeGPUPoolsPath    string

	// runID correlates this run's live-capture snapshot agent with the
	// validator Jobs runValidation deploys for the same `aicr validate`
	// invocation — both are given the SAME id (generated once, up front,
	// by the caller of parseValidateAgentConfig) so ADR-020 run isolation
	// scopes every resource this command creates to a single run rather
	// than splitting it across two independently generated ids.
	runID         string
	okeAddonsPath string
}

// parseValidateAgentConfig builds the snapshot-capture agent's deployment
// config. Shared inputs (nodeSelector, tolerations, imagePullSecrets,
// namespace, cleanup) are resolved once by the caller and passed in; this
// keeps any CLI-overrides-config slog.Info from firing twice when both
// the agent and the downstream validator job want the same value.
//
// runID is the single id generated once for the whole `aicr validate`
// invocation; passing it in here (rather than leaving AgentConfig.RunID
// empty and letting the snapshot agent default its own) is what keeps the
// live-capture agent and the validator Jobs it feeds correlated under one
// RunID.
func parseValidateAgentConfig(
	cmd *cli.Command,
	opts aicr.ValidateSettings,
	shared validateSharedResolved,
	runID string,
) *validateAgentConfig {

	// jobName and serviceAccountName resolve through
	// explicitStringFlagOrConfig, not stringFlagOrConfig: the flags keep
	// their released defaults for --help, but only a name the operator
	// actually supplied (flag or --config) may travel downstream. An unset
	// flag stays "" so validateNameBase governs — see toAgentConfig.
	return &validateAgentConfig{
		kubeconfig:         cmd.String("kubeconfig"),
		namespace:          shared.namespace,
		image:              stringFlagOrConfig(cmd, "image", opts.Image),
		imagePullSecrets:   shared.imagePullSecrets,
		jobName:            explicitStringFlagOrConfig(cmd, "job-name", opts.JobName),
		serviceAccountName: explicitStringFlagOrConfig(cmd, "service-account-name", opts.ServiceAccountName),
		nodeSelector:       shared.nodeSelector,
		tolerations:        shared.tolerations,
		timeout:            durationFlagOrConfig(cmd, "timeout", opts.Timeout),
		cleanup:            !shared.noCleanup,
		debug:              cmd.Bool("debug"),
		requireGPU:         boolFlagOrConfig(cmd, "require-gpu", opts.RequireGPU),
		aksGPUPoolsPath:    cmd.String(flagAKSGPUPools),
		gkeGPUPoolsPath:    cmd.String(flagGKEGPUPools),
		runID:              runID,
		okeAddonsPath:      cmd.String(flagOKEAddons),
	}
}

// validateSharedResolved holds the validate-command fields that get
// consumed by both the snapshot-capture agent path AND the validator Job
// path. Resolving them once and threading through avoids duplicate
// CLI-overrides-config log lines that would otherwise fire from
// every helper call site.
type validateSharedResolved struct {
	namespace        string
	imagePullSecrets []string
	nodeSelector     map[string]string
	tolerations      []corev1.Toleration
	noCleanup        bool
}

// derefBoolOr returns *p when p is non-nil, otherwise fallback. Used to
// turn the *bool config-presence signal (nil = field unset) into the bool
// fallback that boolFlagOrConfig expects: when config did not set the
// field, the CLI flag's default value flows through.
func derefBoolOr(p *bool, fallback bool) bool {
	if p == nil {
		return fallback
	}
	return *p
}

// phaseStringsFallback casts opts.Phases ([]aicr.Phase, cast rather than
// re-parsed by ValidateSettings) back to []string for
// validator.ParsePhaseSelection / stringSliceFlagOrConfig, which both operate
// on the raw wire form. Returns nil when config set no phases, matching the
// zero-value fallback stringSliceFlagOrConfig expects.
func phaseStringsFallback(opts aicr.ValidateSettings) []string {
	if len(opts.Phases) == 0 {
		return nil
	}
	out := make([]string, len(opts.Phases))
	for i, p := range opts.Phases {
		out[i] = string(p)
	}
	return out
}

// validateCleanupFallback picks the cleanup-polarity default
// validateSharedResolved.noCleanup merges against --no-cleanup.
//
// opts.Cleanup is false both when spec.validate is silent about cleanup AND
// when spec.validate is absent entirely — ValidateSettings' own "zero value
// is not a safe default" godoc. present is what tells the two apart: only
// when the section is present does opts.Cleanup reflect a real
// (possibly-defaulted) config decision worth trusting as a fallback; absent
// — including the plain no-`--config` invocation, the common case — the
// CLI's own default (clean up) must apply instead, mirroring
// parseSnapshotCmdOptions' cleanupFallback for the sibling command.
//
// Extracted as its own function (rather than inlined in the Action) so a
// test can call it directly without needing a live cluster: this is the
// exact computation whose absence let a plain `aicr validate` leave the
// cluster-admin ClusterRoleBinding and validator Jobs active by default (see
// TestValidateCmd_NoConfigDefaultsToCleanup).
func validateCleanupFallback(opts aicr.ValidateSettings, present bool) bool {
	if !present {
		return true
	}
	return opts.Cleanup
}

// validateFlagCombinations rejects the validate command's mutually
// inconsistent flag pairings before any I/O runs. Split out of the Action
// closure so the guard logic can be read (and length-budgeted) independently
// of the rest of the command's orchestration.
func validateFlagCombinations(cncfSubmission bool, evidenceDir string, noCluster, explicitAttest bool, skipChecks []string) error {
	// --cncf-submission and --evidence-dir require each other (ADR-007
	// amendment, decision 2): CNCF conformance evidence is written only for a
	// submission run, and a submission run has to write it somewhere. The
	// --evidence-dir-alone render that preceded the single runner is recorded
	// on docs/user/deprecations.md with the other #3602 removals.
	if cncfSubmission && evidenceDir == "" {
		return errors.New(errors.ErrCodeInvalidRequest, "--cncf-submission requires --evidence-dir")
	}
	if evidenceDir != "" && !cncfSubmission {
		return errors.New(errors.ErrCodeInvalidRequest,
			"--evidence-dir requires --cncf-submission: CNCF conformance evidence is written only for a submission run")
	}
	// A submission's evidence comes from checks that ran on a live cluster;
	// an offline dry-run skips every check, so there is nothing to submit.
	if cncfSubmission && noCluster {
		return errors.New(errors.ErrCodeInvalidRequest,
			"--cncf-submission cannot be combined with --no-cluster: submission evidence comes from checks that ran on a live cluster")
	}
	// A withheld check must not reach a CNCF conformance submission. The
	// renderer (pkg/evidence/cncf) aggregates fail-closed: a skipped check
	// leaves its requirement NOT TESTED with the skip reason code recorded,
	// so the evidence would be accurate, but a run that withholds a check the
	// recipe declares is narrower than the recipe by construction and cannot
	// evidence the recipe (ADR-007 amendment, decision 4). --skip-check is for
	// lanes that cannot host a check at all (Kind, KWOK), which are not
	// submission lanes.
	if evidenceDir != "" && len(skipChecks) > 0 {
		return errors.New(errors.ErrCodeInvalidRequest,
			"--skip-check cannot be combined with --evidence-dir: a withheld check leaves its requirement "+
				"NOT TESTED, so the run is narrower than the recipe by construction and cannot produce "+
				"conformance evidence for it")
	}
	// An explicit --emit-attestation/--push is a request to sign and
	// (optionally) push an attestation; --no-cluster is an offline dry-run
	// whose checks are all skipped, so the two conflict. Reject the explicit
	// combination rather than warn-and-ignore an explicit CLI flag (repo rule).
	// A config-driven spec.validate.evidence.attestation is still silently
	// suppressed in --no-cluster mode by evidenceConfigForRunMode.
	if noCluster && explicitAttest {
		return errors.New(errors.ErrCodeInvalidRequest,
			"--emit-attestation/--push cannot be combined with --no-cluster: an offline dry-run must not sign or push an attestation")
	}
	return nil
}

// resolveValidateShared gathers the fields the snapshot agent and the validator
// Jobs share, from flags over config.
func resolveValidateShared(
	cmd *cli.Command,
	opts aicr.ValidateSettings,
	validatePresent bool,
) (validateSharedResolved, error) {

	tolerations, err := resolveValidateTolerations(cmd, opts)
	if err != nil {
		return validateSharedResolved{}, err
	}
	nodeSelector, err := resolveValidateNodeSelector(cmd, opts)
	if err != nil {
		return validateSharedResolved{}, err
	}
	cleanupFallback := validateCleanupFallback(opts, validatePresent)
	return validateSharedResolved{
		namespace:        stringFlagOrConfig(cmd, "namespace", opts.Namespace),
		imagePullSecrets: stringSliceFlagOrConfig(cmd, "image-pull-secret", opts.ImagePullSecrets),
		nodeSelector:     nodeSelector,
		tolerations:      tolerations,
		// cleanupFallback is cleanup-polarity (adjusted for absence above);
		// invert it to noCleanup-polarity to merge with --no-cleanup, which is
		// the polarity validateSharedResolved.noCleanup stores.
		noCleanup: boolFlagOrConfig(cmd, "no-cleanup", !cleanupFallback),
	}, nil
}

// scalePreflight resolves a scale-only live run's contract against the recipe
// before the snapshot/agent branch can touch the cluster, so a run that cannot
// resolve is rejected before anything is captured or created.
//
// --no-cluster is left to the run itself, which resolves the same contract and
// reports the selected scenarios as skipped. Any other selection is left alone.
//
// A resolved contract is then put to the operator, because this is the one
// validate invocation that writes to workloads it did not create. The
// confirmation follows confirmKeylessSigningDisclosure exactly: --yes and a
// non-TTY stdin both proceed, so no CI lane is wedged waiting on input that
// will not arrive, and only a human at a terminal is asked.
func scalePreflight(
	ctx context.Context,
	client *aicr.Client,
	rec *aicr.RecipeResult,
	phases []validator.Phase,
	noCluster bool,
	scale scaleRunOptions,
	assumeYes bool,
	in io.Reader,
	out io.Writer,
) error {

	if !isScaleOnly(phases) {
		return nil
	}
	if noCluster {
		// Nothing to get in front of: the run that follows resolves the same
		// contract, rejects it the same way and reports every scenario
		// skipped. Resolving here as well would print each scenario's
		// disruptive-action block twice.
		return nil
	}
	// The preflight is told which run it is checking. It announces nothing
	// itself — that belongs to the run, which prints each scenario before it
	// acts on it — but a live run is held to requirements a --no-cluster one
	// is not, the recorded environment among them, and this rejects before
	// the run reaches a cluster rather than after. It therefore has to see
	// the same environment and runner placement the run will use, or it
	// would reject every live run for the value it was not shown.
	if err := client.PreflightScale(ctx, rec,
		append(scale.options(),
			aicr.WithValidationPhases(aicr.PhaseScale),
			aicr.WithValidationNoCluster(false),
			aicr.WithValidationCommit(commit))...); err != nil {
		return err
	}
	return confirmDisruptiveScaleRun(assumeYes, in, out)
}

// confirmDisruptiveScaleRun asks before a live scale run restarts workloads
// the run did not create. It lives in the CLI layer so the validator stays
// non-interactive, as confirmKeylessSigningDisclosure does for signing.
//
//   - assumeYes (--yes / AICR_ASSUME_YES): prints a notice and proceeds.
//   - non-TTY stdin (CI, pipes): proceeds without blocking.
//   - TTY stdin: pauses for an explicit y/N, defaulting to no.
//
// It names what a live run does rather than listing the actions, which the
// run prints for itself once it starts. A --no-cluster run resolves the same
// contract and prints the same per-scenario block without touching anything,
// so the rehearsal that answers "what exactly will this restart" is one flag
// away, and the prompt says so.
func confirmDisruptiveScaleRun(assumeYes bool, in io.Reader, out io.Writer) error {
	fmt.Fprintln(out, "\nThe scale phase is disruptive. It deploys validator Jobs under a ServiceAccount bound\n"+
		"to cluster-admin, applies generated load, and restarts the workloads its scenarios name --\n"+
		"including workloads this run did not create. Rehearse with --no-cluster to see exactly which.")

	if assumeYes {
		fmt.Fprintln(out, "Proceeding without confirmation (--yes / AICR_ASSUME_YES set).")
		return nil
	}
	if !isInteractiveStream(in) {
		fmt.Fprintln(out, "Non-interactive stdin detected; proceeding.")
		return nil
	}

	fmt.Fprint(out, "\nProceed with the disruptive scale run? [y/N]: ")
	scanner := bufio.NewScanner(in)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return errors.Wrap(errors.ErrCodeInternal, "failed to read the scale run confirmation", err)
		}
		return errScaleRunDeclined()
	}
	switch strings.ToLower(strings.TrimSpace(scanner.Text())) {
	case "y", answerYes:
		return nil
	default:
		return errScaleRunDeclined()
	}
}

// errScaleRunDeclined reports an operator cancellation at the scale prompt.
func errScaleRunDeclined() error {
	return errors.New(errors.ErrCodeCanceled,
		"the disruptive scale run was declined at the confirmation prompt; nothing was created or restarted "+
			"(re-run with --yes / AICR_ASSUME_YES to skip this prompt, or with --no-cluster to rehearse)")
}

// scaleRunOptions is the scale phase's own resolved input: the cluster the run
// records and where its runner pod may land. Both are rejected for any other
// phase selection (validateScaleFlags), so a populated value here always
// belongs to a scale-only run.
type scaleRunOptions struct {
	environment        string
	runnerNodeSelector map[string]string
}

// resolveScaleRunOptions resolves the scale phase's own inputs with the
// command's usual flag-over-config precedence.
//
// A value that is present but blank is rejected here rather than trimmed back
// to absence: the operator asked to record the cluster and recorded nothing,
// and on the --no-cluster path, where an absent environment is allowed, that
// would otherwise pass silently and produce a report naming no cluster.
//
// That an omitted environment is allowed at all under --no-cluster is the
// validator's rule, not this one: a run that measures nothing records nothing.
func resolveScaleRunOptions(cmd *cli.Command, opts aicr.ValidateSettings) (scaleRunOptions, error) {
	environment := stringFlagOrConfig(cmd, flagEnvironment, opts.ScaleEnvironment)
	selector, err := resolveNodeSelector(cmd, flagScaleRunnerNodeSelector, opts.ScaleRunnerNodeSelector)
	if err != nil {
		return scaleRunOptions{}, err
	}
	return scaleRunOptions{environment: environment, runnerNodeSelector: selector}, nil
}

// options renders the pair as facade ValidateOptions. Each is emitted only
// when set, so an unset value stays the validator's own "not recorded" rather
// than an empty string it would then judge.
func (s scaleRunOptions) options() []aicr.ValidateOption {
	var out []aicr.ValidateOption
	if s.environment != "" {
		out = append(out, aicr.WithValidationScaleEnvironment(s.environment))
	}
	if len(s.runnerNodeSelector) > 0 {
		out = append(out, aicr.WithValidationScaleRunnerNodeSelector(s.runnerNodeSelector))
	}
	return out
}

// scaleFlagInputs is what validateScaleFlags judges: the resolved value of
// every option whose acceptability depends on whether the run is scale-only.
// A struct rather than a parameter list because two of the fields are node
// selectors of the same type with opposite meanings, and positionally they
// could be swapped without a compiler complaint.
type scaleFlagInputs struct {
	explicitAttest bool
	evidence       *recipeEvidenceConfig
	skipChecks     []string
	nodeSelector   map[string]string
	tolerations    []corev1.Toleration
	bundleDir      string

	// environment and runnerNodeSelector are the scale-ONLY pair: rejected
	// for every other selection, where the rest are rejected for scale.
	environment        string
	runnerNodeSelector map[string]string
}

// validateScaleFlags rejects, before any cluster contact, the options a run
// cannot honor given its phase selection, in both directions.
//
// A scale-only run cannot honor recipe evidence (scale results are not recipe
// evidence), a skip list (a scenario is removed from validation.scale.checks
// instead), the generic scheduling inputs, which scale neither forwards to
// load nor uses for capture, or --bundle, which only feeds a check scale never
// runs.
//
// Any other selection cannot honor --environment or
// --scale-runner-node-selector, which no phase but scale reads. Accepting them
// silently would let an operator believe a deployment run recorded the cluster
// it ran against, or that it kept a workload off the nodes under test.
func validateScaleFlags(phases []validator.Phase, in scaleFlagInputs) error {
	if !isScaleOnly(phases) {
		return scaleOnlyFlagsRejected(in)
	}
	// After the phase gate, so a blank value on another phase is diagnosed as
	// the wrong phase rather than as a bad environment. The validator owns
	// the rest of the rule (length, single line, control characters); this
	// one is here because a value the shell expanded to spaces is the typo a
	// scale operator makes, and an unset environment means something else.
	if in.environment != "" && strings.TrimSpace(in.environment) == "" {
		return errors.New(errors.ErrCodeInvalidRequest,
			"--environment (or spec.validate.scale.environment) is blank: it names the cluster the scale run is measured on")
	}
	if in.explicitAttest || in.evidence != nil {
		return scaleEvidenceRejected()
	}
	if len(in.skipChecks) > 0 {
		return errors.New(errors.ErrCodeInvalidRequest,
			"--skip-check cannot be combined with --phase scale (nor can spec.validate.execution.skipChecks): remove the scenario from validation.scale.checks instead")
	}
	if len(in.nodeSelector) > 0 || len(in.tolerations) > 0 {
		return errors.New(errors.ErrCodeInvalidRequest,
			"--node-selector/--toleration do not apply to --phase scale (nor do spec.validate.agent.nodeSelector/tolerations) and are not forwarded to scale load or capture")
	}
	if in.bundleDir != "" {
		return errors.New(errors.ErrCodeInvalidRequest,
			"--bundle does not apply to --phase scale: it only feeds the secondary-network-attachment check, which the scale phase never runs")
	}
	return nil
}

// scaleOnlyFlagsRejected is validateScaleFlags' other direction: the scale
// phase's own options, refused for a selection that does not run it. Both
// messages name the config key as well as the flag, so an operator who set
// neither is not told to drop a flag they never passed.
func scaleOnlyFlagsRejected(in scaleFlagInputs) error {
	if in.environment != "" {
		return errors.New(errors.ErrCodeInvalidRequest,
			"--environment (and spec.validate.scale.environment) applies only to --phase scale: "+
				"it records the cluster a scale run measured, and no other phase records one")
	}
	if len(in.runnerNodeSelector) > 0 {
		return errors.New(errors.ErrCodeInvalidRequest,
			"--scale-runner-node-selector (and spec.validate.scale.runnerNodeSelector) applies only to --phase scale: "+
				"use --node-selector to place another phase's workloads")
	}
	return nil
}

// validateScaleEvidenceFlags is the part of validateScaleFlags that
// prepareRecipeEvidence must not precede: an --image-refs target is probed
// with a write when evidence is prepared, and a scale-only run can never emit
// recipe evidence, so the flags that ask for it are rejected first.
func validateScaleEvidenceFlags(phases []validator.Phase, explicitAttest, imageRefs bool) error {
	if isScaleOnly(phases) && (explicitAttest || imageRefs) {
		return scaleEvidenceRejected()
	}
	return nil
}

// resolveValidatePhases parses the phase selection (flag over config) and
// applies the phase guards that must run before evidence preparation.
func resolveValidatePhases(
	cmd *cli.Command,
	opts aicr.ValidateSettings,
	cncfSubmission bool,
	explicitAttest bool,
) ([]validator.Phase, error) {

	phases, err := validator.ParsePhaseSelection(stringSliceFlagOrConfig(cmd, "phase", phaseStringsFallback(opts)))
	if err != nil {
		return nil, err
	}
	if err = validateSubmissionPhases(cncfSubmission, phases); err != nil {
		return nil, err
	}
	if err = validateScaleEvidenceFlags(phases, explicitAttest, cmd.IsSet(flagImageRefs)); err != nil {
		return nil, err
	}
	return phases, nil
}

func scaleEvidenceRejected() error {
	return errors.New(errors.ErrCodeInvalidRequest,
		"--emit-attestation/--push/--image-refs cannot be combined with --phase scale (nor can spec.validate.evidence.attestation): scale results are not recipe evidence")
}

func isScaleOnly(phases []validator.Phase) bool {
	return len(phases) == 1 && phases[0] == validator.Phase(aicr.PhaseScale)
}

// validateSubmissionPhases refuses a submission run whose phase selection
// leaves the conformance phase out: the submission evidence is rendered from
// that phase's checks, so without it the run would write a directory in
// which every requirement reads NOT TESTED. A nil selection runs every phase.
func validateSubmissionPhases(cncfSubmission bool, phases []validator.Phase) error {
	if !cncfSubmission || phases == nil || slices.Contains(facadePhases(phases), aicr.PhaseConformance) {
		return nil
	}
	if isScaleOnly(phases) {
		return errors.New(errors.ErrCodeInvalidRequest,
			"--cncf-submission cannot be combined with --phase scale: scale results are not conformance evidence, and scale runs alone")
	}
	return errors.New(errors.ErrCodeInvalidRequest,
		"--cncf-submission requires the conformance phase: add --phase conformance (or --phase all)")
}

// resolveValidateNodeSelector resolves the validation node selector with
// CLI-overrides-config precedence. The CLI flag is a repeated string in
// key=value form; the config value is already a typed map. Either source
// can be empty; the result preserves the same nil-vs-empty semantics.
func resolveValidateNodeSelector(cmd *cli.Command, opts aicr.ValidateSettings) (map[string]string, error) {
	if cmd.IsSet("node-selector") {
		ns, err := snapshotter.ParseNodeSelectors(cmd.StringSlice("node-selector"))
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "invalid node-selector", err)
		}
		if opts.NodeSelector != nil {
			slog.Info("CLI flag overriding config value", "flag", "node-selector",
				"config", opts.NodeSelector, "override", ns)
		}
		return ns, nil
	}
	return opts.NodeSelector, nil
}

// resolveValidateTolerations resolves the validation toleration list,
// preserving the "no --toleration flag" sentinel: snapshotter.ParseTolerations
// returns DefaultTolerations() (a single bare Exists entry that matches every
// taint) when its input is empty, which collapses the implicit default and an
// explicit `--toleration '*'` into the same in-memory value. Validators like
// inference-perf that want to mirror the target node's taints by default
// must distinguish "operator opted into tolerate-all" from "operator said
// nothing". Returning nil here when neither CLI nor config set the field
// keeps the env var unset, so the inner validator context sees nil. The live
// snapshot path consumes that same nil as its signal to apply the agent's
// tolerate-all default at the Job projection boundary.
func resolveValidateTolerations(cmd *cli.Command, opts aicr.ValidateSettings) ([]corev1.Toleration, error) {
	if cmd.IsSet("toleration") {
		tols, err := snapshotter.ParseTolerations(cmd.StringSlice("toleration"))
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "invalid toleration", err)
		}
		if opts.Tolerations != nil {
			slog.Info("CLI flag overriding config value", "flag", "toleration",
				"config", opts.Tolerations, "override", tols)
		}
		return tols, nil
	}
	return opts.Tolerations, nil
}

// toAgentConfig projects the validate command's resolved flags onto the
// facade AgentConfig that Client.CollectSnapshot consumes. Privileged is
// unconditional here: the validation snapshot needs the GPU and SystemD
// collectors, which do not work in restricted mode. RunID forwards the
// single id parseValidateAgentConfig's caller generated for this whole
// `aicr validate` invocation, so the live-capture agent's Job/RBAC share it
// with the validator Jobs runValidation deploys — one RunID per command,
// per ADR-020, instead of the agent falling back to its own default.
func (c *validateAgentConfig) toAgentConfig() *aicr.AgentConfig {
	return &aicr.AgentConfig{
		Kubeconfig:         c.kubeconfig,
		Namespace:          c.namespace,
		Image:              c.image,
		ImagePullSecrets:   c.imagePullSecrets,
		JobName:            c.jobName,
		ServiceAccountName: c.serviceAccountName,
		NodeSelector:       c.nodeSelector,
		Tolerations:        c.tolerations,
		Timeout:            c.timeout,
		Cleanup:            c.cleanup,
		Debug:              c.debug,
		Privileged:         true,
		RequireGPU:         c.requireGPU,
		AKSGPUPoolsPath:    c.aksGPUPoolsPath,
		GKEGPUPoolsPath:    c.gkeGPUPoolsPath,
		RunID:              c.runID,
		NameBase:           validateNameBase,
		OKEAddonsPath:      c.okeAddonsPath,
	}
}

// deployAgentForValidation deploys an agent to capture a snapshot and returns the Snapshot.
// The agent deployer ensures the namespace itself (ensureNamespace, with the
// managed-by label, unless --service-account-name names an existing
// ServiceAccount) using the same explicit kubeconfig (#1787), so no
// pre-create happens here — deployAndWaitForResult's up-front pool-file
// projection must run before ANY cluster mutation so a malformed
// --aks-gpu-pools file fails without side effects.
//
// Collection runs through the same Client.CollectSnapshot that `aicr snapshot`
// uses, rather than a second hand-rolled snapshotter.AgentConfig, so the facade
// mirror is exercised here too. Output is left empty: validate consumes the
// snapshot in memory and never writes it out.
func deployAgentForValidation(ctx context.Context, client *aicr.Client, cfg *validateAgentConfig) (*aicr.Snapshot, error) {
	snap, err := client.CollectSnapshot(ctx, cfg.toAgentConfig())
	if err != nil {
		// PropagateOrWrap: a structured error (e.g. ErrCodeInvalidRequest
		// from a malformed --aks-gpu-pools file) keeps its code.
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to capture snapshot")
	}

	// Returned in the facade shape rather than unwrapped: both snapshot
	// sources in this command now produce *aicr.Snapshot, so nothing
	// downstream has to convert. Unwrapping here and re-wrapping at the
	// ValidateState call also discarded Snapshot.Raw.
	return snap, nil
}

// requestedPhases returns the phases the run requested, in the facade's Phase
// type. It is empty when --phase is unset, and the facade resolves the
// default.
func requestedPhases(cfg validationConfig) []aicr.Phase {
	return facadePhases(cfg.phases)
}

// facadePhases converts resolved validator phases into the facade's Phase
// type. Shared by the skip-list preflight and the validation run so the two
// cannot disagree about which phases they are talking about.
func facadePhases(phases []validator.Phase) []aicr.Phase {
	out := make([]aicr.Phase, len(phases))
	for i, p := range phases {
		out[i] = aicr.Phase(p)
	}
	return out
}

// logValidationModeBanner makes it explicit whether this run touches a live
// cluster (issue #1383). --no-cluster is an offline dry-run that reports checks
// as skipped; otherwise validation deploys validator Jobs against the active
// kube-context.
func logValidationModeBanner(noCluster bool) {
	if noCluster {
		slog.Info("validating in --no-cluster mode — offline dry-run; checks are reported as skipped, no cluster is contacted")
		return
	}
	slog.Info("validating against the live cluster — validator Jobs will be deployed to the active kube-context")
}

// runSkipCheckPreflight rejects an unusable --skip-check list against the
// recipe's own check catalog. Split out of the Action closure so the guard can
// be read (and length-budgeted) independently, as validateFlagCombinations is.
//
// Phases are passed only when a subset was requested, matching runValidation,
// because an empty selection means "all phases" on both sides: the preflight
// must judge the same phase set the run will execute, or it would reject a list
// the run would have accepted (or accept one it would not).
func runSkipCheckPreflight(
	ctx context.Context,
	client *aicr.Client,
	rec *aicr.RecipeResult,
	phases []validator.Phase,
	skipChecks []string,
) error {

	opts := []aicr.ValidateOption{aicr.WithValidationSkipChecks(skipChecks...)}
	if len(phases) > 0 {
		opts = append(opts, aicr.WithValidationPhases(facadePhases(phases)...))
	}
	return client.PreflightSkipChecks(ctx, rec, opts...)
}

// resolveValidatorServiceAccount resolves --validator-service-account-name
// (flag over config) and, when one is named, verifies it before the
// live-capture branch creates the snapshot agent's Job and RBAC, for the same
// reason runSkipCheckPreflight runs early. ValidateState repeats the check for
// callers that reach it directly.
func resolveValidatorServiceAccount(
	ctx context.Context,
	cmd *cli.Command,
	client *aicr.Client,
	opts aicr.ValidateSettings,
	kubeconfig, namespace string,
	noCluster bool,
) (string, error) {

	name := stringFlagOrConfig(cmd, flagValidatorSA, opts.ValidatorServiceAccountName)
	err := client.PreflightValidatorServiceAccount(ctx,
		aicr.WithValidationKubeconfig(kubeconfig),
		aicr.WithValidationNamespace(namespace),
		aicr.WithValidationNoCluster(noCluster),
		aicr.WithValidatorServiceAccountName(name),
	)
	return name, err
}

// warnGPUNodeLabelsMissing warns when the live snapshot saw GPU hardware but no
// node carried nvidia.com/gpu.product. The checks wait for the GPU stack and
// read the live cluster, but the snapshot is fixed at capture: its fingerprint,
// any attestation built from it, and readiness constraints on GPU-node labels
// would describe a cluster whose GPU stack had not finished labeling it.
// Advisory only, as a cluster validated before its GPU stack is deployed
// produces the same pairing.
func warnGPUNodeLabelsMissing(snap *aicr.Snapshot) {
	if !snap.GPUNodeLabelsMissing() {
		return
	}
	slog.Warn("snapshot found GPU hardware but no node labeled nvidia.com/gpu.product; its fingerprint records gpuNodeCount 0",
		slog.String("hint", "if the GPU stack was just installed, wait until every node that runs GPU workloads carries nvidia.com/gpu.product, then re-run"))
}

// warnRetainedValidatorBinding warns that --no-cleanup leaves the per-run
// cluster-admin ClusterRoleBinding in place. A run using an existing validator
// ServiceAccount created no binding, so it has none to warn about.
func warnRetainedValidatorBinding(shared validateSharedResolved, validatorSA string) {
	if !shared.noCleanup || validatorSA != "" {
		return
	}
	slog.Warn("--no-cleanup: cluster-admin ClusterRoleBinding will remain active after validation",
		"namespace", shared.namespace,
		"bindingSelector", "app.kubernetes.io/name=aicr-validator",
		"cleanupHint", "kubectl delete clusterrolebinding -l app.kubernetes.io/name=aicr-validator")
}

// flagBundle names the bundle that deployed the recipe being validated.
const flagBundle = "bundle"

// flagEnvironment records the cluster a scale run is measured on, and
// flagScaleRunnerNodeSelector places the scale runner pod. Both are scale-only
// and rejected for any other phase selection.
const (
	flagEnvironment             = "environment"
	flagScaleRunnerNodeSelector = "scale-runner-node-selector"
)

// The provider projections a live capture folds into the snapshot. Named
// because three commands and the ignored-projection notices all spell them.
// answerYes is the affirmative at a confirmation prompt. It is the same
// text as flagAssumeYes and a different thing: one is a flag name.
const answerYes = "yes"

const (
	flagAKSGPUPools = "aks-gpu-pools"
	flagOKEAddons   = "oke-addons"
	flagGKEGPUPools = "gke-gpu-pools"
)

// validationConfig holds all parameters for a validation run.
type validationConfig struct {
	// Input
	phases []validator.Phase

	// scale carries the scale phase's own inputs (--environment,
	// --scale-runner-node-selector). Populated only for a scale-only run,
	// which every other selection is rejected for; runValidation routes such
	// a run to Client.ValidateScale, which is where they are read.
	scale scaleRunOptions

	// skipChecks names checks to withhold from every phase that runs
	// (--skip-check / spec.validate.execution.skipChecks). Empty runs every
	// check the recipe declares.
	skipChecks []string

	// bundleDir is the bundle that deployed the recipe (--bundle). Empty
	// validates without one.
	bundleDir string

	// runID is generated once, up front, for the whole `aicr validate`
	// invocation (see validateCmd's Action) and reused here instead of a
	// second v1.GenerateRunID() call. Sharing one ID keeps names, labels,
	// logs, and cleanup hints correlated to a single command instead of
	// fragmenting across an agent-side ID and a validator-side one.
	runID string

	// Kubeconfig path; propagated to ConfigMap reads/writes so a single
	// validate invocation can target a non-default cluster end-to-end.
	kubeconfig string

	// Output
	output    string
	outFormat serializer.Format

	// Validator deployment
	validationNamespace string
	cleanup             bool
	imagePullSecrets    []string
	noCluster           bool

	// validatorServiceAccountName names an existing ServiceAccount the
	// validator Jobs run as; empty keeps per-run RBAC.
	validatorServiceAccountName string

	// Scheduling
	nodeSelector map[string]string
	tolerations  []corev1.Toleration

	// Image overrides
	imageRegistryOverride string
	imageTagOverride      string

	// Behavior
	failOnError bool
	failFast    bool
	// strictResults applies the ADR-034 rule to the exit.
	// strictResultsExplicit is set when the flag or the config chose a value,
	// which silences the notice.
	strictResults         bool
	strictResultsExplicit bool

	// Evidence
	evidenceDir string
	// cncfSubmission marks a submission run: evidenceDir is rendered after
	// the phases ran and the requirement aggregation is added to the
	// per-check exit rule (CNCFRequirementAggregate.Outcome). The flag guard
	// makes it and evidenceDir imply each other; runValidation branches on it.
	cncfSubmission bool
	// cncfNotApplicable is spec.validate.evidence.cncf.notApplicable, the
	// conditional MUSTs declared not applicable with their justifications.
	cncfNotApplicable map[string]string
	// cncfDocumented is spec.validate.evidence.cncf.documented, the
	// requirements the run may only observe, attested by documentation.
	cncfDocumented map[string]aicr.CNCFDocumentation
	// cncfVendor is spec.validate.evidence.cncf.vendor, the PRODUCT.yaml
	// metadata; required for a submission run and refused up front otherwise.
	cncfVendor *aicr.CNCFVendor
	// cncfConformanceVersion is spec.validate.evidence.cncf.conformanceVersion,
	// the explicit checklist; empty follows the cluster's minor exactly.
	cncfConformanceVersion string

	// Recipe-evidence bundle config; nil disables --emit-attestation work.
	evidence *recipeEvidenceConfig

	// imageRefs receives the pushed evidence bundle's digest; nil when
	// --image-refs is unset.
	imageRefs *imageRefsTarget
}

// validationCancellationBudget covers the shared phase cleanup window, the pod
// termination wait that keeps per-run RBAC alive through the validator pod's
// SIGTERM grace, and the separate privileged RBAC/data teardown window
// (125s: 2x30s + 60s grace + 5s margin). Partial output cannot renew it. A
// Job running the CLI gives its pod a termination grace above it
// (defaults.ValidateJobTerminationGrace).
const validationCancellationBudget = defaults.ValidationCancellationBudget

type validationCancellation struct {
	deadline time.Time
	done     chan struct{}
	stop     func() bool
}

func observeValidationCancellation(ctx context.Context, now func() time.Time) *validationCancellation {
	c := &validationCancellation{done: make(chan struct{})}
	c.stop = context.AfterFunc(ctx, func() {
		c.deadline = now().Add(validationCancellationBudget)
		close(c.done)
	})
	return c
}

// release stops a pending callback or joins one already started. Closing done
// on the stopped path also makes repeated release safe.
func (c *validationCancellation) release() {
	if c.stop() {
		close(c.done)
	} else {
		<-c.done
	}
}

func (c *validationCancellation) outputContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(defaults.K8sCleanupTimeout)
	if ctx.Err() != nil {
		// Cancellation can precede callback startup; join before reading its
		// deadline rather than granting output a new cleanup window.
		<-c.done
		if c.deadline.Before(deadline) {
			deadline = c.deadline
		}
	}
	return context.WithDeadline(context.WithoutCancel(ctx), deadline)
}

// runValidation runs validation using the container-per-validator engine.
//
// The validator run is driven through the aicr.Client facade (ValidateState),
// which owns the per-command DataProvider. Report merging and recipe-evidence
// emission also go through the facade (Client.CombinedReport /
// Client.EmitRecipeEvidence), so the catalog resolves against the Client's
// source and no internal validator types are reconstructed CLI-side.
func runValidation(
	ctx context.Context,
	client *aicr.Client,
	rec *aicr.RecipeResult,
	snap *aicr.Snapshot,
	cfg validationConfig,
) error {

	cancellation := observeValidationCancellation(ctx, time.Now)
	defer cancellation.release()

	slog.Info("running validation", "phases", cfg.phases)

	// Two submission pre-flights run here, with the snapshot loaded or
	// captured and before any validator Job: the cluster's Kubernetes minor
	// must match a carried checklist exactly unless
	// spec.validate.evidence.cncf.conformanceVersion names one (a submission
	// certifies one minor; the write repeats the check as the backstop), and
	// the recipe's conformance checks must be able to establish every
	// applicable MUST. Both fail in seconds where the verdict after the run
	// would fail in minutes.
	if err := cncfSubmissionPreflight(client, snap, cfg); err != nil {
		return err
	}
	if err := cncfRecipeCoveragePreflight(client, rec, snap, cfg); err != nil {
		return err
	}

	// Generated once CLI-side, before either snapshot source ran (see
	// validateCmd's Action), rather than letting the validator auto-generate
	// it internally: the no-cleanup debug log below needs to surface the
	// same ID the validator stamps on its Jobs/RBAC so an operator can
	// locate the kept resources. Passing it via WithValidationRunID keeps
	// that value in our hands.
	runID := cfg.runID

	// Translate the resolved CLI values into facade ValidateOptions. These
	// mirror the validator.With* options the direct invocation used to set;
	// ValidateState applies them plus the Client's own DataProvider. Cleanup,
	// namespace, etc. are always set (matching the old unconditional
	// validator.With* calls); the image/commit overrides are passed verbatim
	// (empty string is the validator's "unset" sentinel).
	opts := []aicr.ValidateOption{
		// Thread the CLI's resolved kubeconfig so every validator-engine
		// operation (namespace, RBAC, input/result ConfigMaps, validator
		// Jobs, watches, cleanup) targets the same cluster as artifact I/O
		// (#1787). Empty keeps default discovery — the facade skips the
		// option entirely on "".
		aicr.WithValidationKubeconfig(cfg.kubeconfig),
		aicr.WithValidationNamespace(cfg.validationNamespace),
		aicr.WithValidationRunID(runID),
		aicr.WithValidationCleanup(cfg.cleanup),
		aicr.WithValidationImagePullSecrets(cfg.imagePullSecrets),
		aicr.WithValidationNoCluster(cfg.noCluster),
		aicr.WithValidationTolerations(cfg.tolerations),
		aicr.WithValidationNodeSelector(cfg.nodeSelector),
		aicr.WithValidationCommit(commit),
		aicr.WithValidationImageRegistryOverride(cfg.imageRegistryOverride),
		aicr.WithValidationImageTagOverride(cfg.imageTagOverride),
		// Uncap the facade-level validation deadline (0 = no cap) so an
		// all-phase run isn't cut short by ValidationOperationTimeout — the
		// per-validator timeouts (incl. the 65m inference-perf check) govern,
		// matching the pre-facade CLI behavior. WithValidationTolerations
		// above is always passed (even when resolved tolerations are nil) so
		// the override always clears the validator's default tolerate-all.
		aicr.WithValidationTimeout(0),
		aicr.WithValidationFailFast(cfg.failFast),
		aicr.WithValidatorServiceAccountName(cfg.validatorServiceAccountName),
	}
	// Pass phases only when explicitly selected. cfg.phases is nil when the
	// user requested all phases (or used the "all" wildcard), and
	// WithValidationPhases(nil...) would be a no-op anyway — but keeping the
	// option off the slice preserves the exact "run all phases" default path.
	if len(cfg.phases) > 0 {
		opts = append(opts, aicr.WithValidationPhases(facadePhases(cfg.phases)...))
	}
	// Same shape as phases: pass the option only when there is something to
	// say, so the default path stays exactly the one that existed before the
	// knob did.
	if len(cfg.skipChecks) > 0 {
		opts = append(opts, aicr.WithValidationSkipChecks(cfg.skipChecks...))
	}
	if cfg.bundleDir != "" {
		opts = append(opts, aicr.WithValidationBundle(cfg.bundleDir))
	}

	results, validationErr := runValidationPhases(ctx, client, rec, snap, cfg, opts)
	return finishValidation(ctx, cancellation, client, rec, snap, cfg, results, validationErr)
}

// runValidationPhases runs the selected phases through the facade and returns
// their results in the shape finishValidation consumes.
//
// A scale-only run goes to Client.ValidateScale instead of ValidateState: the
// phase reads no snapshot, so there is none to hand ValidateState, which
// rejects a nil one. Everything downstream of here is shared: one phase
// result is a one-element slice, and the merged report, the output file and
// the exit rule are the same for both.
func runValidationPhases(
	ctx context.Context,
	client *aicr.Client,
	rec *aicr.RecipeResult,
	snap *aicr.Snapshot,
	cfg validationConfig,
	opts []aicr.ValidateOption,
) ([]*aicr.PhaseResult, error) {

	if !isScaleOnly(cfg.phases) {
		return client.ValidateState(ctx, rec, snap, opts...)
	}
	result, err := client.ValidateScale(ctx, rec, append(opts, cfg.scale.options()...)...)
	if result == nil {
		// The result travels with an interruption error: a partial scale
		// report is the only record of what the run did to the cluster, so it
		// is dropped only when there is none.
		return nil, err
	}
	return []*aicr.PhaseResult{result}, err
}

// isValidationInterruption reports whether a ValidateState error is an operator
// interruption, including one whose privileged RBAC revocation also failed.
// Only those errors carry partial results that the CLI persists as CTRF output.
func isValidationInterruption(err error) bool {
	return stderrors.Is(err, context.Canceled) || stderrors.Is(err, errors.New(errors.ErrCodeCanceled, ""))
}

// newOutputWriter is a variable only so tests can expire the partial-output
// budget after the writer has created (and truncated) a file output.
var newOutputWriter = serializer.NewFileWriterOrStdoutWithKubeconfig

// logCleanupDisabled tells the operator which validator resources a
// --cleanup=false run kept and how to inspect and remove them.
func logCleanupDisabled(cfg validationConfig) {
	kept := "Jobs and RBAC"
	if cfg.validatorServiceAccountName != "" {
		kept = "Jobs and ConfigMaps"
	}
	slog.Info("cleanup disabled - validator "+kept+" kept for debugging",
		"namespace", cfg.validationNamespace,
		"runID", cfg.runID)
	slog.Info("to inspect Job logs: kubectl logs -l " + labels.RunID + "=" + cfg.runID + " -n " + cfg.validationNamespace)
	slog.Info("to list Jobs: kubectl get jobs -n " + cfg.validationNamespace)
	slog.Info("to cleanup manually: kubectl delete jobs -l app.kubernetes.io/name=aicr -n " + cfg.validationNamespace)
}

// logPhaseResults logs one summary line per phase and reports whether any phase
// has a failing status. The skipped count is printed alongside the status
// because a phase can report passed while several of its checks never ran:
// --skip-check withholds them deliberately, and an operator reading only
// "status=passed" would have no way to see that from here.
func logPhaseResults(results []*aicr.PhaseResult) bool {
	anyFailed := false
	for _, pr := range results {
		skipped := 0
		if pr.Report != nil {
			skipped = pr.Report.Results.Summary.Skipped
		}
		slog.Info("phase result",
			"phase", pr.Phase,
			"status", pr.Status,
			"skipped", skipped,
			"duration", pr.Duration)
		if ctrf.IsFailingStatus(pr.Status) {
			anyFailed = true
		}
	}
	return anyFailed
}

func finishValidation(
	ctx context.Context,
	cancellation *validationCancellation,
	client *aicr.Client,
	rec *aicr.RecipeResult,
	snap *aicr.Snapshot,
	cfg validationConfig,
	results []*aicr.PhaseResult,
	validationErr error,
) error {

	interrupted := isValidationInterruption(validationErr)
	if validationErr != nil && (len(results) == 0 || !interrupted) {
		msg := "validation failed"
		if interrupted {
			msg = "validation interrupted"
		}
		return errors.PropagateOrWrap(validationErr, errors.ErrCodeInternal, msg)
	}
	if validationErr != nil {
		// Persist partial output, but never continue signing/pushing evidence
		// after cancellation or replace the interruption with an output error.
		// The budget is checked only before the writer exists: creating a file
		// output truncates it, so abandoning it afterwards would leave it empty.
		outputCtx, cancel := cancellation.outputContext(ctx)
		defer cancel()
		ctx = outputCtx
		if ctx.Err() != nil {
			slog.Warn("partial CTRF output budget exhausted", "error", ctx.Err())
			return validationErr
		}
	}

	// Merge the per-phase CTRF reports into a single combined report via the
	// facade, so a library/server caller of ValidateState produces the same
	// combined document without reimplementing the merge.
	combined, combineErr := client.CombinedReport(rec, requestedPhases(cfg), results)
	if combineErr != nil {
		if validationErr != nil {
			slog.Warn("failed to build partial CTRF report", "error", combineErr)
			return validationErr
		}
		return errors.Wrap(errors.ErrCodeInternal, "failed to build combined CTRF report", combineErr)
	}

	// Serialize combined report; thread kubeconfig so ConfigMap writes
	// target the same cluster used for snapshot/recipe reads.
	ser, serErr := newOutputWriter(cfg.outFormat, cfg.output, cfg.kubeconfig)
	if serErr != nil {
		if validationErr != nil {
			slog.Warn("failed to create partial CTRF writer", "error", serErr)
			return validationErr
		}
		return errors.Wrap(errors.ErrCodeInternal, "failed to create output writer", serErr)
	}
	defer func() {
		if closer, ok := ser.(interface{ Close() error }); ok {
			if closeErr := closer.Close(); closeErr != nil {
				slog.Warn("failed to close serializer", "error", closeErr)
			}
		}
	}()

	if writeErr := ser.Serialize(ctx, combined); writeErr != nil {
		if validationErr != nil {
			slog.Warn("failed to serialize partial CTRF report", "error", writeErr)
			return validationErr
		}
		return errors.Wrap(errors.ErrCodeInternal, "failed to serialize CTRF report", writeErr)
	}

	anyFailed := logPhaseResults(results)
	logOutcomeSummary(combined)

	if !cfg.cleanup {
		logCleanupDisabled(cfg)
	}

	if validationErr != nil {
		return validationErr
	}

	// Write the submission directory when requested. The checklist version
	// is the cluster's exact Kubernetes minor, which the pre-flight above
	// already required a carried checklist for, or the one
	// spec.validate.evidence.cncf.conformanceVersion names; the write refuses
	// an uncarried minor again as the backstop, and the README records the
	// checklist used and whether it was named explicitly.
	//
	// The exit rule of a submission run is CNCFRequirementAggregate.Outcome,
	// shared with the SDK: a failed or crashed check fails the run as it does
	// without the flag (conformance checks with no requirement mapping, such
	// as platform-health, are visible only to that rule), and an applicable
	// MUST that is not established fails it on top (ADR-007 amendment,
	// decision 2). The directory itself is complete only when that verdict
	// is clean and the pinned upstream validator accepted it; otherwise the
	// staged copy is kept beside the requested path. A write, redaction or
	// validator error, like that outcome, is held until the attestation
	// below has been emitted: the two evidence kinds are independent
	// pipelines over the same run, and a failed submission must not cost the
	// run its signed recipe-evidence bundle.
	var renderErr error
	// outcome is CNCFRequirementAggregate.Outcome once the directory was
	// written; decided marks that it was computed, since nil is a valid
	// outcome.
	var outcome error
	var decided bool
	var checklistVersion string
	if cfg.cncfSubmission {
		opts := aicr.CNCFSubmissionOptions{
			ConformanceVersion: cfg.cncfConformanceVersion,
			KubernetesVersion:  snap.KubernetesVersion(),
			NotApplicable:      cfg.cncfNotApplicable,
			Documented:         cfg.cncfDocumented,
			Commit:             commit,
		}
		if cfg.cncfVendor != nil {
			opts.Vendor = *cfg.cncfVendor
		}
		res, err := client.WriteCNCFSubmission(ctx, combined, cfg.evidenceDir, snap, rec, opts)
		checklistVersion = submissionChecklistVersion(res)
		switch {
		case err != nil:
			renderErr = err
			logSubmissionFailure(err, cfg.evidenceDir)
		case res.Complete:
			slog.Info("CNCF submission directory written and accepted by the upstream validator",
				"dir", res.Dir, "kubernetesVersion", opts.KubernetesVersion, "checklist", res.Aggregate.Version)
			logValidatorOutput(res.ValidatorOutput)
			logRequirementAggregate(res.Aggregate)
			outcome, decided = res.Aggregate.Outcome(combined, cfg.failOnError), true
		default:
			slog.Warn("CNCF submission directory is incomplete; the staged copy is kept and nothing was written to the requested path",
				"staged", res.Dir, "requested", cfg.evidenceDir)
			logRequirementAggregate(res.Aggregate)
			outcome, decided = res.Aggregate.Outcome(combined, cfg.failOnError), true
		}
	}

	// Emit even on failure: failed runs document hardware-specific limits.
	// The facade (Client.EmitRecipeEvidence) owns the facade→internal
	// PhaseResult conversion, catalog load (against this Client's data
	// source), and attestation.Emit; the CLI shim only adds the interactive
	// signing-disclosure prompt.
	if cfg.evidence != nil {
		emission, err := emitRecipeEvidence(ctx, client, rec, snap, results, requestedPhases(cfg), cfg.evidence,
			evidenceRunSettings{
				failFast:         cfg.failFast,
				failOnError:      cfg.failOnError,
				strictResults:    cfg.strictResults,
				checklistVersion: checklistVersion,
			})
		if err != nil {
			return err
		}
		if err := writeEvidenceImageRefs(ctx, cfg.imageRefs, emission); err != nil {
			return err
		}
	}

	return strictExit(cfg, combined, validationExit(decided, outcome, cfg.failOnError && anyFailed, renderErr))
}

// submissionChecklistVersion returns the checklist version a CNCF submission
// was rendered for, or "" when the write produced no aggregate.
func submissionChecklistVersion(res *aicr.CNCFSubmissionResult) string {
	if res == nil || res.Aggregate == nil {
		return ""
	}
	return string(res.Aggregate.Version)
}

// reportOutcome returns the outcome a combined report carries, or nil.
func reportOutcome(report *ctrf.Report) *ctrf.Outcome {
	if report == nil || report.Results.Environment == nil || report.Results.Environment.Extra == nil {
		return nil
	}
	return report.Results.Environment.Extra.Outcome
}

// logOutcomeSummary logs the report's verdict and each requested phase's state.
func logOutcomeSummary(report *ctrf.Report) {
	o := reportOutcome(report)
	if o == nil {
		return
	}
	attrs := []any{"verdict", o.Verdict}
	for _, p := range o.Phases {
		attrs = append(attrs, p.Phase, p.State)
	}
	slog.Info("validation outcome", attrs...)
}

// strictExit applies strict results to the exit the run would otherwise have.
// An existing exit error always stands. With strict results unset, a clean run
// the rule would fail is only warned about.
func strictExit(cfg validationConfig, combined *ctrf.Report, exitErr error) error {
	strictErr := aicr.StrictResultsError(combined)
	if strictErr == nil {
		return exitErr
	}
	// An error without findings (no outcome) is logged by its message.
	var findings any = strictErr.Error()
	if se, ok := stderrors.AsType[*errors.StructuredError](strictErr); ok {
		findings = se.Message
		if f, found := se.Context["findings"]; found {
			findings = f
		}
	}

	if cfg.strictResults {
		if exitErr == nil {
			return strictErr
		}
		slog.Warn("strict results also failed; the run's own exit error stands", "findings", findings)
		return exitErr
	}

	o := reportOutcome(combined)
	if o == nil || cfg.strictResultsExplicit || exitErr != nil || cfg.noCluster || !cfg.failOnError {
		return exitErr
	}
	slog.Warn("this run would fail under --strict-results, which becomes the default in v2.0.0; "+
		"pass --strict-results=false to keep today's rule",
		"verdict", o.Verdict, "findings", findings)
	return nil
}

// resolveStrictResults returns the strict-results choice (flag over config) and
// whether either one made it.
func resolveStrictResults(cmd *cli.Command, input aicr.ValidateInputOptions) (strict, explicit bool) {
	strict = boolFlagOrConfig(cmd, "strict-results", derefBoolOr(input.StrictResults, false))
	explicit = cmd.IsSet("strict-results") || input.StrictResults != nil
	return strict, explicit
}

// resolveExitRules returns a validationConfig holding the fields that decide
// the run's exit, for the caller to complete. It rejects the combinations
// validateStrictResults does.
func resolveExitRules(cmd *cli.Command, input aicr.ValidateInputOptions, noCluster bool) (validationConfig, error) {
	cfg := validationConfig{
		noCluster:   noCluster,
		failOnError: boolFlagOrConfig(cmd, "fail-on-error", derefBoolOr(input.FailOnError, true)),
	}
	cfg.strictResults, cfg.strictResultsExplicit = resolveStrictResults(cmd, input)
	if err := validateStrictResults(cfg.strictResults, cfg.noCluster, cfg.failOnError); err != nil {
		return validationConfig{}, err
	}
	return cfg, nil
}

// validateStrictResults rejects the combinations under which strict results
// cannot decide the exit.
func validateStrictResults(strict, noCluster, failOnError bool) error {
	switch {
	case !strict:
		return nil
	case noCluster:
		return errors.New(errors.ErrCodeInvalidRequest,
			"--strict-results (spec.validate.execution.strictResults) cannot be used with "+
				"--no-cluster (spec.validate.execution.noCluster): no check runs")
	case !failOnError:
		return errors.New(errors.ErrCodeInvalidRequest,
			"--strict-results (spec.validate.execution.strictResults) cannot be used with "+
				"--fail-on-error=false (spec.validate.execution.failOnError: false)")
	}
	return nil
}

// validationExit picks the run's exit error. A submission run whose
// directory was written, complete or not, is decided by
// CNCFRequirementAggregate.Outcome alone: it already applied the per-check
// rule to the same merged report, so wrapping it again with the phase-level
// failure would repeat the message. Every other run, including a submission
// run whose write, redaction or validator gate failed, goes through
// runOutcome.
func validationExit(decided bool, outcome error, checksFailed bool, renderErr error) error {
	if decided {
		return outcome
	}
	return runOutcome(checksFailed, renderErr)
}

// runOutcome combines a per-check failure with a submission-stage error, the
// write, redaction or upstream validator failing before any outcome was
// computed. When both are present the submission error is wrapped with the
// per-check context under its own classified code (a run canceled by the
// operator stays CANCELED, a timed-out one stays TIMEOUT, a validator that
// could not start stays SERVICE_UNAVAILABLE), so the exit code follows the
// cause rather than the context; a plain error falls back to INTERNAL.
func runOutcome(checksFailed bool, submissionErr error) error {
	switch {
	case submissionErr != nil && checksFailed:
		code := errors.ErrCodeInternal
		if se, ok := stderrors.AsType[*errors.StructuredError](submissionErr); ok && se.Code != "" {
			code = se.Code
		}
		return errors.Wrap(code,
			"validation failed: one or more phases did not pass, and the CNCF submission failed", submissionErr)
	case submissionErr != nil:
		return submissionErr
	case checksFailed:
		return errors.New(errors.ErrCodeInternal, "validation failed: one or more phases did not pass")
	}
	return nil
}

// logSubmissionFailure reports a submission that was not promoted. When the
// error carries the staged directory (the redaction pass had completed), the
// operator is told where the redacted copy is and that the next run exits 2
// until it is removed; otherwise nothing was kept.
func logSubmissionFailure(err error, requested string) {
	if staged := stagedSubmissionDir(err); staged != "" {
		slog.Error("CNCF submission not promoted; the staged copy is kept for inspection and must be removed before the next run",
			"error", err, "staged", staged, "requested", requested)
		return
	}
	slog.Error("CNCF submission directory not written; nothing was kept", "error", err, "requested", requested)
}

// stagedSubmissionDir returns the staged directory an error carries under
// aicr.CNCFStagedDirContextKey, or "".
func stagedSubmissionDir(err error) string {
	se, ok := stderrors.AsType[*errors.StructuredError](err)
	if !ok {
		return ""
	}
	staged, _ := se.Context[aicr.CNCFStagedDirContextKey].(string)
	return staged
}

// logValidatorOutput relays the upstream validator's report line by line,
// warnings included, so an operator sees what the reviewer will.
func logValidatorOutput(output string) {
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			slog.Info("upstream validator: " + line)
		}
	}
}

func validateCmdFlags() []cli.Flag {
	flags := []cli.Flag{
		&cli.StringFlag{
			Name:    cmdNameRecipe,
			Aliases: []string{"r"},
			Usage: `Path/URI to recipe file containing constraints to validate.
	Supports: file paths, HTTP/HTTPS URLs, or ConfigMap URIs (cm://namespace/name).`,
			Category: catInput,
		},
		&cli.StringFlag{
			Name:    cmdNameSnapshot,
			Aliases: []string{"s"},
			Usage: `Path/URI to snapshot file containing actual system measurements.
	Supports: file paths, HTTP/HTTPS URLs, or ConfigMap URIs (cm://namespace/name).
	If not provided, an agent will be deployed to capture a fresh snapshot.
	--phase scale reads no snapshot: a value is ignored and none is captured.`,
			Category: catInput,
		},
		&cli.StringFlag{
			Name: flagBundle,
			Usage: `Directory of the bundle, as aicr bundle wrote it, that deployed the recipe.
	The secondary-network-attachment check then probes the networks that bundle's
	deployer rendered. For a Flux bundle that is the rendering with the chart
	version and namespace the bundle records; without --bundle, a templated network
	manifest is only compared across guessed values. For OCI output, pass the
	./bundle directory aicr bundle stages, not the oci-layout: directory.
	A directory that is not a bundle fails every run, --no-cluster included.
	A cluster run also fails when the bundle leaves out a component, or a Flux
	bundle builds no chart, for a manifest that declares a secondary network.`,
			Category: catInput,
		},
		&cli.StringSliceFlag{
			Name: "phase",
			Usage: `Validation phase(s) to run (can be repeated).
	Options: "deployment", "performance", "conformance", "scale", "all".
	Default: all phases except scale. Scale is an explicit opt-in: the recipe must
	declare validation.scale.checks, and it must be the only phase requested.
	Example: --phase deployment --phase conformance`,
			Category: catValidationControl,
		},
		&cli.StringSliceFlag{
			Name: "skip-check",
			Usage: `Check(s) to withhold from every phase that runs (can be repeated).
	For a caller that cannot satisfy a check the recipe declares, e.g. a lane
	deploying a subset of the recipe. Each named check is REPORTED as skipped,
	not dropped, so the report still accounts for it.
	Rejected before any validation resource is created when a name matches no
	check, or when the list would leave a requested phase with nothing to run.
	A cm:// recipe is read from the cluster first, so that form contacts the
	API server before the list is judged.
	Example: --skip-check gpu-operator-health --skip-check dra-support`,
			Category: catValidationControl,
		},
		&cli.StringFlag{
			Name: flagEnvironment,
			Usage: `Cluster a scale run is measured on, recorded verbatim in the report (--phase scale only).
	A live scale run is rejected without it: a scale claim is about a particular
	cluster, and a result that does not name one is evidence of nothing. One
	printable line, trimmed. --no-cluster measures nothing and may omit it, but
	validates a value it is given. Rejected for any other phase selection.
	Config key: spec.validate.scale.environment.
	Example: --environment "eks us-east-1 aicr-scale-lab"`,
			Category: catValidationControl,
		},
		&cli.StringSliceFlag{
			Name: flagScaleRunnerNodeSelector,
			Usage: `Confine the scale runner pod to nodes with these labels (format: key=value, can be repeated; --phase scale only).
	A hard requirement, not a preference: it exists to keep a disruptive runner
	off the nodes under test. It places the runner pod ALONE: the load a
	scenario generates is scheduled by the cluster, which is what makes the
	scenario a measurement of the cluster rather than of one node. A selector
	matching no node leaves the runner unschedulable, and the run reports that
	rather than working around it. Rejected for any other phase selection.
	Config key: spec.validate.scale.runnerNodeSelector.`,
			Category: catScheduling,
		},
		&cli.BoolFlag{
			Name:  "fail-on-error",
			Value: true,
			Usage: "Exit with non-zero status if any phase check reports failed or other " +
				"(crash/OOM/timeout). Does not affect the readiness pre-flight, which always " +
				"fails closed with exit 2 when a prerequisite constraint (e.g. K8s version) is not met, " +
				"nor the --cncf-submission verdict, which fails the run on an unestablished MUST regardless of this flag",
			Category: catValidationControl,
		},
		&cli.BoolFlag{
			Name:  "strict-results",
			Value: false,
			Usage: "Also exit non-zero when a requested phase is failed, indeterminate or incomplete, " +
				"is skipped although a check applies, or has an unexpected check. " +
				"Becomes the default in v2.0.0; pass --strict-results=false to keep today's rule. " +
				"Cannot be combined with --no-cluster or --fail-on-error=false",
			Category: catValidationControl,
		},
		&cli.BoolFlag{
			Name:     "fail-fast",
			Value:    false,
			Usage:    "Stop validation after the first phase that fails. By default all phases run and produce results.",
			Category: catValidationControl,
		},
		&cli.BoolFlag{
			Name:     "no-cluster",
			Usage:    "Run validation without cluster access (dry-run mode). Reports all checks as skipped.",
			Category: catValidationControl,
		},
		// Agent deployment flags (used when --snapshot is not provided)
		&cli.StringFlag{
			Name:     "namespace",
			Aliases:  []string{"n"},
			Usage:    "Kubernetes namespace for snapshot agent and validation Jobs",
			Sources:  cli.EnvVars("AICR_NAMESPACE"),
			Value:    defaults.ValidationNamespace,
			Category: catDeployment,
		},
		&cli.StringFlag{
			Name:     "image",
			Usage:    "Container image for snapshot agent",
			Sources:  cli.EnvVars("AICR_VALIDATOR_IMAGE"),
			Value:    defaultAgentImage(),
			Category: catAgentDeployment,
		},
		&cli.StringSliceFlag{
			Name:     "image-pull-secret",
			Usage:    "Secret name for pulling images from private registries (can be repeated)",
			Category: catAgentDeployment,
		},
		// Value stays at the released v1 defaults ("aicr-validate" and
		// "aicr"): they are what `--help` prints and what
		// testdata/cli-surface.golden pins. parseValidateAgentConfig reads
		// both with explicitStringFlagOrConfig, so an unset flag reaches the
		// agent as "" and validateNameBase supplies the prefix instead.
		&cli.StringFlag{
			Name:     "job-name",
			Usage:    "Job name prefix; the run ID is always appended",
			Value:    validateNameBase,
			Category: catAgentDeployment,
		},
		&cli.StringFlag{
			Name:     "service-account-name",
			Usage:    "ServiceAccount the live snapshot-capture agent runs as. Exact-if-exists: when a ServiceAccount of exactly this name already exists in --namespace it is used verbatim, and the agent leaves the namespace untouched and creates and deletes no RBAC for the run (generate its RBAC manifests with 'aicr snapshot --add-roles-to-service-account', then apply them yourself). The validator Jobs still apply the namespace unless --validator-service-account-name is set. Otherwise it is a name prefix and the run ID is appended. Leaving the flag unset is not the same as passing the default shown: an unset value is never probed for existence, and the agent's run-scoped names are derived from the \"aicr-validate\" base instead.",
			Value:    name,
			Category: catAgentDeployment,
		},
		&cli.StringFlag{
			Name:     flagValidatorSA,
			Usage:    "Existing ServiceAccount in --namespace that the validator Jobs run as, instead of a per-run ServiceAccount bound to cluster-admin. For the validator Jobs the run then creates and deletes no ServiceAccount or ClusterRoleBinding and does not apply the namespace, so the caller needs no permission to grant cluster-admin. An administrator must create the namespace and the ServiceAccount and bind it to the cluster-admin ClusterRole; the run verifies that binding and fails before creating anything when the ServiceAccount is missing, unbound, or cannot be checked. Without --snapshot, the snapshot-capture agent still creates or labels the namespace and creates its own RBAC unless --service-account-name names an existing ServiceAccount for it.",
			Category: catDeployment,
		},
		&cli.StringSliceFlag{
			Name:     "node-selector",
			Usage:    "Override GPU node selection for the live snapshot agent (when --snapshot is omitted) and inner validation workloads (format: key=value, can be repeated). Replaces platform-specific selectors on inner workloads (e.g., NCCL benchmark pods). Does not affect the validator orchestrator Job.",
			Category: catScheduling,
		},
		&cli.StringSliceFlag{
			Name:     "toleration",
			Usage:    "Override tolerations for the live snapshot agent (when --snapshot is omitted) and inner validation workloads (format: key=value:effect, can be repeated). When omitted, the snapshot agent tolerates all taints. Does not affect the validator orchestrator Job.",
			Category: catScheduling,
		},
		&cli.DurationFlag{
			Name:     "timeout",
			Usage:    "Timeout for waiting for Job completion",
			Value:    defaults.CLISnapshotTimeout,
			Category: catAgentDeployment,
		},
		&cli.BoolFlag{
			Name:     "no-cleanup",
			Usage:    "Skip removal of Job and RBAC resources on completion, and of the workload namespaces a check leaves behind when the run gives up waiting on it or its pod is killed (leaves the per-run validator cluster-admin binding active unless --validator-service-account-name is set)",
			Category: catAgentDeployment,
		},
		&cli.BoolFlag{
			Name:     "require-gpu",
			Sources:  cli.EnvVars("AICR_REQUIRE_GPU"),
			Usage:    "Request nvidia.com/gpu resource for the agent pod.",
			Category: catAgentDeployment,
		},
		&cli.StringFlag{
			Name:     flagOKEAddons,
			Usage:    "Path to an `oci ce cluster list-addons --cluster-id <cluster-ocid> --all --output json` dump on the local filesystem. When validate captures a live snapshot, the NvidiaGpuPlugin add-on's control-plane state is projected into the K8s oke-addons subtype so profile constraints recorded in OKE recipes can evaluate. The NvidiaNetworkOperator add-on is projected the same way into K8s.oke-addons.nvidia-network-operator, which OKE recipes that deploy network-operator require to be absent. The --all flag on the oci command is required. Without it, removed and non-ACTIVE add-ons are omitted from the dump and would read as absent instead of failing closed. Capturing with --page is not supported. A dump with opc-next-page set is rejected, but a final page alone looks like a complete list. Ignored when --snapshot supplies a pre-captured snapshot.",
			Sources:  cli.EnvVars("AICR_OKE_ADDONS_PATH"),
			Category: catAgentDeployment,
		},
		&cli.StringFlag{
			Name:     flagAKSGPUPools,
			Usage:    "Path to an `az aks nodepool list -o json` dump on the local filesystem. When validate captures a live snapshot, the GPU pools' gpuProfile.driver values are projected into the K8s aks-gpu-pools subtype (ADR-015 DD3) so profile constraints recorded in AKS recipes can evaluate. Ignored when --snapshot supplies a pre-captured snapshot.",
			Sources:  cli.EnvVars("AICR_AKS_GPU_POOLS_PATH"),
			Category: catAgentDeployment,
		},
		&cli.StringFlag{
			Name:     flagGKEGPUPools,
			Usage:    "Path to a `gcloud container node-pools list --cluster <cluster> --format=json` dump on the local filesystem. When validate captures a live snapshot, each GPU pool's gpuDriverInstallationConfig.gpuDriverVersion is projected into the K8s gke-gpu-pools subtype so profile constraints recorded in GKE recipes can evaluate. Ignored when --snapshot supplies a pre-captured snapshot.",
			Sources:  cli.EnvVars("AICR_GKE_GPU_POOLS_PATH"),
			Category: catAgentDeployment,
		},
	}
	flags = append(flags, validateEvidenceFlags()...)
	flags = append(flags, evidenceSigningFlags()...)
	return append(flags,
		configFlag(),
		dataFlag(),
		externalOnlyFlag(),
		withFlag(),
		outputFlag(),
		kubeconfigFlag(),
	)
}

// validateEvidenceFlags returns the --emit-attestation flag family: what to
// emit, where to push it, how much of it to ship, and the keyless-signing
// inputs. Split out of validateCmdFlags to keep that function under the
// funlen limit; the order here is the order the flags appear under the
// Evidence heading in `aicr validate --help`.
func validateEvidenceFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name: "evidence-dir",
			Usage: `Directory the CNCF AI Conformance submission directory is written to; it must be absent or empty.
	Requires --cncf-submission; the two flags require each other.`,
			Category: catEvidence,
		},
		&cli.BoolFlag{
			Name: "cncf-submission",
			Usage: `Also write the CNCF AI Conformance submission directory for this run into --evidence-dir.
	The run is the conformance phase as the recipe declares it: the same checks with the same verdicts
	as a run without this flag, rendered afterwards into PRODUCT.yaml, README.md, junit.xml, e2e.log and one
	evidence page per requirement a non-skipped check evidenced under evidence/, redacted in one pass, then
	checked by the pinned upstream validator (cncf/k8s-ai-conformance scripts/validate.go, which needs network
	access). The directory reaches --evidence-dir only when every applicable MUST is established and the
	validator accepts it; otherwise the staged copy stays at <evidence-dir>.incomplete for inspection.
	Requires --recipe, --evidence-dir, the conformance phase and spec.validate.evidence.cncf.vendor in --config;
	refused with --no-cluster and --skip-check.
	The exit status adds the requirement aggregation to the per-check rule: an applicable MUST that is not
	established fails the run regardless of --fail-on-error; the aggregation never fails it on a SHOULD.`,
			Category: catEvidence,
		},
		&cli.StringFlag{
			Name: "emit-attestation",
			Usage: `Directory to write a recipe-evidence attestation bundle (predicate v4; signed when --push is set, unless --no-sign).
	Produces summary-bundle/ and pointer.yaml suitable for copying to recipes/evidence/<recipe>/<source>/<digest>.yaml (see the emit 'copyTo' hint).
	The bundle is minimized by default (sensitive snapshot fields and CTRF logs removed); use --full to ship raw payloads.
	See ADR-007 (docs/design/007-recipe-evidence.md).`,
			Category: catEvidence,
		},
		&cli.BoolFlag{
			Name: flagFull,
			Usage: `Emit the full (unredacted) evidence bundle. By default the bundle is minimized:
	the snapshot is reduced to an allowlisted set of fields and per-test CTRF stdout/message are omitted,
	so node names, provider instance IDs, the node label/taint set, OS tuning, raw container logs, and
	workload image observations are withheld. --full restores the complete payloads, including Pod
	identities and full image references. The cryptographic verification story
	(predicate digests, manifest binding, signature) holds either way.`,
			Category: catEvidence,
		},
		&cli.BoolFlag{
			Name: flagAllowMutableValidatorTags,
			// Deliberately no Sources: an env var set once for a disposable run
			// would silently disable the gate for every later run in that shell
			// or CI job — the same "applied from habit" failure AICR_VALIDATOR_IMAGE_TAG
			// caused in #2873. Opting out must be argued per invocation.
			Usage: `Emit the attestation even when a validator image has a mutable tag and lacks a recorded digest or platform.
	Emission otherwise fails closed, because a moving tag (:edge, :latest) can later resolve to different validator
	code. An image a check ran is pinned by the digest its pod reported and the platform it printed, when both
	were recorded. Others need a digest-pinned ref, or an immutable tag (:vX.Y.Z, :sha-<commit>, :uat-<run-id>) on
	an image under ghcr.io/nvidia/aicr-validators/. The usual cause is a stale AICR_VALIDATOR_IMAGE_TAG override. Unset it before a
	conformance run rather than reaching for this flag. Reserve the flag for disposable evidence (a local demo, a
	side-loaded smoke lane). There is no environment-variable or config-file equivalent, so the opt-out must be
	passed per invocation.`,
			Category: catEvidence,
		},
		&cli.StringFlag{
			Name: "bom",
			Usage: `Path to a CycloneDX BOM (bom.cdx.json) to embed in the evidence bundle.
	Optional with --emit-attestation. When omitted, aicr synthesizes a
	recipe-bound BOM from the recipe's component refs, the recorded
	validator images (each at its recorded digest if it has one), and the
	cluster images observed in the snapshot. Pass an
	explicit path for an exhaustive BOM (e.g., produced by 'make bom').`,
			Category: catEvidence,
		},
		&cli.StringFlag{
			Name: flagPush,
			Usage: `OCI registry reference (e.g. ghcr.io/myorg/aicr-evidence) to push the signed summary bundle to.
	Sigstore keyless OIDC signing uses the same precedence chain as ` + "`aicr bundle --attest`" + `:
	--identity-token > COSIGN_IDENTITY_TOKEN env > GitHub Actions ambient OIDC >
	--oidc-device-flow > interactive browser flow. --signing-key signs with a KMS key instead.`,
			Category: catEvidence,
		},
		&cli.StringFlag{
			Name: flagImageRefs,
			Usage: `File to receive the digest of the evidence bundle --push published (sha256:...), the value pointer.yaml
	records as bundle.digest, in the format aicr bundle --image-refs writes. Requires --emit-attestation and --push.
	The parent must be an existing real directory; the target must be absent or a regular file, clear of
	--emit-attestation and --output. A mount point such as a Kubernetes termination-message file is written in place.
	The target is checked, including that it can be written, before validation starts.`,
			Category: catEvidence,
		},
		&cli.BoolFlag{
			Name: flagNoSign,
			Usage: `Push the evidence bundle unsigned (requires --emit-attestation and --push) and write a pointer with an empty signer block.
	Defers Fulcio/Rekor signing to a later step (the fork-based CI workflow), so the network-light push can run
	where the cluster lives even when Sigstore egress is blocked. No-op unless both --emit-attestation and --push are set.`,
			Category: catEvidence,
		},
		&cli.BoolFlag{
			Name:     flagPlainHTTP,
			Usage:    "Use HTTP instead of HTTPS when pushing the evidence OCI artifact (local registry tests).",
			Category: catEvidence,
		},
		&cli.BoolFlag{
			Name:     flagInsecureTLS,
			Usage:    "Skip TLS verification when pushing the evidence OCI artifact (self-signed registries).",
			Category: catEvidence,
		},
		&cli.StringFlag{
			Name:     flagIdentityToken,
			Usage:    "Pre-fetched OIDC identity token for --push keyless signing. Skips ambient/browser/device-code flows. Prefer COSIGN_IDENTITY_TOKEN on shared hosts; flag values are visible in process listings (ps, /proc/<pid>/cmdline).",
			Sources:  cli.EnvVars("COSIGN_IDENTITY_TOKEN"),
			Category: catEvidence,
		},
		&cli.BoolFlag{
			Name:     flagOIDCDeviceFlow,
			Usage:    "Use the OAuth 2.0 device authorization grant for --push OIDC instead of opening a browser callback. Useful on headless hosts when --identity-token / COSIGN_IDENTITY_TOKEN and ambient GitHub Actions OIDC are both unavailable.",
			Sources:  cli.EnvVars("AICR_OIDC_DEVICE_FLOW"),
			Category: catEvidence,
		},
		assumeYesFlag(catEvidence),
	}
}

// warnIgnoredProjections notes each provider projection flag a pre-captured
// --snapshot makes inert.
func warnIgnoredProjections(cmd *cli.Command, snapshotFilePath string, phases []validator.Phase) {
	if isScaleOnly(phases) {
		// A scale run captures nothing, so there is no snapshot for a
		// projection to land in and snapshotFilePath is beside the point:
		// the warnings below key on one and would say nothing at all.
		warnIgnoredScaleProjections(cmd)
		return
	}
	warnIgnoredAKSGPUPools(cmd, snapshotFilePath)
	warnIgnoredOKEAddons(cmd, snapshotFilePath)
	warnIgnoredGKEGPUPools(cmd, snapshotFilePath)
}

// warnIgnoredScaleProjections notes each provider projection a scale-only run
// was given and will not use. The scale phase deploys no capture agent, so
// the flag reaches nothing; it is warned about rather than rejected for the
// reason acquireValidationSnapshot gives for --snapshot, which these accompany.
func warnIgnoredScaleProjections(cmd *cli.Command) {
	for _, flagName := range []string{flagAKSGPUPools, flagOKEAddons, flagGKEGPUPools} {
		if cmd.String(flagName) != "" {
			slog.Warn("--"+flagName+" does not apply to --phase scale, which captures no snapshot; it is ignored",
				"flag", flagName)
		}
	}
}

// warnIgnoredAKSGPUPools notes that the pool projection only applies to live
// capture: a pre-captured --snapshot must have been taken with the flag, or
// the user later sees "reading unavailable" on a run where they did pass it.
// When the value arrived via the ambient env var (e.g. a CI lane exporting
// AICR_AKS_GPU_POOLS_PATH job-wide whose snapshots WERE captured with the
// reading), log at debug — it is not an explicit per-invocation request.
func warnIgnoredAKSGPUPools(cmd *cli.Command, snapshotFilePath string) {
	warnIgnoredProjection(cmd, snapshotFilePath, flagAKSGPUPools, "AICR_AKS_GPU_POOLS_PATH")
}

// warnIgnoredOKEAddons is the OKE analog of warnIgnoredAKSGPUPools.
func warnIgnoredOKEAddons(cmd *cli.Command, snapshotFilePath string) {
	warnIgnoredProjection(cmd, snapshotFilePath, flagOKEAddons, "AICR_OKE_ADDONS_PATH")
}

// warnIgnoredGKEGPUPools warns when a --gke-gpu-pools flag or
// AICR_GKE_GPU_POOLS_PATH env var is ignored because the snapshot being
// validated was already captured without the projection.
func warnIgnoredGKEGPUPools(cmd *cli.Command, snapshotFilePath string) {
	warnIgnoredProjection(cmd, snapshotFilePath, flagGKEGPUPools, "AICR_GKE_GPU_POOLS_PATH")
}

func warnIgnoredProjection(cmd *cli.Command, snapshotFilePath, flagName, envVar string) {
	shouldLog, atWarn := classifyIgnoredProjection(
		os.Args[1:], os.Getenv(envVar),
		cmd.String(flagName), snapshotFilePath, flagName)
	if !shouldLog {
		return
	}
	msg := "--" + flagName + " does not apply to a pre-captured --snapshot; " +
		"the reading must already be in that snapshot (capture it with the same flag if missing)"
	if atWarn {
		slog.Warn(msg)
		return
	}
	slog.Debug(msg)
}

// classifyIgnoredAKSGPUPools decides whether the ignored-projection note is
// emitted and at which level. Provenance, not value equality: an explicit
// CLI flag always warns — the user asked for the projection on THIS
// invocation. Only a purely ambient env source (e.g. a CI lane exporting
// AICR_AKS_GPU_POOLS_PATH job-wide whose snapshots WERE captured with the
// reading) is demoted to debug. Pure function for testability.
func classifyIgnoredProjection(args []string, envValue, poolsPath, snapshotFilePath, flagName string) (shouldLog, atWarn bool) {
	if snapshotFilePath == "" || poolsPath == "" {
		return false, false
	}
	explicit := false
	for _, arg := range args {
		if arg == "--"+flagName || strings.HasPrefix(arg, "--"+flagName+"=") {
			explicit = true
			break
		}
	}
	if !explicit && envValue != "" {
		return true, false
	}
	return true, true
}

func validateCmd() *cli.Command {
	return &cli.Command{
		Name:     "validate",
		Category: functionalCategoryName,
		Usage:    "Validate cluster against recipe constraints using containerized validators.",
		Description: `Run validation checks against a cluster snapshot using the constraints and
checks defined in a recipe. Each validator runs as an isolated Kubernetes Job.

Results are output in CTRF (Common Test Report Format) JSON — an industry-standard
schema for test reporting (https://ctrf.io/). Output goes to stdout or the file
specified by --output.

You can either provide an existing snapshot file or let the command deploy an
agent to capture a fresh snapshot from the cluster.

# Examples

Validate using an existing snapshot:
  aicr validate --recipe recipe.yaml --snapshot snapshot.yaml

Deploy agent to capture and validate in one step:
  aicr validate --recipe recipe.yaml

Run specific phases:
  aicr validate -r recipe.yaml -s snapshot.yaml \
    --phase deployment --phase conformance

Check a recipe's scale contract offline (scale is explicit, never part of the
default run, and not yet executed against a cluster). The embedded catalog
ships no scale entry, so the scenario must come from a --data catalog:
  aicr validate -r recipe.yaml -s snapshot.yaml --phase scale --no-cluster \
    --data ./my-data

Save CTRF report to file:
  aicr validate -r recipe.yaml -s snapshot.yaml --output report.json

Run validation without failing on phase check errors (informational mode).
Note: the readiness pre-flight still fails closed with exit 2 if a prerequisite
constraint (e.g. K8s version) is not met — --fail-on-error scopes to phase checks:
  aicr validate -r recipe.yaml -s snapshot.yaml --fail-on-error=false
`,
		Flags: validateCmdFlags(),
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if err := validateSingleValueFlags(cmd, "recipe", "snapshot", flagBundle, "output", "config", "namespace", "image", "job-name", "service-account-name", flagValidatorSA, "timeout", "data", flagEnvironment, "evidence-dir", "emit-attestation", "bom", flagAKSGPUPools, flagOKEAddons, flagGKEGPUPools, flagPush, flagImageRefs, flagIdentityToken, flagSigningKey, flagFulcioURL, flagRekorURL, flagSigningConfig); err != nil {
				return err
			}

			cfg, err := loadFacadeConfig(ctx, cmd)
			if err != nil {
				return err
			}
			opts, validatePresent, err := cfg.ValidateSettings()
			if err != nil {
				return err
			}
			input, err := cfg.ValidateInputOptions()
			if err != nil {
				return err
			}

			cncfOpts, err := cfg.CNCFEvidenceOptions()
			if err != nil {
				return err
			}
			evidenceDir := stringFlagOrConfig(cmd, "evidence-dir", cncfOpts.Dir)
			cncfSubmission := boolFlagOrConfig(cmd, "cncf-submission", cncfOpts.CNCFSubmission)
			// Resolved once here (flag > config) and reused by the guards below and
			// the mode banner further down.
			noCluster := boolFlagOrConfig(cmd, "no-cluster", opts.NoCluster)
			explicitAttest := cmd.IsSet("emit-attestation") || cmd.IsSet(flagPush)
			// Not checked against the catalog here: that needs the recipe,
			// which is not loaded yet. runSkipCheckPreflight does it further
			// down, once the recipe is in hand and still before the
			// snapshot/agent branch touches the cluster. Resolved this early
			// only because the flag-combination guard below needs it.
			skipChecks := stringSliceFlagOrConfig(cmd, "skip-check", opts.SkipChecks)

			if err = validateFlagCombinations(cncfSubmission, evidenceDir, noCluster, explicitAttest, skipChecks); err != nil {
				return err
			}

			phases, err := resolveValidatePhases(cmd, opts, cncfSubmission, explicitAttest)
			if err != nil {
				return err
			}

			evidenceCfg, imageRefs, err := prepareRecipeEvidence(ctx, cmd, cfg, noCluster)
			if err != nil {
				return err
			}
			defer closeEvidenceImageRefs(imageRefs)

			recipeFilePath := stringFlagOrConfig(cmd, "recipe", input.RecipePath)

			snapshotFilePath := stringFlagOrConfig(cmd, "snapshot", input.SnapshotPath)
			warnIgnoredProjections(cmd, snapshotFilePath, phases)
			kubeconfig := cmd.String("kubeconfig")

			// Before the --recipe check, so a rejected combination is reported
			// without one.
			runCfg, err := resolveExitRules(cmd, input, noCluster)
			if err != nil {
				return err
			}

			if recipeFilePath == "" {
				return errors.New(errors.ErrCodeInvalidRequest,
					"--recipe is required (or set spec.validate.input.recipe in --config)")
			}

			failFast := boolFlagOrConfig(cmd, "fail-fast", derefBoolOr(opts.FailFast, false))

			logValidationModeBanner(noCluster)

			// Resolve shared fields once, before the snapshot/agent split, so
			// CLI-overrides-config log lines fire exactly once per field even
			// when both the agent-deploy path and the validator Job want the
			// same value.
			shared, err := resolveValidateShared(cmd, opts, validatePresent)
			if err != nil {
				return err
			}
			scale, err := resolveScaleRunOptions(cmd, opts)
			if err != nil {
				return err
			}
			if err = validateScaleFlags(phases, scaleFlagInputs{
				explicitAttest: explicitAttest, evidence: evidenceCfg, skipChecks: skipChecks,
				nodeSelector: shared.nodeSelector, tolerations: shared.tolerations,
				bundleDir:   cmd.String(flagBundle),
				environment: scale.environment, runnerNodeSelector: scale.runnerNodeSelector,
			}); err != nil {
				return err
			}

			// Build the Client from the resolved data source (--data flag,
			// else spec.recipe.data) via the shared helper. The Client owns
			// its DataProvider, replacing the old process-global data
			// provider; evidence emission below uses a separate provider
			// handle to the same directory (dataDir) so SLSA / conformance
			// evidence resolves files against the command's source rather
			// than the package global.
			client, err := validateClient(ctx, cmd, cfg, evidenceDir, cncfOpts)
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()

			slog.Info("loading recipe", "uri", recipeFilePath)

			rec, err := client.LoadRecipe(ctx, recipeFilePath, kubeconfig)
			if err != nil {
				return err
			}

			if err = scalePreflight(ctx, client, rec, phases, noCluster, scale,
				cmd.Bool(flagAssumeYes), os.Stdin, os.Stderr); err != nil {
				return err
			}

			// The --skip-check help text promises rejection "before the
			// cluster is touched". The guard that decides it is catalog-backed
			// and lives inside ValidateState, which the agent-deploy branch
			// below reaches only AFTER creating a ServiceAccount, a Role and a
			// Job, so a typo'd name used to cost cluster resources before it
			// was rejected. Run the same guard here, against the recipe just
			// loaded and with the same phases and skip list runValidation will
			// pass, so both decisions are identical. The guard inside
			// ValidateState stays: pkg/server and other SDK callers reach it
			// directly and must remain covered. An empty skip list returns
			// immediately, without loading the catalog.
			if err = runSkipCheckPreflight(ctx, client, rec, phases, skipChecks); err != nil {
				return err
			}

			validatorSA, err := resolveValidatorServiceAccount(ctx, cmd, client, opts, kubeconfig, shared.namespace, noCluster)
			if err != nil {
				return err
			}

			// Generate the run ID once, up front, for this whole invocation —
			// before either snapshot source below runs. The validator Jobs
			// deployed by runValidation need it (passed through
			// validationConfig.runID); generating it here rather than inside
			// runValidation means a single `aicr validate` no longer risks
			// splitting its correlation ID across two independent
			// v1.GenerateRunID() calls. The same runID is also threaded into
			// loadValidateSnapshot below, so the live-capture branch's
			// snapshot agent shares this run's id with the validator Jobs
			// rather than defaulting its own inside DeployAndCollect —
			// ADR-020 requires one RunID per `aicr validate` invocation.
			//
			// WARNING, not enforced by an automated test: this line must
			// stay the ONLY v1.GenerateRunID() call in this Action. Adding a
			// second call — e.g. generating a fresh id inline for the
			// loadValidateSnapshot call below, or for the
			// validationConfig{runID: ...} literal further down — silently
			// splits a single `aicr validate` invocation back into two
			// uncorrelated runs. The two consumer sites are NOT mutually
			// exclusive: with neither --snapshot nor --no-cluster, the
			// live-capture branch and runValidation both consume this
			// id in the same invocation — which is exactly the case the
			// invariant protects. What blocks a unit test is that reaching
			// both requires live-cluster I/O (deployAgentForValidation
			// deploys a Job; runValidation deploys validator Jobs) with no
			// injectable seam here to fake it. See
			// TestValidateAgentConfig_ToAgentConfig_ForwardsRunID and
			// TestParseValidateAgentConfig_ForwardsCallerRunID in
			// validate_test.go for what IS covered (passthrough at each
			// function boundary only) and what is not.
			runID := v1.GenerateRunID()

			snap, err := acquireValidationSnapshot(ctx, cmd, client, snapshotSources{
				opts:       opts,
				shared:     shared,
				phases:     phases,
				path:       snapshotFilePath,
				kubeconfig: kubeconfig,
				noCluster:  noCluster,
				runID:      runID,
			})
			if err != nil {
				return err
			}

			// Advisory: warn when the running binary, the recipe-producing
			// binary, and the snapshot-producing binary report different
			// release versions. Mixed-version artifacts can cause confusing
			// validation failures; this does not fail the command.
			// Unwrap for the snapshot's producer version: Metadata is not
			// projected onto the facade Snapshot, which carries only the
			// fields the resolve and validate paths consume. A scale run has
			// no snapshot to compare against, and no producer to be skewed
			// from.
			if snap != nil {
				warnVersionSkew(version, rec.Resolved().Metadata.Version, snap.Unwrap().Metadata["version"])
			}

			// Warn when a requested phase has no checks defined in the recipe.
			// The helper reads the full recipe's Validation section, which the
			// lossy facade RecipeResult does not expose — reach the underlying
			// pkg/recipe.RecipeResult via Resolved(). Advisory only.
			validator.WarnPhasesAgainstRecipe(phases, rec.Resolved())

			warnRetainedValidatorBinding(shared, validatorSA)

			runCfg.phases = phases
			runCfg.scale = scale
			runCfg.skipChecks = skipChecks
			runCfg.bundleDir = cmd.String(flagBundle)
			runCfg.runID = runID
			runCfg.kubeconfig = kubeconfig
			runCfg.output = cmd.String("output")
			runCfg.outFormat = serializer.FormatJSON
			runCfg.failFast = failFast
			runCfg.validationNamespace = shared.namespace
			runCfg.validatorServiceAccountName = validatorSA
			runCfg.cleanup = !shared.noCleanup
			runCfg.imagePullSecrets = shared.imagePullSecrets
			runCfg.nodeSelector = shared.nodeSelector
			runCfg.tolerations = shared.tolerations
			runCfg.imageRegistryOverride = os.Getenv("AICR_VALIDATOR_IMAGE_REGISTRY")
			runCfg.imageTagOverride = os.Getenv("AICR_VALIDATOR_IMAGE_TAG")
			runCfg.evidenceDir = evidenceDir
			runCfg.cncfSubmission = cncfSubmission
			runCfg.cncfNotApplicable = cncfOpts.NotApplicable
			runCfg.cncfDocumented = cncfOpts.Documented
			runCfg.cncfVendor = cncfOpts.Vendor
			runCfg.cncfConformanceVersion = cncfOpts.ConformanceVersion
			runCfg.evidence = evidenceCfg
			runCfg.imageRefs = imageRefs

			return runValidation(ctx, client, rec, snap, runCfg)
		},
	}
}

// snapshotSources is what acquireValidationSnapshot decides between: the
// resolved snapshot path, the phase selection that may make it moot, and the
// inputs the live-capture branch needs to build its agent.
type snapshotSources struct {
	opts       aicr.ValidateSettings
	shared     validateSharedResolved
	phases     []validator.Phase
	path       string
	kubeconfig string
	noCluster  bool
	runID      string
}

// acquireValidationSnapshot returns the snapshot the run validates against, or
// nil when the selected phases read none.
//
// ADR-033 scale scenarios are snapshot-free (capture at scale is blocked on
// issue #3253), so a scale-only run neither requires --snapshot nor deploys the
// agent that would otherwise stand in for it, live or with --no-cluster. A
// A snapshot given anyway is warned about rather than rejected, wherever it
// came from. The repo rule is that an explicit flag a run cannot honor is an
// error, and --bundle, --node-selector and --toleration are rejected on that
// rule — but a snapshot is not an instruction to the run, it is an input the
// scale phase has no use for, and spec.validate.input.snapshot in a shared
// --config names a path for the other phases. Rejecting the flag and
// tolerating the config key would make the two spellings of one value behave
// differently; rejecting both would make a shared config unlaunchable for
// scale. TestValidateScaleIgnoresASnapshotItCannotRead pins this, and
// docs/user/cli-reference.md states it. The recipe is the only input the
// contract is resolved against either way.
//
// For every other selection --no-cluster means "do not touch the cluster", and
// the agent-deploy branch contradicts that (it creates a Job and captures from
// the live API), so a snapshot file is the only valid source in that mode.
func acquireValidationSnapshot(
	ctx context.Context,
	cmd *cli.Command,
	client *aicr.Client,
	in snapshotSources,
) (*aicr.Snapshot, error) {

	if isScaleOnly(in.phases) {
		if in.path != "" {
			slog.Warn("the scale phase reads no snapshot; the snapshot is ignored", "uri", in.path)
		}
		return nil, nil //nolint:nilnil // nil snapshot is the result: the phase reads none.
	}
	if in.path == "" && in.noCluster {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"--no-cluster requires --snapshot (or set spec.validate.input.snapshot in --config); cannot deploy the snapshot-capture agent without cluster access")
	}
	if in.path != "" {
		slog.Info("loading snapshot", "uri", in.path)
		return client.LoadSnapshot(ctx, in.path, in.kubeconfig)
	}

	slog.Info("deploying agent to capture snapshot")
	snap, err := deployAgentForValidation(ctx, client, parseValidateAgentConfig(cmd, in.opts, in.shared, in.runID))
	if err != nil {
		return nil, err
	}
	warnGPUNodeLabelsMissing(snap)
	return snap, nil
}

// validateClient builds the facade Client for a validation run and refuses a
// bad spec.validate.evidence.cncf block against it before any recipe,
// snapshot or cluster work, rather than leaving that to the submission after
// every validator Job has run: a notApplicable or documented key that is not
// allowed, a missing or malformed vendor field (PRODUCT.yaml needs every
// required one), and a submission directory that is not absent or empty.
// The checklist version is not known yet (it follows the snapshot), so the
// pre-flight checks against the latest carried checklist; the conditional
// MUST set is the same in every carried version, and the submission repeats
// the check against the selected version as the fail-closed backstop.
// Whether the vendor's URLs answer is the upstream validator's check at the
// end of the run. A run without --evidence-dir writes nothing and is not
// checked. The Client is closed when the pre-flight refuses.
func validateClient(ctx context.Context, cmd *cli.Command, cfg *aicr.Config, evidenceDir string, cncfOpts aicr.CNCFEvidenceOptions) (*aicr.Client, error) {
	client, err := recipeClientFromCmd(ctx, cmd, cfg)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to initialize data provider")
	}
	if err = checkOutputPaths(client, serializerOutputPath(cmd.String("output")), lexicalOutputPath(cmd.String(flagImageRefs))); err != nil {
		_ = client.Close()
		return nil, err
	}
	if evidenceDir == "" {
		return client, nil
	}
	if cncfOpts.Vendor == nil {
		_ = client.Close()
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"--cncf-submission requires spec.validate.evidence.cncf.vendor in --config: PRODUCT.yaml carries its fields "+
				"(name, platformName, platformVersion, description, contactEmail, websiteUrl, documentationUrl, productLogoUrl, k8sConformanceUrl; repoUrl optional)")
	}
	if err := client.ValidateCNCFSubmissionOptions(aicr.CNCFSubmissionOptions{
		ConformanceVersion: cncfOpts.ConformanceVersion,
		NotApplicable:      cncfOpts.NotApplicable,
		Documented:         cncfOpts.Documented,
		Vendor:             *cncfOpts.Vendor,
	}, evidenceDir); err != nil {
		_ = client.Close()
		return nil, err
	}
	return client, nil
}

// cncfSubmissionPreflight is the submission's version pre-flight once the
// snapshot is in hand: the cluster's Kubernetes minor must match a carried
// checklist exactly unless spec.validate.evidence.cncf.conformanceVersion
// names one (ValidateCNCFSubmissionOptions, which also re-checks the
// declarations, the vendor and the directory). A plain run is not checked.
//
// Errors:
//   - ErrCodeInvalidRequest when cfg.cncfSubmission is set and the vendor is
//     missing, the minor has no carried checklist and no explicit version is
//     set, or the options fail ValidateCNCFSubmissionOptions.
func cncfSubmissionPreflight(client *aicr.Client, snap *aicr.Snapshot, cfg validationConfig) error {
	if !cfg.cncfSubmission {
		return nil
	}
	if cfg.cncfVendor == nil {
		return errors.New(errors.ErrCodeInvalidRequest,
			"--cncf-submission requires spec.validate.evidence.cncf.vendor in --config (PRODUCT.yaml carries its fields)")
	}
	return client.ValidateCNCFSubmissionOptions(aicr.CNCFSubmissionOptions{
		ConformanceVersion: cfg.cncfConformanceVersion,
		KubernetesVersion:  snap.KubernetesVersion(),
		NotApplicable:      cfg.cncfNotApplicable,
		Documented:         cfg.cncfDocumented,
		Vendor:             *cfg.cncfVendor,
	}, cfg.evidenceDir)
}

// cncfRecipeCoveragePreflight compares the recipe's conformance checks with
// the proof paths the selected checklist expects for every applicable MUST.
// A submission run that cannot establish a MUST is refused here, before any
// validator Job, rather than failing on the verdict after every check ran;
// a plain run that includes the conformance phase only logs the gaps, since
// its result is not a submission; on such a run an uncarried cluster minor
// falls back to the nearest carried checklist with a warning and the gaps
// are judged against it. Only an explicit conformanceVersion that does not
// parse leaves nothing to compare against, and that is logged instead.
//
// Errors:
//   - ErrCodeInvalidRequest when cfg.cncfSubmission is set and the recipe
//     cannot establish one or more applicable MUSTs.
func cncfRecipeCoveragePreflight(client *aicr.Client, rec *aicr.RecipeResult, snap *aicr.Snapshot, cfg validationConfig) error {
	runsConformance := cfg.phases == nil || slices.Contains(facadePhases(cfg.phases), aicr.PhaseConformance)
	if !cfg.cncfSubmission && !runsConformance {
		return nil
	}
	err := client.ValidateCNCFRecipeCoverage(rec, cfg.renderCNCFOptions(snap))
	switch {
	case err == nil:
		return nil
	case cfg.cncfSubmission:
		return err
	default:
		slog.Warn("the recipe's conformance checks would not establish every applicable MUST of the CNCF checklist; "+
			"this run is not a submission, so it proceeds", "error", err)
		return nil
	}
}

// renderCNCFOptions are the render inputs of a submission run: the
// snapshot's Kubernetes version selects the checklist unless the config's
// conformanceVersion does, and notApplicable carries through.
func (cfg validationConfig) renderCNCFOptions(snap *aicr.Snapshot) aicr.RenderCNCFEvidenceOptions {
	opts := aicr.RenderCNCFEvidenceOptions{
		ConformanceVersion: cfg.cncfConformanceVersion,
		NotApplicable:      cfg.cncfNotApplicable,
	}
	if snap != nil {
		opts.KubernetesVersion = snap.KubernetesVersion()
	}
	return opts
}

// logRequirementAggregate reports the CNCF requirement aggregation of a
// submission run: the checklist, whether every applicable MUST is
// established, and each MUST that is not with its reason. When no conformance
// check produced a result at all (a recipe that declares none), one warning
// says so instead of one per MUST, since every MUST would read not run for
// the same reason. The exit status is CNCFRequirementAggregate.Outcome.
func logRequirementAggregate(agg *aicr.CNCFRequirementAggregate) {
	if agg == nil {
		return
	}
	incomplete := agg.IncompleteMusts()
	slog.Info("CNCF requirement aggregation",
		"checklist", agg.Version,
		"applicableMustsEstablished", agg.Passed(),
		"incompleteMusts", len(incomplete))
	switch {
	case len(incomplete) == 0:
	case !anyCheckPresent(agg):
		slog.Warn("no conformance check produced a result; every requirement reads not tested",
			"checklist", agg.Version)
	default:
		for _, r := range incomplete {
			slog.Warn("CNCF MUST requirement not established",
				"requirement", r.ID, "status", r.Status, "reason", r.Reason)
		}
	}
}

// anyCheckPresent reports whether the report the aggregate was computed from
// carried a result for any expected check of any requirement.
func anyCheckPresent(agg *aicr.CNCFRequirementAggregate) bool {
	for _, r := range agg.Requirements {
		for _, c := range r.Checks {
			if c.Present {
				return true
			}
		}
	}
	return false
}
